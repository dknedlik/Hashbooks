package main

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"math"
	"math/rand/v2"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

func makeTestCSRF(seed byte) [32]byte {
	var out [32]byte
	for i := range out {
		out[i] = seed + byte(i)
	}
	return out
}

func buildTestCorpus(t *testing.T, cookieSecure bool) *Corpus {
	t.Helper()

	c := &Corpus{
		Meta: CorpusMeta{
			Seed:            42,
			CreatedUnix:     1700000123,
			ActiveUsers:     5,
			ColdStubUsers:   1,
			HasL2Queries:    true,
			CookieSecure:    cookieSecure,
			DefaultPassword: "default-load-password",
		},
		Canary: CanaryAccount{
			UserID:       999,
			Handle:       "canary_user",
			SessionToken: "canary_sid_token",
			CSRFSecret:   makeTestCSRF(0xa0),
			AccessToken:  "hb_canary_mcp_token",
			Password:     "canary-pass",
		},
		PopularWorks: []CatalogWork{
			{WorkID: 101, EditionID: 201},
			{WorkID: 102, EditionID: 0},
		},
		L1Queries: []string{"dune", "the hobbit", "foundation"},
		L2Queries: []string{"project hail mary", "neuromancer"},
		L2ISBNs:   []string{"9780441172719", "9780593135204"},
		CoverKeys: [][32]byte{
			makeTestCSRF(0x11),
			makeTestCSRF(0x22),
		},
	}

	users := []CorpusUserInput{
		{
			ID:           1,
			Handle:       "dormant_1",
			Bucket:       BucketDormant,
			SessionToken: "sid_dormant",
			CSRFSecret:   makeTestCSRF(1),
			HasPassword:  true, // uses Meta.DefaultPassword
			WorkIDs:      []uint32{10},
		},
		{
			ID:           2,
			Handle:       "casual_2",
			Bucket:       BucketCasual,
			SessionToken: "sid_casual",
			CSRFSecret:   makeTestCSRF(2),
			HasPassword:  true,
			Password:     "custom-pass-2",
			MCPToken:     "hb_mcp_casual",
			WorkIDs:      []uint32{20, 21},
		},
		{
			ID:           3,
			Handle:       "avid_3",
			Bucket:       BucketAvid,
			SessionToken: "sid_avid",
			CSRFSecret:   makeTestCSRF(3),
			MCPToken:     "hb_mcp_avid",
			WorkIDs:      []uint32{30, 31, 32},
		},
		{
			ID:           4,
			Handle:       "power_4",
			Bucket:       BucketPower,
			SessionToken: "sid_power",
			CSRFSecret:   makeTestCSRF(4),
			WorkIDs:      []uint32{40, 41, 42, 43},
		},
		{
			ID:       5,
			Handle:   "whale_5",
			Bucket:   BucketWhale,
			Password: "whale-no-session-pass", // sets UserFlagHasPassword without session
			WorkIDs:  []uint32{50, 51, 52, 53, 54},
		},
		{
			ID:           6,
			Handle:       "stub_6",
			Bucket:       BucketStub,
			SessionToken: "sid_stub",
			CSRFSecret:   makeTestCSRF(6),
			WorkIDs:      []uint32{60},
		},
	}

	for i, u := range users {
		idx, err := c.AddUser(u)
		if err != nil {
			t.Fatalf("AddUser(%d): %v", i, err)
		}
		if idx != i {
			t.Fatalf("AddUser(%d) returned index %d, want %d", i, idx, i)
		}
	}
	return c
}

