package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/redis/go-redis/v9"
)

// Running more than one LoxyRouter.
//
// Most routing needs no shared state at all:
//   - Prefix routing uses rendezvous hashing, so every replica computes the
//     same owner for the same prompt from the same backend list.
//   - Warmth, VRAM, KV-cache use and queue depth are scraped from the model
//     servers, which every replica sees directly.
//
// Two things are per-process and go wrong when split across replicas:
//   - inflight counts: each replica would see only its own share of the load
//     and could push a backend past max_concurrent;
//   - conversation pins: turn 2 may land on a replica that never saw turn 1.
//
// state.backend: redis moves both into Redis. Each replica keeps its own
// inflight count per backend in a Redis hash; a Lua script sums the live
// replicas' counts and claims a slot in one atomic step, so max_concurrent
// stays a hard cap cluster-wide. Replicas heartbeat into a sorted set; counts
// from a replica that stopped heartbeating (crashed, OOM-killed) are ignored
// and cleaned up, so a dead replica can never leak slots.

// StateConfig selects where routing state lives.
type StateConfig struct {
	// Backend is "memory" (default: one replica, no dependencies) or "redis"
	// (any number of replicas share inflight counts and conversation pins).
	Backend string      `yaml:"backend"`
	Redis   RedisConfig `yaml:"redis"`

	// SyncIntervalMs is how often a replica refreshes the other replicas'
	// inflight counts for load scoring. Default 250. Slot reservation itself
	// is always exact; this only affects how fresh the load estimate is.
	SyncIntervalMs int `yaml:"sync_interval_ms"`

	// StartupWaitSecs is how long to wait for Redis at startup before giving
	// up. Default 30.
	StartupWaitSecs int `yaml:"startup_wait_secs"`

	// ReplicaID names this replica in Redis. Default: the hostname, which is
	// the pod name on Kubernetes.
	ReplicaID string `yaml:"replica_id"`
}

type RedisConfig struct {
	Addr      string `yaml:"addr"` // host:port
	Username  string `yaml:"username"`
	Password  string `yaml:"password"` // prefer LOXY_REDIS_PASSWORD
	DB        int    `yaml:"db"`
	TLS       bool   `yaml:"tls"`
	KeyPrefix string `yaml:"key_prefix"` // default "loxy"
}

func (c StateConfig) shared() bool { return strings.EqualFold(c.Backend, "redis") }

func (c StateConfig) startupWait() time.Duration {
	if c.StartupWaitSecs > 0 {
		return time.Duration(c.StartupWaitSecs) * time.Second
	}
	return 30 * time.Second
}

func (c StateConfig) syncInterval() time.Duration {
	if c.SyncIntervalMs > 0 {
		return time.Duration(c.SyncIntervalMs) * time.Millisecond
	}
	return 250 * time.Millisecond
}

const (
	heartbeatEvery = 1 * time.Second
	heartbeatTTL   = 5 * time.Second // a replica silent this long is dead
	redisOpTimeout = 200 * time.Millisecond
)

// reserveScript sums the inflight counts of live replicas for one backend and,
// if under the limit, adds one to this replica's count. Atomic in Redis.
//
//	KEYS[1] inflight hash (replica id -> count)   KEYS[2] replica heartbeat zset
//	ARGV[1] replica id   ARGV[2] limit (0 = unlimited)   ARGV[3] liveness cutoff (unix ms)
var reserveScript = redis.NewScript(`
local total = 0
local fields = redis.call('HGETALL', KEYS[1])
local cutoff = tonumber(ARGV[3])
for i = 1, #fields, 2 do
  local rid = fields[i]
  local seen = redis.call('ZSCORE', KEYS[2], rid)
  if rid == ARGV[1] or (seen and tonumber(seen) >= cutoff) then
    total = total + (tonumber(fields[i + 1]) or 0)
  else
    redis.call('HDEL', KEYS[1], rid)
  end
end
local limit = tonumber(ARGV[2])
if limit > 0 and total >= limit then
  return 0
end
redis.call('HINCRBY', KEYS[1], ARGV[1], 1)
return 1
`)

// releaseScript gives back one slot and drops the field when it reaches zero.
var releaseScript = redis.NewScript(`
local v = redis.call('HINCRBY', KEYS[1], ARGV[1], -1)
if v <= 0 then
  redis.call('HDEL', KEYS[1], ARGV[1])
end
return v
`)

