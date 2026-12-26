package web

import (
	"bytes"
	"errors"
	"fmt"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"hashbooks/internal/model"
)

func FuzzWriteEscapedHTML(f *testing.F) {
	seeds := []string{
		"",
		"plain ascii text 12345",
		"Ender's Game",
		`Harry Potter & the "Goblet" <script>alert('xss')</script>`,
		`&'"<>`,
		"null\x00byte\x00here",
		"invalid\xff\xfeutf8\x80<>&\"'",
		"unicode — ★ … 日本語 café",
		strings.Repeat("a", 256) + "<" + strings.Repeat("b", 256),
	}
	for _, s := range seeds {
		f.Add(s)
	}

	pre := bytes.NewBuffer(make([]byte, 0, 4096))
	for _, sample := range []string{
		"Chronicles of Volume 42",
		`Ender's Game & <script>"alert(1)"</script> O'Brien`,
	} {
		if allocs := testing.AllocsPerRun(50, func() {
			pre.Reset()
			writeEscapedHTML(pre, sample)
		}); allocs != 0 {
			f.Fatalf("writeEscapedHTML(%q) allocated %.1f allocs/op, want 0", sample, allocs)
		}
	}

	var buf bytes.Buffer
	f.Fuzz(func(t *testing.T, s string) {
		buf.Reset()
		writeEscapedHTML(&buf, s)
		want := html.EscapeString(s)
		if got := buf.String(); got != want {
			t.Fatalf("writeEscapedHTML(%q) = %q, want %q", s, got, want)
		}
	})
}

func FuzzWriteQueryEscaped(f *testing.F) {
	seeds := []string{
		"",
		"finished",
		"sci-fi",
		"AZaz09-_.~",
		"hello world + more & stuff=1",
		`<script>alert("1")</script>&'`,
		"javascript:alert(1)",
		"null\x00byte\xff\xfe",
		"café 日本語 ★",
		"/?:#[]@!$&'()*+,;=%",
	}
	for _, s := range seeds {
		f.Add(s)
	}

	pre := bytes.NewBuffer(make([]byte, 0, 4096))
	for _, sample := range []string{
		"finished",
		`Ender's Game & <script>"alert(1)"</script> O'Brien`,
	} {
		if allocs := testing.AllocsPerRun(50, func() {
			pre.Reset()
			writeQueryEscaped(pre, sample)
		}); allocs != 0 {
			f.Fatalf("writeQueryEscaped(%q) allocated %.1f allocs/op, want 0", sample, allocs)
		}
	}

	var buf bytes.Buffer
	f.Fuzz(func(t *testing.T, s string) {
		buf.Reset()
		writeQueryEscaped(&buf, s)
		want := url.QueryEscape(s)
		if got := buf.String(); got != want {
			t.Fatalf("writeQueryEscaped(%q) = %q, want %q", s, got, want)
		}
	})
}

