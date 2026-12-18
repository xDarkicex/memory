package memory

import (
	"testing"
	"unsafe"
)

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
		if hyalinePtr(hyalineHead(1, uint64(uintptr(p)))) != uint64(uintptr(p)) {
			t.Fatalf("node address %#x does not fit the 48-bit chain field; "+
				"the packed slot encoding is invalid on this platform", uintptr(p))
		}
	}

	// Round-trip the encoding itself.
	for _, count := range []uint64{0, 1, 2, hyalineMaxRefs} {
		for _, chain := range []uint64{0, 0x1000, (1 << 48) - 1} {
			v := hyalineHead(count, chain)
			if got := hyalineRefs(v); got != count {
				t.Fatalf("count round-trip: packed %#x, got %d want %d", v, got, count)
			}
			if got := hyalinePtr(v); got != chain {
				t.Fatalf("chain round-trip: packed %#x, got %#x want %#x", v, got, chain)
			}
		}
	}
}
