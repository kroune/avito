// Package validator synthesises, validates and runs input validators: one
// Python script per task that decides whether an input file satisfies every
// constraint of the statement.
//
// # Validator contract
//
// A validator is a standard-library Python 3 program invoked as
//
//	python3 validator.py <input_file>
//
// It exits 0 when the input satisfies every constraint of the statement, 1
// when it does not, with the first stdout line naming the violated constraint,
// and 2 only on an internal error of its own. Garbage, truncation, extra
// content and out-of-range values are violations (exit 1), never crashes. It
// must be deterministic and finish within a few seconds on inputs of the
// largest size the statement allows.
//
// The judge's own validator is hidden and there is one attempt per pair, so an
// input that breaks a constraint burns the attempt. A validator written by the
// model is accepted only after the mechanical floor in validate.go passes:
// the model's own opinion is not evidence.
package validator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/llm"
	"hackagent/internal/model"
	"hackagent/internal/runner"
	"hackagent/internal/synth"
)

// Synth produces validated input validators with the agent loop and caches
// them.
type Synth struct {
	LLM *llm.Client
	// Runner is not needed by the floor, which runs only the validator itself;
	// it is kept so the pipeline constructs this synth like checker.Synth and
	// so a future case can consult the reference solution.
	Runner   runner.Runner
	Dir      string // cache dir, e.g. data/validators; file <taskID>.py
	Logf     func(string, ...any)
	MaxTurns int           // default 10
	Arbiter  synth.Arbiter // optional second opinion after the mechanical floor
	// LastResult is the outcome of the most recent synthesis, for reports.
	LastResult synth.Result
}

const (
	// maxFeedbackRounds is how many times a failing validation is reported back
	// to the model before synthesis gives up.
	maxFeedbackRounds = 3
	// synthWall caps one model step of the synthesis.
	synthWall = 6 * time.Minute
	// artifactName is the file the model is asked to produce.
	artifactName = "validator.py"
	// contract is the one-paragraph statement of the interface, shown to the
	// writer, to an arbiter and in the spec.
	contract = "python3 validator.py <input_file>: exit 0 when the input satisfies every constraint of the statement, exit 1 when it does not (the first stdout line names the violated constraint), exit 2 only on the validator's own internal error. Garbage, truncated or oversized input is a violation (exit 1), never a crash."
)

// runTimeout caps one validator execution. Validation treats a slower
// validator as failed. It is a variable so that tests can shorten it.
var runTimeout = 10 * time.Second

// Path returns where the cached validator of a task lives.
func (s *Synth) Path(taskID int) string {
	return filepath.Join(s.Dir, strconv.Itoa(taskID)+".py")
}

// Cached returns the cached validator path when the file exists, else "". It
// has the shape of verify.Gate.ValidatorFor.
func (s *Synth) Cached(t model.Task) string {
	p := s.Path(t.ID)
	if st, err := os.Stat(p); err == nil && st.Size() > 0 {
		return p
	}
	return ""
}

// Ensure returns the path of a validated validator for the task, synthesising
// it when the cache has none. Every task needs one, so there is no mode gate.
// A cached file is re-validated on every call and needs no LLM when it passes.
func (s *Synth) Ensure(ctx context.Context, t model.Task) (string, error) {
	if len(t.Samples) == 0 {
		return "", fmt.Errorf("validator: task %d has no samples to validate against", t.ID)
	}
	if p := s.Cached(t); p != "" {
		// A cached validator is re-validated on every start: the floor may
		// have tightened since it was written, and a validator that fails it
		// can wave through an input the judge rejects.
		err := validate(ctx, t, nil, p)
		if err == nil {
			return p, nil
		}
		var ce *synth.CaseError
		if !errors.As(err, &ce) {
			// A cancelled context or a harness failure says nothing about the
			// file; do not quarantine a validator over it.
			return "", err
		}
		bad := p + ".rejected"
		_ = os.Rename(p, bad)
		s.logf("validator: cached validator for task %d failed validation (%v), moved to %s", t.ID, err, bad)
	}
	if s.LLM == nil {
		return "", errors.New("validator: no LLM client")
	}

	wsDir := filepath.Join(s.Dir, "work", strconv.Itoa(t.ID))
	res, err := synth.Run(ctx, s.options(), t, s.Spec(), wsDir)
	s.LastResult = res
	if err != nil {
		return "", err
	}
	path, err := s.install(t, res.Artifact)
	if err != nil {
		return "", err
	}
	s.logf("[validator %d] installed %s (attempts %d, writer %d/%d tokens, arbiter %d/%d)",
		t.ID, path, res.Attempts, res.Usage.InputTokens, res.Usage.OutputTokens, res.Arbiter.InputTokens, res.Arbiter.OutputTokens)
	return path, nil
}

