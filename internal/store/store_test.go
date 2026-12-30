package store

import (
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"hashbooks/internal/model"
)

type result[T any] struct {
	value T
	err   error
}

func capture[T any](v T, err error) result[T] { return result[T]{v, err} }

func (r result[T]) must(t testing.TB) T {
	t.Helper()
	check(t, r.err)
	return r.value
}

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func expect(t testing.TB, got, want error) {
	t.Helper()
	if !errors.Is(got, want) {
		t.Fatalf("error = %v, want %v", got, want)
	}
}

func equal(t testing.TB, got, want any) {
	t.Helper()
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %#v, want %#v", got, want)
	}
}

type fixture struct {
	work    model.Work
	edition model.Edition
	user    model.User
	book    model.UserBook
	read    model.ReadThrough
	log     model.ProgressLog
}

func seedFixture(t testing.TB, s *Store) fixture {
	t.Helper()
	w := capture(s.PutWork(model.Work{Key: "/works/OL1", Title: "A Way Home", Authors: []string{"Inez", "", "Émile"}, Year: -750, ReadingProfile: model.DemandAccessible | model.PaceUnhurried, ToneMask: model.ToneHopeful, GenreThemes: model.GenreFiction, MedianPages: 345})).must(t)
	e := capture(s.PutEdition(model.Edition{WorkID: w.ID, Title: "The Way Back", ISBN13: "9781234567890", ISBN10: "080442957X",
		ASIN: "B001", OpenLibraryKey: "/books/OL1M", GoodreadsID: "123", Format: model.FormatHardcover,
		PageCount: 350, AudioSeconds: 120, Publisher: "Press", PublishYear: -20, Language: "en",
		CoverSHA256: [32]byte{1, 2}, OpenLibraryCoverID: 7, Contributors: []model.Contributor{{Name: "Inez", Role: "translator"}}})).must(t)
	u := capture(s.CreateUser(model.User{Key: "key-alice", Handle: "Alice", DisplayName: "Alice Example",
		Email: "alice@example.test", EmailVerified: true, PasswordHash: []byte{3, 4}, TOTPSecretEnc: []byte{5, 6},
		YearlyGoals: []model.YearlyGoal{{Year: 2026, Books: 10, Pages: 900, AudioMinutes: 300}}, CreatedAt: 25})).must(t)
	b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, EditionID: e.ID, Status: model.StatusPaused, Rating: 17, Shelves: 1 << 63, OwnedFormats: model.OwnHardcover | model.OwnEbook,
		ProfileOverrideMask: model.ProfileOverridePace, ProfileOverride: model.PacePropulsive, ToneOverridden: true, ToneOverride: model.ToneWitty,
		ReviewHasSpoilers: true, AddedAt: -5, UpdatedAt: 45})).must(t)
	r := capture(s.PutReadThrough(u.ID, model.ReadThrough{UserBookID: b.ID, WorkID: w.ID, EditionID: e.ID,
		Outcome: model.OutcomeFinished, StartedDate: 20240229, EndedDate: 20240301, DNFPercent: 75, DNFPages: 200})).must(t)
	p := capture(s.AppendProgress(u.ID, model.ProgressLog{ReadThroughID: r.ID, LoggedAt: -9, Unit: model.UnitPercent, Value: 85})).must(t)
	return fixture{w, e, u, b, r, p}
}

func verifyFixture(t testing.TB, s *Store, f fixture) {
	t.Helper()
	w, ok := s.GetWork(f.work.ID)
	if !ok {
		t.Fatal("work missing")
	}
	e, ok := s.GetEdition(f.edition.ID)
	if !ok {
		t.Fatal("edition missing")
	}
	u, ok := s.GetUser(f.user.ID)
	if !ok {
		t.Fatal("user missing")
	}
	got := fixture{work: w, edition: e, user: u}
	check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
		got.book, ok = v.GetBook(w.ID)
		if !ok {
			t.Fatal("book missing")
		}
		b, ok := v.GetBookByID(f.book.ID)
		if !ok {
			t.Fatal("book ID missing")
		}
		equal(t, got.book, b)
		v.ReadThroughs(b.ID, func(r model.ReadThrough) bool { got.read = r; return false })
		v.ProgressLogs(f.read.ID, func(p model.ProgressLog) bool { got.log = p; return false })
		return nil
	}))
	equal(t, got, f)
}

