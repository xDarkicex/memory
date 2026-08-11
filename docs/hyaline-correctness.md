# Shared-slot Hyaline correctness argument

This package implements the scalable shared-slot Hyaline algorithm from
Nikolaev and Ravindran, PLDI 2021, Figure 7. The reference implementation is
`hyaline/bits/lfsmr_cas2.h` in `rusnikola/lfsmr`.

The implementation squeezes the reference count and pointer into one 64-bit
atomic word, an option described in Section 2 of the paper:

- low 48 bits: `HPtr`, the first retirement-list node;
- high 16 bits: `HRef`, the exact number of active handles in the slot.

The 48-bit pointer restriction already exists in `FreeList`'s tagged-pointer
head. Construction checks the complete address interval of every slab before
publishing it, including lazily grown slabs. `HRef` is checked before every
increment and is never allowed to saturate or wrap.

## Required client invariants

The reclamation proof assumes all of the following:

1. Every successful `HyalineEnter` is followed by exactly one
   `HyalineLeave` with the returned handle.
2. An object is removed from every publication path before `Retire`. An
   operation that begins after removal cannot acquire the object.
3. Object accesses that can overlap removal occur entirely between Enter and
   Leave.
4. `Reset` and `Free` run only after external quiescence, as documented by the
   allocator API.
5. The allocator's existing 48-bit virtual-address invariant holds for every
   slab.

`NewShardedFreeList` reserves the full 44-byte intrusive layout and enforces an
8-byte minimum slot alignment, so every `NRef` word at offset 24 satisfies the
alignment requirement of 64-bit atomic operations.

The handle records its owning Hyaline header, so a zero-value handle or a
handle passed to a different allocator is rejected without changing state.
Like the reference API, a copied valid handle still must not be consumed more
than once; enforcing linear ownership of a Go value is a client obligation.

Violating these is client misuse rather than an execution admitted by the SMR
proof.

## Linearization points

- **Enter:** the successful CAS that increments `HRef` without changing
  `HPtr`. The old `HPtr` becomes the handle's inclusive end marker.
- **Retire into one slot:** the successful CAS that replaces `HPtr` without
  changing `HRef`.
- **Leave:** the successful CAS that decrements `HRef`; when it changes one to
  zero, the same CAS also detaches `HPtr`.

Go's sequentially consistent atomics are stronger than the acquire/release
orders required by the reference implementation.

## Safety invariants

### Coupled slot state

Every slot transition updates `HRef` and `HPtr` together. Therefore:

- Enter cannot overwrite a chain installed by Retire.
- Leave cannot make a slot appear empty while another successful handle is
  active.
- Retire cannot install a batch based on an obsolete reference count.

### Handle-bounded traversal and ABA

Enter's `HRef` increment protects the then-current first node, saved in the
handle. Leave first decrements `HRef` and obtains the current `HPtr` in one CAS,
then traverses from the current list to the saved handle inclusively. The
handle node cannot be recycled before this traversal: it is either still the
`HPtr` protected by `HRef`, or its batch's `NRef` includes this handle. This is
the ABA argument from Sections 3.1 and 4.1 of the paper.

### Batch reference accounting

For `k = 64`, `Adjs = 2^(64-log2(k)) = 2^58`, so `k * Adjs = 0 (mod 2^64)`.
Each slot contributes exactly one `Adjs` term:

- an empty/skipped slot contributes it to the new batch;
- replacing a predecessor contributes `Adjs + HRef` to that predecessor;
- detaching the last `HRef` contributes `Adjs` to the current first batch.

Each overlapping handle contributes one decrement through its bounded Leave
traversal. Temporary negative values are represented by unsigned wraparound,
as in the reference algorithm. After all 64 slot adjustments are present,
`NRef` is exactly the number of overlapping handles that have not completed
Leave. A batch is returned to the freelist only when an atomic adjustment
produces zero.

### Undersized batches

The reference algorithm normally uses at least `k+1` nodes so every slot has a
distinct intrusive list representative and the union-based `NRef` node remains
separate. This implementation's 44-byte layout gives `Next` and `NRef`
different fields, so the `NRef` node may also be a list representative without
overwriting its counter. Adaptive flushing and pool exhaustion can therefore
publish a smaller partial batch, but never blindly. The implementation first
observes every slot and records an active bitmap. An operation entering a slot
after that slot was observed empty starts after the per-slot retirement point
and cannot acquire already-retired objects. The batch is published only when
it has at least one node per set bit. If not, the operation has no side effects
and the batch remains unpublished.

Exhaustion recovery locks all per-shard unpublished batches, consolidates them,
publishes full `k+1` batches, and retains at most one safe partial remainder.

## Progress properties

Enter, Leave, and per-slot batch publication use CAS loops. A failed CAS means
another operation changed the same slot, so system-wide progress occurred.
Traversal length is bounded by the finite number of batches published during
that handle's protection interval. These are the algorithmic lock-freedom
arguments from Theorem 2.

The public `ShardedFreeList.Retire` wrapper protects each shard's unpublished
batch with `batchMu`, and exhaustion consolidation locks all of those mutexes
in index order. Consequently this package does **not** claim that its complete
Retire/exhaustion wrapper is lock-free; the mutex does not alter the Hyaline
reclamation-safety argument.

Unlike an occupancy-only workaround, reclamation does not require a shared
slot to become empty. Publishing a newer batch converts the previous `HPtr`
into ordinary `NRef` state, and completing handles traverse and acknowledge
that predecessor while newer handles may keep the slot occupied.

Basic Hyaline is not robust against a handle that stalls indefinitely; the
paper proves that stronger property only for Hyaline-S, which additionally
requires birth eras and a protected-pointer-load API. This package does not
claim Hyaline-S semantics. A permanently stalled client can retain batches and
eventually cause the bounded pool to report exhaustion, but it cannot cause
premature reclamation or corrupt reference accounting.

## Executable regression properties

`hyaline_shared_slot_regression_test.go` covers:

- a first shared-slot Leave cannot drop a second caller's protection;
- a later Enter cannot overwrite a published chain;
- predecessor reclamation progresses while the slot never becomes empty;
- undersized batches cannot omit active slots;
- packed reference counts never wrap and saturated slots are probed safely;
- zero-value and cross-allocator handles cannot consume a reservation;
- partial-batch merge, split, and NRef rebinding preserve every node;
- packed-pointer validation rejects regions that cross the 48-bit boundary.

The high-contention reclamation stress test runs independent allocation,
retirement, and protocol error counters so transient allocation starvation
cannot be hidden by a conflated total. After every worker exits, it also proves
that every slot outside the intentionally live set is allocatable again.
