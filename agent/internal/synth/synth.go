// Package synth is the generate-and-validate loop shared by every program the
// system asks the model to write: a checker for multi-answer tasks, an input
// validator for the statement's constraints, and whatever comes next. One
// agent session writes the artifact, a mechanical floor of acceptance cases
// decides, and failures go back to the same session with the evidence. An
// optional Arbiter runs after the floor and may reject with a counterexample.
package synth

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/llm"
	"hackagent/internal/model"
)

// Spec describes one kind of artifact and how it is accepted.
type Spec struct {
	Kind     string // "checker", "validator": log prefix and cache directory name
	Artifact string // file the model is asked to produce, e.g. "checker.py"
	// Contract states, for a reviewer that did not write the artifact, how it
	// is invoked and what each exit code means.
	Contract string

	// Seed writes everything the model may read into the workspace (statement,
	// samples, reference outputs, a harness) and returns opaque state that
	// Validate and the prompts receive back.
	Seed func(ctx context.Context, t model.Task, ws *agent.Workspace) (any, error)
	// System and Task produce the two opening messages of the session.
	System func() string
	Task   func(t model.Task, state any) string
	// Validate is the mechanical floor: nil accepts, a *CaseError names the
	// first failing acceptance case. Any other error is a harness failure.
	Validate func(ctx context.Context, t model.Task, state any, artifact string) error
	// Feedback renders a rejection for the next turn of the session.
	Feedback func(verr error, ev agent.Event, round int) string
}

// CaseError names the acceptance case an artifact failed.
type CaseError struct {
	Case   string // e.g. "sample 1 / first-token", or "arbiter"
	Want   string // the rule the case enforces
	Got    string // observed behaviour
	Target string // the input or output the artifact saw, for the feedback
}

func (e *CaseError) Error() string {
	return fmt.Sprintf("case %s: want %s, got %s", e.Case, e.Want, e.Got)
}

// Arbiter reviews an artifact that already passed the floor. Nil accepts; a
// *CaseError rejects with a counterexample the loop feeds back to the writer.
// Implementations report their own token usage through the returned Usage.
type Arbiter interface {
	Review(ctx context.Context, t model.Task, spec Spec, state any, artifact string, wsDir string) (llm.Usage, error)
}

// Options configures one synthesis run.
type Options struct {
	LLM       *llm.Client
	Logf      func(string, ...any)
	MaxTurns  int // agent turns per step, default 10
	MaxRounds int // feedback rounds after the first attempt, default 3
	// MaxAttempts, when positive, is an exact cap on full attempts and
	// overrides MaxRounds (1 means no feedback retry). Zero preserves the
	// historical MaxRounds behavior for other synthesis kinds.
	MaxAttempts int
	Wall        time.Duration // wall clock per agent step, default 6 minutes
	Arbiter     Arbiter       // optional second opinion after the floor
	// MaxInputTokens caps the input tokens of the whole synthesis session.
	// Input cost is quadratic in turns because every call re-sends the
	// conversation, so a session that degenerates into tiny repeated replies
	// must be stopped by spend, not only by turn count. Default 120k.
	MaxInputTokens int
}

// Result is what a run produced, including its cost, so that two
// configurations can be compared on the same task.
type Result struct {
	Artifact string // path inside the workspace
	Attempts int
	Usage    llm.Usage // writer session
	Arbiter  llm.Usage // arbiter, when configured
	// Rejections lists every reason an attempt was sent back, floor and
	// arbiter alike, in order.
	Rejections []string
}

// Run executes the loop in wsDir, which it recreates. It returns the artifact
// path inside the workspace on success; the caller decides where to install it.
func Run(ctx context.Context, o Options, t model.Task, spec Spec, wsDir string) (Result, error) {
	var res Result
	if o.LLM == nil {
		return res, errors.New(spec.Kind + ": no LLM client")
	}
	if spec.Seed == nil || spec.Validate == nil || spec.System == nil || spec.Task == nil || spec.Feedback == nil {
		return res, errors.New(spec.Kind + ": incomplete spec")
	}
	maxRounds := o.MaxRounds
	if o.MaxAttempts > 0 {
		maxRounds = o.MaxAttempts - 1
	} else if maxRounds <= 0 {
		maxRounds = 3
	}
	wall := o.Wall
	if wall <= 0 {
		wall = 6 * time.Minute
	}
	maxTurns := o.MaxTurns
	if maxTurns <= 0 {
		maxTurns = 10
	}
	maxInput := o.MaxInputTokens
	if maxInput <= 0 {
		// Three full attempts of 12 turns fit; the old 120k ended the second
		// attempt after three turns with "last turn" notices.
		maxInput = 400_000
	}

	if err := os.RemoveAll(wsDir); err != nil {
		return res, err
	}
	ws, err := agent.NewWorkspace(wsDir)
	if err != nil {
		return res, err
	}
	state, err := spec.Seed(ctx, t, ws)
	if err != nil {
		return res, err
	}

	loop := &agent.Loop{
		LLM:            o.LLM,
		Tools:          ws.Tools(),
		WorkDir:        ws.Root,
		MaxTurns:       maxTurns,
		MaxWall:        wall,
		MaxInputTokens: maxInput,
		Log:            o.Logf,
		Hook:           agent.TranscriptHook(filepath.Join(wsDir, "transcript.jsonl")),
	}
	sess := agent.NewSession(loop, spec.System(), spec.Task(t, state))

	logf(o, "[%s %d] synthesising, model %s", spec.Kind, t.ID, o.LLM.Model())
	ev, err := sess.Step(ctx)
	for round := 0; ; round++ {
		res.Attempts = round + 1
		res.Usage = sess.Usage()
		if err != nil {
			return res, fmt.Errorf("%s: task %d: %w", spec.Kind, t.ID, err)
		}
		cand, verr := LocateArtifact(ws, ev, spec.Artifact)
		if verr == nil {
			verr = spec.Validate(ctx, t, state, cand)
		}
		if verr == nil && o.Arbiter != nil {
			var used llm.Usage
			used, verr = o.Arbiter.Review(ctx, t, spec, state, cand, wsDir+"-arbiter")
			res.Arbiter.InputTokens += used.InputTokens
			res.Arbiter.OutputTokens += used.OutputTokens
			if verr == nil {
				logf(o, "[%s %d] arbiter accepted attempt %d", spec.Kind, t.ID, round+1)
			}
		}
		if verr == nil {
			res.Artifact = cand
			logf(o, "[%s %d] validated on attempt %d", spec.Kind, t.ID, round+1)
			return res, nil
		}
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		var ce *CaseError
		if !errors.As(verr, &ce) {
			// Not a verdict on the artifact but a failure of ours: do not spend
			// the model's rounds on it.
			return res, fmt.Errorf("%s: task %d: %w", spec.Kind, t.ID, verr)
		}
		res.Rejections = append(res.Rejections, verr.Error())
		logf(o, "[%s %d] attempt %d rejected: %v", spec.Kind, t.ID, round+1, verr)
		if round >= maxRounds {
			return res, fmt.Errorf("%s: task %d failed validation after %d attempts: %w", spec.Kind, t.ID, round+1, verr)
		}
		ev, err = sess.Continue(ctx, spec.Feedback(verr, ev, round+1))
	}
}

// LocateArtifact resolves the file the session declared final, falling back to
// the spec's artifact name when the session ended without finish.
func LocateArtifact(ws *agent.Workspace, ev agent.Event, fallback string) (string, error) {
	name := strings.TrimSpace(ev.Artifact)
	if name == "" {
		name = fallback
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

func logf(o Options, format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}
