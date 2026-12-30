package store

import (
	"encoding/binary"
	"fmt"
	"math"
	"math/bits"
	"strings"

	"hashbooks/internal/model"
)

const (
	opWork byte = 1 + iota
	opEdition
	opUser
	opBook
	opRead
	opLog
	recCounts // Reserved for snapshot counts.
	opWorkMeta
	opClassification
	opUpdateUser
	opAuthIdentity
	opSessionPut
	opSessionDelete
	opDeleteUserSessions
	opAccessToken
	opRevokeAccessToken
	opUserBookText
	opReadThroughReason
	opProgressNote
	opUserShelf
	opDeleteUserShelf
	opImportJob
	opImportRow
	opSmartShelf
	opDeleteSmartShelf
	opSmartShelfSeq

	// Snapshot-only v2 manifest records (never valid in WAL or v1 snapshots).
	recGlobalSeq
	recUserGen

	// WAL-only atomic user-library batch record (never valid in snapshots or PZU1).
	opBatch

	// Phase 4 account, share-link, and erasure opcodes (30..34).
	opDeleteAuthIdentity // 30: WAL-only
	opScrubAccessToken   // 31: WAL-only
	opShareLink          // 32: WAL + PZS1 v2 snapshot manifest (NOT PZU1)
	opDeleteShareLink    // 33: WAL-only
	opEraseUser          // 34: WAL-only single atomic erasure frame

	// Discovery/taxonomy extensions (35+).
	opReadThroughTranslator // 35: WAL + PZU1 section 11 (sparse per-read translator)

	// Stage 4 immutable catalog lookup tables (36..38): PZS1 v2 snapshot-only.
	opISBNAliasChunk  // 36: PZS1 v2 snapshot-only (chunked delta-encoded ISBN-13 -> WorkID)
	opTitleAliasChunk // 37: PZS1 v2 snapshot-only (chunked normalized title/author -> WorkID + kind)
	opKeyOverride     // 38: PZS1 v2 snapshot-only (TLV KeyOverride record)

	// Stage 4 unified offline review queue (39..40) and downgrade-safe private catalog records (41..42).
	opCatalogSubmission       // 39: WAL + PZS1 v2 snapshot manifest (NOT v1, NOT PZU1, NOT opBatch)
	opCatalogSubmissionStatus // 40: WAL-only status transition (NOT snapshot, NOT PZU1, NOT opBatch)
	opPrivateWork             // 41: WAL + PZS1 v2 snapshot manifest (user-local work or v2 tombstone; NOT v1/PZU1/opBatch)
	opPrivateEdition          // 42: WAL + PZS1 v2 snapshot manifest (user-local edition or v2 tombstone; NOT v1/PZU1/opBatch)

	maxPayload = 16 << 20
	// maxBatchOps bounds the sub-operation count in a single WAL opBatch frame.
	// Compatibility note (H3): readers at this version accept older WALs whose
	// opBatch frames contain <= 8 sub-ops, whereas older readers and salvage
	// utilities built with maxBatchOps == 8 reject opBatch frames with > 8 sub-ops.
	maxBatchOps    = 256
	inlineBatchOps = 8
)

var byteOrder = binary.LittleEndian

type counts [6]uint32

type globalSeqRecord struct {
	maxBookID        uint32
	maxReadID        uint32
	maxLogID         uint32
	maxJobID         uint32
	lastGen          uint64
	erasedBooks      uint64
	erasedReads      uint64
	erasedLogs       uint64
	erasedJobs       uint64
	shareLinkSeq     uint32
	nextSubmissionID uint32
}

type codec struct {
	dst      []byte
	src      []byte
	decoding bool
	bad      bool
}

var _ [35]byte = [opReadThroughTranslator]byte{}
var _ [36]byte = [opISBNAliasChunk]byte{}
var _ [37]byte = [opTitleAliasChunk]byte{}
var _ [38]byte = [opKeyOverride]byte{}
var _ [39]byte = [opCatalogSubmission]byte{}
var _ [40]byte = [opCatalogSubmissionStatus]byte{}
var _ [41]byte = [opPrivateWork]byte{}
var _ [42]byte = [opPrivateEdition]byte{}

func validOp(op byte) bool {
	return (op >= opWork && op <= opSmartShelfSeq && op != recCounts) ||
		op == opBatch ||
		(op >= opDeleteAuthIdentity && op <= opReadThroughTranslator) ||
		(op >= opCatalogSubmission && op <= opPrivateEdition)
}

func validBatchSubOp(op byte) bool {
	switch op {
	case opBook, opRead, opLog,
		opUserBookText, opReadThroughReason, opReadThroughTranslator, opProgressNote,
		opUserShelf, opDeleteUserShelf,
		opSmartShelf, opDeleteSmartShelf, opSmartShelfSeq,
		opImportJob, opImportRow:
		return true
	default:
		return false
	}
}

type rawBatchSubOp struct {
	op      byte
	payload []byte
}

func decodeBatchPayload(payload []byte, dst []rawBatchSubOp) ([]rawBatchSubOp, error) {
	if len(payload) == 0 || len(payload) > maxPayload {
		return nil, ErrCorrupt
	}
	count, n := binary.Uvarint(payload)
	if n <= 0 || count < 1 || count > maxBatchOps {
		return nil, ErrCorrupt
	}
	rest := payload[n:]
	if cap(dst) < int(count) {
		dst = make([]rawBatchSubOp, 0, count)
	} else {
		dst = dst[:0]
	}
	for range count {
		if len(rest) == 0 {
			return nil, ErrCorrupt
		}
		subOp := rest[0]
		if !validBatchSubOp(subOp) {
			return nil, ErrCorrupt
		}
		subPayload, next, ok := lengthValue(rest[1:])
		if !ok || len(subPayload) > maxPayload {
			return nil, ErrCorrupt
		}
		dst = append(dst, rawBatchSubOp{op: subOp, payload: subPayload})
		rest = next
	}
	if len(rest) != 0 {
		return nil, ErrCorrupt
	}
	return dst, nil
}

func validateBatchPayloadTLV(payload []byte) error {
	var subsBuf [inlineBatchOps]rawBatchSubOp
	subs, err := decodeBatchPayload(payload, subsBuf[:0])
	if err != nil {
		return fmt.Errorf("batch framing: %w", err)
	}
	for _, sub := range subs {
		if !validateTLVFraming(sub.payload) {
			return fmt.Errorf("batch sub-record type %d TLV framing", sub.op)
		}
	}
	return nil
}

