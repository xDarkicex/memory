package memory

import (
	"errors"
	"testing"
	"unsafe"
)

// These tests encode the shared-slot safety failures reported in issue #2 as
// observable reclamation outcomes. They deliberately do not depend on a
// particular packed-word representation.

func TestHyalineSharedSlotRetainsProtection(t *testing.T) {
	var h hyalineHeader
	hyalineHeaderInit(&h)
	base := testBase(t, (hyalineK+10)*testSlotSize)

	a := testHyalineEnter(t, &h, 0)
	b := testHyalineEnter(t, &h, 0)

	var freed []uint64
	fn := testFreeFn(&freed)
	testHyalineLeave(t, &h, a, fn)

	var batch hyalineBatch
	for i := 0; i < 3; i++ {
		hyalineRetire(&h, &batch, testNode(base, i), fn)
	}
	if !hyalineRetireFlush(&h, &batch, fn) {
		t.Fatal("batch with one active slot was not publishable")
	}
	if len(freed) != 0 {
		t.Fatalf("batch freed while the second shared-slot caller was active: %d", len(freed))
	}

	testHyalineLeave(t, &h, b, fn)
	if len(freed) != 1 {
		t.Fatalf("batch freed after final protected caller = %d, want 1", len(freed))
	}
}

func TestHyalineEnterPreservesQueuedChain(t *testing.T) {
	var h hyalineHeader
	hyalineHeaderInit(&h)
	base := testBase(t, (hyalineK+10)*testSlotSize)

	var freed []uint64
	fn := testFreeFn(&freed)
	a := testHyalineEnter(t, &h, 0)

	var batch hyalineBatch
	for i := 0; i < 3; i++ {
		hyalineRetire(&h, &batch, testNode(base, i), fn)
	}
	if !hyalineRetireFlush(&h, &batch, fn) {
		t.Fatal("batch with one active slot was not publishable")
	}
	chain := hyalinePtr(h.slots[0].head.Load())
	if chain == 0 {
		t.Fatal("precondition: no retirement chain was published")
	}

	b := testHyalineEnter(t, &h, 0)
	if got := hyalinePtr(h.slots[0].head.Load()); got != chain {
		t.Fatalf("second Enter changed chain from %#x to %#x", chain, got)
	}

	testHyalineLeave(t, &h, a, fn)
	testHyalineLeave(t, &h, b, fn)
	if len(freed) != 1 {
		t.Fatalf("shared-slot batch reclamations = %d, want 1", len(freed))
	}
	if refs := *(*uint64)(unsafe.Add(testNode(base, 0), 24)); refs != 0 {
		t.Fatalf("final batch NRef = %#x, want 0", refs)
	}
}

// A slot stays occupied throughout this schedule. The second batch converts
// the first from HRef-backed head state to ordinary NRef state, allowing B's
// handle-bounded traversal to reclaim it while C remains active. A simple
// occupancy counter that drains only at refs==0 fails this property.
func TestHyalineProgressWithoutSlotQuiescence(t *testing.T) {
	var h hyalineHeader
	hyalineHeaderInit(&h)
	base := testBase(t, (2*hyalineK+10)*testSlotSize)

	var freed []uint64
	fn := testFreeFn(&freed)
	a := testHyalineEnter(t, &h, 0)

	var first hyalineBatch
	for i := 0; i < 3; i++ {
		hyalineRetire(&h, &first, testNode(base, i), fn)
	}
	if !hyalineRetireFlush(&h, &first, fn) {
		t.Fatal("first batch was not publishable")
	}

	b := testHyalineEnter(t, &h, 0)
	testHyalineLeave(t, &h, a, fn)

	var second hyalineBatch
	for i := 3; i < 6; i++ {
		hyalineRetire(&h, &second, testNode(base, i), fn)
	}
	if !hyalineRetireFlush(&h, &second, fn) {
		t.Fatal("second batch was not publishable")
	}

	c := testHyalineEnter(t, &h, 0)
	testHyalineLeave(t, &h, b, fn)
	if refs := hyalineRefs(h.slots[0].head.Load()); refs != 1 {
		t.Fatalf("slot quiesced unexpectedly: refs=%d, want 1", refs)
	}
	if len(freed) != 1 {
		t.Fatalf("predecessor batches freed while slot remained occupied = %d, want 1", len(freed))
	}

	testHyalineLeave(t, &h, c, fn)
	if len(freed) != 2 {
		t.Fatalf("total batches freed after final leave = %d, want 2", len(freed))
	}
}

func TestHyalineUndersizedBatchCannotSkipActiveSlots(t *testing.T) {
	var h hyalineHeader
	hyalineHeaderInit(&h)
	base := testBase(t, (hyalineK+10)*testSlotSize)

	handles := make([]HyalineHandle, 4)
	for i := range handles {
		handles[i] = testHyalineEnter(t, &h, i)
	}

	var freed []uint64
	fn := testFreeFn(&freed)
	var batch hyalineBatch
	for i := 0; i < 3; i++ {
		hyalineRetire(&h, &batch, testNode(base, i), fn)
	}
	if hyalineRetireFlush(&h, &batch, fn) {
		t.Fatal("three-node batch published across four active slots")
	}
	if batch.counter != 3 || len(freed) != 0 {
		t.Fatalf("failed flush mutated batch: count=%d freed=%d", batch.counter, len(freed))
	}

	for _, handle := range handles {
		testHyalineLeave(t, &h, handle, fn)
	}
	if !hyalineRetireFlush(&h, &batch, fn) {
		t.Fatal("quiescent batch was not publishable")
	}
	if len(freed) != 1 {
		t.Fatalf("quiescent batch reclamations = %d, want 1", len(freed))
	}
}

