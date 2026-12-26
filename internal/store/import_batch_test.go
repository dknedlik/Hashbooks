package store

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hashbooks/internal/model"
)

func makeImportTestFixture(t *testing.T, dir string, opts Options, workCount int) (*Store, model.User, []model.Work, model.ImportJob) {
	t.Helper()
	s := capture(Open(dir, opts)).must(t)
	u := capture(s.CreateUser(model.User{
		Key:         "import-user",
		Handle:      "importuser",
		DisplayName: "Import User",
		Email:       "import@example.com",
		CreatedAt:   1700000000,
	})).must(t)
	works := make([]model.Work, workCount)
	for i := range workCount {
		works[i] = capture(s.PutWork(model.Work{
			Key:     fmt.Sprintf("work-%04d", i+1),
			Title:   fmt.Sprintf("Book Title %04d", i+1),
			Authors: []string{fmt.Sprintf("Author %04d", i+1)},
			Year:    2000 + int16(i%25),
		})).must(t)
	}
	job := capture(s.PutImportJob(u.ID, model.ImportJob{
		Source:    model.ImportGoodreadsCSV,
		Status:    model.ImportRunning,
		TotalRows: 1000,
		CreatedAt: 1700000001,
	})).must(t)
	return s, u, works, job
}

func TestImportBatchBoundariesAndSyncModes(t *testing.T) {
	for _, disableSync := range []bool{false, true} {
		modeName := "sync"
		if disableSync {
			modeName = "nosync"
		}
		t.Run(modeName, func(t *testing.T) {
			t.Run("PutImportRows", func(t *testing.T) {
				dir := t.TempDir()
				s, u, works, job := makeImportTestFixture(t, dir, Options{DisableSync: disableSync}, 4)
				defer func() { check(t, s.Close()) }()

				// Reject empty and > maxBatchOps (257) cleanly with zero mutations.
				lsnBefore := s.LSN()
				walBefore := s.WALBytes()
				expect(t, s.PutImportRows(0, []model.ImportRow{{JobID: job.ID, RowIndex: 1}}), ErrNotFound)
				expect(t, s.PutImportRows(u.ID, nil), ErrInvalid)
				expect(t, s.PutImportRows(u.ID, []model.ImportRow{}), ErrInvalid)
				tooMany := make([]model.ImportRow, maxBatchOps+1)
				for i := range tooMany {
					tooMany[i] = model.ImportRow{
						JobID:    job.ID,
						RowIndex: uint32(i + 1),
						Status:   model.ImportRowPending,
						RawTitle: "overflow",
					}
				}
				expect(t, s.PutImportRows(u.ID, tooMany), ErrInvalid)
				equal(t, s.LSN(), lsnBefore)
				equal(t, s.WALBytes(), walBefore)

				// Exact boundary counts including uvarint 127->128 and uint8 255->256 transitions.
				boundaries := []int{1, 8, 9, 64, 127, 128, 255, 256}
				var nextIdx uint32 = 1
				totalWritten := 0
				for _, count := range boundaries {
					rows := make([]model.ImportRow, count)
					for i := range count {
						rows[i] = model.ImportRow{
							JobID:          job.ID,
							RowIndex:       nextIdx,
							Status:         model.ImportRowMatched,
							RawTitle:       fmt.Sprintf("Row %d", nextIdx),
							RawAuthor:      "Author",
							RawJSON:        fmt.Sprintf(`{"row":%d}`, nextIdx),
							ResolvedWorkID: works[int(nextIdx)%len(works)].ID,
						}
						nextIdx++
					}
					lsn0 := s.LSN()
					syncs0 := s.walSyncsTotal.Load()
					check(t, s.PutImportRows(u.ID, rows))
					equal(t, s.LSN(), lsn0+1)
					if !disableSync {
						equal(t, s.walSyncsTotal.Load(), syncs0+1)
					}
					totalWritten += count
				}

				// Verify all rows persisted and survive reopen + verification.
				var got int
				check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
					v.ImportRows(job.ID, func(r model.ImportRow) bool {
						got++
						equal(t, r.UserID, u.ID)
						equal(t, r.Status, model.ImportRowMatched)
						return true
					})
					return nil
				}))
				equal(t, got, totalWritten)
				check(t, s.VerifyInvariants())
				check(t, s.Close())

				if _, err := VerifyBackup(dir); err != nil {
					t.Fatalf("VerifyBackup: %v", err)
				}
				if _, err := VerifyBackupStructural(dir); err != nil {
					t.Fatalf("VerifyBackupStructural: %v", err)
				}
				rs := capture(Open(dir, Options{DisableSync: disableSync})).must(t)
				var reopenedCount int
				check(t, rs.ViewLibrary(u.ID, func(v LibraryView) error {
					v.ImportRows(job.ID, func(r model.ImportRow) bool {
						reopenedCount++
						return true
					})
					return nil
				}))
				equal(t, reopenedCount, totalWritten)
				check(t, rs.VerifyInvariants())
				check(t, rs.Close())
			})

			t.Run("CommitImportBatch", func(t *testing.T) {
				dir := t.TempDir()
				s, u, works, job := makeImportTestFixture(t, dir, Options{DisableSync: disableSync}, 4)
				defer func() { check(t, s.Close()) }()

				lsnBefore := s.LSN()
				expect(t, s.CommitImportBatch(0, ImportBatchCommit{
					Rows: []model.ImportRow{{JobID: job.ID, RowIndex: 1}},
				}), ErrNotFound)
				expect(t, s.CommitImportBatch(u.ID, ImportBatchCommit{}), ErrInvalid)

				over := ImportBatchCommit{Rows: make([]model.ImportRow, maxBatchOps+1)}
				for i := range over.Rows {
					over.Rows[i] = model.ImportRow{JobID: job.ID, RowIndex: uint32(i + 1), Status: model.ImportRowPending}
				}
				expect(t, s.CommitImportBatch(u.ID, over), ErrInvalid)
				equal(t, s.LSN(), lsnBefore)

				boundaries := []int{1, 8, 9, 64, 127, 128, 255, 256}
				var nextIdx uint32 = 1
				totalRows := 0
				for _, count := range boundaries {
					rows := make([]model.ImportRow, count)
					for i := range count {
						rows[i] = model.ImportRow{
							JobID:          job.ID,
							RowIndex:       nextIdx,
							Status:         model.ImportRowMatched,
							RawTitle:       fmt.Sprintf("BatchRow %d", nextIdx),
							ResolvedWorkID: works[int(nextIdx)%len(works)].ID,
						}
						nextIdx++
					}
					batch := ImportBatchCommit{Rows: rows}
					equal(t, batch.OpCount(), count)
					lsn0 := s.LSN()
					syncs0 := s.walSyncsTotal.Load()
					check(t, s.CommitImportBatch(u.ID, batch))
					equal(t, s.LSN(), lsn0+1)
					if !disableSync {
						equal(t, s.walSyncsTotal.Load(), syncs0+1)
					}
					totalRows += count
				}

				var got int
				check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
					v.ImportRows(job.ID, func(r model.ImportRow) bool {
						got++
						return true
					})
					return nil
				}))
				equal(t, got, totalRows)
				check(t, s.VerifyInvariants())
			})
		})
	}
}

