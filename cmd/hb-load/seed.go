package main

import (
	"context"
	crand "crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

const (
	stressTestMarkerFile   = ".stress-test-marker"
	defaultSeedPassword    = "hb-load-test-password"
	defaultSeedWorkers     = 128
	defaultSeedMaxRes      = 5000
	defaultCompactWAL      = int64(1 << 30) // ~1 GiB
	defaultSessionTTL      = 30 * 24 * time.Hour
	defaultWorkSampleCap   = 20000
	defaultPopularWorksCap = 2000
	defaultL1QueryCap      = 500
	defaultL2QueryCap      = 1000
	defaultL2ISBNCap       = 1000
	defaultCoverKeyCap     = 5000
	defaultUserWorkCap     = 128
	canaryHandle           = "canary_load"
)

// SeedConfig controls public-API stress-test store seeding and corpus export.
type SeedConfig struct {
	DataDir          string
	BaseSnapshot     string
	ForceOverwrite   bool
	OLArchivePath    string
	CorpusPath       string // defaults to filepath.Join(DataDir, "load-corpus.bin")
	ActiveUsers      int
	ColdStubUsers    int
	Workers          int
	MaxResidentUsers int
	CompactWALBytes  int64
	Seed             uint64
	DefaultPassword  string
	CookieSecure     bool
	PasswordFraction float64 // fraction of active users given a password hash (0 -> 1.0 unless NoPasswords)
	NoPasswords      bool
	SessionTTL       time.Duration
	MaxBooksPerUser  int // optional cap for fast smoke/unit tests; 0 uses full §1.3 distribution
	SkipVerify       bool
	WorkSampleCap    int
	L1QueryCap       int
	L2QueryCap       int
	L2ISBNCap        int
	CoverKeyCap      int
	UserWorkSample   int
	Progress         func(string)
}

// SeedResult summarizes a completed seeding run.
type SeedResult struct {
	CorpusPath         string
	WorksInStore       int64
	PopularWorks       int
	LibraryPoolSize    int
	L1Queries          int
	L2Queries          int
	L2ISBNs            int
	CoverKeys          int
	ActiveUsers        int
	ColdStubUsers      int
	TotalUsers         int
	BucketCounts       [6]int
	MinBooksPerUser    int
	MedianBooksPerUser int
	MaxBooksPerUser    int
	VerifiedLSN        uint64
	Duration           time.Duration
}

type seededUserResult struct {
	in        CorpusUserInput
	bucket    UserBucket
	bookCount int
}

// Seed populates cfg.DataDir using only public internal/store and
// internal/olarchive APIs, verifies the resulting store, and atomically writes
// load-corpus.bin.
func Seed(ctx context.Context, cfg SeedConfig) (*SeedResult, error) {
	start := time.Now()
	cfg, err := normalizeSeedConfig(cfg)
	if err != nil {
		return nil, err
	}
	if err := checkStressMarker(cfg.DataDir); err != nil {
		return nil, err
	}
	if cfg.BaseSnapshot != "" {
		if err := checkCleanStoreDir(cfg.DataDir); err != nil {
			return nil, err
		}
		if err := copyBaseSnapshot(cfg.BaseSnapshot, filepath.Join(cfg.DataDir, "snapshot.bin")); err != nil {
			return nil, err
		}
		reportSeedProgress(cfg, "copied base snapshot to %s", filepath.Join(cfg.DataDir, "snapshot.bin"))
	}

	st, err := store.Open(cfg.DataDir, store.Options{
		DisableSync:      true,
		MaxResidentUsers: cfg.MaxResidentUsers,
	})
	if err != nil {
		return nil, fmt.Errorf("seed: open store %s: %w", cfg.DataDir, err)
	}
	storeClosed := false
	defer func() {
		if !storeClosed {
			_ = st.Close()
		}
	}()

	now := time.Now().UTC().Truncate(time.Second)
	corpus := &Corpus{
		Meta: CorpusMeta{
			Seed:            cfg.Seed,
			CreatedUnix:     now.Unix(),
			ActiveUsers:     uint32(cfg.ActiveUsers),
			ColdStubUsers:   uint32(cfg.ColdStubUsers),
			CookieSecure:    cfg.CookieSecure,
			DefaultPassword: cfg.DefaultPassword,
		},
	}

	worksInStore := st.Stats().Works
	if worksInStore == 0 {
		return nil, fmt.Errorf("seed: store %s has an empty catalog (0 works); provide a populated -base-snapshot or pre-loaded store", cfg.DataDir)
	}

	libPool, err := sampleL1Catalog(st, cfg, corpus)
	if err != nil {
		return nil, err
	}
	if len(libPool) == 0 {
		return nil, fmt.Errorf("seed: store %s yielded 0 usable works from catalog (reported %d)", cfg.DataDir, worksInStore)
	}
	reportSeedProgress(cfg, "sampled L1 catalog: works=%d lib_pool=%d popular=%d l1_queries=%d covers=%d",
		worksInStore, len(libPool), len(corpus.PopularWorks), len(corpus.L1Queries), len(corpus.CoverKeys))

	if cfg.OLArchivePath != "" {
		if err := sampleL2Archive(st, cfg, corpus); err != nil {
			return nil, err
		}
		corpus.Meta.HasL2Queries = len(corpus.L2Queries) > 0 || len(corpus.L2ISBNs) > 0
		reportSeedProgress(cfg, "sampled L2 archive: l2_queries=%d l2_isbns=%d",
			len(corpus.L2Queries), len(corpus.L2ISBNs))
	}

	var pwHash []byte
	if !cfg.NoPasswords {
		pwHash, err = service.HashPassword(cfg.DefaultPassword)
		if err != nil {
			return nil, fmt.Errorf("seed: hash default password: %w", err)
		}
	}

	canary, err := seedCanary(st, cfg, corpus.PopularWorks, pwHash, now)
	if err != nil {
		return nil, err
	}
	corpus.Canary = canary
	reportSeedProgress(cfg, "seeded canary account id=%d handle=%s", canary.UserID, canary.Handle)

	res := &SeedResult{
		CorpusPath:      cfg.CorpusPath,
		WorksInStore:    worksInStore,
		PopularWorks:    len(corpus.PopularWorks),
		LibraryPoolSize: len(libPool),
		L1Queries:       len(corpus.L1Queries),
		L2Queries:       len(corpus.L2Queries),
		L2ISBNs:         len(corpus.L2ISBNs),
		CoverKeys:       len(corpus.CoverKeys),
		ActiveUsers:     cfg.ActiveUsers,
		ColdStubUsers:   cfg.ColdStubUsers,
	}

	workCtx, cancelWork := context.WithCancel(ctx)
	defer cancelWork()

	var (
		compacting atomic.Bool
		compactErr atomic.Pointer[error]
		doneActive atomic.Int64
		doneStubs  atomic.Int64
	)

	recordCompactErr := func(err error) {
		wrapped := fmt.Errorf("seed: periodic compact: %w", err)
		if compactErr.CompareAndSwap(nil, &wrapped) {
			cancelWork()
		}
	}

	maybeCompact := func() {
		if cfg.CompactWALBytes <= 0 || st.WALBytes() < cfg.CompactWALBytes {
			return
		}
		if !compacting.CompareAndSwap(false, true) {
			return
		}
		defer compacting.Store(false)
		if st.WALBytes() < cfg.CompactWALBytes {
			return
		}
		reportSeedProgress(cfg, "compacting WAL (bytes=%d)", st.WALBytes())
		if err := st.Compact(); err != nil {
			reportSeedProgress(cfg, "periodic compact error: %v", err)
			recordCompactErr(err)
		}
	}

	if cfg.ActiveUsers > 0 {
		activeResults := make([]seededUserResult, cfg.ActiveUsers)
		if err := runWorkers(workCtx, cfg.Workers, cfg.ActiveUsers, func(i int) error {
			in, bucket, bookCount, err := seedActiveUser(st, cfg, i, libPool, pwHash, now)
			if err != nil {
				return fmt.Errorf("seed active user %d: %w", i, err)
			}
			activeResults[i] = seededUserResult{
				in:        in,
				bucket:    bucket,
				bookCount: bookCount,
			}
			n := doneActive.Add(1)
			if n%5000 == 0 || int(n) == cfg.ActiveUsers {
				reportSeedProgress(cfg, "active users seeded: %d/%d", n, cfg.ActiveUsers)
			}
			maybeCompact()
			return nil
		}); err != nil {
			if cerr := compactErr.Load(); cerr != nil {
				return nil, *cerr
			}
			return nil, err
		}
		if cerr := compactErr.Load(); cerr != nil {
			return nil, *cerr
		}

		// Deterministically shuffle active user insertion order so Zipf ranks
		// (both in-memory and after SaveCorpus/LoadCorpus rebuildIndices) are
		// independent of library size and worker completion order.
		activeOrder := make([]int, len(activeResults))
		bookCounts := make([]int, len(activeResults))
		for i := range activeResults {
			activeOrder[i] = i
			bookCounts[i] = activeResults[i].bookCount
			res.BucketCounts[activeResults[i].bucket]++
		}
		shuffleRNG := deriveRNG(cfg.Seed, 4, 0)
		shuffleRNG.Shuffle(len(activeOrder), func(i, j int) {
			activeOrder[i], activeOrder[j] = activeOrder[j], activeOrder[i]
		})
		for _, logicalIdx := range activeOrder {
			if _, err := corpus.AddUser(activeResults[logicalIdx].in); err != nil {
				return nil, fmt.Errorf("corpus add active user %d: %w", logicalIdx, err)
			}
		}
		activeResults = nil

		slices.Sort(bookCounts)
		res.MinBooksPerUser = bookCounts[0]
		res.MedianBooksPerUser = bookCounts[len(bookCounts)/2]
		res.MaxBooksPerUser = bookCounts[len(bookCounts)-1]
	}

	if cfg.ColdStubUsers > 0 {
		stubResults := make([]CorpusUserInput, cfg.ColdStubUsers)
		if err := runWorkers(workCtx, cfg.Workers, cfg.ColdStubUsers, func(i int) error {
			in, err := seedStubUser(st, cfg, i, libPool, now)
			if err != nil {
				return fmt.Errorf("seed stub user %d: %w", i, err)
			}
			stubResults[i] = in
			n := doneStubs.Add(1)
			if n%25000 == 0 || int(n) == cfg.ColdStubUsers {
				reportSeedProgress(cfg, "cold stub users seeded: %d/%d", n, cfg.ColdStubUsers)
			}
			maybeCompact()
			return nil
		}); err != nil {
			if cerr := compactErr.Load(); cerr != nil {
				return nil, *cerr
			}
			return nil, err
		}
		if cerr := compactErr.Load(); cerr != nil {
			return nil, *cerr
		}
		for i := range stubResults {
			if _, err := corpus.AddUser(stubResults[i]); err != nil {
				return nil, fmt.Errorf("corpus add stub user %d: %w", i, err)
			}
			res.BucketCounts[BucketStub]++
		}
		stubResults = nil
	}

	reportSeedProgress(cfg, "buckets: dormant=%d casual=%d avid=%d power=%d whale=%d stub=%d",
		res.BucketCounts[BucketDormant],
		res.BucketCounts[BucketCasual],
		res.BucketCounts[BucketAvid],
		res.BucketCounts[BucketPower],
		res.BucketCounts[BucketWhale],
		res.BucketCounts[BucketStub])
	if cfg.ActiveUsers > 0 {
		reportSeedProgress(cfg, "books per active user: min=%d median=%d max=%d",
			res.MinBooksPerUser, res.MedianBooksPerUser, res.MaxBooksPerUser)
	}

	reportSeedProgress(cfg, "running final Compact()")
	if err := st.Compact(); err != nil {
		return nil, fmt.Errorf("seed: final compact: %w", err)
	}

	if err := st.Close(); err != nil {
		storeClosed = true
		return nil, fmt.Errorf("seed: close store: %w", err)
	}
	storeClosed = true

	if !cfg.SkipVerify {
		reportSeedProgress(cfg, "verifying store via store.VerifyBackup")
		lsn, err := store.VerifyBackup(cfg.DataDir)
		if err != nil {
			return nil, fmt.Errorf("seed: verify backup %s: %w", cfg.DataDir, err)
		}
		res.VerifiedLSN = lsn
	}

	corpus.Freeze()
	if err := SaveCorpus(cfg.CorpusPath, corpus); err != nil {
		return nil, fmt.Errorf("seed: save corpus %s: %w", cfg.CorpusPath, err)
	}

	res.TotalUsers = corpus.UserCount()
	res.Duration = time.Since(start)
	reportSeedProgress(cfg, "seed complete in %s: users=%d lsn=%d corpus=%s",
		res.Duration.Round(time.Millisecond), res.TotalUsers, res.VerifiedLSN, res.CorpusPath)
	return res, nil
}

func normalizeSeedConfig(cfg SeedConfig) (SeedConfig, error) {
	if strings.TrimSpace(cfg.DataDir) == "" {
		return cfg, errors.New("seed: DataDir is required")
	}
	if cfg.ActiveUsers < 0 || cfg.ColdStubUsers < 0 {
		return cfg, errors.New("seed: ActiveUsers and ColdStubUsers must be non-negative")
	}
	if cfg.MaxBooksPerUser < 0 {
		return cfg, errors.New("seed: MaxBooksPerUser must be non-negative")
	}
	if cfg.CorpusPath == "" {
		cfg.CorpusPath = filepath.Join(cfg.DataDir, "load-corpus.bin")
	}
	if cfg.Workers <= 0 {
		cfg.Workers = defaultSeedWorkers
	}
	if cfg.MaxResidentUsers <= 0 {
		cfg.MaxResidentUsers = defaultSeedMaxRes
	}
	if cfg.CompactWALBytes == 0 {
		cfg.CompactWALBytes = defaultCompactWAL
	}
	if cfg.Seed == 0 {
		cfg.Seed = 1
	}
	if cfg.DefaultPassword == "" {
		cfg.DefaultPassword = defaultSeedPassword
	}
	if !cfg.NoPasswords && (len(cfg.DefaultPassword) < 8 || len(cfg.DefaultPassword) > 256) {
		return cfg, errors.New("seed: DefaultPassword must be 8–256 bytes")
	}
	if cfg.PasswordFraction < 0 || cfg.PasswordFraction > 1 {
		return cfg, errors.New("seed: PasswordFraction must be in [0, 1]")
	}
	if cfg.PasswordFraction == 0 && !cfg.NoPasswords {
		cfg.PasswordFraction = 1.0
	}
	if cfg.SessionTTL <= 0 {
		cfg.SessionTTL = defaultSessionTTL
	} else if cfg.SessionTTL < time.Second {
		return cfg, errors.New("seed: SessionTTL must be at least 1s")
	}
	if cfg.WorkSampleCap <= 0 {
		cfg.WorkSampleCap = defaultWorkSampleCap
	}
	if cfg.L1QueryCap <= 0 {
		cfg.L1QueryCap = defaultL1QueryCap
	}
	if cfg.L2QueryCap <= 0 {
		cfg.L2QueryCap = defaultL2QueryCap
	}
	if cfg.L2ISBNCap <= 0 {
		cfg.L2ISBNCap = defaultL2ISBNCap
	}
	if cfg.CoverKeyCap <= 0 {
		cfg.CoverKeyCap = defaultCoverKeyCap
	}
	if cfg.UserWorkSample <= 0 {
		cfg.UserWorkSample = defaultUserWorkCap
	}
	return cfg, nil
}

func checkStressMarker(dir string) error {
	marker := filepath.Join(dir, stressTestMarkerFile)
	info, err := os.Stat(marker)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("seed: refusing to write into %s: missing required %s file", dir, stressTestMarkerFile)
		}
		return fmt.Errorf("seed: stat %s: %w", marker, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("seed: refusing to write into %s: %s is not a regular file", dir, stressTestMarkerFile)
	}
	return nil
}

