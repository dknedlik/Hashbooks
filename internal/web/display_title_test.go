package web

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
)

func TestDisplayTitle(t *testing.T) {
	tests := []struct {
		name      string
		workTitle string
		ed        model.Edition
		want      string
	}{
		{
			name:      "empty edition title",
			workTitle: "Les trois Mousquetaires",
			ed:        model.Edition{Language: "eng"},
			want:      "Les trois Mousquetaires",
		},
		{
			name:      "whitespace edition title",
			workTitle: "Les trois Mousquetaires",
			ed:        model.Edition{Title: "   ", Language: "eng"},
			want:      "Les trois Mousquetaires",
		},
		{
			name:      "same title case-insensitive",
			workTitle: "Dune",
			ed:        model.Edition{Title: "  dune ", Language: "eng"},
			want:      "Dune",
		},
		{
			name:      "french work with eng edition",
			workTitle: "Les trois Mousquetaires",
			ed:        model.Edition{Title: "The Three Musketeers", Language: "eng"},
			want:      "The Three Musketeers",
		},
		{
			name:      "french work with en-GB edition",
			workTitle: "Les trois Mousquetaires",
			ed:        model.Edition{Title: "The Three Musketeers", Language: "en-GB"},
			want:      "The Three Musketeers",
		},
		{
			name:      "french work with EN-US edition",
			workTitle: "Les trois Mousquetaires",
			ed:        model.Edition{Title: "The Three Musketeers", Language: " EN-US "},
			want:      "The Three Musketeers",
		},
		{
			name:      "french work with en edition",
			workTitle: "Les trois Mousquetaires",
			ed:        model.Edition{Title: "The Three Musketeers", Language: "en"},
			want:      "The Three Musketeers",
		},
		{
			name:      "french work with unknown language keeps work title",
			workTitle: "Les trois Mousquetaires",
			ed:        model.Edition{Title: "The Three Musketeers", Language: ""},
			want:      "Les trois Mousquetaires",
		},
		{
			name:      "russian work with latin edition and empty language",
			workTitle: "Преступление и наказание",
			ed:        model.Edition{Title: "Crime and Punishment"},
			want:      "Crime and Punishment",
		},
		{
			name:      "russian master and margarita with latin edition and empty language",
			workTitle: "Мастер и Маргарита",
			ed:        model.Edition{Title: "The Master and Margarita"},
			want:      "The Master and Margarita",
		},
		{
			name:      "cjk work with latin edition and empty language",
			workTitle: "三体",
			ed:        model.Edition{Title: "The Three-Body Problem"},
			want:      "The Three-Body Problem",
		},
		{
			name:      "non-latin work with non-latin edition keeps work title",
			workTitle: "Преступление и наказание",
			ed:        model.Edition{Title: "Злочин і кара", Language: "ukr"},
			want:      "Преступление и наказание",
		},
		{
			name:      "clean english work with french edition keeps english",
			workTitle: "Crime and Punishment",
			ed:        model.Edition{Title: "Le Crime et le Châtiment", Language: "fre"},
			want:      "Crime and Punishment",
		},
		{
			name:      "latin diacritics work with non-english edition keeps work title",
			workTitle: "Les Misérables",
			ed:        model.Edition{Title: "Los Miserables", Language: "spa"},
			want:      "Les Misérables",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := displayTitle(tc.workTitle, tc.ed); got != tc.want {
				t.Errorf("displayTitle(%q, {Title:%q, Lang:%q}) = %q, want %q",
					tc.workTitle, tc.ed.Title, tc.ed.Language, got, tc.want)
			}
		})
	}
}

