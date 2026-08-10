// Package memory — Hyaline safe memory reclamation (PLDI 2021).
//
// Hyaline replaces hazard pointers for the ShardedFreeList. Reference counting
// happens only during reclamation, not during object access. The hot path
// (enter) is a single atomic store with no fence or CAS.
//
// This implements the single-width CAS variant (lfsmr_cas1.h). In this variant:
//
//   - enter increments the slot's occupancy count via CAS (no pointer tracking)
//   - retire queues nodes into occupied slots via CAS, increments batch refs
//   - leave drains all queued nodes, decrements batch refs, frees when zero
//
// Reference counting model (CAS1):
//
//	refs starts at 0 in the batch-head node (the first node added to the batch,
//	a.k.a. batch.last). When a batch is retired, refs += (number of slots that
//	were occupied and received a node from this batch). Each leave that drains
//	a node from this batch does fetch_sub(1) on refs. When refs reaches 0,
//	all slots have acknowledged and the batch is safe to free.
//
//	If no slots are occupied at retire time (adjs == 0), the batch is freed
//	immediately — no goroutine could be accessing the nodes.
//
// The key guarantee: a goroutine that enters slot X before retire and leaves
// after retire will drain the nodes queued to slot X during its leave. Nodes
// are never freed until all counted slots have acknowledged via leave.

package memory

import (
	"runtime"
	"sync/atomic"
	"unsafe"
)

// hyalineOrder is log2(number of slots). k = 2^order = 64 slots.
const hyalineOrder = 6

// hyalineK is the number of Hyaline vector slots.
const hyalineK = 1 << hyalineOrder

// hyalineChainMask is the low 48 bits: the queued-chain pointer.
const hyalineChainMask = (uint64(1) << 48) - 1

// hyalineCountShift is where the occupancy count starts.
const hyalineCountShift = 48

// hyalineMaxCount is the largest representable occupancy.
const hyalineMaxCount = (uint64(1) << 16) - 1

// hyalineMaxEnterSpins bounds how long hyalineEnter will wait for occupancy to
// fall below hyalineMaxCount before treating the slot as corrupt.
//
// The count is exact, so reaching hyalineMaxCount means 65535 callers are inside
// one slot simultaneously. Real contention drains within a handful of yields;
// a count that never falls means Enter/Leave are unbalanced and the missing
// Leaves are never coming. Spinning forever there would burn a P silently, so
// the wait is bounded and the imbalance is reported instead.
const hyalineMaxEnterSpins = 1 << 20

func hyalineChain(v uint64) uint64 { return v & hyalineChainMask }
func hyalineCount(v uint64) uint64 { return v >> hyalineCountShift }

func hyalinePack(count, chain uint64) uint64 {
	return (count << hyalineCountShift) | (chain & hyalineChainMask)
}

// hyalineSlot is a single Hyaline vector slot, cache-line padded.
//
// State encoding — one word, so occupancy and the queued chain move together:
//
//	bits  0..47  — head of the queued node chain (0 = empty)
//	bits 48..63  — occupancy count: how many callers are currently inside
//
// A count rather than a flag is what makes Enter/Leave composable when two
// callers map to the same slot: the chain is only drained when the LAST of
// them leaves, so a batch can never be acknowledged while a caller that
// entered before the retire is still inside.
//
// User-space pointers are 48-bit on amd64 and arm64, so the top 16 bits are
// available. This is not a new assumption: freelist.go already requires
// <=48-bit addresses for its tagged-pointer ABA scheme and rejects wider
// address spaces at construction (ErrLA57, tagShift). Note that check samples a
// single mapping, so it is weaker than a per-slab invariant;
// TestHyalinePointerPacking re-checks the property against real slab addresses.
type hyalineSlot struct {
	_    [64]byte
	head atomic.Uint64
}

// hyalineHeader manages k Hyaline slots shared across all shards.
type hyalineHeader struct {
	slots     [hyalineK]hyalineSlot
	threshold atomic.Uint64
}

// hyalineHeaderInit prepares the shared slot vector.
func hyalineHeaderInit(h *hyalineHeader) {
	for i := 0; i < hyalineK; i++ {
		h.slots[i].head.Store(0)
	}
	h.threshold.Store(hyalineK + 1)
}

