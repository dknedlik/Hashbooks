package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	os.Exit(run(os.Args[1:]))
}

func run(args []string) int {
	if len(args) == 0 {
		printTopUsage(os.Stderr)
		return 2
	}

	sub := args[0]
	switch sub {
	case "-h", "-help", "--help":
		printTopUsage(os.Stdout)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch sub {
	case "seed":
		err = cmdSeed(ctx, args[1:])
	case "bench-wal":
		err = cmdBenchWAL(ctx, args[1:])
	case "run":
		err = cmdRun(ctx, args[1:])
	case "watch":
		err = cmdWatch(ctx, args[1:])
	case "report":
		err = cmdReport(args[1:])
	default:
		_, _ = fmt.Fprintf(os.Stderr, "hb-load: unknown subcommand %q\n\n", sub)
		printTopUsage(os.Stderr)
		return 2
	}

	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 2
		}
		var exitErr exitCodeError
		if errors.As(err, &exitErr) {
			if exitErr.msg != "" {
				_, _ = fmt.Fprintf(os.Stderr, "hb-load %s: %s\n", sub, exitErr.msg)
			}
			return exitErr.code
		}
		_, _ = fmt.Fprintf(os.Stderr, "hb-load %s: %v\n", sub, err)
		return 1
	}
	return 0
}

type exitCodeError struct {
	code int
	msg  string
}

func (e exitCodeError) Error() string { return e.msg }

func printTopUsage(w io.Writer) {
	_, _ = fmt.Fprintln(w, "Usage: hb-load <subcommand> [flags]")
	_, _ = fmt.Fprintln(w, "")
	_, _ = fmt.Fprintln(w, "Subcommands:")
	_, _ = fmt.Fprintln(w, "  seed       Populate a stress-test data dir via public store APIs and write load-corpus.bin")
	_, _ = fmt.Fprintln(w, "  bench-wal  Run direct internal/store WAL fsync and group-commit benchmarks")
	_, _ = fmt.Fprintln(w, "  run        Execute HTTP load traffic (or -gate-429 rate-limit sanity check)")
	_, _ = fmt.Fprintln(w, "  watch      Poll admin /metrics, /proc, disk stats, and trigger flight-recorder captures")
	_, _ = fmt.Fprintln(w, "  report     Merge results.jsonl, telemetry.jsonl, and optional WAL bench output into Markdown")
	_, _ = fmt.Fprintln(w, "")
	_, _ = fmt.Fprintln(w, "Run 'hb-load <subcommand> -h' for subcommand flags.")
}

