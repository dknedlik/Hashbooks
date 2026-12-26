package web

import (
	"bytes"
	"html/template"
	"strconv"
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

var (
	shortMonthNames = [12]string{
		"Jan", "Feb", "Mar", "Apr", "May", "Jun",
		"Jul", "Aug", "Sep", "Oct", "Nov", "Dec",
	}
	wholeStarLabels = [6]string{"", "1★", "2★", "3★", "4★", "5★"}
)

// writeSVGTruncatedEscaped writes s truncated to at most maxRunes runes (matching
// svgTruncate's rune-based truncation and invalid-UTF-8 -> U+FFFD replacement on
// truncated strings) with HTML escaping directly into b.
func writeSVGTruncatedEscaped(b *bytes.Buffer, s string, maxRunes int) {
	if maxRunes <= 0 {
		b.WriteString("…")
		return
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		writeEscapedHTML(b, s)
		return
	}
	count := 0
	for _, r := range s {
		if count >= maxRunes-1 {
			b.WriteString("…")
			break
		}
		switch r {
		case '&':
			b.WriteString("&amp;")
		case '\'':
			b.WriteString("&#39;")
		case '<':
			b.WriteString("&lt;")
		case '>':
			b.WriteString("&gt;")
		case '"':
			b.WriteString("&#34;")
		default:
			b.WriteRune(r)
		}
		count++
	}
}

func writeModelDate(b *bytes.Buffer, d model.Date) {
	if d == 0 {
		return
	}
	if d > 0 && d <= 99999999 {
		y := int(d) / 10000
		m := (int(d) / 100) % 100
		day := int(d) % 100
		var tmp [10]byte
		tmp[0] = byte('0' + y/1000)
		tmp[1] = byte('0' + (y/100)%10)
		tmp[2] = byte('0' + (y/10)%10)
		tmp[3] = byte('0' + y%10)
		tmp[4] = '-'
		tmp[5] = byte('0' + m/10)
		tmp[6] = byte('0' + m%10)
		tmp[7] = '-'
		tmp[8] = byte('0' + day/10)
		tmp[9] = byte('0' + day%10)
		b.Write(tmp[:])
		return
	}
	b.WriteString(d.String())
}

func emptyChartSVG(title string, width, height int, message string) template.HTML {
	b := getSVGBuf()
	defer putSVGBuf(b)

	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg" viewBox="0 0 `)
	writeInt(b, int64(width))
	b.WriteByte(' ')
	writeInt(b, int64(height))
	b.WriteString(`" role="img" aria-label="`)
	writeEscapedHTML(b, title)
	b.WriteString(`"><title>`)
	writeEscapedHTML(b, title)
	b.WriteString(` — `)
	writeEscapedHTML(b, message)
	b.WriteString(`</title><rect x="1" y="1" width="`)
	writeInt(b, int64(width-2))
	b.WriteString(`" height="`)
	writeInt(b, int64(height-2))
	b.WriteString(`" rx="8" class="chart-bg" stroke="var(--border)" stroke-width="1"/><text x="`)
	writeInt(b, int64(width/2))
	b.WriteString(`" y="`)
	writeInt(b, int64(height/2+5))
	b.WriteString(`" text-anchor="middle" class="chart-empty">`)
	writeEscapedHTML(b, message)
	b.WriteString(`</text></svg>`)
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
		label     string
		curVal    uint64
		targetVal uint64
		isAudio   bool
		pct       float64
		color     string
	}
	var rowsBuf [3]goalRow
	rows := rowsBuf[:0]

	var ringPct float64
	ringLabel := "Books"
	if gp.Target.Books > 0 {
		pct := min(100, float64(gp.BooksFinished)*100/float64(gp.Target.Books))
		ringPct = pct
		rows = append(rows, goalRow{
			label:     "Books",
			curVal:    uint64(gp.BooksFinished),
			targetVal: uint64(gp.Target.Books),
			pct:       pct,
			color:     "var(--accent)",
		})
	}
	if gp.Target.Pages > 0 {
		pct := min(100, float64(gp.Pages)*100/float64(gp.Target.Pages))
		if gp.Target.Books == 0 {
			ringPct = pct
			ringLabel = "Pages"
		}
		rows = append(rows, goalRow{
			label:     "Pages",
			curVal:    gp.Pages,
			targetVal: uint64(gp.Target.Pages),
			pct:       pct,
			color:     "var(--accent-2)",
		})
	}
	if gp.Target.AudioMinutes > 0 {
		pct := min(100, float64(gp.AudioMinutes)*100/float64(gp.Target.AudioMinutes))
		if gp.Target.Books == 0 && gp.Target.Pages == 0 {
			ringPct = pct
			ringLabel = "Audio"
		}
		rows = append(rows, goalRow{
			label:     "Audio",
			curVal:    gp.AudioMinutes,
			targetVal: uint64(gp.Target.AudioMinutes),
			isAudio:   true,
			pct:       pct,
			color:     "var(--star)",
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

	b := getSVGBuf()
	defer putSVGBuf(b)

	year := int64(gp.Target.Year)
	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg" viewBox="0 0 `)
	writeInt(b, width)
	b.WriteByte(' ')
	writeInt(b, int64(height))
	b.WriteString(`" role="img" aria-label="`)
	writeInt(b, year)
	b.WriteString(` Reading Goal Progress"><title>`)
	writeInt(b, year)
	b.WriteString(` Reading Goal Progress</title>`)

	// Circular ring
	b.WriteString(`<circle cx="`)
	writeFloat1(b, ringCX)
	b.WriteString(`" cy="`)
	writeFloat1(b, ringCY)
	b.WriteString(`" r="`)
	writeFloat1(b, ringR)
	b.WriteString(`" fill="none" stroke="var(--surface-muted)" stroke-width="10"/>`)
	if dashLen > 0 {
		b.WriteString(`<circle cx="`)
		writeFloat1(b, ringCX)
		b.WriteString(`" cy="`)
		writeFloat1(b, ringCY)
		b.WriteString(`" r="`)
		writeFloat1(b, ringR)
		b.WriteString(`" fill="none" stroke="var(--accent)" stroke-width="10" stroke-linecap="round" stroke-dasharray="`)
		writeFloat2(b, dashLen)
		b.WriteByte(' ')
		writeFloat2(b, circ)
		b.WriteString(`" transform="rotate(-90 `)
		writeFloat1(b, ringCX)
		b.WriteByte(' ')
		writeFloat1(b, ringCY)
		b.WriteString(`)"/>`)
	}
	b.WriteString(`<text x="`)
	writeFloat1(b, ringCX)
	b.WriteString(`" y="`)
	writeFloat1(b, ringCY+4)
	b.WriteString(`" text-anchor="middle" class="chart-ring-pct">`)
	writeFloat0(b, ringPct)
	b.WriteString(`%</text><text x="`)
	writeFloat1(b, ringCX)
	b.WriteString(`" y="`)
	writeFloat1(b, ringCY+18)
	b.WriteString(`" text-anchor="middle" class="chart-axis">`)
	b.WriteString(ringLabel)
	b.WriteString(`</text>`)

	// Horizontal bars
	startY := (height - (len(rows)*34 - 10)) / 2
	for i := range rows {
		row := &rows[i]
		y := startY + i*34
		fillW := float64(barW) * row.pct / 100.0

		// Strict url.Values.Encode() alphabetical key ordering:
		// format < year; status < year.
		if row.isAudio {
			b.WriteString(`<a href="/shelf?format=audiobook&amp;year=`)
		} else {
			b.WriteString(`<a href="/shelf?status=finished&amp;year=`)
		}
		writeInt(b, year)
		b.WriteString(`" class="chart-bar-link"><title>`)
		b.WriteString(row.label)
		b.WriteString(`: `)
		if row.isAudio {
			writeFloat1(b, float64(row.curVal)/60.0)
			b.WriteString(`h / `)
			writeFloat1(b, float64(row.targetVal)/60.0)
			b.WriteByte('h')
		} else {
			writeUint(b, row.curVal)
			b.WriteString(` / `)
			writeUint(b, row.targetVal)
		}
		b.WriteString(` (`)
		writeFloat0(b, row.pct)
		b.WriteString(`%)</title><text x="`)
		writeInt(b, barX)
		b.WriteString(`" y="`)
		writeInt(b, int64(y+10))
		b.WriteString(`" class="chart-label">`)
		b.WriteString(row.label)
		b.WriteString(`</text><text x="`)
		writeInt(b, barX+barW)
		b.WriteString(`" y="`)
		writeInt(b, int64(y+10))
		b.WriteString(`" text-anchor="end" class="chart-value">`)
		if row.isAudio {
			writeFloat1(b, float64(row.curVal)/60.0)
			b.WriteString(`h / `)
			writeFloat1(b, float64(row.targetVal)/60.0)
			b.WriteByte('h')
		} else {
			writeUint(b, row.curVal)
			b.WriteString(` / `)
			writeUint(b, row.targetVal)
		}
		b.WriteString(` (`)
		writeFloat0(b, row.pct)
		b.WriteString(`%)</text><rect x="`)
		writeInt(b, barX)
		b.WriteString(`" y="`)
		writeInt(b, int64(y+14))
		b.WriteString(`" width="`)
		writeInt(b, barW)
		b.WriteString(`" height="`)
		writeInt(b, barH)
		b.WriteString(`" rx="7" fill="var(--surface-muted)"/>`)
		if fillW > 0 {
			w := max(6.0, fillW)
			b.WriteString(`<rect x="`)
			writeInt(b, barX)
			b.WriteString(`" y="`)
			writeInt(b, int64(y+14))
			b.WriteString(`" width="`)
			writeFloat1(b, w)
			b.WriteString(`" height="`)
			writeInt(b, barH)
			b.WriteString(`" rx="7" fill="`)
			b.WriteString(row.color)
			b.WriteString(`"/>`)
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

	if totalBooks == 0 && totalPages == 0 && totalAudio == 0 {
		if year > 0 {
			var titleBuf [64]byte
			t := strconv.AppendInt(titleBuf[:0], int64(year), 10)
			t = append(t, " Monthly Books and Reading Activity"...)
			return emptyChartSVG(string(t), width, 160, "No monthly reading activity recorded yet.")
		}
		return emptyChartSVG("Monthly Books and Reading Activity", width, 160, "No monthly reading activity recorded yet.")
	}

	b := getSVGBuf()
	defer putSVGBuf(b)

	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg" viewBox="0 0 `)
	writeInt(b, width)
	b.WriteByte(' ')
	writeInt(b, height)
	b.WriteString(`" role="img" aria-label="`)
	if year > 0 {
		writeInt(b, int64(year))
		b.WriteByte(' ')
	}
	b.WriteString(`Monthly Books and Reading Activity"><title>`)
	if year > 0 {
		writeInt(b, int64(year))
		b.WriteByte(' ')
	}
	b.WriteString(`Monthly Books and Reading Activity</title>`)

	// Legend
	b.WriteString(`<rect x="`)
	writeInt(b, padL)
	b.WriteString(`" y="10" width="10" height="10" rx="2" fill="var(--accent)"/><text x="`)
	writeInt(b, padL+15)
	b.WriteString(`" y="19" class="chart-axis">Books finished (`)
	writeUint(b, uint64(totalBooks))
	b.WriteString(`)</text><rect x="`)
	writeInt(b, padL+155)
	b.WriteString(`" y="10" width="10" height="10" rx="2" fill="var(--accent-2)" opacity="0.65"/><text x="`)
	writeInt(b, padL+170)
	b.WriteString(`" y="19" class="chart-axis">Pages / audio volume</text>`)

	// Horizontal guide lines
	baseY := padT + plotH
	for i := 0; i <= 2; i++ {
		gy := baseY - (plotH*i)/2
		b.WriteString(`<line x1="`)
		writeInt(b, padL)
		b.WriteString(`" y1="`)
		writeInt(b, int64(gy))
		b.WriteString(`" x2="`)
		writeInt(b, width-padR)
		b.WriteString(`" y2="`)
		writeInt(b, int64(gy))
		b.WriteString(`" stroke="var(--border)" stroke-width="1"/>`)
		if maxBooks > 0 {
			labelVal := (int(maxBooks) * i) / 2
			b.WriteString(`<text x="`)
			writeInt(b, padL-6)
			b.WriteString(`" y="`)
			writeInt(b, int64(gy+4))
			b.WriteString(`" text-anchor="end" class="chart-axis">`)
			writeInt(b, int64(labelVal))
			b.WriteString(`</text>`)
		}
	}

	slotW := float64(plotW) / 12.0
	barW := slotW * 0.42
	volW := slotW * 0.22

	// Pre-format href once on stack (alphabetical key order: status < year).
	var hrefBuf [48]byte
	hrefBytes := append(hrefBuf[:0], "/shelf?status=finished"...)
	if year > 0 {
		hrefBytes = append(hrefBytes, "&amp;year="...)
		hrefBytes = strconv.AppendInt(hrefBytes, int64(year), 10)
	}

	for i, m := range months {
		cx := float64(padL) + (float64(i)+0.5)*slotW
		bx := cx - (barW+volW+2)/2
		vx := bx + barW + 2

		b.WriteString(`<a href="`)
		b.Write(hrefBytes)
		b.WriteString(`" class="chart-bar-link"><title>`)
		writeEscapedHTML(b, m.Month.String())
		b.WriteString(`: `)
		writeUint(b, uint64(m.BooksFinished))
		b.WriteString(` finished · `)
		writeUint(b, m.Pages)
		b.WriteString(` pages · `)
		writeUint(b, m.AudioMinutes)
		b.WriteString(` audio min</title>`)

		// Primary bar: books finished
		if m.BooksFinished > 0 && maxBooks > 0 {
			bh := max(4.0, float64(plotH)*float64(m.BooksFinished)/float64(maxBooks))
			by := float64(baseY) - bh
			b.WriteString(`<rect x="`)
			writeFloat1(b, bx)
			b.WriteString(`" y="`)
			writeFloat1(b, by)
			b.WriteString(`" width="`)
			writeFloat1(b, barW)
			b.WriteString(`" height="`)
			writeFloat1(b, bh)
			b.WriteString(`" rx="3" fill="var(--accent)" class="chart-bar"/><text x="`)
			writeFloat1(b, bx+barW/2)
			b.WriteString(`" y="`)
			writeFloat1(b, by-4)
			b.WriteString(`" text-anchor="middle" class="chart-value">`)
			writeUint(b, uint64(m.BooksFinished))
			b.WriteString(`</text>`)
		} else {
			b.WriteString(`<rect x="`)
			writeFloat1(b, bx)
			b.WriteString(`" y="`)
			writeInt(b, int64(baseY-2))
			b.WriteString(`" width="`)
			writeFloat1(b, barW)
			b.WriteString(`" height="2" rx="1" fill="var(--surface-muted)"/>`)
		}

		// Secondary bar: pages + audio minutes
		vol := m.Pages + m.AudioMinutes
		if vol > 0 && maxVol > 0 {
			vh := max(3.0, float64(plotH)*float64(vol)/float64(maxVol))
			vy := float64(baseY) - vh
			b.WriteString(`<rect x="`)
			writeFloat1(b, vx)
			b.WriteString(`" y="`)
			writeFloat1(b, vy)
			b.WriteString(`" width="`)
			writeFloat1(b, volW)
			b.WriteString(`" height="`)
			writeFloat1(b, vh)
			b.WriteString(`" rx="2" fill="var(--accent-2)" opacity="0.65" class="chart-bar"/>`)
		}

		// Month label
		b.WriteString(`<text x="`)
		writeFloat1(b, cx)
		b.WriteString(`" y="`)
		writeInt(b, int64(baseY+16))
		b.WriteString(`" text-anchor="middle" class="chart-axis">`)
		b.WriteString(shortMonthNames[i])
		b.WriteString(`</text></a>`)
	}

	// Footer caption
	b.WriteString(`<text x="`)
	writeInt(b, padL)
	b.WriteString(`" y="`)
	writeInt(b, height-8)
	b.WriteString(`" class="chart-axis">Total: `)
	writeUint(b, totalPages)
	b.WriteString(` pages · `)
	writeFloat1(b, float64(totalAudio)/60.0)
	b.WriteString(`h audio</text></svg>`)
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

	// Precompute maxScore and hoist per-year hrefs outside the 365-day render loop
	// (a 365/366-day window spans at most 2 distinct years; stack table handles up to 4).
	type yearHref struct {
		year int
		buf  [48]byte
		n    int
	}
	var yearHrefs [4]yearHref
	numYearHrefs := 0
	var maxScore uint64
	for _, d := range days {
		if sc := dayScore(d); sc > maxScore {
			maxScore = sc
		}
		if year := int(d.Date) / 10000; year > 0 && numYearHrefs < len(yearHrefs) {
			found := false
			for j := 0; j < numYearHrefs; j++ {
				if yearHrefs[j].year == year {
					found = true
					break
				}
			}
			if !found {
				e := &yearHrefs[numYearHrefs]
				e.year = year
				n := copy(e.buf[:], `/shelf?status=finished&amp;year=`)
				e.n = len(strconv.AppendInt(e.buf[:n], int64(year), 10))
				numYearHrefs++
			}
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

	b := getSVGBuf()
	defer putSVGBuf(b)
	if need := len(days)*160 + 512; b.Cap() < need {
		b.Grow(need)
	}

	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg heatmap-svg" viewBox="0 0 `)
	writeInt(b, width)
	b.WriteByte(' ')
	writeInt(b, height)
	b.WriteString(`" role="img" aria-label="Reading Streak Heatmap (`)
	writeInt(b, int64(len(days)))
	b.WriteString(` days, current streak `)
	writeInt(b, int64(currentStreak))
	b.WriteString(`, longest streak `)
	writeInt(b, int64(longestStreak))
	b.WriteString(`)"><title>Reading Streak Heatmap (`)
	writeInt(b, int64(len(days)))
	b.WriteString(` days, current streak `)
	writeInt(b, int64(currentStreak))
	b.WriteString(`, longest streak `)
	writeInt(b, int64(longestStreak))
	b.WriteString(`)</title>`)

	// Weekday labels (Mon, Wed, Fri)
	weekdays := [3]struct {
		row   int
		label string
	}{{1, "Mon"}, {3, "Wed"}, {5, "Fri"}}
	for _, wd := range weekdays {
		y := padT + wd.row*step + cell - 2
		b.WriteString(`<text x="`)
		writeInt(b, padL-6)
		b.WriteString(`" y="`)
		writeInt(b, int64(y))
		b.WriteString(`" text-anchor="end" class="chart-axis">`)
		b.WriteString(wd.label)
		b.WriteString(`</text>`)
	}

	// Month labels aligned to column starts + cells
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
			b.WriteString(`<text x="`)
			writeInt(b, int64(padL+col*step))
			b.WriteString(`" y="`)
			writeInt(b, padT-8)
			b.WriteString(`" class="chart-axis">`)
			b.WriteString(shortMonthNames[month-1])
			b.WriteString(`</text>`)
			lastMonth = month
			lastMonthCol = col
		}

		x := padL + col*step
		y := padT + row*step
		lvl := levelFor(d)
		linked := lvl > 0 && year > 0
		if linked {
			b.WriteString(`<a href="`)
			wrote := false
			for j := 0; j < numYearHrefs; j++ {
				if yearHrefs[j].year == year {
					b.Write(yearHrefs[j].buf[:yearHrefs[j].n])
					wrote = true
					break
				}
			}
			if !wrote {
				b.WriteString(`/shelf?status=finished&amp;year=`)
				writeInt(b, int64(year))
			}
			b.WriteString(`">`)
		}
		b.WriteString(`<rect x="`)
		writeInt(b, int64(x))
		b.WriteString(`" y="`)
		writeInt(b, int64(y))
		b.WriteString(`" width="11" height="11" rx="2" class="hm-cell hm-`)
		b.WriteByte(byte('0' + lvl))
		b.WriteString(`"><title>`)
		writeModelDate(b, d.Date)
		b.WriteString(`: `)
		writeUint(b, d.Pages)
		b.WriteString(` pages · `)
		writeUint(b, d.AudioMinutes)
		b.WriteString(` min · `)
		writeUint(b, uint64(d.BooksFinished))
		b.WriteString(` finished</title></rect>`)
		if linked {
			b.WriteString(`</a>`)
		}
	}

	// Footer: streak summary + discrete legend
	footY := height - 10
	b.WriteString(`<text x="`)
	writeInt(b, padL)
	b.WriteString(`" y="`)
	writeInt(b, int64(footY))
	b.WriteString(`" class="chart-axis">Current streak: `)
	writeInt(b, int64(currentStreak))
	b.WriteString(`d · Longest streak: `)
	writeInt(b, int64(longestStreak))
	b.WriteString(`d</text>`)

	legX := width - padR - 5*step - 56
	b.WriteString(`<text x="`)
	writeInt(b, int64(legX-4))
	b.WriteString(`" y="`)
	writeInt(b, int64(footY))
	b.WriteString(`" text-anchor="end" class="chart-axis">Less</text>`)
	for lvl := 0; lvl <= 4; lvl++ {
		b.WriteString(`<rect x="`)
		writeInt(b, int64(legX+lvl*step))
		b.WriteString(`" y="`)
		writeInt(b, int64(footY-cell+2))
		b.WriteString(`" width="11" height="11" rx="2" class="hm-cell hm-`)
		b.WriteByte(byte('0' + lvl))
		b.WriteString(`"/>`)
	}
	b.WriteString(`<text x="`)
	writeInt(b, int64(legX+5*step+2))
	b.WriteString(`" y="`)
	writeInt(b, int64(footY))
	b.WriteString(`" class="chart-axis">More</text></svg>`)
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
	const title = "Quarter-Star Rating Distribution"
	if ratedCount == 0 || maxCount == 0 {
		return emptyChartSVG(title, width, 150, "No rated books match this filter.")
	}

	b := getSVGBuf()
	defer putSVGBuf(b)

	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg" viewBox="0 0 `)
	writeInt(b, width)
	b.WriteByte(' ')
	writeInt(b, height)
	b.WriteString(`" role="img" aria-label="`)
	b.WriteString(title)
	b.WriteString(`"><title>`)
	b.WriteString(title)
	b.WriteString(` — mean `)
	writeFloat2(b, avg)
	b.WriteString(` stars across `)
	writeUint(b, uint64(ratedCount))
	b.WriteString(` books</title>`)

	// Mean rating badge
	b.WriteString(`<rect x="`)
	writeInt(b, width-padR-166)
	b.WriteString(`" y="6" width="166" height="22" rx="11" fill="var(--accent-soft)" stroke="var(--accent)" stroke-opacity="0.35"/><text x="`)
	writeInt(b, width-padR-83)
	b.WriteString(`" y="21" text-anchor="middle" class="chart-badge-text">Mean `)
	writeFloat2(b, avg)
	b.WriteString(` ★ · `)
	writeUint(b, uint64(ratedCount))
	b.WriteString(` rated</text>`)

	// Gridlines
	baseY := padT + plotH
	for i := 0; i <= 2; i++ {
		gy := baseY - (plotH*i)/2
		b.WriteString(`<line x1="`)
		writeInt(b, padL)
		b.WriteString(`" y1="`)
		writeInt(b, int64(gy))
		b.WriteString(`" x2="`)
		writeInt(b, width-padR)
		b.WriteString(`" y2="`)
		writeInt(b, int64(gy))
		b.WriteString(`" stroke="var(--border)" stroke-width="1"/><text x="`)
		writeInt(b, padL-6)
		b.WriteString(`" y="`)
		writeInt(b, int64(gy+4))
		b.WriteString(`" text-anchor="end" class="chart-axis">`)
		writeInt(b, int64((int(maxCount)*i)/2))
		b.WriteString(`</text>`)
	}

	slotW := float64(plotW) / 20.0
	barW := slotW * 0.76
	for i := 1; i <= 20; i++ {
		rStr := formatRating(model.Rating(i))
		count := hist[i]
		x := float64(padL) + float64(i-1)*slotW + (slotW-barW)/2

		// Strict url.Values.Encode() alphabetical key ordering: max_rating < min_rating.
		b.WriteString(`<a href="/shelf?max_rating=`)
		b.WriteString(rStr)
		b.WriteString(`&amp;min_rating=`)
		b.WriteString(rStr)
		b.WriteString(`" class="chart-bar-link"><title>`)
		b.WriteString(rStr)
		b.WriteString(` ★ — `)
		writeUint(b, uint64(count))
		b.WriteString(` books</title>`)
		if count > 0 {
			bh := max(4.0, float64(plotH)*float64(count)/float64(maxCount))
			by := float64(baseY) - bh
			fill := "var(--star)"
			if i%4 != 0 {
				fill = "var(--accent)"
			}
			b.WriteString(`<rect x="`)
			writeFloat1(b, x)
			b.WriteString(`" y="`)
			writeFloat1(b, by)
			b.WriteString(`" width="`)
			writeFloat1(b, barW)
			b.WriteString(`" height="`)
			writeFloat1(b, bh)
			b.WriteString(`" rx="3" fill="`)
			b.WriteString(fill)
			b.WriteString(`" class="chart-bar"/><text x="`)
			writeFloat1(b, x+barW/2)
			b.WriteString(`" y="`)
			writeFloat1(b, by-4)
			b.WriteString(`" text-anchor="middle" class="chart-value-sm">`)
			writeUint(b, uint64(count))
			b.WriteString(`</text>`)
		} else {
			b.WriteString(`<rect x="`)
			writeFloat1(b, x)
			b.WriteString(`" y="`)
			writeInt(b, int64(baseY-2))
			b.WriteString(`" width="`)
			writeFloat1(b, barW)
			b.WriteString(`" height="2" rx="1" fill="var(--surface-muted)"/>`)
		}
		if i == 2 || i%4 == 0 {
			b.WriteString(`<text x="`)
			writeFloat1(b, x+barW/2)
			b.WriteString(`" y="`)
			writeInt(b, int64(baseY+16))
			b.WriteString(`" text-anchor="middle" class="chart-axis">`)
			if i%4 == 0 {
				b.WriteString(wholeStarLabels[i/4])
			} else {
				b.WriteString(rStr)
			}
			b.WriteString(`</text>`)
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

	b := getSVGBuf()
	defer putSVGBuf(b)

	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg" viewBox="0 0 `)
	writeInt(b, width)
	b.WriteByte(' ')
	writeInt(b, int64(height))
	b.WriteString(`" role="img" aria-label="`)
	writeEscapedHTML(b, title)
	b.WriteString(`"><title>`)
	writeEscapedHTML(b, title)
	b.WriteString(`</title>`)

	for i, it := range items {
		y := padT + i*rowH
		fillW := float64(barW) * float64(it.Count) / float64(maxCount)
		if it.Count > 0 && fillW < 6 {
			fillW = 6
		}
		b.WriteString(`<a href="/shelf?`)
		writeQueryEscaped(b, queryParam)
		b.WriteByte('=')
		writeQueryEscaped(b, it.Key)
		b.WriteString(`" class="chart-bar-link"><title>`)
		writeEscapedHTML(b, it.Label)
		b.WriteString(`: `)
		writeUint(b, uint64(it.Count))
		b.WriteString(` books</title><text x="`)
		writeInt(b, labelW)
		b.WriteString(`" y="`)
		writeInt(b, int64(y+12))
		b.WriteString(`" text-anchor="end" class="chart-label">`)
		writeSVGTruncatedEscaped(b, it.Label, 18)
		b.WriteString(`</text><rect x="`)
		writeInt(b, barX)
		b.WriteString(`" y="`)
		writeInt(b, int64(y))
		b.WriteString(`" width="`)
		writeInt(b, barW)
		b.WriteString(`" height="`)
		writeInt(b, barH)
		b.WriteString(`" rx="4" fill="var(--surface-muted)"/>`)
		if fillW > 0 {
			b.WriteString(`<rect x="`)
			writeInt(b, barX)
			b.WriteString(`" y="`)
			writeInt(b, int64(y))
			b.WriteString(`" width="`)
			writeFloat1(b, fillW)
			b.WriteString(`" height="`)
			writeInt(b, barH)
			b.WriteString(`" rx="4" fill="var(--accent)" class="chart-bar"/>`)
		}
		b.WriteString(`<text x="`)
		writeInt(b, barX+barW+8)
		b.WriteString(`" y="`)
		writeInt(b, int64(y+12))
		b.WriteString(`" class="chart-value">`)
		writeUint(b, uint64(it.Count))
		b.WriteString(`</text></a>`)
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
	all := [5]fmtEntry{
		{"hardcover", "Hardcover", counts[model.FormatHardcover], "var(--accent)"},
		{"paperback", "Paperback", counts[model.FormatPaperback], "var(--accent-2)"},
		{"ebook", "Ebook", counts[model.FormatEbook], "var(--star)"},
		{"audiobook", "Audiobook", counts[model.FormatAudiobook], "#5c7a99"},
		{"print", "Print", counts[model.FormatPrint], "var(--muted)"},
	}
	var activeBuf [5]fmtEntry
	active := activeBuf[:0]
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

	b := getSVGBuf()
	defer putSVGBuf(b)

	b.WriteString(`<svg xmlns="http://www.w3.org/2000/svg" class="chart-svg" viewBox="0 0 `)
	writeInt(b, width)
	b.WriteByte(' ')
	writeInt(b, int64(height))
	b.WriteString(`" role="img" aria-label="Format Breakdown (`)
	writeUint(b, uint64(total))
	b.WriteString(` total)"><title>Format Breakdown (`)
	writeUint(b, uint64(total))
	b.WriteString(` total)</title>`)

	// Background track
	b.WriteString(`<rect x="`)
	writeInt(b, padX)
	b.WriteString(`" y="`)
	writeInt(b, stackY)
	b.WriteString(`" width="`)
	writeInt(b, stackW)
	b.WriteString(`" height="`)
	writeInt(b, stackH)
	b.WriteString(`" rx="6" fill="var(--surface-muted)"/>`)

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
		b.WriteString(`<a href="/shelf?format=`)
		b.WriteString(f.key)
		b.WriteString(`" class="chart-bar-link"><title>`)
		b.WriteString(f.label)
		b.WriteString(`: `)
		writeUint(b, uint64(f.count))
		b.WriteString(` books (`)
		writeFloat0(b, pct)
		b.WriteString(`%)</title><rect x="`)
		writeFloat1(b, curX)
		b.WriteString(`" y="`)
		writeInt(b, stackY)
		b.WriteString(`" width="`)
		writeFloat1(b, segW)
		b.WriteString(`" height="`)
		writeInt(b, stackH)
		b.WriteString(`" fill="`)
		b.WriteString(f.color)
		b.WriteString(`"/></a>`)
		curX += segW
	}

	// Clickable legend rows
	for i, f := range active {
		y := legY + i*rowH
		pct := float64(f.count) * 100 / float64(total)
		b.WriteString(`<a href="/shelf?format=`)
		b.WriteString(f.key)
		b.WriteString(`" class="chart-bar-link"><title>Show `)
		b.WriteString(f.label)
		b.WriteString(` books (`)
		writeUint(b, uint64(f.count))
		b.WriteString(`)</title><rect x="`)
		writeInt(b, padX)
		b.WriteString(`" y="`)
		writeInt(b, int64(y+2))
		b.WriteString(`" width="12" height="12" rx="3" fill="`)
		b.WriteString(f.color)
		b.WriteString(`"/><text x="`)
		writeInt(b, padX+20)
		b.WriteString(`" y="`)
		writeInt(b, int64(y+12))
		b.WriteString(`" class="chart-label">`)
		b.WriteString(f.label)
		b.WriteString(`</text><text x="`)
		writeInt(b, width-padX)
		b.WriteString(`" y="`)
		writeInt(b, int64(y+12))
		b.WriteString(`" text-anchor="end" class="chart-value">`)
		writeUint(b, uint64(f.count))
		b.WriteString(` (`)
		writeFloat0(b, pct)
		b.WriteString(`%)</text></a>`)
	}

	b.WriteString(`</svg>`)
	return template.HTML(b.String())
}
