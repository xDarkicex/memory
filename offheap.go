package memory

import "unsafe"

// NewOffHeapArena maps both the arena handle and its payload. Free releases
// both mappings, invalidating the receiver itself. Call Free exactly once.
// For handles allocated with New*In, free each child before Reset or Free.
// Failed child construction may consume handle space until the next Reset.
func NewOffHeapArena(size, align uint64) (*Arena, error) {
	region, err := mapMetadata(1, unsafe.Sizeof(Arena{}))
	if err != nil {
		return nil, err
	}
	a, err := initArena((*Arena)(region.base), size, align)
	if err != nil {
		_ = region.free()
		return nil, err
	}
	a.mappedHandle = true
	return a, nil
}

func allocHandle[T any](a *Arena) (*T, error) {
	var p *T
	if a.align < uint64(unsafe.Alignof(*p)) {
		return nil, ErrInvalidAlignment
	}
	return ArenaAlloc[T](a)
}

// NewPoolIn stores the pool handle in a. Free the pool before resetting a.
func NewPoolIn(a *Arena, cfg AllocatorConfig, align uint64) (*Pool, error) {
	p, err := allocHandle[Pool](a)
	if err != nil {
		return nil, err
	}
	return initPool(p, cfg, align)
}

// NewSlabPoolIn stores the slab pool handle in a.
func NewSlabPoolIn(a *Arena, c SlabPoolConfig) (*SlabPool, error) {
	p, err := allocHandle[SlabPool](a)
	if err != nil {
		return nil, err
	}
	return initSlabPool(p, c)
}

// NewFreeListIn stores the freelist handle in a.
func NewFreeListIn(a *Arena, cfg FreeListConfig, align uint64) (*FreeList, error) {
	p, err := allocHandle[FreeList](a)
	if err != nil {
		return nil, err
	}
	return initFreeList(p, cfg, align)
}

// NewShardedFreeListIn stores the allocator in a. It uses Hyaline's initial
// threshold without registering with the Go-managed adaptive PID scheduler.
func NewShardedFreeListIn(a *Arena, cfg FreeListConfig, align uint64, numShards int) (*ShardedFreeList, error) {
	p, err := allocHandle[ShardedFreeList](a)
	if err != nil {
		return nil, err
	}
	return initShardedFreeList(p, cfg, align, numShards, false)
}

// NewHashMapIn stores the map handle in a.
func NewHashMapIn(a *Arena, cfg HashMapConfig) (*HashMap, error) {
	p, err := allocHandle[HashMap](a)
	if err != nil {
		return nil, err
	}
	return initHashMap(p, cfg)
}

// NewTypedMapIn stores the typed map handle in a.
func NewTypedMapIn[V any](a *Arena, cfg HashMapConfig) (*TypedMap[V], error) {
	p, err := NewHashMapIn(a, cfg)
	return (*TypedMap[V])(p), err
}

// NewIDMapIn stores the map and key arena handles in a.
func NewIDMapIn(a *Arena, cfg IDMapConfig) (*IDMap, error) {
	p, err := allocHandle[IDMap](a)
	if err != nil {
		return nil, err
	}
	return initIDMap(p, cfg)
}

// NewTypedIDMapIn stores the typed ID map handle in a.
func NewTypedIDMapIn[V any](a *Arena, cfg IDMapConfig) (*TypedIDMap[V], error) {
	p, err := NewIDMapIn(a, cfg)
	return (*TypedIDMap[V])(p), err
}