func cmdSeed(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("seed", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var cfg SeedConfig
	fs.StringVar(&cfg.DataDir, "data", "", "target stress-test data directory (must contain .stress-test-marker)")
	fs.StringVar(&cfg.BaseSnapshot, "base-snapshot", "", "optional base snapshot.bin to copy into -data before seeding")
	fs.StringVar(&cfg.OLArchivePath, "ol-archive", "", "optional Open Library archive path for L2 query/ISBN sampling")
	fs.StringVar(&cfg.CorpusPath, "corpus", "", "output corpus path (defaults to <data>/load-corpus.bin)")
	fs.IntVar(&cfg.ActiveUsers, "active", 0, "number of active seeded users")
	fs.IntVar(&cfg.ColdStubUsers, "stubs", 0, "number of cold 1-book stub users")
	fs.IntVar(&cfg.Workers, "workers", defaultSeedWorkers, "number of concurrent seeding workers")
	fs.Uint64Var(&cfg.Seed, "seed", 1, "deterministic PRNG seed")
	fs.StringVar(&cfg.DefaultPassword, "password", defaultSeedPassword, "default password for password-enabled users")
	fs.BoolVar(&cfg.CookieSecure, "cookie-secure", false, "record CookieSecure=true (__Host-sid) in corpus metadata")
	fs.IntVar(&cfg.MaxResidentUsers, "max-resident-users", defaultSeedMaxRes, "store MaxResidentUsers during seeding")
	fs.IntVar(&cfg.MaxBooksPerUser, "max-books-per-user", 0, "optional cap on books per user (0 uses full distribution)")
	fs.Int64Var(&cfg.CompactWALBytes, "compact-wal-bytes", defaultCompactWAL, "trigger periodic WAL compaction above this size in bytes")
	fs.Float64Var(&cfg.PasswordFraction, "password-fraction", 0, "fraction of active users given password hashes (0 -> 1.0 unless -no-passwords)")
	fs.BoolVar(&cfg.NoPasswords, "no-passwords", false, "skip hashing and assigning user passwords")
	fs.BoolVar(&cfg.ForceOverwrite, "force", false, "overwrite existing snapshot.bin when -base-snapshot is set")
	fs.BoolVar(&cfg.SkipVerify, "skip-verify", false, "skip post-seed store.VerifyBackup check")
	fs.DurationVar(&cfg.SessionTTL, "session-ttl", defaultSessionTTL, "seeded session TTL")
	fs.IntVar(&cfg.WorkSampleCap, "work-sample-cap", defaultWorkSampleCap, "max popular L1 works sampled into corpus")
	fs.IntVar(&cfg.L1QueryCap, "l1-query-cap", defaultL1QueryCap, "max L1 search queries sampled into corpus")
	fs.IntVar(&cfg.L2QueryCap, "l2-query-cap", defaultL2QueryCap, "max L2 search queries sampled into corpus")
	fs.IntVar(&cfg.L2ISBNCap, "l2-isbn-cap", defaultL2ISBNCap, "max L2 ISBNs sampled into corpus")
	fs.IntVar(&cfg.CoverKeyCap, "cover-key-cap", defaultCoverKeyCap, "max cover SHA-256 keys sampled into corpus")
	fs.IntVar(&cfg.UserWorkSample, "user-work-sample", defaultUserWorkCap, "max work IDs stored per user in corpus")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return exitCodeError{code: 2}
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return exitCodeError{code: 2, msg: "-data is required"}
	}

	cfg.Progress = func(msg string) {
		_, _ = fmt.Fprintf(os.Stderr, "[seed] %s\n", msg)
	}

	res, err := Seed(ctx, cfg)
	if err != nil {
		return err
	}

	fmt.Printf("users: %d (active=%d stubs=%d)\n", res.TotalUsers, res.ActiveUsers, res.ColdStubUsers)
	fmt.Printf("buckets: %v\n", res.BucketCounts)
	fmt.Printf("works: %d (popular=%d lib_pool=%d covers=%d)\n", res.WorksInStore, res.PopularWorks, res.LibraryPoolSize, res.CoverKeys)
	fmt.Printf("books_per_user: min=%d med=%d max=%d\n", res.MinBooksPerUser, res.MedianBooksPerUser, res.MaxBooksPerUser)
	fmt.Printf("queries: L1=%d L2=%d L2_ISBN=%d\n", res.L1Queries, res.L2Queries, res.L2ISBNs)
	if !cfg.SkipVerify {
		fmt.Printf("verified_lsn: %d\n", res.VerifiedLSN)
	}
	fmt.Printf("elapsed: %s\n", res.Duration.Round(time.Millisecond))
	fmt.Printf("corpus: %s\n", res.CorpusPath)
	return nil
}

func cmdBenchWAL(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("bench-wal", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var (
		cfg          WALBenchConfig
		writersCSV   string
		scenariosCSV string
	)
	fs.StringVar(&cfg.DataDir, "data", "", "target stress-test data directory (must contain .stress-test-marker)")
	fs.StringVar(&writersCSV, "writers", "", "comma-separated writer counts (default: 1,2,4,8,16,32,64,128,256,512)")
	fs.StringVar(&scenariosCSV, "scenarios", "", "comma-separated scenarios: floor,disjoint,same-user,batch,compact,flush")
	fs.DurationVar(&cfg.Duration, "duration", defaultWALBenchDuration, "measured window duration per scenario")
	fs.DurationVar(&cfg.Warmup, "warmup", 0, "optional unmeasured warmup duration per scenario")
	fs.StringVar(&cfg.WriteOp, "write-op", "progress", "mutation type for write scenarios: progress or book")
	fs.IntVar(&cfg.MaxResidentUsers, "max-resident-users", 0, "store MaxResidentUsers for normal scenarios (0 = auto)")
	fs.IntVar(&cfg.FlushMaxResidentUsers, "flush-max-resident-users", 0, "store MaxResidentUsers for flush scenario (0 = auto)")
	fs.IntVar(&cfg.MaxConcurrentFlushes, "max-concurrent-flushes", 0, "store MaxConcurrentFlushes when > 0")
	fs.IntVar(&cfg.SameUserWriters, "same-user-writers", 0, "fixed writer count for same-user scenario (0 = sweep -writers)")
	fs.IntVar(&cfg.InterferenceWriters, "interference-writers", 0, "writer count for compact/flush scenarios (0 = auto)")
	fs.BoolVar(&cfg.CompactInterference, "compact", false, "include compact interference scenario when -scenarios is empty")
	fs.DurationVar(&cfg.CompactInterval, "compact-interval", defaultWALBenchCompactInterval, "pause between background st.Compact() calls")
	fs.BoolVar(&cfg.FlushInterference, "flush", false, "include flush interference scenario when -scenarios is empty")
	fs.IntVar(&cfg.UserPoolSize, "user-pool", 0, "minimum scratch user pool size (0 = auto)")
	fs.StringVar(&cfg.OutputPath, "out", "", "optional output path (.json for full report, else JSONL)")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return exitCodeError{code: 2}
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return exitCodeError{code: 2, msg: "-data is required"}
	}

	if writersCSV != "" {
		writers, err := parseCSVInts(writersCSV)
		if err != nil {
			return exitCodeError{code: 2, msg: fmt.Sprintf("invalid -writers: %v", err)}
		}
		cfg.Writers = writers
	}
	if scenariosCSV != "" {
		cfg.Scenarios = parseCSVStrings(scenariosCSV)
	}
	cfg.Progress = func(msg string) {
		_, _ = fmt.Fprintf(os.Stderr, "[bench-wal] %s\n", msg)
	}

	rep, err := RunWALBench(ctx, cfg)
	if err != nil {
		return err
	}

	fmt.Print(rep.FormatMarkdown())
	if cfg.OutputPath != "" {
		_, _ = fmt.Fprintf(os.Stderr, "[bench-wal] wrote report to %s\n", cfg.OutputPath)
	}
	return nil
}

func cmdRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var (
		driverCfg      DriverConfig
		workloadCfg    WorkloadConfig
		corpusPath     string
		profile        string
		modeStr        string
		sameUserWorkID uint
		gate429        bool
	)

	fs.StringVar(&driverCfg.BaseURL, "url", "", "target base URL (port 443 refused)")
	fs.StringVar(&corpusPath, "corpus", "", "path to load-corpus.bin (required for canary verification unless -skip-canary)")
	fs.StringVar(&profile, "profile", "mixed", "workload profile: mixed, ro, rw, writes, soak, anon, login, mcp, import")
	fs.StringVar(&modeStr, "mode", string(ModeSession), "driver mode: session or closed")
	fs.DurationVar(&driverCfg.Duration, "duration", 60*time.Second, "load duration")
	fs.Float64Var(&driverCfg.SessionRate, "session-rate", 0, "open-loop Poisson session arrival rate (sessions/sec)")
	fs.IntVar(&driverCfg.ReqsPerSession, "reqs-per-session", defaultReqsPerSession, "sequential requests per session")
	fs.IntVar(&driverCfg.Workers, "workers", 1, "concurrent worker goroutines in closed mode")
	fs.IntVar(&driverCfg.MaxInflight, "max-inflight", 0, "max concurrent active sessions in session mode")
	fs.IntVar(&driverCfg.Conns, "conns", 0, "HTTP connection pool / H2 multi-conn count")
	fs.BoolVar(&driverCfg.H2MultiConn, "h2-multi-conn", false, "force independent HTTP/2 transports across connections")
	fs.BoolVar(&driverCfg.DisableHTTP2, "disable-h2", false, "force HTTP/1.1 even on HTTPS targets")
	fs.BoolVar(&driverCfg.DisableCompression, "disable-compression", false, "disable HTTP transport compression")
	fs.StringVar(&driverCfg.CAFile, "ca-file", "", "optional PEM root CA bundle for TLS pinning")
	fs.DurationVar(&driverCfg.Timeout, "timeout", 0, "per-request HTTP client timeout (default 30s)")
	fs.DurationVar(&driverCfg.DrainTimeout, "drain-timeout", 0, "post-duration drain timeout")
	fs.IntVar(&driverCfg.WorkingSetSize, "working-set", 0, "limit active Zipf cohort to first N users (0 = all)")
	fs.Float64Var(&driverCfg.ZipfS, "zipf-s", defaultZipfS, "Zipf skew exponent over active users")
	fs.BoolVar(&driverCfg.AllowSameUserConcurrency, "same-user", false, "disable <=1 in-flight request per user guard")
	fs.UintVar(&sameUserWorkID, "same-user-work-id", 0, "optional WorkID to target for same-book write contention")
	fs.BoolVar(&driverCfg.DisableThink, "disable-think", false, "skip lognormal think time between session requests")
	fs.DurationVar(&driverCfg.MinUserInterval, "min-user-interval", 0, "override per-user minimum spacing (0 = 2s, <0 disables)")
	fs.IntVar(&driverCfg.IPPoolSize, "ip-pool", 0, "cap distinct RFC 2544 X-Forwarded-For IPs (0 = full pool)")
	fs.Uint64Var(&driverCfg.Seed, "seed", 1, "deterministic PRNG seed")
	fs.BoolVar(&driverCfg.SkipCanary, "skip-canary", false, "skip pre-run GET /settings canary check (ignored when corpus carries canary credentials)")
	fs.BoolVar(&driverCfg.Allow429, "allow-429", false, "treat HTTP 429 responses as expected")
	fs.DurationVar(&driverCfg.Interval, "interval", defaultReportInterval, "periodic results.jsonl snapshot interval")
	fs.StringVar(&driverCfg.JSONLPath, "out", "results.jsonl", "path for JSONL interval and summary output")
	fs.BoolVar(&workloadCfg.CoversEnabled, "covers", false, "overlay GET /covers/{sha}.jpg traffic")
	fs.Float64Var(&workloadCfg.CoverMultiplier, "cover-multiplier", 0, "cover request ratio relative to app requests")
	fs.IntVar(&workloadCfg.CoverWeight, "cover-weight", 0, "explicit cover category weight (> 0 overrides -cover-multiplier)")
	fs.IntVar(&workloadCfg.ImportRows, "import-rows", defaultImportRows, "CSV row count per POST /import upload")
	fs.DurationVar(&workloadCfg.ImportCooldown, "import-cooldown", defaultImportCooldown, "minimum per-user spacing between POST /import uploads")
	fs.IntVar(&workloadCfg.L2PromotionShare, "l2-promotion-share", 0, "percent (0..100) of POST /add using L2-only ISBNs")
	fs.BoolVar(&gate429, "gate-429", false, "run S0 429-sanity check instead of load profile")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return exitCodeError{code: 2}
	}
	if strings.TrimSpace(driverCfg.BaseURL) == "" {
		return exitCodeError{code: 2, msg: "-url is required"}
	}

	if corpusPath != "" {
		corpus, err := LoadCorpus(corpusPath)
		if err != nil {
			return fmt.Errorf("load corpus %s: %w", corpusPath, err)
		}
		driverCfg.Corpus = corpus
		workloadCfg.Corpus = corpus
	}

	if driverCfg.SkipCanary {
		if corpusHasCanary(driverCfg.Corpus) {
			_, _ = fmt.Fprintln(os.Stderr, "WARNING: -skip-canary ignored because corpus carries canary credentials")
		} else {
			_, _ = fmt.Fprintln(os.Stderr, "WARNING: canary handshake bypassed via -skip-canary")
		}
	}

	if gate429 {
		if driverCfg.Corpus == nil && !driverCfg.SkipCanary {
			return exitCodeError{code: 2, msg: "-gate-429 requires -corpus for canary verification (or pass -skip-canary explicitly)"}
		}
		res, err := RunGate429(ctx, driverCfg)
		if res != nil {
			enc, mErr := json.MarshalIndent(res, "", "  ")
			if mErr != nil {
				return mErr
			}
			fmt.Println(string(enc))
			if !res.Passed {
				return exitCodeError{code: 1, msg: fmt.Sprintf("gate-429 FAILED: %s", strings.Join(res.FailureReasons, "; "))}
			}
		}
		if err != nil {
			return err
		}
		_, _ = fmt.Fprintf(os.Stderr, "[gate-429] PASSED (first_429_at=%d phase1_429=%d phase2_429=%d)\n",
			res.First429At, res.Phase1Count429, res.Phase2Count429)
		return nil
	}

	driverCfg.Mode = DriverMode(strings.ToLower(strings.TrimSpace(modeStr)))
	if driverCfg.Mode != ModeSession && driverCfg.Mode != ModeClosed {
		return exitCodeError{code: 2, msg: fmt.Sprintf("invalid -mode %q (want %q or %q)", modeStr, ModeSession, ModeClosed)}
	}

	normProfile := strings.ToLower(strings.TrimSpace(profile))
	if normProfile == "" {
		normProfile = "mixed"
	}

	if normProfile == "anon" {
		driverCfg.Anonymous = true
	}
	if sameUserWorkID > uint(^uint32(0)) {
		return exitCodeError{code: 2, msg: "-same-user-work-id overflows uint32"}
	}
	workloadCfg.SameUserWorkID = uint32(sameUserWorkID)
	if driverCfg.IPPoolSize > 0 {
		workloadCfg.LoginIPPoolSize = uint32(driverCfg.IPPoolSize)
	}

	wl, err := NewWorkload(normProfile, workloadCfg)
	if err != nil {
		return err
	}

	res, err := RunHTTP(ctx, driverCfg, wl)
	if res != nil {
		printRunSummary(os.Stdout, normProfile, driverCfg.JSONLPath, res)
	}
	if err != nil {
		return err
	}
	if res != nil && !res.Valid {
		return exitCodeError{code: 1, msg: fmt.Sprintf("INVALID run: %s", strings.Join(res.InvalidReasons, "; "))}
	}
	return nil
}

