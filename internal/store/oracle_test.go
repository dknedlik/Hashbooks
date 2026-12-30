package store

import (
	"encoding/binary"
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"hashbooks/internal/model"
)

type oracleState struct {
	works      map[uint32]model.Work
	workMeta   map[uint32]model.WorkMeta
	editions   map[uint32]model.Edition
	users      map[uint32]model.User
	identities map[identityKey]model.AuthIdentity
	sessions   map[[32]byte]model.Session
	tokens     map[uint32]model.AccessToken
	books      map[uint32]model.UserBook
	bookTexts  map[uint32]model.UserBookText
	reads      map[uint32]model.ReadThrough
	reasons    map[uint32]string
	logs       map[uint32]model.ProgressLog
	notes      map[uint32]string
	shelves    map[[2]uint32]model.UserShelf
	jobs       map[uint32]model.ImportJob
	rows       map[[2]uint32]model.ImportRow
}

func newOracle() oracleState {
	return oracleState{
		works: make(map[uint32]model.Work), workMeta: make(map[uint32]model.WorkMeta),
		editions: make(map[uint32]model.Edition), users: make(map[uint32]model.User),
		identities: make(map[identityKey]model.AuthIdentity), sessions: make(map[[32]byte]model.Session),
		tokens: make(map[uint32]model.AccessToken), books: make(map[uint32]model.UserBook),
		bookTexts: make(map[uint32]model.UserBookText), reads: make(map[uint32]model.ReadThrough),
		reasons: make(map[uint32]string), logs: make(map[uint32]model.ProgressLog),
		notes: make(map[uint32]string), shelves: make(map[[2]uint32]model.UserShelf),
		jobs: make(map[uint32]model.ImportJob), rows: make(map[[2]uint32]model.ImportRow),
	}
}

func oracleMap[K comparable, V any](t *testing.T, name string, got, want map[K]V) {
	t.Helper()
	for k, w := range want {
		if g, ok := got[k]; !ok || !reflect.DeepEqual(g, w) {
			t.Fatalf("%s[%v] = %#v (present=%t), want %#v", name, k, g, ok, w)
		}
	}
	if len(got) != len(want) {
		t.Fatalf("%s count = %d, want %d", name, len(got), len(want))
	}
}