func TestCRUDAndIsolation(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	f := seedFixture(t, s)
	verifyFixture(t, s, f)
	equal(t, []uint32{f.work.ID, f.edition.ID, f.user.ID, f.book.ID, f.read.ID, f.log.ID}, []uint32{1, 1, 1, 1, 1, 1})
	equal(t, s.LSN(), uint64(6))

	w := model.Work{Title: "Away Again", Authors: []string{"Inez"}}
	second := capture(s.PutWork(w)).must(t)
	w.Authors[0] = "input"
	second.Authors[0] = "output"
	copy, _ := s.GetWork(second.ID)
	equal(t, copy.Authors, []string{"Inez"})
	copy.Authors[0] = "get"
	found, _ := s.FindWorkByKey(f.work.Key)
	found.Authors[0] = "find"
	hits := s.SearchWorks("  INEZ  ", 0)
	equal(t, len(hits), 2)
	hits[0].Authors[0] = "search"
	verifyFixture(t, s, f)
	equal(t, s.SearchWorks("away", 1)[0].ID, second.ID)
	equal(t, len(s.SearchWorks("missing", 1)), 0)
	equal(t, s.SearchWorks("", 1)[0].ID, f.work.ID)

	expect(t, capture(s.PutWork(model.Work{Title: "Other", Key: f.work.Key})).err, ErrConflict)
	expect(t, capture(s.PutWork(model.Work{ID: 99, Title: "Other"})).err, ErrNotFound)
	expect(t, capture(s.PutWork(model.Work{})).err, ErrInvalid)
	expect(t, capture(s.PutEdition(model.Edition{WorkID: 99})).err, ErrNotFound)
	expect(t, capture(s.PutEdition(model.Edition{WorkID: second.ID, ISBN13: f.edition.ISBN13})).err, ErrConflict)
	expect(t, capture(s.CreateUser(model.User{Key: "other", Handle: " ALICE "})).err, ErrConflict)
	expect(t, capture(s.CreateUser(model.User{Key: f.user.Key, Handle: "other"})).err, ErrConflict)
	expect(t, capture(s.PutUserBook(f.user.ID, model.UserBook{WorkID: f.work.ID})).err, ErrConflict)
	expect(t, capture(s.PutUserBook(f.user.ID, model.UserBook{WorkID: second.ID, EditionID: f.edition.ID})).err, ErrInvalid)
	expect(t, capture(s.PutUserBook(f.user.ID, model.UserBook{WorkID: f.work.ID, EditionID: 99})).err, ErrNotFound)
	expect(t, capture(s.PutReadThrough(f.user.ID, model.ReadThrough{UserBookID: f.book.ID, WorkID: second.ID})).err, ErrInvalid)
	expect(t, capture(s.AppendProgress(f.user.ID, model.ProgressLog{ReadThroughID: 99})).err, ErrNotFound)
	equal(t, s.LSN(), uint64(7))

	bob := capture(s.CreateUser(model.User{Key: "key-bob", Handle: "Bob"})).must(t)
	bobBook := capture(s.PutUserBook(bob.ID, model.UserBook{WorkID: f.work.ID})).must(t)
	bobRead := capture(s.PutReadThrough(bob.ID, model.ReadThrough{UserBookID: bobBook.ID, WorkID: f.work.ID})).must(t)
	expect(t, capture(s.PutUserBook(bob.ID, f.book)).err, ErrForbidden)
	foreignBook := f.book
	foreignBook.UserID = bob.ID
	expect(t, capture(s.PutUserBook(bob.ID, foreignBook)).err, ErrForbidden)
	foreignRead := f.read
	foreignRead.UserID = bob.ID
	expect(t, capture(s.PutReadThrough(bob.ID, foreignRead)).err, ErrForbidden)
	foreignRead.ID = 0
	expect(t, capture(s.PutReadThrough(bob.ID, foreignRead)).err, ErrForbidden)
	expect(t, capture(s.AppendProgress(bob.ID, f.log)).err, ErrForbidden)
	expect(t, capture(s.AppendProgress(bob.ID, model.ProgressLog{ReadThroughID: f.read.ID})).err, ErrForbidden)
	foreignLog := f.log
	foreignLog.ReadThroughID = bobRead.ID
	expect(t, capture(s.AppendProgress(bob.ID, foreignLog)).err, ErrForbidden)
	check(t, s.ViewLibrary(bob.ID, func(v LibraryView) error {
		got, ok := v.GetBook(f.work.ID)
		if !ok || got != bobBook {
			t.Fatal("work lookup crossed tenants")
		}
		if _, ok := v.GetBookByID(f.book.ID); ok {
			t.Fatal("book leaked")
		}
		var books []model.UserBook
		v.Books(func(b model.UserBook) bool { books = append(books, b); return true })
		equal(t, books, []model.UserBook{bobBook})
		v.ReadThroughs(f.book.ID, func(model.ReadThrough) bool { t.Fatal("read leaked"); return false })
		v.ProgressLogs(f.read.ID, func(model.ProgressLog) bool { t.Fatal("progress leaked"); return false })
		return nil
	}))
	expect(t, s.ViewLibrary(999, func(LibraryView) error { return nil }), ErrNotFound)
	callbackErr := errors.New("callback")
	expect(t, s.ViewLibrary(bob.ID, func(LibraryView) error { return callbackErr }), callbackErr)

	oldKey, oldISBN := f.work.Key, f.edition.ISBN13
	f.work.Key, f.edition.ISBN13 = "updated", "9781234567891"
	f.book.Status, f.read.Outcome, f.log.Value = model.StatusFinished, model.OutcomeDNF, 90
	f.work = capture(s.PutWork(f.work)).must(t)
	f.edition = capture(s.PutEdition(f.edition)).must(t)
	expect(t, capture(s.CreateUser(model.User{ID: f.user.ID, Key: "new-alice", Handle: "Alice-2"})).err, ErrInvalid)
	f.book = capture(s.PutUserBook(f.user.ID, f.book)).must(t)
	f.read = capture(s.PutReadThrough(f.user.ID, f.read)).must(t)
	f.log = capture(s.AppendProgress(f.user.ID, f.log)).must(t)
	verifyFixture(t, s, f)
	if _, ok := s.FindWorkByKey(oldKey); ok {
		t.Fatal("old work key indexed")
	}
	if _, ok := s.FindEditionByISBN(oldISBN); ok {
		t.Fatal("old ISBN indexed")
	}
	isbnEdition, ok := s.FindEditionByISBN(f.edition.ISBN13)
	if !ok || !reflect.DeepEqual(isbnEdition, f.edition) {
		t.Fatal("ISBN lookup failed")
	}
	handleUser, ok := s.FindUserByHandle("  ALICE ")
	if !ok || !reflect.DeepEqual(handleUser, f.user) {
		t.Fatal("normalized handle lookup failed")
	}
	secondEdition := capture(s.PutEdition(model.Edition{WorkID: f.work.ID, Format: model.FormatEbook})).must(t)
	equal(t, s.ListEditions(f.work.ID), []model.Edition{f.edition, secondEdition})
	movedEdition := f.edition
	movedEdition.WorkID = second.ID
	expect(t, capture(s.PutEdition(movedEdition)).err, ErrInvalid)
	movedBook := f.book
	movedBook.WorkID, movedBook.EditionID = second.ID, 0
	expect(t, capture(s.PutUserBook(f.user.ID, movedBook)).err, ErrConflict)
}

func TestImmutableChildren(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	f := seedFixture(t, s)
	w := capture(s.PutWork(model.Work{Title: "Second"})).must(t)
	b := capture(s.PutUserBook(f.user.ID, model.UserBook{WorkID: w.ID})).must(t)
	r := capture(s.PutReadThrough(f.user.ID, model.ReadThrough{UserBookID: b.ID, WorkID: w.ID})).must(t)
	lsn := s.LSN()
	log := f.log
	log.ReadThroughID = r.ID
	expect(t, capture(s.AppendProgress(f.user.ID, log)).err, ErrInvalid)
	read := f.read
	read.UserBookID, read.WorkID, read.EditionID = b.ID, w.ID, 0
	expect(t, capture(s.PutReadThrough(f.user.ID, read)).err, ErrInvalid)
	read = f.read
	read.WorkID, read.EditionID = w.ID, 0
	expect(t, capture(s.PutReadThrough(f.user.ID, read)).err, ErrInvalid)
	equal(t, s.LSN(), lsn)
	verifyFixture(t, s, f)
	check(t, s.Compact())
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	verifyFixture(t, s, f)
}

func TestExclusiveOpen(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	tmp := filepath.Join(dir, "snapshot.tmp")
	check(t, os.WriteFile(tmp, nil, 0600))
	expect(t, capture(Open(dir, Options{})).err, ErrConflict)
	_, err := os.Stat(tmp)
	check(t, err)
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	check(t, s.Close())
}

