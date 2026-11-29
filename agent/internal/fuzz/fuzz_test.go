package fuzz

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"hackagent/internal/model"
	"hackagent/internal/runner"
	"hackagent/internal/sched"
	"hackagent/internal/spec"
	"hackagent/internal/store"
	"hackagent/internal/verify"
)

// fakeRunner decides by solution name and, for the reference, by the input:
// the reference crashes when the first value exceeds refCrashAbove.
type fakeRunner struct {
	byName        map[string]model.RunResult
	refCrashAbove int
}

func (f *fakeRunner) Prepare(context.Context, model.Solution) error { return nil }
func (f *fakeRunner) Name() string                                  { return "fake" }
func (f *fakeRunner) Run(_ context.Context, sp runner.Spec) (model.RunResult, error) {
	raw, _ := os.ReadFile(sp.Input)
	if sp.Sol.Name == "1-correct" && f.refCrashAbove > 0 {
		first := strings.Fields(string(raw))
		if n, _ := strconv.Atoi(first[0]); n > f.refCrashAbove {
			return model.RunResult{Verdict: model.VerdictRE, Stderr: "boom"}, nil
		}
	}
	if r, ok := f.byName[sp.Sol.Name]; ok {
		return r, nil
	}
	return model.RunResult{Verdict: model.VerdictOK, Stdout: "1"}, nil
}

func task() model.Task {
	return model.Task{
		ID:         1,
		Limits:     model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256},
		AnswerMode: model.AnswerUnique,
		Correct:    model.Solution{Name: "1-correct", Lang: "py", Source: "print(1)"},
		Samples:    []model.Sample{{Input: "89 20 41 1 11", Output: "2 3"}},
		Wrong: []model.Solution{
			{Name: "1-1", Lang: "py", Source: "print(1)"},
			{Name: "1-2", Lang: "py", Source: "crash"},
			{Name: "1-3", Lang: "py", Source: "print(1)"},
		},
	}
}