func printRunSummary(w io.Writer, profile, outPath string, res *RunResult) {
	_, _ = fmt.Fprintf(w, "profile=%s mode=%s duration=%.2fs rps=%.2f\n",
		profile, res.Mode, res.DurationSec, res.RPS)
	_, _ = fmt.Fprintf(w, "status: total=%d 2xx=%d 3xx=%d 4xx=%d 429=%d (unexpected=%d, %.3f%%) 5xx=%d mismatch=%d app_errors=%d errors=%d\n",
		res.Status.Total, res.Status.Status2xx, res.Status.Status3xx, res.Status.Status4xx,
		res.Status.Status429, res.Status.Unexpected429, res.Unexpected429Pct,
		res.Status.Status5xx, res.Status.ExpectMismatch, res.Status.AppErrors, res.Status.Errors)
	svc := res.Overall.Service
	sess := res.Overall.Session
	_, _ = fmt.Fprintf(w, "service_latency_ms: p50=%.3f p95=%.3f p99=%.3f p999=%.3f max=%.3f\n",
		svc.P50MS, svc.P95MS, svc.P99MS, svc.P999MS, svc.MaxMS)
	_, _ = fmt.Fprintf(w, "session_latency_ms: p50=%.3f p95=%.3f p99=%.3f p999=%.3f max=%.3f\n",
		sess.P50MS, sess.P95MS, sess.P99MS, sess.P999MS, sess.MaxMS)
	_, _ = fmt.Fprintf(w, "dispatch_lag_p99_ms: %.3f think_p99_ms: %.3f\n",
		res.Overall.DispatchLag.P99MS, res.ThinkLag.P99MS)
	_, _ = fmt.Fprintf(w, "requests: dispatched=%d completed=%d canceled=%d\n",
		res.RequestsDispatched, res.RequestsCompleted, res.RequestsCanceled)
	if res.Mode == ModeSession {
		_, _ = fmt.Fprintf(w, "sessions: offered=%d admitted=%d started=%d completed=%d skipped_busy=%d dropped_busy=%d dropped_max_inflight=%d\n",
			res.SessionsOffered, res.SessionsAdmitted, res.SessionsStarted, res.SessionsCompleted,
			res.SkippedBusyUsers, res.DroppedBusySessions, res.DroppedMaxInflight)
	}
	if outPath != "" {
		_, _ = fmt.Fprintf(w, "results: %s\n", outPath)
	}
	if res.Valid {
		_, _ = fmt.Fprintln(w, "verdict: VALID")
	} else {
		_, _ = fmt.Fprintf(w, "verdict: INVALID (%s)\n", strings.Join(res.InvalidReasons, "; "))
	}
}

