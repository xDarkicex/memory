// Package memory — sharded Hyaline allocator.
//
// ShardedFreeList wraps a global FreeList with per-shard LIFO caches.
// The hot path (same-shard alloc/free) has zero atomics. Deallocate always
// routes to the current goroutine's shard, keeping slots on the local CPU.
// The global FreeList provides batch refills and slab management.
//
// Safe memory reclamation uses shared-slot Hyaline (PLDI 2021). Enter returns
// an opaque handle containing the retirement-list snapshot for this protection
// interval; Leave must consume that exact handle.

package memory

import (
	"runtime"
	"sync"
	"sync/atomic"
	"unsafe"
)

// ShardedFreeList is a sharded, lock-free, fixed-size off-heap allocator.
// N shards each own LIFO caches backed by a shared FreeList for batch refills.
// Safe memory reclamation is provided by Hyaline (hyaline.go).
type ShardedFreeList struct {
	backing   FreeList
	adaptive  bool
	metadata  metadataRegion
	cfg       FreeListConfig
	global    *FreeList
	shards    []shard
	numShards int
	gen       atomic.Uint64
	hyHeader  hyalineHeader
}

type shard struct {
	_        [64]byte     // Padding to prevent false sharing
	recycled shardCache   // Slots from Deallocate (need activateSlot on pop)
	fresh    freshCache   // Slots from BatchAllocate (already accounted)
	batch    hyalineBatch // Hyaline retirement batch (per-shard, mutex-protected)
	batchMu  sync.Mutex   // Protects batch; uncontended under procpin (P-bound sharding)
}

// A ShardedFreeList slot carries Hyaline's five 8-byte intrusive fields plus
// the four-byte allocator/shard ownership word at offset 40.
const shardedFreeListMetadataSize = 44

// NewShardedFreeList creates a sharded allocator with numShards shards.
// If numShards <= 0, defaults to 64 (over-provisioned to reduce hash collisions
// across GOMAXPROCS cores without requiring procpin).
func NewShardedFreeList(cfg FreeListConfig, align uint64, numShards int) (*ShardedFreeList, error) {
	return initShardedFreeList(&ShardedFreeList{}, cfg, align, numShards, true)
}

func initShardedFreeList(sfl *ShardedFreeList, cfg FreeListConfig, align uint64, numShards int, adaptive bool) (*ShardedFreeList, error) {
	if numShards <= 0 {
		numShards = 64
	}
	if numShards&(numShards-1) != 0 {
		n := 1
		for n < numShards {
			if n > int(^uint(0)>>2) {
				return nil, ErrInvalidSize
			}
			n <<= 1
		}
		numShards = n
	}
	if cfg.SlotSize < shardedFreeListMetadataSize {
		cfg.SlotSize = shardedFreeListMetadataSize
	}
	// NRef is updated with 64-bit atomics at offset 24 in every slot, so both
	// the mmap base and every slot stride must preserve 8-byte alignment.
	if align == 1 || align == 2 || align == 4 {
		align = 8
	}

	global, err := initFreeList(&sfl.backing, cfg, align)
	if err != nil {
		return nil, err
	}

	metadata, err := mapMetadata(numShards, unsafe.Sizeof(shard{}))
	if err != nil {
		_ = global.Free()
		return nil, err
	}
	cursor := metadata.base
	shards := takeTable[shard](&cursor, numShards)

	sfl.metadata = metadata
	sfl.adaptive = adaptive
	sfl.cfg = global.cfg
	sfl.global = global
	sfl.shards = shards
	sfl.numShards = numShards
	hyalineHeaderInit(&sfl.hyHeader)
	if sfl.adaptive {
		defaultShardedFreeListPID.register(sfl)
	}

	return sfl, nil
}

// activateSlot sets the double-free guard for a slot popped from recycled.
// The slot's metadata at offset 40 contains structIdx in the lower 24 bits.
//
//go:nocheckptr
func (sfl *ShardedFreeList) activateSlot(ptr unsafe.Pointer) {
	meta := *(*uint32)(unsafe.Add(ptr, 40))
	structIdx := int(unpackStructIdx(meta))
	base := uintptr(unsafe.Pointer(&sfl.global.slabStructs[structIdx].data[0]))
	si := sfl.global.slotIndex(ptr, base, structIdx)
	sfl.global.slotGeneration(si).Store(1)
}

// setHomeShard updates the shard index on a slot that already carries its
// ShardedFreeList ownership word at offset 40.
//
//go:nocheckptr
func setHomeShard(ptr unsafe.Pointer, shardIdx uint8) {
	meta := *(*uint32)(unsafe.Add(ptr, 40))
	*(*uint32)(unsafe.Add(ptr, 40)) = packSlotMeta(unpackStructIdx(meta), shardIdx)
}

