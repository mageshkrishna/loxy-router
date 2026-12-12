package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func chatBody(system, user string) string {
	return fmt.Sprintf(`{"model":"qwen","messages":[{"role":"system","content":%q},{"role":"user","content":%q}]}`, system, user)
}

func keyOf(t *testing.T, body string, n int) uint64 {
	t.Helper()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req, _, err := classify(r, n)
	if err != nil {
		t.Fatal(err)
	}
	return req.prefixKey
}

func TestPrefixKey(t *testing.T) {
	sys := strings.Repeat("You are a careful support agent. ", 60) // ~2 KB system prompt

	a := keyOf(t, chatBody(sys, "reset my password"), 1024)
	b := keyOf(t, chatBody(sys, "where is my invoice"), 1024)
	if a == 0 || a != b {
		t.Fatalf("requests sharing a long system prompt must share a key: %x vs %x", a, b)
	}

	c := keyOf(t, chatBody("You are a pirate.", "reset my password"), 1024)
	if c == a {
		t.Fatal("different system prompts must not share a key")
	}

	// Short prompts: the whole prompt fits in the window, so different users differ.
	d := keyOf(t, chatBody("short", "hi"), 1024)
	e := keyOf(t, chatBody("short", "bye"), 1024)
	if d == e {
		t.Fatal("short prompts that differ must get different keys")
	}

	// Same text on another model shares no KV cache.
	other := strings.Replace(chatBody(sys, "x"), `"qwen"`, `"llama3.2"`, 1)
	if keyOf(t, other, 1024) == a {
		t.Fatal("the model must be part of the key")
	}

	// Ollama /api/generate shape and OpenAI completions shape both yield keys.
	if keyOf(t, `{"model":"qwen","system":"s","prompt":"p"}`, 1024) == 0 {
		t.Fatal("generate body must produce a key")
	}
	if keyOf(t, `{"model":"qwen","prompt":["p1","p2"]}`, 1024) == 0 {
		t.Fatal("completions body with a prompt array must produce a key")
	}

	// No prompt, or fingerprinting disabled → no key.
	if keyOf(t, `{"model":"qwen"}`, 1024) != 0 {
		t.Fatal("body without a prompt must have no key")
	}
	if keyOf(t, chatBody(sys, "x"), 0) != 0 {
		t.Fatal("prefixBytes=0 must disable the key")
	}
}

func prefixFixture(names ...string) (*Scheduler, *StateStore, []*Backend) {
	store := NewStateStore()
	var bs []*Backend
	for _, n := range names {
		store.Set(n, BackendState{ModelStatus: ModelWarm, LoadedModels: []string{"qwen:latest"}})
		bs = append(bs, &Backend{Name: n, Type: "ollama"})
	}
	return NewScheduler(nil, store, nil), store, bs
}

func TestPrefixPickSticky(t *testing.T) {
	s, _, bs := prefixFixture("a", "b", "c", "d")
	req := clientRequest{model: "qwen:latest", prefixKey: 0xfeed}
	first := s.prefixPick(req, req.model, bs)
	if first == nil {
		t.Fatal("expected a prefix owner")
	}
	for i := 0; i < 20; i++ {
		if got := s.prefixPick(req, req.model, bs); got != first {
			t.Fatalf("same prefix moved from %s to %s", first.Name, got.Name)
		}
	}
}

func TestPrefixPickSpreadsKeys(t *testing.T) {
	s, _, bs := prefixFixture("a", "b", "c", "d")
	counts := map[string]int{}
	for k := uint64(1); k <= 4000; k++ {
		req := clientRequest{model: "qwen:latest", prefixKey: k * 0x9e3779b97f4a7c15}
		counts[s.prefixPick(req, req.model, bs).Name]++
	}
	for _, b := range bs {
		if c := counts[b.Name]; c < 800 || c > 1200 {
			t.Fatalf("distinct prefixes should spread evenly, got %v", counts)
		}
	}
}

func TestPrefixPickMinimalMovement(t *testing.T) {
	s, _, bs := prefixFixture("a", "b", "c", "d")
	moved := 0
	const n = 2000
	for k := uint64(1); k <= n; k++ {
		req := clientRequest{model: "qwen:latest", prefixKey: k * 0x9e3779b97f4a7c15}
		before := s.prefixPick(req, req.model, bs)
		after := s.prefixPick(req, req.model, bs[:3]) // "d" leaves the pool
		if before.Name != "d" && after != before {
			moved++
		}
	}
	if moved != 0 {
		t.Fatalf("removing one backend must only move its own prefixes; %d others moved", moved)
	}
}

