package service

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"slices"
	"strings"
	"time"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

const (
	shareTokenBytes        = 16
	shareTokenEncodedLen   = 22 // base64.RawURLEncoding length of 16 bytes
	MaxShareWrapBooks      = 48
	MaxShareFavoriteBooks  = 24
	MaxShareCardCoverBooks = 4
)

// ShareLinkView is the safe, allowlisted metadata view of a share link.
// It intentionally omits TokenHash and UserID.
type ShareLinkView struct {
	ID         uint32          `json:"id"`
	Kind       model.ShareKind `json:"kind"`
	Year       uint16          `json:"year,omitempty"`
	Month      uint8           `json:"month,omitempty"`
	Title      string          `json:"title,omitempty"`
	ShowHandle bool            `json:"show_handle"`
	CreatedAt  int64           `json:"created_at"`
	ExpiresAt  int64           `json:"expires_at,omitempty"`
	Rev        uint32          `json:"rev"`
}

// CreateShareLinkInput specifies parameters for creating a new opt-in public share link.
type CreateShareLinkInput struct {
	Kind       model.ShareKind
	Year       uint16
	Month      uint8
	Title      string
	ShowHandle bool
	ExpiresAt  int64 // 0 for no expiry; otherwise a future Unix timestamp.
}

// ShareTarget is the server-internal resolved target for an active share link.
// It carries cache-keying fields (TokenHash, UserID, Link.Rev) and OwnerHandle
// (populated ONLY when Link.ShowHandle is true). It must never be serialized to clients.
type ShareTarget struct {
	Link        ShareLinkView
	TokenHash   [32]byte
	UserID      uint32
	OwnerHandle string
}

// ShareBook is an explicitly allowlisted public book summary for share pages
// and OpenGraph cards. It never contains reviews, private notes, content
// warnings, DNF reasons, progress logs, or user PII.
type ShareBook struct {
	WorkID              uint32       `json:"work_id"`
	EditionID           uint32       `json:"edition_id,omitempty"`
	Title               string       `json:"title"`
	Authors             []string     `json:"authors,omitempty"`
	WorkYear            int16        `json:"work_year,omitempty"`
	CoverSHA256         [32]byte     `json:"-"`
	FallbackCoverSHA256 [32]byte     `json:"-"`
	Format              model.Format `json:"format,omitempty"`
	Rating              model.Rating `json:"rating,omitempty"`
	Pages               uint64       `json:"pages,omitempty"`
	AudioMinutes        uint64       `json:"audio_minutes,omitempty"`
	EndedDate           model.Date   `json:"ended_date,omitempty"`
	FavoriteRank        uint8        `json:"favorite_rank,omitempty"`
}

// ShareCenturyStat is an explicitly allowlisted publication-century breakdown.
type ShareCenturyStat struct {
	Century int    `json:"century"`
	Label   string `json:"label"`
	Count   uint32 `json:"count"`
}

// ShareProjection is an explicitly allowlisted public projection rendered for
// /s/{token} and /s/{token}/card.jpg. It never serializes JournalView or
// UserBookText and never exposes reviews, private notes, content warnings,
// DNF reasons, progress logs, email addresses, or token hashes.
type ShareProjection struct {
	Kind          model.ShareKind    `json:"kind"`
	Year          uint16             `json:"year,omitempty"`
	Month         uint8              `json:"month,omitempty"`
	Title         string             `json:"title,omitempty"`
	OwnerHandle   string             `json:"owner_handle,omitempty"`
	BooksFinished uint32             `json:"books_finished,omitempty"`
	Pages         uint64             `json:"pages,omitempty"`
	AudioMinutes  uint64             `json:"audio_minutes,omitempty"`
	AverageRating float64            `json:"average_rating,omitempty"`
	RatedCount    uint32             `json:"rated_count,omitempty"`
	PubCenturies  []ShareCenturyStat `json:"pub_centuries,omitempty"`
	TotalBooks    int                `json:"total_books"`
	Books         []ShareBook        `json:"books"`
	CardBooks     []ShareBook        `json:"card_books"`
}