func assertCorpusEqual(t *testing.T, got, want *Corpus) {
	t.Helper()

	if got.Meta != want.Meta {
		t.Fatalf("Meta mismatch:\n got: %+v\nwant: %+v", got.Meta, want.Meta)
	}
	if got.Canary != want.Canary {
		t.Fatalf("Canary mismatch:\n got: %+v\nwant: %+v", got.Canary, want.Canary)
	}
	if got.SessionCookieName() != want.SessionCookieName() {
		t.Fatalf("SessionCookieName() = %q, want %q", got.SessionCookieName(), want.SessionCookieName())
	}
	if got.UserCount() != want.UserCount() {
		t.Fatalf("UserCount() = %d, want %d", got.UserCount(), want.UserCount())
	}
	for i := range want.Users {
		gu, wu := got.Users[i], want.Users[i]
		if gu.ID != wu.ID || gu.Bucket != wu.Bucket || gu.Flags != wu.Flags {
			t.Fatalf("user %d header mismatch: got %+v, want %+v", i, gu, wu)
		}
		if got.UserHandle(i) != want.UserHandle(i) {
			t.Fatalf("user %d handle = %q, want %q", i, got.UserHandle(i), want.UserHandle(i))
		}
		if got.UserSessionToken(i) != want.UserSessionToken(i) {
			t.Fatalf("user %d session = %q, want %q", i, got.UserSessionToken(i), want.UserSessionToken(i))
		}
		if wu.Flags&UserFlagHasSession != 0 {
			if got.UserCSRFSecret(i) != want.UserCSRFSecret(i) {
				t.Fatalf("user %d CSRF mismatch", i)
			}
		} else if got.UserCSRFSecret(i) != ([32]byte{}) {
			t.Fatalf("user %d without session should have zero CSRF secret", i)
		}
		if got.UserMCPToken(i) != want.UserMCPToken(i) {
			t.Fatalf("user %d MCP token = %q, want %q", i, got.UserMCPToken(i), want.UserMCPToken(i))
		}
		if got.UserPassword(i) != want.UserPassword(i) {
			t.Fatalf("user %d password = %q, want %q", i, got.UserPassword(i), want.UserPassword(i))
		}
		if !reflect.DeepEqual(got.UserWorkIDs(i), want.UserWorkIDs(i)) {
			t.Fatalf("user %d work IDs = %v, want %v", i, got.UserWorkIDs(i), want.UserWorkIDs(i))
		}
	}

	if !reflect.DeepEqual(got.ActiveIndices, want.ActiveIndices) {
		t.Fatalf("ActiveIndices = %v, want %v", got.ActiveIndices, want.ActiveIndices)
	}
	if !reflect.DeepEqual(got.AuthIndices, want.AuthIndices) {
		t.Fatalf("AuthIndices = %v, want %v", got.AuthIndices, want.AuthIndices)
	}
	if !reflect.DeepEqual(got.MCPIndices, want.MCPIndices) {
		t.Fatalf("MCPIndices = %v, want %v", got.MCPIndices, want.MCPIndices)
	}
	if !reflect.DeepEqual(got.PopularWorks, want.PopularWorks) {
		t.Fatalf("PopularWorks = %v, want %v", got.PopularWorks, want.PopularWorks)
	}
	if !reflect.DeepEqual(got.L1Queries, want.L1Queries) {
		t.Fatalf("L1Queries = %v, want %v", got.L1Queries, want.L1Queries)
	}
	if !reflect.DeepEqual(got.L2Queries, want.L2Queries) {
		t.Fatalf("L2Queries = %v, want %v", got.L2Queries, want.L2Queries)
	}
	if !reflect.DeepEqual(got.L2ISBNs, want.L2ISBNs) {
		t.Fatalf("L2ISBNs = %v, want %v", got.L2ISBNs, want.L2ISBNs)
	}
	if !reflect.DeepEqual(got.CoverKeys, want.CoverKeys) {
		t.Fatalf("CoverKeys mismatch")
	}
	for i := range want.CoverKeys {
		wantPath := "/covers/" + hex.EncodeToString(want.CoverKeys[i][:]) + ".jpg"
		if got.CoverPath(i) != wantPath {
			t.Fatalf("CoverPath(%d) = %q, want %q", i, got.CoverPath(i), wantPath)
		}
	}
}

