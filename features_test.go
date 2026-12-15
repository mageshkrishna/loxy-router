package main

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-zeromq/zmq4"
	"github.com/vmihailenco/msgpack/v5"
)

// ── exact KV routing: index ──────────────────────────────────────────────────

func toks(from, n int) []uint32 {
	out := make([]uint32, n)
	for i := range out {
		out[i] = uint32(from + i)
	}
	return out
}

func TestKVIndexMatchFollowsChain(t *testing.T) {
	x := NewKVIndex()
	prompt := toks(100, 12) // 3 blocks of 4
	// Pod a caches blocks 0-1 in one event, then block 2 in a later event
	// whose parent is block 1 (how vLLM reports a growing prompt).
	x.Stored("a", kvEvent{hashes: []string{"h0", "h1"}, tokens: prompt[:8], blockSize: 4})
	x.Stored("a", kvEvent{hashes: []string{"h2"}, parent: "h1", tokens: prompt[8:12], blockSize: 4})
	// Pod b holds only the first block.
	x.Stored("b", kvEvent{hashes: []string{"k0"}, tokens: prompt[:4], blockSize: 4})

	m := x.Match(append(prompt, 7, 7), "", []string{"a", "b", "c"})
	if m["a"] != 12 || m["b"] != 4 || m["c"] != 0 {
		t.Fatalf("match = %v, want a=12 b=4 c=0", m)
	}

	// A different prompt sharing only block 0.
	other := append(append([]uint32{}, prompt[:4]...), toks(900, 8)...)
	if m := x.Match(other, "", []string{"a", "b"}); m["a"] != 4 || m["b"] != 4 {
		t.Fatalf("shared first block: %v", m)
	}

	// Evicting a's middle block cuts its match there: prefix caching only
	// helps up to the first missing block.
	x.Removed("a", []string{"h1"}, "")
	if m := x.Match(prompt, "", []string{"a"}); m["a"] != 4 {
		t.Fatalf("after eviction a matches %d tokens, want 4", m["a"])
	}

	x.Clear("a")
	if x.Reporting("a") || x.Size()["a"] != 0 {
		t.Fatal("Clear should forget the pod")
	}
}

func TestKVIndexLoRAAndOrphans(t *testing.T) {
	x := NewKVIndex()
	p := toks(1, 8)
	x.Stored("a", kvEvent{hashes: []string{"x0", "x1"}, tokens: p, blockSize: 4, lora: "sql-adapter"})
	if m := x.Match(p, "", []string{"a"}); m["a"] != 0 {
		t.Fatal("base-model request must not match adapter blocks")
	}
	if m := x.Match(p, "sql-adapter", []string{"a"}); m["a"] != 8 {
		t.Fatalf("adapter request should match, got %d", m["a"])
	}
	// A block whose parent we never saw (stored before we subscribed) can't be
	// placed in the chain and is ignored rather than guessed.
	x.Stored("b", kvEvent{hashes: []string{"y2"}, parent: "unknown-parent", tokens: toks(50, 4), blockSize: 4})
	if x.Size()["b"] != 0 {
		t.Fatal("orphan block was indexed")
	}
}

func TestKVIndexObserveSeq(t *testing.T) {
	x := NewKVIndex()
	for _, tc := range []struct {
		seq, missed uint64
		restarted   bool
	}{{5, 0, false}, {6, 0, false}, {9, 2, false}, {9, 0, true}, {0, 0, true}, {1, 0, false}} {
		if m, r := x.observeSeq("a", tc.seq); m != tc.missed || r != tc.restarted {
			t.Fatalf("seq %d: missed=%d restarted=%v, want %d %v", tc.seq, m, r, tc.missed, tc.restarted)
		}
	}
}

// ── exact KV routing: wire format ────────────────────────────────────────────

