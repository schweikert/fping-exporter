package main

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Measurements holds the parsed results of a single `fping -C` cycle for one
// target. Received RTTs are stored in seconds, sorted ascending, while lost
// probes are tracked via `sent - len(rtts)`. Measurements values are immutable
// once constructed by ParseMeasurements.
type Measurements struct {
	sent   int
	rtts   []float64
	rttSum float64
}

// ParseMeasurements parses the space-separated RTT list produced by `fping -C`
// (for example, "30.23 - 40.5"). Each token is either "-" for a lost probe or
// a non-negative finite millisecond RTT. Arbitrary horizontal whitespace
// (spaces and tabs) is tolerated without allocating intermediate split slices.
func ParseMeasurements(text string) (Measurements, error) {
	var m Measurements
	i := 0
	n := len(text)

	for i < n {
		// Skip horizontal whitespace between tokens.
		for i < n && (text[i] == ' ' || text[i] == '\t') {
			i++
		}
		if i >= n {
			break
		}

		start := i
		for i < n && text[i] != ' ' && text[i] != '\t' {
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
		if m.rtts == nil {
			m.rtts = make([]float64, 0, 20)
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
// each lost probe, matching the original human-readable representation.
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
