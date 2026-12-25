package olarchive

import (
	"bufio"
	"container/heap"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"slices"
)

const (
	sortIOBufBytes    = 64 * 1024
	maxOpenMergeFiles = 64
)

// extSorter performs a bounded-memory external merge-sort using temporary run files.
// When the total item count fits within chunkSize, no temporary files are created.
type extSorter[T any] struct {
	tempDir   string
	prefix    string
	chunkSize int
	cmp       func(a, b T) int
	encode    func(dst []byte, v T) []byte
	decode    func(src []byte) (T, error)

	buf     []T
	runs    []string
	scratch []byte
}

func newExtSorter[T any](
	tempDir, prefix string,
	chunkSize int,
	cmp func(a, b T) int,
	encode func(dst []byte, v T) []byte,
	decode func(src []byte) (T, error),
) *extSorter[T] {
	if chunkSize <= 0 {
		chunkSize = DefaultSortChunkEntries
	}
	return &extSorter[T]{
		tempDir:   tempDir,
		prefix:    prefix,
		chunkSize: chunkSize,
		cmp:       cmp,
		encode:    encode,
		decode:    decode,
	}
}

func (s *extSorter[T]) add(v T) error {
	s.buf = append(s.buf, v)
	if len(s.buf) >= s.chunkSize {
		return s.spill()
	}
	return nil
}

func (s *extSorter[T]) spill() error {
	if len(s.buf) == 0 {
		return nil
	}
	slices.SortFunc(s.buf, s.cmp)
	f, err := os.CreateTemp(s.tempDir, s.prefix+"-*.run")
	if err != nil {
		return err
	}
	name := f.Name()
	bw := bufio.NewWriterSize(f, sortIOBufBytes)
	var lenBuf [binary.MaxVarintLen64]byte
	for _, item := range s.buf {
		s.scratch = s.encode(s.scratch[:0], item)
		n := binary.PutUvarint(lenBuf[:], uint64(len(s.scratch)))
		if _, err := bw.Write(lenBuf[:n]); err != nil {
			_ = f.Close()
			_ = os.Remove(name)
			return err
		}
		if _, err := bw.Write(s.scratch); err != nil {
			_ = f.Close()
			_ = os.Remove(name)
			return err
		}
	}
	if err := bw.Flush(); err != nil {
		_ = f.Close()
		_ = os.Remove(name)
		return err
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return err
	}
	s.runs = append(s.runs, name)
	clear(s.buf)
	s.buf = s.buf[:0]
	return nil
}

func (s *extSorter[T]) cleanup() {
	for _, p := range s.runs {
		_ = os.Remove(p)
	}
	s.runs = nil
	s.buf = nil
}

// iterate yields all items in sorted order and cleans up temporary run files on return.
func (s *extSorter[T]) iterate(yield func(T) error) error {
	defer s.cleanup()

	if len(s.runs) == 0 {
		slices.SortFunc(s.buf, s.cmp)
		for _, item := range s.buf {
			if err := yield(item); err != nil {
				return err
			}
		}
		return nil
	}
	if len(s.buf) > 0 {
		if err := s.spill(); err != nil {
			return err
		}
	}

	// Reduce fan-in in passes so we never exceed maxOpenMergeFiles simultaneously.
	for len(s.runs) > maxOpenMergeFiles {
		batch := s.runs[:maxOpenMergeFiles]
		rest := s.runs[maxOpenMergeFiles:]
		mergedPath, err := s.mergeBatchToFile(batch)
		for _, p := range batch {
			_ = os.Remove(p)
		}
		if err != nil {
			if mergedPath != "" {
				_ = os.Remove(mergedPath)
			}
			return err
		}
		s.runs = append(rest, mergedPath)
	}

	return s.mergeRuns(s.runs, yield)
}

func (s *extSorter[T]) mergeBatchToFile(paths []string) (string, error) {
	f, err := os.CreateTemp(s.tempDir, s.prefix+"-m-*.run")
	if err != nil {
		return "", err
	}
	name := f.Name()
	bw := bufio.NewWriterSize(f, sortIOBufBytes)
	var lenBuf [binary.MaxVarintLen64]byte
	var recBuf []byte
	err = s.mergeRuns(paths, func(item T) error {
		recBuf = s.encode(recBuf[:0], item)
		n := binary.PutUvarint(lenBuf[:], uint64(len(recBuf)))
		if _, werr := bw.Write(lenBuf[:n]); werr != nil {
			return werr
		}
		_, werr := bw.Write(recBuf)
		return werr
	})
	if err != nil {
		_ = f.Close()
		return name, err
	}
	if err := bw.Flush(); err != nil {
		_ = f.Close()
		return name, err
	}
	if err := f.Close(); err != nil {
		return name, err
	}
	return name, nil
}

type runReader[T any] struct {
	f      *os.File
	br     *bufio.Reader
	buf    []byte
	cur    T
	decode func([]byte) (T, error)
}

func (r *runReader[T]) next() (bool, error) {
	n, err := binary.ReadUvarint(r.br)
	if err == io.EOF {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if cap(r.buf) < int(n) {
		r.buf = make([]byte, n)
	} else {
		r.buf = r.buf[:n]
	}
	if _, err := io.ReadFull(r.br, r.buf); err != nil {
		return false, err
	}
	v, err := r.decode(r.buf)
	if err != nil {
		return false, err
	}
	r.cur = v
	return true, nil
}

type mergeItem[T any] struct {
	rr *runReader[T]
}

type mergeHeap[T any] struct {
	items []mergeItem[T]
	cmp   func(a, b T) int
}

func (h mergeHeap[T]) Len() int           { return len(h.items) }
func (h mergeHeap[T]) Less(i, j int) bool { return h.cmp(h.items[i].rr.cur, h.items[j].rr.cur) < 0 }
func (h mergeHeap[T]) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *mergeHeap[T]) Push(x any)        { h.items = append(h.items, x.(mergeItem[T])) }
func (h *mergeHeap[T]) Pop() any {
	n := len(h.items)
	v := h.items[n-1]
	h.items = h.items[:n-1]
	return v
}

func (s *extSorter[T]) mergeRuns(paths []string, yield func(T) error) error {
	readers := make([]*runReader[T], 0, len(paths))
	defer func() {
		for _, r := range readers {
			_ = r.f.Close()
		}
	}()

	h := &mergeHeap[T]{cmp: s.cmp}
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			return fmt.Errorf("olarchive: open sort run: %w", err)
		}
		rr := &runReader[T]{
			f:      f,
			br:     bufio.NewReaderSize(f, sortIOBufBytes),
			decode: s.decode,
		}
		readers = append(readers, rr)
		ok, err := rr.next()
		if err != nil {
			return err
		}
		if ok {
			h.items = append(h.items, mergeItem[T]{rr: rr})
		}
	}
	heap.Init(h)

	for h.Len() > 0 {
		top := h.items[0]
		if err := yield(top.rr.cur); err != nil {
			return err
		}
		ok, err := top.rr.next()
		if err != nil {
			return err
		}
		if ok {
			heap.Fix(h, 0)
		} else {
			heap.Pop(h)
		}
	}
	return nil
}
