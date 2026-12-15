package main

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/go-zeromq/zmq4"
	"github.com/vmihailenco/msgpack/v5"
)

// KVEventsConfig turns on exact KV-cache routing: LoxyRouter subscribes to
// each vLLM backend's KV cache events (ZMQ) and routes a request to the pod
// that really holds the longest prefix of it.
//
// vLLM side (each server):
//
//	--kv-events-config '{"enable_kv_cache_events":true,"publisher":"zmq","endpoint":"tcp://*:5557"}'
//
// Backends without events (Ollama, or vLLM without the flag) keep using the
// hash-based prefix routing, so mixed fleets work.
type KVEventsConfig struct {
	Enabled bool `yaml:"enabled"`

	// Port vLLM publishes on; LoxyRouter connects to tcp://<backend host>:Port.
	// A backend's kv_events_endpoint overrides this. Default 5557.
	Port int `yaml:"port"`

	// Topic prefix to subscribe to. Default "" (everything).
	Topic string `yaml:"topic"`

	// TokenizeTimeoutMs bounds the call to a backend's /tokenize that turns a
	// request into token IDs. On timeout or error routing falls back to the
	// hash. Default 500.
	TokenizeTimeoutMs int `yaml:"tokenize_timeout_ms"`
}

func (c KVEventsConfig) port() int {
	if c.Port > 0 {
		return c.Port
	}
	return 5557
}

func (c KVEventsConfig) tokenizeTimeout() time.Duration {
	if c.TokenizeTimeoutMs > 0 {
		return time.Duration(c.TokenizeTimeoutMs) * time.Millisecond
	}
	return 500 * time.Millisecond
}

// KVEvents keeps one subscription per vLLM backend, following the pool as
// backends come and go.
type KVEvents struct {
	cfg   KVEventsConfig
	pool  *BackendPool
	index *KVIndex

	mu   sync.Mutex
	subs map[string]kvSub // backend name -> subscription
}

type kvSub struct {
	endpoint string
	cancel   context.CancelFunc
}

func NewKVEvents(cfg KVEventsConfig, pool *BackendPool, index *KVIndex) *KVEvents {
	return &KVEvents{cfg: cfg, pool: pool, index: index, subs: map[string]kvSub{}}
}

// endpoint is where backend b publishes events, or "" if it doesn't.
func (k *KVEvents) endpoint(b *Backend) string {
	if b.kvEventsEndpoint != "" {
		return b.kvEventsEndpoint
	}
	if b.Type != "vllm" {
		return ""
	}
	u, err := url.Parse(b.URL)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return "tcp://" + net.JoinHostPort(u.Hostname(), strconv.Itoa(k.cfg.port()))
}

