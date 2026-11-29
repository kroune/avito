package verify

import (
	"context"
	"errors"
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
		// The task's solutions are Python, so the calibrated margin is 2.11:
		// the judge's CPython runs faster than this machine's.
		{"clear timeout", 9000, true, false},
		{"over the limit but under the calibrated margin", 6000, false, true},
		{"borderline timeout", 4200, false, true},
		{"exactly at threshold", 4000, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRunner{byName: map[string]model.RunResult{
				"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
				"1-1":       {Verdict: model.VerdictTL, CPUms: tc.cpu},
			}}
			g := withSpec(&Gate{Runner: f, MinMargin: 1.4})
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
		g := withSpec(&Gate{Runner: f})
		res, err := g.Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "case_handcrafted", dir)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Accepted {
			t.Fatalf("%s should be accepted, got %q", verdict, res.Reason)
		}
	}
}

type cancelTargetRunner struct {
	fakeRunner
	cancel context.CancelFunc
}

func (r *cancelTargetRunner) Run(ctx context.Context, spec runner.Spec) (model.RunResult, error) {
	if spec.Sol.Name == "1-1" {
		r.cancel()
	}
	return r.fakeRunner.Run(ctx, spec)
}

func TestGateSkipsPairSolvedBeforeCheck(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "1\n")
	f := &fakeRunner{}
	g := withSpec(&Gate{Runner: f, AlreadyProven: func(int, string) bool { return true }})
	res, err := g.Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "gen_families", dir)
	if err != nil || res.Accepted || !strings.Contains(res.Reason, "already proven") {
		t.Fatalf("solved pair must be discarded: result=%+v err=%v", res, err)
	}
	if len(f.calls) != 0 {
		t.Fatalf("solved pair still ran solutions: %v", f.calls)
	}
}

func TestGateSkipsTargetWhenPairIsSolvedDuringReference(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "1\n")
	f := &fakeRunner{byName: map[string]model.RunResult{"1-correct": {Verdict: model.VerdictOK}}}
	checks := 0
	g := withSpec(&Gate{Runner: f, AlreadyProven: func(int, string) bool {
		checks++
		return checks > 1
	}})
	res, err := g.Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "gen_families", dir)
	if err != nil || res.Accepted {
		t.Fatalf("pair solved during reference produced a result: %+v %v", res, err)
	}
	if len(f.calls) != 1 || f.calls[0] != "1-correct" {
		t.Fatalf("target must not run after the pair is solved: %v", f.calls)
	}
}

func TestGateRejectsTargetResultAfterParentCancellation(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "1\n")
	ctx, cancel := context.WithCancel(context.Background())
	f := &cancelTargetRunner{
		fakeRunner: fakeRunner{byName: map[string]model.RunResult{
			"1-correct": {Verdict: model.VerdictOK},
			"1-1":       {Verdict: model.VerdictRE},
		}},
		cancel: cancel,
	}
	g := withSpec(&Gate{Runner: f})
	res, err := g.Check(ctx, testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "gen_families", dir)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("gate must return the parent cancellation, got result=%+v err=%v", res, err)
	}
	if res.Accepted {
		t.Fatal("a target killed by parent cancellation produced a proof")
	}
}

func TestGateRejectsReferenceFailure(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "1\n")
	f := &fakeRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictRE, Stderr: "IndexError"},
	}}
	g := withSpec(&Gate{Runner: f})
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
			g := withSpec(&Gate{Runner: f})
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
	g := withSpec(&Gate{Runner: f})
	task := testTask(model.AnswerUnique)
	task.Limits.MaxInputB = 10
	res, err := g.Check(context.Background(), task, task.Wrong[0], in, "gen_families", dir)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted || len(f.calls) != 0 {
		t.Fatal("oversized input must be rejected before anything runs")
	}
}

