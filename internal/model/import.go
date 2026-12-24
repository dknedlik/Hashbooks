package model

import "errors"

type ImportSource uint8

const (
	ImportGoodreadsCSV ImportSource = 1 + iota
	ImportStoryGraphCSV
)

type ImportJobStatus uint8

const (
	ImportPending ImportJobStatus = iota
	ImportRunning
	ImportNeedsReview
	ImportCompleted
	ImportFailed
)

type ImportRowStatus uint8

const (
	ImportRowPending ImportRowStatus = iota
	ImportRowMatched
	ImportRowAmbiguous
	ImportRowUnmatched
	ImportRowSkipped
)

type ImportJob struct {
	ID, UserID                                           uint32
	Source                                               ImportSource
	Status                                               ImportJobStatus
	TotalRows, MatchedRows, NeedsReviewRows, SkippedRows uint32
	ErrorText                                            string
	CreatedAt                                            int64
	CompletedAt                                          int64
}

type ImportRow struct {
	JobID, RowIndex, UserID                                     uint32
	Status                                                      ImportRowStatus
	RawTitle, RawAuthor, RawISBN, RawFormat, RawStatus, RawJSON string
	ResolvedWorkID, ResolvedEditionID                           uint32
}

func (j ImportJob) Validate() error {
	if j.UserID == 0 || j.Source < ImportGoodreadsCSV || j.Source > ImportStoryGraphCSV ||
		j.Status > ImportFailed || uint64(j.MatchedRows)+uint64(j.NeedsReviewRows)+uint64(j.SkippedRows) > uint64(j.TotalRows) {
		return errors.New("invalid import job owner, source, status, or row counts")
	}
	return nil
}

func (r ImportRow) Validate() error {
	if r.JobID == 0 || r.UserID == 0 || r.Status > ImportRowSkipped ||
		(r.ResolvedWorkID == 0 && (r.ResolvedEditionID != 0 || r.Status == ImportRowMatched)) {
		return errors.New("invalid import row job, owner, status, or resolution")
	}
	return nil
}