// hyalineEnter marks a slot as occupied by one more caller.
//
// This must not clobber a chain queued by a concurrent retire, and must not
// lose an existing occupant's presence, so it is a CAS loop rather than a
// store. Uncontended it is one CAS.
//
// At hyalineMaxCount it applies backpressure rather than saturating: the count
// has to stay exact, because a saturated count could not be decremented by the
// matching Leave and would pin the slot as occupied forever, and a wrapped one
// would report the slot empty while callers are still inside. The wait is
// bounded by hyalineMaxEnterSpins yields; exceeding it panics rather than
// spinning silently.
//
// The bound is a yield count, NOT a time bound, and the wall-clock interval it
// buys is scheduler-dependent: measured at roughly 40-110ms across 10- and
// 18-core arm64 hosts, and it got *shorter* under CPU load. Exhausting it means
// the slot stayed at 65535 for that interval. That is overwhelmingly an
// unbalanced Enter/Leave, but it is not proof of one: 65535 genuinely
// concurrent holders whose first Leave is delayed past the interval will also
// panic. Sizing this is a judgement call, not a correctness property.
func hyalineEnter(h *hyalineHeader, slotIdx int) {
	slot := &h.slots[slotIdx]
	spins := 0
	for {
		old := slot.head.Load()
		count := hyalineCount(old)
		if count == hyalineMaxCount {
			spins++
			if spins > hyalineMaxEnterSpins {
				panic("memory: Hyaline slot occupancy stuck at 65535 across " +
					"hyalineMaxEnterSpins yields; the usual cause is an " +
					"unbalanced HyalineEnter (every HyalineEnter must be paired " +
					"with exactly one HyalineLeave), but extreme delayed-Leave " +
					"contention on one slot can also reach this")
			}
			runtime.Gosched()
			continue
		}
		if slot.head.CompareAndSwap(old, hyalinePack(count+1, hyalineChain(old))) {
			return
		}
	}
}

// ptrAt is a helper that loads a uint64 from off-heap memory at ptr+offset
// and converts it to unsafe.Pointer. This is the materialization point for
// pointers stored in off-heap node metadata.
//go:nocheckptr
func ptrAt(ptr unsafe.Pointer, offset uintptr) unsafe.Pointer {
	val := *(*uint64)(unsafe.Add(ptr, offset))
	return unsafe.Pointer(uintptr(val))
}

// storePtr writes a pointer as uint64 at ptr+offset.
//go:nocheckptr
func storePtr(ptr unsafe.Pointer, offset uintptr, val unsafe.Pointer) {
	*(*uint64)(unsafe.Add(ptr, offset)) = uint64(uintptr(val))
}

// hyalineLeave clears the occupied flag and drains any queued retired nodes.
//go:nocheckptr
func hyalineLeave(h *hyalineHeader, slotIdx int, freeFn func(batchHead unsafe.Pointer)) {
	slot := &h.slots[slotIdx]

	// Decrement occupancy, and take the queued chain only if we are the last
	// caller out. Both happen in one CAS: if they were separate atomics, a
	// caller entering between them could have its batch drained out from
	// under it, which is the defect this replaces.
	var curr uint64
	for {
		old := slot.head.Load()
		count := hyalineCount(old)
		if count == 0 {
			// Unbalanced leave. Do nothing rather than free someone's chain.
			return
		}
		if count > 1 {
			// Others are still inside: leave the chain for the last one.
			if slot.head.CompareAndSwap(old, hyalinePack(count-1, hyalineChain(old))) {
				return
			}
			continue
		}
		// Last one out: clear occupancy and take the chain atomically.
		if slot.head.CompareAndSwap(old, 0) {
			curr = hyalineChain(old)
			break
		}
	}
	if curr == 0 {
		return
	}

	var freeList unsafe.Pointer
	for curr != 0 {
		// Materialize node pointer from the slot's uint64 value.
		nodePtr := unsafe.Pointer(uintptr(curr))

		next := *(*uint64)(nodePtr)                // offset 0: next in chain
		batchHead := ptrAt(nodePtr, 8)             // offset 8: batch_head → batch head
		refsPtr := (*int64)(unsafe.Add(batchHead, 24)) // offset 24: refs

		if atomic.AddInt64(refsPtr, -1) == 0 {
			storePtr(batchHead, 0, freeList)
			freeList = batchHead
		}

		curr = next
	}

	for freeList != nil {
		batchHead := freeList
		freeList = ptrAt(batchHead, 0) // offset 0: next in free list
		freeFn(batchHead)
	}
}

