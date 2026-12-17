package memory

import (
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"unsafe"
)

func TestHashMapConcurrentPublication(t *testing.T) {
	m, err := NewHashMap(HashMapConfig{Capacity: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Free()
	arena, err := NewArena(4096, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer arena.Free()
	var values [16]unsafe.Pointer
	for i := range values {
		values[i], err = arena.Alloc(8)
		if err != nil {
			t.Fatal(err)
		}
	}
	// Many keys, including zero, collide in the initial table. Multiple
	// writers race for each one while other keys force repeated resizes.
	const n = 2048
	var winners [n]atomic.Uint32
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, v := range values {
		wg.Go(func() {
			<-start
			for i := range n {
				k := uint64(i) * 2
				got, inserted := m.PutIfAbsent(k, v)
				if inserted {
					winners[i].Add(1)
				}
				if p, ok := m.Get(k); !ok || p == nil || p != got || (inserted && p != v) {
					t.Errorf("key %d: PutIfAbsent returned %p, %v; Get returned %p, %v", k, got, inserted, p, ok)
					return
				}
			}
		})
	}
	close(start)
	wg.Wait()
	for i := range n {
		k := uint64(i) * 2
		if winners[i].Load() != 1 || !m.Delete(k) || m.Delete(k) {
			t.Fatalf("key %d: %d winners or duplicate/missing entry", k, winners[i].Load())
		}
	}
}

func TestHashMapConcurrentReuse(t *testing.T) {
	m, err := NewHashMap(HashMapConfig{Capacity: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Free()
	arena, err := NewArena(4096, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer arena.Free()
	var values [16]unsafe.Pointer
	for i := range values {
		values[i], err = arena.Alloc(8)
		if err != nil {
			t.Fatal(err)
		}
	}
	var wg sync.WaitGroup
	for i, v := range values {
		wg.Go(func() {
			for j := 0; j < 1000; j++ {
				k := uint64(i)
				m.Put(k, v)
				if p, ok := m.Get(k); !ok || p != v {
					t.Errorf("key %d lost or mismatched", k)
					return
				}
				if j%64 == 0 {
					m.Range(func(key uint64, p unsafe.Pointer) bool {
						if key >= uint64(len(values)) || values[key] != p {
							t.Errorf("torn pair (%d, %p)", key, p)
							return false
						}
						return true
					})
				}
				if !m.Delete(k) {
					t.Errorf("delete lost key %d", k)
					return
				}
			}
		})
	}
	wg.Wait()
}

func TestHashMapHotPathAllocs(t *testing.T) {
	m, err := NewHashMap(HashMapConfig{Capacity: 64})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Free()
	if n := testing.AllocsPerRun(1000, func() {
		m.Put(0, nil)
		m.PutIfAbsent(0, nil)
		m.Get(0)
		m.Range(func(uint64, unsafe.Pointer) bool { return true })
		m.Delete(0)
	}); n != 0 {
		t.Fatalf("got %g allocations per cycle", n)
	}
}

// Each measured insertion fills the fifteenth slot of a two-bucket map,
// forcing the full resize and promotion path. Construction is excluded.
func TestHashMapGrowthAllocs(t *testing.T) {
	const runs = 16
	var maps [runs + 1]*HashMap
	for i := range maps {
		m, err := NewHashMap(HashMapConfig{Capacity: 8})
		if err != nil {
			t.Fatal(err)
		}
		defer m.Free()
		maps[i] = m
		for k := uint64(0); k < 14; k++ {
			m.Put(k, nil)
		}
	}
	i := 0
	n := testing.AllocsPerRun(runs, func() { maps[i].Put(14, nil); i++ })
	if n != 0 {
		t.Fatalf("got %g Go heap allocations per resize", n)
	}
	for _, m := range maps {
		if m.state.Load().size != 4 {
			t.Fatal("expected promoted generation")
		}
		for k := uint64(0); k < 15; k++ {
			if _, ok := m.Get(k); !ok {
				t.Fatalf("lost key %d", k)
			}
		}
	}
}

func TestHashMapResizeWaitsForPublication(t *testing.T) {
	m, err := NewHashMap(HashMapConfig{Capacity: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Free()
	s := m.state.Load()
	b := s.bucket(0)
	if !b.reserve(0) {
		t.Fatal("failed to reserve empty bucket")
	}
	if err := m.triggerResize(); err != nil {
		t.Fatal(err)
	}
	migrating := m.state.Load()
	done := make(chan struct{})
	go func() { m.helpMigrateAll(migrating); close(done) }()
	for migrating.migrateCursor.Load() == 0 {
		runtime.Gosched()
	}
	// Finish the operation that held the reservation when resize began.
	_, ok, status := s.mutateReserved(b, hashKey(0), 0, nil, mapAbsent)
	b.seq.Store(2)
	<-done
	if !ok || status != mutationDone {
		t.Fatal("failed to publish key")
	}
	if _, ok := m.Get(0); !ok {
		t.Fatal("resize lost an in-flight insert")
	}
	if _, inserted := m.PutIfAbsent(0, nil); inserted {
		t.Fatal("insert duplicated after resize")
	}
}

func TestHashMapRangeReentrant(t *testing.T) {
	m, err := NewHashMap(HashMapConfig{Capacity: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Free()
	m.Put(0, nil)
	calls := 0
	m.Range(func(k uint64, _ unsafe.Pointer) bool {
		calls++
		if !m.Delete(k) {
			t.Fatal("callback failed to delete key")
		}
		m.Put(k, nil)
		return false
	})
	if calls != 1 {
		t.Fatalf("callbacks = %d", calls)
	}
}

func TestHashMapConcurrentOverwriteDuringGrowth(t *testing.T) {
	m, err := NewHashMap(HashMapConfig{Capacity: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer m.Free()
	arena, err := NewArena(4096, 8)
	if err != nil {
		t.Fatal(err)
	}
	defer arena.Free()
	a, err := arena.Alloc(8)
	if err != nil {
		t.Fatal(err)
	}
	b, err := arena.Alloc(8)
	if err != nil {
		t.Fatal(err)
	}
	// Keep one key continuously present while updating its value and
	// growing the map. A late copier must never restore an old value.
	m.Put(0, a)
	var wg sync.WaitGroup
	wg.Go(func() {
		for i := uint64(1); i <= 8192; i++ {
			m.Put(i, nil)
		}
	})
	wg.Go(func() {
		for i := range 8192 {
			v := a
			if i%2 == 1 {
				v = b
			}
			m.Put(0, v)
			if p, ok := m.Get(0); !ok || p != v {
				t.Errorf("lost update at %d", i)
				return
			}
		}
	})
	wg.Go(func() {
		for range 8192 {
			if p, ok := m.Get(0); !ok || (p != a && p != b) {
				t.Error("missing or torn value")
				return
			}
		}
	})
	wg.Wait()
	if p, ok := m.Get(0); !ok || p != b {
		t.Fatal("migration restored a stale value")
	}
}
