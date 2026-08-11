// Package memory implements the shared-slot Hyaline reclamation algorithm
// described in PLDI 2021, Figure 7 (the double-width-CAS variant).
//
// The original implementation in this package used the Hyaline-1 single-bit
// slot encoding while allowing multiple callers to share a slot. Hyaline-1
// requires a unique slot per concurrent caller; sharing it loses protection
// and can orphan retirement chains. This implementation instead couples the
// active-reference count (HRef) and retirement-list head (HPtr) in one atomic
// word and returns the HPtr snapshot from Enter as an opaque handle. Leave uses
// that handle as the inclusive end marker of the retirement sublist that the
// caller must acknowledge.
//
// State packing uses the same <=48-bit virtual-address invariant already
// required by FreeList's ABA-tagged head:
//
//	bits  0..47  HPtr: retirement-list head
//	bits 48..63  HRef: active callers in this shared slot
//
// All transitions of HRef and HPtr are a single atomic CAS. HRef is never
// allowed to wrap: Enter probes another slot if its preferred slot is full and
// reports saturation if every slot is full.
package memory

import (
	"math/bits"
	"sync/atomic"
	"unsafe"
)

const hyalineOrder = 6
const hyalineK = 1 << hyalineOrder

const (
	hyalinePtrMask  = (uint64(1) << 48) - 1
	hyalineRefShift = 48
	hyalineMaxRefs  = (uint64(1) << 16) - 1

	// Adding hyalineAdjustment once for every one of the 2^hyalineOrder
	// slots wraps an unsigned 64-bit reference count back to zero. This is the
	// Adjs constant from Figure 7 of the Hyaline paper.
	hyalineAdjustment = uint64(1) << (64 - hyalineOrder)

	// The reference algorithm requires at least k+1 nodes per normal batch:
	// at most k nodes are used as per-slot list entries and one carries NRef.
	// This implementation keeps Next and NRef in distinct fields, allowing the
	// NRef node to double as a representative in the safe-partial extension.
	hyalineBatchThreshold = hyalineK + 1
)

// HyalineHandle identifies one successful shared-slot reservation. Its fields
// are deliberately private: only HyalineEnter can construct a valid handle.
// Handles are values and must be consumed exactly once by HyalineLeave.
type HyalineHandle struct {
	owner *hyalineHeader
	slot  uint16
	end   uint64
}

func hyalinePtr(v uint64) uint64  { return v & hyalinePtrMask }
func hyalineRefs(v uint64) uint64 { return v >> hyalineRefShift }

func hyalineHead(refs, ptr uint64) uint64 {
	return refs<<hyalineRefShift | ptr&hyalinePtrMask
}

type hyalineSlot struct {
	_    [64]byte
	head atomic.Uint64
}

type hyalineHeader struct {
	slots [hyalineK]hyalineSlot

	// A lower adaptive threshold requests an early flush. Early publication is
	// still safe because hyalineRetireFlush first snapshots active slots and
	// refuses a batch with fewer representative nodes than that snapshot.
	threshold atomic.Uint64
}

func hyalineHeaderInit(h *hyalineHeader) {
	for i := range h.slots {
		h.slots[i].head.Store(0)
	}
	h.threshold.Store(hyalineBatchThreshold)
}

// hyalineEnter atomically increments HRef and returns the HPtr snapshot that
// bounds this caller's protection interval. If the preferred slot's 16-bit
// HRef is full, other slots are probed; no counter is ever saturated or
// wrapped.
func hyalineEnter(h *hyalineHeader, preferred int) (HyalineHandle, error) {
	start := preferred & (hyalineK - 1)
	for probe := 0; probe < hyalineK; probe++ {
		slotIdx := (start + probe) & (hyalineK - 1)
		slot := &h.slots[slotIdx]
		for {
			old := slot.head.Load()
			refs := hyalineRefs(old)
			if refs == hyalineMaxRefs {
				break
			}
			if slot.head.CompareAndSwap(old, hyalineHead(refs+1, hyalinePtr(old))) {
				return HyalineHandle{owner: h, slot: uint16(slotIdx), end: hyalinePtr(old)}, nil
			}
		}
	}
	return HyalineHandle{}, ErrHyalineSaturated
}

// ptrAt loads a uint64 from off-heap memory at ptr+offset and materializes it
// as an unsafe.Pointer.
//
//go:nocheckptr
func ptrAt(ptr unsafe.Pointer, offset uintptr) unsafe.Pointer {
	val := *(*uint64)(unsafe.Add(ptr, offset))
	return unsafe.Pointer(uintptr(val))
}

