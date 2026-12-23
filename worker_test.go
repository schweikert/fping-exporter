package main

import (
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNormalizeWorkerSpec(t *testing.T) {
	origCount := opts.Count
	opts.Count = 20
	t.Cleanup(func() { opts.Count = origCount })

	slow := normalizeWorkerSpec(WorkerSpec{period: 60 * time.Second})
	if slow.count != 20 || slow.minWait != defaultMinWait {
		t.Errorf("60s spec = %+v, want count=20 minWait=%d", slow, defaultMinWait)
	}

	fast := normalizeWorkerSpec(WorkerSpec{period: 10 * time.Second})
	if fast.count != 20 || fast.minWait != 1 {
		t.Errorf("10s spec = %+v, want count=20 minWait=1", fast)
	}
}

func TestWorkerConcurrentTargetRegistrationAndResults(t *testing.T) {
	origLogger := slog.Default()
	slog.SetDefault(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	w := &Worker{
		spec:    WorkerSpec{period: 60 * time.Second, count: 3, minWait: 10},
		targets: make(map[TargetSpec]*Target),
	}

	var wg sync.WaitGroup
	// Concurrent target registration (simulating /probe scrapes).
	for g := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range 50 {
				host := fmt.Sprintf("host-%d-%d.example", id, i)
				w.GetWorkerTarget(TargetSpec{host: host})
			}
		}(g)
	}

	// Concurrent snapshotting and result updates (simulating cycleRun + addResults).
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 50 {
				snap := w.snapshotTargets()
				var b strings.Builder
				for _, tgt := range snap {
					fmt.Fprintf(&b, "%s : 1.0 2.0 3.0\n", tgt.spec.host)
				}
				w.addResults(b.String())
			}
		}()
	}

	wg.Wait()

	if got := len(w.snapshotTargets()); got != 200 {
		t.Fatalf("snapshotTargets() len = %d, want 200", got)
	}
}