func generateShareToken() (string, [32]byte, error) {
	var raw [shareTokenBytes]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", [32]byte{}, err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), sha256.Sum256(raw[:]), nil
}

// DecodeShareToken strictly validates a 22-character unpadded base64url share
// capability (canonical encoding of 16 bytes) and returns its SHA-256 digest.
func DecodeShareToken(rawToken string) ([32]byte, bool) {
	if len(rawToken) != shareTokenEncodedLen {
		return [32]byte{}, false
	}
	dec, err := base64.RawURLEncoding.Strict().DecodeString(rawToken)
	if err != nil || len(dec) != shareTokenBytes {
		return [32]byte{}, false
	}
	if base64.RawURLEncoding.EncodeToString(dec) != rawToken {
		return [32]byte{}, false
	}
	var raw [shareTokenBytes]byte
	copy(raw[:], dec)
	return sha256.Sum256(raw[:]), true
}

func shareLinkView(l model.ShareLink) ShareLinkView {
	return ShareLinkView{
		ID:         l.ID,
		Kind:       l.Kind,
		Year:       l.Year,
		Month:      l.Month,
		Title:      l.Title,
		ShowHandle: l.ShowHandle,
		CreatedAt:  l.CreatedAt,
		ExpiresAt:  l.ExpiresAt,
		Rev:        l.Rev,
	}
}

func validateShareKindParams(kind model.ShareKind, year uint16, month uint8) error {
	if !kind.Valid() {
		return ErrInvalid
	}
	switch kind {
	case model.ShareKindWrapYear:
		if year == 0 || year > 9999 || month != 0 {
			return ErrInvalid
		}
	case model.ShareKindWrapMonth:
		if year == 0 || year > 9999 || month < 1 || month > 12 {
			return ErrInvalid
		}
	case model.ShareKindFavorites:
		if year != 0 || month != 0 {
			return ErrInvalid
		}
	}
	return nil
}

// CreateShareLink creates a new share link for a live owner and returns its
// sanitized metadata view plus the one-time raw capability token.
func (s *Service) CreateShareLink(userID uint32, in CreateShareLinkInput) (ShareLinkView, string, error) {
	if err := validateShareKindParams(in.Kind, in.Year, in.Month); err != nil {
		return ShareLinkView{}, "", err
	}
	title := strings.TrimSpace(in.Title)
	if len(title) > model.MaxShareTitleBytes || strings.ContainsAny(title, "\x00\r\n") {
		return ShareLinkView{}, "", ErrInvalid
	}
	if in.ExpiresAt < 0 {
		return ShareLinkView{}, "", ErrInvalid
	}
	rawToken, tokenHash, err := generateShareToken()
	if err != nil {
		return ShareLinkView{}, "", err
	}
	defer s.lockUser(userID)()
	if _, err := s.user(userID); err != nil {
		return ShareLinkView{}, "", err
	}
	now := s.now().Unix()
	if in.ExpiresAt != 0 && in.ExpiresAt <= now {
		return ShareLinkView{}, "", ErrInvalid
	}
	created, err := s.st.PutShareLink(model.ShareLink{
		UserID:     userID,
		TokenHash:  tokenHash,
		Kind:       in.Kind,
		Year:       in.Year,
		Month:      in.Month,
		Title:      title,
		ShowHandle: in.ShowHandle,
		CreatedAt:  now,
		ExpiresAt:  in.ExpiresAt,
		Rev:        1,
	}, now)
	if err != nil {
		return ShareLinkView{}, "", err
	}
	return shareLinkView(created), rawToken, nil
}

// RegenerateShareLink atomically rotates the capability token for an existing
// share link owned by userID and increments its revision.
func (s *Service) RegenerateShareLink(userID, id uint32) (ShareLinkView, string, error) {
	if id == 0 {
		return ShareLinkView{}, "", ErrInvalid
	}
	rawToken, newHash, err := generateShareToken()
	if err != nil {
		return ShareLinkView{}, "", err
	}
	defer s.lockUser(userID)()
	if _, err := s.user(userID); err != nil {
		return ShareLinkView{}, "", err
	}
	updated, err := s.st.RegenerateShareLink(userID, id, newHash, s.now().Unix())
	if err != nil {
		return ShareLinkView{}, "", err
	}
	return shareLinkView(updated), rawToken, nil
}

