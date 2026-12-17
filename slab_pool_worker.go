package memory

import "unsafe"

// SlabPoolWorker keeps one reusable allocation from a shared SlabPool.
// Use one per serial worker, never copy it after use, and return its buffers
// through the same worker. Use SlabPool directly for cross-worker returns.
// The retained slot counts against shared capacity until Flush or a size
// change. Reset and Free require all workers to have finished and flushed.
type SlabPoolWorker struct {
	pool       *SlabPool
	offset     uint64
	size       uint64
	idle       bool
	generation uint64
}

// Worker creates a caller-owned cache without allocating a separate pool.
// Defer w.Flush() before starting work.
func (p *SlabPool) Worker() SlabPoolWorker { return SlabPoolWorker{pool: p, generation: p.generation} }

// AllocatePtr uses the retained slot for an exact-size hit. Additional
// simultaneous allocations go directly to the shared pool.
func (w *SlabPoolWorker) AllocatePtr(size uint64) (unsafe.Pointer, error) {
	if w.idle && w.size == size && w.pool.base != nil && w.generation == w.pool.generation {
		w.idle = false
		ptr := unsafe.Add(w.pool.base, w.offset)
		if w.pool.zero {
			clear(unsafe.Slice((*byte)(ptr), int(size)))
		}
		return ptr, nil
	}
	return w.allocate(size)
}

func (w *SlabPoolWorker) allocate(size uint64) (unsafe.Pointer, error) {
	if w.pool == nil || w.pool.base == nil {
		return nil, ErrPoolFreed
	}
	if w.generation != w.pool.generation {
		*w = w.pool.Worker()
	}
	if size == 0 {
		return nil, ErrInvalidSize
	}
	if w.idle {
		if err := w.Flush(); err != nil {
			return nil, err
		}
	}
	ptr, err := w.pool.AllocatePtr(size)
	if err == nil && w.size == 0 && size <= 1<<w.pool.slabShift {
		w.offset = uint64(uintptr(ptr) - uintptr(w.pool.base))
		w.size = size
	}
	return ptr, err
}

// DeallocatePtr returns a buffer allocated through this worker.
func (w *SlabPoolWorker) DeallocatePtr(ptr unsafe.Pointer) error {
	if w.pool == nil || w.pool.base == nil {
		return ErrPoolFreed
	}
	if w.generation != w.pool.generation {
		return ErrInvalidDeallocation
	}
	if w.size != 0 && uint64(uintptr(ptr)-uintptr(w.pool.base)) == w.offset {
		if w.idle {
			return ErrDoubleDeallocation
		}
		w.idle = true
		return nil
	}
	return w.pool.DeallocatePtr(ptr)
}

// Flush returns the idle slot to the pool. Live allocations remain valid.
func (w *SlabPoolWorker) Flush() error {
	if !w.idle {
		return nil
	}
	if w.pool.base == nil {
		return ErrPoolFreed
	}
	if w.generation != w.pool.generation {
		*w = w.pool.Worker()
		return nil
	}
	if err := w.pool.DeallocatePtr(unsafe.Add(w.pool.base, w.offset)); err != nil {
		return err
	}
	w.size, w.idle = 0, false
	return nil
}

// Allocate is the slice form of AllocatePtr.
func (w *SlabPoolWorker) Allocate(size uint64) ([]byte, error) {
	ptr, err := w.AllocatePtr(size)
	if err != nil {
		return nil, err
	}
	return unsafe.Slice((*byte)(ptr), int(size)), nil
}

// Deallocate returns an original unresliced allocation to its worker.
func (w *SlabPoolWorker) Deallocate(buf []byte) error {
	if len(buf) == 0 {
		return ErrInvalidDeallocation
	}
	if w.pool == nil || w.pool.base == nil {
		return ErrPoolFreed
	}
	if w.generation != w.pool.generation {
		return ErrInvalidDeallocation
	}
	ptr := unsafe.Pointer(unsafe.SliceData(buf))
	if w.size != 0 && uint64(uintptr(ptr)-uintptr(w.pool.base)) == w.offset {
		if uint64(len(buf)) != w.size {
			return ErrInvalidDeallocation
		}
		return w.DeallocatePtr(ptr)
	}
	return w.pool.Deallocate(buf)
}