func TestImportBatchMultiBookParentLinkingAndMixedGroups(t *testing.T) {
	for _, disableSync := range []bool{false, true} {
		name := "sync"
		if disableSync {
			name = "nosync"
		}
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			s, u, works, job := makeImportTestFixture(t, dir, Options{DisableSync: disableSync}, 30)

			// Seed two pre-existing books B and C before the batch.
			bookB := capture(s.PutUserBook(u.ID, model.UserBook{
				WorkID: works[0].ID,
				Status: model.StatusTBR,
			})).must(t)
			bookC := capture(s.PutUserBook(u.ID, model.UserBook{
				WorkID: works[1].ID,
				Status: model.StatusReading,
			})).must(t)

			// Build ONE large atomic CommitImportBatch (> 8 ops) mixing:
			// - 2 shelves
			// - 12 brand-new books (works[2..13]), each with Text + 2 Reads
			// - Existing Book B with Book == nil, Text-only + 1 Read carrying explicit bookB.ID
			//   placed right after a new book to prove stagedBook never leaks!
			// - Existing Book C with Book != nil (ID == bookC.ID), Text + 1 Read carrying bookC.ID
			// - Another brand-new book D (works[14]) with Text + 2 Reads right after B & C
			// - 15 ImportRows
			batch := ImportBatchCommit{
				Shelves: []model.UserShelf{
					{Slot: 0, Name: "Favorites"},
					{Slot: 1, Name: "Imported 2026"},
				},
			}

			for i := range 12 {
				w := works[2+i]
				b := model.UserBook{
					WorkID:  w.ID,
					Status:  model.StatusFinished,
					Rating:  model.Rating(5 + (i % 15)),
					Shelves: (uint64(1) << 0) | (uint64(1) << 1),
				}
				txt := model.UserBookText{
					ReviewText:   fmt.Sprintf("Review for new book %d", i),
					PrivateNotes: fmt.Sprintf("Note %d", i),
				}
				batch.Books = append(batch.Books, ImportBookCommit{
					Book: &b,
					Text: &txt,
					Reads: []model.ReadThrough{
						{WorkID: w.ID, Outcome: model.OutcomeFinished, StartedDate: model.Date(20240101), EndedDate: model.Date(20240110)},
						{WorkID: w.ID, Outcome: model.OutcomeFinished, StartedDate: model.Date(20250201), EndedDate: model.Date(20250214)},
					},
				})
			}

			// Mixed: Existing Book B (Book == nil, explicit UserBookID: bookB.ID) right after new books!
			textB := model.UserBookText{
				UserBookID: bookB.ID,
				ReviewText: "Review attached explicitly to existing Book B",
			}
			batch.Books = append(batch.Books, ImportBookCommit{
				Book: nil,
				Text: &textB,
				Reads: []model.ReadThrough{
					{UserBookID: bookB.ID, WorkID: bookB.WorkID, Outcome: model.OutcomeFinished, EndedDate: model.Date(20250301)},
				},
			})

			// Mixed: Existing Book C (Book != nil, ID == bookC.ID) updated with explicit child IDs.
			updatedC := bookC
			updatedC.Status = model.StatusFinished
			updatedC.Rating = 20
			textC := model.UserBookText{
				UserBookID: bookC.ID,
				ReviewText: "Review attached to updated Book C",
			}
			batch.Books = append(batch.Books, ImportBookCommit{
				Book: &updatedC,
				Text: &textC,
				Reads: []model.ReadThrough{
					{UserBookID: bookC.ID, WorkID: bookC.WorkID, Outcome: model.OutcomeFinished, EndedDate: model.Date(20250401)},
				},
			})

			// Brand-new Book D right after B and C to prove stagedBook resets cleanly to D.
			wD := works[14]
			bookD := model.UserBook{WorkID: wD.ID, Status: model.StatusFinished, Shelves: uint64(1) << 1}
			textD := model.UserBookText{ReviewText: "Review for new Book D"}
			batch.Books = append(batch.Books, ImportBookCommit{
				Book: &bookD,
				Text: &textD,
				Reads: []model.ReadThrough{
					{WorkID: wD.ID, Outcome: model.OutcomeFinished, EndedDate: model.Date(20250501)},
					{WorkID: wD.ID, Outcome: model.OutcomeDNF, DNFPercent: 45},
				},
			})

			for i := range 15 {
				batch.Rows = append(batch.Rows, model.ImportRow{
					JobID:          job.ID,
					RowIndex:       uint32(i + 1),
					Status:         model.ImportRowMatched,
					RawTitle:       works[i].Title,
					RawJSON:        fmt.Sprintf(`{"idx":%d}`, i+1),
					ResolvedWorkID: works[i].ID,
				})
			}

			// Verify estimator & OpCount before committing.
			// 2 shelves + 12*(1+1+2) + (0+1+1) + (1+1+1) + (1+1+2) + 15 rows = 74 ops.
			equal(t, batch.OpCount(), 74)
			estBytes := EstimateImportBatchWALBytes(batch)

			lsnBefore := s.LSN()
			walBefore := s.WALBytes()
			syncsBefore := s.walSyncsTotal.Load()

			check(t, s.CommitImportBatch(u.ID, batch))

			// Mutate caller inputs immediately after commit to verify no aliasing.
			batch.Shelves[0].Name = "MUTATED"
			batch.Books[0].Text.ReviewText = "MUTATED"
			batch.Rows[0].RawTitle = "MUTATED"

			equal(t, s.LSN(), lsnBefore+1)
			if !disableSync {
				equal(t, s.walSyncsTotal.Load(), syncsBefore+1)
			}
			actualFrameBytes := uint64(s.WALBytes() - walBefore)
			actualPayloadBytes := actualFrameBytes - walHeader - crcSize
			if actualPayloadBytes > estBytes {
				t.Fatalf("actual payload %d exceeds EstimateImportBatchWALBytes %d", actualPayloadBytes, estBytes)
			}

			verifyState := func(st *Store) {
				t.Helper()
				check(t, st.ViewLibrary(u.ID, func(v LibraryView) error {
					shelves := v.Shelves()
					equal(t, len(shelves), 2)
					equal(t, shelves[0], model.UserShelf{Slot: 0, Name: "Favorites"})
					equal(t, shelves[1], model.UserShelf{Slot: 1, Name: "Imported 2026"})

					// Verify all 12 new books have their own distinct IDs, Text, and 2 Reads.
					seenIDs := make(map[uint32]bool)
					for i := range 12 {
						w := works[2+i]
						b, ok := v.GetBook(w.ID)
						if !ok {
							t.Fatalf("missing new book %d (work %d)", i, w.ID)
						}
						if seenIDs[b.ID] {
							t.Fatalf("duplicate UserBook.ID %d", b.ID)
						}
						seenIDs[b.ID] = true
						txt, ok := v.BookText(b.ID)
						if !ok {
							t.Fatalf("missing text for new book %d (ID %d)", i, b.ID)
						}
						equal(t, txt.UserBookID, b.ID)
						equal(t, txt.ReviewText, fmt.Sprintf("Review for new book %d", i))
						equal(t, txt.PrivateNotes, fmt.Sprintf("Note %d", i))

						var rds []model.ReadThrough
						v.ReadThroughs(b.ID, func(r model.ReadThrough) bool {
							rds = append(rds, r)
							return true
						})
						equal(t, len(rds), 2)
						for _, rd := range rds {
							equal(t, rd.UserBookID, b.ID)
							equal(t, rd.WorkID, w.ID)
						}
					}

					// Verify Existing Book B got its own Text & Read (NOT attached to Book 11!).
					gotB, ok := v.GetBook(bookB.WorkID)
					equal(t, ok, true)
					equal(t, gotB.ID, bookB.ID)
					equal(t, gotB.Status, model.StatusTBR) // Book was nil, so untouched!
					txtB, ok := v.BookText(bookB.ID)
					equal(t, ok, true)
					equal(t, txtB.ReviewText, "Review attached explicitly to existing Book B")
					var readsB []model.ReadThrough
					v.ReadThroughs(bookB.ID, func(r model.ReadThrough) bool {
						readsB = append(readsB, r)
						return true
					})
					equal(t, len(readsB), 1)
					equal(t, readsB[0].UserBookID, bookB.ID)

					// Verify Existing Book C was updated with its own Text & Read.
					gotC, ok := v.GetBook(bookC.WorkID)
					equal(t, ok, true)
					equal(t, gotC.ID, bookC.ID)
					equal(t, gotC.Status, model.StatusFinished)
					equal(t, gotC.Rating, model.Rating(20))
					txtC, ok := v.BookText(bookC.ID)
					equal(t, ok, true)
					equal(t, txtC.ReviewText, "Review attached to updated Book C")
					var readsC []model.ReadThrough
					v.ReadThroughs(bookC.ID, func(r model.ReadThrough) bool {
						readsC = append(readsC, r)
						return true
					})
					equal(t, len(readsC), 1)
					equal(t, readsC[0].UserBookID, bookC.ID)

					// Verify New Book D got its own ID, Text, and 2 Reads.
					gotD, ok := v.GetBook(wD.ID)
					equal(t, ok, true)
					if seenIDs[gotD.ID] || gotD.ID == bookB.ID || gotD.ID == bookC.ID {
						t.Fatalf("Book D ID %d collided with earlier book", gotD.ID)
					}
					txtD, ok := v.BookText(gotD.ID)
					equal(t, ok, true)
					equal(t, txtD.ReviewText, "Review for new Book D")
					var readsD []model.ReadThrough
					v.ReadThroughs(gotD.ID, func(r model.ReadThrough) bool {
						readsD = append(readsD, r)
						return true
					})
					equal(t, len(readsD), 2)
					for _, rd := range readsD {
						equal(t, rd.UserBookID, gotD.ID)
						equal(t, rd.WorkID, wD.ID)
					}

					// Verify all 15 ImportRows persisted cleanly without aliasing.
					var rowCount int
					v.ImportRows(job.ID, func(r model.ImportRow) bool {
						if r.RowIndex == 1 {
							equal(t, r.RawTitle, works[0].Title)
						}
						rowCount++
						return true
					})
					equal(t, rowCount, 15)
					return nil
				}))
				check(t, st.VerifyInvariants())
			}

			verifyState(s)
			check(t, s.Close())

			// Reopen from WAL and verify.
			rs := capture(Open(dir, Options{DisableSync: disableSync})).must(t)
			verifyState(rs)
			// Compact to PZU1 v2 snapshot and reopen again.
			check(t, rs.Compact())
			check(t, rs.Close())

			if _, err := VerifyBackup(dir); err != nil {
				t.Fatalf("VerifyBackup after Compact: %v", err)
			}
			if _, err := VerifyBackupStructural(dir); err != nil {
				t.Fatalf("VerifyBackupStructural after Compact: %v", err)
			}
			cs := capture(Open(dir, Options{DisableSync: disableSync})).must(t)
			verifyState(cs)
			check(t, cs.Close())
		})
	}
}

