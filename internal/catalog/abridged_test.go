package catalog

import (
	"encoding/json"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
)

func TestArchiveAbridgedLossySafeMapping(t *testing.T) {
	cases := []struct {
		name string
		rec  olarchive.EditionRecord
		want model.AbridgedState
	}{
		{
			name: "true maps to AbridgedYes",
			rec: olarchive.EditionRecord{
				OLEditionNum: 1,
				Title:        "Dune (Abridged)",
				Format:       olarchive.FormatAudiobook,
				Abridged:     true,
			},
			want: model.AbridgedYes,
		},
		{
			name: "false maps to AbridgedUnknown",
			rec: olarchive.EditionRecord{
				OLEditionNum: 2,
				Title:        "Dune",
				Format:       olarchive.FormatPrint,
				Abridged:     false,
			},
			want: model.AbridgedUnknown,
		},
		{
			name: "false never fabricates AbridgedUnabridged even when title says Unabridged",
			rec: olarchive.EditionRecord{
				OLEditionNum: 3,
				Title:        "Dune (Unabridged)",
				Format:       olarchive.FormatAudiobook,
				Abridged:     false,
			},
			want: model.AbridgedUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := archiveEditionToModel(tc.rec, 0).Abridged
			if got != tc.want {
				t.Fatalf("archiveEditionToModel(%+v).Abridged = %v, want %v", tc.rec, got, tc.want)
			}
			if got == model.AbridgedUnabridged {
				t.Fatalf("archiveEditionToModel must never emit AbridgedUnabridged for OLA1 record %+v", tc.rec)
			}
		})
	}
}

func TestOLArchivePromotionPersistsAbridged(t *testing.T) {
	works := []olarchive.WorkRecord{
		{
			OLWorkNum:        501,
			Title:            "Dune",
			Authors:          []string{"Frank Herbert"},
			FirstPublishYear: 1965,
			Editions: []olarchive.EditionRecord{
				{
					OLEditionNum: 601,
					Title:        "Dune (Abridged)",
					Format:       olarchive.FormatAudiobook,
					PublishYear:  2007,
					Abridged:     true,
				},
				{
					OLEditionNum: 602,
					Title:        "Dune (Unabridged)",
					Format:       olarchive.FormatAudiobook,
					PublishYear:  2007,
					Abridged:     false,
				},
			},
		},
	}

	arch := buildTestArchive(t, works, olarchive.WriterOptions{})
	c, st, _, _, _ := setup(t, Options{
		DisableRemote: true,
		OLArchive:     arch,
	})
	ctx := t.Context()

	remoteEds := checked(c.ListRemoteEditions(ctx, "/works/OL501W", 10))(t)
	if len(remoteEds) != 2 {
		t.Fatalf("ListRemoteEditions len = %d, want 2", len(remoteEds))
	}
	if remoteEds[0].Abridged != model.AbridgedYes {
		t.Fatalf("OL601M Abridged = %v, want AbridgedYes", remoteEds[0].Abridged)
	}
	if remoteEds[1].Abridged != model.AbridgedUnknown {
		t.Fatalf("OL602M Abridged = %v, want AbridgedUnknown", remoteEds[1].Abridged)
	}

	_, abridgedEd, err := c.MaterializeOpenLibrary(ctx, "/works/OL501W", "/books/OL601M", "")
	ok(t, err)
	if abridgedEd.Abridged != model.AbridgedYes {
		t.Fatalf("promoted OL601M Abridged = %v, want AbridgedYes", abridgedEd.Abridged)
	}
	storedAbridged, found := st.FindEditionByOpenLibraryKey("/books/OL601M")
	if !found || storedAbridged.Abridged != model.AbridgedYes {
		t.Fatalf("stored OL601M = %+v (found=%v), want AbridgedYes", storedAbridged, found)
	}

	_, unknownEd, err := c.MaterializeOpenLibrary(ctx, "/works/OL501W", "/books/OL602M", "")
	ok(t, err)
	if unknownEd.Abridged != model.AbridgedUnknown {
		t.Fatalf("promoted OL602M Abridged = %v, want AbridgedUnknown", unknownEd.Abridged)
	}
	storedUnknown, found := st.FindEditionByOpenLibraryKey("/books/OL602M")
	if !found || storedUnknown.Abridged != model.AbridgedUnknown {
		t.Fatalf("stored OL602M = %+v (found=%v), want AbridgedUnknown", storedUnknown, found)
	}
}

