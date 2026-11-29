package spec

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"hackagent/internal/agent"
)

// Timeouts of the spec's own processes. Variables so tests can shorten them.
var (
	ValidateTimeout = 10 * time.Second
	GenerateTimeout = 2 * time.Second
)

const (
	maxGeneratedBytes  = 16 << 20
	maxDiagnosticBytes = 16 << 10
)

// Validate runs the compiled spec in ValidatorIO mode. Exit 0 is valid, exit
// 1 is invalid, and exit 2 (or a timeout/start failure) is a spec/harness
// error. Errors are never converted into acceptance.
func Validate(ctx context.Context, specPath, inputPath string) (ok bool, reason string, err error) {
	absIn, err := filepath.Abs(inputPath)
	if err != nil {
		return false, "", err
	}
	o, err := execute(ctx, specPath, ValidateTimeout, maxDiagnosticBytes, "validate", absIn)
	if err != nil {
		return false, o.reason, err
	}
	switch o.code {
	case 0:
		return true, o.reason, nil
	case 1:
		return false, o.reason, nil
	default:
		reason = o.reason
		if reason == "" {
			reason = "no message"
		}
		return false, reason, fmt.Errorf("spec validate exited %d: %s", o.code, reason)
	}
}

// Generate runs the same compiled spec in GeneratorIO mode. Generation is
// deterministic for seed/profile, bounded in time and output, and internally
// bounded to 64 rejection-sampling attempts by the C++ harness.
func Generate(ctx context.Context, specPath string, seed int, profile string) ([]byte, error) {
	if seed < 0 {
		return nil, fmt.Errorf("spec seed must be non-negative: %d", seed)
	}
	o, err := execute(ctx, specPath, GenerateTimeout, maxGeneratedBytes, "gen", strconv.Itoa(seed), profile)
	if err != nil {
		return nil, err
	}
	if o.overflow {
		return nil, fmt.Errorf("spec gen %s seed %d exceeded the %d-byte output cap", profile, seed, maxGeneratedBytes)
	}
	if o.code != 0 {
		return nil, fmt.Errorf("spec gen %s seed %d exited %d: %s", profile, seed, o.code, o.reason)
	}
	if len(o.stdout) == 0 {
		return nil, fmt.Errorf("spec gen %s seed %d produced no output", profile, seed)
	}
	return o.stdout, nil
}

// Profiles lists the harness-owned deterministic profiles. The binary also
// answers this command without executing task code.
func Profiles(ctx context.Context, specPath string) ([]string, error) {
	o, err := execute(ctx, specPath, ValidateTimeout, maxDiagnosticBytes, "profiles")
	if err != nil {
		return nil, err
	}
	if o.code != 0 {
		return nil, fmt.Errorf("spec profiles exited %d: %s", o.code, o.reason)
	}
	var out []string
	for _, ln := range strings.Split(string(o.stdout), "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			out = append(out, ln)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("spec declares no profiles")
	}
	return out, nil
}

type outcome struct {
	code     int
	stdout   []byte
	reason   string
	overflow bool
}

// execute runs a compiled spec. Stdout and stderr are capped independently of
// the process timeout, so a broken spec cannot grow harness memory without
// bound. The generation path additionally rejects stdout overflow.
func execute(ctx context.Context, specPath string, timeout time.Duration, stdoutLimit int, args ...string) (outcome, error) {
	var o outcome
	abs, err := filepath.Abs(specPath)
	if err != nil {
		return o, err
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, abs, args...)
	agent.IsolateProcess(cmd)
	cmd.Dir = filepath.Dir(abs)
	var stdout cappedBuffer
	stdout.limit = stdoutLimit
	var stderr cappedBuffer
	stderr.limit = maxDiagnosticBytes
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	o.stdout = stdout.Bytes()
	o.overflow = stdout.overflow
	o.reason = reasonOf(stdoutHead(o.stdout), stderr.String())
	if cctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return o, fmt.Errorf("spec %s timed out after %s", strings.Join(args, " "), timeout)
	}
	if ctx.Err() != nil {
		return o, ctx.Err()
	}
	if cmd.ProcessState == nil {
		return o, fmt.Errorf("spec did not start: %v", runErr)
	}
	o.code = cmd.ProcessState.ExitCode()
	if o.code < 0 {
		return o, fmt.Errorf("spec %s terminated by signal: %v", strings.Join(args, " "), runErr)
	}
	return o, nil
}

func stdoutHead(b []byte) string {
	if len(b) > 4096 {
		b = b[:4096]
	}
	return string(b)
}

func reasonOf(stdout, stderr string) string {
	for _, ln := range strings.Split(stdout, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
			return clip(ln, 200)
		}
	}
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if ln := strings.TrimSpace(lines[i]); ln != "" {
			return clip(ln, 200)
		}
	}
	return ""
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

type cappedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *cappedBuffer) Write(p []byte) (int, error) {
	room := b.limit - b.buf.Len()
	if room <= 0 {
		b.overflow = b.overflow || len(p) > 0
		return len(p), nil
	}
	if len(p) > room {
		b.buf.Write(p[:room])
		b.overflow = true
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *cappedBuffer) Bytes() []byte  { return b.buf.Bytes() }
func (b *cappedBuffer) String() string { return b.buf.String() }