func checkCleanStoreDir(dir string) error {
	for _, name := range []string{"LOCK", "snapshot.bin", "wal.log", "users", "search.idx"} {
		p := filepath.Join(dir, name)
		_, err := os.Lstat(p)
		if err == nil {
			return fmt.Errorf("seed: refusing to copy base snapshot into %s: existing store artifact %q found; seed into a fresh marked directory", dir, name)
		}
		if !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("seed: stat %s: %w", p, err)
		}
	}
	return nil
}

func copyBaseSnapshot(src, dst string) error {
	srcInfo, err := os.Stat(src)
	if err != nil {
		return fmt.Errorf("seed: stat base snapshot %s: %w", src, err)
	}
	if !srcInfo.Mode().IsRegular() {
		return fmt.Errorf("seed: base snapshot %s is not a regular file", src)
	}

	in, err := os.Open(src)
	if err != nil {
		return fmt.Errorf("seed: open base snapshot %s: %w", src, err)
	}
	defer func() { _ = in.Close() }()

	dir := filepath.Dir(dst)
	out, err := os.CreateTemp(dir, ".snapshot.seed-*.tmp")
	if err != nil {
		return fmt.Errorf("seed: create temp snapshot in %s: %w", dir, err)
	}
	tmp := out.Name()
	cleanup := func() { _ = os.Remove(tmp) }
	if err := out.Chmod(0o600); err != nil {
		_ = out.Close()
		cleanup()
		return fmt.Errorf("seed: chmod temp snapshot %s: %w", tmp, err)
	}
	_, copyErr := io.Copy(out, in)
	syncErr := out.Sync()
	closeErr := out.Close()
	if err := errors.Join(copyErr, syncErr, closeErr); err != nil {
		cleanup()
		return fmt.Errorf("seed: copy base snapshot: %w", err)
	}
	// os.Link fails with EEXIST if dst appeared concurrently, preventing overwrite.
	if err := os.Link(tmp, dst); err != nil {
		cleanup()
		if errors.Is(err, os.ErrExist) {
			return fmt.Errorf("seed: refusing to overwrite existing %s; seed into a fresh marked directory", dst)
		}
		return fmt.Errorf("seed: install snapshot %s: %w", dst, err)
	}
	cleanup()
	return nil
}

