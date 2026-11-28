// Package checker synthesises, validates and runs output checkers for problems
// whose correct answer is not unique.
//
// # Checker contract
//
// A checker is a standard-library Python 3 program invoked as
//
//	python3 checker.py <input> <reference_output> <target_output>
//
// It reads the three files and exits 0 when the target output is a correct
// answer for that input, 1 when it is not, and 2 on its own internal error or
// when it cannot decide. Stdout or stderr may carry a one-line reason. It must
// be deterministic and finish within a few seconds on inputs of the stated
// size. It may use the reference output as a hint, for example to learn the
// optimal cost, but it must not require the target output to equal the
// reference byte for byte.
//
// A checker written by the model is accepted only after the mechanical
// validation in validate.go passes: the model's own opinion is not evidence.
package checker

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
)

// Synth produces validated checkers with the agent loop and caches them.
type Synth struct {
	LLM      *llm.Client
	Runner   runner.Runner // to produce reference outputs for samples when needed
	Dir      string        // cache dir, e.g. data/checkers; file <taskID>.py
	Logf     func(string, ...any)
	MaxTurns int // default 10
}

const (
	// maxFeedbackRounds is how many times a failing validation is reported back
	// to the model before synthesis gives up.
	maxFeedbackRounds = 3
	// synthWall caps one model step of the synthesis.
	synthWall = 6 * time.Minute
	// artifactName is the file the model is asked to produce.
	artifactName = "checker.py"
)

// runTimeout caps one checker execution. Validation treats a slower checker as
// failed. It is a variable so that tests can shorten it.
var runTimeout = 10 * time.Second

// Path returns where the cached checker of a task lives.
func (s *Synth) Path(taskID int) string {
	return filepath.Join(s.Dir, strconv.Itoa(taskID)+".py")
}

// Cached returns the cached checker path when the file exists, else "". It has
// the shape of verify.Gate.CheckerFor.
func (s *Synth) Cached(t model.Task) string {
	p := s.Path(t.ID)
	if st, err := os.Stat(p); err == nil && st.Size() > 0 {
		return p
	}
	return ""
}

// NeedsChecker mirrors the gate: unique answers are compared by tokens, every
// other mode refuses output differences until a checker exists.
func NeedsChecker(t model.Task) bool {
	return t.AnswerMode == model.AnswerMulti || t.AnswerMode == model.AnswerUnknown
}

// Ensure returns the path of a validated checker for the task, synthesising it
// when the cache has none. It returns ("", nil) when the task has a unique
// answer (no checker needed), and an error when synthesis failed validation.
func (s *Synth) Ensure(ctx context.Context, t model.Task) (string, error) {
	if !NeedsChecker(t) {
		return "", nil
	}
	if s.Runner == nil {
		return "", errors.New("checker: no runner")
	}
	if len(t.Samples) == 0 {
		return "", fmt.Errorf("checker: task %d has no samples to validate against", t.ID)
	}
	if p := s.Cached(t); p != "" {
		// A cached checker is re-validated on every start: the rules may have
		// tightened since it was written, and a checker that fails them is
		// worse than none because it can manufacture proofs.
		refs, err := s.referenceOutputs(ctx, t, nil)
		if err != nil {
			return "", err
		}
		if err := validate(ctx, t, refs, p); err != nil {
			bad := p + ".rejected"
			_ = os.Rename(p, bad)
			s.logf("checker: cached checker for task %d failed validation (%v), moved to %s", t.ID, err, bad)
		} else {
			return p, nil
		}
	}
	if s.LLM == nil {
		return "", errors.New("checker: no LLM client")
	}

	wsDir := filepath.Join(s.Dir, "work", strconv.Itoa(t.ID))
	if err := os.RemoveAll(wsDir); err != nil {
		return "", err
	}
	ws, err := agent.NewWorkspace(wsDir)
	if err != nil {
		return "", err
	}
	if err := seedWorkspace(t, ws); err != nil {
		return "", err
	}
	refs, err := s.referenceOutputs(ctx, t, ws)
	if err != nil {
		return "", err
	}
	if err := writeRefs(ws, refs); err != nil {
		return "", err
	}

	loop := &agent.Loop{
		LLM:      s.LLM,
		Tools:    ws.Tools(),
		MaxTurns: s.MaxTurns,
		MaxWall:  synthWall,
		Log:      s.Logf,
		Hook:     transcriptHook(filepath.Join(wsDir, "transcript.jsonl")),
	}
	sess := agent.NewSession(loop, systemPrompt(), taskPrompt(t))

	s.logf("[checker %d] synthesising, model %s", t.ID, s.LLM.Model())
	ev, err := sess.Step(ctx)
	for round := 0; ; round++ {
		if err != nil {
			return "", fmt.Errorf("checker: task %d: %w", t.ID, err)
		}
		cand, verr := locateArtifact(ws, ev)
		if verr == nil {
			verr = validate(ctx, t, refs, cand)
		}
		if verr == nil {
			path, err := s.install(t, cand)
			if err != nil {
				return "", err
			}
			s.logf("[checker %d] validated on attempt %d: %s", t.ID, round+1, path)
			return path, nil
		}
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		s.logf("[checker %d] attempt %d rejected: %v", t.ID, round+1, verr)
		if round >= maxFeedbackRounds {
			return "", fmt.Errorf("checker: task %d failed validation after %d attempts: %w", t.ID, round+1, verr)
		}
		ev, err = sess.Continue(ctx, feedbackPrompt(verr, ev, round+1))
	}
}