// setFreshHomeShard initializes offset 40 for a slot obtained directly from
// the global FreeList. Its authoritative structIdx is still at offset 24;
// offset 40 may contain arbitrary payload from a previous allocation.
//
//go:nocheckptr
func setFreshHomeShard(ptr unsafe.Pointer, shardIdx uint8) {
	globalMeta := *(*uint32)(unsafe.Add(ptr, 24))
	*(*uint32)(unsafe.Add(ptr, 40)) = packSlotMeta(unpackStructIdx(globalMeta), shardIdx)
}

// cacheFresh transfers one BatchAllocate-owned slot to a shard cache. A
// concurrent refill can fill the bounded cache between the caller's refill
// and this push. In that case ownership must go back to the global FreeList;
// dropping the failed push would permanently lose an allocated slot.
func (sfl *ShardedFreeList) cacheFresh(sh *shard, slot []byte, shardIdx int) {
	ptr := unsafe.Pointer(unsafe.SliceData(slot))
	setFreshHomeShard(ptr, uint8(shardIdx))
	if sh.fresh.push(ptr) {
		return
	}
	if err := sfl.global.Deallocate(slot); err != nil {
		panic(err)
	}
}

// hyalineFreeFn pushes all nodes in a freed Hyaline batch back to the global
// FreeList. Each node's structIdx is read from offset 40 (preserved during
// Hyaline operations at offsets 0, 8, 16, 24, 32).
//
//go:nocheckptr
func (sfl *ShardedFreeList) hyalineFreeFn(batchHead unsafe.Pointer) {
	// Start from batch.first (stored at offset 32 of batch head after flush).
	first := ptrAt(batchHead, 32) // offset 32: first_node → batch.first
	for curr := first; curr != nil; {
		next := ptrAt(curr, 16) // offset 16: batch_next
		meta := *(*uint32)(unsafe.Add(curr, 40))
		structIdx := int(unpackStructIdx(meta))
		sfl.global.pushFree(curr, int32(structIdx))
		curr = next
	}
}

// HyalineEnter starts a protection interval and returns its opaque handle.
// The preferred slot is normally the caller's shard index. Shared slots are
// safe; if that slot's checked 16-bit reference count is full, Enter probes the
// remaining slots and returns ErrHyalineSaturated only if all are full.
func (sfl *ShardedFreeList) HyalineEnter(preferredSlot int) (HyalineHandle, error) {
	return hyalineEnter(&sfl.hyHeader, preferredSlot)
}

// HyalineLeave ends the protection interval represented by handle. Every
// successful HyalineEnter must have exactly one matching HyalineLeave.
func (sfl *ShardedFreeList) HyalineLeave(handle HyalineHandle) error {
	return hyalineLeave(&sfl.hyHeader, handle, sfl.hyalineFreeFn)
}

// Allocate returns a fixed-size slot from the sharded allocator.
//
//go:nocheckptr
func (sfl *ShardedFreeList) Allocate() ([]byte, error) {
	gen := sfl.gen.Load()
	startShardIdx := getShard(sfl.numShards)
	slotSize := sfl.cfg.SlotSize

	for i := 0; i < sfl.numShards; i++ {
		shardIdx := (startShardIdx + i) & (sfl.numShards - 1)
		sh := &sfl.shards[shardIdx]

		if ptr := sh.fresh.pop(); ptr != nil {
			if sfl.gen.Load() != gen {
				goto retry
			}
			setHomeShard(ptr, uint8(shardIdx))
			return unsafe.Slice((*byte)(ptr), int(slotSize)), nil
		}

		if ptr := sh.recycled.pop(); ptr != nil {
			if sfl.gen.Load() != gen {
				goto retry
			}
			sfl.activateSlot(ptr)
			setHomeShard(ptr, uint8(shardIdx))
			return unsafe.Slice((*byte)(ptr), int(slotSize)), nil
		}
	}

	// Batch refill from global FreeList.
	{
		var slots [batchSize][]byte
		count, err := sfl.global.BatchAllocate(slots[:])
		if count == 0 {
			// Global FreeList is empty. Hyaline reclamation is continuous
			// (distributed across Leave calls), but other goroutines may
			// have just freed batches. Retry once.
			count2, err2 := sfl.global.BatchAllocate(slots[:])
			if count2 > 0 {
				count = count2
				err = err2
				goto fill
			}
			if err2 != nil {
				// Pool exhaustion: memory is stranded in per-shard Hyaline batches.
				// Step 1: Force-flush all partial batches into Hyaline slot chains.
				sfl.forceReclamation()
				// Published batches are acknowledged only by the callers whose
				// Enter intervals overlap them. Draining a live slot on behalf of
				// those callers would be a use-after-free, so there is deliberately
				// no out-of-band "drain all" operation.
				count2, err2 = sfl.global.BatchAllocate(slots[:])
				if count2 > 0 {
					count = count2
					err = err2
					goto fill
				}
				return nil, err2
			}
			if err != nil {
				return nil, err
			}
			return nil, ErrFreelistExhausted
		}
	fill:
		if err != nil {
			return nil, err
		}

		homeSh := &sfl.shards[startShardIdx]
		for i := 1; i < count; i++ {
			sfl.cacheFresh(homeSh, slots[i], startShardIdx)
		}

		ptr := unsafe.Pointer(unsafe.SliceData(slots[0]))
		setFreshHomeShard(ptr, uint8(startShardIdx))
		return unsafe.Slice((*byte)(ptr), int(slotSize)), nil
	}

retry:
	return sfl.Allocate()
}