func TestPersistenceAndCompaction(t *testing.T) {
	dir := t.TempDir()
	walPath := filepath.Join(dir, "wal.log")
	s := capture(Open(dir, Options{})).must(t)
	f := seedFixture(t, s)
	emptyAuthors := capture(s.PutWork(model.Work{Title: "Empty authors", Authors: []string{}})).must(t)
	check(t, s.Close())
	covered := capture(os.ReadFile(walPath)).must(t)
	s = capture(Open(dir, Options{})).must(t)
	verifyFixture(t, s, f)
	equal(t, s.ListEditions(f.work.ID), []model.Edition{f.edition})
	got, _ := s.GetWork(emptyAuthors.ID)
	equal(t, got, emptyAuthors)
	last := s.LSN()
	check(t, s.Compact())
	equal(t, capture(os.Stat(walPath)).must(t).Size(), int64(0))
	equal(t, s.LSN(), last)
	check(t, s.Close())

	s = capture(Open(dir, Options{})).must(t)
	verifyFixture(t, s, f)
	equal(t, s.ListEditions(f.work.ID), []model.Edition{f.edition})
	f.log.Value++
	f.log = capture(s.AppendProgress(f.user.ID, f.log)).must(t)
	check(t, s.Close())
	later := capture(os.ReadFile(walPath)).must(t)
	equal(t, byteOrder.Uint64(later[8:16]), last+1)
	s = capture(Open(dir, Options{})).must(t)
	verifyFixture(t, s, f)
	check(t, s.Close())

	// Simulate a crash after renaming the snapshot and before retiring its WAL.
	check(t, os.WriteFile(walPath, covered, 0600))
	tmp := filepath.Join(dir, "snapshot.tmp")
	check(t, os.WriteFile(tmp, []byte("interrupted snapshot"), 0600))
	s = capture(Open(dir, Options{})).must(t)
	f.log.Value--
	verifyFixture(t, s, f)
	equal(t, s.LSN(), last)
	_, err := os.Stat(tmp)
	expect(t, err, os.ErrNotExist)
	check(t, s.Close())

	// Recovery also handles a WAL containing both covered and later records.
	check(t, os.WriteFile(walPath, append(covered, later...), 0600))
	s = capture(Open(dir, Options{})).must(t)
	f.log.Value++
	verifyFixture(t, s, f)
	equal(t, s.LSN(), last+1)
	capture(s.PutWork(model.Work{Title: "After replay"})).must(t)
	equal(t, s.LSN(), last+2)
	check(t, s.Close())

	path := filepath.Join(dir, "snapshot.bin")
	snapshot := capture(os.ReadFile(path)).must(t)
	snapshot[len(snapshot)/2] ^= 1
	check(t, os.WriteFile(path, snapshot, 0600))
	expect(t, capture(Open(dir, Options{})).err, ErrCorrupt)
}

func TestTornWALTail(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	for i := 1; i <= 4; i++ {
		capture(s.PutWork(model.Work{Title: fmt.Sprint(i)})).must(t)
	}
	path := filepath.Join(dir, "wal.log")
	prefix := capture(os.ReadFile(path)).must(t)
	capture(s.PutWork(model.Work{Title: "Last", Authors: []string{"A", "B"}})).must(t)
	all := capture(os.ReadFile(path)).must(t)
	check(t, s.Close())
	frameSize := len(all) - len(prefix)
	for n := 0; n < frameSize; n++ {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			check(t, os.WriteFile(path, all[:len(prefix)+n], 0600))
			s := capture(Open(dir, Options{DisableSync: true})).must(t)
			equal(t, s.LSN(), uint64(4))
			equal(t, capture(os.ReadFile(path)).must(t), prefix)
			for i := 1; i <= 4; i++ {
				w, ok := s.GetWork(uint32(i))
				if !ok || w.Title != fmt.Sprint(i) {
					t.Fatalf("prior work %d lost: %+v", i, w)
				}
			}
			if _, ok := s.GetWork(5); ok {
				t.Fatal("torn work survived")
			}
			w := capture(s.PutWork(model.Work{Title: "Replacement"})).must(t)
			equal(t, w.ID, uint32(5))
			check(t, s.Close())
			s = capture(Open(dir, Options{DisableSync: true})).must(t)
			t.Cleanup(func() { check(t, s.Close()) })
			got, _ := s.GetWork(5)
			equal(t, got, w)
			equal(t, s.LSN(), uint64(5))
		})
	}
	for name, offset := range map[string]int{
		"bad-tail-magic":   len(prefix),
		"bad-tail-version": len(prefix) + 4,
		"bad-tail-op":      len(prefix) + 5,
		"bad-tail-flags":   len(prefix) + 6,
		"bad-tail-CRC":     len(all) - 1,
	} {
		t.Run(name, func(t *testing.T) {
			damaged := slices.Clone(all)
			damaged[offset] ^= 0x80
			check(t, os.WriteFile(path, damaged, 0600))
			expect(t, capture(Open(dir, Options{})).err, ErrCorrupt)
			equal(t, capture(os.ReadFile(path)).must(t), damaged)
		})
	}
}

func TestWALMidFileCorruptionAndLSN(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "wal.log")
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	var offsets []int
	for i := range 5 {
		offsets = append(offsets, int(s.walEnd))
		capture(s.PutWork(model.Work{Title: fmt.Sprint(i)})).must(t)
	}
	check(t, s.Close())
	valid := capture(os.ReadFile(path)).must(t)
	rewriteLSN := func(frame []byte, lsn uint64) {
		byteOrder.PutUint64(frame[8:16], lsn)
		byteOrder.PutUint32(frame[len(frame)-crcSize:], crc32.ChecksumIEEE(frame[:len(frame)-crcSize]))
	}
	for name, damage := range map[string]func([]byte){
		"payload":              func(p []byte) { p[offsets[1]+walHeader] ^= 1 },
		"magic":                func(p []byte) { p[offsets[1]] ^= 1 },
		"length-past-EOF":      func(p []byte) { byteOrder.PutUint32(p[offsets[1]+16:], maxPayload) },
		"final-LSN-regression": func(p []byte) { rewriteLSN(p[offsets[4]:], 4) },
		"final-LSN-gap":        func(p []byte) { rewriteLSN(p[offsets[4]:], 6) },
		"final-unsupported-version": func(p []byte) {
			p[offsets[4]+4]++
			rewriteLSN(p[offsets[4]:], 5)
		},
	} {
		t.Run(name, func(t *testing.T) {
			damaged := slices.Clone(valid)
			damage(damaged)
			check(t, os.WriteFile(path, damaged, 0600))
			expect(t, capture(Open(dir, Options{})).err, ErrCorrupt)
			equal(t, capture(os.ReadFile(path)).must(t), damaged)
		})
	}
}

