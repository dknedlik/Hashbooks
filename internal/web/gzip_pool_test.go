package web

import (
	"bytes"
	"compress/gzip"
	"errors"
	"html/template"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"
)

type deadlineFlushRecorder struct {
	*httptest.ResponseRecorder
	writeDeadline time.Time
	deadlineSet   bool
	flushCount    int
}

func (d *deadlineFlushRecorder) Flush() {
	d.flushCount++
	d.ResponseRecorder.Flush()
}

func (d *deadlineFlushRecorder) SetWriteDeadline(t time.Time) error {
	d.writeDeadline = t
	d.deadlineSet = true
	return nil
}

func gunzipBytes(t *testing.T, data []byte) []byte {
	t.Helper()
	gr, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("gzip.NewReader: %v", err)
	}
	defer func() { _ = gr.Close() }()
	out, err := io.ReadAll(gr)
	if err != nil {
		t.Fatalf("gunzip read: %v", err)
	}
	return out
}

func TestGzipFlushBeforeFirstWriteCommitsIdentity(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/shelf", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := &deadlineFlushRecorder{ResponseRecorder: httptest.NewRecorder()}

	payload := bytes.Repeat([]byte("streaming-chunk-"), (gzipMinSize/16)+16)
	withGzip(rec, req, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Fatal("gzipResponseWriter must implement http.Flusher")
		}
		flusher.Flush()
		if _, err := w.Write(payload); err != nil {
			t.Fatalf("write after flush: %v", err)
		}
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", rec.Code)
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("Content-Encoding = %q, want empty (identity after Flush)", ce)
	}
	if rec.flushCount == 0 {
		t.Fatal("expected underlying Flusher.Flush to be called")
	}
	if !bytes.Equal(rec.Body.Bytes(), payload) {
		t.Fatalf("body mismatch after pre-write Flush: got %d bytes, want %d", rec.Body.Len(), len(payload))
	}
}

func TestGzipResponseControllerUnwrapAndFlush(t *testing.T) {
	t.Run("SetWriteDeadline and Flush before write", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/shelf", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := &deadlineFlushRecorder{ResponseRecorder: httptest.NewRecorder()}
		wantDeadline := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
		payload := bytes.Repeat([]byte("identity-via-rc-"), (gzipMinSize/16)+16)

		withGzip(rec, req, func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			if err := rc.SetWriteDeadline(wantDeadline); err != nil {
				t.Fatalf("ResponseController.SetWriteDeadline failed: %v", err)
			}
			if err := rc.Flush(); err != nil {
				t.Fatalf("ResponseController.Flush failed: %v", err)
			}
			if _, err := w.Write(payload); err != nil {
				t.Fatalf("write: %v", err)
			}
		})

		if !rec.deadlineSet || !rec.writeDeadline.Equal(wantDeadline) {
			t.Fatalf("write deadline not forwarded via Unwrap: set=%v got=%v want=%v", rec.deadlineSet, rec.writeDeadline, wantDeadline)
		}
		if rec.flushCount == 0 {
			t.Fatal("expected underlying Flush via ResponseController")
		}
		if ce := rec.Header().Get("Content-Encoding"); ce != "" {
			t.Fatalf("Content-Encoding = %q, want empty after pre-write Flush", ce)
		}
		if !bytes.Equal(rec.Body.Bytes(), payload) {
			t.Fatalf("body mismatch: got %d bytes, want %d", rec.Body.Len(), len(payload))
		}
	})

	t.Run("Flush after gzip started", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/shelf", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := &deadlineFlushRecorder{ResponseRecorder: httptest.NewRecorder()}
		part1 := bytes.Repeat([]byte("compressed-chunk-one-"), (gzipMinSize/21)+16)
		part2 := []byte("compressed-chunk-two")

		withGzip(rec, req, func(w http.ResponseWriter, r *http.Request) {
			rc := http.NewResponseController(w)
			if _, err := w.Write(part1); err != nil {
				t.Fatalf("write part1: %v", err)
			}
			if err := rc.Flush(); err != nil {
				t.Fatalf("ResponseController.Flush after gzip start: %v", err)
			}
			if rec.Body.Len() == 0 {
				t.Fatal("expected flushed gzip bytes before handler return")
			}
			if _, err := w.Write(part2); err != nil {
				t.Fatalf("write part2: %v", err)
			}
		})

		if rec.flushCount == 0 {
			t.Fatal("expected underlying Flush to be called")
		}
		if ce := rec.Header().Get("Content-Encoding"); ce != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", ce)
		}
		got := gunzipBytes(t, rec.Body.Bytes())
		want := append(append([]byte(nil), part1...), part2...)
		if !bytes.Equal(got, want) {
			t.Fatalf("gunzipped body mismatch: got %d bytes, want %d", len(got), len(want))
		}
	})
}

