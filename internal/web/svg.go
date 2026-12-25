package web

import (
	"fmt"
	"html"
	"html/template"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

// FacetBar represents a single labelled horizontal bar inside RenderFacetBarsSVG.
type FacetBar struct {
	Key   string
	Label string
	Count uint32
}

var shortMonthNames = [12]string{
	"Jan", "Feb", "Mar", "Apr", "May", "Jun",
	"Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
}

func svgEscape(s string) string {
	return html.EscapeString(s)
}

func svgTruncate(s string, maxRunes int) string {
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	var b strings.Builder
	count := 0
	for _, r := range s {
		if count >= maxRunes-1 {
			b.WriteRune('…')
			break
		}
		b.WriteRune(r)
		count++
	}
	return b.String()
}

func shelfHref(params url.Values) string {
	if len(params) == 0 {
		return "/shelf"
	}
	return "/shelf?" + params.Encode()
}

func emptyChartSVG(title string, width, height int, message string) template.HTML {
	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg" viewBox="0 0 %d %d" role="img" aria-label="%s">`,
		width, height, svgEscape(title))
	fmt.Fprintf(&b, `<title>%s</title>`, svgEscape(title+" — "+message))
	fmt.Fprintf(&b, `<rect x="1" y="1" width="%d" height="%d" rx="8" class="chart-bg" stroke="var(--border)" stroke-width="1"/>`, width-2, height-2)
	fmt.Fprintf(&b, `<text x="%d" y="%d" text-anchor="middle" class="chart-empty">%s</text>`, width/2, height/2+5, svgEscape(message))
	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// RenderGoalSVG renders a compact StoryGraph-style yearly goal progress SVG with
// a circular books completion ring and horizontal progress bars for books, pages,
// and audio hours (when configured).
func RenderGoalSVG(gp *service.GoalProgress) template.HTML {
	if gp == nil || (gp.Target.Books == 0 && gp.Target.Pages == 0 && gp.Target.AudioMinutes == 0) {
		return emptyChartSVG("Yearly Goal Progress", 640, 96, "No reading goal set for this year.")
	}

	const width = 640
	type goalRow struct {
		label   string
		current string
		pct     float64
		href    string
		color   string
	}
	var rows []goalRow
	yearStr := fmt.Sprintf("%d", gp.Target.Year)
	finishedHref := shelfHref(url.Values{"year": {yearStr}, "status": {"finished"}})

	var ringPct float64
	ringLabel := "Books"
	if gp.Target.Books > 0 {
		pct := min(100, float64(gp.BooksFinished)*100/float64(gp.Target.Books))
		ringPct = pct
		rows = append(rows, goalRow{
			label:   "Books",
			current: fmt.Sprintf("%d / %d", gp.BooksFinished, gp.Target.Books),
			pct:     pct,
			href:    finishedHref,
			color:   "var(--accent)",
		})
	}
	if gp.Target.Pages > 0 {
		pct := min(100, float64(gp.Pages)*100/float64(gp.Target.Pages))
		if gp.Target.Books == 0 {
			ringPct = pct
			ringLabel = "Pages"
		}
		rows = append(rows, goalRow{
			label:   "Pages",
			current: fmt.Sprintf("%d / %d", gp.Pages, gp.Target.Pages),
			pct:     pct,
			href:    finishedHref,
			color:   "var(--accent-2)",
		})
	}
	if gp.Target.AudioMinutes > 0 {
		pct := min(100, float64(gp.AudioMinutes)*100/float64(gp.Target.AudioMinutes))
		if gp.Target.Books == 0 && gp.Target.Pages == 0 {
			ringPct = pct
			ringLabel = "Audio"
		}
		rows = append(rows, goalRow{
			label:   "Audio",
			current: fmt.Sprintf("%.1fh / %.1fh", float64(gp.AudioMinutes)/60.0, float64(gp.Target.AudioMinutes)/60.0),
			pct:     pct,
			href:    shelfHref(url.Values{"year": {yearStr}, "format": {"audiobook"}}),
			color:   "var(--star)",
		})
	}

	height := max(116, 44+len(rows)*34)
	const (
		ringCX = 64.0
		ringR  = 38.0
		circ   = 238.761 // 2 * pi * 38
		barX   = 136
		barW   = 472
		barH   = 14
	)
	ringCY := float64(height) / 2.0
	dashLen := circ * ringPct / 100.0

	var b strings.Builder
	title := fmt.Sprintf("%d Reading Goal Progress", gp.Target.Year)
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg" viewBox="0 0 %d %d" role="img" aria-label="%s">`,
		width, height, svgEscape(title))
	fmt.Fprintf(&b, `<title>%s</title>`, svgEscape(title))

	// Circular ring
	fmt.Fprintf(&b, `<circle cx="%.1f" cy="%.1f" r="%.1f" fill="none" stroke="var(--surface-muted)" stroke-width="10"/>`, ringCX, ringCY, ringR)
	if dashLen > 0 {
		fmt.Fprintf(&b, `<circle cx="%.1f" cy="%.1f" r="%.1f" fill="none" stroke="var(--accent)" stroke-width="10" stroke-linecap="round" stroke-dasharray="%.2f %.2f" transform="rotate(-90 %.1f %.1f)"/>`,
			ringCX, ringCY, ringR, dashLen, circ, ringCX, ringCY)
	}
	fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" class="chart-ring-pct">%.0f%%</text>`, ringCX, ringCY+4, ringPct)
	fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" class="chart-axis">%s</text>`, ringCX, ringCY+18, svgEscape(ringLabel))

	// Horizontal bars
	startY := (height - (len(rows)*34 - 10)) / 2
	for i, row := range rows {
		y := startY + i*34
		fillW := float64(barW) * row.pct / 100.0
		tip := fmt.Sprintf("%s: %s (%.0f%%)", row.label, row.current, row.pct)
		fmt.Fprintf(&b, `<a href="%s" class="chart-bar-link"><title>%s</title>`, svgEscape(row.href), svgEscape(tip))
		fmt.Fprintf(&b, `<text x="%d" y="%d" class="chart-label">%s</text>`, barX, y+10, svgEscape(row.label))
		fmt.Fprintf(&b, `<text x="%d" y="%d" text-anchor="end" class="chart-value">%s (%.0f%%)</text>`, barX+barW, y+10, svgEscape(row.current), row.pct)
		fmt.Fprintf(&b, `<rect x="%d" y="%d" width="%d" height="%d" rx="7" fill="var(--surface-muted)"/>`, barX, y+14, barW, barH)
		if fillW > 0 {
			w := max(6.0, fillW)
			fmt.Fprintf(&b, `<rect x="%d" y="%d" width="%.1f" height="%d" rx="7" fill="%s"/>`, barX, y+14, w, barH, row.color)
		}
		b.WriteString(`</a>`)
	}

	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// RenderMonthlySVG renders a 12-column monthly books & pages/audio bar chart.
func RenderMonthlySVG(months [12]service.MonthStat, year int) template.HTML {
	const (
		width  = 640
		height = 240
		padL   = 40
		padR   = 18
		padT   = 30
		padB   = 42
		plotW  = width - padL - padR
		plotH  = height - padT - padB
	)
	var maxBooks uint32
	var maxVol uint64
	var totalBooks uint32
	var totalPages, totalAudio uint64
	for _, m := range months {
		if m.BooksFinished > maxBooks {
			maxBooks = m.BooksFinished
		}
		vol := m.Pages + m.AudioMinutes
		if vol > maxVol {
			maxVol = vol
		}
		totalBooks += m.BooksFinished
		totalPages += m.Pages
		totalAudio += m.AudioMinutes
	}

	title := "Monthly Books and Reading Activity"
	if year > 0 {
		title = fmt.Sprintf("%d Monthly Books and Reading Activity", year)
	}
	if totalBooks == 0 && totalPages == 0 && totalAudio == 0 {
		return emptyChartSVG(title, width, 160, "No monthly reading activity recorded yet.")
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg" viewBox="0 0 %d %d" role="img" aria-label="%s">`,
		width, height, svgEscape(title))
	fmt.Fprintf(&b, `<title>%s</title>`, svgEscape(title))

	// Legend
	fmt.Fprintf(&b, `<rect x="%d" y="10" width="10" height="10" rx="2" fill="var(--accent)"/>`, padL)
	fmt.Fprintf(&b, `<text x="%d" y="19" class="chart-axis">Books finished (%d)</text>`, padL+15, totalBooks)
	fmt.Fprintf(&b, `<rect x="%d" y="10" width="10" height="10" rx="2" fill="var(--accent-2)" opacity="0.65"/>`, padL+155)
	fmt.Fprintf(&b, `<text x="%d" y="19" class="chart-axis">Pages / audio volume</text>`, padL+170)

	// Horizontal guide lines
	baseY := padT + plotH
	for i := 0; i <= 2; i++ {
		gy := baseY - (plotH*i)/2
		fmt.Fprintf(&b, `<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="var(--border)" stroke-width="1"/>`, padL, gy, width-padR, gy)
		if maxBooks > 0 {
			labelVal := (int(maxBooks) * i) / 2
			fmt.Fprintf(&b, `<text x="%d" y="%d" text-anchor="end" class="chart-axis">%d</text>`, padL-6, gy+4, labelVal)
		}
	}

	slotW := float64(plotW) / 12.0
	barW := slotW * 0.42
	volW := slotW * 0.22
	params := url.Values{"status": {"finished"}}
	if year > 0 {
		params.Set("year", fmt.Sprintf("%d", year))
	}
	href := shelfHref(params)

	for i, m := range months {
		cx := float64(padL) + (float64(i)+0.5)*slotW
		bx := cx - (barW+volW+2)/2
		vx := bx + barW + 2

		tip := fmt.Sprintf("%s: %d finished · %d pages · %d audio min",
			m.Month.String(), m.BooksFinished, m.Pages, m.AudioMinutes)
		fmt.Fprintf(&b, `<a href="%s" class="chart-bar-link"><title>%s</title>`, svgEscape(href), svgEscape(tip))

		// Primary bar: books finished
		if m.BooksFinished > 0 && maxBooks > 0 {
			bh := max(4.0, float64(plotH)*float64(m.BooksFinished)/float64(maxBooks))
			by := float64(baseY) - bh
			fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="3" fill="var(--accent)" class="chart-bar"/>`,
				bx, by, barW, bh)
			fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" class="chart-value">%d</text>`,
				bx+barW/2, by-4, m.BooksFinished)
		} else {
			fmt.Fprintf(&b, `<rect x="%.1f" y="%d" width="%.1f" height="2" rx="1" fill="var(--surface-muted)"/>`,
				bx, baseY-2, barW)
		}

		// Secondary bar: pages + audio minutes
		vol := m.Pages + m.AudioMinutes
		if vol > 0 && maxVol > 0 {
			vh := max(3.0, float64(plotH)*float64(vol)/float64(maxVol))
			vy := float64(baseY) - vh
			fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="2" fill="var(--accent-2)" opacity="0.65" class="chart-bar"/>`,
				vx, vy, volW, vh)
		}

		// Month label
		fmt.Fprintf(&b, `<text x="%.1f" y="%d" text-anchor="middle" class="chart-axis">%s</text>`,
			cx, baseY+16, shortMonthNames[i])
		b.WriteString(`</a>`)
	}

	// Footer caption
	fmt.Fprintf(&b, `<text x="%d" y="%d" class="chart-axis">Total: %d pages · %.1fh audio</text>`,
		padL, height-8, totalPages, float64(totalAudio)/60.0)

	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// RenderHeatmapSVG renders a 365/366-day calendar reading streak heatmap (up to 54×7 grid)
// with discrete CSS fill classes .hm-0 through .hm-4.
func RenderHeatmapSVG(days []service.DayStat, currentStreak, longestStreak int) template.HTML {
	const (
		cell   = 11
		gap    = 3
		step   = cell + gap
		padL   = 32
		padT   = 24
		padR   = 12
		padB   = 30
		width  = padL + 54*step + padR
		height = padT + 7*step + padB
	)

	if len(days) == 0 {
		return emptyChartSVG("Reading Streak Heatmap", width, 120, "No daily activity data available.")
	}

	dayScore := func(d service.DayStat) uint64 {
		score := d.Pages + d.AudioMinutes
		if score == 0 && d.Activity > 0 {
			return 1
		}
		return score
	}
	var maxScore uint64
	for _, d := range days {
		if sc := dayScore(d); sc > maxScore {
			maxScore = sc
		}
	}
	levelFor := func(d service.DayStat) int {
		if d.Activity == 0 && d.Pages == 0 && d.AudioMinutes == 0 {
			return 0
		}
		if maxScore <= 1 {
			return 1
		}
		ratio := float64(dayScore(d)) / float64(maxScore)
		switch {
		case ratio <= 0.25:
			return 1
		case ratio <= 0.50:
			return 2
		case ratio <= 0.75:
			return 3
		default:
			return 4
		}
	}

	// Determine starting weekday offset (Sunday = 0).
	firstDate := time.Date(int(days[0].Date)/10000, time.Month(days[0].Date/100%100), int(days[0].Date%100), 0, 0, 0, 0, time.UTC)
	startOffset := int(firstDate.Weekday())

	var b strings.Builder
	title := fmt.Sprintf("Reading Streak Heatmap (%d days, current streak %d, longest streak %d)", len(days), currentStreak, longestStreak)
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg heatmap-svg" viewBox="0 0 %d %d" role="img" aria-label="%s">`,
		width, height, svgEscape(title))
	fmt.Fprintf(&b, `<title>%s</title>`, svgEscape(title))

	// Weekday labels (Mon, Wed, Fri)
	for _, wd := range []struct {
		row   int
		label string
	}{{1, "Mon"}, {3, "Wed"}, {5, "Fri"}} {
		y := padT + wd.row*step + cell - 2
		fmt.Fprintf(&b, `<text x="%d" y="%d" text-anchor="end" class="chart-axis">%s</text>`, padL-6, y, wd.label)
	}

	// Month labels aligned to column starts
	lastMonth := 0
	lastMonthCol := -3
	for i, d := range days {
		pos := startOffset + i
		col := pos / 7
		row := pos % 7
		if col >= 54 {
			break
		}
		year := int(d.Date) / 10000
		month := int(d.Date/100) % 100
		if month >= 1 && month <= 12 && month != lastMonth && col-lastMonthCol >= 3 {
			fmt.Fprintf(&b, `<text x="%d" y="%d" class="chart-axis">%s</text>`, padL+col*step, padT-8, shortMonthNames[month-1])
			lastMonth = month
			lastMonthCol = col
		}

		x := padL + col*step
		y := padT + row*step
		lvl := levelFor(d)
		tip := fmt.Sprintf("%s: %d pages · %d min · %d finished", d.Date.String(), d.Pages, d.AudioMinutes, d.BooksFinished)
		if lvl > 0 && year > 0 {
			href := shelfHref(url.Values{"year": {fmt.Sprintf("%d", year)}, "status": {"finished"}})
			fmt.Fprintf(&b, `<a href="%s"><rect x="%d" y="%d" width="%d" height="%d" rx="2" class="hm-cell hm-%d"><title>%s</title></rect></a>`,
				svgEscape(href), x, y, cell, cell, lvl, svgEscape(tip))
		} else {
			fmt.Fprintf(&b, `<rect x="%d" y="%d" width="%d" height="%d" rx="2" class="hm-cell hm-%d"><title>%s</title></rect>`,
				x, y, cell, cell, lvl, svgEscape(tip))
		}
	}

	// Footer: streak summary + discrete legend
	footY := height - 10
	fmt.Fprintf(&b, `<text x="%d" y="%d" class="chart-axis">Current streak: %dd · Longest streak: %dd</text>`,
		padL, footY, currentStreak, longestStreak)

	legX := width - padR - 5*step - 56
	fmt.Fprintf(&b, `<text x="%d" y="%d" text-anchor="end" class="chart-axis">Less</text>`, legX-4, footY)
	for lvl := 0; lvl <= 4; lvl++ {
		fmt.Fprintf(&b, `<rect x="%d" y="%d" width="%d" height="%d" rx="2" class="hm-cell hm-%d"/>`,
			legX+lvl*step, footY-cell+2, cell, cell, lvl)
	}
	fmt.Fprintf(&b, `<text x="%d" y="%d" class="chart-axis">More</text>`, legX+5*step+2, footY)

	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// RenderRatingHistogramSVG renders a clickable 20-bucket quarter-star rating histogram
// (0.25 through 5.00) with a mean rating badge.
func RenderRatingHistogramSVG(hist [21]uint32, avg float64, ratedCount uint32) template.HTML {
	const (
		width  = 640
		height = 220
		padL   = 36
		padR   = 18
		padT   = 34
		padB   = 36
		plotW  = width - padL - padR
		plotH  = height - padT - padB
	)
	var maxCount uint32
	for i := 1; i <= 20; i++ {
		if hist[i] > maxCount {
			maxCount = hist[i]
		}
	}
	title := "Quarter-Star Rating Distribution"
	if ratedCount == 0 || maxCount == 0 {
		return emptyChartSVG(title, width, 150, "No rated books match this filter.")
	}

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg" viewBox="0 0 %d %d" role="img" aria-label="%s">`,
		width, height, svgEscape(title))
	fmt.Fprintf(&b, `<title>%s — mean %.2f stars across %d books</title>`, svgEscape(title), avg, ratedCount)

	// Mean rating badge
	badgeText := fmt.Sprintf("Mean %.2f ★ · %d rated", avg, ratedCount)
	fmt.Fprintf(&b, `<rect x="%d" y="6" width="166" height="22" rx="11" fill="var(--accent-soft)" stroke="var(--accent)" stroke-opacity="0.35"/>`, width-padR-166)
	fmt.Fprintf(&b, `<text x="%d" y="21" text-anchor="middle" class="chart-badge-text">%s</text>`, width-padR-83, svgEscape(badgeText))

	// Gridlines
	baseY := padT + plotH
	for i := 0; i <= 2; i++ {
		gy := baseY - (plotH*i)/2
		fmt.Fprintf(&b, `<line x1="%d" y1="%d" x2="%d" y2="%d" stroke="var(--border)" stroke-width="1"/>`, padL, gy, width-padR, gy)
		labelVal := (int(maxCount) * i) / 2
		fmt.Fprintf(&b, `<text x="%d" y="%d" text-anchor="end" class="chart-axis">%d</text>`, padL-6, gy+4, labelVal)
	}

	slotW := float64(plotW) / 20.0
	barW := slotW * 0.76
	for i := 1; i <= 20; i++ {
		r := model.Rating(i)
		rStr := r.String()
		count := hist[i]
		x := float64(padL) + float64(i-1)*slotW + (slotW-barW)/2
		href := shelfHref(url.Values{"min_rating": {rStr}, "max_rating": {rStr}})
		tip := fmt.Sprintf("%s ★ — %d books", rStr, count)
		fmt.Fprintf(&b, `<a href="%s" class="chart-bar-link"><title>%s</title>`, svgEscape(href), svgEscape(tip))
		if count > 0 {
			bh := max(4.0, float64(plotH)*float64(count)/float64(maxCount))
			by := float64(baseY) - bh
			fill := "var(--star)"
			if i%4 != 0 {
				fill = "var(--accent)"
			}
			fmt.Fprintf(&b, `<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="3" fill="%s" class="chart-bar"/>`, x, by, barW, bh, fill)
			fmt.Fprintf(&b, `<text x="%.1f" y="%.1f" text-anchor="middle" class="chart-value-sm">%d</text>`, x+barW/2, by-4, count)
		} else {
			fmt.Fprintf(&b, `<rect x="%.1f" y="%d" width="%.1f" height="2" rx="1" fill="var(--surface-muted)"/>`, x, baseY-2, barW)
		}
		if i == 2 || i%4 == 0 {
			lbl := rStr
			if i%4 == 0 {
				lbl = fmt.Sprintf("%d★", i/4)
			}
			fmt.Fprintf(&b, `<text x="%.1f" y="%d" text-anchor="middle" class="chart-axis">%s</text>`, x+barW/2, baseY+16, svgEscape(lbl))
		}
		b.WriteString(`</a>`)
	}

	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// RenderFacetBarsSVG renders a horizontal bar chart where every bar links to
// /shelf?<queryParam>=<key>.
func RenderFacetBarsSVG(title, queryParam string, items []FacetBar) template.HTML {
	const width = 460
	if len(items) == 0 {
		return emptyChartSVG(title, width, 96, "No books match this facet yet.")
	}
	var maxCount uint32
	for _, it := range items {
		if it.Count > maxCount {
			maxCount = it.Count
		}
	}
	if maxCount == 0 {
		return emptyChartSVG(title, width, 96, "No books match this facet yet.")
	}

	const (
		labelW = 128
		barX   = 136
		barW   = 264
		rowH   = 26
		barH   = 16
		padT   = 14
		padB   = 10
	)
	height := padT + len(items)*rowH + padB

	var b strings.Builder
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg" viewBox="0 0 %d %d" role="img" aria-label="%s">`,
		width, height, svgEscape(title))
	fmt.Fprintf(&b, `<title>%s</title>`, svgEscape(title))

	for i, it := range items {
		y := padT + i*rowH
		href := shelfHref(url.Values{queryParam: {it.Key}})
		tip := fmt.Sprintf("%s: %d books", it.Label, it.Count)
		dispLabel := svgTruncate(it.Label, 18)
		fillW := float64(barW) * float64(it.Count) / float64(maxCount)
		if it.Count > 0 && fillW < 6 {
			fillW = 6
		}
		fmt.Fprintf(&b, `<a href="%s" class="chart-bar-link"><title>%s</title>`, svgEscape(href), svgEscape(tip))
		fmt.Fprintf(&b, `<text x="%d" y="%d" text-anchor="end" class="chart-label">%s</text>`, labelW, y+12, svgEscape(dispLabel))
		fmt.Fprintf(&b, `<rect x="%d" y="%d" width="%d" height="%d" rx="4" fill="var(--surface-muted)"/>`, barX, y, barW, barH)
		if fillW > 0 {
			fmt.Fprintf(&b, `<rect x="%d" y="%d" width="%.1f" height="%d" rx="4" fill="var(--accent)" class="chart-bar"/>`, barX, y, fillW, barH)
		}
		fmt.Fprintf(&b, `<text x="%d" y="%d" class="chart-value">%d</text>`, barX+barW+8, y+12, it.Count)
		b.WriteString(`</a>`)
	}

	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}

// RenderFormatSVG renders a stacked proportional horizontal bar plus clickable
// legend rows for Hardcover, Paperback, Ebook, Audiobook, and Print.
func RenderFormatSVG(counts [model.FormatPaperback + 1]uint32) template.HTML {
	type fmtEntry struct {
		key   string
		label string
		count uint32
		color string
	}
	all := []fmtEntry{
		{"hardcover", "Hardcover", counts[model.FormatHardcover], "var(--accent)"},
		{"paperback", "Paperback", counts[model.FormatPaperback], "var(--accent-2)"},
		{"ebook", "Ebook", counts[model.FormatEbook], "var(--star)"},
		{"audiobook", "Audiobook", counts[model.FormatAudiobook], "#5c7a99"},
		{"print", "Print", counts[model.FormatPrint], "var(--muted)"},
	}
	var active []fmtEntry
	var total uint32
	for _, f := range all {
		if f.count > 0 {
			active = append(active, f)
			total += f.count
		}
	}
	const width = 460
	if total == 0 {
		return emptyChartSVG("Format Breakdown", width, 96, "No formats recorded yet.")
	}

	const (
		padX   = 16
		stackY = 18
		stackW = width - 2*padX
		stackH = 26
		legY   = 62
		rowH   = 22
	)
	height := legY + len(active)*rowH + 12

	var b strings.Builder
	title := fmt.Sprintf("Format Breakdown (%d total)", total)
	fmt.Fprintf(&b, `<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg" viewBox="0 0 %d %d" role="img" aria-label="%s">`,
		width, height, svgEscape(title))
	fmt.Fprintf(&b, `<title>%s</title>`, svgEscape(title))

	// Background track
	fmt.Fprintf(&b, `<rect x="%d" y="%d" width="%d" height="%d" rx="6" fill="var(--surface-muted)"/>`, padX, stackY, stackW, stackH)

	// Stacked proportional segments
	curX := float64(padX)
	for i, f := range active {
		segW := float64(stackW) * float64(f.count) / float64(total)
		if i == len(active)-1 {
			segW = float64(padX+stackW) - curX
		}
		if segW < 0 {
			segW = 0
		}
		pct := float64(f.count) * 100 / float64(total)
		href := shelfHref(url.Values{"format": {f.key}})
		tip := fmt.Sprintf("%s: %d books (%.0f%%)", f.label, f.count, pct)
		fmt.Fprintf(&b, `<a href="%s" class="chart-bar-link"><title>%s</title>`, svgEscape(href), svgEscape(tip))
		fmt.Fprintf(&b, `<rect x="%.1f" y="%d" width="%.1f" height="%d" fill="%s"/>`, curX, stackY, segW, stackH, f.color)
		b.WriteString(`</a>`)
		curX += segW
	}

	// Clickable legend rows
	for i, f := range active {
		y := legY + i*rowH
		pct := float64(f.count) * 100 / float64(total)
		href := shelfHref(url.Values{"format": {f.key}})
		tip := fmt.Sprintf("Show %s books (%d)", f.label, f.count)
		fmt.Fprintf(&b, `<a href="%s" class="chart-bar-link"><title>%s</title>`, svgEscape(href), svgEscape(tip))
		fmt.Fprintf(&b, `<rect x="%d" y="%d" width="12" height="12" rx="3" fill="%s"/>`, padX, y+2, f.color)
		fmt.Fprintf(&b, `<text x="%d" y="%d" class="chart-label">%s</text>`, padX+20, y+12, svgEscape(f.label))
		fmt.Fprintf(&b, `<text x="%d" y="%d" text-anchor="end" class="chart-value">%d (%.0f%%)</text>`, width-padX, y+12, f.count, pct)
		b.WriteString(`</a>`)
	}

	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}