func TestTLV(t *testing.T) {
	_, err := encode(nil, struct{}{})
	expect(t, err, ErrInvalid)
	field := codec{}
	unsupported := float64(1)
	field.encodeField(1, &unsupported)
	equal(t, field.bad, true)

	var w model.Work
	data := capture(encode(nil, &model.Work{ID: 5, Title: "Test"})).must(t)
	data = append(data, 200, 3, 1, 2, 3)
	c := codec{src: data, decoding: true}
	c.work(&w)
	equal(t, c.bad, false)
	equal(t, w, model.Work{ID: 5, Title: "Test"})
	for _, p := range [][]byte{
		{1}, {1, 0}, {1, 2, 1}, {1, 1, 255}, {0, 0}, {99, 4, 0},
		{1, 5, 0x80, 0x80, 0x80, 0x80, 0x10}, {4, 1, 1},
	} {
		c := codec{src: p, decoding: true}
		c.work(&model.Work{})
		equal(t, c.bad, true)
	}
}

func TestFailedCommitLeavesMemoryUntouched(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	f := seedFixture(t, s)
	check(t, s.wal.Close())
	_, err := s.PutWork(model.Work{Title: "Failed"})
	if err == nil {
		t.Fatal("closed descriptor accepted write")
	}
	if _, found := s.GetWork(2); found {
		t.Fatal("failed write applied to memory")
	}
	equal(t, s.LSN(), uint64(6))
	expect(t, capture(s.PutWork(model.Work{Title: "Retry"})).err, err)
	expect(t, s.Compact(), err)
	expect(t, s.Close(), os.ErrClosed)
	expect(t, capture(s.PutWork(model.Work{Title: "Closed"})).err, os.ErrClosed)
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	verifyFixture(t, s, f)
	equal(t, capture(s.PutWork(model.Work{Title: "Fresh"})).must(t).ID, uint32(2))
}

func TestConcurrentReadersWritersAndCompaction(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	const users, rounds = 5, 80
	var fs []fixture
	for i := range users {
		w := capture(s.PutWork(model.Work{Title: fmt.Sprintf("Work %d", i)})).must(t)
		u := capture(s.CreateUser(model.User{Key: fmt.Sprint(i), Handle: fmt.Sprintf("user-%d", i)})).must(t)
		b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID})).must(t)
		r := capture(s.PutReadThrough(u.ID, model.ReadThrough{UserBookID: b.ID, WorkID: w.ID})).must(t)
		fs = append(fs, fixture{work: w, user: u, book: b, read: r})
	}

	var wg sync.WaitGroup
	start := make(chan struct{})
	run := func(fn func() error) {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			if err := fn(); err != nil {
				t.Error(err)
			}
		}()
	}
	for _, f := range fs {
		run(func() error {
			for i := range rounds {
				w := f.work
				w.Authors = []string{fmt.Sprint(i)}
				if _, err := s.PutWork(w); err != nil {
					return err
				}
				b := f.book
				b.UpdatedAt = int64(i)
				if _, err := s.PutUserBook(f.user.ID, b); err != nil {
					return err
				}
				if _, err := s.AppendProgress(f.user.ID, model.ProgressLog{ReadThroughID: f.read.ID, Value: uint32(i)}); err != nil {
					return err
				}
			}
			return nil
		})
		run(func() error {
			for range rounds * 2 {
				if err := s.ViewLibrary(f.user.ID, func(v LibraryView) error {
					w, ok := s.GetWork(f.work.ID)
					if !ok || w.ID != f.work.ID || len(s.SearchWorks("work", 2)) != 2 {
						return errors.New("catalog read failed")
					}
					b, ok := v.GetBook(f.work.ID)
					if !ok || b.UserID != f.user.ID {
						return errors.New("library lookup failed")
					}
					n := 0
					ordered := true
					v.ProgressLogs(f.read.ID, func(p model.ProgressLog) bool {
						if p.ReadThroughID != f.read.ID || p.Value != uint32(n) {
							ordered = false
							return false
						}
						n++
						return true
					})
					if !ordered {
						return errors.New("library returned out-of-order progress")
					}
					return nil
				}); err != nil {
					return err
				}
			}
			return nil
		})
	}
	run(func() error {
		for range 12 {
			if err := s.Compact(); err != nil {
				return err
			}
		}
		return nil
	})
	close(start)
	wg.Wait()
	equal(t, s.LSN(), uint64(users*(4+rounds*3)))
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	for _, f := range fs {
		check(t, s.ViewLibrary(f.user.ID, func(v LibraryView) error {
			n := 0
			v.ProgressLogs(f.read.ID, func(p model.ProgressLog) bool {
				equal(t, p.Value, uint32(n))
				n++
				return true
			})
			equal(t, n, rounds)
			return nil
		}))
	}
}

