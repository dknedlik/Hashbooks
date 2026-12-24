package store

import (
	"bufio"
	"bytes"
	"fmt"
	"hash/crc32"
	"io"
	"os"
)

const (
	walMagic  = "PZW1"
	walHeader = 20
	crcSize   = 4
	version   = 1
)

func (s *Store) appendFrame(op byte, record any) error {
	lsn := s.lsn.Load()
	if lsn == ^uint64(0) {
		return fmt.Errorf("%w: LSN space exhausted", ErrInvalid)
	}
	frame := encode(append(s.scratch[:0], make([]byte, walHeader)...), record)
	size := len(frame) - walHeader
	if size > maxPayload {
		return fmt.Errorf("%w: record exceeds %d bytes", ErrInvalid, maxPayload)
	}
	copy(frame, walMagic)
	frame[4], frame[5] = version, op
	byteOrder.PutUint64(frame[8:16], lsn+1)
	byteOrder.PutUint32(frame[16:20], uint32(size))
	frame = byteOrder.AppendUint32(frame, crc32.ChecksumIEEE(frame))
	s.scratch = nil
	if cap(frame) <= 1<<20 {
		s.scratch = frame[:0]
	}

	_, err := s.wal.WriteAt(frame, s.walEnd)
	if err == nil && !s.opts.DisableSync {
		err = s.wal.Sync()
	}
	if err != nil {
		s.failed = err
		return err
	}
	s.walEnd += int64(len(frame))
	return nil
}

func truncateSync(f *os.File, size int64) error {
	if err := f.Truncate(size); err != nil {
		return err
	}
	return f.Sync()
}

func (s *Store) replayWAL() error {
	info, err := s.wal.Stat()
	if err != nil {
		return err
	}
	end := info.Size()
	reader := bufio.NewReaderSize(io.NewSectionReader(s.wal, 0, end), 64<<10)
	snapshotLSN := s.lsn.Load()
	var previous uint64
	var header [walHeader]byte
	var body []byte
	for s.walEnd < end {
		offset := s.walEnd
		bad := end-offset < walHeader
		if !bad {
			if _, err := io.ReadFull(reader, header[:]); err != nil {
				return err
			}
			size := int64(byteOrder.Uint32(header[16:]))
			bad = string(header[:4]) != walMagic || size+walHeader+crcSize > end-offset
			if !bad {
				if size > maxPayload {
					return fmt.Errorf("%w: WAL record length at byte %d", ErrCorrupt, offset)
				}
				body = resize(body, int(size)+crcSize)
				if _, err := io.ReadFull(reader, body); err != nil {
					return err
				}
				bad = !validCRC(header[:], body)
				if bad && header[4] == version {
					return fmt.Errorf("%w: WAL checksum at byte %d", ErrCorrupt, offset)
				}
			}
		}
		if bad {
			follows, err := validFrameAfter(s.wal, offset+1, end)
			if err != nil {
				return err
			}
			if follows {
				return fmt.Errorf("%w: damaged WAL frame at byte %d before an intact frame", ErrCorrupt, offset)
			}
			return truncateSync(s.wal, offset)
		}
		lsn := byteOrder.Uint64(header[8:16])
		if !validWALHeader(header[:]) || lsn <= previous ||
			(previous != 0 && lsn != previous+1) || (lsn > snapshotLSN && lsn != s.lsn.Load()+1) {
			return fmt.Errorf("%w: invalid WAL header or LSN %d at byte %d", ErrCorrupt, lsn, offset)
		}
		if lsn > snapshotLSN {
			if err := s.applyPayload(header[5], body[:len(body)-crcSize], false); err != nil {
				return fmt.Errorf("%w: WAL LSN %d: %v", ErrCorrupt, lsn, err)
			}
			s.lsn.Store(lsn)
		}
		previous = lsn
		s.walEnd += int64(walHeader + len(body))
	}
	return nil
}

func validWALHeader(h []byte) bool {
	return h[4] == version && h[5] >= opWork && h[5] <= opLog && byteOrder.Uint16(h[6:8]) == 0
}

func validCRC(header, body []byte) bool {
	payload := body[:len(body)-crcSize]
	sum := crc32.Update(crc32.ChecksumIEEE(header), crc32.IEEETable, payload)
	return sum == byteOrder.Uint32(body[len(payload):])
}

// Scan only on the recovery error path. Check candidates independently of the
// damaged length field, including magic split across scan buffers.
func validFrameAfter(f *os.File, start, end int64) (bool, error) {
	var block [64 << 10]byte
	var header [walHeader]byte
	var body []byte
	for start <= end-walHeader-crcSize {
		window := block[:min(int64(len(block)), end-start)]
		if _, err := f.ReadAt(window, start); err != nil {
			return false, err
		}
		for base := 0; base <= len(window)-len(walMagic); {
			i := bytes.Index(window[base:], []byte(walMagic))
			if i < 0 {
				break
			}
			base += i
			at := start + int64(base)
			base++
			if at > end-walHeader-crcSize {
				break
			}
			if _, err := f.ReadAt(header[:], at); err != nil {
				return false, err
			}
			size := int64(byteOrder.Uint32(header[16:]))
			if size > maxPayload || size+walHeader+crcSize > end-at {
				continue
			}
			body = resize(body, int(size)+crcSize)
			if _, err := f.ReadAt(body, at+walHeader); err != nil {
				return false, err
			}
			if validCRC(header[:], body) {
				return true, nil
			}
		}
		start += int64(len(window) - len(walMagic) + 1)
	}
	return false, nil
}

func resize(buf []byte, size int) []byte {
	if size > cap(buf) {
		return make([]byte, size)
	}
	return buf[:size]
}
