package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"image/jpeg"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

const (
	goldenV2InputSchemaVersion  = "golden_catalog_v2"
	goldenV2OutputSchemaVersion = "golden-v2"
	maxGoldenV2ManifestBytes    = 16 << 20 // 16 MiB cap on manifest.json
	maxGoldenV2PreallocHint     = 4096     // cap initial map/slice prealloc from untrusted manifest counts
)

var goldenV2RequiredFiles = [...]string{
	"works.jsonl",
	"reference_editions.jsonl",
	"isbn_aliases.jsonl",
	"title_aliases.jsonl",
	"key_overrides.jsonl",
}

// GoldenV2ManifestStats records exact counts and provenance for a -golden-v2 import run.
type GoldenV2ManifestStats struct {
	SchemaVersion             string            `json:"schema_version"`
	SourceDir                 string            `json:"source_dir"`
	SourceStage               string            `json:"source_stage,omitempty"`
	SourceSealedAt            string            `json:"source_sealed_at,omitempty"`
	InputManifestSHA256       string            `json:"input_manifest_sha256"`
	CoversRoot                string            `json:"covers_root,omitempty"`
	FileSHA256s               map[string]string `json:"file_sha256s"`
	Works                     uint32            `json:"works"`
	ReferenceEditions         uint32            `json:"reference_editions"`
	WorkMetas                 uint32            `json:"work_metas"`
	Aliases                   uint64            `json:"aliases"`
	LockedCovers              uint64            `json:"locked_covers"`
	SuppressedRefISBNs        uint64            `json:"suppressed_ref_isbns"`
	PagesSuspectWorks         uint64            `json:"pages_suspect_works"`
	PagesSuspectCleared       uint64            `json:"pages_suspect_cleared"`
	TaxonomyMaskReconciled    uint64            `json:"taxonomy_mask_reconciled"`
	ISBNAliases               uint32            `json:"isbn_aliases"`
	TitleAliases              uint32            `json:"title_aliases"`
	TitleAliasesDeduped       uint64            `json:"title_aliases_deduped"`
	KeyOverrides              uint32            `json:"key_overrides"`
	CoversLinked              uint64            `json:"covers_linked"`
	CoversCopied              uint64            `json:"covers_copied"`
	CoversDeduped             uint64            `json:"covers_deduped"`
	UniqueCoverSHA256s        uint64            `json:"unique_cover_sha256s"`
	UniqueRefISBN13s          uint64            `json:"unique_ref_isbn13s"`
	UniqueRefISBN10s          uint64            `json:"unique_ref_isbn10s"`
	IdentifierFreeRefEditions uint64            `json:"identifier_free_ref_editions"`
	BCWorks                   uint64            `json:"bce_works"`
	ZeroYearWorks             uint64            `json:"zero_year_works"`
	BlankProfileWorks         uint64            `json:"blank_profile_works"`
	AllBlankTaxonomyWorks     uint64            `json:"all_blank_taxonomy_works"`
	OLWorks                   uint64            `json:"ol_works"`
	SPLLOCWorks               uint64            `json:"spl_loc_works"`
	SENetNewWorks             uint64            `json:"se_netnew_works"`
}

type goldenV2InputManifest struct {
	SchemaVersion string                          `json:"schema_version"`
	Stage         string                          `json:"stage"`
	SealedAt      string                          `json:"sealed_at"`
	Files         map[string]goldenV2ManifestFile `json:"files"`
}

type goldenV2ManifestFile struct {
	Rows   int64  `json:"rows"`
	Bytes  int64  `json:"bytes"`
	SHA256 string `json:"sha256"`
}

type goldenV2Taxonomy struct {
	ReadingProfileU8   *uint8   `json:"reading_profile_u8"`
	ToneMaskU8         *uint8   `json:"tone_mask_u8"`
	GenreThemeMaskU32  *uint32  `json:"genre_theme_mask_u32"`
	Demand             *string  `json:"demand"`
	Pace               *string  `json:"pace"`
	Continuity         *string  `json:"continuity"`
	EmotionalWeight    *string  `json:"emotional_weight"`
	Tones              []string `json:"tones"`
	GSFSource          *string  `json:"gsf_source"`
	TaxonomyProvenance *string  `json:"taxonomy_provenance"`
}

type goldenV2WorkRecord struct {
	CanonKey        string            `json:"canon_key"`
	Rank            int               `json:"rank"`
	Source          string            `json:"source"`
	CandidateSource *string           `json:"candidate_source"`
	Title           string            `json:"title"`
	TitleSource     *string           `json:"title_source"`
	NormTitle       *string           `json:"norm_title"`
	Authors         []string          `json:"authors"`
	PrimaryAuthor   *string           `json:"primary_author"`
	Year            *int16            `json:"year"`
	YearSource      *string           `json:"year_source"`
	Kind            *string           `json:"kind"`
	SPLCheckouts    *int64            `json:"spl_checkouts"`
	OLAlreadyRead   *int64            `json:"ol_already_read"`
	OLRatings       *int64            `json:"ol_ratings"`
	OLEditionCount  *int64            `json:"ol_edition_count"`
	CoverFile       *string           `json:"cover_file"`
	CoverSource     *string           `json:"cover_source"`
	CoverLocked     *bool             `json:"cover_locked"`
	DescSource      *string           `json:"desc_source"`
	Description     *string           `json:"description"`
	GSFMaskU32      *uint32           `json:"gsf_mask_u32"`
	GSFLabels       []string          `json:"gsf_labels"`
	Subjects        []string          `json:"subjects"`
	Taxonomy        *goldenV2Taxonomy `json:"taxonomy"`
	SESlug          *string           `json:"se_slug"`
	MergedKeys      []string          `json:"merged_keys"`
}

type goldenV2RefEditionRecord struct {
	CanonKey        string   `json:"canon_key"`
	Rank            int      `json:"rank"`
	BestPrintISBN13 *string  `json:"best_print_isbn13"`
	MedianPages     *uint32  `json:"median_pages"`
	PagesSuspect    bool     `json:"pages_suspect"`
	ISBNCount       uint32   `json:"isbn_count"`
	LCCNs           []string `json:"lccns"`
	IsElectronic    *bool    `json:"is_electronic"`
}

type goldenV2ISBNAliasRecord struct {
	ISBN13     string `json:"isbn13"`
	CanonKey   string `json:"canon_key"`
	Provenance string `json:"provenance"`
}

type goldenV2TitleAliasRecord struct {
	NormAuthor string `json:"norm_author"`
	NormTitle  string `json:"norm_title"`
	AliasKind  string `json:"alias_kind"`
	CanonKey   string `json:"canon_key"`
}

type goldenV2KeyOverrideRecord struct {
	FromKey            string `json:"from_key"`
	ToKey              string `json:"to_key"`
	Rule               string `json:"rule"`
	RequiresAuthor     string `json:"requires_author"`
	ExcludesDerivative bool   `json:"excludes_derivative"`
}

type goldenV2RefEdition struct {
	bestPrintISBN13  uint64
	hasBestPrintISBN bool
	medianPages      uint32
	pagesSuspect     bool
	used             bool
}

type goldenV2StagedWork struct {
	workID           uint32
	title            string
	coverFile        string
	bestPrintISBN13  uint64
	hasBestPrintISBN bool
	pageCount        uint32
	coverLocked      bool
}

type goldenV2ISBNAlias struct {
	isbn13 uint64
	workID uint32
}

type goldenV2TitleAliasKey struct {
	title  string
	author string
	workID uint32
	kind   model.TitleAliasKind
}

