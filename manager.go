package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"sync"
	"time"
)

const (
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
	InitialDelay time.Duration
}

// ProbeManager owns registered targets and probes them periodically in
// homogeneous fping batches.
type ProbeManager struct {
	cfg    ProbeManagerConfig
	params ProbeParams
	prober Prober
	logger *slog.Logger

	mu      sync.RWMutex
	started bool
	targets map[string]*Target
}

// NewProbeManager creates a ProbeManager backed by prober with no global state.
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
	if cfg.InitialDelay == 0 {
		cfg.InitialDelay = startDelayMilliseconds * time.Millisecond
	}
	return &ProbeManager{
		cfg: cfg,
		params: ProbeParams{
			period:  cfg.Period,
			count:   cfg.Count,
			minWait: defaultMinWaitForPeriod(cfg.Period),
		},
		prober:  prober,
		logger:  logger,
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
	if !m.started {
		m.started = true
		m.logger.Info("starting probe manager", "period", m.params.period, "count", m.params.count, "min_wait_ms", m.params.minWait)
		// Wait briefly before the first cycle so the initial burst of
		// Prometheus scrapes registers targets together into one batched run.
		go m.cycleRun(m.cfg.InitialDelay)
	}
	m.mu.Unlock()
	return t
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

func (m *ProbeManager) cycleRun(sleepTime time.Duration) {
	time.Sleep(sleepTime)

	// schedule the next run
	go m.cycleRun(m.params.period)

	targets := m.snapshotTargets()
	if len(targets) == 0 {
		return
	}

	hosts := make([]string, len(targets))
	for i, t := range targets {
		hosts[i] = t.host
	}

	ctx, cancel := context.WithTimeout(context.Background(), m.params.period)
	defer cancel()

	m.logger.Debug("starting probe cycle", "targets", len(hosts))
	out, err := m.prober.Probe(ctx, m.params, hosts)
	if err != nil {
		m.logger.Error("probe cycle failed", "err", err)
		return
	}

	m.applyOutput(out)
}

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
