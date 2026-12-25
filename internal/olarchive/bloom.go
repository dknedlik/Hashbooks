package olarchive

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"hash/crc32"
	"io"
	"math/bits"
	"os"
)

const (
	isbnBloomBlockWords = 8                       // 8 × uint64 = 512 bits = 1 CPU cache line
	isbnBloomBlockBytes = isbnBloomBlockWords * 8 // 64 bytes
	isbnBloomBitsPerKey = 10                      // ~10 bits/ISBN -> ~1% FP rate
)

// isbnBloom is a cache-line-friendly 512-bit blocked Bloom filter backed by a
// pointer-free []uint64 slice (noscan to Go's GC).
type isbnBloom struct {
	numBlocks uint64
	words     []uint64
}

func splitMix64(x uint64) uint64 {
	x += 0x9e3779b97f4a7c15
	x = (x ^ (x >> 30)) * 0xbf58476d1ce4e5b9
	x = (x ^ (x >> 27)) * 0x94d049bb133111eb
	return x ^ (x >> 31)
}

func newISBNBloom(count uint64) isbnBloom {
	if count == 0 {
		return isbnBloom{}
	}
	totalBits := count * isbnBloomBitsPerKey
	numBlocks := (totalBits + isbnBloomBlockWords*64 - 1) / (isbnBloomBlockWords * 64)
	if numBlocks == 0 {
		numBlocks = 1
	}
	return isbnBloom{
		numBlocks: numBlocks,
		words:     make([]uint64, numBlocks*isbnBloomBlockWords),
	}
}

func (f *isbnBloom) add(key uint64) {
	h1 := splitMix64(key)
	block, _ := bits.Mul64(h1, f.numBlocks)
	base := block * isbnBloomBlockWords
	w := f.words[base : base+isbnBloomBlockWords]
	h2 := splitMix64(h1)
	w[0] |= 1 << (h2 & 63)
	w[1] |= 1 << ((h2 >> 6) & 63)
	w[2] |= 1 << ((h2 >> 12) & 63)
	w[3] |= 1 << ((h2 >> 18) & 63)
	w[4] |= 1 << ((h2 >> 24) & 63)
	w[5] |= 1 << ((h2 >> 30) & 63)
	w[6] |= 1 << ((h2 >> 36) & 63)
	w[7] |= 1 << ((h2 >> 42) & 63)
}

// mayContain returns false only when key is definitely absent (0 false negatives).
// When the filter is empty/disabled, it always returns true.
func (f *isbnBloom) mayContain(key uint64) bool {
	if f.numBlocks == 0 {
		return true
	}
	h1 := splitMix64(key)
	block, _ := bits.Mul64(h1, f.numBlocks)
	base := block * isbnBloomBlockWords
	w := f.words[base : base+isbnBloomBlockWords]
	h2 := splitMix64(h1)
	m := (w[0] >> (h2 & 63)) &
		(w[1] >> ((h2 >> 6) & 63)) &
		(w[2] >> ((h2 >> 12) & 63)) &
		(w[3] >> ((h2 >> 18) & 63)) &
		(w[4] >> ((h2 >> 24) & 63)) &
		(w[5] >> ((h2 >> 30) & 63)) &
		(w[6] >> ((h2 >> 36) & 63)) &
		(w[7] >> ((h2 >> 42) & 63))
	return m&1 != 0
}

func loadISBNBloom(f *os.File, mapped []byte, sec SectionDesc) (isbnBloom, error) {
	if sec.Length == 0 {
		return isbnBloom{}, nil
	}
	if sec.Length%isbnBloomBlockBytes != 0 {
		return isbnBloom{}, fmt.Errorf("%w: ISBNFilter length %d not multiple of %d", ErrCorrupt, sec.Length, isbnBloomBlockBytes)
	}
	numWords := sec.Length / 8
	words := make([]uint64, numWords)

	if mapped != nil {
		raw := mapped[sec.Offset : sec.Offset+sec.Length]
		gotCRC := crc32.ChecksumIEEE(raw)
		if gotCRC != sec.CRC32 {
			return isbnBloom{}, fmt.Errorf("%w: ISBNFilter CRC mismatch (got %08x, want %08x)", ErrCorrupt, gotCRC, sec.CRC32)
		}
		for i := range numWords {
			words[i] = binary.LittleEndian.Uint64(raw[i*8 : i*8+8])
		}
		return isbnBloom{
			numBlocks: sec.Length / isbnBloomBlockBytes,
			words:     words,
		}, nil
	}

	const bufBytes = 256 * 1024
	br := bufio.NewReaderSize(io.NewSectionReader(f, int64(sec.Offset), int64(sec.Length)), bufBytes)
	crc := crc32.NewIEEE()
	var block [isbnBloomBlockBytes]byte
	wi := uint64(0)
	numBlocks := sec.Length / isbnBloomBlockBytes
	for range numBlocks {
		if _, err := io.ReadFull(br, block[:]); err != nil {
			return isbnBloom{}, fmt.Errorf("%w: read ISBNFilter: %v", ErrCorrupt, err)
		}
		_, _ = crc.Write(block[:])
		for j := range isbnBloomBlockWords {
			words[wi] = binary.LittleEndian.Uint64(block[j*8 : j*8+8])
			wi++
		}
	}
	if gotCRC := crc.Sum32(); gotCRC != sec.CRC32 {
		return isbnBloom{}, fmt.Errorf("%w: ISBNFilter CRC mismatch (got %08x, want %08x)", ErrCorrupt, gotCRC, sec.CRC32)
	}
	return isbnBloom{
		numBlocks: numBlocks,
		words:     words,
	}, nil
}

func verifyISBNFilter(f *os.File, h Header) error {
	sec := h.ISBNFilter
	if sec.Length == 0 {
		if h.ISBNCount != 0 {
			return fmt.Errorf("%w: empty ISBNFilter with nonzero ISBNCount %d", ErrCorrupt, h.ISBNCount)
		}
		return nil
	}
	if sec.Length%isbnBloomBlockBytes != 0 {
		return fmt.Errorf("%w: ISBNFilter length %d not multiple of %d", ErrCorrupt, sec.Length, isbnBloomBlockBytes)
	}
	const bufBytes = 256 * 1024
	br := bufio.NewReaderSize(io.NewSectionReader(f, int64(sec.Offset), int64(sec.Length)), bufBytes)
	crc := crc32.NewIEEE()
	var buf [64 * 1024]byte
	rem := sec.Length
	for rem > 0 {
		n := uint64(len(buf))
		if n > rem {
			n = rem
		}
		if _, err := io.ReadFull(br, buf[:n]); err != nil {
			return fmt.Errorf("%w: read ISBNFilter: %v", ErrCorrupt, err)
		}
		_, _ = crc.Write(buf[:n])
		rem -= n
	}
	if got := crc.Sum32(); got != sec.CRC32 {
		return fmt.Errorf("%w: ISBNFilter section CRC mismatch (got %08x, want %08x)", ErrCorrupt, got, sec.CRC32)
	}
	return nil
}
