package main

import (
	"sync"
	"time"
)

// breakerThreshold is how many attempts in a row must fail before a backend is
// taken out of rotation. One failure can be bad luck.
const breakerThreshold = 3

// breakerCooldown is how long a tripped backend rests before one request may
// test it. It is also how long that test may stay silent before another
// request may take its place.
const breakerCooldown = 15 * time.Second

// breaker stops a backend that accepts connections but doesn't serve from
// costing every request a full timeout. Health checks miss that failure: a
// wedged engine often still answers /health.
//
// Closed (normal) → open after breakerThreshold failures in a row → after
// breakerCooldown one request is let through → closed on success, open again
// on failure.
type breaker struct {
	mu        sync.Mutex
	failures  int
	openUntil time.Time // zero = closed
	gen       int       // bumped on every trip, so results of older attempts are ignored
}

// attempt is one request's use of a backend. End it with exactly one of
// succeed, fail or abandon.
type attempt struct {
	b   *breaker
	gen int
}

// ready reports whether the backend may be picked.
func (k *breaker) ready() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return !time.Now().Before(k.openUntil)
}

// begin starts an attempt. On a tripped backend whose rest is over, this is the
// test request: pushing openUntil out keeps the others away until it reports
// back, or goes quiet for a cooldown.
func (k *breaker) begin() attempt {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !k.openUntil.IsZero() {
		k.openUntil = time.Now().Add(breakerCooldown)
	}
	return attempt{b: k, gen: k.gen}
}

func (a attempt) succeed() {
	a.b.mu.Lock()
	defer a.b.mu.Unlock()
	if a.gen != a.b.gen {
		return // began before the trip: says nothing about the backend now
	}
	a.b.failures, a.b.openUntil = 0, time.Time{}
}

func (a attempt) fail() {
	a.b.mu.Lock()
	defer a.b.mu.Unlock()
	if a.gen != a.b.gen {
		return
	}
	a.b.failures++
	if a.b.failures >= breakerThreshold {
		a.b.openUntil = time.Now().Add(breakerCooldown)
		a.b.gen++
	}
}

// abandon ends an attempt that proved nothing: the client left. If it was the
// test request, the next one may test right away.
func (a attempt) abandon() {
	a.b.mu.Lock()
	defer a.b.mu.Unlock()
	if a.gen == a.b.gen && !a.b.openUntil.IsZero() {
		a.b.openUntil = time.Now()
	}
}