func TestCorpusRoundTripAndIndices(t *testing.T) {
	for _, secure := range []bool{true, false} {
		name := "http"
		wantCookie := "sid"
		if secure {
			name = "https"
			wantCookie = "__Host-sid"
		}
		t.Run(name, func(t *testing.T) {
			orig := buildTestCorpus(t, secure)
			if got := orig.SessionCookieName(); got != wantCookie {
				t.Fatalf("SessionCookieName() = %q, want %q", got, wantCookie)
			}

			// Verify cohort indices explicitly.
			// Active: indices 0..3 (Bucket != Stub && HasSession); index 4 has no session; index 5 is Stub.
			if want := []uint32{0, 1, 2, 3}; !reflect.DeepEqual(orig.ActiveIndices, want) {
				t.Fatalf("ActiveIndices = %v, want %v", orig.ActiveIndices, want)
			}
			// Auth: indices 0 (default pass), 1 (override), 4 (override).
			if want := []uint32{0, 1, 4}; !reflect.DeepEqual(orig.AuthIndices, want) {
				t.Fatalf("AuthIndices = %v, want %v", orig.AuthIndices, want)
			}
			// MCP: indices 1, 2.
			if want := []uint32{1, 2}; !reflect.DeepEqual(orig.MCPIndices, want) {
				t.Fatalf("MCPIndices = %v, want %v", orig.MCPIndices, want)
			}
			// Verify default password fallback vs override vs no password.
			if got := orig.UserPassword(0); got != "default-load-password" {
				t.Fatalf("user 0 password = %q, want default", got)
			}
			if got := orig.UserPassword(1); got != "custom-pass-2" {
				t.Fatalf("user 1 password = %q, want override", got)
			}
			if got := orig.UserPassword(3); got != "" {
				t.Fatalf("user 3 password = %q, want empty", got)
			}

			// In-memory WriteCorpus -> ReadCorpus.
			var buf bytes.Buffer
			if err := WriteCorpus(&buf, orig); err != nil {
				t.Fatalf("WriteCorpus: %v", err)
			}
			got, err := ReadCorpus(bytes.NewReader(buf.Bytes()))
			if err != nil {
				t.Fatalf("ReadCorpus: %v", err)
			}
			assertCorpusEqual(t, got, orig)

			// Verify zero-alloc accessors on frozen corpus returned by ReadCorpus.
			allocs := testing.AllocsPerRun(100, func() {
				_ = got.UserHandle(1)
				_ = got.UserSessionToken(1)
				_ = got.UserMCPToken(1)
				_ = got.UserPassword(1)
				_ = got.UserWorkIDs(1)
			})
			if allocs != 0 {
				t.Fatalf("frozen Corpus accessors allocated %.2f times per run, want 0", allocs)
			}

			// SaveCorpus -> LoadCorpus atomic file round-trip.
			path := filepath.Join(t.TempDir(), "load-corpus.bin")
			if err := SaveCorpus(path, orig); err != nil {
				t.Fatalf("SaveCorpus: %v", err)
			}
			if _, err := os.Stat(path + ".tmp"); !os.IsNotExist(err) {
				t.Fatalf("temporary file %s.tmp still exists after SaveCorpus", path)
			}
			loaded, err := LoadCorpus(path)
			if err != nil {
				t.Fatalf("LoadCorpus: %v", err)
			}
			assertCorpusEqual(t, loaded, orig)

			// Unfreeze path: AddUser after Freeze/ReadCorpus works cleanly.
			idx, err := loaded.AddUser(CorpusUserInput{
				ID:           7,
				Handle:       "after_freeze",
				Bucket:       BucketCasual,
				SessionToken: "sid_after",
			})
			if err != nil || idx != 6 {
				t.Fatalf("AddUser after Freeze: idx=%d err=%v", idx, err)
			}
			if loaded.UserHandle(6) != "after_freeze" || loaded.UserHandle(0) != "dormant_1" {
				t.Fatalf("handles corrupted after unfreeze+AddUser")
			}
		})
	}
}

