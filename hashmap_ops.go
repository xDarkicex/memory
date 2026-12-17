package memory

import (
	"math/bits"
	"runtime"
	"unsafe"
)

const maxProbeBuckets = uint64(32)

// Use the high bits of the Fibonacci hash for bucket selection. Reversing
// keeps the power-of-two mask and lets aligned keys spread
// across the table even when their low bits are identical.
func hashKey(k uint64) uint64 {
	h := k * 0x9e3779b97f4a7c15
	return bits.Reverse64(h)
}

// Keep fingerprints away from the low product bits shared by aligned keys.
func mapFingerprint(hash uint64) uint8 { return uint8(hash >> 40) }

func (s *mapState) bucket(i uint64) *Bucket {
	return (*Bucket)(unsafe.Add(s.base, (i&(s.size-1))*128))
}

// An odd sequence reserves the bucket. A reader accepts a pair only if
// both loads fall within the same even sequence, including after slot reuse.
func (b *Bucket) reserve(seq uint64) bool {
	return seq&1 == 0 && b.seq.CompareAndSwap(seq, seq+1)
}

// A tombstone can be reused, but only a never-used slot ends the search.
func hasUnusedSlot(meta uint64) bool {
	return (meta|meta>>21)&0x7f != 0x7f
}

func insertedMeta(meta uint64, slot uint32, fp uint8) uint64 {
	shift := 29 + slot*5
	meta &^= (1 << (21 + slot)) | (0x1f << shift)
	return meta | (1 << slot) | uint64(fp&31)<<shift
}

type mapOp uint8

const (
	mapPut mapOp = iota
	mapAbsent
	mapDelete
)

// Put stores an off-heap pointer. The caller owns the value's lifetime.
// Put panics if growth cannot obtain a new mapping.
func (h *HashMap) Put(key uint64, val unsafe.Pointer) { h.mutate(key, val, mapPut) }

// PutIfAbsent returns the existing or inserted value and whether this call inserted it.
// PutIfAbsent panics if growth cannot obtain a new mapping.
func (h *HashMap) PutIfAbsent(key uint64, val unsafe.Pointer) (unsafe.Pointer, bool) {
	return h.mutate(key, val, mapAbsent)
}

// Delete removes the entry without freeing its value.
func (h *HashMap) Delete(key uint64) bool {
	_, ok := h.mutate(key, nil, mapDelete)
	return ok
}

type mutationStatus uint8

const (
	mutationDone mutationStatus = iota
	mutationRetry
	mutationGrow
)

func (h *HashMap) mutate(key uint64, val unsafe.Pointer, op mapOp) (unsafe.Pointer, bool) {
	hash := hashKey(key)
	for retries := 0; ; retries++ {
		if retries&15 == 15 {
			runtime.Gosched()
		}
		s := h.state.Load()
		if s.next != nil {
			h.helpMigrateAll(s)
			continue
		}
		home := s.bucket(hash)
		seq := home.seq.Load()
		if !home.reserve(seq) {
			Spin()
			continue
		}
		v, ok, status := s.mutateReserved(home, hash, key, val, op)
		home.seq.Store(seq + 2)
		switch status {
		case mutationDone:
			return v, ok
		case mutationGrow:
			if h.state.Load() == s {
				if err := h.resizeFrom(s); err != nil {
					panic(err)
				}
			}
		default:
			Spin()
		}
	}
}