func TestDisplayTitleShelfAndBookRoutes(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: false})

	digest := sha256.Sum256([]byte("fake-cover-bytes"))
	digestHex := hex.EncodeToString(digest[:])
	coverDir := filepath.Join(env.dir, "covers", digestHex[:2])
	if err := os.MkdirAll(coverDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(coverDir, digestHex+".jpg"), []byte("fake-cover-bytes"), 0644); err != nil {
		t.Fatal(err)
	}

	regRec := env.postAnonForm(t, "/register", url.Values{
		"handle":       {"reader"},
		"display_name": {"Reader"},
		"email":        {"reader@example.com"},
		"password":     {"correct-horse-battery"},
	})
	if regRec.Code != http.StatusSeeOther {
		t.Fatalf("register: expected 303, got %d (%s)", regRec.Code, regRec.Body.String())
	}
	sid := findCookie(regRec, "__Host-sid")
	if sid == nil {
		t.Fatal("missing session cookie after register")
	}

	type bookCase struct {
		name             string
		workKey          string
		workTitle        string
		author           string
		edTitle          string
		edLang           string
		wantDisplay      string
		wantOriginalLine bool
	}
	cases := []bookCase{
		{
			name:             "french work with eng edition",
			workKey:          "work:musketeers",
			workTitle:        "Les trois Mousquetaires",
			author:           "Alexandre Dumas",
			edTitle:          "The Three Musketeers",
			edLang:           "eng",
			wantDisplay:      "The Three Musketeers",
			wantOriginalLine: true,
		},
		{
			name:             "russian work with latin edition and empty lang",
			workKey:          "work:crime",
			workTitle:        "Преступление и наказание",
			author:           "Fyodor Dostoevsky",
			edTitle:          "Crime and Punishment",
			edLang:           "",
			wantDisplay:      "Crime and Punishment",
			wantOriginalLine: true,
		},
		{
			name:             "english work with french edition",
			workKey:          "work:moby",
			workTitle:        "Moby-Dick",
			author:           "Herman Melville",
			edTitle:          "Moby-Dick ou la Baleine",
			edLang:           "fre",
			wantDisplay:      "Moby-Dick",
			wantOriginalLine: false,
		},
	}

	var workIDs []uint32
	for _, tc := range cases {
		work, err := env.st.PutWork(model.Work{
			Key:     tc.workKey,
			Title:   tc.workTitle,
			Authors: []string{tc.author},
		})
		if err != nil {
			t.Fatalf("%s: put work: %v", tc.name, err)
		}
		ed, err := env.st.PutEdition(model.Edition{
			WorkID:      work.ID,
			Title:       tc.edTitle,
			Format:      model.FormatPaperback,
			Language:    tc.edLang,
			CoverSHA256: digest,
		})
		if err != nil {
			t.Fatalf("%s: put edition: %v", tc.name, err)
		}
		addPath := "/add?q=" + url.QueryEscape(tc.workTitle)
		addPage := env.get(addPath, sid)
		if addPage.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d", addPath, addPage.Code)
		}
		addCSRF := extractCSRFForAction(t, addPage.Body.String(), "/add")
		addRec := env.postForm("/add", url.Values{
			"csrf":       {addCSRF},
			"work_id":    {fmt.Sprint(work.ID)},
			"edition_id": {fmt.Sprint(ed.ID)},
			"status":     {"tbr"},
		}, sid)
		if addRec.Code != http.StatusSeeOther {
			t.Fatalf("%s: POST /add got %d (%s)", tc.name, addRec.Code, addRec.Body.String())
		}
		workIDs = append(workIDs, work.ID)
	}

	shelfRec := env.get("/shelf", sid)
	if shelfRec.Code != http.StatusOK {
		t.Fatalf("GET /shelf: got %d", shelfRec.Code)
	}
	shelfBody := shelfRec.Body.String()
	for _, tc := range cases {
		wantCardTitle := `<div class="book-card-title">` + tc.wantDisplay + `</div>`
		if !strings.Contains(shelfBody, wantCardTitle) {
			t.Errorf("%s: /shelf missing card title %q", tc.name, wantCardTitle)
		}
		wantAlt := `alt="Cover of ` + tc.wantDisplay + `"`
		if !strings.Contains(shelfBody, wantAlt) {
			t.Errorf("%s: /shelf missing cover alt %q", tc.name, wantAlt)
		}
		if tc.wantOriginalLine && strings.Contains(shelfBody, `<div class="book-card-title">`+tc.workTitle+`</div>`) {
			t.Errorf("%s: /shelf unexpectedly displayed original foreign title %q", tc.name, tc.workTitle)
		}
	}

	for i, tc := range cases {
		bookRec := env.get(fmt.Sprintf("/book/%d", workIDs[i]), sid)
		if bookRec.Code != http.StatusOK {
			t.Fatalf("%s: GET /book/%d got %d", tc.name, workIDs[i], bookRec.Code)
		}
		bookBody := bookRec.Body.String()
		wantH1 := `<h1>` + tc.wantDisplay + `</h1>`
		if !strings.Contains(bookBody, wantH1) {
			t.Errorf("%s: /book/%d missing %q", tc.name, workIDs[i], wantH1)
		}
		wantAlt := `alt="Cover of ` + tc.wantDisplay + `"`
		if !strings.Contains(bookBody, wantAlt) {
			t.Errorf("%s: /book/%d missing cover alt %q", tc.name, workIDs[i], wantAlt)
		}
		origLine := `Original title: ` + tc.workTitle
		if tc.wantOriginalLine {
			if !strings.Contains(bookBody, origLine) {
				t.Errorf("%s: /book/%d missing %q", tc.name, workIDs[i], origLine)
			}
		} else {
			if strings.Contains(bookBody, "Original title:") {
				t.Errorf("%s: /book/%d unexpectedly showed Original title line", tc.name, workIDs[i])
			}
		}
	}
}

