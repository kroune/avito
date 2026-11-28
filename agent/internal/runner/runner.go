// Package runner executes solutions in a controlled way and classifies the
// outcome. It is the only place that knows about compilers, interpreters,
// resource limits and CPU accounting.
package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/model"
)

// Spec is one execution request.
type Spec struct {
	Sol     model.Solution
	Input   string // path to the input file
	Limits  model.Limits
	Repeats int // number of timed repetitions, 0 or 1 means a single run
}

// Runner runs solutions. Both the local and the docker implementation satisfy
// it, so the pipeline never knows which one is used.
type Runner interface {
	// Prepare compiles the solution if needed and returns a human description
	// of what will be executed. It is safe to call repeatedly: artifacts are
	// cached by source hash.
	Prepare(ctx context.Context, sol model.Solution) error
	// Run executes the solution on the given input and reports the verdict.
	Run(ctx context.Context, spec Spec) (model.RunResult, error)
	// Name is used in logs.
	Name() string
}

// Local runs solutions as local child processes.
type Local struct {
	Python  string // interpreter for Python solutions; empty means "python3"
	BinDir  string // where compiled C++ binaries are cached
	WorkDir string // scratch directory for stdin/stdout files
	// CPUPaddingMS is added to the judge threshold to form the wall timeout,
	// so that a slow interpreter start does not look like a crash.
	CPUPaddingMS int
	MaxOutputB   int
	// TimingSem, when non-nil, must have capacity one. A repeated timing run
	// acquires it so that no other heavy child competes for cores while CPU time
	// is measured; without it a measured timeout is a property of the load, not of
	// the solution.
	TimingSem chan struct{}
}

func NewLocal(binDir, workDir string) *Local {
	// Both directories are made absolute once: the child runs with its own
	// working directory, so a relative binary path would be resolved against
	// the wrong place and show up as a spurious runtime error.
	if abs, err := filepath.Abs(binDir); err == nil {
		binDir = abs
	}
	if abs, err := filepath.Abs(workDir); err == nil {
		workDir = abs
	}
	return &Local{BinDir: binDir, WorkDir: workDir, CPUPaddingMS: 3000, MaxOutputB: 1 << 20, Python: PythonPath()}
}

func (l *Local) python() string {
	if l.Python != "" {
		return l.Python
	}
	return "python3"
}

// PythonPath picks the interpreter for Python solutions: $HACK_PYTHON when
// set, else "python3" from PATH. The judge runs a stock CPython; Apple's 3.9
// differs in ways that hide real crashes (it has no int/str digit limit, for
// one), so a run that matters should point this at a stock 3.11+ build.
func PythonPath() string {
	if p := os.Getenv("HACK_PYTHON"); p != "" {
		return p
	}
	return "python3"
}

func (l *Local) Name() string { return "local" }

// Prepare compiles C++ sources into the artifact cache.
func (l *Local) Prepare(ctx context.Context, sol model.Solution) error {
	switch sol.Lang {
	case "py":
		return nil
	case "cpp":
		_, err := l.binary(ctx, sol)
		return err
	default:
		return fmt.Errorf("unsupported language %q", sol.Lang)
	}
}

func (l *Local) binary(ctx context.Context, sol model.Solution) (string, error) {
	sum := sha256.Sum256([]byte(sol.Source))
	out := filepath.Join(l.BinDir, hex.EncodeToString(sum[:8]))
	if st, err := os.Stat(out); err == nil && st.Size() > 0 {
		return out, nil
	}
	if err := os.MkdirAll(l.BinDir, 0o755); err != nil {
		return "", err
	}
	src := filepath.Join(l.BinDir, hex.EncodeToString(sum[:8])+".cpp")
	if err := os.WriteFile(src, []byte(sol.Source), 0o644); err != nil {
		return "", err
	}
	cmd := exec.CommandContext(ctx, "g++", CompileFlags(out, src)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("compile %s: %v: %s", sol.Name, err, truncate(stderr.String(), 2000))
	}
	return out, nil
}

// CompileFlags is the g++ command line used for every C++ solution. The judge
// runs GNU g++ on Linux, where a narrowing conversion of a non-constant inside
// braces is only a warning; Apple's clang masquerading as g++ makes it an
// error, so the warning is disabled explicitly or a solution that compiles on
// the judge would be a CE here.
func CompileFlags(out, src string) []string {
	return []string{"-O2", "-std=c++17", "-Wno-narrowing", "-Wno-c++11-narrowing", "-o", out, src}
}

