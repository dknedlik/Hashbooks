package service

import (
	"encoding/binary"
	"fmt"

	"hashbooks/internal/model"
	"hashbooks/internal/store"
)

// BulkEditAction identifies the mutation applied by BulkEditBooks.
type BulkEditAction string

const (
	BulkActionSetStatus         BulkEditAction = "set_status"
	BulkActionAddShelf          BulkEditAction = "add_shelf"
	BulkActionRemoveShelf       BulkEditAction = "remove_shelf"
	BulkActionSetFavorite       BulkEditAction = "set_favorite"
	BulkActionAddOwnedFormat    BulkEditAction = "add_owned_format"
	BulkActionRemoveOwnedFormat BulkEditAction = "remove_owned_format"
	BulkActionSetOwnedFormats   BulkEditAction = "set_owned_formats"
	BulkActionRemoveBook        BulkEditAction = "remove_book"
	BulkActionRestoreBook       BulkEditAction = "restore_book"
)

// Valid reports whether a is a supported BulkEditAction.
func (a BulkEditAction) Valid() bool {
	switch a {
	case BulkActionSetStatus,
		BulkActionAddShelf,
		BulkActionRemoveShelf,
		BulkActionSetFavorite,
		BulkActionAddOwnedFormat,
		BulkActionRemoveOwnedFormat,
		BulkActionSetOwnedFormats,
		BulkActionRemoveBook,
		BulkActionRestoreBook:
		return true
	default:
		return false
	}
}

// BulkEditInput specifies a bulk library mutation applied to WorkIDs.
//
// Action-specific requirements:
//   - set_status: Status (required, valid); optional DNFKind (valid only when Status == StatusDNF).
//   - add_shelf: ShelfSlot in 0..63 (must exist in the user's shelves).
//   - remove_shelf: ShelfSlot in 0..63.
//   - set_favorite: Favorite (required; false clears FavoriteRank = 0).
//   - add_owned_format / remove_owned_format: OwnedFormats (required, valid, non-zero).
//   - set_owned_formats: OwnedFormats (required, valid; 0 clears owned formats).
//   - remove_book: live books only; sets DeletedAt = now and clears FavoriteRank = 0.
//   - restore_book: soft-deleted books only; clears DeletedAt = 0 and FavoriteRank = 0.
//
// When SingleBatchOnly is true, BulkEditBooks fails fast with ErrInvalid and
// zero mutations if eligible updates would require more than one opBatch chunk
// (> store.ImportBatchMaxOps sub-ops or > store.ImportBatchMaxPayload bytes).
type BulkEditInput struct {
	WorkIDs         []uint32
	Action          BulkEditAction
	Status          *model.Status
	DNFKind         model.DNFKind
	ShelfSlot       int
	Favorite        *bool
	OwnedFormats    *model.OwnedFormats
	SingleBatchOnly bool
}

// BulkEditRejection records a work ID skipped during pre-commit eligibility
// validation in BulkEditBooks.
type BulkEditRejection struct {
	WorkID uint32 `json:"work_id"`
	Reason string `json:"reason"`
	Err    error  `json:"-"`
}

// BulkEditResult reports the exact commit outcome of BulkEditBooks.
// If a chunk commit fails mid-way, Batches and CommittedIDs reflect already
// persisted chunks while UnattemptedIDs lists the failed chunk's and all
// remaining chunks' eligible work IDs.
type BulkEditResult struct {
	Batches        int                 `json:"batches"`
	CommittedIDs   []uint32            `json:"committed_ids"`
	Rejected       []BulkEditRejection `json:"rejected,omitempty"`
	UnattemptedIDs []uint32            `json:"unattempted_ids,omitempty"`
}

type bulkBookGroup struct {
	workID uint32
	book   model.UserBook
	read   *model.ReadThrough
}

func (g bulkBookGroup) opCount() int {
	if g.read != nil {
		return 2
	}
	return 1
}

func estimateBulkGroupWALBytes(g bulkBookGroup) uint64 {
	ib := store.ImportBookCommit{Book: &g.book}
	if g.read != nil {
		ib.Reads = []model.ReadThrough{*g.read}
	}
	return store.EstimateImportBatchWALBytes(store.ImportBatchCommit{
		Books: []store.ImportBookCommit{ib},
	}) - uint64(binary.MaxVarintLen64)
}

