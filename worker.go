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
	//maxTargetsPerFping    = 100
	defaultMinWait         = 10
	startDelayMilliseconds = 1000
)

type WorkerSpec struct {
	period  time.Duration
	count   uint
	minWait uint
}

// normalizeWorkerSpec fills default count and minWait values so the WorkerSpec
// used as a map key in TargetMap is identical to the spec stored on Worker.
func normalizeWorkerSpec(spec WorkerSpec, defaultCount uint) WorkerSpec {
	if spec.count == 0 {
		spec.count = defaultCount
	}
	if spec.minWait == 0 {
		spec.minWait = defaultMinWait
		// Shorten the inter-packet interval for short scrape periods so
		// multi-target bursts still fit within the cycle budget.
		if spec.period < 15*time.Second {
			spec.minWait = 1
		}
	}
	return spec
}

type Worker struct {
	spec    WorkerSpec
	prober  Prober
	logger  *slog.Logger
	mu      sync.RWMutex
	targets map[TargetSpec]*Target
}

func NewWorker(spec WorkerSpec, initialDelay time.Duration, prober Prober, logger *slog.Logger) *Worker {
	if prober == nil {
		panic("exporter: nil prober")
	}
	if logger == nil {
		logger = slog.Default()
	}
	spec = normalizeWorkerSpec(spec, 20)
	logger.Info("starting worker", "period", spec.period, "count", spec.count, "min_wait_ms", spec.minWait)

	w := &Worker{
		spec:    spec,
		prober:  prober,
		logger:  logger,
		targets: make(map[TargetSpec]*Target),
	}

	// Wait briefly before the first cycle so the initial burst of Prometheus
	// scrapes registers targets together into one batched fping run.
	go w.cycleRun(initialDelay)

	return w
}

func (w *Worker) GetWorkerTarget(ts TargetSpec) *Target {
	// TODO: delete unused targets (i.e. if not called for more than 2 periods or so)

	w.mu.RLock()
	t, ok := w.targets[ts]
	w.mu.RUnlock()
	if ok {
		return t
	}

	w.mu.Lock()
	defer w.mu.Unlock()
	t, ok = w.targets[ts]
	if !ok {
		t = NewTarget(ts, w.logger)
		w.targets[ts] = t
	}
	return t
}

// snapshotTargets copies the current target list under a read lock so probing
// never races with concurrent /probe target registrations.
func (w *Worker) snapshotTargets() []*Target {
	w.mu.RLock()
	defer w.mu.RUnlock()

	targets := make([]*Target, 0, len(w.targets))
	for _, t := range w.targets {
		targets = append(targets, t)
	}
	return targets
}

func (w *Worker) cycleRun(sleepTime time.Duration) {
	time.Sleep(sleepTime)

	// TODO: only run fping with at most maxTargetsPerFping
	// -> launch multiple go routines

	// schedule the next run
	go w.cycleRun(w.spec.period)

	targets := w.snapshotTargets()
	if len(targets) == 0 {
		return
	}

	hosts := make([]string, len(targets))
	for i, t := range targets {
		hosts[i] = t.spec.host
	}

	ctx, cancel := context.WithTimeout(context.Background(), w.spec.period)
	defer cancel()

	w.logger.Debug("starting probe cycle", "targets", len(hosts))
	out, err := w.prober.Probe(ctx, w.spec, hosts)
	if err != nil {
		w.logger.Error("probe cycle failed", "err", err)
		return
	}

	w.applyOutput(out)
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

func (w *Worker) applyOutput(parsed fpingOutput) {
	for _, diag := range parsed.diagnostics {
		w.logger.Warn("fping diagnostic", "line", diag)
	}

	for host, measurements := range parsed.hosts {
		w.mu.RLock()
		t, ok := w.targets[TargetSpec{host: host}]
		w.mu.RUnlock()
		if !ok {
			w.logger.Warn("fping result for unknown target", "host", host)
			continue
		}
		t.AddMeasurements(measurements)
	}
}
