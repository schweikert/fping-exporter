package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// IPFamily selects the IP address family passed to fping (-4, -6, or default).
type IPFamily uint8

const (
	IPAny IPFamily = iota
	IPv4           // passes -4 to fping
	IPv6           // passes -6 to fping

	numIPFamilies = 3
)

// String returns the canonical name of the address family.
func (f IPFamily) String() string {
	switch f {
	case IPv4:
		return "ipv4"
	case IPv6:
		return "ipv6"
	default:
		return "any"
	}
}

// ParseIPFamily parses a CLI or HTTP query IP family value ("any", "ipv4",
// "ipv6", "4", "6").
func ParseIPFamily(raw string) (IPFamily, error) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "any":
		return IPAny, nil
	case "ipv4", "4":
		return IPv4, nil
	case "ipv6", "6":
		return IPv6, nil
	default:
		return IPAny, fmt.Errorf("invalid IP family %q (expected any, ipv4, or ipv6)", raw)
	}
}

var fpingFallbackDirs = []string{
	"/usr/local/bin",
	"/usr/local/sbin",
	"/usr/bin",
	"/usr/sbin",
}

// Prober executes one batched fping cycle for a slice of validated hostnames
// or IP literals. *ExecRunner implements Prober in production; channel-driven
// fakes implement it in unit tests.
type Prober interface {
	Probe(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error)
}

// ExecRunner invokes an external fping binary via os/exec.
type ExecRunner struct {
	binaryPath string
	// extraArgs are prepended before fping's own flags; used only by tests
	// invoking the test binary as a subprocess helper.
	extraArgs []string
}

// NewExecRunner resolves binarySpec to an executable path and returns an
// ExecRunner ready to probe targets.
func NewExecRunner(binarySpec string) (*ExecRunner, error) {
	p, err := resolveBinary(binarySpec)
	if err != nil {
		return nil, err
	}
	return &ExecRunner{binaryPath: p}, nil
}

// resolveBinary locates an executable fping binary. When spec is a bare name
// (contains no '/'), it checks PATH via exec.LookPath and then checks the same
// binary name in standard system install directories.
func resolveBinary(spec string) (string, error) {
	if spec == "" {
		return "", errors.New("fping binary path must not be empty")
	}

	if strings.Contains(spec, "/") {
		if err := checkExecutable(spec); err != nil {
			return "", fmt.Errorf("fping binary %q: %w", spec, err)
		}
		return spec, nil
	}

	if p, err := exec.LookPath(spec); err == nil {
		if err := checkExecutable(p); err == nil {
			return p, nil
		}
	}

	for _, dir := range fpingFallbackDirs {
		candidate := filepath.Join(dir, spec)
		if err := checkExecutable(candidate); err == nil {
			return candidate, nil
		}
	}

	return "", fmt.Errorf("could not find executable %q in PATH or standard directories (%s)", spec, strings.Join(fpingFallbackDirs, ", "))
}

func checkExecutable(path string) error {
	info, err := os.Stat(path)
	if err != nil {
		return err
	}
	if info.IsDir() {
		return errors.New("path is a directory")
	}
	if info.Mode().Perm()&0o111 == 0 {
		return errors.New("file is not executable")
	}
	return nil
}

// --- Subprocess Runner ---

const (
	defaultMaxPingInterval = time.Second
	maxInterHostIntervalMs = 100
	defaultPingTimeoutMs   = 2000
	minPingTimeoutMs       = 100
)

// defaultPingInterval returns the default per-target ping interval (fping -p):
// min(period/2/count, 1s), truncated to whole milliseconds, or 0 if invalid.
func defaultPingInterval(period time.Duration, count uint) time.Duration {
	if period <= 0 || count == 0 {
		return 0
	}
	return min((period / 2 / time.Duration(count)).Truncate(time.Millisecond), defaultMaxPingInterval)
}

// checkPingInterval returns an error if interval is below minPingInterval
// (10ms) or if count rounds exceed 70% of period.
func checkPingInterval(period time.Duration, count uint, interval time.Duration) error {
	if interval < minPingInterval {
		return fmt.Errorf("ping-interval %v (period %v, count %d) is below %v minimum", interval, period, count, minPingInterval)
	}
	budget := 7 * (period / 10)
	maxInterval := (budget / time.Duration(count)).Truncate(time.Millisecond)
	if interval > maxInterval {
		return fmt.Errorf("ping-interval %v with count %d exceeds %v cycle budget for period %v", interval, count, budget, period)
	}
	return nil
}

