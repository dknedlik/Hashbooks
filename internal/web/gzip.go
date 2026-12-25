package web

import (
	"compress/gzip"
	"io"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
)

const gzipMinSize = 512

var gzipWriterPool = sync.Pool{
	New: func() any {
		w, err := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
		if err != nil {
			panic(err)
		}
		return w
	},
}

func acceptsGzip(r *http.Request) bool {
	ae := r.Header.Get("Accept-Encoding")
	if ae == "" {
		return false
	}
	for part := range strings.SplitSeq(ae, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, params, hasParams := strings.Cut(part, ";")
		name = strings.ToLower(strings.TrimSpace(name))
		if name != "gzip" {
			continue
		}
		if !hasParams {
			return true
		}
		q := 1.0
		for param := range strings.SplitSeq(params, ";") {
			k, v, ok := strings.Cut(strings.TrimSpace(param), "=")
			if ok && strings.EqualFold(strings.TrimSpace(k), "q") {
				if parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
					q = parsed
				} else {
					q = 0
				}
			}
		}
		return q > 0
	}
	return false
}

func isGzipEligibleRequest(r *http.Request) bool {
	if r.Method == http.MethodHead {
		return false
	}
	// Never wrap streaming chunked HTML progress output.
	if r.Method == http.MethodPost &&
		(r.URL.Path == "/import" || (strings.HasPrefix(r.URL.Path, "/import/") && strings.HasSuffix(r.URL.Path, "/rematch"))) {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/covers/") {
		return false
	}
	if strings.HasPrefix(r.URL.Path, "/static/") {
		switch strings.ToLower(path.Ext(r.URL.Path)) {
		case ".png", ".jpg", ".jpeg":
			return false
		}
	}
	return true
}

func addVaryAcceptEncoding(h http.Header) {
	for _, existing := range h.Values("Vary") {
		for token := range strings.SplitSeq(existing, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "Accept-Encoding") {
				return
			}
		}
	}
	h.Add("Vary", "Accept-Encoding")
}

type gzipResponseWriter struct {
	http.ResponseWriter
	status      int
	wroteHeader bool
	bypass      bool
	started     bool
	gz          *gzip.Writer
	buf         []byte
}

func (g *gzipResponseWriter) WriteHeader(code int) {
	if g.wroteHeader {
		return
	}
	g.status = code
	g.wroteHeader = true
	if code == http.StatusNoContent || code == http.StatusNotModified || (code >= 100 && code < 200) ||
		g.Header().Get("Content-Encoding") != "" {
		g.bypass = true
		g.ResponseWriter.WriteHeader(code)
		return
	}
	// Wait until we know the payload size before sending headers so tiny
	// responses avoid gzip framing overhead and keep Content-Length intact.
}

func (g *gzipResponseWriter) startGzip() {
	g.started = true
	if g.status == 0 {
		g.status = http.StatusOK
	}
	g.wroteHeader = true
	h := g.Header()
	h.Del("Content-Length")
	h.Set("Content-Encoding", "gzip")
	addVaryAcceptEncoding(h)
	g.ResponseWriter.WriteHeader(g.status)
	gz := gzipWriterPool.Get().(*gzip.Writer)
	gz.Reset(g.ResponseWriter)
	g.gz = gz
}

func (g *gzipResponseWriter) flushRaw() {
	g.bypass = true
	if g.status == 0 {
		g.status = http.StatusOK
	}
	g.wroteHeader = true
	g.ResponseWriter.WriteHeader(g.status)
	if len(g.buf) > 0 {
		_, _ = g.ResponseWriter.Write(g.buf)
		g.buf = g.buf[:0]
	}
}

func (g *gzipResponseWriter) Write(p []byte) (int, error) {
	if g.bypass {
		if !g.wroteHeader {
			g.WriteHeader(http.StatusOK)
		}
		return g.ResponseWriter.Write(p)
	}
	if g.started {
		return g.gz.Write(p)
	}
	if g.Header().Get("Content-Encoding") != "" {
		g.bypass = true
		if g.status == 0 {
			g.status = http.StatusOK
		}
		g.wroteHeader = true
		g.ResponseWriter.WriteHeader(g.status)
		if len(g.buf) > 0 {
			_, _ = g.ResponseWriter.Write(g.buf)
			g.buf = g.buf[:0]
		}
		return g.ResponseWriter.Write(p)
	}
	if len(g.buf)+len(p) < gzipMinSize {
		g.buf = append(g.buf, p...)
		return len(p), nil
	}
	g.startGzip()
	if len(g.buf) > 0 {
		if _, err := g.gz.Write(g.buf); err != nil {
			return 0, err
		}
		g.buf = g.buf[:0]
	}
	return g.gz.Write(p)
}

func (g *gzipResponseWriter) Flush() {
	if g.started && g.gz != nil {
		_ = g.gz.Flush()
	} else if !g.bypass {
		g.flushRaw()
	}
	if f, ok := g.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *gzipResponseWriter) Unwrap() http.ResponseWriter {
	return g.ResponseWriter
}

func (g *gzipResponseWriter) close() {
	if g.started && g.gz != nil {
		_ = g.gz.Close()
		g.gz.Reset(io.Discard)
		gzipWriterPool.Put(g.gz)
		g.gz = nil
		return
	}
	if g.bypass {
		return
	}
	if g.wroteHeader || len(g.buf) > 0 {
		g.flushRaw()
	}
}

// withGzip runs next with pooled gzip compression (BestSpeed) when eligible.
func withGzip(w http.ResponseWriter, r *http.Request, next http.HandlerFunc) {
	if !isGzipEligibleRequest(r) {
		next(w, r)
		return
	}
	addVaryAcceptEncoding(w.Header())
	if !acceptsGzip(r) {
		next(w, r)
		return
	}
	gw := &gzipResponseWriter{ResponseWriter: w}
	defer gw.close()
	next(gw, r)
}