// RevokeShareLink deletes a single share link owned by userID.
// Rejects id == 0 so management callers can never trigger bulk deletion.
func (s *Service) RevokeShareLink(userID, id uint32) error {
	if id == 0 {
		return ErrInvalid
	}
	defer s.lockUser(userID)()
	if _, err := s.user(userID); err != nil {
		return err
	}
	return s.st.DeleteShareLink(userID, id)
}

// ListShareLinks returns active share link metadata for a live user, omitting TokenHash.
func (s *Service) ListShareLinks(userID uint32) ([]ShareLinkView, error) {
	if _, err := s.user(userID); err != nil {
		return nil, err
	}
	links := s.st.ListShareLinks(userID, s.now().Unix())
	out := make([]ShareLinkView, 0, len(links))
	for _, l := range links {
		out = append(out, shareLinkView(l))
	}
	return out, nil
}

// ResolveShareLink validates rawToken, looks up the active share link, and verifies
// the owner is live without hydrating any per-user PZU1 library slot.
// Invalid, malformed, expired, revoked, or erased-owner tokens all return (zero, false).
func (s *Service) ResolveShareLink(rawToken string) (ShareTarget, bool) {
	hash, ok := DecodeShareToken(rawToken)
	if !ok {
		return ShareTarget{}, false
	}
	link, ok := s.st.LookupShareLink(hash, s.now().Unix())
	if !ok {
		return ShareTarget{}, false
	}
	u, err := s.user(link.UserID)
	if err != nil {
		return ShareTarget{}, false
	}
	ownerHandle := ""
	if link.ShowHandle {
		ownerHandle = u.Handle
	}
	return ShareTarget{
		Link:        shareLinkView(link),
		TokenHash:   link.TokenHash,
		UserID:      link.UserID,
		OwnerHandle: ownerHandle,
	}, true
}

// BuildShareProjection builds an allowlisted public projection for t, capturing
// libraryVersion and all user-library data in a single ViewLibrary call before
// reading catalog metadata in ViewCatalog.
//
// Security invariant: public/anonymous share projections MUST remain strictly
// global-only (OwnerUserID == 0). Private user-local works are excluded from
// totals, book lists, ratings, centuries, and card covers; books/reads on a
// global work referencing a private user-local edition fall back to the work's
// global ReferenceEdition and never expose private edition IDs or covers.
func (s *Service) BuildShareProjection(t ShareTarget) (ShareProjection, uint64, error) {
	if t.UserID == 0 {
		return ShareProjection{}, 0, ErrInvalid
	}
	if err := validateShareKindParams(t.Link.Kind, t.Link.Year, t.Link.Month); err != nil {
		return ShareProjection{}, 0, err
	}
	u, err := s.user(t.UserID)
	if err != nil {
		return ShareProjection{}, 0, err
	}
	ownerHandle := ""
	if t.Link.ShowHandle {
		ownerHandle = u.Handle
	}
	switch t.Link.Kind {
	case model.ShareKindWrapYear, model.ShareKindWrapMonth:
		return s.buildWrapShareProjection(t.UserID, t.Link, ownerHandle)
	case model.ShareKindFavorites:
		return s.buildFavoritesShareProjection(t.UserID, t.Link, ownerHandle)
	default:
		return ShareProjection{}, 0, ErrInvalid
	}
}

// globalShareEdition resolves editionID strictly against global L1 catalog
// records (OwnerUserID == 0). If editionID is 0 or points to a user-local
// private edition, it falls back to the work's global ReferenceEdition (never
// leaking private editions or pending covers into public share pages/cards).
func globalShareEdition(cv store.CatalogView, workID, editionID uint32) model.Edition {
	if editionID != 0 {
		if ed, ok := cv.GetEdition(editionID); ok {
			return ed
		}
	}
	if refID := cv.ReferenceEditionID(workID); refID != 0 {
		if refEd, ok := cv.GetEdition(refID); ok {
			return refEd
		}
	}
	return model.Edition{}
}