func TestGzipPreservesVaryCookieNoDuplicates(t *testing.T) {
	largeBody := bytes.Repeat([]byte("<html>vary-test</html>"), (gzipMinSize/22)+16)

	countVaryToken := func(h http.Header, want string) int {
		n := 0
		for _, val := range h.Values("Vary") {
			for tok := range strings.SplitSeq(val, ",") {
				if strings.EqualFold(strings.TrimSpace(tok), want) {
					n++
				}
			}
		}
		return n
	}

	t.Run("pre-existing Vary: Cookie", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/shelf", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		rec.Header().Add("Vary", "Cookie")

		withGzip(rec, req, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(largeBody)
		})

		if rec.Header().Get("Content-Encoding") != "gzip" {
			t.Fatalf("Content-Encoding = %q, want gzip", rec.Header().Get("Content-Encoding"))
		}
		if got := countVaryToken(rec.Header(), "Cookie"); got != 1 {
			t.Fatalf("Vary Cookie count = %d (headers=%v), want 1", got, rec.Header().Values("Vary"))
		}
		if got := countVaryToken(rec.Header(), "Accept-Encoding"); got != 1 {
			t.Fatalf("Vary Accept-Encoding count = %d (headers=%v), want 1", got, rec.Header().Values("Vary"))
		}
	})

	t.Run("pre-existing combined Vary: Cookie, Accept-Encoding", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/shelf", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()
		rec.Header().Set("Vary", "Cookie, Accept-Encoding")

		withGzip(rec, req, func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(largeBody)
		})

		if got := countVaryToken(rec.Header(), "Cookie"); got != 1 {
			t.Fatalf("Vary Cookie count = %d (headers=%v), want 1", got, rec.Header().Values("Vary"))
		}
		if got := countVaryToken(rec.Header(), "Accept-Encoding"); got != 1 {
			t.Fatalf("Vary Accept-Encoding count = %d (headers=%v), want 1", got, rec.Header().Values("Vary"))
		}
	})

	t.Run("handler sets Vary: Cookie inside next", func(t *testing.T) {
		req := httptest.NewRequest(http.MethodGet, "/shelf", nil)
		req.Header.Set("Accept-Encoding", "gzip")
		rec := httptest.NewRecorder()

		withGzip(rec, req, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Vary", "Cookie")
			_, _ = w.Write(largeBody)
		})

		if got := countVaryToken(rec.Header(), "Cookie"); got != 1 {
			t.Fatalf("Vary Cookie count = %d (headers=%v), want 1", got, rec.Header().Values("Vary"))
		}
		if got := countVaryToken(rec.Header(), "Accept-Encoding"); got != 1 {
			t.Fatalf("Vary Accept-Encoding count = %d (headers=%v), want 1", got, rec.Header().Values("Vary"))
		}
	})
}

