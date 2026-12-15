package main

import (
	"encoding/binary"
	"hash/fnv"
	"slices"
	"strings"
	"sync"
)

// KVIndex is a live map of which backend holds which prompt blocks in its KV
// cache, built from the engines' own cache events (see kvevents.go). Routing
// on it is exact: when vLLM evicts a block the index forgets it, so a request
// is never sent to a pod that "should" have its prefix but has dropped it,
// which is where hash-based (estimated) prefix routing goes wrong under cache
// pressure.
//
// Keys are LoxyRouter's own hash chain over token IDs, not vLLM's block
// hashes: vLLM's hash depends on a per-process random seed and a configurable
// algorithm, but every BlockStored event carries the block's token IDs, so we
// rebuild a chain we control:
//
//	key(block 0) = H(root(lora), tokens[0:bs])
//	key(block i) = H(key(block i-1), tokens[i*bs:(i+1)*bs], extra)
//
// extra is whatever besides the tokens makes the block unique to the engine,
// such as the hash of an image whose placeholder tokens it covers. Requests are
// hashed without it, so such blocks (and those after them) never match.
//
// Hashing a request's tokens the same way finds its cached blocks. vLLM's own
// hash is kept only to resolve each event's parent block and later removals.
type KVIndex struct {
	mu     sync.RWMutex
	pods   map[string]*podBlocks     // backend name -> its blocks
	blocks map[uint64]map[string]int // chain key -> backend -> how many of its blocks have this key
}

type podBlocks struct {
	keys      map[string]*heldBlock // engine block hash -> block
	blockSize int
	lastSeq   uint64
	seen      bool // lastSeq is valid
}

// heldBlock is one engine block. The engine can hold copies (on the GPU and,
// with offloading, in CPU memory; or twice in one place) and reports each copy
// coming and going, so the block is gone only when the last copy is.
type heldBlock struct {
	key   uint64
	tiers []string // one entry per copy
}

// defaultTier is where a block is when the event doesn't say.
const defaultTier = "gpu"

func normalizeTier(t string) string {
	if t == "" {
		return defaultTier
	}
	return strings.ToLower(t)
}

func NewKVIndex() *KVIndex {
	return &KVIndex{pods: map[string]*podBlocks{}, blocks: map[uint64]map[string]int{}}
}

// chainRoot starts a chain. Blocks computed under a LoRA adapter are a
// different cache from the base model's, so the adapter name seeds the root.
func chainRoot(lora string) uint64 {
	h := fnv.New64a()
	h.Write([]byte("loxy-kv\x00"))
	h.Write([]byte(lora))
	return h.Sum64()
}

func chainNext(parent uint64, tokens []uint32, extra string) uint64 {
	h := fnv.New64a()
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], parent)
	h.Write(b[:])
	var t [4]byte
	for _, tok := range tokens {
		binary.LittleEndian.PutUint32(t[:], tok)
		h.Write(t[:])
	}
	h.Write([]byte(extra))
	return splitmix64(h.Sum64())
}

func (x *KVIndex) pod(name string) *podBlocks {
	p := x.pods[name]
	if p == nil {
		p = &podBlocks{keys: map[string]*heldBlock{}}
		x.pods[name] = p
	}
	return p
}

func (x *KVIndex) add(key uint64, pod string) {
	s := x.blocks[key]
	if s == nil {
		s = map[string]int{}
		x.blocks[key] = s
	}
	s[pod]++
}

func (x *KVIndex) drop(key uint64, pod string) {
	if s := x.blocks[key]; s != nil {
		if s[pod]--; s[pod] <= 0 {
			delete(s, pod)
		}
		if len(s) == 0 {
			delete(x.blocks, key)
		}
	}
}

