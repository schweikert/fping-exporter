package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// defaultBatchSize is the default maximum number of targets per fping call.
	defaultBatchSize       = 100
	startDelayMilliseconds = 1000
)

// ProbeParams holds the fping invocation parameters shared across a probe batch.
type ProbeParams struct {
	period       time.Duration
	count        uint
	pingInterval time.Duration
	family       IPFamily
}

// targetKey uniquely identifies a probed target within a ProbeManager.
// Targets with different IP families cannot share an fping invocation (-4 vs -6).
type targetKey struct {
	host   string
	family IPFamily
}

// ProbeManagerConfig configures a ProbeManager.
type ProbeManagerConfig struct {
	Period        time.Duration
	Count         uint
	PingInterval  time.Duration
	BatchSize     int
	TargetTTL     time.Duration
	DefaultFamily IPFamily
	InitialDelay  time.Duration
	Now           func() time.Time
}

// ProbeManager owns registered targets and probes them periodically in
// homogeneous fping batches.
type ProbeManager struct {
	cfg    ProbeManagerConfig
	params ProbeParams
	prober Prober
	logger *slog.Logger

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu      sync.RWMutex
	started bool
	closed  bool
	targets map[targetKey]*Target
}

// NewProbeManager creates a ProbeManager backed by prober.
// Call Close to stop the background probe loop.
func NewProbeManager(cfg ProbeManagerConfig, prober Prober, logger *slog.Logger) *ProbeManager {
	if prober == nil {
		panic("exporter: nil prober")
	}
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.Period <= 0 {
		cfg.Period = 60 * time.Second
	}
	if cfg.Count == 0 {
		cfg.Count = 20
	}
	if cfg.PingInterval <= 0 {
		cfg.PingInterval = defaultPingInterval(cfg.Period, cfg.Count)
	} else {
		cfg.PingInterval = cfg.PingInterval.Truncate(time.Millisecond)
	}
	if cfg.BatchSize <= 0 {
		cfg.BatchSize = defaultBatchSize
	}
	// Clamp BatchSize so N * 1ms (fping's non-root -i floor) never stretches -p.
	cfg.BatchSize = int(min(int64(cfg.BatchSize), max(1, cfg.PingInterval.Milliseconds())))
	if cfg.TargetTTL == 0 {
		cfg.TargetTTL = 3 * cfg.Period
	}
	if cfg.InitialDelay == 0 {
		cfg.InitialDelay = startDelayMilliseconds * time.Millisecond
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.DefaultFamily >= numIPFamilies {
		cfg.DefaultFamily = IPAny
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &ProbeManager{
		cfg: cfg,
		params: ProbeParams{
			period:       cfg.Period,
			count:        cfg.Count,
			pingInterval: cfg.PingInterval,
			family:       cfg.DefaultFamily,
		},
		prober:  prober,
		logger:  logger,
		ctx:     ctx,
		cancel:  cancel,
		targets: make(map[targetKey]*Target),
	}
}

// DefaultIPFamily returns the configured CLI default address family used when
// `/probe` requests omit the optional `family` query parameter.
func (m *ProbeManager) DefaultIPFamily() IPFamily {
	return m.cfg.DefaultFamily
}

// Target returns the Target for (host, family), touching its scrape timestamp
// under lock and lazily starting the background probe loop on the first
// registration.
func (m *ProbeManager) Target(host string, family IPFamily) *Target {
	if family >= numIPFamilies {
		family = IPAny
	}
	key := targetKey{host: host, family: family}
	now := m.cfg.Now()

	m.mu.RLock()
	started := m.started
	t, ok := m.targets[key]
	if ok {
		// Touch under the read lock so evictAndSnapshot cannot acquire the
		// write lock and evict t between the map lookup and Touch.
		t.Touch(now)
	}
	m.mu.RUnlock()
	if started && ok {
		return t
	}

	m.mu.Lock()
	t, ok = m.targets[key]
	if ok {
		t.Touch(now)
	} else {
		t = NewTarget(host, now, m.logger)
		m.targets[key] = t
	}
	// Check m.closed and call wg.Add under m.mu before Close can reach wg.Wait.
	if !m.started && !m.closed {
		m.started = true
		m.logger.Info("starting probe manager",
			"period", m.params.period,
			"count", m.params.count,
			"ping_interval", m.params.pingInterval,
			"default_family", m.cfg.DefaultFamily.String(),
			"batch_size", m.cfg.BatchSize,
			"target_ttl", m.cfg.TargetTTL,
		)
		m.wg.Add(1)
		go func() {
			defer m.wg.Done()
			m.run()
		}()
	}
	m.mu.Unlock()
	return t
}

// Close cancels the probe loop context and waits for any in-flight probe cycle
// to exit cleanly. Close is safe to call multiple times.
func (m *ProbeManager) Close() {
	m.mu.Lock()
	m.closed = true
	m.cancel()
	m.mu.Unlock()

	m.wg.Wait()
}

// run executes periodic probe cycles until m.ctx is canceled. It waits
// InitialDelay before the first cycle so an initial burst of Prometheus
// scrapes is batched into one fping run.
func (m *ProbeManager) run() {
	if m.cfg.InitialDelay > 0 {
		timer := time.NewTimer(m.cfg.InitialDelay)
		select {
		case <-m.ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}

	// Start the ticker before the first cycle so ticks stay period-aligned
	// rather than drifting by each cycle's execution time.
	ticker := time.NewTicker(m.params.period)
	defer ticker.Stop()

	for {
		m.runCycle(m.ctx)
		if m.ctx.Err() != nil {
			return
		}
		select {
		case <-m.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

type evictedTarget struct {
	host   string
	family IPFamily
	idle   time.Duration
}

type probeBatch struct {
	family  IPFamily
	targets []*Target
}

// evictAndSnapshot removes targets that have not been scraped within TargetTTL
// and partitions remaining active targets by IPFamily, sorted deterministically
// by host. The lock is released before sorting, logging evictions, or probing
// so scrapes never stall on sorting or I/O.
func (m *ProbeManager) evictAndSnapshot(now time.Time) ([numIPFamilies][]*Target, int) {
	var evictedList []evictedTarget
	var byFamily [numIPFamilies][]*Target

	m.mu.Lock()
	totalActive := 0
	for key, t := range m.targets {
		if m.cfg.TargetTTL > 0 {
			idle := now.Sub(t.LastScraped())
			if idle > m.cfg.TargetTTL {
				delete(m.targets, key)
				evictedList = append(evictedList, evictedTarget{
					host:   key.host,
					family: key.family,
					idle:   idle,
				})
				continue
			}
		}
		byFamily[key.family] = append(byFamily[key.family], t)
		totalActive++
	}
	m.mu.Unlock()

	// Sort each family group deterministically by host so batch membership and
	// per-target probe order stay stable across cycles instead of depending on
	// random Go map iteration.
	for i := range byFamily {
		if len(byFamily[i]) > 1 {
			slices.SortFunc(byFamily[i], func(a, b *Target) int {
				return cmp.Compare(a.host, b.host)
			})
		}
	}

	for _, ev := range evictedList {
		m.logger.Info("evicted idle target",
			"host", ev.host,
			"family", ev.family.String(),
			"idle", ev.idle,
		)
	}
	return byFamily, totalActive
}

// --- Cycle Execution ---

// runCycle snapshots registered targets and probes them concurrently in batches.
func (m *ProbeManager) runCycle(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	byFamily, totalTargets := m.evictAndSnapshot(m.cfg.Now())
	if totalTargets == 0 {
		return
	}

	batchSize := m.cfg.BatchSize
	batches := make([]probeBatch, 0, (totalTargets-1)/batchSize+1)
	for famIdx, group := range byFamily {
		family := IPFamily(famIdx)
		for chunk := range slices.Chunk(group, batchSize) {
			batches = append(batches, probeBatch{
				family:  family,
				targets: chunk,
			})
		}
	}

	// Share one cycle-wide deadline (90% of period) across all batches so
	// probe execution finishes well before the next tick.
	cycleTimeout := 9 * m.params.period / 10
	cycleCtx, cancel := context.WithTimeout(ctx, cycleTimeout)
	defer cancel()

	var wg sync.WaitGroup
	for _, pb := range batches {
		wg.Go(func() {
			m.runBatch(cycleCtx, pb.family, pb.targets)
		})
	}
	wg.Wait()
}

// runBatch probes batch under ctx (the 90%-of-period cycle deadline) and
// updates every target in batch, suppressing errors when canceled on shutdown.
func (m *ProbeManager) runBatch(ctx context.Context, family IPFamily, batch []*Target) {
	hosts := make([]string, len(batch))
	for i, t := range batch {
		hosts[i] = t.host
	}

	params := m.params
	params.family = family

	m.logger.Debug("starting probe batch", "targets", len(hosts), "family", family.String())
	out, err := m.prober.Probe(ctx, params, hosts)
	// Never log spurious errors or record failures when shutting down or canceled by caller.
	if m.ctx.Err() != nil || errors.Is(ctx.Err(), context.Canceled) {
		return
	}

	now := m.cfg.Now()
	if err != nil {
		m.logger.Error("probe batch failed", "targets", len(hosts), "family", family.String(), "err", err)
		for _, t := range batch {
			t.UpdateFailure(now)
		}
		return
	}

	m.applyBatchOutput(now, batch, out)
}

// --- Output Parsing ---

// fpingOutput holds parsed per-host measurements and any non-measurement
// diagnostic lines (for example DNS lookup errors) emitted on fping stderr.
type fpingOutput struct {
	hosts       map[string]Measurements
	diagnostics []string
}

// parseFpingOutput parses the stderr output of `fping -q -C <N>`.
//
// In multi-host mode, fping right-pads hostnames to align the " : " delimiter
// (for example, "127.0.0.1    : 0.04 0.03" or "2001:db8::1  : 0.42 -"). Using
// strings.Cut on " : " preserves colons inside IPv6 literals while separating
// host and RTT tokens without intermediate slice allocations.
func parseFpingOutput(r io.Reader) (fpingOutput, error) {
	out := fpingOutput{
		hosts: make(map[string]Measurements),
	}

	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := scanner.Text()
		if strings.TrimSpace(line) == "" {
			continue
		}

		hostPart, valuesPart, ok := strings.Cut(line, " : ")
		if !ok {
			out.diagnostics = append(out.diagnostics, line)
			continue
		}

		host := strings.TrimSpace(hostPart)
		if host == "" {
			out.diagnostics = append(out.diagnostics, line)
			continue
		}

		m, err := ParseMeasurements(valuesPart)
		if err != nil {
			out.diagnostics = append(out.diagnostics, fmt.Sprintf("%s (%v)", line, err))
			continue
		}

		if _, dup := out.hosts[host]; dup {
			out.diagnostics = append(out.diagnostics, fmt.Sprintf("duplicate fping output line for host %q", host))
		}
		out.hosts[host] = m
	}
	if err := scanner.Err(); err != nil {
		return out, fmt.Errorf("reading fping output: %w", err)
	}

	return out, nil
}

// applyBatchOutput updates every target in batch: hosts present in parsed.hosts
// receive UpdateSuccess; hosts absent from fping output (for example DNS
// NXDOMAIN under exit code 2) receive UpdateFailure so stale healthy RTTs are
// cleared immediately.
func (m *ProbeManager) applyBatchOutput(now time.Time, batch []*Target, parsed fpingOutput) {
	for _, diag := range parsed.diagnostics {
		m.logger.Warn("fping diagnostic", "line", diag)
	}

	matched := 0
	for _, t := range batch {
		if measurements, ok := parsed.hosts[t.host]; ok {
			t.UpdateSuccess(now, measurements)
			matched++
		} else {
			t.UpdateFailure(now)
		}
	}

	if matched < len(parsed.hosts) {
		expected := make(map[string]struct{}, len(batch))
		for _, t := range batch {
			expected[t.host] = struct{}{}
		}
		for host := range parsed.hosts {
			if _, ok := expected[host]; !ok {
				m.logger.Warn("fping result for unknown target", "host", host)
			}
		}
	}
}
