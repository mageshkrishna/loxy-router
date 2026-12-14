package main

import (
	"slices"
	"sync"
	"time"
)

type ModelStatus string

const (
	ModelWarm ModelStatus = "warm" // model loaded in VRAM, ready to serve immediately
	ModelCold ModelStatus = "cold" // backend up, model not loaded
)

// BackendState holds the last-known LLM-specific state for one backend.
// Populated by the Scraper goroutine; read by the Scheduler.
type BackendState struct {
	ModelStatus   ModelStatus
	LoadedModels  []string // all models currently resident in VRAM (normalized); Ollama can hold several at once
	VRAMUsedBytes int64
	VRAMUsedPct   float64 // 0.0–1.0; only valid when VRAMTotalMB is configured or backend reports it
	QueueDepth    int     // requests waiting, not yet running
	Inflight      int64   // requests currently running
	LastScraped   time.Time

	// LoRA (vLLM): adapters this backend serves, which of them are active on
	// the GPU right now (running or waiting requests), and how many adapter
	// slots it has (--max-loras). All names normalized.
	LoRAAdapters []string
	ActiveLoRAs  []string
	MaxLoRAs     int
}

func (s BackendState) hasAdapter(model string) bool { return slices.Contains(s.LoRAAdapters, model) }

// loraCostMs is the extra wait to serve adapter model on a backend whose
// loaded adapters are `loaded`: 0 if it's loaded, the load time if a slot is
// free, a swap (wait for a slot to drain, evict an adapter) if all are taken.
func (s BackendState) loraCostMs(model string, loaded []string) float64 {
	if !s.hasAdapter(model) || slices.Contains(loaded, model) {
		return 0
	}
	if s.MaxLoRAs == 0 || len(loaded) < s.MaxLoRAs {
		return loraLoadMs
	}
	return loraSwapMs
}

// Measured adapter costs vary with rank and size; these only need to order
// pods sensibly: active < free slot < full.
const (
	loraLoadMs = 300
	loraSwapMs = 3000
)

// StateStore is a thread-safe map of backend name → BackendState.
type StateStore struct {
	mu     sync.RWMutex
	states map[string]BackendState
}

func NewStateStore() *StateStore {
	return &StateStore{states: make(map[string]BackendState)}
}

func (s *StateStore) Set(name string, state BackendState) {
	s.mu.Lock()
	s.states[name] = state
	s.mu.Unlock()
}

func (s *StateStore) Get(name string) (BackendState, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	st, ok := s.states[name]
	return st, ok
}

func (s *StateStore) All() map[string]BackendState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make(map[string]BackendState, len(s.states))
	for k, v := range s.states {
		out[k] = v
	}
	return out
}