func TestGzipHeadStaysIdentity(t *testing.T) {
	req := httptest.NewRequest(http.MethodHead, "/shelf", nil)
	req.Header.Set("Accept-Encoding", "gzip")
	rec := httptest.NewRecorder()

	withGzip(rec, req, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.WriteHeader(http.StatusOK)
	})

	if rec.Code != http.StatusOK {
		t.Fatalf("HEAD status = %d, want 200", rec.Code)
	}
	if ce := rec.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("HEAD Content-Encoding = %q, want empty", ce)
	}
	if rec.Body.Len() != 0 {
		t.Fatalf("HEAD body len = %d, want 0", rec.Body.Len())
	}
}

func TestGzipMinSizeThreshold(t *testing.T) {
	below := bytes.Repeat([]byte("x"), gzipMinSize-1)
	reqBelow := httptest.NewRequest(http.MethodGet, "/shelf", nil)
	reqBelow.Header.Set("Accept-Encoding", "gzip")
	recBelow := httptest.NewRecorder()
	withGzip(recBelow, reqBelow, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(below)
	})
	if ce := recBelow.Header().Get("Content-Encoding"); ce != "" {
		t.Fatalf("payload of %d B got Content-Encoding=%q, want empty", len(below), ce)
	}
	if !bytes.Equal(recBelow.Body.Bytes(), below) {
		t.Fatal("small payload body mismatch")
	}

	atThreshold := bytes.Repeat([]byte("y"), gzipMinSize)
	reqAt := httptest.NewRequest(http.MethodGet, "/shelf", nil)
	reqAt.Header.Set("Accept-Encoding", "gzip")
	recAt := httptest.NewRecorder()
	withGzip(recAt, reqAt, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(atThreshold)
	})
	if ce := recAt.Header().Get("Content-Encoding"); ce != "gzip" {
		t.Fatalf("payload of %d B got Content-Encoding=%q, want gzip", len(atThreshold), ce)
	}
	if !bytes.Equal(gunzipBytes(t, recAt.Body.Bytes()), atThreshold) {
		t.Fatal("threshold payload gunzip mismatch")
	}
}

func TestGzipWriterFreeListSurvivesGCAndResetsToDiscard(t *testing.T) {
	// Drain any previously queued writers so this test observes its own writer deterministically.
	for {
		select {
		case <-gzipWriterFreeList:
		default:
			goto drained
		}
	}
drained:

	var sink bytes.Buffer
	gz := getGzipWriter(&sink)
	if _, err := gz.Write([]byte("before-reset")); err != nil {
		t.Fatalf("gz.Write: %v", err)
	}
	if err := gz.Close(); err != nil {
		t.Fatalf("gz.Close: %v", err)
	}
	sink.Reset()

	putGzipWriter(gz)

	// Force multiple GC cycles: sync.Pool would evict, but gzipWriterFreeList must retain gz.
	runtime.GC()
	runtime.GC()

	var queued *gzip.Writer
	select {
	case queued = <-gzipWriterFreeList:
	default:
		t.Fatal("gzipWriterFreeList evicted writer across GC")
	}
	if queued != gz {
		t.Fatal("expected exact *gzip.Writer instance back from gzipWriterFreeList")
	}

	// Writing directly to queued without calling Reset must go to io.Discard, never sink.
	if _, err := queued.Write([]byte("must-not-hit-old-sink")); err != nil {
		t.Fatalf("queued.Write: %v", err)
	}
	if err := queued.Flush(); err != nil {
		t.Fatalf("queued.Flush: %v", err)
	}
	if sink.Len() != 0 {
		t.Fatalf("putGzipWriter failed to Reset(io.Discard): old sink received %d bytes", sink.Len())
	}
	putGzipWriter(queued)
}

