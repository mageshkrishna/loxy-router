package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/vmihailenco/msgpack/v5"
)

const chatReq = `{"model":"m","messages":[{"role":"user","content":"hi"}]}`

// proxyTo returns a proxy over healthy vLLM backends b1, b2, ... at urls.
func proxyTo(headerTimeout time.Duration, urls ...string) (*Proxy, []*Backend) {
	var cfgs []BackendConfig
	for i, u := range urls {
		cfgs = append(cfgs, BackendConfig{Name: fmt.Sprintf("b%d", i+1), URL: u, Type: "vllm", MaxConcurrent: 4})
	}
	pool := NewBackendPool(cfgs, "")
	for _, b := range pool.All() {
		b.setStatus(StatusUp)
	}
	return NewProxy(NewScheduler(pool, NewStateStore(), nil), NewGate(0, [numPriorities]int{}), NewMetrics(), headerTimeout), pool.All()
}

func serve(t *testing.T, h http.HandlerFunc) string {
	t.Helper()
	s := httptest.NewServer(h)
	t.Cleanup(s.Close)
	return s.URL
}

func okHandler(w http.ResponseWriter, _ *http.Request) { io.WriteString(w, "{}") }

func do(p *Proxy, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body)))
	return rec
}

// variedReq gives each i its own prompt, so prefix routing spreads them.
func variedReq(i int) string {
	return fmt.Sprintf(`{"model":"m","messages":[{"role":"user","content":"prompt %d"}]}`, i)
}

// ── responses that die half-way ──────────────────────────────────────────────

func TestTruncatedResponseIsVisibleToClient(t *testing.T) {
	for _, tc := range []struct{ name, path, contentType, want string }{
		{"openai sse", "/v1/chat/completions", "text/event-stream", `data: {"error":{"message":"` + streamInterrupted},
		{"anthropic sse", "/v1/messages", "text/event-stream", "event: error\n"},
		{"ollama ndjson", "/api/chat", "application/x-ndjson", `{"error":"` + streamInterrupted},
		{"plain json", "/v1/chat/completions", "application/json", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, bs := proxyTo(time.Second, serve(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				io.WriteString(w, "partial")
				w.(http.Flusher).Flush()
				c, _, _ := w.(http.Hijacker).Hijack()
				c.Close()
			}))
			resp, err := http.Post(serve(t, p.ServeHTTP)+tc.path, "application/json", strings.NewReader(chatReq))
			if err != nil {
				t.Fatal(err)
			}
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			if err == nil {
				t.Errorf("cut-off response ended cleanly: %q", body)
			}
			if !strings.HasPrefix(string(body), "partial") || !strings.Contains(string(body), tc.want) {
				t.Errorf("body = %q, want it to contain %q", body, tc.want)
			}
			if n := bs[0].Inflight(); n != 0 {
				t.Errorf("slot leaked: inflight = %d", n)
			}
		})
	}
}

func TestSilentStreamIsCutAndFreesSlot(t *testing.T) {
	stop := make(chan struct{})
	p, bs := proxyTo(time.Second, serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: 1\n\n")
		w.(http.Flusher).Flush()
		<-stop
	}))
	t.Cleanup(func() { close(stop) })
	p.streamIdle = 50 * time.Millisecond
	resp, err := http.Post(serve(t, p.ServeHTTP)+"/v1/chat/completions", "application/json", strings.NewReader(chatReq))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if _, err := io.ReadAll(resp.Body); err == nil {
		t.Error("silent stream ended cleanly")
	}
	if n := bs[0].Inflight(); n != 0 {
		t.Errorf("slot still held: inflight = %d", n)
	}
}

// The limit is on silence, not on total length.
func TestLongButLiveStreamIsNotCut(t *testing.T) {
	p, _ := proxyTo(time.Second, serve(t, func(w http.ResponseWriter, r *http.Request) {
		for range 10 {
			io.WriteString(w, "data: 1\n\n")
			w.(http.Flusher).Flush()
			time.Sleep(60 * time.Millisecond)
		}
	}))
	p.streamIdle = 300 * time.Millisecond // whole stream takes about twice this
	if got := strings.Count(do(p, chatReq).Body.String(), "data: 1"); got != 10 {
		t.Fatalf("got %d of 10 events", got)
	}
}

