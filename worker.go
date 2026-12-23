package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strconv"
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
func normalizeWorkerSpec(spec WorkerSpec) WorkerSpec {
	if spec.count == 0 {
		spec.count = opts.Count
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
	mu      sync.RWMutex
	spec    WorkerSpec
	targets map[TargetSpec]*Target
}

func NewWorker(spec WorkerSpec) *Worker {
	spec = normalizeWorkerSpec(spec)
	slog.Info("starting worker", "period", spec.period, "count", spec.count, "min_wait_ms", spec.minWait)

	w := &Worker{
		spec:    spec,
		targets: make(map[TargetSpec]*Target),
	}

	// TODO: reject if period too small (i.e. < 2 seconds)

	// Wait briefly before the first cycle so the initial burst of Prometheus
	// scrapes registers targets together into one batched fping run.
	go w.cycleRun(startDelayMilliseconds * time.Millisecond)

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
		t = NewTarget(ts)
		w.targets[ts] = t
	}
	return t
}

// snapshotTargets copies the current target list under a read lock so fping
// execution never races with concurrent /probe target registrations.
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

	// Budget 50% of the period across `count` rounds (`period * 500ms / count`)
	// so all rounds plus final probe timeout and DNS lookups finish well before
	// the next scrape.
	fpingArgs := []string{
		"-q", // quiet
		"-p", // period
		fmt.Sprintf("%.0f", w.spec.period.Seconds()*500/float64(w.spec.count)),
		"-C", // count
		strconv.FormatUint(uint64(w.spec.count), 10),
		"-i", // min-wait
		strconv.FormatUint(uint64(w.spec.minWait), 10),
	}
	for _, t := range targets {
		fpingArgs = append(fpingArgs, t.spec.host)
	}

	ctx, cancel := context.WithTimeout(context.Background(), w.spec.period)
	defer cancel()
	slog.Debug("starting fping", "args", fpingArgs)

	cmd := exec.CommandContext(ctx, opts.Fping, fpingArgs...)
	var outbuf, errbuf bytes.Buffer
	cmd.Stdout = &outbuf
	cmd.Stderr = &errbuf
	if err := cmd.Run(); err != nil {
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			slog.Error("failed to run fping", "err", err)
			return
		}
		// fping exits 1 when some hosts are unreachable and 2 when some host
		// addresses could not be resolved; stderr still contains valid results
		// for all other hosts in the batch.
		code := exitErr.ExitCode()
		if code != 1 && code != 2 {
			slog.Error("fping exited with error", "exit_code", code, "stderr", strings.TrimSpace(errbuf.String()))
			return
		}
	}

	w.addResults(errbuf.String())
}

func (w *Worker) addResults(fpingOutput string) {
	scanner := bufio.NewScanner(strings.NewReader(fpingOutput))
	for scanner.Scan() {
		// Split host and results
		text := strings.SplitN(scanner.Text(), " : ", 2)
		if len(text) != 2 {
			slog.Warn("fping diagnostic", "line", scanner.Text())
			continue
		}

		// Find target
		host := TargetSpec{host: strings.TrimSpace(text[0])}
		w.mu.RLock()
		t, ok := w.targets[host]
		w.mu.RUnlock()
		if !ok {
			slog.Warn("fping result for unknown target", "host", host.host)
			continue
		}

		// Parse results
		measurements, err := ParseMeasurements(text[1])
		if err != nil {
			slog.Warn("error parsing fping measurements", "host", host.host, "values", text[1], "err", err)
			continue
		}

		t.AddMeasurements(measurements)
	}
}