func reportSeedProgress(cfg SeedConfig, format string, args ...any) {
	if cfg.Progress != nil {
		cfg.Progress(fmt.Sprintf(format, args...))
	}
}

func sampleL1Catalog(st *store.Store, cfg SeedConfig, corpus *Corpus) ([]CatalogWork, error) {
	workCount := int(st.Stats().Works)
	if workCount <= 0 {
		return nil, nil
	}

	rng := deriveRNG(cfg.Seed, 0, 0)
	scanCap := min(workCount, max(cfg.WorkSampleCap*4, 10000))
	scanIDs := sampleSpreadIDs(rng, workCount, scanCap)

	tokenFreq := make(map[string]int, 4096)
	candidateIDs := make([]uint32, 0, len(scanIDs))

	// Collect work IDs and title tokens inside ViewCatalog without calling
	// ListEditions (which acquires locks outside ViewCatalog).
	st.ViewCatalog(func(cv store.CatalogView) {
		for _, wid := range scanIDs {
			w, ok := cv.GetWork(wid)
			if !ok {
				continue
			}
			candidateIDs = append(candidateIDs, wid)
			seenInTitle := make(map[string]struct{}, 8)
			for _, tok := range titleQueryTokens(w.Title) {
				if _, dup := seenInTitle[tok]; dup {
					continue
				}
				seenInTitle[tok] = struct{}{}
				tokenFreq[tok]++
			}
		}
	})

	// Pair sampled works with matching editions and harvest cover keys outside ViewCatalog.
	// Keep the library population pool (up to WorkSampleCap) separate from the compact
	// PopularWorks request pool (capped at defaultPopularWorksCap) so whales draw across
	// a wide swath of the catalog without bloating load-corpus.bin.
	popularCap := min(cfg.WorkSampleCap, defaultPopularWorksCap)
	libPool := make([]CatalogWork, 0, min(len(candidateIDs), cfg.WorkSampleCap))
	seenCovers := make(map[[32]byte]struct{}, min(cfg.CoverKeyCap, 1024))
	coverScanLimit := min(len(candidateIDs), max(cfg.WorkSampleCap, cfg.CoverKeyCap))
	for i, wid := range candidateIDs {
		if len(libPool) >= cfg.WorkSampleCap && len(corpus.CoverKeys) >= cfg.CoverKeyCap {
			break
		}
		if i >= coverScanLimit && len(libPool) >= cfg.WorkSampleCap {
			break
		}
		eds := st.ListEditions(wid)
		var chosenEd uint32
		var hasCover bool
		for _, ed := range eds {
			if chosenEd == 0 {
				chosenEd = ed.ID
			}
			if ed.CoverSHA256 != ([32]byte{}) {
				if !hasCover {
					chosenEd = ed.ID
					hasCover = true
				}
				if len(corpus.CoverKeys) < cfg.CoverKeyCap {
					if _, dup := seenCovers[ed.CoverSHA256]; !dup {
						seenCovers[ed.CoverSHA256] = struct{}{}
						corpus.CoverKeys = append(corpus.CoverKeys, ed.CoverSHA256)
					}
				}
			}
		}
		if len(libPool) < cfg.WorkSampleCap {
			cw := CatalogWork{
				WorkID:    wid,
				EditionID: chosenEd,
			}
			libPool = append(libPool, cw)
			if len(corpus.PopularWorks) < popularCap {
				corpus.PopularWorks = append(corpus.PopularWorks, cw)
			}
		}
	}

	// Select L1 search queries that genuinely produce >= 8 hits (falling back to
	// >= 1 hit on tiny test stores) so L1 queries stay on the L1 path.
	type tokCount struct {
		tok   string
		count int
	}
	ranked := make([]tokCount, 0, len(tokenFreq))
	for tok, c := range tokenFreq {
		ranked = append(ranked, tokCount{tok: tok, count: c})
	}
	slices.SortFunc(ranked, func(a, b tokCount) int {
		if a.count != b.count {
			return b.count - a.count
		}
		return strings.Compare(a.tok, b.tok)
	})

	hitBuf := make([]uint32, 0, 8)
	fallback := make([]string, 0, min(cfg.L1QueryCap, len(ranked)))
	for _, tc := range ranked {
		if len(corpus.L1Queries) >= cfg.L1QueryCap {
			break
		}
		hitBuf = st.SearchWorkIDs(tc.tok, 8, hitBuf[:0])
		if len(hitBuf) >= 8 {
			corpus.L1Queries = append(corpus.L1Queries, tc.tok)
		} else if len(hitBuf) >= 1 && len(fallback) < cfg.L1QueryCap {
			fallback = append(fallback, tc.tok)
		}
	}
	if len(corpus.L1Queries) == 0 && len(fallback) > 0 {
		corpus.L1Queries = append(corpus.L1Queries, fallback...)
	}
	return libPool, nil
}