// ── failing backends ─────────────────────────────────────────────────────────

func TestStalePooledConnectionIsRetried(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { // one answer per connection, then hang up on the next request
				defer c.Close()
				r, err := http.ReadRequest(bufio.NewReader(c))
				if err != nil {
					return
				}
				io.Copy(io.Discard, r.Body)
				io.WriteString(c, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\n{}")
				c.Read(make([]byte, 1))
			}()
		}
	}()
	p, bs := proxyTo(time.Second, "http://"+l.Addr().String())
	for i := range 6 {
		if rec := do(p, chatReq); rec.Code != 200 {
			t.Fatalf("request %d: %d %s", i+1, rec.Code, rec.Body)
		}
	}
	if bs[0].Status() != StatusUp || bs[0].breaker.failures != 0 {
		t.Fatal("stale connections were blamed on the backend")
	}
}

func TestRefusedBackendIsMarkedDown(t *testing.T) {
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	dead := "http://" + l.Addr().String()
	l.Close()
	p, bs := proxyTo(time.Second, dead, serve(t, okHandler))
	for i := 0; bs[0].Status() == StatusUp; i++ {
		if i == 100 {
			t.Fatal("refused backend still up after 100 requests")
		}
		if rec := do(p, variedReq(i)); rec.Code != 200 {
			t.Fatalf("failover broken: %d", rec.Code)
		}
	}
	if bs[0].breaker.failures != 1 {
		t.Fatalf("took %d refusals to mark it down, want 1", bs[0].breaker.failures)
	}
}

func TestHungBackendTripsBreaker(t *testing.T) {
	stop := make(chan struct{})
	var tries atomic.Int64
	p, bs := proxyTo(50*time.Millisecond,
		serve(t, func(w http.ResponseWriter, r *http.Request) { tries.Add(1); <-stop }),
		serve(t, okHandler))
	t.Cleanup(func() { close(stop) })
	for i := range 60 {
		if rec := do(p, variedReq(i)); rec.Code != 200 {
			t.Fatalf("failover broken: %d", rec.Code)
		}
	}
	if n := tries.Load(); n != breakerThreshold {
		t.Fatalf("hung backend tried %d times, want %d", n, breakerThreshold)
	}
	// Its capacity must not count either, or the gate admits requests nobody can take.
	if got := p.sched.pool.TotalConcurrency(); got != bs[1].maxConcurrent {
		t.Fatalf("total concurrency %d, want only the working backend's %d", got, bs[1].maxConcurrent)
	}
}

func TestBreakerFailsOpenWhenAllTripped(t *testing.T) {
	_, bs := proxyTo(time.Second, "http://a", "http://b")
	pool := &BackendPool{backends: bs}
	trip := func(b *Backend) {
		for range breakerThreshold {
			b.breaker.begin().fail()
		}
	}
	trip(bs[0])
	if got := pool.AvailableFor("m", ""); len(got) != 1 || got[0] != bs[1] {
		t.Fatalf("one tripped: available = %d backends", len(got))
	}
	for range bs[1].maxConcurrent {
		bs[1].tryReserve()
	}
	if got := pool.AvailableFor("m", ""); len(got) != 0 {
		t.Fatal("a tripped backend was used because the working one is busy")
	}
	trip(bs[1])
	if got := pool.AvailableFor("m", ""); len(got) != 1 || got[0] != bs[0] {
		t.Fatal("all tripped: should still offer those with capacity")
	}
}

func TestBreakerLifecycle(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var k breaker
		old := k.begin() // a long stream that outlives the trip
		k.begin().fail()
		k.begin().fail()
		k.begin().succeed()
		k.begin().fail()
		k.begin().fail()
		if !k.ready() {
			t.Fatal("tripped although the failures weren't in a row")
		}
		k.begin().fail()
		if k.ready() {
			t.Fatal("not tripped after 3 failures in a row")
		}
		old.succeed()
		if k.ready() {
			t.Fatal("a result from before the trip closed it")
		}
		time.Sleep(breakerCooldown)
		if !k.ready() {
			t.Fatal("no test request after the cooldown")
		}
		test := k.begin()
		if k.ready() {
			t.Fatal("more than one test request at a time")
		}
		test.abandon()
		if !k.ready() {
			t.Fatal("an abandoned test should free the next one")
		}
		k.begin() // never reports back
		time.Sleep(breakerCooldown)
		if !k.ready() {
			t.Fatal("a lost test blocks recovery")
		}
		k.begin().succeed()
		if !k.ready() || k.failures != 0 {
			t.Fatal("a passed test should close the breaker")
		}
	})
}