func cappedPreallocHint(n int64) int {
	if n <= 0 {
		return 0
	}
	if n > maxGoldenV2PreallocHint {
		return maxGoldenV2PreallocHint
	}
	return int(n)
}

func normalizeSHA256Hex(raw string) (string, error) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if len(s) != 64 {
		return "", fmt.Errorf("expected 64-char hex SHA-256, got length %d", len(s))
	}
	if _, err := hex.DecodeString(s); err != nil {
		return "", fmt.Errorf("invalid hex SHA-256: %w", err)
	}
	return s, nil
}

// checkStrictEmptyGoldenV2Target verifies dir does not exist or is a real
// (non-symlink), completely empty directory before touching it.
func checkStrictEmptyGoldenV2Target(dir string) (existed bool, err error) {
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return true, fmt.Errorf("refusing symlinked -out-l1 directory %q", dir)
	}
	if !fi.IsDir() {
		return true, fmt.Errorf("%q is not a directory", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return true, err
	}
	if len(entries) > 0 {
		return true, fmt.Errorf("refusing to seed non-empty L1 directory: %s exists in %q", entries[0].Name(), dir)
	}
	return true, nil
}

// openAndVerifyLockedGoldenV2OutRoot opens a pinned os.Root on dir (after
// NewSeedBuilderV2 holds LOCK), rejects a symlinked dir, and re-verifies that
// no pre-existing entries exist besides LOCK and the builder's .seed-*.tmp files.
func openAndVerifyLockedGoldenV2OutRoot(dir string) (*os.Root, error) {
	lfi, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("refusing symlinked -out-l1 directory %q", dir)
	}
	if !lfi.IsDir() {
		return nil, fmt.Errorf("%q is not a directory", dir)
	}
	outRoot, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open out-l1 root %q: %w", dir, err)
	}
	rfi, err := outRoot.Stat(".")
	if err != nil {
		_ = outRoot.Close()
		return nil, err
	}
	if !rfi.IsDir() || !os.SameFile(lfi, rfi) {
		_ = outRoot.Close()
		return nil, fmt.Errorf("-out-l1 directory %q changed during open", dir)
	}
	df, err := outRoot.Open(".")
	if err != nil {
		_ = outRoot.Close()
		return nil, err
	}
	entries, readErr := df.ReadDir(-1)
	closeErr := df.Close()
	if readErr != nil {
		_ = outRoot.Close()
		return nil, readErr
	}
	if closeErr != nil {
		_ = outRoot.Close()
		return nil, closeErr
	}
	for _, entry := range entries {
		name := entry.Name()
		if name == "LOCK" {
			continue
		}
		if strings.HasPrefix(name, ".seed-") && strings.HasSuffix(name, ".tmp") && entry.Type().IsRegular() {
			continue
		}
		_ = outRoot.Close()
		return nil, fmt.Errorf("refusing to seed non-empty L1 directory: unexpected entry %q in %q", name, dir)
	}
	return outRoot, nil
}

func openRegularInRoot(root *os.Root, name string) (*os.File, int64, error) {
	lfi, err := root.Lstat(name)
	if err != nil {
		return nil, 0, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return nil, 0, fmt.Errorf("%s: symlink not allowed", name)
	}
	if !lfi.Mode().IsRegular() {
		return nil, 0, fmt.Errorf("%s: not a regular file", name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, 0, err
	}
	ffi, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, 0, err
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(lfi, ffi) {
		_ = f.Close()
		return nil, 0, fmt.Errorf("%s: file changed during open", name)
	}
	return f, ffi.Size(), nil
}

func ensureRealDirInRoot(root *os.Root, rel string) error {
	fi, err := root.Lstat(rel)
	if errors.Is(err, os.ErrNotExist) {
		if merr := root.Mkdir(rel, 0o755); merr != nil && !errors.Is(merr, os.ErrExist) {
			return merr
		}
		fi, err = root.Lstat(rel)
	}
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("%s: symlink directory not allowed", rel)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s: not a directory", rel)
	}
	return nil
}

func verifyExistingCoverInRoot(root *os.Root, rel string, lfi os.FileInfo, expectedSHA [32]byte) error {
	if lfi.Mode()&os.ModeSymlink != 0 || !lfi.Mode().IsRegular() || lfi.Size() <= 0 {
		return fmt.Errorf("existing cover target %q is not a non-empty regular file", rel)
	}
	if lfi.Size() > maxGoldenCoverBytes {
		return fmt.Errorf("existing cover target %q size %d exceeds limit %d", rel, lfi.Size(), maxGoldenCoverBytes)
	}
	f, err := root.Open(rel)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()

	ffi, err := f.Stat()
	if err != nil {
		return err
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(lfi, ffi) {
		return fmt.Errorf("existing cover target %q changed during verification", rel)
	}

	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, maxGoldenCoverBytes+1))
	if err != nil {
		return fmt.Errorf("read existing cover target %q: %w", rel, err)
	}
	if n <= 0 || n > maxGoldenCoverBytes {
		return fmt.Errorf("existing cover target %q byte length %d out of bounds", rel, n)
	}
	var got [32]byte
	copy(got[:], h.Sum(nil))
	if got != expectedSHA {
		return fmt.Errorf("existing cover target %q sha256 mismatch: got %s, want %s",
			rel, hex.EncodeToString(got[:]), hex.EncodeToString(expectedSHA[:]))
	}
	return nil
}