func setup(t *testing.T, run *fakeRunner) (*Fuzzer, *store.Store) {
	t.Helper()
	dir := t.TempDir()
	sp := &spec.Synth{Runner: run, Dir: filepath.Join(dir, "specs")}
	if err := os.MkdirAll(sp.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	installTaskSpec(t, sp, spec.GoodSpec)
	st, err := store.Open(filepath.Join(dir, "breakers"))
	if err != nil {
		t.Fatal(err)
	}
	gate := &verify.Gate{Runner: run, MinMargin: 1.4, ValidatorFor: sp.Cached, Validate: spec.Validate}
	f := &Fuzzer{Spec: sp, Gate: gate, Store: st, WorkDir: filepath.Join(dir, "work"), MaxInputs: 40, HeadStart: 50 * time.Millisecond, Logf: t.Logf, Sched: sched.New(2, 1)}
	return f, st
}

func installTaskSpec(t *testing.T, sp *spec.Synth, body string) string {
	t.Helper()
	source := filepath.Join(t.TempDir(), "spec.cpp")
	if err := os.WriteFile(source, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	path, err := sp.Install(context.Background(), task(), source)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestFuzzProvesSiblingWithoutModel(t *testing.T) {
	run := &fakeRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-1":       {Verdict: model.VerdictOK, Stdout: "1"},
		"1-2":       {Verdict: model.VerdictRE, Stderr: "IndexError"},
		"1-3":       {Verdict: model.VerdictWA, Stdout: "9"},
	}}
	f, st := setup(t, run)
	if err := st.Append(model.Candidate{TaskID: 1, Target: "1-3", Strategy: "earlier", Accepted: true, Score: 80, InputSHA: "old", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ready := make(chan struct{})
	started := time.Now()
	f.Run(context.Background(), task(), ready)
	select {
	case <-ready:
	default:
		t.Fatal("ready must be closed when the fuzzer finishes")
	}
	best, ok := st.Best(1, "1-2")
	if !ok || best.Strategy != "fuzz:boundary_min" || best.Artifact != "fuzz" || best.Evidence.TargetVerdict != model.VerdictRE {
		t.Fatalf("1-2 not proven by the first profile: %+v ok=%v", best, ok)
	}
	if !strings.HasPrefix(best.Hypothesis, "fuzzer profile boundary_min seed 0") {
		t.Fatalf("hypothesis %q", best.Hypothesis)
	}
	if raw, err := os.ReadFile(best.InputPath); err != nil || !strings.Contains(best.InputPath, "inputs") || len(raw) == 0 {
		t.Fatalf("proof input not persisted: %q %v", best.InputPath, err)
	}
	if _, ok := st.Best(1, "1-1"); ok {
		t.Fatal("a solution that agrees with the reference must not get a proof")
	}
	if b, _ := st.Best(1, "1-3"); b.Strategy != "earlier" {
		t.Fatalf("an already proven pair was re-gated: %+v", b)
	}
	status := f.Status(1)
	snap := status.Snapshot("1-1")
	if snap.Running || snap.TaskProofs != 1 || len(snap.Profiles) != len(spec.RequiredProfiles) {
		t.Fatalf("snapshot %+v", snap)
	}
	tried, survived := snap.Total()
	if tried == 0 || survived != tried {
		t.Fatalf("1-1 survived %d of %d tried", survived, tried)
	}
	if produced, _, proofs := status.Counts(); produced == 0 || produced > 40 || proofs != 1 {
		t.Fatalf("produced %d proofs %d", produced, proofs)
	}
	if time.Since(started) > 30*time.Second {
		t.Fatal("fuzzing a toy spec must be quick")
	}
}

func TestFuzzReferenceFailureFeedsBackIntoTheSpec(t *testing.T) {
	// Values above 100 crash the reference: boundary_max, random and max_size
	// are spec bugs; boundary_min, tiny and small (values up to 100) are safe.
	// Degenerate may hit either side and is deliberately not classified here.
	run := &fakeRunner{refCrashAbove: 100, byName: map[string]model.RunResult{
		"1-1": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-2": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-3": {Verdict: model.VerdictOK, Stdout: "1"},
	}}
	f, _ := setup(t, run)
	f.MaxResynth = 2
	var resynths []spec.Failure
	f.Resynth = func(_ context.Context, _ model.Task, fl spec.Failure) (string, error) {
		resynths = append(resynths, fl)
		return "", context.DeadlineExceeded // synthesis failed, keep the old spec
	}
	f.Run(context.Background(), task(), nil)
	if len(resynths) != 2 {
		t.Fatalf("re-synthesis must run at most twice per task, ran %d", len(resynths))
	}
	if resynths[0].Profile != "boundary_max" || !strings.Contains(resynths[0].Got, "RE") || resynths[0].Input == "" {
		t.Fatalf("first failing case %+v", resynths[0])
	}
	snap := f.Status(1).Snapshot("1-1")
	if snap.RefFailures < 3 {
		t.Fatalf("every bad profile must be counted as a reference failure: %+v", snap)
	}
	for _, p := range snap.Profiles {
		switch p.Name {
		case "boundary_min", "tiny", "small":
			if p.Tried == 0 {
				t.Fatalf("good profile %s was not drained: %+v", p.Name, p)
			}
		case "boundary_max", "random", "max_size":
			if p.Tried != 0 {
				t.Fatalf("bad profile %s must be skipped after its first reference failure: %+v", p.Name, p)
			}
		}
	}
	raw, err := os.ReadFile(f.Spec.FailuresPath(1))
	if err != nil || strings.Count(string(raw), "\n") < 2 {
		t.Fatalf("failures must be recorded for the next synthesis: %q %v", raw, err)
	}
}

func TestGenerationFailuresAreRecordedAndRepaired(t *testing.T) {
	run := &fakeRunner{byName: map[string]model.RunResult{}}
	f, _ := setup(t, run)
	installTaskSpec(t, f.Spec, spec.ImpossibleSpec)
	f.MaxResynth = 2
	var failures []spec.Failure
	f.Resynth = func(_ context.Context, _ model.Task, failure spec.Failure) (string, error) {
		failures = append(failures, failure)
		return "", context.DeadlineExceeded
	}
	f.Run(context.Background(), task(), nil)
	if len(failures) != 2 || !strings.Contains(failures[0].Case, "/ generate") || !strings.Contains(failures[0].Got, "64 attempts") {
		t.Fatalf("generation failures must reach bounded resynthesis: %+v", failures)
	}
	raw, err := os.ReadFile(f.Spec.FailuresPath(1))
	if err != nil || !strings.Contains(string(raw), "/ generate") {
		t.Fatalf("generation failure was not persisted: %s %v", raw, err)
	}
}

func TestValidationFailureAlsoFeedsRepairWithCurrentBytes(t *testing.T) {
	run := &fakeRunner{byName: map[string]model.RunResult{}}
	f, _ := setup(t, run)
	installTaskSpec(t, f.Spec, spec.DriftSpec)
	f.MaxResynth = 1
	f.MaxInputs = 20
	var failures []spec.Failure
	f.Resynth = func(_ context.Context, _ model.Task, failure spec.Failure) (string, error) {
		failures = append(failures, failure)
		return "", context.DeadlineExceeded
	}
	f.Run(context.Background(), task(), nil)
	if len(failures) != 1 || !strings.Contains(failures[0].Case, "tiny") || !strings.Contains(failures[0].Case, "/ validate") {
		t.Fatalf("validation disagreement must invoke resynthesis: %+v", failures)
	}
	if !strings.HasPrefix(failures[0].Input, "0 ") {
		t.Fatalf("current failing bytes must be visible: %+v", failures[0])
	}
}

func TestServerSolvedAndTargetExecutionNeverRepairSpec(t *testing.T) {
	for _, tc := range []struct {
		name   string
		solved bool
		byName map[string]model.RunResult
	}{
		{"server solved", true, map[string]model.RunResult{}},
		{"target CE", false, map[string]model.RunResult{
			"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
			"1-1":       {Verdict: model.VerdictCE},
			"1-2":       {Verdict: model.VerdictError},
			"1-3":       {Verdict: model.VerdictCE},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := &fakeRunner{byName: tc.byName}
			f, _ := setup(t, run)
			f.MaxInputs = 1
			if tc.solved {
				f.Gate.AlreadyProven = func(int, string) bool { return true }
			}
			calls := 0
			f.Resynth = func(context.Context, model.Task, spec.Failure) (string, error) {
				calls++
				return "", errors.New("must not be called")
			}
			f.Run(context.Background(), task(), nil)
			if calls != 0 {
				t.Fatalf("non-input outcome triggered %d spec repairs", calls)
			}
		})
	}
}

func TestSuccessfulGenerationRepairRetriesReplacement(t *testing.T) {
	run := &fakeRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-1":       {Verdict: model.VerdictOK, Stdout: "1"},
		"1-2":       {Verdict: model.VerdictRE},
		"1-3":       {Verdict: model.VerdictOK, Stdout: "1"},
	}}
	f, st := setup(t, run)
	installTaskSpec(t, f.Spec, spec.ImpossibleSpec)
	f.MaxResynth = 1
	f.MaxInputs = 1
	repairs := 0
	f.Resynth = func(context.Context, model.Task, spec.Failure) (string, error) {
		repairs++
		return installTaskSpec(t, f.Spec, spec.GoodSpec), nil
	}
	f.Run(context.Background(), task(), nil)
	if repairs != 1 {
		t.Fatalf("repairs=%d", repairs)
	}
	best, ok := st.Best(1, "1-2")
	if !ok || best.Strategy != "fuzz:boundary_min" {
		t.Fatalf("replacement generator was not retried into a candidate: %+v ok=%v", best, ok)
	}
	if produced, _, _ := f.Status(1).Counts(); produced != 1 {
		t.Fatalf("replacement produced %d inputs, want 1", produced)
	}
}

func TestReadyClosesAfterHeadStartWhileFuzzerKeepsRunning(t *testing.T) {
	run := &fakeRunner{byName: map[string]model.RunResult{}}
	f, _ := setup(t, run)
	f.HeadStart = 10 * time.Millisecond
	f.MaxInputs = 300
	ready := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { f.Run(ctx, task(), ready); close(done) }()
	select {
	case <-ready:
	case <-time.After(20 * time.Second):
		t.Fatal("ready must close after the head start")
	}
	if !f.Status(1).Snapshot("1-1").Running {
		t.Fatal("the fuzzer must keep running after the head start")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("fuzzer must stop on cancellation")
	}
}
