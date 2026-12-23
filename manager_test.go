package main

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeProber struct {
	fn func(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error)
}

func (f *fakeProber) Probe(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error) {
	if f.fn != nil {
		return f.fn(ctx, params, hosts)
	}
	res := make(map[string]Measurements, len(hosts))
	for _, h := range hosts {
		m, _ := ParseMeasurements("10.0 20.0 30.0")
		res[h] = m
	}
	return fpingOutput{hosts: res}, nil
}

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

func TestDefaultMinWaitForPeriod(t *testing.T) {
	if got := defaultMinWaitForPeriod(60 * time.Second); got != defaultMinWait {
		t.Errorf("defaultMinWaitForPeriod(60s) = %d, want %d", got, defaultMinWait)
	}
	if got := defaultMinWaitForPeriod(10 * time.Second); got != 1 {
		t.Errorf("defaultMinWaitForPeriod(10s) = %d, want 1", got)
	}
}

func TestProbeManagerGracefulShutdownCancelsInFlightProbe(t *testing.T) {
	started := make(chan struct{})
	canceled := make(chan struct{})

	prober := &fakeProber{
		fn: func(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error) {
			close(started)
			<-ctx.Done()
			close(canceled)
			return fpingOutput{}, ctx.Err()
		},
	}

	pm := NewProbeManager(ProbeManagerConfig{
		Period:       10 * time.Second,
		Count:        3,
		InitialDelay: 5 * time.Millisecond,
	}, prober, slog.New(slog.DiscardHandler))

	tgt := pm.Target("127.0.0.1")
	// Seed a known measurement before shutdown to ensure shutdown does not clobber it.
	m, _ := ParseMeasurements("5.0 6.0 7.0")
	tgt.AddMeasurements(m)

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for probe cycle to start")
	}

	done := make(chan struct{})
	go func() {
		pm.Close()
		close(done)
	}()

	select {
	case <-canceled:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() did not cancel in-flight Probe context")
	}

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Close() did not return promptly after canceling Probe")
	}

	// Second Close() must be a safe no-op.
	pm.Close()

	tgt.mu.RLock()
	gotM := tgt.measurements
	tgt.mu.RUnlock()
	if gotM == nil || gotM.RTTCount() != 3 {
		t.Errorf("shutdown altered target measurements: %+v", gotM)
	}
}

func TestProbeManagerTickerRunsMultipleCycles(t *testing.T) {
	cycles := make(chan struct{}, 4)
	prober := &fakeProber{
		fn: func(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error) {
			select {
			case cycles <- struct{}{}:
			default:
			}
			res := make(map[string]Measurements, len(hosts))
			for _, h := range hosts {
				m, _ := ParseMeasurements("1.0 2.0")
				res[h] = m
			}
			return fpingOutput{hosts: res}, nil
		},
	}

	pm := NewProbeManager(ProbeManagerConfig{
		Period:       20 * time.Millisecond,
		Count:        2,
		InitialDelay: 5 * time.Millisecond,
	}, prober, slog.New(slog.DiscardHandler))
	t.Cleanup(pm.Close)

	pm.Target("127.0.0.1")

	for i := range 2 {
		select {
		case <-cycles:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for ticker cycle %d", i+1)
		}
	}
}

func TestProbeManagerConcurrentTargetRegistrationAndResults(t *testing.T) {
	pm := NewProbeManager(ProbeManagerConfig{
		Period:       60 * time.Second,
		Count:        3,
		InitialDelay: time.Hour,
	}, &fakeProber{}, slog.New(slog.DiscardHandler))
	t.Cleanup(pm.Close)

	var wg sync.WaitGroup
	// Concurrent target registration (simulating /probe scrapes).
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 50 {
				host := fmt.Sprintf("host-%d-%d.example", id, i)
				pm.Target(host)
			}
		}(g)
	}

	// Concurrent cycles (simulating ticker loop).
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				pm.runCycle(context.Background())
			}
		}()
	}

	wg.Wait()

	if got := len(pm.snapshotTargets()); got != 200 {
		t.Fatalf("snapshotTargets() len = %d, want 200", got)
	}
}
