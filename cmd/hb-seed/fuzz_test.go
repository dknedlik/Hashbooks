package main

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	"hashbooks/internal/olarchive"
)

func cloneWorkResult(tw tempWork) tempWork {
	tw.rec.Authors = slices.Clone(tw.rec.Authors)
	tw.rec.Subjects = slices.Clone(tw.rec.Subjects)
	tw.rec.Editions = slices.Clone(tw.rec.Editions)
	return tw
}

func cloneEditionResult(te tempEdition) tempEdition {
	te.rec.Contributors = slices.Clone(te.rec.Contributors)
	return te
}

func worksEqual(a, b tempWork) bool {
	return a.rev == b.rev &&
		a.rec.OLWorkNum == b.rec.OLWorkNum &&
		a.rec.Title == b.rec.Title &&
		a.rec.Subtitle == b.rec.Subtitle &&
		slices.Equal(a.rec.Authors, b.rec.Authors) &&
		a.rec.FirstPublishYear == b.rec.FirstPublishYear &&
		a.rec.SeedPopularity == b.rec.SeedPopularity &&
		a.rec.CoverID == b.rec.CoverID &&
		a.rec.SeriesName == b.rec.SeriesName &&
		a.rec.SeriesPosition == b.rec.SeriesPosition &&
		a.rec.Description == b.rec.Description &&
		slices.Equal(a.rec.Subjects, b.rec.Subjects) &&
		reflect.DeepEqual(a.rec.Editions, b.rec.Editions)
}

func editionsEqual(a, b tempEdition) bool {
	return a.olWorkNum == b.olWorkNum &&
		a.rec.OLEditionNum == b.rec.OLEditionNum &&
		a.rec.Title == b.rec.Title &&
		a.rec.ISBN13 == b.rec.ISBN13 &&
		a.rec.ISBN10 == b.rec.ISBN10 &&
		a.rec.Format == b.rec.Format &&
		a.rec.Pages == b.rec.Pages &&
		a.rec.PublishYear == b.rec.PublishYear &&
		a.rec.Publisher == b.rec.Publisher &&
		a.rec.Language == b.rec.Language &&
		a.rec.CoverID == b.rec.CoverID &&
		slices.Equal(a.rec.Contributors, b.rec.Contributors) &&
		a.rec.Abridged == b.rec.Abridged
}

