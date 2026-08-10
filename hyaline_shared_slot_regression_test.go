package memory

// Reviewer control: the OTHER half of the shared-slot defect.
//
// hyaline.go:24-26 states the guarantee:
//   "a goroutine that enters slot X before retire and leaves after retire will
//    drain the nodes queued to slot X during its leave. Nodes are never freed
//    until all counted slots have acknowledged via leave."
//
// With two callers on one slot, the first Leave's Swap(0) clears the occupied
// flag while the second caller is still inside. A retire+flush that happens
// next sees slot X unoccupied, counts adjs == 0, and frees the batch
// immediately — under a reader that entered before the retire.

import (
	"testing"
	"unsafe"
)

// Both tests below are deliberately encoding-agnostic: they assert on observable
// outcomes (batches freed, batch refs) and never decode the slot word, so this
// file compiles and runs unmodified against both v1.2.8 and the packed encoding.
// Diagnostics print the raw slot word for that reason — interpreting it would
// require picking an encoding and would be wrong on the other one.

func TestXSharedSlotDropsProtection(t *testing.T) {
	var h hyalineHeader
	hyalineHeaderInit(&h)
	base := testBase(t, (hyalineK+10)*testSlotSize)

	var freed []uint64
	fn := testFreeFn(&freed)

	// A and B both enter slot 0. hyaline_test.go:97 asserts this is legal.
	hyalineEnter(&h, 0) // A
	hyalineEnter(&h, 0) // B

	// A leaves. B is still inside its critical section.
	hyalineLeave(&h, 0, fn)
	t.Logf("after A's leave, B still inside: slot0=%#x", h.slots[0].head.Load())

	// Now a producer retires and flushes. B entered BEFORE this retire.
	var batch hyalineBatch
	hyalineBatchInit(&batch)
	for i := 0; i < 3; i++ {
		hyalineRetire(&h, &batch, testNode(base, i), fn)
	}
	hyalineRetireFlush(&h, &batch, fn)

	t.Logf("batches freed while B is still inside: %d", len(freed))
	if len(freed) != 0 {
		t.Fatalf("PROTECTION DROPPED: %d batch(es) freed while a goroutine that "+
			"entered slot 0 before the retire had not yet left (hyaline.go:24-26)",
			len(freed))
	}
	hyalineLeave(&h, 0, fn) // B
}

func TestRTAliasedSlotMustNotLeak(t *testing.T) {
	run := func(secondEnter bool) int {
		var h hyalineHeader
		hyalineHeaderInit(&h)
		base := testBase(t, (hyalineK+10)*testSlotSize)

		var batch hyalineBatch
		hyalineBatchInit(&batch)

		var freed []uint64
		fn := testFreeFn(&freed)

		// Goroutine A enters slot 0.
		hyalineEnter(&h, 0)

		// A batch of 3 nodes is retired and flushed. Slot 0 is the only occupied
		// slot, so it receives one node; adjs=1, refs=1.
		for i := 0; i < 3; i++ {
			hyalineRetire(&h, &batch, testNode(base, i), fn)
		}
		hyalineRetireFlush(&h, &batch, fn)

		t.Logf("after flush: slot0=%#x freed=%d", h.slots[0].head.Load(), len(freed))

		if secondEnter {
			// Goroutine B enters the SAME slot while a chain is queued there.
			hyalineEnter(&h, 0)
			t.Logf("after 2nd enter: slot0=%#x", h.slots[0].head.Load())
		}

		// Both goroutines leave. Then drain every slot, the last-resort path
		// Allocate() itself uses on exhaustion (sharded_freelist.go:176).
		hyalineLeave(&h, 0, fn)
		hyalineLeave(&h, 0, fn)
		hyalineDrainAll(&h, fn)

		refs := *(*int64)(unsafe.Add(testNode(base, 0), 24))
		t.Logf("final: batches_freed=%d refs=%d", len(freed), refs)
		return len(freed)
	}

	t.Log("== control: one goroutine per slot (no second enter) ==")
	ctrl := run(false)
	t.Log("== second goroutine enters the same slot while a chain is queued ==")
	clob := run(true)

	if ctrl != 1 {
		t.Fatalf("control should free exactly 1 batch, got %d", ctrl)
	}
	// Correct behaviour: a second Enter on the same slot must not strand the
	// queued chain. This FAILS on v1.2.8 and should PASS once fixed.
	if clob != 1 {
		t.Fatalf("LEAK: batch stranded by aliased slot — expected 1 batch freed after "+
			"both leaves and hyalineDrainAll(), got %d. The second hyalineEnter "+
			"overwrote the queued chain (v1.2.8 hyaline.go:71, Store(0x1)).", clob)
	}
}
