package store

import (
	"errors"
	"fmt"
	"hash/crc32"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"pagezero/internal/model"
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
	w := capture(s.PutWork(model.Work{Key: "/works/OL1", Title: "A Way Home", Authors: []string{"Inez", "", "Émile"}, Year: 2026, Moods: model.MoodHopeful, Pace: model.PaceSlow})).must(t)
	e := capture(s.PutEdition(model.Edition{WorkID: w.ID, ISBN13: "9781234567890", Format: model.FormatPrint, PageCount: 350, AudioSeconds: 120})).must(t)
	u := capture(s.CreateUser(model.User{Key: "key-alice", Handle: "Alice"})).must(t)
	b := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: w.ID, EditionID: e.ID, Status: model.StatusReading, Rating: 7,
		MoodsOverridden: true, PaceOverridden: true, PaceOverride: model.PaceFast, AddedAt: -5, UpdatedAt: 45})).must(t)
	r := capture(s.PutReadThrough(u.ID, model.ReadThrough{UserBookID: b.ID, WorkID: w.ID, EditionID: e.ID,
		Outcome: model.OutcomeFinished, StartedDate: 20240229, EndedDate: 20240301})).must(t)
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
	defer s.Close()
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
	if !ok || isbnEdition != f.edition {
		t.Fatal("ISBN lookup failed")
	}
	handleUser, ok := s.FindUserByHandle("  ALICE ")
	if !ok || handleUser != f.user {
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
	defer s.Close()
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

func TestLegacySnapshot(t *testing.T) {
	dir := t.TempDir()
	var header [snapHeader]byte
	copy(header[:], snapMagic)
	header[4] = version
	byteOrder.PutUint64(header[8:], 1)
	w := model.Work{ID: 1, Title: "Legacy"}
	data := header[:]
	for _, entry := range []struct {
		op    byte
		value any
	}{{opWork, &w}, {recCounts, &counts{1}}} {
		payload := encode(nil, entry.value)
		data = byteOrder.AppendUint32(append(data, entry.op), uint32(len(payload)))
		data = append(data, payload...)
	}
	data = byteOrder.AppendUint32(data, crc32.ChecksumIEEE(data))
	check(t, os.WriteFile(filepath.Join(dir, "snapshot.bin"), data, 0600))
	s := capture(Open(dir, Options{})).must(t)
	equal(t, s.SearchWorks("", 0), []model.Work{w})
	check(t, s.Close())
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
			defer s.Close()
			got, _ := s.GetWork(5)
			equal(t, got, w)
			equal(t, s.LSN(), uint64(5))
		})
	}
	t.Run("bad-tail-CRC", func(t *testing.T) {
		all[len(all)-1] ^= 1
		check(t, os.WriteFile(path, all, 0600))
		expect(t, capture(Open(dir, Options{})).err, ErrCorrupt)
		equal(t, capture(os.ReadFile(path)).must(t), all)
	})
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
	var w model.Work
	data := encode(nil, &model.Work{ID: 5, Title: "Test"})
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
	defer s.Close()
	verifyFixture(t, s, f)
	equal(t, capture(s.PutWork(model.Work{Title: "Fresh"})).must(t).ID, uint32(2))
}

func TestConcurrentReadersWritersAndCompaction(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{DisableSync: true})).must(t)
	defer func() { s.Close() }()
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
	defer s.Close()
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
	t.Cleanup(func() { s.Close() })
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
