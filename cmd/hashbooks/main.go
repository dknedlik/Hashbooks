// Command hashbooks runs the single-binary HashBooks reading tracker server and
// offline store maintenance subcommands (backup, verify, inspect, salvage).
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"

	"hashbooks/internal/catalog"
	"hashbooks/internal/mcp"
	"hashbooks/internal/model"
	"hashbooks/internal/olarchive"
	"hashbooks/internal/service"
	"hashbooks/internal/store"
	"hashbooks/internal/web"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || strings.HasPrefix(args[0], "-") {
		return runServe(args, stdout, stderr)
	}
	sub := args[0]
	rest := args[1:]
	switch sub {
	case "serve":
		return runServe(rest, stdout, stderr)
	case "backup":
		return runBackup(rest, stdout, stderr)
	case "compact":
		return runCompact(rest, stdout, stderr)
	case "verify":
		return runVerify(rest, stdout, stderr)
	case "inspect":
		return runInspect(rest, stdout, stderr)
	case "salvage":
		return runSalvage(rest, stdout, stderr)
	case "export-submissions":
		return runExportSubmissions(rest, stdout, stderr)
	case "-h", "--help", "help":
		printUsage(stdout)
		return 0
	default:
		_, _ = fmt.Fprintf(stderr, "unknown subcommand %q\n\n", sub)
		printUsage(stderr)
		return 2
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, `Usage: hashbooks <command> [flags]

Commands:
  serve    Start the HTTP server (default when omitted)
  backup   Create and verify a point-in-time store backup (live or offline)
  compact  Compact snapshot and truncate WAL (live or offline)
  verify   Verify snapshot, WAL, invariants, and TOTP key in a store directory
  inspect             Print a diagnostic report for a store directory
  salvage             Recover a snapshot and valid WAL prefix into a clean directory
  export-submissions  Export catalog submissions read-only as JSONL`)
}

func envString(primary, legacy, fallback string) string {
	if v := strings.TrimSpace(os.Getenv(primary)); v != "" {
		return v
	}
	if legacy != "" {
		if v := strings.TrimSpace(os.Getenv(legacy)); v != "" {
			return v
		}
	}
	return fallback
}

func envBool(primary, legacy string) bool {
	raw := strings.TrimSpace(os.Getenv(primary))
	if raw == "" && legacy != "" {
		raw = strings.TrimSpace(os.Getenv(legacy))
	}
	switch strings.ToLower(raw) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func parseMemLimit(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, errors.New("empty memory limit")
	}
	split := 0
	for split < len(s) && s[split] >= '0' && s[split] <= '9' {
		split++
	}
	if split == 0 {
		return 0, fmt.Errorf("invalid memory limit %q", raw)
	}
	num, err := strconv.ParseInt(s[:split], 10, 64)
	if err != nil || num <= 0 {
		return 0, fmt.Errorf("invalid memory limit %q", raw)
	}
	unit := strings.ToLower(strings.TrimSpace(s[split:]))
	var mult int64
	switch unit {
	case "", "b":
		mult = 1
	case "k", "kb":
		mult = 1000
	case "ki", "kib":
		mult = 1 << 10
	case "m", "mb":
		mult = 1_000_000
	case "mi", "mib":
		mult = 1 << 20
	case "g", "gb":
		mult = 1_000_000_000
	case "gi", "gib":
		mult = 1 << 30
	case "t", "tb":
		mult = 1_000_000_000_000
	case "ti", "tib":
		mult = 1 << 40
	default:
		return 0, fmt.Errorf("unknown memory unit %q in %q", unit, raw)
	}
	const maxInt64 = int64(^uint64(0) >> 1)
	if num > maxInt64/mult {
		return 0, fmt.Errorf("memory limit %q overflows int64", raw)
	}
	return num * mult, nil
}

const defaultUserIdleTTL = 30 * time.Minute

