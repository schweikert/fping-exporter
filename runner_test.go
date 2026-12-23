package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	params := ProbeParams{period: 60 * time.Second, count: 3, minWait: 10}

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
	params := ProbeParams{
		period:  60 * time.Second,
		count:   20,
		minWait: 10,
	}
	got, err := buildFpingArgs(params, []string{"127.0.0.1", "::1"})
	if err != nil {
		t.Fatalf("buildFpingArgs unexpected error: %v", err)
	}
	want := []string{"-q", "-p", "1500", "-C", "20", "-i", "10", "--", "127.0.0.1", "::1"}
	if len(got) != len(want) {
		t.Fatalf("buildFpingArgs() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("arg[%d] = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}

	if _, err := buildFpingArgs(ProbeParams{period: 60 * time.Second, count: 0, minWait: 10}, []string{"127.0.0.1"}); err == nil {
		t.Error("buildFpingArgs with count=0 succeeded, want error")
	}
	if _, err := buildFpingArgs(ProbeParams{period: 86400 * time.Second, count: maxCount + 1, minWait: 10}, []string{"127.0.0.1"}); err == nil {
		t.Errorf("buildFpingArgs with count=%d succeeded, want error", maxCount+1)
	}
}