// Serialize equal keys at their home bucket, even when a delete creates
// a nearer tombstone mid-probe. Never wait for another bucket while holding
// the home reservation: validate its sequence once or restart the probe.
func (s *mapState) mutateReserved(home *Bucket, hash, key uint64, val unsafe.Pointer, op mapOp) (unsafe.Pointer, bool, mutationStatus) {
	// Slot zero is the common case for a well-sized map.
	meta := home.Metadata.Load()
	if meta&bucketMigratingBit != 0 {
		return nil, false, mutationRetry
	}
	if meta&1 != 0 && home.Keys[0].Load() == key {
		switch op {
		case mapDelete:
			home.Metadata.Store(meta&^1 | 1<<21)
		case mapAbsent:
			val = unsafe.Pointer(home.Vals[0].Load())
		default:
			home.Vals[0].Store(uintptr(val))
		}
		return val, op == mapDelete, mutationDone
	}
	fp := mapFingerprint(hash)
	if meta == 0 && op != mapDelete {
		home.Keys[0].Store(key)
		home.Vals[0].Store(uintptr(val))
		home.Metadata.Store(insertedMeta(0, 0, fp))
		return val, true, mutationDone
	}
	var target *Bucket
	var version, metadata uint64
	var slot uint32
	found := false
	for i, limit := uint64(0), s.probeLimit.Load(); i < limit; i++ {
		b := s.bucket(hash + i)
		seq := b.seq.Load()
		meta := b.Metadata.Load()
		if meta&bucketMigratingBit != 0 {
			return nil, false, mutationRetry
		}
		for mask := matchMask(meta, fp); mask != 0; mask &= mask - 1 {
			idx := firstMatch(mask)
			if b.Keys[idx].Load() == key {
				target, version, metadata, slot = b, seq, meta, idx
				found = true
				break
			}
		}
		if found {
			break
		}
		if i < maxProbeBuckets && target == nil && emptyMask(meta) != 0 {
			target, version, metadata, slot = b, seq, meta, firstMatch(emptyMask(meta))
		}
		if hasUnusedSlot(meta) {
			break
		}
	}
	if !found && op == mapDelete {
		return nil, false, mutationDone
	}
	if target == nil {
		return nil, false, mutationGrow
	}
	if target != home && !target.reserve(version) {
		return nil, false, mutationRetry
	}
	if found {
		switch op {
		case mapDelete:
			target.Metadata.Store(metadata&^(1<<slot) | (1 << (21 + slot)))
		case mapAbsent:
			val = unsafe.Pointer(target.Vals[slot].Load())
		default:
			target.Vals[slot].Store(uintptr(val))
		}
	} else {
		target.Keys[slot].Store(key)
		target.Vals[slot].Store(uintptr(val))
		target.Metadata.Store(insertedMeta(metadata, slot, fp))
	}
	if target != home {
		target.seq.Store(version + 2)
	}
	return val, !found || op == mapDelete, mutationDone
}

// Get returns the pointer associated with key. The old generation remains
// authoritative until migration finishes, and stays mapped until Free.
func (h *HashMap) Get(key uint64) (unsafe.Pointer, bool) {
	s := h.state.Load()
	hash := hashKey(key)
	for i, limit := uint64(0), s.probeLimit.Load(); i < limit; i++ {
		b := s.bucket(hash + i)
		for {
			seq := b.seq.Load()
			meta := b.Metadata.Load()
			if meta&1 != 0 && b.Keys[0].Load() == key {
				v := b.Vals[0].Load()
				if seq&1 == 0 && b.seq.Load() == seq {
					return unsafe.Pointer(v), true
				}
				runtime.Gosched()
				continue
			}
			for mask := matchMask(meta, mapFingerprint(hash)) &^ 1; mask != 0; mask &= mask - 1 {
				slot := firstMatch(mask)
				if b.Keys[slot].Load() == key {
					v := b.Vals[slot].Load()
					if seq&1 == 0 && b.seq.Load() == seq {
						return unsafe.Pointer(v), true
					}
					break
				}
			}
			if seq&1 != 0 || b.seq.Load() != seq {
				runtime.Gosched()
				continue
			}
			if hasUnusedSlot(meta) {
				return nil, false
			}
			break
		}
	}
	return nil, false
}

// Range visits a weakly consistent view. Callbacks run outside reservations.
func (h *HashMap) Range(fn func(uint64, unsafe.Pointer) bool) {
	s := h.state.Load()
	for i := uint64(0); i < s.size; i++ {
		b := s.bucket(i)
		var keys [7]uint64
		var vals [7]uintptr
		var occupied uint8
		for {
			seq := b.seq.Load()
			occupied = uint8(b.Metadata.Load() & 127)
			for mask := occupied; mask != 0; mask &= mask - 1 {
				slot := firstMatch(mask)
				keys[slot] = b.Keys[slot].Load()
				vals[slot] = b.Vals[slot].Load()
			}
			if seq&1 == 0 && b.seq.Load() == seq {
				break
			}
			runtime.Gosched()
		}
		for mask := occupied; mask != 0; mask &= mask - 1 {
			slot := firstMatch(mask)
			if !fn(keys[slot], unsafe.Pointer(vals[slot])) {
				return
			}
		}
	}
}
