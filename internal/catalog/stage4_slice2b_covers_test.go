package catalog

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"hashbooks/internal/model"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
)

func makeStage4CoverJPEG(t *testing.T, c color.RGBA) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 240, 360))
	for y := range 360 {
		for x := range 240 {
			// Add simple stripes so isBlankOrPlaceholderCover never treats it as blank.
			px := c
			if (x/24+y/24)%2 == 0 {
				px = color.RGBA{R: uint8((int(c.R) + 80) % 256), G: uint8((int(c.G) + 40) % 256), B: uint8((int(c.B) + 60) % 256), A: 255}
			}
			img.SetRGBA(x, y, px)
		}
	}
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 85}); err != nil {
		t.Fatalf("encode test jpeg: %v", err)
	}
	return buf.Bytes()
}

type failFastRoundTripper struct {
	calls atomic.Int32
	t     *testing.T
}

func (f *failFastRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	f.calls.Add(1)
	if f.t != nil {
		f.t.Errorf("unexpected outbound HTTP request to %s", req.URL.String())
	}
	return nil, errors.New("outbound HTTP forbidden in test")
}

func TestStage4Slice2bLockedReferenceAndDeltaCovers(t *testing.T) {
	dir := t.TempDir()
	coverDir := filepath.Join(dir, "covers")
	st := checked(store.Open(filepath.Join(dir, "store"), store.Options{}))(t)
	t.Cleanup(func() { _ = st.Close() })
	svc := service.New(st, service.Options{})

	rt := &failFastRoundTripper{t: t}
	cat := New(st, svc, Options{
		CoverDir:                coverDir,
		DisableRemote:           false,
		DisableRemoteCoverFetch: false,
		GoogleBooksAPIKey:       "fake-key-must-not-be-called",
		HTTPClient:              &http.Client{Transport: rt},
	})
	t.Cleanup(func() { _ = cat.Close() })

	styleBBytes := makeStage4CoverJPEG(t, color.RGBA{R: 20, G: 60, B: 140, A: 255})
	refSHA, refHex, refPath := writeTestCoverFile(t, coverDir, styleBBytes)
	deltaBytes := makeStage4CoverJPEG(t, color.RGBA{R: 160, G: 40, B: 30, A: 255})
	deltaSHA, deltaHex, deltaPath := writeTestCoverFile(t, coverDir, deltaBytes)
	cat.RefreshCoverCache()

	work := checked(st.PutWork(model.Work{
		Key:     "/works/OL42001W",
		Title:   "Dune",
		Authors: []string{"Frank Herbert"},
		Flags:   model.WorkFlagCoverLocked,
	}))(t)

	// Create a delta WITH its own cover BEFORE creating ReferenceEdition to prove
	// creation order never lets a delta displace the ReferenceEdition.
	deltaWithCover := checked(st.PutEdition(model.Edition{
		WorkID:      work.ID,
		Title:       "Dune (Paperback Delta)",
		Format:      model.FormatPaperback,
		ISBN13:      "9780441172719",
		CoverSHA256: deltaSHA,
		Flags:       model.EditionFlagDelta,
	}))(t)

	refEd := checked(st.PutEdition(model.Edition{
		WorkID:             work.ID,
		Title:              "Dune (Golden Reference)",
		Format:             model.FormatHardcover,
		ISBN13:             "9780441013593",
		OpenLibraryCoverID: 111111,
		CoverSHA256:        refSHA,
		Flags:              model.EditionFlagReference,
	}))(t)

	deltaNoCover := checked(st.PutEdition(model.Edition{
		WorkID:             work.ID,
		Title:              "Dune (Audiobook Delta)",
		Format:             model.FormatAudiobook,
		OpenLibraryCoverID: 222222,
		Flags:              model.EditionFlagDelta,
	}))(t)

	// 1) Locked ReferenceEdition serves its own Style B cover immediately with 0 HTTP.
	gotRef := checked(cat.ResolveCover(context.Background(), refEd.ID))(t)
	if gotRef.SHA256Hex != refHex || gotRef.FilePath != refPath {
		t.Fatalf("ResolveCover(refEd) = %+v, want (%s, %s)", gotRef, refHex, refPath)
	}

	// 2) Delta WITH its own local cover serves its own cover with 0 HTTP.
	gotDeltaOwn := checked(cat.ResolveCover(context.Background(), deltaWithCover.ID))(t)
	if gotDeltaOwn.SHA256Hex != deltaHex || gotDeltaOwn.FilePath != deltaPath {
		t.Fatalf("ResolveCover(deltaWithCover) = %+v, want (%s, %s)", gotDeltaOwn, deltaHex, deltaPath)
	}

	// 3) Delta WITHOUT its own local cover inherits the locked ReferenceEdition Style B cover with 0 HTTP.
	gotDeltaInherit := checked(cat.ResolveCover(context.Background(), deltaNoCover.ID))(t)
	if gotDeltaInherit.SHA256Hex != refHex || gotDeltaInherit.FilePath != refPath {
		t.Fatalf("ResolveCover(deltaNoCover) = %+v, want inherited ref (%s, %s)", gotDeltaInherit, refHex, refPath)
	}

	// 4) RefetchCover on locked ReferenceEdition immediately returns store.ErrCoverLocked with 0 HTTP.
	if _, err := cat.RefetchCover(context.Background(), refEd); !errors.Is(err, store.ErrCoverLocked) {
		t.Fatalf("RefetchCover(locked refEd) err = %v, want store.ErrCoverLocked", err)
	}
	reloadedRef, _ := st.GetEdition(refEd.ID)
	if reloadedRef.CoverSHA256 != refSHA {
		t.Fatalf("locked refEd CoverSHA256 mutated: got %x, want %x", reloadedRef.CoverSHA256, refSHA)
	}

	// 5) Missing locked ReferenceEdition cover file on disk -> integrity miss -> local fallback SVG,
	//    NEVER substituting deltaWithCover's cover, NEVER scraping remote, NEVER mutating refEd!
	ok(t, os.Remove(refPath))
	cat.RefreshCoverCache()

	gotMissingRef := checked(cat.ResolveCover(context.Background(), refEd.ID))(t)
	if gotMissingRef.FilePath != "" || gotMissingRef.ContentType != "image/svg+xml" || len(gotMissingRef.SVGFallback) == 0 || gotMissingRef.Transient {
		t.Fatalf("ResolveCover(missing locked refEd) = %+v, want non-transient SVG fallback without sibling substitution", gotMissingRef)
	}
	reloadedRef, _ = st.GetEdition(refEd.ID)
	if reloadedRef.CoverSHA256 != refSHA {
		t.Fatalf("missing locked refEd CoverSHA256 mutated: got %x, want %x", reloadedRef.CoverSHA256, refSHA)
	}

	// Delta without own cover on locked work when ref cover is missing on disk ALSO falls back to SVG (never steals another delta or scrapes remote).
	gotDeltaWhenRefMissing := checked(cat.ResolveCover(context.Background(), deltaNoCover.ID))(t)
	if gotDeltaWhenRefMissing.FilePath != "" || gotDeltaWhenRefMissing.ContentType != "image/svg+xml" || len(gotDeltaWhenRefMissing.SVGFallback) == 0 {
		t.Fatalf("ResolveCover(deltaNoCover when ref missing) = %+v, want SVG fallback", gotDeltaWhenRefMissing)
	}

	if calls := rt.calls.Load(); calls != 0 {
		t.Fatalf("expected 0 outbound HTTP calls for locked cover operations, got %d", calls)
	}
}

