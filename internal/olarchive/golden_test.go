package olarchive

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func goldenFixtureWorks() []WorkRecord {
	return []WorkRecord{
		{
			OLWorkNum:        10,
			Title:            "The Odyssey",
			Subtitle:         "An Epic Poem",
			Authors:          []string{"Homer"},
			FirstPublishYear: -750,
			SeedPopularity:   900,
			CoverID:          111,
			Description:      "The epic journey of Odysseus home to Ithaca.",
			Subjects:         []string{"Epic", "Mythology"},
			Editions: []EditionRecord{
				{
					OLEditionNum: 1001,
					ISBN13:       9780140449136,
					ISBN10:       "0140449132",
					Format:       FormatPrint,
					Pages:        541,
					PublishYear:  1996,
					Publisher:    "Penguin Classics",
					Language:     "eng",
					CoverID:      1110,
					Contributors: []Contributor{{Name: "Robert Fagles", Role: "translator"}},
				},
			},
		},
		{
			OLWorkNum:        25,
			Title:            "Dune",
			Authors:          []string{"Frank Herbert"},
			FirstPublishYear: 1965,
			SeedPopularity:   1200,
			CoverID:          222,
			SeriesName:       "Dune",
			SeriesPosition:   "1",
			Editions: []EditionRecord{
				{
					OLEditionNum: 2001,
					ISBN13:       0,
					ISBN10:       "0441172717", // derives canonical ISBN-13 9780441172719
					Format:       FormatPrint,
					Pages:        896,
					PublishYear:  1990,
					Publisher:    "Ace",
					Language:     "eng",
					Abridged:     false,
				},
			},
		},
	}
}

func TestV1GoldenFixtures(t *testing.T) {
	dir := filepath.Join("testdata", "v1_golden")
	if os.Getenv("UPDATE_GOLDEN") == "1" {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		works := goldenFixtureWorks()
		if _, err := Build(filepath.Join(dir, "full.bin"), works, WriterOptions{
			BlockTargetBytes: 16 * 1024,
			BuildUnix:        1700000000,
		}); err != nil {
			t.Fatalf("Build full golden: %v", err)
		}
		if _, err := Build(filepath.Join(dir, "nocold.bin"), works, WriterOptions{
			DisableColdIndex: true,
			BlockTargetBytes: 16 * 1024,
			BuildUnix:        1700000000,
		}); err != nil {
			t.Fatalf("Build nocold golden: %v", err)
		}
	}

	wantWorks := goldenFixtureWorks()
	wantWorks[1].Editions[0].ISBN13 = 9780441172719 // normalized from ISBN-10-only

	cases := []struct {
		file    string
		hasCold bool
	}{
		{"full.bin", true},
		{"nocold.bin", false},
	}

	for _, tc := range cases {
		t.Run(tc.file, func(t *testing.T) {
			path := filepath.Join(dir, tc.file)
			vstats, err := Verify(path)
			if err != nil {
				t.Fatalf("Verify(%s): %v", path, err)
			}
			if vstats.Version != Version || vstats.Magic != Magic {
				t.Fatalf("unexpected header: magic=%q ver=%d", vstats.Magic, vstats.Version)
			}
			if vstats.BuildUnix != 1700000000 {
				t.Fatalf("BuildUnix = %d, want 1700000000", vstats.BuildUnix)
			}
			if vstats.WorkCount != 2 || vstats.EditionCount != 2 || vstats.ISBNCount != 2 {
				t.Fatalf("counts mismatch: works=%d eds=%d isbns=%d", vstats.WorkCount, vstats.EditionCount, vstats.ISBNCount)
			}
			if vstats.HasColdIndex() != tc.hasCold {
				t.Fatalf("HasColdIndex = %v, want %v", vstats.HasColdIndex(), tc.hasCold)
			}
			if !vstats.HasISBNFilter() {
				t.Fatal("expected HasISBNFilter() == true")
			}

			for _, mode := range []struct {
				name        string
				disableMmap bool
			}{
				{"mmap", false},
				{"readat", true},
			} {
				t.Run(mode.name, func(t *testing.T) {
					r, err := openInternal(path, mode.disableMmap)
					if err != nil {
						t.Fatalf("openInternal: %v", err)
					}
					defer func() { _ = r.Close() }()

					st := r.Stats()
					if st.HeaderCRC32 != vstats.HeaderCRC32 || st.WorksIndexPages != 1 || st.ISBNIndexPages != 1 || st.EditionIndexPages != 1 {
						t.Fatalf("unexpected Stats: %+v", st)
					}

					for _, want := range wantWorks {
						got, ok, err := r.LookupWork(want.OLWorkNum)
						if err != nil || !ok {
							t.Fatalf("LookupWork(%d): ok=%v err=%v", want.OLWorkNum, ok, err)
						}
						if !reflect.DeepEqual(got, want) {
							t.Fatalf("LookupWork(%d) mismatch:\ngot:  %+v\nwant: %+v", want.OLWorkNum, got, want)
						}
					}

					// ISBN-13 hit (derived from ISBN-10) & miss.
					wn, en, ok, err := r.ResolveISBN13(9780441172719)
					if err != nil || !ok || wn != 25 || en != 2001 {
						t.Fatalf("ResolveISBN13(hit) = (%d,%d,%v,%v), want (25,2001,true,nil)", wn, en, ok, err)
					}
					if _, _, ok, err := r.ResolveISBN13(9780593099322); err != nil || ok {
						t.Fatalf("ResolveISBN13(miss) = (%v,%v), want (false,nil)", ok, err)
					}

					rec, en, ok, err := r.LookupISBN13(9780140449136)
					if err != nil || !ok || rec.OLWorkNum != 10 || en != 1001 {
						t.Fatalf("LookupISBN13 = (work=%d,ed=%d,ok=%v,err=%v)", rec.OLWorkNum, en, ok, err)
					}

					// Edition resolution and lookup.
					ew, ok, err := r.ResolveEdition(2001)
					if err != nil || !ok || ew != 25 {
						t.Fatalf("ResolveEdition(2001) = (%d,%v,%v), want (25,true,nil)", ew, ok, err)
					}
					erec, ok, err := r.LookupEdition(1001)
					if err != nil || !ok || erec.Title != "The Odyssey" {
						t.Fatalf("LookupEdition(1001) = (%q,%v,%v)", erec.Title, ok, err)
					}

					// Cold search.
					res, err := r.SearchCold("frank herbert dune", 5)
					if err != nil {
						t.Fatalf("SearchCold: %v", err)
					}
					if tc.hasCold {
						if len(res) != 1 || res[0].OLWorkNum != 25 {
							t.Fatalf("SearchCold = %+v, want [OL25W]", res)
						}
					} else {
						if res != nil {
							t.Fatalf("SearchCold on nocold = %+v, want nil", res)
						}
					}
				})
			}
		})
	}
}
