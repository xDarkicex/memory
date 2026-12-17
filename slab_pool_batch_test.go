package memory

import (
	"sync"
	"testing"
	"unsafe"
)

func TestSlabPoolBatchPartial(t *testing.T) {
	const slab = 1 << 16
	for _, single := range []bool{false, true} {
		p := testSlabPool(t, SlabPoolConfig{PoolSize: slab * 3, SlabSize: slab, Shards: 2, SingleOwner: single, ZeroOnAlloc: true})
		var dst [13]unsafe.Pointer
		dst[12] = unsafe.Pointer(&dst)
		if n, err := p.BatchAllocate(slab/4, dst[:]); n != 12 || err != ErrPoolExhausted || dst[12] != unsafe.Pointer(&dst) {
			t.Fatalf("partial allocate: %d, %v", n, err)
		}
		if s := p.Stats(); s.Live != 12 || s.Allocated != 3*slab {
			t.Fatal(s)
		}
		for i, ptr := range dst[:12] {
			*(*byte)(ptr) = byte(i + 1)
		}
		for i, ptr := range dst[:12] {
			if *(*byte)(ptr) != byte(i+1) {
				t.Fatal("overlap")
			}
		}
		original := dst[6]
		dst[6] = dst[5]
		if n, err := p.BatchDeallocate(dst[:12]); n != 6 || err != ErrDoubleDeallocation {
			t.Fatalf("duplicate: %d, %v", n, err)
		}
		dst[6] = unsafe.Add(original, 1)
		if n, err := p.BatchDeallocate(dst[6:12]); n != 0 || err != ErrInvalidDeallocation {
			t.Fatalf("unaligned: %d, %v", n, err)
		}
		dst[6] = original
		if n, err := p.BatchDeallocate(dst[6:]); n != 6 || err != ErrInvalidDeallocation {
			t.Fatalf("foreign: %d, %v", n, err)
		}
		if n, err := p.BatchAllocate(slab/4, dst[:12]); n != 12 || err != nil {
			t.Fatalf("reallocate: %d, %v", n, err)
		}
		for _, ptr := range dst[:12] {
			if *(*byte)(ptr) != 0 {
				t.Fatal("dirty bytes after reuse")
			}
		}
		if err := p.DeallocatePtr(dst[0]); err != nil {
			t.Fatal(err)
		}
		if n, err := p.BatchDeallocate(dst[:12]); n != 0 || err != ErrDoubleDeallocation {
			t.Fatalf("cached duplicate: %d, %v", n, err)
		}
		if n, err := p.BatchDeallocate(dst[1:12]); n != 11 || err != nil {
			t.Fatalf("return remainder: %d, %v", n, err)
		}
		if n, err := p.BatchAllocate(slab+1, dst[:2]); n != 1 || err != ErrPoolExhausted {
			t.Fatalf("large: %d, %v", n, err)
		}
		if n, err := p.BatchAllocate(1, dst[1:2]); n != 1 || err != nil {
			t.Fatal(n, err)
		}
		if n, err := p.BatchDeallocate(dst[:2]); n != 2 || err != nil {
			t.Fatal(n, err)
		}
		if s := p.Stats(); s.Live != 0 || s.Reusable != 3*slab {
			t.Fatal(s)
		}
		if _, err := p.BatchAllocate(0, dst[:]); err != ErrInvalidSize {
			t.Fatal(err)
		}
		if err := p.Free(); err != nil {
			t.Fatal(err)
		}
		if _, err := p.BatchAllocate(1, dst[:]); err != ErrPoolFreed {
			t.Fatal(err)
		}
		if _, err := p.BatchDeallocate(dst[:]); err != ErrPoolFreed {
			t.Fatal(err)
		}
	}
}