func decodeBatchSubRecord(op byte, payload []byte) (any, uint32, error) {
	if !validBatchSubOp(op) {
		return nil, 0, ErrCorrupt
	}
	if op == opLog {
		v, seenUser, err := decodeLogRecord(payload)
		if err != nil || !seenUser || v.user == 0 {
			return nil, 0, ErrCorrupt
		}
		return &v, v.user, nil
	}
	var rec any
	switch op {
	case opBook:
		rec = new(model.UserBook)
	case opRead:
		rec = new(model.ReadThrough)
	case opUserBookText:
		rec = new(bookTextRecord)
	case opReadThroughReason:
		rec = new(dnfReasonRecord)
	case opReadThroughTranslator:
		rec = new(readTranslatorRecord)
	case opProgressNote:
		rec = new(progressNoteRecord)
	case opUserShelf, opDeleteUserShelf:
		rec = new(shelfRecord)
	case opSmartShelf:
		rec = new(smartShelfRecord)
	case opDeleteSmartShelf:
		rec = new(smartShelfDelete)
	case opSmartShelfSeq:
		rec = new(smartShelfSeq)
	case opImportJob:
		rec = new(model.ImportJob)
	case opImportRow:
		rec = new(model.ImportRow)
	default:
		return nil, 0, ErrCorrupt
	}
	c := codec{src: payload, decoding: true}
	c.record(rec)
	if c.bad {
		return nil, 0, ErrCorrupt
	}
	u, isLib := recordUser(op, rec, 0)
	if !isLib || u == 0 {
		return nil, 0, ErrCorrupt
	}
	return rec, u, nil
}

func encode(dst []byte, record any) ([]byte, error) {
	c := codec{dst: dst}
	c.record(record)
	if c.bad {
		return dst, fmt.Errorf("%w: unsupported TLV type in %T", ErrInvalid, record)
	}
	return c.dst, nil
}

func encodeOp(dst []byte, op byte, record any) ([]byte, error) {
	c := codec{dst: dst}
	switch op {
	case opPrivateWork:
		v, ok := record.(*model.Work)
		if !ok {
			return dst, fmt.Errorf("%w: opPrivateWork requires *model.Work, got %T", ErrInvalid, record)
		}
		c.privateWorkUnique(v)
	case opPrivateEdition:
		v, ok := record.(*model.Edition)
		if !ok {
			return dst, fmt.Errorf("%w: opPrivateEdition requires *model.Edition, got %T", ErrInvalid, record)
		}
		c.privateEditionUnique(v)
	default:
		c.record(record)
	}
	if c.bad {
		return dst, fmt.Errorf("%w: unsupported TLV type in %T", ErrInvalid, record)
	}
	return c.dst, nil
}

func (c *codec) record(record any) {
	switch v := record.(type) {
	case *model.Work:
		c.work(v)
	case *model.Edition:
		c.edition(v)
	case *model.User:
		c.user(v)
	case *model.AuthIdentity:
		c.fields(&v.Provider, &v.SubjectID, &v.UserID, &v.ProviderEmail, &v.CreatedAt, &v.LastLoginAt)
	case *authIdentityDelete:
		c.fieldsUnique(&v.provider, &v.subject)
	case *model.Session:
		c.fields(&v.TokenHash, &v.UserID, &v.CSRFSecret, &v.CreatedAt, &v.ExpiresAt, &v.LastSeenAt)
	case *sessionDelete:
		c.fields(&v.hash, &v.user)
	case *model.AccessToken:
		c.fields(&v.ID, &v.TokenHash, &v.UserID, &v.Label, (*uint8)(&v.Scopes), &v.CreatedAt, &v.LastUsedAt, &v.RevokedAt)
	case *tokenRevocation:
		c.fields(&v.user, &v.id, &v.at)
	case *tokenScrub:
		c.fieldsUnique(&v.user, &v.id, &v.at)
	case *model.ShareLink:
		c.shareLinkUnique(v)
	case *shareLinkDelete:
		c.fieldsUnique(&v.user, &v.id)
	case *model.CatalogSubmission:
		c.catalogSubmissionUnique(v)
	case *catalogSubmissionStatusUpdate:
		c.catalogSubmissionStatusUnique(v)
	case *userErase:
		c.fieldsUnique(&v.user, &v.at)
	case *bookTextRecord:
		c.fields(&v.user, &v.UserBookID, &v.ReviewText, &v.PrivateNotes, &v.ContentWarningNote, &v.Translator)
		if c.decoding && len(v.Translator) > model.MaxTranslatorBytes {
			c.bad = true
		}
	case *dnfReasonRecord:
		c.fields(&v.user, &v.id, &v.text)
	case *readTranslatorRecord:
		c.fields(&v.user, &v.id, &v.text)
		if c.decoding && len(v.text) > model.MaxTranslatorBytes {
			c.bad = true
		}
	case *progressNoteRecord:
		c.fields(&v.user, &v.id, &v.note.Text, (*uint8)(&v.note.Kind), &v.note.Location, (*uint8)(&v.note.AnchorUnit))
		if c.decoding && v.note.Validate() != nil {
			c.bad = true
		}
	case *shelfRecord:
		c.fields(&v.user, &v.Slot, &v.Name)
	case *smartShelfRecord:
		c.smartShelf(&v.user, &v.shelf, false)
	case *smartShelfDelete:
		c.fields(&v.user, &v.id)
	case *smartShelfSeq:
		c.fields(&v.user, &v.next)
	case *model.ImportJob:
		c.fields(&v.ID, &v.UserID, (*uint8)(&v.Source), (*uint8)(&v.Status), &v.TotalRows, &v.MatchedRows,
			&v.NeedsReviewRows, &v.SkippedRows, &v.ErrorText, &v.CreatedAt, &v.CompletedAt, &v.SkippedLegacyCols)
	case *model.ImportRow:
		c.fields(&v.JobID, &v.RowIndex, &v.UserID, (*uint8)(&v.Status), &v.RawTitle, &v.RawAuthor, &v.RawISBN,
			&v.RawFormat, &v.RawStatus, &v.RawJSON, &v.ResolvedWorkID, &v.ResolvedEditionID)
	case *model.UserBook:
		c.book(v)
	case *model.ReadThrough:
		c.read(v)
	case *logRecord:
		c.logRecord(v)
	case *model.ProgressLog:
		c.log(v)
	case *counts:
		c.counts(v)
	case *globalSeqRecord:
		c.globalSeqUnique(v)
	case *userGenDesc:
		c.fields(&v.userID, &v.gen, &v.includedLSN, &v.byteLen, &v.crc32,
			&v.bookCount, &v.readCount, &v.logCount, &v.jobCount, &v.activeImportCount)
	case *model.WorkMeta:
		c.workMeta(v)
	case *model.Classification:
		c.classification(v)
	case *classificationRecord:
		c.fields(&v.WorkID, &v.Classification)
	case *model.KeyOverride:
		c.keyOverrideUnique(v)
	default:
		c.bad = true
	}
}

// zeroOnlyUint32 is a reserved TLV field marker used on legacy opWork (tag 17)
// and opEdition (tag 20). Encoding emits nothing; decoding rejects any nonzero
// or malformed uint32 varint so crafted legacy payloads cannot carry an owner
// tag and silently replay as global L1 records.
type zeroOnlyUint32 struct{}