func TestOpenLibraryEditionAbridgedParsing(t *testing.T) {
	cases := []struct {
		name string
		raw  olBook
		want model.AbridgedState
	}{
		{
			name: "physical format abridged",
			raw:  olBook{Title: "Dune", PhysicalFormat: "Audiobook, abridged"},
			want: model.AbridgedYes,
		},
		{
			name: "physical format unabridged",
			raw:  olBook{Title: "Dune", PhysicalFormat: "Audiobook, unabridged"},
			want: model.AbridgedUnabridged,
		},
		{
			name: "physical format non-abridged",
			raw:  olBook{Title: "Dune", PhysicalFormat: "Audio CD (non-abridged)"},
			want: model.AbridgedUnabridged,
		},
		{
			name: "physical format un-abridged",
			raw:  olBook{Title: "Dune", PhysicalFormat: "MP3, un-abridged"},
			want: model.AbridgedUnabridged,
		},
		{
			name: "physical format conflict stays unknown",
			raw:  olBook{Title: "Dune", PhysicalFormat: "Abridged / Unabridged"},
			want: model.AbridgedUnknown,
		},
		{
			name: "physical format negation stays unknown",
			raw:  olBook{Title: "Dune", PhysicalFormat: "Not abridged"},
			want: model.AbridgedUnknown,
		},
		{
			name: "physical format semi-abridged stays unknown",
			raw:  olBook{Title: "Dune", PhysicalFormat: "semi-abridged"},
			want: model.AbridgedUnknown,
		},
		{
			name: "physical format plain hardcover stays unknown",
			raw:  olBook{Title: "Dune", PhysicalFormat: "Hardcover"},
			want: model.AbridgedUnknown,
		},
		{
			name: "title parenthetical abridged",
			raw:  olBook{Title: "Dune (Abridged) [sound recording]"},
			want: model.AbridgedYes,
		},
		{
			name: "title parenthetical unabridged",
			raw:  olBook{Title: "Dune (Unabridged)"},
			want: model.AbridgedUnabridged,
		},
		{
			name: "title bracketed unabridged edition",
			raw:  olBook{Title: "Dune [Unabridged Edition]"},
			want: model.AbridgedUnabridged,
		},
		{
			name: "title trailing abridged edition",
			raw:  olBook{Title: "Dune: Abridged Edition"},
			want: model.AbridgedYes,
		},
		{
			name: "title bare word stays unknown",
			raw:  olBook{Title: "An Abridged History of Rome"},
			want: model.AbridgedUnknown,
		},
		{
			name: "title conflicting qualifiers stay unknown",
			raw:  olBook{Title: "Dune (Abridged) (Unabridged)"},
			want: model.AbridgedUnknown,
		},
		{
			name: "notes standalone abridged",
			raw:  olBook{Title: "Dune", Notes: json.RawMessage(`"Abridged."`)},
			want: model.AbridgedYes,
		},
		{
			name: "description object standalone unabridged edition",
			raw:  olBook{Title: "Dune", Description: json.RawMessage(`{"value":"Unabridged edition."}`)},
			want: model.AbridgedUnabridged,
		},
		{
			name: "description prose mention stays unknown",
			raw:  olBook{Title: "Dune", Description: json.RawMessage(`"Previously released as an abridged edition."`)},
			want: model.AbridgedUnknown,
		},
		{
			name: "cross-field conflict stays unknown",
			raw:  olBook{Title: "Dune (Abridged)", PhysicalFormat: "Audiobook, unabridged"},
			want: model.AbridgedUnknown,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.raw.edition("").Abridged; got != tc.want {
				t.Fatalf("edition().Abridged = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestImportNormalizeAbridged(t *testing.T) {
	goodreads := func(binding string) importData {
		return normalizeImport(model.ImportGoodreadsCSV, func(col string) string {
			switch col {
			case "title":
				return "Dune"
			case "author":
				return "Frank Herbert"
			case "binding":
				return binding
			default:
				return ""
			}
		})
	}
	storygraph := func(format string) importData {
		return normalizeImport(model.ImportStoryGraphCSV, func(col string) string {
			switch col {
			case "title":
				return "Dune"
			case "authors":
				return "Frank Herbert"
			case "format":
				return format
			default:
				return ""
			}
		})
	}

	if got := goodreads("Audio CD, Abridged").Edition.Abridged; got != model.AbridgedYes {
		t.Fatalf("Goodreads abridged binding = %v, want AbridgedYes", got)
	}
	if got := goodreads("Audible Audio, Unabridged").Edition.Abridged; got != model.AbridgedUnabridged {
		t.Fatalf("Goodreads unabridged binding = %v, want AbridgedUnabridged", got)
	}
	if got := goodreads("Paperback").Edition.Abridged; got != model.AbridgedUnknown {
		t.Fatalf("Goodreads paperback binding = %v, want AbridgedUnknown", got)
	}
	if got := storygraph("audio").Edition.Abridged; got != model.AbridgedUnknown {
		t.Fatalf("StoryGraph audio format = %v, want AbridgedUnknown", got)
	}
	if got := storygraph("audio (unabridged)").Edition.Abridged; got != model.AbridgedUnabridged {
		t.Fatalf("StoryGraph unabridged format = %v, want AbridgedUnabridged", got)
	}
	if got := fallbackImportData(model.ImportRow{RawTitle: "Dune", RawFormat: "Audiobook, abridged"}).Edition.Abridged; got != model.AbridgedYes {
		t.Fatalf("fallbackImportData abridged format = %v, want AbridgedYes", got)
	}
}
