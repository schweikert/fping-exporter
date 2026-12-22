package main

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseFpingOutput(t *testing.T) {
	input := strings.Join([]string{
		"127.0.0.1        : 0.04 0.03 -",
		"2001:db8::1      : 12.5 13.0 11.2",
		"::1              : 0.02 0.03 0.04",
		"127.0.0.1        : 0.05 0.06 -",
		"no-such.invalid: Name or service not known",
		"bad.host         : 10.0 notanumber",
		"",
	}, "\n")

	out, err := parseFpingOutput(strings.NewReader(input))
	if err != nil {
		t.Fatalf("parseFpingOutput unexpected error: %v", err)
	}

	if len(out.hosts) != 3 {
		t.Fatalf("len(out.hosts) = %d, want 3 (%v)", len(out.hosts), out.hosts)
	}

	m4, ok := out.hosts["127.0.0.1"]
	if !ok || m4.SentCount() != 3 || m4.LostCount() != 1 || m4.RTTCount() != 2 {
		t.Errorf("127.0.0.1 measurements = %+v (ok=%v), want sent=3 lost=1 rtt=2", m4, ok)
	}
	if got := m4.String(); got != "0.050 0.060 -" {
		t.Errorf("127.0.0.1 String() = %q, want %q (duplicate host should overwrite)", got, "0.050 0.060 -")
	}

	m6, ok := out.hosts["2001:db8::1"]
	if !ok || m6.SentCount() != 3 || m6.RTTCount() != 3 {
		t.Errorf("2001:db8::1 measurements = %+v (ok=%v), want sent=3 rtt=3", m6, ok)
	}

	mlo6, ok := out.hosts["::1"]
	if !ok || mlo6.SentCount() != 3 || mlo6.RTTCount() != 3 {
		t.Errorf("::1 measurements = %+v (ok=%v), want sent=3 rtt=3", mlo6, ok)
	}

	if len(out.diagnostics) != 3 {
		t.Fatalf("len(out.diagnostics) = %d, want 3: %v", len(out.diagnostics), out.diagnostics)
	}
	if !strings.Contains(out.diagnostics[0], "duplicate") {
		t.Errorf("diagnostics[0] = %q, want duplicate host diagnostic", out.diagnostics[0])
	}
	if !strings.Contains(out.diagnostics[1], "Name or service not known") {
		t.Errorf("diagnostics[1] = %q, want DNS error line", out.diagnostics[1])
	}
	if !strings.Contains(out.diagnostics[2], "notanumber") {
		t.Errorf("diagnostics[2] = %q, want malformed measurement diagnostic", out.diagnostics[2])
	}
}

func TestNormalizeWorkerSpec(t *testing.T) {
	origCount := opts.Count
	opts.Count = 20
	t.Cleanup(func() { opts.Count = origCount })

	slow := normalizeWorkerSpec(WorkerSpec{period: 60 * time.Second})
	if slow.count != 20 || slow.minWait != defaultMinWait {
		t.Errorf("60s spec = %+v, want count=20 minWait=%d", slow, defaultMinWait)
	}

	fast := normalizeWorkerSpec(WorkerSpec{period: 10 * time.Second})
	if fast.count != 20 || fast.minWait != 1 {
		t.Errorf("10s spec = %+v, want count=20 minWait=1", fast)
	}
}

func TestWorkerConcurrentTargetRegistrationAndResults(t *testing.T) {
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	w := &Worker{
		spec:    WorkerSpec{period: 60 * time.Second, count: 3, minWait: 10},
		targets: make(map[TargetSpec]*Target),
	}

	var wg sync.WaitGroup
	// Concurrent target registration (simulating /probe scrapes).
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 50 {
				host := fmt.Sprintf("host-%d-%d.example", id, i)
				w.GetWorkerTarget(TargetSpec{host: host})
			}
		}(g)
	}

	// Concurrent snapshotting and result updates (simulating cycleRun + addResults).
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				snap := w.snapshotTargets()
				var b strings.Builder
				for _, tgt := range snap {
					fmt.Fprintf(&b, "%s : 1.0 2.0 3.0\n", tgt.spec.host)
				}
				w.addResults(strings.NewReader(b.String()))
			}
		}()
	}

	wg.Wait()

	if got := len(w.snapshotTargets()); got != 200 {
		t.Fatalf("snapshotTargets() len = %d, want 200", got)
	}
}

func TestBuildFpingArgs(t *testing.T) {
	spec := WorkerSpec{
		period:  60 * time.Second,
		count:   20,
		minWait: 10,
	}
	got := buildFpingArgs(spec, []string{"127.0.0.1", "::1"})
	want := []string{"-q", "-p", "1500", "-C", "20", "-i", "10", "--", "127.0.0.1", "::1"}
	if len(got) != len(want) {
		t.Fatalf("buildFpingArgs() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("arg[%d] = %q, want %q (full: %v)", i, got[i], want[i], got)
		}
	}
}