// The argument position is the persisted tag (starting at 1). Append new
// fields at the end and reserve removed positions with nil.
// Legacy opWork is strictly global L1 (tags 1..16); tag 17 is reserved for
// OwnerUserID on opPrivateWork (41) and rejected if nonzero on decode.
func (c *codec) work(v *model.Work) {
	if !c.decoding && v.OwnerUserID != 0 {
		c.bad = true
		return
	}
	c.fields(
		&v.ID, &v.Key, &v.Title, &v.Authors, &v.Year,
		nil, nil, nil, nil, // Retired tags 6..9 (Moods, Pace, GenreThemes u64, Focus)
		&v.MedianPages, &v.SeedPopularity,
		(*uint8)(&v.ReadingProfile), (*uint8)(&v.ToneMask), (*uint32)(&v.GenreThemes), &v.MergedOLKeys,
		&v.Flags,
		zeroOnlyUint32{}, // Reserved tag 17 (OwnerUserID): must be absent or 0 on legacy opWork
	)
}

func (c *codec) privateWorkUnique(v *model.Work) {
	c.fieldsUnique(
		&v.ID, &v.Key, &v.Title, &v.Authors, &v.Year,
		nil, nil, nil, nil, // Retired tags 6..9
		&v.MedianPages, &v.SeedPopularity,
		(*uint8)(&v.ReadingProfile), (*uint8)(&v.ToneMask), (*uint32)(&v.GenreThemes), &v.MergedOLKeys,
		&v.Flags,
		&v.OwnerUserID,
	)
}

func uvarintLen(u uint64) uint64 {
	return uint64(max(1, (bits.Len64(u)+6)/7))
}

func tlvUint64Len(u uint64) uint64 {
	if u == 0 {
		return 0
	}
	return 2 + uvarintLen(u)
}

func tlvInt64Len(i int64) uint64 {
	if i == 0 {
		return 0
	}
	ux := uint64(i) << 1
	if i < 0 {
		ux = ^ux
	}
	return 2 + uvarintLen(ux)
}

func tlvStringLen(n uint64) uint64 {
	if n == 0 {
		return 0
	}
	return 1 + uvarintLen(n) + n
}

func tlvStringSliceLen(ss []string) uint64 {
	if ss == nil {
		return 0
	}
	var payload uint64
	for _, s := range ss {
		n := uint64(len(s))
		payload += uvarintLen(n) + n
	}
	return 1 + uvarintLen(payload) + payload
}

// encodedMaterializedWorkSize computes the exact TLV payload size of the complete
// model.Work that snapshot compaction will materialize via s.getWork after w is
// applied (including preserved aliases when updating with w.MergedOLKeys == nil).
func (s *Store) encodedMaterializedWorkSize(w *model.Work, updating bool) uint64 {
	total := tlvUint64Len(uint64(w.ID)) +
		tlvStringLen(uint64(len(w.Key))) +
		tlvStringLen(uint64(len(w.Title))) +
		tlvStringSliceLen(w.Authors) +
		tlvInt64Len(int64(w.Year)) +
		tlvUint64Len(uint64(w.MedianPages)) +
		tlvUint64Len(uint64(w.SeedPopularity)) +
		tlvUint64Len(uint64(w.ReadingProfile)) +
		tlvUint64Len(uint64(w.ToneMask)) +
		tlvUint64Len(uint64(w.GenreThemes)) +
		tlvUint64Len(uint64(w.Flags)) +
		tlvUint64Len(uint64(w.OwnerUserID))
	switch {
	case w.MergedOLKeys != nil:
		if len(w.MergedOLKeys) > 0 {
			total += tlvStringSliceLen(w.MergedOLKeys)
		}
	case updating && s.workAliasHead[w.ID] != 0:
		total += s.encodedWorkAliasListLen(w.ID)
	}
	return total
}

// materializedWorkEncodedSize computes the exact TLV payload size of the complete
// model.Work for existing work id with updated classification fields.
func (s *Store) materializedWorkEncodedSize(id uint32, profile model.ReadingProfile, tone model.ToneMask, genres model.GenreThemeMask) uint64 {
	slot := s.works[id]
	total := tlvUint64Len(uint64(id)) +
		tlvStringLen(uint64(slot.keyLen)) +
		tlvStringLen(uint64(slot.titleLen)) +
		tlvInt64Len(int64(slot.year)) +
		tlvUint64Len(uint64(slot.medianPages)) +
		tlvUint64Len(uint64(slot.popularity)) +
		tlvUint64Len(uint64(profile)) +
		tlvUint64Len(uint64(tone)) +
		tlvUint64Len(uint64(genres)) +
		tlvUint64Len(uint64(slot.modelFlags())) +
		tlvUint64Len(uint64(s.workOwners[id]))
	if slot.hasAuthors() {
		if s.workOwners[id] != 0 {
			if priv := s.privateWorkAuthors[id]; len(priv) > 0 {
				total += tlvStringSliceLen(priv)
			} else {
				total += 1 + uvarintLen(0)
			}
		} else {
			var payload uint64
			for _, aid := range s.authorIDs(slot) {
				n := uint64(s.authors[aid].len)
				payload += uvarintLen(n) + n
			}
			total += 1 + uvarintLen(payload) + payload
		}
	}
	if s.workAliasHead[id] != 0 {
		total += s.encodedWorkAliasListLen(id)
	}
	return total
}

func (s *Store) encodedWorkAliasListLen(workID uint32) uint64 {
	var payload uint64
	for aid := s.workAliasHead[workID]; aid != 0; aid = s.mergedAliasNext[aid] {
		n := uint64(s.mergedAliases[aid].keyLen)
		payload += uvarintLen(n) + n
	}
	return 1 + uvarintLen(payload) + payload
}

// Legacy opEdition is strictly global L1 (tags 1..19); tag 20 is reserved for
// OwnerUserID on opPrivateEdition (42) and rejected if nonzero on decode.
func (c *codec) edition(v *model.Edition) {
	if !c.decoding && v.OwnerUserID != 0 {
		c.bad = true
		return
	}
	c.fields(&v.ID, &v.WorkID, (*uint8)(&v.Format), &v.ISBN13, &v.PageCount, &v.AudioSeconds,
		&v.Title, &v.ISBN10, &v.ASIN, &v.OpenLibraryKey, &v.GoodreadsID,
		&v.Publisher, &v.PublishYear, &v.Language, &v.CoverSHA256, &v.OpenLibraryCoverID, &v.Contributors,
		(*uint8)(&v.Abridged), &v.Flags,
		zeroOnlyUint32{}, // Reserved tag 20 (OwnerUserID): must be absent or 0 on legacy opEdition
	)
}

func (c *codec) privateEditionUnique(v *model.Edition) {
	c.fieldsUnique(&v.ID, &v.WorkID, (*uint8)(&v.Format), &v.ISBN13, &v.PageCount, &v.AudioSeconds,
		&v.Title, &v.ISBN10, &v.ASIN, &v.OpenLibraryKey, &v.GoodreadsID,
		&v.Publisher, &v.PublishYear, &v.Language, &v.CoverSHA256, &v.OpenLibraryCoverID, &v.Contributors,
		(*uint8)(&v.Abridged), &v.Flags, &v.OwnerUserID)
}