func writeAtomicReadOnlyCoverInRoot(root *os.Root, shardRel, dstRel string, data []byte, expectedSHA [32]byte) (created bool, err error) {
	if lfi, serr := root.Lstat(dstRel); serr == nil {
		if verr := verifyExistingCoverInRoot(root, dstRel, lfi, expectedSHA); verr != nil {
			return false, verr
		}
		return false, nil
	} else if !errors.Is(serr, os.ErrNotExist) {
		return false, serr
	}

	var (
		tmpRel string
		f      *os.File
	)
	for range 8 {
		var rb [12]byte
		if _, rerr := rand.Read(rb[:]); rerr != nil {
			return false, fmt.Errorf("generate temp cover name: %w", rerr)
		}
		cand := shardRel + "/.cover-" + hex.EncodeToString(rb[:]) + ".tmp"
		tf, oerr := root.OpenFile(cand, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o444)
		if oerr == nil {
			tmpRel = cand
			f = tf
			break
		}
		if errors.Is(oerr, os.ErrExist) {
			continue
		}
		return false, oerr
	}
	if f == nil {
		return false, errors.New("could not allocate unique temp cover file")
	}
	published := false
	defer func() {
		if !published {
			_ = root.Remove(tmpRel)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return false, err
	}
	if err := f.Chmod(0o444); err != nil {
		_ = f.Close()
		return false, err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return false, err
	}
	if err := f.Close(); err != nil {
		return false, err
	}

	if lfi, serr := root.Lstat(dstRel); serr == nil {
		if verr := verifyExistingCoverInRoot(root, dstRel, lfi, expectedSHA); verr != nil {
			return false, verr
		}
		return false, nil
	} else if !errors.Is(serr, os.ErrNotExist) {
		return false, serr
	}

	if err := root.Rename(tmpRel, dstRel); err != nil {
		return false, err
	}
	published = true
	return true, nil
}

func writeManifestAtomicInRoot(root *os.Root, name string, m Manifest) error {
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')

	var (
		tmpName string
		f       *os.File
	)
	for range 8 {
		var rb [12]byte
		if _, rerr := rand.Read(rb[:]); rerr != nil {
			return fmt.Errorf("generate temp manifest name: %w", rerr)
		}
		cand := ".seed-manifest-" + hex.EncodeToString(rb[:]) + ".tmp"
		tf, oerr := root.OpenFile(cand, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if oerr == nil {
			tmpName = cand
			f = tf
			break
		}
		if errors.Is(oerr, os.ErrExist) {
			continue
		}
		return oerr
	}
	if f == nil {
		return errors.New("could not allocate unique temp manifest file")
	}
	published := false
	defer func() {
		if !published {
			_ = root.Remove(tmpName)
		}
	}()

	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Chmod(0o644); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := root.Rename(tmpName, name); err != nil {
		return err
	}
	published = true
	if df, err := root.Open("."); err == nil {
		_ = df.Sync()
		_ = df.Close()
	}
	return nil
}

// v2CoverPublisher validates source cover JPEGs inside coversRoot (symlink-free)
// and publishes read-only (0444) atomic copies inside the pinned outRoot so
// published covers are decoupled from mutable source inodes.
type v2CoverPublisher struct {
	coversRoot    *os.Root
	outRoot       *os.Root
	coversCreated bool
	byRel         map[string][32]byte
	uniqueSHAs    map[[32]byte]struct{}
	createdShards map[string]struct{}
	copiesCreated uint64
	deduped       uint64
}

func newV2CoverPublisher(coversRoot, outRoot *os.Root) *v2CoverPublisher {
	return &v2CoverPublisher{
		coversRoot:    coversRoot,
		outRoot:       outRoot,
		byRel:         make(map[string][32]byte),
		uniqueSHAs:    make(map[[32]byte]struct{}),
		createdShards: make(map[string]struct{}, 256),
	}
}

func (p *v2CoverPublisher) publish(relRaw string) ([32]byte, error) {
	cf := strings.TrimSpace(relRaw)
	if cf == "" {
		return [32]byte{}, nil
	}
	if p.coversRoot == nil {
		return [32]byte{}, errors.New("cover_file specified without -golden-covers-root")
	}
	if cached, found := p.byRel[cf]; found {
		p.deduped++
		return cached, nil
	}

	parts, err := validateRelCoverPath(cf)
	if err != nil {
		return [32]byte{}, err
	}
	for i := 1; i < len(parts); i++ {
		dirRel := strings.Join(parts[:i], "/")
		di, lerr := p.coversRoot.Lstat(dirRel)
		if lerr != nil {
			return [32]byte{}, lerr
		}
		if di.Mode()&os.ModeSymlink != 0 {
			return [32]byte{}, fmt.Errorf("symlink directory component %q not allowed", dirRel)
		}
		if !di.IsDir() {
			return [32]byte{}, fmt.Errorf("path component %q is not a directory", dirRel)
		}
	}

	lfi, err := p.coversRoot.Lstat(cf)
	if err != nil {
		return [32]byte{}, err
	}
	if lfi.Mode()&os.ModeSymlink != 0 {
		return [32]byte{}, errors.New("symlink cover file not allowed")
	}
	if !lfi.Mode().IsRegular() {
		return [32]byte{}, errors.New("cover file is not a regular file")
	}
	if lfi.Size() <= 0 || lfi.Size() > maxGoldenCoverBytes {
		return [32]byte{}, fmt.Errorf("cover file size %d out of bounds (1..%d)", lfi.Size(), maxGoldenCoverBytes)
	}

	f, err := p.coversRoot.Open(cf)
	if err != nil {
		return [32]byte{}, err
	}
	defer func() { _ = f.Close() }()

	ffi, err := f.Stat()
	if err != nil {
		return [32]byte{}, err
	}
	if !ffi.Mode().IsRegular() || !os.SameFile(lfi, ffi) {
		return [32]byte{}, errors.New("cover file changed during open")
	}

	data, err := io.ReadAll(io.LimitReader(f, maxGoldenCoverBytes+1))
	if err != nil {
		return [32]byte{}, err
	}
	if len(data) == 0 || len(data) > maxGoldenCoverBytes {
		return [32]byte{}, fmt.Errorf("cover byte length %d out of bounds", len(data))
	}
	if len(data) < 3 || data[0] != 0xFF || data[1] != 0xD8 || data[2] != 0xFF {
		return [32]byte{}, errors.New("cover file is not a JPEG (bad magic bytes)")
	}
	imgCfg, err := jpeg.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return [32]byte{}, fmt.Errorf("invalid JPEG header: %w", err)
	}
	if imgCfg.Width <= 0 || imgCfg.Height <= 0 ||
		imgCfg.Width > maxGoldenCoverDim || imgCfg.Height > maxGoldenCoverDim ||
		int64(imgCfg.Width)*int64(imgCfg.Height) > maxGoldenCoverPixels {
		return [32]byte{}, fmt.Errorf("invalid JPEG dimensions %dx%d", imgCfg.Width, imgCfg.Height)
	}
	if _, err := jpeg.Decode(bytes.NewReader(data)); err != nil {
		return [32]byte{}, fmt.Errorf("invalid JPEG payload: %w", err)
	}

	sum := sha256.Sum256(data)
	hexStr := hex.EncodeToString(sum[:])
	shard := hexStr[:2]
	if !p.coversCreated {
		if merr := ensureRealDirInRoot(p.outRoot, "covers"); merr != nil {
			return [32]byte{}, fmt.Errorf("mkdir covers: %w", merr)
		}
		p.coversCreated = true
	}
	shardRel := "covers/" + shard
	if _, made := p.createdShards[shard]; !made {
		if merr := ensureRealDirInRoot(p.outRoot, shardRel); merr != nil {
			return [32]byte{}, fmt.Errorf("mkdir cover shard %q: %w", shardRel, merr)
		}
		p.createdShards[shard] = struct{}{}
	}
	dstRel := shardRel + "/" + hexStr + ".jpg"

	created, err := writeAtomicReadOnlyCoverInRoot(p.outRoot, shardRel, dstRel, data, sum)
	if err != nil {
		return [32]byte{}, fmt.Errorf("publish cover %q -> %q: %w", cf, dstRel, err)
	}
	if created {
		p.copiesCreated++
	} else {
		p.deduped++
	}

	p.byRel[cf] = sum
	p.uniqueSHAs[sum] = struct{}{}
	return sum, nil
}

func decodeJSONObjectAllowUnknown(data []byte, dst any) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return errors.New("expected JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("trailing JSON data after object")
		}
		return fmt.Errorf("trailing garbage after object: %w", err)
	}
	return nil
}

func decodeStrictJSONObject(line []byte, dst any) error {
	if len(line) == 0 || line[0] != '{' {
		return errors.New("expected JSON object")
	}
	dec := json.NewDecoder(bytes.NewReader(line))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("trailing JSON data after record")
		}
		return fmt.Errorf("trailing garbage after record: %w", err)
	}
	return nil
}

