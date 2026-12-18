package memory

import (
	"errors"
	"math/bits"
	"sync"
	"sync/atomic"
	"unsafe"
)

// SlabPoolConfig controls a fixed mapping. PoolSize limits payload bytes;
// the separate metadata area is reported by Stats. Zero values select defaults.
type SlabPoolConfig struct {
	PoolSize  uint64 // Payload budget, a multiple of SlabSize. Default 64 MiB.
	SlabSize  uint64 // Power of two from PageSize to 1 GiB. Default 64 KiB.
	Alignment uint64 // Power of two from 8 to PageSize. Default 64.
	Shards    int    // 1 to 1024, capped at slab count. Default 8.
	// SingleOwner removes synchronization. All calls must be externally serialized.
	SingleOwner bool
	// ZeroOnAlloc clears the requested bytes, including on reuse.
	ZeroOnAlloc bool
}

// SlabPool recycles individual variable-size allocations. All variable-size
// storage lives in one mapping, including the directory and free lists.
// Do not copy the handle. Only store pointer-free data or off-heap addresses.
type SlabPool struct {
	base                  unsafe.Pointer
	size, mapped          uint64
	slabShift, alignShift uint
	shards                []slabPoolShard
	pages                 []slabPoolPage
	slots                 []uint32
	single, zero          bool
	// SingleOwner keeps one slot per class charged to its slab until
	// reuse, pressure, Trim or Stats. Entries are payload offsets plus one.
	cache      []uint64
	generation uint64 // Reset invalidates any outstanding worker reservations.
}

// Four classes per doubling after the first eight alignment units.
// A 1 GiB slab at 8-byte alignment needs at most 104 classes.
const slabPoolClasses = 104

// Slot lengths are at most 1 GiB, leaving bit 31 for the ownership flag.
const slabCheckedOut = uint64(1) << 31

type slabPoolShard struct {
	mu    sync.Mutex
	next  uint32
	heads [slabPoolClasses]uint32 // slab index + 1, zero is the end of a list
	// Protected by mu. A lock-free claim can leave a stale bit, so this
	// is a conservative set of cells to check at the next drain.
	pending [2]uint64
	// Consecutive returns of the same slot promote it to hot. The shard
	// mutex installs and revokes the reservation. Exact-size claims and
	// returns toggle its ownership bit with CAS. The read-mostly hint is
	// only a predicted CAS operand, never authority to access the slot.
	hot      atomic.Uint64
	hint     atomic.Uint64
	previous uint64
	_        [40]byte
	// High 32 bits: slot index in alignment units. Low 32: exact live
	// length. A cached slot stays charged until drained. CAS transfers
	// ownership without touching the page directory or slot metadata.
	returned [slabPoolClasses]atomic.Uint64
	_        [64]byte
}

// Page ownership is fixed by index modulo shard count. A multi-slab
// allocation reserves all its pages while holding every shard lock.
type slabPoolPage struct {
	stride, bump, free, live uint32
	prev, next               uint32
	class                    uint32
	span                     uint32 // zero for ordinary slabs, largeTail for continuations
	requested                uint64
	// Avoid caching the first return after repurposing a slab. One-off
	// requests under pressure would immediately have to drain it again.
	reclassified bool
	_            [87]byte
}

const (
	slotLive  = uint32(1 << 31)
	largeTail = ^uint32(0)
)

// ErrSlabPoolConfig indicates an invalid geometry or shard count.
var ErrSlabPoolConfig = errors.New("invalid slab pool size, alignment or shard count")

// NewSlabPool reserves the payload and pointer-free metadata. No additional
// mappings or Go objects are required as the pool fills.
func NewSlabPool(c SlabPoolConfig) (*SlabPool, error) {
	return initSlabPool(&SlabPool{}, c)
}