// locateArtifact resolves the file the session declared final, falling back to
// checker.py when the session ended without finish.
func locateArtifact(ws *agent.Workspace, ev agent.Event) (string, error) {
	name := strings.TrimSpace(ev.Artifact)
	if name == "" {
		name = artifactName
	}
	path, err := ws.Resolve(name)
	if err != nil {
		return "", &CaseError{Case: "artifact", Want: "a file inside the workspace", Got: err.Error()}
	}
	st, err := os.Stat(path)
	if err != nil || st.Size() == 0 {
		got := "missing"
		if err == nil {
			got = "empty"
		}
		if ev.Err != "" {
			got += " (" + ev.Err + ")"
		}
		return "", &CaseError{Case: "artifact", Want: name + " present and non-empty", Got: got}
	}
	return path, nil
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

// Run executes a checker. ok is true when the target output is accepted. The
// reference and target outputs are contents, not paths: Run writes them to a
// private temporary directory for the duration of the call. An exit code other
// than 0 or 1, a timeout or a failure to start is reported as err, never as a
// verdict.
func Run(ctx context.Context, checkerPath, inputPath, refOut, targetOut string) (ok bool, reason string, err error) {
	absChecker, err := filepath.Abs(checkerPath)
	if err != nil {
		return false, "", err
	}
	absIn, err := filepath.Abs(inputPath)
	if err != nil {
		return false, "", err
	}
	dir, err := os.MkdirTemp("", "checker-")
	if err != nil {
		return false, "", err
	}
	defer os.RemoveAll(dir)
	refPath := filepath.Join(dir, "ref.out")
	tgtPath := filepath.Join(dir, "target.out")
	if err := os.WriteFile(refPath, []byte(refOut), 0o644); err != nil {
		return false, "", err
	}
	if err := os.WriteFile(tgtPath, []byte(targetOut), 0o644); err != nil {
		return false, "", err
	}

	cctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, runner.PythonPath(), absChecker, absIn, refPath, tgtPath)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "PYTHONHASHSEED=0", "PYTHONDONTWRITEBYTECODE=1")
	var stdout, stderr limited
	stdout.limit, stderr.limit = 16<<10, 16<<10
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	runErr := cmd.Run()
	reason = reasonOf(stdout.String(), stderr.String())

	if cctx.Err() == context.DeadlineExceeded && ctx.Err() == nil {
		return false, reason, fmt.Errorf("checker timed out after %s", runTimeout)
	}
	if ctx.Err() != nil {
		return false, reason, ctx.Err()
	}
	if cmd.ProcessState == nil {
		return false, reason, fmt.Errorf("checker did not start: %v", runErr)
	}
	switch code := cmd.ProcessState.ExitCode(); code {
	case 0:
		return true, reason, nil
	case 1:
		return false, reason, nil
	default:
		if reason == "" {
			reason = "no message"
		}
		return false, reason, fmt.Errorf("checker exited %d: %s", code, reason)
	}
}

// reasonOf picks the one line worth keeping: the checker's own first stdout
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