func sampleL2Archive(st *store.Store, cfg SeedConfig, corpus *Corpus) error {
	arch, err := olarchive.Open(cfg.OLArchivePath)
	if err != nil {
		return fmt.Errorf("seed: open ol-archive %s: %w", cfg.OLArchivePath, err)
	}
	defer func() { _ = arch.Close() }()

	hasColdIndex := arch.Header().HasColdIndex()
	seenWorks := make(map[uint32]struct{}, cfg.L2QueryCap*2)
	seenQueries := make(map[string]struct{}, cfg.L2QueryCap)
	seenISBNs := make(map[string]struct{}, cfg.L2ISBNCap)
	hitBuf := make([]uint32, 0, 8)

	recordCandidate := func(rec olarchive.WorkRecord) error {
		if rec.OLWorkNum == 0 {
			return nil
		}
		if _, dup := seenWorks[rec.OLWorkNum]; dup {
			return nil
		}
		seenWorks[rec.OLWorkNum] = struct{}{}
		if _, inL1 := st.FindWorkByKey(fmt.Sprintf("/works/OL%dW", rec.OLWorkNum)); inL1 {
			return nil
		}
		if len(corpus.L2Queries) < cfg.L2QueryCap {
			if q := cleanL2Query(rec.Title); q != "" {
				key := strings.ToLower(q)
				if _, dup := seenQueries[key]; !dup {
					seenQueries[key] = struct{}{}
					hitBuf = st.SearchWorkIDs(q, 8, hitBuf[:0])
					if len(hitBuf) < 8 {
						l2OK := true
						if hasColdIndex {
							hits, err := arch.SearchCold(q, 1)
							if err != nil {
								return fmt.Errorf("seed: verify L2 query %q: %w", q, err)
							}
							l2OK = len(hits) > 0
						}
						if l2OK {
							corpus.L2Queries = append(corpus.L2Queries, q)
						}
					}
				}
			}
		}
		if len(corpus.L2ISBNs) < cfg.L2ISBNCap {
			for _, ed := range rec.Editions {
				if ed.ISBN13 == 0 {
					continue
				}
				isbn := strconv.FormatUint(ed.ISBN13, 10)
				if len(isbn) != 13 {
					continue
				}
				if _, ok := model.NormalizeISBN13(isbn); !ok {
					continue
				}
				if _, dup := seenISBNs[isbn]; dup {
					continue
				}
				seenISBNs[isbn] = struct{}{}
				if _, inL1 := st.FindEditionByISBN(isbn); inL1 {
					continue
				}
				_, _, inL2, err := arch.LookupISBN13(ed.ISBN13)
				if err != nil {
					return fmt.Errorf("seed: verify L2 ISBN %s: %w", isbn, err)
				}
				if !inL2 {
					continue
				}
				corpus.L2ISBNs = append(corpus.L2ISBNs, isbn)
				if len(corpus.L2ISBNs) >= cfg.L2ISBNCap {
					break
				}
			}
		}
		return nil
	}

	if hasColdIndex {
		for _, term := range l2SeedTerms {
			if len(corpus.L2Queries) >= cfg.L2QueryCap && len(corpus.L2ISBNs) >= cfg.L2ISBNCap {
				break
			}
			recs, err := arch.SearchCold(term, 50)
			if err != nil {
				return fmt.Errorf("seed: archive SearchCold(%q): %w", term, err)
			}
			for _, rec := range recs {
				if err := recordCandidate(rec); err != nil {
					return err
				}
			}
		}
	}

	// Bounded LookupWork probe fallback to supplement L2 queries/ISBNs if the
	// archive lacks a cold index or cold search terms yielded fewer than requested.
	if len(corpus.L2Queries) < cfg.L2QueryCap || len(corpus.L2ISBNs) < cfg.L2ISBNCap {
		rng := deriveRNG(cfg.Seed, 99, 0)
		const maxProbes = 2000
		for p := 0; p < maxProbes; p++ {
			if len(corpus.L2Queries) >= cfg.L2QueryCap && len(corpus.L2ISBNs) >= cfg.L2ISBNCap {
				break
			}
			var olNum uint32
			if p < 500 {
				olNum = uint32(p + 1)
			} else {
				olNum = uint32(rng.IntN(50_000_000) + 1)
			}
			rec, ok, err := arch.LookupWork(olNum)
			if err != nil {
				return fmt.Errorf("seed: archive LookupWork(%d): %w", olNum, err)
			}
			if ok {
				if err := recordCandidate(rec); err != nil {
					return err
				}
			}
		}
	}

	return nil
}

