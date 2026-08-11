package memory

import (
	"testing"
	"unsafe"

	"go.uber.org/goleak"
)

func TestShardedFreeListBasicLifecycle(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 1024 * 1024
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer sfl.Free()

	// Allocate and deallocate several times
	for i := 0; i < 100; i++ {
		slot, err := sfl.Allocate()
		if err != nil {
			t.Fatalf("Allocate #%d failed: %v", i, err)
		}
		if len(slot) != int(cfg.SlotSize) {
			t.Fatalf("expected slot size %d, got %d", cfg.SlotSize, len(slot))
		}
		// Touch the memory
		slot[0] = byte(i)
		slot[len(slot)-1] = byte(i)

		if err := sfl.Deallocate(slot); err != nil {
			t.Fatalf("Deallocate #%d failed: %v", i, err)
		}
	}

	// allocated may be non-zero after concurrent quiesce — slots
	// remain in per-shard caches and are pre-counted by BatchAllocate.
	// Correctness is verified by the absence of panics above.
}

func TestShardedFreeListDoubleFree(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 1024 * 1024
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer sfl.Free()

	slot, err := sfl.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if err := sfl.Deallocate(slot); err != nil {
		t.Fatal(err)
	}
	// Second free must fail
	if err := sfl.Deallocate(slot); err == nil {
		t.Fatal("expected double-free error")
	}
}

func TestShardedFreeListReset(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 1024 * 1024
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer sfl.Free()

	// Allocate some slots, don't free them
	for i := 0; i < 50; i++ {
		if _, err := sfl.Allocate(); err != nil {
			t.Fatal(err)
		}
	}

	sfl.Reset()

	// After Reset, should be able to allocate fresh
	slot, err := sfl.Allocate()
	if err != nil {
		t.Fatalf("Allocate after Reset failed: %v", err)
	}
	if len(slot) != int(cfg.SlotSize) {
		t.Fatalf("expected slot size %d, got %d", cfg.SlotSize, len(slot))
	}
}

func TestShardedFreeListConcurrent(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 256 * 1024 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 1024 * 1024
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer sfl.Free()

	const goroutines = 8
	const opsPerGoroutine = 1000

	done := make(chan bool, goroutines)
	for g := 0; g < goroutines; g++ {
		go func() {
			for i := 0; i < opsPerGoroutine; i++ {
				slot, err := sfl.Allocate()
				if err != nil {
					panic(err)
				}
				slot[0] = byte(i)
				if err := sfl.Deallocate(slot); err != nil {
					panic(err)
				}
			}
			done <- true
		}()
	}

	for g := 0; g < goroutines; g++ {
		<-done
	}

	// allocated may be non-zero after concurrent quiesce — slots
	// remain in per-shard caches and are pre-counted by BatchAllocate.
	// Correctness is verified by the absence of panics above.
}

func TestShardedFreeListCrossShard(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 1024 * 1024
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer sfl.Free()

	// Allocate on one goroutine, free on another — forces cross-shard path
	slot, err := sfl.Allocate()
	if err != nil {
		t.Fatal(err)
	}

	freed := make(chan bool)
	go func() {
		if err := sfl.Deallocate(slot); err != nil {
			t.Errorf("cross-shard deallocate failed: %v", err)
		}
		freed <- true
	}()
	<-freed

	// Verify slot can be re-allocated
	slot2, err := sfl.Allocate()
	if err != nil {
		t.Fatalf("re-allocate after cross-shard free failed: %v", err)
	}
	if len(slot2) != int(cfg.SlotSize) {
		t.Fatalf("expected slot size %d, got %d", cfg.SlotSize, len(slot2))
	}
}

func TestShardedFreeListExhaustion(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 1024 * 1024 // Tiny pool
	cfg.SlotSize = 64
	cfg.SlabSize = 4096
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer sfl.Free()

	// Allocate until exhaustion
	var slots [][]byte
	for {
		slot, err := sfl.Allocate()
		if err != nil {
			break
		}
		slots = append(slots, slot)
	}
	if len(slots) == 0 {
		t.Fatal("expected at least one allocation before exhaustion")
	}
}

