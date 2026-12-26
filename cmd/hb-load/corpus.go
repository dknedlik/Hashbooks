package main

import (
	"bufio"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"math"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"time"
)

var corpusMagic = [4]byte{'H', 'B', 'L', 'C'}

const (
	corpusVersion uint32 = 1

	corpusMetaFlagHasL2Queries uint32 = 1 << 0
	corpusMetaFlagCookieSecure uint32 = 1 << 1

	corpusBufSize = 64 << 10

	// Sanity bounds enforced during ReadCorpus so truncated or corrupted files
	// fail cleanly instead of attempting huge allocations.
	maxCorpusUsers       uint32 = 10_000_000
	maxCorpusArenaBytes  uint32 = 512 << 20
	maxCorpusUserWorkIDs uint32 = 200_000_000
	maxCorpusCatalogPool uint32 = 10_000_000
	maxCorpusStringBytes uint32 = 64 << 10
)

// UserBucket classifies a seeded user according to the 5-bucket power-law
// library distribution plus cold 1-book stubs (docs/load-test-plan.md §1.3).
type UserBucket uint8

const (
	BucketDormant UserBucket = iota
	BucketCasual
	BucketAvid
	BucketPower
	BucketWhale
	BucketStub
)

func (b UserBucket) String() string {
	switch b {
	case BucketDormant:
		return "dormant"
	case BucketCasual:
		return "casual"
	case BucketAvid:
		return "avid"
	case BucketPower:
		return "power"
	case BucketWhale:
		return "whale"
	case BucketStub:
		return "stub"
	default:
		return "unknown"
	}
}

// UserFlags stores compact per-user capability bits.
type UserFlags uint8

const (
	UserFlagHasSession UserFlags = 1 << iota
	UserFlagHasPassword
	UserFlagHasMCPToken
)

// CorpusMeta records the seed parameters embedded in load-corpus.bin.
type CorpusMeta struct {
	Seed            uint64
	CreatedUnix     int64
	ActiveUsers     uint32
	ColdStubUsers   uint32
	HasL2Queries    bool
	CookieSecure    bool
	DefaultPassword string
}

// CanaryAccount holds the credentials checked by hb-load run before starting
// any load stage (GET /settings must return 200 containing Handle).
type CanaryAccount struct {
	UserID       uint32
	Handle       string
	SessionToken string
	CSRFSecret   [32]byte
	AccessToken  string
	Password     string
}

// CatalogWork pairs an L1 WorkID with an optional matching EditionID.
type CatalogWork struct {
	WorkID    uint32
	EditionID uint32
}

// UserRecord is a pointer-free (GC noscan) per-user entry referencing flat
// backing arenas on Corpus. Keeping zero pointers inside []UserRecord lets
// 100k–1M users live in RAM with near-zero GC scan overhead.
type UserRecord struct {
	ID         uint32
	Bucket     UserBucket
	Flags      UserFlags
	HandleLen  uint16
	HandleOff  uint32
	SessionOff uint32
	SessionLen uint16
	MCPLen     uint16
	MCPOff     uint32
	PassOff    uint32
	PassLen    uint16
	WorksLen   uint16
	WorksOff   uint32
	CSRFSecret [32]byte
}

// CorpusUserInput is the ergonomic input type accepted by Corpus.AddUser.
type CorpusUserInput struct {
	ID           uint32
	Handle       string
	Bucket       UserBucket
	SessionToken string
	CSRFSecret   [32]byte
	HasPassword  bool
	Password     string // optional override; if empty and HasPassword, CorpusMeta.DefaultPassword applies
	MCPToken     string
	WorkIDs      []uint32
}

// Corpus holds everything hb-load run needs to drive code-accurate traffic
// without shipping the full HashBooks database.
type Corpus struct {
	Meta   CorpusMeta
	Canary CanaryAccount

	Users []UserRecord

	// Flat byte/uint32 arenas backing UserRecord offsets. While building, the
	// []byte arenas accumulate data; Freeze (called automatically by
	// ReadCorpus) converts them into immutable string arenas so accessors are
	// zero-allocation with only 4 pointers total for the GC to trace.
	handles      []byte
	handlesStr   string
	sessions     []byte
	sessionsStr  string
	mcpTokens    []byte
	mcpTokensStr string
	passwords    []byte
	passwordsStr string
	userWorkIDs  []uint32

	// Precomputed indices into Users for O(1) cohort sampling (noscan slices).
	ActiveIndices []uint32 // Bucket != BucketStub && UserFlagHasSession
	AuthIndices   []uint32 // UserFlagHasPassword
	MCPIndices    []uint32 // UserFlagHasMCPToken

	// Catalog pools for /add, L1/L2 search, and /covers/{sha256}.jpg.
	// L2ISBNs entries are verified absent from L1 (FindEditionByISBN) and
	// resolvable in L2 (LookupISBN13); callers separating read-only lookups
	// from promotions can partition by index parity.
	PopularWorks []CatalogWork
	L1Queries    []string
	L2Queries    []string
	L2ISBNs      []string
	CoverKeys    [][32]byte
}

// SessionCookieName returns the exact HashBooks session cookie name matching
// Meta.CookieSecure ("__Host-sid" for HTTPS, "sid" for -insecure-http).
func (c *Corpus) SessionCookieName() string {
	if c.Meta.CookieSecure {
		return "__Host-sid"
	}
	return "sid"
}

