//go:build linux

package memory

import (
	"bytes"
	"unsafe"

	"golang.org/x/sys/unix"
)

func init() {
	// Read the kernel's small text file into a fixed buffer. Keep the
	// default huge page size if the field is missing or incomplete.
	const path = "/proc/meminfo\x00"
	dirfd := unix.AT_FDCWD
	fd, _, errno := unix.Syscall6(unix.SYS_OPENAT, uintptr(dirfd), uintptr(unsafe.Pointer(unsafe.StringData(path))), unix.O_RDONLY|unix.O_CLOEXEC, 0, 0, 0)
	if errno != 0 {
		return
	}
	defer unix.Close(int(fd))
	var buf [8192]byte
	n := 0
	for n < len(buf) {
		count, err := unix.Read(int(fd), buf[n:])
		if err != nil || count == 0 {
			break
		}
		n += count
	}
	_, field, ok := bytes.Cut(buf[:n], []byte("Hugepagesize:"))
	if !ok {
		return
	}
	field = bytes.TrimLeft(field, " \t")
	var size uint64
	for len(field) > 0 && field[0] >= '0' && field[0] <= '9' {
		if size > 1<<40 {
			return
		}
		size = size*10 + uint64(field[0]-'0')
		field = field[1:]
	}
	if size > 0 && bytes.HasPrefix(bytes.TrimLeft(field, " \t"), []byte("kB")) {
		HugepageSize = size * 1024
	}
}
