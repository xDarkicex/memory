package memory

import "runtime"

// A cursor gives each source bucket exactly one owner. Freeze under the
// same reservation as writers, then release before copying. Readers can
// continue to use the frozen bucket until the successor is published.
func (h *HashMap) helpMigrateAll(s *mapState) {
	if s.next == nil {
		return
	}
	// Claim contiguous groups to amortize shared counter updates.
	const batch = 16
	for {
		if s.migrateCursor.Load() >= s.size {
			return
		}
		start := s.migrateCursor.Add(batch) - batch
		if start >= s.size {
			return
		}
		end := min(start+batch, s.size)
		for i := start; i < end; i++ {
			b := s.bucket(i)
			seq := b.seq.Load()
			for !b.reserve(seq) {
				runtime.Gosched()
				seq = b.seq.Load()
			}
			meta := b.Metadata.Load()
			b.Metadata.Store(meta | bucketMigratingBit)
			b.seq.Store(seq + 2)
			for mask := uint8(meta & 127); mask != 0; mask &= mask - 1 {
				slot := firstMatch(mask)
				s.next.copyEntry(b.Keys[slot].Load(), b.Vals[slot].Load())
			}
		}
		if s.bucketsRemaining.Add(start-end) == 0 {
			h.state.CompareAndSwap(s, s.next)
			return
		}
	}
}

// The successor is private until every copier has finished. Copiers only
// inspect metadata, so they can claim distinct slots before filling them.
func (s *mapState) copyEntry(key uint64, val uintptr) {
	hash := hashKey(key)
	for i := uint64(0); ; i++ {
		b := s.bucket(hash + i)
		for {
			meta := b.Metadata.Load()
			empty := emptyMask(meta)
			if empty == 0 {
				break
			}
			idx := firstMatch(empty)
			if b.Metadata.CompareAndSwap(meta, insertedMeta(meta, idx, mapFingerprint(hash))) {
				b.Keys[idx].Store(key)
				b.Vals[idx].Store(val)
				// Concurrent migration can reorder clusters. Preserve reachability
				// even if a copied key lands beyond the ordinary growth threshold.
				if i >= maxProbeBuckets {
					for old := s.probeLimit.Load(); old <= i; old = s.probeLimit.Load() {
						if s.probeLimit.CompareAndSwap(old, i+1) {
							break
						}
					}
				}
				return
			}
		}
	}
}

func (h *HashMap) triggerResize() error { return h.resizeFrom(h.state.Load()) }

func (h *HashMap) resizeFrom(s *mapState) error {
	if s.next != nil {
		return nil
	}
	region, err := newMapRegion(s.size * 2)
	if err != nil {
		return err
	}
	next := &region.current
	next.retired.Store(s)
	migrating := &region.migration
	migrating.base = s.base
	migrating.size = s.size
	migrating.probeLimit.Store(s.probeLimit.Load())
	migrating.next = next
	migrating.bucketsRemaining.Store(s.size)
	if !h.state.CompareAndSwap(s, migrating) {
		return munmapRaw(uintptr(next.base)-128, next.mmapSize)
	}
	return nil
}
