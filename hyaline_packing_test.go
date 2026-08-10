package memory

import (
	"testing"
	"unsafe"
)

// hyalinePtrFits reports whether a node address survives the 48-bit packing.
//
// Test-only. The production path does not check this: freelist.go already
// requires <=48-bit addresses for its tagged-pointer ABA scheme and rejects
// wider address spaces at construction (ErrLA57). That check samples one
// mapping, so this asserts the property against real slab addresses instead.
func hyalinePtrFits(p unsafe.Pointer) bool {
	return uint64(uintptr(p))&^hyalineChainMask == 0
}

// The slot word packs an occupancy count above a 48-bit chain pointer. If a
// node address ever exceeded 48 bits the chain would be silently truncated,
// so assert the assumption against real allocations rather than trusting it.
func TestHyalinePointerPacking(t *testing.T) {
	sfl, err := NewShardedFreeList(FreeListConfig{
		PoolSize: 8 << 20, SlotSize: 128, SlabSize: 1 << 20, SlabCount: 4, Prealloc: true,
	}, 64, 64)
	if err != nil {
		t.Fatal(err)
	}
	defer sfl.Free()

	for i := 0; i < 4096; i++ {
		slot, err := sfl.Allocate()
		if err != nil {
			t.Fatalf("allocate %d: %v", i, err)
		}
		p := unsafe.Pointer(unsafe.SliceData(slot))
		if !hyalinePtrFits(p) {
			t.Fatalf("node address %#x does not fit the 48-bit chain field; "+
				"the packed slot encoding is invalid on this platform", uintptr(p))
		}
	}

	// Round-trip the encoding itself.
	for _, count := range []uint64{0, 1, 2, hyalineMaxCount} {
		for _, chain := range []uint64{0, 0x1000, hyalineChainMask} {
			v := hyalinePack(count, chain)
			if got := hyalineCount(v); got != count {
				t.Fatalf("count round-trip: packed %#x, got %d want %d", v, got, count)
			}
			if got := hyalineChain(v); got != chain {
				t.Fatalf("chain round-trip: packed %#x, got %#x want %#x", v, got, chain)
			}
		}
	}
}
