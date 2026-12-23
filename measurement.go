package main

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// defaultRTTCap matches the default `fping -C` probe count so typical cycles
// allocate the RTT slice once.
const defaultRTTCap = 20

// Measurements holds the parsed results of a single `fping -C` cycle for one
// target. Received RTTs are stored in seconds, sorted ascending, while lost
// probes are tracked via `sent - len(rtts)`. Measurements values are immutable
// once constructed by ParseMeasurements.
type Measurements struct {
	sent   int
	rtts   []float64
	rttSum float64
}

func isHorizontalSpace(b byte) bool {
	return b == ' ' || b == '\t'
}

// ParseMeasurements parses the space-separated RTT list produced by `fping -C`
// (for example, "30.23 - 40.5"). Each token is either "-" for a lost probe or
// a non-negative finite millisecond RTT. Arbitrary horizontal whitespace
// (spaces and tabs) is tolerated; empty, whitespace-only, or invalid inputs
// return an error.
func ParseMeasurements(text string) (Measurements, error) {
	var m Measurements
	n := len(text)

	for i := 0; i < n; {
		// Skip horizontal whitespace between tokens.
		for i < n && isHorizontalSpace(text[i]) {
			i++
		}
		if i >= n {
			break
		}

		start := i
		for i < n && !isHorizontalSpace(text[i]) {
			i++
		}
		tok := text[start:i]
		m.sent++

		if tok == "-" {
			continue
		}

		rttMs, err := strconv.ParseFloat(tok, 64)
		if err != nil {
			return Measurements{}, fmt.Errorf("invalid RTT %q: %w", tok, err)
		}
		if math.IsNaN(rttMs) || math.IsInf(rttMs, 0) || rttMs < 0 || math.Signbit(rttMs) {
			return Measurements{}, fmt.Errorf("invalid RTT %q: must be finite and non-negative", tok)
		}

		rttSec := rttMs / 1000.0
		// Allocate lazily so 100% packet loss incurs zero allocations.
		if m.rtts == nil {
			m.rtts = make([]float64, 0, defaultRTTCap)
		}
		m.rtts = append(m.rtts, rttSec)
		m.rttSum += rttSec
	}

	if m.sent == 0 {
		return Measurements{}, errors.New("empty measurement list")
	}

	slices.Sort(m.rtts)
	return m, nil
}

// String formats the sorted received RTTs in milliseconds followed by "-" for
// each lost probe, separated by single spaces.
func (m Measurements) String() string {
	var b strings.Builder
	for i, rtt := range m.rtts {
		if i > 0 {
			b.WriteByte(' ')
		}
		fmt.Fprintf(&b, "%.3f", rtt*1000.0)
	}
	for i := len(m.rtts); i < m.sent; i++ {
		if i > 0 {
			b.WriteByte(' ')
		}
		b.WriteByte('-')
	}
	return b.String()
}

// SentCount returns the total number of probes sent in the cycle (received + lost).
func (m Measurements) SentCount() int {
	return m.sent
}

// LostCount returns the number of probes that did not receive a reply.
func (m Measurements) LostCount() int {
	return m.sent - len(m.rtts)
}

// RTTCount returns the number of probes with a measured round-trip time.
func (m Measurements) RTTCount() int {
	return len(m.rtts)
}

// RTTSum returns the sum of all received round-trip times in seconds.
func (m Measurements) RTTSum() float64 {
	return m.rttSum
}

// Quantile returns the nearest-rank quantile q in [0, 1] over the sorted
// received RTTs in seconds, or (0, false) when no replies were received or q
// is outside [0, 1].
//
// Computing quantiles strictly over received RTTs (rather than sorting lost
// probes to the tail as NaN) keeps the RTT median anchored to actual
// latency under partial packet loss and avoids NaN poisoning in PromQL
// range aggregations like avg_over_time(...[$__interval]).
func (m Measurements) Quantile(q float64) (float64, bool) {
	n := len(m.rtts)
	if n == 0 || math.IsNaN(q) || q < 0 || q > 1 {
		return 0, false
	}
	// Subtracting 1e-9 guards against IEEE-754 products like 0.55*100 = 55.00000000000001
	// rounding up to the next rank instead of staying on rank 55.
	idx := int(math.Ceil(q*float64(n)-1e-9)) - 1
	if idx < 0 {
		idx = 0
	} else if idx >= n {
		idx = n - 1
	}
	return m.rtts[idx], true
}