func TestImportBatchValidationAndRejections(t *testing.T) {
	dir := t.TempDir()
	s, u, works, job := makeImportTestFixture(t, dir, Options{DisableSync: true}, 25)
	defer func() { check(t, s.Close()) }()

	u2 := capture(s.CreateUser(model.User{
		Key:         "other-user",
		Handle:      "otheruser",
		DisplayName: "Other User",
		Email:       "other@example.com",
		CreatedAt:   1700000002,
	})).must(t)

	existingBook := capture(s.PutUserBook(u.ID, model.UserBook{
		WorkID: works[0].ID,
		Status: model.StatusReading,
	})).must(t)
	otherExistingBook := capture(s.PutUserBook(u.ID, model.UserBook{
		WorkID: works[1].ID,
		Status: model.StatusTBR,
	})).must(t)

	cases := []struct {
		name    string
		batch   ImportBatchCommit
		wantErr error
	}{
		{
			name: "book_nil_with_zero_text_book_id",
			batch: ImportBatchCommit{
				Books: []ImportBookCommit{
					{Book: &model.UserBook{WorkID: works[2].ID, Status: model.StatusReading}},
					{Book: nil, Text: &model.UserBookText{UserBookID: 0, ReviewText: "must not leak"}},
				},
			},
			wantErr: ErrInvalid,
		},
		{
			name: "book_nil_with_zero_read_book_id",
			batch: ImportBatchCommit{
				Books: []ImportBookCommit{
					{Book: &model.UserBook{WorkID: works[2].ID, Status: model.StatusReading}},
					{Book: nil, Reads: []model.ReadThrough{{UserBookID: 0, WorkID: works[2].ID, Outcome: model.OutcomeFinished}}},
				},
			},
			wantErr: ErrInvalid,
		},
		{
			name: "book_nil_mismatched_text_and_read_book_id",
			batch: ImportBatchCommit{
				Books: []ImportBookCommit{
					{
						Book:  nil,
						Text:  &model.UserBookText{UserBookID: existingBook.ID, ReviewText: "a"},
						Reads: []model.ReadThrough{{UserBookID: otherExistingBook.ID, WorkID: otherExistingBook.WorkID, Outcome: model.OutcomeFinished}},
					},
				},
			},
			wantErr: ErrInvalid,
		},
		{
			name: "new_book_with_explicit_nonzero_text_book_id",
			batch: ImportBatchCommit{
				Books: []ImportBookCommit{
					{
						Book: &model.UserBook{ID: 0, WorkID: works[2].ID, Status: model.StatusReading},
						Text: &model.UserBookText{UserBookID: existingBook.ID, ReviewText: "wrong parent"},
					},
				},
			},
			wantErr: ErrInvalid,
		},
		{
			name: "new_book_with_explicit_nonzero_read_book_id",
			batch: ImportBatchCommit{
				Books: []ImportBookCommit{
					{
						Book:  &model.UserBook{ID: 0, WorkID: works[2].ID, Status: model.StatusReading},
						Reads: []model.ReadThrough{{UserBookID: existingBook.ID, WorkID: works[2].ID, Outcome: model.OutcomeFinished}},
					},
				},
			},
			wantErr: ErrInvalid,
		},
		{
			name: "existing_book_with_zero_text_book_id",
			batch: ImportBatchCommit{
				Books: []ImportBookCommit{
					{
						Book: &existingBook,
						Text: &model.UserBookText{UserBookID: 0, ReviewText: "missing explicit id"},
					},
				},
			},
			wantErr: ErrInvalid,
		},
		{
			name: "existing_book_with_mismatched_text_book_id",
			batch: ImportBatchCommit{
				Books: []ImportBookCommit{
					{
						Book: &existingBook,
						Text: &model.UserBookText{UserBookID: otherExistingBook.ID, ReviewText: "wrong id"},
					},
				},
			},
			wantErr: ErrInvalid,
		},
		{
			name: "existing_book_with_mismatched_read_book_id",
			batch: ImportBatchCommit{
				Books: []ImportBookCommit{
					{
						Book:  &existingBook,
						Reads: []model.ReadThrough{{UserBookID: otherExistingBook.ID, WorkID: existingBook.WorkID, Outcome: model.OutcomeFinished}},
					},
				},
			},
			wantErr: ErrInvalid,
		},
		{
			name: "mismatched_read_work_id_new_book",
			batch: ImportBatchCommit{
				Books: []ImportBookCommit{
					{
						Book:  &model.UserBook{WorkID: works[2].ID, Status: model.StatusReading},
						Reads: []model.ReadThrough{{WorkID: works[3].ID, Outcome: model.OutcomeFinished}},
					},
				},
			},
			wantErr: ErrInvalid,
		},
		{
			name: "mismatched_read_work_id_existing_book",
			batch: ImportBatchCommit{
				Books: []ImportBookCommit{
					{
						Book:  &existingBook,
						Reads: []model.ReadThrough{{UserBookID: existingBook.ID, WorkID: works[3].ID, Outcome: model.OutcomeFinished}},
					},
				},
			},
			wantErr: ErrInvalid,
		},
		{
			name: "cross_user_book",
			batch: ImportBatchCommit{
				Books: []ImportBookCommit{
					{Book: &model.UserBook{UserID: u2.ID, WorkID: works[2].ID, Status: model.StatusReading}},
				},
			},
			wantErr: ErrForbidden,
		},
		{
			name: "cross_user_read",
			batch: ImportBatchCommit{
				Books: []ImportBookCommit{
					{
						Book:  &model.UserBook{WorkID: works[2].ID, Status: model.StatusReading},
						Reads: []model.ReadThrough{{UserID: u2.ID, WorkID: works[2].ID, Outcome: model.OutcomeFinished}},
					},
				},
			},
			wantErr: ErrForbidden,
		},
		{
			name: "cross_user_row",
			batch: ImportBatchCommit{
				Rows: []model.ImportRow{{JobID: job.ID, RowIndex: 1, UserID: u2.ID, Status: model.ImportRowPending}},
			},
			wantErr: ErrForbidden,
		},
		{
			name: "invalid_shelf_slot",
			batch: ImportBatchCommit{
				Shelves: []model.UserShelf{{Slot: 64, Name: "Too High"}},
			},
			wantErr: ErrInvalid,
		},
		{
			name: "invalid_shelf_empty_name",
			batch: ImportBatchCommit{
				Shelves: []model.UserShelf{{Slot: 0, Name: "   "}},
			},
			wantErr: ErrInvalid,
		},
		{
			// M1/L3 regression: staged duplicate-key detection MUST remain active past index 8
			// (op 16 collides with op 15, both strictly beyond inline capacity).
			name: "duplicate_work_id_beyond_8_ops",
			batch: func() ImportBatchCommit {
				b := ImportBatchCommit{}
				for i := range 15 {
					b.Books = append(b.Books, ImportBookCommit{
						Book: &model.UserBook{WorkID: works[2+i].ID, Status: model.StatusReading},
					})
				}
				// 16th book collides with 15th book's WorkID!
				b.Books = append(b.Books, ImportBookCommit{
					Book: &model.UserBook{WorkID: works[2+14].ID, Status: model.StatusReading},
				})
				return b
			}(),
			wantErr: ErrConflict,
		},
		{
			// M1/L3 regression: staged shelf-name conflict detection MUST remain active past index 8
			// (op 16 collides with op 15, both strictly beyond inline capacity).
			name: "duplicate_shelf_name_beyond_8_ops",
			batch: func() ImportBatchCommit {
				b := ImportBatchCommit{}
				for i := range 15 {
					b.Shelves = append(b.Shelves, model.UserShelf{
						Slot: uint8(i),
						Name: fmt.Sprintf("Shelf %d", i),
					})
				}
				// 16th shelf duplicates 15th shelf's (slot 14) normalized name!
				b.Shelves = append(b.Shelves, model.UserShelf{
					Slot: 15,
					Name: "  shelf 14  ",
				})
				return b
			}(),
			wantErr: ErrConflict,
		},
		{
			// Exceeding maxPayload (16 MiB) in one batch must fail cleanly with zero mutations.
			name: "exceeds_max_payload",
			batch: ImportBatchCommit{
				Rows: []model.ImportRow{
					{JobID: job.ID, RowIndex: 1, Status: model.ImportRowPending, RawJSON: strings.Repeat("a", 9<<20)},
					{JobID: job.ID, RowIndex: 2, Status: model.ImportRowPending, RawJSON: strings.Repeat("b", 9<<20)},
				},
			},
			wantErr: ErrInvalid,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lsnBefore := s.LSN()
			walBefore := s.WALBytes()
			maxBookBefore := s.maxBookIDAtomic.Load()
			maxReadBefore := s.maxReadIDAtomic.Load()

			expect(t, s.CommitImportBatch(u.ID, tc.batch), tc.wantErr)

			equal(t, s.LSN(), lsnBefore)
			equal(t, s.WALBytes(), walBefore)
			equal(t, s.maxBookIDAtomic.Load(), maxBookBefore)
			equal(t, s.maxReadIDAtomic.Load(), maxReadBefore)
		})
	}

	// Verify only the two seeded books exist and zero shelves/rows/texts leaked.
	check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
		var books int
		v.Books(func(b model.UserBook) bool {
			books++
			return true
		})
		equal(t, books, 2)
		equal(t, len(v.Shelves()), 0)
		var rows int
		v.ImportRows(job.ID, func(r model.ImportRow) bool {
			rows++
			return true
		})
		equal(t, rows, 0)
		return nil
	}))
	check(t, s.VerifyInvariants())
}

