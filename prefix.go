package main

import (
	"encoding/json"
	"hash/fnv"
	"math"
)

// Prefix-cache-aware routing.
//
// Inference engines (vLLM automatic prefix caching, SGLang RadixAttention,
// llama.cpp/Ollama slot reuse) keep the KV cache of recently seen prompts. A
// request whose prompt starts with text the backend has already processed skips
// that part of prefill, so time-to-first-token drops sharply. But the cache is
// per-backend: spray requests sharing a system prompt (or a chat history)
// round-robin across N backends and each backend recomputes the same prefix.
//
// LoxyRouter therefore fingerprints the first PrefixBytes of the prompt and
// maps that fingerprint to a backend with rendezvous (highest-random-weight)
// hashing. It is stateless, needs no client header, and when a backend leaves
// the pool only the prefixes that lived on it move.
//
// Pure hashing would pile every request sharing one hot system prompt onto a
// single GPU, so the choice is bounded: if the hashed backend is carrying more
// than MaxLoadSkew requests beyond the least-loaded eligible backend, the
// request falls through to the normal latency score. Cache hits are worth a lot,
// but not an unbounded queue.

// PrefixConfig tunes prefix-cache-aware routing.
type PrefixConfig struct {
	// Disabled turns prefix routing off (it is on by default).
	Disabled bool `yaml:"disabled"`
	// Bytes is how much of the prompt (system prompt + messages, in order) is
	// fingerprinted. Long enough to cover a typical system prompt, short enough
	// that different users sharing that prompt still land together. 0 = default.
	Bytes int `yaml:"bytes"`
	// MaxLoadSkew is how many more in-flight/queued requests the hashed backend
	// may carry than the least-loaded eligible backend before we give up the
	// cache hit and route by load instead. 0 = default.
	MaxLoadSkew int `yaml:"max_load_skew"`
}

const (
	defaultPrefixBytes       = 1024
	defaultPrefixMaxLoadSkew = 4
)

func (c PrefixConfig) bytes() int {
	if c.Bytes <= 0 {
		return defaultPrefixBytes
	}
	return c.Bytes
}

func (c PrefixConfig) maxLoadSkew() int64 {
	if c.MaxLoadSkew <= 0 {
		return defaultPrefixMaxLoadSkew
	}
	return int64(c.MaxLoadSkew)
}

// promptPayload holds the prompt-bearing fields of the request bodies we proxy:
// OpenAI chat (messages), OpenAI completions (prompt), Ollama chat (messages)
// and Ollama generate (system + prompt). Content is kept raw: we only hash it,
// so string vs. multi-part content needs no interpretation.
type promptPayload struct {
	Model string `json:"model"`
	// Answer budget, for fair-queuing cost; vLLM accepts both names.
	MaxTokens           int             `json:"max_tokens"`
	MaxCompletionTokens int             `json:"max_completion_tokens"`
	System              json.RawMessage `json:"system"`
	Prompt              json.RawMessage `json:"prompt"`
	Messages            []struct {
		Role    string          `json:"role"`
		Content json.RawMessage `json:"content"`
	} `json:"messages"`
}

// prefixKey fingerprints the first n bytes of the request's prompt, model
// included (the same text on two models shares no cache). Returns 0 when the
// body carries no prompt, which disables prefix routing for that request.
func prefixKey(p promptPayload, model string, n int) uint64 {
	if n <= 0 {
		return 0
	}
	buf := make([]byte, 0, n)
	add := func(b []byte) bool {
		room := n - len(buf)
		if room <= 0 {
			return false
		}
		if len(b) > room {
			b = b[:room]
		}
		buf = append(buf, b...)
		return len(buf) < n
	}

	hasPrompt := false
	if len(p.System) > 0 {
		hasPrompt = true
		add(p.System)
		add([]byte{0})
	}
	for _, m := range p.Messages {
		hasPrompt = true
		if !add([]byte(m.Role)) || !add([]byte{0}) || !add(m.Content) || !add([]byte{0}) {
			break
		}
	}
	if len(p.Prompt) > 0 && string(p.Prompt) != "null" {
		hasPrompt = true
		add(p.Prompt)
	}
	if !hasPrompt {
		return 0
	}

	h := fnv.New64a()
	h.Write([]byte(model))
	h.Write([]byte{0})
	h.Write(buf)
	k := h.Sum64()
	if k == 0 {
		k = 1 // 0 means "no key"
	}
	return k
}

// rendezvousWeight is the highest-random-weight score of backend name for key.
func rendezvousWeight(key uint64, name string) uint64 {
	h := fnv.New64a()
	var kb [8]byte
	for i := 0; i < 8; i++ {
		kb[i] = byte(key >> (8 * i))
	}
	h.Write(kb[:])
	h.Write([]byte(name))
	// fnv's low bits mix poorly for short inputs; finalize with splitmix64.
	return splitmix64(h.Sum64())
}

// splitmix64 is the SplitMix64 finalizer: spreads every input bit over the output.
func splitmix64(x uint64) uint64 {
	x ^= x >> 30
	x *= 0xbf58476d1ce4e5b9
	x ^= x >> 27
	x *= 0x94d049bb133111eb
	x ^= x >> 31
	return x
}

// prefixPick returns the backend that owns req's prompt prefix, or nil to fall
// through to load-based scoring. Only warm, VRAM/KV-safe backends are eligible:
// a cold backend holds no cache, and a saturated one would evict it anyway.
func (s *Scheduler) prefixPick(req clientRequest, model string, candidates []*Backend) *Backend {
	if s.prefix.Disabled || req.prefixKey == 0 {
		return nil
	}
	var owner *Backend
	var ownerW uint64
	minLoad := int64(math.MaxInt64)
	for _, b := range candidates {
		if !s.isWarm(b, model) || !s.isSafe(b) {
			continue
		}
		if l := s.load(b); l < minLoad {
			minLoad = l
		}
		if w := rendezvousWeight(req.prefixKey, b.Name); owner == nil || w > ownerW {
			owner, ownerW = b, w
		}
	}
	if owner == nil {
		return nil
	}
	if s.load(owner) > minLoad+s.prefix.maxLoadSkew() {
		return nil // owner is hot; a cache miss beats a long queue
	}
	return owner
}