func TestDisplayTitleForWork(t *testing.T) {
	tests := []struct {
		name      string
		workTitle string
		preferred model.Edition
		eds       []model.Edition
		want      string
	}{
		{
			name:      "preferred english edition wins directly",
			workTitle: "Мастер и Маргарита",
			preferred: model.Edition{ID: 2, Title: "The Master and Margarita", Language: "eng"},
			eds: []model.Edition{
				{ID: 1, Title: "Мастер и Маргарита", Language: "rus"},
				{ID: 2, Title: "The Master and Margarita", Language: "eng"},
			},
			want: "The Master and Margarita",
		},
		{
			name:      "zero preferred with russian work prefers eng over earlier latin",
			workTitle: "Мастер и Маргарита",
			preferred: model.Edition{},
			eds: []model.Edition{
				{ID: 1, Title: "Мастер и Маргарита", Language: "rus"},
				{ID: 2, Title: "Le Maître et Marguerite", Language: "fre"},
				{ID: 3, Title: "The Master and Margarita", Language: "eng"},
			},
			want: "The Master and Margarita",
		},
		{
			name:      "russian preferred edition falls back to english sibling",
			workTitle: "Мастер и Маргарита",
			preferred: model.Edition{ID: 1, Title: "Мастер и Маргарита", Language: "rus"},
			eds: []model.Edition{
				{ID: 1, Title: "Мастер и Маргарита", Language: "rus"},
				{ID: 2, Title: "The Master and Margarita", Language: "eng"},
			},
			want: "The Master and Margarita",
		},
		{
			name:      "russian preferred edition falls back to latin sibling with empty lang",
			workTitle: "Мастер и Маргарита",
			preferred: model.Edition{ID: 1, Title: "Мастер и Маргарита", Language: "rus"},
			eds: []model.Edition{
				{ID: 1, Title: "Мастер и Маргарита", Language: "rus"},
				{ID: 2, Title: "The Master and Margarita"},
			},
			want: "The Master and Margarita",
		},
		{
			name:      "zero preferred with french work picks eng sibling",
			workTitle: "Les trois Mousquetaires",
			preferred: model.Edition{},
			eds: []model.Edition{
				{ID: 1, Title: "The Three Musketeers", Language: "eng"},
			},
			want: "The Three Musketeers",
		},
		{
			name:      "zero preferred with french work keeps work title if sibling lang unknown",
			workTitle: "Les trois Mousquetaires",
			preferred: model.Edition{},
			eds: []model.Edition{
				{ID: 1, Title: "The Three Musketeers"},
			},
			want: "Les trois Mousquetaires",
		},
		{
			name:      "english work with english preferred ignores other edition",
			workTitle: "Dune",
			preferred: model.Edition{ID: 1, Title: "Dune", Language: "eng"},
			eds: []model.Edition{
				{ID: 1, Title: "Dune", Language: "eng"},
				{ID: 2, Title: "Dune: Deluxe Edition", Language: "eng"},
			},
			want: "Dune",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := service.DisplayTitleForWork(tc.workTitle, tc.preferred, tc.eds); got != tc.want {
				t.Errorf("DisplayTitleForWork(%q, %+v, ...) = %q, want %q", tc.workTitle, tc.preferred, got, tc.want)
			}
		})
	}
}

