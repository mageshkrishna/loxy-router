package main

import (
	"encoding/binary"
	"hash/fnv"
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
//	key(block i) = H(key(block i-1), tokens[i*bs:(i+1)*bs])
//
// Hashing a request's tokens the same way finds its cached blocks. vLLM's own
// hash is kept only to resolve each event's parent block and later removals.
type KVIndex struct {
	mu     sync.RWMutex
	pods   map[string]*podBlocks          // backend name -> its blocks
	blocks map[uint64]map[string]struct{} // chain key -> backends holding it
}

type podBlocks struct {
	keys      map[string]uint64 // engine block hash -> chain key
	blockSize int
	lastSeq   uint64
	seen      bool // lastSeq is valid
}

func NewKVIndex() *KVIndex {
	return &KVIndex{pods: map[string]*podBlocks{}, blocks: map[uint64]map[string]struct{}{}}
}

// chainRoot starts a chain. Blocks computed under a LoRA adapter are a
// different cache from the base model's, so the adapter name seeds the root.
func chainRoot(lora string) uint64 {
	h := fnv.New64a()
	h.Write([]byte("loxy-kv\x00"))
	h.Write([]byte(lora))
	return h.Sum64()
}

func chainNext(parent uint64, tokens []uint32) uint64 {
	h := fnv.New64a()
	var b [8]byte
	binary.LittleEndian.PutUint64(b[:], parent)
	h.Write(b[:])
	var t [4]byte
	for _, tok := range tokens {
		binary.LittleEndian.PutUint32(t[:], tok)
		h.Write(t[:])
	}
	return splitmix64(h.Sum64())
}

func (x *KVIndex) pod(name string) *podBlocks {
	p := x.pods[name]
	if p == nil {
		p = &podBlocks{keys: map[string]uint64{}}
		x.pods[name] = p
	}
	return p
}

func (x *KVIndex) add(key uint64, pod string) {
	s := x.blocks[key]
	if s == nil {
		s = map[string]struct{}{}
		x.blocks[key] = s
	}
	s[pod] = struct{}{}
}

func (x *KVIndex) drop(key uint64, pod string) {
	if s := x.blocks[key]; s != nil {
		delete(s, pod)
		if len(s) == 0 {
			delete(x.blocks, key)
		}
	}
}

// Stored records blocks a pod just cached. parent is the engine hash of the
// block before the first one ("" for the start of a prompt). Blocks whose
// parent we never saw (stored before we subscribed) can't be placed in the
// chain, so they are skipped; they are simply not routable.
func (x *KVIndex) Stored(pod string, hashes []string, parent string, tokens []uint32, blockSize int, lora string) {
	if blockSize <= 0 || len(hashes) == 0 {
		return
	}
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.pod(pod)
	p.blockSize = blockSize

	key := chainRoot(lora)
	if parent != "" {
		k, ok := p.keys[parent]
		if !ok {
			return
		}
		key = k
	}
	for i, h := range hashes {
		lo, hi := i*blockSize, (i+1)*blockSize
		if hi > len(tokens) {
			return // partial block: vLLM only caches full ones
		}
		key = chainNext(key, tokens[lo:hi])
		p.keys[h] = key
		x.add(key, pod)
	}
}

// Removed records blocks a pod evicted.
func (x *KVIndex) Removed(pod string, hashes []string) {
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.pods[pod]
	if p == nil {
		return
	}
	for _, h := range hashes {
		if key, ok := p.keys[h]; ok {
			delete(p.keys, h)
			x.drop(key, pod)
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
	for _, key := range p.keys {
		x.drop(key, pod)
	}
	delete(x.pods, pod)
}

// observeSeq tracks a pod's event sequence numbers and reports a gap: a
// missed BlockRemoved would leave a stale entry, so the caller clears the pod.
func (x *KVIndex) observeSeq(pod string, seq uint64) (gap bool) {
	x.mu.Lock()
	defer x.mu.Unlock()
	p := x.pod(pod)
	gap = p.seen && seq != p.lastSeq+1
	p.lastSeq, p.seen = seq, true
	return gap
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
			key = chainNext(key, tokens[i*bs:(i+1)*bs])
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
