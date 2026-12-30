package store

import (
	"bufio"
	"cmp"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"unicode/utf8"

	"hashbooks/internal/model"
)

const seedIOBufBytes = 256 * 1024

// SeedStats summarizes a completed offline L1 snapshot build.
type SeedStats struct {
	Works         uint32
	Editions      uint32
	WorkMetas     uint32
	ISBNAliases   uint32
	TitleAliases  uint32
	KeyOverrides  uint32
	SnapshotBytes int64
	LSN           uint64
}

// SeedBuilder constructs a standard PZS1 snapshot.bin and empty wal.log offline
// without running incremental search repacks or loading the entire catalog into RAM.
//
// It strictly enforces Bootstrap-only semantics: it refuses to build into a
// directory that already contains snapshot.bin, snapshot.prev.bin, or a
// non-empty wal.log.
//
// Records must be added in phase order: all works first (receiving dense IDs
// 1..N in the exact order added), then all editions (receiving dense IDs 1..M
// referencing valid WorkIDs), then optional sparse WorkMeta records in strictly
// ascending WorkID order.
type SeedBuilder struct {
	dir  string
	lock *os.File
	v2   bool

	worksFile *os.File
	worksBW   *bufio.Writer
	edsFile   *os.File
	edsBW     *bufio.Writer
	metasFile *os.File
	metasBW   *bufio.Writer

	workCount      uint32
	edCount        uint32
	metaCount      uint32
	lastMetaWorkID uint32

	edStarted    bool
	metaStarted  bool
	aliasStarted bool
	closed       bool

	seenWorkKeys     map[string]struct{}
	seenEdIDs        [editionIDCount]map[string]struct{}
	seenCanonISBN13  map[uint64]uint32
	seenISBNAliases  map[uint64]struct{}
	seenOverrideFrom map[string]struct{}
	seenRefWork      []uint64

	// Stage 4 v2 immutable lookup tables (populated only in NewSeedBuilderV2 mode).
	isbnAliases          []isbnAliasEntry
	titleAliasArena      []byte
	titleAliases         []titleAliasEntry
	titleAliasArenaBytes uint64
	keyOverrides         []model.KeyOverride
	aliasChunkLimit      int // Test override; 0 means defaultAliasChunkMaxBytes (2 MiB).

	// Arena bounds mirroring Store.putWork / Store.putEdition checks.
	workTextBytes        uint64
	workAuthorSlots      uint64
	authorTextBytes      uint64
	mergedAliasTextBytes uint64
	mergedAliasCount     uint64
	seenAuthorNames      map[string]struct{} // allocated only if authorTextBytes nears MaxUint32
	editionTextBytes     uint64

	scratch []byte
}

// NewSeedBuilder creates an offline L1 bulk PZS1 v1 snapshot builder targeting dir.
// It refuses to initialize in a directory that already holds snapshot.bin,
// snapshot.prev.bin, users/, or a non-empty wal.log.
func NewSeedBuilder(dir string) (*SeedBuilder, error) {
	return newSeedBuilder(dir, false)
}

// NewSeedBuilderV2 creates an offline L1 bulk PZS1 v2 snapshot builder targeting dir.
// In addition to works, editions, and work metadata, it supports Stage 4 immutable
// lookup tables (AddISBNAlias, AddTitleAlias, AddKeyOverride) serialized as bounded
// chunks / TLV records in a valid PZS1 v2 snapshot.
func NewSeedBuilderV2(dir string) (*SeedBuilder, error) {
	return newSeedBuilder(dir, true)
}