// Regression test for Astra 4.1a P1 #1:
// A locked ReferenceEdition with OpenLibraryCoverID != 0 and empty CoverSHA256
// while remote cover fetching is enabled must NEVER fail rendering with
// store.ErrCoverLocked or attempt remote scraping / edition mutation.
func TestStage4Slice2bAstraP1LockedRefEmptySHAWithOLCoverID(t *testing.T) {
	var remoteCalls atomic.Int32
	validJPEG := makeStage4CoverJPEG(t, color.RGBA{R: 50, G: 110, B: 70, A: 255})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remoteCalls.Add(1)
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(validJPEG)
	}))
	defer srv.Close()

	dir := t.TempDir()
	st := checked(store.Open(filepath.Join(dir, "store"), store.Options{}))(t)
	t.Cleanup(func() { _ = st.Close() })
	svc := service.New(st, service.Options{})

	cat := New(st, svc, Options{
		CoverDir:                filepath.Join(dir, "covers"),
		OpenLibraryBaseURL:      srv.URL,
		CoversBaseURL:           srv.URL,
		HTTPClient:              srv.Client(),
		DisableRemote:           false,
		DisableRemoteCoverFetch: false,
	})
	t.Cleanup(func() { _ = cat.Close() })

	work := checked(st.PutWork(model.Work{
		Key:     "/works/OL42002W",
		Title:   "Foundation",
		Authors: []string{"Isaac Asimov"},
		Flags:   model.WorkFlagCoverLocked,
	}))(t)
	refEd := checked(st.PutEdition(model.Edition{
		WorkID:             work.ID,
		Title:              "Foundation (Locked Legacy OL CoverID)",
		Format:             model.FormatHardcover,
		OpenLibraryCoverID: 987654,
		Flags:              model.EditionFlagReference,
	}))(t)

	res, err := cat.ResolveCover(context.Background(), refEd.ID)
	if err != nil {
		t.Fatalf("ResolveCover(locked ref with OL cover ID and empty SHA) returned error: %v", err)
	}
	if res.FilePath != "" || res.ContentType != "image/svg+xml" || len(res.SVGFallback) == 0 {
		t.Fatalf("ResolveCover result = %+v, want clean SVG fallback", res)
	}
	if got := remoteCalls.Load(); got != 0 {
		t.Fatalf("expected 0 remote HTTP calls for locked ReferenceEdition, got %d", got)
	}
	reloaded, _ := st.GetEdition(refEd.ID)
	if reloaded.CoverSHA256 != ([32]byte{}) || reloaded.OpenLibraryCoverID != 987654 {
		t.Fatalf("locked ReferenceEdition mutated: CoverSHA256=%x OL=%d", reloaded.CoverSHA256, reloaded.OpenLibraryCoverID)
	}
}

