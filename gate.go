package main

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"time"
)

// Priority orders requests competing for limited backend capacity. Lower values
// are served first.
type Priority int

const (
	PriorityInteractive Priority = iota // a user is waiting on a response
	PriorityBatch                       // a job that can tolerate queueing
	PriorityBackground                  // best-effort; first to be shed
	numPriorities
)

func parsePriority(s string) Priority {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "batch":
		return PriorityBatch
	case "background":
		return PriorityBackground
	default:
		return PriorityInteractive
	}
}

func (p Priority) String() string {
	switch p {
	case PriorityBatch:
		return "batch"
	case PriorityBackground:
		return "background"
	default:
		return "interactive"
	}
}

// Gate bounds the number of requests dispatched to backends concurrently and,
// when at capacity, serves waiting requests in priority order. Each tier has a
// queue-length limit; exceeding it rejects the request (admission control) so an
// overloaded scheduler fails fast instead of letting latency grow without bound.
//
// A maxInflight <= 0 disables the gate entirely: Acquire always admits and
// Release is a no-op. This preserves the pre-Phase-3 behavior when unconfigured.
type Gate struct {
	maxInflight int        // static limit; used when limitFn is nil (tests)
	limitFn     func() int // dynamic limit: live sum of backend capacity (preferred)
	limits      [numPriorities]int
	maxWait     time.Duration // longest a request may queue; <= 0 = no limit

	mu       sync.Mutex
	inflight int
	queues   [numPriorities][]*waiter

	// Fair queuing between tenants (start-time fair queuing). Each waiter gets
	// a virtual finish tag = max(vclock, tenant's last tag) + cost/weight, and
	// a freed slot goes to the smallest tag in the highest-priority queue. A
	// tenant that sends 10× more (or 10× bigger) requests gets its tags pushed
	// 10× further out, so it can't starve the others; a tenant that was idle
	// starts at vclock, so it earns no credit for its idle time.
	weights    map[string]float64 // tenant -> weight; missing = defaultW
	defaultW   float64
	tenantCap  map[string]int // tenant -> max concurrent requests; 0 = none
	vclock     float64
	lastFinish map[string]float64
	tenantIn   map[string]int // tenant -> running requests

	// How fast the queue drains, for RetryAfterSecs.
	lastWake time.Time
	wakeGap  time.Duration // moving average of the time between admissions from the queue
}

// Why Admit turned a request away.
var (
	errQueueFull    = errors.New("queue full")
	errQueueTimeout = errors.New("waited too long in queue")
)

type waiter struct {
	ready  chan struct{}
	tenant string
	start  float64 // virtual start tag
	finish float64 // virtual finish tag
}

// TenantConfig sets fairness between tenants. A request's tenant comes from
// the header named Header (default X-Tenant); requests without it share the
// tenant "default".
type TenantConfig struct {
	Header        string             `yaml:"header"`
	DefaultWeight float64            `yaml:"default_weight"`
	Weights       map[string]float64 `yaml:"weights"`
	// MaxInflight caps a tenant's running requests across all backends
	// (per router replica), so one tenant can't hold every slot.
	MaxInflight map[string]int `yaml:"max_inflight"`
}

// tenantOf normalizes a tenant header value; untagged requests share "default".
func tenantOf(v string) string {
	v = strings.TrimSpace(v)
	if v == "" || len(v) > 128 {
		return "default"
	}
	return v
}

func (c TenantConfig) header() string {
	if c.Header != "" {
		return c.Header
	}
	return "X-Tenant"
}

// SetTenants configures tenant weights and caps.
func (g *Gate) SetTenants(c TenantConfig) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.weights, g.tenantCap = c.Weights, c.MaxInflight
	g.defaultW = c.DefaultWeight
}

func (g *Gate) weight(t string) float64 {
	if w, ok := g.weights[t]; ok && w > 0 {
		return w
	}
	if g.defaultW > 0 {
		return g.defaultW
	}
	return 1
}

