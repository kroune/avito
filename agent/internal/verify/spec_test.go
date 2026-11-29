package verify

import (
	"context"
	"errors"
	"strings"
	"testing"

	"hackagent/internal/model"
)

// withSpec gives gate unit tests an explicit valid-spec fixture. Production
// has no such bypass and wires spec.Synth.Cached plus spec.Validate.
func withSpec(g *Gate) *Gate {
	g.ValidatorFor = func(model.Task) string { return "/fixture/task.spec" }
	g.Validate = func(context.Context, string, string) (bool, string, error) { return true, "ok", nil }
	return g
}

func TestGateUsesEachTasksOwnInputLimit(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "1 2 3\n") // six bytes
	runner := &fakeRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-1":       {Verdict: model.VerdictRE},
	}}
	g := withSpec(&Gate{Runner: runner})
	small := testTask(model.AnswerUnique)
	small.Limits.MaxInputB = 5
	res, err := g.Check(context.Background(), small, small.Wrong[0], in, "test", dir)
	if err != nil || res.Accepted || res.Kind != RejectInputSize || len(runner.calls) != 0 {
		t.Fatalf("small-cap task: accepted=%v kind=%s calls=%v err=%v", res.Accepted, res.Kind, runner.calls, err)
	}
	large := testTask(model.AnswerUnique)
	large.ID = 2
	large.Limits.MaxInputB = 6
	res, err = g.Check(context.Background(), large, large.Wrong[0], in, "test", dir)
	if err != nil || !res.Accepted || res.Kind != RejectNone {
		t.Fatalf("larger-cap task must be independent: %+v err=%v", res, err)
	}
}

func TestGateTargetExecutionFailurePreservesEvidence(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "1\n")
	runner := &fakeRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-1":       {Verdict: model.VerdictCE},
	}}
	g := withSpec(&Gate{Runner: runner})
	task := testTask(model.AnswerUnique)
	res, err := g.Check(context.Background(), task, task.Wrong[0], in, "test", dir)
	if err != nil || res.Accepted || res.Kind != RejectTargetExecution {
		t.Fatalf("accepted=%v kind=%s err=%v", res.Accepted, res.Kind, err)
	}
	ev := res.Candidate.Evidence
	if ev.InputValid != "ok" || ev.RefVerdict != model.VerdictOK || ev.TargetVerdict != model.VerdictCE {
		t.Fatalf("accumulated evidence was discarded: %+v", ev)
	}
}

func TestGateFailsClosedWithoutWorkingSpec(t *testing.T) {
	for _, tc := range []struct {
		name      string
		configure func(*Gate)
		want      string
	}{
		{"not configured", func(*Gate) {}, "not configured"},
		{"missing", func(g *Gate) {
			g.ValidatorFor = func(model.Task) string { return "" }
			g.Validate = func(context.Context, string, string) (bool, string, error) { return true, "ok", nil }
		}, "no working"},
		{"execution error", func(g *Gate) {
			withSpec(g)
			g.Validate = func(context.Context, string, string) (bool, string, error) {
				return false, "exit 2", errors.New("spec validate exited 2")
			}
		}, "failed closed"},
		{"invalid", func(g *Gate) {
			withSpec(g)
			g.Validate = func(context.Context, string, string) (bool, string, error) {
				return false, "out of range", nil
			}
		}, "violates the statement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			in := writeInput(t, dir, "1 2\n")
			runner := &fakeRunner{byName: map[string]model.RunResult{
				"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
				"1-1":       {Verdict: model.VerdictRE},
			}}
			g := &Gate{Runner: runner}
			tc.configure(g)
			task := testTask(model.AnswerUnique)
			res, err := g.Check(context.Background(), task, task.Wrong[0], in, "test", dir)
			if err != nil || res.Accepted || !strings.Contains(res.Reason, tc.want) {
				t.Fatalf("accepted=%v reason=%q err=%v", res.Accepted, res.Reason, err)
			}
			if len(runner.calls) != 0 {
				t.Fatalf("solutions ran without a valid spec: %v", runner.calls)
			}
		})
	}
}
