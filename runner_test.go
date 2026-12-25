package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestHelperProcess acts as a stand-in fping subprocess for ExecRunner tests
// when GO_WANT_FPING_HELPER=1 is set in the environment.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_FPING_HELPER") != "1" {
		return
	}

	mode := os.Getenv("FPING_HELPER_MODE")
	switch mode {
	case "exit0":
		_, _ = fmt.Fprintln(os.Stderr, "127.0.0.1 : 0.05 0.04 0.06")
		_, _ = fmt.Fprintln(os.Stderr, "::1       : 0.02 0.03 0.02")
		os.Exit(0)
	case "exit1":
		_, _ = fmt.Fprintln(os.Stderr, "127.0.0.1  : 0.05 0.04 0.06")
		_, _ = fmt.Fprintln(os.Stderr, "192.0.2.1  : - - -")
		os.Exit(1)
	case "exit2":
		_, _ = fmt.Fprintln(os.Stderr, "missing.invalid: Name or service not known")
		_, _ = fmt.Fprintln(os.Stderr, "127.0.0.1 : 0.10 0.20 0.30")
		os.Exit(2)
	case "exit3":
		_, _ = fmt.Fprintln(os.Stderr, "fping: invalid option")
		os.Exit(3)
	case "exit4":
		_, _ = fmt.Fprintln(os.Stderr, "fping: can't create socket (must run as root?): Permission denied")
		os.Exit(4)
	case "exit4-stdout":
		_, _ = fmt.Fprintln(os.Stdout, "stdout failure detail")
		os.Exit(4)
	case "hang":
		time.Sleep(5 * time.Second)
		os.Exit(0)
	default:
		_, _ = fmt.Fprintf(os.Stderr, "unknown helper mode %q\n", mode)
		os.Exit(99)
	}
}

func newHelperRunner(t *testing.T, mode string) *ExecRunner {
	t.Helper()
	t.Setenv("GO_WANT_FPING_HELPER", "1")
	t.Setenv("FPING_HELPER_MODE", mode)
	return &ExecRunner{
		binaryPath: os.Args[0],
		extraArgs:  []string{"-test.run=^TestHelperProcess$", "--"},
	}
}

func TestExecRunnerProbe(t *testing.T) {
	params := ProbeParams{period: 60 * time.Second, count: 3}

	t.Run("exit 0 parses all hosts", func(t *testing.T) {
		r := newHelperRunner(t, "exit0")
		out, err := r.Probe(context.Background(), params, []string{"127.0.0.1", "::1"})
		if err != nil {
			t.Fatalf("Probe unexpected error: %v", err)
		}
		if len(out.hosts) != 2 {
			t.Fatalf("len(out.hosts) = %d, want 2", len(out.hosts))
		}
		if out.hosts["127.0.0.1"].RTTCount() != 3 || out.hosts["::1"].RTTCount() != 3 {
			t.Errorf("unexpected parsed results: %+v", out.hosts)
		}
	})

	t.Run("exit 1 unreachable host is parsed without error", func(t *testing.T) {
		r := newHelperRunner(t, "exit1")
		out, err := r.Probe(context.Background(), params, []string{"127.0.0.1", "192.0.2.1"})
		if err != nil {
			t.Fatalf("Probe unexpected error: %v", err)
		}
		if out.hosts["192.0.2.1"].LostCount() != 3 {
			t.Errorf("192.0.2.1 LostCount = %d, want 3", out.hosts["192.0.2.1"].LostCount())
		}
	})

	t.Run("exit 2 DNS error returns diagnostics and valid hosts", func(t *testing.T) {
		r := newHelperRunner(t, "exit2")
		out, err := r.Probe(context.Background(), params, []string{"missing.invalid", "127.0.0.1"})
		if err != nil {
			t.Fatalf("Probe unexpected error: %v", err)
		}
		if _, ok := out.hosts["127.0.0.1"]; !ok {
			t.Error("expected 127.0.0.1 in parsed hosts")
		}
		if _, ok := out.hosts["missing.invalid"]; ok {
			t.Error("did not expect missing.invalid in parsed hosts")
		}
		if len(out.diagnostics) != 1 || !strings.Contains(out.diagnostics[0], "Name or service not known") {
			t.Errorf("unexpected diagnostics: %v", out.diagnostics)
		}
	})

	t.Run("exit 3 invalid args returns error with stderr", func(t *testing.T) {
		r := newHelperRunner(t, "exit3")
		_, err := r.Probe(context.Background(), params, []string{"127.0.0.1"})
		if err == nil || !strings.Contains(err.Error(), "invalid option") {
			t.Fatalf("Probe err = %v, want error containing stderr detail", err)
		}
	})

	t.Run("exit 4 permission error returns error with stderr", func(t *testing.T) {
		r := newHelperRunner(t, "exit4")
		_, err := r.Probe(context.Background(), params, []string{"127.0.0.1"})
		if err == nil || !strings.Contains(err.Error(), "Permission denied") {
			t.Fatalf("Probe err = %v, want error containing Permission denied", err)
		}
	})

	t.Run("exit 4 stdout-only error includes stdout detail", func(t *testing.T) {
		r := newHelperRunner(t, "exit4-stdout")
		_, err := r.Probe(context.Background(), params, []string{"127.0.0.1"})
		if err == nil || !strings.Contains(err.Error(), "stdout failure detail") {
			t.Fatalf("Probe err = %v, want error containing stdout detail", err)
		}
	})

	t.Run("empty host list returns empty output without spawning", func(t *testing.T) {
		r := &ExecRunner{binaryPath: "/nonexistent/fping-binary"}
		out, err := r.Probe(context.Background(), params, nil)
		if err != nil || len(out.hosts) != 0 {
			t.Fatalf("Probe(nil) = (%+v, %v), want empty output with nil error", out, err)
		}
	})

	t.Run("context timeout cancels subprocess", func(t *testing.T) {
		r := newHelperRunner(t, "hang")
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()

		_, err := r.Probe(ctx, params, []string{"127.0.0.1"})
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Probe err = %v, want context.DeadlineExceeded", err)
		}
	})

	t.Run("missing binary returns spawn error without panic", func(t *testing.T) {
		r := &ExecRunner{binaryPath: "/nonexistent/fping-binary"}
		_, err := r.Probe(context.Background(), params, []string{"127.0.0.1"})
		if err == nil {
			t.Fatal("Probe with missing binary succeeded, want error")
		}
	})

	t.Run("rejects unsafe host", func(t *testing.T) {
		r := &ExecRunner{binaryPath: "/nonexistent/fping-binary"}
		_, err := r.Probe(context.Background(), params, []string{"-v"})
		if err == nil || !strings.Contains(err.Error(), "invalid host") {
			t.Fatalf("Probe with '-v' err = %v, want invalid host validation error", err)
		}
	})
}

