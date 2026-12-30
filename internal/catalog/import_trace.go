package catalog

import (
	"hashbooks/internal/model"
	"log"
)

// Report resolution paths, not HTTP request counts. Remote-stage results may
// reuse local data. Dense work IDs identify works added since this run began,
// including any concurrent additions. Never log book or account identifiers.
func traceImport(job uint32, rematch bool, before int64, items []parsedImportRow, results []importMatchResult) {
	counts := make(map[string]int)
	for i, r := range results {
		bucket := importTraceBucket(items[i].data.Edition, r, before)
		counts[bucket]++
		log.Printf("hb_import_trace job=%d rematch=%t row=%d result=%s", job, rematch, items[i].row.RowIndex, bucket)
	}
	log.Printf("hb_import_trace job=%d rematch=%t rows=%d initial_works=%d counts=%v", job, rematch, len(items), before, counts)
}

func importTraceBucket(input model.Edition, r importMatchResult, before int64) string {
	switch r.status {
	case model.ImportRowUnmatched:
		return "unmatched"
	case model.ImportRowAmbiguous:
		return "ambiguous"
	case model.ImportRowSkipped:
		return "skipped"
	case model.ImportRowMatched:
	default:
		return "pending"
	}
	path := r.route
	if path == "l1_identifier" {
		for _, isbn := range []string{input.ISBN13, input.ISBN10} {
			if isbn == "" {
				continue
			}
			alt := model.AlternateISBN(isbn)
			if isbn == r.ed.ISBN13 || isbn == r.ed.ISBN10 || alt != "" && (alt == r.ed.ISBN13 || alt == r.ed.ISBN10) {
				path = "l1_isbn"
				break
			}
		}
	}
	if int64(r.work.ID) > before {
		return path + ".added"
	}
	return path + ".existing"
}
