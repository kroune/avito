// Package runner executes solutions in a controlled way and classifies the
// outcome. It is the only place that knows about compilers, interpreters,
// resource limits and CPU accounting.
package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/model"
)

// Spec is one execution request.
type Spec struct {
	Sol    model.Solution
	Input  string // path to the input file
	Limits model.Limits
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
	// CacheDir, when set, persists every conclusive run result keyed by the
	// solution, the interpreter or compiler, the input bytes and the limits.
	// The same input is run against every wrong solution of a task and the
	// reference is shared by all of them, so without the cache the reference
	// alone would run five times per candidate.
	CacheDir string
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
	return &Local{BinDir: binDir, WorkDir: workDir, CPUPaddingMS: 3000, MaxOutputB: 1 << 20, Python: PythonPath(),
		CacheDir: filepath.Join(binDir, "runcache")}
}

func (l *Local) python() string {
	if l.Python != "" {
		return l.Python
	}
	return "python3"
}

// PythonPath picks the interpreter for Python solutions: $HACK_PYTHON when
// set, else "python3" from PATH. The judge runs a stock CPython 3.12.3 as
// /usr/bin/python3; Apple's 3.9 differs in ways that hide real crashes, so a
// run that matters should point this at a stock 3.12 build.
func PythonPath() string {
	if p := os.Getenv("HACK_PYTHON"); p != "" {
		return p
	}
	return "python3"
}

// PythonEnv is the environment the judge adds for a Python solution, plus a
// fixed hash seed for local reproducibility. PYTHONINTMAXSTRDIGITS=0 lifts
// CPython's 4300-digit int/str conversion limit, so a long number is never a
// crash on the judge and a hack built on that limit does not reproduce there.
// PYTHONDONTWRITEBYTECODE mirrors the judge's -B for scripts the solution
// may import. Every place that runs Python on behalf of the judge, including
// the model's shell, must use the same list or verdicts will disagree.
func PythonEnv() []string {
	return []string{"PYTHONINTMAXSTRDIGITS=0", "LANG=C.UTF-8", "PYTHONDONTWRITEBYTECODE=1", "PYTHONHASHSEED=0"}
}

// PythonArgs is the judge's argument list for one script: python3 -B script.
func PythonArgs(script string, extra ...string) []string {
	return append([]string{"-B", script}, extra...)
}

func (l *Local) Name() string { return "local" }

// Diagnoser is implemented by runners that can produce compiler diagnostics
// for a solution. The pipeline uses it only when hints are switched on.
type Diagnoser interface {
	Diagnostics(ctx context.Context, sol model.Solution) (string, error)
}