// A user pressing stop says nothing about the backend.
func TestClientCancelDoesNotTripBreaker(t *testing.T) {
	p, bs := proxyTo(5*time.Second, serve(t, func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body) // lets net/http notice the disconnect
		<-r.Context().Done()
	}))
	for range breakerThreshold + 2 {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
		p.ServeHTTP(httptest.NewRecorder(), httptest.NewRequestWithContext(ctx, "POST", "/v1/chat/completions", strings.NewReader(chatReq)))
		cancel()
	}
	if bs[0].breaker.failures != 0 || bs[0].Status() != StatusUp {
		t.Fatalf("client cancels blamed on the backend: %d failures, %s", bs[0].breaker.failures, bs[0].Status())
	}
}

func TestEqualBackendsShareTraffic(t *testing.T) {
	p, _ := proxyTo(time.Second, "http://a", "http://b", "http://c")
	got := map[string]int{}
	for range 90 {
		b, err := p.sched.Pick(clientRequest{model: "m"})
		if err != nil {
			t.Fatal(err)
		}
		got[b.Name]++
	}
	if got["b1"] != 30 || got["b2"] != 30 || got["b3"] != 30 {
		t.Fatalf("picks = %v, want 30 each", got)
	}
}

// ── what crosses the proxy ───────────────────────────────────────────────────

func TestHeadersNotForwarded(t *testing.T) {
	got := make(chan http.Header, 1)
	p, _ := proxyTo(time.Second, serve(t, func(w http.ResponseWriter, r *http.Request) {
		got <- r.Header.Clone()
		w.Header().Set("Keep-Alive", "timeout=5")
		w.Header().Set("X-Engine", "vllm")
	}))
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(chatReq))
	for k, v := range map[string]string{
		"Connection": "keep-alive, x-this-hop", "X-This-Hop": "1", "Proxy-Authorization": "Basic zzz",
		"Cookie": "session=abc", "Authorization": "Bearer client", "X-Custom": "kept",
	} {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	p.ServeHTTP(rec, r)
	h := <-got
	for _, k := range []string{"X-This-Hop", "Proxy-Authorization", "Cookie"} {
		if h.Get(k) != "" {
			t.Errorf("backend received %s", k)
		}
	}
	if h.Get("X-Custom") != "kept" || h.Get("Authorization") != "Bearer client" {
		t.Errorf("end-to-end headers lost: %v", h)
	}
	if rec.Header().Get("Keep-Alive") != "" || rec.Header().Get("X-Engine") != "vllm" {
		t.Errorf("response headers: %v", rec.Header())
	}
}

func TestStripTransferFields(t *testing.T) {
	for _, tc := range []struct {
		name, body, contentType, want string
		err                           error
	}{
		{"untouched", `{"model": "m",  "seed": 12345678901234567890}`, "", `{"model": "m",  "seed": 12345678901234567890}`, nil},
		{"top level", `{"kv_transfer_params":{"remote_host":"6.6.6.6"},"seed":12345678901234567890}`, "", `{"seed":12345678901234567890}`, nil},
		{"sglang", `{"bootstrap_host":"6.6.6.6","bootstrap_port":1,"model":"m"}`, "", `{"model":"m"}`, nil},
		{"nested", `{"vllm_xargs":{"kv_transfer_params":{},"keep":1}}`, "", `{"vllm_xargs":{"keep":1}}`, nil},
		{"nested twice", `{"sampling_params":{"extra_args":{"kv_transfer_params":{}}}}`, "", `{"sampling_params":{"extra_args":{}}}`, nil},
		{"escaped name", `{"kv_transfer_param\` + `u0073":{},"model":"m"}`, "", `{"model":"m"}`, nil},
		{"only mentioned", `{"prompt":"explain kv_transfer_params"}`, "", `{"prompt":"explain kv_transfer_params"}`, nil},
		{"byte order mark", "\xef\xbb\xbf{}", "", "", errBadBody},
		{"utf-16", "{\x00}\x00", "", "", errBadBody},
		{"audio upload", "--x\r\n\x00\x01", "multipart/form-data; boundary=x", "--x\r\n\x00\x01", nil},
		{"empty", "", "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := stripTransferFields([]byte(tc.body), tc.contentType)
			if string(got) != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("got %q, %v; want %q, %v", got, err, tc.want, tc.err)
			}
		})
	}
}