// Deallocate returns a slot to the sharded caches.
//
//go:nocheckptr
func (sfl *ShardedFreeList) Deallocate(slot []byte) error {
	if len(slot) == 0 || uint64(len(slot)) != sfl.cfg.SlotSize {
		return ErrInvalidDeallocation
	}

	ptr := unsafe.Pointer(unsafe.SliceData(slot))

	var structIdx int
	var base uintptr
	fastPathOK := false
	if meta := *(*uint32)(unsafe.Add(ptr, 40)); int(unpackStructIdx(meta)) >= 0 && int(unpackStructIdx(meta)) < int(sfl.global.slabLen.Load()) {
		si := int(unpackStructIdx(meta))
		b := uintptr(unsafe.Pointer(&sfl.global.slabStructs[si].data[0]))
		off := uintptr(ptr) - b
		if off < uintptr(sfl.cfg.SlabSize) && off%uintptr(sfl.cfg.SlotSize) == 0 {
			structIdx = si
			base = b
			fastPathOK = true
		}
	}

	if !fastPathOK {
		sfl.global.slabMu.RLock()
		structIdx, base = sfl.global.findSlabIdxLocked(ptr)
		sfl.global.slabMu.RUnlock()
		if structIdx < 0 {
			return ErrInvalidDeallocation
		}
	}

	si := sfl.global.slotIndex(ptr, base, structIdx)
	if sfl.global.slotGeneration(si).Swap(0) == 0 {
		return ErrDoubleDeallocation
	}

	currentShard := getShard(sfl.numShards)

	for i := 0; i < sfl.numShards; i++ {
		shardIdx := (currentShard + i) & (sfl.numShards - 1)
		*(*uint32)(unsafe.Add(ptr, 40)) = packSlotMeta(int32(structIdx), uint8(shardIdx))

		if sfl.shards[shardIdx].recycled.push(ptr) {
			return nil
		}
	}

	slotSize := sfl.cfg.SlotSize
	for {
		allocated := sfl.global.allocated.Load()
		if allocated < slotSize {
			sfl.global.allocated.Store(0)
			break
		}
		if sfl.global.allocated.CompareAndSwap(allocated, allocated-slotSize) {
			break
		}
	}

	*(*uint32)(unsafe.Add(ptr, 40)) = packSlotMeta(int32(structIdx), uint8(currentShard))
	sfl.global.pushFree(ptr, int32(structIdx))
	return nil
}