func (c *codec) user(v *model.User) {
	c.fields(&v.ID, &v.Key, &v.Handle, &v.DisplayName, &v.Email, &v.EmailVerified,
		&v.PasswordHash, &v.TOTPSecretEnc, &v.YearlyGoals, &v.CreatedAt,
		&v.Erased, &v.ErasedAt)
}

func (c *codec) userUnique(v *model.User) {
	c.fieldsUnique(&v.ID, &v.Key, &v.Handle, &v.DisplayName, &v.Email, &v.EmailVerified,
		&v.PasswordHash, &v.TOTPSecretEnc, &v.YearlyGoals, &v.CreatedAt,
		&v.Erased, &v.ErasedAt)
}

func (c *codec) shareLinkUnique(v *model.ShareLink) {
	c.fieldsUnique(&v.ID, &v.TokenHash, &v.UserID, (*uint8)(&v.Kind), &v.Year, &v.Month,
		&v.Title, &v.ShowHandle, &v.CreatedAt, &v.ExpiresAt, &v.Rev)
}

func (c *codec) catalogSubmissionUnique(v *model.CatalogSubmission) {
	c.fieldsUnique(
		&v.ID,
		&v.UserID,
		(*uint8)(&v.Kind),
		(*uint8)(&v.Status),
		(*uint8)(&v.Category),
		&v.WorkID,
		&v.EditionID,
		&v.PayloadJSON,
		&v.PendingCoverSHA256,
		&v.CreatedAt,
		&v.UpdatedAt,
	)
}

func (c *codec) catalogSubmissionStatusUnique(v *catalogSubmissionStatusUpdate) {
	c.fieldsUnique(&v.id, (*uint8)(&v.status), &v.updatedAt)
}

func (c *codec) book(v *model.UserBook) {
	c.fields(
		&v.ID, &v.UserID, &v.WorkID, &v.EditionID, (*uint8)(&v.Status), (*uint8)(&v.Rating),
		nil, nil, nil, nil, // Retired tags 7..10 (MoodsOverridden, MoodOverrides, PaceOverridden, PaceOverride)
		&v.AddedAt, &v.UpdatedAt, &v.Shelves, (*uint8)(&v.OwnedFormats),
		nil, nil, nil, // Retired tags 15..17 (FocusOverridden, FocusOverride, CharTraits)
		&v.ReviewHasSpoilers, &v.Favorite, &v.DeletedAt, &v.FavoriteRank,
		&v.ProfileOverrideMask, (*uint8)(&v.ProfileOverride), &v.ToneOverridden, (*uint8)(&v.ToneOverride),
		(*uint8)(&v.FormatOverride),
	)
}

func (c *codec) read(v *model.ReadThrough) {
	c.fields(&v.ID, &v.UserBookID, &v.UserID, &v.WorkID, &v.EditionID, (*uint8)(&v.Outcome),
		(*int32)(&v.StartedDate), (*int32)(&v.EndedDate), &v.DNFPercent, &v.DNFPages,
		(*uint8)(&v.DNFKind), (*uint8)(&v.Rating), &v.Reflection, (*uint8)(&v.FormatOverride))
}

func (c *codec) log(v *model.ProgressLog) {
	c.fields(&v.ID, &v.ReadThroughID, &v.LoggedAt, (*uint8)(&v.Unit), &v.Value)
}

// logRecord wraps model.ProgressLog with WAL-only tag 6 (UserID) so
// model.ProgressLog itself stays compact in resident user libraries.
type logRecord struct {
	model.ProgressLog
	user uint32
}

func (c *codec) logRecord(v *logRecord) {
	c.fields(&v.ID, &v.ReadThroughID, &v.LoggedAt, (*uint8)(&v.Unit), &v.Value, &v.user)
}

// decodeLogRecord decodes opLog TLV fields while rejecting duplicate known tags
// (1..6) and explicit tag 6 == 0. Absent tag 6 indicates a legacy untagged
// record (seenUser == false).
func decodeLogRecord(src []byte) (v logRecord, seenUser bool, err error) {
	return decodeLogRecordOpts(src, false)
}

func decodeLogRecordStrict(src []byte) (v logRecord, seenUser bool, err error) {
	return decodeLogRecordOpts(src, true)
}

func decodeLogRecordOpts(src []byte, rejectDuplicateKnown bool) (v logRecord, seenUser bool, err error) {
	c := codec{src: src, decoding: true}
	var seen uint8
	for len(c.src) != 0 && !c.bad {
		tag := c.src[0]
		value, rest, ok := lengthValue(c.src[1:])
		if !ok || tag == 0 {
			return logRecord{}, false, ErrCorrupt
		}
		c.src = rest
		if rejectDuplicateKnown && tag <= 6 {
			bit := uint8(1) << (tag - 1)
			if seen&bit != 0 {
				return logRecord{}, false, ErrCorrupt
			}
			seen |= bit
		}
		switch tag {
		case 1:
			c.decodeField(&v.ID, value)
		case 2:
			c.decodeField(&v.ReadThroughID, value)
		case 3:
			c.decodeField(&v.LoggedAt, value)
		case 4:
			c.decodeField((*uint8)(&v.Unit), value)
		case 5:
			c.decodeField(&v.Value, value)
		case 6:
			if seenUser {
				return logRecord{}, false, ErrCorrupt
			}
			seenUser = true
			c.decodeField(&v.user, value)
			if c.bad || v.user == 0 {
				return logRecord{}, false, ErrCorrupt
			}
		}
	}
	if c.bad {
		return logRecord{}, false, ErrCorrupt
	}
	return v, seenUser, nil
}

func (c *codec) workMeta(v *model.WorkMeta) {
	c.fields(&v.WorkID, &v.Subtitle, &v.Description, &v.SeriesName, &v.SeriesPosition, &v.Subjects, &v.Classification)
}

func (c *codec) classification(v *model.Classification) {
	c.fields(
		nil, nil, nil, nil, // Retired tags 1..4 (Moods, GenreThemes u64, Pace, Focus)
		&v.Themes, &v.ContentWarnings, (*uint8)(&v.Source), &v.TaxonomyVersion, &v.Model, &v.PromptVersion, &v.ClassifiedAt,
		(*uint8)(&v.ReadingProfile), (*uint8)(&v.ToneMask), (*uint32)(&v.GenreThemes),
	)
}