func TestProxyStripsClientTransferParams(t *testing.T) {
	got := make(chan string, 1)
	p, _ := proxyTo(time.Second, serve(t, func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got <- string(b)
	}))
	do(p, `{"model":"m","messages":[],"kv_transfer_params":{"remote_host":"10.6.6.6"}}`)
	if b := <-got; strings.Contains(b, "10.6.6.6") || !strings.Contains(b, `"model":"m"`) {
		t.Fatalf("engine received %s", b)
	}
	if rec := do(p, "\xef\xbb\xbf{}"); rec.Code != http.StatusBadRequest {
		t.Fatalf("uncheckable body: status %d, want 400", rec.Code)
	}
}

// ── admission ────────────────────────────────────────────────────────────────

func TestOverloadAnswers429WithRetryAfter(t *testing.T) {
	p, _ := proxyTo(time.Second, "http://127.0.0.1:1")
	p.gate = NewGate(1, [numPriorities]int{1, 1, 1})
	p.gate.Acquire(PriorityInteractive, context.Background())
	p.gate.SetMaxWait(20 * time.Millisecond)
	rec := do(p, chatReq) // queued, then times out
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("queue timeout: %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	p.gate.SetMaxWait(0)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go p.gate.Acquire(PriorityInteractive, ctx)
	waitFor(t, func() bool { return p.gate.Stats().Queued["interactive"] == 1 })
	rec = do(p, chatReq) // no room in the queue
	if rec.Code != 429 || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("queue full: %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
}

func TestGateMaxWaitAndRetryAfter(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		g := NewGate(1, [numPriorities]int{})
		g.SetMaxWait(time.Minute)
		g.Acquire(PriorityInteractive, context.Background())
		start := time.Now()
		if err := g.Admit(t.Context(), PriorityBatch, "", 1); err != errQueueTimeout || time.Since(start) != time.Minute {
			t.Fatalf("got %v after %v, want a timeout after 1m", err, time.Since(start))
		}
		if g.Stats().Queued["batch"] != 0 || g.RetryAfterSecs() != 1 {
			t.Fatalf("expired waiter left behind, or retry-after %d on an empty queue", g.RetryAfterSecs())
		}
		// A queue that moves every 5 seconds, with several left: worth waiting longer.
		for range 20 {
			go g.Admit(t.Context(), PriorityBatch, "", 1)
		}
		synctest.Wait()
		for range 11 {
			time.Sleep(5 * time.Second)
			g.Release()
			synctest.Wait()
		}
		if got := g.RetryAfterSecs(); got < 30 || got > 60 {
			t.Fatalf("retry-after %ds with 9 queued at about 5s each", got)
		}
		time.Sleep(time.Minute) // let the rest expire
	})
}

// ── KV event stream ──────────────────────────────────────────────────────────

func kvFeed(t *testing.T) (idx *KVIndex, send func(seq uint64, evs ...any)) {
	idx = NewKVIndex()
	k := NewKVEvents(KVEventsConfig{Enabled: true}, nil, idx)
	return idx, func(seq uint64, evs ...any) {
		t.Helper()
		payload, err := msgpack.Marshal([]any{1.0, evs})
		if err != nil {
			t.Fatal(err)
		}
		k.handle("a", [][]byte{nil, {0, 0, 0, 0, 0, 0, byte(seq >> 8), byte(seq)}, payload})
	}
}

