package memory

import "testing"

// Exclude construction and measure only the insertion that forces growth.
func TestIDMapGrowthZeroHeapAllocations(t *testing.T) {
	const runs = 16
	var maps [runs + 1]*IDMap
	for i := range maps {
		m, err := NewIDMap(IDMapConfig{Capacity: 8})
		if err != nil {
			t.Fatal(err)
		}
		defer m.Free()
		maps[i] = m
		for _, id := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
			if err := m.PutString(id, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	i := 0
	if n := testing.AllocsPerRun(runs, func() {
		if err := maps[i].PutString("i", nil); err != nil {
			panic(err)
		}
		i++
	}); n != 0 {
		t.Fatalf("got %g allocations per resize", n)
	}
	for _, m := range maps {
		if m.state.Load().size != 4 {
			t.Fatal("expected four buckets after growth")
		}
	}
}
