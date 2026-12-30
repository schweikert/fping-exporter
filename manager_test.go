package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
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
	family   IPFamily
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
		family:   params.family,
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

func TestProbeManagerBatching(t *testing.T) {
	t.Run("splits targets across concurrent batches with shared cycle deadline", func(t *testing.T) {
		var barrierMu sync.Mutex
		inFlight := 0
		allInFlight := make(chan struct{})
		prober := &fakeProber{
			fn: func(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error) {
				barrierMu.Lock()
				inFlight++
				if inFlight == 3 {
					close(allInFlight)
				}
				barrierMu.Unlock()
				select {
				case <-allInFlight:
				case <-ctx.Done():
					return fpingOutput{}, ctx.Err()
				}
				return fakeOutput(hosts, "10.0 20.0 30.0"), nil
			},
		}
		pm := NewProbeManager(ProbeManagerConfig{
			Period:       2 * time.Second,
			Count:        3,
			BatchSize:    3,
			InitialDelay: time.Hour,
		}, prober, slog.New(slog.DiscardHandler))
		t.Cleanup(pm.Close)

		targets := make([]*Target, 7)
		for i := range targets {
			targets[i] = pm.Target(fmt.Sprintf("host-%d.example", i), IPAny)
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
			snap := tgt.snapshot.Load()
			if snap == nil || !snap.probeSuccess || snap.sentTotal != 3 || snap.receivedTotal != 3 || len(snap.quantiles) != 20 {
				t.Errorf("target %d snapshot = %+v, want healthy 3/3 20-quantile snapshot", i, snap)
			}
		}
	})

	t.Run("clamps BatchSize to ping interval", func(t *testing.T) {
		tests := []struct {
			name string
			cfg  ProbeManagerConfig
			want int
		}{
			{"default 100 on 60s/20", ProbeManagerConfig{Period: 60 * time.Second, Count: 20}, 100},
			{"60s/20 caps 2000 at 1000", ProbeManagerConfig{Period: 60 * time.Second, Count: 20, BatchSize: 2000}, 1000},
			{"300s/20 caps 2000 at 1000", ProbeManagerConfig{Period: 300 * time.Second, Count: 20, BatchSize: 2000}, 1000},
			{"60s/20 custom 2s allows 2000", ProbeManagerConfig{Period: 60 * time.Second, Count: 20, PingInterval: 2 * time.Second, BatchSize: 2500}, 2000},
			{"15s/20 keeps default 100", ProbeManagerConfig{Period: 15 * time.Second, Count: 20, BatchSize: 100}, 100},
			{"15s/20 clamps 500 to 375", ProbeManagerConfig{Period: 15 * time.Second, Count: 20, BatchSize: 500}, 375},
			{"2s/20 clamps 100 to 50", ProbeManagerConfig{Period: 2 * time.Second, Count: 20, BatchSize: 100}, 50},
			{"60s/20 custom 25ms clamps 100 to 25", ProbeManagerConfig{Period: 60 * time.Second, Count: 20, PingInterval: 25 * time.Millisecond, BatchSize: 100}, 25},
		}
		for _, tc := range tests {
			tc.cfg.InitialDelay = time.Hour
			pm := NewProbeManager(tc.cfg, &fakeProber{}, slog.New(slog.DiscardHandler))
			pm.Close()
			if pm.cfg.BatchSize != tc.want {
				t.Errorf("%s: BatchSize = %d, want %d", tc.name, pm.cfg.BatchSize, tc.want)
			}
		}
	})
}

