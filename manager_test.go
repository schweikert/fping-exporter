package main

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func fakeOutput(hosts []string, rtts string) fpingOutput {
	m, err := ParseMeasurements(rtts)
	if err != nil {
		panic(err)
	}
	res := make(map[string]Measurements, len(hosts))
	for _, h := range hosts {
		res[h] = m
	}
	return fpingOutput{hosts: res}
}

func waitSignal(t *testing.T, ch <-chan struct{}, msg string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(2 * time.Second):
		t.Fatal(msg)
	}
}

type fakeProbeCall struct {
	hosts    []string
	deadline time.Time
}

type fakeProber struct {
	mu    sync.Mutex
	calls []fakeProbeCall
	fn    func(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error)
}

func (f *fakeProber) Probe(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error) {
	deadline, _ := ctx.Deadline()

	f.mu.Lock()
	f.calls = append(f.calls, fakeProbeCall{
		hosts:    slices.Clone(hosts),
		deadline: deadline,
	})
	f.mu.Unlock()

	if f.fn != nil {
		return f.fn(ctx, params, hosts)
	}
	return fakeOutput(hosts, "10.0 20.0 30.0"), nil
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

func TestMaxSafeBatchSize(t *testing.T) {
	// 60s / 2 / 20 = 1500ms packet interval, minWait = 10ms => 150 safe hosts.
	params := ProbeParams{period: 60 * time.Second, count: 20, minWait: defaultMinWaitForPeriod(60 * time.Second)}
	if got := maxSafeBatchSize(params); got != 150 {
		t.Errorf("maxSafeBatchSize(60s, 20) = %d, want 150", got)
	}

	// 15s / 2 / 20 = 375ms packet interval, minWait = 10ms => 37 safe hosts.
	tight := ProbeParams{period: 15 * time.Second, count: 20, minWait: defaultMinWaitForPeriod(15 * time.Second)}
	if got := maxSafeBatchSize(tight); got != 37 {
		t.Errorf("maxSafeBatchSize(15s, 20) = %d, want 37", got)
	}
}

func TestProbeManagerBoundedBatching(t *testing.T) {
	t.Run("splits targets across batches with shared cycle deadline", func(t *testing.T) {
		prober := &fakeProber{}
		pm := NewProbeManager(ProbeManagerConfig{
			Period:       60 * time.Second,
			Count:        3,
			MaxBatchSize: 3,
			InitialDelay: time.Hour,
		}, prober, slog.New(slog.DiscardHandler))
		t.Cleanup(pm.Close)

		targets := make([]*Target, 7)
		for i := range targets {
			targets[i] = pm.Target(fmt.Sprintf("host-%d.example", i))
		}

		pm.runCycle(t.Context())

		prober.mu.Lock()
		calls := slices.Clone(prober.calls)
		prober.mu.Unlock()

		if len(calls) != 3 {
			t.Fatalf("batch calls = %d, want 3 (7 targets / batch size 3)", len(calls))
		}

		seen := make(map[string]bool)
		firstDeadline := calls[0].deadline
		if firstDeadline.IsZero() {
			t.Fatal("expected non-zero shared cycleCtx deadline")
		}
		for _, c := range calls {
			if len(c.hosts) > 3 {
				t.Errorf("batch size %d exceeded limit 3: %v", len(c.hosts), c.hosts)
			}
			if !c.deadline.Equal(firstDeadline) {
				t.Errorf("batch deadline %v != shared cycleCtx deadline %v", c.deadline, firstDeadline)
			}
			for _, h := range c.hosts {
				if seen[h] {
					t.Errorf("duplicate host %q across batches", h)
				}
				seen[h] = true
			}
		}
		if len(seen) != 7 {
			t.Errorf("total probed hosts = %d, want 7", len(seen))
		}
		for i, tgt := range targets {
			tgt.mu.RLock()
			gotM := tgt.measurements
			tgt.mu.RUnlock()
			if gotM == nil || gotM.RTTCount() != 3 {
				t.Errorf("target %d measurements = %+v, want 3 RTTs", i, gotM)
			}
		}
	})

	t.Run("clamps effectiveBatchSize to duty-cycle budget", func(t *testing.T) {
		clamped := NewProbeManager(ProbeManagerConfig{
			Period:       15 * time.Second,
			Count:        20,
			MaxBatchSize: 100,
			InitialDelay: time.Hour,
		}, &fakeProber{}, slog.New(slog.DiscardHandler))
		t.Cleanup(clamped.Close)
		if got := clamped.effectiveBatchSize(); got != 37 {
			t.Errorf("effectiveBatchSize(15s, count=20, maxBatchSize=100) = %d, want 37", got)
		}
	})

	t.Run("caps concurrent batches at maxConcurrentBatches", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			totalHosts := maxConcurrentBatches + 4
			var mu sync.Mutex
			var inFlight, peak int
			entered := make(chan struct{}, totalHosts)
			gate := make(chan struct{})
			boundedProber := &fakeProber{
				fn: func(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error) {
					mu.Lock()
					inFlight++
					peak = max(peak, inFlight)
					mu.Unlock()
					defer func() {
						mu.Lock()
						inFlight--
						mu.Unlock()
					}()
					entered <- struct{}{}
					select {
					case <-gate:
					case <-ctx.Done():
					}
					return fpingOutput{hosts: make(map[string]Measurements)}, nil
				},
			}
			bounded := NewProbeManager(ProbeManagerConfig{
				Period:       60 * time.Second,
				Count:        3,
				MaxBatchSize: 1,
				InitialDelay: time.Hour,
			}, boundedProber, slog.New(slog.DiscardHandler))
			defer bounded.Close()
			for i := range totalHosts {
				bounded.Target(fmt.Sprintf("cap-%d.example", i))
			}
			var gateWG sync.WaitGroup
			gateWG.Go(func() {
				for range maxConcurrentBatches {
					select {
					case <-entered:
					case <-t.Context().Done():
						return
					}
				}
				synctest.Wait()
				close(gate)
			})
			bounded.runCycle(t.Context())
			gateWG.Wait()

			if peak != maxConcurrentBatches {
				t.Errorf("peak concurrent Probe calls = %d, want %d", peak, maxConcurrentBatches)
			}
			boundedProber.mu.Lock()
			gotCalls := len(boundedProber.calls)
			boundedProber.mu.Unlock()
			if gotCalls != totalHosts {
				t.Errorf("completed Probe calls = %d, want %d", gotCalls, totalHosts)
			}
		})
	})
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
	t.Cleanup(pm.Close)

	tgt := pm.Target("127.0.0.1")
	// Seed a known measurement before shutdown to ensure shutdown does not clobber it.
	m, _ := ParseMeasurements("5.0 6.0 7.0")
	tgt.AddMeasurements(m)

	waitSignal(t, started, "timed out waiting for probe cycle to start")

	done := make(chan struct{})
	go func() {
		pm.Close()
		close(done)
	}()

	waitSignal(t, canceled, "Close() did not cancel in-flight Probe context")
	waitSignal(t, done, "Close() did not return promptly after canceling Probe")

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
			return fakeOutput(hosts, "1.0 2.0"), nil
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
		waitSignal(t, cycles, fmt.Sprintf("timed out waiting for ticker cycle %d", i+1))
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