// capped reports whether tenant t is at its concurrency cap.
func (g *Gate) capped(t string) bool {
	c := g.tenantCap[t]
	return c > 0 && g.tenantIn[t] >= c
}

func (g *Gate) admit(t string) {
	g.inflight++
	if g.tenantIn == nil {
		g.tenantIn = map[string]int{}
	}
	g.tenantIn[t]++
}

func NewGate(maxInflight int, limits [numPriorities]int) *Gate {
	return &Gate{maxInflight: maxInflight, limits: limits}
}

// SetLimitFunc makes the gate's global limit dynamic: it is recomputed on every
// Acquire/Release from fn (the live sum of all backend limits). This keeps the
// gate's capacity in lock-step with the backends — adding a GPU or losing one
// adjusts the limit automatically.
func (g *Gate) SetLimitFunc(fn func() int) { g.limitFn = fn }

// limit returns the current global limit. <= 0 means the gate is disabled.
//
// A dynamic gate (limitFn set) is always considered enabled: if the live sum is
// momentarily 0 (e.g. every backend is briefly DOWN) it returns a very large
// number rather than 0, so a request admitted earlier still gets its slot
// released. Without this, inflight tracking could desync when capacity flips to
// zero between a request's Acquire and Release.
func (g *Gate) limit() int {
	if g.limitFn != nil {
		if n := g.limitFn(); n > 0 {
			return n
		}
		return math.MaxInt32
	}
	return g.maxInflight
}

// Acquire blocks until a dispatch slot is free, then returns true. It returns
// false immediately if the caller's priority queue is already full, or if ctx
// is cancelled while the request is waiting (e.g. client disconnected).
func (g *Gate) Acquire(p Priority, ctx context.Context) bool {
	return g.AcquireFor(p, "", 1, ctx)
}

// AcquireFor is Acquire for a tenant.
func (g *Gate) AcquireFor(p Priority, tenant string, cost float64, ctx context.Context) bool {
	return g.Admit(ctx, p, tenant, cost) == nil
}

// SetMaxWait bounds how long a request may queue; d <= 0 means no limit.
func (g *Gate) SetMaxWait(d time.Duration) { g.maxWait = d }

// RetryAfterSecs estimates when a turned-away client could get in: the queue's
// length times its recent pace, between 1 and 60 seconds.
func (g *Gate) RetryAfterSecs() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	wait := g.wakeGap.Seconds() * float64(g.totalQueued())
	return int(min(max(math.Ceil(wait), 1), 60))
}

// Admit blocks until tenant may dispatch a request and then returns nil; pair
// that with ReleaseFor. Otherwise it returns errQueueFull, errQueueTimeout or
// ctx's error. cost is the request's estimated size (tokens); it is what
// fairness divides between tenants.
func (g *Gate) Admit(ctx context.Context, p Priority, tenant string, cost float64) error {
	limit := g.limit()
	if limit <= 0 {
		return nil
	}
	if cost <= 0 {
		cost = 1
	}

	g.mu.Lock()

	// Fast path: a free slot and nobody waiting ahead of us.
	if g.inflight < limit && g.totalQueued() == 0 && !g.capped(tenant) {
		g.admit(tenant)
		g.mu.Unlock()
		return nil
	}

	// Shed rather than queue when this priority's queue is full.
	if g.limits[p] > 0 && len(g.queues[p]) >= g.limits[p] {
		g.mu.Unlock()
		return errQueueFull
	}

	if g.lastFinish == nil {
		g.lastFinish = map[string]float64{}
	}
	w := &waiter{ready: make(chan struct{}), tenant: tenant}
	w.start = max(g.vclock, g.lastFinish[tenant])
	w.finish = w.start + cost/g.weight(tenant)
	g.lastFinish[tenant] = w.finish
	if g.totalQueued() == 0 {
		g.lastWake = time.Now() // idle time must not count as a slow queue
	}
	g.queues[p] = append(g.queues[p], w)
	// Slots may be free with only capped tenants queued: serve what can run.
	g.wake()
	g.mu.Unlock()

	var expired <-chan time.Time // nil (never fires) without a limit
	if g.maxWait > 0 {
		t := time.NewTimer(g.maxWait)
		defer t.Stop()
		expired = t.C
	}
	err := errQueueTimeout
	select {
	case <-w.ready:
		return nil
	case <-expired:
	case <-ctx.Done():
		err = ctx.Err()
	}

	g.mu.Lock()
	select {
	case <-w.ready:
		// Woken at the same instant, so we hold a slot: use it, or give it back
		// if the client is gone.
		g.mu.Unlock()
		if ctx.Err() == nil {
			return nil
		}
		g.ReleaseFor(tenant)
		return ctx.Err()
	default:
	}
	for i, x := range g.queues[p] {
		if x == w {
			g.queues[p] = append(g.queues[p][:i], g.queues[p][i+1:]...)
			break
		}
	}
	g.mu.Unlock()
	return err
}