func parseUserEvictionConfig(idleTTLStr, maxResidentStr string) (time.Duration, int, error) {
	idleTTL, err := parseDurationOrZero(idleTTLStr)
	if err != nil {
		return 0, 0, fmt.Errorf("parsing -user-idle-ttl: %w", err)
	}
	rawMax := strings.TrimSpace(maxResidentStr)
	if rawMax == "" || rawMax == "0" {
		return idleTTL, 0, nil
	}
	maxRes, err := strconv.Atoi(rawMax)
	if err != nil || maxRes < 0 {
		return 0, 0, fmt.Errorf("invalid -max-resident-users %q (must be a non-negative integer)", maxResidentStr)
	}
	return idleTTL, maxRes, nil
}

func parseNonNegativeInt(raw, flagName string) (int, error) {
	s := strings.TrimSpace(raw)
	if s == "" || s == "0" {
		return 0, nil
	}
	v, err := strconv.Atoi(s)
	if err != nil || v < 0 {
		return 0, fmt.Errorf("invalid -%s %q (must be a non-negative integer)", flagName, raw)
	}
	return v, nil
}

func applyRuntimeProfileConfig(mutexFraction, blockRate int, logger *slog.Logger) {
	if mutexFraction > 0 {
		runtime.SetMutexProfileFraction(mutexFraction)
		logger.Info("mutex profiling enabled", "fraction", mutexFraction)
	}
	if blockRate > 0 {
		runtime.SetBlockProfileRate(blockRate)
		logger.Info("block profiling enabled", "rate", blockRate)
	}
}

func runServe(args []string, stdout, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return runServeContext(ctx, args, stdout, stderr, nil)
}

