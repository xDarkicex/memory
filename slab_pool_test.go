package memory

import (
	"bytes"
	"math"
	"math/rand/v2"
	"runtime"
	"sync"
	"testing"
	"unsafe"
)

func testSlabPool(t *testing.T, c SlabPoolConfig) *SlabPool {
	t.Helper()
	p, err := NewSlabPool(c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Free(); err != nil {
			t.Error(err)
		}
	})
	return p
}

func TestSlabPoolClassBounds(t *testing.T) {
	for shift := uint(3); shift <= 14; shift++ {
		var last, stride uint32
		for n := uint64(1); n <= 1<<30; {
			c, r := slabClass(n, shift)
			if c != last || r <= stride || uint64(r) < n || r%(1<<shift) != 0 || c >= 104 {
				t.Fatalf("size=%d align=%d class=%d stride=%d", n, 1<<shift, c, r)
			}
			if end, s := slabClass(uint64(r), shift); end != c || s != r {
				t.Fatal("unstable rounding")
			}
			stride = r
			last++
			n = uint64(r) + 1
		}
	}
}

func TestSlabPoolLimits(t *testing.T) {
	for _, c := range []SlabPoolConfig{{PoolSize: 1}, {SlabSize: 1024}, {SlabSize: 3 << 16}, {Alignment: 7}, {Alignment: 24}, {Shards: -1}, {PoolSize: math.MaxUint64}, {PoolSize: 1 << 62}} {
		if p, err := NewSlabPool(c); err != ErrSlabPoolConfig {
			p.Free()
			t.Fatalf("accepted %+v, err=%v", c, err)
		}
	}
	p := testSlabPool(t, SlabPoolConfig{PoolSize: 1 << 16})
	if _, e := p.Allocate(0); e != ErrInvalidSize {
		t.Fatal(e)
	}
	if _, e := p.AllocatePtr(math.MaxUint64); e != ErrPoolExhausted {
		t.Fatal(e)
	}
	if err := p.Free(); err != nil {
		t.Fatal(err)
	}
	if _, e := p.AllocatePtr(1); e != ErrPoolFreed {
		t.Fatal(e)
	}
	if e := p.DeallocatePtr(nil); e != ErrPoolFreed {
		t.Fatal(e)
	}
	p.Trim()
	p.Reset()
	if p.Stats() != (SlabPoolStats{}) {
		t.Fatal("retained stats after free")
	}
}

func TestSlabPoolReuseAndOwnership(t *testing.T) {
	for _, single := range []bool{false, true} {
		p := testSlabPool(t, SlabPoolConfig{PoolSize: 1 << 16, Alignment: 64, SingleOwner: single, ZeroOnAlloc: true})
		other := testSlabPool(t, SlabPoolConfig{PoolSize: 1 << 16})
		a, e := p.Allocate(129)
		if e != nil {
			t.Fatal(e)
		}
		b, e := p.Allocate(129)
		if e != nil {
			t.Fatal(e)
		}
		if len(a) != 129 || cap(a) != 129 || uintptr(unsafe.Pointer(&a[0]))%64 != 0 {
			t.Fatal("incorrect length or alignment")
		}
		for i := range a {
			a[i] = 0xff
			b[i] = 0x5a
		}
		for _, bad := range [][]byte{nil, a[:128], a[1:], a[64:], make([]byte, 129)} {
			if err := p.Deallocate(bad); err != ErrInvalidDeallocation {
				t.Fatalf("invalid return accepted: %v", err)
			}
		}
		if err := other.Deallocate(a); err != ErrInvalidDeallocation {
			t.Fatal(err)
		}
		if err := p.Deallocate(a); err != nil {
			t.Fatal(err)
		}
		if err := p.Deallocate(a); err != ErrDoubleDeallocation {
			t.Fatal(err)
		}
		c, err := p.Allocate(129)
		if err != nil || &c[0] != &a[0] || !bytes.Equal(c, make([]byte, 129)) {
			t.Fatalf("reuse: %v", err)
		}
		if err = p.Deallocate(c); err != nil {
			t.Fatal(err)
		}
		p.Trim()
		if !bytes.Equal(b, bytes.Repeat([]byte{0x5a}, 129)) {
			t.Fatal("damaged live neighbor")
		}
		s := p.Stats()
		if s.Live != 1 || s.Requested != 129 || s.Allocated != 192 || s.Fragmentation != 63 || s.ActiveSlabs != 1 || s.Metadata == 0 {
			t.Fatalf("%+v", s)
		}
		if err = p.Deallocate(b); err != nil {
			t.Fatal(err)
		}
		if s = p.Stats(); s.Reusable != s.Reserved || s.Live != 0 {
			t.Fatalf("%+v", s)
		}
	}
}