func TestStage4Slice2bDisableRemoteCoverFetchZeroHTTP(t *testing.T) {
	dir := t.TempDir()
	coverDir := filepath.Join(dir, "covers")
	st := checked(store.Open(filepath.Join(dir, "store"), store.Options{}))(t)
	t.Cleanup(func() { _ = st.Close() })
	svc := service.New(st, service.Options{})

	rt := &failFastRoundTripper{t: t}
	cat := New(st, svc, Options{
		CoverDir:                coverDir,
		DisableRemote:           false,
		DisableRemoteCoverFetch: true,
		GoogleBooksAPIKey:       "fake-key-must-not-be-called",
		HTTPClient:              &http.Client{Transport: rt},
	})
	t.Cleanup(func() { _ = cat.Close() })

	if cat.DisableRemote() {
		t.Fatal("DisableRemote() = true, want false when only DisableRemoteCoverFetch is set")
	}
	if !cat.DisableRemoteCovers() {
		t.Fatal("DisableRemoteCovers() = false, want true")
	}

	refBytes := makeStage4CoverJPEG(t, color.RGBA{R: 35, G: 95, B: 120, A: 255})
	refSHA, refHex, refPath := writeTestCoverFile(t, coverDir, refBytes)
	cat.RefreshCoverCache()

	// Unlocked work with ReferenceEdition + delta without cover.
	wUnlocked := checked(st.PutWork(model.Work{
		Key:     "/works/OL42003W",
		Title:   "Hyperion",
		Authors: []string{"Dan Simmons"},
	}))(t)
	refUnlocked := checked(st.PutEdition(model.Edition{
		WorkID:             wUnlocked.ID,
		Title:              "Hyperion",
		Format:             model.FormatHardcover,
		ISBN13:             "9780553283686",
		OpenLibraryCoverID: 555555,
		CoverSHA256:        refSHA,
		Flags:              model.EditionFlagReference,
	}))(t)
	deltaUnlocked := checked(st.PutEdition(model.Edition{
		WorkID:             wUnlocked.ID,
		Title:              "Hyperion (Ebook)",
		Format:             model.FormatEbook,
		OpenLibraryCoverID: 555556,
		Flags:              model.EditionFlagDelta,
	}))(t)

	// Delta inherits ReferenceEdition cover locally with zero HTTP.
	gotInherit := checked(cat.ResolveCover(context.Background(), deltaUnlocked.ID))(t)
	if gotInherit.SHA256Hex != refHex || gotInherit.FilePath != refPath {
		t.Fatalf("ResolveCover(deltaUnlocked) = %+v, want ref cover (%s, %s)", gotInherit, refHex, refPath)
	}

	// Unlocked work with no local covers -> SVG fallback with zero HTTP.
	wNoLocal := checked(st.PutWork(model.Work{
		Key:     "/works/OL42004W",
		Title:   "The Dispossessed",
		Authors: []string{"Ursula K. Le Guin"},
	}))(t)
	edNoLocal := checked(st.PutEdition(model.Edition{
		WorkID:             wNoLocal.ID,
		Title:              "The Dispossessed",
		Format:             model.FormatPaperback,
		ISBN13:             "9780061054884",
		OpenLibraryCoverID: 777777,
	}))(t)
	gotSVG := checked(cat.ResolveCover(context.Background(), edNoLocal.ID))(t)
	if gotSVG.FilePath != "" || gotSVG.ContentType != "image/svg+xml" || len(gotSVG.SVGFallback) == 0 || gotSVG.Transient {
		t.Fatalf("ResolveCover(edNoLocal) = %+v, want non-transient SVG fallback", gotSVG)
	}

	// RefetchCover on unlocked edition fails with ErrRemoteCoversDisabled and preserves existing CoverSHA256.
	if _, err := cat.RefetchCover(context.Background(), refUnlocked); !errors.Is(err, ErrRemoteCoversDisabled) {
		t.Fatalf("RefetchCover(unlocked, quiet covers) err = %v, want ErrRemoteCoversDisabled", err)
	}
	reloaded, _ := st.GetEdition(refUnlocked.ID)
	if reloaded.CoverSHA256 != refSHA {
		t.Fatalf("RefetchCover under quiet covers mutated CoverSHA256")
	}

	// RefetchCover on locked ReferenceEdition STILL returns store.ErrCoverLocked even when quiet covers is enabled.
	wLocked := checked(st.PutWork(model.Work{
		Key:     "/works/OL42005W",
		Title:   "The Left Hand of Darkness",
		Authors: []string{"Ursula K. Le Guin"},
		Flags:   model.WorkFlagCoverLocked,
	}))(t)
	refLocked := checked(st.PutEdition(model.Edition{
		WorkID:      wLocked.ID,
		Title:       "The Left Hand of Darkness",
		Format:      model.FormatHardcover,
		CoverSHA256: refSHA,
		Flags:       model.EditionFlagReference,
	}))(t)
	if _, err := cat.RefetchCover(context.Background(), refLocked); !errors.Is(err, store.ErrCoverLocked) {
		t.Fatalf("RefetchCover(locked, quiet covers) err = %v, want store.ErrCoverLocked", err)
	}

	// PreviewCoverByID also makes zero HTTP calls when DisableRemoteCoverFetch is true.
	if _, err := cat.PreviewCoverByID(context.Background(), 777777); !errors.Is(err, ErrRemoteCoversDisabled) {
		t.Fatalf("PreviewCoverByID(quiet covers) err = %v, want ErrRemoteCoversDisabled", err)
	}

	if calls := rt.calls.Load(); calls != 0 {
		t.Fatalf("DisableRemoteCoverFetch=true made %d outbound HTTP calls, want 0", calls)
	}
}