func runServeContext(ctx context.Context, args []string, stdout, stderr io.Writer, onListen func(addr string)) int {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)

	addr := fs.String("addr", envString("HB_ADDR", "PZ_ADDR", ":8080"), "HTTP listen address")
	dataDir := fs.String("data", envString("HB_DATA", "PZ_DATA", "./data"), "Store data directory")
	coversDir := fs.String("covers", envString("HB_COVERS", "PZ_COVERS", ""), "Cover cache directory (default <data>/covers)")
	baseURL := fs.String("base-url", envString("HB_BASE_URL", "PZ_BASE_URL", ""), "Public base URL for OAuth callbacks and Origin checks")
	insecureHTTP := fs.Bool("insecure-http", envBool("HB_INSECURE_HTTP", "PZ_INSECURE_HTTP"), "Allow plain HTTP cookies (local development only)")
	disableRemote := fs.Bool("disable-remote", envBool("HB_DISABLE_REMOTE", "PZ_DISABLE_REMOTE"), "Disable remote Open Library lookups and cover fetches")
	remoteCovers := fs.Bool("remote-covers", envBool("HB_REMOTE_COVERS", ""), "Enable runtime remote cover fetching (Apple Books, Google Books, Open Library); off by default")
	googleBooksAPIKey := fs.String("google-books-api-key", "", "Google Books API key for cover lookup (default: $HB_GOOGLE_BOOKS_API_KEY)")
	olArchiveFlag := fs.String("ol-archive", envString("HB_OL_ARCHIVE", "", ""), "Path to read-only Open Library L2 archive (default auto-detect <data>/ol-archive.bin)")
	trustProxy := fs.Bool("trust-proxy", envBool("HB_TRUST_PROXY", ""), "Trust CF-Connecting-IP / X-Forwarded-For from loopback or private proxy peers")
	disableLocalAuth := fs.Bool("disable-local-auth", envBool("HB_DISABLE_LOCAL_AUTH", "PZ_DISABLE_LOCAL_AUTH"), "Disable local registration, password sign-in, and password changes")
	memLimitStr := fs.String("mem-limit", envString("HB_MEM_LIMIT", "PZ_MEM_LIMIT", ""), "Go runtime memory limit (e.g. 3200MiB, 4GiB)")
	adminSockFlag := fs.String("admin-sock", envString("HB_ADMIN_SOCK", "", ""), "Unix socket path for live backup/compact (default <data>/admin.sock, \"none\" to disable)")
	compactIntervalStr := fs.String("compact-interval", envString("HB_COMPACT_INTERVAL", "", defaultCompactInterval.String()), "Maximum interval between WAL compactions when non-empty (0 disables)")
	compactWALStr := fs.String("compact-wal-bytes", envString("HB_COMPACT_WAL_BYTES", "", defaultCompactWALSize), "Compact WAL once it reaches this size (0 disables)")
	userIdleTTLStr := fs.String("user-idle-ttl", envString("HB_USER_IDLE_TTL", "", defaultUserIdleTTL.String()), "Idle TTL before evicting resident per-user libraries (0 disables)")
	maxResidentStr := fs.String("max-resident-users", envString("HB_MAX_RESIDENT_USERS", "", "0"), "Maximum number of resident per-user libraries (0 unlimited)")
	mutexProfileFractionStr := fs.String("mutex-profile-fraction", envString("HB_MUTEX_PROFILE_FRACTION", "", "0"), "Fraction of mutex contention events reported in pprof (0 disables)")
	blockProfileRateStr := fs.String("block-profile-rate", envString("HB_BLOCK_PROFILE_RATE", "", "0"), "Fraction of goroutine blocking events reported in pprof, in nanoseconds (0 disables)")

	if err := fs.Parse(args); err != nil {
		return 2
	}

	logger := slog.New(slog.NewTextHandler(stdout, nil))

	var memLimitBytes int64
	if strings.TrimSpace(*memLimitStr) != "" {
		n, err := parseMemLimit(*memLimitStr)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
			return 2
		}
		memLimitBytes = n
		debug.SetMemoryLimit(memLimitBytes)
	}

	compactInterval, err := parseDurationOrZero(*compactIntervalStr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error parsing -compact-interval: %v\n", err)
		return 2
	}
	compactWALBytes, err := parseByteSizeOrZero(*compactWALStr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error parsing -compact-wal-bytes: %v\n", err)
		return 2
	}
	userIdleTTL, maxResidentUsers, err := parseUserEvictionConfig(*userIdleTTLStr, *maxResidentStr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}
	mutexProfileFraction, err := parseNonNegativeInt(*mutexProfileFractionStr, "mutex-profile-fraction")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}
	blockProfileRate, err := parseNonNegativeInt(*blockProfileRateStr, "block-profile-rate")
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}

	resolvedCovers := strings.TrimSpace(*coversDir)
	if resolvedCovers == "" {
		resolvedCovers = filepath.Join(*dataDir, "covers")
	}
	pendingCoversDir := filepath.Join(*dataDir, "pending_covers")
	if overlap, err := pathsOverlap(resolvedCovers, pendingCoversDir); err != nil {
		_, _ = fmt.Fprintf(stderr, "error validating covers directories: %v\n", err)
		return 2
	} else if overlap {
		_, _ = fmt.Fprintf(stderr, "error: public covers directory %q must not overlap quarantined pending covers directory %q\n", resolvedCovers, pendingCoversDir)
		return 2
	}

	appleKeyPath := envString("HB_APPLE_PRIVATE_KEY_PATH", "PZ_APPLE_PRIVATE_KEY_PATH", "")
	var applePEM string
	if appleKeyPath != "" {
		b, err := os.ReadFile(appleKeyPath)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error reading HB_APPLE_PRIVATE_KEY_PATH %q: %v\n", appleKeyPath, err)
			return 1
		}
		applePEM = string(b)
	}

	googleCfg := web.OAuthConfig{
		ClientID:     envString("HB_GOOGLE_CLIENT_ID", "PZ_GOOGLE_CLIENT_ID", ""),
		ClientSecret: envString("HB_GOOGLE_CLIENT_SECRET", "PZ_GOOGLE_CLIENT_SECRET", ""),
	}
	githubCfg := web.OAuthConfig{
		ClientID:     envString("HB_GITHUB_CLIENT_ID", "PZ_GITHUB_CLIENT_ID", ""),
		ClientSecret: envString("HB_GITHUB_CLIENT_SECRET", "PZ_GITHUB_CLIENT_SECRET", ""),
	}
	appleCfg := web.AppleOAuthConfig{
		ClientID:      envString("HB_APPLE_CLIENT_ID", "PZ_APPLE_CLIENT_ID", ""),
		TeamID:        envString("HB_APPLE_TEAM_ID", "PZ_APPLE_TEAM_ID", ""),
		KeyID:         envString("HB_APPLE_KEY_ID", "PZ_APPLE_KEY_ID", ""),
		PrivateKeyPEM: applePEM,
	}

	var providers []string
	if googleCfg.ClientID != "" && googleCfg.ClientSecret != "" {
		providers = append(providers, "google")
	}
	if githubCfg.ClientID != "" && githubCfg.ClientSecret != "" {
		providers = append(providers, "github")
	}
	if appleCfg.ClientID != "" && appleCfg.TeamID != "" && appleCfg.KeyID != "" && appleCfg.PrivateKeyPEM != "" {
		providers = append(providers, "apple")
	}

	if *disableLocalAuth && len(providers) == 0 {
		_, _ = fmt.Fprintln(stderr, "error: -disable-local-auth requires at least one configured OAuth provider (Google, GitHub, or Apple)")
		return 2
	}

	applyRuntimeProfileConfig(mutexProfileFraction, blockProfileRate, logger)

	st, err := store.Open(*dataDir, store.Options{
		UserIdleTTL:      userIdleTTL,
		MaxResidentUsers: maxResidentUsers,
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error opening store %q: %v\n", *dataDir, err)
		return 1
	}
	defer func() {
		if cerr := st.Close(); cerr != nil {
			logger.Error("store close failed", "err", cerr)
		}
	}()

	var arch *olarchive.Reader
	resolvedArchive := strings.TrimSpace(*olArchiveFlag)
	if resolvedArchive != "" {
		arch, err = olarchive.Open(resolvedArchive)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error opening ol-archive %q: %v\n", resolvedArchive, err)
			return 1
		}
	} else {
		candidate := filepath.Join(*dataDir, "ol-archive.bin")
		if _, statErr := os.Stat(candidate); statErr == nil {
			resolvedArchive = candidate
			arch, err = olarchive.Open(candidate)
			if err != nil {
				_, _ = fmt.Fprintf(stderr, "error opening ol-archive %q: %v\n", candidate, err)
				return 1
			}
		} else if !errors.Is(statErr, os.ErrNotExist) {
			_, _ = fmt.Fprintf(stderr, "error checking ol-archive %q: %v\n", candidate, statErr)
			return 1
		}
	}
	if arch != nil {
		defer func() {
			if cerr := arch.Close(); cerr != nil {
				logger.Error("ol-archive close failed", "err", cerr)
			}
		}()
		ast := arch.Stats()
		logger.Info("ol-archive opened",
			"path", resolvedArchive,
			"works", ast.WorkCount,
			"editions", ast.EditionCount,
			"isbns", ast.ISBNCount,
			"cold_index", ast.HasColdIndex(),
			"terms", ast.TermCount,
		)
	}

	resolvedGoogleBooksAPIKey := strings.TrimSpace(*googleBooksAPIKey)
	if resolvedGoogleBooksAPIKey == "" {
		resolvedGoogleBooksAPIKey = envString("HB_GOOGLE_BOOKS_API_KEY", "", "")
	}

	disableRemoteCoverFetch := *disableRemote || !*remoteCovers

	svc := service.New(st, service.Options{
		PendingCoversDir: pendingCoversDir,
	})
	cat := catalog.New(st, svc, catalog.Options{
		CoverDir:                resolvedCovers,
		DisableRemote:           *disableRemote,
		DisableRemoteCoverFetch: disableRemoteCoverFetch,
		GoogleBooksAPIKey:       resolvedGoogleBooksAPIKey,
		OLArchive:               arch,
	})
	defer func() {
		if cerr := cat.Close(); cerr != nil {
			logger.Error("catalog close failed", "err", cerr)
		}
	}()
	mcpSrv := mcp.New(svc, cat)
	mcpSrv.SetBaseURL(strings.TrimSpace(*baseURL))
	webSrv, err := web.New(st, svc, cat, mcpSrv, web.Options{
		InsecureHTTP:     *insecureHTTP,
		BaseURL:          strings.TrimSpace(*baseURL),
		Google:           googleCfg,
		GitHub:           githubCfg,
		Apple:            appleCfg,
		TrustProxy:       *trustProxy,
		DisableLocalAuth: *disableLocalAuth,
		ImportDir:        filepath.Join(*dataDir, "imports"),
	})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error initializing web server: %v\n", err)
		return 1
	}
	defer webSrv.Close()

	srv := &http.Server{
		Addr:              *addr,
		Handler:           webSrv,
		ReadHeaderTimeout: 5 * time.Second,
		// Exceed Caddy's default 2m upstream keepalive to prevent dead-connection 502s on POST
		// (also recommend `transport http { keepalive 45s }` in production Caddyfile).
		IdleTimeout: 150 * time.Second,
	}

	httpLn, err := net.Listen("tcp", *addr)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "server listen error: %v\n", err)
		return 1
	}

	adminSock := resolveAdminSock(*dataDir, *adminSockFlag)
	adminSrv, err := startAdminServer(adminSock, *dataDir, st, logger)
	if err != nil {
		_ = httpLn.Close()
		_, _ = fmt.Fprintf(stderr, "error starting admin socket: %v\n", err)
		return 1
	}

	compactCtx, cancelCompact := context.WithCancel(context.Background())
	waitCompact := startCompactionLoop(compactCtx, st, logger, compactInterval, defaultCompactPoll, compactWALBytes)

	cleanupBg := func() {
		webSrv.Close()
		if err := cat.Close(); err != nil {
			logger.Error("catalog shutdown failed", "err", err)
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := adminSrv.Close(shutdownCtx); err != nil {
			logger.Error("admin socket shutdown failed", "err", err)
		}
		cancelCompact()
		waitCompact()
	}

	logger.Info("hashbooks starting",
		"addr", httpLn.Addr().String(),
		"data", *dataDir,
		"covers", resolvedCovers,
		"admin_sock", adminSock,
		"compact_interval", compactInterval.String(),
		"compact_wal_bytes", compactWALBytes,
		"user_idle_ttl", userIdleTTL.String(),
		"max_resident_users", maxResidentUsers,
		"lsn", st.LSN(),
		"oauth_providers", strings.Join(providers, ","),
		"mem_limit_bytes", memLimitBytes,
		"insecure_http", *insecureHTTP,
		"disable_remote", *disableRemote,
		"remote_covers", !disableRemoteCoverFetch,
		"google_books_covers", resolvedGoogleBooksAPIKey != "",
		"trust_proxy", *trustProxy,
		"disable_local_auth", *disableLocalAuth,
	)

	if onListen != nil {
		onListen(httpLn.Addr().String())
	}

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(httpLn); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case err := <-errCh:
		cleanupBg()
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "server error: %v\n", err)
			return 1
		}
		return 0
	case <-ctx.Done():
		logger.Info("shutdown signal received")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		httpErr := srv.Shutdown(shutdownCtx)
		cleanupBg()
		if httpErr != nil {
			logger.Error("graceful shutdown failed", "err", httpErr)
			return 1
		}
		logger.Info("hashbooks stopped cleanly", "lsn", st.LSN())
		return 0
	}
}

