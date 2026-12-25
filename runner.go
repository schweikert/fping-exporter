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
	defaultMaxPingIntervalMs = 1000
	maxInterHostIntervalMs   = 100
	defaultPingTimeoutMs     = 2000
	minPingTimeoutMs         = 100
)

// pingIntervalMillis returns the per-host ping interval (`fping -p`) in ms:
// custom when custom > 0, else min(period/2/count, 1000ms) (or 0 if count == 0).
func pingIntervalMillis(period time.Duration, count uint, custom time.Duration) int64 {
	if custom > 0 {
		return custom.Milliseconds()
	}
	if count == 0 {
		return 0
	}
	return min(period.Milliseconds()/2/int64(count), defaultMaxPingIntervalMs)
}

// maxPingIntervalBudgetMs returns the maximum total `count * pingIntervalMs`
// budget (in ms) for period, reserving reply-timeout headroom (up to 2000ms,
// or 30% of short periods) and the 10% safety margin before the 90% deadline.
func maxPingIntervalBudgetMs(period time.Duration) int64 {
	periodMs := period.Milliseconds()
	cycleTimeoutMs := 9 * periodMs / 10
	safetyMarginMs := max(int64(200), periodMs/10)
	reservedTimeoutMs := max(int64(minPingTimeoutMs), min(int64(defaultPingTimeoutMs), 3*periodMs/10))
	return cycleTimeoutMs - safetyMarginMs - reservedTimeoutMs
}

// resolvePingIntervalMs validates and returns the effective per-host ping
// interval (`fping -p`) in milliseconds for period, count, and optional custom.
func resolvePingIntervalMs(period time.Duration, count uint, custom time.Duration, customSet bool) (int64, error) {
	if count < 1 || count > maxCount {
		return 0, fmt.Errorf("probe count %d must be between 1 and %d", count, maxCount)
	}
	budgetMs := maxPingIntervalBudgetMs(period)
	maxPerPingMs := budgetMs / int64(count)

	if customSet || custom != 0 {
		if custom < minPerHostIntervalMs*time.Millisecond {
			return 0, fmt.Errorf("invalid ping-interval %v: must be at least %dms", custom, minPerHostIntervalMs)
		}
		if custom%time.Millisecond != 0 {
			return 0, fmt.Errorf("invalid ping-interval %v: must be a whole number of milliseconds", custom)
		}
		if budgetMs < 0 || maxPerPingMs < minPerHostIntervalMs {
			return 0, fmt.Errorf("period %v with count %d cannot accommodate minimum %dms ping-interval", period, count, minPerHostIntervalMs)
		}
		ms := custom.Milliseconds()
		if ms > maxPerPingMs {
			return 0, fmt.Errorf("invalid ping-interval %v: with count %d exceeds cycle budget for period %v (max %dms)", custom, count, period, maxPerPingMs)
		}
		return ms, nil
	}

	ms := pingIntervalMillis(period, count, 0)
	if ms < minPerHostIntervalMs {
		if budgetMs >= 0 && maxPerPingMs >= minPerHostIntervalMs {
			return 0, fmt.Errorf("period %v with count %d yields default ping-interval %dms (< %dms minimum; set --ping-interval or reduce --count)", period, count, ms, minPerHostIntervalMs)
		}
		return 0, fmt.Errorf("period %v with count %d yields default ping-interval %dms (< %dms minimum)", period, count, ms, minPerHostIntervalMs)
	}
	if budgetMs < 0 || ms > maxPerPingMs {
		return 0, fmt.Errorf("default ping-interval %dms with count %d exceeds cycle budget for period %v", ms, count, period)
	}
	return ms, nil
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

	pingIntervalMs, err := resolvePingIntervalMs(params.period, params.count, params.pingInterval, params.pingInterval != 0)
	if err != nil {
		return nil, err
	}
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

	args := make([]string, 0, 10+len(hosts))
	args = append(args,
		"-q", // quiet
		"-p", strconv.FormatInt(pingIntervalMs, 10),
		"-C", strconv.FormatUint(uint64(params.count), 10),
		"-i", strconv.FormatInt(interHostMs, 10),
		"-t", strconv.FormatInt(timeoutMs, 10),
		"--",
	)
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
