package memory

import "unsafe"

// sliceBytes rejects sizes that cannot be represented by a Go byte slice.
func sliceBytes[T any](capacity int) (uint64, bool) {
	var p *T
	const maxInt = int(^uint(0) >> 1)
	width := uint64(unsafe.Sizeof(*p))
	if capacity < 0 || width == 0 || uint64(capacity) > uint64(maxInt)/width {
		return 0, false
	}
	return uint64(capacity) * width, true
}

// SlabPoolAlloc returns one mapped T. Reused slots retain their contents
// unless ZeroOnAlloc is enabled. Never store Go heap pointers in mapped data.
func SlabPoolAlloc[T any](pool *SlabPool) (*T, error) {
	var p *T
	ptr, err := pool.AllocatePtr(uint64(unsafe.Sizeof(*p)))
	return (*T)(ptr), err
}

// MustSlabPoolAlloc panics on allocation failure.
func MustSlabPoolAlloc[T any](pool *SlabPool) *T {
	p, err := SlabPoolAlloc[T](pool)
	if err != nil {
		panic(err)
	}
	return p
}

// SlabPoolDealloc releases an original allocation. All aliases become invalid.
func SlabPoolDealloc[T any](pool *SlabPool, p *T) error {
	return pool.DeallocatePtr(unsafe.Pointer(p))
}

// SlabPoolSlice returns a zero-length mapped slice. Keep the original base
// and capacity for release. Use SlabPoolAppend to prevent heap growth.
func SlabPoolSlice[T any](pool *SlabPool, capacity int) ([]T, error) {
	if capacity == 0 {
		return nil, nil
	}
	size, ok := sliceBytes[T](capacity)
	if !ok {
		return nil, ErrInvalidSize
	}
	ptr, err := pool.AllocatePtr(size)
	if err != nil {
		return nil, err
	}
	return unsafe.Slice((*T)(ptr), capacity)[:0], nil
}

// MustSlabPoolSlice panics on allocation failure.
func MustSlabPoolSlice[T any](pool *SlabPool, capacity int) []T {
	s, err := SlabPoolSlice[T](pool, capacity)
	if err != nil {
		panic(err)
	}
	return s
}

// SlabPoolDeallocSlice releases the entire allocation regardless of length.
func SlabPoolDeallocSlice[T any](pool *SlabPool, s []T) error {
	if s == nil {
		return nil
	}
	size, ok := sliceBytes[T](cap(s))
	if !ok || size == 0 {
		return ErrInvalidDeallocation
	}
	return pool.Deallocate(unsafe.Slice((*byte)(unsafe.Pointer(unsafe.SliceData(s))), size))
}

// SlabPoolAppend panics before exceeding the mapped capacity.
func SlabPoolAppend[T any](pool *SlabPool, s []T, elems ...T) []T {
	return appendBounded(s, elems)
}