// AddUser appends a user record into the corpus's flat backing arenas and
// updates cohort index slices, returning the new user's index in c.Users.
func (c *Corpus) AddUser(in CorpusUserInput) (int, error) {
	if len(in.Handle) > math.MaxUint16 {
		return -1, fmt.Errorf("corpus: handle too long (%d bytes)", len(in.Handle))
	}
	if len(in.SessionToken) > math.MaxUint16 {
		return -1, fmt.Errorf("corpus: session token too long (%d bytes)", len(in.SessionToken))
	}
	if len(in.MCPToken) > math.MaxUint16 {
		return -1, fmt.Errorf("corpus: MCP token too long (%d bytes)", len(in.MCPToken))
	}
	if len(in.Password) > math.MaxUint16 {
		return -1, fmt.Errorf("corpus: password too long (%d bytes)", len(in.Password))
	}
	if len(in.WorkIDs) > math.MaxUint16 {
		return -1, fmt.Errorf("corpus: user work list too long (%d items)", len(in.WorkIDs))
	}
	if in.Bucket > BucketStub {
		return -1, fmt.Errorf("corpus: invalid user bucket %d", in.Bucket)
	}

	c.unfreeze()

	handleOff, err := appendArena(&c.handles, in.Handle)
	if err != nil {
		return -1, fmt.Errorf("corpus: handles arena: %w", err)
	}
	sessionOff, err := appendArena(&c.sessions, in.SessionToken)
	if err != nil {
		return -1, fmt.Errorf("corpus: sessions arena: %w", err)
	}
	mcpOff, err := appendArena(&c.mcpTokens, in.MCPToken)
	if err != nil {
		return -1, fmt.Errorf("corpus: mcp tokens arena: %w", err)
	}
	passOff, err := appendArena(&c.passwords, in.Password)
	if err != nil {
		return -1, fmt.Errorf("corpus: passwords arena: %w", err)
	}
	if uint64(len(c.userWorkIDs))+uint64(len(in.WorkIDs)) > math.MaxUint32 {
		return -1, errors.New("corpus: user work IDs arena overflow")
	}
	worksOff := uint32(len(c.userWorkIDs))
	c.userWorkIDs = append(c.userWorkIDs, in.WorkIDs...)

	var flags UserFlags
	if len(in.SessionToken) > 0 {
		flags |= UserFlagHasSession
	}
	if in.HasPassword || len(in.Password) > 0 {
		flags |= UserFlagHasPassword
	}
	if len(in.MCPToken) > 0 {
		flags |= UserFlagHasMCPToken
	}

	idx := len(c.Users)
	rec := UserRecord{
		ID:         in.ID,
		Bucket:     in.Bucket,
		Flags:      flags,
		HandleOff:  handleOff,
		HandleLen:  uint16(len(in.Handle)),
		SessionOff: sessionOff,
		SessionLen: uint16(len(in.SessionToken)),
		MCPOff:     mcpOff,
		MCPLen:     uint16(len(in.MCPToken)),
		PassOff:    passOff,
		PassLen:    uint16(len(in.Password)),
		WorksOff:   worksOff,
		WorksLen:   uint16(len(in.WorkIDs)),
		CSRFSecret: in.CSRFSecret,
	}
	c.Users = append(c.Users, rec)
	c.indexUser(uint32(idx), rec)
	return idx, nil
}

// Freeze converts mutable []byte arenas into immutable string arenas so
// UserHandle, UserSessionToken, UserMCPToken, and UserPassword perform zero
// allocations during load execution.
func (c *Corpus) Freeze() {
	if len(c.handles) > 0 {
		c.handlesStr = string(c.handles)
		c.handles = nil
	}
	if len(c.sessions) > 0 {
		c.sessionsStr = string(c.sessions)
		c.sessions = nil
	}
	if len(c.mcpTokens) > 0 {
		c.mcpTokensStr = string(c.mcpTokens)
		c.mcpTokens = nil
	}
	if len(c.passwords) > 0 {
		c.passwordsStr = string(c.passwords)
		c.passwords = nil
	}
}

func (c *Corpus) unfreeze() {
	if len(c.handlesStr) > 0 {
		c.handles = append(c.handles[:0], c.handlesStr...)
		c.handlesStr = ""
	}
	if len(c.sessionsStr) > 0 {
		c.sessions = append(c.sessions[:0], c.sessionsStr...)
		c.sessionsStr = ""
	}
	if len(c.mcpTokensStr) > 0 {
		c.mcpTokens = append(c.mcpTokens[:0], c.mcpTokensStr...)
		c.mcpTokensStr = ""
	}
	if len(c.passwordsStr) > 0 {
		c.passwords = append(c.passwords[:0], c.passwordsStr...)
		c.passwordsStr = ""
	}
}

func (c *Corpus) rebuildIndices() {
	c.ActiveIndices = c.ActiveIndices[:0]
	c.AuthIndices = c.AuthIndices[:0]
	c.MCPIndices = c.MCPIndices[:0]
	for i, u := range c.Users {
		c.indexUser(uint32(i), u)
	}
}

func (c *Corpus) indexUser(idx uint32, u UserRecord) {
	if u.Bucket != BucketStub && u.Flags&UserFlagHasSession != 0 {
		c.ActiveIndices = append(c.ActiveIndices, idx)
	}
	if u.Flags&UserFlagHasPassword != 0 {
		c.AuthIndices = append(c.AuthIndices, idx)
	}
	if u.Flags&UserFlagHasMCPToken != 0 {
		c.MCPIndices = append(c.MCPIndices, idx)
	}
}