func TestProbeManagerDeterministicSortedBatchOrder(t *testing.T) {
	prober := &fakeProber{}
	pm := NewProbeManager(ProbeManagerConfig{
		Period:       60 * time.Second,
		Count:        3,
		BatchSize:    3,
		TargetTTL:    3 * 60 * time.Second,
		InitialDelay: time.Hour,
	}, prober, slog.New(slog.DiscardHandler))
	t.Cleanup(pm.Close)

	for _, host := range []string{"e.test", "b.test", "d.test", "a.test", "c.test"} {
		pm.Target(host, IPAny)
	}
	for _, host := range []string{"v4-b.test", "v4-a.test"} {
		pm.Target(host, IPv4)
	}
	for _, host := range []string{"v6-b.test", "v6-a.test"} {
		pm.Target(host, IPv6)
	}

	wantAny1 := []string{"a.test", "b.test", "c.test"}
	wantAny2 := []string{"d.test", "e.test"}
	wantV4 := []string{"v4-a.test", "v4-b.test"}
	wantV6 := []string{"v6-a.test", "v6-b.test"}

	for cycle := range 5 {
		prober.mu.Lock()
		prober.calls = nil
		prober.mu.Unlock()

		pm.runCycle(t.Context())

		prober.mu.Lock()
		calls := slices.Clone(prober.calls)
		prober.mu.Unlock()
		if len(calls) != 4 {
			t.Fatalf("cycle %d: got %d batches, want 4: %+v", cycle, len(calls), calls)
		}

		var gotAny1, gotAny2, gotV4, gotV6 []string
		for _, c := range calls {
			switch c.family {
			case IPAny:
				switch len(c.hosts) {
				case 3:
					if gotAny1 != nil {
						t.Fatalf("cycle %d: duplicate 3-host IPAny batch: %v and %v", cycle, gotAny1, c.hosts)
					}
					gotAny1 = c.hosts
				case 2:
					if gotAny2 != nil {
						t.Fatalf("cycle %d: duplicate 2-host IPAny batch: %v and %v", cycle, gotAny2, c.hosts)
					}
					gotAny2 = c.hosts
				default:
					t.Fatalf("cycle %d: unexpected IPAny batch size %d: %v", cycle, len(c.hosts), c.hosts)
				}
			case IPv4:
				if gotV4 != nil {
					t.Fatalf("cycle %d: duplicate IPv4 batch: %v and %v", cycle, gotV4, c.hosts)
				}
				gotV4 = c.hosts
			case IPv6:
				if gotV6 != nil {
					t.Fatalf("cycle %d: duplicate IPv6 batch: %v and %v", cycle, gotV6, c.hosts)
				}
				gotV6 = c.hosts
			default:
				t.Fatalf("cycle %d: unexpected family %v: %v", cycle, c.family, c.hosts)
			}
		}

		if !slices.Equal(gotAny1, wantAny1) {
			t.Errorf("cycle %d IPAny batch 1 = %v, want %v", cycle, gotAny1, wantAny1)
		}
		if !slices.Equal(gotAny2, wantAny2) {
			t.Errorf("cycle %d IPAny batch 2 = %v, want %v", cycle, gotAny2, wantAny2)
		}
		if !slices.Equal(gotV4, wantV4) {
			t.Errorf("cycle %d IPv4 batch = %v, want %v", cycle, gotV4, wantV4)
		}
		if !slices.Equal(gotV6, wantV6) {
			t.Errorf("cycle %d IPv6 batch = %v, want %v", cycle, gotV6, wantV6)
		}
	}
}