func loadGoldenV2Manifest(root *os.Root, pinnedSHA string) (goldenV2InputManifest, string, int64, error) {
	f, sz, err := openRegularInRoot(root, "manifest.json")
	if err != nil {
		return goldenV2InputManifest{}, "", 0, fmt.Errorf("open manifest.json: %w", err)
	}
	defer func() { _ = f.Close() }()

	if sz <= 0 || sz > maxGoldenV2ManifestBytes {
		return goldenV2InputManifest{}, "", 0, fmt.Errorf("manifest.json size %d out of bounds (1..%d)", sz, maxGoldenV2ManifestBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxGoldenV2ManifestBytes+1))
	if err != nil {
		return goldenV2InputManifest{}, "", 0, fmt.Errorf("read manifest.json: %w", err)
	}
	if len(data) == 0 || len(data) > maxGoldenV2ManifestBytes {
		return goldenV2InputManifest{}, "", 0, fmt.Errorf("manifest.json byte length %d out of bounds", len(data))
	}

	sum := sha256.Sum256(data)
	shaHex := hex.EncodeToString(sum[:])
	if pinnedSHA != "" {
		want, err := normalizeSHA256Hex(pinnedSHA)
		if err != nil {
			return goldenV2InputManifest{}, "", 0, err
		}
		if shaHex != want {
			return goldenV2InputManifest{}, "", 0, fmt.Errorf("manifest.json sha256 mismatch: got %s, want %s", shaHex, want)
		}
	}

	var m goldenV2InputManifest
	if err := decodeJSONObjectAllowUnknown(data, &m); err != nil {
		return goldenV2InputManifest{}, "", 0, fmt.Errorf("parse manifest.json: %w", err)
	}
	if m.SchemaVersion != goldenV2InputSchemaVersion {
		return goldenV2InputManifest{}, "", 0, fmt.Errorf("manifest.json schema_version=%q, want %q", m.SchemaVersion, goldenV2InputSchemaVersion)
	}
	if len(m.Files) == 0 {
		return goldenV2InputManifest{}, "", 0, errors.New("manifest.json missing files map")
	}
	for _, name := range goldenV2RequiredFiles {
		entry, ok := m.Files[name]
		if !ok {
			return goldenV2InputManifest{}, "", 0, fmt.Errorf("manifest.json missing required file entry %q", name)
		}
		normSHA, err := normalizeSHA256Hex(entry.SHA256)
		if err != nil {
			return goldenV2InputManifest{}, "", 0, fmt.Errorf("manifest.json files[%q].sha256: %w", name, err)
		}
		if entry.Rows < 0 {
			return goldenV2InputManifest{}, "", 0, fmt.Errorf("manifest.json files[%q].rows must be >= 0, got %d", name, entry.Rows)
		}
		if entry.Bytes < 0 {
			return goldenV2InputManifest{}, "", 0, fmt.Errorf("manifest.json files[%q].bytes must be >= 0, got %d", name, entry.Bytes)
		}
		entry.SHA256 = normSHA
		m.Files[name] = entry
	}
	if m.Files["works.jsonl"].Rows == 0 {
		return goldenV2InputManifest{}, "", 0, errors.New("manifest.json refuses empty 0-work works.jsonl")
	}
	if m.Files["works.jsonl"].Rows != m.Files["reference_editions.jsonl"].Rows {
		return goldenV2InputManifest{}, "", 0, fmt.Errorf("manifest.json row count mismatch: works.jsonl=%d != reference_editions.jsonl=%d",
			m.Files["works.jsonl"].Rows, m.Files["reference_editions.jsonl"].Rows)
	}
	return m, shaHex, int64(len(data)), nil
}

func streamVerifiedJSONLFile(f *os.File, name string, expected goldenV2ManifestFile, fn func(lineNum int, line []byte) error) error {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return fmt.Errorf("%s: seek start: %w", name, err)
	}
	h := sha256.New()
	tr := io.TeeReader(f, h)
	br := bufio.NewReaderSize(tr, goldenReadBufBytes)

	var (
		scratch    []byte
		totalBytes int64
		rows       int64
	)
	for {
		line, nextScratch, rawLen, eof, rerr := readBoundedTrimmedLine(br, scratch, maxGoldenLineBytes)
		scratch = nextScratch
		totalBytes += rawLen
		if rerr != nil {
			return fmt.Errorf("%s: line %d: %w", name, rows+1, rerr)
		}
		if len(line) > 0 {
			rows++
			if fn != nil {
				if err := fn(int(rows), line); err != nil {
					return fmt.Errorf("%s: line %d: %w", name, rows, err)
				}
			}
		}
		if eof {
			break
		}
	}
	if totalBytes != expected.Bytes {
		return fmt.Errorf("%s: byte size mismatch: got %d, manifest expects %d", name, totalBytes, expected.Bytes)
	}
	if rows != expected.Rows {
		return fmt.Errorf("%s: row count mismatch: got %d, manifest expects %d", name, rows, expected.Rows)
	}
	gotSHA := hex.EncodeToString(h.Sum(nil))
	if gotSHA != expected.SHA256 {
		return fmt.Errorf("%s: sha256 mismatch: got %s, manifest expects %s", name, gotSHA, expected.SHA256)
	}
	return nil
}

func validateV2WorkKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("missing work key")
	}
	if strings.HasPrefix(trimmed, "loc:") || strings.HasPrefix(trimmed, "se:") {
		if !model.IsValidNonOLWorkKey(trimmed) {
			return "", fmt.Errorf("invalid non-OL work key %q", trimmed)
		}
		return trimmed, nil
	}
	norm := model.NormalizeOLWorkKey(trimmed)
	if norm == "" {
		return "", fmt.Errorf("invalid OL work key %q", trimmed)
	}
	return norm, nil
}

func validateV2CanonAndMergedKeys(canonRaw string, mergedRaw []string) (canonKey string, aliases []string, err error) {
	canonKey, err = validateV2WorkKey(canonRaw)
	if err != nil {
		return "", nil, fmt.Errorf("canon_key: %w", err)
	}
	if len(mergedRaw) == 0 {
		return canonKey, nil, nil
	}
	var seen map[string]struct{}
	if len(mergedRaw) > 16 {
		seen = make(map[string]struct{}, cappedPreallocHint(int64(len(mergedRaw))))
	}
	aliases = make([]string, 0, cappedPreallocHint(int64(len(mergedRaw))))
	for _, raw := range mergedRaw {
		norm, kerr := validateV2WorkKey(raw)
		if kerr != nil {
			return "", nil, fmt.Errorf("merged_keys entry %q: %w", raw, kerr)
		}
		if norm == canonKey {
			continue
		}
		dup := false
		if seen != nil {
			if _, ok := seen[norm]; ok {
				dup = true
			} else {
				seen[norm] = struct{}{}
			}
		} else {
			for _, prev := range aliases {
				if prev == norm {
					dup = true
					break
				}
			}
		}
		if dup {
			continue
		}
		aliases = append(aliases, norm)
	}
	if len(aliases) == 0 {
		aliases = nil
	}
	return canonKey, aliases, nil
}

func derefStr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