func TestPrefixPickLoadBound(t *testing.T) {
	s, store, bs := prefixFixture("a", "b")
	req := clientRequest{model: "qwen:latest", prefixKey: 42}
	owner := s.prefixPick(req, req.model, bs)

	st, _ := store.Get(owner.Name)
	st.QueueDepth = defaultPrefixMaxLoadSkew // at the bound: still sticky
	store.Set(owner.Name, st)
	if s.prefixPick(req, req.model, bs) != owner {
		t.Fatal("owner within the load bound must keep the prefix")
	}

	st.QueueDepth = defaultPrefixMaxLoadSkew + 1 // past the bound: fall back to scoring
	store.Set(owner.Name, st)
	if s.prefixPick(req, req.model, bs) != nil {
		t.Fatal("overloaded owner must give up the prefix")
	}
}

func TestPrefixPickSkipsColdAndSaturated(t *testing.T) {
	s, store, bs := prefixFixture("a", "b")
	req := clientRequest{model: "qwen:latest", prefixKey: 7}
	owner := s.prefixPick(req, req.model, bs)
	var other *Backend
	for _, b := range bs {
		if b != owner {
			other = b
		}
	}

	store.Set(owner.Name, BackendState{ModelStatus: ModelWarm, LoadedModels: []string{"qwen:latest"}, VRAMUsedPct: 0.95})
	if got := s.prefixPick(req, req.model, bs); got != other {
		t.Fatalf("KV/VRAM-saturated owner must be skipped; got %v", got)
	}

	store.Set(owner.Name, BackendState{ModelStatus: ModelCold})
	if got := s.prefixPick(req, req.model, bs); got != other {
		t.Fatalf("cold owner holds no cache and must be skipped; got %v", got)
	}
}

func TestPrefixPickDisabled(t *testing.T) {
	s, _, bs := prefixFixture("a", "b")
	s.SetPrefixConfig(PrefixConfig{Disabled: true})
	if s.prefixPick(clientRequest{model: "qwen:latest", prefixKey: 9}, "qwen:latest", bs) != nil {
		t.Fatal("disabled prefix routing must not pick")
	}
	if s.prefixBytes() != 0 {
		t.Fatal("disabled prefix routing must not fingerprint")
	}
}

// TestProxyPrefixRouting drives the full proxy: requests that share a system
// prompt must all land on one backend (the one holding that prefix's KV cache),
// and the decision must be counted as a prefix route.
func TestProxyPrefixRouting(t *testing.T) {
	names := []string{"g0", "g1", "g2"}
	hits := map[string]map[string]int{} // system prompt → backend → count
	var mu sync.Mutex
	var cfgs []BackendConfig
	for _, n := range names {
		n := n
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var p promptPayload
			_ = json.NewDecoder(r.Body).Decode(&p)
			var sys string
			_ = json.Unmarshal(p.Messages[0].Content, &sys)
			mu.Lock()
			if hits[sys] == nil {
				hits[sys] = map[string]int{}
			}
			hits[sys][n]++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"response":"ok","done":true,"eval_count":3,"eval_duration":3000000}`)
		}))
		defer srv.Close()
		cfgs = append(cfgs, BackendConfig{Name: n, URL: srv.URL, MaxConcurrent: 8})
	}

	pool := NewBackendPool(cfgs, "")
	store := NewStateStore()
	for _, b := range pool.All() {
		b.setStatus(StatusUp)
		store.Set(b.Name, BackendState{ModelStatus: ModelWarm, LoadedModels: []string{"qwen:latest"}})
	}
	sched := NewScheduler(pool, store, nil)
	metrics := NewMetrics()
	gate := NewGate(0, [numPriorities]int{100, 100, 100})
	gate.SetLimitFunc(pool.TotalConcurrency)
	proxy := NewProxy(sched, gate, metrics, 5*time.Second)

	const perPrompt = 15
	prompts := []string{"You are agent A. " + strings.Repeat("rules ", 100), "You are agent B.", "You are agent C."}
	for i := 0; i < perPrompt; i++ {
		for _, sys := range prompts {
			body := chatBody(sys, "") // same user turn → identical prefix per agent
			rec := httptest.NewRecorder()
			proxy.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
			if rec.Code != http.StatusOK {
				t.Fatalf("status %d", rec.Code)
			}
		}
	}

	for _, sys := range prompts {
		if len(hits[sys]) != 1 {
			t.Fatalf("prompt %.20q was spread over %v; want one backend", sys, hits[sys])
		}
	}
	if got := metrics.routeSnapshot()[RoutePrefix]; got != int64(perPrompt*len(prompts)) {
		t.Fatalf("prefix route count = %d, want %d", got, perPrompt*len(prompts))
	}
}