func (o oracleState) verify(t *testing.T, s *Store) {
	t.Helper()
	check(t, s.VerifyInvariants())
	got := newOracle()
	// All callers have stopped writing. Enumerate dense IDs and sparse keys,
	// and use the public readers to retrieve values and traverse relationships.
	for i := 1; i < len(s.works); i++ {
		id := uint32(i)
		if w, ok := s.GetWork(id); ok {
			got.works[id] = w
		}
		if m, ok := s.GetWorkMeta(id); ok {
			got.workMeta[id] = m
		}
	}
	equal(t, len(s.workMeta), len(got.workMeta))
	for i := 1; i < len(s.editions); i++ {
		id := uint32(i)
		if e, ok := s.GetEdition(id); ok {
			got.editions[id] = e
		}
	}
	for hash := range s.sessions {
		if v, ok := s.GetSession(hash, 0); ok {
			got.sessions[hash] = v
		}
	}
	equal(t, len(s.sessions), len(got.sessions))
	for i := 1; i < len(s.users); i++ {
		user := uint32(i)
		if u, ok := s.GetUser(user); ok {
			got.users[user] = u
		}
		for _, identity := range s.ListAuthIdentities(user) {
			got.identities[identityKey{identity.Provider, identity.SubjectID}] = identity
		}
		for _, token := range s.ListAccessTokens(user) {
			got.tokens[token.ID] = token
		}
		check(t, s.ViewLibrary(user, func(v LibraryView) error {
			lib := s.libs[user].lib
			for id := range lib.bookText {
				if x, ok := v.BookText(id); ok {
					got.bookTexts[id] = x
				}
			}
			for id := range lib.reasons {
				if x, ok := v.DNFReason(id); ok {
					got.reasons[id] = x
				}
			}
			for id := range lib.notes {
				if x, ok := v.ProgressNote(id); ok {
					got.notes[id] = x
				}
			}
			v.Books(func(b model.UserBook) bool {
				got.books[b.ID] = b
				v.ReadThroughs(b.ID, func(r model.ReadThrough) bool {
					got.reads[r.ID] = r
					v.ProgressLogs(r.ID, func(p model.ProgressLog) bool {
						got.logs[p.ID] = p
						return true
					})
					return true
				})
				return true
			})
			for _, shelf := range v.Shelves() {
				got.shelves[[2]uint32{user, uint32(shelf.Slot)}] = shelf
			}
			equal(t, len(v.Shelves()), len(lib.shelves))
			v.ImportJobs(func(job model.ImportJob) bool {
				got.jobs[job.ID] = job
				v.ImportRows(job.ID, func(row model.ImportRow) bool {
					got.rows[[2]uint32{row.JobID, row.RowIndex}] = row
					return true
				})
				return true
			})
			return nil
		}))
	}
	oracleMap(t, "works", got.works, o.works)
	oracleMap(t, "work metadata", got.workMeta, o.workMeta)
	oracleMap(t, "editions", got.editions, o.editions)
	oracleMap(t, "users", got.users, o.users)
	oracleMap(t, "identities", got.identities, o.identities)
	oracleMap(t, "sessions", got.sessions, o.sessions)
	oracleMap(t, "tokens", got.tokens, o.tokens)
	oracleMap(t, "books", got.books, o.books)
	oracleMap(t, "book texts", got.bookTexts, o.bookTexts)
	oracleMap(t, "reads", got.reads, o.reads)
	oracleMap(t, "reasons", got.reasons, o.reasons)
	oracleMap(t, "progress logs", got.logs, o.logs)
	oracleMap(t, "notes", got.notes, o.notes)
	oracleMap(t, "shelves", got.shelves, o.shelves)
	oracleMap(t, "import jobs", got.jobs, o.jobs)
	oracleMap(t, "import rows", got.rows, o.rows)
}

func oraclePick[V any](r *rand.Rand, records map[uint32]V) V {
	return records[uint32(r.IntN(len(records))+1)]
}

func oracleHash(n uint64) (hash [32]byte) {
	binary.LittleEndian.PutUint64(hash[:], n)
	return hash
}

func oracleEnv(t *testing.T, key string, fallback uint64) uint64 {
	t.Helper()
	if value := os.Getenv(key); value != "" {
		n, err := strconv.ParseUint(value, 0, 64)
		check(t, err)
		return n
	}
	return fallback
}

func oracleAppendTail(t *testing.T, s *Store, dir string, r *rand.Rand) *Store {
	t.Helper()
	end, lsn := s.walEnd, s.LSN()
	opts := s.opts
	check(t, s.Close())
	path := filepath.Join(dir, "wal.log")
	f := capture(os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)).must(t)
	// Alternate a short header with a prefix of a valid frame.
	tail := make([]byte, 1+r.IntN(walHeader-1))
	for i := range tail {
		tail[i] = byte(r.Uint32())
	}
	if r.IntN(2) == 0 {
		frame := capture(encodeFrame(nil, opWork, &model.Work{ID: 1, Title: "tornframe"}, s.LSN())).must(t)
		tail = frame[:1+r.IntN(len(frame)-1)]
	}
	equal(t, capture(f.Write(tail)).must(t), len(tail))
	check(t, f.Close())
	s = capture(Open(dir, opts)).must(t)
	equal(t, capture(os.Stat(path)).must(t).Size(), end)
	equal(t, s.LSN(), lsn)
	return s
}