func TestDecodeKVBatchBothEncodings(t *testing.T) {
	// Positional arrays (llm-d simulator default, older vLLM).
	arr, _ := msgpack.Marshal([]any{
		1.5,
		[]any{
			[]any{"BlockStored", []any{uint64(11), uint64(12)}, uint64(0), []any{1, 2, 3, 4, 5, 6, 7, 8}, 4, nil, "GPU", nil},
			[]any{"BlockRemoved", []any{uint64(11)}, "GPU"},
			[]any{"AllBlocksCleared"},
		},
	})
	evs, err := decodeKVBatch(arr)
	if err != nil || len(evs) != 3 {
		t.Fatalf("array: %v %v", evs, err)
	}
	if evs[0].kind != "BlockStored" || evs[0].parent != "" || len(evs[0].hashes) != 2 || evs[0].blockSize != 4 || len(evs[0].tokens) != 8 {
		t.Fatalf("array BlockStored: %+v", evs[0])
	}
	if evs[1].kind != "BlockRemoved" || evs[1].hashes[0] != evs[0].hashes[0] {
		t.Fatalf("array BlockRemoved: %+v", evs[1])
	}

	// Maps tagged with "type" (newer vLLM), bytes hashes, LoRA name.
	mp, _ := msgpack.Marshal([]any{
		2.0,
		[]any{map[string]any{
			"type": "BlockStored", "block_hashes": []any{[]byte{1, 2}}, "parent_block_hash": []byte{9},
			"token_ids": []any{1, 2, 3, 4}, "block_size": 4, "lora_name": "fin", "lora_id": 1,
		}},
		0,
	})
	evs, err = decodeKVBatch(mp)
	if err != nil || len(evs) != 1 {
		t.Fatalf("map: %v %v", evs, err)
	}
	if e := evs[0]; e.hashes[0] != "b0102" || e.parent != "b09" || e.lora != "fin" || e.blockSize != 4 {
		t.Fatalf("map BlockStored: %+v", e)
	}
}

// End to end over a real ZMQ socket: a publisher shaped like vLLM's
// (topic, 8-byte seq, msgpack batch) feeds the index.
func TestKVEventsOverZMQ(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	pub := zmq4.NewPub(ctx)
	defer pub.Close()
	ep := "tcp://127.0.0.1:" + freePort(t)
	if err := pub.Listen(ep); err != nil {
		t.Fatal(err)
	}

	pool := NewBackendPool([]BackendConfig{{Name: "v1", URL: "http://127.0.0.1:1", Type: "vllm", KVEventsEndpoint: ep}}, "")
	idx := NewKVIndex()
	go NewKVEvents(KVEventsConfig{Enabled: true}, pool, idx).Run(ctx)

	prompt := toks(10, 8)
	batch, _ := msgpack.Marshal([]any{1.0, []any{
		[]any{"BlockStored", []any{uint64(1), uint64(2)}, uint64(0), prompt, 4, nil, "GPU", nil},
	}})
	var n uint64
	// The subscriber connects asynchronously; PUB drops messages sent before
	// it joins, so keep publishing (as vLLM does) until the index fills.
	eventually(t, "index filled from ZMQ", func() bool {
		seq := make([]byte, 8) // the socket keeps the frame; never reuse it
		binary.BigEndian.PutUint64(seq, n)
		n++
		_ = pub.Send(zmq4.NewMsgFrom([]byte("kv@v1"), seq, batch))
		return idx.Match(prompt, "", []string{"v1"})["v1"] == 8
	})
}

// ── exact KV routing: scheduler ──────────────────────────────────────────────