func TestSlabPoolRunsAndReclassification(t *testing.T) {
	const slab = 1 << 16
	for _, single := range []bool{false, true} {
		p := testSlabPool(t, SlabPoolConfig{PoolSize: 4 * slab, SlabSize: slab, SingleOwner: single, Shards: 3})
		big, e := p.Allocate(slab + 123)
		if e != nil {
			t.Fatal(e)
		}
		big[0] = 42
		big[len(big)-1] = 77
		if e = p.Deallocate(big[slab:]); e != ErrInvalidDeallocation {
			t.Fatal(e)
		}
		if e = p.Deallocate(big[:slab]); e != ErrInvalidDeallocation {
			t.Fatal(e)
		}
		var ptrs [4]unsafe.Pointer
		for i := range ptrs {
			ptrs[i], e = p.AllocatePtr(slab / 2)
			if e != nil {
				t.Fatal(e)
			}
			*(*uint64)(ptrs[i]) = uint64(i + 1)
		}
		if _, e = p.Allocate(1); e != ErrPoolExhausted {
			t.Fatal(e)
		}
		if s := p.Stats(); s.Live != 5 || s.Allocated != 4*slab || s.Reusable != 0 {
			t.Fatalf("%+v", s)
		}
		if e = p.DeallocatePtr(ptrs[0]); e != nil {
			t.Fatal(e)
		}
		if ptr, e := p.AllocatePtr(slab / 2); e != nil || ptr != ptrs[0] {
			t.Fatalf("full slab failed to reopen: %v", e)
		}
		if big[0] != 42 || big[len(big)-1] != 77 {
			t.Fatal("large buffer overwritten")
		}
		if e = p.Deallocate(big); e != nil {
			t.Fatal(e)
		}
		p.Trim()
		for i, ptr := range ptrs {
			if i > 0 && *(*uint64)(ptr) != uint64(i+1) {
				t.Fatal("lost live pointer")
			}
			if e = p.DeallocatePtr(ptr); e != nil {
				t.Fatal(e)
			}
		}
		all, e := p.Allocate(4 * slab)
		if e != nil {
			t.Fatal(e)
		}
		if e = p.Deallocate(all); e != nil {
			t.Fatal(e)
		}
		if _, e = p.Allocate(3); e != nil {
			t.Fatal(e)
		}
		p.Reset()
		if s := p.Stats(); s.Live != 0 || s.Reusable != 4*slab {
			t.Fatalf("%+v", s)
		}
		if _, e = p.Allocate(4 * slab); e != nil {
			t.Fatal(e)
		}
	}
}