func TestOracle(t *testing.T) {
	seed := oracleEnv(t, "PZ_ORACLE_SEED", 0x504147455a45524f)
	steps := oracleEnv(t, "PZ_ORACLE_STEPS", 2000)
	t.Logf("PZ_ORACLE_SEED=%#x PZ_ORACLE_STEPS=%d", seed, steps)
	r := rand.New(rand.NewPCG(seed, seed^0x9e3779b97f4a7c15))
	dir := t.TempDir()
	opts := Options{DisableSync: true}
	s := capture(Open(dir, opts)).must(t)
	defer func() { check(t, s.Close()) }()
	o := newOracle()
	f := seedFixture(t, s)
	o.works[1], o.editions[1], o.users[1] = f.work, f.edition, f.user
	o.books[1], o.reads[1], o.logs[1] = f.book, f.read, f.log
	// Keep known distinct tenants so the negative cases always have a foreign ID.
	u := model.User{ID: 2, Key: "second", Handle: "second"}
	create := u
	create.ID = 0
	equal(t, capture(s.CreateUser(create)).must(t), u)
	o.users[2] = u
	for i := uint64(1); i <= steps; i++ {
		op := r.IntN(26)
		func() {
			defer func() {
				if t.Failed() {
					t.Logf("oracle step %d, operation %d", i, op)
				}
			}()
			o.step(t, s, r, i, op)
		}()
		if i%67 == 0 {
			o.search(t, s, r, i)
			check(t, s.VerifyInvariants())
		}
		if i%173 == 0 {
			lsn := s.LSN()
			if i%346 != 0 {
				s = oracleAppendTail(t, s, dir, r)
			} else {
				check(t, s.Close())
				s = capture(Open(dir, opts)).must(t)
			}
			equal(t, s.LSN(), lsn)
			o.verify(t, s)
		}
		if i%257 == 0 {
			check(t, s.Compact())
		}
	}
	o.verify(t, s)
	lsn := s.LSN()
	check(t, s.Compact())
	check(t, s.Close())
	s = capture(Open(dir, opts)).must(t)
	equal(t, s.LSN(), lsn)
	o.verify(t, s)
	o.search(t, s, r, steps)
}