func TestGateNormalisesOnlyWhatTheJudgeIgnores(t *testing.T) {
	dir := t.TempDir()
	// Double spaces, a tab and leading blanks are accepted by the judge, so
	// they stay; CRLF and the trailing blank lines are the only changes.
	in := writeInput(t, dir, "  1   2\t3\r\n4\r\n  \n\n")
	f := &fakeRunner{byName: map[string]model.RunResult{"1-correct": {Verdict: model.VerdictOK}}}
	g := withSpec(&Gate{Runner: f})
	res, err := g.Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "gen_families", dir)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(res.Candidate.InputPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != "  1   2\t3\n4\n" {
		t.Fatalf("normalised form is %q: tokens and spacing must stay as submitted", string(raw))
	}
	if res.Candidate.Evidence.Canonical {
		t.Fatal("evidence must record that line endings were normalised")
	}
	// A file that is already in shape passes through byte for byte.
	in = writeInput(t, dir, "1 2\n3\n")
	res, err = g.Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "gen_families", dir)
	if err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(res.Candidate.InputPath); string(raw) != "1 2\n3\n" || !res.Candidate.Evidence.Canonical {
		t.Fatalf("clean input changed: %q canonical=%v", raw, res.Candidate.Evidence.Canonical)
	}
}

func TestGateRejectsJudgeForbiddenByteShapes(t *testing.T) {
	dir := t.TempDir()
	cases := []struct{ name, in, rule string }{
		{"bom", "\xef\xbb\xbf1 2\n", "BOM"},
		{"nul", "1 2\x00\n", "NUL"},
		{"non-ascii", "1 \xd1\x8f\n", "non-ASCII"},
		{"lone cr", "1\r2\n", "carriage return"},
		{"leading blank line", "\n1 2\n", "blank line 1"},
		{"blank line between", "1\n\n2\n", "blank line 2"},
		{"whitespace-only line between", "1\n \t\n2\n", "blank line 2"},
		{"blank run", "1" + strings.Repeat(" ", MaxBlankRun+1) + "2\n", "run of"},
		{"only whitespace", " \n\n", "no tokens"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := writeInput(t, dir, tc.in)
			f := &fakeRunner{}
			g := withSpec(&Gate{Runner: f})
			res, err := g.Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "gen_families", dir)
			if err != nil {
				t.Fatal(err)
			}
			if res.Accepted || len(f.calls) != 0 {
				t.Fatalf("forbidden shape must be rejected before anything runs: accepted=%v calls=%v", res.Accepted, f.calls)
			}
			if !strings.Contains(res.Reason, "byte rules") || !strings.Contains(res.Reason, tc.rule) {
				t.Fatalf("reason %q must name the judge's rule %q", res.Reason, tc.rule)
			}
		})
	}
}

// TestCppMarginIsLooser pins the other half of the calibration: the judge's
// C++ box is slower than this machine, so a local run at two thirds of the
// limit already predicts a judge timeout with the safety factor applied.
func TestCppMarginIsLooser(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "1 2\n")
	task := testTask(model.AnswerUnique)
	task.Wrong[0].Lang = "cpp"
	for _, tc := range []struct {
		cpu      int64
		accepted bool
	}{
		{2800, true},  // 0.70 of the 4000 ms limit, above the 0.65 required
		{2000, false}, // 0.50, below it
	} {
		f := &fakeRunner{byName: map[string]model.RunResult{
			"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
			"1-1":       {Verdict: model.VerdictTL, CPUms: tc.cpu},
		}}
		g := withSpec(&Gate{Runner: f})
		res, err := g.Check(context.Background(), task, task.Wrong[0], in, "gen_families", dir)
		if err != nil {
			t.Fatal(err)
		}
		if res.Accepted != tc.accepted {
			t.Fatalf("cpu %d: accepted=%v want %v (%s)", tc.cpu, res.Accepted, tc.accepted, res.Reason)
		}
	}
}

