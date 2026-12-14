package main

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
)

func fakeLookup(ips ...string) func(context.Context, string) ([]net.IPAddr, error) {
	return func(context.Context, string) ([]net.IPAddr, error) {
		var out []net.IPAddr
		for _, ip := range ips {
			out = append(out, net.IPAddr{IP: net.ParseIP(ip)})
		}
		return out, nil
	}
}

func names(p *BackendPool) []string {
	var out []string
	for _, b := range p.All() {
		out = append(out, b.Name)
	}
	slices.Sort(out)
	return out
}

func TestDiscoveryEveryIPAndPort(t *testing.T) {
	static := []BackendConfig{{Name: "static", URL: "http://10.1.1.1:11434"}}
	pool := NewBackendPool(static, "")
	d := NewDiscoverer(DiscoveryConfig{Service: "pods", Port: 8000, Ports: []int{8001, 8000}}, static, "", pool)
	d.lookup = fakeLookup("10.0.0.2", "10.0.0.1")
	d.refresh(context.Background())

	want := []string{"10.0.0.1:8000", "10.0.0.1:8001", "10.0.0.2:8000", "10.0.0.2:8001", "static"}
	if got := names(pool); !slices.Equal(got, want) {
		t.Fatalf("backends = %v, want %v", got, want)
	}
	for _, b := range pool.All() {
		if b.Name != "static" && (b.Type != "vllm" || b.URL != "http://"+b.Name) {
			t.Fatalf("discovered backend %s: type %q url %q", b.Name, b.Type, b.URL)
		}
	}
}

func TestDiscoveryFollowsPodChurn(t *testing.T) {
	pool := NewBackendPool(nil, "")
	d := NewDiscoverer(DiscoveryConfig{Service: "pods", Ports: []int{8000}}, nil, "", pool)
	d.lookup = fakeLookup("10.0.0.1", "10.0.0.2")
	d.refresh(context.Background())

	// A pod that stays keeps its live state across refreshes.
	kept := pool.All()[0]
	kept.setStatus(StatusUp)
	kept.incInflight()

	d.lookup = fakeLookup(kept.Name[:len(kept.Name)-5], "10.0.0.3") // one pod gone, one new
	d.refresh(context.Background())
	if got := len(pool.All()); got != 2 {
		t.Fatalf("pool has %d backends, want 2", got)
	}
	for _, b := range pool.All() {
		if b.Name == kept.Name && (b != kept || b.Inflight() != 1 || b.Status() != StatusUp) {
			t.Fatal("surviving pod lost its state")
		}
		if b.Name == "10.0.0.3:8000" && b.Status() != StatusDown {
			t.Fatal("new pod must start down until health-checked")
		}
	}
}

func TestDiscoveryKeepsPoolOnDNSError(t *testing.T) {
	pool := NewBackendPool(nil, "")
	d := NewDiscoverer(DiscoveryConfig{Service: "pods", Ports: []int{8000}}, nil, "", pool)
	d.lookup = fakeLookup("10.0.0.1")
	d.refresh(context.Background())
	d.lookup = func(context.Context, string) ([]net.IPAddr, error) { return nil, errors.New("dns down") }
	d.refresh(context.Background())
	if got := names(pool); len(got) != 1 {
		t.Fatalf("a DNS failure emptied the pool: %v", got)
	}
}

func TestBackendEndpoint(t *testing.T) {
	cases := map[string]string{
		"http://10.0.0.1:8000":  "10.0.0.1:8000",
		"http://10.0.0.1":       "10.0.0.1:80",
		"https://10.0.0.1/v1":   "10.0.0.1:443",
		"http://[fd00::1]:8000": "[fd00::1]:8000",
		"not a url":             "",
	}
	for u, want := range cases {
		if got := (&Backend{URL: u}).Endpoint(); got != want {
			t.Errorf("Endpoint(%q) = %q, want %q", u, got, want)
		}
	}
}

func TestLocalConcurrencySubtractsOtherReplicas(t *testing.T) {
	pool := NewBackendPool([]BackendConfig{
		{Name: "a", URL: "http://10.0.0.1:1", MaxConcurrent: 4},
		{Name: "b", URL: "http://10.0.0.2:1", MaxConcurrent: 4},
	}, "")
	for _, b := range pool.All() {
		b.setStatus(StatusUp)
	}
	pool.All()[0].remoteInflight.Store(3)
	if got := pool.LocalConcurrency(); got != 5 {
		t.Fatalf("LocalConcurrency = %d, want 8-3=5", got)
	}
	pool.All()[1].remoteInflight.Store(10)
	if got := pool.LocalConcurrency(); got != 1 {
		t.Fatalf("LocalConcurrency floor = %d, want 1", got)
	}
}