func (o *oracleState) step(t *testing.T, s *Store, r *rand.Rand, i uint64, op int) {
	t.Helper()
	tag := fmt.Sprintf("%016x", i)
	w, e, u := oraclePick(r, o.works), oraclePick(r, o.editions), oraclePick(r, o.users)
	b, read, log := oraclePick(r, o.books), oraclePick(r, o.reads), oraclePick(r, o.logs)
	switch op {
	case 0, 1:
		v := w
		if op == 0 {
			v = model.Work{}
		}
		v.Key, v.Title = "key"+tag, "title"+tag
		if r.IntN(4) == 0 {
			v.Key = ""
		}
		v.Authors = []string{"sharedauthor", "author" + tag}
		switch r.IntN(5) {
		case 0:
			v.Authors = nil
		case 1:
			v.Authors = []string{}
		}
		v.Year, v.MedianPages = int16(i%3000), uint32(i)
		got := capture(s.PutWork(v)).must(t)
		if v.ID == 0 {
			v.ID = uint32(len(o.works) + 1)
		}
		equal(t, got, v)
		o.works[v.ID] = v
	case 2, 3:
		v := e
		if op == 2 {
			v = model.Edition{WorkID: w.ID}
		}
		v.Title, v.Publisher, v.Language = "edition"+tag, "press"+tag, "en"
		v.ISBN13, v.ISBN10 = fmt.Sprintf("%013d", i), fmt.Sprintf("%010d", i)
		v.ASIN, v.OpenLibraryKey, v.GoodreadsID = "asin"+tag, "ol"+tag, "gr"+tag
		if r.IntN(4) == 0 {
			v.ISBN13, v.ASIN, v.GoodreadsID = "", "", ""
		}
		v.PageCount, v.CoverSHA256 = uint32(i), oracleHash(i)
		v.Contributors = []model.Contributor{{Name: "editor" + tag, Role: "editor"}}
		got := capture(s.PutEdition(v)).must(t)
		if v.ID == 0 {
			v.ID = uint32(len(o.editions) + 1)
		}
		equal(t, got, v)
		o.editions[v.ID] = v
	case 4:
		v := model.WorkMeta{WorkID: w.ID, Subtitle: "sub" + tag, Description: "description" + tag,
			SeriesName: "series", SeriesPosition: tag, Subjects: []string{"subject", tag}}
		check(t, s.PutWorkMeta(v))
		v.Classification = o.workMeta[w.ID].Classification
		o.workMeta[w.ID] = v
	case 5:
		c := model.Classification{ReadingProfile: model.DemandDemanding | model.PacePropulsive, ToneMask: model.ToneTense, Source: model.ClassificationCurated,
			Themes: []string{tag}, ContentWarnings: []string{"warning"}, ClassifiedAt: int64(i)}
		check(t, s.PutClassification(w.ID, c))
		v := o.workMeta[w.ID]
		v.WorkID, v.Classification = w.ID, c
		o.workMeta[w.ID] = v
		w.ReadingProfile, w.ToneMask, w.GenreThemes = c.ReadingProfile, c.ToneMask, c.GenreThemes
		o.works[w.ID] = w
	case 6, 7:
		v := u
		write := s.UpdateUser
		if op == 6 {
			v, write = model.User{Key: "user" + tag, CreatedAt: int64(i)}, s.CreateUser
		}
		v.Handle, v.Email, v.DisplayName = "Handle"+tag, " Email"+tag+"@Example.test ", "name"+tag
		if r.IntN(4) == 0 {
			v.Email = ""
		}
		v.EmailVerified, v.PasswordHash, v.TOTPSecretEnc = i%2 == 0, []byte{byte(i)}, []byte{byte(i >> 8)}
		v.YearlyGoals = []model.YearlyGoal{{Year: 2025, Books: uint16(i)}, {Year: 2026, Pages: uint32(i)}}
		got := capture(write(v)).must(t)
		if v.ID == 0 {
			v.ID = uint32(len(o.users) + 1)
		}
		equal(t, got, v)
		o.users[v.ID] = v
	case 8:
		v := model.AuthIdentity{UserID: u.ID, Provider: "test", SubjectID: fmt.Sprint(u.ID),
			ProviderEmail: "provider" + tag, CreatedAt: 1, LastLoginAt: int64(i)}
		check(t, s.PutAuthIdentity(v))
		o.identities[identityKey{v.Provider, v.SubjectID}] = v
	case 9:
		hash := oracleHash(uint64(u.ID)*4 + i%4)
		v := model.Session{UserID: u.ID, TokenHash: hash, CSRFSecret: oracleHash(i),
			CreatedAt: 1, LastSeenAt: int64(i), ExpiresAt: 1 << 40}
		if r.IntN(3) == 0 {
			v.LastSeenAt = 1
		}
		check(t, s.PutSession(v))
		v.LastSeenAt = max(v.LastSeenAt, o.sessions[hash].LastSeenAt)
		o.sessions[hash] = v
	case 10:
		hash := oracleHash(uint64(u.ID)*4 + i%4)
		check(t, s.DeleteSession(hash))
		delete(o.sessions, hash)
	case 11:
		check(t, s.DeleteUserSessions(u.ID))
		for hash, v := range o.sessions {
			if v.UserID == u.ID {
				delete(o.sessions, hash)
			}
		}
	case 12:
		v := model.AccessToken{UserID: u.ID, CreatedAt: int64(i)}
		if len(o.tokens) != 0 && r.IntN(2) == 0 {
			v = oraclePick(r, o.tokens)
		}
		v.TokenHash, v.Label, v.Scopes, v.LastUsedAt = oracleHash(i), tag, model.ScopeRead|model.ScopeWrite, int64(i)
		if r.IntN(3) == 0 {
			v.LastUsedAt = 1
		}
		got := capture(s.PutAccessToken(v)).must(t)
		v.LastUsedAt = max(v.LastUsedAt, o.tokens[v.ID].LastUsedAt)
		if v.ID == 0 {
			v.ID = uint32(len(o.tokens) + 1)
		}
		equal(t, got, v)
		o.tokens[v.ID] = v
	case 13:
		if len(o.tokens) != 0 {
			v := oraclePick(r, o.tokens)
			check(t, s.RevokeAccessToken(v.UserID, v.ID, int64(i)))
			v.RevokedAt = int64(i)
			o.tokens[v.ID] = v
		}
	case 14:
		v := b
		if r.IntN(2) == 0 {
			v = model.UserBook{UserID: u.ID, WorkID: e.WorkID, EditionID: e.ID, AddedAt: int64(i)}
			for _, old := range o.books {
				if old.UserID == v.UserID && old.WorkID == v.WorkID {
					v = old
					break
				}
			}
		}
		v.Rating, v.Shelves, v.UpdatedAt = model.Rating(i%21), 1<<(i%8), int64(i)
		got := capture(s.PutUserBook(v.UserID, v)).must(t)
		if v.ID == 0 {
			v.ID = uint32(len(o.books) + 1)
		}
		equal(t, got, v)
		o.books[v.ID] = v
	case 15:
		v := model.UserBookText{UserBookID: b.ID}
		if r.IntN(4) == 0 {
			delete(o.bookTexts, b.ID)
		} else {
			v.ReviewText, v.PrivateNotes, v.ContentWarningNote = "review"+tag, "private"+tag, "warning"+tag
			o.bookTexts[b.ID] = v
		}
		check(t, s.PutUserBookText(b.UserID, v))
	case 16:
		v := read
		if r.IntN(2) == 0 {
			v = model.ReadThrough{UserID: b.UserID, UserBookID: b.ID, WorkID: b.WorkID, EditionID: b.EditionID}
		}
		v.Outcome, v.DNFPercent, v.DNFPages = model.OutcomeDNF, uint8(i%101), uint32(i)
		got := capture(s.PutReadThrough(v.UserID, v)).must(t)
		if v.ID == 0 {
			v.ID = uint32(len(o.reads) + 1)
		}
		equal(t, got, v)
		o.reads[v.ID] = v
	case 17, 19:
		id, user, table, write := read.ID, read.UserID, o.reasons, s.PutReadThroughReason
		if op == 19 {
			id, user, table, write = log.ID, o.reads[log.ReadThroughID].UserID, o.notes, s.PutProgressNote
		}
		value := "note" + tag
		if r.IntN(4) == 0 {
			value = ""
			delete(table, id)
		} else {
			table[id] = value
		}
		check(t, write(user, id, value))
	case 18:
		v := log
		if r.IntN(2) == 0 {
			v = model.ProgressLog{ReadThroughID: read.ID}
		}
		v.Unit, v.Value, v.LoggedAt = model.UnitPercent, uint32(i%101), int64(i)
		got := capture(s.AppendProgress(o.reads[v.ReadThroughID].UserID, v)).must(t)
		if v.ID == 0 {
			v.ID = uint32(len(o.logs) + 1)
		}
		equal(t, got, v)
		o.logs[v.ID] = v
	case 20, 21:
		slot := uint32(r.IntN(8))
		key := [2]uint32{u.ID, slot}
		if op == 20 {
			v := model.UserShelf{Slot: uint8(slot), Name: "shelf" + tag}
			check(t, s.PutUserShelf(u.ID, v))
			o.shelves[key] = v
		} else {
			check(t, s.DeleteUserShelf(u.ID, uint8(slot)))
			delete(o.shelves, key)
			for id, book := range o.books {
				if book.UserID == u.ID {
					book.Shelves &^= 1 << slot
					o.books[id] = book
				}
			}
		}
	case 22, 23:
		v := model.ImportJob{UserID: u.ID, Source: model.ImportGoodreadsCSV, CreatedAt: int64(i)}
		if len(o.jobs) != 0 && (op == 23 || r.IntN(2) == 0) {
			v = oraclePick(r, o.jobs)
		}
		if op == 22 || v.ID == 0 {
			v.Status, v.TotalRows, v.ErrorText = model.ImportRunning, uint32(i), tag
			got := capture(s.PutImportJob(v.UserID, v)).must(t)
			if v.ID == 0 {
				v.ID = uint32(len(o.jobs) + 1)
			}
			equal(t, got, v)
			o.jobs[v.ID] = v
		} else {
			index := uint32(r.IntN(3))
			key := [2]uint32{v.ID, index}
			row := model.ImportRow{JobID: v.ID, RowIndex: index, UserID: v.UserID, Status: model.ImportRowMatched,
				ResolvedWorkID: e.WorkID, ResolvedEditionID: e.ID}
			want := row
			if old, ok := o.rows[key]; ok {
				want.RawJSON, want.RawTitle, want.RawAuthor, want.RawISBN, want.RawFormat, want.RawStatus =
					old.RawJSON, old.RawTitle, old.RawAuthor, old.RawISBN, old.RawFormat, old.RawStatus
			} else {
				row.RawJSON, row.RawTitle, row.RawAuthor, row.RawISBN, row.RawFormat, row.RawStatus =
					"{}", "raw"+tag, "author"+tag, e.ISBN13, "print", "read"
				want = row
			}
			check(t, s.PutImportRow(v.UserID, row))
			o.rows[key] = want
		}
	case 24:
		_, err := s.CreateUser(model.User{Key: "duplicate" + tag, Handle: strings.ToUpper(u.Handle)})
		expect(t, err, ErrConflict)
		e.ID = 0
		_, err = s.PutEdition(e)
		expect(t, err, ErrConflict)
		_, err = s.PutWork(model.Work{ID: uint32(len(o.works) + 1), Title: "missing"})
		expect(t, err, ErrNotFound)
	case 25:
		foreign := uint32(1)
		if b.UserID == foreign {
			foreign = 2
		}
		expect(t, s.PutUserBookText(foreign, model.UserBookText{UserBookID: b.ID}), ErrForbidden)
		_, err := s.AppendProgress(read.UserID, model.ProgressLog{ReadThroughID: read.ID, Unit: model.UnitPercent, Value: 101})
		expect(t, err, ErrInvalid)
	}
}