func TestProbeManagerClearsStaleMetricsOnDNSAndRunnerFailure(t *testing.T) {
	var failRunner bool
	var omitBroken bool
	prober := &fakeProber{
		fn: func(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error) {
			if failRunner {
				return fpingOutput{}, errors.New("fping exited with code 4: Permission denied")
			}
			res := make(map[string]Measurements)
			for _, h := range hosts {
				if omitBroken && h == "broken.example" {
					continue
				}
				m, _ := ParseMeasurements("5.0 10.0 15.0")
				res[h] = m
			}
			return fpingOutput{hosts: res}, nil
		},
	}

	pm := NewProbeManager(ProbeManagerConfig{
		Period:       60 * time.Second,
		Count:        3,
		BatchSize:    defaultBatchSize,
		TargetTTL:    3 * time.Minute,
		InitialDelay: time.Hour,
	}, prober, slog.New(slog.DiscardHandler))
	t.Cleanup(pm.Close)

	tGood := pm.Target("good.example", IPAny)
	tBroken := pm.Target("broken.example", IPAny)

	// Cycle 1: both healthy.
	pm.runCycle(context.Background())
	if snap := tBroken.snapshot.Load(); snap == nil || !snap.probeSuccess || len(snap.quantiles) != 20 {
		t.Fatalf("cycle 1 broken.example snapshot = %+v, want healthy with 20 quantiles", snap)
	}

	// Cycle 2: broken.example missing from fping output (DNS exit 2).
	omitBroken = true
	pm.runCycle(context.Background())
	if snap := tGood.snapshot.Load(); snap == nil || !snap.probeSuccess {
		t.Errorf("cycle 2 good.example snapshot = %+v, want healthy", snap)
	}
	if snap := tBroken.snapshot.Load(); snap == nil || snap.probeSuccess || snap.hasMeasurements || snap.quantiles != nil {
		t.Errorf("cycle 2 broken.example snapshot = %+v, want failure with cleared quantiles/loss_ratio", snap)
	}

	// Cycle 3: runner returns fatal error; all targets in batch must fail.
	failRunner = true
	pm.runCycle(context.Background())
	if snap := tGood.snapshot.Load(); snap == nil || snap.probeSuccess || snap.hasMeasurements || snap.quantiles != nil {
		t.Errorf("cycle 3 good.example snapshot = %+v, want failure after runner error", snap)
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
	t.Cleanup(pm.Close)

	tgt := pm.Target("127.0.0.1", IPAny)
	// Seed a known healthy state before shutdown to ensure shutdown does not clobber it.
	m, err := ParseMeasurements("5.0 6.0 7.0")
	if err != nil {
		t.Fatal(err)
	}
	tgt.UpdateSuccess(time.Now(), m)
	seeded := tgt.snapshot.Load()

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

	if snap := tgt.snapshot.Load(); snap != seeded {
		t.Errorf("shutdown altered healthy target snapshot: got %+v, want %+v", snap, seeded)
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
		TargetTTL:    time.Minute,
		InitialDelay: 5 * time.Millisecond,
	}, prober, slog.New(slog.DiscardHandler))
	t.Cleanup(pm.Close)

	pm.Target("127.0.0.1", IPAny)

	for i := range 2 {
		waitSignal(t, cycles, fmt.Sprintf("timed out waiting for ticker cycle %d", i+1))
	}
}

func managerTargets(m *ProbeManager) []*Target {
	m.mu.RLock()
	defer m.mu.RUnlock()

	targets := make([]*Target, 0, len(m.targets))
	for _, t := range m.targets {
		targets = append(targets, t)
	}
	return targets
}

