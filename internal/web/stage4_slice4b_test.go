package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func makeValidJPEGWithEXIFAndPolyglot(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			img.SetRGBA(x, y, color.RGBA{
				R: uint8((x * 255) / max(1, w)),
				G: uint8((y * 255) / max(1, h)),
				B: 160,
				A: 255,
			})
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("jpeg.Encode: %v", err)
	}
	raw := buf.Bytes()
	// Inject an APP1 EXIF marker right after SOI (0xff 0xd8) and a trailing polyglot marker after EOI.
	exifPayload := []byte("Exif\x00\x00SENSITIVE_GPS_EXIF_MARKER")
	segLen := uint16(len(exifPayload) + 2)
	var out bytes.Buffer
	out.Write(raw[:2])
	out.Write([]byte{0xff, 0xe1, byte(segLen >> 8), byte(segLen)})
	out.Write(exifPayload)
	out.Write(raw[2:])
	out.WriteString("<script>POLYGLOT_TAIL_SHOULD_BE_STRIPPED</script>")
	return out.Bytes()
}

func makeValidPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		for x := range w {
			a := uint8(255)
			if x < w/4 {
				a = 128 // semi-transparent strip to exercise opaque white compositing
			}
			img.SetNRGBA(x, y, color.NRGBA{
				R: uint8((x * 200) / max(1, w)),
				G: 90,
				B: uint8((y * 200) / max(1, h)),
				A: a,
			})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

// makeMinimalDimensionBombPNG builds a tiny valid PNG header with width x height
// (e.g. 5000x100) so image.DecodeConfig parses the huge dimensions before Decode.
func makeMinimalDimensionBombPNG(width, height uint32) []byte {
	var buf bytes.Buffer
	buf.Write([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
	var ihdr [13]byte
	binary.BigEndian.PutUint32(ihdr[0:4], width)
	binary.BigEndian.PutUint32(ihdr[4:8], height)
	ihdr[8] = 8 // bit depth
	ihdr[9] = 2 // RGB
	writeChunk := func(typ string, data []byte) {
		var lenBuf [4]byte
		binary.BigEndian.PutUint32(lenBuf[:], uint32(len(data)))
		buf.Write(lenBuf[:])
		buf.WriteString(typ)
		buf.Write(data)
		h := crc32.NewIEEE()
		_, _ = h.Write([]byte(typ))
		_, _ = h.Write(data)
		var crcBuf [4]byte
		binary.BigEndian.PutUint32(crcBuf[:], h.Sum32())
		buf.Write(crcBuf[:])
	}
	writeChunk("IHDR", ihdr[:])
	writeChunk("IEND", nil)
	return buf.Bytes()
}

func postMultipartCover(t *testing.T, env *testEnv, path string, fields map[string]string, fileField, fileName string, fileBytes []byte, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	for k, v := range fields {
		if err := mw.WriteField(k, v); err != nil {
			t.Fatalf("WriteField(%s): %v", k, err)
		}
	}
	if fileField != "" {
		fw, err := mw.CreateFormFile(fileField, fileName)
		if err != nil {
			t.Fatalf("CreateFormFile: %v", err)
		}
		if _, err := fw.Write(fileBytes); err != nil {
			t.Fatalf("Write file bytes: %v", err)
		}
	}
	if err := mw.Close(); err != nil {
		t.Fatalf("Close multipart writer: %v", err)
	}
	req := httptest.NewRequest(http.MethodPost, path, &body)
	req.Header.Set("Content-Type", mw.FormDataContentType())
	req.Header.Set("Origin", "http://example.com")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	env.srv.ServeHTTP(rec, req)
	return rec
}

func TestStage4Slice4bSuggestFixWithdrawAndIsolation(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	aliceSID, aliceID := registerAndLogin(t, env, "alice", "alice@example.com")
	bobSID, bobID := registerAndLogin(t, env, "bob", "bob@example.com")
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	work, err := env.st.PutWork(model.Work{
		Key:         "/works/OL44001W",
		Title:       "The Dispossessed",
		Authors:     []string{"Ursula K. Le Guin"},
		Year:        1974,
		MedianPages: 387,
	})
	if err != nil {
		t.Fatalf("PutWork: %v", err)
	}
	refEd, err := env.st.PutEdition(model.Edition{
		WorkID:    work.ID,
		Title:     "The Dispossessed",
		Format:    model.FormatPaperback,
		PageCount: 387,
		Flags:     model.EditionFlagReference,
	})
	if err != nil {
		t.Fatalf("PutEdition: %v", err)
	}
	if _, err := env.svc.AddBook(aliceID, service.AddBookInput{WorkID: work.ID, EditionID: refEd.ID, Status: model.StatusReading}); err != nil {
		t.Fatalf("AddBook alice: %v", err)
	}
	if _, err := env.svc.AddBook(bobID, service.AddBookInput{WorkID: work.ID, EditionID: refEd.ID, Status: model.StatusTBR}); err != nil {
		t.Fatalf("AddBook bob: %v", err)
	}

	// 1. Strict Zero-JS book page renders standalone suggest-fix and submit-cover forms.
	bookRec := env.get(fmt.Sprintf("/book/%d", work.ID), aliceSID, nojs)
	if bookRec.Code != http.StatusOK {
		t.Fatalf("GET /book/%d = %d, want 200", work.ID, bookRec.Code)
	}
	assertStrictZeroJSAndCSP(t, "GET /book suggest/cover", bookRec, true)
	body := bookRec.Body.String()
	for _, want := range []string{
		"Help us improve this book",
		fmt.Sprintf(`action="/book/%d/suggest-fix"`, work.ID),
		"Submit a cover",
		fmt.Sprintf(`action="/book/%d/submit-cover"`, work.ID),
		`enctype="multipart/form-data"`,
		`value="wrong_cover"`,
		`value="wrong_pages_year"`,
		`value="missing_series"`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("book page missing %q", want)
		}
	}
	// Verify no nested <form> tags anywhere on book.html.
	formTagRe := regexp.MustCompile(`(?i)</?form\b`)
	depth := 0
	for _, tok := range formTagRe.FindAllString(body, -1) {
		if strings.HasPrefix(strings.ToLower(tok), "</") {
			depth--
			if depth < 0 {
				t.Fatal("book.html has unmatched </form>")
			}
		} else {
			depth++
			if depth > 1 {
				t.Fatal("book.html contains nested <form> tags")
			}
		}
	}
	if depth != 0 {
		t.Fatalf("book.html has unclosed <form> tag (depth=%d)", depth)
	}

	// 2. CSRF rejection on suggest-fix.
	suggestPath := fmt.Sprintf("/book/%d/suggest-fix", work.ID)
	badCSRFRec := env.postForm(suggestPath, url.Values{
		"csrf":           {"bad-token"},
		"category":       {"wrong_pages_year"},
		"proposed_value": {"400"},
	}, aliceSID)
	if badCSRFRec.Code != http.StatusForbidden {
		t.Fatalf("POST suggest-fix bad CSRF = %d, want 403", badCSRFRec.Code)
	}

	// 3. Valid Zero-JS suggest-fix submission by Alice.
	suggestCSRF := extractCSRFForAction(t, body, suggestPath)
	okRec := env.postForm(suggestPath, url.Values{
		"csrf":           {suggestCSRF},
		"category":       {"wrong_pages_year"},
		"proposed_value": {"400 pages"},
		"note":           {"First US hardcover edition has 400 pages."},
	}, aliceSID)
	if okRec.Code != http.StatusSeeOther {
		t.Fatalf("POST suggest-fix = %d, want 303", okRec.Code)
	}
	if loc := okRec.Header().Get("Location"); loc != fmt.Sprintf("/book/%d", work.ID) {
		t.Fatalf("suggest-fix redirect = %q", loc)
	}

	// Global catalog must remain untouched.
	reloadedWork, _ := env.st.GetWork(work.ID)
	if reloadedWork.MedianPages != 387 {
		t.Fatalf("global Work mutated by suggest-fix: MedianPages = %d", reloadedWork.MedianPages)
	}

	aliceSubs := env.svc.ListUserWorkSubmissions(aliceID, work.ID)
	if len(aliceSubs) != 1 {
		t.Fatalf("Alice open submissions = %d, want 1", len(aliceSubs))
	}
	subID := aliceSubs[0].ID
	if aliceSubs[0].Kind != model.SubmissionSuggestUpdate || aliceSubs[0].Category != model.SubmissionCatWrongPagesYear {
		t.Fatalf("unexpected submission: %+v", aliceSubs[0])
	}

	// 4. Alice sees her open submission + Withdraw button; Bob does NOT.
	aliceBookAfter := env.get(fmt.Sprintf("/book/%d", work.ID), aliceSID, nojs)
	assertStrictZeroJSAndCSP(t, "Alice book after suggest", aliceBookAfter, true)
	aliceHTML := aliceBookAfter.Body.String()
	withdrawPath := fmt.Sprintf("/book/%d/submission/%d/withdraw", work.ID, subID)
	if !strings.Contains(aliceHTML, "400 pages") || !strings.Contains(aliceHTML, withdrawPath) {
		t.Fatalf("Alice book page missing open submission or withdraw form")
	}

	bobBookAfter := env.get(fmt.Sprintf("/book/%d", work.ID), bobSID, nojs)
	if strings.Contains(bobBookAfter.Body.String(), "400 pages") || strings.Contains(bobBookAfter.Body.String(), withdrawPath) {
		t.Fatal("Bob saw Alice's private open submission on /book")
	}
	if bobSubs := env.svc.ListUserWorkSubmissions(bobID, work.ID); len(bobSubs) != 0 {
		t.Fatalf("ListUserWorkSubmissions(bob) leaked Alice's submission: %+v", bobSubs)
	}

	// 5. Bob cannot withdraw Alice's submission (404), and bad CSRF is 403.
	bobWithdrawCSRF := sessionCSRF(t, env, bobSID, fmt.Sprintf("book:%d:sub:%d:withdraw", work.ID, subID))
	bobWithdrawRec := env.postForm(withdrawPath, url.Values{"csrf": {bobWithdrawCSRF}}, bobSID)
	if bobWithdrawRec.Code != http.StatusNotFound {
		t.Fatalf("Bob withdraw Alice's submission = %d, want 404", bobWithdrawRec.Code)
	}
	aliceBadWithdraw := env.postForm(withdrawPath, url.Values{"csrf": {"wrong"}}, aliceSID)
	if aliceBadWithdraw.Code != http.StatusForbidden {
		t.Fatalf("Alice withdraw bad CSRF = %d, want 403", aliceBadWithdraw.Code)
	}

	// Bob also cannot submit a fix for Alice's private work.
	privRes, err := env.svc.CreateUserWorkAndAdd(aliceID, service.CreateUserWorkAndAddInput{
		Title:  "Alice Private Manuscript",
		Format: model.FormatPaperback,
	})
	if err != nil {
		t.Fatalf("CreateUserWorkAndAdd: %v", err)
	}
	bobPrivCSRF := sessionCSRF(t, env, bobSID, fmt.Sprintf("book:%d:suggest", privRes.Work.ID))
	bobPrivRec := env.postForm(fmt.Sprintf("/book/%d/suggest-fix", privRes.Work.ID), url.Values{
		"csrf":     {bobPrivCSRF},
		"category": {"other"},
		"note":     {"intrusion"},
	}, bobSID)
	if bobPrivRec.Code != http.StatusNotFound {
		t.Fatalf("Bob suggest-fix on Alice's private work = %d, want 404", bobPrivRec.Code)
	}

	// 6. Alice withdraws her own submission cleanly.
	aliceWithdrawCSRF := extractCSRFForAction(t, aliceHTML, withdrawPath)
	withdrawRec := env.postForm(withdrawPath, url.Values{"csrf": {aliceWithdrawCSRF}}, aliceSID)
	if withdrawRec.Code != http.StatusSeeOther {
		t.Fatalf("Alice withdraw = %d, want 303", withdrawRec.Code)
	}
	if subs := env.svc.ListUserWorkSubmissions(aliceID, work.ID); len(subs) != 0 {
		t.Fatalf("Alice open submissions after withdraw = %d, want 0", len(subs))
	}

	// 7. Submission quota (store.ErrSubmissionLimit): UI shows friendly error flash instead of 500!
	// Alice currently has 1 open submission (SubmissionNewWork from privRes). Fill up to 50.
	for i := range store.MaxOpenUserSubmissions {
		_, err := env.st.CreateCatalogSubmission(model.CatalogSubmission{
			UserID:      aliceID,
			Kind:        model.SubmissionSuggestUpdate,
			Status:      model.SubmissionOpen,
			Category:    model.SubmissionCatOther,
			WorkID:      work.ID,
			PayloadJSON: fmt.Sprintf(`{"note":"fill %d"}`, i),
			CreatedAt:   env.now.Unix(),
			UpdatedAt:   env.now.Unix(),
		})
		if errors.Is(err, store.ErrSubmissionLimit) {
			break
		}
		if err != nil {
			t.Fatalf("seed fill %d: %v", i, err)
		}
	}
	limitRec := env.postForm(suggestPath, url.Values{
		"csrf":           {suggestCSRF},
		"category":       {"other"},
		"proposed_value": {"overflow"},
	}, aliceSID)
	if limitRec.Code != http.StatusSeeOther {
		t.Fatalf("POST suggest-fix at quota = %d, want 303 friendly redirect", limitRec.Code)
	}
	errCookie := findCookie(limitRec, env.srv.flashCookieName("err"))
	if errCookie == nil {
		t.Fatal("expected friendly error flash cookie when submission limit reached")
	}
	afterLimit := env.get(fmt.Sprintf("/book/%d", work.ID), aliceSID, errCookie)
	if !strings.Contains(afterLimit.Body.String(), "open submission limit") {
		t.Fatalf("book page missing friendly submission limit flash message")
	}
}

func TestStage4Slice4bQuarantinedCoverUploadPreviewWithdrawAndErasure(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	aliceSID, aliceID := registerAndLogin(t, env, "alice", "alice@example.com")
	bobSID, bobID := registerAndLogin(t, env, "bob", "bob@example.com")
	nojs := &http.Cookie{Name: env.srv.noJSCookieName(), Value: "1"}

	// Seed a LOCKED Style B classic (se:...) with an existing canonical ReferenceEdition cover!
	canonicalBytes := makeValidJPEGWithEXIFAndPolyglot(t, 120, 180)
	canonicalSHA := sha256.Sum256(canonicalBytes)
	canonicalHex := hex.EncodeToString(canonicalSHA[:])
	publicCoverDir := filepath.Join(env.dir, "covers", canonicalHex[:2])
	if err := os.MkdirAll(publicCoverDir, 0o755); err != nil {
		t.Fatalf("mkdir public covers: %v", err)
	}
	if err := os.WriteFile(filepath.Join(publicCoverDir, canonicalHex+".jpg"), canonicalBytes, 0o644); err != nil {
		t.Fatalf("write canonical cover: %v", err)
	}
	env.cat.RefreshCoverCache()

	lockedWork, err := env.st.PutWork(model.Work{
		Key:     "se:mary-shelley/frankenstein",
		Title:   "Frankenstein",
		Authors: []string{"Mary Shelley"},
		Year:    1818,
	})
	if err != nil {
		t.Fatalf("PutWork locked: %v", err)
	}
	lockedRefEd, err := env.st.PutEdition(model.Edition{
		WorkID:      lockedWork.ID,
		Title:       "Frankenstein (Standard Ebooks)",
		Format:      model.FormatEbook,
		CoverSHA256: canonicalSHA,
		Flags:       model.EditionFlagReference,
	})
	if err != nil {
		t.Fatalf("PutEdition locked ref: %v", err)
	}

	// Both Alice and Bob have the locked classic on their shelves, and Alice finished it in 2026 (for journal & share tests).
	if _, err := env.svc.AddBook(aliceID, service.AddBookInput{WorkID: lockedWork.ID, EditionID: lockedRefEd.ID, Status: model.StatusReading, StartedDate: 20260601}); err != nil {
		t.Fatalf("AddBook alice: %v", err)
	}
	if _, _, err := env.svc.FinishBook(aliceID, lockedWork.ID, service.FinishBookInput{
		EditionID: lockedRefEd.ID,
		EndedDate: 20260610,
	}); err != nil {
		t.Fatalf("FinishBook alice: %v", err)
	}
	if _, err := env.svc.AddBook(bobID, service.AddBookInput{WorkID: lockedWork.ID, EditionID: lockedRefEd.ID, Status: model.StatusReading}); err != nil {
		t.Fatalf("AddBook bob: %v", err)
	}

	submitPath := fmt.Sprintf("/book/%d/submit-cover", lockedWork.ID)
	aliceCoverCSRF := sessionCSRF(t, env, aliceSID, fmt.Sprintf("book:%d:submit-cover", lockedWork.ID))

	// 1. Rejections: >2 MiB upload, non-image/corrupt payload, tiny dims, dimension bomb (>4096px).
	over2MiB := bytes.Repeat([]byte{0xff, 0xd8, 0xff, 0xe0}, (service.MaxPendingCoverUploadBytes/4)+1024)
	tooBigRec := postMultipartCover(t, env, submitPath, map[string]string{"csrf": aliceCoverCSRF}, "cover", "huge.jpg", over2MiB, aliceSID)
	if tooBigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("POST >2MiB cover = %d, want 413", tooBigRec.Code)
	}
	// Also test exact 2 MiB + 1 byte (fits inside multipart overhead, must still be rejected with 413).
	justOver2MiB := make([]byte, service.MaxPendingCoverUploadBytes+1)
	copy(justOver2MiB, []byte{0xff, 0xd8, 0xff, 0xe0})
	justOverRec := postMultipartCover(t, env, submitPath, map[string]string{"csrf": aliceCoverCSRF}, "cover", "justover.jpg", justOver2MiB, aliceSID)
	if justOverRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("POST 2MiB+1 cover = %d, want 413", justOverRec.Code)
	}

	corruptRec := postMultipartCover(t, env, submitPath, map[string]string{"csrf": aliceCoverCSRF}, "cover", "evil.jpg", []byte("<html><script>alert(1)</script></html>"), aliceSID)
	if corruptRec.Code != http.StatusSeeOther || findCookie(corruptRec, env.srv.flashCookieName("err")) == nil {
		t.Fatalf("corrupt cover upload = %d, expected 303 with error flash", corruptRec.Code)
	}

	tinyPNG := makeValidPNG(t, 16, 16)
	tinyRec := postMultipartCover(t, env, submitPath, map[string]string{"csrf": aliceCoverCSRF}, "cover", "tiny.png", tinyPNG, aliceSID)
	if tinyRec.Code != http.StatusSeeOther || findCookie(tinyRec, env.srv.flashCookieName("err")) == nil {
		t.Fatalf("tiny cover upload = %d, expected 303 with error flash", tinyRec.Code)
	}

	bombPNG := makeMinimalDimensionBombPNG(5000, 100)
	bombRec := postMultipartCover(t, env, submitPath, map[string]string{"csrf": aliceCoverCSRF}, "cover", "bomb.png", bombPNG, aliceSID)
	if bombRec.Code != http.StatusSeeOther || findCookie(bombRec, env.srv.flashCookieName("err")) == nil {
		t.Fatalf("dimension bomb upload = %d, expected 303 with error flash", bombRec.Code)
	}
	if subs := env.svc.ListUserWorkSubmissions(aliceID, lockedWork.ID); len(subs) != 0 {
		t.Fatalf("rejected uploads created submissions: %+v", subs)
	}

	// 2. Valid JPEG upload (with EXIF + trailing polyglot) re-encodes stripped JPEG in pending_covers/<alice>/.
	rawJPEG := makeValidJPEGWithEXIFAndPolyglot(t, 400, 600)
	jpegRec := postMultipartCover(t, env, submitPath, map[string]string{
		"csrf":       aliceCoverCSRF,
		"edition_id": fmt.Sprintf("%d", lockedRefEd.ID),
		"note":       "First edition scan",
	}, "cover", "cover.jpg", rawJPEG, aliceSID)
	if jpegRec.Code != http.StatusSeeOther || findCookie(jpegRec, env.srv.flashCookieName("msg")) == nil {
		t.Fatalf("valid JPEG cover upload = %d, want 303 with msg flash", jpegRec.Code)
	}

	aliceSubs := env.svc.ListUserWorkSubmissions(aliceID, lockedWork.ID)
	if len(aliceSubs) != 1 || aliceSubs[0].Kind != model.SubmissionSubmitCover || aliceSubs[0].PendingCoverSHA256 == [32]byte{} {
		t.Fatalf("unexpected cover submission: %+v", aliceSubs)
	}
	jpegSubID := aliceSubs[0].ID
	jpegSHA := hex.EncodeToString(aliceSubs[0].PendingCoverSHA256[:])
	pendingFilePath := filepath.Join(env.st.Dir(), "pending_covers", fmt.Sprintf("%d", aliceID), jpegSHA+".jpg")
	diskBytes, err := os.ReadFile(pendingFilePath)
	if err != nil {
		t.Fatalf("pending cover file missing at %q: %v", pendingFilePath, err)
	}
	if bytes.Contains(diskBytes, []byte("SENSITIVE_GPS_EXIF_MARKER")) || bytes.Contains(diskBytes, []byte("POLYGLOT_TAIL_SHOULD_BE_STRIPPED")) {
		t.Fatal("pending cover retained EXIF or polyglot trailing bytes")
	}
	if sha256.Sum256(diskBytes) != aliceSubs[0].PendingCoverSHA256 {
		t.Fatal("pending cover file SHA-256 mismatch with submission record")
	}
	// Public covers/ and locked ReferenceEdition MUST be 100% untouched!
	if _, ok := env.cat.CoverFilePath(jpegSHA); ok {
		t.Fatal("pending cover leaked into public covers/ directory")
	}
	reloadedRef, _ := env.st.GetEdition(lockedRefEd.ID)
	if reloadedRef.CoverSHA256 != canonicalSHA {
		t.Fatalf("locked ReferenceEdition.CoverSHA256 was mutated: got %x, want %x", reloadedRef.CoverSHA256, canonicalSHA)
	}

	// 3. Valid oversized PNG upload (1200x900) re-encodes to JPEG clamped to max edge 800px.
	rawPNG := makeValidPNG(t, 1200, 900)
	pngRec := postMultipartCover(t, env, submitPath, map[string]string{
		"csrf": aliceCoverCSRF,
		"note": "Oversized PNG cover",
	}, "cover", "cover.png", rawPNG, aliceSID)
	if pngRec.Code != http.StatusSeeOther || findCookie(pngRec, env.srv.flashCookieName("msg")) == nil {
		t.Fatalf("valid PNG cover upload = %d, want 303 with msg flash", pngRec.Code)
	}
	aliceSubs = env.svc.ListUserWorkSubmissions(aliceID, lockedWork.ID)
	if len(aliceSubs) != 2 {
		t.Fatalf("Alice cover submissions = %d, want 2", len(aliceSubs))
	}
	pngSub := aliceSubs[1]
	pngSHA := hex.EncodeToString(pngSub.PendingCoverSHA256[:])
	pngDiskPath := filepath.Join(env.st.Dir(), "pending_covers", fmt.Sprintf("%d", aliceID), pngSHA+".jpg")
	pngDiskBytes, err := os.ReadFile(pngDiskPath)
	if err != nil {
		t.Fatalf("PNG pending cover missing: %v", err)
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(pngDiskBytes))
	if err != nil || format != "jpeg" || cfg.Width != 800 || cfg.Height != 600 {
		t.Fatalf("re-encoded PNG cover = (%s %dx%d, err=%v), want jpeg 800x600", format, cfg.Width, cfg.Height, err)
	}

	// 4. Private preview endpoint GET /covers/pending/{sha}: Alice 200 private, no-store; Bob & Anon 404 private, no-store.
	pendingURL := "/covers/pending/" + pngSHA
	alicePreview := env.get(pendingURL, aliceSID)
	if alicePreview.Code != http.StatusOK ||
		alicePreview.Header().Get("Content-Type") != "image/jpeg" ||
		alicePreview.Header().Get("Cache-Control") != "private, no-store" ||
		alicePreview.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("Alice GET %s = %d CT=%q CC=%q XCTO=%q", pendingURL, alicePreview.Code,
			alicePreview.Header().Get("Content-Type"), alicePreview.Header().Get("Cache-Control"), alicePreview.Header().Get("X-Content-Type-Options"))
	}
	if !bytes.Equal(alicePreview.Body.Bytes(), pngDiskBytes) {
		t.Fatal("Alice pending cover body mismatch")
	}

	for _, tc := range []struct {
		name    string
		path    string
		cookies []*http.Cookie
	}{
		{"bob", pendingURL, []*http.Cookie{bobSID}},
		{"anon", pendingURL, nil},
		{"uppercase_hex", "/covers/pending/" + strings.ToUpper(pngSHA), []*http.Cookie{aliceSID}},
		{"bad_len", "/covers/pending/deadbeef", []*http.Cookie{aliceSID}},
	} {
		rec := env.get(tc.path, tc.cookies...)
		if rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "private, no-store" {
			t.Fatalf("%s GET %s = %d CC=%q, want 404 private, no-store", tc.name, tc.path, rec.Code, rec.Header().Get("Cache-Control"))
		}
	}

	// 5. Private display ONLY for Alice on /book, /shelf, /journal; Bob & public share see canonical default!
	for _, route := range []string{
		fmt.Sprintf("/book/%d", lockedWork.ID),
		"/shelf",
		"/journal/2026",
	} {
		rec := env.get(route, aliceSID, nojs)
		if rec.Code != http.StatusOK {
			t.Fatalf("Alice GET %s = %d", route, rec.Code)
		}
		assertStrictZeroJSAndCSP(t, "Alice "+route, rec, true)
		if !strings.Contains(rec.Body.String(), pendingURL) {
			t.Fatalf("Alice %s missing private pending cover URL %s", route, pendingURL)
		}
	}

	bobBook := env.get(fmt.Sprintf("/book/%d", lockedWork.ID), bobSID, nojs)
	if strings.Contains(bobBook.Body.String(), "/covers/pending/") {
		t.Fatal("Bob's /book page leaked a /covers/pending/ URL")
	}
	if !strings.Contains(bobBook.Body.String(), "/covers/"+canonicalHex+".jpg") {
		t.Fatalf("Bob's /book page missing canonical cover URL")
	}

	// Public share link & card MUST show canonical cover and NEVER pending cover!
	_, shareToken, err := env.svc.CreateShareLink(aliceID, service.CreateShareLinkInput{
		Kind: model.ShareKindWrapYear,
		Year: 2026,
	})
	if err != nil {
		t.Fatalf("CreateShareLink: %v", err)
	}
	sharePage := env.get("/s/" + shareToken)
	if sharePage.Code != http.StatusOK {
		t.Fatalf("GET /s/%s = %d", shareToken, sharePage.Code)
	}
	if strings.Contains(sharePage.Body.String(), "/covers/pending/") {
		t.Fatal("public share page leaked /covers/pending/ URL")
	}
	if !strings.Contains(sharePage.Body.String(), "/covers/"+canonicalHex+".jpg") {
		t.Fatal("public share page missing canonical cover URL")
	}
	shareCard := env.get("/s/" + shareToken + "/card.jpg")
	if shareCard.Code != http.StatusOK || shareCard.Header().Get("Content-Type") != "image/jpeg" {
		t.Fatalf("GET share card = %d CT=%q", shareCard.Code, shareCard.Header().Get("Content-Type"))
	}

	// 6. Withdrawing PNG cover deletes its file on disk and turns GET /covers/pending/{pngSHA} into 404.
	withdrawPNGPath := fmt.Sprintf("/book/%d/submission/%d/withdraw", lockedWork.ID, pngSub.ID)
	withdrawPNGCSRF := sessionCSRF(t, env, aliceSID, fmt.Sprintf("book:%d:sub:%d:withdraw", lockedWork.ID, pngSub.ID))
	wRec := env.postForm(withdrawPNGPath, url.Values{"csrf": {withdrawPNGCSRF}}, aliceSID)
	if wRec.Code != http.StatusSeeOther {
		t.Fatalf("withdraw PNG cover = %d, want 303", wRec.Code)
	}
	if _, err := os.Stat(pngDiskPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("withdrawn pending cover still on disk: err=%v", err)
	}
	if rec := env.get(pendingURL, aliceSID); rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("GET withdrawn pending cover = %d CC=%q, want 404 private, no-store", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// Alice's earlier JPEG cover submission is still open and visible to Alice!
	jpegPendingURL := "/covers/pending/" + jpegSHA
	if rec := env.get(jpegPendingURL, aliceSID); rec.Code != http.StatusOK {
		t.Fatalf("remaining open JPEG pending cover = %d, want 200", rec.Code)
	}

	// 7. Approved/Rejected status immediately blocks GET /covers/pending/{sha} (404 private, no-store).
	// Upload one more cover so Alice has a live pending file on disk for GDPR erasure check too!
	rawPNG2 := makeValidPNG(t, 120, 180)
	png2Sub, err := env.svc.SubmitPendingCover(aliceID, lockedWork.ID, 0, rawPNG2, "for erasure test")
	if err != nil {
		t.Fatalf("SubmitPendingCover 2: %v", err)
	}
	png2SHA := hex.EncodeToString(png2Sub.PendingCoverSHA256[:])
	png2Path := filepath.Join(env.st.Dir(), "pending_covers", fmt.Sprintf("%d", aliceID), png2SHA+".jpg")
	if _, err := os.Stat(png2Path); err != nil {
		t.Fatalf("expected png2 pending file on disk: %v", err)
	}

	// Reject jpegSubID -> GET /covers/pending/{jpegSHA} becomes 404.
	if err := env.st.UpdateCatalogSubmissionStatus(jpegSubID, model.SubmissionRejected, env.now.Unix()); err != nil {
		t.Fatalf("UpdateCatalogSubmissionStatus: %v", err)
	}
	if rec := env.get(jpegPendingURL, aliceSID); rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("GET rejected pending cover = %d CC=%q, want 404 private, no-store", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// 8. GDPR EraseAccount wipes <pending_covers>/<aliceID>/ completely from disk!
	alicePendingDir := filepath.Join(env.st.Dir(), "pending_covers", fmt.Sprintf("%d", aliceID))
	if _, err := os.Stat(alicePendingDir); err != nil {
		t.Fatalf("expected Alice pending_covers dir before erasure: %v", err)
	}
	if err := env.svc.EraseAccount(aliceID); err != nil {
		t.Fatalf("EraseAccount(alice): %v", err)
	}
	if _, err := os.Stat(alicePendingDir); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Alice pending_covers dir survived EraseAccount: err=%v", err)
	}
	// Verify JSONL payload size check + submission limit cleanup on Bob:
	for i := range store.MaxOpenUserSubmissions {
		if _, err := env.st.CreateCatalogSubmission(model.CatalogSubmission{
			UserID:      bobID,
			Kind:        model.SubmissionSuggestUpdate,
			Status:      model.SubmissionOpen,
			Category:    model.SubmissionCatOther,
			WorkID:      lockedWork.ID,
			PayloadJSON: fmt.Sprintf(`{"note":"bob fill %d"}`, i),
			CreatedAt:   env.now.Unix(),
			UpdatedAt:   env.now.Unix(),
		}); err != nil {
			t.Fatalf("fill bob %d: %v", i, err)
		}
	}
	bobCoverCSRF := sessionCSRF(t, env, bobSID, fmt.Sprintf("book:%d:submit-cover", lockedWork.ID))
	bobLimitRec := postMultipartCover(t, env, submitPath, map[string]string{"csrf": bobCoverCSRF}, "cover", "cap.png", makeValidPNG(t, 80, 120), bobSID)
	if bobLimitRec.Code != http.StatusSeeOther || findCookie(bobLimitRec, env.srv.flashCookieName("err")) == nil {
		t.Fatalf("Bob cover upload at quota = %d, want 303 with friendly error flash", bobLimitRec.Code)
	}
	bobPendingDir := filepath.Join(env.st.Dir(), "pending_covers", fmt.Sprintf("%d", bobID))
	if entries, err := os.ReadDir(bobPendingDir); err == nil && len(entries) != 0 {
		t.Fatalf("quota-rejected cover left orphaned files in %q: %+v", bobPendingDir, entries)
	}
}