func (o oracleState) search(t *testing.T, s *Store, r *rand.Rand, step uint64) {
	t.Helper()
	// One ASCII token per query makes the oracle a straightforward word scan.
	queries := []string{"sharedauthor", "missingword"}
	w := oraclePick(r, o.works)
	queries = append(queries, strings.Fields(w.Title)[0], strings.Fields(oraclePick(r, o.editions).Title)[0])
	if len(w.Authors) > 0 {
		queries = append(queries, w.Authors[0])
	}
	tag := fmt.Sprintf("%016x", 1+r.Uint64N(max(step, 1)))
	queries = append(queries, "title"+tag, "edition"+tag, "author"+tag)
	for _, query := range queries {
		q := strings.ToLower(query)
		contains := func(text string) bool {
			for _, word := range strings.Fields(strings.ToLower(text)) {
				if word == q {
					return true
				}
			}
			return false
		}
		want, got := make(map[uint32]model.Work), make(map[uint32]model.Work)
		for id, work := range o.works {
			match := contains(work.Title)
			for _, author := range work.Authors {
				match = match || contains(author)
			}
			if match {
				want[id] = work
			}
		}
		for _, e := range o.editions {
			if contains(e.Title) {
				want[e.WorkID] = o.works[e.WorkID]
			}
		}
		for _, work := range s.SearchWorks(query, 0) {
			if _, duplicate := got[work.ID]; duplicate {
				t.Fatalf("search %q repeated work %d", query, work.ID)
			}
			got[work.ID] = work
		}
		oracleMap(t, "search "+q, got, want)
	}
}

