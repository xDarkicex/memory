package memory

import (
	"testing"
	"unsafe"
)

func TestTypedHelpersZeroAlloc(t *testing.T) {
	a, err := NewArena(1<<20, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer a.Free()
	pool, err := NewPool(DefaultConfig(), 64)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Free()
	sp, err := NewSlabPool(SlabPoolConfig{PoolSize: 1 << 20})
	if err != nil {
		t.Fatal(err)
	}
	defer sp.Free()
	fl := testFreeList(t)
	sf := testShardedFreeList(t)
	m, err := NewTypedMap[uint64](HashMapConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Free()
	ids, err := NewTypedIDMap[uint64](IDMapConfig{})
	if err != nil {
		t.Fatal(err)
	}
	defer ids.Free()
	if n := testing.AllocsPerRun(1000, func() {
		s := MustArenaNewString(a, "mapped string")
		if uintptr(unsafe.Pointer(unsafe.StringData(s)))-uintptr(unsafe.Pointer(&a.data[0])) >= uintptr(len(a.data)) {
			panic("string outside arena")
		}
		v := MustArenaAlloc[uint64](a)
		*v = 42
		m.Put(1, v)
		if err := ids.PutString(s, v); err != nil {
			panic(err)
		}
		if p, ok := m.Get(1); !ok || p != v {
			panic("map")
		}
		if p, ok := ids.GetString(s); !ok || p != v {
			panic("id map")
		}
		x := ArenaAppend(a, MustArenaSlice[uint64](a, 2), *v)
		y := PoolAppend(pool, MustPoolSlice[uint64](pool, 2), x...)
		*MustPoolAlloc[uint64](pool) = y[0]
		r := MustFreeListAlloc[Record](fl)
		r.Payload[0] = 1
		if err := FreeListDealloc(fl, r); err != nil {
			panic(err)
		}
		sr := MustShardedFreeListAlloc[ShardedRecord](sf)
		sr.Payload[16] = 1
		if err := ShardedFreeListDealloc(sf, sr); err != nil {
			panic(err)
		}
		p := MustSlabPoolAlloc[uint64](sp)
		*p = 42
		z := SlabPoolAppend(sp, MustSlabPoolSlice[uint64](sp, 2), *p)
		if z[0] != 42 || uint64(uintptr(unsafe.Pointer(&z[0]))-uintptr(sp.base)) >= sp.size {
			panic("slab slice")
		}
		if err := SlabPoolDealloc(sp, p); err != nil {
			panic(err)
		}
		if err := SlabPoolDeallocSlice(sp, z); err != nil {
			panic(err)
		}
	}); n != 0 {
		t.Fatalf("got %v heap allocations per run", n)
	}
	if sp.Stats().Live != 0 {
		t.Fatal("live slab allocations")
	}
}

func TestSlabPoolHelpers(t *testing.T) {
	p, err := NewSlabPool(SlabPoolConfig{PoolSize: 1 << 20, ZeroOnAlloc: true, SingleOwner: true})
	if err != nil {
		t.Fatal(err)
	}
	defer p.Free()
	for _, n := range []int{-1, 1<<61 + 1} {
		if _, err := SlabPoolSlice[uint64](p, n); err != ErrInvalidSize {
			t.Fatal(err)
		}
	}
	for _, n := range []int{0, 1, 10000} {
		s := MustSlabPoolSlice[uint64](p, n)
		if len(s) != 0 || cap(s) != n {
			t.Fatal("wrong slice bounds")
		}
		if err := SlabPoolDeallocSlice(p, s); err != nil {
			t.Fatal(err)
		}
	}
	v := MustSlabPoolAlloc[int](p)
	*v = 7
	if err := SlabPoolDealloc(p, v); err != nil {
		t.Fatal(err)
	}
	v = MustSlabPoolAlloc[int](p)
	if *v != 0 {
		t.Fatal("stale contents")
	}
	if err := SlabPoolDealloc(p, v); err != nil {
		t.Fatal(err)
	}
	if err := SlabPoolDealloc(p, v); err != ErrDoubleDeallocation {
		t.Fatal(err)
	}
	defer func() {
		if recover() != ErrArenaCapacityExceeded {
			t.Fatal("expected capacity panic")
		}
	}()
	SlabPoolAppend(p, MustSlabPoolSlice[int](p, 1), 1, 2)
}
