// Package memory provides low-level memory management primitives for
// native systems environments. Implements off-heap allocation via mmap
// for complete GC isolation and deterministic runtime behavior.
package memory

import (
	"errors"
	"os"
)

// Error sentinels — every failure mode has a pre-allocated error value so
// callers can use errors.Is without allocating.
var (
	ErrPoolExhausted          = errors.New("pool exhausted: cannot expand under memory pressure")
	ErrInvalidAlignment       = errors.New("alignment must be a power of 2")
	ErrHugePageAlignment      = errors.New("SlabSize must be a multiple of HugepageSize when UseHugePages is enabled")
	ErrInvalidSize            = errors.New("invalid allocation size: must be greater than 0")
	ErrArenaExhausted         = errors.New("arena exhausted: insufficient space for allocation")
	ErrMmapFailed             = errors.New("mmap allocation failed: system limit or OOM")
	ErrPoolFreed              = errors.New("pool has been freed: no further allocations allowed")
	ErrFreelistFreed          = errors.New("freelist has been freed: no further allocations allowed")
	ErrArenaCapacityExceeded  = errors.New("arena slice capacity exceeded")
	ErrSlotTooSmall           = errors.New("slot too small: sizeof(T)+16 exceeds SlotSize")
	ErrLA57                   = errors.New("tagged-pointer ABA scheme requires <=48-bit virtual addresses; LA57 kernel detected")
	ErrHyalineSaturated       = errors.New("all Hyaline slots are saturated")
	ErrInvalidHyalineHandle   = errors.New("invalid Hyaline handle")
	ErrUnbalancedHyalineLeave = errors.New("HyalineLeave has no matching active reservation")
)

// PageSize is the actual system page size obtained via OS syscall.
var PageSize = os.Getpagesize()

// HugepageSize is the huge page size on Linux (detected at init from /proc/meminfo).
// Used for validation when UseHugePages is enabled.
// This value is Linux-specific; Darwin has no working huge page support
// and UseHugePages is ignored there.
// NOTE: Other Linux architectures (e.g. arm64) may use different huge page sizes.
var HugepageSize uint64 = 2 * 1024 * 1024

// AllocatorConfig holds memory allocator settings.
type AllocatorConfig struct {
	// PoolSize is the maximum pool size in bytes (hard limit on mmap'd memory).
	PoolSize uint64
	// UseHugePages attempts explicit huge page allocation via MAP_HUGETLB (Linux only).
	// Falls back to regular mmap if huge pages are unavailable or not configured.
	// On Darwin: UseHugePages is silently ignored — macOS has no working huge page
	// support for user code; regular mmap is always used.
	// When enabled, SlabSize should be a multiple of HugepageSize for best results.
	UseHugePages bool
	// Prealloc enables pre-allocation of memory pools at creation time.
	Prealloc bool
	// SlabCount is the initial number of slab descriptors to pre-allocate.
	SlabCount int
	// SlabSize is the size of each slab (default 1MB, should be >= HugepageSize for hugepages).
	SlabSize uint64
	// LockMemory calls mlock(2) on each slab after mmap, pinning pages in
	// physical RAM and preventing the kernel from swapping them out. This
	// keeps latency-critical index pages resident at the cost of reducing
	// reclaimable memory for the rest of the system. Requires CAP_IPC_LOCK
	// or an increased RLIMIT_MEMLOCK on Linux; ignored on failure.
	LockMemory bool
	// MadviseRandom applies MADV_RANDOM to each slab after mmap. This tells
	// the kernel that page references will be in unpredictable order,
	// disabling read-ahead and reducing wasted RAM from speculative
	// prefetching. Ideal for HNSW graph traversal and inverted index random
	// access patterns.
	MadviseRandom bool
}

// DefaultConfig returns the default allocator configuration.
func DefaultConfig() AllocatorConfig {
	return AllocatorConfig{
		PoolSize:     64 * 1024 * 1024, // 64MB pool limit
		UseHugePages: false,
		Prealloc:     false,
		SlabCount:    16,
		SlabSize:     1024 * 1024, // 1MB slabs for throughput
	}
}