func TestConcurrentInvariantSoak(t *testing.T) {
	const workers = 12
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	defer func() { check(t, s.Close()) }()
	fixtures := make([]fixture, workers)
	sessions := make([]model.Session, workers)
	for i := range workers {
		tag := strconv.Itoa(i)
		f := &fixtures[i]
		f.work = capture(s.PutWork(model.Work{Key: "soak" + tag, Title: "Soak " + tag})).must(t)
		f.edition = capture(s.PutEdition(model.Edition{WorkID: f.work.ID, Title: "Edition " + tag})).must(t)
		f.user = capture(s.CreateUser(model.User{Key: "user" + tag, Handle: "user" + tag})).must(t)
		f.book = capture(s.PutUserBook(f.user.ID, model.UserBook{WorkID: f.work.ID, EditionID: f.edition.ID})).must(t)
		f.read = capture(s.PutReadThrough(f.user.ID, model.ReadThrough{UserBookID: f.book.ID, WorkID: f.work.ID})).must(t)
		sessions[i] = model.Session{UserID: f.user.ID, TokenHash: oracleHash(uint64(i + 1)),
			CSRFSecret: [32]byte{1}, ExpiresAt: 1 << 40}
		check(t, s.PutSession(sessions[i]))
	}
	var wg sync.WaitGroup
	start, stop := make(chan struct{}), make(chan struct{})
	run := func(name string, fn func(int) error) {
		wg.Go(func() {
			<-start
			for n := 0; ; n++ {
				select {
				case <-stop:
					return
				default:
				}
				if err := fn(n); err != nil {
					t.Errorf("%s: %v", name, err)
					return
				}
			}
		})
	}
	for i, f := range fixtures {
		run(fmt.Sprintf("writer %d", i), func(n int) error {
			switch n % 6 {
			case 0:
				_, err := s.AppendProgress(f.user.ID, model.ProgressLog{ReadThroughID: f.read.ID, Value: uint32(n)})
				return err
			case 1:
				w := f.work
				w.Title = fmt.Sprintf("Soak %d round %d", i, n)
				_, err := s.PutWork(w)
				return err
			case 2:
				e := f.edition
				e.Title = fmt.Sprintf("Edition %d round %d", i, n)
				_, err := s.PutEdition(e)
				return err
			case 3:
				b := f.book
				b.UpdatedAt = int64(n)
				_, err := s.PutUserBook(f.user.ID, b)
				return err
			case 4:
				return s.PutSession(sessions[i])
			default:
				r := f.read
				r.DNFPages = uint32(n)
				_, err := s.PutReadThrough(f.user.ID, r)
				return err
			}
		})
		run(fmt.Sprintf("reader %d", i), func(_ int) error {
			if len(s.SearchWorks("soak", 5)) == 0 {
				return fmt.Errorf("search lost every soak work")
			}
			if _, ok := s.GetSession(sessions[i].TokenHash, 0); !ok {
				return fmt.Errorf("missing session for user %d", f.user.ID)
			}
			return s.ViewLibrary(f.user.ID, func(v LibraryView) error {
				book, ok := v.GetBook(f.work.ID)
				if !ok || book.ID != f.book.ID {
					return fmt.Errorf("missing book %d", f.book.ID)
				}
				if _, ok := s.GetWork(f.work.ID); !ok || len(s.ListEditions(f.work.ID)) != 1 {
					return fmt.Errorf("missing work or edition for work %d", f.work.ID)
				}
				return nil
			})
		})
	}
	wg.Go(func() {
		<-start
		ticker := time.NewTicker(40 * time.Millisecond)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ticker.C:
				if err := s.Compact(); err != nil {
					t.Error(err)
					return
				}
				if err := s.VerifyInvariants(); err != nil {
					t.Error(err)
					return
				}
			}
		}
	})
	close(start)
	time.Sleep(time.Second)
	close(stop)
	wg.Wait()
	check(t, s.VerifyInvariants())
	lsn := s.LSN()
	if lsn <= workers*6 {
		t.Fatal("no writer committed during soak")
	}
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	check(t, s.VerifyInvariants())
	equal(t, s.LSN(), lsn)
}