func initSlabPool(p *SlabPool, c SlabPoolConfig) (*SlabPool, error) {
	if c.PoolSize == 0 {
		c.PoolSize = 64 << 20
	}
	if c.SlabSize == 0 {
		c.SlabSize = 64 << 10
	}
	if c.Alignment == 0 {
		c.Alignment = 64
	}
	if c.Shards == 0 {
		c.Shards = 8
	}
	n := c.PoolSize / c.SlabSize
	if c.SlabSize < uint64(PageSize) || c.SlabSize > 1<<30 || c.SlabSize&(c.SlabSize-1) != 0 ||
		c.PoolSize%c.SlabSize != 0 || n > uint64(largeTail)-1024 ||
		c.Alignment < 8 || c.Alignment > uint64(PageSize) || c.Alignment&(c.Alignment-1) != 0 ||
		c.Shards < 1 || c.Shards > 1024 {
		return nil, ErrSlabPoolConfig
	}
	if c.SingleOwner {
		c.Shards = 1
	}
	shards := min(uint64(c.Shards), n)
	shardBytes := shards * uint64(unsafe.Sizeof(slabPoolShard{}))
	pageBytes := n * uint64(unsafe.Sizeof(slabPoolPage{}))
	slots := c.PoolSize / c.Alignment
	var cacheBytes uint64
	if c.SingleOwner {
		cacheBytes = slabPoolClasses * 8
	}
	mapped := c.PoolSize + shardBytes + pageBytes + slots*4 + cacheBytes
	if mapped > uint64(^uint(0)>>1) {
		return nil, ErrSlabPoolConfig
	}
	addr, err := mmapRawAnonymous(mapped)
	if err != nil {
		return nil, err
	}
	base := unsafe.Pointer(addr)
	meta := unsafe.Add(base, c.PoolSize)
	*p = SlabPool{
		base:       base,
		size:       c.PoolSize,
		mapped:     mapped,
		slabShift:  uint(bits.TrailingZeros64(c.SlabSize)),
		alignShift: uint(bits.TrailingZeros64(c.Alignment)),
		single:     c.SingleOwner,
		zero:       c.ZeroOnAlloc,
		shards:     unsafe.Slice((*slabPoolShard)(meta), int(shards)),
		pages:      unsafe.Slice((*slabPoolPage)(unsafe.Add(meta, shardBytes)), int(n)),
		slots:      unsafe.Slice((*uint32)(unsafe.Add(meta, shardBytes+pageBytes)), int(slots)),
	}
	if c.SingleOwner {
		p.cache = unsafe.Slice((*uint64)(unsafe.Add(meta, shardBytes+pageBytes+slots*4)), slabPoolClasses)
	}
	for i := range p.shards {
		p.shards[i].next = uint32(i)
	}
	return p, nil
}

// slabClass rounds up by alignment, then by quarters of each power of two.
func slabClass(size uint64, shift uint) (uint32, uint32) {
	units := (size - 1) >> shift
	group := uint(max(0, bits.Len64(units)-3))
	lane := units >> group
	return uint32(group*4 + uint(lane)), uint32((lane + 1) << (group + shift))
}

// Allocate returns exactly size bytes. Preserve the original slice for
// Deallocate. Reused storage is dirty unless ZeroOnAlloc is set.
func (p *SlabPool) Allocate(size uint64) ([]byte, error) {
	ptr, err := p.AllocatePtr(size)
	if err != nil {
		return nil, err
	}
	return unsafe.Slice((*byte)(ptr), int(size)), nil
}

