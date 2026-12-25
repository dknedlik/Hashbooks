package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"hashbooks/internal/store"
)

const (
	defaultCompactInterval = 6 * time.Hour
	defaultCompactWALSize  = "64MiB"
	defaultCompactPoll     = 30 * time.Second
	maxAdminBodyBytes      = 8 << 10
)

type adminBackupRequest struct {
	DataDir string `json:"data_dir"`
	Out     string `json:"out"`
}

type adminBackupResponse struct {
	Out string `json:"out"`
}

type adminCompactRequest struct {
	DataDir string `json:"data_dir"`
}

type adminCompactResponse struct {
	LSN            uint64 `json:"lsn"`
	WALBytesBefore int64  `json:"wal_bytes_before"`
	WALBytesAfter  int64  `json:"wal_bytes_after"`
}

type adminErrorResponse struct {
	Error string `json:"error"`
}

type adminServer struct {
	srv  *http.Server
	done chan struct{}
}

func resolveAdminSock(dataDir, raw string) string {
	s := strings.TrimSpace(raw)
	if strings.EqualFold(s, "none") {
		return ""
	}
	if s != "" {
		return s
	}
	return filepath.Join(dataDir, "admin.sock")
}

func startAdminServer(sockPath, dataDir string, st *store.Store, logger *slog.Logger) (*adminServer, error) {
	if sockPath == "" {
		return nil, nil
	}
	if err := os.MkdirAll(filepath.Dir(sockPath), 0700); err != nil {
		return nil, fmt.Errorf("create admin socket directory: %w", err)
	}
	if info, err := os.Lstat(sockPath); err == nil {
		if info.Mode()&os.ModeSocket == 0 {
			return nil, fmt.Errorf("admin socket path %q exists and is not a socket", sockPath)
		}
		if conn, dialErr := net.DialTimeout("unix", sockPath, 200*time.Millisecond); dialErr == nil {
			_ = conn.Close()
			return nil, fmt.Errorf("admin socket %q is already in use", sockPath)
		} else if !errors.Is(dialErr, syscall.ECONNREFUSED) && !errors.Is(dialErr, syscall.ENOENT) {
			return nil, fmt.Errorf("probe admin socket %q: %w", sockPath, dialErr)
		}
		if err := os.Remove(sockPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("remove stale admin socket %q: %w", sockPath, err)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("stat admin socket %q: %w", sockPath, err)
	}

	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		return nil, fmt.Errorf("listen on admin socket %q: %w", sockPath, err)
	}
	if err := os.Chmod(sockPath, 0600); err != nil {
		_ = ln.Close()
		_ = os.Remove(sockPath)
		return nil, fmt.Errorf("chmod admin socket %q: %w", sockPath, err)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/backup", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeAdminJSON(w, http.StatusMethodNotAllowed, adminErrorResponse{Error: "method not allowed"})
			return
		}
		var req adminBackupRequest
		dec := json.NewDecoder(io.LimitReader(r.Body, maxAdminBodyBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeAdminJSON(w, http.StatusBadRequest, adminErrorResponse{Error: "invalid request body"})
			return
		}
		if status, msg := validateAdminDataDir(req.DataDir, dataDir); status != 0 {
			writeAdminJSON(w, status, adminErrorResponse{Error: msg})
			return
		}
		outDir := strings.TrimSpace(req.Out)
		if outDir == "" || !filepath.IsAbs(outDir) {
			writeAdminJSON(w, http.StatusBadRequest, adminErrorResponse{Error: "out must be an absolute path"})
			return
		}
		start := time.Now()
		if err := st.Backup(outDir); err != nil {
			status := http.StatusInternalServerError
			switch {
			case errors.Is(err, store.ErrInvalid):
				status = http.StatusBadRequest
			case errors.Is(err, store.ErrConflict):
				status = http.StatusConflict
			}
			logger.Error("online backup failed", "out", outDir, "err", err)
			writeAdminJSON(w, status, adminErrorResponse{Error: err.Error()})
			return
		}
		logger.Info("online backup completed", "out", outDir, "duration_ms", time.Since(start).Milliseconds())
		writeAdminJSON(w, http.StatusOK, adminBackupResponse{Out: outDir})
	})

	mux.HandleFunc("/compact", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			writeAdminJSON(w, http.StatusMethodNotAllowed, adminErrorResponse{Error: "method not allowed"})
			return
		}
		var req adminCompactRequest
		dec := json.NewDecoder(io.LimitReader(r.Body, maxAdminBodyBytes))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&req); err != nil {
			writeAdminJSON(w, http.StatusBadRequest, adminErrorResponse{Error: "invalid request body"})
			return
		}
		if status, msg := validateAdminDataDir(req.DataDir, dataDir); status != 0 {
			writeAdminJSON(w, status, adminErrorResponse{Error: msg})
			return
		}
		start := time.Now()
		walBefore := st.WALBytes()
		if err := st.Compact(); err != nil {
			logger.Error("online compaction failed", "err", err)
			writeAdminJSON(w, http.StatusInternalServerError, adminErrorResponse{Error: err.Error()})
			return
		}
		resp := adminCompactResponse{
			LSN:            st.LSN(),
			WALBytesBefore: walBefore,
			WALBytesAfter:  st.WALBytes(),
		}
		logger.Info("online compaction completed",
			"lsn", resp.LSN,
			"wal_bytes_before", resp.WALBytesBefore,
			"wal_bytes_after", resp.WALBytesAfter,
			"duration_ms", time.Since(start).Milliseconds(),
		)
		writeAdminJSON(w, http.StatusOK, resp)
	})

	srv := &http.Server{
		Handler:           mux,
		ReadHeaderTimeout: 5 * time.Second,
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("admin socket server stopped unexpectedly", "path", sockPath, "err", err)
		}
	}()

	return &adminServer{srv: srv, done: done}, nil
}

