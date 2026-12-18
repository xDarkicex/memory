//go:build linux

package memory

import (
	"testing"
	"unsafe"
)

func TestOffHeapLifecycle(t *testing.T) {
	check := func(err error) {
		if err != nil {
			panic(err)
		}
	}
	if n := testing.AllocsPerRun(50, func() {
		a, err := NewOffHeapArena(1<<20, 64)
		check(err)
		p, err := NewPoolIn(a, DefaultConfig(), 64)
		check(err)
		sp, err := NewSlabPoolIn(a, SlabPoolConfig{PoolSize: 1 << 20})
		check(err)
		cfg := DefaultFreeListConfig()
		cfg.SlabCount = 1
		cfg.PoolSize = 1 << 20
		cfg.SlabSize = 1 << 16
		cfg.SlotSize = 64
		fl, err := NewFreeListIn(a, cfg, 64)
		check(err)
		sf, err := NewShardedFreeListIn(a, cfg, 64, 2)
		check(err)
		m, err := NewTypedMapIn[uint64](a, HashMapConfig{})
		check(err)
		ids, err := NewTypedIDMapIn[uint64](a, IDMapConfig{})
		check(err)
		for _, ptr := range [...]unsafe.Pointer{unsafe.Pointer(p), unsafe.Pointer(sp), unsafe.Pointer(fl), unsafe.Pointer(sf), unsafe.Pointer(m), unsafe.Pointer(ids)} {
			if uintptr(ptr)-uintptr(unsafe.Pointer(&a.data[0])) >= uintptr(len(a.data)) {
				panic("handle outside arena")
			}
		}
		for i := 0; i < 128; i++ {
			v := MustPoolAlloc[uint64](p)
			*v = uint64(i)
			m.Put(*v, v)
			key := [1]byte{byte(i)}
			check(ids.PutBytes(key[:], v))
			check(SlabPoolDealloc(sp, MustSlabPoolAlloc[uint64](sp)))
			check(FreeListDealloc(fl, MustFreeListAlloc[uint64](fl)))
			check(ShardedFreeListDealloc(sf, MustShardedFreeListAlloc[uint64](sf)))
		}
		if (*IDMap)(ids).state.Load().retired == nil || (*HashMap)(m).state.Load().retired.Load() == nil {
			panic("resize not exercised")
		}
		sf.Reset()
		check(ids.Free())
		check(m.Free())
		check(sf.Free())
		check(fl.Free())
		check(sp.Free())
		p.Free()
		check(a.Free())
	}); n != 0 {
		t.Fatalf("got %v heap allocations per lifecycle", n)
	}
}