func TestCorpusCorruptionAndValidation(t *testing.T) {
	orig := buildTestCorpus(t, true)
	var buf bytes.Buffer
	if err := WriteCorpus(&buf, orig); err != nil {
		t.Fatalf("WriteCorpus: %v", err)
	}
	raw := buf.Bytes()

	t.Run("write nil", func(t *testing.T) {
		var out bytes.Buffer
		if err := WriteCorpus(&out, nil); err == nil {
			t.Fatal("expected error writing nil corpus")
		}
	})

	t.Run("load missing file", func(t *testing.T) {
		if _, err := LoadCorpus(filepath.Join(t.TempDir(), "does-not-exist.bin")); err == nil {
			t.Fatal("expected error loading missing file")
		}
	})

	t.Run("invalid bucket", func(t *testing.T) {
		c := &Corpus{}
		if _, err := c.AddUser(CorpusUserInput{ID: 1, Handle: "bad", Bucket: BucketStub + 1}); err == nil {
			t.Fatal("expected error for invalid bucket")
		}
	})

	t.Run("bucket strings", func(t *testing.T) {
		want := map[UserBucket]string{
			BucketDormant:  "dormant",
			BucketCasual:   "casual",
			BucketAvid:     "avid",
			BucketPower:    "power",
			BucketWhale:    "whale",
			BucketStub:     "stub",
			UserBucket(99): "unknown",
		}
		for b, s := range want {
			if got := b.String(); got != s {
				t.Fatalf("bucket %d String() = %q, want %q", b, got, s)
			}
		}
	})

	t.Run("truncated", func(t *testing.T) {
		for _, cut := range []int{0, 2, 4, 8, len(raw) / 2, len(raw) - 5, len(raw) - 1} {
			if _, err := ReadCorpus(bytes.NewReader(raw[:cut])); err == nil {
				t.Fatalf("expected error for truncated corpus at %d/%d bytes", cut, len(raw))
			}
		}
	})

	t.Run("bad magic", func(t *testing.T) {
		bad := append([]byte(nil), raw...)
		bad[0] ^= 0xff
		if _, err := ReadCorpus(bytes.NewReader(bad)); err == nil {
			t.Fatal("expected error for bad magic")
		}
	})

	t.Run("unsupported version", func(t *testing.T) {
		bad := append([]byte(nil), raw...)
		binary.LittleEndian.PutUint32(bad[4:8], corpusVersion+1)
		if _, err := ReadCorpus(bytes.NewReader(bad)); err == nil {
			t.Fatal("expected error for unsupported version")
		}
	})

	t.Run("flipped payload byte", func(t *testing.T) {
		bad := append([]byte(nil), raw...)
		bad[len(bad)/2] ^= 0x01
		if _, err := ReadCorpus(bytes.NewReader(bad)); err == nil {
			t.Fatal("expected CRC32 mismatch error for flipped payload byte")
		}
	})

	t.Run("flipped checksum byte", func(t *testing.T) {
		bad := append([]byte(nil), raw...)
		bad[len(bad)-1] ^= 0x80
		if _, err := ReadCorpus(bytes.NewReader(bad)); err == nil {
			t.Fatal("expected CRC32 mismatch error for flipped checksum byte")
		}
	})

	t.Run("trailing garbage bytes", func(t *testing.T) {
		bad := append(append([]byte(nil), raw...), 0x42)
		if _, err := ReadCorpus(bytes.NewReader(bad)); err == nil {
			t.Fatal("expected error for trailing bytes after checksum")
		}
	})

	t.Run("empty corpus round-trip", func(t *testing.T) {
		empty := &Corpus{}
		var out bytes.Buffer
		if err := WriteCorpus(&out, empty); err != nil {
			t.Fatalf("WriteCorpus(empty): %v", err)
		}
		got, err := ReadCorpus(bytes.NewReader(out.Bytes()))
		if err != nil {
			t.Fatalf("ReadCorpus(empty): %v", err)
		}
		if got.UserCount() != 0 {
			t.Fatalf("UserCount() = %d, want 0", got.UserCount())
		}
	})
}

