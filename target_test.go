package main

import (
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
	dto "github.com/prometheus/client_model/go"
)

func gatherMetricMap(t *testing.T, g prometheus.Gatherer) map[string]*dto.MetricFamily {
	t.Helper()
	mfs, err := g.Gather()
	if err != nil {
		t.Fatalf("Gather() error: %v", err)
	}
	res := make(map[string]*dto.MetricFamily, len(mfs))
	for _, mf := range mfs {
		res[mf.GetName()] = mf
	}
	return res
}

func mustParseMeasurements(t *testing.T, s string) Measurements {
	t.Helper()
	m, err := ParseMeasurements(s)
	if err != nil {
		t.Fatalf("ParseMeasurements(%q) error: %v", s, err)
	}
	return m
}

func assertZeroLintProblems(t *testing.T, c prometheus.Collector) {
	t.Helper()
	problems, err := testutil.CollectAndLint(c)
	if err != nil {
		t.Fatalf("CollectAndLint() error: %v", err)
	}
	if len(problems) > 0 {
		t.Fatalf("CollectAndLint() reported %d problems: %+v", len(problems), problems)
	}
}

func TestTargetColdStartAndStaticDescribe(t *testing.T) {
	now := time.Unix(1700000000, 0)
	tgt := NewTarget("127.0.0.1", now, slog.New(slog.DiscardHandler))

	// Static Describe must emit all 6 descriptors even before cycle #1 runs.
	descCh := make(chan *prometheus.Desc, 16)
	tgt.Describe(descCh)
	close(descCh)
	if got := len(descCh); got != 6 {
		t.Fatalf("Describe emitted %d descriptors, want 6", got)
	}

	// Cold start must emit zero metric families (avoiding false down alerts).
	mfs, err := tgt.registry.Gather()
	if err != nil {
		t.Fatalf("Gather error: %v", err)
	}
	if len(mfs) != 0 {
		t.Fatalf("cold-start Gather returned %d families, want 0", len(mfs))
	}
	assertZeroLintProblems(t, tgt)
}

func TestTargetCollectAndCompare20Probes(t *testing.T) {
	ts := time.Unix(1700000000, 0)
	tgt := NewTarget("127.0.0.1", ts, slog.New(slog.DiscardHandler))

	m, err := ParseMeasurements("1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20")
	if err != nil {
		t.Fatalf("ParseMeasurements error: %v", err)
	}
	tgt.UpdateSuccess(ts, m)

	const want = `
# HELP fping_last_updated_timestamp_seconds Unix timestamp in seconds of the latest completed probe cycle for this target.
# TYPE fping_last_updated_timestamp_seconds gauge
fping_last_updated_timestamp_seconds 1.7e+09
# HELP fping_loss_ratio Packet loss ratio (0.0 to 1.0) observed in the latest fping probe cycle.
# TYPE fping_loss_ratio gauge
fping_loss_ratio 0
# HELP fping_probe_success Whether the latest fping probe cycle received at least one reply (1 = success, 0 = failure).
# TYPE fping_probe_success gauge
fping_probe_success 1
# HELP fping_probes_lost_total Total number of echo probes lost for this target.
# TYPE fping_probes_lost_total counter
fping_probes_lost_total 0
# HELP fping_probes_sent_total Total number of echo probes sent to this target.
# TYPE fping_probes_sent_total counter
fping_probes_sent_total 20
# HELP fping_rtt_seconds Summary of measured round-trip times in seconds.
# TYPE fping_rtt_seconds summary
fping_rtt_seconds{quantile="0.05"} 0.001
fping_rtt_seconds{quantile="0.1"} 0.002
fping_rtt_seconds{quantile="0.15"} 0.003
fping_rtt_seconds{quantile="0.2"} 0.004
fping_rtt_seconds{quantile="0.25"} 0.005
fping_rtt_seconds{quantile="0.3"} 0.006
fping_rtt_seconds{quantile="0.35"} 0.007
fping_rtt_seconds{quantile="0.4"} 0.008
fping_rtt_seconds{quantile="0.45"} 0.009
fping_rtt_seconds{quantile="0.5"} 0.01
fping_rtt_seconds{quantile="0.55"} 0.011
fping_rtt_seconds{quantile="0.6"} 0.012
fping_rtt_seconds{quantile="0.65"} 0.013
fping_rtt_seconds{quantile="0.7"} 0.014
fping_rtt_seconds{quantile="0.75"} 0.015
fping_rtt_seconds{quantile="0.8"} 0.016
fping_rtt_seconds{quantile="0.85"} 0.017
fping_rtt_seconds{quantile="0.9"} 0.018
fping_rtt_seconds{quantile="0.95"} 0.019
fping_rtt_seconds{quantile="1"} 0.02
fping_rtt_seconds_sum 0.21
fping_rtt_seconds_count 20
`
	if err := testutil.CollectAndCompare(tgt, strings.NewReader(want)); err != nil {
		t.Fatalf("CollectAndCompare mismatch:\n%v", err)
	}
	assertZeroLintProblems(t, tgt)
}