// Run executes the solution `Repeats` times and keeps the cheapest run, which
// is the most stable estimator of the true CPU cost under a noisy machine.
func (l *Local) Run(ctx context.Context, spec Spec) (model.RunResult, error) {
	if err := l.Prepare(ctx, spec.Sol); err != nil {
		return model.RunResult{Verdict: model.VerdictCE, Stderr: err.Error()}, nil
	}
	repeats := spec.Repeats
	if repeats < 1 {
		repeats = 1
	}
	if repeats > 1 && l.TimingSem != nil {
		select {
		case l.TimingSem <- struct{}{}:
			defer func() { <-l.TimingSem }()
		case <-ctx.Done():
			return model.RunResult{}, ctx.Err()
		}
	}
	best := model.RunResult{Verdict: model.VerdictError}
	best.CPUms = 1 << 62
	var last model.RunResult
	var list []int64
	for i := 0; i < repeats; i++ {
		res, err := l.runOnce(ctx, spec)
		if err != nil {
			return model.RunResult{}, err
		}
		last = res
		list = append(list, res.CPUms)
		// A failure keeps its own timing: we never average away a TL.
		if res.Verdict == model.VerdictTL {
			res.CPUList = list
			res.Runs = len(list)
			return res, nil
		}
		if res.CPUms < best.CPUms {
			best = res
		}
	}
	if best.CPUms == 1<<62 {
		best = last
	}
	best.CPUList = list
	best.Runs = len(list)
	return best, nil
}

func (l *Local) runOnce(ctx context.Context, spec Spec) (model.RunResult, error) {
	tlms := spec.Limits.TLMS
	if tlms <= 0 {
		tlms = spec.Limits.TimeMS
	}
	if tlms <= 0 {
		tlms = 2000
	}
	// The wall clock is generous on purpose: a timeout is proven by the CPU
	// time a solution needs, so the process must be allowed to run well past
	// the threshold for the margin to be measurable at all.
	wallMS := tlms*5/2 + l.CPUPaddingMS
	wall := time.Duration(wallMS) * time.Millisecond
	runCtx, cancel := context.WithTimeout(ctx, wall)
	defer cancel()

	var name string
	var args []string
	switch spec.Sol.Lang {
	case "py":
		name, args = l.python(), []string{spec.Sol.Path}
	case "cpp":
		bin, err := l.binary(ctx, spec.Sol)
		if err != nil {
			return model.RunResult{Verdict: model.VerdictCE, Stderr: err.Error()}, nil
		}
		name, args = bin, nil
	default:
		return model.RunResult{Verdict: model.VerdictCE, Stderr: "unsupported language"}, nil
	}

	in, err := os.Open(spec.Input)
	if err != nil {
		return model.RunResult{}, err
	}
	defer in.Close()

	maxOut := l.MaxOutputB
	if maxOut <= 0 {
		maxOut = 1 << 20
	}
	var stdout, stderr limitedBuffer
	stdout.limit, stderr.limit = maxOut, 16<<10

	cmd := exec.CommandContext(runCtx, name, args...)
	agent.IsolateProcess(cmd)
	cmd.Stdin = in
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	cmd.Dir = l.WorkDir
	cmd.Env = append(os.Environ(), "PYTHONHASHSEED=0", "PYTHONDONTWRITEBYTECODE=1")

	start := time.Now()
	runErr := cmd.Run()
	wallms := time.Since(start).Milliseconds()

	res := model.RunResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
		Wallms: wallms,
	}
	if cmd.ProcessState != nil {
		res.CPUms = cmd.ProcessState.UserTime().Milliseconds() + cmd.ProcessState.SystemTime().Milliseconds()
		res.ExitCode = cmd.ProcessState.ExitCode()
	}

	switch {
	case runCtx.Err() == context.DeadlineExceeded && ctx.Err() == nil:
		// The wall clock ran out before the process exited. The measured CPU
		// time is kept as is: when it is below the threshold the gate will see a
		// margin under one and refuse the candidate, which is the right answer
		// for a process that was starved rather than busy.
		res.Verdict = model.VerdictTL
	case res.CPUms >= int64(tlms):
		res.Verdict = model.VerdictTL
	case runErr != nil:
		if cmd.ProcessState == nil {
			// The process never started: a harness problem, never a hack.
			res.Verdict = model.VerdictError
			res.Stderr = runErr.Error()
		} else if isMemory(errString(runErr, res.Stderr)) {
			res.Verdict = model.VerdictML
		} else {
			res.Verdict = model.VerdictRE
		}
	default:
		res.Verdict = model.VerdictOK
	}
	return res, nil
}

func errString(err error, stderr string) string { return err.Error() + " " + stderr }

func isMemory(s string) bool {
	s = strings.ToLower(s)
	return strings.Contains(s, "memoryerror") || strings.Contains(s, "bad alloc") ||
		strings.Contains(s, "cannot allocate memory") || strings.Contains(s, "std::bad_alloc")
}

// Compare returns WA when the two outputs differ, OK otherwise. Comparison is
// token based, which mirrors a standard olympiad checker for unique answers.
func Compare(ref, got string) (model.Verdict, bool) {
	r, g := tokens(ref), tokens(got)
	if len(r) != len(g) {
		return model.VerdictWA, false
	}
	for i := range r {
		if r[i] != g[i] {
			return model.VerdictWA, false
		}
	}
	return model.VerdictOK, true
}

func tokens(s string) []string { return strings.Fields(s) }

type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	room := b.limit - b.buf.Len()
	if room <= 0 {
		return len(p), nil
	}
	if len(p) > room {
		b.buf.Write(p[:room])
		return len(p), nil
	}
	b.buf.Write(p)
	return len(p), nil
}

func (b *limitedBuffer) String() string { return b.buf.String() }

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

var _ io.Writer = (*limitedBuffer)(nil)
