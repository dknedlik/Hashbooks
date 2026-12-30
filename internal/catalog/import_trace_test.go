package catalog

import (
	"testing"

	"hashbooks/internal/model"
)

func TestImportTraceBucket(t *testing.T) {
	input := model.Edition{ISBN10: "0141439513"}
	r := importMatchResult{route: "l1_identifier", ed: model.Edition{ISBN13: "9780141439518"}, work: model.Work{ID: 12}, status: model.ImportRowMatched}
	if got := importTraceBucket(input, r, 12); got != "l1_isbn.existing" {
		t.Fatal(got)
	}
	r.route = "l2_title"
	if got := importTraceBucket(input, r, 11); got != "l2_title.added" {
		t.Fatal(got)
	}
	r.status = model.ImportRowAmbiguous
	if got := importTraceBucket(input, r, 11); got != "ambiguous" {
		t.Fatal(got)
	}
}