func TestEscapeHelpersParityAndZeroAlloc(t *testing.T) {
	// Rating table parity for all valid 0..20 and out-of-range fallback.
	for i := 0; i <= 25; i++ {
		r := model.Rating(i)
		if got, want := formatRating(r), r.String(); got != want {
			t.Fatalf("formatRating(%d) = %q, want %q", i, got, want)
		}
	}

	// Numeric helpers parity.
	var buf bytes.Buffer
	for _, v := range []int64{-9223372036854775808, -42, 0, 1, 2026, 9223372036854775807} {
		buf.Reset()
		writeInt(&buf, v)
		if got, want := buf.String(), fmt.Sprintf("%d", v); got != want {
			t.Fatalf("writeInt(%d) = %q, want %q", v, got, want)
		}
	}
	for _, v := range []uint64{0, 1, 42, 18446744073709551615} {
		buf.Reset()
		writeUint(&buf, v)
		if got, want := buf.String(), fmt.Sprintf("%d", v); got != want {
			t.Fatalf("writeUint(%d) = %q, want %q", v, got, want)
		}
	}
	for _, v := range []float64{0, 4.5, 38.0, 99.95, 238.761} {
		buf.Reset()
		writeFloat0(&buf, v)
		if got, want := buf.String(), fmt.Sprintf("%.0f", v); got != want {
			t.Fatalf("writeFloat0(%v) = %q, want %q", v, got, want)
		}
		buf.Reset()
		writeFloat1(&buf, v)
		if got, want := buf.String(), fmt.Sprintf("%.1f", v); got != want {
			t.Fatalf("writeFloat1(%v) = %q, want %q", v, got, want)
		}
		buf.Reset()
		writeFloat2(&buf, v)
		if got, want := buf.String(), fmt.Sprintf("%.2f", v); got != want {
			t.Fatalf("writeFloat2(%v) = %q, want %q", v, got, want)
		}
	}

	// Zero-allocation verification once buffer has sufficient capacity.
	pre := bytes.NewBuffer(make([]byte, 0, 4096))
	clean := "Chronicles of Volume 42"
	hostile := `Ender's Game & <script>"alert(1)"</script> O'Brien`
	queryHostile := `Sci-Fi & "Fantasy" / <script> + 100%`

	if allocs := testing.AllocsPerRun(100, func() {
		pre.Reset()
		writeEscapedHTML(pre, clean)
	}); allocs != 0 {
		t.Fatalf("writeEscapedHTML(clean) allocated %.1f allocs/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		pre.Reset()
		writeEscapedHTML(pre, hostile)
	}); allocs != 0 {
		t.Fatalf("writeEscapedHTML(hostile) allocated %.1f allocs/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		pre.Reset()
		writeQueryEscaped(pre, clean)
	}); allocs != 0 {
		t.Fatalf("writeQueryEscaped(clean) allocated %.1f allocs/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		pre.Reset()
		writeQueryEscaped(pre, queryHostile)
	}); allocs != 0 {
		t.Fatalf("writeQueryEscaped(hostile) allocated %.1f allocs/op, want 0", allocs)
	}
	if allocs := testing.AllocsPerRun(100, func() {
		pre.Reset()
		writeInt(pre, 2026)
		writeUint(pre, 99999)
		writeFloat0(pre, 87.5)
		writeFloat1(pre, 123.45)
		writeFloat2(pre, 4.75)
		_ = formatRating(model.Rating(19))
	}); allocs != 0 {
		t.Fatalf("numeric/rating helpers allocated %.1f allocs/op, want 0", allocs)
	}
}

var reURLAttr = regexp.MustCompile(`(?i)\b(?:href|src|action)="([^"]*)"`)

func TestFastShelfRelativeURLsOnly(t *testing.T) {
	// Include enough cards to trigger the 64 KiB streaming spill as well as hostile values.
	cards := make([]shelfCard, 220)
	for i := range cards {
		cover := fmt.Sprintf("/covers/%064x.jpg", i+1)
		switch i {
		case 0:
			cover = "javascript:alert(1)" // must be dropped by relative-URL guard
		case 1:
			cover = "//evil.example/x.png" // protocol-relative must be dropped
		case 2:
			cover = "https://evil.example/x.png" // external must be dropped
		case 3:
			cover = `/\evil.example/x.png` // backslash protocol-relative must be dropped
		case 4:
			cover = "/\t/evil.example/x.png" // tab control char protocol-relative must be dropped
		case 5:
			cover = "/\n/evil.example/x.png" // newline control char protocol-relative must be dropped
		case 6:
			cover = "/\r/evil.example/x.png" // CR control char must be dropped
		case 7:
			cover = "/covers/\x00bad.jpg" // NUL byte must be dropped
		case 8:
			cover = "/covers/\x7fbad.jpg" // DEL byte must be dropped
		}
		cards[i] = shelfCard{
			Work: model.Work{
				ID:      uint32(i + 1),
				Title:   fmt.Sprintf(`Ender's <script>alert(%d)</script> & "Quotes" javascript:void(0)`, i),
				Authors: []string{`O'Brien & <img src=x onerror=1>`, `javascript:alert(2)`},
			},
			UserBook: model.UserBook{
				Status: model.StatusReading,
				Rating: model.Rating((i % 20) + 1),
			},
			StatusKey:    "reading",
			CoverURL:     cover,
			HasProgress:  true,
			ProgressPct:  42,
			ProgressText: `42% <script>"'&`,
		}
	}

	data := &shelfPageData{
		LogoutCSRF:      `tok<"'>&`,
		SmartCreateCSRF: `sc<"'>&`,
		SmartDeleteCSRF: `sd<"'>&`,
		FlashMsg:        `Saved <script>alert(1)</script> & "ok"`,
		FlashErr:        `Err <script>alert(2)</script> 'bad'`,
		Cards:           cards,
		Total:           len(cards),
		ShownCount:      len(cards),
		Page:            2,
		TotalPages:      5,
		PageSize:        48,
		ShowAll:         false,
		Tabs: []statusTab{
			{Key: "", Label: "All", Count: len(cards), Active: true},
			{Key: "reading", Label: `Reading <script>`, Count: len(cards)},
		},
		Shelves: []model.UserShelf{
			{Slot: 1, Name: `My "Favorites" & <Shelf>`},
		},
		SmartShelves: []model.SmartShelf{
			{ID: 7, Name: `Smart <script> & "One"`},
		},
		ActiveSmartID:   7,
		ActiveSmartName: `Smart <script> & "One"`,
		Years:           []int{2026, 2025},
		Moods:           []string{`dark & "moody"`, `<script>`},
		Genres:          []string{`sci-fi & fantasy`},
		Formats:         allFormatOptions,
		Paces:           allPaceOptions,
		Focuses:         allFocusOptions,
		Sorts:           allSortOptions,
		Params: shelfQueryParams{
			Q:          `javascript:alert(1) <script>"'&`,
			Status:     "reading",
			Author:     `javascript:O'Brien <script>`,
			Series:     `Series & "Book" '1'`,
			MinPubYear: "1990",
			MaxPubYear: "2026",
			MinPages:   "100",
			MaxPages:   "400",
			Owned:      "1",
		},
		HasAnyFilters: true,
	}

	for _, tc := range []struct {
		name   string
		render func(http.ResponseWriter, *shelfPageData)
	}{
		{"full", renderShelfFast},
		{"live", renderShelfLiveFast},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			tc.render(rec, data)
			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			body := rec.Body.String()
			if tc.name == "full" && len(body) <= shelfSpillThreshold {
				t.Fatalf("expected full body (%d B) to exceed spill threshold (%d B)", len(body), shelfSpillThreshold)
			}
			if strings.Contains(body, "<script>alert") {
				t.Fatalf("found unescaped <script> tag in %s output", tc.name)
			}
			if tc.name == "full" && !strings.HasSuffix(strings.TrimSpace(body), "</html>") {
				t.Fatalf("full output truncated after streaming spill")
			}

			matches := reURLAttr.FindAllStringSubmatch(body, -1)
			if len(matches) == 0 {
				t.Fatalf("expected URL attributes in %s output", tc.name)
			}
			for _, m := range matches {
				val := m[1]
				if !strings.HasPrefix(val, "/") || strings.HasPrefix(val, "//") || strings.HasPrefix(val, `/\`) {
					t.Fatalf("non-relative URL attribute in %s output: %s", tc.name, m[0])
				}
			}
			if strings.Contains(body, `src="javascript:`) || strings.Contains(body, `src="https://evil.example`) || strings.Contains(body, `src="//evil.example`) || strings.Contains(body, "evil.example") {
				t.Fatalf("hostile CoverURL was not rejected in %s output", tc.name)
			}
		})
	}
}

