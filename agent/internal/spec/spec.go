// Package spec synthesises, validates and runs task specs: one Python module
// per task, written by the model on top of the harness-owned speclib, that
// knows the statement's input format well enough to both validate an input
// and generate one. A spec is the testlib of a task: the fuzzer draws inputs
// from its generator, the gate asks its validator before anything runs, and
// the attacking model gets both so it can check its own cases.
//
// # Spec contract
//
// spec.py is a standard-library Python 3 module next to speclib.py defining
//
//	PROFILES                       ordered list of generator profile names
//	validate(data: bytes) -> (ok: bool, reason: str)
//	generate(seed: int, profile: str) -> bytes
//
// and ending in speclib.cli(validate, generate, PROFILES), so that
//
//	python3 spec.py validate <file>     exits 0 or 1 and prints the reason
//	python3 spec.py gen <seed> <profile> prints one input
//	python3 spec.py profiles            lists the profiles
//
// validate must use speclib.Reader, which enforces the judge's byte rules;
// spec.py adds the statement's ranges, counts and promises. generate must
// produce inputs that validate accepts and that the reference solution
// survives within the task's limits, varied by seed within each profile.
//
// A spec is accepted only after the mechanical floor in floor.go passes and,
// by default, an LLM arbiter failed to break it. Every rejection, from the
// floor, the arbiter or later from the fuzzer, is appended to
// <id>.failures.jsonl and shown to the writer of the next attempt.
package spec

