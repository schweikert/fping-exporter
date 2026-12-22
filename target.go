package main

import (
	"fmt"
	"log/slog"
	"math"
	"sync"

	"github.com/prometheus/client_golang/prometheus"
)

// Target holds the latest probe state and per-target Prometheus registry for a
// single monitored host.
type Target struct {
	mu           sync.RWMutex
	spec         TargetSpec
	registry     *prometheus.Registry
	measurements *Measurements
}

func NewTarget(ts TargetSpec, logger *slog.Logger) *Target {
	if logger == nil {
		logger = slog.Default()
	}
	t := Target{
		spec:     ts,
		registry: prometheus.NewRegistry(),
	}

	logger.Info("registered new target", "host", ts.host)

	t.registry.MustRegister(&t)

	return &t
}

var (
	fpingSentCountDesc = prometheus.NewDesc(
		"fping_sent_count",
		"Number of sent probes",
		nil, nil,
	)

	fpingLostCountDesc = prometheus.NewDesc(
		"fping_lost_count",
		"Number of lost probes",
		nil, nil,
	)

	fpingRTTSumDesc = prometheus.NewDesc(
		"fping_rtt_sum",
		"Sum of measured latencies",
		nil, nil,
	)

	fpingRTTCountDesc = prometheus.NewDesc(
		"fping_rtt_count",
		"Number of measured latencies (successful probes)",
		nil, nil,
	)

	fpingRTTDesc = prometheus.NewDesc(
		"fping_rtt",
		"Summary of measured latencies",
		[]string{"quantile"}, nil,
	)
)

func (t *Target) AddMeasurements(m Measurements) {
	t.mu.Lock()
	t.measurements = &m
	t.mu.Unlock()
}

func (t *Target) Collect(ch chan<- prometheus.Metric) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	if t.measurements == nil {
		return
	}

	// fping_sent_count
	ch <- prometheus.MustNewConstMetric(
		fpingSentCountDesc,
		prometheus.GaugeValue,
		float64(t.measurements.SentCount()),
	)

	// fping_lost_count
	ch <- prometheus.MustNewConstMetric(
		fpingLostCountDesc,
		prometheus.GaugeValue,
		float64(t.measurements.LostCount()),
	)

	// sum
	ch <- prometheus.MustNewConstMetric(
		fpingRTTSumDesc,
		prometheus.GaugeValue,
		t.measurements.RTTSum(),
	)

	// count
	ch <- prometheus.MustNewConstMetric(
		fpingRTTCountDesc,
		prometheus.GaugeValue,
		float64(t.measurements.RTTCount()),
	)

	sent := t.measurements.SentCount()
	count := float64(sent)
	for i := 0; i < sent; i++ {
		quantile := fmt.Sprintf("%.3f", (float64(i)+1.0)/count)
		if i >= len(t.measurements.rtts) {
			ch <- prometheus.MustNewConstMetric(
				fpingRTTDesc,
				prometheus.GaugeValue,
				math.NaN(),
				quantile,
			)
		} else {
			ch <- prometheus.MustNewConstMetric(
				fpingRTTDesc,
				prometheus.GaugeValue,
				t.measurements.rtts[i],
				quantile,
			)
		}
	}
}

func (t *Target) Describe(ch chan<- *prometheus.Desc) {
	prometheus.DescribeByCollect(t, ch)
}
