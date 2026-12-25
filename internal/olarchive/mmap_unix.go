//go:build unix || darwin || linux || freebsd || openbsd || netbsd

package olarchive

import (
	"os"
	"syscall"
)

func mmapFileReadOnly(f *os.File, size int64) ([]byte, error) {
	if size <= 0 {
		return nil, nil
	}
	const maxInt = int64(^uint(0) >> 1)
	if size > maxInt {
		return nil, nil
	}
	return syscall.Mmap(int(f.Fd()), 0, int(size), syscall.PROT_READ, syscall.MAP_SHARED)
}

func munmapFile(data []byte) error {
	if len(data) == 0 {
		return nil
	}
	return syscall.Munmap(data)
}
