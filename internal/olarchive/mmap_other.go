//go:build !(unix || darwin || linux || freebsd || openbsd || netbsd)

package olarchive

import "os"

func mmapFileReadOnly(_ *os.File, _ int64) ([]byte, error) {
	return nil, nil
}

func munmapFile(_ []byte) error {
	return nil
}