// Diagnostics compiles a C++ solution with -Wall -Wextra and returns the
// compiler's stderr, cached by source hash. Python solutions get "" because
// the standard library ships no linter. The output is a hint for the model,
// never a verdict: the real build uses CompileFlags.
func (l *Local) Diagnostics(ctx context.Context, sol model.Solution) (string, error) {
	if sol.Lang != "cpp" {
		return "", nil
	}
	sum := sha256.Sum256([]byte(sol.Source))
	key := hex.EncodeToString(sum[:8])
	cache := filepath.Join(l.BinDir, key+".diag")
	if raw, err := os.ReadFile(cache); err == nil {
		return string(raw), nil
	}
	if err := os.MkdirAll(l.BinDir, 0o755); err != nil {
		return "", err
	}
	src := filepath.Join(l.BinDir, key+".cpp")
	if err := os.WriteFile(src, []byte(sol.Source), 0o644); err != nil {
		return "", err
	}
	args := append([]string{"-Wall", "-Wextra", "-Wshadow", "-fno-diagnostics-color"}, CompileFlags(os.DevNull, src)...)
	cmd := exec.CommandContext(ctx, "g++", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	_ = cmd.Run() // a failed build still yields diagnostics worth showing
	out := compactDiagnostics(stderr.String(), src, 4000)
	_ = os.WriteFile(cache, []byte(out), 0o644)
	return out, nil
}

// Sanitizer is implemented by runners that can execute a solution under
// AddressSanitizer and UndefinedBehaviorSanitizer and report what they saw.
type Sanitizer interface {
	Sanitize(ctx context.Context, sol model.Solution, input string, wall time.Duration) (string, error)
}

// Sanitize runs a C++ solution built with ASan and UBSan on one input and
// returns a compact report of every runtime error the sanitizers printed, ""
// when they stayed silent. Python solutions get "". The judge runs no
// sanitizer, so a report is never a verdict: it is evidence of which line
// misbehaves on which input, which is exactly what a feedback round needs.
func (l *Local) Sanitize(ctx context.Context, sol model.Solution, input string, wall time.Duration) (string, error) {
	if sol.Lang != "cpp" {
		return "", nil
	}
	bin, err := l.sanitizedBinary(ctx, sol)
	if err != nil {
		return "", err
	}
	in, err := os.Open(input)
	if err != nil {
		return "", err
	}
	defer in.Close()
	if wall <= 0 {
		wall = 20 * time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, wall)
	defer cancel()
	cmd := exec.CommandContext(rctx, bin)
	agent.IsolateProcess(cmd)
	cmd.Stdin = in
	var stdout, stderr limitedBuffer
	stdout.limit, stderr.limit = 1<<16, 64<<10
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	cmd.Dir = l.WorkDir
	cmd.Env = append(os.Environ(),
		"ASAN_OPTIONS=detect_leaks=0:allocator_may_return_null=1:abort_on_error=0",
		"UBSAN_OPTIONS=print_stacktrace=0:halt_on_error=0")
	_ = cmd.Run()
	if rctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return "", nil // too slow under instrumentation: no evidence either way
	}
	src := filepath.Join(l.BinDir, sanitizedKey(sol)+".cpp")
	return compactSanitizer(stderr.String(), src, 2500), nil
}

func sanitizedKey(sol model.Solution) string {
	sum := sha256.Sum256([]byte("san:" + sol.Source))
	return hex.EncodeToString(sum[:8])
}

func (l *Local) sanitizedBinary(ctx context.Context, sol model.Solution) (string, error) {
	key := sanitizedKey(sol)
	out := filepath.Join(l.BinDir, key+".san")
	if st, err := os.Stat(out); err == nil && st.Size() > 0 {
		return out, nil
	}
	if err := os.MkdirAll(l.BinDir, 0o755); err != nil {
		return "", err
	}
	src := filepath.Join(l.BinDir, key+".cpp")
	if err := os.WriteFile(src, []byte(sol.Source), 0o644); err != nil {
		return "", err
	}
	args := []string{"-O1", "-g", "-fsanitize=address,undefined", "-fno-omit-frame-pointer", "-fno-sanitize-recover=all",
		"-std=c++17", "-Wno-narrowing", "-Wno-c++11-narrowing", "-o", out, src}
	// Recovery is wanted: a report should list every problem the input
	// triggers, not stop at the first. ASan cannot recover from a bad access,
	// but UBSan can, so the flag is narrowed to what makes sense.
	args[4] = "-fsanitize-recover=undefined"
	cmd := exec.CommandContext(ctx, "g++", args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("sanitized build of %s: %v: %s", sol.Name, err, truncate(stderr.String(), 1000))
	}
	return out, nil
}

// compactSanitizer keeps the lines that name a problem and where it is, with
// the cache path replaced by "line", capped at n bytes, duplicates dropped.
func compactSanitizer(s, src string, n int) string {
	var b strings.Builder
	seen := map[string]bool{}
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.TrimSpace(ln)
		switch {
		case strings.Contains(ln, "runtime error:"),
			strings.HasPrefix(ln, "==") && strings.Contains(ln, "ERROR: AddressSanitizer"),
			strings.Contains(ln, "SUMMARY: AddressSanitizer"),
			strings.HasPrefix(ln, "READ of size"), strings.HasPrefix(ln, "WRITE of size"),
			strings.HasPrefix(ln, "#0 ") && strings.Contains(ln, ".cpp:"):
		default:
			continue
		}
		ln = strings.ReplaceAll(ln, src+":", "line ")
		if i := strings.Index(ln, "ERROR: AddressSanitizer"); i >= 0 {
			ln = ln[i+len("ERROR: "):]
			if j := strings.Index(ln, " on address"); j >= 0 {
				ln = ln[:j]
			}
		}
		if seen[ln] {
			continue
		}
		seen[ln] = true
		b.WriteString(ln)
		b.WriteByte('\n')
		if b.Len() > n {
			b.WriteString("…\n")
			break
		}
	}
	return b.String()
}