// AllocatePtr returns aligned off-heap storage valid until its individual
// return, Reset, or Free. Never store the sole reference to a Go object here.
func (p *SlabPool) AllocatePtr(size uint64) (unsafe.Pointer, error) {
	if p.base == nil {
		return nil, ErrPoolFreed
	}
	if size == 0 {
		return nil, ErrInvalidSize
	}
	if size > p.size {
		return nil, ErrPoolExhausted
	}
	if size > 1<<p.slabShift {
		return p.allocateRun(size)
	}
	class, stride := slabClass(size, p.alignShift)
	if p.single && p.cache[class] != 0 {
		pos := p.cache[class] - 1
		p.cache[class] = 0
		state := &p.slots[pos>>p.alignShift]
		previous := uint64(*state &^ slotLive)
		if previous != size {
			d := &p.pages[pos>>p.slabShift]
			d.requested = d.requested - previous + size
			*state = slotLive | uint32(size)
		}
		ptr := unsafe.Add(p.base, pos)
		if p.zero {
			clear(unsafe.Slice((*byte)(ptr), int(size)))
		}
		return ptr, nil
	}
	start := 0
	if len(p.shards) > 1 {
		start = slabPoolShardHint(len(p.shards))
	}
	if !p.single {
		sh := &p.shards[start]
		entry := sh.hint.Load()
		if uint32(entry) == uint32(size) && sh.hot.CompareAndSwap(entry, entry|slabCheckedOut) {
			ptr := unsafe.Add(p.base, (entry>>32)<<p.alignShift)
			if p.zero {
				clear(unsafe.Slice((*byte)(ptr), int(size)))
			}
			return ptr, nil
		}
	}
	for i := 0; i < len(p.shards); i++ {
		id := start + i
		if id >= len(p.shards) {
			id -= len(p.shards)
		}
		sh := &p.shards[id]
		if !p.single {
			cell := &sh.returned[class]
			entry := cell.Load()
			if uint32(entry) == uint32(size) && cell.CompareAndSwap(entry, 0) {
				ptr := unsafe.Add(p.base, (entry>>32)<<p.alignShift)
				if p.zero {
					clear(unsafe.Slice((*byte)(ptr), int(size)))
				}
				return ptr, nil
			}
			sh.mu.Lock()
			if hot := sh.hot.Load(); hot != 0 && hot&slabCheckedOut == 0 {
				if hotClass, _ := slabClass(uint64(uint32(hot)), p.alignShift); hotClass == class {
					p.drainClass(sh, &sh.hot)
				}
			}
			if cell.Load() != 0 {
				// The same class can serve different lengths. Drain under the
				// shard lock so the normal path updates requested bytes.
				p.drainClass(sh, cell)
			}
		}
		head := sh.heads[class]
		if head == 0 {
			head = p.refill(sh, uint32(id), class, stride)
		}
		if head == 0 {
			if !p.single {
				sh.mu.Unlock()
			}
			continue
		}
		index := head - 1
		d := &p.pages[index]
		pos := p.takeSlot(d, uint64(index)<<p.slabShift, stride, uint32(size))
		d.live++
		d.requested += size
		if d.free == 0 && d.bump+stride > 1<<p.slabShift {
			p.unlink(sh, index)
		}
		if !p.single {
			sh.mu.Unlock()
		}
		ptr := unsafe.Add(p.base, pos)
		if p.zero {
			clear(unsafe.Slice((*byte)(ptr), int(size)))
		}
		return ptr, nil
	}
	return nil, ErrPoolExhausted
}

// takeSlot pops one recycled offset or advances the virgin tail. The
// caller holds the shard lock and accounts for the slots it consumes.
func (p *SlabPool) takeSlot(d *slabPoolPage, base uint64, stride, size uint32) uint64 {
	off := d.free - 1
	if d.free == 0 {
		off = d.bump
		d.bump += stride
	}
	pos := base + uint64(off)
	// Each aligned start has a side word: a live length or next free
	// offset + 1. No user bytes are reserved or read during deallocation.
	state := &p.slots[pos>>p.alignShift]
	if d.free != 0 {
		d.free = *state
	}
	*state = slotLive | size
	return pos
}

func (p *SlabPool) link(sh *slabPoolShard, index uint32) {
	d := &p.pages[index]
	d.next = sh.heads[d.class]
	if d.next != 0 {
		p.pages[d.next-1].prev = index + 1
	}
	sh.heads[d.class] = index + 1
}

