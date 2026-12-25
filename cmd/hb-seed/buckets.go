package main

import (
	"bufio"
	"cmp"
	"container/heap"
	"encoding/binary"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"hashbooks/internal/olarchive"
)

const (
	defaultBucketWorkSpan uint64 = 64_000_000
	bucketIOBufBytes             = 64 * 1024
	maxEditionsPerWork           = 2000
)

func bucketForWork(olWorkNum uint32, numBuckets int, workSpan uint64) int {
	if numBuckets <= 1 {
		return 0
	}
	if workSpan == 0 {
		workSpan = defaultBucketWorkSpan
	}
	span := (workSpan + uint64(numBuckets-1) - 1) / uint64(numBuckets-1)
	if span == 0 {
		return 0
	}
	b := int(uint64(olWorkNum) / span)
	if b >= numBuckets {
		return numBuckets - 1
	}
	return b
}

type bucketWriters struct {
	files []*os.File
	bws   []*bufio.Writer
	paths []string
}

func openBucketWriters(dir, prefix string, numBuckets int) (*bucketWriters, error) {
	bw := &bucketWriters{
		files: make([]*os.File, numBuckets),
		bws:   make([]*bufio.Writer, numBuckets),
		paths: make([]string, numBuckets),
	}
	for i := range numBuckets {
		path := filepath.Join(dir, fmt.Sprintf("%s_bucket_%03d.tmp", prefix, i))
		f, err := os.Create(path)
		if err != nil {
			_ = bw.close()
			return nil, err
		}
		bw.files[i] = f
		bw.bws[i] = bufio.NewWriterSize(f, bucketIOBufBytes)
		bw.paths[i] = path
	}
	return bw, nil
}

func (bw *bucketWriters) writeFramed(bucket int, payload []byte) error {
	var lenBuf [4]byte
	binary.LittleEndian.PutUint32(lenBuf[:], uint32(len(payload)))
	if _, err := bw.bws[bucket].Write(lenBuf[:]); err != nil {
		return err
	}
	_, err := bw.bws[bucket].Write(payload)
	return err
}