func TestImportBatchColdHydrationAndCompaction(t *testing.T) {
	dir := t.TempDir()
	opts := Options{DisableSync: true, MaxResidentUsers: 1}
	s, u1, works, job1 := makeImportTestFixture(t, dir, opts, 25)

	u2 := capture(s.CreateUser(model.User{
		Key:         "cold-user-2",
		Handle:      "colduser2",
		DisplayName: "Cold User 2",
		Email:       "cold2@example.com",
		CreatedAt:   1700000003,
	})).must(t)

	// Commit a 20-book + 20-row atomic opBatch for u1.
	batch1 := ImportBatchCommit{
		Shelves: []model.UserShelf{{Slot: 0, Name: "Cold Test"}},
	}
	for i := range 10 {
		w := works[i]
		b := model.UserBook{WorkID: w.ID, Status: model.StatusFinished, Shelves: 1}
		txt := model.UserBookText{ReviewText: fmt.Sprintf("cold-rev-%d", i)}
		batch1.Books = append(batch1.Books, ImportBookCommit{
			Book:  &b,
			Text:  &txt,
			Reads: []model.ReadThrough{{WorkID: w.ID, Outcome: model.OutcomeFinished, EndedDate: model.Date(20250101)}},
		})
		batch1.Rows = append(batch1.Rows, model.ImportRow{
			JobID:          job1.ID,
			RowIndex:       uint32(i + 1),
			Status:         model.ImportRowMatched,
			RawTitle:       w.Title,
			ResolvedWorkID: w.ID,
		})
	}
	check(t, s.CommitImportBatch(u1.ID, batch1))

	// Compact so u1 is flushed to PZU1, then touch u2 to evict u1 to cold under MaxResidentUsers: 1.
	check(t, s.Compact())
	_ = capture(s.PutUserBook(u2.ID, model.UserBook{WorkID: works[24].ID, Status: model.StatusReading})).must(t)

	// Now commit a second large opBatch to u1 while u1 is cold (forcing live cold hydration!).
	rows2 := make([]model.ImportRow, 20)
	for i := range rows2 {
		rows2[i] = model.ImportRow{
			JobID:    job1.ID,
			RowIndex: uint32(11 + i),
			Status:   model.ImportRowPending,
			RawTitle: fmt.Sprintf("After Cold %d", i),
		}
	}
	check(t, s.PutImportRows(u1.ID, rows2))
	check(t, s.Close())

	// Reopen with MaxResidentUsers: 1 so recovery hydrates cold u1 from PZU1 + replays the 20-op WAL batch!
	if _, err := VerifyBackup(dir); err != nil {
		t.Fatalf("VerifyBackup: %v", err)
	}
	if _, err := VerifyBackupStructural(dir); err != nil {
		t.Fatalf("VerifyBackupStructural: %v", err)
	}
	rs := capture(Open(dir, opts)).must(t)
	defer func() { check(t, rs.Close()) }()

	check(t, rs.ViewLibrary(u1.ID, func(v LibraryView) error {
		var books, rows int
		v.Books(func(b model.UserBook) bool {
			books++
			return true
		})
		v.ImportRows(job1.ID, func(r model.ImportRow) bool {
			rows++
			return true
		})
		equal(t, books, 10)
		equal(t, rows, 30)
		return nil
	}))
	check(t, rs.VerifyInvariants())
}