// tokenizeServer answers /tokenize by mapping each byte of the last message
// to a token, which is deterministic and enough for routing tests.
func tokenizeServer(t *testing.T, calls *atomic.Int64) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/tokenize" {
			http.NotFound(w, r)
			return
		}
		calls.Add(1)
		var in struct {
			Messages []struct{ Content string } `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&in)
		var ids []uint32
		for _, m := range in.Messages {
			for _, c := range []byte(m.Content) {
				ids = append(ids, uint32(c))
			}
		}
		json.NewEncoder(w).Encode(map[string]any{"tokens": ids, "count": len(ids)})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func kvFixture(t *testing.T, names ...string) (*Scheduler, *KVIndex, []*Backend, *atomic.Int64) {
	var calls atomic.Int64
	srv := tokenizeServer(t, &calls)
	var cfgs []BackendConfig
	for _, n := range names {
		cfgs = append(cfgs, BackendConfig{Name: n, URL: srv.URL, Type: "vllm", Models: []string{"m"}})
	}
	pool := NewBackendPool(cfgs, "")
	store := NewStateStore()
	for _, b := range pool.All() {
		b.setStatus(StatusUp)
		store.Set(b.Name, BackendState{ModelStatus: ModelWarm, LoadedModels: []string{"m"}})
	}
	s := NewScheduler(pool, store, nil)
	s.SetPrefixConfig(PrefixConfig{})
	idx := NewKVIndex()
	s.SetKVIndex(idx, NewTokenizer(time.Second))
	return s, idx, pool.All(), &calls
}

func asTok(s string) []uint32 {
	var out []uint32
	for _, c := range []byte(s) {
		out = append(out, uint32(c))
	}
	return out
}

func TestKVPickRoutesToHolder(t *testing.T) {
	s, idx, bs, calls := kvFixture(t, "a", "b", "c")
	text := strings.Repeat("You are a careful SQL assistant. ", 4)
	body := fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":%q}]}`, text)
	req := classifyParts("", "", []byte(body), 512)

	// Every pod reports events; each holds something unrelated.
	for _, b := range bs {
		idx.Stored(b.Name, kvEvent{hashes: []string{"z" + b.Name}, tokens: toks(5000, 16), blockSize: 16})
	}
	// Whatever the hash would say, the pod that really holds the prompt wins.
	want := bs[0]
	if h := s.prefixPick(req, "m", bs); h == bs[0] {
		want = bs[1] // make sure we're not agreeing with the hash by luck
	}
	idx.Stored(want.Name, kvEvent{hashes: []string{"p0", "p1"}, tokens: asTok(text)[:32], blockSize: 16})

	got, reason, err := s.PickWithReason(req, nil)
	if err != nil || got != want || reason != RouteKVCache {
		t.Fatalf("got %v/%s/%v, want %s/kvcache", got, reason, err, want.Name)
	}
	// The tokenization is cached.
	s.PickWithReason(req, nil)
	if calls.Load() != 1 {
		t.Fatalf("tokenize called %d times, want 1", calls.Load())
	}

	// Evicted everywhere: every pod reports and none holds it, so this is
	// a load decision, not a hash guess.
	idx.Removed(want.Name, []string{"p0", "p1"}, "")
	if _, reason, _ := s.PickWithReason(req, nil); reason != RouteScore {
		t.Fatalf("after eviction reason = %s, want score", reason)
	}
}

func TestKVPickFallsBackToHash(t *testing.T) {
	s, _, _, _ := kvFixture(t, "a", "b")
	body := `{"model":"m","messages":[{"role":"user","content":"` + strings.Repeat("hello ", 60) + `"}]}`
	req := classifyParts("", "", []byte(body), 256)
	// No pod reports events yet: prefix hashing still works.
	if _, reason, _ := s.PickWithReason(req, nil); reason != RoutePrefix {
		t.Fatalf("reason = %s, want prefix", reason)
	}
}

func TestTokenizeBody(t *testing.T) {
	req, direct, err := tokenizeBody([]byte(`{"model":"m","prompt":[1,2,3]}`))
	if err != nil || req != nil || len(direct) != 3 {
		t.Fatalf("token-ID prompt: %s %v %v", req, direct, err)
	}
	req, _, err = tokenizeBody([]byte(`{"model":"m","messages":[{"role":"user","content":"hi"}],"temperature":0}`))
	if err != nil || !strings.Contains(string(req), `"add_generation_prompt":true`) || strings.Contains(string(req), "temperature") {
		t.Fatalf("chat: %s %v", req, err)
	}
	if _, _, err := tokenizeBody([]byte(`{"model":"m"}`)); err == nil {
		t.Fatal("no prompt should be an error")
	}
}