// UserCount returns the total number of user records in the corpus.
func (c *Corpus) UserCount() int { return len(c.Users) }

// UserHandle returns the handle for user idx (zero allocations after Freeze).
func (c *Corpus) UserHandle(idx int) string {
	u := c.Users[idx]
	return sliceArena(c.handlesStr, c.handles, u.HandleOff, u.HandleLen)
}

// UserSessionToken returns the raw session cookie value for user idx
// (zero allocations after Freeze).
func (c *Corpus) UserSessionToken(idx int) string {
	u := c.Users[idx]
	return sliceArena(c.sessionsStr, c.sessions, u.SessionOff, u.SessionLen)
}

// UserCSRFSecret returns the 32-byte CSRF secret for user idx's session.
func (c *Corpus) UserCSRFSecret(idx int) [32]byte {
	return c.Users[idx].CSRFSecret
}

// UserMCPToken returns the raw hb_... MCP bearer token for user idx, or "" if
// none was seeded (zero allocations after Freeze).
func (c *Corpus) UserMCPToken(idx int) string {
	u := c.Users[idx]
	return sliceArena(c.mcpTokensStr, c.mcpTokens, u.MCPOff, u.MCPLen)
}

// UserPassword returns the login password for user idx. If the user has
// UserFlagHasPassword set without an explicit per-user override,
// c.Meta.DefaultPassword is returned.
func (c *Corpus) UserPassword(idx int) string {
	u := c.Users[idx]
	if u.PassLen > 0 {
		return sliceArena(c.passwordsStr, c.passwords, u.PassOff, u.PassLen)
	}
	if u.Flags&UserFlagHasPassword != 0 {
		return c.Meta.DefaultPassword
	}
	return ""
}

// UserWorkIDs returns a read-only subslice of sampled owned WorkIDs for user
// idx (zero allocations).
func (c *Corpus) UserWorkIDs(idx int) []uint32 {
	u := c.Users[idx]
	if u.WorksLen == 0 {
		return nil
	}
	start := uint64(u.WorksOff)
	end := start + uint64(u.WorksLen)
	return c.userWorkIDs[start:end]
}

// CoverPath returns the request path "/covers/<64-hex>.jpg" for cover idx.
func (c *Corpus) CoverPath(idx int) string {
	var buf [len("/covers/") + 64 + len(".jpg")]byte
	copy(buf[:], "/covers/")
	hex.Encode(buf[len("/covers/"):len("/covers/")+64], c.CoverKeys[idx][:])
	copy(buf[len("/covers/")+64:], ".jpg")
	return string(buf[:])
}

func appendArena(arena *[]byte, s string) (uint32, error) {
	if len(s) == 0 {
		return 0, nil
	}
	if uint64(len(*arena))+uint64(len(s)) > math.MaxUint32 {
		return 0, errors.New("arena exceeds 4 GiB")
	}
	off := uint32(len(*arena))
	*arena = append(*arena, s...)
	return off, nil
}

func sliceArena(frozen string, raw []byte, off uint32, length uint16) string {
	if length == 0 {
		return ""
	}
	start := uint64(off)
	end := start + uint64(length)
	if len(frozen) > 0 {
		return frozen[start:end]
	}
	return string(raw[start:end])
}

func arenaLen(frozen string, raw []byte) int {
	if len(frozen) > 0 {
		return len(frozen)
	}
	return len(raw)
}

// SaveCorpus writes c to path atomically via a mode-0600 temporary sibling file.
func SaveCorpus(path string, c *Corpus) error {
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".hb-load-corpus-*.tmp")
	if err != nil {
		return fmt.Errorf("corpus: create temp in %s: %w", dir, err)
	}
	tmp := f.Name()
	cleanup := func() { _ = os.Remove(tmp) }
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		cleanup()
		return fmt.Errorf("corpus: chmod %s: %w", tmp, err)
	}
	writeErr := WriteCorpus(f, c)
	syncErr := f.Sync()
	closeErr := f.Close()
	if err := errors.Join(writeErr, syncErr, closeErr); err != nil {
		cleanup()
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		cleanup()
		return fmt.Errorf("corpus: rename %s -> %s: %w", tmp, path, err)
	}
	return nil
}

// LoadCorpus opens path and decodes a verified load-corpus.bin file.
func LoadCorpus(path string) (*Corpus, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("corpus: open %s: %w", path, err)
	}
	defer func() { _ = f.Close() }()
	return ReadCorpus(f)
}