func validateV2Taxonomy(rec *goldenV2WorkRecord, canReconcileMergedLOC bool) (model.ReadingProfile, model.ToneMask, model.GenreThemeMask, bool, error) {
	if rec.Taxonomy == nil {
		return 0, 0, 0, false, errors.New("missing required taxonomy object")
	}
	tax := rec.Taxonomy

	var profile model.ReadingProfile
	axes := [...]struct {
		axis model.ProfileAxis
		raw  string
	}{
		{model.AxisDemand, derefStr(tax.Demand)},
		{model.AxisPace, derefStr(tax.Pace)},
		{model.AxisContinuity, derefStr(tax.Continuity)},
		{model.AxisEmotionalWeight, derefStr(tax.EmotionalWeight)},
	}
	for _, item := range axes {
		s := strings.TrimSpace(item.raw)
		if s == "" {
			continue
		}
		val, ok := model.ParseAxisValue(item.axis, s)
		if !ok {
			return 0, 0, 0, false, fmt.Errorf("invalid %s label %q", item.axis.String(), item.raw)
		}
		profile = profile.WithAxis(item.axis, val)
	}
	if tax.ReadingProfileU8 == nil {
		return 0, 0, 0, false, errors.New("missing required taxonomy.reading_profile_u8")
	}
	if model.ReadingProfile(*tax.ReadingProfileU8) != profile {
		return 0, 0, 0, false, fmt.Errorf("taxonomy.reading_profile_u8 mismatch: got 0x%02x (%d), labels encode 0x%02x (%d)",
			*tax.ReadingProfileU8, *tax.ReadingProfileU8, uint8(profile), uint8(profile))
	}

	var toneMask model.ToneMask
	for _, raw := range tax.Tones {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		bit, ok := model.ParseTone(s)
		if !ok {
			return 0, 0, 0, false, fmt.Errorf("invalid tone label %q", raw)
		}
		toneMask |= bit
	}
	if !toneMask.Valid() {
		return 0, 0, 0, false, fmt.Errorf("tone labels exceed 5-bit mask or 2-tone limit: 0x%02x", uint8(toneMask))
	}
	if tax.ToneMaskU8 == nil {
		return 0, 0, 0, false, errors.New("missing required taxonomy.tone_mask_u8")
	}
	rawTone := model.ToneMask(*tax.ToneMaskU8)
	if rawTone > model.AllTonesMask {
		return 0, 0, 0, false, fmt.Errorf("taxonomy.tone_mask_u8 out of range: %d", *tax.ToneMaskU8)
	}
	if !rawTone.Valid() {
		return 0, 0, 0, false, fmt.Errorf("taxonomy.tone_mask_u8 exceeds 2-tone limit: 0x%02x", uint8(rawTone))
	}
	if rawTone != toneMask {
		return 0, 0, 0, false, fmt.Errorf("taxonomy.tone_mask_u8 mismatch: got 0x%02x, labels encode 0x%02x", uint8(rawTone), uint8(toneMask))
	}

	var kindMask model.GenreThemeMask
	if k := strings.TrimSpace(derefStr(rec.Kind)); k != "" && !strings.EqualFold(k, "unknown") {
		bit, ok := model.ParseGenreTheme(k)
		if !ok || bit&model.KindMask == 0 || bit&^model.KindMask != 0 {
			return 0, 0, 0, false, fmt.Errorf("invalid kind label %q", derefStr(rec.Kind))
		}
		kindMask = bit
	}

	var gsfMask model.GenreThemeMask
	for _, raw := range rec.GSFLabels {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		bit, ok := model.ParseGenreTheme(s)
		if !ok || bit&model.KindMask != 0 {
			return 0, 0, 0, false, fmt.Errorf("invalid gsf_label %q", raw)
		}
		gsfMask |= bit
	}

	if rec.GSFMaskU32 == nil {
		return 0, 0, 0, false, errors.New("missing required gsf_mask_u32")
	}
	rawGSF := model.GenreThemeMask(*rec.GSFMaskU32)
	if !rawGSF.Valid() {
		return 0, 0, 0, false, fmt.Errorf("gsf_mask_u32 out of range: %d", *rec.GSFMaskU32)
	}
	if rawGSF&model.KindMask != 0 {
		return 0, 0, 0, false, fmt.Errorf("gsf_mask_u32 must not set kind bits 0..1: 0x%08x", uint32(rawGSF))
	}
	if rawGSF != gsfMask {
		return 0, 0, 0, false, fmt.Errorf("gsf_mask_u32 mismatch: got 0x%08x, gsf_labels encode 0x%08x", uint32(rawGSF), uint32(gsfMask))
	}

	genreMask := kindMask | gsfMask
	if !genreMask.Valid() {
		return 0, 0, 0, false, fmt.Errorf("genre_theme_mask exceeds 27-bit mask: 0x%08x", uint32(genreMask))
	}
	if tax.GenreThemeMaskU32 == nil {
		return 0, 0, 0, false, errors.New("missing required taxonomy.genre_theme_mask_u32")
	}
	rawGenre := model.GenreThemeMask(*tax.GenreThemeMaskU32)
	if !rawGenre.Valid() {
		return 0, 0, 0, false, fmt.Errorf("taxonomy.genre_theme_mask_u32 out of range: %d", *tax.GenreThemeMaskU32)
	}
	reconciled := false
	if rawGenre != genreMask {
		if !canReconcileMergedLOC {
			return 0, 0, 0, false, fmt.Errorf("taxonomy.genre_theme_mask_u32 mismatch: got 0x%08x, kind|gsf_labels encode 0x%08x", uint32(rawGenre), uint32(genreMask))
		}
		// Stage 3 netnew_spl_loc twin merges updated top-level kind/gsf_labels/gsf_mask_u32
		// while leaving taxonomy.genre_theme_mask_u32 stale on 58 merged loc: rows.
		// Prefer the verified top-level kind|gsf_mask_u32 and record reconciliation.
		reconciled = true
	}

	return profile, toneMask, genreMask, reconciled, nil
}

func isGoldenV2CoverLocked(coverSource string, coverLocked *bool) bool {
	if coverSource == "standard_ebooks_style_b" || coverSource == "curated_style_b" {
		return true
	}
	return coverLocked != nil && *coverLocked
}

