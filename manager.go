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

// ProbeManager owns registered targets and probes them periodically in
// homogeneous fping batches.
type ProbeManager struct {
	mu      sync.RWMutex
	started bool
	params  ProbeParams
	prober  Prober
	targets map[string]*Target
}

var pm = &ProbeManager{
	targets: make(map[string]*Target),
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
	if m.targets == nil {
		m.targets = make(map[string]*Target)
	}
	t, ok = m.targets[host]
	if !ok {
		t = NewTarget(host)
		m.targets[host] = t
	}
	if !m.started {
		m.started = true
		period := time.Duration(opts.Period) * time.Second
		m.params = ProbeParams{
			period:  period,
			count:   opts.Count,
			minWait: defaultMinWaitForPeriod(period),
		}
		if m.prober == nil {
			m.prober = &ExecRunner{binaryPath: opts.Fping}
		}
		slog.Info("starting probe manager", "period", m.params.period, "count", m.params.count, "min_wait_ms", m.params.minWait)
		// Wait briefly before the first cycle so the initial burst of
		// Prometheus scrapes registers targets together into one batched run.
		go m.cycleRun(startDelayMilliseconds * time.Millisecond)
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

	slog.Debug("starting probe cycle", "targets", len(hosts))
	out, err := m.prober.Probe(ctx, m.params, hosts)
	if err != nil {
		slog.Error("probe cycle failed", "err", err)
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
		slog.Warn("fping diagnostic", "line", diag)
	}

	for host, measurements := range parsed.hosts {
		m.mu.RLock()
		t, ok := m.targets[host]
		m.mu.RUnlock()
		if !ok {
			slog.Warn("fping result for unknown target", "host", host)
			continue
		}
		t.AddMeasurements(measurements)
	}
}