type failingSpillWriter struct {
	header http.Header
	code   int
	writes int
	err    error
}

func (w *failingSpillWriter) Header() http.Header { return w.header }
func (w *failingSpillWriter) WriteHeader(code int) {
	w.code = code
}
func (w *failingSpillWriter) Write(p []byte) (int, error) {
	w.writes++
	return 0, w.err
}

func TestFastShelfStopsOnSpillWriteError(t *testing.T) {
	cards := make([]shelfCard, 250)
	for i := range cards {
		cards[i] = shelfCard{
			Work: model.Work{
				ID:      uint32(i + 1),
				Title:   fmt.Sprintf("Spill Book Volume %d — A Longer Title To Ensure Streaming Spill", i+1),
				Authors: []string{"Author One", "Author Two"},
			},
			UserBook: model.UserBook{
				Status: model.StatusReading,
				Rating: model.Rating(16),
			},
			StatusKey:    "reading",
			CoverURL:     fmt.Sprintf("/covers/%064x.jpg", i+1),
			HasProgress:  true,
			ProgressPct:  50,
			ProgressText: "p. 150 / 300 (50%)",
		}
	}
	data := &shelfPageData{
		Cards:      cards,
		Total:      len(cards),
		ShownCount: len(cards),
		Page:       1,
		TotalPages: 1,
		PageSize:   48,
		ShowAll:    true,
		Tabs:       []statusTab{{Key: "", Label: "All", Count: len(cards), Active: true}},
		Formats:    allFormatOptions,
		Paces:      allPaceOptions,
		Focuses:    allFocusOptions,
		Sorts:      allSortOptions,
	}

	sentinel := errors.New("broken pipe")
	for _, tc := range []struct {
		name   string
		render func(http.ResponseWriter, *shelfPageData)
	}{
		{"full", renderShelfFast},
		{"live", renderShelfLiveFast},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fw := &failingSpillWriter{header: make(http.Header), err: sentinel}
			tc.render(fw, data)
			if fw.writes != 1 {
				t.Fatalf("%s made %d Write calls after spill error, want 1", tc.name, fw.writes)
			}
		})
	}
}