// Stored records the blocks of a BlockStored event. Blocks whose
// parent we never saw (stored before we subscribed) can't be placed in the
// chain, so they are skipped; they are simply not routable.
func (x *KVIndex) Stored(pod string, ev kvEvent) {
	if ev.blockSize <= 0 || len(ev.hashes) == 0 {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.pod(pod)
	p.blockSize = ev.blockSize

	key := chainRoot(ev.lora)
	if ev.parent != "" {
		held, ok := p.keys[ev.parent]
		if !ok {
			return
		}
		key = held.key
	}
	tier := normalizeTier(ev.tier)
	for i, h := range ev.hashes {
		lo, hi := i*ev.blockSize, (i+1)*ev.blockSize
		if hi > len(ev.tokens) {
			return // partial block: vLLM only caches full ones
		}
		extra := ""
		if i < len(ev.extra) {
			extra = ev.extra[i]
		}
		key = chainNext(key, ev.tokens[lo:hi], extra)
		held := p.keys[h]
		if held == nil {
			held = &heldBlock{key: key}
			p.keys[h] = held
			x.add(key, pod)
		}
		held.tiers = append(held.tiers, tier)
	}
}

// Removed records that a copy of each block left tier.
func (x *KVIndex) Removed(pod string, hashes []string, tier string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.pods[pod]
	if p == nil {
		return
	}
	tier = normalizeTier(tier)
	for _, h := range hashes {
		held := p.keys[h]
		if held == nil {
			continue
		}
		i := slices.Index(held.tiers, tier)
		if i < 0 {
			continue
		}
		held.tiers = slices.Delete(held.tiers, i, i+1)
		if len(held.tiers) == 0 {
			delete(p.keys, h)
			x.drop(held.key, pod)
		}
	}
}

// Clear forgets everything a pod holds: its cache was reset, we may have
// missed events, or the pod is gone.
func (x *KVIndex) Clear(pod string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.pods[pod]
	if p == nil {
		return
	}
	for _, held := range p.keys {
		x.drop(held.key, pod)
	}
	delete(x.pods, pod)
}

// observeSeq tracks a pod's event sequence numbers. It reports how many
// messages were missed, or that the engine restarted (numbering went back).
func (x *KVIndex) observeSeq(pod string, seq uint64) (missed uint64, restarted bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.pod(pod)
	if p.seen {
		if seq <= p.lastSeq {
			restarted = true
		} else {
			missed = seq - p.lastSeq - 1
		}
	}
	p.lastSeq, p.seen = seq, true
	return missed, restarted
}

// Reporting says whether the pod sends cache events (has a block size).
func (x *KVIndex) Reporting(pod string) bool {
	x.mu.RLock()
	defer x.mu.RUnlock()
	p := x.pods[pod]
	return p != nil && p.blockSize > 0
}

// Match returns, for each pod, how many leading tokens of the request it holds
// in cache (whole blocks only).
func (x *KVIndex) Match(tokens []uint32, lora string, pods []string) map[string]int {
	x.mu.RLock()
	defer x.mu.RUnlock()
	out := make(map[string]int, len(pods))
	// Pods may use different block sizes; walk the chain once per size.
	bySize := map[int][]string{}
	for _, name := range pods {
		if p := x.pods[name]; p != nil && p.blockSize > 0 {
			bySize[p.blockSize] = append(bySize[p.blockSize], name)
		}
	}
	for bs, group := range bySize {
		alive := map[string]bool{}
		for _, n := range group {
			alive[n] = true
		}
		key := chainRoot(lora)
		for i := 0; (i+1)*bs <= len(tokens) && len(alive) > 0; i++ {
			key = chainNext(key, tokens[i*bs:(i+1)*bs], "")
			holders := x.blocks[key]
			for n := range alive {
				if _, ok := holders[n]; ok {
					out[n] = (i + 1) * bs
				} else {
					delete(alive, n)
				}
			}
		}
	}
	return out
}

// Size reports indexed blocks per pod, for /metrics.
func (x *KVIndex) Size() map[string]int {
	x.mu.RLock()
	defer x.mu.RUnlock()
	out := make(map[string]int, len(x.pods))
	for n, p := range x.pods {
		out[n] = len(p.keys)
	}
	return out
}
