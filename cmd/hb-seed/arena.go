package main

import (
	"math"
)

const (
	maxAuthorNameBytes = 512
	authorLenBits      = 16
	authorLenMask      = (uint64(1) << authorLenBits) - 1
	maxAuthorArenaOff  = (uint64(1) << (64 - authorLenBits)) - 1
)

// authorArena stores resolved Open Library author names in a single flat byte
// slice indexed by a pointer-free map[uint32]uint64 (48-bit offset | 16-bit len).
// The GC does not scan either the backing byte slice or the map buckets.
type authorArena struct {
	data []byte
	idx  map[uint32]uint64
}

func newAuthorArena() *authorArena {
	return &authorArena{
		idx: make(map[uint32]uint64),
	}
}

func (a *authorArena) add(olAuthorNum uint32, name string) bool {
	if olAuthorNum == 0 || name == "" {
		return false
	}
	if len(name) > maxAuthorNameBytes {
		name = truncateUTF8(name, maxAuthorNameBytes)
	}
	if len(name) > math.MaxUint16 {
		name = truncateUTF8(name, math.MaxUint16)
	}
	off := uint64(len(a.data))
	if off > maxAuthorArenaOff {
		return false
	}
	a.data = append(a.data, name...)
	a.idx[olAuthorNum] = (off << authorLenBits) | uint64(len(name))
	return true
}

func (a *authorArena) get(olAuthorNum uint32) string {
	if a == nil || olAuthorNum == 0 {
		return ""
	}
	packed, ok := a.idx[olAuthorNum]
	if !ok {
		return ""
	}
	off := packed >> authorLenBits
	n := packed & authorLenMask
	return string(a.data[off : off+n])
}

func (a *authorArena) bytes() int {
	if a == nil {
		return 0
	}
	return len(a.data)
}