func TestGzipConcurrentFreeListAndOverflowRace(t *testing.T) {
	// Spawn well over cap(gzipWriterFreeList) goroutines so both the free-list
	// and sync.Pool overflow paths are exercised concurrently under -race.
	workers := cap(gzipWriterFreeList)*4 + 8
	const iters = 16
	payload := bytes.Repeat([]byte("hashbooks-concurrent-gzip-test-line\n"), (gzipMinSize/36)+16)

	var wg sync.WaitGroup
	errCh := make(chan error, workers)
	for id := range workers {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for range iters {
				req := httptest.NewRequest(http.MethodGet, "/shelf", nil)
				req.Header.Set("Accept-Encoding", "gzip")
				rec := httptest.NewRecorder()
				withGzip(rec, req, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					_, _ = w.Write(payload)
				})
				if rec.Header().Get("Content-Encoding") != "gzip" {
					errCh <- errors.New("missing Content-Encoding: gzip")
					return
				}
				gr, err := gzip.NewReader(bytes.NewReader(rec.Body.Bytes()))
				if err != nil {
					errCh <- err
					return
				}
				decoded, err := io.ReadAll(gr)
				_ = gr.Close()
				if err != nil {
					errCh <- err
					return
				}
				if !bytes.Equal(decoded, payload) {
					errCh <- errors.New("decoded gzip payload mismatch")
					return
				}
			}
		}(id)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent withGzip error: %v", err)
	}
}

func TestRenderBufPoolDropsOversizedAndResets(t *testing.T) {
	// Oversized buffer (> 256 KiB) must be dropped instead of pooled.
	oversized := bytes.NewBuffer(make([]byte, 0, maxPooledRenderBuf+1))
	oversized.WriteString("oversized-payload")
	putRenderBuf(oversized)

	for range 64 {
		b := getRenderBuf()
		if b == oversized {
			t.Fatal("oversized buffer was returned to renderBufPool")
		}
		if b.Cap() > maxPooledRenderBuf {
			t.Fatalf("pooled render buffer cap = %d, exceeds maxPooledRenderBuf (%d)", b.Cap(), maxPooledRenderBuf)
		}
		if b.Cap() < defaultRenderBufCap {
			t.Fatalf("pooled render buffer cap = %d, want >= %d", b.Cap(), defaultRenderBufCap)
		}
		if b.Len() != 0 {
			t.Fatalf("borrowed render buffer len = %d, want 0", b.Len())
		}
	}

	// Normal buffer (<= maxPooledRenderBuf) is reset when returned.
	normal := getRenderBuf()
	normal.WriteString("some rendered html")
	putRenderBuf(normal)
	if normal.Len() != 0 {
		t.Fatalf("putRenderBuf did not reset buffer length: got %d", normal.Len())
	}

	// Boundary buffer (== maxPooledRenderBuf) is also reset and accepted.
	atCap := bytes.NewBuffer(make([]byte, 0, maxPooledRenderBuf))
	atCap.WriteString("exact-cap")
	putRenderBuf(atCap)
	if atCap.Len() != 0 {
		t.Fatalf("putRenderBuf did not reset max-cap buffer: got %d", atCap.Len())
	}
}

func TestRenderBufReturnedOnTemplateError(t *testing.T) {
	failTmpl := template.Must(template.New("base").Funcs(template.FuncMap{
		"boom": func() (string, error) { return "", errors.New("synthetic template failure") },
	}).Parse(`{{define "base"}}prefix-{{boom}}{{end}}`))
	okTmpl := template.Must(template.New("base").Parse(`{{define "base"}}ok-{{.}}{{end}}`))

	srv := &Server{
		pages: map[string]*template.Template{
			"fail.html": failTmpl,
			"ok.html":   okTmpl,
		},
	}

	recErr := httptest.NewRecorder()
	srv.render(recErr, "fail.html", http.StatusOK, nil)
	if recErr.Code != http.StatusInternalServerError {
		t.Fatalf("error render status = %d, want 500", recErr.Code)
	}

	recOK := httptest.NewRecorder()
	srv.render(recOK, "ok.html", http.StatusOK, "clean")
	if recOK.Code != http.StatusOK {
		t.Fatalf("ok render status = %d, want 200", recOK.Code)
	}
	if recOK.Body.String() != "ok-clean" {
		t.Fatalf("ok render body = %q, want %q (buffer must be reset after error)", recOK.Body.String(), "ok-clean")
	}
}