func TestProbeManagerConcurrentTargetRegistrationAndResults(t *testing.T) {
	pm := NewProbeManager(ProbeManagerConfig{
		Period:       60 * time.Second,
		Count:        3,
		TargetTTL:    3 * 60 * time.Second,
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
				pm.Target(host, IPAny)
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

	if got := len(managerTargets(pm)); got != 200 {
		t.Fatalf("managerTargets() len = %d, want 200", got)
	}
}

func TestProbeManagerIdleTargetTTLEviction(t *testing.T) {
	var clockMu sync.Mutex
	curTime := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curTime
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		curTime = curTime.Add(d)
		clockMu.Unlock()
	}

	prober := &fakeProber{}
	pm := NewProbeManager(ProbeManagerConfig{
		Period:       time.Minute,
		Count:        3,
		BatchSize:    defaultBatchSize,
		TargetTTL:    3 * time.Minute,
		InitialDelay: time.Hour,
		Now:          nowFn,
	}, prober, slog.New(slog.DiscardHandler))
	t.Cleanup(pm.Close)

	// Register two targets at t0.
	pm.Target("keep.example", IPAny)
	pm.Target("stale.example", IPAny)

	// Advance 2m and re-scrape only keep.example.
	advance(2 * time.Minute)
	pm.Target("keep.example", IPAny)

	// Advance another 2m (total 4m > 3m TTL for stale.example, 2m <= 3m for keep.example).
	advance(2 * time.Minute)
	pm.runCycle(context.Background())

	prober.mu.Lock()
	if len(prober.calls) != 1 || !slices.Equal(prober.calls[0].hosts, []string{"keep.example"}) {
		t.Fatalf("after first eviction, probe calls = %+v, want single call for [keep.example]", prober.calls)
	}
	prober.mu.Unlock()

	if snap := managerTargets(pm); len(snap) != 1 || snap[0].host != "keep.example" {
		t.Fatalf("remaining targets = %d, want only keep.example", len(snap))
	}

	// Advance past keep.example's TTL too; cycle must evict it and skip Probe completely.
	advance(4 * time.Minute)
	pm.runCycle(context.Background())

	prober.mu.Lock()
	callCount := len(prober.calls)
	prober.mu.Unlock()
	if callCount != 1 {
		t.Fatalf("prober call count = %d, want 1 (Probe must be skipped when 0 active targets remain)", callCount)
	}
	if snap := managerTargets(pm); len(snap) != 0 {
		t.Fatalf("remaining targets = %d, want 0", len(snap))
	}

	// Verify NewProbeManager wires custom Now and defaults TargetTTL to 3 * Period.
	pm2 := NewProbeManager(ProbeManagerConfig{
		Period:       30 * time.Second,
		InitialDelay: time.Hour,
		Now:          nowFn,
	}, &fakeProber{}, slog.New(slog.DiscardHandler))
	t.Cleanup(pm2.Close)
	if pm2.cfg.TargetTTL != 90*time.Second {
		t.Errorf("default TargetTTL = %v, want %v", pm2.cfg.TargetTTL, 90*time.Second)
	}
	tgt := pm2.Target("clock.example", IPAny)
	if got := tgt.LastScraped(); !got.Equal(nowFn()) {
		t.Errorf("target LastScraped() = %v, want injected clock %v", got, nowFn())
	}
}

func TestProbeManagerApplyBatchOutputDiagnosticsAndUnknownHost(t *testing.T) {
	var logBuf strings.Builder
	logger := slog.New(slog.NewTextHandler(&logBuf, &slog.HandlerOptions{Level: slog.LevelWarn}))

	mKnown, _ := ParseMeasurements("5.0 6.0")
	mUnknown, _ := ParseMeasurements("1.0 2.0")
	prober := &fakeProber{
		fn: func(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error) {
			return fpingOutput{
				hosts: map[string]Measurements{
					"known.example":   mKnown,
					"unknown.example": mUnknown,
				},
				diagnostics: []string{"warning: sample diagnostic"},
			}, nil
		},
	}

	pm := NewProbeManager(ProbeManagerConfig{
		Period:       60 * time.Second,
		Count:        2,
		BatchSize:    defaultBatchSize,
		TargetTTL:    time.Minute,
		InitialDelay: time.Hour,
	}, prober, logger)
	t.Cleanup(pm.Close)

	tgt := pm.Target("known.example", IPAny)
	pm.runCycle(context.Background())

	mfs := gatherMetricMap(t, tgt.registry)
	if got := mfs["fping_probe_success"].GetMetric()[0].GetGauge().GetValue(); got != 1 {
		t.Errorf("known.example fping_probe_success = %v, want 1", got)
	}
	logs := logBuf.String()
	if !strings.Contains(logs, "sample diagnostic") {
		t.Errorf("expected diagnostic warning in logs, got %q", logs)
	}
	if !strings.Contains(logs, "unknown.example") {
		t.Errorf("expected unknown target warning in logs, got %q", logs)
	}
}

func TestProbeManagerIPFamilyRouting(t *testing.T) {
	prober := &fakeProber{}
	pm := NewProbeManager(ProbeManagerConfig{
		Period:        60 * time.Second,
		Count:         3,
		DefaultFamily: IPv4,
		InitialDelay:  time.Hour,
	}, prober, slog.New(slog.DiscardHandler))
	t.Cleanup(pm.Close)

	tAny := pm.Target("dual.example", IPAny)
	t4 := pm.Target("dual.example", IPv4)
	t6 := pm.Target("dual.example", IPv6)

	if tAny == t4 || t4 == t6 || tAny == t6 {
		t.Error("expected distinct Target instances per IP family")
	}

	pm.runCycle(context.Background())

	prober.mu.Lock()
	calls := slices.Clone(prober.calls)
	prober.mu.Unlock()

	if len(calls) != 3 {
		t.Fatalf("batch calls = %d, want 3 homogeneous family batches (%+v)", len(calls), calls)
	}
	seenFamilies := make(map[IPFamily]bool, 3)
	for _, c := range calls {
		seenFamilies[c.family] = true
		if !slices.Equal(c.hosts, []string{"dual.example"}) {
			t.Errorf("family %v hosts = %v, want [dual.example]", c.family, c.hosts)
		}
	}
	if !seenFamilies[IPAny] || !seenFamilies[IPv4] || !seenFamilies[IPv6] {
		t.Errorf("probed families = %v, want all of any, ipv4, ipv6", seenFamilies)
	}
}