func (g *Gate) Release() { g.ReleaseFor("") }

// ReleaseFor frees tenant's slot and hands it to the next waiter: the highest
// priority first, and within it the smallest fair-queuing tag whose tenant is
// under its cap.
func (g *Gate) ReleaseFor(tenant string) {
	if g.limit() <= 0 {
		return
	}

	g.mu.Lock()
	defer g.mu.Unlock()

	g.inflight--
	if g.tenantIn[tenant]--; g.tenantIn[tenant] <= 0 {
		delete(g.tenantIn, tenant)
	}
	g.wake()
}

// wake admits queued waiters while slots are free.
func (g *Gate) wake() {
	for g.inflight < g.limit() {
		p, i := g.next()
		if i < 0 {
			return
		}
		w := g.queues[p][i]
		g.queues[p] = append(g.queues[p][:i], g.queues[p][i+1:]...)
		g.vclock = max(g.vclock, w.start) // virtual time = start tag of the job entering service
		g.admit(w.tenant)                 // transfer the slot to the woken waiter
		now := time.Now()
		g.wakeGap = (g.wakeGap*4 + now.Sub(g.lastWake)) / 5
		g.lastWake = now
		close(w.ready)
		if len(g.lastFinish) > 1024 {
			g.pruneTags()
		}
	}
}

// next finds the waiter to serve: highest priority, then smallest tag.
func (g *Gate) next() (Priority, int) {
	for p := Priority(0); p < numPriorities; p++ {
		best := -1
		for i, w := range g.queues[p] {
			if g.capped(w.tenant) {
				continue
			}
			if best < 0 || w.finish < g.queues[p][best].finish {
				best = i
			}
		}
		if best >= 0 {
			return p, best
		}
	}
	return 0, -1
}

// pruneTags forgets tags no waiter can be affected by (at or behind vclock).
func (g *Gate) pruneTags() {
	for t, f := range g.lastFinish {
		if f <= g.vclock {
			delete(g.lastFinish, t)
		}
	}
}

func (g *Gate) totalQueued() int {
	n := 0
	for p := Priority(0); p < numPriorities; p++ {
		n += len(g.queues[p])
	}
	return n
}

// GateStats is a point-in-time snapshot for the /status endpoint.
type GateStats struct {
	MaxInflight int            `json:"max_inflight"`
	Inflight    int            `json:"inflight"`
	Queued      map[string]int `json:"queued"`
}

func (g *Gate) Stats() GateStats {
	// Report the raw limit for display: the live sum (or static value), without
	// the MaxInt32 "momentarily unbounded" sentinel that limit() substitutes.
	maxInflight := g.maxInflight
	if g.limitFn != nil {
		maxInflight = g.limitFn()
	}

	g.mu.Lock()
	defer g.mu.Unlock()
	return GateStats{
		MaxInflight: maxInflight,
		Inflight:    g.inflight,
		Queued: map[string]int{
			PriorityInteractive.String(): len(g.queues[PriorityInteractive]),
			PriorityBatch.String():       len(g.queues[PriorityBatch]),
			PriorityBackground.String():  len(g.queues[PriorityBackground]),
		},
	}
}