// Cluster is this replica's view of the shared state in Redis.
type Cluster struct {
	rdb     redis.UniversalClient
	prefix  string // "{loxy}": the braces keep every key in one cluster slot
	replica string
	pool    *BackendPool
	sync    time.Duration
}

// NewCluster connects to Redis and registers this replica. It fails fast if
// Redis is unreachable at startup, so a misconfigured deploy is obvious.
func NewCluster(ctx context.Context, cfg StateConfig, pool *BackendPool) (*Cluster, error) {
	if cfg.Redis.Addr == "" {
		return nil, errors.New("state.backend is redis but state.redis.addr (LOXY_REDIS_ADDR) is empty")
	}
	opts := &redis.Options{
		Addr:         cfg.Redis.Addr,
		Username:     cfg.Redis.Username,
		Password:     cfg.Redis.Password,
		DB:           cfg.Redis.DB,
		DialTimeout:  2 * time.Second,
		ReadTimeout:  time.Second,
		WriteTimeout: time.Second,
		PoolSize:     64,
	}
	if cfg.Redis.TLS {
		opts.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	}
	prefix := cfg.Redis.KeyPrefix
	if prefix == "" {
		prefix = "loxy"
	}
	replica := cfg.ReplicaID
	if replica == "" {
		replica, _ = os.Hostname()
	}
	if replica == "" {
		replica = "replica-" + strconv.FormatInt(time.Now().UnixNano(), 36)
	}

	c := &Cluster{
		rdb:     redis.NewClient(opts),
		prefix:  "{" + prefix + "}",
		replica: replica,
		pool:    pool,
		sync:    cfg.syncInterval(),
	}
	if err := c.waitForRedis(ctx, cfg.Redis.Addr, cfg.startupWait()); err != nil {
		return nil, err
	}
	if err := c.heartbeat(ctx); err != nil {
		return nil, fmt.Errorf("redis heartbeat: %w", err)
	}
	c.clearOwnCounts(ctx) // a reused replica id must not inherit old slots
	slog.Info("shared state: redis", "addr", cfg.Redis.Addr, "replica", replica, "prefix", prefix)
	return c, nil
}

// waitForRedis pings with backoff for up to wait. On a fresh install Redis and
// LoxyRouter start together; without this, LoxyRouter would exit and
// crash-loop until Redis is up.
func (c *Cluster) waitForRedis(ctx context.Context, addr string, wait time.Duration) error {
	deadline := time.Now().Add(wait)
	backoff := 250 * time.Millisecond
	for attempt := 1; ; attempt++ {
		pingCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
		err := c.rdb.Ping(pingCtx).Err()
		cancel()
		if err == nil {
			return nil
		}
		if time.Now().Add(backoff).After(deadline) || ctx.Err() != nil {
			return fmt.Errorf("redis %s unreachable after %s: %w", addr, wait, err)
		}
		slog.Info("waiting for redis", "addr", addr, "attempt", attempt, "err", err.Error())
		sleepCtx(ctx, backoff)
		backoff = min(backoff*2, 4*time.Second)
	}
}

func (c *Cluster) replicasKey() string               { return c.prefix + ":replicas" }
func (c *Cluster) inflightKey(backend string) string { return c.prefix + ":inflight:" + backend }
func (c *Cluster) convKey(id string) string          { return c.prefix + ":conv:" + id }

func nowMs() int64 { return time.Now().UnixMilli() }

func (c *Cluster) cutoff() int64 { return nowMs() - heartbeatTTL.Milliseconds() }

func (c *Cluster) heartbeat(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, redisOpTimeout)
	defer cancel()
	pipe := c.rdb.Pipeline()
	pipe.ZAdd(ctx, c.replicasKey(), redis.Z{Score: float64(nowMs()), Member: c.replica})
	// Forget replicas dead for a long time so the set stays small.
	pipe.ZRemRangeByScore(ctx, c.replicasKey(), "-inf", strconv.FormatInt(nowMs()-10*heartbeatTTL.Milliseconds(), 10))
	_, err := pipe.Exec(ctx)
	return err
}

func (c *Cluster) clearOwnCounts(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	iter := c.rdb.Scan(ctx, 0, c.prefix+":inflight:*", 200).Iterator()
	for iter.Next(ctx) {
		c.rdb.HDel(ctx, iter.Val(), c.replica)
	}
}