func TestImportBatchCrashAtomicityLargeFrame(t *testing.T) {
	// 1. Truncated large opBatch WAL frame leaves zero partial records on Open.
	t.Run("truncated_large_opBatch", func(t *testing.T) {
		dir := t.TempDir()
		s, u, works, job := makeImportTestFixture(t, dir, Options{DisableSync: true}, 20)
		check(t, s.Compact())
		baseLSN := s.LSN()

		batch := ImportBatchCommit{
			Shelves: []model.UserShelf{{Slot: 0, Name: "Truncated Shelf"}},
		}
		for i := range 15 {
			w := works[i]
			b := model.UserBook{WorkID: w.ID, Status: model.StatusFinished, Shelves: 1}
			txt := model.UserBookText{ReviewText: fmt.Sprintf("review-%d", i)}
			batch.Books = append(batch.Books, ImportBookCommit{
				Book:  &b,
				Text:  &txt,
				Reads: []model.ReadThrough{{WorkID: w.ID, Outcome: model.OutcomeFinished, EndedDate: model.Date(20250101)}},
			})
			batch.Rows = append(batch.Rows, model.ImportRow{
				JobID:          job.ID,
				RowIndex:       uint32(i + 1),
				Status:         model.ImportRowMatched,
				RawTitle:       w.Title,
				ResolvedWorkID: w.ID,
			})
		}
		check(t, s.CommitImportBatch(u.ID, batch))
		check(t, s.Close())

		fullWAL, err := os.ReadFile(filepath.Join(dir, "wal.log"))
		check(t, err)
		equal(t, fullWAL[5], opBatch)

		// Test several truncation offsets inside the large opBatch frame (header, mid-payload, CRC).
		for _, cut := range []int{1, walHeader - 1, walHeader + 10, len(fullWAL) / 2, len(fullWAL) - 1} {
			cutDir := t.TempDir()
			copyStoreFiles(t, dir, cutDir)
			check(t, os.WriteFile(filepath.Join(cutDir, "wal.log"), fullWAL[:cut], 0o600))

			rs := capture(Open(cutDir, Options{DisableSync: true})).must(t)
			equal(t, rs.LSN(), baseLSN)
			check(t, rs.ViewLibrary(u.ID, func(v LibraryView) error {
				equal(t, len(v.Shelves()), 0)
				var books, rows int
				v.Books(func(b model.UserBook) bool { books++; return true })
				v.ImportRows(job.ID, func(r model.ImportRow) bool { rows++; return true })
				equal(t, books, 0)
				equal(t, rows, 0)
				return nil
			}))
			check(t, rs.VerifyInvariants())
			check(t, rs.Close())
		}
	})

	// 2. Valid-CRC semantic failure in the final (20th) sub-op of a large opBatch
	// leaves zero partial records published on Open, VerifyBackup, and SalvageDir.
	t.Run("final_subop_semantic_failure", func(t *testing.T) {
		baseDir := t.TempDir()
		s, u, works, job := makeImportTestFixture(t, baseDir, Options{DisableSync: true}, 25)
		check(t, s.Compact())
		baseLSN := s.LSN()
		check(t, s.Close())

		encBook := func(id, uid, wid uint32) []byte {
			b, err := encode(nil, &model.UserBook{ID: id, UserID: uid, WorkID: wid, Status: model.StatusReading})
			check(t, err)
			return b
		}
		encRow := func(jobID, rowIdx, uid, wid uint32) []byte {
			b, err := encode(nil, &model.ImportRow{
				JobID:          jobID,
				RowIndex:       rowIdx,
				UserID:         uid,
				Status:         model.ImportRowMatched,
				RawTitle:       "title",
				ResolvedWorkID: wid,
			})
			check(t, err)
			return b
		}

		// Pack 19 valid new books + 1 final opImportRow referencing nonexistent WorkID 999999.
		var subs []rawBatchSubOp
		for i := range 19 {
			subs = append(subs, rawBatchSubOp{
				op:      opBook,
				payload: encBook(uint32(i+1), u.ID, works[i].ID),
			})
		}
		subs = append(subs, rawBatchSubOp{
			op:      opImportRow,
			payload: encRow(job.ID, 1, u.ID, 999999), // semantic failure on 20th sub-op!
		})

		payload := binary.AppendUvarint(nil, uint64(len(subs)))
		for _, sub := range subs {
			payload = append(payload, sub.op)
			payload = binary.AppendUvarint(payload, uint64(len(sub.payload)))
			payload = append(payload, sub.payload...)
		}

		dir := t.TempDir()
		copyStoreFiles(t, baseDir, dir)
		frame := makeRawWALFrame(opBatch, baseLSN+1, payload)
		check(t, os.WriteFile(filepath.Join(dir, "wal.log"), frame, 0o600))

		if _, err := Open(dir, Options{DisableSync: true}); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("Open: got %v, want ErrCorrupt", err)
		}
		if _, err := VerifyBackup(dir); !errors.Is(err, ErrCorrupt) {
			t.Fatalf("VerifyBackup: got %v, want ErrCorrupt", err)
		}

		salvDir := filepath.Join(t.TempDir(), "salv")
		srep, err := SalvageDir(dir, salvDir)
		check(t, err)
		equal(t, srep.RecoveredLSN, baseLSN)
		equal(t, srep.StoppedAtOffset, int64(0))

		rs := capture(Open(salvDir, Options{DisableSync: true})).must(t)
		defer func() { check(t, rs.Close()) }()
		check(t, rs.ViewLibrary(u.ID, func(v LibraryView) error {
			var books, rows int
			v.Books(func(b model.UserBook) bool { books++; return true })
			v.ImportRows(job.ID, func(r model.ImportRow) bool { rows++; return true })
			equal(t, books, 0)
			equal(t, rows, 0)
			return nil
		}))
		check(t, rs.VerifyInvariants())
	})
}