// Regression test for Astra 6.3 P1 #1:
// If an operator locks a work (WorkFlagCoverLocked) while RefetchCover is in
// flight on its ReferenceEdition (even when the ReferenceEdition previously had
// an empty CoverSHA256), RefetchCover MUST return store.ErrCoverLocked and
// leave the edition's cover untouched.
func TestStage4Slice2bInFlightRefetchRaceAgainstNewlyLockedRef(t *testing.T) {
	validJPEG := makeStage4CoverJPEG(t, color.RGBA{R: 90, G: 130, B: 45, A: 255})
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce atomic.Bool

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if enteredOnce.CompareAndSwap(false, true) {
			close(entered)
		}
		<-release
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(validJPEG)
	}))
	defer srv.Close()

	dir := t.TempDir()
	st := checked(store.Open(filepath.Join(dir, "store"), store.Options{}))(t)
	t.Cleanup(func() { _ = st.Close() })
	svc := service.New(st, service.Options{})

	cat := New(st, svc, Options{
		CoverDir:                filepath.Join(dir, "covers"),
		OpenLibraryBaseURL:      srv.URL,
		CoversBaseURL:           srv.URL,
		HTTPClient:              srv.Client(),
		DisableRemote:           false,
		DisableRemoteCoverFetch: false,
	})
	t.Cleanup(func() { _ = cat.Close() })
	// Avoid hitting real Apple Books during the test: point Apple Books to a 404 stub so OL runs.
	apple404 := httptest.NewServer(http.NotFoundHandler())
	defer apple404.Close()
	appleURL := apple404.URL
	cat.setAppleBooksConfig(appleBooksConfig{
		apiBaseURL:    appleURL,
		apiAllowHosts: map[string]bool{apple404.Listener.Addr().String(): true},
		httpClient:    apple404.Client(),
	})

	work := checked(st.PutWork(model.Work{
		Key:     "/works/OL42010W",
		Title:   "Race Lock Work",
		Authors: []string{"Author"},
	}))(t)
	refEd := checked(st.PutEdition(model.Edition{
		WorkID:             work.ID,
		Title:              "Race Lock Reference",
		Format:             model.FormatHardcover,
		OpenLibraryCoverID: 888111,
		Flags:              model.EditionFlagReference,
	}))(t)

	errCh := make(chan error, 1)
	go func() {
		_, err := cat.RefetchCover(context.Background(), refEd)
		errCh <- err
	}()

	// Wait until the OL cover download is blocked mid-flight, then lock the work!
	<-entered
	work.Flags |= model.WorkFlagCoverLocked
	_ = checked(st.PutWork(work))(t)
	close(release)

	err := <-errCh
	if !errors.Is(err, store.ErrCoverLocked) {
		t.Fatalf("in-flight RefetchCover after work locked err = %v, want store.ErrCoverLocked", err)
	}
	reloaded, _ := st.GetEdition(refEd.ID)
	if reloaded.CoverSHA256 != ([32]byte{}) {
		t.Fatalf("locked ReferenceEdition CoverSHA256 mutated mid-flight: got %x, want zero", reloaded.CoverSHA256)
	}
}

