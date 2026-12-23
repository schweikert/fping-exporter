package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	// minPingInterval matches fping's non-root MIN_PERHOST_INTERVAL (10ms)
	// so invalid period/count/ping-interval combinations fail fast at startup
	// instead of causing fping to exit 3 on every cycle.
	minPingInterval  = 10 * time.Millisecond
	maxPeriodSeconds = 86400
	maxCount         = 1000
	maxHostLength    = 253
)

var (
	buildVersion = "dev"
	buildCommit  = "none"
	buildDate    = "unknown"
)

// cliConfig holds parsed and validated command-line options.
type cliConfig struct {
	Listen       string
	Period       uint
	Fping        string
	Count        uint
	PingInterval time.Duration
	BatchSize    int
	TargetTTL    time.Duration
	IPFamily     IPFamily
	LogLevel     slog.Level
	Version      bool
}

// --- Target Validation ---

// validateHost verifies that a raw `?target=` value is a safe printable-ASCII
// host or IP literal that cannot inject whitespace, control characters, or CLI
// flags into fping's argument vector.
func validateHost(raw string) error {
	if raw == "" {
		return errors.New("target must not be empty")
	}
	if len(raw) > maxHostLength {
		return fmt.Errorf("target exceeds maximum length of %d bytes", maxHostLength)
	}
	if !utf8.ValidString(raw) {
		return errors.New("target must be valid UTF-8")
	}
	if raw[0] == '-' {
		return errors.New("target must not start with '-'")
	}
	if strings.ContainsAny(raw, "[]") {
		return errors.New("bracketed IPv6 literals are not supported; use bare address e.g. ::1")
	}
	for i := range len(raw) {
		if raw[i] <= 0x20 || raw[i] >= 0x7f {
			return errors.New("target must contain only printable ASCII characters without whitespace")
		}
	}
	return nil
}

// --- CLI Parsing ---

func parseLogLevel(raw string) (slog.Level, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "debug":
		return slog.LevelDebug, nil
	case "info":
		return slog.LevelInfo, nil
	case "warn", "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	default:
		return slog.LevelInfo, fmt.Errorf("invalid log level %q (expected debug, info, warn, or error)", raw)
	}
}