func cmdWatch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("watch", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var (
		cfg            WatchConfig
		fetchFlightNow bool
	)
	fs.StringVar(&cfg.AdminSock, "admin-sock", "", "path to hashbooks admin Unix socket")
	fs.IntVar(&cfg.PID, "pid", 0, "hashbooks process PID for /proc telemetry")
	fs.StringVar(&cfg.DataPath, "data", "", "filesystem path to monitor for disk free % (defaults to dir of -admin-sock)")
	fs.DurationVar(&cfg.Interval, "interval", defaultWatchInterval, "telemetry polling interval")
	fs.DurationVar(&cfg.Duration, "duration", 0, "watch duration (0 runs until interrupted)")
	fs.StringVar(&cfg.OutputPath, "out", "telemetry.jsonl", "output JSONL telemetry path")
	fs.Float64Var(&cfg.MinDiskFreePct, "min-disk-free-pct", defaultMinDiskFreePct, "abort when free disk % falls below this (0 defaults to 15.0; use -disable-disk-guard to disable)")
	fs.BoolVar(&cfg.DisableDiskGuard, "disable-disk-guard", false, "disable low-disk and statfs-failure abort guards")
	fs.StringVar(&cfg.FlightDir, "flight-dir", "", "directory for flight-*.trace captures (defaults to dir of -out)")
	fs.DurationVar(&cfg.FlightSchedP99Threshold, "flight-sched-p99", 0, "capture flight trace when sched_latency p99 exceeds this duration")
	fs.Float64Var(&cfg.FlightPollMSThreshold, "flight-poll-ms", 0, "capture flight trace when admin poll duration exceeds this ms")
	fs.DurationVar(&cfg.FlightCooldown, "flight-cooldown", defaultFlightCooldown, "minimum time between automatic flight captures")
	fs.BoolVar(&cfg.FlightOnDiskLow, "flight-on-disk-low", false, "attempt flight capture before aborting on low disk")
	fs.BoolVar(&fetchFlightNow, "fetch-flight-now", false, "fetch a single flight trace from -admin-sock and exit")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return exitCodeError{code: 2}
	}

	if fetchFlightNow {
		if strings.TrimSpace(cfg.AdminSock) == "" {
			return exitCodeError{code: 2, msg: "-admin-sock is required with -fetch-flight-now"}
		}
		outDir := cfg.FlightDir
		if outDir == "" {
			if cfg.OutputPath != "" {
				outDir = filepath.Dir(cfg.OutputPath)
			} else {
				outDir = "."
			}
		}
		tracePath, err := FetchFlight(ctx, cfg.AdminSock, outDir)
		if err != nil {
			return err
		}
		fmt.Println(tracePath)
		return nil
	}

	if strings.TrimSpace(cfg.DataPath) == "" {
		if strings.TrimSpace(cfg.AdminSock) != "" {
			cfg.DataPath = filepath.Dir(cfg.AdminSock)
			_, _ = fmt.Fprintf(os.Stderr, "[watch] -data not specified; monitoring %s (dir of -admin-sock)\n", cfg.DataPath)
		} else {
			cfg.DataPath = "."
			_, _ = fmt.Fprintln(os.Stderr, "[watch] -data and -admin-sock not specified; monitoring '.' for disk free %")
		}
	}

	cfg.Progress = func(msg string) {
		_, _ = fmt.Fprintf(os.Stderr, "[watch] %s\n", msg)
	}
	return RunWatch(ctx, cfg)
}

