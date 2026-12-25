package olarchive

import (
	"sync"
	"sync/atomic"
)

const (
	cacheShards      = 16
	cacheShardMask   = cacheShards - 1
	cacheSlotsPerShd = 16
	cacheSlotBytes   = 20 * 1024 // 20 KiB per slot; 256 slots = 5 MiB contiguous noscan slab
)

// cacheSlot holds fixed value metadata with zero Go pointers (noscan).
type cacheSlot struct {
	blockOffset uint64
	length      uint32
	valid       uint32
	stamp       atomic.Uint64
}

type blockCacheShard struct {
	mu    sync.RWMutex
	clock atomic.Uint64
	slots [cacheSlotsPerShd]cacheSlot
	slab  []byte // contiguous slice of the global noscan backing array
}

// blockCache is a 16-shard lock-striped LRU cache storing uncompressed WorksData
// blocks in a single contiguous pointer-free byte slab (noscan to Go's GC).
type blockCache struct {
	shards [cacheShards]blockCacheShard
}

func (c *blockCache) init() {
	const shardBytes = cacheSlotsPerShd * cacheSlotBytes
	backing := make([]byte, cacheShards*shardBytes)
	for i := range cacheShards {
		c.shards[i].slab = backing[i*shardBytes : (i+1)*shardBytes]
	}
}

func cacheShardIdx(blockOffset uint64) uint64 {
	h := blockOffset * 0x9e3779b97f4a7c15
	return (h ^ (h >> 32)) & cacheShardMask
}

// getWork looks up a cached decompressed block and decodes the target WorkRecord
// while holding the shard read lock so concurrent evictions cannot race on the slab.
// Returned strings are freshly copied out of the slab by decodeWorkTLV.
func (c *blockCache) getWork(blockOffset uint64, inBlockIdx uint32) (WorkRecord, bool, error) {
	sh := &c.shards[cacheShardIdx(blockOffset)]
	sh.mu.RLock()
	for i := range cacheSlotsPerShd {
		sl := &sh.slots[i]
		if sl.valid != 0 && sl.blockOffset == blockOffset {
			if cur := sh.clock.Load(); sl.stamp.Load() != cur {
				sl.stamp.Store(sh.clock.Add(1))
			}
			base := i * cacheSlotBytes
			raw := sh.slab[base : base+int(sl.length)]
			recBytes, err := sliceBlockRecord(raw, inBlockIdx)
			if err != nil {
				sh.mu.RUnlock()
				return WorkRecord{}, false, err
			}
			rec, err := decodeWorkTLV(recBytes)
			sh.mu.RUnlock()
			return rec, err == nil, err
		}
	}
	sh.mu.RUnlock()
	return WorkRecord{}, false, nil
}

// put inserts an uncompressed, CRC32-verified block into the shard slab.
// Blocks larger than cacheSlotBytes bypass the cache cleanly.
func (c *blockCache) put(blockOffset uint64, raw []byte) {
	if len(raw) == 0 || len(raw) > cacheSlotBytes {
		return
	}
	sh := &c.shards[cacheShardIdx(blockOffset)]
	sh.mu.Lock()
	victim := -1
	var minStamp uint64
	for i := range cacheSlotsPerShd {
		sl := &sh.slots[i]
		if sl.valid == 0 {
			if victim == -1 || sh.slots[victim].valid != 0 {
				victim = i
			}
			continue
		}
		if sl.blockOffset == blockOffset {
			base := i * cacheSlotBytes
			copy(sh.slab[base:base+len(raw)], raw)
			sl.length = uint32(len(raw))
			sl.stamp.Store(sh.clock.Add(1))
			sh.mu.Unlock()
			return
		}
		st := sl.stamp.Load()
		if victim == -1 || (sh.slots[victim].valid != 0 && st < minStamp) {
			victim = i
			minStamp = st
		}
	}
	base := victim * cacheSlotBytes
	copy(sh.slab[base:base+len(raw)], raw)
	sl := &sh.slots[victim]
	sl.blockOffset = blockOffset
	sl.length = uint32(len(raw))
	sl.valid = 1
	sl.stamp.Store(sh.clock.Add(1))
	sh.mu.Unlock()
}