func seedCanary(st *store.Store, cfg SeedConfig, workPool []CatalogWork, pwHash []byte, now time.Time) (CanaryAccount, error) {
	nowUnix := now.Unix()
	user := model.User{
		Key:           "seed:canary",
		Handle:        canaryHandle,
		DisplayName:   "Canary Load",
		Email:         canaryHandle + "@loadtest.invalid",
		EmailVerified: true,
		PasswordHash:  pwHash,
		CreatedAt:     nowUnix,
	}
	created, err := st.CreateUser(user)
	if err != nil {
		return CanaryAccount{}, fmt.Errorf("seed: create canary user: %w", err)
	}
	if err := st.PutAuthIdentity(model.AuthIdentity{
		Provider:      "oidc",
		SubjectID:     "seed-sub-canary",
		UserID:        created.ID,
		ProviderEmail: created.Email,
		CreatedAt:     nowUnix,
		LastLoginAt:   nowUnix,
	}); err != nil {
		return CanaryAccount{}, fmt.Errorf("seed: canary identity: %w", err)
	}

	// Canary credentials use crypto/rand so datasets seeded with the same seed
	// cannot cross-authenticate each other's canary handshake.
	sessRaw, err := cryptoRandomBase64Token("")
	if err != nil {
		return CanaryAccount{}, fmt.Errorf("seed: canary session token: %w", err)
	}
	csrf, err := cryptoRandom32Bytes()
	if err != nil {
		return CanaryAccount{}, fmt.Errorf("seed: canary CSRF secret: %w", err)
	}
	if err := st.PutSession(model.Session{
		TokenHash:  sha256.Sum256([]byte(sessRaw)),
		UserID:     created.ID,
		CSRFSecret: csrf,
		CreatedAt:  nowUnix,
		ExpiresAt:  now.Add(cfg.SessionTTL).Unix(),
		LastSeenAt: nowUnix,
	}); err != nil {
		return CanaryAccount{}, fmt.Errorf("seed: canary session: %w", err)
	}

	mcpRaw, err := cryptoRandomBase64Token("hb_")
	if err != nil {
		return CanaryAccount{}, fmt.Errorf("seed: canary MCP token: %w", err)
	}
	if _, err := st.PutAccessToken(model.AccessToken{
		TokenHash: sha256.Sum256([]byte(mcpRaw)),
		UserID:    created.ID,
		Label:     "canary-mcp",
		Scopes:    model.ScopeRead | model.ScopeWrite,
		CreatedAt: nowUnix,
	}); err != nil {
		return CanaryAccount{}, fmt.Errorf("seed: canary access token: %w", err)
	}

	// Give the canary a few books so /shelf, /book/{id}, and /stats render normally.
	nBooks := min(len(workPool), 5)
	for i := range nBooks {
		cw := workPool[i]
		status := model.StatusReading
		if i%2 == 0 {
			status = model.StatusFinished
		}
		ub, err := st.PutUserBook(created.ID, model.UserBook{
			UserID:    created.ID,
			WorkID:    cw.WorkID,
			EditionID: cw.EditionID,
			Status:    status,
			Rating:    model.Rating(12 + (i%3)*4),
			AddedAt:   nowUnix - int64((i+1)*86400),
			UpdatedAt: nowUnix,
		})
		if err != nil {
			return CanaryAccount{}, fmt.Errorf("seed: canary book: %w", err)
		}
		if status == model.StatusFinished {
			if _, err := st.PutReadThrough(created.ID, model.ReadThrough{
				UserBookID:  ub.ID,
				UserID:      created.ID,
				WorkID:      cw.WorkID,
				EditionID:   cw.EditionID,
				Outcome:     model.OutcomeFinished,
				StartedDate: makeSeedDate(2026, (i%6)+1, 2),
				EndedDate:   makeSeedDate(2026, (i%6)+1, 18),
			}); err != nil {
				return CanaryAccount{}, fmt.Errorf("seed: canary read-through: %w", err)
			}
		}
	}

	var pw string
	if !cfg.NoPasswords {
		pw = cfg.DefaultPassword
	}
	return CanaryAccount{
		UserID:       created.ID,
		Handle:       created.Handle,
		SessionToken: sessRaw,
		CSRFSecret:   csrf,
		AccessToken:  mcpRaw,
		Password:     pw,
	}, nil
}