// WriteCorpus encodes c in the versioned, little-endian, CRC32-verified
// load-corpus.bin binary format using buffered writes.
func WriteCorpus(w io.Writer, c *Corpus) error {
	if c == nil {
		return errors.New("corpus: cannot write nil corpus")
	}
	bw := bufio.NewWriterSize(w, corpusBufSize)
	hasher := crc32.NewIEEE()
	cw := &corpusWriter{w: io.MultiWriter(bw, hasher)}

	// Magic & version.
	cw.writeBytes(corpusMagic[:])
	cw.writeUint32(corpusVersion)

	// Metadata.
	cw.writeUint64(c.Meta.Seed)
	cw.writeInt64(c.Meta.CreatedUnix)
	cw.writeUint32(c.Meta.ActiveUsers)
	cw.writeUint32(c.Meta.ColdStubUsers)
	var metaFlags uint32
	if c.Meta.HasL2Queries {
		metaFlags |= corpusMetaFlagHasL2Queries
	}
	if c.Meta.CookieSecure {
		metaFlags |= corpusMetaFlagCookieSecure
	}
	cw.writeUint32(metaFlags)
	cw.writeString(c.Meta.DefaultPassword)

	// Canary credentials.
	cw.writeUint32(c.Canary.UserID)
	cw.writeString(c.Canary.Handle)
	cw.writeString(c.Canary.SessionToken)
	cw.writeBytes(c.Canary.CSRFSecret[:])
	cw.writeString(c.Canary.AccessToken)
	cw.writeString(c.Canary.Password)

	// User count & flat arenas.
	if len(c.Users) > int(maxCorpusUsers) {
		return fmt.Errorf("corpus: user count %d exceeds limit %d", len(c.Users), maxCorpusUsers)
	}
	cw.writeUint32(uint32(len(c.Users)))
	cw.writeArena(c.handlesStr, c.handles)
	cw.writeArena(c.sessionsStr, c.sessions)
	cw.writeArena(c.mcpTokensStr, c.mcpTokens)
	cw.writeArena(c.passwordsStr, c.passwords)

	if len(c.userWorkIDs) > int(maxCorpusUserWorkIDs) {
		return fmt.Errorf("corpus: user work IDs count %d exceeds limit %d", len(c.userWorkIDs), maxCorpusUserWorkIDs)
	}
	cw.writeUint32(uint32(len(c.userWorkIDs)))
	for _, wid := range c.userWorkIDs {
		cw.writeUint32(wid)
	}

	// Compact user records (CSRFSecret omitted on disk when UserFlagHasSession is unset).
	var recBuf [36]byte
	for _, u := range c.Users {
		binary.LittleEndian.PutUint32(recBuf[0:4], u.ID)
		recBuf[4] = byte(u.Bucket)
		recBuf[5] = byte(u.Flags)
		binary.LittleEndian.PutUint32(recBuf[6:10], u.HandleOff)
		binary.LittleEndian.PutUint16(recBuf[10:12], u.HandleLen)
		binary.LittleEndian.PutUint32(recBuf[12:16], u.SessionOff)
		binary.LittleEndian.PutUint16(recBuf[16:18], u.SessionLen)
		binary.LittleEndian.PutUint32(recBuf[18:22], u.MCPOff)
		binary.LittleEndian.PutUint16(recBuf[22:24], u.MCPLen)
		binary.LittleEndian.PutUint32(recBuf[24:28], u.PassOff)
		binary.LittleEndian.PutUint16(recBuf[28:30], u.PassLen)
		binary.LittleEndian.PutUint32(recBuf[30:34], u.WorksOff)
		binary.LittleEndian.PutUint16(recBuf[34:36], u.WorksLen)
		cw.writeBytes(recBuf[:])
		if u.Flags&UserFlagHasSession != 0 {
			cw.writeBytes(u.CSRFSecret[:])
		}
	}

	// Catalog pools.
	if len(c.PopularWorks) > int(maxCorpusCatalogPool) ||
		len(c.L1Queries) > int(maxCorpusCatalogPool) ||
		len(c.L2Queries) > int(maxCorpusCatalogPool) ||
		len(c.L2ISBNs) > int(maxCorpusCatalogPool) ||
		len(c.CoverKeys) > int(maxCorpusCatalogPool) {
		return fmt.Errorf("corpus: catalog pool exceeds limit %d", maxCorpusCatalogPool)
	}
	cw.writeUint32(uint32(len(c.PopularWorks)))
	for _, pw := range c.PopularWorks {
		cw.writeUint32(pw.WorkID)
		cw.writeUint32(pw.EditionID)
	}
	cw.writeStringSlice(c.L1Queries)
	cw.writeStringSlice(c.L2Queries)
	cw.writeStringSlice(c.L2ISBNs)

	cw.writeUint32(uint32(len(c.CoverKeys)))
	for i := range c.CoverKeys {
		cw.writeBytes(c.CoverKeys[i][:])
	}

	if cw.err != nil {
		return fmt.Errorf("corpus: write: %w", cw.err)
	}

	// Trailing CRC32 IEEE checksum (written directly to bw, not hashed).
	var crcBuf [4]byte
	binary.LittleEndian.PutUint32(crcBuf[:], hasher.Sum32())
	if _, err := bw.Write(crcBuf[:]); err != nil {
		return fmt.Errorf("corpus: write checksum: %w", err)
	}
	if err := bw.Flush(); err != nil {
		return fmt.Errorf("corpus: flush: %w", err)
	}
	return nil
}

