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
