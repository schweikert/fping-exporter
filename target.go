package main

import (
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// summaryQuantiles lists the 20 fixed quantile ranks (0.05..1) as exact
// decimal literals (never `float64(i)*0.05`, which yields IEEE-754 artifacts
// such as 0.15000000000000002 when expfmt formats quantile labels with 'g').
var summaryQuantiles = [20]float64{
	0.05, 0.1, 0.15, 0.2, 0.25,
	0.3, 0.35, 0.4, 0.45, 0.5,
	0.55, 0.6, 0.65, 0.7, 0.75,
	0.8, 0.85, 0.9, 0.95, 1,
}

var (
	fpingProbeSuccessDesc = prometheus.NewDesc(
		"fping_probe_success",
		"Whether the latest fping probe cycle received at least one reply (1 = success, 0 = failure).",
		nil, nil,
	)

	fpingLastUpdatedDesc = prometheus.NewDesc(
		"fping_last_updated_timestamp_seconds",
		"Unix timestamp in seconds of the latest completed probe cycle for this target.",
		nil, nil,
	)

	fpingLossRatioDesc = prometheus.NewDesc(
		"fping_loss_ratio",
		"Packet loss ratio (0.0 to 1.0) observed in the latest fping probe cycle.",
		nil, nil,
	)

	fpingProbesSentDesc = prometheus.NewDesc(
		"fping_probes_sent_total",
		"Total number of echo probes sent to this target.",
		nil, nil,
	)

	fpingProbesLostDesc = prometheus.NewDesc(
		"fping_probes_lost_total",
		"Total number of echo probes lost for this target.",
		nil, nil,
	)

	// MustNewConstSummary adds the "quantile" label automatically, so
	// variableLabels must be nil here.
	fpingRTTDesc = prometheus.NewDesc(
		"fping_rtt_seconds",
		"Summary of measured round-trip times in seconds.",
		nil, nil,
	)
)

// targetSnapshot is an immutable point-in-time view of a Target's latest cycle
// and cumulative counters, swapped atomically via CAS so Collect is lock-free.
type targetSnapshot struct {
	updatedAt       time.Time
	probeSuccess    bool
	hasMeasurements bool
	lossRatio       float64
	quantiles       map[float64]float64 // nil on 100% packet loss or UpdateFailure
	sentTotal       uint64
	lostTotal       uint64
	receivedTotal   uint64
	rttSumTotal     float64
}

// Target holds the lock-free probe state, per-target Prometheus registry, and
// cached OpenMetrics HTTP handler for a single monitored host.
type Target struct {
	host            string
	registry        *prometheus.Registry
	handler         http.Handler
	snapshot        atomic.Pointer[targetSnapshot]
	lastScrapedNano atomic.Int64
}

// NewTarget creates a Target registered on its own Prometheus registry with a
// pre-built OpenMetrics-capable HTTP handler.
func NewTarget(host string, now time.Time, logger *slog.Logger) *Target {
	if logger == nil {
		logger = slog.Default()
	}
	reg := prometheus.NewRegistry()
	t := &Target{
		host:     host,
		registry: reg,
		handler:  promhttp.HandlerFor(reg, promhttp.HandlerOpts{EnableOpenMetrics: true}),
	}
	t.lastScrapedNano.Store(now.UnixNano())
	reg.MustRegister(t)

	logger.Info("registered new target", "host", host)
	return t
}

// Handler returns the cached per-target Prometheus/OpenMetrics HTTP handler.
func (t *Target) Handler() http.Handler {
	return t.handler
}

// Touch records the timestamp of the most recent scrape for idle TTL tracking.
func (t *Target) Touch(now time.Time) {
	ns := now.UnixNano()
	for {
		prev := t.lastScrapedNano.Load()
		if ns <= prev || t.lastScrapedNano.CompareAndSwap(prev, ns) {
			return
		}
	}
}

// LastScraped returns the timestamp of the most recent scrape for this target.
func (t *Target) LastScraped() time.Time {
	return time.Unix(0, t.lastScrapedNano.Load())
}

// UpdateSuccess records a completed fping cycle for this target. Cumulative
// counters advance monotonically via a lock-free CAS loop; quantiles are
// precomputed once over received RTTs (or left nil on 100% loss to avoid NaN).
func (t *Target) UpdateSuccess(now time.Time, m Measurements) {
	var quantiles map[float64]float64
	if m.RTTCount() > 0 {
		quantiles = make(map[float64]float64, len(summaryQuantiles))
		for _, q := range summaryQuantiles {
			if v, ok := m.Quantile(q); ok {
				quantiles[q] = v
			}
		}
	}

	sent := m.SentCount()
	lost := m.LostCount()
	received := m.RTTCount()
	hasMeasurements := sent > 0
	var lossRatio float64
	if hasMeasurements {
		lossRatio = float64(lost) / float64(sent)
	}
	probeSuccess := received > 0

	// Advance cumulative counters via CAS so concurrent writers never lose updates.
	for {
		prev := t.snapshot.Load()
		next := &targetSnapshot{
			updatedAt:       now,
			probeSuccess:    probeSuccess,
			hasMeasurements: hasMeasurements,
			lossRatio:       lossRatio,
			quantiles:       quantiles,
			sentTotal:       uint64(sent),
			lostTotal:       uint64(lost),
			receivedTotal:   uint64(received),
			rttSumTotal:     m.RTTSum(),
		}
		if prev != nil {
			next.sentTotal += prev.sentTotal
			next.lostTotal += prev.lostTotal
			next.receivedTotal += prev.receivedTotal
			next.rttSumTotal += prev.rttSumTotal
			if now.Before(prev.updatedAt) {
				next.updatedAt = prev.updatedAt
				next.probeSuccess = prev.probeSuccess
				next.hasMeasurements = prev.hasMeasurements
				next.lossRatio = prev.lossRatio
				next.quantiles = prev.quantiles
			}
		}
		if t.snapshot.CompareAndSwap(prev, next) {
			return
		}
	}
}

// UpdateFailure records a cycle in which this target produced no fping output
// (for example DNS NXDOMAIN exit 2 or an fping runner error). It clears stale
// quantiles and omits fping_loss_ratio while preserving monotonic counters and
// setting fping_probe_success to 0.
func (t *Target) UpdateFailure(now time.Time) {
	for {
		prev := t.snapshot.Load()
		if prev != nil && now.Before(prev.updatedAt) {
			return
		}
		next := &targetSnapshot{
			updatedAt:       now,
			probeSuccess:    false,
			hasMeasurements: false,
			quantiles:       nil,
		}
		if prev != nil {
			next.sentTotal = prev.sentTotal
			next.lostTotal = prev.lostTotal
			next.receivedTotal = prev.receivedTotal
			next.rttSumTotal = prev.rttSumTotal
		}
		if t.snapshot.CompareAndSwap(prev, next) {
			return
		}
	}
}

// Describe sends all static metric descriptors without acquiring any locks.
func (t *Target) Describe(ch chan<- *prometheus.Desc) {
	ch <- fpingProbeSuccessDesc
	ch <- fpingLastUpdatedDesc
	ch <- fpingLossRatioDesc
	ch <- fpingProbesSentDesc
	ch <- fpingProbesLostDesc
	ch <- fpingRTTDesc
}

// Collect emits metrics from the latest immutable snapshot with zero locking.
// During cold start (before cycle #1 finishes), Collect emits nothing so
// Prometheus scrapes during initial warmup do not trigger false down alerts.
func (t *Target) Collect(ch chan<- prometheus.Metric) {
	snap := t.snapshot.Load()
	if snap == nil {
		return
	}

	successVal := 0.0
	if snap.probeSuccess {
		successVal = 1.0
	}
	ch <- prometheus.MustNewConstMetric(
		fpingProbeSuccessDesc,
		prometheus.GaugeValue,
		successVal,
	)

	ch <- prometheus.MustNewConstMetric(
		fpingLastUpdatedDesc,
		prometheus.GaugeValue,
		float64(snap.updatedAt.Unix())+float64(snap.updatedAt.Nanosecond())/1e9,
	)

	ch <- prometheus.MustNewConstMetric(
		fpingProbesSentDesc,
		prometheus.CounterValue,
		float64(snap.sentTotal),
	)

	ch <- prometheus.MustNewConstMetric(
		fpingProbesLostDesc,
		prometheus.CounterValue,
		float64(snap.lostTotal),
	)

	ch <- prometheus.MustNewConstSummary(
		fpingRTTDesc,
		snap.receivedTotal,
		snap.rttSumTotal,
		snap.quantiles,
	)

	if snap.hasMeasurements {
		ch <- prometheus.MustNewConstMetric(
			fpingLossRatioDesc,
			prometheus.GaugeValue,
			snap.lossRatio,
		)
	}
}
