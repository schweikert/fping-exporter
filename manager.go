package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

const (
	// defaultMaxBatchSize is the default maximum number of targets per fping call.
	defaultMaxBatchSize = 100
	// maxConcurrentBatches caps concurrent fping subprocesses per probe cycle.
	maxConcurrentBatches   = 8
	defaultMinWait         = 10
	startDelayMilliseconds = 1000
)

// ProbeParams holds the fping invocation parameters shared across a probe batch.
type ProbeParams struct {
	period  time.Duration
	count   uint
	minWait uint
}

// defaultMinWaitForPeriod shortens the inter-packet interval for short scrape
// periods so multi-target bursts still fit within the cycle budget.
func defaultMinWaitForPeriod(period time.Duration) uint {
	if period < 15*time.Second {
		return 1
	}
	return defaultMinWait
}

// ProbeManagerConfig configures a ProbeManager.
type ProbeManagerConfig struct {
	Period       time.Duration
	Count        uint
	MaxBatchSize int
	InitialDelay time.Duration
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
	targets map[string]*Target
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
	if cfg.MaxBatchSize <= 0 {
		cfg.MaxBatchSize = defaultMaxBatchSize
	}
	if cfg.InitialDelay == 0 {
		cfg.InitialDelay = startDelayMilliseconds * time.Millisecond
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &ProbeManager{
		cfg: cfg,
		params: ProbeParams{
			period:  cfg.Period,
			count:   cfg.Count,
			minWait: defaultMinWaitForPeriod(cfg.Period),
		},
		prober:  prober,
		logger:  logger,
		ctx:     ctx,
		cancel:  cancel,
		targets: make(map[string]*Target),
	}
}

// Target returns the Target for host, creating it on demand and lazily starting
// the background probe loop on the first target registration.
func (m *ProbeManager) Target(host string) *Target {
	m.mu.RLock()
	started := m.started
	t, ok := m.targets[host]
	m.mu.RUnlock()
	if started && ok {
		return t
	}

	m.mu.Lock()
	t, ok = m.targets[host]
	if !ok {
		t = NewTarget(host, m.logger)
		m.targets[host] = t
	}
	// Check m.closed and call wg.Add under m.mu before Close can reach wg.Wait.
	if !m.started && !m.closed {
		m.started = true
		m.logger.Info("starting probe manager",
			"period", m.params.period,
			"count", m.params.count,
			"min_wait_ms", m.params.minWait,
			"max_batch_size", m.cfg.MaxBatchSize,
			"effective_batch_size", m.effectiveBatchSize(),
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

// snapshotTargets copies the current target list under a read lock so probing
// never races with concurrent /probe target registrations.
func (m *ProbeManager) snapshotTargets() []*Target {
	m.mu.RLock()
	defer m.mu.RUnlock()

	targets := make([]*Target, 0, len(m.targets))
	for _, t := range m.targets {
		targets = append(targets, t)
	}
	return targets
}

// --- Cycle Execution & Bounded Batching ---

// maxSafeBatchSize returns the maximum hosts a single fping process can probe
// without N * minWait (-i) stretching the per-host ping interval (-p).
func maxSafeBatchSize(params ProbeParams) int {
	if params.count == 0 || params.minWait == 0 {
		return 1
	}
	packetIntervalMs := params.period.Milliseconds() / 2 / int64(params.count)
	return max(1, int(packetIntervalMs/int64(params.minWait)))
}

// effectiveBatchSize returns MaxBatchSize clamped to maxSafeBatchSize.
func (m *ProbeManager) effectiveBatchSize() int {
	return min(m.cfg.MaxBatchSize, maxSafeBatchSize(m.params))
}

// acquireBatchSlot acquires one concurrency token from sem unless ctx is
// already done or canceled while waiting.
func acquireBatchSlot(ctx context.Context, sem chan struct{}) bool {
	select {
	case <-ctx.Done():
		return false
	case sem <- struct{}{}:
		// Re-check ctx.Err() because select chooses pseudo-randomly if a slot
		// frees concurrently with ctx cancellation.
		if ctx.Err() != nil {
			<-sem
			return false
		}
		return true
	}
}

// runCycle snapshots registered targets and probes them in bounded batches.
func (m *ProbeManager) runCycle(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	targets := m.snapshotTargets()
	if len(targets) == 0 {
		return
	}

	// Share one cycle-wide deadline (90% of period) across all batches so
	// batches queued behind the concurrency semaphore can never stretch a cycle
	// past the next tick.
	cycleTimeout := 9 * m.params.period / 10
	cycleCtx, cancel := context.WithTimeout(ctx, cycleTimeout)
	defer cancel()

	batchSize := m.effectiveBatchSize()
	if numBatches := (len(targets) + batchSize - 1) / batchSize; numBatches > maxConcurrentBatches {
		m.logger.Warn("probe batches exceed concurrency limit; extra batches will queue within cycle",
			"targets", len(targets),
			"batches", numBatches,
			"max_concurrent_batches", maxConcurrentBatches,
			"effective_batch_size", batchSize,
		)
	}

	sem := make(chan struct{}, maxConcurrentBatches)
	var wg sync.WaitGroup
	for batch := range slices.Chunk(targets, batchSize) {
		if !acquireBatchSlot(cycleCtx, sem) {
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			m.runBatch(cycleCtx, batch)
		})
	}
	wg.Wait()
}

// runBatch probes batch under ctx (the 90%-of-period cycle deadline) and
// records parsed measurements, suppressing errors if the manager is closing.
func (m *ProbeManager) runBatch(ctx context.Context, batch []*Target) {
	hosts := make([]string, len(batch))
	for i, t := range batch {
		hosts[i] = t.host
	}

	m.logger.Debug("starting probe batch", "targets", len(hosts))
	out, err := m.prober.Probe(ctx, m.params, hosts)
	// Never log spurious errors when shutting down cleanly.
	if m.ctx.Err() != nil {
		return
	}
	if err != nil {
		m.logger.Error("probe batch failed", "targets", len(hosts), "err", err)
		return
	}

	m.applyOutput(out)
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

func (m *ProbeManager) applyOutput(parsed fpingOutput) {
	for _, diag := range parsed.diagnostics {
		m.logger.Warn("fping diagnostic", "line", diag)
	}

	for host, measurements := range parsed.hosts {
		m.mu.RLock()
		t, ok := m.targets[host]
		m.mu.RUnlock()
		if !ok {
			m.logger.Warn("fping result for unknown target", "host", host)
			continue
		}
		t.AddMeasurements(measurements)
	}
}