func (c *codec) smartShelf(user *uint32, s *model.SmartShelf, unique bool) {
	fn := c.fields
	if unique {
		fn = c.fieldsUnique
	}
	fn(
		user, &s.ID, &s.Name, &s.HasStatus, (*uint8)(&s.Status), &s.ShelfSlot,
		(*uint8)(&s.Format), &s.YearFinished,
		nil, nil, nil, nil, // Retired tags 9..12 (Mood, Pace, Focus, GenreTheme)
		(*uint8)(&s.MinRating), (*uint8)(&s.MaxRating), &s.OwnedOnly,
		&s.MinPages, &s.MaxPages, &s.MinPubYear, &s.MaxPubYear, &s.Author, &s.Series, &s.Query, &s.Sort,
		&s.FavoriteOnly, &s.Contributor, (*uint8)(&s.DNFKind),
		nil, // Retired tag 27 (Abridged)
		&s.HasNotes, &s.HasQuote,
		&s.GenreThemeInclude, &s.GenreThemeExclude, &s.ProfileInclude, &s.ProfileExclude,
		(*uint8)(&s.ToneInclude), (*uint8)(&s.ToneExclude), &s.TaxonomyFlags, (*uint8)(&s.AbridgedFilter),
		&s.Language, &s.MinAudioSeconds, &s.MaxAudioSeconds,
	)
	if c.decoding && (!s.DNFKind.Valid() || !s.AbridgedFilter.Valid() || len(s.Contributor) > 128 || len(s.Language) > 32 ||
		!model.GenreThemeMask(s.GenreThemeInclude).Valid() || !model.GenreThemeMask(s.GenreThemeExclude).Valid() ||
		!model.ValidProfileInclude(s.ProfileInclude) || !model.ValidProfileExclude(s.ProfileExclude) ||
		!s.ToneInclude.ValidFilter() || !s.ToneExclude.ValidFilter() || !model.ValidTaxonomyFlags(s.TaxonomyFlags)) {
		c.bad = true
	}
}

func (c *codec) contributor(v *model.Contributor) { c.fields(&v.Name, &v.Role) }

func (c *codec) yearlyGoal(v *model.YearlyGoal) {
	c.fields(&v.Year, &v.Books, &v.Pages, &v.AudioMinutes)
}

func (c *codec) appendValue(tag byte, value []byte) {
	c.tag(tag, len(value))
	c.dst = append(c.dst, value...)
}

func encodeList[T any](c *codec, tag byte, list []T, record func(*codec, *T)) {
	if list == nil {
		return
	}
	var value, item []byte
	for i := range list {
		nested := codec{dst: item[:0]}
		record(&nested, &list[i])
		if nested.bad {
			c.bad = true
			return
		}
		item = nested.dst
		value = binary.AppendUvarint(value, uint64(len(item)))
		value = append(value, item...)
	}
	c.appendValue(tag, value)
}

func decodeList[T any](c *codec, value []byte, record func(*codec, *T)) []T {
	list := []T{}
	for len(value) != 0 {
		part, rest, ok := lengthValue(value)
		if !ok {
			c.bad = true
			break
		}
		var item T
		nested := codec{src: part, decoding: true}
		record(&nested, &item)
		if nested.bad {
			c.bad = true
			break
		}
		list = append(list, item)
		value = rest
	}
	return list
}

func (c *codec) counts(v *counts) {
	c.fields(&v[0], &v[1], &v[2], &v[3], &v[4], &v[5])
}

func (c *codec) fields(fields ...any) {
	if c.decoding {
		for len(c.src) != 0 && !c.bad {
			tag := int(c.src[0])
			value, rest, ok := lengthValue(c.src[1:])
			if !ok || tag == 0 {
				c.bad = true
				return
			}
			c.src = rest
			if tag <= len(fields) {
				c.decodeField(fields[tag-1], value)
			}
		}
		return
	}
	for i, field := range fields {
		c.encodeField(byte(i+1), field)
	}
}

// fieldsUnique decodes TLV fields while rejecting duplicate known tags (1..64)
// using a zero-allocation uint64 bitmask. Used for PZS1 v2 metadata and PZU1 records.
func (c *codec) fieldsUnique(fields ...any) {
	if !c.decoding {
		c.fields(fields...)
		return
	}
	if len(fields) > 64 {
		c.bad = true
		return
	}
	var seen uint64
	for len(c.src) != 0 && !c.bad {
		tag := int(c.src[0])
		value, rest, ok := lengthValue(c.src[1:])
		if !ok || tag == 0 {
			c.bad = true
			return
		}
		c.src = rest
		if tag <= len(fields) {
			bit := uint64(1) << (tag - 1)
			if seen&bit != 0 {
				c.bad = true
				return
			}
			seen |= bit
			c.decodeField(fields[tag-1], value)
		}
	}
}

func (c *codec) bookUnique(v *model.UserBook) {
	c.fieldsUnique(
		&v.ID, &v.UserID, &v.WorkID, &v.EditionID, (*uint8)(&v.Status), (*uint8)(&v.Rating),
		nil, nil, nil, nil, // Retired tags 7..10
		&v.AddedAt, &v.UpdatedAt, &v.Shelves, (*uint8)(&v.OwnedFormats),
		nil, nil, nil, // Retired tags 15..17
		&v.ReviewHasSpoilers, &v.Favorite, &v.DeletedAt, &v.FavoriteRank,
		&v.ProfileOverrideMask, (*uint8)(&v.ProfileOverride), &v.ToneOverridden, (*uint8)(&v.ToneOverride),
		(*uint8)(&v.FormatOverride),
	)
}

func (c *codec) readUnique(v *model.ReadThrough) {
	c.fieldsUnique(&v.ID, &v.UserBookID, &v.UserID, &v.WorkID, &v.EditionID, (*uint8)(&v.Outcome),
		(*int32)(&v.StartedDate), (*int32)(&v.EndedDate), &v.DNFPercent, &v.DNFPages,
		(*uint8)(&v.DNFKind), (*uint8)(&v.Rating), &v.Reflection, (*uint8)(&v.FormatOverride))
}

func (c *codec) globalSeqUnique(v *globalSeqRecord) {
	c.fieldsUnique(&v.maxBookID, &v.maxReadID, &v.maxLogID, &v.maxJobID, &v.lastGen,
		&v.erasedBooks, &v.erasedReads, &v.erasedLogs, &v.erasedJobs, &v.shareLinkSeq,
		&v.nextSubmissionID)
}

func (c *codec) userGenDescUnique(v *userGenDesc) {
	c.fieldsUnique(&v.userID, &v.gen, &v.includedLSN, &v.byteLen, &v.crc32,
		&v.bookCount, &v.readCount, &v.logCount, &v.jobCount, &v.activeImportCount)
}

func (c *codec) keyOverrideUnique(v *model.KeyOverride) {
	c.fieldsUnique(&v.FromKey, &v.ToKey, &v.Rule, &v.RequiresAuthor, &v.ExcludesDerivative)
}

func lengthValue(src []byte) (value, rest []byte, ok bool) {
	size, n := binary.Uvarint(src)
	if n <= 0 || size > uint64(len(src)-n) {
		return nil, nil, false
	}
	end := n + int(size)
	return src[n:end], src[end:], true
}

func validateTLVFraming(src []byte) bool {
	for len(src) != 0 {
		tag := int(src[0])
		_, rest, ok := lengthValue(src[1:])
		if !ok || tag == 0 {
			return false
		}
		src = rest
	}
	return true
}

func hasNonEmptyTag(src []byte, wantTag byte) (found, ok bool) {
	for len(src) != 0 {
		tag := src[0]
		value, rest, valid := lengthValue(src[1:])
		if !valid || tag == 0 {
			return false, false
		}
		if tag == wantTag && len(value) > 0 {
			found = true
		}
		src = rest
	}
	return found, true
}

func (c *codec) tag(tag byte, size int) {
	c.dst = binary.AppendUvarint(append(c.dst, tag), uint64(size))
}