func TestSlabPoolRandom(t *testing.T) {
	for _, single := range []bool{false, true} {
		p := testSlabPool(t, SlabPoolConfig{PoolSize: 16 << 16, SingleOwner: single, Shards: 3, Alignment: 8})
		rng := rand.New(rand.NewPCG(42, 99))
		var slots [96][]byte
		var requested, live uint64
		for j := range 30000 {
			i := rng.IntN(len(slots))
			if b := slots[i]; b != nil {
				if b[0] != byte(i) || b[len(b)-1] != byte(i) {
					t.Fatalf("overlap at step %d", j)
				}
				if e := p.Deallocate(b); e != nil {
					t.Fatal(e)
				}
				slots[i] = nil
				requested -= uint64(len(b))
				live--
			} else {
				size := 1 + rng.Uint64N(1<<rng.IntN(19))
				b, e := p.Allocate(size)
				if e == ErrPoolExhausted {
					continue
				}
				if e != nil {
					t.Fatal(e)
				}
				b[0], b[len(b)-1] = byte(i), byte(i)
				slots[i] = b
				requested += size
				live++
			}
			if j%97 == 0 {
				s := p.Stats()
				if s.Requested != requested || s.Live != live || s.Reusable+s.Allocated > s.Reserved {
					t.Fatalf("step %d: %+v expected requested=%d live=%d", j, s, requested, live)
				}
			}
		}
	}
}

func TestSlabPoolConcurrent(t *testing.T) {
	p := testSlabPool(t, SlabPoolConfig{PoolSize: 16 << 20, Shards: 4})
	q := make(chan []byte, 32)
	var send, recv sync.WaitGroup
	for worker := range 8 {
		send.Go(func() {
			for j := range 1500 {
				n := uint64(1 + (j*37+worker)%2048)
				if j%73 == 0 {
					n += 1 << 16
				}
				b, e := p.Allocate(n)
				if e != nil {
					t.Error(e)
					return
				}
				b[0], b[len(b)-1] = byte(n), byte(n)
				q <- b
			}
		})
		recv.Go(func() {
			for b := range q {
				if b[0] != byte(len(b)) || b[len(b)-1] != byte(len(b)) {
					t.Error("corrupted live buffer")
				}
				if e := p.Deallocate(b); e != nil {
					t.Error(e)
				}
			}
		})
	}
	recv.Go(func() {
		for range 50 {
			p.Trim()
			p.Stats()
			runtime.Gosched()
		}
	})
	send.Wait()
	close(q)
	recv.Wait()
	if s := p.Stats(); s.Live != 0 || s.Reusable != s.Reserved {
		t.Fatalf("%+v", s)
	}
}

func TestSlabPoolHotPathAllocs(t *testing.T) {
	for _, single := range []bool{false, true} {
		p := testSlabPool(t, SlabPoolConfig{SingleOwner: single, PoolSize: 2 << 20})
		if n := testing.AllocsPerRun(1000, func() {
			for _, size := range [...]uint64{1, 64, 64, 129, 4096, 65537} {
				b, err := p.Allocate(size)
				if err != nil {
					panic(err)
				}
				b[0] = 1
				if err := p.Deallocate(b); err != nil {
					panic(err)
				}
			}
		}); n != 0 {
			t.Fatalf("single=%v: %g heap allocations per cycle", single, n)
		}
	}
}

func TestSlabPoolSingleOwnerCachePressure(t *testing.T) {
	p := testSlabPool(t, SlabPoolConfig{SingleOwner: true, PoolSize: 2 << 16})
	for _, size := range []uint64{129, 191, 130, 192, 129, 1024} {
		b, err := p.Allocate(size)
		if err != nil {
			t.Fatal(err)
		}
		if len(b) != int(size) || cap(b) != int(size) {
			t.Fatal("rounded size leaked to caller")
		}
		if err = p.Deallocate(b); err != nil {
			t.Fatal(err)
		}
	}
	// Both slabs now have a cached allocation. A new class must still fit.
	b, err := p.Allocate(8192)
	if err != nil {
		t.Fatal(err)
	}
	if s := p.Stats(); s.Requested != 8192 || s.Live != 1 {
		t.Fatalf("%+v", s)
	}
	if err = p.Deallocate(b); err != nil {
		t.Fatal(err)
	}
	p.Reset()
	if _, err = p.Allocate(2 << 16); err != nil {
		t.Fatal(err)
	}
}