// ── LoRA ─────────────────────────────────────────────────────────────────────

func TestParsePromLabels(t *testing.T) {
	line := `vllm:lora_requests_info{max_lora="2",running_lora_adapters="sql, fin",waiting_lora_adapters=""} 1.7e9`
	v, l, ok := parsePromLabels(line)
	if !ok || v != 1.7e9 || l["max_lora"] != "2" || l["running_lora_adapters"] != "sql, fin" || l["waiting_lora_adapters"] != "" {
		t.Fatalf("got %v %v %v", v, l, ok)
	}
}

func TestScrapeVLLMLoRA(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/metrics":
			io.WriteString(w, "# HELP x\n"+
				`vllm:lora_requests_info{max_lora="1",running_lora_adapters="old",waiting_lora_adapters=""} 100`+"\n"+
				`vllm:lora_requests_info{max_lora="2",running_lora_adapters="SQL",waiting_lora_adapters="fin"} 200`+"\n"+
				"vllm:num_requests_running 3\n")
		case "/v1/models":
			io.WriteString(w, `{"data":[{"id":"base","parent":null},{"id":"SQL","parent":"base"},{"id":"fin","parent":"base"}]}`)
		}
	}))
	defer srv.Close()
	pool := NewBackendPool([]BackendConfig{{Name: "v", URL: srv.URL, Type: "vllm"}}, "")
	store := NewStateStore()
	NewScraper(pool, store).scrape(pool.All()[0])
	st, _ := store.Get("v")
	// Newest sample wins; only running adapters are loaded ("fin" is waiting
	// for a slot).
	if st.MaxLoRAs != 2 || len(st.ActiveLoRAs) != 1 || st.ActiveLoRAs[0] != normalizeModel("SQL") {
		t.Fatalf("lora state %+v", st)
	}
	if len(st.LoRAAdapters) != 2 || len(st.LoadedModels) != 3 || st.LoadedModels[0] != normalizeModel("base") {
		t.Fatalf("models %+v", st)
	}
}

func TestLoRAAwareScoring(t *testing.T) {
	store := NewStateStore()
	sql := normalizeModel("sql")
	base := BackendState{ModelStatus: ModelWarm, LoadedModels: []string{"base", sql}, LoRAAdapters: []string{sql}, MaxLoRAs: 1}
	active, idle, full := base, base, base
	active.ActiveLoRAs = []string{sql}
	full.ActiveLoRAs = []string{normalizeModel("other")}
	store.Set("active", active)
	store.Set("idle", idle)
	store.Set("full", full)
	s := NewScheduler(nil, store, nil)
	mk := func(n string) *Backend { return &Backend{Name: n, Type: "vllm"} }
	a, i, f := s.score(mk("active"), sql), s.score(mk("idle"), sql), s.score(mk("full"), sql)
	if !(a > i && i > f) {
		t.Fatalf("scores active=%v idle=%v full=%v, want active > free slot > full", a, i, f)
	}
	// The base model pays nothing for adapters.
	if s.score(mk("full"), "base") != s.score(mk("active"), "base") {
		t.Fatal("base model score should ignore adapter state")
	}
}