// Run reconciles subscriptions with the pool every second until ctx ends.
func (k *KVEvents) Run(ctx context.Context) {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		k.reconcile(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (k *KVEvents) reconcile(ctx context.Context) {
	want := map[string]string{}
	for _, b := range k.pool.All() {
		if ep := k.endpoint(b); ep != "" {
			want[b.Name] = ep
		}
	}
	k.mu.Lock()
	defer k.mu.Unlock()
	for name, s := range k.subs {
		if want[name] != s.endpoint {
			s.cancel()
			delete(k.subs, name)
			k.index.Clear(name)
		}
	}
	for name, ep := range want {
		if _, ok := k.subs[name]; ok {
			continue
		}
		sctx, cancel := context.WithCancel(ctx)
		k.subs[name] = kvSub{endpoint: ep, cancel: cancel}
		go k.subscribe(sctx, name, ep)
	}
}

// subscribe reads one backend's events until ctx ends, reconnecting with
// backoff. Every (re)connect starts from an empty view of that backend: events
// sent while we were away are gone, and a stale entry is worse than none.
func (k *KVEvents) subscribe(ctx context.Context, backend, endpoint string) {
	backoff := 500 * time.Millisecond
	for ctx.Err() == nil {
		k.index.Clear(backend)
		sub := zmq4.NewSub(ctx, zmq4.WithDialerRetry(time.Second), zmq4.WithDialerMaxRetries(-1),
			zmq4.WithAutomaticReconnect(true))
		err := sub.Dial(endpoint)
		if err == nil {
			err = sub.SetOption(zmq4.OptionSubscribe, k.cfg.Topic)
		}
		if err == nil {
			slog.Info("kv events: subscribed", "backend", backend, "endpoint", endpoint)
			backoff = 500 * time.Millisecond
			for ctx.Err() == nil {
				msg, rerr := sub.Recv()
				if rerr != nil {
					err = rerr
					break
				}
				k.handle(backend, msg.Frames)
			}
		}
		sub.Close()
		if ctx.Err() != nil {
			break
		}
		slog.Warn("kv events: subscription lost, retrying", "backend", backend, "err", fmt.Sprint(err))
		sleepCtx(ctx, backoff)
		backoff = min(backoff*2, 10*time.Second)
	}
	k.index.Clear(backend)
}

// maxMissedEvents is how many lost messages a backend's view survives. An
// engine announces a block only when it stores it, so after a reset a popular
// prompt that stays cached would be invisible until it is evicted. Keeping the
// view risks a few entries whose removal was missed, each costing a slower
// request at worst. After a long outage most of the view is suspect, so reset.
const maxMissedEvents = 256

// handle applies one ZMQ message: [topic, seq (8 bytes big endian), payload].
func (k *KVEvents) handle(backend string, frames [][]byte) {
	if len(frames) < 3 {
		return
	}
	if len(frames[1]) == 8 {
		seq := binary.BigEndian.Uint64(frames[1])
		missed, restarted := k.index.observeSeq(backend, seq)
		switch {
		case restarted || missed > maxMissedEvents:
			slog.Warn("kv events: engine restarted or too many events missed, resetting backend view",
				"backend", backend, "missed", missed)
			k.index.Clear(backend)
			k.index.observeSeq(backend, seq)
		case missed > 0:
			slog.Warn("kv events: missed events, keeping the rest", "backend", backend, "missed", missed)
		}
	}
	events, err := decodeKVBatch(frames[2])
	if err != nil {
		slog.Debug("kv events: undecodable batch", "backend", backend, "err", err.Error())
		return
	}
	for _, ev := range events {
		switch ev.kind {
		case "BlockStored":
			k.index.Stored(backend, ev)
		case "BlockRemoved":
			k.index.Removed(backend, ev.hashes, ev.tier)
		case "AllBlocksCleared":
			k.index.Clear(backend)
		}
	}
}

// kvEvent is a decoded vLLM KV cache event.
type kvEvent struct {
	kind      string
	hashes    []string
	parent    string // hash of the block before hashes[0]; "" = start of a prompt
	tokens    []uint32
	blockSize int
	lora      string
	tier      string   // "GPU", "CPU", ...; "" = unspecified
	extra     []string // per block: what else identifies it (see extraKeys); "" = nothing
}

// decodeKVBatch decodes a msgpack EventBatch [ts, events, dp_rank?]. Events
// come in two encodings: positional arrays (vLLM before PR #42892 and the
// llm-d simulator's default) or maps with a "type" field (newer vLLM).
func decodeKVBatch(payload []byte) ([]kvEvent, error) {
	var raw any
	if err := msgpack.Unmarshal(payload, &raw); err != nil {
		return nil, err
	}
	batch, ok := raw.([]any)
	if !ok || len(batch) < 2 {
		return nil, fmt.Errorf("batch is %T, want array", raw)
	}
	list, ok := batch[1].([]any)
	if !ok {
		return nil, fmt.Errorf("events is %T, want array", batch[1])
	}
	out := make([]kvEvent, 0, len(list))
	for _, e := range list {
		var ev kvEvent
		switch v := e.(type) {
		case []any: // [tag, block_hashes, parent, token_ids, block_size, lora_id, medium, lora_name, extra_keys, ...]
			if len(v) == 0 {
				continue
			}
			ev.kind = asString(v[0])
			switch ev.kind {
			case "BlockStored":
				if len(v) < 5 {
					continue
				}
				ev.hashes = hashKeys(v[1])
				ev.parent = hashKey(v[2])
				ev.tokens = asTokens(v[3])
				ev.blockSize = asInt(v[4])
				if len(v) > 6 {
					ev.tier = asString(v[6])
				}
				if len(v) > 7 {
					ev.lora = asString(v[7])
				}
				if len(v) > 8 {
					ev.extra = extraKeys(v[8], ev.lora)
				}
			case "BlockRemoved":
				if len(v) > 1 {
					ev.hashes = hashKeys(v[1])
				}
				if len(v) > 2 {
					ev.tier = asString(v[2])
				}
			}
		case map[string]any:
			ev.kind = asString(v["type"])
			ev.hashes = hashKeys(v["block_hashes"])
			ev.parent = hashKey(v["parent_block_hash"])
			ev.tokens = asTokens(v["token_ids"])
			ev.blockSize = asInt(v["block_size"])
			ev.lora = asString(v["lora_name"])
			ev.tier = asString(v["medium"])
			ev.extra = extraKeys(v["extra_keys"], ev.lora)
		default:
			continue
		}
		out = append(out, ev)
	}
	return out, nil
}

// extraKeys flattens an event's extra_keys (per block: image hashes, cache
// salt, ...) to one string per block. The adapter name is left out: vLLM lists
// it here too, but the chain root already covers it.
func extraKeys(v any, lora string) []string {
	list, _ := v.([]any)
	out := make([]string, len(list))
	for i, block := range list {
		items, _ := block.([]any)
		if lora != "" && len(items) > 0 && asString(items[0]) == lora {
			items = items[1:]
		}
		if len(items) > 0 {
			out[i] = fmt.Sprintf("%q", items)
		}
	}
	return out
}

// hashKey turns an engine block hash (int or bytes) into a map key. nil and
// 0 mean "no parent" (the array encoding uses 0 for none).
func hashKey(v any) string {
	switch h := v.(type) {
	case nil:
		return ""
	case []byte:
		return "b" + hex.EncodeToString(h)
	case string:
		return "s" + h
	}
	if n, ok := asUint64(v); ok {
		if n == 0 {
			return ""
		}
		return strconv.FormatUint(n, 10)
	}
	return ""
}

func hashKeys(v any) []string {
	list, _ := v.([]any)
	out := make([]string, 0, len(list))
	for _, h := range list {
		out = append(out, hashKey(h))
	}
	return out
}

func asUint64(v any) (uint64, bool) {
	switch n := v.(type) {
	case int8:
		return uint64(n), true
	case int16:
		return uint64(n), true
	case int32:
		return uint64(n), true
	case int64:
		return uint64(n), true
	case int:
		return uint64(n), true
	case uint8:
		return uint64(n), true
	case uint16:
		return uint64(n), true
	case uint32:
		return uint64(n), true
	case uint64:
		return n, true
	case uint:
		return uint64(n), true
	}
	return 0, false
}

func asInt(v any) int {
	n, _ := asUint64(v)
	return int(n)
}

func asString(v any) string {
	s, _ := v.(string)
	return s
}

func asTokens(v any) []uint32 {
	list, _ := v.([]any)
	out := make([]uint32, 0, len(list))
	for _, t := range list {
		n, _ := asUint64(t)
		out = append(out, uint32(n))
	}
	return out
}
