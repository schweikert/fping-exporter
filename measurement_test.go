package main

import (
	"math"
	"strconv"
	"strings"
	"testing"
)

func almostEqual(a, b, tol float64) bool {
	return math.Abs(a-b) <= tol
}

func TestParseMeasurements(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		wantErr  bool
		wantSent int
		wantLost int
		wantRTT  int
		wantSum  float64
		wantStr  string
	}{
		{
			name:    "empty string",
			input:   "",
			wantErr: true,
		},
		{
			name:    "whitespace only",
			input:   "   \t  ",
			wantErr: true,
		},
		{
			name:    "non-numeric token",
			input:   "10.0 abc 20.0",
			wantErr: true,
		},
		{
			name:    "negative RTT",
			input:   "10.0 -1.5",
			wantErr: true,
		},
		{
			name:    "negative zero RTT",
			input:   "10.0 -0.0",
			wantErr: true,
		},
		{
			name:    "NaN token",
			input:   "10.0 NaN",
			wantErr: true,
		},
		{
			name:    "Inf token",
			input:   "10.0 +Inf",
			wantErr: true,
		},
		{
			name:     "partial loss",
			input:    "- 30.23 -",
			wantSent: 3,
			wantLost: 2,
			wantRTT:  1,
			wantSum:  0.03023,
			wantStr:  "30.230 - -",
		},
		{
			name:     "sorted values",
			input:    "40 30.23 35.0001",
			wantSent: 3,
			wantLost: 0,
			wantRTT:  3,
			wantSum:  0.1052301,
			wantStr:  "30.230 35.000 40.000",
		},
		{
			name:     "mixed lost and received",
			input:    "50.2 30.1 - 40",
			wantSent: 4,
			wantLost: 1,
			wantRTT:  3,
			wantSum:  0.1203,
			wantStr:  "30.100 40.000 50.200 -",
		},
		{
			name:     "all lost",
			input:    "- - -",
			wantSent: 3,
			wantLost: 3,
			wantRTT:  0,
			wantSum:  0,
			wantStr:  "- - -",
		},
		{
			name:     "arbitrary horizontal whitespace",
			input:    "  50.2\t\t30.1   -  40  ",
			wantSent: 4,
			wantLost: 1,
			wantRTT:  3,
			wantSum:  0.1203,
			wantStr:  "30.100 40.000 50.200 -",
		},
		{
			name:     "zero RTT allowed",
			input:    "0.0 0.05",
			wantSent: 2,
			wantLost: 0,
			wantRTT:  2,
			wantSum:  0.00005,
			wantStr:  "0.000 0.050",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m, err := ParseMeasurements(tc.input)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("ParseMeasurements(%q) = %+v, want error", tc.input, m)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseMeasurements(%q) unexpected error: %v", tc.input, err)
			}
			if m.SentCount() != tc.wantSent {
				t.Errorf("SentCount() = %d, want %d", m.SentCount(), tc.wantSent)
			}
			if m.LostCount() != tc.wantLost {
				t.Errorf("LostCount() = %d, want %d", m.LostCount(), tc.wantLost)
			}
			if m.RTTCount() != tc.wantRTT {
				t.Errorf("RTTCount() = %d, want %d", m.RTTCount(), tc.wantRTT)
			}
			if !almostEqual(m.RTTSum(), tc.wantSum, 1e-6) {
				t.Errorf("RTTSum() = %.15f, want %.15f", m.RTTSum(), tc.wantSum)
			}
			if m.String() != tc.wantStr {
				t.Errorf("String() = %q, want %q", m.String(), tc.wantStr)
			}
		})
	}
}