func TestZipfSampler(t *testing.T) {
	// Validation errors.
	for _, tc := range []struct {
		n int
		s float64
	}{
		{0, 0.8},
		{-5, 0.8},
		{10, 0},
		{10, -1},
		{10, math.NaN()},
		{10, math.Inf(1)},
		{10, math.Inf(-1)},
	} {
		if _, err := NewZipfSampler(tc.n, tc.s); err == nil {
			t.Fatalf("expected error for n=%d s=%v", tc.n, tc.s)
		}
	}

	// Exact s=0.8 over n=10000: theoretical Top10PercentShare ~0.56-0.59 per docs/load-test-plan.md §1.2.
	z, err := NewZipfSampler(10_000, 0.8)
	if err != nil {
		t.Fatalf("NewZipfSampler(10000, 0.8): %v", err)
	}
	if z.Len() != 10_000 || z.Exponent() != 0.8 {
		t.Fatalf("unexpected Len=%d Exponent=%v", z.Len(), z.Exponent())
	}
	theo := z.Top10PercentShare()
	if theo < 0.56 || theo > 0.59 {
		t.Fatalf("Top10PercentShare() = %.4f, want in [0.56, 0.59]", theo)
	}
	if z.TopShare(0) != 0 || z.TopShare(-0.1) != 0 || z.TopShare(math.NaN()) != 0 {
		t.Fatalf("TopShare edge case <=0/NaN should be 0")
	}
	if z.TopShare(1) != 1 || z.TopShare(1.5) != 1 {
		t.Fatalf("TopShare edge case >=1 should be 1")
	}

	// Empirical check over 100k deterministic samples.
	rng := rand.New(rand.NewPCG(12345, 67890))
	const draws = 100_000
	var top10Count int
	for range draws {
		idx := z.Next(rng)
		if idx < 0 || idx >= z.Len() {
			t.Fatalf("Next() out of bounds: %d", idx)
		}
		if idx < 1000 {
			top10Count++
		}
	}
	empirical := float64(top10Count) / float64(draws)
	if math.Abs(empirical-theo) > 0.015 {
		t.Fatalf("empirical top-10%% share = %.4f, theoretical = %.4f (diff > 0.015)", empirical, theo)
	}

	// Edge cases: s = 1.0 and s = 1.5, and n = 1.
	for _, tc := range []struct {
		n int
		s float64
	}{
		{1, 0.8},
		{1000, 1.0},
		{1000, 1.5},
	} {
		zs, err := NewZipfSampler(tc.n, tc.s)
		if err != nil {
			t.Fatalf("NewZipfSampler(%d, %v): %v", tc.n, tc.s, err)
		}
		for range 1000 {
			idx := zs.Next(rng)
			if idx < 0 || idx >= tc.n {
				t.Fatalf("n=%d s=%v: Next()=%d out of range", tc.n, tc.s, idx)
			}
		}
		if tc.n == 1 && zs.Top10PercentShare() != 1 {
			t.Fatalf("n=1 Top10PercentShare() = %v, want 1", zs.Top10PercentShare())
		}
		if tc.s == 1.5 && zs.Top10PercentShare() <= theo {
			t.Fatalf("s=1.5 top-10%% share (%.4f) should exceed s=0.8 (%.4f)", zs.Top10PercentShare(), theo)
		}
	}

	// Zero-alloc check.
	allocs := testing.AllocsPerRun(1000, func() {
		_ = z.Next(rng)
	})
	if allocs != 0 {
		t.Fatalf("ZipfSampler.Next allocated %.2f times per run, want 0", allocs)
	}
}

