package main

import (
	"log/slog"
	"sync"
	"time"
)

// TargetSpec identifies a single host probed by a Worker.
type TargetSpec struct {
	host string
}

// TargetMapConfig configures workers managed by a TargetMap.
type TargetMapConfig struct {
	Period       time.Duration
	Count        uint
	InitialDelay time.Duration
}

// TargetMap maps a WorkerSpec+TargetSpec to a Worker and Target.
type TargetMap struct {
	cfg     TargetMapConfig
	prober  Prober
	logger  *slog.Logger
	mu      sync.RWMutex
	workers map[WorkerSpec]*Worker
}

// NewTargetMap creates a TargetMap backed by prober with no global state.
func NewTargetMap(cfg TargetMapConfig, prober Prober, logger *slog.Logger) *TargetMap {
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
	return &TargetMap{
		cfg:     cfg,
		prober:  prober,
		logger:  logger,
		workers: make(map[WorkerSpec]*Worker),
	}
}

// GetTarget returns the Target for (ws, ts), creating the owning Worker and
// Target on demand. ws is normalized before map lookup so the map key always
// matches the Worker's resolved spec.
func (tm *TargetMap) GetTarget(ws WorkerSpec, ts TargetSpec) *Target {
	ws = normalizeWorkerSpec(ws, tm.cfg.Count)

	// Fast path: most scrapes hit an already-registered worker.
	tm.mu.RLock()
	w, ok := tm.workers[ws]
	tm.mu.RUnlock()

	if !ok {
		tm.mu.Lock()
		w, ok = tm.workers[ws]
		if !ok {
			w = NewWorker(ws, tm.cfg.InitialDelay, tm.prober, tm.logger)
			tm.workers[ws] = w
		}
		tm.mu.Unlock()
	}

	return w.GetWorkerTarget(ts)
}