func (p *SlabPool) unlink(sh *slabPoolShard, index uint32) {
	d := &p.pages[index]
	if d.prev == 0 {
		sh.heads[d.class] = d.next
	} else {
		p.pages[d.prev-1].next = d.next
	}
	if d.next != 0 {
		p.pages[d.next-1].prev = d.prev
	}
	d.next, d.prev = 0, 0
}

// Reclassify empty slabs under pressure so a class never owns a fixed budget.
func (p *SlabPool) refill(sh *slabPoolShard, id, class, stride uint32) uint32 {
	step := uint32(len(p.shards))
	for uint64(sh.next) < uint64(len(p.pages)) {
		i := sh.next
		sh.next += step
		if p.pages[i].span == 0 && p.pages[i].stride == 0 {
			p.pages[i] = slabPoolPage{stride: stride, class: class}
			p.link(sh, i)
			return i + 1
		}
	}
	p.flushShard(sh)
	if head := sh.heads[class]; head != 0 {
		return head
	}
	for i := int(id); i < len(p.pages); i += len(p.shards) {
		d := &p.pages[i]
		if d.live != 0 || d.span != 0 {
			continue
		}
		if d.stride != 0 {
			p.unlink(sh, uint32(i))
		}
		*d = slabPoolPage{stride: stride, class: class, reclassified: !p.single}
		p.link(sh, uint32(i))
		return uint32(i) + 1
	}
	return 0
}

// Deallocate returns exactly the original allocation. It does not erase it.
func (p *SlabPool) Deallocate(buf []byte) error {
	if len(buf) == 0 {
		return ErrInvalidDeallocation
	}
	return p.releasePtr(unsafe.Pointer(unsafe.SliceData(buf)), uint64(len(buf)))
}

// DeallocatePtr returns an allocation by its start address. A stale pointer
// cannot be distinguished from a new allocation at the same address.
func (p *SlabPool) DeallocatePtr(ptr unsafe.Pointer) error { return p.releasePtr(ptr, 0) }

func (p *SlabPool) releasePtr(ptr unsafe.Pointer, size uint64) error {
	if p.base == nil {
		return ErrPoolFreed
	}
	pos := uint64(uintptr(ptr) - uintptr(p.base))
	if pos >= p.size || pos&((1<<p.alignShift)-1) != 0 {
		return ErrInvalidDeallocation
	}
	index := uint32(pos >> p.slabShift)
	sh := &p.shards[0]
	if p.single {
		word := p.slots[pos>>p.alignShift]
		if word&slotLive != 0 && (size == 0 || size == uint64(word&^slotLive)) {
			cached := &p.cache[p.pages[index].class]
			if *cached == pos+1 {
				return ErrDoubleDeallocation
			}
			if *cached == 0 {
				*cached = pos + 1
				return nil
			}
		}
	} else {
		id := index
		if id >= uint32(len(p.shards)) {
			id %= uint32(len(p.shards))
		}
		sh = &p.shards[id]
		entry := sh.hint.Load()
		if entry != 0 && entry>>32 == pos>>p.alignShift &&
			(size == 0 || size == uint64(uint32(entry))) &&
			sh.hot.CompareAndSwap(entry|slabCheckedOut, entry) {
			return nil
		}
		sh.mu.Lock()
	}
	d := &p.pages[index]
	off := uint32(pos & ((1 << p.slabShift) - 1))
	if d.span != 0 {
		if !p.single {
			sh.mu.Unlock()
		}
		return p.releaseRun(index, off, size)
	}
	state := &p.slots[pos>>p.alignShift]
	word := *state
	var err error
	switch {
	case word&slotLive == 0:
		err = d.invalidReturn(off)
	case size != 0 && size != uint64(word&^slotLive):
		err = ErrInvalidDeallocation
	default:
		slot := pos >> p.alignShift
		// Larger offsets remain valid and use the ordinary free list.
		if !p.single && !d.reclassified && slot < 1<<32 {
			cached := &sh.returned[d.class]
			entry := slot<<32 | uint64(word&^slotLive)
			current := cached.Load()
			prev := sh.previous
			sh.previous = entry
			switch {
			case current == entry || sh.hot.Load() == entry:
				err = ErrDoubleDeallocation
			case prev == entry && sh.hot.Load() == 0:
				sh.hint.Store(entry)
				sh.hot.Store(entry)
			case current == 0:
				sh.pending[d.class/64] |= uint64(1) << (d.class % 64)
				cached.Store(entry)
			default:
				p.returnSlot(sh, index, d, state, off)
			}
		} else {
			d.reclassified = false
			p.returnSlot(sh, index, d, state, off)
		}
	}
	if !p.single {
		sh.mu.Unlock()
	}
	return err
}

