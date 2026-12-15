package main

import (
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type BackendStatus string

const (
	StatusUp   BackendStatus = "up"
	StatusDown BackendStatus = "down"
)

type Backend struct {
	Name          string
	URL           string
	Models        []string // empty = accepts all models
	Type          string   // "ollama" or "vllm"
	VRAMTotalMB   int64    // 0 = unknown; used to compute VRAMUsedPct for Ollama backends
	maxConcurrent int      // from config; 0 = auto-compute from VRAM+model size
	apiKey        string   // credential sent to this backend; "" = forward client headers unchanged

	kvEventsEndpoint string // ZMQ endpoint of its KV cache events; "" = derive or none
	Role             string // "prefill", "decode" or "" (both)

	status   BackendStatus
	inflight atomic.Int64 // requests currently in flight through THIS replica

	loraMu         sync.Mutex
	loraInflight   map[string]int // adapter -> requests in flight through this replica
	remoteInflight atomic.Int64   // requests other replicas have in flight (shared state only)
	perTokenMs     atomic.Int64   // EWMA of per-token latency (ms/token) — size-independent speed
	autoConcurrent atomic.Int64   // computed by scraper from free VRAM / kv-cache estimate
	mu             sync.RWMutex

	breaker breaker // trips when requests keep failing while health checks pass
}

func (b *Backend) Status() BackendStatus {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.status
}

func (b *Backend) setStatus(s BackendStatus) {
	b.mu.Lock()
	b.status = s
	b.mu.Unlock()
}

func (b *Backend) Inflight() int64 { return b.inflight.Load() }

// RemoteInflight is what other replicas have in flight on this backend, as of
// the last Redis sync. Always 0 with in-memory state.
func (b *Backend) RemoteInflight() int64 { return b.remoteInflight.Load() }

// loraBegin records that a request for adapter is now running here; call the
// returned func when it ends. The scraped adapter list lags by a scrape
// interval; this is current to the request, so a burst of requests for two
// adapters splits across pods from the first decision instead of mixing.
func (b *Backend) loraBegin(adapter string) func() {
	b.loraMu.Lock()
	if b.loraInflight == nil {
		b.loraInflight = map[string]int{}
	}
	b.loraInflight[adapter]++
	b.loraMu.Unlock()
	return func() {
		b.loraMu.Lock()
		if b.loraInflight[adapter]--; b.loraInflight[adapter] <= 0 {
			delete(b.loraInflight, adapter)
		}
		b.loraMu.Unlock()
	}
}

// loadedLoRAs is the union of the adapters the engine reported running and
// those this replica has requests in flight for.
func (b *Backend) loadedLoRAs(scraped []string) []string {
	b.loraMu.Lock()
	defer b.loraMu.Unlock()
	out := slices.Clone(scraped)
	for a := range b.loraInflight {
		if !slices.Contains(out, a) {
			out = append(out, a)
		}
	}
	return out
}

// TotalInflight is the cluster-wide inflight estimate used for load scoring.
func (b *Backend) TotalInflight() int64 { return b.Inflight() + b.RemoteInflight() }
func (b *Backend) incInflight()         { b.inflight.Add(1) }
func (b *Backend) decInflight()         { b.inflight.Add(-1) }

// effectiveConcurrent returns the concurrency limit in force for this backend.
// Config-supplied maxConcurrent wins; if zero, the scraper-computed value is
// used; if that is also zero the backend is treated as unlimited.
func (b *Backend) effectiveConcurrent() int {
	if b.maxConcurrent > 0 {
		return b.maxConcurrent
	}
	if auto := b.autoConcurrent.Load(); auto > 0 {
		return int(auto)
	}
	return 0
}

// hasCapacity reports whether the backend can accept another request under its
// effective concurrency limit. An unlimited backend always has capacity. This is
// a non-reserving check used by the scheduler to filter candidates; the actual
// slot is claimed atomically by tryReserve to avoid a check-then-act race.
func (b *Backend) hasCapacity() bool {
	limit := b.effectiveConcurrent()
	if limit <= 0 {
		return true
	}
	return b.TotalInflight() < int64(limit)
}

// tryReserve atomically claims one inflight slot if the backend is below its
// effective concurrency limit, returning true on success. It uses a
// compare-and-swap loop so concurrent callers can never push inflight past the
// limit — making max_concurrent a hard cap rather than best-effort. An unlimited
// backend (limit <= 0) always succeeds. Pair every success with decInflight.
func (b *Backend) tryReserve() bool {
	limit := b.effectiveConcurrent()
	if limit <= 0 {
		b.inflight.Add(1)
		return true
	}
	for {
		cur := b.inflight.Load()
		if cur >= int64(limit) {
			return false
		}
		if b.inflight.CompareAndSwap(cur, cur+1) {
			return true
		}
	}
}

// SetAutoConcurrent stores the scraper-computed concurrency estimate.
func (b *Backend) SetAutoConcurrent(n int64) {
	b.autoConcurrent.Store(n)
}

// RecordPerTokenMs updates the exponentially weighted moving average of per-token
// latency (ms per generated token) using alpha=0.2 (new = 0.8×old + 0.2×sample).
// Per-token rather than per-request so the metric reflects true backend speed and
// is not skewed by how long each answer happened to be. Thread-safe via CAS.
func (b *Backend) RecordPerTokenMs(ms int64) {
	for {
		old := b.perTokenMs.Load()
		var next int64
		if old == 0 {
			next = ms
		} else {
			next = (old*4 + ms) / 5
		}
		if b.perTokenMs.CompareAndSwap(old, next) {
			return
		}
	}
}

// PerTokenMs returns the current EWMA per-token latency in milliseconds.
// Returns 0 if no requests have completed yet.
func (b *Backend) PerTokenMs() int64 {
	return b.perTokenMs.Load()
}

func (b *Backend) supportsModel(model string) bool {
	if len(b.Models) == 0 {
		return true
	}
	// b.Models are pre-normalized in NewBackendPool; model is normalized by PickExcluding.
	return slices.Contains(b.Models, model)
}

// Endpoint returns the backend's "host:port", the form the Kubernetes endpoint
// picker protocol hands to the gateway. The port defaults from the URL scheme.
func (b *Backend) Endpoint() string {
	u, err := url.Parse(b.URL)
	if err != nil || u.Host == "" {
		return ""
	}
	if u.Port() != "" {
		return u.Host
	}
	port := "80"
	if u.Scheme == "https" {
		port = "443"
	}
	return net.JoinHostPort(u.Hostname(), port)
}

func (b *Backend) healthEndpoint() string {
	if b.Type == "vllm" {
		return "/health"
	}
	return "/api/version"
}

func (b *Backend) ping(client *http.Client) bool {
	resp, err := client.Get(b.URL + b.healthEndpoint())
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

// BackendPool holds all configured backends and manages their health state.
// The backend set is normally fixed at startup, but in endpoint-picker mode it
// can change at runtime as model-server pods come and go (see Sync), so every
// reader takes a snapshot via All under the lock.
type BackendPool struct {
	mu       sync.RWMutex
	backends []*Backend
	client   *http.Client
}

// NewBackendPool builds the pool. defaultAPIKey is the global backend_api_key:
// any backend that does not set its own api_key inherits it. A backend's
// concurrency is taken from its own max_concurrent; when unset (0) the scraper
// computes one from VRAM, so there is no global concurrency default to inherit.
func NewBackendPool(cfgs []BackendConfig, defaultAPIKey string) *BackendPool {
	p := &BackendPool{
		client: &http.Client{Timeout: 3 * time.Second},
	}
	for _, c := range cfgs {
		p.backends = append(p.backends, newBackend(c, defaultAPIKey))
	}
	return p
}

func newBackend(c BackendConfig, defaultAPIKey string) *Backend {
	typ := c.Type
	if typ == "" {
		typ = "ollama"
	}
	models := make([]string, len(c.Models))
	for i, m := range c.Models {
		models[i] = normalizeModel(m)
	}
	key := c.APIKey
	if key == "" {
		key = defaultAPIKey
	}
	return &Backend{
		Name:          c.Name,
		URL:           c.URL,
		Models:        models,
		Type:          typ,
		VRAMTotalMB:   c.VRAMTotalMB,
		maxConcurrent: c.MaxConcurrent, // 0 = no explicit cap; the scraper fills one in
		apiKey:        key,
		status:        StatusDown, // pessimistic start; health loop will bring it up

		kvEventsEndpoint: c.KVEventsEndpoint,
		Role:             strings.ToLower(strings.TrimSpace(c.Role)),
	}
}

// Sync replaces the backend set with cfgs, matched by name. Backends that are
// still present keep their live state (health, inflight, latency history), new
// ones start down until the health loop sees them, and missing ones are dropped.
// It reports how many backends were added and removed.
func (p *BackendPool) Sync(cfgs []BackendConfig, defaultAPIKey string) (added, removed int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	existing := make(map[string]*Backend, len(p.backends))
	for _, b := range p.backends {
		existing[b.Name] = b
	}
	next := make([]*Backend, 0, len(cfgs))
	for _, c := range cfgs {
		if b, ok := existing[c.Name]; ok {
			next = append(next, b)
			delete(existing, c.Name)
			continue
		}
		next = append(next, newBackend(c, defaultAPIKey))
		added++
	}
	p.backends = next
	return added, len(existing)
}

// HealthLoop pings every backend on the given interval and updates their status.
func (p *BackendPool) HealthLoop(interval time.Duration) {
	for {
		for _, b := range p.All() {
			prev := b.Status()
			if b.ping(p.client) {
				b.setStatus(StatusUp)
				if prev == StatusDown {
					slog.Info("backend up", "backend", b.Name)
				}
			} else {
				b.setStatus(StatusDown)
				if prev == StatusUp {
					slog.Warn("backend down", "backend", b.Name)
				}
			}
		}
		time.Sleep(interval)
	}
}

// Available returns all UP backends that support the given model and have
// capacity remaining under their per-backend concurrency limit.
func (p *BackendPool) Available(model string) []*Backend {
	return p.AvailableFor(model, "")
}

// AvailableFor is Available for one phase of a request: "prefill" selects
// prefill backends; "" or "decode" selects backends that generate (anything
// but prefill-only).
//
// Backends with a tripped breaker are left out, unless every match has tripped:
// then they all stay in, since trying one beats refusing the request.
func (p *BackendPool) AvailableFor(model, phase string) []*Backend {
	var out, tripped []*Backend
	anyReady := false
	for _, b := range p.All() {
		if (phase == RolePrefill) != (b.Role == RolePrefill) {
			continue
		}
		if b.Status() != StatusUp || !b.supportsModel(model) {
			continue
		}
		ready := b.breaker.ready()
		anyReady = anyReady || ready
		switch {
		case !b.hasCapacity():
		case ready:
			out = append(out, b)
		default:
			tripped = append(tripped, b)
		}
	}
	if !anyReady {
		return tripped
	}
	return out
}

// serving returns the backends whose capacity counts: UP and not tripped, or
// all that are UP if every one has tripped (as in AvailableFor).
func (p *BackendPool) serving() []*Backend {
	var up, ready []*Backend
	for _, b := range p.All() {
		if b.Status() != StatusUp {
			continue
		}
		up = append(up, b)
		if b.breaker.ready() {
			ready = append(ready, b)
		}
	}
	if len(ready) > 0 {
		return ready
	}
	return up
}

// All returns a snapshot of the current backends, safe to range over while
// Sync runs concurrently.
func (p *BackendPool) All() []*Backend {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return slices.Clone(p.backends)
}

// Backend roles for prefill/decode disaggregation.
const (
	RolePrefill = "prefill"
	RoleDecode  = "decode"
)

// LocalConcurrency is TotalConcurrency minus what other replicas already hold:
// this replica's share of the remaining capacity, used as its admission-gate
// limit so priority queueing engages when the CLUSTER is full. Never below 1
// while capacity is finite (0 would mean "unlimited" to the gate).
func (p *BackendPool) LocalConcurrency() int {
	total := p.TotalConcurrency()
	if total == 0 {
		return 0
	}
	var remote int64
	for _, b := range p.serving() {
		remote += b.RemoteInflight()
	}
	return max(total-int(remote), 1)
}

// TotalConcurrency returns the combined concurrency of all UP backends — the sum
// of each one's effective limit. This is the system's true total capacity and is
// what the admission gate uses as its global limit, so the gate engages for
// priority ordering exactly when every backend is full. If any UP backend is
// unlimited (effective limit 0), the total is unlimited and 0 is returned.
func (p *BackendPool) TotalConcurrency() int {
	total := 0
	for _, b := range p.serving() {
		limit := b.effectiveConcurrent()
		if limit <= 0 {
			return 0 // an unlimited backend makes the whole system unlimited
		}
		total += limit
	}
	return total
}
