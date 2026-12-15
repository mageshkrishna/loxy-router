package main

import (
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
)

var ErrNoBackend = errors.New("no available backend")

// normalizeModel lowercases the name and appends ":latest" when no tag is present,
// so "llama3.2" and "llama3.2:latest" resolve to the same backend.
func normalizeModel(name string) string {
	name = strings.ToLower(strings.TrimSpace(name))
	if name != "" && !strings.Contains(name, ":") {
		name += ":latest"
	}
	return name
}

// vramGuardThreshold: skip backends using more than this fraction of VRAM.
// Only applied when the backend reports a VRAMUsedPct > 0.
const vramGuardThreshold = 0.90

// coldLoadMs is the estimated penalty (ms) for loading a model from disk.
// A cold backend must pay this cost before serving the first token.
// 25 seconds is a conservative estimate for a 7B model on SSD.
const coldLoadMs = 25_000

// defaultPerTokenMs is the assumed per-token latency when a backend has no
// history yet (~20 ms/token ≈ 50 tokens/sec, typical for a local model).
const defaultPerTokenMs = 20

// expectedTokens is the assumed answer length used to turn a per-token latency
// into an estimated full-request duration. It only needs to be roughly right —
// it scales every backend equally, so it affects the warm-vs-cold tradeoff
// (how big a queue makes a cold backend worth it), not which warm backend wins.
const expectedTokens = 256

type Scheduler struct {
	pool    *BackendPool
	store   *StateStore
	conv    ConvStore
	plugin  SchedulerPlugin // optional — nil means built-in logic only
	prefix  PrefixConfig
	cluster *Cluster // nil = single replica, in-memory state

	noLoRA bool // LoRA adapter affinity off

	tie atomic.Uint64 // rotates bestScore among equals

	kv  *KVIndex   // exact KV-cache index from engine events; nil = off
	tok *Tokenizer // turns requests into token IDs for kv lookups
}

// SetKVIndex turns on exact KV-cache routing.
func (s *Scheduler) SetKVIndex(kv *KVIndex, tok *Tokenizer) {
	s.kv, s.tok = kv, tok
}

// ConvStore remembers which backend served a conversation: in memory
// (ConversationStore) or in Redis (RedisConvStore) when replicas share state.
type ConvStore interface {
	Get(id string) (string, bool)
	Set(id, backend string)
}

// SetCluster switches reservations and conversation pins to shared state.
func (s *Scheduler) SetCluster(c *Cluster, conv ConvStore) {
	s.cluster = c
	s.conv = conv
}

// Reservation is a claimed slot on a backend. Release it exactly once.
type Reservation struct {
	Backend *Backend
	shared  bool // also held in Redis
	cluster *Cluster
}

// Release frees the slot locally and, if it was claimed there, in Redis.
func (r *Reservation) Release() {
	r.Backend.decInflight()
	if r.shared {
		r.cluster.Release(r.Backend.Name)
	}
}

// Reserve claims a slot on b under its concurrency limit. With shared state the
// limit is enforced across all replicas atomically in Redis. If Redis is
// unreachable it falls back to this replica's local count (fail open), so a
// Redis outage degrades routing quality instead of stopping traffic.
func (s *Scheduler) Reserve(b *Backend) (*Reservation, bool) {
	if s.cluster == nil {
		if !b.tryReserve() {
			return nil, false
		}
		return &Reservation{Backend: b}, true
	}
	ok, err := s.cluster.Reserve(b.Name, b.effectiveConcurrent())
	if err != nil {
		slog.Warn("redis reserve failed, using local count", "backend", b.Name, "err", err.Error())
		if !b.tryReserve() {
			return nil, false
		}
		return &Reservation{Backend: b}, true
	}
	if !ok {
		return nil, false
	}
	b.incInflight()
	return &Reservation{Backend: b, shared: true, cluster: s.cluster}, true
}

// Routing reasons, exported as loxy_route_decisions_total{reason=...}.
const (
	RoutePlugin   = "plugin"
	RouteAffinity = "affinity"
	RoutePrefix   = "prefix"
	RouteKVCache  = "kvcache" // exact: the pod's KV cache events show it holds the prefix
	RouteLoRA     = "lora"    // scored among pods with the request's LoRA adapter loaded
	RouteScore    = "score"
	RouteFallback = "fallback" // gateway had to use a fallback endpoint (primary failed)
)

// SetPrefixConfig configures prefix-cache-aware routing.
func (s *Scheduler) SetPrefixConfig(c PrefixConfig) { s.prefix = c }

// prefixBytes is how much of each prompt classify should fingerprint (0 = off).
func (s *Scheduler) prefixBytes() int {
	if s.prefix.Disabled {
		return 0
	}
	return s.prefix.bytes()
}