func runBackup(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("backup", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data", envString("HB_DATA", "PZ_DATA", "./data"), "Source store directory")
	outDir := fs.String("out", "", "Destination backup directory")
	adminSockFlag := fs.String("admin-sock", envString("HB_ADMIN_SOCK", "", ""), "Unix socket path of running server (default <data>/admin.sock, \"none\" for offline only)")
	fullVerify := fs.Bool("full-verify", false, "Run full semantic store verification instead of O(1)-RAM structural verification")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*outDir) == "" {
		_, _ = fmt.Fprintln(stderr, "error: -out is required")
		return 2
	}
	absOut, err := filepath.Abs(strings.TrimSpace(*outDir))
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error resolving -out %q: %v\n", *outDir, err)
		return 1
	}

	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error resolving -data %q: %v\n", *dataDir, err)
		return 1
	}

	verifyFn := store.VerifyBackupStructural
	if *fullVerify {
		verifyFn = store.VerifyBackup
	}

	adminSock := resolveAdminSock(*dataDir, *adminSockFlag)
	var liveResp adminBackupResponse
	reached, err := tryAdminPost(adminSock, "/backup", adminBackupRequest{DataDir: absData, Out: absOut}, &liveResp)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error creating online backup: %v\n", err)
		return 1
	}
	if reached {
		lsn, err := verifyFn(absOut)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error verifying backup %q: %v\n", *outDir, err)
			return 1
		}
		_, _ = fmt.Fprintf(stdout, "Backup complete and verified (online): %s (LSN %d)\n", *outDir, lsn)
		return 0
	}

	st, err := store.Open(*dataDir, store.Options{})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error opening store %q: %v\n", *dataDir, err)
		return 1
	}
	backupErr := st.Backup(absOut)
	closeErr := st.Close()
	if backupErr != nil {
		_, _ = fmt.Fprintf(stderr, "error creating backup: %v\n", backupErr)
		return 1
	}
	if closeErr != nil {
		_, _ = fmt.Fprintf(stderr, "error closing store: %v\n", closeErr)
		return 1
	}
	lsn, err := verifyFn(absOut)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error verifying backup %q: %v\n", *outDir, err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Backup complete and verified: %s (LSN %d)\n", *outDir, lsn)
	return 0
}