func validateAdminDataDir(reqDataDir, serverDataDir string) (int, string) {
	reqDir := strings.TrimSpace(reqDataDir)
	if reqDir == "" || !filepath.IsAbs(reqDir) {
		return http.StatusBadRequest, "data_dir must be an absolute path"
	}
	serverInfo, err := os.Stat(serverDataDir)
	if err != nil {
		return http.StatusConflict, "admin socket serves a different store directory"
	}
	reqInfo, err := os.Stat(reqDir)
	if err != nil || !os.SameFile(serverInfo, reqInfo) {
		return http.StatusConflict, "admin socket serves a different store directory"
	}
	return 0, ""
}

func (a *adminServer) Close(ctx context.Context) error {
	if a == nil {
		return nil
	}
	err := a.srv.Shutdown(ctx)
	<-a.done
	return err
}

func writeAdminJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func tryAdminPost(sockPath, endpoint string, payload any, out any) (bool, error) {
	if sockPath == "" {
		return false, nil
	}
	info, err := os.Lstat(sockPath)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat admin socket %q: %w", sockPath, err)
	}
	if info.Mode()&os.ModeSocket == 0 {
		return false, fmt.Errorf("admin socket path %q is not a unix socket", sockPath)
	}

	var body io.Reader
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return false, err
		}
		body = bytes.NewReader(raw)
	}

	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			var d net.Dialer
			d.Timeout = 2 * time.Second
			return d.DialContext(ctx, "unix", sockPath)
		},
	}
	defer transport.CloseIdleConnections()

	client := &http.Client{Transport: transport}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, "http://unix"+endpoint, body)
	if err != nil {
		return false, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		if errors.Is(err, syscall.ECONNREFUSED) || errors.Is(err, syscall.ENOENT) {
			return false, nil
		}
		return true, err
	}
	defer func() { _ = resp.Body.Close() }()

	rawResp, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return true, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		var errResp adminErrorResponse
		if json.Unmarshal(rawResp, &errResp) == nil && errResp.Error != "" {
			return true, errors.New(errResp.Error)
		}
		return true, fmt.Errorf("admin %s returned HTTP %d", endpoint, resp.StatusCode)
	}
	if out != nil {
		if err := json.Unmarshal(rawResp, out); err != nil {
			return true, fmt.Errorf("decode admin response: %w", err)
		}
	}
	return true, nil
}

func startCompactionLoop(ctx context.Context, st *store.Store, logger *slog.Logger, interval, pollEvery time.Duration, maxWALBytes int64) func() {
	if interval <= 0 && maxWALBytes <= 0 {
		return func() {}
	}
	if pollEvery <= 0 {
		pollEvery = defaultCompactPoll
	}

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var sizeTicker, intervalTicker *time.Ticker
		var sizeC, intervalC <-chan time.Time
		if maxWALBytes > 0 {
			sizeTicker = time.NewTicker(pollEvery)
			defer sizeTicker.Stop()
			sizeC = sizeTicker.C
		}
		if interval > 0 {
			intervalTicker = time.NewTicker(interval)
			defer intervalTicker.Stop()
			intervalC = intervalTicker.C
		}
		compact := func(reason string, walBytes int64) bool {
			start := time.Now()
			if err := st.Compact(); err != nil {
				logger.Error("periodic compaction failed", "reason", reason, "wal_bytes", walBytes, "err", err)
				return false
			}
			logger.Info("periodic compaction completed",
				"reason", reason,
				"wal_bytes_before", walBytes,
				"lsn", st.LSN(),
				"duration_ms", time.Since(start).Milliseconds(),
			)
			return true
		}
		for {
			select {
			case <-ctx.Done():
				return
			case <-sizeC:
				walBytes := st.WALBytes()
				if walBytes < maxWALBytes {
					continue
				}
				if compact("wal_size", walBytes) && intervalTicker != nil {
					intervalTicker.Reset(interval)
				}
			case <-intervalC:
				walBytes := st.WALBytes()
				if walBytes <= 0 {
					continue
				}
				compact("interval", walBytes)
			}
		}
	}()
	return wg.Wait
}

func parseByteSizeOrZero(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" || strings.EqualFold(s, "0b") {
		return 0, nil
	}
	return parseMemLimit(s)
}

func parseDurationOrZero(raw string) (time.Duration, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d < 0 {
		return 0, fmt.Errorf("negative duration %q", raw)
	}
	return d, nil
}