// Retire defers reclamation of a slot via Hyaline reference counting.
// The slot is added to the calling shard's retirement batch. When the batch
// reaches the Hyaline threshold, it flushes to the global header. Reclamation
// happens when all goroutines that entered the corresponding slots have left.
//
//go:nocheckptr
func (sfl *ShardedFreeList) Retire(slot []byte) error {
	if len(slot) == 0 || uint64(len(slot)) != sfl.cfg.SlotSize {
		return ErrInvalidDeallocation
	}

	ptr := unsafe.Pointer(unsafe.SliceData(slot))

	var structIdx int
	var base uintptr
	fastPathOK := false
	if meta := *(*uint32)(unsafe.Add(ptr, 40)); int(unpackStructIdx(meta)) >= 0 && int(unpackStructIdx(meta)) < int(sfl.global.slabLen.Load()) {
		si := int(unpackStructIdx(meta))
		b := uintptr(unsafe.Pointer(&sfl.global.slabStructs[si].data[0]))
		off := uintptr(ptr) - b
		if off < uintptr(sfl.cfg.SlabSize) && off%uintptr(sfl.cfg.SlotSize) == 0 {
			structIdx = si
			base = b
			fastPathOK = true
		}
	}

	if !fastPathOK {
		sfl.global.slabMu.RLock()
		structIdx, base = sfl.global.findSlabIdxLocked(ptr)
		sfl.global.slabMu.RUnlock()
		if structIdx < 0 {
			return ErrInvalidDeallocation
		}
	}

	si := sfl.global.slotIndex(ptr, base, structIdx)
	if sfl.global.slotGeneration(si).Swap(0) == 0 {
		return ErrDoubleDeallocation
	}

	slotSize := sfl.cfg.SlotSize
	for {
		allocated := sfl.global.allocated.Load()
		if allocated < slotSize {
			sfl.global.allocated.Store(0)
			break
		}
		if sfl.global.allocated.CompareAndSwap(allocated, allocated-slotSize) {
			break
		}
	}

	// Preserve structIdx at offset 40 for the freeFn callback.
	currentShard := getShard(sfl.numShards)
	*(*uint32)(unsafe.Add(ptr, 40)) = packSlotMeta(int32(structIdx), uint8(currentShard))

	sh := &sfl.shards[currentShard]
	sh.batchMu.Lock()
	hyalineRetire(&sfl.hyHeader, &sh.batch, ptr, sfl.hyalineFreeFn)
	sh.batchMu.Unlock()
	return nil
}

// Reset releases all in-flight slots and reinitializes shards.
// WARNING: Not concurrent-safe. Caller must ensure quiescence.
func (sfl *ShardedFreeList) Reset() {
	if sfl.adaptive {
		defaultShardedFreeListPID.unregister(sfl)
	}
	sfl.gen.Add(1)
	sfl.global.Reset()
	hyalineHeaderInit(&sfl.hyHeader)
	for i := range sfl.shards {
		sfl.shards[i].recycled.head.Store(0)
		sfl.shards[i].recycled.len.Store(0)
		sfl.shards[i].fresh.head.Store(0)
		sfl.shards[i].fresh.len.Store(0)
		hyalineBatchInit(&sfl.shards[i].batch)
	}

	// Restart the adaptive PID state for the new lifecycle.
	if sfl.adaptive {
		defaultShardedFreeListPID.register(sfl)
	}
}

// Free releases all resources. The allocator must not be used after Free.
func (sfl *ShardedFreeList) Free() error {
	if sfl.adaptive {
		defaultShardedFreeListPID.unregister(sfl)
	}
	sfl.gen.Add(1)
	sfl.shards = nil
	err := sfl.global.Free()
	if e := sfl.metadata.free(); err == nil {
		err = e
	}
	return err
}

// Stats returns a point-in-time snapshot of allocator state.
func (sfl *ShardedFreeList) Stats() FreeListStats {
	return sfl.global.Stats()
}

// forceReclamation consolidates every unpublished per-shard partial batch.
// Full k+1-node batches are always publishable. The one possible remainder is
// published only if it has enough representative nodes for the active-slot
// snapshot; otherwise it is left intact on shard 0 for a later retirement or
// force pass. Holding all batch locks makes the intrusive relinking atomic with
// respect to Retire and gives a single global remainder smaller than k+1.
func (sfl *ShardedFreeList) forceReclamation() {
	func() {
		for i := range sfl.shards {
			sfl.shards[i].batchMu.Lock()
		}
		defer func() {
			for i := len(sfl.shards) - 1; i >= 0; i-- {
				sfl.shards[i].batchMu.Unlock()
			}
		}()

		var combined hyalineBatch
		for i := range sfl.shards {
			hyalineBatchAppend(&combined, &sfl.shards[i].batch)
		}

		for combined.counter >= hyalineBatchThreshold {
			batch := hyalineBatchTake(&combined, hyalineBatchThreshold)
			hyalineBatchBind(&batch)
			if !hyalineRetireFlush(&sfl.hyHeader, &batch, sfl.hyalineFreeFn) {
				panic("memory: full Hyaline batch was not publishable")
			}
		}

		if combined.counter > 0 {
			hyalineBatchBind(&combined)
			if !hyalineRetireFlush(&sfl.hyHeader, &combined, sfl.hyalineFreeFn) {
				sfl.shards[0].batch = combined
			}
		}
	}()

	// Yield only after releasing the batch locks so retiring goroutines can
	// publish new work while active readers complete their intervals.
	for i := 0; i < 4; i++ {
		runtime.Gosched()
	}
}