// buildFpingArgs constructs the `fping` argument vector for a cycle.
// It always places "--" immediately before host arguments so no target value
// can ever be interpreted by fping as a command-line option.
func buildFpingArgs(params ProbeParams, hosts []string) ([]string, error) {
	if params.count < 1 || params.count > maxCount {
		return nil, fmt.Errorf("probe count %d must be between 1 and %d", params.count, maxCount)
	}
	if len(hosts) == 0 {
		return nil, errors.New("host list must not be empty")
	}
	for _, h := range hosts {
		if err := validateHost(h); err != nil {
			return nil, fmt.Errorf("invalid host %q: %w", h, err)
		}
	}

	interval := params.pingInterval
	if interval == 0 {
		interval = defaultPingInterval(params.period, params.count)
	} else if interval > 0 {
		interval = interval.Truncate(time.Millisecond)
	}
	if err := checkPingInterval(params.period, params.count, interval); err != nil {
		return nil, err
	}
	pingIntervalMs := interval.Milliseconds()
	periodMs := params.period.Milliseconds()
	cycleTimeoutMs := 9 * periodMs / 10

	// Spread -i across pingIntervalMs / len(hosts) (clamped to [1, 100]ms) so
	// small batches avoid 10ms micro-bursts while large batches still fit within
	// the per-round window. Pass explicit -t (up to 2000ms, clamped to remaining
	// cycle headroom) so short periods (-p < RTT) do not drop high-latency
	// replies (fping otherwise defaults timeout to min(-p, 2000ms)) while dead
	// targets never overrun cycleTimeout.
	interHostMs := min(max(pingIntervalMs/int64(len(hosts)), 1), maxInterHostIntervalMs)
	roundMs := max(pingIntervalMs, int64(len(hosts))*interHostMs)
	sendSpanMs := int64(params.count-1)*roundMs + int64(len(hosts)-1)*interHostMs
	safetyMarginMs := max(int64(200), periodMs/10)
	timeoutMs := min(int64(defaultPingTimeoutMs), max(int64(minPingTimeoutMs), cycleTimeoutMs-sendSpanMs-safetyMarginMs))

	args := make([]string, 0, 11+len(hosts))
	args = append(args,
		"-q", // quiet
		"-p", strconv.FormatInt(pingIntervalMs, 10),
		"-C", strconv.FormatUint(uint64(params.count), 10),
		"-i", strconv.FormatInt(interHostMs, 10),
		"-t", strconv.FormatInt(timeoutMs, 10),
	)
	switch params.family {
	case IPv4:
		args = append(args, "-4")
	case IPv6:
		args = append(args, "-6")
	}
	args = append(args, "--")
	args = append(args, hosts...)
	return args, nil
}

// Probe executes fping once for hosts and parses its stderr output stream.
// Exit codes 0 (all alive), 1 (some unreachable), and 2 (some DNS/IP lookups
// failed) are treated as parseable results; exit codes 3/4, timeouts, and
// spawn errors return a wrapped error containing any trimmed stderr message.
func (r *ExecRunner) Probe(ctx context.Context, params ProbeParams, hosts []string) (fpingOutput, error) {
	if len(hosts) == 0 {
		return fpingOutput{hosts: make(map[string]Measurements)}, nil
	}

	fpingArgs, err := buildFpingArgs(params, hosts)
	if err != nil {
		return fpingOutput{}, err
	}

	args := fpingArgs
	if len(r.extraArgs) > 0 {
		args = make([]string, 0, len(r.extraArgs)+len(fpingArgs))
		args = append(args, r.extraArgs...)
		args = append(args, fpingArgs...)
	}

	cmd := exec.CommandContext(ctx, r.binaryPath, args...)
	var outbuf, errbuf bytes.Buffer
	cmd.Stdout = &outbuf
	cmd.Stderr = &errbuf

	if err := cmd.Run(); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return fpingOutput{}, fmt.Errorf("fping canceled: %w", ctxErr)
		}
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) {
			return fpingOutput{}, fmt.Errorf("executing fping: %w", err)
		}
		code := exitErr.ExitCode()
		// Exit 1: some hosts unreachable. Exit 2: some IP/DNS addresses not found.
		// In both cases fping still writes valid `-C` rows for reachable hosts.
		if code != 1 && code != 2 {
			detail := strings.TrimSpace(errbuf.String())
			if detail == "" {
				detail = strings.TrimSpace(outbuf.String())
			}
			if detail != "" {
				return fpingOutput{}, fmt.Errorf("fping exited with code %d: %s: %w", code, detail, err)
			}
			return fpingOutput{}, fmt.Errorf("fping exited with code %d: %w", code, err)
		}
	}

	return parseFpingOutput(&errbuf)
}