func TestTargetOpenMetricsAndTextFormatNegotiation(t *testing.T) {
	ts := time.Unix(1700000000, 0)
	tgt := NewTarget("127.0.0.1", ts, slog.New(slog.DiscardHandler))
	m := mustParseMeasurements(t, "1 2 3 4 5 6 7 8 9 10 11 12 13 14 15 16 17 18 19 20")
	tgt.UpdateSuccess(ts, m)

	commonLabels := []string{
		`quantile="0.05"`, `quantile="0.1"`, `quantile="0.15"`, `quantile="0.2"`, `quantile="0.25"`,
		`quantile="0.3"`, `quantile="0.35"`, `quantile="0.4"`, `quantile="0.45"`, `quantile="0.5"`,
		`quantile="0.55"`, `quantile="0.6"`, `quantile="0.65"`, `quantile="0.7"`, `quantile="0.75"`,
		`quantile="0.8"`, `quantile="0.85"`, `quantile="0.9"`, `quantile="0.95"`,
	}

	for _, tc := range []struct {
		name            string
		accept          string
		wantContentType string
		wantTopQuantile string
		wantEOF         bool
	}{
		{
			name:            "Prometheus 0.0.4",
			accept:          "text/plain; version=0.0.4",
			wantContentType: "text/plain",
			wantTopQuantile: `quantile="1"`,
			wantEOF:         false,
		},
		{
			name:            "OpenMetrics 1.0.0",
			accept:          "application/openmetrics-text; version=1.0.0; charset=utf-8",
			wantContentType: "application/openmetrics-text",
			wantTopQuantile: `quantile="1.0"`,
			wantEOF:         true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/probe?target=127.0.0.1", nil)
			req.Header.Set("Accept", tc.accept)
			rec := httptest.NewRecorder()
			tgt.Handler().ServeHTTP(rec, req)

			if rec.Code != http.StatusOK {
				t.Fatalf("status = %d, want 200", rec.Code)
			}
			ct := rec.Header().Get("Content-Type")
			if !strings.Contains(ct, tc.wantContentType) {
				t.Errorf("Content-Type = %q, want substring %q", ct, tc.wantContentType)
			}
			body := rec.Body.String()
			if gotEOF := strings.HasSuffix(body, "# EOF\n"); gotEOF != tc.wantEOF {
				t.Errorf("trailing # EOF = %v, want %v:\n%s", gotEOF, tc.wantEOF, body)
			}
			for _, lbl := range append(commonLabels, tc.wantTopQuantile) {
				if !strings.Contains(body, lbl) {
					t.Errorf("exposition missing %s", lbl)
				}
			}
			if strings.Contains(body, "0.15000000000000002") {
				t.Errorf("exposition contains IEEE-754 float drift label:\n%s", body)
			}
		})
	}
}