// ReadCorpus decodes and verifies a load-corpus.bin stream.
func ReadCorpus(r io.Reader) (*Corpus, error) {
	br := bufio.NewReaderSize(r, corpusBufSize)
	hasher := crc32.NewIEEE()
	cr := &corpusReader{r: io.TeeReader(br, hasher)}

	var magic [4]byte
	cr.readFull(magic[:])
	if cr.err != nil {
		return nil, fmt.Errorf("corpus: read magic: %w", cr.err)
	}
	if magic != corpusMagic {
		return nil, fmt.Errorf("corpus: bad magic %q (expected %q)", magic[:], corpusMagic[:])
	}

	ver := cr.readUint32()
	if cr.err != nil {
		return nil, fmt.Errorf("corpus: read version: %w", cr.err)
	}
	if ver != corpusVersion {
		return nil, fmt.Errorf("corpus: unsupported version %d (expected %d)", ver, corpusVersion)
	}

	c := &Corpus{}
	c.Meta.Seed = cr.readUint64()
	c.Meta.CreatedUnix = cr.readInt64()
	c.Meta.ActiveUsers = cr.readUint32()
	c.Meta.ColdStubUsers = cr.readUint32()
	metaFlags := cr.readUint32()
	c.Meta.HasL2Queries = metaFlags&corpusMetaFlagHasL2Queries != 0
	c.Meta.CookieSecure = metaFlags&corpusMetaFlagCookieSecure != 0
	c.Meta.DefaultPassword = cr.readString(maxCorpusStringBytes)

	c.Canary.UserID = cr.readUint32()
	c.Canary.Handle = cr.readString(maxCorpusStringBytes)
	c.Canary.SessionToken = cr.readString(maxCorpusStringBytes)
	cr.readFull(c.Canary.CSRFSecret[:])
	c.Canary.AccessToken = cr.readString(maxCorpusStringBytes)
	c.Canary.Password = cr.readString(maxCorpusStringBytes)

	if cr.err != nil {
		return nil, fmt.Errorf("corpus: read header: %w", cr.err)
	}

	numUsers := cr.readUint32()
	if cr.err != nil {
		return nil, fmt.Errorf("corpus: read user count: %w", cr.err)
	}
	if numUsers > maxCorpusUsers {
		return nil, fmt.Errorf("corpus: user count %d exceeds limit %d", numUsers, maxCorpusUsers)
	}

	c.handlesStr = cr.readString(maxCorpusArenaBytes)
	c.sessionsStr = cr.readString(maxCorpusArenaBytes)
	c.mcpTokensStr = cr.readString(maxCorpusArenaBytes)
	c.passwordsStr = cr.readString(maxCorpusArenaBytes)
	if cr.err != nil {
		return nil, fmt.Errorf("corpus: read user arenas: %w", cr.err)
	}

	numUserWorks := cr.readUint32()
	if cr.err != nil {
		return nil, fmt.Errorf("corpus: read user work count: %w", cr.err)
	}
	if numUserWorks > maxCorpusUserWorkIDs {
		return nil, fmt.Errorf("corpus: user work IDs count %d exceeds limit %d", numUserWorks, maxCorpusUserWorkIDs)
	}
	if numUserWorks > 0 {
		c.userWorkIDs = make([]uint32, numUserWorks)
		for i := range c.userWorkIDs {
			c.userWorkIDs[i] = cr.readUint32()
		}
		if cr.err != nil {
			return nil, fmt.Errorf("corpus: read user work IDs: %w", cr.err)
		}
	}

	if numUsers > 0 {
		c.Users = make([]UserRecord, numUsers)
		var recBuf [36]byte
		hLen := uint64(len(c.handlesStr))
		sLen := uint64(len(c.sessionsStr))
		mLen := uint64(len(c.mcpTokensStr))
		pLen := uint64(len(c.passwordsStr))
		wLen := uint64(len(c.userWorkIDs))

		for i := range c.Users {
			cr.readFull(recBuf[:])
			if cr.err != nil {
				return nil, fmt.Errorf("corpus: read user %d: %w", i, cr.err)
			}
			u := UserRecord{
				ID:         binary.LittleEndian.Uint32(recBuf[0:4]),
				Bucket:     UserBucket(recBuf[4]),
				Flags:      UserFlags(recBuf[5]),
				HandleOff:  binary.LittleEndian.Uint32(recBuf[6:10]),
				HandleLen:  binary.LittleEndian.Uint16(recBuf[10:12]),
				SessionOff: binary.LittleEndian.Uint32(recBuf[12:16]),
				SessionLen: binary.LittleEndian.Uint16(recBuf[16:18]),
				MCPOff:     binary.LittleEndian.Uint32(recBuf[18:22]),
				MCPLen:     binary.LittleEndian.Uint16(recBuf[22:24]),
				PassOff:    binary.LittleEndian.Uint32(recBuf[24:28]),
				PassLen:    binary.LittleEndian.Uint16(recBuf[28:30]),
				WorksOff:   binary.LittleEndian.Uint32(recBuf[30:34]),
				WorksLen:   binary.LittleEndian.Uint16(recBuf[34:36]),
			}
			if u.Bucket > BucketStub {
				return nil, fmt.Errorf("corpus: user %d has invalid bucket %d", i, u.Bucket)
			}
			if !inBounds(u.HandleOff, u.HandleLen, hLen) {
				return nil, fmt.Errorf("corpus: user %d handle slice out of bounds", i)
			}
			if !inBounds(u.SessionOff, u.SessionLen, sLen) {
				return nil, fmt.Errorf("corpus: user %d session slice out of bounds", i)
			}
			if !inBounds(u.MCPOff, u.MCPLen, mLen) {
				return nil, fmt.Errorf("corpus: user %d MCP token slice out of bounds", i)
			}
			if !inBounds(u.PassOff, u.PassLen, pLen) {
				return nil, fmt.Errorf("corpus: user %d password slice out of bounds", i)
			}
			if !inBounds(u.WorksOff, u.WorksLen, wLen) {
				return nil, fmt.Errorf("corpus: user %d work IDs slice out of bounds", i)
			}
			if u.Flags&UserFlagHasSession != 0 {
				cr.readFull(u.CSRFSecret[:])
				if cr.err != nil {
					return nil, fmt.Errorf("corpus: read user %d CSRF secret: %w", i, cr.err)
				}
			}
			c.Users[i] = u
		}
	}

	// Catalog pools.
	numPopular := cr.readUint32()
	if cr.err != nil {
		return nil, fmt.Errorf("corpus: read popular works count: %w", cr.err)
	}
	if numPopular > maxCorpusCatalogPool {
		return nil, fmt.Errorf("corpus: popular works count %d exceeds limit %d", numPopular, maxCorpusCatalogPool)
	}
	if numPopular > 0 {
		c.PopularWorks = make([]CatalogWork, numPopular)
		for i := range c.PopularWorks {
			c.PopularWorks[i] = CatalogWork{
				WorkID:    cr.readUint32(),
				EditionID: cr.readUint32(),
			}
		}
	}

	c.L1Queries = cr.readStringSlice(maxCorpusCatalogPool, maxCorpusStringBytes)
	c.L2Queries = cr.readStringSlice(maxCorpusCatalogPool, maxCorpusStringBytes)
	c.L2ISBNs = cr.readStringSlice(maxCorpusCatalogPool, maxCorpusStringBytes)

	numCovers := cr.readUint32()
	if cr.err != nil {
		return nil, fmt.Errorf("corpus: read cover keys count: %w", cr.err)
	}
	if numCovers > maxCorpusCatalogPool {
		return nil, fmt.Errorf("corpus: cover keys count %d exceeds limit %d", numCovers, maxCorpusCatalogPool)
	}
	if numCovers > 0 {
		c.CoverKeys = make([][32]byte, numCovers)
		for i := range c.CoverKeys {
			cr.readFull(c.CoverKeys[i][:])
		}
	}
	if cr.err != nil {
		return nil, fmt.Errorf("corpus: read catalog pools: %w", cr.err)
	}

	// Verify trailing CRC32 directly from br (outside the TeeReader).
	computedCRC := hasher.Sum32()
	var crcBuf [4]byte
	if _, err := io.ReadFull(br, crcBuf[:]); err != nil {
		return nil, fmt.Errorf("corpus: read checksum: %w", err)
	}
	storedCRC := binary.LittleEndian.Uint32(crcBuf[:])
	if storedCRC != computedCRC {
		return nil, fmt.Errorf("corpus: checksum mismatch (stored 0x%08x != computed 0x%08x)", storedCRC, computedCRC)
	}
	var extra [1]byte
	if n, err := br.Read(extra[:]); n > 0 || (err != nil && !errors.Is(err, io.EOF)) {
		if err != nil && !errors.Is(err, io.EOF) {
			return nil, fmt.Errorf("corpus: trailing read error: %w", err)
		}
		return nil, errors.New("corpus: unexpected trailing bytes after checksum")
	}

	c.rebuildIndices()
	return c, nil
}