func (s *Service) buildWrapShareProjection(userID uint32, link ShareLinkView, ownerHandle string) (ShareProjection, uint64, error) {
	var libraryVersion uint64
	var books []journalBookSnap
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		libraryVersion = v.Version()
		v.Books(func(b model.UserBook) bool {
			if !isLiveBook(b) {
				return true
			}
			snap := journalBookSnap{book: b}
			v.ReadThroughs(b.ID, func(r model.ReadThrough) bool {
				rs := journalReadSnap{read: r}
				v.ProgressLogs(r.ID, func(p model.ProgressLog) bool {
					if p.Unit == model.UnitAnnotation {
						return true
					}
					rs.logs = append(rs.logs, p)
					return true
				})
				snap.reads = append(snap.reads, rs)
				return true
			})
			books = append(books, snap)
			return true
		})
		return nil
	})
	if err != nil {
		return ShareProjection{}, 0, err
	}

	var start, end time.Time
	if link.Kind == model.ShareKindWrapYear {
		start = time.Date(int(link.Year), time.January, 1, 0, 0, 0, 0, time.UTC)
		end = start.AddDate(1, 0, 0)
	} else {
		start = time.Date(int(link.Year), time.Month(link.Month), 1, 0, 0, 0, 0, time.UTC)
		end = start.AddDate(0, 1, 0)
	}
	inPeriod := func(at time.Time) bool {
		return !at.Before(start) && at.Before(end)
	}

	type finishedEntry struct {
		book          ShareBook
		readThroughID uint32
		favorite      bool
	}
	var totals readingActivity
	var finishedEntries []finishedEntry
	seenBook := make(map[uint32]bool)
	centuryCounts := make(map[int]ShareCenturyStat)
	var ratingSum uint64
	var ratedCount uint32

	// Strict lock discipline: ViewLibrary has already exited before ViewCatalog.
	// Public share invariant: read strictly global L1 works/editions (OwnerUserID == 0).
	s.st.ViewCatalog(func(cv store.CatalogView) {
		for _, entry := range books {
			work, ok := cv.GetWork(entry.book.WorkID)
			if !ok {
				continue
			}
			defaultEd := globalShareEdition(cv, work.ID, entry.book.EditionID)
			ubGlobal := entry.book
			ubGlobal.EditionID = defaultEd.ID
			for i := range entry.reads {
				rs := &entry.reads[i]
				ed := defaultEd
				var rtEdFormat model.Format
				if rs.read.EditionID != 0 {
					ed = globalShareEdition(cv, work.ID, rs.read.EditionID)
					rtEdFormat = ed.Format
				}
				rtGlobal := rs.read
				rtGlobal.EditionID = ed.ID
				readFormat := EffectiveReadFormat(ubGlobal, defaultEd.Format, rtGlobal, rtEdFormat)
				pages, seconds := readingSize(work, ed)
				sortModelLogs(rs.logs)
				var prevPages, prevSeconds float64
				hasProgress := false
				for _, p := range rs.logs {
					if p.Unit == model.UnitAnnotation {
						continue
					}
					hasProgress = true
					at := time.Unix(p.LoggedAt, 0).UTC()
					_, pageAmount, audioAmount := progressAmounts(p, pages, seconds)
					if inPeriod(at) {
						totals.add(false, max(0, pageAmount-prevPages), max(0, audioAmount-prevSeconds))
					}
					prevPages, prevSeconds = pageAmount, audioAmount
				}
				if rs.read.EndedDate == 0 {
					continue
				}
				ended := dateTime(rs.read.EndedDate)
				if !inPeriod(ended) {
					continue
				}
				finished := rs.read.Outcome == model.OutcomeFinished
				var pageAmount, audioAmount float64
				if !hasProgress && rs.read.Outcome != model.OutcomeInProgress {
					pageAmount, audioAmount = readCompletionAmounts(rs.read, pages, seconds)
				}
				totals.add(finished, pageAmount, audioAmount)
				if !finished {
					continue
				}
				primaryCover, fallbackCover := shareCoverPair(cv, work.ID, ed)
				sb := ShareBook{
					WorkID:              work.ID,
					EditionID:           ed.ID,
					Title:               displayTitleFromCatalog(cv, work, ed),
					Authors:             slices.Clone(work.Authors),
					WorkYear:            work.Year,
					CoverSHA256:         primaryCover,
					FallbackCoverSHA256: fallbackCover,
					Format:              readFormat,
					Rating:              entry.book.Rating,
					Pages:               uint64(pages),
					AudioMinutes:        whole(float64(seconds) / 60),
					EndedDate:           rs.read.EndedDate,
					FavoriteRank:        entry.book.FavoriteRank,
				}
				finishedEntries = append(finishedEntries, finishedEntry{
					book:          sb,
					readThroughID: rs.read.ID,
					favorite:      entry.book.Favorite,
				})
				if !seenBook[entry.book.ID] {
					seenBook[entry.book.ID] = true
					if rating := entry.book.Rating; rating != 0 {
						ratedCount++
						ratingSum += uint64(rating)
					}
					if c, label, ok := pubCentury(work.Year); ok {
						cs := centuryCounts[c]
						cs.Century, cs.Label = c, label
						cs.Count++
						centuryCounts[c] = cs
					}
				}
			}
		}
	})

	// Deterministic chronological order for HTML book list.
	slices.SortFunc(finishedEntries, func(a, b finishedEntry) int {
		if c := cmp.Compare(a.book.EndedDate, b.book.EndedDate); c != 0 {
			return c
		}
		return cmp.Compare(a.readThroughID, b.readThroughID)
	})

	htmlCount := min(MaxShareWrapBooks, len(finishedEntries))
	htmlBooks := make([]ShareBook, htmlCount)
	for i := range htmlCount {
		htmlBooks[i] = finishedEntries[i].book
	}

	// Select up to 4 top distinct-work books for the OG card, preferring cached covers,
	// higher ratings, pinned favorites, then most recent finish date.
	ranked := slices.Clone(finishedEntries)
	slices.SortFunc(ranked, func(a, b finishedEntry) int {
		aCover := a.book.CoverSHA256 != [32]byte{}
		bCover := b.book.CoverSHA256 != [32]byte{}
		if aCover != bCover {
			if aCover {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.book.Rating, a.book.Rating); c != 0 {
			return c
		}
		aRank := a.book.FavoriteRank
		bRank := b.book.FavoriteRank
		if (aRank > 0) != (bRank > 0) {
			if aRank > 0 {
				return -1
			}
			return 1
		}
		if aRank != bRank {
			return cmp.Compare(aRank, bRank)
		}
		if a.favorite != b.favorite {
			if a.favorite {
				return -1
			}
			return 1
		}
		if c := cmp.Compare(b.book.EndedDate, a.book.EndedDate); c != 0 {
			return c
		}
		if c := cmp.Compare(a.book.WorkID, b.book.WorkID); c != 0 {
			return c
		}
		return cmp.Compare(a.readThroughID, b.readThroughID)
	})
	cardBooks := make([]ShareBook, 0, min(MaxShareCardCoverBooks, len(ranked)))
	seenCardWork := make(map[uint32]bool, MaxShareCardCoverBooks)
	for _, e := range ranked {
		if seenCardWork[e.book.WorkID] {
			continue
		}
		seenCardWork[e.book.WorkID] = true
		cardBooks = append(cardBooks, e.book)
		if len(cardBooks) == MaxShareCardCoverBooks {
			break
		}
	}

	var centuries []ShareCenturyStat
	if len(centuryCounts) > 0 {
		centuries = make([]ShareCenturyStat, 0, len(centuryCounts))
		for _, cs := range centuryCounts {
			centuries = append(centuries, cs)
		}
		slices.SortFunc(centuries, func(a, b ShareCenturyStat) int {
			return cmp.Compare(a.Century, b.Century)
		})
	}

	var avgRating float64
	if ratedCount != 0 {
		avgRating = float64(ratingSum) / (4 * float64(ratedCount))
	}

	return ShareProjection{
		Kind:          link.Kind,
		Year:          link.Year,
		Month:         link.Month,
		Title:         link.Title,
		OwnerHandle:   ownerHandle,
		BooksFinished: totals.finished,
		Pages:         whole(totals.pages),
		AudioMinutes:  whole(totals.seconds / 60),
		AverageRating: avgRating,
		RatedCount:    ratedCount,
		PubCenturies:  centuries,
		TotalBooks:    len(finishedEntries),
		Books:         htmlBooks,
		CardBooks:     cardBooks,
	}, libraryVersion, nil
}