func TestResolveBinary(t *testing.T) {
	dir := t.TempDir()

	execFile := filepath.Join(dir, "fping")
	if err := os.WriteFile(execFile, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	nonExecFile := filepath.Join(dir, "not-exec")
	if err := os.WriteFile(nonExecFile, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, err := resolveBinary(execFile)
	if err != nil {
		t.Fatalf("resolveBinary(%q) unexpected error: %v", execFile, err)
	}
	if got != execFile {
		t.Errorf("resolveBinary(%q) = %q, want %q", execFile, got, execFile)
	}

	runner, err := NewExecRunner(execFile)
	if err != nil || runner.binaryPath != execFile {
		t.Fatalf("NewExecRunner(%q) = (%+v, %v), want binaryPath=%q", execFile, runner, err, execFile)
	}

	t.Setenv("PATH", dir)
	got, err = resolveBinary("fping")
	if err != nil {
		t.Fatalf("resolveBinary(\"fping\") via PATH unexpected error: %v", err)
	}
	if got != execFile {
		t.Errorf("resolveBinary(\"fping\") via PATH = %q, want %q", got, execFile)
	}

	if _, err := resolveBinary("nonexistent-fping-bin"); err == nil {
		t.Error("resolveBinary on missing bare binary name succeeded, want error")
	}

	if _, err := resolveBinary(nonExecFile); err == nil {
		t.Error("resolveBinary on non-executable file succeeded, want error")
	}
	if _, err := resolveBinary(dir); err == nil {
		t.Error("resolveBinary on directory succeeded, want error")
	}
	if _, err := resolveBinary(filepath.Join(dir, "missing")); err == nil {
		t.Error("resolveBinary on missing path succeeded, want error")
	}
	if _, err := resolveBinary(""); err == nil {
		t.Error("resolveBinary on empty path succeeded, want error")
	}
}

func TestBuildFpingArgs(t *testing.T) {
	makeHosts := func(n int) []string {
		hosts := make([]string, n)
		for i := range n {
			hosts[i] = fmt.Sprintf("192.0.2.%d", i+1)
		}
		return hosts
	}

	tests := []struct {
		name       string
		params     ProbeParams
		hosts      []string
		wantPrefix []string
	}{
		{
			name:       "60s/20 2 hosts caps -p at 1000",
			params:     ProbeParams{period: 60 * time.Second, count: 20},
			hosts:      []string{"127.0.0.1", "::1"},
			wantPrefix: []string{"-q", "-p", "1000", "-C", "20", "-i", "100", "-t", "2000", "--"},
		},
		{
			name:       "300s/20 14 hosts caps -p at 1000 and spreads -i to 71",
			params:     ProbeParams{period: 300 * time.Second, count: 20},
			hosts:      makeHosts(14),
			wantPrefix: []string{"-q", "-p", "1000", "-C", "20", "-i", "71", "-t", "2000", "--"},
		},
		{
			name:       "60s/20 custom 500ms pingInterval",
			params:     ProbeParams{period: 60 * time.Second, count: 20, pingInterval: 500 * time.Millisecond},
			hosts:      makeHosts(10),
			wantPrefix: []string{"-q", "-p", "500", "-C", "20", "-i", "50", "-t", "2000", "--"},
		},
		{
			name:       "60s/20 custom 2300ms budget ceiling preserves -t 2000",
			params:     ProbeParams{period: 60 * time.Second, count: 20, pingInterval: 2300 * time.Millisecond},
			hosts:      makeHosts(100),
			wantPrefix: []string{"-q", "-p", "2300", "-C", "20", "-i", "23", "-t", "2000", "--"},
		},
		{
			name:       "10s/20 7 hosts spreads -i and keeps -t 2000",
			params:     ProbeParams{period: 10 * time.Second, count: 20},
			hosts:      makeHosts(7),
			wantPrefix: []string{"-q", "-p", "250", "-C", "20", "-i", "35", "-t", "2000", "--"},
		},
		{
			name:       "15s/20 100 hosts scales -i to 3",
			params:     ProbeParams{period: 15 * time.Second, count: 20},
			hosts:      makeHosts(100),
			wantPrefix: []string{"-q", "-p", "375", "-C", "20", "-i", "3", "-t", "2000", "--"},
		},
		{
			name:       "2s/20 50 hosts clamps -i to 1 and -t to 601",
			params:     ProbeParams{period: 2 * time.Second, count: 20},
			hosts:      makeHosts(50),
			wantPrefix: []string{"-q", "-p", "50", "-C", "20", "-i", "1", "-t", "601", "--"},
		},
		{
			name:       "2s/10 130 oversized hosts stretches round span and clamps -t to 301",
			params:     ProbeParams{period: 2 * time.Second, count: 10},
			hosts:      makeHosts(130),
			wantPrefix: []string{"-q", "-p", "100", "-C", "10", "-i", "1", "-t", "301", "--"},
		},
		{
			name:       "2s/10 160 oversized hosts clamps -t to 100 floor",
			params:     ProbeParams{period: 2 * time.Second, count: 10},
			hosts:      makeHosts(160),
			wantPrefix: []string{"-q", "-p", "100", "-C", "10", "-i", "1", "-t", "100", "--"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := buildFpingArgs(tc.params, tc.hosts)
			if err != nil {
				t.Fatalf("buildFpingArgs unexpected error: %v", err)
			}
			want := append(slices.Clone(tc.wantPrefix), tc.hosts...)
			if !slices.Equal(got, want) {
				t.Fatalf("buildFpingArgs() = %v, want %v", got, want)
			}
		})
	}

	if _, err := buildFpingArgs(ProbeParams{period: 60 * time.Second, count: 0}, []string{"127.0.0.1"}); err == nil {
		t.Error("buildFpingArgs with count=0 succeeded, want error")
	}
	if _, err := buildFpingArgs(ProbeParams{period: 86400 * time.Second, count: maxCount + 1}, []string{"127.0.0.1"}); err == nil {
		t.Errorf("buildFpingArgs with count=%d succeeded, want error", maxCount+1)
	}
	if _, err := buildFpingArgs(ProbeParams{period: 60 * time.Second, count: 20}, nil); err == nil {
		t.Error("buildFpingArgs with empty hosts succeeded, want error")
	}
	if _, err := buildFpingArgs(ProbeParams{period: 2 * time.Second, count: 200}, []string{"127.0.0.1"}); err == nil {
		t.Error("buildFpingArgs with default pingIntervalMs < minPerHostIntervalMs succeeded, want error")
	}
	for _, bad := range []struct {
		name   string
		params ProbeParams
		substr string
	}{
		{"negative pingInterval", ProbeParams{period: 60 * time.Second, count: 20, pingInterval: -10 * time.Millisecond}, "at least 10ms"},
		{"custom pingInterval < 10ms", ProbeParams{period: 60 * time.Second, count: 20, pingInterval: 5 * time.Millisecond}, "at least 10ms"},
		{"fractional-ms pingInterval", ProbeParams{period: 60 * time.Second, count: 20, pingInterval: 10500 * time.Microsecond}, "whole number of milliseconds"},
		{"MaxInt64 duration", ProbeParams{period: 86400 * time.Second, count: 1000, pingInterval: time.Duration(1<<63 - 1)}, "whole number of milliseconds"},
		{"max whole-ms duration", ProbeParams{period: 86400 * time.Second, count: 1000, pingInterval: (time.Duration(1<<63-1) / time.Millisecond) * time.Millisecond}, "exceeds cycle budget"},
		{"exceeds cycle budget by 1ms", ProbeParams{period: 60 * time.Second, count: 20, pingInterval: 2301 * time.Millisecond}, "exceeds cycle budget"},
		{"period cannot fit 10ms", ProbeParams{period: 2 * time.Second, count: 200, pingInterval: 10 * time.Millisecond}, "cannot accommodate minimum 10ms"},
	} {
		if _, err := buildFpingArgs(bad.params, []string{"127.0.0.1"}); err == nil || !strings.Contains(err.Error(), bad.substr) {
			t.Errorf("buildFpingArgs(%s) err = %v, want substring %q", bad.name, err, bad.substr)
		}
	}

	t.Run("cycle deadline invariant across periods", func(t *testing.T) {
		assertCycleDeadlineInvariant := func(params ProbeParams, n int) {
			t.Helper()
			args, err := buildFpingArgs(params, makeHosts(n))
			if err != nil {
				t.Fatalf("buildFpingArgs(period=%v, count=%d, custom=%v, hosts=%d): %v",
					params.period, params.count, params.pingInterval, n, err)
			}
			var pMs, iMs, tMs int64
			for idx := 0; idx+1 < len(args); idx++ {
				switch args[idx] {
				case "-p":
					pMs, _ = strconv.ParseInt(args[idx+1], 10, 64)
				case "-i":
					iMs, _ = strconv.ParseInt(args[idx+1], 10, 64)
				case "-t":
					tMs, _ = strconv.ParseInt(args[idx+1], 10, 64)
				}
			}
			if iMs < 1 || iMs > maxInterHostIntervalMs {
				t.Errorf("period=%v count=%d custom=%v hosts=%d: -i=%d outside [1, %d]",
					params.period, params.count, params.pingInterval, n, iMs, maxInterHostIntervalMs)
			}
			if tMs < minPingTimeoutMs || tMs > defaultPingTimeoutMs {
				t.Errorf("period=%v count=%d custom=%v hosts=%d: -t=%d outside [%d, %d]",
					params.period, params.count, params.pingInterval, n, tMs, minPingTimeoutMs, defaultPingTimeoutMs)
			}
			if params.period >= 7*time.Second && tMs != defaultPingTimeoutMs {
				t.Errorf("period=%v count=%d custom=%v hosts=%d: -t=%d starved below %d",
					params.period, params.count, params.pingInterval, n, tMs, defaultPingTimeoutMs)
			}
			if int64(n)*iMs > pMs {
				t.Errorf("period=%v count=%d custom=%v hosts=%d: n*iMs (%d) > pMs (%d)",
					params.period, params.count, params.pingInterval, n, int64(n)*iMs, pMs)
			}
			roundMs := max(pMs, int64(n)*iMs)
			sendSpanMs := int64(params.count-1)*roundMs + int64(n-1)*iMs
			cycleTimeoutMs := 9 * params.period.Milliseconds() / 10
			if sendSpanMs+tMs >= cycleTimeoutMs {
				t.Errorf("period=%v count=%d custom=%v hosts=%d: sendSpanMs(%d) + timeoutMs(%d) >= cycleTimeoutMs(%d)",
					params.period, params.count, params.pingInterval, n, sendSpanMs, tMs, cycleTimeoutMs)
			}
		}

		periods := []time.Duration{
			2 * time.Second, 4 * time.Second, 7 * time.Second, 10 * time.Second,
			14 * time.Second, 15 * time.Second, 30 * time.Second, 60 * time.Second,
			300 * time.Second, 86400 * time.Second,
		}
		counts := []uint{1, 5, 8, 20, 50, 100, 1000}
		for _, period := range periods {
			for _, count := range counts {
				maxPerPingMs := maxPingIntervalBudgetMs(period) / int64(count)
				ceilDur := time.Duration(min(maxPerPingMs, 2500)) * time.Millisecond
				for _, custom := range []time.Duration{0, 10 * time.Millisecond, 250 * time.Millisecond, 1000 * time.Millisecond, ceilDur} {
					if _, err := resolvePingIntervalMs(period, count, custom, custom != 0); err != nil {
						continue
					}
					params := ProbeParams{period: period, count: count, pingInterval: custom}
					safeCap := int(min(max(1, pingIntervalMillis(period, count, custom)), 2500))
					for _, n := range []int{1, 2, 7, min(100, safeCap), safeCap} {
						if n >= 1 && n <= safeCap {
							assertCycleDeadlineInvariant(params, n)
						}
					}
				}
			}
		}
	})
}
