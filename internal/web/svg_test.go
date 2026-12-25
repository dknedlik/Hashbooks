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