func TestImportRowWALBytesEstimateUpperBound(t *testing.T) {
	dir := t.TempDir()
	s, u, works, job := makeImportTestFixture(t, dir, Options{DisableSync: true}, 2)
	defer func() { check(t, s.Close()) }()

	rows := make([]model.ImportRow, maxBatchOps)
	var sumEst uint64 = binary.MaxVarintLen64
	for i := range rows {
		rows[i] = model.ImportRow{
			JobID:          job.ID,
			RowIndex:       uint32(i + 1),
			Status:         model.ImportRowMatched,
			RawTitle:       fmt.Sprintf("Title %d %s", i, strings.Repeat("x", 40)),
			RawAuthor:      "Author Name",
			RawISBN:        "9780123456789",
			RawFormat:      "paperback",
			RawStatus:      "read",
			RawJSON:        fmt.Sprintf(`{"index":%d,"note":"%s"}`, i, strings.Repeat("z", 100)),
			ResolvedWorkID: works[i%len(works)].ID,
		}
		sumEst += EstimateImportRowWALBytes(rows[i])
	}

	walBefore := s.WALBytes()
	check(t, s.PutImportRows(u.ID, rows))
	actualPayload := uint64(s.WALBytes()-walBefore) - walHeader - crcSize
	if actualPayload > sumEst {
		t.Fatalf("actual 256-row opBatch payload %d exceeded sum of EstimateImportRowWALBytes %d", actualPayload, sumEst)
	}
}