func TestTargetLossAndStaleMetricClearing(t *testing.T) {
	t0 := time.Unix(1700000000, 250_000_000)
	tgt := NewTarget("127.0.0.1", t0, slog.New(slog.DiscardHandler))

	// 1. Partial loss (1 of 4 lost): median stays anchored to received RTTs, no NaN.
	mPartial := mustParseMeasurements(t, "30 - 10 20")
	tgt.UpdateSuccess(t0, mPartial)
	assertZeroLintProblems(t, tgt)

	mfs := gatherMetricMap(t, tgt.registry)
	if got := mfs["fping_probe_success"].GetMetric()[0].GetGauge().GetValue(); got != 1 {
		t.Errorf("partial loss fping_probe_success = %v, want 1", got)
	}
	if got := mfs["fping_loss_ratio"].GetMetric()[0].GetGauge().GetValue(); !almostEqual(got, 0.25, 1e-12) {
		t.Errorf("partial loss fping_loss_ratio = %v, want 0.25", got)
	}
	if got := mfs["fping_last_updated_timestamp_seconds"].GetMetric()[0].GetGauge().GetValue(); !almostEqual(got, 1700000000.25, 1e-6) {
		t.Errorf("partial loss last_updated = %v, want 1700000000.25", got)
	}
	if got := mfs["fping_probes_sent_total"].GetMetric()[0].GetCounter().GetValue(); got != 4 {
		t.Errorf("partial loss sent_total = %v, want 4", got)
	}
	if got := mfs["fping_probes_lost_total"].GetMetric()[0].GetCounter().GetValue(); got != 1 {
		t.Errorf("partial loss lost_total = %v, want 1", got)
	}
	summary := mfs["fping_rtt_seconds"].GetMetric()[0].GetSummary()
	if !almostEqual(summary.GetSampleSum(), 0.060, 1e-12) {
		t.Errorf("partial loss rtt_seconds_sum = %v, want 0.060", summary.GetSampleSum())
	}
	if len(summary.GetQuantile()) != 20 {
		t.Fatalf("partial loss quantile count = %d, want 20", len(summary.GetQuantile()))
	}
	for _, q := range summary.GetQuantile() {
		if math.IsNaN(q.GetValue()) {
			t.Errorf("quantile %g is NaN, must never emit NaN", q.GetQuantile())
		}
		if q.GetQuantile() == 0.5 && !almostEqual(q.GetValue(), 0.020, 1e-12) {
			t.Errorf("partial loss quantile 0.5 = %g, want 0.020", q.GetValue())
		}
	}

	// 2. Count != 20 (10 received probes): still emits all 20 quantiles, p5==min, p100==max.
	m10 := mustParseMeasurements(t, "10 20 30 40 50 60 70 80 90 100")
	t1 := t0.Add(time.Minute)
	tgt.UpdateSuccess(t1, m10)
	assertZeroLintProblems(t, tgt)
	mfs = gatherMetricMap(t, tgt.registry)
	summary = mfs["fping_rtt_seconds"].GetMetric()[0].GetSummary()
	if len(summary.GetQuantile()) != 20 {
		t.Fatalf("count=10 quantile count = %d, want 20", len(summary.GetQuantile()))
	}
	if got := summary.GetQuantile()[0].GetValue(); !almostEqual(got, 0.010, 1e-12) {
		t.Errorf("count=10 q0.05 = %g, want 0.010", got)
	}
	if got := summary.GetQuantile()[19].GetValue(); !almostEqual(got, 0.100, 1e-12) {
		t.Errorf("count=10 q1 = %g, want 0.100", got)
	}
	if !almostEqual(summary.GetSampleSum(), 0.610, 1e-12) {
		t.Errorf("count=10 cumulative rtt_seconds_sum = %v, want 0.610", summary.GetSampleSum())
	}

	// 3. 100% packet loss: probe_success=0, loss_ratio=1, quantiles omitted, counters cumulative.
	mAllLost := mustParseMeasurements(t, "- - - -")
	t2 := t0.Add(2 * time.Minute)
	tgt.UpdateSuccess(t2, mAllLost)
	assertZeroLintProblems(t, tgt)

	mfs = gatherMetricMap(t, tgt.registry)
	if got := mfs["fping_probe_success"].GetMetric()[0].GetGauge().GetValue(); got != 0 {
		t.Errorf("100%% loss probe_success = %v, want 0", got)
	}
	if got := mfs["fping_loss_ratio"].GetMetric()[0].GetGauge().GetValue(); got != 1 {
		t.Errorf("100%% loss loss_ratio = %v, want 1", got)
	}
	if got := mfs["fping_probes_lost_total"].GetMetric()[0].GetCounter().GetValue(); got != 5 {
		t.Errorf("100%% loss lost_total = %v, want 5 (1+0+4)", got)
	}
	summary = mfs["fping_rtt_seconds"].GetMetric()[0].GetSummary()
	if len(summary.GetQuantile()) != 0 {
		t.Errorf("100%% loss quantiles = %d, want 0", len(summary.GetQuantile()))
	}
	if got := summary.GetSampleCount(); got != 13 {
		t.Errorf("cumulative received count = %d, want 13 (3+10+0)", got)
	}
	if !almostEqual(summary.GetSampleSum(), 0.610, 1e-12) {
		t.Errorf("100%% loss rtt_seconds_sum = %v, want 0.610", summary.GetSampleSum())
	}

	// 4. Recovery after 100% loss: probe_success=1, loss_ratio=0, quantiles return, counters accumulate.
	t3 := t0.Add(3 * time.Minute)
	tgt.UpdateSuccess(t3, m10)
	assertZeroLintProblems(t, tgt)
	mfs = gatherMetricMap(t, tgt.registry)
	if got := mfs["fping_probe_success"].GetMetric()[0].GetGauge().GetValue(); got != 1 {
		t.Errorf("recovery probe_success = %v, want 1", got)
	}
	if got := mfs["fping_loss_ratio"].GetMetric()[0].GetGauge().GetValue(); got != 0 {
		t.Errorf("recovery loss_ratio = %v, want 0", got)
	}
	summary = mfs["fping_rtt_seconds"].GetMetric()[0].GetSummary()
	if len(summary.GetQuantile()) != 20 {
		t.Errorf("recovery quantiles = %d, want 20", len(summary.GetQuantile()))
	}
	if !almostEqual(summary.GetSampleSum(), 1.160, 1e-12) {
		t.Errorf("recovery rtt_seconds_sum = %v, want 1.160", summary.GetSampleSum())
	}

	// 5. UpdateFailure (DNS / runner error): clears quantiles AND omits fping_loss_ratio, preserves counters.
	t4 := t0.Add(4 * time.Minute)
	tgt.UpdateFailure(t4)
	assertZeroLintProblems(t, tgt)

	mfs = gatherMetricMap(t, tgt.registry)
	if got := mfs["fping_probe_success"].GetMetric()[0].GetGauge().GetValue(); got != 0 {
		t.Errorf("UpdateFailure probe_success = %v, want 0", got)
	}
	if got := mfs["fping_last_updated_timestamp_seconds"].GetMetric()[0].GetGauge().GetValue(); !almostEqual(got, 1700000240.25, 1e-6) {
		t.Errorf("UpdateFailure last_updated = %v, want 1700000240.25", got)
	}
	if _, exists := mfs["fping_loss_ratio"]; exists {
		t.Error("UpdateFailure must omit fping_loss_ratio")
	}
	summary = mfs["fping_rtt_seconds"].GetMetric()[0].GetSummary()
	if len(summary.GetQuantile()) != 0 {
		t.Errorf("UpdateFailure must clear stale quantiles, got %d", len(summary.GetQuantile()))
	}
	if got := mfs["fping_probes_sent_total"].GetMetric()[0].GetCounter().GetValue(); got != 28 {
		t.Errorf("UpdateFailure sent_total = %v, want 28 (4+10+4+10)", got)
	}
	if got := mfs["fping_probes_lost_total"].GetMetric()[0].GetCounter().GetValue(); got != 5 {
		t.Errorf("UpdateFailure lost_total = %v, want 5", got)
	}
	if got := summary.GetSampleCount(); got != 23 {
		t.Errorf("UpdateFailure rtt_seconds_count = %d, want 23 (3+10+0+10)", got)
	}
	if !almostEqual(summary.GetSampleSum(), 1.160, 1e-12) {
		t.Errorf("UpdateFailure rtt_seconds_sum = %v, want 1.160", summary.GetSampleSum())
	}

	// 6. Recovery after UpdateFailure: quantiles and loss_ratio return, counters continue monotonically.
	t5 := t0.Add(5 * time.Minute)
	tgt.UpdateSuccess(t5, mPartial)
	assertZeroLintProblems(t, tgt)

	mfs = gatherMetricMap(t, tgt.registry)
	if got := mfs["fping_probe_success"].GetMetric()[0].GetGauge().GetValue(); got != 1 {
		t.Errorf("post-failure recovery probe_success = %v, want 1", got)
	}
	if got := mfs["fping_loss_ratio"].GetMetric()[0].GetGauge().GetValue(); !almostEqual(got, 0.25, 1e-12) {
		t.Errorf("post-failure recovery loss_ratio = %v, want 0.25", got)
	}
	if got := mfs["fping_probes_sent_total"].GetMetric()[0].GetCounter().GetValue(); got != 32 {
		t.Errorf("post-failure recovery sent_total = %v, want 32", got)
	}
	if got := mfs["fping_probes_lost_total"].GetMetric()[0].GetCounter().GetValue(); got != 6 {
		t.Errorf("post-failure recovery lost_total = %v, want 6", got)
	}
	summary = mfs["fping_rtt_seconds"].GetMetric()[0].GetSummary()
	if len(summary.GetQuantile()) != 20 {
		t.Errorf("post-failure recovery quantiles = %d, want 20", len(summary.GetQuantile()))
	}
	if got := summary.GetSampleCount(); got != 26 {
		t.Errorf("post-failure recovery rtt_seconds_count = %d, want 26", got)
	}
	if !almostEqual(summary.GetSampleSum(), 1.220, 1e-12) {
		t.Errorf("post-failure recovery rtt_seconds_sum = %v, want 1.220", summary.GetSampleSum())
	}
}