func (bw *bucketWriters) close() error {
	var firstErr error
	for i := range bw.files {
		if bw.bws[i] != nil {
			if err := bw.bws[i].Flush(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		if bw.files[i] != nil {
			if err := bw.files[i].Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

func appendStr(dst []byte, s string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(s)))
	return append(dst, s...)
}

func readStr(src []byte) (string, []byte, error) {
	n, read := binary.Uvarint(src)
	if read <= 0 || n > uint64(len(src)-read) {
		return "", nil, fmt.Errorf("corrupt bucket string")
	}
	end := read + int(n)
	return string(src[read:end]), src[end:], nil
}

func appendStrSlice(dst []byte, list []string) []byte {
	dst = binary.AppendUvarint(dst, uint64(len(list)))
	for _, s := range list {
		dst = appendStr(dst, s)
	}
	return dst
}

func readStrSlice(src []byte) ([]string, []byte, error) {
	cnt, read := binary.Uvarint(src)
	if read <= 0 {
		return nil, nil, fmt.Errorf("corrupt bucket string slice count")
	}
	src = src[read:]
	if cnt == 0 {
		return nil, src, nil
	}
	out := make([]string, cnt)
	for i := range out {
		s, rest, err := readStr(src)
		if err != nil {
			return nil, nil, err
		}
		out[i] = s
		src = rest
	}
	return out, src, nil
}

func encodeTempWork(dst []byte, tw tempWork) []byte {
	r := tw.rec
	var hdr [18]byte
	binary.LittleEndian.PutUint32(hdr[0:4], r.OLWorkNum)
	binary.LittleEndian.PutUint32(hdr[4:8], tw.rev)
	binary.LittleEndian.PutUint16(hdr[8:10], uint16(r.FirstPublishYear))
	binary.LittleEndian.PutUint32(hdr[10:14], r.CoverID)
	binary.LittleEndian.PutUint32(hdr[14:18], 0) // reserved
	dst = append(dst[:0], hdr[:]...)
	dst = appendStr(dst, r.Title)
	dst = appendStr(dst, r.Subtitle)
	dst = appendStrSlice(dst, r.Authors)
	dst = appendStr(dst, r.SeriesName)
	dst = appendStr(dst, r.Description)
	dst = appendStrSlice(dst, r.Subjects)
	return dst
}

func decodeTempWork(src []byte) (tempWork, error) {
	if len(src) < 18 {
		return tempWork{}, fmt.Errorf("truncated temp work record")
	}
	tw := tempWork{
		rev: binary.LittleEndian.Uint32(src[4:8]),
		rec: olarchive.WorkRecord{
			OLWorkNum:        binary.LittleEndian.Uint32(src[0:4]),
			FirstPublishYear: int16(binary.LittleEndian.Uint16(src[8:10])),
			CoverID:          binary.LittleEndian.Uint32(src[10:14]),
		},
	}
	rest := src[18:]
	var err error
	if tw.rec.Title, rest, err = readStr(rest); err != nil {
		return tempWork{}, err
	}
	if tw.rec.Subtitle, rest, err = readStr(rest); err != nil {
		return tempWork{}, err
	}
	if tw.rec.Authors, rest, err = readStrSlice(rest); err != nil {
		return tempWork{}, err
	}
	if tw.rec.SeriesName, rest, err = readStr(rest); err != nil {
		return tempWork{}, err
	}
	if tw.rec.Description, rest, err = readStr(rest); err != nil {
		return tempWork{}, err
	}
	if tw.rec.Subjects, rest, err = readStrSlice(rest); err != nil {
		return tempWork{}, err
	}
	if len(rest) != 0 {
		return tempWork{}, fmt.Errorf("trailing bytes in temp work record")
	}
	return tw, nil
}

func encodeTempEdition(dst []byte, te tempEdition) []byte {
	ed := te.rec
	var hdr [28]byte
	binary.LittleEndian.PutUint32(hdr[0:4], te.olWorkNum)
	binary.LittleEndian.PutUint32(hdr[4:8], ed.OLEditionNum)
	binary.LittleEndian.PutUint64(hdr[8:16], ed.ISBN13)
	binary.LittleEndian.PutUint32(hdr[16:20], ed.Pages)
	binary.LittleEndian.PutUint32(hdr[20:24], ed.CoverID)
	binary.LittleEndian.PutUint16(hdr[24:26], uint16(ed.PublishYear))
	hdr[26] = ed.Format
	if ed.Abridged {
		hdr[27] = 1
	}
	dst = append(dst[:0], hdr[:]...)
	dst = appendStr(dst, ed.Title)
	dst = appendStr(dst, ed.ISBN10)
	dst = appendStr(dst, ed.Publisher)
	dst = appendStr(dst, ed.Language)
	dst = binary.AppendUvarint(dst, uint64(len(ed.Contributors)))
	for _, c := range ed.Contributors {
		dst = appendStr(dst, c.Name)
		dst = appendStr(dst, c.Role)
	}
	return dst
}

func decodeTempEdition(src []byte) (tempEdition, error) {
	if len(src) < 28 {
		return tempEdition{}, fmt.Errorf("truncated temp edition record")
	}
	te := tempEdition{
		olWorkNum: binary.LittleEndian.Uint32(src[0:4]),
		rec: olarchive.EditionRecord{
			OLEditionNum: binary.LittleEndian.Uint32(src[4:8]),
			ISBN13:       binary.LittleEndian.Uint64(src[8:16]),
			Pages:        binary.LittleEndian.Uint32(src[16:20]),
			CoverID:      binary.LittleEndian.Uint32(src[20:24]),
			PublishYear:  int16(binary.LittleEndian.Uint16(src[24:26])),
			Format:       src[26],
			Abridged:     src[27] != 0,
		},
	}
	rest := src[28:]
	var err error
	if te.rec.Title, rest, err = readStr(rest); err != nil {
		return tempEdition{}, err
	}
	if te.rec.ISBN10, rest, err = readStr(rest); err != nil {
		return tempEdition{}, err
	}
	if te.rec.Publisher, rest, err = readStr(rest); err != nil {
		return tempEdition{}, err
	}
	if te.rec.Language, rest, err = readStr(rest); err != nil {
		return tempEdition{}, err
	}
	cnt, read := binary.Uvarint(rest)
	if read <= 0 {
		return tempEdition{}, fmt.Errorf("corrupt contributor count")
	}
	rest = rest[read:]
	if cnt > 0 {
		te.rec.Contributors = make([]olarchive.Contributor, cnt)
		for i := range te.rec.Contributors {
			if te.rec.Contributors[i].Name, rest, err = readStr(rest); err != nil {
				return tempEdition{}, err
			}
			if te.rec.Contributors[i].Role, rest, err = readStr(rest); err != nil {
				return tempEdition{}, err
			}
		}
	}
	if len(rest) != 0 {
		return tempEdition{}, fmt.Errorf("trailing bytes in temp edition record")
	}
	return te, nil
}

func readBucketFrames(path string, fn func(payload []byte) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	br := bufio.NewReaderSize(f, bucketIOBufBytes)
	var lenBuf [4]byte
	var buf []byte
	for {
		_, err := io.ReadFull(br, lenBuf[:])
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		n := binary.LittleEndian.Uint32(lenBuf[:])
		if cap(buf) < int(n) {
			buf = make([]byte, n)
		} else {
			buf = buf[:n]
		}
		if _, err := io.ReadFull(br, buf); err != nil {
			return err
		}
		if err := fn(buf); err != nil {
			return err
		}
	}
}

// joinAndDedupeWorks sorts works by (OLWorkNum ASC, rev DESC) and keeps only the
// highest-revision entry for each duplicate OLWorkNum.
func sortAndDedupeWorks(works []tempWork) (out []tempWork, dups int) {
	if len(works) == 0 {
		return nil, 0
	}
	slices.SortFunc(works, func(a, b tempWork) int {
		if c := cmp.Compare(a.rec.OLWorkNum, b.rec.OLWorkNum); c != 0 {
			return c
		}
		return cmp.Compare(b.rev, a.rev)
	})
	write := 0
	for i := range works {
		if write > 0 && works[i].rec.OLWorkNum == works[write-1].rec.OLWorkNum {
			dups++
			continue
		}
		works[write] = works[i]
		write++
	}
	return works[:write], dups
}

// l1Candidate represents a candidate work for the hot L1 RAM snapshot.
type l1Candidate struct {
	olWorkNum uint32
	seedPop   uint16
}

// candidateLess orders a min-heap so the WORST candidate sits at index 0:
// lower SeedPopularity is worse; on tie, larger OLWorkNum is worse.
func candidateWorse(a, b l1Candidate) bool {
	if a.seedPop != b.seedPop {
		return a.seedPop < b.seedPop
	}
	return a.olWorkNum > b.olWorkNum
}

type l1MinHeap struct {
	limit int
	items []l1Candidate
}

func (h *l1MinHeap) Len() int           { return len(h.items) }
func (h *l1MinHeap) Less(i, j int) bool { return candidateWorse(h.items[i], h.items[j]) }
func (h *l1MinHeap) Swap(i, j int)      { h.items[i], h.items[j] = h.items[j], h.items[i] }
func (h *l1MinHeap) Push(x any)         { h.items = append(h.items, x.(l1Candidate)) }
func (h *l1MinHeap) Pop() any {
	n := len(h.items)
	v := h.items[n-1]
	h.items = h.items[:n-1]
	return v
}

func (h *l1MinHeap) offer(c l1Candidate) {
	if h.limit <= 0 {
		return
	}
	if len(h.items) < h.limit {
		heap.Push(h, c)
		return
	}
	// Replace root only if c is strictly better than the worst retained candidate.
	if candidateWorse(h.items[0], c) {
		h.items[0] = c
		heap.Fix(h, 0)
	}
}

func (h *l1MinHeap) sortedDesc() []l1Candidate {
	out := slices.Clone(h.items)
	slices.SortFunc(out, func(a, b l1Candidate) int {
		if c := cmp.Compare(b.seedPop, a.seedPop); c != 0 {
			return c
		}
		return cmp.Compare(a.olWorkNum, b.olWorkNum)
	})
	return out
}