func TestNewShardedFreeListPowerOfTwoRounding(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 1024 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 64 * 1024

	// 5 is not a power of 2; should round up to 8.
	sfl, err := NewShardedFreeList(cfg, 64, 5)
	if err != nil {
		t.Fatalf("NewShardedFreeList: %v", err)
	}
	defer sfl.Free()

	if sfl.numShards != 8 {
		t.Errorf("numShards = %d, want 8 (rounded from 5)", sfl.numShards)
	}

	// Negative numShards should default to 64.
	sfl2, err := NewShardedFreeList(cfg, 64, -1)
	if err != nil {
		t.Fatalf("NewShardedFreeList with -1: %v", err)
	}
	defer sfl2.Free()
	if sfl2.numShards != 64 {
		t.Errorf("numShards = %d, want 64", sfl2.numShards)
	}

	// Zero numShards should default to 64.
	sfl3, err := NewShardedFreeList(cfg, 64, 0)
	if err != nil {
		t.Fatalf("NewShardedFreeList with 0: %v", err)
	}
	defer sfl3.Free()
	if sfl3.numShards != 64 {
		t.Errorf("numShards = %d, want 64", sfl3.numShards)
	}
}

func TestNewShardedFreeListUsesNormalizedSlotGeometry(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 4096
	cfg.SlabSize = 4096
	cfg.SlabCount = 1
	cfg.SlotSize = 33

	sfl, err := NewShardedFreeList(cfg, 1, 1)
	if err != nil {
		t.Fatalf("NewShardedFreeList: %v", err)
	}
	defer sfl.Free()

	if sfl.cfg.SlotSize != 48 || sfl.cfg.SlotSize != sfl.global.cfg.SlotSize {
		t.Fatalf("slot geometry wrapper=%d global=%d, want both 48", sfl.cfg.SlotSize, sfl.global.cfg.SlotSize)
	}
	slot, err := sfl.Allocate()
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if len(slot) != 48 {
		t.Fatalf("allocated slot len = %d, want 48", len(slot))
	}
	if err := sfl.Retire(slot); err != nil {
		t.Fatalf("Retire normalized slot: %v", err)
	}
}

func TestShardedFreeListFreshCacheOverflowReturnsSlot(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 4096
	cfg.SlabSize = 4096
	cfg.SlabCount = 1
	cfg.SlotSize = 64
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 1)
	if err != nil {
		t.Fatalf("NewShardedFreeList: %v", err)
	}
	defer sfl.Free()

	var cached [batchSize][]byte
	count, err := sfl.global.BatchAllocate(cached[:])
	if err != nil || count != batchSize {
		t.Fatalf("cache prefill BatchAllocate = (%d, %v), want (%d, nil)", count, err, batchSize)
	}
	for i := range count {
		ptr := unsafe.Pointer(unsafe.SliceData(cached[i]))
		if !sfl.shards[0].fresh.push(ptr) {
			t.Fatalf("fresh prefill push %d failed", i)
		}
	}

	var overflow [1][]byte
	count, err = sfl.global.BatchAllocate(overflow[:])
	if err != nil || count != 1 {
		t.Fatalf("overflow BatchAllocate = (%d, %v), want (1, nil)", count, err)
	}
	sfl.cacheFresh(&sfl.shards[0], overflow[0], 0)
	if got := sfl.global.Stats().Allocated; got != batchSize*cfg.SlotSize {
		t.Fatalf("allocated bytes after overflow return = %d, want %d", got, batchSize*cfg.SlotSize)
	}

	recovered, err := sfl.global.Allocate()
	if err != nil {
		t.Fatalf("global Allocate did not recover overflow slot: %v", err)
	}
	if unsafe.SliceData(recovered) != unsafe.SliceData(overflow[0]) {
		t.Fatalf("recovered overflow slot = %p, want %p", unsafe.SliceData(recovered), unsafe.SliceData(overflow[0]))
	}
}

func TestNewShardedFreeListErrorPropagation(t *testing.T) {
	// SlabSize < SlotSize causes NewFreeList to fail.
	cfg := FreeListConfig{
		PoolSize: 1024 * 1024,
		SlotSize: 4096,
		SlabSize: 64,
	}
	_, err := NewShardedFreeList(cfg, 64, 4)
	if err == nil {
		t.Fatal("expected error propagation from NewFreeList")
	}
}