func inBounds(off uint32, length uint16, limit uint64) bool {
	if length == 0 {
		return true
	}
	return uint64(off)+uint64(length) <= limit
}

type corpusWriter struct {
	w   io.Writer
	buf [8]byte
	err error
}

func (cw *corpusWriter) writeBytes(p []byte) {
	if cw.err != nil || len(p) == 0 {
		return
	}
	_, cw.err = cw.w.Write(p)
}

func (cw *corpusWriter) writeUint32(v uint32) {
	if cw.err != nil {
		return
	}
	binary.LittleEndian.PutUint32(cw.buf[:4], v)
	_, cw.err = cw.w.Write(cw.buf[:4])
}

func (cw *corpusWriter) writeUint64(v uint64) {
	if cw.err != nil {
		return
	}
	binary.LittleEndian.PutUint64(cw.buf[:8], v)
	_, cw.err = cw.w.Write(cw.buf[:8])
}

func (cw *corpusWriter) writeInt64(v int64) {
	cw.writeUint64(uint64(v))
}

func (cw *corpusWriter) writeString(s string) {
	if cw.err != nil {
		return
	}
	if len(s) > int(maxCorpusStringBytes) {
		cw.err = fmt.Errorf("string length %d exceeds limit %d", len(s), maxCorpusStringBytes)
		return
	}
	cw.writeUint32(uint32(len(s)))
	if len(s) > 0 && cw.err == nil {
		_, cw.err = io.WriteString(cw.w, s)
	}
}

func (cw *corpusWriter) writeArena(frozen string, raw []byte) {
	if cw.err != nil {
		return
	}
	n := arenaLen(frozen, raw)
	if uint64(n) > uint64(maxCorpusArenaBytes) {
		cw.err = fmt.Errorf("arena size %d exceeds limit %d", n, maxCorpusArenaBytes)
		return
	}
	cw.writeUint32(uint32(n))
	if n == 0 || cw.err != nil {
		return
	}
	if len(frozen) > 0 {
		_, cw.err = io.WriteString(cw.w, frozen)
		return
	}
	_, cw.err = cw.w.Write(raw)
}