func TestFailedCompactionKeepsWAL(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	f := seedFixture(t, s)
	path := filepath.Join(dir, "snapshot.bin")
	check(t, os.Mkdir(path, 0700))
	wal := filepath.Join(dir, "wal.log")
	prior := capture(os.ReadFile(wal)).must(t)
	if err := s.Compact(); err == nil {
		t.Fatal("snapshot rename should have failed")
	}
	equal(t, capture(os.ReadFile(wal)).must(t), prior)
	check(t, s.Close())
	check(t, os.Remove(path))
	s = capture(Open(dir, Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	verifyFixture(t, s, f)
	check(t, s.Compact())
	equal(t, capture(os.Stat(wal)).must(t).Size(), int64(0))
}

func TestFailedWALRetirementPoisonsStore(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	f := seedFixture(t, s)
	end := s.walEnd
	check(t, s.wal.Close())
	err := s.Compact()
	expect(t, err, os.ErrClosed)
	equal(t, s.walEnd, end)
	expect(t, capture(s.PutWork(model.Work{Title: "Retry"})).err, err)
	expect(t, s.Close(), os.ErrClosed)
	s = capture(Open(dir, Options{})).must(t)
	verifyFixture(t, s, f)
	check(t, s.Close())
}

func TestViewLocksOnlyItsLibrary(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	f := seedFixture(t, s)
	other := capture(s.CreateUser(model.User{Key: "other", Handle: "Other"})).must(t)
	entered, release := make(chan struct{}), make(chan struct{})
	done := make(chan error, 1)
	go func() {
		done <- s.ViewLibrary(f.user.ID, func(v LibraryView) error {
			close(entered)
			<-release
			return nil
		})
	}()
	t.Cleanup(func() { close(release); check(t, <-done) })
	<-entered
	writeDone := make(chan error, 1)
	go func() {
		_, err := s.PutUserBook(other.ID, model.UserBook{WorkID: f.work.ID})
		writeDone <- err
	}()
	select {
	case err := <-writeDone:
		check(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("a view blocked another tenant's writer")
	}
}

func TestPackedWorkKeyProbeChainAndReclamation(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	// Start a probe chain at the final slot, so deletion must repair
	// lookups on both sides of the wraparound.
	var keys []string
	for i := 0; len(keys) < 4; i++ {
		key := fmt.Sprintf("collision-%d", i)
		if fnv64a(key)&15 == 15 {
			keys = append(keys, key)
		}
	}
	var works []model.Work
	for _, key := range keys[:3] {
		w := model.Work{Key: key, Title: "Original", Authors: []string{"Writer", "", "Writer"}}
		works = append(works, capture(s.PutWork(w)).must(t))
	}
	equal(t, len(s.authors)-1, 2)
	first := works[0]
	first.Key = keys[3]
	first.Title = "Updated"
	first.Authors = []string{}
	capture(s.PutWork(first)).must(t)

	for _, w := range append(works[1:], first) {
		got, ok := s.FindWorkByKey(w.Key)
		equal(t, ok, true)
		equal(t, got, w)
	}
	_, ok := s.FindWorkByKey(keys[0])
	equal(t, ok, false)
	second := works[1]
	second.Key = first.Key
	_, err := s.PutWork(second)
	equal(t, err, ErrConflict)
	second.Key = ""
	capture(s.PutWork(second)).must(t)

	check(t, s.Compact())
	equal(t, s.deadWorkText, 0)
	equal(t, s.deadWorkAuthors, 0)
	check(t, s.Close())
	s = capture(Open(dir, opts)).must(t)
	for _, w := range []model.Work{first, second, works[2]} {
		got, ok := s.GetWork(w.ID)
		equal(t, ok, true)
		equal(t, got, w)
	}
}

type countedWAL struct {
	walFile
	writes, syncs int
	beforeSync    func() error
}

func (w *countedWAL) WriteAt(p []byte, off int64) (int, error) {
	w.writes++
	return w.walFile.WriteAt(p, off)
}

func (w *countedWAL) Sync() error {
	w.syncs++
	if w.beforeSync != nil {
		if err := w.beforeSync(); err != nil {
			return err
		}
	}
	return w.walFile.Sync()
}

func TestGroupCommitPublication(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	f := seedFixture(t, s)
	syncing := make(chan [2]int, 1)
	release := make(chan error)
	stop := make(chan struct{})
	wal := &countedWAL{walFile: s.wal}
	wal.beforeSync = func() error {
		select {
		case syncing <- [2]int{wal.writes, wal.syncs}:
		case <-stop:
			return nil
		}
		select {
		case err := <-release:
			return err
		case <-stop:
			return nil
		}
	}
	s.wal = wal
	defer close(stop)
	awaitSync := func(writes, syncs int) {
		t.Helper()
		select {
		case counts := <-syncing:
			equal(t, counts, [2]int{writes, syncs})
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for WAL sync %d", syncs)
		}
	}

	launch := func(fn func() error) <-chan error {
		done := make(chan error, 1)
		go func() { done <- fn() }()
		return done
	}
	await := func(n int) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			s.groupMu.Lock()
			queued := len(s.pending)
			s.groupMu.Unlock()
			if queued == n {
				return
			}
			time.Sleep(time.Millisecond)
		}
		t.Fatalf("timed out waiting for %d queued writes", n)
	}
	put := func(key string) error {
		return capture(s.PutWork(model.Work{Key: key, Title: key})).err
	}

	first := launch(func() error { return put("first") })
	awaitSync(1, 1)
	work := launch(func() error { return put("batched") })
	await(1)
	bad := launch(func() error { return capture(s.PutWork(model.Work{})).err })
	await(2)
	log := launch(func() error {
		return capture(s.AppendProgress(f.user.ID, model.ProgressLog{ReadThroughID: f.read.ID, Value: 99})).err
	})
	await(3)
	dup := launch(func() error { return put("batched") })
	await(4)
	edition := launch(func() error {
		return capture(s.PutEdition(model.Edition{WorkID: 3, ISBN13: "1234567890123"})).err
	})
	await(5)
	next := launch(func() error { return put("next") })
	await(6)
	dependent := launch(func() error {
		return capture(s.PutEdition(model.Edition{WorkID: 4})).err
	})
	await(7)

	equal(t, s.LSN(), uint64(6))
	equal(t, len(s.SearchWorks("first", 0)), 0)
	release <- nil
	awaitSync(2, 2)
	equal(t, s.LSN(), uint64(7))
	_, found := s.FindWorkByKey("batched")
	equal(t, found, false)
	verifyFixture(t, s, f)
	check(t, s.ViewLibrary(f.user.ID, func(v LibraryView) error {
		n := 0
		v.ProgressLogs(f.read.ID, func(model.ProgressLog) bool { n++; return true })
		equal(t, n, 1)
		return nil
	}))
	release <- nil
	awaitSync(3, 3)
	equal(t, s.LSN(), uint64(9))
	_, found = s.GetEdition(2)
	equal(t, found, false)
	release <- nil
	awaitSync(4, 4)
	equal(t, s.LSN(), uint64(11))
	release <- nil
	for _, done := range []<-chan error{first, work, log, edition, next, dependent} {
		check(t, <-done)
	}
	expect(t, <-bad, ErrInvalid)
	equal(t, <-dup, ErrConflict)
	equal(t, s.LSN(), uint64(12))

	failure := errors.New("injected WAL sync failure")
	failed := launch(func() error { return put("failed") })
	awaitSync(5, 5)
	follower := launch(func() error { return put("queued after failure") })
	await(1)
	release <- failure
	awaitSync(5, 6) // Sync the WAL truncation before returning the commit error.
	release <- nil
	equal(t, <-failed, failure)
	equal(t, <-follower, failure)
	equal(t, s.LSN(), uint64(12))
	_, found = s.FindWorkByKey("failed")
	equal(t, found, false)
	check(t, s.Close())
	expect(t, put("closed"), os.ErrClosed)
}

func TestGroupCommitRecovery(t *testing.T) {
	for _, compact := range []bool{false, true} {
		t.Run(fmt.Sprintf("compact=%t", compact), func(t *testing.T) {
			dir := t.TempDir()
			s := capture(Open(dir, Options{})).must(t)
			t.Cleanup(func() { check(t, s.Close()) })
			const writers = 64
			var records [writers]fixture
			var wg sync.WaitGroup
			start := make(chan struct{})
			for i := range records {
				wg.Go(func() {
					<-start
					key := fmt.Sprint(i)
					f := &records[i]
					f.work = capture(s.PutWork(model.Work{Key: key, Title: "Concurrent " + key})).must(t)
					f.edition = capture(s.PutEdition(model.Edition{WorkID: f.work.ID, ISBN13: fmt.Sprintf("%013d", i)})).must(t)
					f.user = capture(s.CreateUser(model.User{Key: key, Handle: "User " + key})).must(t)
					f.book = capture(s.PutUserBook(f.user.ID, model.UserBook{WorkID: f.work.ID, EditionID: f.edition.ID})).must(t)
					f.read = capture(s.PutReadThrough(f.user.ID, model.ReadThrough{UserBookID: f.book.ID, WorkID: f.work.ID})).must(t)
					f.log = capture(s.AppendProgress(f.user.ID, model.ProgressLog{ReadThroughID: f.read.ID, Value: uint32(i)})).must(t)
					equal(t, capture(s.PutWork(model.Work{Key: key, Title: "Duplicate"})).err, ErrConflict)
					equal(t, capture(s.PutEdition(model.Edition{WorkID: f.work.ID, ISBN13: f.edition.ISBN13})).err, ErrConflict)
					equal(t, capture(s.CreateUser(model.User{Key: key, Handle: "Other " + key})).err, ErrConflict)
					equal(t, capture(s.CreateUser(model.User{Key: "Other " + key, Handle: " USER " + key})).err, ErrConflict)
					equal(t, capture(s.PutUserBook(f.user.ID, model.UserBook{WorkID: f.work.ID})).err, ErrConflict)
				})
			}
			if compact {
				wg.Go(func() {
					<-start
					for range 12 {
						check(t, s.Compact())
					}
				})
			}
			close(start)
			wg.Wait()
			equal(t, s.LSN(), uint64(writers*6))
			check(t, s.Close())

			reopened := capture(Open(dir, Options{})).must(t)
			t.Cleanup(func() { check(t, reopened.Close()) })
			equal(t, reopened.LSN(), uint64(writers*6))
			equal(t, reopened.recordCounts(), counts{writers, writers, writers, writers, writers, writers})
			for _, f := range records {
				verifyFixture(t, reopened, f)
			}
		})
	}
}

func TestEditionIndexesAndIsolation(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)
	w := capture(s.PutWork(model.Work{Title: "A"})).must(t)
	input := model.Edition{WorkID: w.ID, ISBN13: "9780804429573", ISBN10: "0306406152",
		ASIN: "ASIN", OpenLibraryKey: "/books/OL1M", GoodreadsID: "gr1", Title: "Edition",
		Publisher: strings.Repeat("Publisher ", 30), CoverSHA256: [32]byte{1},
		Contributors: []model.Contributor{{Name: "Reader", Role: "narrator"}}}
	e := capture(s.PutEdition(input)).must(t)
	input.Contributors[0].Name = "ingress"
	e.Contributors[0].Name = "return"
	for _, lookup := range []struct {
		find func(string) (model.Edition, bool)
		key  string
	}{
		{s.FindEditionByISBN, "978-0-8044-2957-3"}, {s.FindEditionByISBN, `="0-8044-2957-x"`},
		{s.FindEditionByISBN, "0306406152"}, {s.FindEditionByASIN, "ASIN"},
		{s.FindEditionByOpenLibraryKey, "/books/OL1M"}, {s.FindEditionByGoodreadsID, "gr1"},
	} {
		got, ok := lookup.find(lookup.key)
		equal(t, ok, true)
		equal(t, got.ID, e.ID)
		equal(t, got.Contributors[0].Name, "Reader")
		got.Contributors[0].Name = "lookup"
	}
	editions := s.ListEditions(w.ID)
	editions[0].Contributors[0].Name = "list"
	got, _ := s.GetEdition(e.ID)
	equal(t, got.Contributors[0].Name, "Reader")
	got.Contributors[0].Name = "get"

	// Deliberately collide ASINs and remove the first entry of their probe chain.
	var collision string
	for i := 0; collision == ""; i++ {
		key := fmt.Sprintf("collision-%d", i)
		if fnv64a(key)&15 == fnv64a(e.ASIN)&15 {
			collision = key
		}
	}
	other := capture(s.PutEdition(model.Edition{WorkID: w.ID, ASIN: collision})).must(t)
	e.ISBN13, e.ISBN10, e.ASIN, e.OpenLibraryKey, e.GoodreadsID, e.Publisher = "", "", "", "", "", ""
	e.Contributors, e.CoverSHA256 = nil, [32]byte{}
	e = capture(s.PutEdition(e)).must(t)
	equal(t, len(s.editionCovers), 0)
	equal(t, len(s.editionContribs), 0)
	for _, lookup := range []struct {
		find func(string) (model.Edition, bool)
		key  string
	}{{s.FindEditionByISBN, "9780804429573"}, {s.FindEditionByISBN, "0306406152"},
		{s.FindEditionByASIN, "ASIN"}, {s.FindEditionByOpenLibraryKey, "/books/OL1M"}, {s.FindEditionByGoodreadsID, "gr1"}} {
		_, ok := lookup.find(lookup.key)
		equal(t, ok, false)
	}
	found, _ := s.FindEditionByASIN(collision)
	equal(t, found, other)
	check(t, s.Compact())
	equal(t, s.deadEditionText, 0)
	equal(t, len(s.editionText), len(e.Title)+len(collision))
	check(t, s.Close())
	s = capture(Open(dir, opts)).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	equal(t, s.ListEditions(w.ID), []model.Edition{e, other})
}