func NewScheduler(pool *BackendPool, store *StateStore, conv *ConversationStore, plugins ...SchedulerPlugin) *Scheduler {
	s := &Scheduler{pool: pool, store: store}
	if conv != nil { // a nil *ConversationStore must not become a non-nil interface
		s.conv = conv
	}
	if len(plugins) > 0 {
		s.plugin = plugins[0]
	}
	return s
}

// Pick returns the best backend for the request.
func (s *Scheduler) Pick(req clientRequest) (*Backend, error) {
	return s.PickExcluding(req, nil)
}

// PickExcluding is like Pick but skips backends in the exclude set.
// The proxy uses this to retry on a different backend after a connection failure.
//
// Routing order:
//  1. Plugin override (if registered)
//  2. Session affinity — stick to the backend holding this conversation's KV cache
//     (only when that backend is still warm and VRAM-safe)
//  3. Prefix affinity — send requests sharing a prompt prefix to the backend
//     whose prefix cache holds it (bounded by load skew; see prefix.go)
//  4. Weighted score — every remaining safe backend gets a score that models
//     expected time-to-first-token; highest score wins.
//
// Score formula: 1 / expectedMs, where reqMs = expectedTokens × perTokenMs:
//
//	expectedMs = (load+1) × reqMs          for warm backends
//	expectedMs = coldLoadMs + load × reqMs  for cold backends
//
// perTokenMs is the EWMA of per-token latency, so a backend that served long
// answers is not mistaken for a slow one. This naturally prefers warm-and-lightly-
// loaded backends but routes to a cold-but-idle backend when the warm one is
// overloaded enough that the swap penalty is cheaper than waiting in queue.
func (s *Scheduler) PickExcluding(req clientRequest, exclude map[string]bool) (*Backend, error) {
	b, _, err := s.PickWithReason(req, exclude)
	return b, err
}

// PickWithReason is PickExcluding that also reports which rule chose the backend.
func (s *Scheduler) PickWithReason(req clientRequest, exclude map[string]bool) (*Backend, string, error) {
	model := normalizeModel(req.model)

	all := s.pool.AvailableFor(model, req.phase)
	candidates := all
	if len(exclude) > 0 {
		candidates = make([]*Backend, 0, len(all))
		for _, b := range all {
			if !exclude[b.Name] {
				candidates = append(candidates, b)
			}
		}
	}

	if len(candidates) == 0 {
		return nil, "", fmt.Errorf("%w for model %q", ErrNoBackend, model)
	}

	if s.plugin != nil {
		name, err := s.plugin.Pick(model, candidates)
		if err != nil {
			return nil, "", err
		}
		if name != "" {
			for _, b := range candidates {
				if b.Name == name {
					return b, RoutePlugin, nil
				}
			}
		}
	}

	// Session affinity: route back to the sticky backend only when it still has
	// the model warm and is VRAM-safe. A cold backend's KV cache is already gone.
	if b := s.affinityPick(req, model, candidates); b != nil {
		return b, RouteAffinity, nil
	}

	// LoRA: keep to pods that have the adapter loaded (or a free slot for it).
	loraNarrowed := false
	if !s.noLoRA {
		candidates, loraNarrowed = s.loraFilter(model, candidates)
	}

	// Exact KV-cache routing: the pod whose cache events show it holds the
	// longest prefix of this request. If every candidate reports events and
	// none holds any of it, the hash below would only guess, so skip it.
	skipHash := false
	if b, decided := s.kvPick(req, model, candidates); decided {
		if b != nil {
			return b, RouteKVCache, nil
		}
		skipHash = true
	}

	// Prefix affinity: requests sharing a prompt prefix go to the backend whose
	// KV cache already holds it, unless that backend is notably busier.
	if !skipHash {
		if b := s.prefixPick(req, model, candidates); b != nil {
			return b, RoutePrefix, nil
		}
	}

	b, err := s.pick(model, candidates)
	if loraNarrowed {
		return b, RouteLoRA, err
	}
	return b, RouteScore, err
}

// affinityPick returns the sticky backend for req's conversation if it is among
// candidates, warm for the model, and VRAM-safe; otherwise nil.
func (s *Scheduler) affinityPick(req clientRequest, model string, candidates []*Backend) *Backend {
	if s.conv == nil || req.conversationID == "" {
		return nil
	}
	name, ok := s.conv.Get(req.conversationID)
	if !ok {
		return nil
	}
	for _, b := range candidates {
		if b.Name == name && s.isWarm(b, model) && s.isSafe(b) {
			return b
		}
	}
	return nil
}

// RecordConversation remembers that backend served req's conversation, so the
// next turn can route back to it. A no-op when affinity is unused.
func (s *Scheduler) RecordConversation(req clientRequest, backend string) {
	if s.conv != nil {
		s.conv.Set(req.conversationID, backend)
	}
}