func (cw *corpusWriter) writeStringSlice(ss []string) {
	if cw.err != nil {
		return
	}
	cw.writeUint32(uint32(len(ss)))
	for _, s := range ss {
		cw.writeString(s)
	}
}

type corpusReader struct {
	r   io.Reader
	buf [8]byte
	err error
}

func (cr *corpusReader) readFull(p []byte) {
	if cr.err != nil || len(p) == 0 {
		return
	}
	_, cr.err = io.ReadFull(cr.r, p)
}

func (cr *corpusReader) readUint32() uint32 {
	if cr.err != nil {
		return 0
	}
	_, cr.err = io.ReadFull(cr.r, cr.buf[:4])
	if cr.err != nil {
		return 0
	}
	return binary.LittleEndian.Uint32(cr.buf[:4])
}

func (cr *corpusReader) readUint64() uint64 {
	if cr.err != nil {
		return 0
	}
	_, cr.err = io.ReadFull(cr.r, cr.buf[:8])
	if cr.err != nil {
		return 0
	}
	return binary.LittleEndian.Uint64(cr.buf[:8])
}

func (cr *corpusReader) readInt64() int64 {
	return int64(cr.readUint64())
}

func (cr *corpusReader) readString(maxLen uint32) string {
	n := cr.readUint32()
	if cr.err != nil || n == 0 {
		return ""
	}
	if n > maxLen {
		cr.err = fmt.Errorf("string length %d exceeds limit %d", n, maxLen)
		return ""
	}
	b := make([]byte, n)
	cr.readFull(b)
	if cr.err != nil {
		return ""
	}
	return string(b)
}

func (cr *corpusReader) readStringSlice(maxCount, maxStrLen uint32) []string {
	n := cr.readUint32()
	if cr.err != nil || n == 0 {
		return nil
	}
	if n > maxCount {
		cr.err = fmt.Errorf("string slice count %d exceeds limit %d", n, maxCount)
		return nil
	}
	out := make([]string, n)
	for i := range out {
		out[i] = cr.readString(maxStrLen)
	}
	if cr.err != nil {
		return nil
	}
	return out
}

// ---------------------------------------------------------------------------
// Deterministic Samplers & RFC 2544 IP Mapping
// ---------------------------------------------------------------------------

// ZipfSampler draws discrete indices in [0, N) with exact Zipf probability
// proportional to (i + 1)^(-s) for ANY s > 0 — including s = 0.8, which
// math/rand/v2.Zipf does not support (it requires s > 1).
//
// Precomputing the normalized CDF once makes Next O(log N) with zero
// allocations.
type ZipfSampler struct {
	s   float64
	cdf []float64
}

// NewZipfSampler builds an exact discrete Zipf sampler over n items with
// exponent s > 0.
func NewZipfSampler(n int, s float64) (*ZipfSampler, error) {
	if n <= 0 {
		return nil, fmt.Errorf("zipf: n must be > 0, got %d", n)
	}
	if s <= 0 || math.IsNaN(s) || math.IsInf(s, 0) {
		return nil, fmt.Errorf("zipf: exponent s must be finite and > 0, got %v", s)
	}
	cdf := make([]float64, n)
	var total float64
	for i := range n {
		total += math.Pow(float64(i+1), -s)
		cdf[i] = total
	}
	invTotal := 1.0 / total
	for i := range n {
		cdf[i] *= invTotal
	}
	cdf[n-1] = 1.0
	return &ZipfSampler{s: s, cdf: cdf}, nil
}

// Len returns the domain size N of the sampler.
func (z *ZipfSampler) Len() int { return len(z.cdf) }

// Exponent returns the Zipf skew parameter s.
func (z *ZipfSampler) Exponent() float64 { return z.s }