func TestStage4Slice4bAstraHardeningRegressions(t *testing.T) {
	env := newTestEnv(t, Options{InsecureHTTP: true})
	aliceSID, aliceID := registerAndLogin(t, env, "alice", "alice@example.com")
	bobSID, bobID := registerAndLogin(t, env, "bob", "bob@example.com")

	work1, err := env.st.PutWork(model.Work{Key: "/works/OL44101W", Title: "Book One", Authors: []string{"Author A"}, Year: 2020})
	if err != nil {
		t.Fatalf("PutWork 1: %v", err)
	}
	work2, err := env.st.PutWork(model.Work{Key: "/works/OL44102W", Title: "Book Two", Authors: []string{"Author B"}, Year: 2021})
	if err != nil {
		t.Fatalf("PutWork 2: %v", err)
	}

	// 1. Wrong-action CSRF tokens rejected (403) on /suggest-fix, /submit-cover, and /withdraw.
	suggestCSRF := sessionCSRF(t, env, aliceSID, fmt.Sprintf("book:%d:suggest", work1.ID))
	coverCSRF := sessionCSRF(t, env, aliceSID, fmt.Sprintf("book:%d:submit-cover", work1.ID))

	// Pass coverCSRF to /suggest-fix -> 403.
	if rec := env.postForm(fmt.Sprintf("/book/%d/suggest-fix", work1.ID), url.Values{
		"csrf":     {coverCSRF},
		"category": {"other"},
		"note":     {"wrong action"},
	}, aliceSID); rec.Code != http.StatusForbidden {
		t.Fatalf("suggest-fix wrong-action CSRF = %d, want 403", rec.Code)
	}
	// Pass suggestCSRF to /submit-cover -> 403.
	if rec := postMultipartCover(t, env, fmt.Sprintf("/book/%d/submit-cover", work1.ID), map[string]string{
		"csrf": suggestCSRF,
	}, "cover", "ok.png", makeValidPNG(t, 64, 64), aliceSID); rec.Code != http.StatusForbidden {
		t.Fatalf("submit-cover wrong-action CSRF = %d, want 403", rec.Code)
	}

	// 2. Exact 2 MiB valid JPEG accepted vs 2 MiB + 1 rejected, and >16M pixels (4096x4096) rejected!
	baseJPEG := makeValidJPEGWithEXIFAndPolyglot(t, 64, 96)
	if len(baseJPEG) >= service.MaxPendingCoverUploadBytes {
		t.Fatalf("unexpectedly large base JPEG: %d", len(baseJPEG))
	}
	exact2MiB := make([]byte, service.MaxPendingCoverUploadBytes)
	copy(exact2MiB, baseJPEG) // trailing zeros after EOI are valid JPEG padding, stripped on re-encode
	exactRec := postMultipartCover(t, env, fmt.Sprintf("/book/%d/submit-cover", work1.ID), map[string]string{
		"csrf": coverCSRF,
	}, "cover", "exact2mib.jpg", exact2MiB, aliceSID)
	if exactRec.Code != http.StatusSeeOther || findCookie(exactRec, env.srv.flashCookieName("msg")) == nil {
		t.Fatalf("exact 2 MiB JPEG upload = %d, want 303 with msg flash", exactRec.Code)
	}
	overByOne := make([]byte, service.MaxPendingCoverUploadBytes+1)
	copy(overByOne, baseJPEG)
	overRec := postMultipartCover(t, env, fmt.Sprintf("/book/%d/submit-cover", work1.ID), map[string]string{
		"csrf": coverCSRF,
	}, "cover", "over1.jpg", overByOne, aliceSID)
	if overRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("2 MiB + 1 JPEG upload = %d, want 413", overRec.Code)
	}
	// 4096x4096 = 16,777,216 pixels > 16,000,000 pixel limit (even though width/height <= 4096).
	pixelBomb := makeMinimalDimensionBombPNG(4096, 4096)
	pixelBombRec := postMultipartCover(t, env, fmt.Sprintf("/book/%d/submit-cover", work1.ID), map[string]string{
		"csrf": coverCSRF,
	}, "cover", "4096x4096.png", pixelBomb, aliceSID)
	if pixelBombRec.Code != http.StatusSeeOther || findCookie(pixelBombRec, env.srv.flashCookieName("err")) == nil {
		t.Fatalf("4096x4096 (>16M px) upload = %d, want 303 with error flash", pixelBombRec.Code)
	}

	// Verify wrong-action CSRF on /withdraw too.
	subs1 := env.svc.ListUserWorkSubmissions(aliceID, work1.ID)
	if len(subs1) != 1 {
		t.Fatalf("expected 1 open cover submission on work1, got %d", len(subs1))
	}
	sub1 := subs1[0]
	if rec := env.postForm(fmt.Sprintf("/book/%d/submission/%d/withdraw", work1.ID, sub1.ID), url.Values{
		"csrf": {suggestCSRF},
	}, aliceSID); rec.Code != http.StatusForbidden {
		t.Fatalf("withdraw wrong-action CSRF = %d, want 403", rec.Code)
	}

	// 3. Unsatisfiable Range header & HEAD on GET /covers/pending/{sha} preserve Cache-Control: private, no-store!
	sha1 := hex.EncodeToString(sub1.PendingCoverSHA256[:])
	pendingURL := "/covers/pending/" + sha1
	rangeReq := httptest.NewRequest(http.MethodGet, pendingURL, nil)
	rangeReq.Header.Set("Range", "bytes=999999-")
	rangeReq.AddCookie(aliceSID)
	rangeRec := httptest.NewRecorder()
	env.srv.ServeHTTP(rangeRec, rangeReq)
	if rangeRec.Code != http.StatusOK ||
		rangeRec.Header().Get("Cache-Control") != "private, no-store" ||
		rangeRec.Header().Get("Content-Type") != "image/jpeg" ||
		rangeRec.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("GET %s with Range = %d CC=%q CT=%q XCTO=%q, want 200 private, no-store",
			pendingURL, rangeRec.Code, rangeRec.Header().Get("Cache-Control"), rangeRec.Header().Get("Content-Type"), rangeRec.Header().Get("X-Content-Type-Options"))
	}
	headReq := httptest.NewRequest(http.MethodHead, pendingURL, nil)
	headReq.AddCookie(aliceSID)
	headRec := httptest.NewRecorder()
	env.srv.ServeHTTP(headRec, headReq)
	if headRec.Code != http.StatusOK ||
		headRec.Header().Get("Cache-Control") != "private, no-store" ||
		headRec.Header().Get("Content-Length") == "" ||
		headRec.Body.Len() != 0 {
		t.Fatalf("HEAD %s = %d CC=%q CL=%q bodyLen=%d", pendingURL, headRec.Code,
			headRec.Header().Get("Cache-Control"), headRec.Header().Get("Content-Length"), headRec.Body.Len())
	}

	// 4. Shared-SHA withdrawal safety: upload the exact same cover to work2, withdraw work1's
	//    submission -> file stays alive and preview stays 200; withdraw work2's -> file deleted and 404!
	sub2, err := env.svc.SubmitPendingCover(aliceID, work2.ID, 0, baseJPEG, "same cover on work2")
	if err != nil {
		t.Fatalf("SubmitPendingCover work2: %v", err)
	}
	if sub2.PendingCoverSHA256 != sub1.PendingCoverSHA256 {
		t.Fatalf("expected shared SHA for identical cover bytes: %x vs %x", sub2.PendingCoverSHA256, sub1.PendingCoverSHA256)
	}
	sharedFile := filepath.Join(env.st.Dir(), "pending_covers", fmt.Sprintf("%d", aliceID), sha1+".jpg")
	if err := env.svc.WithdrawSubmission(aliceID, sub1.ID); err != nil {
		t.Fatalf("WithdrawSubmission sub1: %v", err)
	}
	if _, err := os.Stat(sharedFile); err != nil {
		t.Fatalf("shared pending cover deleted prematurely while sub2 still open: %v", err)
	}
	if rec := env.get(pendingURL, aliceSID); rec.Code != http.StatusOK {
		t.Fatalf("shared pending cover GET after withdrawing sub1 = %d, want 200", rec.Code)
	}
	if err := env.svc.WithdrawSubmission(aliceID, sub2.ID); err != nil {
		t.Fatalf("WithdrawSubmission sub2: %v", err)
	}
	if _, err := os.Stat(sharedFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("shared pending cover still on disk after withdrawing both refs: %v", err)
	}
	if rec := env.get(pendingURL, aliceSID); rec.Code != http.StatusNotFound || rec.Header().Get("Cache-Control") != "private, no-store" {
		t.Fatalf("shared pending cover GET after withdrawing both = %d CC=%q, want 404 private, no-store", rec.Code, rec.Header().Get("Cache-Control"))
	}

	// 5. Symlinked <userID> directory inside pending_covers MUST be rejected!
	escapeTarget := t.TempDir()
	pendingRoot := filepath.Join(env.st.Dir(), "pending_covers")
	bobDir := filepath.Join(pendingRoot, fmt.Sprintf("%d", bobID))
	if err := os.Symlink(escapeTarget, bobDir); err != nil {
		t.Fatalf("Symlink bobDir: %v", err)
	}
	if _, err := env.svc.SubmitPendingCover(bobID, work1.ID, 0, baseJPEG, "symlink user dir"); err == nil {
		t.Fatal("SubmitPendingCover succeeded through symlinked <userID> directory")
	}
	if entries, _ := os.ReadDir(escapeTarget); len(entries) != 0 {
		t.Fatalf("symlinked <userID> escaped quarantine into %q: %+v", escapeTarget, entries)
	}
	_ = bobSID // keep variable used for readability

	// 6. Symlinked pending_covers root MUST be rejected on upload, open, AND propagate error in EraseAccount!
	envSym := newTestEnv(t, Options{InsecureHTTP: true})
	_, charlieID := registerAndLogin(t, envSym, "charlie", "charlie@example.com")
	symWork, _ := envSym.st.PutWork(model.Work{Key: "/works/OL44109W", Title: "Sym Book"})
	outsideDir := t.TempDir()
	symPendingRoot := filepath.Join(envSym.st.Dir(), "pending_covers")
	if err := os.Symlink(outsideDir, symPendingRoot); err != nil {
		t.Fatalf("Symlink pending_covers root: %v", err)
	}
	if _, err := envSym.svc.SubmitPendingCover(charlieID, symWork.ID, 0, baseJPEG, "symlink root"); err == nil {
		t.Fatal("SubmitPendingCover succeeded through symlinked pending_covers root")
	}
	if entries, _ := os.ReadDir(outsideDir); len(entries) != 0 {
		t.Fatalf("symlinked pending_covers root escaped into %q: %+v", outsideDir, entries)
	}
	// Create a submission directly in store and confirm OpenPendingCoverFile refuses symlinked root.
	fakeSHA := sha256.Sum256([]byte("outside"))
	fakeHex := hex.EncodeToString(fakeSHA[:])
	_ = os.MkdirAll(filepath.Join(outsideDir, fmt.Sprintf("%d", charlieID)), 0o700)
	_ = os.WriteFile(filepath.Join(outsideDir, fmt.Sprintf("%d", charlieID), fakeHex+".jpg"), []byte("x"), 0o600)
	if _, err := envSym.st.CreateCatalogSubmission(model.CatalogSubmission{
		UserID:             charlieID,
		Kind:               model.SubmissionSubmitCover,
		Status:             model.SubmissionOpen,
		WorkID:             symWork.ID,
		PendingCoverSHA256: fakeSHA,
		CreatedAt:          envSym.now.Unix(),
		UpdatedAt:          envSym.now.Unix(),
	}); err != nil {
		t.Fatalf("CreateCatalogSubmission: %v", err)
	}
	if f, _, ok := envSym.svc.OpenPendingCoverFile(charlieID, fakeHex); ok {
		_ = f.Close()
		t.Fatal("OpenPendingCoverFile opened file through symlinked pending_covers root")
	}
	// EraseAccount must NOT silently swallow the pending-cover root error (it returns an error wrapping it
	// while still tombstoning Charlie in the store, and never traverses outsideDir!).
	if err := envSym.svc.EraseAccount(charlieID); err == nil {
		t.Fatal("EraseAccount silently swallowed symlinked pending_covers root error")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, fmt.Sprintf("%d", charlieID), fakeHex+".jpg")); err != nil {
		t.Fatalf("EraseAccount traversed symlinked pending_covers root and deleted outside file: %v", err)
	}
}