func seedActiveUser(st *store.Store, cfg SeedConfig, idx int, workPool []CatalogWork, pwHash []byte, now time.Time) (CorpusUserInput, UserBucket, int, error) {
	rng := deriveRNG(cfg.Seed, 1, uint64(idx))
	nowUnix := now.Unix()
	handle := fmt.Sprintf("u%06d", idx)
	email := handle + "@loadtest.invalid"

	hasPassword := false
	var userPWHash []byte
	if !cfg.NoPasswords && (idx == 0 || rng.Float64() < cfg.PasswordFraction) {
		hasPassword = true
		userPWHash = pwHash
	}

	created, err := st.CreateUser(model.User{
		Key:           fmt.Sprintf("seed:u:%d", idx),
		Handle:        handle,
		DisplayName:   "Reader " + handle,
		Email:         email,
		EmailVerified: true,
		PasswordHash:  userPWHash,
		CreatedAt:     nowUnix,
	})
	if err != nil {
		return CorpusUserInput{}, 0, 0, err
	}

	provider := "oidc"
	if idx%2 == 1 {
		provider = "github"
	}
	if err := st.PutAuthIdentity(model.AuthIdentity{
		Provider:      provider,
		SubjectID:     fmt.Sprintf("sub-%s-u%06d", provider, idx),
		UserID:        created.ID,
		ProviderEmail: email,
		CreatedAt:     nowUnix,
		LastLoginAt:   nowUnix,
	}); err != nil {
		return CorpusUserInput{}, 0, 0, err
	}

	sessRaw := randomBase64Token(rng, "")
	csrf := random32Bytes(rng)
	if err := st.PutSession(model.Session{
		TokenHash:  sha256.Sum256([]byte(sessRaw)),
		UserID:     created.ID,
		CSRFSecret: csrf,
		CreatedAt:  nowUnix,
		ExpiresAt:  now.Add(cfg.SessionTTL).Unix(),
		LastSeenAt: nowUnix,
	}); err != nil {
		return CorpusUserInput{}, 0, 0, err
	}

	var mcpRaw string
	if idx%20 == 0 {
		mcpRaw = randomBase64Token(rng, "hb_")
		if _, err := st.PutAccessToken(model.AccessToken{
			TokenHash: sha256.Sum256([]byte(mcpRaw)),
			UserID:    created.ID,
			Label:     "load-mcp",
			Scopes:    model.ScopeRead | model.ScopeWrite,
			CreatedAt: nowUnix,
		}); err != nil {
			return CorpusUserInput{}, 0, 0, err
		}
	}

	bucket := pickActiveBucket(rng)
	bookCount, targetReads, reviewProb, numShelves, numSmart := bucketProfile(rng, bucket)
	if cfg.MaxBooksPerUser > 0 && bookCount > cfg.MaxBooksPerUser {
		bookCount = cfg.MaxBooksPerUser
		if targetReads > bookCount*2 {
			targetReads = bookCount * 2
		}
	}
	if bookCount > len(workPool) {
		bookCount = len(workPool)
		if targetReads > bookCount*2 {
			targetReads = bookCount * 2
		}
	}

	for s := range numShelves {
		if err := st.PutUserShelf(created.ID, model.UserShelf{
			Slot: uint8(s),
			Name: seedShelfNames[s%len(seedShelfNames)],
		}); err != nil {
			return CorpusUserInput{}, 0, 0, err
		}
	}
	for s := range numSmart {
		ss := seedSmartShelf(s)
		if _, err := st.PutSmartShelf(created.ID, ss); err != nil {
			return CorpusUserInput{}, 0, 0, err
		}
	}

	var shelfMask uint64
	if numShelves > 0 {
		shelfMask = (uint64(1) << numShelves) - 1
	}

	sampledWorks := make([]uint32, 0, min(bookCount, cfg.UserWorkSample))
	if bookCount > 0 {
		n := len(workPool)
		start := rng.IntN(n)
		step := coprimeStep(rng, n)
		readsRemaining := targetReads

		for b := range bookCount {
			cw := workPool[(start+b*step)%n]
			status := pickBookStatus(rng)
			var rating model.Rating
			if status == model.StatusFinished || (status == model.StatusDNF && rng.IntN(2) == 0) {
				rating = model.Rating(4 + rng.IntN(17)) // 1.0 .. 5.0
			}
			var shelves uint64
			if shelfMask != 0 && rng.IntN(3) == 0 {
				shelves = uint64(1) << rng.IntN(numShelves)
			}
			addedAt := nowUnix - int64(rng.IntN(3*365)*86400)
			updatedAt := addedAt + int64(rng.IntN(30)*86400)
			if updatedAt > nowUnix {
				updatedAt = nowUnix
			}
			ub, err := st.PutUserBook(created.ID, model.UserBook{
				UserID:    created.ID,
				WorkID:    cw.WorkID,
				EditionID: cw.EditionID,
				Status:    status,
				Rating:    rating,
				Shelves:   shelves,
				AddedAt:   addedAt,
				UpdatedAt: updatedAt,
			})
			if err != nil {
				return CorpusUserInput{}, 0, 0, err
			}

			if len(sampledWorks) < cfg.UserWorkSample {
				sampledWorks = append(sampledWorks, cw.WorkID)
			}

			if reviewProb > 0 && rng.Float64() < reviewProb {
				if err := st.PutUserBookText(created.ID, model.UserBookText{
					UserBookID: ub.ID,
					ReviewText: seedReviews[rng.IntN(len(seedReviews))],
				}); err != nil {
					return CorpusUserInput{}, 0, 0, err
				}
			}

			if readsRemaining > 0 && (status != model.StatusTBR || bookCount-b <= readsRemaining) {
				outcome := model.OutcomeInProgress
				var ended model.Date
				var dnfPct uint8
				year := 2022 + rng.IntN(5)
				month := 1 + rng.IntN(12)
				day := 1 + rng.IntN(20)
				started := makeSeedDate(year, month, day)
				switch status {
				case model.StatusFinished:
					outcome = model.OutcomeFinished
					ended = makeSeedDate(year, month, day+1+rng.IntN(7))
				case model.StatusDNF:
					outcome = model.OutcomeDNF
					ended = makeSeedDate(year, month, day+1+rng.IntN(7))
					dnfPct = uint8(10 + rng.IntN(70))
				}
				rt, err := st.PutReadThrough(created.ID, model.ReadThrough{
					UserBookID:  ub.ID,
					UserID:      created.ID,
					WorkID:      cw.WorkID,
					EditionID:   cw.EditionID,
					Outcome:     outcome,
					StartedDate: started,
					EndedDate:   ended,
					DNFPercent:  dnfPct,
				})
				if err != nil {
					return CorpusUserInput{}, 0, 0, err
				}
				readsRemaining--

				if readsRemaining > 0 && (status == model.StatusReading || status == model.StatusFinished || rng.IntN(2) == 0) {
					nLogs := 1
					if readsRemaining >= 2 && status == model.StatusReading && rng.IntN(2) == 0 {
						nLogs = 2
					}
					for l := range nLogs {
						unit := model.UnitPercent
						val := uint32(15 + (l*35)%75)
						if rng.IntN(2) == 0 {
							unit = model.UnitPages
							val = uint32(30 + l*45 + rng.IntN(40))
						}
						if _, err := st.AppendProgress(created.ID, model.ProgressLog{
							ReadThroughID: rt.ID,
							LoggedAt:      updatedAt - int64((nLogs-l)*3600),
							Unit:          unit,
							Value:         val,
						}); err != nil {
							return CorpusUserInput{}, 0, 0, err
						}
						readsRemaining--
						if readsRemaining <= 0 {
							break
						}
					}
				}
			}
		}
	}

	return CorpusUserInput{
		ID:           created.ID,
		Handle:       handle,
		Bucket:       bucket,
		SessionToken: sessRaw,
		CSRFSecret:   csrf,
		HasPassword:  hasPassword,
		MCPToken:     mcpRaw,
		WorkIDs:      sampledWorks,
	}, bucket, bookCount, nil
}

