package memory

import (
	"runtime"
	"strconv"
	"sync"
	"testing"
	"unsafe"
)

// Force the Go buffer to escape as it would when handed to another owner.
var slabHeapSink []byte

func BenchmarkSlabPool(b *testing.B) {
	for _, n := range []int{64, 1024, 16384} {
		b.Run(strconv.Itoa(n), func(b *testing.B) {
			for _, single := range []bool{false, true} {
				mode := "Concurrent"
				if single {
					mode = "SingleOwner"
				}
				b.Run(mode, func(b *testing.B) {
					p, err := NewSlabPool(SlabPoolConfig{SingleOwner: single})
					if err != nil {
						b.Fatal(err)
					}
					defer p.Free()
					b.ReportAllocs()
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						ptr, err := p.AllocatePtr(uint64(n))
						if err != nil {
							b.Fatal(err)
						}
						*(*byte)(ptr) = byte(i)
						if err := p.DeallocatePtr(ptr); err != nil {
							b.Fatal(err)
						}
					}
				})
			}
			b.Run("SyncPool", func(b *testing.B) {
				p := sync.Pool{New: func() any { return unsafe.SliceData(make([]byte, n)) }}
				b.ReportAllocs()
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					ptr := p.Get().(*byte)
					*ptr = byte(i)
					p.Put(ptr)
				}
				runtime.KeepAlive(&p)
			})
			b.Run("GoHeap", func(b *testing.B) {
				b.ReportAllocs()
				for i := 0; i < b.N; i++ {
					buf := make([]byte, n)
					buf[0] = byte(i)
					slabHeapSink = buf
				}
			})
		})
	}
}

// BenchmarkSlabPoolMixed alternates buffer sizes. The sync.Pool baseline
// uses one preselected pool per size, avoiding boxing a slice on each Put.
func BenchmarkSlabPoolMixed(b *testing.B) {
	sizes := [...]int{64, 129, 256, 640, 1024, 1536, 4096, 16384}
	for _, single := range []bool{false, true} {
		mode := "Shared"
		if single {
			mode = "SingleOwner"
		}
		b.Run(mode, func(b *testing.B) {
			p, err := NewSlabPool(SlabPoolConfig{SingleOwner: single})
			if err != nil {
				b.Fatal(err)
			}
			defer p.Free()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				buf, err := p.Allocate(uint64(sizes[i&7]))
				if err != nil {
					b.Fatal(err)
				}
				buf[0] = byte(i)
				if err = p.Deallocate(buf); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
	b.Run("SyncPool", func(b *testing.B) {
		var pools [8]sync.Pool
		for i, n := range sizes {
			pools[i].New = func() any { return unsafe.SliceData(make([]byte, n)) }
		}
		b.ReportAllocs()
		b.ResetTimer()
		for i := 0; i < b.N; i++ {
			p := &pools[i&7]
			ptr := p.Get().(*byte)
			*ptr = byte(i)
			p.Put(ptr)
		}
	})
}

func BenchmarkSlabPoolParallel(b *testing.B) {
	p, err := NewSlabPool(SlabPoolConfig{})
	if err != nil {
		b.Fatal(err)
	}
	defer p.Free()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			ptr, err := p.AllocatePtr(1024)
			if err != nil {
				b.Error(err)
				return
			}
			*(*byte)(ptr) = 42
			if err := p.DeallocatePtr(ptr); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

func BenchmarkSlabPoolSyncParallel(b *testing.B) {
	p := sync.Pool{New: func() any { return unsafe.SliceData(make([]byte, 1024)) }}
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			ptr := p.Get().(*byte)
			*ptr = 42
			p.Put(ptr)
		}
	})
}

// BenchmarkSlabPoolWorkerParallel gives each worker an independent budget.
// Ownership stays local, unlike the cross-worker shared pool benchmark.
func BenchmarkSlabPoolWorkerParallel(b *testing.B) {
	b.ReportAllocs()
	b.RunParallel(func(pb *testing.PB) {
		p, err := NewSlabPool(SlabPoolConfig{SingleOwner: true, PoolSize: 1 << 20})
		if err != nil {
			b.Error(err)
			return
		}
		defer p.Free()
		for pb.Next() {
			ptr, err := p.AllocatePtr(1024)
			if err != nil {
				b.Error(err)
				return
			}
			*(*byte)(ptr) = 42
			if err := p.DeallocatePtr(ptr); err != nil {
				b.Error(err)
				return
			}
		}
	})
}

// Measure a window of live objects instead of handing back the same slot.
func BenchmarkSlabPoolWindow(b *testing.B) {
	for _, single := range []bool{false, true} {
		mode := "Shared"
		if single {
			mode = "SingleOwner"
		}
		b.Run(mode, func(b *testing.B) {
			p, err := NewSlabPool(SlabPoolConfig{SingleOwner: single})
			if err != nil {
				b.Fatal(err)
			}
			defer p.Free()
			var live [256]unsafe.Pointer
			for i := range live {
				live[i], err = p.AllocatePtr(1024)
				if err != nil {
					b.Fatal(err)
				}
			}
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				next, e := p.AllocatePtr(1024)
				if e != nil {
					b.Fatal(e)
				}
				*(*byte)(next) = byte(i)
				if e = p.DeallocatePtr(live[i&255]); e != nil {
					b.Fatal(e)
				}
				live[i&255] = next
			}
		})
	}
}