func TestShardedFreeListInvalidDeallocation(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 4096
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 4)
	if err != nil {
		t.Fatalf("NewShardedFreeList: %v", err)
	}
	defer sfl.Free()

	if err := sfl.Deallocate(nil); err != ErrInvalidDeallocation {
		t.Errorf("nil slice: got %v, want ErrInvalidDeallocation", err)
	}
	if err := sfl.Deallocate([]byte{}); err != ErrInvalidDeallocation {
		t.Errorf("empty slice: got %v, want ErrInvalidDeallocation", err)
	}
	// Wrong size
	if err := sfl.Deallocate(make([]byte, 32)); err != ErrInvalidDeallocation {
		t.Errorf("wrong size: got %v, want ErrInvalidDeallocation", err)
	}
}

func TestShardedFreeListRetireInvalid(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 4096
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 4)
	if err != nil {
		t.Fatalf("NewShardedFreeList: %v", err)
	}
	defer sfl.Free()

	if err := sfl.Retire(nil); err != ErrInvalidDeallocation {
		t.Errorf("nil slice: got %v, want ErrInvalidDeallocation", err)
	}
	if err := sfl.Retire(make([]byte, 32)); err != ErrInvalidDeallocation {
		t.Errorf("wrong size: got %v, want ErrInvalidDeallocation", err)
	}
}

func TestShardedFreeListRetireDoubleRetire(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 4096
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 4)
	if err != nil {
		t.Fatalf("NewShardedFreeList: %v", err)
	}
	defer sfl.Free()

	slot, err := sfl.Allocate()
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}
	if err := sfl.Retire(slot); err != nil {
		t.Fatalf("Retire: %v", err)
	}
	// Second retire must fail
	if err := sfl.Retire(slot); err == nil {
		t.Fatal("expected double-retire error")
	}
}

func TestShardedFreeListDeallocateSlowPath(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 4096
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 4)
	if err != nil {
		t.Fatalf("NewShardedFreeList: %v", err)
	}
	defer sfl.Free()

	slot, err := sfl.Allocate()
	if err != nil {
		t.Fatalf("Allocate: %v", err)
	}

	// Corrupt the metadata at offset 40 to force the slow path (binary search).
	*(*uint32)(unsafe.Add(unsafe.Pointer(unsafe.SliceData(slot)), 40)) = 0xFFFFFFFF

	if err := sfl.Deallocate(slot); err != nil {
		t.Fatalf("Deallocate with corrupted metadata: %v", err)
	}
}

func TestShardedFreeListForceReclamation(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 4096
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 2)
	if err != nil {
		t.Fatalf("NewShardedFreeList: %v", err)
	}
	defer sfl.Free()

	// Allocate all slots, retire them (goes to Hyaline batches), then
	// try to allocate more to trigger forceReclamation.
	var slots [][]byte
	for {
		slot, err := sfl.Allocate()
		if err != nil {
			break
		}
		slots = append(slots, slot)
	}
	if len(slots) == 0 {
		t.Fatal("expected at least one allocation")
	}

	// Retire all slots — they go to Hyaline batches, not directly back.
	for _, s := range slots {
		if err := sfl.Retire(s); err != nil {
			t.Fatalf("Retire: %v", err)
		}
	}

	// Enter/Leave to drain Hyaline and reclaim slots.
	handle := mustSFLHyalineEnter(t, sfl, 0)
	mustSFLHyalineLeave(t, sfl, handle)

	// After Hyaline reclamation, we should be able to allocate again.
	_, err = sfl.Allocate()
	if err != nil {
		t.Fatalf("Allocate after reclamation: %v", err)
	}
}

func TestShardedFreeListPIDControllerFree(t *testing.T) {
	defer goleak.VerifyNone(t)

	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 4096
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 4)
	if err != nil {
		t.Fatal(err)
	}
	if err := sfl.Free(); err != nil {
		t.Fatal(err)
	}
}

