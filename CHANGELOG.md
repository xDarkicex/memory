# Changelog

## [v1.4.1] — 2026-12-18

### Fixed

- IDMap validates slot reuse before reading key bytes or updating a match.
  Concurrent deletion and reinsertion can no longer redirect a stale lookup,
  update or delete to a replacement key. Bucket size remains 128 bytes.
- Windows HashMap and IDMap growth no longer allocate on the Go heap.

### Performance

- Reduce redundant atomic stores on reinsertion and streamline key comparison
  and reservation release. See [PR #5](https://github.com/xDarkicex/memory/pull/5)
  for regression tests and throughput measurements.

## [v1.4.0] — 2026-12-18

### Added

- `NewOffHeapArena` and `New*In` constructors place allocator and map
  handles in mapped storage. Free children before freeing the root exactly
  once. `NewShardedFreeListIn` uses a fixed Hyaline threshold.
- Typed SlabPool allocation, slice and release helpers support individual
  returns. `PoolAppend` and `SlabPoolAppend` enforce slice capacity.

### Fixed

- `ArenaNewString` keeps its bytes in the arena. Discard strings before
  resetting or freeing the arena.
- Allocator metadata and IDMap resize descriptors now use mapped storage.
  Typed maps reuse the underlying map handle.
- Freelist release validates cached slab indexes against published slabs.

## [v1.3.0] — 2026-12-16

### Added

- [SlabPool](docs/slab-pool.md) supports variable-size off-heap buffers,
  individual returns, byte slices, raw pointers, batch operations, optional
  zeroing and a worker-local cache backed by one shared budget.
- [SlabPool benchmarks](BENCHMARK.md#slabpool-v130) cover parallel reuse,
  mixed sizes, live buffers and cross-goroutine handoffs. Existing `Pool`
  allocation and bulk reset semantics are unchanged.

### Fixed

- HashMap now serializes writers sharing a home bucket and checks read
  consistency during slot reuse. Concurrent `PutIfAbsent` calls can no
  longer publish duplicate keys through the previous insertion race.
- Cooperative migration freezes each source bucket before copying it.
  Generation descriptors use the mmap prefix. Aligned keys now distribute
  across buckets. Insertion panics if a required growth mapping fails.

## [v1.2.11] — 2026-12-16

- Removed a shared allocation sequence counter from FreeList while
  preserving the off-heap double-free guard.

## [v1.2.10] — 2026-12-16

- Added portable spin helpers and a Linux riscv64 build check.

## [v1.2.9] — 2026-08-11

### Changed

- **Shared-slot Hyaline protocol replaced with the reference algorithm.**
  `HyalineEnter` now returns an opaque `HyalineHandle`, and `HyalineLeave`
  consumes that handle. This is an intentional API break: a shard index alone
  cannot identify the retirement-list interval that a caller must acknowledge.
  The slot head atomically couples a checked active-reference count with its
  retirement-list pointer, using the allocator's existing 48-bit pointer
  invariant.

### Fixed

- Multiple concurrent callers may now safely share one Hyaline slot. Enter no
  longer overwrites a queued chain, Leave cannot clear another caller's
  protection, and predecessor batches can be reclaimed while a slot remains
  continuously occupied.
- Removed the unsafe out-of-band slot drain. A queued batch is acknowledged
  only by handles whose protection intervals overlap it.
- Undersized adaptive/exhaustion batches can no longer omit active slots.
  Publication first snapshots active slots and is refused unless the batch has
  one intrusive representative per observed active slot. Exhaustion recovery
  consolidates per-shard partial batches into always-publishable batches.
- Hyaline reference counts cannot wrap. Enter probes alternate slots when its
  preferred slot reaches the checked 16-bit limit and reports
  `ErrHyalineSaturated` if all slots are full.
- Zero-value and cross-allocator handles are rejected before touching slot
  state. Every allocated slab is checked in full against the packed 48-bit
  address range, rather than relying on one representative mmap at startup.
- `ShardedFreeList` now uses the normalized/aligned slot geometry returned by
  its underlying `FreeList`, reserves all 44 bytes of intrusive metadata, and
  enforces the 8-byte slot alignment required by atomic `NRef` updates.
- Concurrent batch refills no longer lose slots when a bounded per-shard
  `fresh` cache fills between refill and insertion; overflow ownership is
  returned to the global freelist. Fresh slots also copy their authoritative
  slab index into the sharded metadata word instead of preserving stale
  payload bytes.

## [v1.2.5] — 2026-07-20

### Fixed

- **HashMap concurrent resize lifetime.** Removed the invalid one-node
  Hyaline retirement used for old mmap generations. A Hyaline batch cannot
  acknowledge every live reader when it contains fewer nodes than occupied
  slots, and random shared slots could clear another operation's protection.
  Resized generations are now retained through the map lifetime and released
  together by the new quiescent-only `HashMap.Free()` destructor. Geometric
  resize growth bounds retained bucket payload below twice the active mapping.

## [v1.2.4] — 2026-07-20

### Fixed

- **Arena typed allocation reset semantics.** `ArenaAlloc` and `ArenaSlice`
  now clear their returned allocation on every call, including after the
  allocator's O(1) `Reset()` rewind. This prevents stale occupancy/frequency
  bytes from being interpreted as live hash-table state. For dense scratch
  buffers that overwrite every byte, `ArenaAllocUninitialized` and
  `ArenaSliceUninitialized` retain the original raw, no-clear path.

## [v1.2.3] — 2026-07-20

### Added

- **`HashMap.Range`** — iterates all entries with a callback
  (`func(k uint64, v unsafe.Pointer) bool`), matching `sync.Map.Range`
  semantics. Returns `false` to stop early. Completes any in-flight
  migration before iterating so the callback sees a stable generation.

### Fixed

- **HashMap SMR wiring (critical).** `Get`, `Put`, `PutIfAbsent`, and
  `Delete` now participate in Hyaline safe memory reclamation via
  `hyalineEnter`/`hyalineLeave`. Previously, a concurrent resize could
  `munmap` a bucket array while a reader was still walking it — a
  use-after-free. The migration path also now explicitly flushes its
  Hyaline batch, fixing a leak where old mmap regions were never freed
  because the single-node batch never reached the organically-triggered
  flush threshold.

- **ShardedFreeList exhaustion recovery.** Added `hyalineDrainAll`, which
  CAS-strips queued-retired node chains from all 64 Hyaline slots while
  preserving active readers' occupation flags. The allocating goroutine
  now drains the slots synchronously on pool exhaustion instead of
  returning `ErrPoolExhausted` and waiting for reader goroutines to
  cycle through `HyalineLeave`. This eliminates a multi-second stall
  (or permanent teardown failure) observed under extreme concurrency.

## [v1.2.1] — 2026-07-12

### Added

- **`IDMap`** — collision-correct concurrent string/byte ID map with mmap-backed
  128-byte buckets and copied off-heap keys. The hot path uses CAS publication,
  SWAR fingerprint filtering, exact byte equality, tombstone reuse, and
  cooperative multi-generation resize.
- **`TypedIDMap[V]`** — type-safe wrapper for off-heap values keyed by string or
  byte IDs.
- IDMap race, forced-resize, same-key contention, exact-hash-collision,
  allocation-contract, and cross-platform tests.
- IDMap benchmarks against `sync.Map` and Go maps. On Apple M2, steady-state
  reads measure about 36.9 ns, updates 47.9 ns, and both remain 0 B/op with
  0 allocs/op.

## [v1.1.0] — 2026-07-06

### Added

- **`HashMap`** — zero-allocation, wait-free concurrent map backed by mmap'd
  off-heap memory. CAS-based publishing with cooperative migration (Dr. Cliff
  Click's wait-free hash map design). SWAR fingerprint filtering for 2-cycle
  multi-slot evaluation. 128-byte cache-aligned buckets optimized for
  AVX-512 / Apple Silicon. Generic `TypedMap[V]` wrapper.
- **`HashMap` RAG benchmarks** — index build (10K vectors), concurrent lookup,
  and mixed workload vs `sync.Map` and `sync.RWMutex`. 10,000× less heap than
  `sync.Map`, 1.8–2.0× faster on concurrent workloads.
- **Typed allocation helpers for ShardedFreeList** — `ShardedFreeListAlloc[T]`,
  `ShardedFreeListDealloc[T]`, `ShardedFreeListSlotFor[T]`, and `Must` variants.

### Changed

- **Breaking: alignment parameter added to all allocator constructors.** All
  four constructors now accept an explicit alignment parameter for SIMD/AVX-512
  memory alignment:

  | Constructor | Old signature | New signature |
  |---|---|---|
  | `NewArena` | `(size uint64)` | `(size uint64, align uint64)` |
  | `NewPool` | `(cfg AllocatorConfig)` | `(cfg AllocatorConfig, align uint64)` |
  | `NewFreeList` | `(cfg FreeListConfig)` | `(cfg FreeListConfig, align uint64)` |
  | `NewShardedFreeList` | `(cfg FreeListConfig, numShards int)` | `(cfg FreeListConfig, align uint64, numShards int)` |

  Passing `0` selects the default 64-byte alignment (AVX-512 / VMOVAPS safe).
  Non-power-of-2 values return an error. Previously, alignment was hardcoded
  to 8 bytes.

- **HashMap values must be off-heap pointers.** The GC never scans the mmap'd
  bucket array — Go heap pointers stored in the map are invisible to the
  collector and will be freed. Use Arena, FreeList, Pool, or ShardedFreeList
  allocations for all values. The race detector's checkptr instrumentation
  catches Go heap pointers at test time.

### Fixed

- `mapState.base` changed from `uintptr` to `unsafe.Pointer` with
  single-expression pointer arithmetic to satisfy `checkptr` under `-race`.
- HashMap tests and benchmarks use Arena-allocated off-heap values, consistent
  with every other allocator in the package. Full `-race` + `checkptr` pass.

### Added

- **`MmapFile`, `MmapFileReadOnly`, `Munmap`** — cross-platform public API for
  file-backed shared memory mappings. `MmapFileReadOnly(fd, offset, size)` maps a
  file descriptor as a read-only shared mapping. `MmapFile(fd, offset, size, writable)`
  supports both read-only (`writable=false`, equivalent to `MmapFileReadOnly`) and
  read-write (`writable=true`) shared mappings where modifications propagate to the
  underlying file via the kernel page cache. `Munmap(data)` unmaps a previously
  mapped region. Platform support:
  - **Unix** (`mmap_unix.go`): `PROT_READ` / `PROT_READ|PROT_WRITE` + `MAP_SHARED`;
    `munmap(2)` for unmap.
  - **Windows** (`mmap_windows.go`): `PAGE_READONLY` / `PAGE_READWRITE` +
    `CreateFileMapping` + `MapViewOfFile`; `UnmapViewOfFile` for unmap.
- **`mmap_test.go`** — 19 tests covering read-only, writable, shared mapping
  semantics, offset/partial-size mappings, multiple maps on the same fd, edge cases
  (invalid fd, negative offset, empty file, zero-size map, map-beyond-file-end),
  Munmap safety (nil, empty, double-unmap), and a 100-iteration map/unmap round-trip
  stress test. All tests pass on macOS (arm64) and are cross-platform.

## [v1.0.2] — 2026-06-08

### Fixed

- **Goroutine leak in `ShardedFreeList`** — `Free()` and `Reset()` called
  `cancel()` to signal the background PID controller goroutine but returned
  without waiting for it to exit, triggering goleak detections. Added a
  `pidDone` channel that the goroutine closes on exit; `Free()` and `Reset()`
  now drain it before proceeding.

- **`TestStressHammer` timeout under `-race`** — `growSlab()` held
  `slabMu.Lock()` while pushing every slot in a new slab to the Treiber stack
  (up to 32K CAS operations per 4MB slab). Under the race detector, each
  instrumented CAS becomes pathologically slow, blocking all `Deallocate`
  slow-path readers and starving the pool. Moved `slabMu.Unlock()` before the
  push loop. No correctness impact: `Reset()` is already documented as not
  concurrent-safe, and the double-check + lock still prevents duplicate slab
  publishing.

### Added

- **Goleak tests** — `TestShardedFreeListPIDControllerFree` and
  `TestShardedFreeListPIDControllerReset` verify no goroutine leaks after
  `Free()` and `Reset()`.
- `go.uber.org/goleak` test dependency.

### Fixed

- **checkptr false positive** in Treiber stack speculative reads (`shard.go`,
  `freelist.go`, `hyaline.go`, `sharded_freelist.go`) — `//go:nocheckptr`
  directives added for off-heap pointer arithmetic. The `pop()` speculative read
  is validated by subsequent CAS; the stale value is never used, but checkptr
  panics before the CAS can validate.

- **`TestPoolSizeNeverExceeded`** property test — `allocSize % (PoolSize/2)`
  can produce 0, causing `ErrInvalidSize` that the test's error handler didn't
  expect. Fixed with a zero-guard before `Allocate()`.

- **`BenchmarkFreeListVsPool_64B/Pool`** — Pool has no per-allocation free (only
  bulk `Reset()`); the benchmark exhausted the 64MB pool. Fixed with periodic
  Reset at ~50% capacity.

### Added

- Test coverage: 86.8% → 90.8% on the main package. Zero 0%-coverage functions
  remain.
- 17,138 stress-test runs at 16 parallel, zero failures.
- Five slabby-vs-memory competition benchmarks in `competition_bench_test.go`
  covering BFS buffer pools, edge bulk allocation, page table bulk allocation,
  and concurrent AddEdge workloads.
- `CHANGELOG.md` (this file).