// storePtr writes an off-heap pointer as uint64 at ptr+offset.
//
//go:nocheckptr
func storePtr(ptr unsafe.Pointer, offset uintptr, val unsafe.Pointer) {
	*(*uint64)(unsafe.Add(ptr, offset)) = uint64(uintptr(val))
}

// hyalineFreeList defers callbacks until the current traversal/retirement
// transition is complete. A batch head's offset 0 is no longer needed after
// its NRef reaches zero, so it is reused as the local free-list link.
type hyalineFreeList struct {
	head unsafe.Pointer
}

func (list *hyalineFreeList) add(batchHead unsafe.Pointer) {
	storePtr(batchHead, 0, list.head)
	list.head = batchHead
}

func (list *hyalineFreeList) free(freeFn func(batchHead unsafe.Pointer)) {
	for list.head != nil {
		batchHead := list.head
		list.head = ptrAt(batchHead, 0)
		freeFn(batchHead)
	}
}

// hyalineAdjust applies a signed/unsigned reference adjustment to the batch
// represented by node. Go integer overflow is defined modulo 2^64, matching
// the reference algorithm's unsigned NRef arithmetic.
//
//go:nocheckptr
func hyalineAdjust(node unsafe.Pointer, adjustment uint64, freeList *hyalineFreeList) {
	if node == nil {
		return
	}
	batchHead := ptrAt(node, 8)
	refsPtr := (*uint64)(unsafe.Add(batchHead, 24))
	if atomic.AddUint64(refsPtr, adjustment) == 0 {
		freeList.add(batchHead)
	}
}

// hyalineTraverse acknowledges every retirement-list node from start through
// end, inclusively. end is the HPtr snapshot captured by Enter. The inclusive
// endpoint is what keeps the handle node protected from ABA until this caller
// has finished reading it.
//
//go:nocheckptr
func hyalineTraverse(start, end unsafe.Pointer, freeList *hyalineFreeList) {
	for curr := start; curr != nil; {
		next := ptrAt(curr, 0)
		hyalineAdjust(curr, ^uint64(0), freeList) // NRef -= 1
		if uint64(uintptr(curr)) == uint64(uintptr(end)) {
			return
		}
		curr = next
	}
}

// hyalineLeave atomically decrements HRef. The current first node is accounted
// for by HRef itself; older nodes are acknowledged by traversing back through
// the caller's captured handle. When the last caller leaves, HPtr is detached
// in the same CAS and its batch receives this slot's Adjs contribution.
//
//go:nocheckptr
func hyalineLeave(h *hyalineHeader, handle HyalineHandle, freeFn func(batchHead unsafe.Pointer)) error {
	if handle.owner != h || int(handle.slot) >= hyalineK || handle.end&^hyalinePtrMask != 0 {
		return ErrInvalidHyalineHandle
	}

	slot := &h.slots[handle.slot]
	var curr, next unsafe.Pointer
	var wasLast bool

	for {
		old := slot.head.Load()
		refs := hyalineRefs(old)
		if refs == 0 {
			return ErrUnbalancedHyalineLeave
		}

		currBits := hyalinePtr(old)
		curr = unsafe.Pointer(uintptr(currBits))
		if currBits != handle.end && curr != nil {
			next = ptrAt(curr, 0)
		} else {
			next = nil
		}

		newPtr := currBits
		wasLast = refs == 1
		if wasLast {
			newPtr = 0
		}
		if slot.head.CompareAndSwap(old, hyalineHead(refs-1, newPtr)) {
			break
		}
	}

	var freeList hyalineFreeList
	if wasLast && curr != nil {
		hyalineAdjust(curr, hyalineAdjustment, &freeList)
	}
	if uint64(uintptr(curr)) != handle.end {
		hyalineTraverse(next, unsafe.Pointer(uintptr(handle.end)), &freeList)
	}
	freeList.free(freeFn)
	return nil
}

// hyalineBatch is a per-shard accumulation buffer. first is newest, last is
// oldest and is also the batch's NRef node.
type hyalineBatch struct {
	first   unsafe.Pointer
	last    unsafe.Pointer
	counter uint64
}

func hyalineBatchInit(b *hyalineBatch) {
	b.first = nil
	b.last = nil
	b.counter = 0
}

