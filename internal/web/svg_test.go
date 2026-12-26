package web

import (
	"encoding/xml"
	"html/template"
	"io"
	"strings"
	"testing"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

func assertValidSafeSVG(t *testing.T, name string, raw template.HTML) {
	t.Helper()
	s := string(raw)
	if !strings.HasPrefix(s, `<svg `) || !strings.HasSuffix(s, `</svg>`) {
		t.Fatalf("%s: expected <svg ...>...</svg> wrapper, got %.80q", name, s)
	}
	dec := xml.NewDecoder(strings.NewReader(s))
	for {
		_, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("%s: invalid SVG XML: %v\n%s", name, err, s)
		}
	}
	if reScriptTag.MatchString(s) {
		t.Errorf("%s: SVG contains forbidden <script tag", name)
	}
	if reInlineEvt.MatchString(s) {
		t.Errorf("%s: SVG contains forbidden inline event handler %q", name, reInlineEvt.FindString(s))
	}
	if reJSProtocol.MatchString(s) {
		t.Errorf("%s: SVG contains forbidden javascript: URL", name)
	}
}

func TestSVGChartsEmptyPartialLeapYearAndHostileLabels(t *testing.T) {
	// 1. Empty stats
	assertValidSafeSVG(t, "goal-empty", RenderGoalSVG(nil))
	assertValidSafeSVG(t, "goal-zero-target", RenderGoalSVG(&service.GoalProgress{Target: model.YearlyGoal{Year: 2026}}))
	assertValidSafeSVG(t, "monthly-empty", RenderMonthlySVG([12]service.MonthStat{}, 0))
	assertValidSafeSVG(t, "heatmap-empty", RenderHeatmapSVG(nil, 0, 0))
	assertValidSafeSVG(t, "rating-empty", RenderRatingHistogramSVG([21]uint32{}, 0, 0))
	assertValidSafeSVG(t, "facet-empty", RenderFacetBarsSVG("Moods", "mood", nil))
	assertValidSafeSVG(t, "format-empty", RenderFormatSVG([model.FormatPaperback + 1]uint32{}))

	// 2. Partial stats
	var partialMonths [12]service.MonthStat
	partialMonths[0] = service.MonthStat{Month: time.January, BooksFinished: 2, Pages: 650}
	partialMonths[5] = service.MonthStat{Month: time.June, BooksFinished: 1, AudioMinutes: 420}
	var partialHist [21]uint32
	partialHist[15] = 2 // 3.75
	partialHist[20] = 3 // 5.00
	var partialFormats [model.FormatPaperback + 1]uint32
	partialFormats[model.FormatHardcover] = 4
	partialFormats[model.FormatAudiobook] = 2

	assertValidSafeSVG(t, "goal-partial", RenderGoalSVG(&service.GoalProgress{
		Target:        model.YearlyGoal{Year: 2026, Books: 24, Pages: 10000, AudioMinutes: 1200},
		BooksFinished: 9,
		Pages:         4200,
		AudioMinutes:  600,
	}))
	monthlyOut := RenderMonthlySVG(partialMonths, 2026)
	assertValidSafeSVG(t, "monthly-partial", monthlyOut)
	if !strings.Contains(string(monthlyOut), `/shelf?status=finished&amp;year=2026`) {
		t.Errorf("monthly chart missing clickable finished/year link")
	}
	ratingOut := RenderRatingHistogramSVG(partialHist, 4.5, 5)
	assertValidSafeSVG(t, "rating-partial", ratingOut)
	if !strings.Contains(string(ratingOut), `min_rating=3.75`) || !strings.Contains(string(ratingOut), `max_rating=5.0`) {
		t.Errorf("rating histogram missing clickable min_rating/max_rating links: %s", ratingOut)
	}
	formatOut := RenderFormatSVG(partialFormats)
	assertValidSafeSVG(t, "format-partial", formatOut)
	if !strings.Contains(string(formatOut), `/shelf?format=hardcover`) || !strings.Contains(string(formatOut), `/shelf?format=audiobook`) {
		t.Errorf("format chart missing clickable format links")
	}

	// 3. Full 366-day leap year (2024) heatmap
	leapStart := time.Date(2024, 1, 1, 0, 0, 0, 0, time.UTC)
	leapDays := make([]service.DayStat, 366)
	for i := range leapDays {
		d := leapStart.AddDate(0, 0, i)
		y, m, day := d.Date()
		activity := uint32(i % 5)
		leapDays[i] = service.DayStat{
			Date:          model.Date(y*10000 + int(m)*100 + day),
			Activity:      activity,
			BooksFinished: uint32(i % 30 / 29),
			Pages:         uint64((i % 5) * 35),
			AudioMinutes:  uint64((i % 3) * 20),
		}
	}
	hmOut := RenderHeatmapSVG(leapDays, 14, 42)
	assertValidSafeSVG(t, "heatmap-leap-366", hmOut)
	for _, cls := range []string{"hm-0", "hm-1", "hm-2", "hm-3", "hm-4"} {
		if !strings.Contains(string(hmOut), cls) {
			t.Errorf("heatmap missing discrete fill class %s", cls)
		}
	}
	if !strings.Contains(string(hmOut), "2024-02-29") {
		t.Errorf("leap year heatmap missing 2024-02-29 cell")
	}

	// 4. Hostile XML-special-character labels (<script>&"')
	hostile := []FacetBar{
		{Key: `<script>&"'`, Label: `<script>alert(1)</script>&"'`, Count: 7},
		{Key: "sci-fi", Label: `Sci-Fi & "Fantasy"`, Count: 3},
	}
	facetOut := RenderFacetBarsSVG(`Hostile <Title> & "Quotes" 'Here'`, "genre", hostile)
	assertValidSafeSVG(t, "facet-hostile", facetOut)
	if strings.Contains(string(facetOut), "<script>") {
		t.Errorf("hostile label was not escaped properly")
	}
	if !strings.Contains(string(facetOut), `&lt;script&gt;`) {
		t.Errorf("expected XML-escaped label in SVG")
	}
}