func (s *Service) buildFavoritesShareProjection(userID uint32, link ShareLinkView, ownerHandle string) (ShareProjection, uint64, error) {
	var libraryVersion uint64
	var favBooks []model.UserBook
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		libraryVersion = v.Version()
		v.Books(func(b model.UserBook) bool {
			if !isLiveBook(b) {
				return true
			}
			if b.Favorite || (b.FavoriteRank >= 1 && b.FavoriteRank <= model.MaxPinnedFavorites) {
				favBooks = append(favBooks, b)
			}
			return true
		})
		return nil
	})
	if err != nil {
		return ShareProjection{}, 0, err
	}

	// Deterministic ordering: pinned FavoriteRank 1..5 first, then hearted favorites
	// by rating desc, added date desc, work ID asc.
	slices.SortFunc(favBooks, func(a, b model.UserBook) int {
		aRanked := a.FavoriteRank >= 1 && a.FavoriteRank <= model.MaxPinnedFavorites
		bRanked := b.FavoriteRank >= 1 && b.FavoriteRank <= model.MaxPinnedFavorites
		if aRanked != bRanked {
			if aRanked {
				return -1
			}
			return 1
		}
		if aRanked && bRanked {
			if c := cmp.Compare(a.FavoriteRank, b.FavoriteRank); c != 0 {
				return c
			}
		}
		if c := cmp.Compare(b.Rating, a.Rating); c != 0 {
			return c
		}
		if c := cmp.Compare(b.AddedAt, a.AddedAt); c != 0 {
			return c
		}
		return cmp.Compare(a.WorkID, b.WorkID)
	})

	var totalBooks int
	htmlBooks := make([]ShareBook, 0, min(MaxShareFavoriteBooks, len(favBooks)))

	// Strict lock discipline: ViewLibrary has already exited before ViewCatalog.
	// Public share invariant: exclude private user-local works and never expose
	// private editions (fall back to global ReferenceEdition).
	s.st.ViewCatalog(func(cv store.CatalogView) {
		for _, b := range favBooks {
			if !cv.WorkVisibleTo(b.WorkID, 0) {
				continue
			}
			totalBooks++
			if len(htmlBooks) >= MaxShareFavoriteBooks {
				continue
			}
			work, ok := cv.GetWork(b.WorkID)
			if !ok {
				continue
			}
			ed := globalShareEdition(cv, work.ID, b.EditionID)
			pages, seconds := readingSize(work, ed)
			primaryCover, fallbackCover := shareCoverPair(cv, work.ID, ed)
			htmlBooks = append(htmlBooks, ShareBook{
				WorkID:              work.ID,
				EditionID:           ed.ID,
				Title:               displayTitleFromCatalog(cv, work, ed),
				Authors:             slices.Clone(work.Authors),
				WorkYear:            work.Year,
				CoverSHA256:         primaryCover,
				FallbackCoverSHA256: fallbackCover,
				Format:              EffectiveBookFormat(b, ed.Format),
				Rating:              b.Rating,
				Pages:               uint64(pages),
				AudioMinutes:        whole(float64(seconds) / 60),
				FavoriteRank:        b.FavoriteRank,
			})
		}
	})

	cardCount := min(MaxShareCardCoverBooks, len(htmlBooks))
	cardBooks := make([]ShareBook, cardCount)
	copy(cardBooks, htmlBooks[:cardCount])

	return ShareProjection{
		Kind:        link.Kind,
		Title:       link.Title,
		OwnerHandle: ownerHandle,
		TotalBooks:  totalBooks,
		Books:       htmlBooks,
		CardBooks:   cardBooks,
	}, libraryVersion, nil
}