import (
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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

// SpecLib is the harness-owned Python module every spec.py imports. It is
// written next to every installed spec and into every workspace that gets a
// spec, so the file on disk is always the one this binary knows.
//
//go:embed speclib.py
var SpecLib string

// SpecLibName is the file name speclib is installed under.
const SpecLibName = "speclib.py"

// RequiredProfiles must all appear in PROFILES, in this order of priority.
// The fuzzer drains them in this order: the cheap, sharp families first.
var RequiredProfiles = []string{"boundary_min", "boundary_max", "degenerate", "tiny", "small", "random", "max_size"}

const (
	maxFeedbackRounds = 3
	synthWall         = 8 * time.Minute
	artifactName      = "spec.py"
	contract          = "spec.py defines PROFILES, validate(data: bytes) -> (ok, reason) and generate(seed, profile) -> bytes on top of speclib and ends in speclib.cli(validate, generate, PROFILES). python3 spec.py validate <file> (or python3 spec.py <file>) exits 0 when the file satisfies every constraint and promise of the statement and the judge's byte rules, exits 1 with the reason on the first stdout line when it does not, and exits 2 only on a bug of the spec itself. python3 spec.py gen <seed> <profile> prints one input that validate accepts and that the author's solution survives within the limits."
	// FloorSeeds is how many seeds per profile the floor samples.
	FloorSeeds = 5
	// maxFailuresShown bounds the history echoed into the writer's prompt.
	maxFailuresShown = 12
)

// Synth produces validated specs with the agent loop and caches them.
type Synth struct {
	LLM      *llm.Client
	Runner   runner.Runner // runs the reference on generated inputs
	Dir      string        // cache dir, e.g. data/specs; files <taskID>.py, <taskID>.failures.jsonl
	Logf     func(string, ...any)
	MaxTurns int           // default 12
	Arbiter  synth.Arbiter // second opinion after the floor, on by default in the CLI
	// LastResult is the outcome of the most recent synthesis, for reports.
	LastResult synth.Result
}

// Failure is one recorded rejection of a spec: by the floor, by the arbiter
// or by the fuzzer when the reference failed on a generated input.
type Failure struct {
	Time    time.Time `json:"time"`
	Source  string    `json:"source"` // floor, arbiter, fuzz
	Attempt int       `json:"attempt,omitempty"`
	Case    string    `json:"case"`
	Want    string    `json:"want,omitempty"`
	Got     string    `json:"got,omitempty"`
	Profile string    `json:"profile,omitempty"`
	Seed    int       `json:"seed,omitempty"`
	Input   string    `json:"input,omitempty"` // clipped
}

// state is what Seed hands to the floor and the prompts: the failure history
// and the inputs a fresh spec must reject because the reference crashed on
// them.
type state struct {
	failures   []Failure
	mustReject []Failure
}

// Path returns where the cached spec of a task lives.
func (s *Synth) Path(taskID int) string {
	return filepath.Join(s.Dir, strconv.Itoa(taskID)+".py")
}

// FailuresPath returns the failure log of a task.
func (s *Synth) FailuresPath(taskID int) string {
	return filepath.Join(s.Dir, strconv.Itoa(taskID)+".failures.jsonl")
}

// Cached returns the cached spec path when the file exists, else "". It has
// the shape of verify.Gate.ValidatorFor.
func (s *Synth) Cached(t model.Task) string {
	p := s.Path(t.ID)
	if st, err := os.Stat(p); err == nil && st.Size() > 0 {
		return p
	}
	return ""
}

// Ensure returns the path of a validated spec for the task, synthesising it
// when the cache has none. A cached spec is re-validated by the floor on
// every call and needs no LLM when it passes.
func (s *Synth) Ensure(ctx context.Context, t model.Task) (string, error) {
	if len(t.Samples) == 0 {
		return "", fmt.Errorf("spec: task %d has no samples to validate against", t.ID)
	}
	if s.Runner == nil {
		return "", errors.New("spec: no runner")
	}
	if p := s.Cached(t); p != "" {
		if err := s.installLib(); err != nil {
			return "", err
		}
		err := s.floor(ctx, t, &state{}, p)
		if err == nil {
			return p, nil
		}
		var ce *synth.CaseError
		if !errors.As(err, &ce) {
			return "", err
		}
		bad := p + ".rejected"
		_ = os.Rename(p, bad)
		s.logf("spec: cached spec for task %d failed the floor (%v), moved to %s", t.ID, err, bad)
		s.recordFailure(t.ID, failureOf("floor", 0, ce))
	}
	return s.synthesise(ctx, t, nil)
}

// Resynth runs synthesis again after the fuzzer found the reference failing
// on a generated input, which is a bug of the spec: either generate broke a
// promise of the statement or it produced more than the reference can take.
// The failing input is recorded and, when the reference crashed on it, becomes
// a case the new validate must reject. The old spec stays installed until a
// new one passes.
func (s *Synth) Resynth(ctx context.Context, t model.Task, f Failure) (string, error) {
	f.Source = "fuzz"
	s.recordFailure(t.ID, f)
	var must []Failure
	if f.Got != "" && !strings.Contains(f.Got, string(model.VerdictTL)) {
		must = append(must, f)
	}
	return s.synthesise(ctx, t, must)
}

func (s *Synth) synthesise(ctx context.Context, t model.Task, mustReject []Failure) (string, error) {
	if s.LLM == nil {
		return "", errors.New("spec: no LLM client")
	}
	wsDir := filepath.Join(s.Dir, "work", strconv.Itoa(t.ID))
	res, err := synth.Run(ctx, s.options(), t, s.specWith(mustReject), wsDir)
	s.LastResult = res
	for i, rej := range res.Rejections {
		if strings.HasPrefix(rej, "case arbiter") {
			s.recordFailure(t.ID, Failure{Time: time.Now(), Source: "arbiter", Attempt: i + 1, Case: rej})
		}
	}
	if err != nil {
		return "", err
	}
	path, err := s.install(t, res.Artifact)
	if err != nil {
		return "", err
	}
	s.logf("[spec %d] installed %s (attempts %d, writer %d/%d tokens, arbiter %d/%d)",
		t.ID, path, res.Attempts, res.Usage.InputTokens, res.Usage.OutputTokens, res.Arbiter.InputTokens, res.Arbiter.OutputTokens)
	return path, nil
}

// Spec is the task spec as a synthesis spec: what to seed, what to ask, how
// to accept.
func (s *Synth) Spec() synth.Spec { return s.specWith(nil) }

func (s *Synth) specWith(mustReject []Failure) synth.Spec {
	return synth.Spec{
		Kind:     "spec",
		Artifact: artifactName,
		Contract: contract,
		Seed: func(_ context.Context, t model.Task, ws *agent.Workspace) (any, error) {
			st := &state{failures: s.loadFailures(t.ID), mustReject: mustReject}
			return st, seedWorkspace(t, ws, st)
		},
		System: systemPrompt,
		Task:   func(t model.Task, st any) string { return taskPrompt(t, st.(*state)) },
		Validate: func(ctx context.Context, t model.Task, st any, artifact string) error {
			err := s.floor(ctx, t, st.(*state), artifact)
			var ce *synth.CaseError
			if errors.As(err, &ce) {
				s.recordFailure(t.ID, failureOf("floor", 0, ce))
			}
			return err
		},
		Feedback: feedbackPrompt,
	}
}

func (s *Synth) options() synth.Options {
	turns := s.MaxTurns
	if turns <= 0 {
		turns = 12
	}
	return synth.Options{LLM: s.LLM, Logf: s.Logf, MaxTurns: turns, MaxRounds: maxFeedbackRounds, Wall: synthWall, Arbiter: s.Arbiter}
}

func (s *Synth) install(t model.Task, src string) (string, error) {
	raw, err := os.ReadFile(src)
	if err != nil {
		return "", err
	}
	if err := s.installLib(); err != nil {
		return "", err
	}
	dst := s.Path(t.ID)
	if err := os.WriteFile(dst, raw, 0o644); err != nil {
		return "", err
	}
	return dst, nil
}

// installLib writes the embedded speclib next to the specs. It is rewritten
// on every start so a spec always runs against the library of this binary.
func (s *Synth) installLib() error {
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(s.Dir, SpecLibName), []byte(SpecLib), 0o644)
}

// recordFailure appends one rejection to the task's failure log.
func (s *Synth) recordFailure(taskID int, f Failure) {
	if f.Time.IsZero() {
		f.Time = time.Now()
	}
	if len(f.Input) > 2000 {
		f.Input = f.Input[:2000] + "…"
	}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		return
	}
	fh, err := os.OpenFile(s.FailuresPath(taskID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer fh.Close()
	raw, err := json.Marshal(f)
	if err != nil {
		return
	}
	fh.Write(append(raw, '\n'))
}

// loadFailures returns the recorded failures of a task, oldest first.
func (s *Synth) loadFailures(taskID int) []Failure {
	raw, err := os.ReadFile(s.FailuresPath(taskID))
	if err != nil {
		return nil
	}
	var out []Failure
	for _, ln := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(ln) == "" {
			continue
		}
		var f Failure
		if json.Unmarshal([]byte(ln), &f) == nil {
			out = append(out, f)
		}
	}
	return out
}

func failureOf(source string, attempt int, ce *synth.CaseError) Failure {
	return Failure{Time: time.Now(), Source: source, Attempt: attempt, Case: ce.Case, Want: ce.Want, Got: ce.Got, Input: ce.Target}
}

func (s *Synth) logf(format string, args ...any) {
	if s.Logf != nil {
		s.Logf(format, args...)
	}
}