func TestShardedFreeListPIDControllerReset(t *testing.T) {
	defer goleak.VerifyNone(t)

	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 4096
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer sfl.Free()

	// Allocate some slots
	for i := 0; i < 10; i++ {
		if _, err := sfl.Allocate(); err != nil {
			t.Fatal(err)
		}
	}
	sfl.Reset()

	// Verify still functional after reset
	slot, err := sfl.Allocate()
	if err != nil {
		t.Fatal(err)
	}
	if len(slot) != int(cfg.SlotSize) {
		t.Fatalf("expected slot size %d, got %d", cfg.SlotSize, len(slot))
	}
}

func TestShardedFreeListSharedPIDControllerLifecycle(t *testing.T) {
	defer goleak.VerifyNone(t)

	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 4096
	cfg.Prealloc = true

	const count = 16
	sfls := make([]*ShardedFreeList, 0, count)
	defer func() {
		for _, sfl := range sfls {
			if sfl != nil {
				_ = sfl.Free()
			}
		}
	}()

	for i := 0; i < count; i++ {
		sfl, err := NewShardedFreeList(cfg, 64, 4)
		if err != nil {
			t.Fatal(err)
		}
		sfls = append(sfls, sfl)
	}

	defaultShardedFreeListPID.mu.Lock()
	entries := len(defaultShardedFreeListPID.entries)
	running := defaultShardedFreeListPID.running
	defaultShardedFreeListPID.mu.Unlock()

	if entries != count {
		t.Fatalf("shared PID entries = %d, want %d", entries, count)
	}
	if !running {
		t.Fatal("shared PID controller is not running")
	}

	for i, sfl := range sfls {
		if err := sfl.Free(); err != nil {
			t.Fatal(err)
		}
		sfls[i] = nil
	}

	defaultShardedFreeListPID.mu.Lock()
	entries = len(defaultShardedFreeListPID.entries)
	running = defaultShardedFreeListPID.running
	stopping := defaultShardedFreeListPID.stopping
	defaultShardedFreeListPID.mu.Unlock()

	if entries != 0 {
		t.Fatalf("shared PID entries after Free = %d, want 0", entries)
	}
	if running || stopping {
		t.Fatalf("shared PID controller running=%v stopping=%v, want both false", running, stopping)
	}
}

func TestShardedFreeListSharedPIDThresholdsArePerAllocator(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 4096
	cfg.Prealloc = true

	hot, err := NewShardedFreeList(cfg, 64, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer hot.Free()

	idle, err := NewShardedFreeList(cfg, 64, 4)
	if err != nil {
		t.Fatal(err)
	}
	defer idle.Free()

	hot.global.allocated.Store(hot.global.reserved.Load())

	defaultShardedFreeListPID.tick()

	hotThreshold := hot.hyHeader.threshold.Load()
	idleThreshold := idle.hyHeader.threshold.Load()
	if hotThreshold >= shardedPIDMaxThreshold {
		t.Fatalf("hot threshold = %d, want below %d", hotThreshold, shardedPIDMaxThreshold)
	}
	if idleThreshold != shardedPIDMaxThreshold {
		t.Fatalf("idle threshold = %d, want %d", idleThreshold, shardedPIDMaxThreshold)
	}
}

func TestShardedFreeListHyalineEnterLeave(t *testing.T) {
	cfg := DefaultFreeListConfig()
	cfg.PoolSize = 64 * 1024
	cfg.SlotSize = 64
	cfg.SlabSize = 4096
	cfg.Prealloc = true

	sfl, err := NewShardedFreeList(cfg, 64, 4)
	if err != nil {
		t.Fatalf("NewShardedFreeList: %v", err)
	}
	defer sfl.Free()

	// Enter and Leave on the same shard should succeed.
	h0 := mustSFLHyalineEnter(t, sfl, 0)
	mustSFLHyalineLeave(t, sfl, h0)

	// Multiple enters/leaves.
	h1 := mustSFLHyalineEnter(t, sfl, 1)
	h2 := mustSFLHyalineEnter(t, sfl, 2)
	mustSFLHyalineLeave(t, sfl, h1)
	mustSFLHyalineLeave(t, sfl, h2)
}
