package main

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

type Measurements struct {
	rtt  []float64
	lost []bool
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
	n := len(text)
	count := 0
	for i := 0; i < n; {
		for i < n && isHorizontalSpace(text[i]) {
			i++
		}
		if i >= n {
			break
		}
		count++
		for i < n && !isHorizontalSpace(text[i]) {
			i++
		}
	}
	if count == 0 {
		return Measurements{}, errors.New("empty measurement list")
	}

	m := Measurements{
		rtt:  make([]float64, 0, count),
		lost: make([]bool, 0, count),
	}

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

		if tok == "-" {
			m.rtt = append(m.rtt, 0)
			m.lost = append(m.lost, true)
			continue
		}

		rttMs, err := strconv.ParseFloat(tok, 64)
		if err != nil {
			return Measurements{}, fmt.Errorf("invalid RTT %q: %w", tok, err)
		}
		if math.IsNaN(rttMs) || math.IsInf(rttMs, 0) || rttMs < 0 || math.Signbit(rttMs) {
			return Measurements{}, fmt.Errorf("invalid RTT %q: must be finite and non-negative", tok)
		}

		m.rtt = append(m.rtt, rttMs/1000.0)
		m.lost = append(m.lost, false)
	}

	sort.Sort(m)
	return m, nil
}

func (m Measurements) Len() int {
	return len(m.rtt)
}

func (m Measurements) Less(i, j int) bool {
	if m.lost[i] {
		return false
	}
	if m.lost[j] {
		return true
	}
	return m.rtt[i] < m.rtt[j]
}

func (m Measurements) Swap(i, j int) {
	m.rtt[i], m.rtt[j] = m.rtt[j], m.rtt[i]
	m.lost[i], m.lost[j] = m.lost[j], m.lost[i]
}

func (m Measurements) String() string {
	var str strings.Builder
	for i := range m.rtt {
		if i != 0 {
			str.WriteString(" ")
		}
		if m.lost[i] {
			str.WriteString("-")
		} else {
			str.WriteString(fmt.Sprintf("%.3f", m.rtt[i] * 1000.0))
		}
	}
	return str.String()
}

// SentCount returns the total number of probes sent in the cycle (received + lost).
func (m Measurements) SentCount() int {
	return len(m.lost)
}

// LostCount returns the number of probes that did not receive a reply.
func (m Measurements) LostCount() int {
	var count int
	for _, val := range m.lost {
		if val {
			count++
		}
	}
	return count
}

// RTTSum returns the sum of all received round-trip times in seconds.
func (m Measurements) RTTSum() float64 {
	var sum float64
	for i, val := range m.rtt {
		if !m.lost[i] {
			sum += val
		}
	}
	return sum
}

// RTTCount returns the number of probes with a measured round-trip time.
func (m Measurements) RTTCount() int {
	var count int
	for _, val := range m.lost {
		if !val {
			count++
		}
	}
	return count
}
