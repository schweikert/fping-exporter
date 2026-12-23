package main

import (
	"sync"
)

// TargetSpec identifies a single host probed by a Worker.
type TargetSpec struct {
	host string
}

// TargetMap maps a WorkerSpec+TargetSpec to a Worker and Target.
type TargetMap struct {
	mu      sync.RWMutex
	workers map[WorkerSpec]*Worker
}

var tm = TargetMap{
	workers: make(map[WorkerSpec]*Worker),
}

// GetTarget returns the Target for (ws, ts), creating the owning Worker and
// Target on demand. ws is normalized before map lookup so the map key always
// matches the Worker's resolved spec.
func GetTarget(ws WorkerSpec, ts TargetSpec) *Target {
	ws = normalizeWorkerSpec(ws)

	// Fast path: most scrapes hit an already-registered worker.
	tm.mu.RLock()
	w, ok := tm.workers[ws]
	tm.mu.RUnlock()

	if !ok {
		tm.mu.Lock()
		w, ok = tm.workers[ws]
		if !ok {
			w = NewWorker(ws)
			tm.workers[ws] = w
		}
		tm.mu.Unlock()
	}

	return w.GetWorkerTarget(ts)
}