func runCompact(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("compact", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data", envString("HB_DATA", "PZ_DATA", "./data"), "Store directory to compact")
	adminSockFlag := fs.String("admin-sock", envString("HB_ADMIN_SOCK", "", ""), "Unix socket path of running server (default <data>/admin.sock, \"none\" for offline only)")
	force := fs.Bool("force", false, "Force full compaction even on an idle WAL and report generation GC errors")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	absData, err := filepath.Abs(*dataDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error resolving -data %q: %v\n", *dataDir, err)
		return 1
	}

	endpoint := "/compact"
	if *force {
		endpoint = "/compact?force=1"
	}
	adminSock := resolveAdminSock(*dataDir, *adminSockFlag)
	var liveResp adminCompactResponse
	reached, err := tryAdminPost(adminSock, endpoint, adminCompactRequest{DataDir: absData}, &liveResp)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error running online compaction: %v\n", err)
		return 1
	}
	if reached {
		_, _ = fmt.Fprintf(stdout, "Compaction complete (online): %s (LSN %d, WAL %d -> %d bytes)\n",
			*dataDir, liveResp.LSN, liveResp.WALBytesBefore, liveResp.WALBytesAfter)
		return 0
	}

	st, err := store.Open(*dataDir, store.Options{})
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error opening store %q: %v\n", *dataDir, err)
		return 1
	}
	walBefore := st.WALBytes()
	var compactErr error
	if *force {
		compactErr = st.CompactForce()
	} else {
		compactErr = st.Compact()
	}
	lsn := st.LSN()
	walAfter := st.WALBytes()
	closeErr := st.Close()
	if compactErr != nil {
		_, _ = fmt.Fprintf(stderr, "error compacting store: %v\n", compactErr)
		return 1
	}
	if closeErr != nil {
		_, _ = fmt.Fprintf(stderr, "error closing store: %v\n", closeErr)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Compaction complete: %s (LSN %d, WAL %d -> %d bytes)\n",
		*dataDir, lsn, walBefore, walAfter)
	return 0
}