// compactDiagnostics strips the cache path from the compiler output and keeps
// only warning and error lines with their source excerpt, capped at n bytes.
func compactDiagnostics(s, src string, n int) string {
	var b strings.Builder
	keep := false
	for _, ln := range strings.Split(s, "\n") {
		ln = strings.ReplaceAll(ln, src+":", "line ")
		switch {
		case strings.Contains(ln, "warning:") || strings.Contains(ln, "error:"):
			keep = true
		case strings.HasPrefix(strings.TrimSpace(ln), "note:") || strings.HasPrefix(ln, "In file included") || strings.Contains(ln, "In function") || strings.Contains(ln, "In member function"):
			keep = false
		}
		if keep && strings.TrimSpace(ln) != "" {
			b.WriteString(ln)
			b.WriteByte('\n')
		}
		if b.Len() > n {
			b.WriteString("…\n")
			break
		}
	}
	return b.String()
}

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
// runs "g++ -std=c++17 -O2 -pipe -fmax-errors=3 solution.cpp -o program" with
// GNU g++ on Linux. -fmax-errors is omitted: it only caps how many errors are
// printed, and Apple's clang masquerading as g++ warns about it on every
// build, which would pollute the diagnostics shown to the model. On GNU g++ a
// narrowing conversion of a non-constant inside braces is only a warning;
// clang makes it an error, so the warning is disabled explicitly or a
// solution that compiles on the judge would be a CE here.
func CompileFlags(out, src string) []string {
	return []string{"-std=c++17", "-O2", "-pipe", "-Wno-narrowing", "-Wno-c++11-narrowing", src, "-o", out}
}

// Launcher returns a shell script that runs one seeded solution file
// (<base>.py or <base>.cpp next to the script) on stdin, compiling C++ once
// with the same flags the gate uses and running Python with the judge's
// arguments and environment. Model workspaces get one per solution so the
// model never guesses how a file is built or which interpreter runs it.
func Launcher(base, lang string) string {
	if lang == "cpp" {
		return "#!/bin/sh\n" +
			"d=$(cd \"$(dirname \"$0\")\" && pwd)\n" +
			"if [ ! -x \"$d/" + base + ".bin\" ] || [ \"$d/" + base + ".cpp\" -nt \"$d/" + base + ".bin\" ]; then\n" +
			"  g++ " + strings.Join(CompileFlags("$d/"+base+".bin", "$d/"+base+".cpp"), " ") + " || exit 97\n" +
			"fi\n" +
			"exec \"$d/" + base + ".bin\" \"$@\"\n"
	}
	return "#!/bin/sh\n" +
		"d=$(cd \"$(dirname \"$0\")\" && pwd)\n" +
		"exec env " + strings.Join(PythonEnv(), " ") + " " + PythonPath() + " " + strings.Join(PythonArgs("\"$d/"+base+".py\""), " ") + " \"$@\"\n"
}

// Run executes the solution once. Conclusive results are served from CacheDir
// when the same solution already ran on the same bytes under the same limits.
func (l *Local) Run(ctx context.Context, spec Spec) (model.RunResult, error) {
	if ctx.Err() != nil {
		return model.RunResult{}, ctx.Err()
	}
	if err := l.Prepare(ctx, spec.Sol); err != nil {
		if ctx.Err() != nil {
			return model.RunResult{}, ctx.Err()
		}
		return model.RunResult{Verdict: model.VerdictCE, Stderr: err.Error()}, nil
	}
	cacheKey := l.cacheKey(spec)
	if res, ok := l.cacheGet(cacheKey); ok {
		return res, nil
	}
	res, err := l.runOnce(ctx, spec)
	if err != nil {
		return model.RunResult{}, err
	}
	if ctx.Err() == nil {
		l.cachePut(cacheKey, spec, res)
	}
	return res, nil
}