// Spec is the validator as a synthesis spec: what to seed, what to ask, how to
// accept. The floor needs no state beyond the task, so Seed returns nil.
func (s *Synth) Spec() synth.Spec {
	return synth.Spec{
		Kind:     "validator",
		Artifact: artifactName,
		Contract: contract,
		Seed: func(_ context.Context, t model.Task, ws *agent.Workspace) (any, error) {
			return nil, seedWorkspace(t, ws)
		},
		System:   systemPrompt,
		Task:     func(t model.Task, _ any) string { return taskPrompt(t) },
		Validate: validate,
		Feedback: feedbackPrompt,
	}
}

func (s *Synth) options() synth.Options {
	return synth.Options{LLM: s.LLM, Logf: s.Logf, MaxTurns: s.MaxTurns, MaxRounds: maxFeedbackRounds, Wall: synthWall, Arbiter: s.Arbiter}
}

func (s *Synth) install(t model.Task, src string) (string, error) {
	raw, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return "", err
	}
	dst := s.Path(t.ID)
	if err := os.WriteFile(dst, raw, 0o644); err != nil {
		return "", err
	}
	return dst, nil
}

func (s *Synth) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}

// Run executes a validator on an input file. ok is true when the input is
// accepted; reason is the validator's first stdout line, or the last stderr
// line when stdout is empty. An exit code other than 0 or 1, a timeout or a
// failure to start is reported as err, never as a verdict. It has the shape of
// verify.Gate.Validate.
func Run(ctx context.Context, validatorPath, inputPath string) (ok bool, reason string, err error) {
	o, err := execute(ctx, validatorPath, inputPath)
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
		return false, reason, fmt.Errorf("validator exited %d: %s", o.code, reason)
	}
}

// outcome is one validator execution as the floor sees it: Run folds it into
// a verdict, the floor also wants to know whether exit 1 was a decision or an
// uncaught exception.
type outcome struct {
	code   int
	reason string
	// crashed is set when the process died of an uncaught Python exception:
	// CPython exits 1 then, which Run cannot tell from a deliberate rejection.
	crashed bool
}

// tracebackMarker is the first line CPython prints for an uncaught exception.
const tracebackMarker = "Traceback (most recent call last)"

// execute runs the validator once. err is set only for a timeout, a cancelled
// context or a process that did not start; any exit code is in the outcome.
func execute(ctx context.Context, validatorPath, inputPath string) (outcome, error) {
	var o outcome
	absValidator, err := filepath.Abs(validatorPath)
	if err != nil {
		return o, err
	}
	absIn, err := filepath.Abs(inputPath)
	if err != nil {
		return o, err
	}
	dir, err := os.MkdirTemp("", "validator-")
	if err != nil {
		return o, err
	}
	defer os.RemoveAll(dir)

	cctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, runner.PythonPath(), absValidator, absIn)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PYTHONHASHSEED=0", "PYTHONDONTWRITEBYTECODE=1")
	var stdout, stderr limited
	stdout.limit, stderr.limit = 16<<10, 16<<10
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	o.reason = reasonOf(stdout.String(), stderr.String())

	if cctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return o, fmt.Errorf("validator timed out after %s", runTimeout)
	}
	if ctx.Err() != nil {
		return o, ctx.Err()
	}
	if cmd.ProcessState == nil {
		return o, fmt.Errorf("validator did not start: %v", runErr)
	}
	o.code = cmd.ProcessState.ExitCode()
	o.crashed = o.code == 1 && strings.Contains(stderr.String(), tracebackMarker)
	return o, nil
}

// reasonOf picks the one line worth keeping: the validator's own first stdout
// line, else the last stderr line, which for a traceback names the exception.
func reasonOf(stdout, stderr string) string {
	if ln := firstLine(stdout); ln != "" {
		return ln
	}
	lines := strings.Split(strings.TrimSpace(stderr), "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if ln := strings.TrimSpace(lines[i]); ln != "" {
			return clip(ln, 200)
		}
	}
	return ""
}

func firstLine(s string) string {
	for _, ln := range strings.Split(s, "\n") {
		if ln = strings.TrimSpace(ln); ln != "" {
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