func TestMeasurementsQuantile(t *testing.T) {
	t.Run("all lost and zero value return (0, false)", func(t *testing.T) {
		m, err := ParseMeasurements("- - -")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, sample := range []Measurements{m, {}} {
			if got, ok := sample.Quantile(0.5); ok || got != 0 {
				t.Errorf("Quantile(0.5) on empty/all-lost = (%g, %v), want (0, false)", got, ok)
			}
		}
	})

	t.Run("invalid q returns (0, false)", func(t *testing.T) {
		m, err := ParseMeasurements("10 20 30")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, q := range []float64{-0.1, 1.1, math.NaN(), math.Inf(-1), math.Inf(1)} {
			if got, ok := m.Quantile(q); ok || got != 0 {
				t.Errorf("Quantile(%v) = (%g, %v), want (0, false)", q, got, ok)
			}
		}
	})

	t.Run("20 received probes match exact quantile ranks", func(t *testing.T) {
		// Unsorted 1..20 ms so sorting is also exercised.
		m, err := ParseMeasurements("20 1 19 2 18 3 17 4 16 5 15 6 14 7 13 8 12 9 11 10")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for i, q := range summaryQuantiles {
			got, ok := m.Quantile(q)
			if !ok {
				t.Fatalf("Quantile(%g) returned ok=false", q)
			}
			want := float64(i+1) / 1000.0
			if !almostEqual(got, want, 1e-12) {
				t.Errorf("Quantile(%g) = %g, want %g", q, got, want)
			}
		}
	})

	t.Run("even sample count uses nearest-rank lower median", func(t *testing.T) {
		m, err := ParseMeasurements("20 10")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if got, ok := m.Quantile(0.5); !ok || !almostEqual(got, 0.010, 1e-12) {
			t.Errorf("Quantile(0.5) on 2 samples = (%g, %v), want (0.010, true)", got, ok)
		}
		if got, ok := m.Quantile(0.51); !ok || !almostEqual(got, 0.020, 1e-12) {
			t.Errorf("Quantile(0.51) on 2 samples = (%g, %v), want (0.020, true)", got, ok)
		}
	})

	t.Run("100 samples exercise IEEE-754 overshoot and undershoot boundaries", func(t *testing.T) {
		parts := make([]string, 100)
		for i := range parts {
			parts[i] = strconv.Itoa(i + 1)
		}
		m, err := ParseMeasurements(strings.Join(parts, " "))
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, tc := range []struct {
			q    float64
			want float64
		}{
			// IEEE-754 products slightly above exact integers (0.55*100 = 55.00000000000001, etc.).
			{0.07, 0.007},
			{0.14, 0.014},
			{0.55, 0.055},
			// IEEE-754 products slightly below exact integers (0.29*100 = 28.999999999999996, etc.).
			{0.29, 0.029},
			{0.57, 0.057},
			{0.58, 0.058},
		} {
			got, ok := m.Quantile(tc.q)
			if !ok || !almostEqual(got, tc.want, 1e-12) {
				t.Errorf("Quantile(%g) on 100 samples = (%g, %v), want (%g, true)", tc.q, got, ok, tc.want)
			}
		}
	})

	t.Run("partial loss keeps median anchored to received RTTs", func(t *testing.T) {
		// 3 received (10, 20, 30 ms) and 3 lost: median should be 20 ms, not 30 ms or NaN.
		m, err := ParseMeasurements("30 - 10 - 20 -")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, tc := range []struct {
			q    float64
			want float64
		}{
			{0.0, 0.010},
			{0.05, 0.010},
			{0.5, 0.020},
			{1.0, 0.030},
		} {
			got, ok := m.Quantile(tc.q)
			if !ok || !almostEqual(got, tc.want, 1e-12) {
				t.Errorf("Quantile(%g) = (%g, %v), want (%g, true)", tc.q, got, ok, tc.want)
			}
		}
	})

	t.Run("single received probe", func(t *testing.T) {
		m, err := ParseMeasurements("- 12.5 -")
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		for _, q := range []float64{0.05, 0.5, 1.0} {
			got, ok := m.Quantile(q)
			if !ok || !almostEqual(got, 0.0125, 1e-12) {
				t.Errorf("Quantile(%g) = (%g, %v), want (0.0125, true)", q, got, ok)
			}
		}
	})
}

func BenchmarkParseMeasurements(b *testing.B) {
	line := "12.34 11.98 13.01 - 12.45 12.11 11.89 12.67 12.22 12.05 13.44 12.31 12.09 - 12.56 12.18 12.03 12.74 12.28 12.15"
	b.ReportAllocs()
	for b.Loop() {
		if _, err := ParseMeasurements(line); err != nil {
			b.Fatal(err)
		}
	}
}