// cacheKey identifies one execution: what ran, with which toolchain, on which
// bytes and under which limits. Empty when the cache is off or the input
// cannot be read, which simply skips the cache.
func (l *Local) cacheKey(spec Spec) string {
	if l.CacheDir == "" {
		return ""
	}
	input, err := os.ReadFile(spec.Input)
	if err != nil {
		return ""
	}
	h := sha256.New()
	fmt.Fprintf(h, "lang=%s\n", spec.Sol.Lang)
	switch spec.Sol.Lang {
	case "py":
		fmt.Fprintf(h, "python=%s args=-B env=%s\n", l.python(), strings.Join(PythonEnv(), " "))
	case "cpp":
		fmt.Fprintf(h, "g++=%s\n", strings.Join(CompileFlags("out", "src"), " "))
	}
	fmt.Fprintf(h, "limits=%d/%d/%d maxout=%d\n", spec.Limits.TimeMS, spec.Limits.TLMS, spec.Limits.MemoryMB, l.MaxOutputB)
	sum := sha256.Sum256([]byte(spec.Sol.Source))
	fmt.Fprintf(h, "source=%x\n", sum)
	sum = sha256.Sum256(input)
	fmt.Fprintf(h, "input=%x\n", sum)
	return hex.EncodeToString(h.Sum(nil)[:16])
}

func (l *Local) cacheGet(key string) (model.RunResult, bool) {
	if key == "" {
		return model.RunResult{}, false
	}
	raw, err := os.ReadFile(filepath.Join(l.CacheDir, key+".json"))
	if err != nil {
		return model.RunResult{}, false
	}
	var res model.RunResult
	if err := json.Unmarshal(raw, &res); err != nil || res.Verdict == "" {
		return model.RunResult{}, false
	}
	return res, true
}

// cachePut stores a conclusive result. Harness failures are never cached, and
// neither is a timeout whose CPU time stayed under the threshold: that is a
// process that was starved by the machine, not a property of the solution.
func (l *Local) cachePut(key string, spec Spec, res model.RunResult) {
	if key == "" {
		return
	}
	switch res.Verdict {
	case model.VerdictCE, model.VerdictError, "":
		return
	case model.VerdictTL:
		tlms := spec.Limits.TLMS
		if tlms <= 0 {
			tlms = spec.Limits.TimeMS
		}
		if res.CPUms < int64(tlms) {
			return
		}
	}
	if err := os.MkdirAll(l.CacheDir, 0o755); err != nil {
		return
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return
	}
	path := filepath.Join(l.CacheDir, key+".json")
	tmp := fmt.Sprintf("%s.%d.tmp", path, os.Getpid())
	if err := os.WriteFile(tmp, raw, 0o644); err != nil {
		return
	}
	_ = os.Rename(tmp, path)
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
		name, args = l.python(), PythonArgs(spec.Sol.Path)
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
	cmd.Env = append(os.Environ(), PythonEnv()...)

	start := time.Now()
	runErr := cmd.Run()
	wallms := time.Since(start).Milliseconds()

	res := model.RunResult{
		Stdout: stdout.String(),
		Stderr: stderr.String(),
		Wallms: wallms,
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	if cmd.ProcessState != nil {
		res.CPUms = cmd.ProcessState.UserTime().Milliseconds() + cmd.ProcessState.SystemTime().Milliseconds()
		res.ExitCode = cmd.ProcessState.ExitCode()
		res.PeakRSSMB = peakRSSMB(cmd.ProcessState)
	}

	switch {
	case spec.Limits.MemoryMB > 0 && res.PeakRSSMB > int64(spec.Limits.MemoryMB):
		// The judge enforces its memory limit by killing the process; here it is
		// measured after the fact, which is the same verdict one step later.
		res.Verdict = model.VerdictML
		res.Stderr = fmt.Sprintf("peak RSS %d MiB over the %d MiB limit\n%s", res.PeakRSSMB, spec.Limits.MemoryMB, res.Stderr)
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

// peakRSSMB reads the child's maximum resident set size from its rusage. Darwin
// reports it in bytes, Linux in kilobytes.
func peakRSSMB(st *os.ProcessState) int64 {
	ru, ok := st.SysUsage().(*syscall.Rusage)
	if !ok || ru == nil {
		return 0
	}
	if runtime.GOOS == "darwin" {
		return ru.Maxrss >> 20
	}
	return ru.Maxrss >> 10
}