// Producer and consumer exchange fixed batches to amortize channel overhead.
func BenchmarkSlabPoolHandoff(b *testing.B)      { benchmarkHandoff(b, false) }
func BenchmarkSlabPoolBatchHandoff(b *testing.B) { benchmarkHandoff(b, true) }

func benchmarkHandoff(b *testing.B, bulk bool) {
	p, err := NewSlabPool(SlabPoolConfig{})
	if err != nil {
		b.Fatal(err)
	}
	defer p.Free()
	type batch struct {
		ptrs [128]unsafe.Pointer
		n    int
	}
	free := make(chan *batch, 4)
	ready := make(chan *batch, 4)
	for range cap(free) {
		free <- new(batch)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for x := range ready {
			if bulk {
				if n, err := p.BatchDeallocate(x.ptrs[:x.n]); err != nil || n != x.n {
					b.Errorf("returned %d: %v", n, err)
				}
			} else {
				for _, ptr := range x.ptrs[:x.n] {
					if e := p.DeallocatePtr(ptr); e != nil {
						b.Error(e)
					}
				}
			}
			free <- x
		}
	}()
	defer func() { close(ready); <-done }()
	b.ReportAllocs()
	b.ResetTimer()
	for left := b.N; left > 0; {
		x := <-free
		x.n = min(left, len(x.ptrs))
		if bulk {
			if n, err := p.BatchAllocate(1024, x.ptrs[:x.n]); err != nil || n != x.n {
				b.Fatalf("allocated %d: %v", n, err)
			}
			for _, ptr := range x.ptrs[:x.n] {
				*(*byte)(ptr) = 42
			}
		} else {
			for i := range x.n {
				ptr, e := p.AllocatePtr(1024)
				if e != nil {
					b.Fatal(e)
				}
				*(*byte)(ptr) = 42
				x.ptrs[i] = ptr
			}
		}
		ready <- x
		left -= x.n
	}
}

func BenchmarkSlabPoolLarge(b *testing.B) {
	p, err := NewSlabPool(SlabPoolConfig{})
	if err != nil {
		b.Fatal(err)
	}
	defer p.Free()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ptr, e := p.AllocatePtr(96 << 10)
		if e != nil {
			b.Fatal(e)
		}
		if e = p.DeallocatePtr(ptr); e != nil {
			b.Fatal(e)
		}
	}
}

func BenchmarkSlabPoolPressure(b *testing.B) {
	p, err := NewSlabPool(SlabPoolConfig{PoolSize: 1 << 16})
	if err != nil {
		b.Fatal(err)
	}
	defer p.Free()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		ptr, e := p.AllocatePtr(uint64(64 + (i&1)*64))
		if e != nil {
			b.Fatal(e)
		}
		if e = p.DeallocatePtr(ptr); e != nil {
			b.Fatal(e)
		}
	}
}

// All workers share the same slab budget. Each holds at most one idle slot.
func BenchmarkSlabPoolSharedWorkerParallel(b *testing.B) {
	p, err := NewSlabPool(SlabPoolConfig{})
	if err != nil {
		b.Fatal(err)
	}
	defer p.Free()
	b.ReportAllocs()
	b.ResetTimer()
	b.RunParallel(func(pb *testing.PB) {
		w := p.Worker()
		defer w.Flush()
		for pb.Next() {
			ptr, err := w.AllocatePtr(1024)
			if err != nil {
				b.Error(err)
				return
			}
			*(*byte)(ptr) = 42
			if err := w.DeallocatePtr(ptr); err != nil {
				b.Error(err)
				return
			}
		}
	})
}