func cmdReport(args []string) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)

	var (
		cfg     ReportConfig
		outPath string
	)
	fs.StringVar(&cfg.ResultsPath, "results", "", "path to results.jsonl from hb-load run")
	fs.StringVar(&cfg.TelemetryPath, "telemetry", "", "optional path to telemetry.jsonl from hb-load watch")
	fs.StringVar(&cfg.WALBenchPath, "wal-bench", "", "optional path to wal-bench JSON/JSONL from hb-load bench-wal")
	fs.StringVar(&cfg.StageLabel, "stage", "", "optional stage label (e.g. S4, S5)")
	fs.StringVar(&outPath, "out", "", "optional output Markdown path (empty writes to stdout)")
	fs.DurationVar(&cfg.AlignTolerance, "align-tolerance", defaultAlignTolerance, "max |interval.ts - sample.ts| for telemetry alignment")

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return err
		}
		return exitCodeError{code: 2}
	}
	if strings.TrimSpace(cfg.ResultsPath) == "" {
		return exitCodeError{code: 2, msg: "-results is required"}
	}

	rep, err := GenerateReport(cfg)
	if err != nil {
		return err
	}
	md := rep.FormatMarkdown()
	if strings.TrimSpace(outPath) == "" {
		fmt.Print(md)
		return nil
	}
	if err := WriteReport(outPath, md); err != nil {
		return err
	}
	fmt.Println(outPath)
	return nil
}

func parseCSVInts(raw string) ([]int, error) {
	parts := strings.Split(raw, ",")
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		v, err := strconv.Atoi(p)
		if err != nil {
			return nil, fmt.Errorf("%q: %w", p, err)
		}
		if v <= 0 {
			return nil, fmt.Errorf("%d must be > 0", v)
		}
		out = append(out, v)
	}
	if len(out) == 0 {
		return nil, errors.New("no writer counts provided")
	}
	return out, nil
}

func parseCSVStrings(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		out = append(out, p)
	}
	return out
}