func TestSVGHeatmapAndRatingParityAndAllocs(t *testing.T) {
	// Multi-year (2025 -> 2026) 365-day heatmap verifying per-year href hoist & alphabetical query order.
	start := time.Date(2025, 12, 20, 0, 0, 0, 0, time.UTC)
	days := make([]service.DayStat, 365)
	for i := range days {
		d := start.AddDate(0, 0, i)
		y, m, day := d.Date()
		days[i] = service.DayStat{
			Date:          model.Date(y*10000 + int(m)*100 + day),
			Activity:      uint32((i % 4) + 1),
			BooksFinished: uint32(i % 20 / 19),
			Pages:         uint64(((i % 4) + 1) * 25),
			AudioMinutes:  uint64((i % 3) * 15),
		}
	}
	hm := RenderHeatmapSVG(days, 10, 30)
	assertValidSafeSVG(t, "heatmap-2yr", hm)
	if !strings.Contains(string(hm), `href="/shelf?status=finished&amp;year=2025"`) {
		t.Errorf("heatmap missing 2025 hoisted href")
	}
	if !strings.Contains(string(hm), `href="/shelf?status=finished&amp;year=2026"`) {
		t.Errorf("heatmap missing 2026 hoisted href")
	}
	if !strings.Contains(string(hm), "2025-12-20: 25 pages") || !strings.Contains(string(hm), "2026-12-19:") {
		t.Errorf("heatmap missing expected date tooltips")
	}

	// Goal chart query-key ordering: status < year and format < year.
	gp := &service.GoalProgress{
		Target:        model.YearlyGoal{Year: 2026, Books: 50, Pages: 15000, AudioMinutes: 3000},
		BooksFinished: 25,
		Pages:         8000,
		AudioMinutes:  1500,
	}
	goal := RenderGoalSVG(gp)
	assertValidSafeSVG(t, "goal-order", goal)
	if !strings.Contains(string(goal), `href="/shelf?status=finished&amp;year=2026"`) {
		t.Errorf("goal chart missing alphabetical status&year href")
	}
	if !strings.Contains(string(goal), `href="/shelf?format=audiobook&amp;year=2026"`) {
		t.Errorf("goal chart missing alphabetical format&year href")
	}

	// Rating histogram query-key ordering: max_rating < min_rating.
	var hist [21]uint32
	for i := 1; i <= 20; i++ {
		hist[i] = uint32(i)
	}
	rating := RenderRatingHistogramSVG(hist, 3.25, 210)
	assertValidSafeSVG(t, "rating-order", rating)
	if !strings.Contains(string(rating), `href="/shelf?max_rating=3.75&amp;min_rating=3.75"`) {
		t.Errorf("rating histogram missing alphabetical max_rating&min_rating href")
	}
	if !strings.Contains(string(rating), `href="/shelf?max_rating=5.0&amp;min_rating=5.0"`) {
		t.Errorf("rating histogram missing 5.0 href")
	}

	// Truncation parity with invalid UTF-8 bytes -> U+FFFD when truncated.
	invalidLong := "ABCDEFGHIJKLMNOPQ\xffRSTUV"
	facetOut := RenderFacetBarsSVG("Genres", "genre", []FacetBar{
		{Key: "inv", Label: invalidLong, Count: 5},
	})
	if !strings.Contains(string(facetOut), ">ABCDEFGHIJKLMNOPQ…</text>") {
		t.Errorf("expected 17 runes + ellipsis for 18-rune truncation, got: %s", facetOut)
	}
	invalidEarly := "A\xffBCDEFGHIJKLMNOPQRST"
	facetEarly := RenderFacetBarsSVG("Genres", "genre", []FacetBar{
		{Key: "inv2", Label: invalidEarly, Count: 5},
	})
	if !strings.Contains(string(facetEarly), "A\uFFFD") {
		t.Errorf("expected invalid UTF-8 byte in truncated label to become U+FFFD, got: %s", facetEarly)
	}

	// Warm svgBufPool and verify near-zero allocs across all SVG renderers
	// (only the single template.HTML(b.String()) string copy should allocate).
	var months [12]service.MonthStat
	for i := range months {
		months[i] = service.MonthStat{Month: time.Month(i + 1), BooksFinished: uint32(i + 1), Pages: 400, AudioMinutes: 120}
	}
	facets := []FacetBar{
		{Key: "fantasy", Label: "Fantasy", Count: 12},
		{Key: "sci-fi", Label: "Sci-Fi & Space Opera Long Label", Count: 8},
	}
	var formats [model.FormatPaperback + 1]uint32
	formats[model.FormatHardcover] = 10
	formats[model.FormatPaperback] = 8
	formats[model.FormatEbook] = 6
	formats[model.FormatAudiobook] = 4

	_ = RenderHeatmapSVG(days, 10, 30)
	_ = RenderRatingHistogramSVG(hist, 3.25, 210)
	_ = RenderGoalSVG(gp)
	_ = RenderMonthlySVG(months, 2026)
	_ = RenderFacetBarsSVG("Genres", "genre", facets)
	_ = RenderFormatSVG(formats)

	checks := []struct {
		name string
		fn   func()
	}{
		{"heatmap-365", func() { _ = RenderHeatmapSVG(days, 10, 30) }},
		{"rating-20", func() { _ = RenderRatingHistogramSVG(hist, 3.25, 210) }},
		{"goal", func() { _ = RenderGoalSVG(gp) }},
		{"monthly", func() { _ = RenderMonthlySVG(months, 2026) }},
		{"facet", func() { _ = RenderFacetBarsSVG("Genres", "genre", facets) }},
		{"format", func() { _ = RenderFormatSVG(formats) }},
	}
	for _, c := range checks {
		allocs := testing.AllocsPerRun(50, c.fn)
		// Without -race, svgBufPool hits 100% and only the final template.HTML(b.String())
		// copy allocates (1 alloc/op). Under -race, Go's race detector intentionally drops
		// ~75% of sync.Pool.Put calls, triggering at most 3 allocs/op (Buffer + grow + string).
		if allocs > 4 {
			t.Errorf("%s allocated %.1f allocs/op, want <= 4 (1 without -race)", c.name, allocs)
		}
	}
}

