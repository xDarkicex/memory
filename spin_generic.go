//go:build !amd64 && !arm64

package memory

import "runtime"

// Spin yields the goroutine during contention on architectures without an assembly backoff hint.
func Spin() { runtime.Gosched() }

// CpuPause yields the goroutine when no CPU pause implementation is available.
func CpuPause() { runtime.Gosched() }