// H1 regression: explicit parent IDs in a Book == nil group MUST require a
// committed UserBook and never silently attach to a newly staged book allocated
// earlier in the same CommitImportBatch.
func TestImportBatchExplicitParentCannotAttachToStagedBook(t *testing.T) {
	for _, disableSync := range []bool{false, true} {
		modeName := "sync"
		if disableSync {
			modeName = "nosync"
		}
		t.Run(modeName, func(t *testing.T) {
			t.Run("empty_library_text_bypass_rejected", func(t *testing.T) {
				dir := t.TempDir()
				s, u, works, _ := makeImportTestFixture(t, dir, Options{DisableSync: disableSync}, 4)
				defer func() { check(t, s.Close()) }()

				lsnBefore := s.LSN()
				walBefore := s.WALBytes()
				maxBookBefore := s.maxBookIDAtomic.Load()
				maxReadBefore := s.maxReadIDAtomic.Load()

				batch := ImportBatchCommit{
					Books: []ImportBookCommit{
						{
							Book: &model.UserBook{WorkID: works[0].ID, Status: model.StatusReading},
							Text: &model.UserBookText{ReviewText: "A"},
						},
						{
							Book: nil,
							Text: &model.UserBookText{UserBookID: 1, ReviewText: "B"},
						},
					},
				}
				expect(t, s.CommitImportBatch(u.ID, batch), ErrNotFound)
				equal(t, s.LSN(), lsnBefore)
				equal(t, s.WALBytes(), walBefore)
				equal(t, s.maxBookIDAtomic.Load(), maxBookBefore)
				equal(t, s.maxReadIDAtomic.Load(), maxReadBefore)

				check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
					var books int
					v.Books(func(b model.UserBook) bool { books++; return true })
					equal(t, books, 0)
					_, ok := v.BookText(1)
					equal(t, ok, false)
					return nil
				}))
				check(t, s.VerifyInvariants())
			})

			t.Run("empty_library_read_bypass_rejected", func(t *testing.T) {
				dir := t.TempDir()
				s, u, works, _ := makeImportTestFixture(t, dir, Options{DisableSync: disableSync}, 4)
				defer func() { check(t, s.Close()) }()

				lsnBefore := s.LSN()
				walBefore := s.WALBytes()
				maxBookBefore := s.maxBookIDAtomic.Load()
				maxReadBefore := s.maxReadIDAtomic.Load()

				batch := ImportBatchCommit{
					Books: []ImportBookCommit{
						{
							Book: &model.UserBook{WorkID: works[0].ID, Status: model.StatusReading},
							Text: &model.UserBookText{ReviewText: "A"},
						},
						{
							Book: nil,
							Reads: []model.ReadThrough{
								{UserBookID: 1, WorkID: works[0].ID, Outcome: model.OutcomeFinished, EndedDate: model.Date(20250101)},
							},
						},
					},
				}
				expect(t, s.CommitImportBatch(u.ID, batch), ErrNotFound)
				equal(t, s.LSN(), lsnBefore)
				equal(t, s.WALBytes(), walBefore)
				equal(t, s.maxBookIDAtomic.Load(), maxBookBefore)
				equal(t, s.maxReadIDAtomic.Load(), maxReadBefore)

				check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
					var books, reads int
					v.Books(func(b model.UserBook) bool { books++; return true })
					v.ReadThroughs(1, func(r model.ReadThrough) bool { reads++; return true })
					equal(t, books, 0)
					equal(t, reads, 0)
					return nil
				}))
				check(t, s.VerifyInvariants())
			})

			t.Run("nonempty_library_staged_id_rejected_committed_id_allowed", func(t *testing.T) {
				dir := t.TempDir()
				s, u, works, _ := makeImportTestFixture(t, dir, Options{DisableSync: disableSync}, 4)
				defer func() { check(t, s.Close()) }()

				committed := capture(s.PutUserBook(u.ID, model.UserBook{
					WorkID: works[0].ID,
					Status: model.StatusTBR,
				})).must(t)
				equal(t, committed.ID, uint32(1))

				// Targeting newly staged book ID 2 via Book == nil MUST fail for both Text and Read.
				expect(t, s.CommitImportBatch(u.ID, ImportBatchCommit{
					Books: []ImportBookCommit{
						{
							Book: &model.UserBook{WorkID: works[1].ID, Status: model.StatusReading},
							Text: &model.UserBookText{ReviewText: "A"},
						},
						{
							Book: nil,
							Text: &model.UserBookText{UserBookID: 2, ReviewText: "B"},
						},
					},
				}), ErrNotFound)

				expect(t, s.CommitImportBatch(u.ID, ImportBatchCommit{
					Books: []ImportBookCommit{
						{
							Book: &model.UserBook{WorkID: works[1].ID, Status: model.StatusReading},
							Text: &model.UserBookText{ReviewText: "A"},
						},
						{
							Book:  nil,
							Reads: []model.ReadThrough{{UserBookID: 2, WorkID: works[1].ID, Outcome: model.OutcomeFinished}},
						},
					},
				}), ErrNotFound)

				// Targeting committed book ID 1 via Book == nil right after creating new book ID 2 MUST succeed.
				check(t, s.CommitImportBatch(u.ID, ImportBatchCommit{
					Books: []ImportBookCommit{
						{
							Book: &model.UserBook{WorkID: works[1].ID, Status: model.StatusReading},
							Text: &model.UserBookText{ReviewText: "A"},
						},
						{
							Book:  nil,
							Text:  &model.UserBookText{UserBookID: committed.ID, ReviewText: "committed-B"},
							Reads: []model.ReadThrough{{UserBookID: committed.ID, WorkID: committed.WorkID, Outcome: model.OutcomeFinished}},
						},
					},
				}))

				check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
					txt1, ok := v.BookText(committed.ID)
					equal(t, ok, true)
					equal(t, txt1.ReviewText, "committed-B")
					b2, ok := v.GetBook(works[1].ID)
					equal(t, ok, true)
					txt2, ok := v.BookText(b2.ID)
					equal(t, ok, true)
					equal(t, txt2.ReviewText, "A")
					var r1, r2 int
					v.ReadThroughs(committed.ID, func(r model.ReadThrough) bool { r1++; return true })
					v.ReadThroughs(b2.ID, func(r model.ReadThrough) bool { r2++; return true })
					equal(t, r1, 1)
					equal(t, r2, 0)
					return nil
				}))
				check(t, s.VerifyInvariants())
			})
		})
	}
}

