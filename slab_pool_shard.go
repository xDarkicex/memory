//go:build !purego

package memory

import _ "unsafe"

// Sample the current P only as a locality hint. Unpin before doing any
// arithmetic, blocking or accessing storage. Correctness relies solely on
// shard mutexes. Build with -tags purego to avoid these runtime hooks.
func slabPoolShardHint(n int) int {
	id := slabProcPin()
	slabProcUnpin()
	if id < n {
		return id
	}
	return id % n
}

//go:linkname slabProcPin runtime.procPin
func slabProcPin() int

//go:linkname slabProcUnpin runtime.procUnpin
func slabProcUnpin()
