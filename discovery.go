package main

import (
	"context"
	"log/slog"
	"net"
	"slices"
	"strconv"
	"time"
)

// Discoverer keeps the backend pool in step with a DNS name. In Kubernetes a
// headless Service resolves to the IP of every ready pod behind it, so pods
// that scale up, restart or move are picked up within one interval without
// LoxyRouter needing Kubernetes API access.
type Discoverer struct {
	cfg    DiscoveryConfig
	static []BackendConfig // backends from the config file, always kept
	apiKey string
	pool   *BackendPool
	// lookup resolves the Service name; tests swap it for a fake.
	lookup func(ctx context.Context, host string) ([]net.IPAddr, error)
	// kube is the API client for kubernetes mode; nil = in-cluster config.
	kube *kubeAPI
}

func NewDiscoverer(cfg DiscoveryConfig, static []BackendConfig, apiKey string, pool *BackendPool) *Discoverer {
	return &Discoverer{cfg: cfg, static: static, apiKey: apiKey, pool: pool, lookup: net.DefaultResolver.LookupIPAddr}
}

// Run keeps the pool in step until ctx is done: by watching EndpointSlices
// (mode kubernetes: changes arrive within milliseconds) or by re-resolving
// DNS on every interval (mode dns, the default: no API access needed).
func (d *Discoverer) Run(ctx context.Context) {
	if d.cfg.kubernetesMode() {
		err := d.watchSlices(ctx)
		if err == nil || ctx.Err() != nil {
			return
		}
		slog.Error("endpointslice discovery unavailable, falling back to DNS", "err", err.Error())
	}
	d.pollDNS(ctx)
}

func (d *Discoverer) pollDNS(ctx context.Context) {
	t := time.NewTicker(d.cfg.interval())
	defer t.Stop()
	for {
		d.refresh(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (d *Discoverer) refresh(ctx context.Context) {
	lookupCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	addrs, err := d.lookup(lookupCtx, d.cfg.Service)
	if err != nil {
		// Keep the current set: a DNS blip must not empty the pool.
		slog.Warn("discovery lookup failed", "service", d.cfg.Service, "err", err.Error())
		return
	}

	ips := make([]string, 0, len(addrs))
	for _, a := range addrs {
		ips = append(ips, a.IP.String())
	}
	d.apply(ips)
}

// apply makes the pool hold the static backends plus one backend per
// discovered IP and port.
func (d *Discoverer) apply(ips []string) {
	ips = slices.Clone(ips)
	slices.Sort(ips)
	ips = slices.Compact(ips)

	cfgs := slices.Clone(d.static)
	for _, ip := range ips {
		for _, port := range d.cfg.allPorts() {
			hostPort := net.JoinHostPort(ip, strconv.Itoa(port))
			cfgs = append(cfgs, BackendConfig{
				Name:          hostPort,
				URL:           "http://" + hostPort,
				Models:        d.cfg.Models,
				Type:          d.cfg.backendType(),
				VRAMTotalMB:   d.cfg.VRAMTotalMB,
				MaxConcurrent: d.cfg.MaxConcurrent,
			})
		}
	}

	if added, removed := d.pool.Sync(cfgs, d.apiKey); added > 0 || removed > 0 {
		slog.Info("discovery updated backends",
			"service", d.cfg.Service, "added", added, "removed", removed, "total", len(cfgs))
	}
}
