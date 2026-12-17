# SlabPool

Choose `SlabPool` for variable-size off-heap buffers whose lifetimes overlap.
Returning one buffer leaves every other live buffer valid. For request-scoped
allocations that expire together, use [Pool](../README.md#pool-variable-size-bulk-free).

| Workload | API | Ownership |
|---|---|---|
| Producer and consumer on different goroutines | `p.Allocate` and `p.Deallocate` | Transfer exclusive ownership before returning |
| Repeated same-size use in one goroutine | `w := p.Worker()` | Return through that worker and flush when idle |
| Groups of buffers handed off together | `p.BatchAllocate` and `p.BatchDeallocate` | Transfer the populated prefix |
| All calls serialized | `SingleOwner: true` | One caller at a time, including statistics and cleanup |

[Benchmark results](../BENCHMARK.md#slabpool-v130) · [Runnable examples](../slab_pool_example_test.go)

## Individual returns

```go
p, err := memory.NewSlabPool(memory.SlabPoolConfig{
    PoolSize: 64 << 20, SlabSize: 64 << 10, Alignment: 64,
})
if err != nil { panic(err) }
defer p.Free()

buf, err := p.Allocate(1536)
if err != nil { panic(err) }
ptr, err := p.AllocatePtr(128) // unsafe.Pointer
if err != nil { panic(err) }
*(*uint64)(ptr) = 42

if err := p.Deallocate(buf); err != nil { panic(err) }
p.Trim() // ptr is still valid
if err := p.DeallocatePtr(ptr); err != nil { panic(err) }
```

## Configuration and ownership

- The zero configuration selects 64 MiB of payload, 64 KiB slabs, 64-byte
  alignment and up to eight shards. `PoolSize` must be a multiple of
  `SlabSize`. Use powers of two for slab size (system page through 1 GiB)
  and alignment (8 bytes through system page).
- The Go handle owns one fixed mapping. It includes payload, the slab directory,
  free lists and four metadata bytes per alignment unit (6.25% at 64-byte
  alignment, plus directory overhead). `Stats` reports metadata separately.
  Construction can allocate a Go handle. Reuse requires no per-buffer Go object.
- The default mode supports concurrent allocation and cross-goroutine
  returns. It samples the current Go scheduler processor using internal
  runtime hooks, unpinning before any lock. Build with `-tags purego` to
  select a random shard instead. Each shard can hold one return per size
  class and one frequently reused slot. For repeated reuse of that slot,
  allocation and return can both complete with an atomic operation.
  Different lengths go through the normal accounting path.
  Set `SingleOwner: true` only when **all** calls are serialized. This mode
  skips locks and keeps a separate cache for each size class.
- Reused bytes may contain old data. Enable `ZeroOnAlloc` to clear the
  requested bytes. Keep Go pointers out of this storage. Return the original
  slice or start pointer once, after all readers finish. An old address cannot
  identify a stale return once that address has been reused.
- Small allocations share slabs by size class. Larger requests require
  contiguous empty slabs. Fragmentation can cause `ErrPoolExhausted` even
  when the sum of reusable bytes is sufficient. Empty slabs can change class.
- `Trim` and `Stats` take all shard locks. `Trim` advises the OS to reclaim
  empty payload pages while retaining addresses. Reclamation is lazy on
  macOS and the current Windows hint is a no-op. `Reset` invalidates all
  buffers and retains the mapping. `Free` unmaps it. Both require quiescence.

## Reusing a buffer within a worker

For a worker that repeatedly borrows and returns the same size, create
one worker handle per goroutine from a shared pool. Keep the default
concurrent configuration. All workers draw from the same payload budget.

```go
func consume(p *memory.SlabPool, jobs <-chan func([]byte)) error {
    w := p.Worker()
    defer w.Flush()
    for job := range jobs {
        buf, err := w.Allocate(1024)
        if err != nil { return err }
        job(buf) // must finish using buf before returning
        if err := w.Deallocate(buf); err != nil { return err }
    }
    return nil
}
```

The worker handle also provides `AllocatePtr` and `DeallocatePtr`.
Keep it local, never copy it after first use, and return buffers through
the same handle. Each worker can retain one idle allocation of up to one
slab. It stays charged in `Stats` and unavailable to other workers until
a size change or `Flush`. Flush before long idle periods or waiting for
another worker to acquire scarce capacity. Additional live buffers and
multi-slab requests use the shared path. For returns by a different
goroutine, allocate and return directly through the shared pool.

## Sending buffers to another worker

For groups of same-size buffers, use a caller-owned pointer array. The
producer can transfer the populated prefix to another worker. The consumer
must finish reading the buffers before returning them. Neither worker may
reuse the pointer array while the other is using it.

```go
var buffers [128]unsafe.Pointer
n, allocErr := p.BatchAllocate(1024, buffers[:])
// Only buffers[:n] belongs to the caller, even on ErrPoolExhausted.
// Process that prefix and return it when the last reader finishes.
released, err := p.BatchDeallocate(buffers[:n])
if err != nil {
    // The first released entries are already free. Inspect buffers[released:n].
    panic(fmt.Errorf("returned %d of %d buffers: %w", released, n, err))
}
if allocErr != nil { return allocErr }
```

`BatchDeallocate` accepts mixed sizes and stops on the first invalid return.
Keeping pointers from the same slab together reduces lock acquisitions.
Requests larger than one slab use the existing contiguous-run path.


## Capacity and statistics

`Stats()` takes a snapshot under all shard locks. Read it outside tight loops.
The counts describe pool ownership and capacity. The operating system reports
resident physical memory separately.

| Field | Meaning |
|---|---|
| `Reserved` | Fixed payload capacity in bytes |
| `Metadata` | Additional mapped bytes for bookkeeping, excluding OS page rounding |
| `Requested` | Sum of requested lengths, including retained worker slots |
| `Allocated` | Bytes charged after rounding to size classes or whole slabs |
| `Fragmentation` | `Allocated - Requested` |
| `Reusable` | Free slots in active slabs plus the full capacity of empty slabs |
| `Live` | Allocations still charged, including idle worker reservations |
| `ActiveSlabs`, `EmptySlabs` | Slabs in use and slabs eligible for reuse or trimming |

For example, a 129-byte request with 64-byte alignment occupies a 192-byte
slot. The returned slice has length and capacity 129. The extra 63 bytes
count toward fragmentation. Unusable tails in partially filled slabs are
excluded from `Reusable`.

## Handling failures

- `ErrSlabPoolConfig` indicates invalid geometry or a shard count outside
  1–1024 after defaults. The constructor can also return an OS mapping error.
- A zero-byte request returns `ErrInvalidSize`. On `ErrPoolExhausted`, return
  unused allocations or flush idle workers. `Trim` cannot grow the budget or
  move a live buffer to make larger contiguous space.
- `ErrInvalidDeallocation` covers invalid addresses and slice lengths.
  `ErrDoubleDeallocation` catches some repeated returns. Never rely on either
  error to detect stale pointers after reuse.
- Allocation after `Free` returns `ErrPoolFreed`. Before `Reset` or `Free`,
  stop new requests, finish all readers and writers, and flush workers.
  Discard old pointers and slices even if their addresses still appear valid.
