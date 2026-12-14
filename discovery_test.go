package main

import (
	"context"
	"errors"
	"net"
	"slices"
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