// Next returns a Zipf-distributed index in [0, N) using rng (zero allocations).
func (z *ZipfSampler) Next(rng *rand.Rand) int {
	u := rng.Float64()
	lo, hi := 0, len(z.cdf)-1
	for lo < hi {
		mid := int(uint(lo+hi) >> 1)
		if z.cdf[mid] <= u {
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	return lo
}

// TopShare returns the exact theoretical probability mass concentrated in the
// top fraction (e.g. 0.10 for top 10%) of ranked items.
func (z *ZipfSampler) TopShare(fraction float64) float64 {
	if len(z.cdf) == 0 || fraction <= 0 || math.IsNaN(fraction) {
		return 0
	}
	if fraction >= 1 {
		return 1
	}
	k := int(math.Round(fraction * float64(len(z.cdf))))
	if k < 1 {
		k = 1
	}
	if k >= len(z.cdf) {
		return 1
	}
	return z.cdf[k-1]
}

// Top10PercentShare returns the theoretical share of traffic generated by the
// top 10% of active users (for s=0.8 over 5k–50k DAU, ~0.56–0.59).
func (z *ZipfSampler) Top10PercentShare() float64 {
	return z.TopShare(0.10)
}

const (
	// DefaultThinkMedian is the calibrated consumer reading-tracker median
	// think time between requests in an active session (~6s).
	DefaultThinkMedian = 6 * time.Second
	// DefaultThinkSigma shapes the lognormal spread across [3s, 20s].
	DefaultThinkSigma = 0.5
	// DefaultThinkMin is the default lower clamp for think time.
	DefaultThinkMin = 3 * time.Second
	// DefaultThinkMax is the default upper clamp for think time.
	DefaultThinkMax = 20 * time.Second
	// MinPerUserInterval enforces the <= 1 req / 2s per-user ceiling.
	MinPerUserInterval = 2 * time.Second
)

// LognormalThinkSampler draws clamped lognormal think times (zero allocations).
type LognormalThinkSampler struct {
	mu  float64
	sig float64
	min time.Duration
	max time.Duration
}

// NewDefaultThinkSampler returns a lognormal sampler with median 6s, sigma 0.5,
// clamped to [3s, 20s].
func NewDefaultThinkSampler() *LognormalThinkSampler {
	s, err := NewLognormalThinkSampler(DefaultThinkMedian, DefaultThinkSigma, DefaultThinkMin, DefaultThinkMax)
	if err != nil {
		panic(err)
	}
	return s
}

// NewLognormalThinkSampler builds a lognormal think-time sampler with the given
// median, log-space standard deviation sigma, and [minD, maxD] clamp.
func NewLognormalThinkSampler(median time.Duration, sigma float64, minD, maxD time.Duration) (*LognormalThinkSampler, error) {
	if median <= 0 {
		return nil, fmt.Errorf("think: median must be > 0, got %v", median)
	}
	if sigma < 0 || math.IsNaN(sigma) || math.IsInf(sigma, 0) {
		return nil, fmt.Errorf("think: sigma must be finite and >= 0, got %v", sigma)
	}
	if minD < 0 || maxD < minD {
		return nil, fmt.Errorf("think: invalid clamp range [%v, %v]", minD, maxD)
	}
	return &LognormalThinkSampler{
		mu:  math.Log(median.Seconds()),
		sig: sigma,
		min: minD,
		max: maxD,
	}, nil
}

// Next draws a clamped lognormal think duration (zero allocations).
func (s *LognormalThinkSampler) Next(rng *rand.Rand) time.Duration {
	secs := math.Exp(s.mu + s.sig*rng.NormFloat64())
	if math.IsNaN(secs) || secs <= 0 {
		return s.min
	}
	ns := secs * float64(time.Second)
	if math.IsInf(ns, 1) || ns >= float64(s.max) {
		return s.max
	}
	d := time.Duration(ns)
	if d < s.min {
		return s.min
	}
	if d > s.max {
		return s.max
	}
	return d
}

// NextAfter draws a think duration and ensures the gap between consecutive
// requests by the same user (reqElapsed + wait) is at least MinPerUserInterval
// (<= 1 req / 2s per user).
func (s *LognormalThinkSampler) NextAfter(rng *rand.Rand, reqElapsed time.Duration) time.Duration {
	return EnforcePerUserCap(s.Next(rng), reqElapsed, MinPerUserInterval)
}

// EnforcePerUserCap returns the wait duration needed after a request that took
// reqElapsed so consecutive requests from the same user are spaced by at least
// minInterval.
func EnforcePerUserCap(think, reqElapsed, minInterval time.Duration) time.Duration {
	if think < 0 {
		think = 0
	}
	if reqElapsed < 0 {
		reqElapsed = 0
	}
	if minInterval <= 0 {
		return think
	}
	if need := minInterval - reqElapsed; need > think {
		return need
	}
	return think
}

// ExpInterval returns an exponentially distributed inter-arrival duration for
// fixed-epoch Poisson arrivals (t += Exp(ratePerSec)), given a uniform sample
// u in [0, 1). Uses -math.Log1p(-u) so u == 0 produces 0 (never +Inf) and
// maintains precision near 0.
func ExpInterval(ratePerSec float64, u float64) time.Duration {
	if ratePerSec <= 0 || math.IsNaN(ratePerSec) || math.IsInf(ratePerSec, 0) {
		return 0
	}
	if u <= 0 || math.IsNaN(u) {
		return 0
	}
	if u >= 1 {
		u = math.Nextafter(1.0, 0.0)
	}
	secs := -math.Log1p(-u) / ratePerSec
	ns := secs * float64(time.Second)
	if math.IsInf(ns, 1) || ns >= float64(math.MaxInt64) {
		return time.Duration(math.MaxInt64)
	}
	return time.Duration(ns)
}

// NextExpInterval draws an exponentially distributed inter-arrival duration
// from rng (zero allocations).
func NextExpInterval(ratePerSec float64, rng *rand.Rand) time.Duration {
	return ExpInterval(ratePerSec, rng.Float64())
}

// RFC2544UsableCount is the number of usable host addresses in 198.18.0.0/15
// (198.18.0.1 through 198.19.255.254, excluding .0.0 and .255.255).
const RFC2544UsableCount uint32 = 131_070

// RFC2544IP maps index deterministically into the RFC 2544 benchmarking block
// 198.18.0.0/15 (198.18.0.1 .. 198.19.255.254), wrapping modulo
// RFC2544UsableCount.
func RFC2544IP(index uint32) string {
	host := (index % RFC2544UsableCount) + 1
	o2 := 18 + int(host>>16)
	o3 := int((host >> 8) & 0xff)
	o4 := int(host & 0xff)

	var buf [16]byte
	b := append(buf[:0], "198."...)
	b = strconv.AppendInt(b, int64(o2), 10)
	b = append(b, '.')
	b = strconv.AppendInt(b, int64(o3), 10)
	b = append(b, '.')
	b = strconv.AppendInt(b, int64(o4), 10)
	return string(b)
}