func seedStubUser(st *store.Store, cfg SeedConfig, idx int, workPool []CatalogWork, now time.Time) (CorpusUserInput, error) {
	rng := deriveRNG(cfg.Seed, 3, uint64(idx))
	nowUnix := now.Unix()
	handle := fmt.Sprintf("s%07d", idx)
	email := handle + "@loadtest.invalid"

	created, err := st.CreateUser(model.User{
		Key:           fmt.Sprintf("seed:s:%d", idx),
		Handle:        handle,
		DisplayName:   "Stub " + handle,
		Email:         email,
		EmailVerified: true,
		CreatedAt:     nowUnix,
	})
	if err != nil {
		return CorpusUserInput{}, err
	}

	provider := "oidc"
	if idx%2 == 1 {
		provider = "github"
	}
	if err := st.PutAuthIdentity(model.AuthIdentity{
		Provider:      provider,
		SubjectID:     fmt.Sprintf("sub-%s-s%07d", provider, idx),
		UserID:        created.ID,
		ProviderEmail: email,
		CreatedAt:     nowUnix,
		LastLoginAt:   nowUnix,
	}); err != nil {
		return CorpusUserInput{}, err
	}

	// Mirror §2.1 auth record ratios for cold accounts: ~0.4 active sessions, ~0.05 MCP tokens.
	var sessRaw string
	var csrf [32]byte
	if idx%5 < 2 {
		sessRaw = randomBase64Token(rng, "")
		csrf = random32Bytes(rng)
		if err := st.PutSession(model.Session{
			TokenHash:  sha256.Sum256([]byte(sessRaw)),
			UserID:     created.ID,
			CSRFSecret: csrf,
			CreatedAt:  nowUnix,
			ExpiresAt:  now.Add(cfg.SessionTTL).Unix(),
			LastSeenAt: nowUnix,
		}); err != nil {
			return CorpusUserInput{}, err
		}
	}

	var mcpRaw string
	if idx%20 == 0 {
		mcpRaw = randomBase64Token(rng, "hb_")
		if _, err := st.PutAccessToken(model.AccessToken{
			TokenHash: sha256.Sum256([]byte(mcpRaw)),
			UserID:    created.ID,
			Label:     "stub-mcp",
			Scopes:    model.ScopeRead | model.ScopeWrite,
			CreatedAt: nowUnix,
		}); err != nil {
			return CorpusUserInput{}, err
		}
	}

	var workIDs []uint32
	if len(workPool) > 0 {
		cw := workPool[rng.IntN(len(workPool))]
		if _, err := st.PutUserBook(created.ID, model.UserBook{
			UserID:    created.ID,
			WorkID:    cw.WorkID,
			EditionID: cw.EditionID,
			Status:    model.StatusTBR,
			AddedAt:   nowUnix,
			UpdatedAt: nowUnix,
		}); err != nil {
			return CorpusUserInput{}, err
		}
		workIDs = []uint32{cw.WorkID}
	}

	return CorpusUserInput{
		ID:           created.ID,
		Handle:       handle,
		Bucket:       BucketStub,
		SessionToken: sessRaw,
		CSRFSecret:   csrf,
		MCPToken:     mcpRaw,
		WorkIDs:      workIDs,
	}, nil
}