func validateBulkEditInput(in BulkEditInput) error {
	if len(in.WorkIDs) == 0 || !in.Action.Valid() {
		return ErrInvalid
	}
	switch in.Action {
	case BulkActionSetStatus:
		if in.Status == nil || !in.Status.Valid() || !in.DNFKind.Valid() {
			return ErrInvalid
		}
		if *in.Status != model.StatusDNF && in.DNFKind != model.DNFUnspecified {
			return ErrInvalid
		}
	case BulkActionAddShelf, BulkActionRemoveShelf:
		if in.ShelfSlot < 0 || in.ShelfSlot >= 64 {
			return ErrInvalid
		}
	case BulkActionSetFavorite:
		if in.Favorite == nil {
			return ErrInvalid
		}
	case BulkActionAddOwnedFormat, BulkActionRemoveOwnedFormat:
		if in.OwnedFormats == nil || !in.OwnedFormats.Valid() || *in.OwnedFormats == 0 {
			return ErrInvalid
		}
	case BulkActionSetOwnedFormats:
		if in.OwnedFormats == nil || !in.OwnedFormats.Valid() {
			return ErrInvalid
		}
	case BulkActionRemoveBook, BulkActionRestoreBook:
	}
	return nil
}

// BulkEditBooks applies in.Action to the deduplicated in.WorkIDs in userID's
// library, packing indivisible per-book sub-op groups into atomic
// store.CommitUserBookBundle chunks respecting store.ImportBatchMaxOps (256)
// and store.ImportBatchMaxPayload (16 MiB).
func (s *Service) BulkEditBooks(userID uint32, in BulkEditInput) (BulkEditResult, error) {
	if err := validateBulkEditInput(in); err != nil {
		return BulkEditResult{}, err
	}

	seen := make(map[uint32]struct{}, len(in.WorkIDs))
	workIDs := make([]uint32, 0, len(in.WorkIDs))
	for _, wid := range in.WorkIDs {
		if _, dup := seen[wid]; dup {
			continue
		}
		seen[wid] = struct{}{}
		workIDs = append(workIDs, wid)
	}

	defer s.lockUser(userID)()

	type bulkBookSnap struct {
		workID uint32
		found  bool
		book   model.UserBook
		active model.ReadThrough
	}
	snaps := make([]bulkBookSnap, len(workIDs))
	err := s.st.ViewLibrary(userID, func(v store.LibraryView) error {
		if in.Action == BulkActionAddShelf {
			if shelfMask(v.Shelves())&(uint64(1)<<in.ShelfSlot) == 0 {
				return ErrInvalid
			}
		}
		for i, wid := range workIDs {
			snaps[i].workID = wid
			if wid == 0 {
				continue
			}
			b, ok := v.GetBook(wid)
			if !ok || b.ID == 0 {
				continue
			}
			snaps[i].found = true
			snaps[i].book = b
			if in.Action == BulkActionSetStatus && isLiveBook(b) {
				v.ReadThroughs(b.ID, func(r model.ReadThrough) bool {
					if r.Outcome == model.OutcomeInProgress {
						snaps[i].active = r
					}
					return true
				})
			}
		}
		return nil
	})
	if err != nil {
		return BulkEditResult{}, err
	}

	nowUnix := s.now().Unix()
	groups := make([]bulkBookGroup, 0, len(snaps))
	var rejected []BulkEditRejection

	for _, snap := range snaps {
		wid := snap.workID
		if !snap.found {
			rejected = append(rejected, BulkEditRejection{
				WorkID: wid,
				Reason: "book not found",
				Err:    ErrNotFound,
			})
			continue
		}
		b := snap.book
		if in.Action == BulkActionRestoreBook {
			if isLiveBook(b) {
				rejected = append(rejected, BulkEditRejection{
					WorkID: wid,
					Reason: "book is not removed",
					Err:    ErrNotFound,
				})
				continue
			}
		} else if !isLiveBook(b) {
			rejected = append(rejected, BulkEditRejection{
				WorkID: wid,
				Reason: "book not found",
				Err:    ErrNotFound,
			})
			continue
		}

		g := bulkBookGroup{workID: wid}
		switch in.Action {
		case BulkActionSetStatus:
			target := *in.Status
			switch target {
			case model.StatusPaused, model.StatusTBR:
				b.Status = target
				b.UpdatedAt = nowUnix
				g.book = b
			case model.StatusReading, model.StatusFinished, model.StatusDNF:
				isTerminal := target == model.StatusFinished || target == model.StatusDNF
				if isTerminal && b.Status == target && snap.active.ID == 0 {
					// Preserve Phase 1 idempotent terminal status rule: repeating
					// Finished/DNF on an already Finished/DNF book with no active
					// in-progress read-through does not create a duplicate ReadThrough.
					b.UpdatedAt = nowUnix
					g.book = b
					break
				}
				read := snap.active
				if target == model.StatusDNF {
					read.DNFKind = in.DNFKind
				}
				var readChanged bool
				var prepErr error
				b, read, readChanged, prepErr = s.prepareReading(b, read, target, 0, 0, 0)
				if prepErr != nil {
					rejected = append(rejected, BulkEditRejection{
						WorkID: wid,
						Reason: fmt.Sprintf("cannot transition status: %v", prepErr),
						Err:    prepErr,
					})
					continue
				}
				b.UpdatedAt = nowUnix
				g.book = b
				if readChanged || read != snap.active || read.ID == 0 {
					r := read
					g.read = &r
				}
			}
		case BulkActionAddShelf:
			b.Shelves |= uint64(1) << in.ShelfSlot
			b.UpdatedAt = nowUnix
			g.book = b
		case BulkActionRemoveShelf:
			b.Shelves &^= uint64(1) << in.ShelfSlot
			b.UpdatedAt = nowUnix
			g.book = b
		case BulkActionSetFavorite:
			b.Favorite = *in.Favorite
			if !b.Favorite {
				b.FavoriteRank = 0
			}
			b.UpdatedAt = nowUnix
			g.book = b
		case BulkActionAddOwnedFormat:
			b.OwnedFormats |= *in.OwnedFormats
			b.UpdatedAt = nowUnix
			g.book = b
		case BulkActionRemoveOwnedFormat:
			b.OwnedFormats &^= *in.OwnedFormats
			b.UpdatedAt = nowUnix
			g.book = b
		case BulkActionSetOwnedFormats:
			b.OwnedFormats = *in.OwnedFormats
			b.UpdatedAt = nowUnix
			g.book = b
		case BulkActionRemoveBook:
			b.DeletedAt = nowUnix
			b.FavoriteRank = 0
			b.UpdatedAt = nowUnix
			g.book = b
		case BulkActionRestoreBook:
			b.DeletedAt = 0
			b.FavoriteRank = 0
			b.UpdatedAt = nowUnix
			g.book = b
		}

		if err := g.book.Validate(); err != nil {
			rejected = append(rejected, BulkEditRejection{
				WorkID: wid,
				Reason: fmt.Sprintf("invalid book state: %v", err),
				Err:    ErrInvalid,
			})
			continue
		}
		if g.read != nil {
			if err := g.read.Validate(); err != nil {
				rejected = append(rejected, BulkEditRejection{
					WorkID: wid,
					Reason: fmt.Sprintf("invalid read-through state: %v", err),
					Err:    ErrInvalid,
				})
				continue
			}
		}
		groups = append(groups, g)
	}

	type bulkChunk struct {
		groups []bulkBookGroup
		ops    int
		bytes  uint64
	}
	var chunks []bulkChunk
	for _, g := range groups {
		gOps := g.opCount()
		gBytes := estimateBulkGroupWALBytes(g)
		if gOps > store.ImportBatchMaxOps || uint64(binary.MaxVarintLen64)+gBytes > store.ImportBatchMaxPayload {
			rejected = append(rejected, BulkEditRejection{
				WorkID: g.workID,
				Reason: "book update exceeds single-batch limit",
				Err:    ErrInvalid,
			})
			continue
		}
		if len(chunks) == 0 ||
			chunks[len(chunks)-1].ops+gOps > store.ImportBatchMaxOps ||
			chunks[len(chunks)-1].bytes+gBytes > store.ImportBatchMaxPayload {
			chunks = append(chunks, bulkChunk{
				groups: []bulkBookGroup{g},
				ops:    gOps,
				bytes:  uint64(binary.MaxVarintLen64) + gBytes,
			})
			continue
		}
		cur := &chunks[len(chunks)-1]
		cur.groups = append(cur.groups, g)
		cur.ops += gOps
		cur.bytes += gBytes
	}

	res := BulkEditResult{
		CommittedIDs: make([]uint32, 0, len(groups)),
		Rejected:     rejected,
	}
	if len(chunks) == 0 {
		return res, nil
	}
	if in.SingleBatchOnly && len(chunks) > 1 {
		unattempted := make([]uint32, 0, len(groups))
		for _, ch := range chunks {
			for _, g := range ch.groups {
				unattempted = append(unattempted, g.workID)
			}
		}
		res.UnattemptedIDs = unattempted
		return res, ErrInvalid
	}

	for ci, ch := range chunks {
		bundle := store.UserBookBundle{
			Books: make([]model.UserBook, 0, len(ch.groups)),
		}
		for _, g := range ch.groups {
			bundle.Books = append(bundle.Books, g.book)
			if g.read != nil {
				bundle.Reads = append(bundle.Reads, *g.read)
			}
		}
		if _, err := s.st.CommitUserBookBundle(userID, bundle); err != nil {
			for _, rem := range chunks[ci:] {
				for _, g := range rem.groups {
					res.UnattemptedIDs = append(res.UnattemptedIDs, g.workID)
				}
			}
			return res, err
		}
		res.Batches++
		for _, g := range ch.groups {
			res.CommittedIDs = append(res.CommittedIDs, g.workID)
		}
	}
	return res, nil
}