func (d *slabPoolPage) invalidReturn(off uint32) error {
	if off < d.bump && off%d.stride == 0 {
		return ErrDoubleDeallocation
	}
	return ErrInvalidDeallocation
}

func (p *SlabPool) returnSlot(sh *slabPoolShard, index uint32, d *slabPoolPage, state *uint32, off uint32) {
	if d.free == 0 && d.bump+d.stride > 1<<p.slabShift {
		p.link(sh, index)
	}
	word := *state
	*state = d.free
	d.free = off + 1
	d.live--
	d.requested -= uint64(word &^ slotLive)
}

func (p *SlabPool) flushCached() {
	for i := range p.shards {
		p.flushShard(&p.shards[i])
	}
}

// Under the shard lock, revoke the cache entry before touching the free
// list. Revoking an active reservation leaves it live. Its eventual return
// will miss the CAS and use the ordinary locked path.
func (p *SlabPool) drainClass(sh *slabPoolShard, cell *atomic.Uint64) {
	if cell == &sh.hot {
		sh.hint.Store(0)
	}
	if entry := cell.Swap(0); entry != 0 && entry&slabCheckedOut == 0 {
		slot := entry >> 32
		pos := slot << p.alignShift
		index := uint32(pos >> p.slabShift)
		p.returnSlot(sh, index, &p.pages[index], &p.slots[slot], uint32(pos&((1<<p.slabShift)-1)))
	}
}

func (p *SlabPool) flushShard(sh *slabPoolShard) {
	if !p.single {
		if sh.hot.Load() != 0 {
			p.drainClass(sh, &sh.hot)
		}
		for i, mask := range sh.pending {
			for ; mask != 0; mask &= mask - 1 {
				class := i*64 + bits.TrailingZeros64(mask)
				cell := &sh.returned[class]
				if cell.Load() != 0 {
					p.drainClass(sh, cell)
				}
			}
			sh.pending[i] = 0
		}
		return
	}
	for class, entry := range p.cache {
		if entry == 0 {
			continue
		}
		pos := entry - 1
		index := uint32(pos >> p.slabShift)
		p.returnSlot(&p.shards[0], index, &p.pages[index], &p.slots[pos>>p.alignShift], uint32(pos&((1<<p.slabShift)-1)))
		p.cache[class] = 0
	}
}

func (p *SlabPool) lockAll() {
	if !p.single {
		for i := range p.shards {
			p.shards[i].mu.Lock()
		}
	}
}

func (p *SlabPool) unlockAll() {
	if !p.single {
		for i := len(p.shards) - 1; i >= 0; i-- {
			p.shards[i].mu.Unlock()
		}
	}
}

func (p *SlabPool) allocateRun(size uint64) (unsafe.Pointer, error) {
	need := int(((size - 1) >> p.slabShift) + 1)
	p.lockAll()
	p.flushCached()
	run := 0
	for i := range p.pages {
		d := &p.pages[i]
		if d.span != 0 || d.live != 0 {
			run = 0
			continue
		}
		run++
		if run < need {
			continue
		}
		start := i + 1 - need
		for j := start; j <= i; j++ {
			if p.pages[j].stride != 0 {
				p.unlink(&p.shards[j%len(p.shards)], uint32(j))
			}
			p.pages[j] = slabPoolPage{span: largeTail}
		}
		p.pages[start] = slabPoolPage{span: uint32(need), requested: size}
		p.unlockAll()
		ptr := unsafe.Add(p.base, uint64(start)<<p.slabShift)
		if p.zero {
			clear(unsafe.Slice((*byte)(ptr), int(size)))
		}
		return ptr, nil
	}
	p.unlockAll()
	return nil, ErrPoolExhausted
}