func (c *codec) encodeField(tag byte, field any) {
	var num [binary.MaxVarintLen64]byte
	var n int
	switch v := field.(type) {
	case nil, zeroOnlyUint32: // Reserved field tag.
	case *[32]byte:
		if *v != [32]byte{} {
			c.appendValue(tag, v[:])
		}
	case *[]byte:
		if *v != nil {
			c.appendValue(tag, *v)
		}
	case *[]model.Contributor:
		encodeList(c, tag, *v, (*codec).contributor)
	case *[]model.YearlyGoal:
		encodeList(c, tag, *v, (*codec).yearlyGoal)
	case *model.Classification:
		nested := codec{}
		nested.classification(v)
		if nested.bad {
			c.bad = true
		} else if len(nested.dst) != 0 {
			c.appendValue(tag, nested.dst)
		}
	case *string:
		if *v != "" {
			c.tag(tag, len(*v))
			c.dst = append(c.dst, *v...)
		}
	case *[]string:
		if *v != nil {
			size := 0
			for _, s := range *v {
				size += len(s) + max(1, (bits.Len64(uint64(len(s)))+6)/7)
			}
			c.tag(tag, size)
			for _, s := range *v {
				c.dst = binary.AppendUvarint(c.dst, uint64(len(s)))
				c.dst = append(c.dst, s...)
			}
		}
	case *bool:
		if *v {
			c.dst = append(c.dst, tag, 1, 1)
		}
	case *int64:
		n = binary.PutVarint(num[:], *v)
	case *int32:
		n = binary.PutVarint(num[:], int64(*v))
	case *int16:
		n = binary.PutVarint(num[:], int64(*v))
	case *int8:
		n = binary.PutVarint(num[:], int64(*v))
	case *uint64:
		n = binary.PutUvarint(num[:], *v)
	case *uint32:
		n = binary.PutUvarint(num[:], uint64(*v))
	case *uint16:
		n = binary.PutUvarint(num[:], uint64(*v))
	case *uint8:
		n = binary.PutUvarint(num[:], uint64(*v))
	default:
		c.bad = true
	}
	if n > 1 || (n == 1 && num[0] != 0) {
		c.dst = append(c.dst, tag, byte(n))
		c.dst = append(c.dst, num[:n]...)
	}
}

func (c *codec) decodeField(field any, value []byte) {
	switch v := field.(type) {
	case nil:
	case zeroOnlyUint32:
		if c.unsigned(value, 32) != 0 {
			c.bad = true
		}
	case *[32]byte:
		c.bad = len(value) != len(v)
		copy(v[:], value)
	case *[]byte:
		*v = append([]byte{}, value...)
	case *[]model.Contributor:
		*v = decodeList(c, value, (*codec).contributor)
	case *[]model.YearlyGoal:
		*v = decodeList(c, value, (*codec).yearlyGoal)
	case *model.Classification:
		nested := codec{src: value, decoding: true}
		nested.classification(v)
		c.bad = nested.bad
	case *string:
		*v = string(value)
	case *[]string:
		*v = []string{}
		for len(value) != 0 {
			part, rest, ok := lengthValue(value)
			if !ok {
				c.bad = true
				return
			}
			*v = append(*v, string(part))
			value = rest
		}
	case *bool:
		if len(value) != 1 || value[0] > 1 {
			c.bad = true
			return
		}
		*v = value[0] != 0
	case *int16:
		num, n := binary.Varint(value)
		c.bad = n <= 0 || n != len(value) || int64(int16(num)) != num
		*v = int16(num)
	case *int8:
		num, n := binary.Varint(value)
		c.bad = n <= 0 || n != len(value) || int64(int8(num)) != num
		*v = int8(num)
	case *int64:
		num, n := binary.Varint(value)
		c.bad = n <= 0 || n != len(value)
		*v = num
	case *int32:
		num, n := binary.Varint(value)
		c.bad = n <= 0 || n != len(value) || int64(int32(num)) != num
		*v = int32(num)
	case *uint64:
		*v = c.unsigned(value, 64)
	case *uint32:
		*v = uint32(c.unsigned(value, 32))
	case *uint16:
		*v = uint16(c.unsigned(value, 16))
	case *uint8:
		*v = uint8(c.unsigned(value, 8))
	default:
		c.bad = true
	}
}

func (c *codec) unsigned(value []byte, width int) uint64 {
	num, n := binary.Uvarint(value)
	c.bad = n <= 0 || n != len(value) || bits.Len64(num) > width
	return num
}

func validateLegacyGlobalPayload(op byte, payload []byte) bool {
	c := codec{src: payload, decoding: true}
	switch op {
	case opWork:
		var w model.Work
		c.work(&w)
		return !c.bad
	case opEdition:
		var e model.Edition
		c.edition(&e)
		return !c.bad
	default:
		return validateTLVFraming(payload)
	}
}

func (s *Store) applyPayload(op byte, payload []byte, snapshot bool, sparseLast *[2]uint32) error {
	return s.applyPayloadLSN(op, payload, snapshot, sparseLast, 0)
}