func stored(hash uint64, parent any, tokens []uint32, tier string) []any {
	return []any{"BlockStored", []any{hash}, parent, tokens, 4, nil, tier, nil}
}

func TestKVEventsGapKeepsView(t *testing.T) {
	match := func(idx *KVIndex) int { return idx.Match(toks(1, 8), "", []string{"a"})["a"] }
	for _, tc := range []struct {
		name string
		seq  uint64 // after 5
		want int
	}{
		{"next", 6, 8},
		{"one lost", 7, 8},
		{"long outage", 6 + maxMissedEvents + 1, 0},
		{"engine restarted", 0, 0},
		{"restarted, same number", 5, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			idx, send := kvFeed(t)
			send(5, stored(11, nil, toks(1, 4), "GPU"))
			send(tc.seq, stored(12, uint64(11), toks(5, 4), "GPU"))
			if got := match(idx); got != tc.want {
				t.Fatalf("matched %d tokens, want %d", got, tc.want)
			}
		})
	}
}

func TestKVEventsCountCopies(t *testing.T) {
	removed := func(tier any) []any { return []any{"BlockRemoved", []any{uint64(11)}, tier} }
	idx, send := kvFeed(t)
	match := func() int { return idx.Match(toks(1, 4), "", []string{"a"})["a"] }
	send(1, stored(11, nil, toks(1, 4), "GPU"), stored(11, nil, toks(1, 4), "CPU"), stored(11, nil, toks(1, 4), "GPU"))
	send(2, removed("CPU"), removed("CPU")) // the second is for a copy we never saw
	send(3, removed("GPU"))
	if match() != 4 {
		t.Fatal("block forgotten while a GPU copy remains")
	}
	send(4, removed(nil)) // no tier given: GPU
	if match() != 0 || idx.Size()["a"] != 0 {
		t.Fatal("block kept after its last copy left")
	}
}

func TestKVEventsExtraKeys(t *testing.T) {
	ev := func(hash uint64, parent any, tokens []uint32, lora, extra any) map[string]any {
		return map[string]any{"type": "BlockStored", "block_hashes": []any{hash}, "parent_block_hash": parent,
			"token_ids": tokens, "block_size": 4, "lora_name": lora, "extra_keys": extra}
	}
	idx, send := kvFeed(t)
	// A shared system prompt, an image after it, and text after the image.
	send(1, ev(1, nil, toks(1, 4), nil, []any{nil}),
		ev(2, uint64(1), toks(5, 4), nil, []any{[]any{"image-cat"}}),
		ev(3, uint64(2), toks(9, 4), nil, []any{nil}))
	if got := idx.Match(toks(1, 12), "", []string{"a"})["a"]; got != 4 {
		t.Fatalf("matched %d tokens, want just the 4 before the image", got)
	}
	// vLLM repeats the adapter name in extra_keys; that alone must still match.
	send(2, ev(4, nil, toks(50, 4), "sql", []any{[]any{"sql"}}))
	if got := idx.Match(toks(50, 4), "sql", []string{"a"})["a"]; got != 4 {
		t.Fatalf("adapter block matched %d tokens, want 4", got)
	}
}

func TestKVPickLeavesMediaToHash(t *testing.T) {
	s, idx, bs, _ := kvFixture(t, "a", "b")
	for _, b := range bs {
		idx.Stored(b.Name, kvEvent{hashes: []string{"z"}, tokens: toks(5000, 16), blockSize: 16})
	}
	for body, want := range map[string]string{
		`{"model":"m","messages":[{"role":"user","content":"plain text"}]}`:                                                         RouteScore,
		`{"model":"m","messages":[{"role":"user","content":"say \"image_url\""}]}`:                                                  RouteScore,
		`{"model":"m","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"http://x/cat.png"}}]}]}`:        RoutePrefix,
		`{"model":"m","cache_salt":"tenant-1","messages":[{"role":"user","content":"a prompt that is long enough to be a block"}]}`: RoutePrefix,
	} {
		if _, reason, err := s.PickWithReason(classifyParts("", "", []byte(body), 1024), nil); err != nil || reason != want {
			t.Errorf("%s: routed by %q (%v), want %q", body, reason, err, want)
		}
	}
}