func runVerify(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data", envString("HB_DATA", "PZ_DATA", "./data"), "Store directory to verify")
	structural := fs.Bool("structural", false, "Run O(1)-RAM structural verification (framing, CRC32, LSN, totp.key) instead of full semantic verification")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	verifyFn := store.VerifyBackup
	if *structural {
		verifyFn = store.VerifyBackupStructural
	}
	lsn, err := verifyFn(*dataDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "verification failed: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout, "Verified OK: %s (LSN %d)\n", *dataDir, lsn)
	return 0
}

func runInspect(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("inspect", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data", envString("HB_DATA", "PZ_DATA", "./data"), "Store directory to inspect")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	rep, err := store.InspectDir(*dataDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "inspect failed: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout,
		"Directory:         %s\n"+
			"Snapshot:          exists=%t valid=%t version=%d lsn=%d user_files=%d missing_user_files=%d corrupt_user_files=%d\n"+
			"Prev Snapshot:     exists=%t valid=%t version=%d lsn=%d user_files=%d missing_user_files=%d corrupt_user_files=%d\n"+
			"WAL:               bytes=%d valid_frames=%d valid_lsn=%d corrupt_offset=%d trailing_bytes=%d\n"+
			"TOTP Key Present:  %t\n"+
			"Incomplete Backup: %t\n",
		*dataDir,
		rep.SnapshotExists, rep.SnapshotValid, rep.SnapshotVersion, rep.SnapshotLSN, rep.SnapshotUserFiles, rep.SnapshotMissingUserFiles, rep.SnapshotCorruptUserFiles,
		rep.PrevSnapshotExists, rep.PrevSnapshotValid, rep.PrevSnapshotVersion, rep.PrevSnapshotLSN, rep.PrevSnapshotUserFiles, rep.PrevSnapshotMissingUserFiles, rep.PrevSnapshotCorruptUserFiles,
		rep.WALBytes, rep.WALValidFrames, rep.WALValidLSN, rep.WALCorruptOffset, rep.WALTrailingBytes,
		rep.HasTOTPKey,
		rep.IncompleteBackup,
	)
	return 0
}

func runSalvage(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("salvage", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data", "", "Source store directory")
	outDir := fs.String("out", "", "Destination empty directory for salvaged store")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	if strings.TrimSpace(*dataDir) == "" || strings.TrimSpace(*outDir) == "" {
		_, _ = fmt.Fprintln(stderr, "error: -data and -out are required")
		return 2
	}
	rep, err := store.SalvageDir(*dataDir, *outDir)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "salvage failed: %v\n", err)
		return 1
	}
	_, _ = fmt.Fprintf(stdout,
		"Salvage complete:  %s -> %s\n"+
			"Used Prev Snap:    %t\n"+
			"Recovered Frames:  %d\n"+
			"Recovered LSN:     %d\n"+
			"Stopped At Offset: %d\n"+
			"Dropped Bytes:     %d\n",
		*dataDir, *outDir,
		rep.UsedPrevSnapshot,
		rep.RecoveredFrames,
		rep.RecoveredLSN,
		rep.StoppedAtOffset,
		rep.DroppedBytes,
	)
	return 0
}

