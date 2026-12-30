package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestValidateHost(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		wantErr bool
	}{
		{name: "ipv4", input: "127.0.0.1"},
		{name: "ipv6 loopback", input: "::1"},
		{name: "ipv6 full", input: "2001:db8::1"},
		{name: "hostname", input: "fping.org"},
		{name: "max length 253", input: strings.Repeat("a", 253)},
		{name: "empty", input: "", wantErr: true},
		{name: "too long 254", input: strings.Repeat("a", 254), wantErr: true},
		{name: "leading dash short flag", input: "-v", wantErr: true},
		{name: "leading dash long flag", input: "--help", wantErr: true},
		{name: "flag injection file read", input: "-f/etc/passwd", wantErr: true},
		{name: "space in host", input: "127.0.0.1 -v", wantErr: true},
		{name: "tab in host", input: "host\tname", wantErr: true},
		{name: "newline in host", input: "host\nname", wantErr: true},
		{name: "control char", input: "host\x00name", wantErr: true},
		{name: "bracketed ipv6", input: "[::1]", wantErr: true},
		{name: "invalid utf8", input: "\xff\xfe", wantErr: true},
		{name: "non-ascii host", input: "caf\u00e9.example", wantErr: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateHost(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("validateHost(%q) = nil, want error", tc.input)
				}
				return
			}
			if err != nil {
				t.Fatalf("validateHost(%q) unexpected error: %v", tc.input, err)
			}
		})
	}
}