func TestTargetEdgeStatesAndOutOfOrderUpdates(t *testing.T) {
	t0 := time.Unix(1700000000, 0)

	t.Run("cold start UpdateFailure", func(t *testing.T) {
		tgt := NewTarget("nxdomain.invalid", t0, slog.New(slog.DiscardHandler))
		tgt.UpdateFailure(t0)
		assertZeroLintProblems(t, tgt)

		mfs := gatherMetricMap(t, tgt.registry)
		if got := mfs["fping_probe_success"].GetMetric()[0].GetGauge().GetValue(); got != 0 {
			t.Errorf("cold-start UpdateFailure probe_success = %v, want 0", got)
		}
		if _, exists := mfs["fping_loss_ratio"]; exists {
			t.Error("cold-start UpdateFailure must omit fping_loss_ratio")
		}
		if got := mfs["fping_probes_sent_total"].GetMetric()[0].GetCounter().GetValue(); got != 0 {
			t.Errorf("cold-start UpdateFailure sent_total = %v, want 0", got)
		}
		if got := mfs["fping_probes_lost_total"].GetMetric()[0].GetCounter().GetValue(); got != 0 {
			t.Errorf("cold-start UpdateFailure lost_total = %v, want 0", got)
		}
		summary := mfs["fping_rtt_seconds"].GetMetric()[0].GetSummary()
		if len(summary.GetQuantile()) != 0 || summary.GetSampleCount() != 0 || summary.GetSampleSum() != 0 {
			t.Errorf("cold-start UpdateFailure summary = (q=%d, count=%d, sum=%v), want all zero",
				len(summary.GetQuantile()), summary.GetSampleCount(), summary.GetSampleSum())
		}
	})

	t.Run("zero-sent UpdateSuccess omits loss_ratio without NaN", func(t *testing.T) {
		tgt := NewTarget("127.0.0.1", t0, slog.New(slog.DiscardHandler))
		tgt.UpdateSuccess(t0, mustParseMeasurements(t, "10 20"))
		tgt.UpdateSuccess(t0.Add(time.Minute), Measurements{})
		assertZeroLintProblems(t, tgt)

		mfs := gatherMetricMap(t, tgt.registry)
		if got := mfs["fping_probe_success"].GetMetric()[0].GetGauge().GetValue(); got != 0 {
			t.Errorf("zero-sent probe_success = %v, want 0", got)
		}
		if _, exists := mfs["fping_loss_ratio"]; exists {
			t.Error("zero-sent UpdateSuccess must omit fping_loss_ratio")
		}
		summary := mfs["fping_rtt_seconds"].GetMetric()[0].GetSummary()
		if len(summary.GetQuantile()) != 0 {
			t.Errorf("zero-sent quantiles = %d, want 0", len(summary.GetQuantile()))
		}
		if got := mfs["fping_probes_sent_total"].GetMetric()[0].GetCounter().GetValue(); got != 2 {
			t.Errorf("zero-sent preserved sent_total = %v, want 2", got)
		}
		if got := summary.GetSampleCount(); got != 2 {
			t.Errorf("zero-sent preserved rtt_seconds_count = %d, want 2", got)
		}
	})

	t.Run("out-of-order timestamps preserve newer cycle state while accumulating counters", func(t *testing.T) {
		tgt := NewTarget("127.0.0.1", t0, slog.New(slog.DiscardHandler))
		tNew := t0.Add(2 * time.Minute)
		tOld := t0.Add(time.Minute)

		tgt.UpdateSuccess(tNew, mustParseMeasurements(t, "10 20 30"))
		// Older failure must not clobber newer healthy state or regress updatedAt.
		tgt.UpdateFailure(tOld)
		// Older success must accumulate counters without regressing updatedAt or overwriting newer quantiles.
		tgt.UpdateSuccess(tOld, mustParseMeasurements(t, "100 -"))
		assertZeroLintProblems(t, tgt)

		mfs := gatherMetricMap(t, tgt.registry)
		if got := mfs["fping_probe_success"].GetMetric()[0].GetGauge().GetValue(); got != 1 {
			t.Errorf("probe_success = %v, want 1 (newer state preserved)", got)
		}
		if got := mfs["fping_loss_ratio"].GetMetric()[0].GetGauge().GetValue(); got != 0 {
			t.Errorf("loss_ratio = %v, want 0 (newer state preserved)", got)
		}
		if got := mfs["fping_last_updated_timestamp_seconds"].GetMetric()[0].GetGauge().GetValue(); !almostEqual(got, float64(tNew.Unix()), 1e-6) {
			t.Errorf("last_updated = %v, want %v", got, float64(tNew.Unix()))
		}
		if got := mfs["fping_probes_sent_total"].GetMetric()[0].GetCounter().GetValue(); got != 5 {
			t.Errorf("sent_total = %v, want 5 (3+2)", got)
		}
		if got := mfs["fping_probes_lost_total"].GetMetric()[0].GetCounter().GetValue(); got != 1 {
			t.Errorf("lost_total = %v, want 1 (0+1)", got)
		}
		summary := mfs["fping_rtt_seconds"].GetMetric()[0].GetSummary()
		if got := summary.GetSampleCount(); got != 4 {
			t.Errorf("rtt_seconds_count = %d, want 4 (3+1)", got)
		}
		if !almostEqual(summary.GetSampleSum(), 0.160, 1e-12) {
			t.Errorf("rtt_seconds_sum = %v, want 0.160 (0.060+0.100)", summary.GetSampleSum())
		}
		for _, q := range summary.GetQuantile() {
			if q.GetQuantile() == 0.5 && !almostEqual(q.GetValue(), 0.020, 1e-12) {
				t.Errorf("median = %v, want 0.020 (newer quantiles preserved)", q.GetValue())
			}
		}
	})
}