func parseConfig(args []string, stderr io.Writer) (cliConfig, error) {
	cfg := cliConfig{
		Listen:    ":9605",
		Period:    60,
		Fping:     "fping",
		Count:     20,
		BatchSize: defaultBatchSize,
		IPFamily:  IPAny,
		LogLevel:  slog.LevelInfo,
	}
	logLevelStr := "info"
	ipFamilyStr := ""
	var forceIPv4, forceIPv6 bool

	fs := flag.NewFlagSet("fping-exporter", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	fs.Usage = func() {}

	fs.StringVar(&cfg.Listen, "l", cfg.Listen, "Listen address (`[HOST]:PORT`)")
	fs.StringVar(&cfg.Listen, "listen", cfg.Listen, "Listen address (`[HOST]:PORT`)")
	fs.UintVar(&cfg.Period, "p", cfg.Period, "Probe cycle period in seconds, should match Prometheus scrape interval (`SECS`)")
	fs.UintVar(&cfg.Period, "period", cfg.Period, "Probe cycle period in seconds, should match Prometheus scrape interval (`SECS`)")
	fs.StringVar(&cfg.Fping, "f", cfg.Fping, "Path or name of the fping binary (`PATH`)")
	fs.StringVar(&cfg.Fping, "fping", cfg.Fping, "Path or name of the fping binary (`PATH`)")
	fs.UintVar(&cfg.Count, "c", cfg.Count, "Number of pings to send each period (`N`)")
	fs.UintVar(&cfg.Count, "count", cfg.Count, "Number of pings to send each period (`N`)")
	fs.DurationVar(&cfg.PingInterval, "ping-interval", 0, "Interval between pings to a target, >= 10ms (default min(period/2/count, 1s))")
	fs.IntVar(&cfg.BatchSize, "batch-size", cfg.BatchSize, "Maximum targets per fping invocation (`N`)")
	fs.DurationVar(&cfg.TargetTTL, "target-ttl", 0, "Evict targets idle longer than duration (default 3 * period)")
	fs.StringVar(&ipFamilyStr, "ip-family", "", "Default IP address family (`any|ipv4|ipv6`)")
	fs.BoolVar(&forceIPv4, "4", false, "Shorthand for --ip-family=ipv4")
	fs.BoolVar(&forceIPv6, "6", false, "Shorthand for --ip-family=ipv6")
	fs.StringVar(&logLevelStr, "log-level", logLevelStr, "Log level (`debug|info|warn|error`)")
	fs.BoolVar(&cfg.Version, "version", false, "Show version and exit")

	writeUsage := func() {
		_, _ = fmt.Fprintf(stderr, "Usage: fping-exporter [options]\n\nOptions:\n")
		_, _ = fmt.Fprintf(stderr, "  -l, --listen [HOST]:PORT   Listen address (default %q)\n", ":9605")
		_, _ = fmt.Fprintf(stderr, "  -p, --period SECS          Probe cycle period in seconds, >= 2 (default 60)\n")
		_, _ = fmt.Fprintf(stderr, "  -f, --fping PATH           Fping binary name or path (default %q)\n", "fping")
		_, _ = fmt.Fprintf(stderr, "  -c, --count N              Number of pings per period, 1..%d (default 20)\n", maxCount)
		_, _ = fmt.Fprintf(stderr, "      --ping-interval DUR    Interval between pings to a target, >= 10ms (default min(period/2/count, 1s))\n")
		_, _ = fmt.Fprintf(stderr, "      --batch-size N         Max targets per fping invocation, >= 1 (default %d)\n", defaultBatchSize)
		_, _ = fmt.Fprintf(stderr, "      --target-ttl DUR       Idle duration before evicting unscraped targets (default 3 * period)\n")
		_, _ = fmt.Fprintf(stderr, "  -4, -6, --ip-family FAM    Default IP family: any, ipv4, ipv6 (default %q)\n", "any")
		_, _ = fmt.Fprintf(stderr, "      --log-level LEVEL      Log level: debug, info, warn, error (default %q)\n", "info")
		_, _ = fmt.Fprintf(stderr, "      --version              Show version and exit\n")
		_, _ = fmt.Fprintf(stderr, "  -h, --help                 Show this help message and exit\n")
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			writeUsage()
		}
		return cfg, err
	}
	if fs.NArg() > 0 {
		return cfg, fmt.Errorf("unexpected positional arguments: %s", strings.Join(fs.Args(), " "))
	}
	if cfg.Version {
		return cfg, nil
	}

	lvl, err := parseLogLevel(logLevelStr)
	if err != nil {
		return cfg, err
	}
	cfg.LogLevel = lvl

	ipFamilySet := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "ip-family" {
			ipFamilySet = true
		}
	})
	if forceIPv4 && forceIPv6 {
		return cfg, errors.New("flags -4 and -6 are mutually exclusive")
	}
	if ipFamilySet {
		fam, err := ParseIPFamily(ipFamilyStr)
		if err != nil {
			return cfg, err
		}
		if (forceIPv4 && fam != IPv4) || (forceIPv6 && fam != IPv6) {
			return cfg, fmt.Errorf("conflicting IP family flags (-4/-6 vs --ip-family=%s)", ipFamilyStr)
		}
		cfg.IPFamily = fam
	} else if forceIPv4 {
		cfg.IPFamily = IPv4
	} else if forceIPv6 {
		cfg.IPFamily = IPv6
	}

	if strings.TrimSpace(cfg.Listen) == "" {
		return cfg, errors.New("invalid listen address: must not be empty")
	}
	if cfg.Period < 2 || cfg.Period > maxPeriodSeconds {
		return cfg, fmt.Errorf("invalid period %d: must be between 2 and %d seconds", cfg.Period, maxPeriodSeconds)
	}
	if cfg.Count < 1 || cfg.Count > maxCount {
		return cfg, fmt.Errorf("invalid count %d: must be between 1 and %d", cfg.Count, maxCount)
	}
	if cfg.BatchSize < 1 {
		return cfg, fmt.Errorf("invalid batch-size %d: must be >= 1", cfg.BatchSize)
	}
	pingIntervalSet := false
	targetTTLSet := false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "ping-interval":
			pingIntervalSet = true
		case "target-ttl":
			targetTTLSet = true
		}
	})
	if cfg.TargetTTL < 0 || (targetTTLSet && cfg.TargetTTL == 0) {
		return cfg, fmt.Errorf("invalid target-ttl %v: must be positive", cfg.TargetTTL)
	}

	period := time.Duration(cfg.Period) * time.Second
	if cfg.TargetTTL == 0 {
		cfg.TargetTTL = 3 * period
	}
	if !pingIntervalSet {
		cfg.PingInterval = defaultPingInterval(period, cfg.Count)
	} else {
		cfg.PingInterval = cfg.PingInterval.Truncate(time.Millisecond)
	}
	if err := checkPingInterval(period, cfg.Count, cfg.PingInterval); err != nil {
		return cfg, err
	}

	return cfg, nil
}