// The scrape lags; in-flight requests through this router count as loaded at
// once, so a burst for two adapters splits across pods.
func TestLoRALiveTracking(t *testing.T) {
	store := NewStateStore()
	sql, fin := normalizeModel("sql"), normalizeModel("fin")
	st := BackendState{ModelStatus: ModelWarm, LoadedModels: []string{"base", sql, fin}, LoRAAdapters: []string{sql, fin}, MaxLoRAs: 1}
	store.Set("a", st)
	store.Set("b", st)
	s := NewScheduler(nil, store, nil)
	a, b := &Backend{Name: "a", Type: "vllm"}, &Backend{Name: "b", Type: "vllm"}
	done := s.loraBegin(a, sql)
	a.inflight.Add(1) // as Reserve would
	if !(s.score(b, fin) > s.score(a, fin)) {
		t.Fatal("fin should avoid the pod whose only slot sql is using")
	}
	// sql joins a's batch even with one more request there (within skew).
	if got, _ := s.loraFilter(sql, []*Backend{a, b}); len(got) != 1 || got[0] != a {
		t.Fatalf("sql candidates = %v, want [a]", got)
	}
	// fin can't use a (its one slot is taken by sql): b has a free slot.
	if got, _ := s.loraFilter(fin, []*Backend{a, b}); len(got) != 1 || got[0] != b {
		t.Fatalf("fin candidates = %v, want [b]", got)
	}
	// Base-model requests are not filtered.
	if got, n := s.loraFilter("base", []*Backend{a, b}); n || len(got) != 2 {
		t.Fatal("base model should keep all candidates")
	}
	done()
	a.inflight.Add(-1)
	if s.score(a, fin) != s.score(b, fin) {
		t.Fatal("finished request should no longer hold the slot")
	}
	if done := s.loraBegin(a, "base"); done == nil {
		t.Fatal("non-adapter models get a no-op")
	}
}

// ── multi-tenant fairness ────────────────────────────────────────────────────

// serveOrder fills a 1-slot gate, queues the given waiters in order, then
// releases one at a time and returns the tenants in the order served.
func serveOrder(t *testing.T, g *Gate, waiters []struct {
	tenant string
	cost   float64
}) []string {
	t.Helper()
	if !g.AcquireFor(PriorityInteractive, "seed", 1, context.Background()) {
		t.Fatal("seed")
	}
	var mu sync.Mutex
	var order []string
	var wg sync.WaitGroup
	for i, w := range waiters {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if g.AcquireFor(PriorityInteractive, w.tenant, w.cost, context.Background()) {
				mu.Lock()
				order = append(order, w.tenant)
				mu.Unlock()
			}
		}()
		// Queue in a known order.
		eventually(t, "queued", func() bool {
			g.mu.Lock()
			defer g.mu.Unlock()
			return len(g.queues[PriorityInteractive]) == i+1
		})
	}
	release := "seed"
	for i := range waiters {
		g.ReleaseFor(release)
		eventually(t, "served", func() bool { mu.Lock(); defer mu.Unlock(); return len(order) == i+1 })
		mu.Lock()
		release = order[i]
		mu.Unlock()
	}
	g.ReleaseFor(release)
	wg.Wait()
	return order
}

func TestGateFairBetweenTenants(t *testing.T) {
	g := NewGate(1, [numPriorities]int{})
	type w = struct {
		tenant string
		cost   float64
	}
	// A floods 8 requests, then B sends 2. FIFO would serve B last.
	var ws []w
	for i := 0; i < 8; i++ {
		ws = append(ws, w{"A", 100})
	}
	ws = append(ws, w{"B", 100}, w{"B", 100})
	order := serveOrder(t, g, ws)
	firstB := -1
	for i, tn := range order {
		if tn == "B" {
			firstB = i
			break
		}
	}
	if firstB < 0 || firstB > 1 {
		t.Fatalf("B first served at %d (order %v); fair queuing should serve it right away", firstB, order)
	}
}

func TestGateTenantWeights(t *testing.T) {
	g := NewGate(1, [numPriorities]int{})
	g.SetTenants(TenantConfig{Weights: map[string]float64{"gold": 3}})
	type w = struct {
		tenant string
		cost   float64
	}
	var ws []w
	for i := 0; i < 6; i++ {
		ws = append(ws, w{"free", 100})
	}
	for i := 0; i < 6; i++ {
		ws = append(ws, w{"gold", 100})
	}
	order := serveOrder(t, g, ws)
	gold := 0
	for _, tn := range order[:8] {
		if tn == "gold" {
			gold++
		}
	}
	// Weight 3:1 → gold should get about 6 of the first 8 slots.
	if gold < 5 {
		t.Fatalf("gold got %d of the first 8 slots (order %v), want ≈6", gold, order)
	}
}

