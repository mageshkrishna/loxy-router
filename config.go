package main

import "time"

// Config is the top-level YAML configuration.
type Config struct {
	Listen   string          `yaml:"listen"`
	Backends []BackendConfig `yaml:"backends"`

	// APIKeys, when non-empty, requires every proxy/status request to present
	// a matching "Authorization: Bearer <key>". Empty means auth is disabled.
	// This guards the INBOUND door (client → scheduler).
	APIKeys []string `yaml:"api_keys"`

	// BackendAPIKey is the default credential the scheduler presents to EACH
	// backend (OUTBOUND door: scheduler → backend). A backend that sets its own
	// api_key overrides this. When set for a backend, the scheduler strips the
	// client's Authorization and sends this key instead, so client credentials
	// never leak downstream. Empty leaves backend requests unauthenticated
	// (correct for default Ollama, which has no auth).
	BackendAPIKey string `yaml:"backend_api_key"`

	// Queue sets per-priority queue-length limits used by admission control.
	Queue QueueConfig `yaml:"queue"`

	// Prefix tunes prefix-cache-aware routing (on by default).
	Prefix PrefixConfig `yaml:"prefix_routing"`

	// Timeouts bound the network deadlines that protect against hung connections.
	Timeouts TimeoutConfig `yaml:"timeouts"`

	// EPP runs LoxyRouter as a Kubernetes Gateway API Inference Extension
	// endpoint picker, next to (not instead of) the HTTP proxy. See epp.go.
	EPP EPPConfig `yaml:"endpoint_picker"`

	// Discovery finds model-server pods at runtime instead of (or as well as)
	// listing them under backends. See discovery.go.
	Discovery DiscoveryConfig `yaml:"discovery"`

	// State picks where routing state lives: in memory (one replica) or in
	// Redis (many replicas). See cluster.go.
	State StateConfig `yaml:"state"`

	// Polling tunes how often backends are health-checked and scraped.
	Polling PollingConfig `yaml:"polling"`

	// Tenants sets fair sharing of admission slots between tenants.
	Tenants TenantConfig `yaml:"tenants"`

	// LoRARouting tunes LoRA-adapter-aware routing (on by default).
	LoRARouting struct {
		Disabled bool `yaml:"disabled"`
	} `yaml:"lora_routing"`

	// KVEvents enables exact KV-cache routing from vLLM cache events.
	KVEvents KVEventsConfig `yaml:"kv_events"`
}

// PollingConfig: every replica checks every backend, so with many replicas
// and many pods you may want to poll less often. Zero selects the default.
type PollingConfig struct {
	HealthMs int `yaml:"health_ms"` // default 5000
	ScrapeMs int `yaml:"scrape_ms"` // default 2000
}

func (c PollingConfig) health() time.Duration {
	if c.HealthMs > 0 {
		return time.Duration(c.HealthMs) * time.Millisecond
	}
	return 5 * time.Second
}

func (c PollingConfig) scrape() time.Duration {
	if c.ScrapeMs > 0 {
		return time.Duration(c.ScrapeMs) * time.Millisecond
	}
	return 2 * time.Second
}

// TimeoutConfig tunes the deadlines that catch a dead or wedged backend without
// truncating legitimate long-running LLM responses. Zero in any field selects
// the default.
type TimeoutConfig struct {
	// ResponseHeaderSecs bounds how long to wait for a backend to send response
	// headers after the request is written. It must comfortably exceed a cold
	// model load (~25s) yet still catch a backend gone silent. It does NOT limit
	// streaming once headers arrive, so token streams may run for minutes. A
	// non-streaming request that computes for longer than this before sending
	// any headers will be cut off; raise it if you serve those.
	ResponseHeaderSecs int `yaml:"response_header_secs"`

	// StreamIdleSecs is the longest a backend may stay silent in the middle of a
	// response before it is given up on. It is not a limit on total length. The
	// wait for the first token counts when the engine sends headers early, so
	// keep it above your worst queueing time. Negative disables it.
	StreamIdleSecs int `yaml:"stream_idle_secs"`

	// ShutdownSecs bounds how long graceful shutdown waits for in-flight requests
	// to drain before forcing exit.
	ShutdownSecs int `yaml:"shutdown_secs"`
}