// L3 regression: verify late parent references beyond inline capacity (>8 ops)
// and clean rollback with zero leaked IDs or links when a failure is injected
// after >8 allocations and parent links.
func TestImportBatchLateStageParentRefAndRollbackBeyond8Ops(t *testing.T) {
	t.Run("late_parent_reference_beyond_8_ops", func(t *testing.T) {
		dir := t.TempDir()
		s, u, works, _ := makeImportTestFixture(t, dir, Options{DisableSync: true}, 20)

		// Stage 12 brand-new books (overflowing both booksInline[4] and inlineBatchOps=8),
		// then link a ReadThrough -> ProgressLog -> ProgressNote + UserBookText onto the
		// 12th staged book in the same atomic opBatch frame.
		books := make([]model.UserBook, 12)
		ops := make([]batchSubOp, 0, 16)
		for i := range books {
			books[i] = model.UserBook{
				UserID: u.ID,
				WorkID: works[i].ID,
				Status: model.StatusReading,
			}
			ops = append(ops, batchSubOp{op: opBook, record: &books[i]})
		}
		lateRead := model.ReadThrough{
			UserID:  u.ID,
			WorkID:  works[11].ID,
			Outcome: model.OutcomeFinished,
		}
		lateLog := logRecord{
			user: u.ID,
			ProgressLog: model.ProgressLog{
				LoggedAt: 1700001000,
				Unit:     model.UnitPages,
				Value:    120,
			},
		}
		lateNote := progressNoteRecord{user: u.ID, note: model.ProgressNote{Text: "late-stage note past 8 ops"}}
		lateText := bookTextRecord{
			user:         u.ID,
			UserBookText: model.UserBookText{ReviewText: "late-stage review past 8 ops"},
		}
		ops = append(ops,
			batchSubOp{op: opRead, record: &lateRead, linkParent: linkBookToRead},
			batchSubOp{op: opLog, record: &lateLog, linkParent: linkReadToLog},
			batchSubOp{op: opProgressNote, record: &lateNote, linkParent: linkLogToNote},
			batchSubOp{op: opUserBookText, record: &lateText, linkParent: linkBookToText},
		)

		check(t, s.putBatchForUser(u.ID, ops))
		equal(t, books[11].ID, uint32(12))
		equal(t, lateRead.UserBookID, books[11].ID)
		equal(t, lateLog.ReadThroughID, lateRead.ID)
		equal(t, lateNote.id, lateLog.ID)
		equal(t, lateText.UserBookID, books[11].ID)
		check(t, s.VerifyInvariants())
		check(t, s.Close())

		// Reopen from WAL to prove recovery phase-1 staging also resolves the late parent chain.
		rs := capture(Open(dir, Options{DisableSync: true})).must(t)
		defer func() { check(t, rs.Close()) }()
		check(t, rs.ViewLibrary(u.ID, func(v LibraryView) error {
			b12, ok := v.GetBook(works[11].ID)
			equal(t, ok, true)
			equal(t, b12.ID, uint32(12))
			txt, ok := v.BookText(b12.ID)
			equal(t, ok, true)
			equal(t, txt.ReviewText, "late-stage review past 8 ops")
			var rds []model.ReadThrough
			v.ReadThroughs(b12.ID, func(r model.ReadThrough) bool {
				rds = append(rds, r)
				return true
			})
			equal(t, len(rds), 1)
			var logs []model.ProgressLog
			v.ProgressLogs(rds[0].ID, func(l model.ProgressLog) bool {
				logs = append(logs, l)
				return true
			})
			equal(t, len(logs), 1)
			note, ok := v.ProgressNote(logs[0].ID)
			equal(t, ok, true)
			equal(t, note, "late-stage note past 8 ops")
			return nil
		}))
		check(t, rs.VerifyInvariants())
	})

	t.Run("staging_failure_after_8_allocations_and_links_rolls_back_cleanly", func(t *testing.T) {
		dir := t.TempDir()
		s, u, works, _ := makeImportTestFixture(t, dir, Options{DisableSync: true}, 20)
		defer func() { check(t, s.Close()) }()

		lsnBefore := s.LSN()
		walBefore := s.WALBytes()

		// 12 new books + 12 linked reads + 12 linked texts = 36 ops (> 8 allocations & links),
		// followed by a 13th book colliding with the 12th book's WorkID (late overflow conflict).
		books := make([]model.UserBook, 12)
		reads := make([]model.ReadThrough, 12)
		texts := make([]bookTextRecord, 12)
		ops := make([]batchSubOp, 0, 37)
		for i := range 12 {
			books[i] = model.UserBook{UserID: u.ID, WorkID: works[i].ID, Status: model.StatusFinished}
			reads[i] = model.ReadThrough{UserID: u.ID, WorkID: works[i].ID, Outcome: model.OutcomeFinished}
			texts[i] = bookTextRecord{user: u.ID, UserBookText: model.UserBookText{ReviewText: fmt.Sprintf("r-%d", i)}}
			ops = append(ops,
				batchSubOp{op: opBook, record: &books[i]},
				batchSubOp{op: opRead, record: &reads[i], linkParent: linkBookToRead},
				batchSubOp{op: opUserBookText, record: &texts[i], linkParent: linkBookToText},
			)
		}
		colliding := model.UserBook{UserID: u.ID, WorkID: works[11].ID, Status: model.StatusReading}
		ops = append(ops, batchSubOp{op: opBook, record: &colliding})

		expect(t, s.putBatchForUser(u.ID, ops), ErrConflict)

		// Every speculative ID and linked parent ID across inline + overflow MUST be reset to 0!
		for i := range 12 {
			equal(t, books[i].ID, uint32(0))
			equal(t, reads[i].ID, uint32(0))
			equal(t, reads[i].UserBookID, uint32(0))
			equal(t, texts[i].UserBookID, uint32(0))
		}
		equal(t, colliding.ID, uint32(0))
		equal(t, s.LSN(), lsnBefore)
		equal(t, s.WALBytes(), walBefore)
		equal(t, s.maxBookIDAtomic.Load(), uint32(0))
		equal(t, s.maxReadIDAtomic.Load(), uint32(0))

		// Subsequent valid commit starts cleanly at ID 1 with zero gaps or leaked state.
		created := capture(s.PutUserBook(u.ID, model.UserBook{WorkID: works[0].ID, Status: model.StatusReading})).must(t)
		equal(t, created.ID, uint32(1))
		check(t, s.VerifyInvariants())
	})

	t.Run("wal_flush_fault_after_8_allocations_and_links_rolls_back_cleanly", func(t *testing.T) {
		for _, disableSync := range []bool{false, true} {
			modeName := "sync"
			if disableSync {
				modeName = "nosync"
			}
			t.Run(modeName, func(t *testing.T) {
				dir := t.TempDir()
				s, u, works, _ := makeImportTestFixture(t, dir, Options{DisableSync: disableSync}, 20)

				lsnBefore := s.LSN()
				walBefore := s.WALBytes()
				faultErr := errors.New("injected wal write failure after >8 ops")

				s.walMu.Lock()
				s.fault = func(point string) error {
					if point == "wal.write" {
						return faultErr
					}
					return nil
				}
				s.walMu.Unlock()

				books := make([]model.UserBook, 12)
				reads := make([]model.ReadThrough, 12)
				texts := make([]bookTextRecord, 12)
				ops := make([]batchSubOp, 0, 36)
				for i := range 12 {
					books[i] = model.UserBook{UserID: u.ID, WorkID: works[i].ID, Status: model.StatusFinished}
					reads[i] = model.ReadThrough{UserID: u.ID, WorkID: works[i].ID, Outcome: model.OutcomeFinished}
					texts[i] = bookTextRecord{user: u.ID, UserBookText: model.UserBookText{ReviewText: fmt.Sprintf("f-%d", i)}}
					ops = append(ops,
						batchSubOp{op: opBook, record: &books[i]},
						batchSubOp{op: opRead, record: &reads[i], linkParent: linkBookToRead},
						batchSubOp{op: opUserBookText, record: &texts[i], linkParent: linkBookToText},
					)
				}

				if err := s.putBatchForUser(u.ID, ops); !errors.Is(err, faultErr) {
					t.Fatalf("putBatchForUser: got %v, want %v", err, faultErr)
				}

				s.walMu.Lock()
				s.fault = nil
				s.walMu.Unlock()

				// Every allocated ID and linked parent ID across all 36 ops must be rolled back to 0.
				for i := range 12 {
					equal(t, books[i].ID, uint32(0))
					equal(t, reads[i].ID, uint32(0))
					equal(t, reads[i].UserBookID, uint32(0))
					equal(t, texts[i].UserBookID, uint32(0))
				}
				equal(t, s.LSN(), lsnBefore)
				equal(t, s.WALBytes(), walBefore)
				equal(t, s.maxBookIDAtomic.Load(), uint32(0))
				equal(t, s.maxReadIDAtomic.Load(), uint32(0))
				check(t, s.ViewLibrary(u.ID, func(v LibraryView) error {
					var count int
					v.Books(func(b model.UserBook) bool { count++; return true })
					equal(t, count, 0)
					return nil
				}))
				check(t, s.Close())
			})
		}
	})
}