func runWorkers(ctx context.Context, workers, total int, fn func(idx int) error) error {
	if total <= 0 {
		return nil
	}
	if workers > total {
		workers = total
	}
	if workers < 1 {
		workers = 1
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()

	var (
		next     atomic.Int64
		firstErr error
		errOnce  sync.Once
		wg       sync.WaitGroup
	)
	recordErr := func(err error) {
		errOnce.Do(func() {
			firstErr = err
			cancel()
		})
	}

	wg.Add(workers)
	for range workers {
		go func() {
			defer wg.Done()
			for {
				if ctx.Err() != nil {
					return
				}
				i := int(next.Add(1) - 1)
				if i >= total {
					return
				}
				if err := fn(i); err != nil {
					recordErr(err)
					return
				}
			}
		}()
	}
	wg.Wait()
	if firstErr != nil {
		return firstErr
	}
	return ctx.Err()
}

// pickActiveBucket implements the §1.3 5-bucket power-law distribution.
func pickActiveBucket(rng *rand.Rand) UserBucket {
	r := rng.IntN(1000)
	switch {
	case r < 250:
		return BucketDormant // 25.0%
	case r < 750:
		return BucketCasual // 50.0%
	case r < 950:
		return BucketAvid // 20.0%
	case r < 995:
		return BucketPower // 4.5%
	default:
		return BucketWhale // 0.5%
	}
}

func bucketProfile(rng *rand.Rand, b UserBucket) (books, reads int, reviewProb float64, shelves, smartShelves int) {
	switch b {
	case BucketDormant:
		return rng.IntN(4), rng.IntN(3), 0.05, 0, 0
	case BucketCasual:
		return 10 + rng.IntN(71), 5 + rng.IntN(56), 0.15, rng.IntN(2), 0
	case BucketAvid:
		return 100 + rng.IntN(401), 80 + rng.IntN(521), 0.30, 2 + rng.IntN(3), 0
	case BucketPower:
		return 500 + rng.IntN(1501), 500 + rng.IntN(2001), 0.40, 4 + rng.IntN(3), 1 + rng.IntN(2)
	case BucketWhale:
		return 2000 + rng.IntN(8001), 2000 + rng.IntN(10001), 0.50, 6 + rng.IntN(5), 2 + rng.IntN(3)
	default:
		return 1, 0, 0, 0, 0
	}
}

func pickBookStatus(rng *rand.Rand) model.Status {
	r := rng.IntN(100)
	switch {
	case r < 55:
		return model.StatusFinished
	case r < 80:
		return model.StatusTBR
	case r < 92:
		return model.StatusReading
	case r < 97:
		return model.StatusDNF
	default:
		return model.StatusPaused
	}
}

func makeSeedDate(year, month, day int) model.Date {
	return model.Date(year*10000 + month*100 + day)
}

func seedSmartShelf(idx int) model.SmartShelf {
	switch idx % 4 {
	case 0:
		return model.SmartShelf{Name: "Top Rated", ShelfSlot: -1, MinRating: 16, Sort: "rating_desc"}
	case 1:
		return model.SmartShelf{Name: "Currently Reading", ShelfSlot: -1, HasStatus: true, Status: model.StatusReading}
	case 2:
		return model.SmartShelf{Name: "Long Reads", ShelfSlot: -1, MinPages: 400, Sort: "title_asc"}
	default:
		return model.SmartShelf{Name: "Finished 2026", ShelfSlot: -1, HasStatus: true, Status: model.StatusFinished, YearFinished: 2026}
	}
}

func deriveRNG(seed, domain, index uint64) *rand.Rand {
	var key [32]byte
	binary.LittleEndian.PutUint64(key[0:8], seed)
	binary.LittleEndian.PutUint64(key[8:16], domain)
	binary.LittleEndian.PutUint64(key[16:24], index)
	binary.LittleEndian.PutUint64(key[24:32], seed^0x9e3779b97f4a7c15)
	return rand.New(rand.NewChaCha8(key))
}

func random32Bytes(rng *rand.Rand) [32]byte {
	var b [32]byte
	binary.LittleEndian.PutUint64(b[0:8], rng.Uint64())
	binary.LittleEndian.PutUint64(b[8:16], rng.Uint64())
	binary.LittleEndian.PutUint64(b[16:24], rng.Uint64())
	binary.LittleEndian.PutUint64(b[24:32], rng.Uint64())
	return b
}

func randomBase64Token(rng *rand.Rand, prefix string) string {
	b := random32Bytes(rng)
	return prefix + base64.RawURLEncoding.EncodeToString(b[:])
}

func cryptoRandom32Bytes() ([32]byte, error) {
	var b [32]byte
	if _, err := crand.Read(b[:]); err != nil {
		return [32]byte{}, fmt.Errorf("crypto/rand read: %w", err)
	}
	return b, nil
}

func cryptoRandomBase64Token(prefix string) (string, error) {
	b, err := cryptoRandom32Bytes()
	if err != nil {
		return "", err
	}
	return prefix + base64.RawURLEncoding.EncodeToString(b[:]), nil
}

func sampleSpreadIDs(rng *rand.Rand, total, capN int) []uint32 {
	if capN >= total {
		ids := make([]uint32, total)
		for i := range total {
			ids[i] = uint32(i + 1)
		}
		return ids
	}
	ids := make([]uint32, 0, capN)
	start := rng.IntN(total)
	step := coprimeStep(rng, total)
	for i := range capN {
		ids = append(ids, uint32((start+i*step)%total+1))
	}
	return ids
}

func coprimeStep(rng *rand.Rand, n int) int {
	if n <= 1 {
		return 1
	}
	step := rng.IntN(n-1) + 1
	for gcd(step, n) != 1 {
		step++
		if step >= n {
			step = 1
		}
	}
	return step
}

func gcd(a, b int) int {
	for b != 0 {
		a, b = b, a%b
	}
	return a
}

func titleQueryTokens(title string) []string {
	words := strings.FieldsFunc(strings.ToLower(title), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	})
	var out []string
	for _, w := range words {
		if len(w) < 4 || len(w) > 24 {
			continue
		}
		if _, stop := l1Stopwords[w]; stop {
			continue
		}
		out = append(out, w)
	}
	return out
}

func cleanL2Query(title string) string {
	s := model.NormalizeWhitespace(title)
	if len(s) < 4 {
		return ""
	}
	fields := strings.Fields(s)
	if len(fields) > 4 {
		s = strings.Join(fields[:4], " ")
	}
	if len(s) > 64 {
		return ""
	}
	return s
}

var l1Stopwords = map[string]struct{}{
	"about": {}, "after": {}, "again": {}, "book": {}, "books": {},
	"edition": {}, "from": {}, "have": {}, "into": {}, "more": {},
	"over": {}, "part": {}, "selected": {}, "stories": {}, "story": {},
	"that": {}, "their": {}, "there": {}, "these": {}, "this": {},
	"through": {}, "time": {}, "volume": {}, "with": {}, "works": {},
	"world": {}, "year": {}, "years": {}, "your": {},
}

var seedShelfNames = [...]string{
	"Favorites", "Book Club", "Re-reads", "Classics", "Award Winners",
	"To Buy", "Library", "Audiobooks", "Reference", "2026 Reads",
}

var seedReviews = [...]string{
	"Engaging pacing and memorable characters from start to finish.",
	"A thoughtful read that rewards slowing down and taking notes.",
	"Solid structure and strong atmosphere, even where the middle slows.",
	"Well researched and clear without sacrificing narrative flow.",
	"Unexpected ending that brought the earlier chapters together nicely.",
}

var l2SeedTerms = []string{
	"botany", "monograph", "treatise", "almanac", "chronicle", "geology",
	"parish", "cathedral", "astronomy", "grammar", "anthology", "expedition",
	"memoirs", "correspondence", "dictionary", "encyclopedia", "herbarium",
	"folklore", "mythology", "archipelago", "navigation", "metallurgy",
	"agriculture", "horticulture", "cartography", "numismatics", "philology",
	"jurisprudence", "theology", "mineralogy", "entomology", "ornithology",
	"topography", "genealogy", "bibliography", "liturgy", "chronology",
	"dialect", "forestry", "viticulture", "architecture", "sculpture",
	"engraving", "pottery", "tapestry", "heraldry", "chronicles",
	"railway", "canal", "harbor", "lighthouse", "glacier", "tundra",
	"prairie", "fjord", "canyon", "volcano", "estuary", "watershed",
	"artisan", "foundry", "timber", "textile", "granite", "limestone",
	"baltic", "adriatic", "andes", "pyrenees", "carpathian", "danube",
	"sahara", "siberia", "patagonia", "anatolia", "bohemia", "cornwall",
	"yorkshire", "highlands", "normandy", "provence", "tuscany", "bavaria",
}
