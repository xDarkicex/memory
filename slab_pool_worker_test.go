package memory

import (
	"sync"
	"testing"
	"unsafe"
)

func TestSlabPoolWorkerSharedBudget(t *testing.T) {
	const slab = 1 << 16
	p := testSlabPool(t, SlabPoolConfig{PoolSize: slab, ZeroOnAlloc: true})
	w := p.Worker()
	other := p.Worker()
	a, e := w.Allocate(slab)
	if e != nil {
		t.Fatal(e)
	}
	a[0] = 37
	if e = w.Deallocate(a[:1]); e != ErrInvalidDeallocation {
		t.Fatal(e)
	}
	if e = w.Deallocate(a); e != nil {
		t.Fatal(e)
	}
	if e = w.Deallocate(a); e != ErrDoubleDeallocation {
		t.Fatal(e)
	}
	if _, e = other.AllocatePtr(slab); e != ErrPoolExhausted {
		t.Fatalf("expected shared budget, got %v", e)
	}
	p.Trim()
	b, e := w.Allocate(slab)
	if e != nil || b[0] != 0 || &a[0] != &b[0] {
		t.Fatalf("reuse failed: %v", e)
	}
	if e = w.Flush(); e != nil {
		t.Fatal(e)
	}
	if s := p.Stats(); s.Live != 1 {
		t.Fatal(s)
	}
	if e = w.Deallocate(b); e != nil {
		t.Fatal(e)
	}
	if e = w.Flush(); e != nil {
		t.Fatal(e)
	}
	x, e := other.AllocatePtr(slab)
	if e != nil {
		t.Fatal(e)
	}
	if e = other.DeallocatePtr(x); e != nil {
		t.Fatal(e)
	}
	p.Reset()
	y, e := p.AllocatePtr(slab)
	if e != nil {
		t.Fatal(e)
	}
	if e = other.Flush(); e != nil {
		t.Fatal(e)
	}
	if _, e = other.AllocatePtr(slab); e != ErrPoolExhausted {
		t.Fatalf("stale reservation after reset: %v", e)
	}
	if e = p.DeallocatePtr(y); e != nil {
		t.Fatal(e)
	}
}

func TestSlabPoolWorkerFallback(t *testing.T) {
	p := testSlabPool(t, SlabPoolConfig{})
	w := p.Worker()
	a, e := w.Allocate(32)
	if e != nil {
		t.Fatal(e)
	}
	b, e := w.Allocate(1024)
	if e != nil {
		t.Fatal(e)
	}
	if e = w.Deallocate(b[:2]); e != ErrInvalidDeallocation {
		t.Fatal(e)
	}
	if e = w.Deallocate(b); e != nil {
		t.Fatal(e)
	}
	if e = w.Deallocate(a); e != nil {
		t.Fatal(e)
	}
	big, e := w.Allocate(1 << 17)
	if e != nil {
		t.Fatal(e)
	}
	if e = w.Deallocate(big); e != nil {
		t.Fatal(e)
	}
	if s := p.Stats(); s.Live != 0 {
		t.Fatal(s)
	}
	if n := testing.AllocsPerRun(1000, func() {
		ptr, err := w.AllocatePtr(1024)
		if err != nil || w.DeallocatePtr(ptr) != nil {
			panic("worker failed")
		}
	}); n != 0 {
		t.Fatalf("got %g allocs", n)
	}
	if e = w.Flush(); e != nil {
		t.Fatal(e)
	}
}

func TestSlabPoolHotOwnership(t *testing.T) {
	p := testSlabPool(t, SlabPoolConfig{PoolSize: 1 << 16, Shards: 1, ZeroOnAlloc: true})
	const size = 1 << 16
	for range 3 {
		b, e := p.Allocate(size)
		if e != nil || b[0] != 0 {
			t.Fatal(e)
		}
		b[0] = 1
		if e = p.Deallocate(b); e != nil {
			t.Fatal(e)
		}
	}
	if p.shards[0].hot.Load() == 0 {
		t.Fatal("no promotion")
	}
	x, e := p.AllocatePtr(size)
	if e != nil {
		t.Fatal(e)
	}
	if _, e = p.AllocatePtr(size); e != ErrPoolExhausted {
		t.Fatalf("duplicate checkout: %v", e)
	}
	*(*byte)(x) = 42
	p.Trim()
	if *(*byte)(x) != 42 {
		t.Fatal("discarded live page")
	}
	if e = p.DeallocatePtr(x); e != nil {
		t.Fatal(e)
	}
	if e = p.DeallocatePtr(x); e != ErrDoubleDeallocation {
		t.Fatal(e)
	}
	for range 3 {
		x, e = p.AllocatePtr(size)
		if e != nil {
			t.Fatal(e)
		}
		if e = p.DeallocatePtr(x); e != nil {
			t.Fatal(e)
		}
	}
	x, e = p.AllocatePtr(size)
	if e != nil {
		t.Fatal(e)
	}
	if n, e := p.BatchDeallocate([]unsafe.Pointer{x, x}); n != 1 || e != ErrDoubleDeallocation {
		t.Fatal(n, e)
	}
	if s := p.Stats(); s.Live != 0 {
		t.Fatal(s)
	}
}

func TestSlabPoolHotConcurrent(t *testing.T) {
	p := testSlabPool(t, SlabPoolConfig{Shards: 1})
	var wg sync.WaitGroup
	for i := range 16 {
		wg.Go(func() {
			w := p.Worker()
			defer func() {
				if e := w.Flush(); e != nil {
					t.Error(e)
				}
			}()
			for j := range 5000 {
				var ptr unsafe.Pointer
				var e error
				if i%2 == 0 {
					ptr, e = w.AllocatePtr(1024)
				} else {
					ptr, e = p.AllocatePtr(1024)
				}
				if e != nil {
					t.Error(e)
					return
				}
				tag := uint64(i)<<32 | uint64(j)
				*(*uint64)(ptr) = tag
				if j%499 == 0 {
					p.Trim()
					p.Stats()
				}
				if *(*uint64)(ptr) != tag {
					t.Error("lost ownership")
					return
				}
				if i%2 == 0 {
					e = w.DeallocatePtr(ptr)
				} else {
					e = p.DeallocatePtr(ptr)
				}
				if e != nil {
					t.Error(e)
					return
				}
			}
		})
	}
	wg.Wait()
	if s := p.Stats(); s.Live != 0 || s.Reserved != s.Reusable {
		t.Fatal(s)
	}
}