func sanitizeXMLIllegalRunes(s string) string {
	return strings.Map(func(r rune) rune {
		if r == 0x09 || r == 0x0A || r == 0x0D ||
			(r >= 0x20 && r <= 0xD7FF) ||
			(r >= 0xE000 && r <= 0xFFFD) ||
			(r >= 0x10000 && r <= 0x10FFFF) {
			return r
		}
		return '\uFFFD'
	}, s)
}

func FuzzSVGHostileLabels(f *testing.F) {
	f.Add(`<script>alert(1)</script>`, `genre`, `javascript:alert(1)`, `"<>&'`+"\x00"+"\xff\xfe")
	f.Add(`Normal Title`, `mood&"x`, `key with spaces & "quotes"`, `Very long label with <script>&"' and invalid `+"\xff"+" utf8 bytes")
	f.Add("", "", "", "")
	f.Add("javascript:void(0)", "onmouseover=alert(1)", "<svg onload=alert(1)>", "A\x00B<script>C")

	allowedTags := map[string]bool{
		"svg":    true,
		"title":  true,
		"rect":   true,
		"text":   true,
		"a":      true,
		"circle": true,
		"line":   true,
	}

	f.Fuzz(func(t *testing.T, title, queryParam, key, label string) {
		items := []FacetBar{
			{Key: key, Label: label, Count: 5},
			{Key: label, Label: key, Count: 1},
		}
		outputs := []struct {
			name string
			svg  template.HTML
		}{
			{"facet", RenderFacetBarsSVG(title, queryParam, items)},
			{"empty", emptyChartSVG(title, 460, 96, label)},
		}
		for _, out := range outputs {
			s := string(out.svg)
			if !strings.HasPrefix(s, `<svg `) || !strings.HasSuffix(s, `</svg>`) {
				t.Fatalf("%s: expected balanced <svg ...>...</svg> root", out.name)
			}
			if strings.Count(s, "<svg ") != 1 || strings.Count(s, "</svg>") != 1 {
				t.Fatalf("%s: unbalanced <svg> root tags", out.name)
			}
			if reScriptTag.MatchString(s) {
				t.Fatalf("%s: contains unescaped <script tag: %q", out.name, s)
			}

			// Verify XML structure, allowed tag set, no injected on* attributes, and safe hrefs.
			// Map only XML-1.0-illegal control bytes / invalid UTF-8 to U+FFFD so encoding/xml
			// can structurally verify tags/attributes even for binary fuzz inputs.
			dec := xml.NewDecoder(strings.NewReader(sanitizeXMLIllegalRunes(s)))
			depth := 0
			for {
				tok, err := dec.Token()
				if err == io.EOF {
					break
				}
				if err != nil {
					t.Fatalf("%s: invalid SVG XML: %v\n%s", out.name, err, s)
				}
				switch el := tok.(type) {
				case xml.StartElement:
					depth++
					tag := strings.ToLower(el.Name.Local)
					if !allowedTags[tag] {
						t.Fatalf("%s: unexpected injected XML element <%s>", out.name, el.Name.Local)
					}
					for _, attr := range el.Attr {
						name := strings.ToLower(attr.Name.Local)
						if strings.HasPrefix(name, "on") {
							t.Fatalf("%s: injected event handler attribute %q on <%s>", out.name, attr.Name.Local, el.Name.Local)
						}
						if name == "href" {
							if !strings.HasPrefix(attr.Value, "/shelf?") {
								t.Fatalf("%s: non-relative href %q", out.name, attr.Value)
							}
							if reJSProtocol.MatchString(attr.Value) {
								t.Fatalf("%s: href contains javascript: %q", out.name, attr.Value)
							}
						}
					}
				case xml.EndElement:
					depth--
				}
			}
			if depth != 0 {
				t.Fatalf("%s: unbalanced XML depth %d", out.name, depth)
			}
		}
	})
}