func TestWorkMetaClassificationRecovery(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)
	w := capture(s.PutWork(model.Work{Title: "A", ToneMask: model.ToneTense, Year: -700})).must(t)
	clear := capture(s.PutWork(model.Work{Title: "Explicitly cleared", ToneMask: model.ToneTense})).must(t)
	check(t, s.PutClassification(clear.ID, model.Classification{}))
	m := model.WorkMeta{WorkID: w.ID, Subtitle: "Subtitle", Description: "Description",
		SeriesName: "Series", SeriesPosition: "1.5", Subjects: []string{"sailing"}}
	c := model.Classification{ReadingProfile: model.DemandAccessible | model.PacePropulsive, ToneMask: model.ToneHopeful, GenreThemes: model.GenreAdventure | model.GenreWar,
		Themes: []string{"family"}, ContentWarnings: []string{"grief"}, Source: model.ClassificationAIInferred, TaxonomyVersion: 1,
		Model: "classifier", PromptVersion: "1.2", ClassifiedAt: 123}
	check(t, s.PutClassification(w.ID, c))
	check(t, s.PutWorkMeta(m))
	m.Subjects[0], c.Themes[0], c.ContentWarnings[0] = "input", "input", "input"
	m.Subjects, c.Themes, c.ContentWarnings = []string{"sailing"}, []string{"family"}, []string{"grief"}
	m.Classification = c
	w.Title = "Updated work"
	w = capture(s.PutWork(w)).must(t)
	equal(t, w.ReadingProfile, c.ReadingProfile)
	equal(t, w.ToneMask, c.ToneMask)
	equal(t, w.GenreThemes, c.GenreThemes)

	for _, compact := range []bool{false, true} {
		if compact {
			check(t, s.Compact())
		}
		check(t, s.Close())
		s = capture(Open(dir, opts)).must(t)
		got, ok := s.GetWorkMeta(w.ID)
		equal(t, ok, true)
		equal(t, got, m)
		got.Subjects[0], got.Classification.Themes[0], got.Classification.ContentWarnings[0] = "output", "output", "output"
		got, _ = s.GetWorkMeta(w.ID)
		equal(t, got, m)
		hot, _ := s.GetWork(w.ID)
		equal(t, hot, w)
		rewritten := capture(s.PutWork(clear)).must(t)
		equal(t, rewritten.ToneMask, model.ToneMask(0))
		_, ok = s.GetWorkMeta(clear.ID)
		equal(t, ok, false)
	}
	t.Cleanup(func() { check(t, s.Close()) })
	check(t, s.PutWorkMeta(model.WorkMeta{WorkID: w.ID}))
	got, ok := s.GetWorkMeta(w.ID)
	equal(t, ok, true)
	equal(t, got, model.WorkMeta{WorkID: w.ID, Classification: c})
	check(t, s.PutClassification(w.ID, model.Classification{}))
	_, ok = s.GetWorkMeta(w.ID)
	equal(t, ok, false)
}