func TestOracleDurableAccountTimestamps(t *testing.T) {
	dir := t.TempDir()
	s := capture(Open(dir, Options{})).must(t)
	defer func() { check(t, s.Close()) }()
	u := capture(s.CreateUser(model.User{Key: "time", Handle: "time"})).must(t)
	session := model.Session{UserID: u.ID, TokenHash: oracleHash(1), CSRFSecret: oracleHash(2),
		ExpiresAt: 1 << 40, LastSeenAt: 20}
	token := model.AccessToken{UserID: u.ID, TokenHash: oracleHash(3), Scopes: model.ScopeRead, LastUsedAt: 20}
	check(t, s.PutSession(session))
	token = capture(s.PutAccessToken(token)).must(t)
	s.TouchSession(session.TokenHash, 30)
	s.TouchAccessToken(token.TokenHash, 30)
	staleSession, staleToken := session, token
	staleSession.LastSeenAt, staleToken.LastUsedAt = 10, 10
	check(t, s.PutSession(staleSession))
	equal(t, capture(s.PutAccessToken(staleToken)).must(t).LastUsedAt, int64(30))
	check(t, s.Compact())
	check(t, s.Close())
	s = capture(Open(dir, Options{})).must(t)
	gotSession, found := s.GetSession(session.TokenHash, 0)
	equal(t, found, true)
	equal(t, gotSession, session)
	gotToken, found := s.GetAccessToken(token.TokenHash)
	equal(t, found, true)
	equal(t, gotToken, token)
}