func TestParseConfig(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantErr  bool
		wantHelp bool
		check    func(t *testing.T, cfg cliConfig)
	}{
		{
			name: "defaults",
			args: nil,
			check: func(t *testing.T, cfg cliConfig) {
				want := cliConfig{
					Listen:       ":9605",
					Period:       60,
					Fping:        "fping",
					Count:        20,
					PingInterval: time.Second,
					BatchSize:    defaultBatchSize,
					TargetTTL:    180 * time.Second,
					IPFamily:     IPAny,
					LogLevel:     slog.LevelInfo,
				}
				if cfg != want {
					t.Errorf("got %+v, want %+v", cfg, want)
				}
			},
		},
		{
			name: "short flags",
			args: []string{"-l", "127.0.0.1:9999", "-p", "30", "-f", "/usr/sbin/fping", "-c", "10", "-4"},
			check: func(t *testing.T, cfg cliConfig) {
				if cfg.Listen != "127.0.0.1:9999" || cfg.Period != 30 || cfg.Fping != "/usr/sbin/fping" || cfg.Count != 10 || cfg.TargetTTL != 90*time.Second || cfg.IPFamily != IPv4 {
					t.Errorf("unexpected cfg: %+v", cfg)
				}
			},
		},
		{
			name: "long flags",
			args: []string{"--listen=:9100", "--period=10", "--fping=/usr/local/bin/fping", "--count=5", "--ping-interval=500ms", "--batch-size=25", "--target-ttl=45s", "--ip-family=ipv6", "--log-level=debug"},
			check: func(t *testing.T, cfg cliConfig) {
				want := cliConfig{
					Listen:       ":9100",
					Period:       10,
					Fping:        "/usr/local/bin/fping",
					Count:        5,
					PingInterval: 500 * time.Millisecond,
					BatchSize:    25,
					TargetTTL:    45 * time.Second,
					IPFamily:     IPv6,
					LogLevel:     slog.LevelDebug,
				}
				if cfg != want {
					t.Errorf("got %+v, want %+v", cfg, want)
				}
			},
		},
		{
			name: "ping-interval at 10ms lower bound",
			args: []string{"-p", "10", "-c", "550", "--ping-interval=10ms"},
			check: func(t *testing.T, cfg cliConfig) {
				if cfg.PingInterval != 10*time.Millisecond {
					t.Errorf("PingInterval = %v, want 10ms", cfg.PingInterval)
				}
			},
		},
		{
			name: "ping-interval at budget ceiling",
			args: []string{"-p", "60", "-c", "20", "--ping-interval=2100ms"},
			check: func(t *testing.T, cfg cliConfig) {
				if cfg.PingInterval != 2100*time.Millisecond {
					t.Errorf("PingInterval = %v, want 2100ms", cfg.PingInterval)
				}
			},
		},
		{
			name:    "ping-interval zero",
			args:    []string{"--ping-interval=0s"},
			wantErr: true,
		},
		{
			name:    "ping-interval below 10ms",
			args:    []string{"--ping-interval=5ms"},
			wantErr: true,
		},
		{
			name:    "ping-interval exceeds cycle budget",
			args:    []string{"-p", "60", "-c", "20", "--ping-interval=2101ms"},
			wantErr: true,
		},
		{
			name: "ipv6 short flag",
			args: []string{"-6"},
			check: func(t *testing.T, cfg cliConfig) {
				if cfg.IPFamily != IPv6 {
					t.Errorf("IPFamily = %v, want ipv6", cfg.IPFamily)
				}
			},
		},
		{
			name:    "mutually exclusive -4 and -6",
			args:    []string{"-4", "-6"},
			wantErr: true,
		},
		{
			name:    "conflicting -4 and --ip-family=ipv6",
			args:    []string{"-4", "--ip-family=ipv6"},
			wantErr: true,
		},
		{
			name:    "invalid ip-family",
			args:    []string{"--ip-family=ipv5"},
			wantErr: true,
		},
		{
			name:    "empty ip-family",
			args:    []string{"--ip-family="},
			wantErr: true,
		},
		{
			name:    "negative target-ttl",
			args:    []string{"--target-ttl=-5s"},
			wantErr: true,
		},
		{
			name:    "zero target-ttl",
			args:    []string{"--target-ttl=0s"},
			wantErr: true,
		},
		{
			name:    "batch size zero",
			args:    []string{"--batch-size", "0"},
			wantErr: true,
		},
		{
			name:    "batch size negative",
			args:    []string{"--batch-size", "-1"},
			wantErr: true,
		},
		{
			name: "version flag",
			args: []string{"--version"},
			check: func(t *testing.T, cfg cliConfig) {
				if !cfg.Version {
					t.Error("expected Version=true")
				}
			},
		},
		{
			name:     "help flag",
			args:     []string{"-h"},
			wantErr:  true,
			wantHelp: true,
		},
		{
			name:    "unknown flag",
			args:    []string{"--does-not-exist"},
			wantErr: true,
		},
		{
			name:    "unexpected positional arg",
			args:    []string{"extra-arg"},
			wantErr: true,
		},
		{
			name:    "period too small",
			args:    []string{"-p", "1"},
			wantErr: true,
		},
		{
			name:    "period too large",
			args:    []string{"-p", "86401"},
			wantErr: true,
		},
		{
			name:    "count zero",
			args:    []string{"-c", "0"},
			wantErr: true,
		},
		{
			name: "count at max",
			args: []string{"-p", "30", "-c", "1000"},
			check: func(t *testing.T, cfg cliConfig) {
				if cfg.Count != 1000 {
					t.Errorf("Count = %d, want 1000", cfg.Count)
				}
			},
		},
		{
			name:    "count too large",
			args:    []string{"-p", "86400", "-c", "1001"},
			wantErr: true,
		},
		{
			name:    "per-host interval below 10ms",
			args:    []string{"-p", "2", "-c", "200"},
			wantErr: true,
		},
		{
			name:    "empty listen address",
			args:    []string{"--listen", ""},
			wantErr: true,
		},
		{
			name: "warn and error log levels",
			args: []string{"--log-level", "warn"},
			check: func(t *testing.T, cfg cliConfig) {
				if cfg.LogLevel != slog.LevelWarn {
					t.Errorf("LogLevel = %v, want warn", cfg.LogLevel)
				}
				if lvl, err := parseLogLevel("error"); err != nil || lvl != slog.LevelError {
					t.Errorf("parseLogLevel(\"error\") = (%v, %v), want (error, nil)", lvl, err)
				}
			},
		},
		{
			name:    "invalid log level",
			args:    []string{"--log-level", "verbose"},
			wantErr: true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			cfg, err := parseConfig(tc.args, &stderr)
			if tc.wantHelp {
				if !errors.Is(err, flag.ErrHelp) {
					t.Fatalf("err = %v, want flag.ErrHelp", err)
				}
				return
			}
			if tc.wantErr {
				if err == nil {
					t.Fatalf("parseConfig(%v) = %+v, want error", tc.args, cfg)
				}
				return
			}
			if err != nil {
				t.Fatalf("parseConfig(%v) unexpected error: %v", tc.args, err)
			}
			if tc.check != nil {
				tc.check(t, cfg)
			}
		})
	}
}

