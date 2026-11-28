package verify

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hackagent/internal/model"
	"hackagent/internal/runner"
)

type fakeRunner struct {
	byName map[string]model.RunResult
	calls  []string
}

func (f *fakeRunner) Prepare(context.Context, model.Solution) error { return nil }
func (f *fakeRunner) Name() string                                  { return "fake" }

func (f *fakeRunner) Run(_ context.Context, spec runner.Spec) (model.RunResult, error) {
	f.calls = append(f.calls, spec.Sol.Name)
	if r, ok := f.byName[spec.Sol.Name]; ok {
		return r, nil
	}
	return model.RunResult{Verdict: model.VerdictOK}, nil
}

func testTask(mode model.AnswerMode) model.Task {
	return model.Task{
		ID:         1,
		Limits:     model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256},
		AnswerMode: mode,
		Correct:    model.Solution{Name: "1-correct", Lang: "py"},
		Wrong:      []model.Solution{{Name: "1-1", Lang: "py"}},
	}
}

func writeInput(t *testing.T, dir, body string) string {
	t.Helper()
	p := filepath.Join(dir, "in.txt")
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGateAcceptsTimeoutOnlyAboveMargin(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "1 2\n")

	for _, tc := range []struct {
		name           string
		cpu            int64
		accepted       bool
		mentionsMargin bool
	}{
		{"clear timeout", 6000, true, false},
		{"borderline timeout", 4200, false, true},
		{"exactly at threshold", 4000, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRunner{byName: map[string]model.RunResult{
				"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
				"1-1":       {Verdict: model.VerdictTL, CPUms: tc.cpu},
			}}
			g := &Gate{Runner: f, MinMargin: 1.4, Repeats: 1}
			res, err := g.Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "gen_families", dir)
			if err != nil {
				t.Fatal(err)
			}
			if res.Accepted != tc.accepted {
				t.Fatalf("accepted=%v want %v (reason %q)", res.Accepted, tc.accepted, res.Reason)
			}
			if tc.mentionsMargin && !strings.Contains(res.Reason, "margin") {
				t.Fatalf("reason %q does not explain the margin", res.Reason)
			}
			if res.Accepted && res.Candidate.Score <= 100 {
				t.Fatalf("timeout candidates should score above 100, got %v", res.Candidate.Score)
			}
		})
	}
}

func TestGateAcceptsCrashes(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "1\n")
	for _, verdict := range []model.Verdict{model.VerdictRE, model.VerdictML} {
		f := &fakeRunner{byName: map[string]model.RunResult{
			"1-correct": {Verdict: model.VerdictOK},
			"1-1":       {Verdict: verdict, Stderr: "Traceback"},
		}}
		g := &Gate{Runner: f, Repeats: 1}
		res, err := g.Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "case_handcrafted", dir)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Accepted {
			t.Fatalf("%s should be accepted, got %q", verdict, res.Reason)
		}
	}
}

func TestGateRejectsReferenceFailure(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "1\n")
	f := &fakeRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictRE, Stderr: "IndexError"},
	}}
	g := &Gate{Runner: f, Repeats: 1}
	res, err := g.Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "case_handcrafted", dir)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted {
		t.Fatal("input on which the reference crashes must never be accepted")
	}
	if !strings.Contains(res.Reason, "reference") {
		t.Fatalf("reason %q should blame the reference", res.Reason)
	}
	if len(f.calls) != 1 {
		t.Fatalf("target must not run after a reference failure, calls: %v", f.calls)
	}
}

func TestGateAnswerModes(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "1\n")
	cases := []struct {
		name     string
		mode     model.AnswerMode
		got      string
		accepted bool
	}{
		{"unique answers differ", model.AnswerUnique, "7", true},
		{"unique answers equal", model.AnswerUnique, "1", false},
		{"multi answers differ", model.AnswerMulti, "7", false},
		{"unknown treated as multi", model.AnswerUnknown, "7", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRunner{byName: map[string]model.RunResult{
				"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
				"1-1":       {Verdict: model.VerdictOK, Stdout: tc.got},
			}}
			g := &Gate{Runner: f, Repeats: 1}
			task := testTask(tc.mode)
			res, err := g.Check(context.Background(), task, task.Wrong[0], in, "gen_families", dir)
			if err != nil {
				t.Fatal(err)
			}
			if res.Accepted != tc.accepted {
				t.Fatalf("accepted=%v want %v (reason %q)", res.Accepted, tc.accepted, res.Reason)
			}
			if res.Accepted && res.Candidate.Evidence.TargetVerdict != model.VerdictWA {
				t.Fatalf("an accepted answer difference must be recorded as WA, got %s", res.Candidate.Evidence.TargetVerdict)
			}
		})
	}
}

func TestGateSizeLimit(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, strings.Repeat("1 ", 100))
	f := &fakeRunner{}
	g := &Gate{Runner: f, Repeats: 1, MaxInputBytes: 10}
	res, err := g.Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "gen_families", dir)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted || len(f.calls) != 0 {
		t.Fatal("oversized input must be rejected before anything runs")
	}
}

func TestGateCanonicalisesInput(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "  1   2  \n\n\n3\n\n")
	f := &fakeRunner{byName: map[string]model.RunResult{"1-correct": {Verdict: model.VerdictOK}}}
	g := &Gate{Runner: f, Repeats: 1}
	res, err := g.Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "gen_families", dir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(res.Candidate.InputPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "1 2\n3\n" {
		t.Fatalf("canonical form is %q", string(raw))
	}
	if res.Candidate.Evidence.Canonical {
		t.Fatal("evidence must record that the input had to be rewritten")
	}
}

func TestCanonicalize(t *testing.T) {
	cases := []struct{ in, want string }{
		{"1 2\n", "1 2\n"},
		{"1  2\n\n\n", "1 2\n"},
		{"\n\n1\t2\r\n\r\n", "1 2\n"},
		{"1\n2", "1\n2\n"},
		{"", ""},
	}
	for _, tc := range cases {
		got, changed := Canonicalize(tc.in)
		if got != tc.want {
			t.Fatalf("Canonicalize(%q) = %q want %q", tc.in, got, tc.want)
		}
		if changed != (tc.in != tc.want) {
			t.Fatalf("Canonicalize(%q) changed=%v", tc.in, changed)
		}
	}
}