func TestDisplayTitleJournalShelfOverlapShareAndCoverFallback(t *testing.T) {
	const (
		origTitle = "Мастер и Маргарита"
		engTitle  = "The Master and Margarita"
	)

	for _, tc := range []struct {
		name         string
		useEnglishID bool
	}{
		{name: "english_edition_id", useEnglishID: true},
		{name: "zero_edition_id", useEnglishID: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, Options{InsecureHTTP: true})

			reg := env.postAnonForm(t, "/register", url.Values{
				"handle":   {"bulgakov"},
				"email":    {"bulgakov@example.com"},
				"password": {"correct-horse-battery"},
			})
			if reg.Code != http.StatusSeeOther {
				t.Fatalf("register: got %d (%s)", reg.Code, reg.Body.String())
			}
			sid := findCookie(reg, env.srv.sessionCookieName())
			if sid == nil {
				t.Fatal("missing session cookie")
			}

			work, err := env.st.PutWork(model.Work{
				Key:         "work:master",
				Title:       origTitle,
				Authors:     []string{"Mikhail Bulgakov"},
				Year:        1967,
				MedianPages: 412,
			})
			if err != nil {
				t.Fatal(err)
			}
			// Insert Russian edition first so naive editions[0] fallback would leak Cyrillic.
			rusEd, err := env.st.PutEdition(model.Edition{
				WorkID:    work.ID,
				Title:     origTitle,
				Format:    model.FormatPaperback,
				Language:  "rus",
				PageCount: 412,
			})
			if err != nil {
				t.Fatal(err)
			}
			engEd, err := env.st.PutEdition(model.Edition{
				WorkID:    work.ID,
				Title:     engTitle,
				Format:    model.FormatPaperback,
				Language:  "eng",
				PageCount: 412,
			})
			if err != nil {
				t.Fatal(err)
			}

			var selectedEdID uint32
			if tc.useEnglishID {
				selectedEdID = engEd.ID
			}

			if _, err := env.svc.AddBook(1, service.AddBookInput{
				WorkID:      work.ID,
				EditionID:   selectedEdID,
				Status:      model.StatusReading,
				StartedDate: 20260301,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := env.svc.UpdateStatus(1, work.ID, model.StatusFinished, selectedEdID, 20260315); err != nil {
				t.Fatal(err)
			}
			if _, err := env.svc.RateAndReview(1, work.ID, service.RateReviewInput{Rating: 20}); err != nil {
				t.Fatal(err)
			}
			if _, err := env.svc.SetFavorite(1, work.ID, true, 1); err != nil {
				t.Fatal(err)
			}

			// Add a second overlapping book so GetBookDetail returns the Russian work in OverlappingReads.
			otherWork, err := env.st.PutWork(model.Work{
				Key:         "work:other",
				Title:       "Short Companion",
				Authors:     []string{"Another Author"},
				Year:        2020,
				MedianPages: 120,
			})
			if err != nil {
				t.Fatal(err)
			}
			otherEd, err := env.st.PutEdition(model.Edition{
				WorkID:    otherWork.ID,
				Title:     "Short Companion",
				Format:    model.FormatPaperback,
				Language:  "eng",
				PageCount: 120,
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := env.svc.AddBook(1, service.AddBookInput{
				WorkID:      otherWork.ID,
				EditionID:   otherEd.ID,
				Status:      model.StatusReading,
				StartedDate: 20260305,
			}); err != nil {
				t.Fatal(err)
			}
			if _, err := env.svc.UpdateStatus(1, otherWork.ID, model.StatusFinished, otherEd.ID, 20260310); err != nil {
				t.Fatal(err)
			}

			// /shelf must display English title even when EditionID == 0.
			shelfRec := env.get("/shelf", sid)
			if shelfRec.Code != http.StatusOK {
				t.Fatalf("GET /shelf: got %d", shelfRec.Code)
			}
			shelfBody := shelfRec.Body.String()
			wantCard := `<div class="book-card-title">` + engTitle + `</div>`
			if !strings.Contains(shelfBody, wantCard) {
				t.Errorf("/shelf missing %q", wantCard)
			}
			if strings.Contains(shelfBody, `<div class="book-card-title">`+origTitle+`</div>`) {
				t.Errorf("/shelf leaked original title %q", origTitle)
			}

			// /book/{id} must also display English title even when EditionID == 0 and ed0 is Russian.
			bookRec := env.get(fmt.Sprintf("/book/%d", work.ID), sid)
			if bookRec.Code != http.StatusOK {
				t.Fatalf("GET /book/%d: got %d", work.ID, bookRec.Code)
			}
			bookBody := bookRec.Body.String()
			wantH1 := `<h1>` + engTitle + `</h1>`
			if !strings.Contains(bookBody, wantH1) {
				t.Errorf("/book/%d missing %q", work.ID, wantH1)
			}
			if !strings.Contains(bookBody, `Original title: `+origTitle) {
				t.Errorf("/book/%d missing Original title line for %q", work.ID, origTitle)
			}

			// /journal/2026 must display English title on Finished Books, Longest Book, and Highest Rated.
			j, err := env.svc.GetJournal(1, 2026, 0)
			if err != nil {
				t.Fatal(err)
			}
			if j.LongestBook == nil || j.LongestBook.Title != engTitle {
				t.Errorf("LongestBook = %+v, want title %q", j.LongestBook, engTitle)
			}
			if j.HighestRated == nil || j.HighestRated.Title != engTitle {
				t.Errorf("HighestRated = %+v, want title %q", j.HighestRated, engTitle)
			}
			foundFinished := false
			for _, fb := range j.FinishedBooks {
				if fb.WorkID == work.ID {
					foundFinished = true
					if fb.Title != engTitle {
						t.Errorf("FinishedBooks entry title = %q, want %q", fb.Title, engTitle)
					}
				}
			}
			if !foundFinished {
				t.Fatal("missing Master and Margarita in FinishedBooks")
			}

			journalRec := env.get("/journal/2026", sid)
			if journalRec.Code != http.StatusOK {
				t.Fatalf("GET /journal/2026: got %d", journalRec.Code)
			}
			journalBody := journalRec.Body.String()
			if !strings.Contains(journalBody, engTitle) {
				t.Errorf("/journal/2026 missing %q", engTitle)
			}
			if strings.Contains(journalBody, origTitle) {
				t.Errorf("/journal/2026 leaked original title %q", origTitle)
			}

			// GetBookDetail OverlappingReads must display English title.
			detail, err := env.svc.GetBookDetail(1, otherWork.ID)
			if err != nil {
				t.Fatal(err)
			}
			if len(detail.OverlappingReads) != 1 || detail.OverlappingReads[0].WorkID != work.ID {
				t.Fatalf("OverlappingReads = %+v, want work %d", detail.OverlappingReads, work.ID)
			}
			if detail.OverlappingReads[0].Title != engTitle {
				t.Errorf("OverlappingReads[0].Title = %q, want %q", detail.OverlappingReads[0].Title, engTitle)
			}

			// BuildShareProjection (wrap year + favorites) must display English title.
			wrapLink, rawWrap, err := env.svc.CreateShareLink(1, service.CreateShareLinkInput{
				Kind: model.ShareKindWrapYear,
				Year: 2026,
			})
			if err != nil {
				t.Fatalf("CreateShareLink wrap: %v", err)
			}
			wrapTarget, ok := env.svc.ResolveShareLink(rawWrap)
			if !ok || wrapTarget.Link.ID != wrapLink.ID {
				t.Fatal("ResolveShareLink wrap failed")
			}
			wrapProj, _, err := env.svc.BuildShareProjection(wrapTarget)
			if err != nil {
				t.Fatalf("BuildShareProjection wrap: %v", err)
			}
			foundShare := false
			for _, sb := range wrapProj.Books {
				if sb.WorkID == work.ID {
					foundShare = true
					if sb.Title != engTitle {
						t.Errorf("wrap ShareBook.Title = %q, want %q", sb.Title, engTitle)
					}
				}
			}
			if !foundShare {
				t.Fatal("missing Master and Margarita in wrap ShareProjection")
			}

			favLink, rawFav, err := env.svc.CreateShareLink(1, service.CreateShareLinkInput{
				Kind: model.ShareKindFavorites,
			})
			if err != nil {
				t.Fatalf("CreateShareLink favorites: %v", err)
			}
			favTarget, ok := env.svc.ResolveShareLink(rawFav)
			if !ok || favTarget.Link.ID != favLink.ID {
				t.Fatal("ResolveShareLink favorites failed")
			}
			favProj, _, err := env.svc.BuildShareProjection(favTarget)
			if err != nil {
				t.Fatalf("BuildShareProjection favorites: %v", err)
			}
			if len(favProj.Books) != 1 || favProj.Books[0].Title != engTitle {
				t.Errorf("favorites ShareProjection Books = %+v, want title %q", favProj.Books, engTitle)
			}

			// Fallback cover SVGs must display English title (not Russian).
			for _, coverURL := range []string{
				fmt.Sprintf("/covers/edition/%d?local=1", rusEd.ID),
				fmt.Sprintf("/covers/edition/%d", rusEd.ID),
				fmt.Sprintf("/covers/work/%d?local=1", work.ID),
			} {
				covRec := env.get(coverURL, sid)
				if covRec.Code != http.StatusOK {
					t.Errorf("GET %s: got %d", coverURL, covRec.Code)
					continue
				}
				svg := covRec.Body.String()
				if !strings.Contains(svg, "Master") || !strings.Contains(svg, "Margarita") {
					t.Errorf("GET %s SVG missing English title words: %s", coverURL, svg)
				}
				if strings.Contains(svg, "Мастер") || strings.Contains(svg, "Маргарита") {
					t.Errorf("GET %s SVG leaked Russian title: %s", coverURL, svg)
				}
			}
		})
	}
}

func TestDisplayTitleZeroEditionBookParity(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})

	reg := env.postAnonForm(t, "/register", url.Values{
		"handle":   {"dumas"},
		"email":    {"dumas@example.com"},
		"password": {"correct-horse-battery"},
	})
	if reg.Code != http.StatusSeeOther {
		t.Fatalf("register: got %d (%s)", reg.Code, reg.Body.String())
	}
	sid := findCookie(reg, env.srv.sessionCookieName())
	if sid == nil {
		t.Fatal("missing session cookie")
	}

	// Latin non-English work with French edition[0] and English edition[1].
	// Passing editions[0] instead of zero Edition{} would suppress scanning editions[1].
	const (
		origTitle = "Les trois Mousquetaires"
		engTitle  = "The Three Musketeers"
	)
	work, err := env.st.PutWork(model.Work{
		Key:     "work:musketeers-zero-ed",
		Title:   origTitle,
		Authors: []string{"Alexandre Dumas"},
		Year:    1844,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.PutEdition(model.Edition{
		WorkID:   work.ID,
		Title:    origTitle,
		Format:   model.FormatPaperback,
		Language: "fre",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.st.PutEdition(model.Edition{
		WorkID:   work.ID,
		Title:    engTitle,
		Format:   model.FormatPaperback,
		Language: "eng",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := env.svc.AddBook(1, service.AddBookInput{
		WorkID:    work.ID,
		EditionID: 0,
		Status:    model.StatusTBR,
	}); err != nil {
		t.Fatal(err)
	}

	shelfRec := env.get("/shelf", sid)
	if shelfRec.Code != http.StatusOK {
		t.Fatalf("GET /shelf: got %d", shelfRec.Code)
	}
	if !strings.Contains(shelfRec.Body.String(), `<div class="book-card-title">`+engTitle+`</div>`) {
		t.Errorf("/shelf missing English title %q", engTitle)
	}

	bookRec := env.get(fmt.Sprintf("/book/%d", work.ID), sid)
	if bookRec.Code != http.StatusOK {
		t.Fatalf("GET /book/%d: got %d", work.ID, bookRec.Code)
	}
	bookBody := bookRec.Body.String()
	if !strings.Contains(bookBody, `<h1>`+engTitle+`</h1>`) {
		t.Errorf("/book/%d missing English h1 %q", work.ID, engTitle)
	}
	if !strings.Contains(bookBody, `Original title: `+origTitle) {
		t.Errorf("/book/%d missing Original title line for %q", work.ID, origTitle)
	}
}