// hyalineDrainAll drains queued retired nodes from unoccupied Hyaline slots.
// Unlike hyalineLeave, this is NOT tied to a reader's enter/exit cycle. Slots
// with a nonzero count are skipped: acknowledging a batch on a live caller's
// behalf could free memory it is still reading.
//
// IT CANNOT CURRENTLY RECLAIM ANYTHING, and that is not an oversight. With the
// packed encoding, count == 0 implies chain == 0: a chain is only ever deposited
// into a slot with count > 0 (hyalineRetireFlush), and the only transition into
// count == 0 is the last-caller-out branch of hyalineLeave, which takes the
// chain in the same CAS that clears the count. So the state this function acts
// on — unoccupied but holding a chain — is unreachable, and reclamation is
// entirely Leave-driven.
//
// Before the packed encoding this function did fire, on OCCUPIED slots, which
// is precisely the use-after-free the encoding removes. It is kept rather than
// deleted because it is correct for the state it handles, costs one load per
// slot on an already-failing allocation path, and becomes live again under any
// scheme that lets a chain outlive its slot's occupancy — the era/epoch design
// needed to fix the residual starvation is exactly such a scheme.
//
//go:nocheckptr
func hyalineDrainAll(h *hyalineHeader, freeFn func(batchHead unsafe.Pointer)) {
	var freeList unsafe.Pointer

	for i := 0; i < hyalineK; i++ {
		slot := &h.slots[i]
		for {
			old := slot.head.Load()
			chain := hyalineChain(old)
			if chain == 0 {
				break
			}
			if hyalineCount(old) != 0 {
				// Someone is inside. Draining here would acknowledge the
				// batch on their behalf and could free memory they are still
				// reading; their leave will drain it. Reclaiming less is the
				// safe direction.
				break
			}
			newVal := hyalinePack(hyalineCount(old), 0)
			if slot.head.CompareAndSwap(old, newVal) {
				curr := chain
				for curr != 0 {
					nodePtr := unsafe.Pointer(uintptr(curr))
					next := *(*uint64)(nodePtr)              // offset 0: next
					batchHead := ptrAt(nodePtr, 8)           // offset 8: batch_head
					refsPtr := (*int64)(unsafe.Add(batchHead, 24)) // offset 24: refs

					if atomic.AddInt64(refsPtr, -1) == 0 {
						storePtr(batchHead, 0, freeList)
						freeList = batchHead
					}
					curr = next
				}
				break
			}
		}
	}

	for freeList != nil {
		batchHead := freeList
		freeList = ptrAt(batchHead, 0)
		freeFn(batchHead)
	}
}

// hyalineBatch is a per-shard accumulation buffer for retired nodes.
type hyalineBatch struct {
	first   unsafe.Pointer // most-recently-added node
	last    unsafe.Pointer // first-added node (batch head)
	counter uint64
}

// hyalineBatchInit resets a batch to empty.
func hyalineBatchInit(b *hyalineBatch) {
	b.first = nil
	b.counter = 0
}

// hyalineRetire appends a node to the per-shard batch.
//go:nocheckptr
func hyalineRetire(h *hyalineHeader, batch *hyalineBatch, node unsafe.Pointer, freeFn func(batchHead unsafe.Pointer)) {
	if batch.first == nil {
		batch.last = node
		// Initialize refs to 0 (offset 24). Previously this was implicitly zeroed 
		// because refs shared the batch_next field, which got set to batch.first (nil).
		*(*int64)(unsafe.Add(node, 24)) = 0
	}
	
	// Unconditionally set batch_head at offset 8 to batch.last
	storePtr(node, 8, batch.last) // offset 8: batch_head → batch.last
	storePtr(node, 16, batch.first) // offset 16: batch_next → previous first
	batch.first = node
	batch.counter++

	// Adaptive flush threshold to prevent exhaustion.
	if batch.counter >= h.threshold.Load() {
		hyalineRetireFlush(h, batch, freeFn)
	}
}

// hyalineRetireFlush distributes the accumulated batch across all k slots.
//go:nocheckptr
func hyalineRetireFlush(h *hyalineHeader, batch *hyalineBatch, freeFn func(batchHead unsafe.Pointer)) {
	if batch.counter == 0 {
		return
	}

	// Decouple batch.first from batch.last's traversal pointer.
	// Store batch.first in offset 32 so freeFn can traverse the batch.
	storePtr(batch.last, 32, batch.first)

	var adjs int64
	curr := batch.first

	for i := 0; i < hyalineK; i++ {
		slot := &h.slots[i]

		for {
			old := slot.head.Load()
			if hyalineCount(old) == 0 {
				break
			}

			newVal := hyalinePack(hyalineCount(old), uint64(uintptr(curr)))
			// Write the old chain head as the node's next pointer.
			*(*uint64)(curr) = hyalineChain(old) // offset 0: next

			if slot.head.CompareAndSwap(old, newVal) {
				adjs++
				curr = ptrAt(curr, 16) // offset 16: batch_next
				if curr == nil {
					goto adjust
				}
				break
			}
		}
	}

adjust:
	refsPtr := (*int64)(unsafe.Add(batch.last, 24))
	newRefs := atomic.AddInt64(refsPtr, adjs)

	if newRefs == 0 {
		freeFn(batch.last)
	}

	hyalineBatchInit(batch)
}