func (s *Scheduler) pick(model string, candidates []*Backend) (*Backend, error) {
	// Filter out backends near VRAM limit to avoid OOM crashes.
	safe := s.applyVRAMGuard(candidates)
	if len(safe) == 0 {
		// vLLM's "memory" signal is KV-cache usage, which is normally near
		// full under load: vLLM queues or preempts requests rather than
		// running out of memory. So for vLLM the guard is a preference, not a
		// wall: when every server is past it, route by score and let the
		// engine queue. Ollama (real VRAM, real OOM) keeps the hard stop.
		var engines []*Backend
		for _, b := range candidates {
			if b.Type == "vllm" {
				engines = append(engines, b)
			}
		}
		if len(engines) > 0 {
			return s.bestScore(model, engines), nil
		}
		return nil, fmt.Errorf("%w: all backends near VRAM limit (≥%.0f%%)", ErrNoBackend, vramGuardThreshold*100)
	}

	return s.bestScore(model, safe), nil
}

// bestScore picks the backend with the highest expected-throughput score.
// Equals take turns: otherwise the first one listed would get all light
// traffic while the others sit idle.
func (s *Scheduler) bestScore(model string, backends []*Backend) *Backend {
	var best []*Backend
	var bestScore float64
	for _, b := range backends {
		switch sc := s.score(b, model); {
		case len(best) == 0 || sc > bestScore:
			best, bestScore = append(best[:0], b), sc
		case sc == bestScore:
			best = append(best, b)
		}
	}
	if len(best) == 1 {
		return best[0]
	}
	return best[(s.tie.Add(1)-1)%uint64(len(best))]
}

// score computes an expected-TTFT-based score for a backend.
// Higher score = better choice. Returns 1/expectedMs so that lower expected
// latency maps to a higher score.
//
// The warmth vs load tradeoff is handled automatically: a warm-but-overloaded
// backend accumulates enough expected wait time that a cold-but-idle backend
// scores higher once the queue grows past ~(coldLoadMs / avgResponseMs) requests.
func (s *Scheduler) score(b *Backend, model string) float64 {
	st, _ := s.store.Get(b.Name)

	perTok := b.PerTokenMs()
	if perTok == 0 {
		perTok = defaultPerTokenMs
	}
	// Estimated time for one full request: assumed answer length × per-token speed.
	// Using per-token latency here means a backend that drew long answers is not
	// mistaken for a slow one.
	reqMs := float64(expectedTokens) * float64(perTok)

	load := s.load(b)

	var expectedMs float64
	if s.isWarm(b, model) {
		// Warm: pay (load+1) × reqMs — the +1 accounts for this new request —
		// plus loading the LoRA adapter if it isn't active on this GPU.
		expectedMs = float64(load+1)*reqMs + st.loraCostMs(model, b.loadedLoRAs(st.ActiveLoRAs))
	} else {
		// Cold: pay the swap penalty up front, then queue behind existing load.
		// The penalty scales with the target's VRAM usage: loading onto a fuller
		// backend risks evicting a model someone else keeps warm (and paying its
		// reload later), so among cold candidates an empty backend wins. Loading
		// where another model is resident costs up to 2× the base penalty.
		expectedMs = coldLoadMs*(1+st.VRAMUsedPct) + float64(load)*reqMs
	}

	return 1.0 / expectedMs
}

// applyVRAMGuard filters out backends that are above the VRAM threshold.
// Backends with no VRAM data (VRAMUsedPct == 0) always pass.
func (s *Scheduler) applyVRAMGuard(backends []*Backend) []*Backend {
	out := make([]*Backend, 0, len(backends))
	for _, b := range backends {
		if s.isSafe(b) {
			out = append(out, b)
		}
	}
	return out
}

// isSafe reports whether the backend is below the VRAM guard threshold.
// A backend with no VRAM data (VRAMUsedPct == 0) is treated as safe.
func (s *Scheduler) isSafe(b *Backend) bool {
	st, ok := s.store.Get(b.Name)
	return !(ok && st.VRAMUsedPct > 0 && st.VRAMUsedPct >= vramGuardThreshold)
}

// isWarm reports whether the backend currently has the requested model loaded.
//   - vLLM: always warm (single model, loaded at startup)
//   - Ollama: warm only when /api/ps shows the model in VRAM
func (s *Scheduler) isWarm(b *Backend, model string) bool {
	if b.Type == "vllm" {
		return true
	}
	st, ok := s.store.Get(b.Name)
	if !ok || st.ModelStatus != ModelWarm {
		return false
	}
	// A backend may hold several models resident at once — warm if any matches.
	for _, m := range st.LoadedModels {
		if m == model {
			return true
		}
	}
	return false
}

// load is the backend's current work: the larger of our own inflight counter
// (reliable for Ollama) and the queue depth the backend reports (accurate for vLLM).
func (s *Scheduler) load(b *Backend) int64 {
	st, _ := s.store.Get(b.Name)
	load := int64(st.QueueDepth)
	if inf := b.TotalInflight(); inf > load {
		load = inf
	}
	return load
}