func TestGateTenantCap(t *testing.T) {
	g := NewGate(3, [numPriorities]int{})
	g.SetTenants(TenantConfig{MaxInflight: map[string]int{"A": 1}})
	bg := context.Background()
	if !g.AcquireFor(PriorityInteractive, "A", 1, bg) {
		t.Fatal("first A")
	}
	got := make(chan string, 2)
	go func() { g.AcquireFor(PriorityInteractive, "A", 1, bg); got <- "A" }()
	time.Sleep(50 * time.Millisecond)
	// A is capped and waits, though slots are free; B goes straight past it.
	if !g.AcquireFor(PriorityInteractive, "B", 1, bg) {
		t.Fatal("B should not wait behind capped A")
	}
	select {
	case <-got:
		t.Fatal("A exceeded its cap")
	case <-time.After(50 * time.Millisecond):
	}
	g.ReleaseFor("A")
	select {
	case <-got:
	case <-time.After(time.Second):
		t.Fatal("A's release should admit the waiting A")
	}
}

func TestEstimateCost(t *testing.T) {
	if c := estimateCost(make([]byte, 400), 0); c != 100+defaultAnswerTokens {
		t.Fatalf("cost %v", c)
	}
	req := classifyParts("", "", []byte(`{"model":"m","max_tokens":1000}`), 0)
	if req.cost < 1000 {
		t.Fatalf("max_tokens ignored: %v", req.cost)
	}
}

// ── prefill/decode disaggregation ────────────────────────────────────────────

type pdServers struct {
	prefill, decode   *httptest.Server
	prefillHits       atomic.Int64
	prefillBody       map[string]any
	decodeBody        map[string]any
	prefillID, decID  string
	failPrefill, noKV bool
	mu                sync.Mutex
}

func newPD(t *testing.T) *pdServers {
	pd := &pdServers{}
	pd.prefill = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pd.prefillHits.Add(1)
		pd.mu.Lock()
		json.NewDecoder(r.Body).Decode(&pd.prefillBody)
		pd.prefillID = r.Header.Get("X-Request-Id")
		fail, noKV := pd.failPrefill, pd.noKV
		pd.mu.Unlock()
		if fail {
			http.Error(w, "boom", 500)
			return
		}
		if noKV {
			io.WriteString(w, `{"choices":[{"message":{"content":"x"}}]}`)
			return
		}
		io.WriteString(w, `{"choices":[{"message":{"content":"x"}}],"kv_transfer_params":{"do_remote_prefill":true,"remote_engine_id":"eng-1","remote_block_ids":[1,2],"remote_host":"10.0.0.1","remote_port":5600}}`)
	}))
	pd.decode = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pd.mu.Lock()
		pd.decodeBody = nil
		json.NewDecoder(r.Body).Decode(&pd.decodeBody)
		pd.decID = r.Header.Get("X-Request-Id")
		pd.mu.Unlock()
		io.WriteString(w, `{"choices":[{"message":{"content":"the answer"}}],"usage":{"completion_tokens":2}}`)
	}))
	t.Cleanup(pd.prefill.Close)
	t.Cleanup(pd.decode.Close)
	return pd
}

func pdProxy(t *testing.T, pd *pdServers) *Proxy {
	pool := NewBackendPool([]BackendConfig{
		{Name: "p", URL: pd.prefill.URL, Type: "vllm", Role: "prefill", Models: []string{"m"}},
		{Name: "d", URL: pd.decode.URL, Type: "vllm", Role: "decode", Models: []string{"m"}},
	}, "")
	store := NewStateStore()
	for _, b := range pool.All() {
		b.setStatus(StatusUp)
		store.Set(b.Name, BackendState{ModelStatus: ModelWarm, LoadedModels: []string{"m"}})
	}
	p := NewProxy(NewScheduler(pool, store, nil), NewGate(0, [numPriorities]int{}), NewMetrics(), 5*time.Second)
	p.disagg = true
	return p
}