func newSeedBuilder(dir string, v2 bool) (*SeedBuilder, error) {
	if dir == "" {
		return nil, fmt.Errorf("%w: empty seed directory", ErrInvalid)
	}
	if info, err := os.Stat(dir); err == nil && !info.IsDir() {
		return nil, fmt.Errorf("%w: %q is not a directory", ErrInvalid, dir)
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	lock, err := acquireDirLock(dir)
	if err != nil {
		return nil, err
	}
	if err := checkEmptySeedDir(dir); err != nil {
		_ = lock.Close()
		return nil, err
	}

	worksFile, err := os.CreateTemp(dir, ".seed-works-*.tmp")
	if err != nil {
		_ = lock.Close()
		return nil, err
	}
	edsFile, err := os.CreateTemp(dir, ".seed-editions-*.tmp")
	if err != nil {
		_ = worksFile.Close()
		_ = os.Remove(worksFile.Name())
		_ = lock.Close()
		return nil, err
	}
	metasFile, err := os.CreateTemp(dir, ".seed-metas-*.tmp")
	if err != nil {
		_ = worksFile.Close()
		_ = os.Remove(worksFile.Name())
		_ = edsFile.Close()
		_ = os.Remove(edsFile.Name())
		_ = lock.Close()
		return nil, err
	}

	b := &SeedBuilder{
		dir:             dir,
		lock:            lock,
		v2:              v2,
		worksFile:       worksFile,
		worksBW:         bufio.NewWriterSize(worksFile, seedIOBufBytes),
		edsFile:         edsFile,
		edsBW:           bufio.NewWriterSize(edsFile, seedIOBufBytes),
		metasFile:       metasFile,
		metasBW:         bufio.NewWriterSize(metasFile, seedIOBufBytes),
		seenWorkKeys:    make(map[string]struct{}),
		seenCanonISBN13: make(map[uint64]uint32),
	}
	if v2 {
		b.seenISBNAliases = make(map[uint64]struct{})
		b.seenOverrideFrom = make(map[string]struct{})
	}
	for i := range b.seenEdIDs {
		b.seenEdIDs[i] = make(map[string]struct{})
	}
	return b, nil
}

func checkEmptySeedDir(dir string) error {
	info, err := os.Stat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("%w: %q is not a directory", ErrInvalid, dir)
	}
	for _, name := range []string{"snapshot.bin", "snapshot.prev.bin", "users"} {
		path := filepath.Join(dir, name)
		if _, err := os.Lstat(path); err == nil {
			return fmt.Errorf("%w: refusing to seed populated store directory (%s exists in %q)", ErrConflict, name, dir)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	walPath := filepath.Join(dir, "wal.log")
	if fi, err := os.Lstat(walPath); err == nil {
		if fi.Size() > 0 {
			return fmt.Errorf("%w: refusing to seed populated store directory (wal.log is non-empty: %d bytes)", ErrConflict, fi.Size())
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// AddWork validates and stages a work record, assigning the next dense uint32 ID
// starting at 1. All works must be added before any edition or WorkMeta record.
func (b *SeedBuilder) AddWork(w model.Work) (uint32, error) {
	if b.closed {
		return 0, os.ErrClosed
	}
	if b.edStarted || b.metaStarted || b.aliasStarted {
		return 0, fmt.Errorf("%w: works must be added before editions, work metadata, and aliases", ErrInvalid)
	}
	if b.workCount == math.MaxUint32 {
		return 0, fmt.Errorf("%w: work ID space exhausted", ErrInvalid)
	}
	nextID := b.workCount + 1
	if w.ID != 0 && w.ID != nextID {
		return 0, fmt.Errorf("%w: expected work ID 0 or %d, got %d", ErrInvalid, nextID, w.ID)
	}
	w.ID = nextID
	w.Key = model.CanonicalWorkKey(w.Key)
	if w.OwnerUserID != 0 {
		return 0, fmt.Errorf("%w: seeded catalog works must be global (OwnerUserID == 0)", ErrInvalid)
	}
	if err := w.Validate(); err != nil {
		return 0, invalid(err)
	}
	if w.Key != "" {
		if _, dup := b.seenWorkKeys[w.Key]; dup {
			return 0, fmt.Errorf("%w: duplicate work key %q", ErrConflict, w.Key)
		}
	}
	var addedAliasText uint64
	for _, alias := range w.MergedOLKeys {
		if _, dup := b.seenWorkKeys[alias]; dup {
			return 0, fmt.Errorf("%w: duplicate merged work key %q", ErrConflict, alias)
		}
		addedAliasText += uint64(len(alias))
	}

	nextWorkText := b.workTextBytes + uint64(len(w.Key)) + uint64(len(w.Title))
	if nextWorkText > math.MaxUint32 {
		return 0, fmt.Errorf("%w: work text arena exceeds uint32 limit", ErrInvalid)
	}
	nextAliasText := b.mergedAliasTextBytes + addedAliasText
	if nextAliasText > math.MaxUint32 {
		return 0, fmt.Errorf("%w: merged alias text arena exceeds uint32 limit", ErrInvalid)
	}
	nextAliasCount := b.mergedAliasCount + uint64(len(w.MergedOLKeys))
	if nextAliasCount+1 > math.MaxUint32 {
		return 0, fmt.Errorf("%w: merged alias table exceeds uint32 limit", ErrInvalid)
	}
	nextAuthorSlots := b.workAuthorSlots + uint64(authorSpanSize(len(w.Authors)))
	if nextAuthorSlots > math.MaxUint32 {
		return 0, fmt.Errorf("%w: work author slot arena exceeds uint32 limit", ErrInvalid)
	}
	var addedAuthorText uint64
	for _, name := range w.Authors {
		addedAuthorText += uint64(len(name))
	}
	if b.authorTextBytes+addedAuthorText > math.MaxUint32 {
		if b.seenAuthorNames == nil {
			b.seenAuthorNames = make(map[string]struct{})
		}
		var delta uint64
		for _, name := range w.Authors {
			if _, seen := b.seenAuthorNames[name]; !seen {
				delta += uint64(len(name))
			}
		}
		if b.authorTextBytes+delta > math.MaxUint32 {
			return 0, fmt.Errorf("%w: author text arena exceeds uint32 limit", ErrInvalid)
		}
		addedAuthorText = delta
	}

	if err := b.writeRecord(b.worksBW, opWork, &w); err != nil {
		return 0, err
	}
	if w.Key != "" {
		b.seenWorkKeys[w.Key] = struct{}{}
	}
	for _, alias := range w.MergedOLKeys {
		b.seenWorkKeys[alias] = struct{}{}
	}
	if b.seenAuthorNames != nil {
		for _, name := range w.Authors {
			b.seenAuthorNames[name] = struct{}{}
		}
	}
	b.workTextBytes = nextWorkText
	b.mergedAliasTextBytes = nextAliasText
	b.mergedAliasCount = nextAliasCount
	b.workAuthorSlots = nextAuthorSlots
	b.authorTextBytes += addedAuthorText
	b.workCount = nextID
	return nextID, nil
}

// AddEdition validates and stages an edition record, assigning the next dense
// uint32 ID starting at 1. Works must have been added beforehand, and WorkID
// must reference an already-added work.
func (b *SeedBuilder) AddEdition(ed model.Edition) (uint32, error) {
	if b.closed {
		return 0, os.ErrClosed
	}
	if b.metaStarted || b.aliasStarted {
		return 0, fmt.Errorf("%w: editions must be added before work metadata and aliases", ErrInvalid)
	}
	if b.edCount == math.MaxUint32 {
		return 0, fmt.Errorf("%w: edition ID space exhausted", ErrInvalid)
	}
	ed.ISBN13 = model.CleanISBN(ed.ISBN13)
	ed.ISBN10 = model.CleanISBN(ed.ISBN10)

	nextID := b.edCount + 1
	if ed.ID != 0 && ed.ID != nextID {
		return 0, fmt.Errorf("%w: expected edition ID 0 or %d, got %d", ErrInvalid, nextID, ed.ID)
	}
	ed.ID = nextID
	if ed.OwnerUserID != 0 {
		return 0, fmt.Errorf("%w: seeded catalog editions must be global (OwnerUserID == 0)", ErrInvalid)
	}
	if err := ed.Validate(); err != nil {
		return 0, invalid(err)
	}
	if ed.WorkID == 0 || ed.WorkID > b.workCount {
		return 0, fmt.Errorf("%w: edition references unknown work ID %d", ErrNotFound, ed.WorkID)
	}
	if ed.Flags&model.EditionFlagReference != 0 && len(b.seenRefWork) != 0 {
		if b.seenRefWork[ed.WorkID>>6]&(uint64(1)<<(ed.WorkID&63)) != 0 {
			return 0, fmt.Errorf("%w: work %d already has a reference edition", ErrConflict, ed.WorkID)
		}
	}

	values := editionStrings(&ed)
	for i, val := range values[:editionIDCount] {
		if val == "" {
			continue
		}
		if _, dup := b.seenEdIDs[i][val]; dup {
			return 0, fmt.Errorf("%w: duplicate edition %s %q", ErrConflict, editionIDFieldName(i), val)
		}
	}
	var canon13A, canon13B uint64
	var hasCanonA, hasCanonB bool
	if b.v2 {
		if ed.ISBN13 != "" {
			if c, ok := model.CanonicalISBN13Uint64(ed.ISBN13); ok {
				canon13A, hasCanonA = c, true
				if owner, dup := b.seenCanonISBN13[c]; dup && owner != ed.WorkID {
					return 0, fmt.Errorf("%w: edition ISBN13 %q conflicts with work %d", ErrConflict, ed.ISBN13, owner)
				}
			}
		}
		if ed.ISBN10 != "" {
			if c, ok := model.CanonicalISBN13Uint64(ed.ISBN10); ok {
				canon13B, hasCanonB = c, true
				if owner, dup := b.seenCanonISBN13[c]; dup && owner != ed.WorkID {
					return 0, fmt.Errorf("%w: edition ISBN10 %q conflicts with work %d", ErrConflict, ed.ISBN10, owner)
				}
			}
		}
	}
	nextEdText := b.editionTextBytes
	for _, val := range values {
		nextEdText += uint64(len(val))
	}
	if nextEdText > math.MaxUint32 {
		return 0, fmt.Errorf("%w: edition text arena exceeds uint32 limit", ErrInvalid)
	}

	if err := b.writeRecord(b.edsBW, opEdition, &ed); err != nil {
		return 0, err
	}
	if ed.Flags&model.EditionFlagReference != 0 {
		if b.seenRefWork == nil {
			b.seenRefWork = make([]uint64, (uint64(b.workCount)+64)/64)
		}
		b.seenRefWork[ed.WorkID>>6] |= uint64(1) << (ed.WorkID & 63)
	}
	for i, val := range values[:editionIDCount] {
		if val != "" {
			b.seenEdIDs[i][val] = struct{}{}
		}
	}
	if hasCanonA {
		b.seenCanonISBN13[canon13A] = ed.WorkID
	}
	if hasCanonB {
		b.seenCanonISBN13[canon13B] = ed.WorkID
	}
	b.editionTextBytes = nextEdText
	b.edStarted = true
	b.edCount = nextID
	return nextID, nil
}

func editionIDFieldName(field int) string {
	switch field {
	case edISBN13:
		return "ISBN13"
	case edISBN10:
		return "ISBN10"
	case edASIN:
		return "ASIN"
	case edOpenLibrary:
		return "OpenLibraryKey"
	case edGoodreads:
		return "GoodreadsID"
	default:
		return "identifier"
	}
}

// AddWorkMeta validates and stages an optional sparse WorkMeta record.
// Records must be supplied in strictly ascending WorkID order after all works
// and editions have been added.
func (b *SeedBuilder) AddWorkMeta(m model.WorkMeta) error {
	if b.closed {
		return os.ErrClosed
	}
	if err := m.Validate(); err != nil {
		return invalid(err)
	}
	if m.WorkID > b.workCount {
		return fmt.Errorf("%w: work metadata references unknown work ID %d", ErrNotFound, m.WorkID)
	}
	if !emptyClassification(m.Classification) {
		return fmt.Errorf("%w: classification must be empty in WorkMeta", ErrInvalid)
	}
	if !hasWorkMeta(m) {
		return nil
	}
	if m.WorkID <= b.lastMetaWorkID {
		return fmt.Errorf("%w: work metadata WorkID must be strictly ascending (got %d after %d)", ErrInvalid, m.WorkID, b.lastMetaWorkID)
	}
	if err := b.writeRecord(b.metasBW, opWorkMeta, &m); err != nil {
		return err
	}
	b.metaStarted = true
	b.lastMetaWorkID = m.WorkID
	b.metaCount++
	return nil
}

// AddISBNAlias validates and stages an immutable canonical ISBN-13 -> WorkID
// alias (PZS1 v2 only). All works and editions must be added beforehand.
// Enforces ValidISBN13Uint64, existing workID, uniqueness, and unified ISBN
// ownership against any already-added Edition.
func (b *SeedBuilder) AddISBNAlias(isbn13 uint64, workID uint32) error {
	if b.closed {
		return os.ErrClosed
	}
	if !b.v2 {
		return fmt.Errorf("%w: ISBN aliases require NewSeedBuilderV2", ErrInvalid)
	}
	if !model.ValidISBN13Uint64(isbn13) {
		return fmt.Errorf("%w: invalid ISBN-13 %d", ErrInvalid, isbn13)
	}
	if workID == 0 || workID > b.workCount {
		return fmt.Errorf("%w: ISBN alias references unknown work ID %d", ErrNotFound, workID)
	}
	if _, dup := b.seenISBNAliases[isbn13]; dup {
		return fmt.Errorf("%w: duplicate ISBN alias %d", ErrConflict, isbn13)
	}
	if edWorkID, exists := b.seenCanonISBN13[isbn13]; exists && edWorkID != workID {
		return fmt.Errorf("%w: ISBN alias %d for work %d conflicts with concrete edition for work %d", ErrConflict, isbn13, workID, edWorkID)
	}
	b.aliasStarted = true
	b.seenISBNAliases[isbn13] = struct{}{}
	b.isbnAliases = append(b.isbnAliases, isbnAliasEntry{isbn13: isbn13, workID: workID})
	return nil
}

// AddTitleAlias validates and stages an immutable normalized title/author alias
// (PZS1 v2 only). All works and editions must be added beforehand.
func (b *SeedBuilder) AddTitleAlias(normTitle, normAuthor string, workID uint32, kind model.TitleAliasKind) error {
	if b.closed {
		return os.ErrClosed
	}
	if !b.v2 {
		return fmt.Errorf("%w: title aliases require NewSeedBuilderV2", ErrInvalid)
	}
	if workID == 0 || workID > b.workCount {
		return fmt.Errorf("%w: title alias references unknown work ID %d", ErrNotFound, workID)
	}
	if !kind.Valid() {
		return fmt.Errorf("%w: invalid title alias kind %d", ErrInvalid, kind)
	}
	if len(normTitle) == 0 || len(normTitle) > MaxTitleAliasTitleBytes || !utf8.ValidString(normTitle) {
		return fmt.Errorf("%w: invalid normalized title alias", ErrInvalid)
	}
	if len(normAuthor) > MaxTitleAliasAuthorBytes || !utf8.ValidString(normAuthor) {
		return fmt.Errorf("%w: invalid normalized author alias", ErrInvalid)
	}
	nextEntries := uint64(len(b.titleAliases)) + 1
	if len(b.titleAliases) == 0 {
		nextEntries = 2 // sentinel + first entry
	}
	if nextEntries > math.MaxUint32 {
		return fmt.Errorf("%w: title alias table exceeds uint32 limit", ErrInvalid)
	}
	nextArena := b.titleAliasArenaBytes + uint64(len(normTitle)) + uint64(len(normAuthor))
	if nextArena > math.MaxUint32 {
		return fmt.Errorf("%w: title alias arena exceeds uint32 limit", ErrInvalid)
	}
	if len(b.titleAliases) == 0 {
		b.titleAliases = append(b.titleAliases, titleAliasEntry{}) // sentinel at index 0
	}
	titleOff := uint32(len(b.titleAliasArena))
	b.titleAliasArena = append(b.titleAliasArena, normTitle...)
	var authOff uint32
	if len(normAuthor) > 0 {
		authOff = uint32(len(b.titleAliasArena))
		b.titleAliasArena = append(b.titleAliasArena, normAuthor...)
	}
	b.titleAliases = append(b.titleAliases, titleAliasEntry{
		titleOff: titleOff,
		authOff:  authOff,
		workID:   workID,
		titleLen: uint16(len(normTitle)),
		authLen:  uint16(len(normAuthor)),
		kind:     kind,
	})
	b.titleAliasArenaBytes = nextArena
	b.aliasStarted = true
	return nil
}

// AddKeyOverride validates and stages an immutable KeyOverride record (PZS1 v2 only).
// All works and editions must be added beforehand, FromKey must be unique, and
// ToKey must match an added work's canonical or merged key.
func (b *SeedBuilder) AddKeyOverride(ov model.KeyOverride) error {
	if b.closed {
		return os.ErrClosed
	}
	if !b.v2 {
		return fmt.Errorf("%w: key overrides require NewSeedBuilderV2", ErrInvalid)
	}
	if err := ov.Validate(); err != nil {
		return invalid(err)
	}
	if _, ok := b.seenWorkKeys[ov.ToKey]; !ok {
		return fmt.Errorf("%w: key override ToKey %q does not match any added work", ErrNotFound, ov.ToKey)
	}
	if _, dup := b.seenOverrideFrom[ov.FromKey]; dup {
		return fmt.Errorf("%w: duplicate key override FromKey %q", ErrConflict, ov.FromKey)
	}
	if uint64(len(b.keyOverrides)) >= math.MaxUint32 {
		return fmt.Errorf("%w: key override table exceeds uint32 limit", ErrInvalid)
	}
	b.seenOverrideFrom[ov.FromKey] = struct{}{}
	b.keyOverrides = append(b.keyOverrides, ov)
	b.aliasStarted = true
	return nil
}

func (b *SeedBuilder) writeRecord(bw *bufio.Writer, kind byte, value any) error {
	p, err := encode(append(b.scratch[:0], make([]byte, recHeader)...), value)
	if err != nil {
		return err
	}
	payloadLen := len(p) - recHeader
	if payloadLen > maxPayload {
		return fmt.Errorf("%w: record exceeds %d bytes", ErrInvalid, maxPayload)
	}
	b.scratch = p[:0]
	p[0] = kind
	byteOrder.PutUint32(p[1:recHeader], uint32(payloadLen))
	_, err = bw.Write(p)
	return err
}

// Close assembles snapshot.bin atomically from the staged TLV streams, verifies
// its framing/counts/CRC32, ensures an empty wal.log exists, and cleans up all
// temporary files.
func (b *SeedBuilder) Close() (SeedStats, error) {
	if b.closed {
		return SeedStats{}, os.ErrClosed
	}
	b.closed = true
	defer b.cleanupTemps()

	// Release dedup maps before final streaming assembly.
	b.seenWorkKeys = nil
	for i := range b.seenEdIDs {
		b.seenEdIDs[i] = nil
	}
	b.seenCanonISBN13 = nil
	b.seenISBNAliases = nil
	b.seenOverrideFrom = nil
	b.seenRefWork = nil
	b.seenAuthorNames = nil

	if err := checkEmptySeedDir(b.dir); err != nil {
		return SeedStats{}, err
	}
	if err := errors.Join(b.worksBW.Flush(), b.edsBW.Flush(), b.metasBW.Flush()); err != nil {
		return SeedStats{}, err
	}

	lsn := uint64(b.workCount) + uint64(b.edCount) + uint64(b.metaCount)

	snapTmpFile, err := os.CreateTemp(b.dir, ".snapshot-seed-*.tmp")
	if err != nil {
		return SeedStats{}, err
	}
	snapTmp := snapTmpFile.Name()
	published := false
	defer func() {
		if !published {
			_ = os.Remove(snapTmp)
		}
	}()
	if err := snapTmpFile.Chmod(0o600); err != nil {
		_ = snapTmpFile.Close()
		return SeedStats{}, err
	}

	w := snapshotWriter{
		buf: bufio.NewWriterSize(snapTmpFile, seedIOBufBytes),
		sum: crc32.NewIEEE(),
	}
	var header [snapHeader]byte
	copy(header[:], snapMagic)
	if b.v2 {
		byteOrder.PutUint32(header[4:8], snapVersionV2)
	} else {
		byteOrder.PutUint32(header[4:8], snapVersionV1)
	}
	byteOrder.PutUint64(header[8:], lsn)
	w.write(header[:])
	total := counts{b.workCount, b.edCount, 0, 0, 0, 0}
	w.record(recCounts, &total)
	if b.v2 {
		var gseq globalSeqRecord
		w.record(recGlobalSeq, &gseq)
	}
	if w.err != nil {
		_ = snapTmpFile.Close()
		return SeedStats{}, w.err
	}

	for _, src := range []*os.File{b.worksFile, b.edsFile, b.metasFile} {
		if _, err := src.Seek(0, io.SeekStart); err != nil {
			_ = snapTmpFile.Close()
			return SeedStats{}, err
		}
		if _, err := io.Copy(io.MultiWriter(w.buf, w.sum), src); err != nil {
			_ = snapTmpFile.Close()
			return SeedStats{}, err
		}
	}

	var isbnAliasCount, titleAliasCount, keyOverrideCount uint32
	if b.v2 {
		chunkCap := defaultAliasChunkMaxBytes
		if b.aliasChunkLimit > 0 && b.aliasChunkLimit <= defaultAliasChunkMaxBytes {
			chunkCap = b.aliasChunkLimit
		}
		if len(b.isbnAliases) > 0 {
			slices.SortFunc(b.isbnAliases, func(a, c isbnAliasEntry) int {
				return cmp.Compare(a.isbn13, c.isbn13)
			})
			writeISBNAliasChunks(&w, b.isbnAliases, chunkCap)
			isbnAliasCount = uint32(len(b.isbnAliases))
		}
		if len(b.titleAliases) > 1 {
			writeTitleAliasChunks(&w, b.titleAliasArena, b.titleAliases, chunkCap)
			titleAliasCount = uint32(len(b.titleAliases) - 1)
		}
		if len(b.keyOverrides) > 0 {
			writeKeyOverrides(&w, b.keyOverrides)
			keyOverrideCount = uint32(len(b.keyOverrides))
		}
		if w.err != nil {
			_ = snapTmpFile.Close()
			return SeedStats{}, w.err
		}
	}

	trailer := byteOrder.AppendUint32(nil, w.sum.Sum32())
	if _, err := w.buf.Write(trailer); err != nil {
		_ = snapTmpFile.Close()
		return SeedStats{}, err
	}
	if err := w.buf.Flush(); err != nil {
		_ = snapTmpFile.Close()
		return SeedStats{}, err
	}
	if err := finishFile(snapTmpFile, nil); err != nil {
		return SeedStats{}, err
	}

	fi, err := os.Stat(snapTmp)
	if err != nil {
		return SeedStats{}, err
	}
	if b.v2 {
		if _, err := readSnapshotMeta(snapTmp, snapshotReadOpts{checkTLV: true}); err != nil {
			return SeedStats{}, fmt.Errorf("%w: seed v2 snapshot verification: %v", ErrCorrupt, err)
		}
	} else {
		if _, err := readSnapshot(snapTmp, nil); err != nil {
			return SeedStats{}, fmt.Errorf("%w: seed snapshot verification: %v", ErrCorrupt, err)
		}
	}

	walPath := filepath.Join(b.dir, "wal.log")
	if err := ensureEmptyWAL(walPath); err != nil {
		return SeedStats{}, err
	}
	if err := syncDir(b.dir); err != nil {
		return SeedStats{}, err
	}

	snapPath := filepath.Join(b.dir, "snapshot.bin")
	if err := os.Link(snapTmp, snapPath); errors.Is(err, os.ErrExist) {
		return SeedStats{}, fmt.Errorf("%w: snapshot.bin already exists in %q", ErrConflict, b.dir)
	} else if err != nil {
		return SeedStats{}, err
	}
	published = true
	if err := errors.Join(os.Remove(snapTmp), syncDir(b.dir)); err != nil {
		return SeedStats{}, err
	}

	return SeedStats{
		Works:         b.workCount,
		Editions:      b.edCount,
		WorkMetas:     b.metaCount,
		ISBNAliases:   isbnAliasCount,
		TitleAliases:  titleAliasCount,
		KeyOverrides:  keyOverrideCount,
		SnapshotBytes: fi.Size(),
		LSN:           lsn,
	}, nil
}

func ensureEmptyWAL(walPath string) error {
	f, err := os.OpenFile(walPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err == nil {
		return finishFile(f, nil)
	}
	if !errors.Is(err, os.ErrExist) {
		return err
	}
	fi, statErr := os.Lstat(walPath)
	if statErr != nil {
		return statErr
	}
	if fi.Size() > 0 {
		return fmt.Errorf("%w: refusing to seed populated store directory (wal.log is non-empty: %d bytes)", ErrConflict, fi.Size())
	}
	return nil
}

// Abort cancels snapshot construction and deletes all temporary files.
func (b *SeedBuilder) Abort() error {
	if b.closed {
		return nil
	}
	b.closed = true
	b.cleanupTemps()
	return nil
}

func (b *SeedBuilder) cleanupTemps() {
	for _, f := range []*os.File{b.worksFile, b.edsFile, b.metasFile} {
		if f != nil {
			name := f.Name()
			_ = f.Close()
			_ = os.Remove(name)
		}
	}
	b.worksFile, b.edsFile, b.metasFile = nil, nil, nil
	if b.lock != nil {
		_ = b.lock.Close()
		b.lock = nil
	}
}