// hyalineBatchAppend concatenates src after dst's oldest node. Both batches
// are unpublished and exclusively owned by their shard locks.
func hyalineBatchAppend(dst, src *hyalineBatch) {
	if src.counter == 0 {
		return
	}
	if dst.counter == 0 {
		*dst = *src
		hyalineBatchInit(src)
		return
	}
	storePtr(dst.last, 16, src.first)
	dst.last = src.last
	dst.counter += src.counter
	hyalineBatchInit(src)
}

// hyalineBatchTake removes the first count nodes from src. It is used only on
// unpublished batches while every shard batch lock is held.
func hyalineBatchTake(src *hyalineBatch, count uint64) hyalineBatch {
	if count == 0 || count > src.counter {
		return hyalineBatch{}
	}

	first := src.first
	last := first
	for i := uint64(1); i < count; i++ {
		last = ptrAt(last, 16)
	}
	next := ptrAt(last, 16)
	storePtr(last, 16, nil)

	result := hyalineBatch{first: first, last: last, counter: count}
	src.first = next
	src.counter -= count
	if src.counter == 0 {
		src.last = nil
	}
	return result
}

// hyalineBatchBind makes every node refer to the batch's NRef node. This is
// normally established incrementally by hyalineRetire; force reclamation calls
// it after merging and splitting per-shard partial batches.
func hyalineBatchBind(batch *hyalineBatch) {
	if batch.counter == 0 {
		return
	}
	curr := batch.first
	for i := uint64(0); i < batch.counter; i++ {
		storePtr(curr, 8, batch.last)
		curr = ptrAt(curr, 16)
	}
}

//go:nocheckptr
func hyalineRetire(h *hyalineHeader, batch *hyalineBatch, node unsafe.Pointer, freeFn func(batchHead unsafe.Pointer)) {
	if batch.first == nil {
		batch.last = node
		*(*uint64)(unsafe.Add(node, 24)) = 0 // NRef
	}

	storePtr(node, 8, batch.last)   // NRefNode
	storePtr(node, 16, batch.first) // BatchNext
	batch.first = node
	batch.counter++

	threshold := h.threshold.Load()
	if threshold == 0 {
		threshold = 1
	}
	if batch.counter >= threshold {
		_ = hyalineRetireFlush(h, batch, freeFn)
	}
}

// hyalineActiveSnapshot returns the slots active at each slot's observation
// point. A caller entering after its slot was observed empty cannot reference
// nodes already retired into batch, so omitting that later caller is safe.
func hyalineActiveSnapshot(h *hyalineHeader) uint64 {
	var active uint64
	for i := range h.slots {
		if hyalineRefs(h.slots[i].head.Load()) != 0 {
			active |= uint64(1) << i
		}
	}
	return active
}

// hyalineRetireFlush publishes a batch according to Figure 7. It returns false
// without changing the batch when an undersized forced batch lacks one list
// node for every slot active in its snapshot. Normal batches contain k+1 nodes
// and therefore always publish.
//
//go:nocheckptr
func hyalineRetireFlush(h *hyalineHeader, batch *hyalineBatch, freeFn func(batchHead unsafe.Pointer)) bool {
	if batch.counter == 0 {
		return true
	}

	active := hyalineActiveSnapshot(h)
	if uint64(bits.OnesCount64(active)) > batch.counter {
		return false
	}

	// freeFn traverses BatchNext from this pointer after NRef reaches zero.
	storePtr(batch.last, 32, batch.first)
	*(*uint64)(unsafe.Add(batch.last, 24)) = 0

	curr := batch.first
	var emptyAdjustment uint64
	hasEmpty := false
	var freeList hyalineFreeList

	for i := 0; i < hyalineK; i++ {
		if active&(uint64(1)<<i) == 0 {
			hasEmpty = true
			emptyAdjustment += hyalineAdjustment
			continue
		}

		slot := &h.slots[i]
		for {
			old := slot.head.Load()
			refs := hyalineRefs(old)
			if refs == 0 {
				hasEmpty = true
				emptyAdjustment += hyalineAdjustment
				break
			}

			prev := hyalinePtr(old)
			storePtr(curr, 0, unsafe.Pointer(uintptr(prev)))
			if slot.head.CompareAndSwap(old, hyalineHead(refs, uint64(uintptr(curr)))) {
				if prev != 0 {
					hyalineAdjust(unsafe.Pointer(uintptr(prev)), hyalineAdjustment+refs, &freeList)
				}
				curr = ptrAt(curr, 16)
				break
			}
		}
	}

	if hasEmpty {
		hyalineAdjust(batch.first, emptyAdjustment, &freeList)
	}
	hyalineBatchInit(batch)
	freeList.free(freeFn)
	return true
}