func TestHyalineNRefNodeCanRepresentOneActiveSlot(t *testing.T) {
	var h hyalineHeader
	hyalineHeaderInit(&h)
	base := testBase(t, 2*testSlotSize)
	handle := testHyalineEnter(t, &h, 0)

	var batch hyalineBatch
	var freed []uint64
	fn := testFreeFn(&freed)
	hyalineRetire(&h, &batch, testNode(base, 0), fn)
	if !hyalineRetireFlush(&h, &batch, fn) {
		t.Fatal("one-node batch was not published to its one active slot")
	}
	if len(freed) != 0 {
		t.Fatal("one-node batch was freed before its overlapping handle left")
	}

	testHyalineLeave(t, &h, handle, fn)
	if len(freed) != 1 {
		t.Fatalf("one-node batch reclamations = %d, want 1", len(freed))
	}
}

func TestHyalineEnterNeverWrapsReferenceCount(t *testing.T) {
	var h hyalineHeader
	hyalineHeaderInit(&h)
	for i := range h.slots {
		h.slots[i].head.Store(hyalineHead(hyalineMaxRefs, 0))
	}

	if _, err := hyalineEnter(&h, 0); err != ErrHyalineSaturated {
		t.Fatalf("Enter at global saturation error = %v, want %v", err, ErrHyalineSaturated)
	}
	for i := range h.slots {
		if refs := hyalineRefs(h.slots[i].head.Load()); refs != hyalineMaxRefs {
			t.Fatalf("slot %d wrapped to refs=%d", i, refs)
		}
	}

	h.slots[7].head.Store(0)
	handle, err := hyalineEnter(&h, 0)
	if err != nil {
		t.Fatalf("Enter did not probe an available slot: %v", err)
	}
	if handle.slot != 7 {
		t.Fatalf("Enter selected slot %d, want 7", handle.slot)
	}
}

func TestHyalineRejectsZeroAndForeignHandles(t *testing.T) {
	var first, second hyalineHeader
	hyalineHeaderInit(&first)
	hyalineHeaderInit(&second)

	fn := func(unsafe.Pointer) {}
	if err := hyalineLeave(&first, HyalineHandle{}, fn); !errors.Is(err, ErrInvalidHyalineHandle) {
		t.Fatalf("zero handle error = %v, want %v", err, ErrInvalidHyalineHandle)
	}

	handle := testHyalineEnter(t, &first, 0)
	if err := hyalineLeave(&second, handle, fn); !errors.Is(err, ErrInvalidHyalineHandle) {
		t.Fatalf("foreign handle error = %v, want %v", err, ErrInvalidHyalineHandle)
	}
	if refs := hyalineRefs(first.slots[0].head.Load()); refs != 1 {
		t.Fatalf("foreign Leave changed owner refs to %d, want 1", refs)
	}
	testHyalineLeave(t, &first, handle, fn)
}

func TestHyalineBatchConsolidationPreservesEveryNode(t *testing.T) {
	var h hyalineHeader
	hyalineHeaderInit(&h)
	h.threshold.Store(1_000) // keep both source batches unpublished
	base := testBase(t, 90*testSlotSize)

	var first, second hyalineBatch
	freed := make([]uint64, 0, 2)
	fn := testFreeFn(&freed)
	for i := 0; i < 40; i++ {
		hyalineRetire(&h, &first, testNode(base, i), fn)
	}
	for i := 40; i < 80; i++ {
		hyalineRetire(&h, &second, testNode(base, i), fn)
	}

	hyalineBatchAppend(&first, &second)
	if first.counter != 80 || second.counter != 0 {
		t.Fatalf("append counts = (%d, %d), want (80, 0)", first.counter, second.counter)
	}

	full := hyalineBatchTake(&first, hyalineBatchThreshold)
	if full.counter != hyalineBatchThreshold || first.counter != 15 {
		t.Fatalf("split counts = (%d, %d), want (%d, 15)", full.counter, first.counter, hyalineBatchThreshold)
	}
	hyalineBatchBind(&full)
	hyalineBatchBind(&first)

	for curr, i := full.first, uint64(0); i < full.counter; i++ {
		if got := ptrAt(curr, 8); got != full.last {
			t.Fatalf("full node %d NRef pointer = %p, want %p", i, got, full.last)
		}
		curr = ptrAt(curr, 16)
	}
	for curr, i := first.first, uint64(0); i < first.counter; i++ {
		if got := ptrAt(curr, 8); got != first.last {
			t.Fatalf("remainder node %d NRef pointer = %p, want %p", i, got, first.last)
		}
		curr = ptrAt(curr, 16)
	}

	if !hyalineRetireFlush(&h, &full, fn) || !hyalineRetireFlush(&h, &first, fn) {
		t.Fatal("quiescent consolidated batches were not publishable")
	}
	if len(freed) != 2 {
		t.Fatalf("consolidated batch reclamations = %d, want 2", len(freed))
	}
}
