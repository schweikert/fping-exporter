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

// buildFpingArgs constructs the `fping` argument vector for a cycle.
// It always places "--" immediately before host arguments so no target value
// can ever be interpreted by fping as a command-line option.
func buildFpingArgs(params ProbeParams, hosts []string) ([]string, error) {
	if params.count < 1 || params.count > maxCount {
		return nil, fmt.Errorf("probe count %d must be between 1 and %d", params.count, maxCount)
	}
	for _, h := range hosts {
		if err := validateHost(h); err != nil {
			return nil, fmt.Errorf("invalid host %q: %w", h, err)
		}
	}

	// Budget 50% of the period across `count` rounds (`period * 500ms / count`)
	// so all rounds plus final probe timeout and DNS lookups finish well before
	// the next scrape.
	packetIntervalMs := params.period.Milliseconds() / 2 / int64(params.count)
	args := make([]string, 0, 8+len(hosts))
	args = append(args,
		"-q", // quiet
		"-p", strconv.FormatInt(packetIntervalMs, 10),
		"-C", strconv.FormatUint(uint64(params.count), 10),
		"-i", strconv.FormatUint(uint64(params.minWait), 10),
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