func TestOracleInvariantCorruption(t *testing.T) {
	for _, tc := range []struct {
		name string
		bad  func(*Store)
	}{
		{"work span overflow", func(s *Store) { s.works[1].titleOff = ^uint32(0) }},
		{"author span", func(s *Store) { s.works[1].authLen = ^uint16(0) }},
		{"duplicate hash entry", func(s *Store) {
			for i, id := range s.editionIDs[edISBN13] {
				if id == 0 {
					s.editionIDs[edISBN13][i] = 1
					break
				}
			}
		}},
		{"edition cycle", func(s *Store) { s.edNext[1] = 1 }},
		{"identity owner", func(s *Store) {
			s.identitiesByUser[1] = []identityKey{{"test", "missing"}}
		}},
		{"account index", func(s *Store) { s.emails["unexpected"] = 1 }},
		{"book maxID mismatch", func(s *Store) { s.maxBookID++ }},
		{"read cycle", func(s *Store) { s.libs[1].lib.bookReads.next[1] = 1 }},
		{"orphan import row", func(s *Store) {
			s.libs[1].lib.rows = map[uint32]map[uint32]model.ImportRow{1: {0: {JobID: 1, UserID: 1}}}
		}},
		{"search posting offset", func(s *Store) {
			if err := s.rebuildSearch(); err != nil {
				panic(err)
			}
			s.search.baseVocab[0].postOff = ^uint32(0)
		}},
		{"search vocabulary routing", func(s *Store) {
			if err := s.rebuildSearch(); err != nil {
				panic(err)
			}
			s.search.baseEytz[1].baseIdx = ^uint32(0)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := capture(Open(t.TempDir(), Options{DisableSync: true})).must(t)
			defer func() { check(t, s.Close()) }()
			seedFixture(t, s)
			check(t, s.Compact())
			check(t, s.VerifyInvariants())
			tc.bad(s)
			expect(t, s.VerifyInvariants(), ErrCorrupt)
		})
	}
}