func TestRunExitCodes(t *testing.T) {
	var stdout, stderr bytes.Buffer

	if code := run([]string{"--version"}, &stdout, &stderr); code != 0 {
		t.Errorf("--version exit code = %d, want 0", code)
	}
	if !strings.Contains(stdout.String(), "fping-exporter") {
		t.Errorf("--version output = %q, want fping-exporter banner", stdout.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--help"}, &stdout, &stderr); code != 0 {
		t.Errorf("--help exit code = %d, want 0", code)
	}
	if !strings.Contains(stderr.String(), "Usage: fping-exporter") || !strings.Contains(stderr.String(), "--ping-interval DUR") {
		t.Errorf("--help stderr = %q, want usage text with --ping-interval DUR", stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--does-not-exist"}, &stdout, &stderr); code != 2 {
		t.Errorf("unknown flag exit code = %d, want 2", code)
	}
	if got := strings.Count(stderr.String(), "does-not-exist"); got != 1 {
		t.Errorf("unknown flag stderr mentioned flag %d times, want 1: %q", got, stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"unexpected-positional"}, &stdout, &stderr); code != 2 {
		t.Errorf("positional arg exit code = %d, want 2", code)
	}

	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--fping", "/nonexistent/path/to/fping"}, &stdout, &stderr); code != 1 {
		t.Errorf("missing fping exit code = %d, want 1", code)
	}

	dir := t.TempDir()
	fakeFping := filepath.Join(dir, "fping")
	if err := os.WriteFile(fakeFping, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	if code := run([]string{"--fping", fakeFping, "--listen", "127.0.0.1:99999"}, &stdout, &stderr); code != 1 {
		t.Errorf("invalid listen port exit code = %d, want 1", code)
	}
}

func TestRunGracefulShutdownHelper(t *testing.T) {
	if os.Getenv("GO_WANT_RUN_HELPER") != "1" {
		return
	}
	var args []string
	for i, a := range os.Args {
		if a == "--" {
			args = os.Args[i+1:]
			break
		}
	}
	os.Exit(run(args, os.Stdout, os.Stderr))
}

func TestRunGracefulShutdownOnSIGTERM(t *testing.T) {
	dir := t.TempDir()
	fakeFping := filepath.Join(dir, "fping")
	if err := os.WriteFile(fakeFping, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("net.Listen: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	cmd := exec.Command(os.Args[0], "-test.run=^TestRunGracefulShutdownHelper$", "--",
		"--fping", fakeFping, "--listen", addr)
	cmd.Env = append(os.Environ(), "GO_WANT_RUN_HELPER=1")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("cmd.Start: %v", err)
	}
	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()
	var waited bool
	var waitErr error
	stopAndWait := func() {
		if !waited {
			if cmd.Process != nil {
				_ = cmd.Process.Kill()
			}
			waitErr = <-waitCh
			waited = true
		}
	}
	t.Cleanup(stopAndWait)

	client := &http.Client{Timeout: 200 * time.Millisecond}
	ready := false
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case err := <-waitCh:
			waited = true
			t.Fatalf("server exited before becoming ready (%v); stderr:\n%s", err, stderr.String())
		default:
		}
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/", nil)
		if err != nil {
			t.Fatal(err)
		}
		resp, err := client.Do(req)
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = true
				break
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !ready {
		stopAndWait()
		t.Fatalf("server did not become ready on %s; stderr:\n%s", addr, stderr.String())
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		stopAndWait()
		t.Fatalf("Signal(SIGTERM): %v", err)
	}

	select {
	case err := <-waitCh:
		waited = true
		if err != nil {
			t.Fatalf("expected exit 0 on SIGTERM, got %v; stderr:\n%s", err, stderr.String())
		}
	case <-time.After(5 * time.Second):
		stopAndWait()
		t.Fatalf("timed out waiting for SIGTERM graceful shutdown (waitErr=%v); stderr:\n%s", waitErr, stderr.String())
	}

	if !strings.Contains(stderr.String(), "shutting down fping-exporter") {
		t.Errorf("stderr missing graceful shutdown log:\n%s", stderr.String())
	}
}

type stubProber struct {
	fn func(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error)
}

func (s stubProber) Probe(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error) {
	if s.fn != nil {
		return s.fn(ctx, params, hosts)
	}
	return fpingOutput{hosts: make(map[string]Measurements)}, nil
}

func TestHTTPHandlers(t *testing.T) {
	pm := NewProbeManager(ProbeManagerConfig{
		Period:       60 * time.Second,
		Count:        3,
		InitialDelay: time.Hour,
	}, stubProber{}, slog.New(slog.DiscardHandler))
	t.Cleanup(pm.Close)
	mux := newServeMux(pm)

	t.Run("landing page", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET / status = %d, want 200", rec.Code)
		}
		body := rec.Body.String()
		if !strings.Contains(body, `href="metrics"`) || !strings.Contains(body, `href="probe?target=127.0.0.1"`) {
			t.Errorf("landing page missing relative links: %s", body)
		}
	})

	t.Run("unknown path returns 404", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/nonexistent", nil))
		if rec.Code != http.StatusNotFound {
			t.Fatalf("GET /nonexistent status = %d, want 404", rec.Code)
		}
	})

	t.Run("metrics endpoint", func(t *testing.T) {
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /metrics status = %d, want 200", rec.Code)
		}
	})

	t.Run("method not allowed", func(t *testing.T) {
		for _, target := range []string{"/probe?target=127.0.0.1", "/metrics"} {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, target, nil))
			if rec.Code != http.StatusMethodNotAllowed {
				t.Fatalf("POST %s status = %d, want 405", target, rec.Code)
			}
		}
	})

	t.Run("end-to-end probe scrape exposes OpenMetrics summary", func(t *testing.T) {
		probed := make(chan struct{}, 1)
		e2ePM := NewProbeManager(ProbeManagerConfig{
			Period:       60 * time.Second,
			Count:        3,
			InitialDelay: 5 * time.Millisecond,
		}, stubProber{
			fn: func(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error) {
				res := make(map[string]Measurements, len(hosts))
				for _, h := range hosts {
					m, _ := ParseMeasurements("1.0 2.0 3.0")
					res[h] = m
				}
				select {
				case probed <- struct{}{}:
				default:
				}
				return fpingOutput{hosts: res}, nil
			},
		}, slog.New(slog.DiscardHandler))
		t.Cleanup(e2ePM.Close)
		e2eMux := newServeMux(e2ePM)

		const openMetricsAccept = "application/openmetrics-text; version=1.0.0; charset=utf-8"

		// First scrape registers target (cold start).
		req := httptest.NewRequest(http.MethodGet, "/probe?target=127.0.0.1", nil)
		req.Header.Set("Accept", openMetricsAccept)
		rec := httptest.NewRecorder()
		e2eMux.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("initial GET /probe status = %d, want 200", rec.Code)
		}

		select {
		case <-probed:
		case <-time.After(2 * time.Second):
			t.Fatal("timed out waiting for probe cycle")
		}

		// Wait briefly until snapshot is applied after Probe returns.
		var body, contentType string
		deadline := time.Now().Add(time.Second)
		for time.Now().Before(deadline) {
			req = httptest.NewRequest(http.MethodGet, "/probe?target=127.0.0.1", nil)
			req.Header.Set("Accept", openMetricsAccept)
			rec = httptest.NewRecorder()
			e2eMux.ServeHTTP(rec, req)
			body = rec.Body.String()
			contentType = rec.Header().Get("Content-Type")
			if strings.Contains(body, "fping_probe_success 1") {
				break
			}
			time.Sleep(5 * time.Millisecond)
		}
		if !strings.Contains(contentType, "application/openmetrics-text") {
			t.Errorf("Content-Type = %q, want application/openmetrics-text", contentType)
		}
		if !strings.Contains(body, "fping_probe_success 1") || !strings.Contains(body, `fping_rtt_seconds{quantile="0.5"} 0.002`) {
			t.Fatalf("unexpected /probe body:\n%s", body)
		}
		if !strings.HasSuffix(body, "# EOF\n") {
			t.Errorf("OpenMetrics body does not end with # EOF\\n:\n%s", body)
		}
	})

	for _, path := range []string{
		"/probe",
		"/probe?target=",
		"/probe?target=-v",
		"/probe?target=-f/etc/passwd",
		"/probe?target=127.0.0.1%20-v",
		"/probe?target=[::1]",
		"/probe?target=127.0.0.1&target=8.8.8.8",
		"/probe?target=127.0.0.1&bad=%ZZ",
		"/probe?target=127.0.0.1&family=",
		"/probe?target=127.0.0.1&family=bogus",
		"/probe?target=127.0.0.1&family=%20",
		"/probe?target=127.0.0.1&family=ipv4&family=ipv6",
		"/probe?target=127.0.0.1;family=ipv6",
	} {
		t.Run("invalid probe "+path, func(t *testing.T) {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("GET %s status = %d, want 400", path, rec.Code)
			}
		})
	}

	t.Run("probe preserves CLI default IP family and supports override", func(t *testing.T) {
		pmV4 := NewProbeManager(ProbeManagerConfig{
			Period:        60 * time.Second,
			Count:         3,
			DefaultFamily: IPv4,
			InitialDelay:  time.Hour,
		}, stubProber{}, slog.New(slog.DiscardHandler))
		t.Cleanup(pmV4.Close)
		muxV4 := newServeMux(pmV4)

		rec := httptest.NewRecorder()
		muxV4.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/probe?target=example.com", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /probe?target=example.com status = %d, want 200", rec.Code)
		}

		rec = httptest.NewRecorder()
		muxV4.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/probe?target=example.com&family=ipv6", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("GET /probe?target=example.com&family=ipv6 status = %d, want 200", rec.Code)
		}

		pmV4.mu.RLock()
		defer pmV4.mu.RUnlock()
		if _, ok := pmV4.targets[targetKey{host: "example.com", family: IPv4}]; !ok {
			t.Errorf("missing default IPv4 target in %v", pmV4.targets)
		}
		if _, ok := pmV4.targets[targetKey{host: "example.com", family: IPv6}]; !ok {
			t.Errorf("missing override IPv6 target in %v", pmV4.targets)
		}
	})
}
