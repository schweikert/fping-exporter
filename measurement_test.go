package main

import (
	"math"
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
			if m.GetSentCount() != tc.wantSent {
				t.Errorf("GetSentCount() = %d, want %d", m.GetSentCount(), tc.wantSent)
			}
			if m.GetLostCount() != tc.wantLost {
				t.Errorf("GetLostCount() = %d, want %d", m.GetLostCount(), tc.wantLost)
			}
			if m.GetRTTCount() != tc.wantRTT {
				t.Errorf("GetRTTCount() = %d, want %d", m.GetRTTCount(), tc.wantRTT)
			}
			if !almostEqual(m.GetRTTSum(), tc.wantSum, 1e-6) {
				t.Errorf("GetRTTSum() = %.15f, want %.15f", m.GetRTTSum(), tc.wantSum)
			}
			if m.String() != tc.wantStr {
				t.Errorf("String() = %q, want %q", m.String(), tc.wantStr)
			}
		})
	}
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
func TestLen(t *testing.T) {
	testInput := "50.2 30.1 - 40"
	m, err := ParseMeasurements(testInput)
	if err != nil {
		t.Errorf("ParseMeasurements(\"%s\") failed, got error: %v", testInput, err)
	}
	if m.Len() != 4 {
		t.Errorf("ParseMeasurements(\"%s\").Len() failed, expected: 4, got: %d", testInput, m.Len())
	}
}
