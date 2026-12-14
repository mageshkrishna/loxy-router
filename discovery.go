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
	cfg      DiscoveryConfig
	static   []BackendConfig // backends from the config file, always kept
	apiKey   string
	pool     *BackendPool
	// lookup resolves the Service name; tests swap it for a fake.
	lookup func(ctx context.Context, host string) ([]net.IPAddr, error)
}

func NewDiscoverer(cfg DiscoveryConfig, static []BackendConfig, apiKey string, pool *BackendPool) *Discoverer {
	return &Discoverer{cfg: cfg, static: static, apiKey: apiKey, pool: pool, lookup: net.DefaultResolver.LookupIPAddr}
}

// Run re-resolves on every interval until ctx is done.
func (d *Discoverer) Run(ctx context.Context) {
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
	slices.Sort(ips)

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