func TestUserSliceIsolation(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	input := model.User{Key: "key", Handle: "user", PasswordHash: []byte{1}, TOTPSecretEnc: []byte{2},
		YearlyGoals: []model.YearlyGoal{{Year: 2026, Books: 3}}}
	created := capture(s.CreateUser(input)).must(t)
	input.PasswordHash[0], created.TOTPSecretEnc[0], created.YearlyGoals[0].Books = 4, 5, 6
	for _, lookup := range []func() (model.User, bool){
		func() (model.User, bool) { return s.GetUser(created.ID) },
		func() (model.User, bool) { return s.FindUserByKey(input.Key) },
		func() (model.User, bool) { return s.FindUserByHandle(input.Handle) },
	} {
		got, ok := lookup()
		equal(t, ok, true)
		equal(t, got.PasswordHash, []byte{1})
		equal(t, got.TOTPSecretEnc, []byte{2})
		equal(t, got.YearlyGoals, []model.YearlyGoal{{Year: 2026, Books: 3}})
		got.PasswordHash[0], got.TOTPSecretEnc[0], got.YearlyGoals[0].Books = 7, 8, 9
	}
}

func TestHotCatalogLayouts(t *testing.T) {
	equal(t, reflect.TypeFor[workSlot]().Size(), uintptr(40))
	equal(t, reflect.TypeFor[workSlot]().Align(), 4)
	equal(t, reflect.TypeFor[mergedAlias]().Size(), uintptr(12))
	var checkType func(reflect.Type)
	checkType = func(typ reflect.Type) {
		switch typ.Kind() {
		case reflect.Struct:
			for i := range typ.NumField() {
				checkType(typ.Field(i).Type)
			}
		case reflect.Array:
			checkType(typ.Elem())
		case reflect.Bool, reflect.Int16, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		default:
			t.Fatalf("unexpected field type %v in a hot slot", typ)
		}
	}
	checkType(reflect.TypeFor[workSlot]())
	checkType(reflect.TypeFor[editionSlot]())
	checkType(reflect.TypeFor[mergedAlias]())
}