// Run keeps the heartbeat alive and refreshes other replicas' inflight counts
// into each Backend until ctx ends, then deregisters this replica.
func (c *Cluster) Run(ctx context.Context) {
	hb := time.NewTicker(heartbeatEvery)
	syncT := time.NewTicker(c.sync)
	defer hb.Stop()
	defer syncT.Stop()
	for {
		select {
		case <-ctx.Done():
			c.leave()
			return
		case <-hb.C:
			if err := c.heartbeat(ctx); err != nil {
				slog.Warn("redis heartbeat failed", "err", err.Error())
			}
		case <-syncT.C:
			c.syncRemote(ctx)
		}
	}
}

// syncRemote stores, per backend, the inflight count held by OTHER live
// replicas, so scoring and capacity checks see cluster-wide load.
func (c *Cluster) syncRemote(ctx context.Context) {
	backends := c.pool.All()
	if len(backends) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, redisOpTimeout)
	defer cancel()

	pipe := c.rdb.Pipeline()
	live := pipe.ZRangeByScore(ctx, c.replicasKey(), &redis.ZRangeBy{
		Min: strconv.FormatInt(c.cutoff(), 10), Max: "+inf",
	})
	counts := make([]*redis.MapStringStringCmd, len(backends))
	for i, b := range backends {
		counts[i] = pipe.HGetAll(ctx, c.inflightKey(b.Name))
	}
	if _, err := pipe.Exec(ctx); err != nil && !errors.Is(err, redis.Nil) {
		slog.Debug("redis sync failed", "err", err.Error())
		return
	}
	alive := make(map[string]bool)
	for _, id := range live.Val() {
		alive[id] = true
	}
	for i, b := range backends {
		var remote int64
		for rid, v := range counts[i].Val() {
			if rid == c.replica || !alive[rid] {
				continue
			}
			n, _ := strconv.ParseInt(v, 10, 64)
			remote += n
		}
		b.remoteInflight.Store(remote)
	}
}

// leave removes this replica's heartbeat and counts on shutdown, so the
// others stop counting it immediately instead of after heartbeatTTL.
func (c *Cluster) leave() {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c.rdb.ZRem(ctx, c.replicasKey(), c.replica)
	c.clearOwnCounts(ctx)
	c.rdb.Close()
}

// Reserve claims one slot on backend across the whole cluster. limit <= 0
// means unlimited.
func (c *Cluster) Reserve(backend string, limit int) (bool, error) {
	ctx, cancel := context.WithTimeout(context.Background(), redisOpTimeout)
	defer cancel()
	n, err := reserveScript.Run(ctx, c.rdb,
		[]string{c.inflightKey(backend), c.replicasKey()},
		c.replica, limit, c.cutoff()).Int()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// Release gives back a slot claimed by Reserve.
func (c *Cluster) Release(backend string) {
	ctx, cancel := context.WithTimeout(context.Background(), redisOpTimeout)
	defer cancel()
	if err := releaseScript.Run(ctx, c.rdb, []string{c.inflightKey(backend)}, c.replica).Err(); err != nil {
		// The count self-heals: if this replica dies its field is dropped, and
		// a restart under the same id clears it.
		slog.Warn("redis release failed", "backend", backend, "err", err.Error())
	}
}

// RedisConvStore keeps conversation pins in Redis so any replica can route
// turn N+1 to the backend that served turn N.
type RedisConvStore struct {
	c   *Cluster
	ttl time.Duration
}

func (c *Cluster) ConvStore(ttl time.Duration) *RedisConvStore {
	return &RedisConvStore{c: c, ttl: ttl}
}

func (s *RedisConvStore) Get(id string) (string, bool) {
	if id == "" {
		return "", false
	}
	ctx, cancel := context.WithTimeout(context.Background(), redisOpTimeout)
	defer cancel()
	v, err := s.c.rdb.Get(ctx, s.c.convKey(id)).Result()
	if err != nil {
		return "", false // miss or Redis trouble: fall back to normal scoring
	}
	return v, true
}

func (s *RedisConvStore) Set(id, backend string) {
	if id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), redisOpTimeout)
	defer cancel()
	if err := s.c.rdb.Set(ctx, s.c.convKey(id), backend, s.ttl).Err(); err != nil {
		slog.Debug("redis conversation set failed", "err", err.Error())
	}
}