func TestSlabPoolSharedCachePressure(t *testing.T) {
	p := testSlabPool(t, SlabPoolConfig{PoolSize: 1 << 16, Shards: 1, ZeroOnAlloc: true})
	for _, size := range []uint64{129, 129, 191, 192, 129, 2048, 1 << 16} {
		b, err := p.Allocate(size)
		if err != nil {
			t.Fatal(err)
		}
		if b[0] != 0 {
			t.Fatal("cached allocation not cleared")
		}
		b[0] = 42
		if err = p.Deallocate(b); err != nil {
			t.Fatal(err)
		}
		if err = p.Deallocate(b); err != ErrDoubleDeallocation {
			t.Fatal(err)
		}
	}
	p.Reset()
	if _, err := p.Allocate(1 << 16); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Allocate(1 << 16); err != ErrPoolExhausted {
		t.Fatalf("stale cache after Reset: %v", err)
	}
}

func TestSlabPoolBatchConcurrent(t *testing.T) {
	p := testSlabPool(t, SlabPoolConfig{PoolSize: 8 << 20, Shards: 1})
	var wg sync.WaitGroup
	for worker := range 8 {
		wg.Go(func() {
			var dst [33]unsafe.Pointer
			for i := range 1000 {
				size := uint64(129 + i%64)
				if worker%2 == 0 {
					if n, err := p.BatchAllocate(size, dst[:]); n != len(dst) || err != nil {
						t.Error(n, err)
						return
					}
				} else {
					for j := range dst {
						ptr, err := p.AllocatePtr(size)
						if err != nil {
							t.Error(err)
							return
						}
						dst[j] = ptr
					}
				}
				for j, ptr := range dst {
					*(*uint64)(ptr) = uint64(worker*100 + j)
				}
				for j, ptr := range dst {
					if *(*uint64)(ptr) != uint64(worker*100+j) {
						t.Error("overlapping allocation")
						return
					}
				}
				if i%2 == 0 {
					if n, err := p.BatchDeallocate(dst[:]); n != len(dst) || err != nil {
						t.Error(n, err)
						return
					}
				} else {
					for _, ptr := range dst {
						if err := p.DeallocatePtr(ptr); err != nil {
							t.Error(err)
							return
						}
					}
				}
			}
		})
	}
	wg.Go(func() {
		for range 100 {
			p.Trim()
			p.Stats()
		}
	})
	wg.Wait()
	if s := p.Stats(); s.Live != 0 || s.Requested != 0 || s.Reusable != s.Reserved {
		t.Fatal(s)
	}
}

func TestSlabPoolBatchNoHeap(t *testing.T) {
	for _, single := range []bool{false, true} {
		p := testSlabPool(t, SlabPoolConfig{SingleOwner: single})
		var dst [128]unsafe.Pointer
		if n := testing.AllocsPerRun(1000, func() {
			if n, e := p.BatchAllocate(1024, dst[:]); n != len(dst) || e != nil {
				panic("allocation failed")
			}
			if n, e := p.BatchDeallocate(dst[:]); n != len(dst) || e != nil {
				panic("deallocation failed")
			}
		}); n != 0 {
			t.Fatalf("%g allocations per batch", n)
		}
	}
}

// Classes above 63 use the second pending mask. The slot stays charged
// until the cache is drained, including when it is the only slot in a slab.
func TestSlabPoolHighClassDrain(t *testing.T) {
	const size = 2 << 20
	p := testSlabPool(t, SlabPoolConfig{PoolSize: 2 * size, SlabSize: size, Alignment: 8, Shards: 1})
	a, err := p.AllocatePtr(size)
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.AllocatePtr(size)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.DeallocatePtr(a); err != nil {
		t.Fatal(err)
	}
	*(*byte)(b) = 77
	p.Trim()
	if s := p.Stats(); s.Live != 1 || s.Requested != size || *(*byte)(b) != 77 {
		t.Fatal(s)
	}
	if err = p.DeallocatePtr(b); err != nil {
		t.Fatal(err)
	}
	if _, err = p.AllocatePtr(size * 2); err != nil {
		t.Fatal(err)
	}
	if _, err = p.AllocatePtr(size); err != ErrPoolExhausted {
		t.Fatalf("claimed slot inside live run: %v", err)
	}
}