func TestApplyEnvOverridesConfig(t *testing.T) {
	t.Setenv("LOXY_STATE_BACKEND", "redis")
	t.Setenv("LOXY_REDIS_ADDR", "redis:6379")
	t.Setenv("LOXY_REDIS_DB", "2")
	t.Setenv("LOXY_REDIS_TLS", "true")
	t.Setenv("LOXY_EPP_ENABLED", "true")
	t.Setenv("LOXY_DISCOVERY_SERVICE", "pods.svc")
	cfg := Config{State: StateConfig{Backend: "memory"}}
	applyEnv(&cfg)
	if !cfg.State.shared() || cfg.State.Redis.Addr != "redis:6379" || cfg.State.Redis.DB != 2 ||
		!cfg.State.Redis.TLS || !cfg.EPP.Enabled || cfg.Discovery.Service != "pods.svc" {
		t.Fatalf("env not applied: %+v", cfg)
	}
}

// fakeKubeAPI serves an EndpointSlice list, then a watch stream fed from events.
func fakeKubeAPI(t *testing.T, list string, events chan string) *kubeAPI {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.URL.Query().Get("labelSelector"); got != "kubernetes.io/service-name=pods" {
			t.Errorf("labelSelector = %q", got)
		}
		if !strings.HasPrefix(r.URL.Path, "/apis/discovery.k8s.io/v1/namespaces/llm/endpointslices") {
			t.Errorf("path = %q", r.URL.Path)
		}
		if r.URL.Query().Get("watch") != "true" {
			io.WriteString(w, list)
			return
		}
		w.(http.Flusher).Flush()
		for {
			select {
			case <-r.Context().Done():
				return
			case ev := <-events:
				io.WriteString(w, ev+"\n")
				w.(http.Flusher).Flush()
			}
		}
	}))
	t.Cleanup(srv.Close)
	return &kubeAPI{base: srv.URL, namespace: "llm", client: srv.Client(), token: func() string { return "" }}
}

// A pod that starts terminating (ready=false) leaves the pool as soon as the
// watch event arrives; a new ready pod joins the same way.
func TestEndpointSliceWatch(t *testing.T) {
	list := `{"metadata":{"resourceVersion":"7"},"items":[{"metadata":{"name":"s1"},"endpoints":[
		{"addresses":["10.0.0.1"],"conditions":{"ready":true}},
		{"addresses":["10.0.0.2"],"conditions":{"ready":true}}]}]}`
	events := make(chan string, 4)
	pool := NewBackendPool(nil, "")
	d := NewDiscoverer(DiscoveryConfig{Service: "pods", Mode: "kubernetes", Ports: []int{8000}}, nil, "", pool)
	d.kube = fakeKubeAPI(t, list, events)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go d.Run(ctx)

	eventually(t, "initial list", func() bool { return len(pool.All()) == 2 })

	events <- `{"type":"MODIFIED","object":{"metadata":{"name":"s1"},"endpoints":[
		{"addresses":["10.0.0.1"],"conditions":{"ready":true}},
		{"addresses":["10.0.0.2"],"conditions":{"ready":false}}]}}`
	eventually(t, "terminating pod removed", func() bool {
		n := names(pool)
		return len(n) == 1 && n[0] == "10.0.0.1:8000"
	})

	events <- `{"type":"ADDED","object":{"metadata":{"name":"s2"},"endpoints":[
		{"addresses":["10.0.0.3"]}]}}`
	eventually(t, "new pod added (no ready condition = ready)", func() bool { return len(pool.All()) == 2 })

	events <- `{"type":"DELETED","object":{"metadata":{"name":"s1"}}}`
	eventually(t, "deleted slice removed", func() bool {
		n := names(pool)
		return len(n) == 1 && n[0] == "10.0.0.3:8000"
	})
}

func TestServiceRef(t *testing.T) {
	cases := map[string][2]string{
		"pods":                       {"pods", "own"},
		"pods.llm":                   {"pods", "llm"},
		"pods.llm.svc.cluster.local": {"pods", "llm"},
	}
	for in, want := range cases {
		if n, ns := serviceRef(in, "own"); n != want[0] || ns != want[1] {
			t.Errorf("serviceRef(%q) = %s/%s, want %s/%s", in, ns, n, want[1], want[0])
		}
	}
}