func runGoldenV2(cfg Config, start time.Time) (Manifest, error) {
	if _, err := checkStrictEmptyGoldenV2Target(cfg.OutL1Dir); err != nil {
		return Manifest{}, err
	}

	srcInfo, err := os.Stat(cfg.GoldenV2Dir)
	if err != nil {
		return Manifest{}, fmt.Errorf("golden-v2 %q: %w", cfg.GoldenV2Dir, err)
	}
	if !srcInfo.IsDir() {
		return Manifest{}, fmt.Errorf("golden-v2 %q is not a directory", cfg.GoldenV2Dir)
	}
	srcRoot, err := os.OpenRoot(cfg.GoldenV2Dir)
	if err != nil {
		return Manifest{}, fmt.Errorf("open golden-v2 root %q: %w", cfg.GoldenV2Dir, err)
	}
	defer func() { _ = srcRoot.Close() }()

	var coversRoot *os.Root
	if cfg.GoldenCoversRoot != "" {
		fi, err := os.Stat(cfg.GoldenCoversRoot)
		if err != nil {
			return Manifest{}, fmt.Errorf("golden-covers-root %q: %w", cfg.GoldenCoversRoot, err)
		}
		if !fi.IsDir() {
			return Manifest{}, fmt.Errorf("golden-covers-root %q is not a directory", cfg.GoldenCoversRoot)
		}
		coversRoot, err = os.OpenRoot(cfg.GoldenCoversRoot)
		if err != nil {
			return Manifest{}, fmt.Errorf("open golden-covers-root %q: %w", cfg.GoldenCoversRoot, err)
		}
		defer func() { _ = coversRoot.Close() }()
	}

	// Step 0: Load & verify manifest.json, then open and verify all 5 required JSONL files
	// via the same symlink-free os.Root file descriptors before touching OutL1Dir.
	inManifest, manifestSHA, manifestBytes, err := loadGoldenV2Manifest(srcRoot, cfg.GoldenV2ManifestSHA256)
	if err != nil {
		return Manifest{}, fmt.Errorf("golden-v2 manifest: %w", err)
	}

	openFiles := make(map[string]*os.File, len(goldenV2RequiredFiles))
	defer func() {
		for _, f := range openFiles {
			if f != nil {
				_ = f.Close()
			}
		}
	}()
	for _, name := range goldenV2RequiredFiles {
		f, _, oerr := openRegularInRoot(srcRoot, name)
		if oerr != nil {
			return Manifest{}, fmt.Errorf("golden-v2 open %s: %w", name, oerr)
		}
		openFiles[name] = f
		if verr := streamVerifiedJSONLFile(f, name, inManifest.Files[name], nil); verr != nil {
			return Manifest{}, fmt.Errorf("golden-v2 verify %w", verr)
		}
	}
	totalWorks := inManifest.Files["works.jsonl"].Rows
	if cfg.Progress > 0 {
		log.Printf("hb-seed: golden-v2 preflight verified (%d works, %d isbn_aliases, %d title_aliases, %d key_overrides)",
			totalWorks, inManifest.Files["isbn_aliases.jsonl"].Rows,
			inManifest.Files["title_aliases.jsonl"].Rows, inManifest.Files["key_overrides.jsonl"].Rows)
	}

	gs := GoldenV2ManifestStats{
		SchemaVersion:       goldenV2OutputSchemaVersion,
		SourceDir:           cfg.GoldenV2Dir,
		SourceStage:         inManifest.Stage,
		SourceSealedAt:      inManifest.SealedAt,
		InputManifestSHA256: manifestSHA,
		CoversRoot:          cfg.GoldenCoversRoot,
		FileSHA256s:         make(map[string]string, len(goldenV2RequiredFiles)),
	}
	for _, name := range goldenV2RequiredFiles {
		gs.FileSHA256s[name] = inManifest.Files[name].SHA256
	}

	// Pass 1a: Load reference_editions.jsonl keyed by canon_key.
	refByCanon := make(map[string]*goldenV2RefEdition, cappedPreallocHint(totalWorks))
	err = streamVerifiedJSONLFile(openFiles["reference_editions.jsonl"], "reference_editions.jsonl", inManifest.Files["reference_editions.jsonl"], func(_ int, line []byte) error {
		var rec goldenV2RefEditionRecord
		if derr := decodeStrictJSONObject(line, &rec); derr != nil {
			return fmt.Errorf("malformed JSON: %w", derr)
		}
		canonKey, kerr := validateV2WorkKey(rec.CanonKey)
		if kerr != nil {
			return fmt.Errorf("canon_key: %w", kerr)
		}
		if _, dup := refByCanon[canonKey]; dup {
			return fmt.Errorf("duplicate reference_edition canon_key %q", canonKey)
		}
		var bestISBN uint64
		var hasBestISBN bool
		if rawISBN := strings.TrimSpace(derefStr(rec.BestPrintISBN13)); rawISBN != "" {
			canon13, ok := model.CanonicalISBN13Uint64(rawISBN)
			if !ok {
				return fmt.Errorf("invalid best_print_isbn13 %q for %s", rawISBN, canonKey)
			}
			bestISBN = canon13
			hasBestISBN = true
		}
		var pages uint32
		if rec.MedianPages != nil {
			pages = *rec.MedianPages
		}
		refByCanon[canonKey] = &goldenV2RefEdition{
			bestPrintISBN13:  bestISBN,
			hasBestPrintISBN: hasBestISBN,
			medianPages:      pages,
			pagesSuspect:     rec.PagesSuspect,
		}
		return nil
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("golden-v2 pass 1 (reference_editions): %w", err)
	}

	// Re-check strict emptiness right before NewSeedBuilderV2 acquires LOCK,
	// then pin outRoot and re-verify under the lock.
	if _, err := checkStrictEmptyGoldenV2Target(cfg.OutL1Dir); err != nil {
		return Manifest{}, err
	}
	b, err := store.NewSeedBuilderV2(cfg.OutL1Dir)
	if err != nil {
		return Manifest{}, fmt.Errorf("golden-v2 seed builder: %w", err)
	}
	snapshotPublished := false
	var outRoot *os.Root
	defer func() {
		if !snapshotPublished {
			_ = b.Abort()
			if outRoot != nil {
				_ = outRoot.RemoveAll("covers")
			}
		}
		if outRoot != nil {
			_ = outRoot.Close()
		}
	}()

	outRoot, err = openAndVerifyLockedGoldenV2OutRoot(cfg.OutL1Dir)
	if err != nil {
		return Manifest{}, fmt.Errorf("golden-v2 verify output dir: %w", err)
	}

	// Pass 2: Stream works.jsonl -> b.AddWork, enforcing exact 1:1 join with reference_editions.
	workIDByCanon := make(map[string]uint32, cappedPreallocHint(totalWorks))
	validWorkKeys := make(map[string]struct{}, cappedPreallocHint(totalWorks))
	stagedWorks := make([]goldenV2StagedWork, 0, cappedPreallocHint(totalWorks))
	err = streamVerifiedJSONLFile(openFiles["works.jsonl"], "works.jsonl", inManifest.Files["works.jsonl"], func(lineNum int, line []byte) error {
		var rec goldenV2WorkRecord
		if derr := decodeStrictJSONObject(line, &rec); derr != nil {
			return fmt.Errorf("malformed JSON: %w", derr)
		}
		canonKey, aliases, kerr := validateV2CanonAndMergedKeys(rec.CanonKey, rec.MergedKeys)
		if kerr != nil {
			return kerr
		}
		refEd, found := refByCanon[canonKey]
		if !found {
			return fmt.Errorf("work %q missing from reference_editions.jsonl", canonKey)
		}
		if refEd.used {
			return fmt.Errorf("duplicate work canon_key %q", canonKey)
		}
		refEd.used = true

		title := strings.TrimSpace(rec.Title)
		if title == "" {
			return fmt.Errorf("work %q missing title", canonKey)
		}
		canReconcile := rec.Source == "netnew_spl_loc" && strings.HasPrefix(canonKey, "loc:") && len(aliases) > 0
		profile, toneMask, genreMask, reconciled, terr := validateV2Taxonomy(&rec, canReconcile)
		if terr != nil {
			return fmt.Errorf("work %q taxonomy: %w", canonKey, terr)
		}
		if reconciled {
			gs.TaxonomyMaskReconciled++
		}

		var authors []string
		for _, a := range rec.Authors {
			if t := strings.TrimSpace(a); t != "" {
				authors = append(authors, t)
			}
		}

		var yr int16
		if rec.Year != nil {
			yr = *rec.Year
		}
		switch {
		case yr < 0:
			gs.BCWorks++
		case yr == 0:
			gs.ZeroYearWorks++
		}
		if profile == 0 {
			gs.BlankProfileWorks++
			if toneMask == 0 && genreMask == 0 {
				gs.AllBlankTaxonomyWorks++
			}
		}
		switch {
		case strings.HasPrefix(canonKey, "loc:"):
			gs.SPLLOCWorks++
		case strings.HasPrefix(canonKey, "se:"):
			gs.SENetNewWorks++
		default:
			gs.OLWorks++
		}

		pages := refEd.medianPages
		if refEd.pagesSuspect {
			gs.PagesSuspectWorks++
			if pages > 0 {
				gs.PagesSuspectCleared++
			}
			pages = 0
		}

		coverSource := strings.TrimSpace(derefStr(rec.CoverSource))
		coverFile := strings.TrimSpace(derefStr(rec.CoverFile))
		locked := isGoldenV2CoverLocked(coverSource, rec.CoverLocked)
		var flags uint8
		if locked {
			if coverFile == "" {
				return fmt.Errorf("cover-locked work %q missing required cover_file", canonKey)
			}
			flags |= model.WorkFlagCoverLocked
			gs.LockedCovers++
		}

		rank := rec.Rank
		if rank <= 0 {
			rank = lineNum
		}
		pop := seedPopularityFromRank(uint64(rank), uint64(totalWorks))

		w := model.Work{
			Key:            canonKey,
			Title:          title,
			Authors:        authors,
			Year:           yr,
			ReadingProfile: profile,
			ToneMask:       toneMask,
			GenreThemes:    genreMask,
			MedianPages:    pages,
			SeedPopularity: pop,
			MergedOLKeys:   aliases,
			Flags:          flags,
		}
		workID, aerr := b.AddWork(w)
		if aerr != nil {
			return fmt.Errorf("AddWork %s: %w", canonKey, aerr)
		}
		gs.Aliases += uint64(len(aliases))
		workIDByCanon[canonKey] = workID
		validWorkKeys[canonKey] = struct{}{}
		for _, alias := range aliases {
			validWorkKeys[alias] = struct{}{}
		}
		stagedWorks = append(stagedWorks, goldenV2StagedWork{
			workID:           workID,
			title:            title,
			coverFile:        coverFile,
			bestPrintISBN13:  refEd.bestPrintISBN13,
			hasBestPrintISBN: refEd.hasBestPrintISBN,
			pageCount:        pages,
			coverLocked:      locked,
		})
		return nil
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("golden-v2 pass 2 (works): %w", err)
	}
	for canonKey, refEd := range refByCanon {
		if !refEd.used {
			return Manifest{}, fmt.Errorf("golden-v2 pass 2: unreferenced reference_edition canon_key %q", canonKey)
		}
	}
	refByCanon = nil
	if cfg.Progress > 0 {
		log.Printf("hb-seed: golden-v2 pass 2 works done (%d works, %d aliases, %d locked_covers, %d pages_suspect_cleared)",
			len(stagedWorks), gs.Aliases, gs.LockedCovers, gs.PagesSuspectCleared)
	}

	// Pass 1b: Stream isbn_aliases.jsonl to build canonical ISBN-13 -> WorkID ownership map.
	isbnRows := inManifest.Files["isbn_aliases.jsonl"].Rows
	isbnOwner := make(map[uint64]uint32, cappedPreallocHint(isbnRows))
	stagedISBNAliases := make([]goldenV2ISBNAlias, 0, cappedPreallocHint(isbnRows))
	err = streamVerifiedJSONLFile(openFiles["isbn_aliases.jsonl"], "isbn_aliases.jsonl", inManifest.Files["isbn_aliases.jsonl"], func(_ int, line []byte) error {
		var rec goldenV2ISBNAliasRecord
		if derr := decodeStrictJSONObject(line, &rec); derr != nil {
			return fmt.Errorf("malformed JSON: %w", derr)
		}
		canon13, ok := model.CanonicalISBN13Uint64(rec.ISBN13)
		if !ok {
			return fmt.Errorf("invalid isbn13 %q", rec.ISBN13)
		}
		canonKey, kerr := validateV2WorkKey(rec.CanonKey)
		if kerr != nil {
			return fmt.Errorf("canon_key: %w", kerr)
		}
		workID, found := workIDByCanon[canonKey]
		if !found {
			return fmt.Errorf("dangling isbn_alias canon_key %q for isbn13 %s", canonKey, rec.ISBN13)
		}
		if prevWorkID, dup := isbnOwner[canon13]; dup {
			return fmt.Errorf("duplicate isbn_alias %d (works %d and %d)", canon13, prevWorkID, workID)
		}
		isbnOwner[canon13] = workID
		stagedISBNAliases = append(stagedISBNAliases, goldenV2ISBNAlias{
			isbn13: canon13,
			workID: workID,
		})
		return nil
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("golden-v2 pass 1 (isbn_aliases): %w", err)
	}

	// Semantic pre-validation of title_aliases.jsonl and key_overrides.jsonl BEFORE
	// publishing any cover files to outRoot/covers/.
	err = streamVerifiedJSONLFile(openFiles["title_aliases.jsonl"], "title_aliases.jsonl", inManifest.Files["title_aliases.jsonl"], func(_ int, line []byte) error {
		var rec goldenV2TitleAliasRecord
		if derr := decodeStrictJSONObject(line, &rec); derr != nil {
			return fmt.Errorf("malformed JSON: %w", derr)
		}
		if _, ok := model.ParseTitleAliasKind(rec.AliasKind); !ok {
			return fmt.Errorf("invalid alias_kind %q", rec.AliasKind)
		}
		canonKey, kerr := validateV2WorkKey(rec.CanonKey)
		if kerr != nil {
			return fmt.Errorf("canon_key: %w", kerr)
		}
		if _, found := workIDByCanon[canonKey]; !found {
			return fmt.Errorf("dangling title_alias canon_key %q", canonKey)
		}
		normTitle := catalog.FoldMatch(rec.NormTitle)
		if normTitle == "" {
			return fmt.Errorf("empty folded norm_title from %q", rec.NormTitle)
		}
		if len(normTitle) > store.MaxTitleAliasTitleBytes {
			return fmt.Errorf("folded norm_title exceeds %d bytes", store.MaxTitleAliasTitleBytes)
		}
		normAuthor := catalog.FoldMatch(rec.NormAuthor)
		if len(normAuthor) > store.MaxTitleAliasAuthorBytes {
			return fmt.Errorf("folded norm_author exceeds %d bytes", store.MaxTitleAliasAuthorBytes)
		}
		return nil
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("golden-v2 pre-validate (title_aliases): %w", err)
	}

	overrideRows := inManifest.Files["key_overrides.jsonl"].Rows
	stagedKeyOverrides := make([]model.KeyOverride, 0, cappedPreallocHint(overrideRows))
	seenOverrideFrom := make(map[string]struct{}, cappedPreallocHint(overrideRows))
	err = streamVerifiedJSONLFile(openFiles["key_overrides.jsonl"], "key_overrides.jsonl", inManifest.Files["key_overrides.jsonl"], func(_ int, line []byte) error {
		var rec goldenV2KeyOverrideRecord
		if derr := decodeStrictJSONObject(line, &rec); derr != nil {
			return fmt.Errorf("malformed JSON: %w", derr)
		}
		fromKey, ferr := validateV2WorkKey(rec.FromKey)
		if ferr != nil {
			return fmt.Errorf("from_key: %w", ferr)
		}
		toKey, terr := validateV2WorkKey(rec.ToKey)
		if terr != nil {
			return fmt.Errorf("to_key: %w", terr)
		}
		ov := model.KeyOverride{
			FromKey:            fromKey,
			ToKey:              toKey,
			Rule:               strings.TrimSpace(rec.Rule),
			RequiresAuthor:     strings.TrimSpace(rec.RequiresAuthor),
			ExcludesDerivative: rec.ExcludesDerivative,
		}
		if verr := ov.Validate(); verr != nil {
			return verr
		}
		if _, found := validWorkKeys[ov.ToKey]; !found {
			return fmt.Errorf("key override ToKey %q does not match any added work", ov.ToKey)
		}
		if _, dup := seenOverrideFrom[ov.FromKey]; dup {
			return fmt.Errorf("duplicate key override FromKey %q", ov.FromKey)
		}
		seenOverrideFrom[ov.FromKey] = struct{}{}
		stagedKeyOverrides = append(stagedKeyOverrides, ov)
		return nil
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("golden-v2 pre-validate (key_overrides): %w", err)
	}
	validWorkKeys = nil
	seenOverrideFrom = nil

	// Pass 3a: Publish read-only cover copies inside pinned outRoot & emit exactly
	// 1 ReferenceEdition per work -> b.AddEdition.
	cp := newV2CoverPublisher(coversRoot, outRoot)
	for i := range stagedWorks {
		sw := &stagedWorks[i]
		coverSHA, cerr := cp.publish(sw.coverFile)
		if cerr != nil {
			return Manifest{}, fmt.Errorf("golden-v2 pass 3 (work %d cover %q): %w", sw.workID, sw.coverFile, cerr)
		}
		if sw.coverLocked && coverSHA == [32]byte{} {
			return Manifest{}, fmt.Errorf("golden-v2 pass 3: cover-locked work %d resolved empty cover hash", sw.workID)
		}

		var edISBN13, edISBN10 string
		if sw.hasBestPrintISBN {
			if owner, exists := isbnOwner[sw.bestPrintISBN13]; exists && owner == sw.workID {
				edISBN13 = strconv.FormatUint(sw.bestPrintISBN13, 10)
				gs.UniqueRefISBN13s++
				if i10, has10 := model.ISBN13To10(edISBN13); has10 {
					edISBN10 = i10
					gs.UniqueRefISBN10s++
				}
			} else {
				gs.SuppressedRefISBNs++
			}
		}
		if edISBN13 == "" {
			gs.IdentifierFreeRefEditions++
		}

		ed := model.Edition{
			WorkID:      sw.workID,
			Title:       sw.title,
			ISBN13:      edISBN13,
			ISBN10:      edISBN10,
			PageCount:   sw.pageCount,
			CoverSHA256: coverSHA,
			Flags:       model.EditionFlagReference,
		}
		if _, aerr := b.AddEdition(ed); aerr != nil {
			return Manifest{}, fmt.Errorf("golden-v2 pass 3 (AddEdition work %d): %w", sw.workID, aerr)
		}
	}
	gs.CoversLinked = 0
	gs.CoversCopied = cp.copiesCreated
	gs.CoversDeduped = cp.deduped
	gs.UniqueCoverSHA256s = uint64(len(cp.uniqueSHAs))
	isbnOwner = nil
	stagedWorks = nil
	cp = nil
	if cfg.Progress > 0 {
		log.Printf("hb-seed: golden-v2 pass 3 editions done (ref_isbns=%d suppressed_ref_isbns=%d covers_copied=%d covers_deduped=%d)",
			gs.UniqueRefISBN13s, gs.SuppressedRefISBNs, gs.CoversCopied, gs.CoversDeduped)
	}

	// Pass 3b: Emit b.AddWorkMeta in strictly ascending WorkID order (file order).
	// WorkMeta.Classification remains empty because SeedBuilder.AddWorkMeta requires
	// empty Classification; validated taxonomy bitmasks live directly on Work.
	var metaWorkID uint32
	err = streamVerifiedJSONLFile(openFiles["works.jsonl"], "works.jsonl", inManifest.Files["works.jsonl"], func(_ int, line []byte) error {
		var rec goldenV2WorkRecord
		if derr := decodeStrictJSONObject(line, &rec); derr != nil {
			return fmt.Errorf("malformed JSON: %w", derr)
		}
		metaWorkID++
		desc := strings.TrimSpace(derefStr(rec.Description))
		var subjs []string
		for _, s := range rec.Subjects {
			if t := strings.TrimSpace(s); t != "" {
				subjs = append(subjs, t)
			}
		}
		if desc == "" && len(subjs) == 0 {
			return nil
		}
		return b.AddWorkMeta(model.WorkMeta{
			WorkID:      metaWorkID,
			Description: desc,
			Subjects:    subjs,
		})
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("golden-v2 pass 3 (work meta): %w", err)
	}

	// Pass 4a: Emit isbn_aliases -> b.AddISBNAlias.
	for _, entry := range stagedISBNAliases {
		if aerr := b.AddISBNAlias(entry.isbn13, entry.workID); aerr != nil {
			return Manifest{}, fmt.Errorf("golden-v2 pass 4 (AddISBNAlias %d -> work %d): %w", entry.isbn13, entry.workID, aerr)
		}
	}
	stagedISBNAliases = nil

	// Pass 4b: Stream title_aliases.jsonl -> foldMatch -> dedup -> b.AddTitleAlias.
	seenTitleAliases := make(map[goldenV2TitleAliasKey]struct{}, cappedPreallocHint(inManifest.Files["title_aliases.jsonl"].Rows))
	err = streamVerifiedJSONLFile(openFiles["title_aliases.jsonl"], "title_aliases.jsonl", inManifest.Files["title_aliases.jsonl"], func(_ int, line []byte) error {
		var rec goldenV2TitleAliasRecord
		if derr := decodeStrictJSONObject(line, &rec); derr != nil {
			return fmt.Errorf("malformed JSON: %w", derr)
		}
		kind, ok := model.ParseTitleAliasKind(rec.AliasKind)
		if !ok {
			return fmt.Errorf("invalid alias_kind %q", rec.AliasKind)
		}
		canonKey, kerr := validateV2WorkKey(rec.CanonKey)
		if kerr != nil {
			return fmt.Errorf("canon_key: %w", kerr)
		}
		workID, found := workIDByCanon[canonKey]
		if !found {
			return fmt.Errorf("dangling title_alias canon_key %q", canonKey)
		}
		normTitle := catalog.FoldMatch(rec.NormTitle)
		if normTitle == "" {
			return fmt.Errorf("empty folded norm_title from %q", rec.NormTitle)
		}
		normAuthor := catalog.FoldMatch(rec.NormAuthor)
		dedupKey := goldenV2TitleAliasKey{
			title:  normTitle,
			author: normAuthor,
			workID: workID,
			kind:   kind,
		}
		if _, dup := seenTitleAliases[dedupKey]; dup {
			gs.TitleAliasesDeduped++
			return nil
		}
		seenTitleAliases[dedupKey] = struct{}{}
		return b.AddTitleAlias(normTitle, normAuthor, workID, kind)
	})
	if err != nil {
		return Manifest{}, fmt.Errorf("golden-v2 pass 4 (title_aliases): %w", err)
	}
	seenTitleAliases = nil

	// Pass 4c: Emit pre-validated key_overrides -> b.AddKeyOverride.
	for _, ov := range stagedKeyOverrides {
		if aerr := b.AddKeyOverride(ov); aerr != nil {
			return Manifest{}, fmt.Errorf("golden-v2 pass 4 (AddKeyOverride %s): %w", ov.FromKey, aerr)
		}
	}
	stagedKeyOverrides = nil

	stats, err := b.Close()
	if err != nil {
		return Manifest{}, fmt.Errorf("golden-v2 finalize snapshot: %w", err)
	}
	snapshotPublished = true

	gs.Works = stats.Works
	gs.ReferenceEditions = stats.Editions
	gs.WorkMetas = stats.WorkMetas
	gs.ISBNAliases = stats.ISBNAliases
	gs.TitleAliases = stats.TitleAliases
	gs.KeyOverrides = stats.KeyOverrides

	var m Manifest
	m.SchemaVersion = goldenV2OutputSchemaVersion
	m.BuildTimestamp = start.Format(time.RFC3339)
	m.DurationMS = time.Since(start).Milliseconds()
	m.Inputs = map[string]InputFileInfo{
		"manifest.json": {
			Path:  filepath.Join(cfg.GoldenV2Dir, "manifest.json"),
			Bytes: manifestBytes,
		},
	}
	for _, name := range goldenV2RequiredFiles {
		m.Inputs[name] = InputFileInfo{
			Path:  filepath.Join(cfg.GoldenV2Dir, name),
			Bytes: inManifest.Files[name].Bytes,
		}
	}
	m.L1 = &L1ManifestStats{
		Dir:           cfg.OutL1Dir,
		Works:         stats.Works,
		Editions:      stats.Editions,
		WorkMetas:     stats.WorkMetas,
		ISBNAliases:   stats.ISBNAliases,
		TitleAliases:  stats.TitleAliases,
		KeyOverrides:  stats.KeyOverrides,
		SnapshotBytes: stats.SnapshotBytes,
		LSN:           stats.LSN,
	}
	m.GoldenV2 = &gs

	if err := writeManifestAtomicInRoot(outRoot, "seed-manifest.json", m); err != nil {
		return Manifest{}, fmt.Errorf("write seed-manifest.json: %w", err)
	}
	return m, nil
}