func (p *SlabPool) releaseRun(index, off uint32, size uint64) error {
	p.lockAll()
	d := &p.pages[index]
	if off != 0 || d.span == 0 || d.span == largeTail || size != 0 && size != d.requested {
		p.unlockAll()
		return ErrInvalidDeallocation
	}
	clear(p.pages[index : index+d.span])
	p.unlockAll()
	return nil
}

// SlabPoolStats describes virtual capacity, not resident physical pages.
// Allocated includes size-class rounding. Metadata is outside PoolSize.
type SlabPoolStats struct {
	Reserved, Metadata, Allocated, Requested, Fragmentation, Reusable uint64
	Live, ActiveSlabs, EmptySlabs                                     uint64
}

// Stats takes a consistent snapshot without global counters on the hot path.
func (p *SlabPool) Stats() SlabPoolStats {
	p.lockAll()
	defer p.unlockAll()
	p.flushCached()
	s := SlabPoolStats{Reserved: p.size, Metadata: p.mapped - p.size}
	for i := range p.pages {
		d := &p.pages[i]
		s.Requested += d.requested
		if d.span != 0 {
			s.ActiveSlabs++
			s.Allocated += 1 << p.slabShift
			if d.span != largeTail {
				s.Live++
			}
		} else if d.live != 0 {
			s.Live += uint64(d.live)
			s.ActiveSlabs++
			s.Allocated += uint64(d.stride) * uint64(d.live)
			s.Reusable += ((uint64(1)<<p.slabShift)/uint64(d.stride) - uint64(d.live)) * uint64(d.stride)
		} else {
			s.EmptySlabs++
			s.Reusable += 1 << p.slabShift
		}
	}
	s.Fragmentation = s.Allocated - s.Requested
	return s
}

// Trim advises the OS that empty payload slabs can be reclaimed. This is
// best effort and retains the address range. Live allocations remain valid.
func (p *SlabPool) Trim() {
	p.lockAll()
	defer p.unlockAll()
	p.flushCached()
	for i := 0; i < len(p.pages); {
		if p.pages[i].live != 0 || p.pages[i].span != 0 {
			i++
			continue
		}
		start := i
		for i < len(p.pages) && p.pages[i].live == 0 && p.pages[i].span == 0 {
			i++
		}
		Hint(HintDontNeed, unsafe.Add(p.base, uint64(start)<<p.slabShift), (i-start)<<p.slabShift)
	}
}

// Reset invalidates all allocations and retains the mapping for reuse.
// All users must be quiescent. Reset does not guarantee zeroing.
func (p *SlabPool) Reset() {
	if p.base == nil {
		return
	}
	for i := range p.shards {
		p.shards[i].next = uint32(i)
		clear(p.shards[i].heads[:])
		clear(p.shards[i].returned[:])
		clear(p.shards[i].pending[:])
		p.shards[i].hot.Store(0)
		p.shards[i].hint.Store(0)
		p.shards[i].previous = 0
	}
	for i := range p.pages {
		if p.pages[i].live != 0 {
			start := uint64(i) << p.slabShift
			clear(p.slots[start>>p.alignShift : (start+uint64(p.pages[i].bump))>>p.alignShift])
		}
	}
	p.generation++
	clear(p.cache)
	clear(p.pages)
	Hint(HintDontNeed, p.base, int(p.size))
}

// Free unmaps all payload and metadata. All users must be quiescent.
func (p *SlabPool) Free() error {
	if p == nil || p.base == nil {
		return nil
	}
	if err := munmapRaw(uintptr(p.base), p.mapped); err != nil {
		return err
	}
	*p = SlabPool{}
	return nil
}