func TestLognormalThinkSampler(t *testing.T) {
	// Validation errors.
	badCases := []struct {
		median time.Duration
		sigma  float64
		minD   time.Duration
		maxD   time.Duration
	}{
		{0, 0.5, time.Second, 2 * time.Second},
		{-time.Second, 0.5, time.Second, 2 * time.Second},
		{time.Second, -0.1, 0, time.Second},
		{time.Second, math.NaN(), 0, time.Second},
		{time.Second, math.Inf(1), 0, time.Second},
		{time.Second, 0.5, -time.Millisecond, time.Second},
		{time.Second, 0.5, 5 * time.Second, 2 * time.Second},
	}
	for _, tc := range badCases {
		if _, err := NewLognormalThinkSampler(tc.median, tc.sigma, tc.minD, tc.maxD); err == nil {
			t.Fatalf("expected error for %+v", tc)
		}
	}

	// sigma=0 returns exact median (clamped).
	det, err := NewLognormalThinkSampler(6*time.Second, 0, 3*time.Second, 20*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	rng := rand.New(rand.NewPCG(7, 13))
	if got := det.Next(rng); got != 6*time.Second {
		t.Fatalf("sigma=0 Next() = %v, want 6s", got)
	}

	// Default sampler: strictly within [3s, 20s], sample median close to 6s.
	s := NewDefaultThinkSampler()
	const n = 20_000
	var belowMedian, atMin, atMax int
	for range n {
		d := s.Next(rng)
		if d < DefaultThinkMin || d > DefaultThinkMax {
			t.Fatalf("Next() = %v outside [%v, %v]", d, DefaultThinkMin, DefaultThinkMax)
		}
		if d <= DefaultThinkMedian {
			belowMedian++
		}
		if d == DefaultThinkMin {
			atMin++
		}
		if d == DefaultThinkMax {
			atMax++
		}
	}
	fracBelow := float64(belowMedian) / float64(n)
	if math.Abs(fracBelow-0.5) > 0.02 {
		t.Fatalf("fraction <= median (6s) = %.4f, want ~0.50", fracBelow)
	}
	if atMin == 0 || atMax == 0 {
		t.Fatalf("expected clamping to occur at both bounds (atMin=%d, atMax=%d)", atMin, atMax)
	}

	// EnforcePerUserCap and NextAfter.
	capCases := []struct {
		think, elapsed, minInt, want time.Duration
	}{
		{500 * time.Millisecond, 100 * time.Millisecond, 2 * time.Second, 1900 * time.Millisecond},
		{3 * time.Second, 100 * time.Millisecond, 2 * time.Second, 3 * time.Second},
		{500 * time.Millisecond, 2500 * time.Millisecond, 2 * time.Second, 500 * time.Millisecond},
		{-time.Second, -time.Second, 2 * time.Second, 2 * time.Second},
		{500 * time.Millisecond, 100 * time.Millisecond, 0, 500 * time.Millisecond},
	}
	for _, tc := range capCases {
		if got := EnforcePerUserCap(tc.think, tc.elapsed, tc.minInt); got != tc.want {
			t.Fatalf("EnforcePerUserCap(%v, %v, %v) = %v, want %v", tc.think, tc.elapsed, tc.minInt, got, tc.want)
		}
	}
	tight, err := NewLognormalThinkSampler(500*time.Millisecond, 0, 500*time.Millisecond, 500*time.Millisecond)
	if err != nil {
		t.Fatal(err)
	}
	if got := tight.NextAfter(rng, 250*time.Millisecond); got != 1750*time.Millisecond {
		t.Fatalf("NextAfter(250ms) = %v, want 1750ms", got)
	}

	// Zero-alloc check.
	allocs := testing.AllocsPerRun(1000, func() {
		_ = s.Next(rng)
		_ = s.NextAfter(rng, 100*time.Millisecond)
	})
	if allocs != 0 {
		t.Fatalf("LognormalThinkSampler allocated %.2f times per run, want 0", allocs)
	}
}

func TestExpInterval(t *testing.T) {
	// u == 0 must not panic or return +Inf.
	if got := ExpInterval(10, 0); got != 0 {
		t.Fatalf("ExpInterval(10, 0) = %v, want 0", got)
	}
	if got := ExpInterval(10, -0.5); got != 0 {
		t.Fatalf("ExpInterval(10, -0.5) = %v, want 0", got)
	}
	if got := ExpInterval(10, math.NaN()); got != 0 {
		t.Fatalf("ExpInterval(10, NaN) = %v, want 0", got)
	}
	// u >= 1 is clamped below 1 (finite, positive).
	if got := ExpInterval(10, 1.0); got <= 0 {
		t.Fatalf("ExpInterval(10, 1.0) = %v, want > 0", got)
	}

	// Invalid rates return 0.
	for _, rate := range []float64{0, -5, math.NaN(), math.Inf(1), math.Inf(-1)} {
		if got := ExpInterval(rate, 0.5); got != 0 {
			t.Fatalf("ExpInterval(%v, 0.5) = %v, want 0", rate, got)
		}
	}

	// Empirical mean matches 1/rate.
	const rate = 25.0 // mean = 40ms
	const draws = 50_000
	rng := rand.New(rand.NewPCG(99, 101))
	var sum float64
	for range draws {
		d := NextExpInterval(rate, rng)
		if d < 0 {
			t.Fatalf("negative interval: %v", d)
		}
		sum += d.Seconds()
	}
	mean := sum / draws
	wantMean := 1.0 / rate
	if math.Abs(mean-wantMean)/wantMean > 0.02 {
		t.Fatalf("empirical mean = %.6fs, want %.6fs (relErr > 2%%)", mean, wantMean)
	}
}

func TestRFC2544IP(t *testing.T) {
	first := RFC2544IP(0)
	if first != "198.18.0.1" {
		t.Fatalf("RFC2544IP(0) = %q, want 198.18.0.1", first)
	}
	if got := RFC2544IP(65534); got != "198.18.255.255" {
		t.Fatalf("RFC2544IP(65534) = %q, want 198.18.255.255", got)
	}
	if got := RFC2544IP(65535); got != "198.19.0.0" {
		t.Fatalf("RFC2544IP(65535) = %q, want 198.19.0.0", got)
	}
	last := RFC2544IP(RFC2544UsableCount - 1)
	if last != "198.19.255.254" {
		t.Fatalf("RFC2544IP(last) = %q, want 198.19.255.254", last)
	}
	if got := RFC2544IP(RFC2544UsableCount); got != first {
		t.Fatalf("RFC2544IP(wrap) = %q, want %q", got, first)
	}
	if got := RFC2544IP(2*RFC2544UsableCount + 5); got != RFC2544IP(5) {
		t.Fatalf("RFC2544IP(double wrap) = %q, want %q", got, RFC2544IP(5))
	}

	minAddr := netip.MustParseAddr("198.18.0.1")
	maxAddr := netip.MustParseAddr("198.19.255.254")
	seen := make([]bool, RFC2544UsableCount+2)
	for i := range RFC2544UsableCount {
		s := RFC2544IP(i)
		addr, err := netip.ParseAddr(s)
		if err != nil {
			t.Fatalf("RFC2544IP(%d) = %q invalid IP: %v", i, s, err)
		}
		if addr.Less(minAddr) || maxAddr.Less(addr) {
			t.Fatalf("RFC2544IP(%d) = %q out of [198.18.0.1, 198.19.255.254]", i, s)
		}
		b := addr.As4()
		slot := (uint32(b[1]-18) << 16) | (uint32(b[2]) << 8) | uint32(b[3])
		if seen[slot] {
			t.Fatalf("RFC2544IP(%d) = %q duplicated slot %d", i, s, slot)
		}
		seen[slot] = true
	}
}
