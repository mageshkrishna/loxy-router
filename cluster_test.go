package main

import (
	"context"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// replica builds one LoxyRouter replica's shared-state view against mr, with
// its own pool holding a backend "gpu-1" capped at limit.
func replica(t *testing.T, mr *miniredis.Miniredis, id string, limit int) (*Cluster, *Scheduler, *Backend) {
	t.Helper()
	pool := NewBackendPool([]BackendConfig{{Name: "gpu-1", URL: "http://10.0.0.1:8000", MaxConcurrent: limit}}, "")
	b := pool.All()[0]
	b.setStatus(StatusUp)
	c, err := NewCluster(context.Background(), StateConfig{
		Backend: "redis", ReplicaID: id, Redis: RedisConfig{Addr: mr.Addr()},
	}, pool)
	if err != nil {
		t.Fatal(err)
	}
	sched := NewScheduler(pool, NewStateStore(), nil)
	sched.SetCluster(c, c.ConvStore(conversationTTL))
	return c, sched, b
}

func mustReserve(t *testing.T, s *Scheduler, b *Backend) *Reservation {
	t.Helper()
	r, ok := s.Reserve(b)
	if !ok {
		t.Fatal("reserve failed, want success")
	}
	return r
}

// max_concurrent is a cap across replicas, not per replica.
func TestClusterCapIsGlobal(t *testing.T) {
	mr := miniredis.RunT(t)
	_, schedA, bA := replica(t, mr, "a", 3)
	_, schedB, bB := replica(t, mr, "b", 3)

	ra := mustReserve(t, schedA, bA)
	mustReserve(t, schedA, bA)
	mustReserve(t, schedB, bB)
	if _, ok := schedB.Reserve(bB); ok {
		t.Fatal("4th slot granted on a backend capped at 3 across replicas")
	}
	ra.Release()
	if _, ok := schedB.Reserve(bB); !ok {
		t.Fatal("slot freed by replica a was not reusable by replica b")
	}
}

// Many goroutines on several replicas racing for the last slots never push the
// backend past its cap: the Lua check-and-claim is atomic.
func TestClusterCapUnderRace(t *testing.T) {
	mr := miniredis.RunT(t)
	const limit = 5
	type rep struct {
		s *Scheduler
		b *Backend
	}
	var reps []rep
	for _, id := range []string{"a", "b", "c"} {
		_, s, b := replica(t, mr, id, limit)
		reps = append(reps, rep{s, b})
	}
	var granted atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 60; i++ {
		wg.Add(1)
		go func(r rep) {
			defer wg.Done()
			if _, ok := r.s.Reserve(r.b); ok {
				granted.Add(1)
			}
		}(reps[i%len(reps)])
	}
	wg.Wait()
	if got := granted.Load(); got != limit {
		t.Fatalf("granted %d slots across replicas, want exactly %d", got, limit)
	}
}

// A replica that stops heartbeating (crash, OOM kill) must not hold slots.
func TestClusterDeadReplicaSlotsAreFreed(t *testing.T) {
	mr := miniredis.RunT(t)
	cA, schedA, bA := replica(t, mr, "a", 2)
	_, schedB, bB := replica(t, mr, "b", 2)
	mustReserve(t, schedA, bA)
	mustReserve(t, schedA, bA)
	if _, ok := schedB.Reserve(bB); ok {
		t.Fatal("backend should be full")
	}

	// Replica a "dies": its last heartbeat is older than the TTL.
	ctx := context.Background()
	stale := float64(nowMs() - 2*heartbeatTTL.Milliseconds())
	if err := cA.rdb.ZAdd(ctx, cA.replicasKey(), redis.Z{Score: stale, Member: "a"}).Err(); err != nil {
		t.Fatal(err)
	}
	if _, ok := schedB.Reserve(bB); !ok {
		t.Fatal("dead replica's slots still counted")
	}
	if mr.HGet(cA.inflightKey("gpu-1"), "a") != "" {
		t.Fatal("dead replica's count should be cleaned up")
	}
}

// Each replica sees the others' load for scoring, but not its own twice.
func TestClusterSyncRemote(t *testing.T) {
	mr := miniredis.RunT(t)
	cA, schedA, bA := replica(t, mr, "a", 0)
	cB, _, bB := replica(t, mr, "b", 0)
	mustReserve(t, schedA, bA)
	mustReserve(t, schedA, bA)

	cB.syncRemote(context.Background())
	if got := bB.RemoteInflight(); got != 2 {
		t.Fatalf("replica b sees %d remote inflight, want 2", got)
	}
	if got := bB.TotalInflight(); got != 2 {
		t.Fatalf("replica b total inflight %d, want 2", got)
	}
	cA.syncRemote(context.Background())
	if got := bA.RemoteInflight(); got != 0 {
		t.Fatalf("replica a counts its own requests as remote: %d", got)
	}
}

// Turn 2 of a conversation routes back even when it hits another replica.
func TestClusterConversationPinsAreShared(t *testing.T) {
	mr := miniredis.RunT(t)
	cA, _, _ := replica(t, mr, "a", 0)
	cB, _, _ := replica(t, mr, "b", 0)
	cA.ConvStore(conversationTTL).Set("conv-42", "gpu-1")
	got, ok := cB.ConvStore(conversationTTL).Get("conv-42")
	if !ok || got != "gpu-1" {
		t.Fatalf("replica b got %q,%v for a pin set by a", got, ok)
	}
	if ttl := mr.TTL(cA.convKey("conv-42")); ttl <= 0 {
		t.Fatal("conversation pin must expire")
	}
}

// A graceful shutdown hands its slots back at once.
func TestClusterLeaveClearsCounts(t *testing.T) {
	mr := miniredis.RunT(t)
	cA, schedA, bA := replica(t, mr, "a", 0)
	mustReserve(t, schedA, bA)
	key := cA.inflightKey("gpu-1")
	cA.leave()
	if mr.HGet(key, "a") != "" {
		t.Fatal("leave must remove this replica's counts")
	}
	if _, err := mr.ZScore(cA.replicasKey(), "a"); err == nil {
		t.Fatal("leave must remove the heartbeat")
	}
}

// If Redis goes away, routing keeps working on local counts.
func TestClusterFailsOpenWhenRedisDown(t *testing.T) {
	mr := miniredis.RunT(t)
	_, sched, b := replica(t, mr, "a", 1)
	mr.Close()
	r, ok := sched.Reserve(b)
	if !ok {
		t.Fatal("reserve must fall back to the local count when Redis is down")
	}
	if r.shared {
		t.Fatal("fallback reservation must not be marked shared")
	}
	if _, ok := sched.Reserve(b); ok {
		t.Fatal("local fallback must still enforce max_concurrent")
	}
	r.Release()
	if b.Inflight() != 0 {
		t.Fatal("release of a fallback reservation must free the local slot")
	}
}

// Redis starting a moment after LoxyRouter (fresh install) must not be fatal.
func TestClusterWaitsForRedisAtStartup(t *testing.T) {
	mr := miniredis.NewMiniRedis()
	addr := "127.0.0.1:" + freePort(t)
	go func() {
		time.Sleep(700 * time.Millisecond)
		if err := mr.StartAddr(addr); err != nil {
			t.Error(err)
		}
	}()
	t.Cleanup(mr.Close)
	pool := NewBackendPool(nil, "")
	if _, err := NewCluster(context.Background(), StateConfig{
		Backend: "redis", ReplicaID: "a", StartupWaitSecs: 10, Redis: RedisConfig{Addr: addr},
	}, pool); err != nil {
		t.Fatalf("should have waited for redis: %v", err)
	}
}

func TestClusterGivesUpWhenRedisNeverComes(t *testing.T) {
	addr := "127.0.0.1:" + freePort(t)
	start := time.Now()
	_, err := NewCluster(context.Background(), StateConfig{
		Backend: "redis", StartupWaitSecs: 1, Redis: RedisConfig{Addr: addr},
	}, NewBackendPool(nil, ""))
	if err == nil {
		t.Fatal("want an error when redis never comes up")
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("startup wait not bounded")
	}
}

func freePort(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return strconv.Itoa(l.Addr().(*net.TCPAddr).Port)
}

func TestNewClusterNeedsAddr(t *testing.T) {
	if _, err := NewCluster(context.Background(), StateConfig{Backend: "redis"}, NewBackendPool(nil, "")); err == nil {
		t.Fatal("want an error without a Redis address")
	}
}