const (
	defaultResponseHeaderSecs = 120
	defaultShutdownSecs       = 30
	defaultQueueWaitSecs      = 300
)

// responseHeaderTimeout is the backend response-header deadline, with the default
// applied when unset.
func (c Config) responseHeaderTimeout() time.Duration {
	s := c.Timeouts.ResponseHeaderSecs
	if s <= 0 {
		s = defaultResponseHeaderSecs
	}
	return time.Duration(s) * time.Second
}

// streamIdleTimeout is the longest silence allowed inside a response; 0 = no limit.
func (c Config) streamIdleTimeout() time.Duration {
	switch s := c.Timeouts.StreamIdleSecs; {
	case s < 0:
		return 0
	case s == 0:
		return defaultStreamIdle
	default:
		return time.Duration(s) * time.Second
	}
}

// shutdownTimeout is the graceful-drain deadline, with the default applied when unset.
func (c Config) shutdownTimeout() time.Duration {
	s := c.Timeouts.ShutdownSecs
	if s <= 0 {
		s = defaultShutdownSecs
	}
	return time.Duration(s) * time.Second
}

// QueueConfig bounds how many requests may wait per priority tier before new
// arrivals of that tier are rejected. The gate (and thus these limits) engages
// automatically whenever every backend has a finite concurrency cap.
type QueueConfig struct {
	Interactive int `yaml:"interactive"`
	Batch       int `yaml:"batch"`
	Background  int `yaml:"background"`

	// MaxWaitSecs is how long a request may queue before it is turned away with
	// a 429. Default 300; negative means no limit.
	MaxWaitSecs int `yaml:"max_wait_secs"`
}

// maxWait is the queueing limit; 0 = none.
func (c QueueConfig) maxWait() time.Duration {
	switch s := c.MaxWaitSecs; {
	case s < 0:
		return 0
	case s == 0:
		return defaultQueueWaitSecs * time.Second
	default:
		return time.Duration(s) * time.Second
	}
}

type BackendConfig struct {
	Name          string   `yaml:"name"`
	URL           string   `yaml:"url"`
	Models        []string `yaml:"models"`
	Type          string   `yaml:"type"`           // "ollama" (default) or "vllm"
	VRAMTotalMB   int64    `yaml:"vram_total_mb"`  // optional: total GPU VRAM in MB, enables VRAM guard for Ollama
	MaxConcurrent int      `yaml:"max_concurrent"` // optional: hard concurrency cap for this backend; 0 = auto-compute from VRAM
	APIKey        string   `yaml:"api_key"`        // optional: credential sent to this backend; overrides backend_api_key; "" = inherit global

	// KVEventsEndpoint is where this backend publishes KV cache events, e.g.
	// tcp://10.0.0.5:5557. Default: the backend's host on kv_events.port.
	KVEventsEndpoint string `yaml:"kv_events_endpoint"`

	// Role splits prefill from decode (vLLM disaggregated serving):
	// "prefill" backends only compute prompts' KV cache, "decode" backends
	// generate from KV cache transferred to them, "" serves whole requests.
	Role string `yaml:"role"`
}

// queueLimits returns the per-priority limits, applying sensible defaults for any
// tier left unset. The gate engages on its own once every backend is capped.
func (c Config) queueLimits() [numPriorities]int {
	q := c.Queue
	if q.Interactive == 0 {
		q.Interactive = 50
	}
	if q.Batch == 0 {
		q.Batch = 200
	}
	if q.Background == 0 {
		q.Background = 100
	}
	var limits [numPriorities]int
	limits[PriorityInteractive] = q.Interactive
	limits[PriorityBatch] = q.Batch
	limits[PriorityBackground] = q.Background
	return limits
}