func FuzzParseWorkLine(f *testing.F) {
	authors := newAuthorArena()
	authors.add(10, "Frank Herbert")
	authors.add(20, "Thucydides")
	authors.add(30, "Ursula K. Le Guin")

	goodWork := []byte(`/type/work	/works/OL100W	3	2024-05-01	{"title":"Dune","subtitle":"Desert Planet","authors":[{"author":{"key":"/authors/OL10A"}}],"first_publish_date":"August 1965","covers":[-1,12345],"description":{"type":"/type/text","value":"Set on Arrakis."},"subjects":["Science fiction","Ecology"],"series":["Dune Chronicles"]}`)

	seeds := []string{
		string(goodWork),
		// String description & series string.
		`/type/work	/works/OL101W	1	2024-01-01	{"title":"Left Hand","authors":[{"key":"/authors/OL30A"}],"description":"Plain string description.","series":"Hainish Cycle"}`,
		// Object description with null/missing value.
		`/type/work	/works/OL102W	2	2024-01-01	{"title":"Obj Null","description":{"type":"/type/text","value":null}}`,
		// Nulls inside every array field.
		`/type/work	/works/OL103W	1	2024-01-01	{"title":"Null Arrays","authors":[null,{"key":"/authors/OL10A"},{"author":{"key":"/authors/OL20A"}},null],"covers":[null,-5,0,999],"subjects":[null,"",null,"Classics"],"series":[null,"","Series One"]}`,
		// BCE and weird dates.
		`/type/work	/works/OL104W	1	2024-01-01	{"title":"Weird C","first_publish_date":"c1845","authors":[{"key":"/authors/OL10A"}]}`,
		`/type/work	/works/OL105W	1	2024-01-01	{"title":"Weird BC","first_publish_date":"430 B.C.","authors":[{"key":"/authors/OL20A"}]}`,
		`/type/work	/works/OL106W	1	2024-01-01	{"title":"Weird Q","first_publish_date":"199?"}`,
		`/type/work	/works/OL107W	1	2024-01-01	{"title":"Weird Neg","first_publish_date":"-500"}`,
		`/type/work	/works/OL108W	1	2024-01-01	{"title":"Weird Zero","first_publish_date":"0000"}`,
		`/type/work	/works/OL109W	1	2024-01-01	{"title":"Huge Date","first_publish_date":"999999999999999"}`,
		// Invalid UTF-8 bytes.
		"/type/work\t/works/OL110W\t1\t2024-01-01\t{\"title\":\"Bad\xff\xfe\x80UTF8\",\"description\":\"\xc0\xaf\xed\xa0\x80\",\"subjects\":[\"\xff\"]}",
		// Missing tabs / malformed TSV.
		"",
		"/type/work",
		"/type/work\t/works/OL111W\t1",
		"/type/work\t/works/BADKEY\t1\t2024-01-01\t{\"title\":\"No\"}",
		// Truncated & malformed JSON.
		"/type/work\t/works/OL112W\t1\t2024-01-01\t{\"title\":\"Trunc",
		"/type/work\t/works/OL113W\t1\t2024-01-01\t{not json}",
		"/type/work\t/works/OL114W\t1\t2024-01-01\tnull",
		"/type/work\t/works/OL115W\t1\t2024-01-01\t[]",
		// Oversized description and title.
		`/type/work	/works/OL116W	1	2024-01-01	{"title":"` + strings.Repeat("T", 2048) + `","description":"` + strings.Repeat("D", 16384) + `"}`,
		// Inline author names & huge revision.
		`/type/work	/works/OL117W	9999999999999	2024-01-01	{"title":"Inline","authors":[{"name":"Author One"},{"name":"author one"},{"name":"` + strings.Repeat("A", 1024) + `"}]}`,
		// Non-string description/series types.
		`/type/work	/works/OL118W	1	2024-01-01	{"title":"Poly","description":12345,"series":{"nested":true}}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	var fresh workParseScratch
	wantGood, wantOK := fresh.parseWorkLine(goodWork, authors)
	if !wantOK {
		f.Fatal("baseline good work failed to parse")
	}
	wantGood = cloneWorkResult(wantGood)

	f.Fuzz(func(t *testing.T, data []byte) {
		// Direction 1: known-good -> fuzzed -> known-good on reused scratch.
		var scratch workParseScratch
		got1, ok1 := scratch.parseWorkLine(goodWork, authors)
		if !ok1 || !worksEqual(cloneWorkResult(got1), wantGood) {
			t.Fatalf("initial known-good mismatch: ok=%v got=%+v want=%+v", ok1, got1, wantGood)
		}

		fuzzRes1, fuzzOK1 := scratch.parseWorkLine(data, authors)
		fuzzSnap1 := cloneWorkResult(fuzzRes1)

		gotAfter1, okAfter1 := scratch.parseWorkLine(goodWork, authors)
		if !okAfter1 || !worksEqual(cloneWorkResult(gotAfter1), wantGood) {
			t.Fatalf("state leak after fuzzed input: ok=%v got=%+v want=%+v", okAfter1, gotAfter1, wantGood)
		}

		// Direction 2: fresh scratch on fuzzed input -> known-good.
		var clean workParseScratch
		fuzzRes2, fuzzOK2 := clean.parseWorkLine(data, authors)
		if fuzzOK1 != fuzzOK2 || !worksEqual(fuzzSnap1, cloneWorkResult(fuzzRes2)) {
			t.Fatalf("prior known-good leaked into fuzzed parse: ok=(%v,%v) got=%+v want=%+v", fuzzOK1, fuzzOK2, fuzzSnap1, fuzzRes2)
		}

		gotAfter2, okAfter2 := clean.parseWorkLine(goodWork, authors)
		if !okAfter2 || !worksEqual(cloneWorkResult(gotAfter2), wantGood) {
			t.Fatalf("state leak on clean->fuzz->good: ok=%v got=%+v want=%+v", okAfter2, gotAfter2, wantGood)
		}
	})
}

func FuzzParseEditionLine(f *testing.F) {
	goodEd := []byte(`/type/edition	/books/OL1001M	2	2024-05-01	{"title":"Dune","works":[{"key":"/works/OL100W"}],"isbn_13":["978-0-441-17271-9"],"isbn_10":["0-441-17271-7"],"physical_format":"Paperback","number_of_pages":688,"publish_date":"1990","publishers":["Ace"],"languages":[{"key":"/languages/eng"}],"covers":[99901],"contributors":[{"name":"John Schoenherr","role":"illustrator"}]}`)

	var spamISBN13, spamISBN10 []string
	for i := range 50 {
		spamISBN13 = append(spamISBN13, `"`+strings.Repeat("9", 10)+string(rune('0'+i%10))+string(rune('0'+(i/10)%10))+`0"`)
		spamISBN10 = append(spamISBN10, `"`+strings.Repeat("1", 8)+string(rune('0'+i%10))+`X"`)
	}
	spamLine := `/type/edition	/books/OL2050M	1	2024-01-01	{"title":"Spam","works":[{"key":"/works/OL100W"}],"isbn_13":[` + strings.Join(spamISBN13, ",") + `],"isbn_10":[` + strings.Join(spamISBN10, ",") + `]}`

	seeds := []string{
		string(goodEd),
		spamLine,
		// Mismatched ISBN-10 and ISBN-13.
		`/type/edition	/books/OL1002M	1	2024-01-01	{"title":"Mismatch","works":[{"key":"/works/OL100W"}],"isbn_13":["9780441172719"],"isbn_10":["054792822X"]}`,
		// Nulls inside every array field.
		`/type/edition	/books/OL1003M	1	2024-01-01	{"title":"Nulls","works":[null,{"key":"/works/OL100W"}],"isbn_13":[null,"9780441172719"],"isbn_10":[null,""],"publishers":[null,"","Penguin"],"languages":[null,{"key":"/languages/eng"}],"covers":[null,-1,5],"contributors":[null,{"name":"Narrator","role":"reader"}]}`,
		// Negative and huge page counts.
		`/type/edition	/books/OL1004M	1	2024-01-01	{"title":"NegPages","works":[{"key":"/works/OL100W"}],"number_of_pages":-10}`,
		`/type/edition	/books/OL1005M	1	2024-01-01	{"title":"HugePages","works":[{"key":"/works/OL100W"}],"number_of_pages":999999999999}`,
		`/type/edition	/books/OL1006M	1	2024-01-01	{"title":"ZeroPages","works":[{"key":"/works/OL100W"}],"number_of_pages":0}`,
		// BCE and weird publish dates.
		`/type/edition	/books/OL1007M	1	2024-01-01	{"title":"DateC","works":[{"key":"/works/OL100W"}],"publish_date":"c1845"}`,
		`/type/edition	/books/OL1008M	1	2024-01-01	{"title":"DateBC","works":[{"key":"/works/OL100W"}],"publish_date":"430 B.C."}`,
		`/type/edition	/books/OL1009M	1	2024-01-01	{"title":"DateQ","works":[{"key":"/works/OL100W"}],"publish_date":"199?"}`,
		`/type/edition	/books/OL1010M	1	2024-01-01	{"title":"DateNeg","works":[{"key":"/works/OL100W"}],"publish_date":"-500"}`,
		// Audiobook suffix + abridged / unabridged + pagination.
		`/type/edition	/books/OL1011M	1	2024-01-01	{"title":"Book (Abridged) [sound recording]","works":[{"key":"/works/OL100W"}],"number_of_pages":400,"pagination":"8 hrs 30 min"}`,
		`/type/edition	/books/OL1012M	1	2024-01-01	{"title":"Book (Unabridged)","works":[{"key":"/works/OL100W"}],"physical_format":"Audiobook, unabridged","pagination":"12m audio"}`,
		// Invalid UTF-8 bytes.
		"/type/edition\t/books/OL1013M\t1\t2024-01-01\t{\"title\":\"Bad\xff\xfeUTF8\",\"works\":[{\"key\":\"/works/OL100W\"}],\"publishers\":[\"\xc0\xaf\"],\"contributors\":[{\"name\":\"\x80\",\"role\":\"\xed\xa0\x80\"}]}",
		// Missing tabs / malformed TSV / bad key / truncated JSON.
		"",
		"/type/edition",
		"/type/edition\t/books/OL1014M\t1",
		"/type/edition\t/books/NOTANED\t1\t2024-01-01\t{}",
		"/type/edition\t/books/OL1015M\t1\t2024-01-01\t{\"works\":[{\"key\":\"/works/OL1W\"",
		"/type/edition\t/books/OL1016M\t1\t2024-01-01\tnull",
		"/type/edition\t/books/OL1017M\t1\t2024-01-01\t{\"title\":\"Orphan\"}",
		// Empty/zero edition with no title.
		`/type/edition	/books/OL1018M	1	2024-01-01	{"works":[{"key":"/works/OL100W"}]}`,
	}
	for _, s := range seeds {
		f.Add([]byte(s))
	}

	var fresh editionParseScratch
	wantGood, wantOutcome, wantBad := fresh.parseEditionLine(goodEd)
	if wantOutcome != editionParsed {
		f.Fatalf("baseline good edition failed: outcome=%d", wantOutcome)
	}
	wantGood = cloneEditionResult(wantGood)

	f.Fuzz(func(t *testing.T, data []byte) {
		// Direction 1: known-good -> fuzzed -> known-good on reused scratch.
		var scratch editionParseScratch
		got1, out1, bad1 := scratch.parseEditionLine(goodEd)
		if out1 != wantOutcome || bad1 != wantBad || !editionsEqual(cloneEditionResult(got1), wantGood) {
			t.Fatalf("initial known-good mismatch: out=%d bad=%d got=%+v want=%+v", out1, bad1, got1, wantGood)
		}

		fuzzRes1, fuzzOut1, fuzzBad1 := scratch.parseEditionLine(data)
		fuzzSnap1 := cloneEditionResult(fuzzRes1)
		if fuzzOut1 == editionParsed {
			if fuzzRes1.rec.Format != olarchive.FormatAudiobook && fuzzRes1.rec.Pages > maxPlausiblePages {
				t.Fatalf("implausible pages accepted: %d", fuzzRes1.rec.Pages)
			}
			if fuzzRes1.rec.Format == olarchive.FormatAudiobook && fuzzRes1.rec.Pages != 0 {
				t.Fatalf("audiobook pages not suppressed: %d", fuzzRes1.rec.Pages)
			}
		}

		gotAfter1, outAfter1, badAfter1 := scratch.parseEditionLine(goodEd)
		if outAfter1 != wantOutcome || badAfter1 != wantBad || !editionsEqual(cloneEditionResult(gotAfter1), wantGood) {
			t.Fatalf("state leak after fuzzed input: out=%d bad=%d got=%+v want=%+v", outAfter1, badAfter1, gotAfter1, wantGood)
		}

		// Direction 2: fresh scratch on fuzzed input -> known-good.
		var clean editionParseScratch
		fuzzRes2, fuzzOut2, fuzzBad2 := clean.parseEditionLine(data)
		if fuzzOut1 != fuzzOut2 || fuzzBad1 != fuzzBad2 || !editionsEqual(fuzzSnap1, cloneEditionResult(fuzzRes2)) {
			t.Fatalf("prior known-good leaked into fuzzed parse: out=(%d,%d) bad=(%d,%d) got=%+v want=%+v",
				fuzzOut1, fuzzOut2, fuzzBad1, fuzzBad2, fuzzSnap1, fuzzRes2)
		}

		gotAfter2, outAfter2, badAfter2 := clean.parseEditionLine(goodEd)
		if outAfter2 != wantOutcome || badAfter2 != wantBad || !editionsEqual(cloneEditionResult(gotAfter2), wantGood) {
			t.Fatalf("state leak on clean->fuzz->good: out=%d bad=%d got=%+v want=%+v", outAfter2, badAfter2, gotAfter2, wantGood)
		}
	})
}
