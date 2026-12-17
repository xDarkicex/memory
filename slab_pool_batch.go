package memory

import "unsafe"

// BatchAllocate fills dst with size-byte allocations. A partial result owns
// dst[:n] even on error. The remaining entries are untouched. Use caller-owned
// storage and BatchDeallocate to amortize synchronization across a handoff.
func (p *SlabPool) BatchAllocate(size uint64, dst []unsafe.Pointer) (int, error) {
	if len(dst) == 0 {
		return 0, nil
	}
	if p.base == nil {
		return 0, ErrPoolFreed
	}
	if size == 0 {
		return 0, ErrInvalidSize
	}
	if size > 1<<p.slabShift {
		for i := range dst {
			ptr, err := p.AllocatePtr(size)
			if err != nil {
				return i, err
			}
			dst[i] = ptr
		}
		return len(dst), nil
	}
	class, stride := slabClass(size, p.alignShift)
	start := 0
	if len(p.shards) > 1 {
		start = slabPoolShardHint(len(p.shards))
	}
	n := 0
	for i := range p.shards {
		id := (start + i) % len(p.shards)
		sh := &p.shards[id]
		if p.single {
			p.flushCached()
		} else {
			sh.mu.Lock()
			if sh.hot.Load() != 0 {
				p.drainClass(sh, &sh.hot)
			}
			if cell := &sh.returned[class]; cell.Load() != 0 {
				p.drainClass(sh, cell)
			}
		}
		for n < len(dst) {
			head := sh.heads[class]
			if head == 0 {
				head = p.refill(sh, uint32(id), class, stride)
				if head == 0 {
					break
				}
			}
			index := head - 1
			d := &p.pages[index]
			base := uint64(index) << p.slabShift
			first := n
			for n < len(dst) && (d.free != 0 || d.bump+stride <= 1<<p.slabShift) {
				pos := p.takeSlot(d, base, stride, uint32(size))
				dst[n] = unsafe.Add(p.base, pos)
				n++
			}
			d.live += uint32(n - first)
			d.requested += uint64(n-first) * size
			if d.free == 0 && d.bump+stride > 1<<p.slabShift {
				p.unlink(sh, index)
			}
		}
		if !p.single {
			sh.mu.Unlock()
		}
		if n == len(dst) {
			break
		}
	}
	if p.zero {
		for _, ptr := range dst[:n] {
			clear(unsafe.Slice((*byte)(ptr), int(size)))
		}
	}
	if n < len(dst) {
		return n, ErrPoolExhausted
	}
	return n, nil
}

// BatchDeallocate returns pointers in order, stopping at the first error.
// Only src[:n] has been returned. The caller must not use those pointers.
// Adjacent pointers from the same slab share one lock acquisition.
func (p *SlabPool) BatchDeallocate(src []unsafe.Pointer) (int, error) {
	if len(src) == 0 {
		return 0, nil
	}
	if p.base == nil {
		return 0, ErrPoolFreed
	}
	if p.single {
		p.flushCached()
	}
	n := 0
	for n < len(src) {
		pos := uint64(uintptr(src[n]) - uintptr(p.base))
		if pos >= p.size {
			return n, ErrInvalidDeallocation
		}
		index := uint32(pos >> p.slabShift)
		sh := &p.shards[index%uint32(len(p.shards))]
		if !p.single {
			sh.mu.Lock()
			if sh.hot.Load() != 0 {
				p.drainClass(sh, &sh.hot)
			}
		}
		d := &p.pages[index]
		if d.span != 0 {
			if !p.single {
				sh.mu.Unlock()
			}
			if err := p.releaseRun(index, uint32(pos&((1<<p.slabShift)-1)), 0); err != nil {
				return n, err
			}
			n++
			continue
		}
		if !p.single {
			if cell := &sh.returned[d.class]; cell.Load() != 0 {
				p.drainClass(sh, cell)
			}
		}
		count, err := p.releasePage(sh, index, d, src[n:])
		if !p.single {
			sh.mu.Unlock()
		}
		n += count
		if err != nil {
			return n, err
		}
	}
	return n, nil
}

func (p *SlabPool) releasePage(sh *slabPoolShard, index uint32, d *slabPoolPage, src []unsafe.Pointer) (int, error) {
	pageOffset := uint64(index) << p.slabShift
	base := uintptr(p.base) + uintptr(pageOffset)
	for i, ptr := range src {
		off := uintptr(ptr) - base
		if off >= 1<<p.slabShift {
			return i, nil
		}
		if off&((1<<p.alignShift)-1) != 0 {
			return i, ErrInvalidDeallocation
		}
		state := &p.slots[(pageOffset+uint64(off))>>p.alignShift]
		if *state&slotLive == 0 {
			return i, d.invalidReturn(uint32(off))
		}
		p.returnSlot(sh, index, d, state, uint32(off))
	}
	return len(src), nil
}