func (s *Store) applyPayloadLSN(op byte, payload []byte, snapshot bool, sparseLast *[2]uint32, lsn uint64) error {
	c := codec{src: payload, decoding: true}
	switch op {
	case opWork:
		var v model.Work
		c.work(&v)
		if c.bad || (snapshot && uint64(v.ID) != uint64(len(s.works))) {
			return ErrCorrupt
		}
		return s.putWork(op, &v, mutation{mode: recovery, lsn: lsn, fromSnapshot: snapshot, fromSnapshotV2: snapshot && s.loadingSnapshotV2})
	case opPrivateWork:
		if snapshot && !s.loadingSnapshotV2 {
			return ErrCorrupt
		}
		var v model.Work
		c.privateWorkUnique(&v)
		if c.bad || (snapshot && uint64(v.ID) != uint64(len(s.works))) {
			return ErrCorrupt
		}
		return s.putWork(op, &v, mutation{mode: recovery, lsn: lsn, fromSnapshot: snapshot, fromSnapshotV2: snapshot && s.loadingSnapshotV2})
	case opEdition:
		var v model.Edition
		c.edition(&v)
		if c.bad || (snapshot && uint64(v.ID) != uint64(len(s.editions))) {
			return ErrCorrupt
		}
		return s.putEdition(op, &v, mutation{mode: recovery, lsn: lsn, fromSnapshot: snapshot, fromSnapshotV2: snapshot && s.loadingSnapshotV2})
	case opPrivateEdition:
		if snapshot && !s.loadingSnapshotV2 {
			return ErrCorrupt
		}
		var v model.Edition
		c.privateEditionUnique(&v)
		if c.bad || (snapshot && uint64(v.ID) != uint64(len(s.editions))) {
			return ErrCorrupt
		}
		return s.putEdition(op, &v, mutation{mode: recovery, lsn: lsn, fromSnapshot: snapshot, fromSnapshotV2: snapshot && s.loadingSnapshotV2})
	case opUser:
		var v model.User
		if snapshot && s.loadingSnapshotV2 {
			c.userUnique(&v)
		} else {
			c.user(&v)
		}
		if c.bad || (snapshot && uint64(v.ID) != uint64(len(s.users))) {
			return ErrCorrupt
		}
		return s.putUser(op, &v, mutation{mode: recovery, lsn: lsn, fromSnapshot: snapshot, fromSnapshotV2: snapshot && s.loadingSnapshotV2})
	case opBook:
		var v model.UserBook
		c.book(&v)
		if c.bad || (snapshot && uint64(v.ID) != uint64(s.maxBookID)+1) {
			return ErrCorrupt
		}
		if !snapshot && exists(v.UserID, len(s.libs)) {
			if s.users[v.UserID].Erased {
				return ErrCorrupt
			}
			if s.libs[v.UserID].state == stateCold {
				if err := s.hydrateColdSlotForRecovery(v.UserID); err != nil {
					return err
				}
			}
		}
		return s.putBook(op, &v, mutation{mode: recovery, lsn: lsn, fromSnapshot: snapshot}, nil)
	case opRead:
		var v model.ReadThrough
		c.read(&v)
		if c.bad || (snapshot && uint64(v.ID) != uint64(s.maxReadID)+1) {
			return ErrCorrupt
		}
		if !snapshot && exists(v.UserID, len(s.libs)) {
			if s.users[v.UserID].Erased {
				return ErrCorrupt
			}
			if s.libs[v.UserID].state == stateCold {
				if err := s.hydrateColdSlotForRecovery(v.UserID); err != nil {
					return err
				}
			}
		}
		return s.putRead(op, &v, mutation{mode: recovery, lsn: lsn, fromSnapshot: snapshot}, nil)
	case opLog:
		v, seenUser, err := decodeLogRecord(payload)
		if err != nil || (snapshot && (seenUser || uint64(v.ID) != uint64(s.maxLogID)+1)) {
			return ErrCorrupt
		}
		if !snapshot && seenUser && exists(v.user, len(s.libs)) {
			if s.users[v.user].Erased {
				return ErrCorrupt
			}
			if s.libs[v.user].state == stateCold {
				if err := s.hydrateColdSlotForRecovery(v.user); err != nil {
					return err
				}
			}
		}
		return s.putLogValue(&v.ProgressLog, v.user, seenUser, nil, mutation{mode: recovery, lsn: lsn, fromSnapshot: snapshot}, nil)
	case opWorkMeta:
		var v model.WorkMeta
		c.record(&v)
		if c.bad || (snapshot && (!hasWorkMeta(v) || !advanceSparse(&sparseLast[0], v.WorkID))) {
			return ErrCorrupt
		}
		return s.putWorkMeta(&v, mutation{mode: recovery, lsn: lsn, fromSnapshot: snapshot, fromSnapshotV2: snapshot && s.loadingSnapshotV2})
	case opClassification:
		var v classificationRecord
		c.record(&v)
		if c.bad {
			return ErrCorrupt
		}
		if snapshot {
			if !exists(v.WorkID, len(s.works)) || s.works[v.WorkID].isScrubbed() || !advanceSparse(&sparseLast[1], v.WorkID) {
				return ErrCorrupt
			}
			w, class := s.works[v.WorkID], v.Classification
			if w.readingProfile != class.ReadingProfile || w.toneMask != class.ToneMask || w.genreThemes != class.GenreThemes {
				return ErrCorrupt
			}
		}
		return s.putClassification(&v, mutation{mode: recovery, lsn: lsn, fromSnapshot: snapshot, fromSnapshotV2: snapshot && s.loadingSnapshotV2})
	case opBatch:
		if snapshot {
			return ErrCorrupt
		}
		return s.applyBatchPayloadLSN(payload, lsn)
	default:
		return s.applyColdPayload(op, &c, snapshot, lsn)
	}
}

// applyBatchPayloadLSN decodes and validates ALL sub-operations in an opBatch
// WAL frame BEFORE applying any mutation to Store state, ensuring strict
// all-or-nothing recovery and salvage semantics (B1).
func (s *Store) applyBatchPayloadLSN(payload []byte, lsn uint64) error {
	var subsBuf [inlineBatchOps]rawBatchSubOp
	subs, err := decodeBatchPayload(payload, subsBuf[:0])
	if err != nil {
		return err
	}
	type decodedSub struct {
		op  byte
		rec any
	}
	var decodedBuf [inlineBatchOps]decodedSub
	decoded := decodedBuf[:0]
	if len(subs) > len(decodedBuf) {
		decoded = make([]decodedSub, 0, len(subs))
	}
	var batchUser uint32
	for _, sub := range subs {
		rec, u, derr := decodeBatchSubRecord(sub.op, sub.payload)
		if derr != nil {
			return derr
		}
		if batchUser == 0 {
			batchUser = u
		} else if u != batchUser {
			return ErrCorrupt
		}
		decoded = append(decoded, decodedSub{op: sub.op, rec: rec})
	}
	if batchUser == 0 || !exists(batchUser, len(s.libs)) || s.users[batchUser].Erased {
		return ErrCorrupt
	}
	if s.libs[batchUser].state == stateCold {
		if err := s.hydrateColdSlotForRecovery(batchUser); err != nil {
			return err
		}
	}
	slot := s.libs[batchUser]

	// Phase 1: Validate every sub-op against committed + intra-batch staged state
	// with zero mutations to slot.lib or global high-water IDs.
	stage := batchStage{recoveryCheck: true}
	var addedBook, addedRead, addedLog, addedJob int
	for i := range len(subs) {
		sub := decoded[i]
		added := 0
		switch sub.op {
		case opBook:
			added = addedBook
		case opRead:
			added = addedRead
		case opLog:
			added = addedLog
		case opImportJob:
			added = addedJob
		}
		m := mutation{mode: staging, user: batchUser, added: added, slot: slot}
		if err := s.mutateStaged(sub.op, sub.rec, m, &stage); err != nil {
			return err
		}
		switch v := sub.rec.(type) {
		case *model.UserBook:
			if uint64(v.ID) == uint64(s.maxBookID)+uint64(addedBook)+1 {
				addedBook++
			}
			stage.addBook(*v)
		case *model.ReadThrough:
			if uint64(v.ID) == uint64(s.maxReadID)+uint64(addedRead)+1 {
				addedRead++
			}
			stage.addRead(*v)
		case *logRecord:
			if uint64(v.ID) == uint64(s.maxLogID)+uint64(addedLog)+1 {
				addedLog++
			}
			stage.addLog(*v)
		case *model.ImportJob:
			if uint64(v.ID) == uint64(s.maxJobID)+uint64(addedJob)+1 {
				addedJob++
			}
			stage.addJob(*v)
		case *shelfRecord:
			stage.addShelf(v.Slot, v.Name, sub.op == opUserShelf)
		case *smartShelfRecord:
			stage.applySmartShelf(slot.lib, v.shelf)
		case *smartShelfDelete:
			stage.deleteSmartShelf(slot.lib, v.id)
		case *smartShelfSeq:
			stage.applySmartShelfSeq(slot.lib, v.next)
		case *model.ImportRow:
			stage.addRow(slot.lib, *v)
		}
	}

	// Phase 2: All sub-ops validated; apply atomically under a single slot.mu.Lock()
	// and update lastMutLSN / dirtyUsers / activeImportCount once.
	slot.mu.Lock()
	defer slot.mu.Unlock()
	var totalActiveDelta int32
	for i := range len(subs) {
		sub := decoded[i]
		m := mutation{
			mode:        recovery,
			user:        batchUser,
			slot:        slot,
			lsn:         lsn,
			batchLocked: true,
			activeDelta: &totalActiveDelta,
		}
		if err := s.mutate(sub.op, sub.rec, m); err != nil {
			return err
		}
	}
	s.appliedUser(slot, mutation{mode: recovery, user: batchUser, slot: slot, lsn: lsn}, totalActiveDelta)
	return nil
}