func TestGroupCommitCatalogConflicts(t *testing.T) {
	s := capture(Open(t.TempDir(), Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	w := capture(s.PutWork(model.Work{Title: "Work"})).must(t)
	meta := &commitReq{op: opWorkMeta, record: &model.WorkMeta{WorkID: w.ID, Subtitle: "Catalog"}}
	class := &commitReq{op: opClassification, record: &classificationRecord{w.ID, model.Classification{ToneMask: model.ToneTense}}}
	update := &commitReq{op: opWork, record: &model.Work{ID: w.ID, Title: "New work"}}
	batch := []*commitReq{meta, class, update}
	for len(batch) != 0 {
		equal(t, s.flushGroup(batch), 1)
		check(t, batch[0].err)
		batch = batch[1:]
	}
	got, _ := s.GetWorkMeta(w.ID)
	equal(t, got.Subtitle, "Catalog")
	equal(t, got.Classification.ToneMask, model.ToneTense)
	hot, _ := s.GetWork(w.ID)
	equal(t, hot.ToneMask, model.ToneTense)
	for _, duplicate := range []model.Edition{
		{ISBN13: "9780804429573"}, {ISBN10: "0306406152"},
		{ASIN: "ASIN"}, {OpenLibraryKey: "/books/OL1M"}, {GoodreadsID: "gr1"},
	} {
		duplicate.WorkID = w.ID
		first, second := duplicate, duplicate
		batch := []*commitReq{{op: opEdition, record: &first}, {op: opEdition, record: &second}}
		equal(t, s.flushGroup(batch), 1)
		check(t, batch[0].err)
		equal(t, s.flushGroup(batch[1:]), 1)
		expect(t, batch[1].err, ErrConflict)

		oldKey := first
		first.ISBN13, first.ISBN10, first.ASIN, first.OpenLibraryKey, first.GoodreadsID = "", "", "", "", ""
		oldKey.ID = 0
		batch = []*commitReq{{op: opEdition, record: &first}, {op: opEdition, record: &oldKey}}
		equal(t, s.flushGroup(batch), 1)
		check(t, batch[0].err)
		equal(t, s.flushGroup(batch[1:]), 1)
		check(t, batch[1].err)
	}

	var wg sync.WaitGroup
	for range 16 {
		wg.Go(func() {
			if err := s.PutWorkMeta(model.WorkMeta{WorkID: w.ID, Subjects: []string{"subject"}}); err != nil {
				t.Error(err)
			}
			if err := s.PutClassification(w.ID, model.Classification{ReadingProfile: model.DemandDemanding}); err != nil {
				t.Error(err)
			}
			if _, err := s.PutEdition(model.Edition{WorkID: w.ID, ASIN: "ASIN"}); !errors.Is(err, ErrConflict) {
				t.Errorf("duplicate ASIN: %v", err)
			}
		})
	}
	wg.Wait()
	result, _ := s.GetWorkMeta(w.ID)
	equal(t, result.Subjects, []string{"subject"})
	equal(t, result.Classification.ReadingProfile, model.DemandDemanding)
}

func TestSmartShelvesWALAndCompaction(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	alice := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)
	bob := capture(s.CreateUser(model.User{Key: "bob", Handle: "bob"})).must(t)

	sh1 := capture(s.PutSmartShelf(alice.ID, model.SmartShelf{
		Name:              "  Cozy   Fantasy  ",
		HasStatus:         true,
		Status:            model.StatusFinished,
		ShelfSlot:         -1,
		Format:            model.FormatEbook,
		ToneInclude:       model.ToneHopeful | model.ToneWitty,
		GenreThemeInclude: uint32(model.GenreFantasy),
		MinRating:         16,
		OwnedOnly:         true,
		MinPages:          200,
		MaxPages:          500,
		MinPubYear:        1990,
		MaxPubYear:        2026,
		Author:            "Le Guin",
		Series:            "Earthsea",
		Query:             "wizard",
		Sort:              "rating_desc",
	})).must(t)
	equal(t, sh1.ID, uint32(1))
	equal(t, sh1.Name, "Cozy Fantasy")

	// Duplicate case-insensitive name returns ErrConflict.
	_, err := s.PutSmartShelf(alice.ID, model.SmartShelf{Name: "cozy fantasy", ShelfSlot: -1})
	expect(t, err, ErrConflict)

	// Invalid shelf returns ErrInvalid.
	_, err = s.PutSmartShelf(alice.ID, model.SmartShelf{Name: "", ShelfSlot: -1})
	expect(t, err, ErrInvalid)

	// Same name allowed for another user (isolation).
	bobSh := capture(s.PutSmartShelf(bob.ID, model.SmartShelf{Name: "Cozy Fantasy", ShelfSlot: -1})).must(t)
	equal(t, bobSh.ID, uint32(1))

	// Update existing smart shelf.
	sh1.MinRating = 18
	sh1 = capture(s.PutSmartShelf(alice.ID, sh1)).must(t)
	equal(t, sh1.MinRating, model.Rating(18))

	// Create up to MaxSmartShelves and verify cap.
	for i := 2; i <= model.MaxSmartShelves; i++ {
		capture(s.PutSmartShelf(alice.ID, model.SmartShelf{Name: fmt.Sprintf("Shelf %d", i), ShelfSlot: -1})).must(t)
	}
	_, err = s.PutSmartShelf(alice.ID, model.SmartShelf{Name: "Overflow", ShelfSlot: -1})
	expect(t, err, ErrConflict)

	// Delete one shelf and verify missing delete fails.
	check(t, s.DeleteSmartShelf(alice.ID, 2))
	expect(t, s.DeleteSmartShelf(alice.ID, 2), ErrNotFound)
	check(t, s.VerifyInvariants())

	// Reopen via WAL replay.
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	check(t, s.VerifyInvariants())
	var gotAlice, gotBob []model.SmartShelf
	check(t, s.ViewLibrary(alice.ID, func(v LibraryView) error { gotAlice = v.SmartShelves(); return nil }))
	check(t, s.ViewLibrary(bob.ID, func(v LibraryView) error { gotBob = v.SmartShelves(); return nil }))
	equal(t, len(gotAlice), model.MaxSmartShelves-1)
	equal(t, gotAlice[0], sh1)
	equal(t, gotBob, []model.SmartShelf{bobSh})

	// Compact to snapshot and reopen.
	check(t, s.Compact())
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	check(t, s.VerifyInvariants())
	gotAlice = nil
	check(t, s.ViewLibrary(alice.ID, func(v LibraryView) error { gotAlice = v.SmartShelves(); return nil }))
	equal(t, len(gotAlice), model.MaxSmartShelves-1)
	equal(t, gotAlice[0], sh1)
}

func TestSmartShelfSeqAndShelfDeletionReset(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	alice := capture(s.CreateUser(model.User{Key: "alice", Handle: "alice"})).must(t)

	// 1. Delete highest smart shelf ID, Compact(), reopen -> next ID must NOT be reused.
	first := capture(s.PutSmartShelf(alice.ID, model.SmartShelf{Name: "Temp One", ShelfSlot: -1})).must(t)
	equal(t, first.ID, uint32(1))
	check(t, s.DeleteSmartShelf(alice.ID, first.ID))
	check(t, s.Compact())
	check(t, s.Close())

	s = capture(Open(dir, Options{})).must(t)
	check(t, s.VerifyInvariants())
	second := capture(s.PutSmartShelf(alice.ID, model.SmartShelf{Name: "Fresh Two", ShelfSlot: -1})).must(t)
	equal(t, second.ID, uint32(2))

	// 2. Deleting manual shelf slot 0 resets ShelfSlot to -1 on any smart shelf referencing slot 0.
	check(t, s.PutUserShelf(alice.ID, model.UserShelf{Slot: 0, Name: "Favorites"}))
	pinned := capture(s.PutSmartShelf(alice.ID, model.SmartShelf{Name: "Pinned Favorites", ShelfSlot: 0})).must(t)
	equal(t, pinned.ShelfSlot, int8(0))
	check(t, s.DeleteUserShelf(alice.ID, 0))

	checkSmart := func(label string) {
		var list []model.SmartShelf
		check(t, s.ViewLibrary(alice.ID, func(v LibraryView) error { list = v.SmartShelves(); return nil }))
		var found bool
		for _, sh := range list {
			if sh.ID == pinned.ID {
				found = true
				if sh.ShelfSlot != -1 {
					t.Fatalf("%s: ShelfSlot = %d, want -1", label, sh.ShelfSlot)
				}
			}
		}
		if !found {
			t.Fatalf("%s: smart shelf %d missing", label, pinned.ID)
		}
	}

	checkSmart("live")
	check(t, s.VerifyInvariants())

	// Reopen via WAL replay.
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	checkSmart("wal replay")
	check(t, s.VerifyInvariants())

	// Compact and reopen via snapshot.
	check(t, s.Compact())
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	t.Cleanup(func() { check(t, s.Close()) })
	checkSmart("snapshot")
	check(t, s.VerifyInvariants())
}