func parseSubmissionStatusFlag(raw string) (model.SubmissionStatus, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "", "open":
		return model.SubmissionOpen, nil
	case "approved":
		return model.SubmissionApproved, nil
	case "rejected":
		return model.SubmissionRejected, nil
	case "withdrawn":
		return model.SubmissionWithdrawn, nil
	case "all":
		return 0, nil
	default:
		return 0, fmt.Errorf("invalid -status %q (expected open, approved, rejected, withdrawn, or all)", raw)
	}
}

func resolvePathWithAncestors(path string) (string, error) {
	realPath, err := filepath.EvalSymlinks(path)
	if !errors.Is(err, os.ErrNotExist) {
		return realPath, err
	}
	parent := filepath.Dir(path)
	if parent == path {
		return path, nil
	}
	resolvedParent, err := resolvePathWithAncestors(parent)
	if err != nil {
		return "", err
	}
	return filepath.Join(resolvedParent, filepath.Base(path)), nil
}

func pathInsideOrEqual(candidate, container string) (bool, error) {
	absCand, err := filepath.Abs(candidate)
	if err != nil {
		return false, err
	}
	absCont, err := filepath.Abs(container)
	if err != nil {
		return false, err
	}
	realCand, err := resolvePathWithAncestors(absCand)
	if err != nil {
		return false, err
	}
	realCont, err := resolvePathWithAncestors(absCont)
	if err != nil {
		return false, err
	}
	if rel, err := filepath.Rel(realCont, realCand); err == nil {
		if rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))) {
			return true, nil
		}
	}
	contInfo, err := os.Stat(realCont)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for p := realCand; ; p = filepath.Dir(p) {
		info, statErr := os.Stat(p)
		if statErr == nil && os.SameFile(contInfo, info) {
			return true, nil
		}
		if statErr != nil && !errors.Is(statErr, os.ErrNotExist) {
			return false, statErr
		}
		if p == filepath.Dir(p) {
			break
		}
	}
	return false, nil
}