// A non-reference EditionDelta on a cover-locked work CAN still be refetched
// when remote cover fetching is enabled, updating ONLY the delta and leaving
// the locked ReferenceEdition untouched.
func TestStage4Slice2bDeltaCanRefetchOnLockedWorkWhenRemoteEnabled(t *testing.T) {
	newDeltaJPEG := makeStage4CoverJPEG(t, color.RGBA{R: 170, G: 80, B: 30, A: 255})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "image/jpeg")
		_, _ = w.Write(newDeltaJPEG)
	}))
	defer srv.Close()

	apple404 := httptest.NewServer(http.NotFoundHandler())
	defer apple404.Close()

	dir := t.TempDir()
	coverDir := filepath.Join(dir, "covers")
	st := checked(store.Open(filepath.Join(dir, "store"), store.Options{}))(t)
	t.Cleanup(func() { _ = st.Close() })
	svc := service.New(st, service.Options{})

	cat := New(st, svc, Options{
		CoverDir:                coverDir,
		OpenLibraryBaseURL:      srv.URL,
		CoversBaseURL:           srv.URL,
		HTTPClient:              srv.Client(),
		DisableRemote:           false,
		DisableRemoteCoverFetch: false,
	})
	t.Cleanup(func() { _ = cat.Close() })
	cat.setAppleBooksConfig(appleBooksConfig{
		apiBaseURL:    apple404.URL,
		apiAllowHosts: map[string]bool{apple404.Listener.Addr().String(): true},
		httpClient:    apple404.Client(),
	})

	refBytes := makeStage4CoverJPEG(t, color.RGBA{R: 25, G: 65, B: 135, A: 255})
	refSHA, _, _ := writeTestCoverFile(t, coverDir, refBytes)
	cat.RefreshCoverCache()

	work := checked(st.PutWork(model.Work{
		Key:     "/works/OL42011W",
		Title:   "Locked Work With Refetchable Delta",
		Authors: []string{"Author"},
		Flags:   model.WorkFlagCoverLocked,
	}))(t)
	refEd := checked(st.PutEdition(model.Edition{
		WorkID:      work.ID,
		Title:       "Locked Reference",
		Format:      model.FormatHardcover,
		CoverSHA256: refSHA,
		Flags:       model.EditionFlagReference,
	}))(t)
	deltaEd := checked(st.PutEdition(model.Edition{
		WorkID:             work.ID,
		Title:              "Paperback Delta",
		Format:             model.FormatPaperback,
		OpenLibraryCoverID: 888222,
		Flags:              model.EditionFlagDelta,
	}))(t)

	gotHex, err := cat.RefetchCover(context.Background(), deltaEd)
	if err != nil {
		t.Fatalf("RefetchCover(deltaEd on locked work) failed: %v", err)
	}
	if gotHex == "" {
		t.Fatal("RefetchCover(deltaEd) returned empty digest")
	}
	reloadedDelta, _ := st.GetEdition(deltaEd.ID)
	if reloadedDelta.CoverSHA256 == ([32]byte{}) || reloadedDelta.CoverSHA256 == refSHA {
		t.Fatalf("delta CoverSHA256 = %x, want newly fetched digest distinct from ref %x", reloadedDelta.CoverSHA256, refSHA)
	}
	reloadedRef, _ := st.GetEdition(refEd.ID)
	if reloadedRef.CoverSHA256 != refSHA {
		t.Fatalf("locked ReferenceEdition mutated during delta refetch: got %x, want %x", reloadedRef.CoverSHA256, refSHA)
	}
}
