package memory

import (
	"errors"
	"sync/atomic"
	"unsafe"
)

// HashMapConfig defines the parameters for the zero-allocation map.
// Alignment ensures buckets are properly padded for AVX-512 vector loads.
type HashMapConfig struct {
	Alignment uint64
	Capacity  uint64
}

// mapState holds one mmap generation. retired chains generations that have
// been superseded by resize but cannot be unmapped until HashMap.Free.
type mapState struct {
	base             unsafe.Pointer
	size             uint64
	mmapSize         uint64
	bucketsRemaining atomic.Uint64
	migrateCursor    atomic.Uint64
	next             *mapState
	retired          atomic.Pointer[mapState]
	probeLimit       atomic.Uint64
}

const bucketMigratingBit = uint64(1) << 28

// Both descriptors live in the 128-byte mmap prefix. All pointers in
// these descriptors must point into other live mappings, never the Go heap.
type mapPrefix struct {
	current   mapState
	migration mapState
}

var _ [128 - unsafe.Sizeof(mapPrefix{})]byte

func newMapRegion(count uint64) (*mapPrefix, error) {
	if count == 0 || count > uint64(^uintptr(0))/128-1 {
		return nil, ErrInvalidSize
	}
	size := count*128 + 128
	addr, err := mmapRawAnonymous(size)
	if err != nil {
		return nil, err
	}
	region := (*mapPrefix)(unsafe.Pointer(addr))
	region.current.base = unsafe.Add(unsafe.Pointer(region), 128)
	region.current.size = count
	region.current.mmapSize = size
	region.current.probeLimit.Store(min(count, maxProbeBuckets))
	return region, nil
}

// HashMap stores buckets and generation descriptors outside the Go heap.
// Writers reserve the home bucket and readers validate a sequence number.
// Superseded mappings remain readable until Free. Values must be off-heap
// pointers whose lifetime covers all readers, including concurrent Range calls.
type HashMap struct {
	cfg   HashMapConfig
	state atomic.Pointer[mapState]
}

// NewHashMap creates a map with mmap-backed buckets.
func NewHashMap(cfg HashMapConfig) (*HashMap, error) {
	return initHashMap(&HashMap{}, cfg)
}

func initHashMap(h *HashMap, cfg HashMapConfig) (*HashMap, error) {
	if cfg.Alignment == 0 {
		cfg.Alignment = 128 // Default to Apple Silicon / AVX-512 optimal alignment
	}
	if cfg.Alignment&(cfg.Alignment-1) != 0 {
		return nil, ErrInvalidAlignment
	}

	capacity := nextPow2(max(cfg.Capacity, 8))
	if capacity == 0 {
		return nil, ErrInvalidSize
	}
	region, err := newMapRegion(nextPow2((capacity + 6) / 7))
	if err != nil {
		return nil, err
	}
	*h = HashMap{cfg: cfg}
	h.state.Store(&region.current)
	return h, nil
}

// Free releases every mmap generation owned by the map. It must not race with
// Put, PutIfAbsent, Get, Delete, or Range; after Free the map is invalid.
func (h *HashMap) Free() error {
	if h == nil {
		return nil
	}
	state := h.state.Swap(nil)
	var firstErr error
	// An unpublished successor already links to the old generation.
	if state != nil && state.next != nil {
		state = state.next
	}
	for state != nil {
		// The descriptor itself disappears with the mapping.
		older := state.retired.Load()
		if err := munmapRaw(uintptr(state.base)-128, state.mmapSize); err != nil && firstErr == nil {
			firstErr = err
		}
		state = older
	}
	return firstErr
}

// Bucket perfectly aligns to a 128-byte cache line boundary.
// It stores 7 keys and values.
type Bucket struct {
	Metadata atomic.Uint64
	Keys     [7]atomic.Uint64
	Vals     [7]atomic.Uintptr
	seq      atomic.Uint64 // Even when stable, odd while reserved.
}

// ErrNeedsResize is an internal signal that a bucket is full and a resize is needed.
var ErrNeedsResize = errors.New("hashmap needs resize")