func TestMarginFor(t *testing.T) {
	if got := MarginFor("cpp"); got < 0.64 || got > 0.66 {
		t.Fatalf("cpp margin %.2f, want about 0.65", got)
	}
	if got := MarginFor("py"); got < 2.10 || got > 2.12 {
		t.Fatalf("py margin %.2f, want about 2.11", got)
	}
	if got := MarginFor("rust"); got != 1.4 {
		t.Fatalf("an unmeasured language must keep the conservative 1.4, got %.2f", got)
	}
	t.Setenv("HACK_JUDGE_RATIO", "cpp=1.0")
	if got := MarginFor("cpp"); got != SafetyFactor {
		t.Fatalf("override ignored: %.2f", got)
	}
}

func TestNormalize(t *testing.T) {
	cases := []struct {
		in, want string
		changed  bool
	}{
		{"1 2\n", "1 2\n", false},
		{"1  2\n\n\n", "1  2\n", true},
		{"1\t2\r\n3\r\n", "1\t2\n3\n", true},
		{"1\n2", "1\n2", false}, // a missing final newline is accepted by the judge, so it is kept
		{"1\n2\n\n", "1\n2\n", true},
		{"1 2 \n \n", "1 2 \n", true},
		{"007 -5\n", "007 -5\n", false},
		{"+\n", "+\n", false}, // string plus signs are task grammar, not a byte rule
	}
	for _, tc := range cases {
		got, changed, err := Normalize([]byte(tc.in))
		if err != nil {
			t.Fatalf("Normalize(%q): %v", tc.in, err)
		}
		if string(got) != tc.want || changed != tc.changed {
			t.Fatalf("Normalize(%q) = %q changed=%v, want %q %v", tc.in, got, changed, tc.want, tc.changed)
		}
	}
	for _, bad := range []string{"", "\n", "1\n\n2\n", "\r1\n", "\xff\n"} {
		if _, _, err := Normalize([]byte(bad)); err == nil {
			t.Fatalf("Normalize(%q) must fail", bad)
		}
	}
}

// paddedRunner answers RE on the exact bytes and OK once a blank line is
// appended, the way a Python solution that reads a missing line behaves.
type paddedRunner struct {
	fakeRunner
	paddedOut string
}

func (r *paddedRunner) Run(ctx context.Context, spec runner.Spec) (model.RunResult, error) {
	r.calls = append(r.calls, spec.Sol.Name)
	if spec.Sol.Name != "1-1" {
		return model.RunResult{Verdict: model.VerdictOK, Stdout: "\n"}, nil
	}
	raw, _ := os.ReadFile(spec.Input)
	if strings.HasSuffix(string(raw), "\n\n") {
		return model.RunResult{Verdict: model.VerdictOK, Stdout: r.paddedOut}, nil
	}
	return model.RunResult{Verdict: model.VerdictRE, Stderr: "EOFError: EOF when reading a line"}, nil
}

func TestGateDiscardsCrashTheJudgeWouldNotReproduce(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "0\n")
	// Judge-measured: the padded run matches the reference, so the crash
	// is not a proof.
	g := withSpec(&Gate{Runner: &paddedRunner{paddedOut: "\n"}})
	res, err := g.Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "case_handcrafted", dir)
	if err != nil {
		t.Fatal(err)
	}
	if res.Accepted || !strings.Contains(res.Reason, "trailing blank line") {
		t.Fatalf("EOF crash must not be a proof: accepted=%v reason=%q", res.Accepted, res.Reason)
	}
	// A crash that survives the padding is still a crash.
	f := &fakeRunner{byName: map[string]model.RunResult{"1-1": {Verdict: model.VerdictRE, Stderr: "segfault"}}}
	res, err = withSpec(&Gate{Runner: f}).Check(context.Background(), testTask(model.AnswerUnique), testTask(model.AnswerUnique).Wrong[0], in, "case_handcrafted", dir)
	if err != nil || !res.Accepted {
		t.Fatalf("real crash must stay a proof: %v %q", err, res.Reason)
	}
}
