//go:build windows

package memory

import "golang.org/x/sys/windows"

// Use the typed syscall wrappers. LazyProc.Call makes its variadic argument
// slice escape, costing one Go allocation per map resize on Windows.
func mmapRawAnonymous(size uint64) (uintptr, error) {
	return windows.VirtualAlloc(0, uintptr(size), windows.MEM_COMMIT|windows.MEM_RESERVE, windows.PAGE_READWRITE)
}

func munmapRaw(addr uintptr, _ uint64) error {
	return windows.VirtualFree(addr, 0, windows.MEM_RELEASE)
}