func TestTargetConcurrentCASUpdatesAndScrapes(t *testing.T) {
	now := time.Unix(1700000000, 0)
	tgt := NewTarget("127.0.0.1", now, slog.New(slog.DiscardHandler))
	m := mustParseMeasurements(t, "1.0 2.0 -")

	const writers = 8
	const iters = 100
	var wg sync.WaitGroup

	for w := range writers {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				ts := now.Add(time.Duration(id*iters+i+1) * time.Millisecond)
				if i%10 == 0 {
					tgt.UpdateFailure(ts)
				} else {
					tgt.UpdateSuccess(ts, m)
				}
			}
		}(w)
	}

	acceptHeaders := []string{
		"text/plain; version=0.0.4",
		"application/openmetrics-text; version=1.0.0; charset=utf-8",
	}
	for r := range 4 {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := range iters {
				tgt.Touch(now.Add(time.Duration(id*iters+i+1) * time.Millisecond))
				_ = tgt.LastScraped()
				req := httptest.NewRequest(http.MethodGet, "/probe?target=127.0.0.1", nil)
				req.Header.Set("Accept", acceptHeaders[i%len(acceptHeaders)])
				rec := httptest.NewRecorder()
				tgt.Handler().ServeHTTP(rec, req)
				if rec.Code != http.StatusOK {
					t.Errorf("Handler() status = %d, want 200", rec.Code)
					return
				}
			}
		}(r)
	}

	wg.Wait()

	// Each writer runs 90 UpdateSuccess calls of 3 probes (2 received, 1 lost, 3ms sum).
	wantSent := float64(writers * 90 * 3)
	wantLost := float64(writers * 90 * 1)
	wantReceived := uint64(writers * 90 * 2)
	wantSum := float64(writers*90) * 0.003

	mfs := gatherMetricMap(t, tgt.registry)
	if got := mfs["fping_probes_sent_total"].GetMetric()[0].GetCounter().GetValue(); got != wantSent {
		t.Fatalf("CAS lost updates: sent_total = %v, want %v (diff=%.0f)", got, wantSent, wantSent-got)
	}
	if got := mfs["fping_probes_lost_total"].GetMetric()[0].GetCounter().GetValue(); got != wantLost {
		t.Fatalf("CAS lost updates: lost_total = %v, want %v", got, wantLost)
	}
	summary := mfs["fping_rtt_seconds"].GetMetric()[0].GetSummary()
	if got := summary.GetSampleCount(); got != wantReceived {
		t.Fatalf("CAS lost updates: rtt_seconds_count = %d, want %d", got, wantReceived)
	}
	if got := summary.GetSampleSum(); !almostEqual(got, wantSum, 1e-9) {
		t.Fatalf("CAS lost updates: rtt_seconds_sum = %v, want %v", got, wantSum)
	}
	if !tgt.LastScraped().After(now) {
		t.Errorf("LastScraped() = %v, want after %v", tgt.LastScraped(), now)
	}
}