// --- HTTP Handlers & Server Lifecycle ---

const landingPageHTML = `<!DOCTYPE html>
<html lang="en">
<head><meta charset="utf-8"><title>fping-exporter</title></head>
<body>
<h1>fping-exporter</h1>
<ul>
  <li><a href="metrics">Exporter metrics</a></li>
  <li><a href="probe?target=127.0.0.1">Probe 127.0.0.1</a></li>
</ul>
</body>
</html>
`

func landingHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = io.WriteString(w, landingPageHTML)
}

func newProbeHandler(pm *ProbeManager) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q, err := url.ParseQuery(r.URL.RawQuery)
		if err != nil {
			http.Error(w, fmt.Sprintf("invalid query string: %v", err), http.StatusBadRequest)
			return
		}
		if len(q["target"]) > 1 {
			http.Error(w, "duplicate target parameter", http.StatusBadRequest)
			return
		}
		if len(q["family"]) > 1 {
			http.Error(w, "duplicate family parameter", http.StatusBadRequest)
			return
		}
		host := q.Get("target")
		if err := validateHost(host); err != nil {
			http.Error(w, fmt.Sprintf("invalid target parameter: %v", err), http.StatusBadRequest)
			return
		}

		// Preserve the CLI default IP family when ?family= is omitted.
		family := pm.DefaultIPFamily()
		if q.Has("family") {
			var err error
			family, err = ParseIPFamily(q.Get("family"))
			if err != nil {
				http.Error(w, fmt.Sprintf("invalid family parameter: %v", err), http.StatusBadRequest)
				return
			}
		}

		target := pm.Target(host, family)
		h := promhttp.HandlerFor(target.registry, promhttp.HandlerOpts{})
		h.ServeHTTP(w, r)
	}
}

func newServeMux(pm *ProbeManager) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", landingHandler)
	mux.Handle("GET /metrics", promhttp.Handler())
	mux.HandleFunc("GET /probe", newProbeHandler(pm))
	return mux
}

func run(args []string, stdout, stderr io.Writer) int {
	cfg, err := parseConfig(args, stderr)
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 2
	}

	if cfg.Version {
		_, _ = fmt.Fprintf(stdout, "fping-exporter %s (commit %s, built %s)\n", buildVersion, buildCommit, buildDate)
		return 0
	}

	runner, err := NewExecRunner(cfg.Fping)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "error: %v\n", err)
		return 1
	}

	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	period := time.Duration(cfg.Period) * time.Second
	pm := NewProbeManager(ProbeManagerConfig{
		Period:        period,
		Count:         cfg.Count,
		PingInterval:  cfg.PingInterval,
		BatchSize:     cfg.BatchSize,
		TargetTTL:     cfg.TargetTTL,
		DefaultFamily: cfg.IPFamily,
	}, runner, logger)
	defer pm.Close()

	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           newServeMux(pm),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	logger.Info("starting fping-exporter",
		"version", buildVersion,
		"listen", cfg.Listen,
		"period_s", cfg.Period,
		"count", cfg.Count,
		"ping_interval", cfg.PingInterval,
		"batch_size", pm.cfg.BatchSize,
		"target_ttl", cfg.TargetTTL,
		"ip_family", cfg.IPFamily.String(),
		"fping", runner.binaryPath,
	)

	errCh := make(chan error, 1)
	go func() {
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server failed", "err", err)
			return 1
		}
		return 0
	case <-sigCtx.Done():
		stop()
		logger.Info("shutting down fping-exporter")
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := srv.Shutdown(shutdownCtx); err != nil {
			logger.Error("HTTP server shutdown error", "err", err)
			_ = srv.Close()
		}
		if err := <-errCh; err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("HTTP server failed during shutdown", "err", err)
		}
		return 0
	}
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
