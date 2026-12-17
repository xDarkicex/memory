//go:build purego

package memory

import "math/rand/v2"

func slabPoolShardHint(n int) int { return rand.IntN(n) }
