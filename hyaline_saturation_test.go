package memory

import (
	"strings"
	"testing"
	"time"
	"unsafe"
)

// The occupancy count is 16 bits and must stay exact: hyalineLeave only drains
// when it sees count == 1, so a count that wrapped would report a slot empty
// while callers are still inside, and a count that saturated could never be
// decremented back down. hyalineEnter's backpressure is the only thing keeping
// the count exact at the boundary, so the boundary is worth testing directly.

// Documents why the backpressure is load-bearing rather than defensive: one
// increment past the maximum wraps the count to zero and leaves the chain
// intact — exactly the "unoccupied but holding a chain" state that would let
// hyalineDrainAll acknowledge a batch on behalf of 65536 live callers.
func TestHyalineCountOverflowWouldWrap(t *testing.T) {
	const chain = uint64(0xABCD00)

	if v := hyalinePack(hyalineMaxCount, chain); hyalineCount(v) != hyalineMaxCount {
		t.Fatalf("at max: count = %d, want %d", hyalineCount(v), hyalineMaxCount)
	}
	v := hyalinePack(hyalineMaxCount+1, chain)
	if hyalineCount(v) != 0 {
		t.Fatalf("past max: count = %d, want it to wrap to 0", hyalineCount(v))
	}
	if hyalineChain(v) != chain {
		t.Fatalf("past max: chain = %#x, want %#x preserved", hyalineChain(v), chain)
	}
}

// Walks the count to hyalineMaxCount and back to zero with a chain queued the
// whole way, asserting the count is exact at every boundary and the chain is
// never clobbered. The batch must be reclaimed only by the final Leave.
func TestHyalineCountExactAtBoundary(t *testing.T) {
	var h hyalineHeader
	hyalineHeaderInit(&h)
	base := testBase(t, (hyalineK+80)*testSlotSize)

	var freed []uint64
	fn := testFreeFn(&freed)

	// One caller inside, then queue a chain into the slot.
	hyalineEnter(&h, 0)
	var batch hyalineBatch
	hyalineBatchInit(&batch)
	for i := 0; i < 64; i++ {
		hyalineRetire(&h, &batch, testNode(base, i), fn)
	}
	hyalineRetireFlush(&h, &batch, fn)
	if len(freed) != 0 {
		t.Fatalf("batch freed while a caller is inside: %d", len(freed))
	}

	chain := hyalineChain(h.slots[0].head.Load())
	if chain == 0 {
		t.Fatal("precondition: no chain was queued into slot 0")
	}

	// Climb to the maximum. The last increment lands exactly on
	// hyalineMaxCount and must not spin.
	for c := uint64(1); c < hyalineMaxCount; c++ {
		hyalineEnter(&h, 0)
	}
	v := h.slots[0].head.Load()
	if hyalineCount(v) != hyalineMaxCount {
		t.Fatalf("at boundary: count = %d, want %d", hyalineCount(v), hyalineMaxCount)
	}
	if hyalineChain(v) != chain {
		t.Fatalf("at boundary: chain = %#x, want %#x (Enter clobbered the chain)",
			hyalineChain(v), chain)
	}

	// Descend. Nothing may be reclaimed until the very last caller leaves.
	for c := hyalineMaxCount; c > 1; c-- {
		hyalineLeave(&h, 0, fn)
		if len(freed) != 0 {
			t.Fatalf("batch freed at count %d, with callers still inside", c-1)
		}
	}
	v = h.slots[0].head.Load()
	if hyalineCount(v) != 1 || hyalineChain(v) != chain {
		t.Fatalf("before last leave: slot = %#x, want count=1 chain=%#x", v, chain)
	}

	hyalineLeave(&h, 0, fn)
	if v := h.slots[0].head.Load(); v != 0 {
		t.Fatalf("after last leave: slot = %#x, want 0", v)
	}
	if len(freed) != 1 {
		t.Fatalf("after last leave: freed = %d, want 1", len(freed))
	}
}

// An occupancy that saturates and never drains means Enter and Leave are
// unbalanced, and the missing Leaves are never coming. Enter must report that
// rather than spin forever burning a P.
func TestHyalineEnterPanicsOnUnbalancedSaturation(t *testing.T) {
	var h hyalineHeader
	hyalineHeaderInit(&h)

	// hyalineMaxCount Enters with no matching Leave.
	for c := uint64(0); c < hyalineMaxCount; c++ {
		hyalineEnter(&h, 0)
	}
	if c := hyalineCount(h.slots[0].head.Load()); c != hyalineMaxCount {
		t.Fatalf("precondition: count = %d, want %d", c, hyalineMaxCount)
	}

	result := make(chan any, 1)
	go func() {
		defer func() { result <- recover() }()
		hyalineEnter(&h, 0)
		result <- nil
	}()

	// Generous, but bounded: this fails rather than hangs if the spin cap is
	// wrong or absent.
	select {
	case r := <-result:
		if r == nil {
			t.Fatal("hyalineEnter returned instead of panicking; the count " +
				"cannot have stayed exact")
		}
		msg, ok := r.(string)
		if !ok {
			t.Fatalf("panicked with %T, want a string message", r)
		}
		if !strings.Contains(msg, "HyalineEnter") || !strings.Contains(msg, "HyalineLeave") {
			t.Fatalf("panic message does not name the pairing contract: %q", msg)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("hyalineEnter neither returned nor panicked within 60s: the " +
			"saturation spin is unbounded")
	}
}

// Backpressure must not be a deadlock: when a real caller leaves, a waiter at
// the boundary gets in. This is what distinguishes genuine contention at the
// limit from the unbalanced case above.
func TestHyalineEnterBackpressureYieldsToLeave(t *testing.T) {
	var h hyalineHeader
	hyalineHeaderInit(&h)
	noop := func(unsafe.Pointer) {}

	for c := uint64(0); c < hyalineMaxCount; c++ {
		hyalineEnter(&h, 0)
	}

	entered := make(chan any, 1)
	go func() {
		defer func() {
			if r := recover(); r != nil {
				entered <- r
			}
		}()
		hyalineEnter(&h, 0) // waits: the slot is saturated
		entered <- nil
	}()

	// A caller leaving must let the waiter in.
	hyalineLeave(&h, 0, noop)

	select {
	case r := <-entered:
		if r != nil {
			t.Fatalf("waiter panicked instead of entering after a Leave: %v", r)
		}
		if c := hyalineCount(h.slots[0].head.Load()); c != hyalineMaxCount {
			t.Fatalf("after leave+enter: count = %d, want %d", c, hyalineMaxCount)
		}
	case <-time.After(60 * time.Second):
		t.Fatal("waiter did not enter within 60s after a Leave freed a place")
	}
}
