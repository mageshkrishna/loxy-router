package main

import (
	"strings"
	"time"
)

// EPPConfig turns on endpoint-picker mode: a gRPC Envoy ext_proc server that
// implements the Kubernetes Gateway API Inference Extension's endpoint picker
// protocol. A gateway (Envoy Gateway, kgateway, agentgateway, Istio, GKE)
// asks it which model-server pod should take each request, and LoxyRouter
// answers with the same warm/prefix/load-aware choice its proxy makes.
type EPPConfig struct {
	Enabled bool `yaml:"enabled"`

	// GRPCPort is where the gateway connects (InferencePool
	// endpointPickerRef.port). Default 9002, as in the reference picker.
	GRPCPort int `yaml:"grpc_port"`

	// HealthPort serves plaintext gRPC health checks for kubelet probes
	// (services "liveness" and "readiness"). Default 9003.
	HealthPort int `yaml:"health_port"`

	// TLS serves the ext_proc port over TLS with a self-signed certificate,
	// which is what gateways expect from an endpoint picker by default.
	// Defaults to true; set false only when your gateway dials plaintext.
	TLS *bool `yaml:"tls"`

	// Fallbacks adds this many next-best endpoints after the chosen one
	// ("a,b,c"), so a gateway that retries can skip a pod that died since the
	// last health check. Default 0: agentgateway v1.8.1 rejects a list.
	// Envoy-based gateways accept it; 2 is a good value there.
	Fallbacks int `yaml:"fallbacks"`
}

const (
	defaultEPPGRPCPort   = 9002
	defaultEPPHealthPort = 9003
)

func (c EPPConfig) grpcPort() int {
	if c.GRPCPort > 0 {
		return c.GRPCPort
	}
	return defaultEPPGRPCPort
}

func (c EPPConfig) healthPort() int {
	if c.HealthPort > 0 {
		return c.HealthPort
	}
	return defaultEPPHealthPort
}

func (c EPPConfig) tls() bool { return c.TLS == nil || *c.TLS }

// DiscoveryConfig finds backends by resolving a DNS name, typically a headless
// Kubernetes Service whose selector matches the InferencePool's. Every
// address it returns becomes a backend named "ip:port", so the name is also
// the endpoint handed to the gateway.
type DiscoveryConfig struct {
	// Service is the DNS name to resolve, e.g.
	// "vllm-qwen-pods.default.svc.cluster.local". Empty disables discovery.
	Service string `yaml:"service"`

	// Port is the model server port on each pod (InferencePool targetPorts).
	// Ports adds more, for pods running several model servers (one per GPU):
	// every pod IP x port pair becomes its own backend.
	Port  int   `yaml:"port"`
	Ports []int `yaml:"ports"`

	// The rest apply to every discovered backend, as in BackendConfig.
	Type          string   `yaml:"type"` // "vllm" (default) or "ollama"
	Models        []string `yaml:"models"`
	VRAMTotalMB   int64    `yaml:"vram_total_mb"`
	MaxConcurrent int      `yaml:"max_concurrent"`

	// IntervalSecs is how often to re-resolve in dns mode. Default 10.
	IntervalSecs int `yaml:"interval_secs"`

	// Mode is "dns" (default: re-resolve Service on an interval, no API
	// access) or "kubernetes" (watch the Service's EndpointSlices: a pod that
	// starts terminating is dropped within milliseconds, as the gateway does;
	// needs RBAC to get/list/watch endpointslices). In kubernetes mode Service
	// may be a short name (this pod's namespace) or name.namespace[.svc...].
	Mode string `yaml:"mode"`
}

func (c DiscoveryConfig) kubernetesMode() bool { return strings.EqualFold(c.Mode, "kubernetes") }

func (c DiscoveryConfig) enabled() bool { return c.Service != "" }

// allPorts merges Port and Ports, deduplicated, in order.
func (c DiscoveryConfig) allPorts() []int {
	var out []int
	seen := map[int]bool{}
	for _, p := range append([]int{c.Port}, c.Ports...) {
		if p > 0 && !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

func (c DiscoveryConfig) interval() time.Duration {
	if c.IntervalSecs > 0 {
		return time.Duration(c.IntervalSecs) * time.Second
	}
	return 10 * time.Second
}

func (c DiscoveryConfig) backendType() string {
	if c.Type != "" {
		return c.Type
	}
	return "vllm"
}
