package spec

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/runner"
)

// Timeouts of the spec's own processes. Variables so tests can shorten them.
var (
	// ValidateTimeout caps one validate run; the largest statement input is
	// one or two megabytes and the reader is linear.
	ValidateTimeout = 10 * time.Second
	// GenerateTimeout caps one generate run. Two seconds is generous for a
	// generator that writes a megabyte; the floor rejects slower ones because
	// the fuzzer draws hundreds of inputs per task.
	GenerateTimeout = 2 * time.Second
)

const tracebackMarker = "Traceback (most recent call last)"

// Validate runs spec.py validate on an input file. ok is true when the input
// is accepted; reason is the spec's first stdout line. An exit code other than
// 0 or 1, a timeout or a failure to start is err, never a verdict. It has the
// shape of verify.Gate.Validate.
func Validate(ctx context.Context, specPath, inputPath string) (ok bool, reason string, err error) {
	absIn, err := filepath.Abs(inputPath)
	if err != nil {
		return false, "", err
	}
	o, err := execute(ctx, specPath, ValidateTimeout, "validate", absIn)
	if err != nil {
		return false, o.reason, err
	}
	switch o.code {
	case 0:
		return true, o.reason, nil
	case 1:
		if o.crashed {
			// CPython exits 1 on an uncaught exception. An input the spec
			// cannot even parse is not one to submit, so it counts as a
			// rejection with the exception as the reason, like validator.Run.
			return false, "spec crashed: " + o.reason, nil
		}
		return false, o.reason, nil
	default:
		reason = o.reason
		if reason == "" {
			reason = "no message"
		}
		return false, reason, fmt.Errorf("spec validate exited %d: %s", o.code, reason)
	}
}

// Generate runs spec.py gen and returns the produced input. A non-zero exit,
// a timeout or empty output is an error carrying the spec's stderr.
func Generate(ctx context.Context, specPath string, seed int, profile string) ([]byte, error) {
	o, err := execute(ctx, specPath, GenerateTimeout, "gen", strconv.Itoa(seed), profile)
	if err != nil {
		return nil, err
	}
	if o.code != 0 {
		return nil, fmt.Errorf("spec gen %s seed %d exited %d: %s", profile, seed, o.code, o.reason)
	}
	if len(o.stdout) == 0 {
		return nil, fmt.Errorf("spec gen %s seed %d produced no output", profile, seed)
	}
	return o.stdout, nil
}

// Profiles lists the generator profiles the spec declares, in its order.
func Profiles(ctx context.Context, specPath string) ([]string, error) {
	o, err := execute(ctx, specPath, ValidateTimeout, "profiles")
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
	code    int
	stdout  []byte
	reason  string // first stdout line, else last stderr line
	crashed bool   // exit 1 with a Python traceback
}

// execute runs spec.py with the given arguments from its own directory, so
// that speclib.py next to it is importable. err is set only for a timeout, a
// cancelled context or a process that did not start.
func execute(ctx context.Context, specPath string, timeout time.Duration, args ...string) (outcome, error) {
	var o outcome
	abs, err := filepath.Abs(specPath)
	if err != nil {
		return o, err
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, runner.PythonPath(), append([]string{abs}, args...)...)
	agent.IsolateProcess(cmd)
	cmd.Dir = filepath.Dir(abs)
	cmd.Env = append(os.Environ(), "PYTHONHASHSEED=0", "PYTHONDONTWRITEBYTECODE=1")
	var stdout bytes.Buffer
	var stderr limited
	stderr.limit = 16 << 10
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	o.stdout = stdout.Bytes()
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
	o.crashed = o.code == 1 && strings.Contains(stderr.String(), tracebackMarker)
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

type limited struct {
	buf   strings.Builder
	limit int
}

func (l *limited) Write(p []byte) (int, error) {
	room := l.limit - l.buf.Len()
	if room <= 0 {
		return len(p), nil
	}
	if len(p) > room {
		l.buf.Write(p[:room])
		return len(p), nil
	}
	l.buf.Write(p)
	return len(p), nil
}

func (l *limited) String() string { return l.buf.String() }