func pathsOverlap(a, b string) (bool, error) {
	inAB, err := pathInsideOrEqual(a, b)
	if err != nil || inAB {
		return inAB, err
	}
	return pathInsideOrEqual(b, a)
}

func runExportSubmissions(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("export-submissions", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data", envString("HB_DATA", "PZ_DATA", "./data"), "Source store directory (opened strictly read-only)")
	statusFlag := fs.String("status", "open", "Filter by status: open, approved, rejected, withdrawn, or all")
	outPath := fs.String("out", "", "Output JSONL file path (default stdout; must not exist or be inside -data)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	statusFilter, err := parseSubmissionStatusFlag(*statusFlag)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}

	trimmedOut := strings.TrimSpace(*outPath)
	if trimmedOut != "" {
		inside, err := pathInsideOrEqual(trimmedOut, *dataDir)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error resolving -out %q: %v\n", trimmedOut, err)
			return 2
		}
		if inside {
			_, _ = fmt.Fprintf(stderr, "error: -out %q must not be inside -data %q\n", trimmedOut, *dataDir)
			return 2
		}
		if _, err := os.Lstat(trimmedOut); err == nil {
			_, _ = fmt.Fprintf(stderr, "error: output file %q already exists\n", trimmedOut)
			return 1
		} else if !errors.Is(err, os.ErrNotExist) {
			_, _ = fmt.Fprintf(stderr, "error checking output file %q: %v\n", trimmedOut, err)
			return 1
		}
	}

	records, err := store.ExportCatalogSubmissionsReadOnly(*dataDir, statusFilter)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "export-submissions failed: %v\n", err)
		return 1
	}

	dst := stdout
	var outFile *os.File
	if trimmedOut != "" {
		f, err := os.OpenFile(trimmedOut, os.O_WRONLY|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
		if err != nil {
			_, _ = fmt.Fprintf(stderr, "error creating output file %q: %v\n", trimmedOut, err)
			return 1
		}
		outFile = f
		dst = f
	}
	cleanupOut := func() {
		if outFile != nil {
			_ = outFile.Close()
			_ = os.Remove(trimmedOut)
		}
	}
	bw := bufio.NewWriter(dst)
	enc := json.NewEncoder(bw)
	enc.SetEscapeHTML(false)
	for _, rec := range records {
		if err := enc.Encode(rec); err != nil {
			cleanupOut()
			_, _ = fmt.Fprintf(stderr, "error writing submission %d: %v\n", rec.ID, err)
			return 1
		}
	}
	if err := bw.Flush(); err != nil {
		cleanupOut()
		_, _ = fmt.Fprintf(stderr, "error flushing output: %v\n", err)
		return 1
	}
	if outFile != nil {
		if err := outFile.Close(); err != nil {
			_ = os.Remove(trimmedOut)
			_, _ = fmt.Fprintf(stderr, "error closing output file: %v\n", err)
			return 1
		}
	}
	return 0
}