func TestPDTwoPhase(t *testing.T) {
	pd := newPD(t)
	p := pdProxy(t, pd)
	body := `{"model":"m","messages":[{"role":"user","content":"hi"}],"max_tokens":50,"stream":true,"stream_options":{"include_usage":true},"min_tokens":5}`
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), "the answer") {
		t.Fatalf("status %d body %s", rec.Code, rec.Body)
	}
	pb, db := pd.prefillBody, pd.decodeBody
	// Phase 1: one token, no streaming, asks vLLM to keep the KV for a remote decode.
	kv, _ := pb["kv_transfer_params"].(map[string]any)
	if pb["max_tokens"] != 1.0 || pb["stream"] != false || kv["do_remote_decode"] != true || pb["stream_options"] != nil || pb["min_tokens"] != nil {
		t.Fatalf("prefill body %v", pb)
	}
	// Phase 2: the client's request unchanged, plus where the KV lives.
	dkv, _ := db["kv_transfer_params"].(map[string]any)
	if db["max_tokens"] != 50.0 || db["stream"] != true || db["min_tokens"] != 5.0 || dkv["remote_engine_id"] != "eng-1" || dkv["transfer_id"] != kv["transfer_id"] {
		t.Fatalf("decode body %v", db)
	}
	if pd.prefillID == "" || pd.prefillID != pd.decID {
		t.Fatalf("request ids differ: %q vs %q", pd.prefillID, pd.decID)
	}
	if p.metrics.routeSnapshot()["pd:disaggregated"] != 1 {
		t.Fatal("metric not counted")
	}
}

func TestPDPrefillFailureServesWhole(t *testing.T) {
	for _, mode := range []string{"error", "no-connector"} {
		pd := newPD(t)
		pd.failPrefill, pd.noKV = mode == "error", mode == "no-connector"
		p := pdProxy(t, pd)
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)))
		if rec.Code != 200 {
			t.Fatalf("%s: status %d", mode, rec.Code)
		}
		if _, has := pd.decodeBody["kv_transfer_params"]; has {
			t.Fatalf("%s: decode got kv params after a failed prefill", mode)
		}
		if p.metrics.routeSnapshot()["pd:prefill_failed"] != 1 {
			t.Fatalf("%s: failure not counted", mode)
		}
	}
}

func TestPDPrefillPoolNeverServesWhole(t *testing.T) {
	pd := newPD(t)
	p := pdProxy(t, pd)
	// /v1/embeddings is not disaggregated, and must not land on the prefill pod.
	for i := 0; i < 5; i++ {
		rec := httptest.NewRecorder()
		p.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/embeddings", strings.NewReader(`{"model":"m","input":"x"}`)))
	}
	if pd.prefillHits.Load() != 0 {
		t.Fatalf("prefill pod served %d whole requests", pd.prefillHits.Load())
	}
}

func TestVLLMKVFullStillRoutes(t *testing.T) {
	store := NewStateStore()
	store.Set("v", BackendState{ModelStatus: ModelWarm, VRAMUsedPct: 0.97})
	store.Set("o", BackendState{ModelStatus: ModelWarm, LoadedModels: []string{"m"}, VRAMUsedPct: 0.97})
	s := NewScheduler(nil, store, nil)
	if b, err := s.pick("m", []*Backend{{Name: "v", Type: "vllm"}}); err != nil || b.Name != "v" {
		t.Fatalf("vLLM with a full KV cache should still get work (it queues): %v %v", b, err)
	}
	if _, err := s.pick("m", []*Backend{{Name: "o", Type: "ollama"}}); err == nil {
		t.Fatal("Ollama past the VRAM guard must still be refused")
	}
}