func (s *Store) applyColdPayload(op byte, c *codec, snapshot bool, lsn uint64) error {
	var record any
	switch op {
	case opUpdateUser:
		record = new(model.User)
	case opAuthIdentity:
		record = new(model.AuthIdentity)
	case opDeleteAuthIdentity:
		record = new(authIdentityDelete)
	case opSessionPut:
		record = new(model.Session)
	case opSessionDelete, opDeleteUserSessions:
		record = new(sessionDelete)
	case opAccessToken:
		record = new(model.AccessToken)
	case opRevokeAccessToken:
		record = new(tokenRevocation)
	case opScrubAccessToken:
		record = new(tokenScrub)
	case opShareLink:
		record = new(model.ShareLink)
	case opDeleteShareLink:
		record = new(shareLinkDelete)
	case opCatalogSubmission:
		record = new(model.CatalogSubmission)
	case opCatalogSubmissionStatus:
		record = new(catalogSubmissionStatusUpdate)
	case opEraseUser:
		record = new(userErase)
	case opUserBookText:
		record = new(bookTextRecord)
	case opReadThroughReason:
		record = new(dnfReasonRecord)
	case opReadThroughTranslator:
		record = new(readTranslatorRecord)
	case opProgressNote:
		record = new(progressNoteRecord)
	case opUserShelf, opDeleteUserShelf:
		record = new(shelfRecord)
	case opSmartShelf:
		record = new(smartShelfRecord)
	case opDeleteSmartShelf:
		record = new(smartShelfDelete)
	case opSmartShelfSeq:
		record = new(smartShelfSeq)
	case opImportJob:
		record = new(model.ImportJob)
	case opImportRow:
		record = new(model.ImportRow)
	default:
		return ErrCorrupt
	}
	c.record(record)
	if c.bad || snapshot && !s.validColdSnapshotRecord(op, record) {
		return ErrCorrupt
	}
	if !snapshot {
		if u, isLib := recordUser(op, record, 0); isLib && exists(u, len(s.libs)) {
			if s.users[u].Erased {
				return ErrCorrupt
			}
			if s.libs[u].state == stateCold {
				if err := s.hydrateColdSlotForRecovery(u); err != nil {
					return err
				}
			}
		}
	}
	return s.mutate(op, record, mutation{mode: recovery, lsn: lsn, fromSnapshot: snapshot, fromSnapshotV2: snapshot && s.loadingSnapshotV2})
}

func (s *Store) validColdSnapshotRecord(op byte, record any) bool {
	switch v := record.(type) {
	case *model.AuthIdentity:
		_, found := s.identities[identityKey{v.Provider, v.SubjectID}]
		return !found
	case *model.Session:
		_, found := s.sessions[v.TokenHash]
		return !found
	case *model.AccessToken:
		return uint64(v.ID) == uint64(len(s.tokens))
	case *model.ShareLink:
		if op != opShareLink || v.ID == 0 || v.TokenHash == [32]byte{} || v.Validate() != nil {
			return false
		}
		if !exists(v.UserID, len(s.users)) || s.users[v.UserID].Erased {
			return false
		}
		if s.shareLinkSeq > 0 && v.ID > s.shareLinkSeq {
			return false
		}
		if _, found := s.shareLinks[v.TokenHash]; found {
			return false
		}
		if _, found := s.shareLinksByID[v.ID]; found {
			return false
		}
		return true
	case *model.CatalogSubmission:
		if op != opCatalogSubmission || v.ID == 0 || v.ID == math.MaxUint32 || v.Validate() != nil {
			return false
		}
		if !exists(v.UserID, len(s.users)) || s.users[v.UserID].Erased {
			return false
		}
		if s.snapNextSubIDBound > 0 && v.ID >= s.snapNextSubIDBound {
			return false
		}
		if _, found := s.submissions[v.ID]; found {
			return false
		}
		return s.validateSubmissionCatalogRefsLocked(v.UserID, v.WorkID, v.EditionID) == nil
	case *bookTextRecord:
		return exists(v.user, len(s.libs)) && s.libs[v.user].lib != nil && hasBookText(v.UserBookText) && s.libs[v.user].lib.bookText[v.UserBookID].UserBookID == 0
	case *dnfReasonRecord:
		return op == opReadThroughReason && exists(v.user, len(s.libs)) && s.libs[v.user].lib != nil && v.text != "" && s.libs[v.user].lib.reasons[v.id] == ""
	case *readTranslatorRecord:
		return op == opReadThroughTranslator && exists(v.user, len(s.libs)) && s.libs[v.user].lib != nil && strings.TrimSpace(v.text) != "" && len(v.text) <= model.MaxTranslatorBytes && s.libs[v.user].lib.readTranslators[v.id] == ""
	case *progressNoteRecord:
		return op == opProgressNote && exists(v.user, len(s.libs)) && s.libs[v.user].lib != nil && v.note.Validate() == nil && hasProgressNote(v.note) && !hasProgressNote(s.libs[v.user].lib.notes[v.id])
	case *shelfRecord:
		return op == opUserShelf && exists(v.user, len(s.libs)) && s.libs[v.user].lib != nil && s.libs[v.user].lib.shelves[v.Slot].Name == ""
	case *smartShelfRecord:
		if op != opSmartShelf || !exists(v.user, len(s.libs)) || s.libs[v.user].lib == nil || v.shelf.ID == 0 {
			return false
		}
		for _, existing := range s.libs[v.user].lib.smartShelves {
			if existing.ID == v.shelf.ID {
				return false
			}
		}
		return true
	case *smartShelfSeq:
		return op == opSmartShelfSeq && exists(v.user, len(s.libs)) && s.libs[v.user].lib != nil && v.next >= s.libs[v.user].lib.nextSmartShelf
	case *model.ImportJob:
		return uint64(v.ID) == uint64(s.maxJobID)+1
	case *model.ImportRow:
		return exists(v.UserID, len(s.libs)) && s.libs[v.UserID].lib != nil && s.libs[v.UserID].lib.rows[v.JobID][v.RowIndex].JobID == 0
	default:
		return false
	}
}

func advanceSparse(last *uint32, id uint32) bool {
	if id <= *last {
		return false
	}
	*last = id
	return true
}
