package verify

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"hackagent/internal/model"
)

func writeChecker(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestGateUsesCheckerForMultiAnswer(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
	dir := t.TempDir()
	in := writeInput(t, dir, "1\n")
	accepts := writeChecker(t, dir, "accepts.py", "import sys\nprint('looks valid')\nsys.exit(0)\n")
	rejects := writeChecker(t, dir, "rejects.py", "import sys\nprint('row sums differ')\nsys.exit(1)\n")
	broken := writeChecker(t, dir, "broken.py", "import sys\nprint('cannot decide')\nsys.exit(2)\n")

	cases := []struct {
		name     string
		checker  string
		got      string
		accepted bool
		reason   string // substring of Reason when rejected
		notes    string // substring of Notes when accepted
	}{
		{"checker rejects target", rejects, "7", true, "", "checker rejected target output: row sums differ"},
		{"checker accepts target", accepts, "7", false, "checker accepts the target's output", ""},
		{"checker errors", broken, "7", false, "checker failed: checker exited 2: cannot decide", ""},
		{"no checker path keeps refusal", "", "7", false, "without a checker", ""},
		{"same answer never reaches the checker", rejects, "1", false, "same answer", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeRunner{byName: map[string]model.RunResult{
				"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
				"1-1":       {Verdict: model.VerdictOK, Stdout: tc.got},
			}}
			g := &Gate{Runner: f, Repeats: 1, CheckerFor: func(model.Task) string { return tc.checker }}
			task := testTask(model.AnswerMulti)
			res, err := g.Check(context.Background(), task, task.Wrong[0], in, "gen_families", dir)
			if err != nil {
				t.Fatal(err)
			}
			if res.Accepted != tc.accepted {
				t.Fatalf("accepted=%v want %v (reason %q)", res.Accepted, tc.accepted, res.Reason)
			}
			if tc.accepted {
				if res.Candidate.Evidence.TargetVerdict != model.VerdictWA {
					t.Fatalf("verdict %s, want WA", res.Candidate.Evidence.TargetVerdict)
				}
				if res.Candidate.Score != 75 {
					t.Fatalf("score %v, want 75", res.Candidate.Score)
				}
				if !strings.Contains(res.Candidate.Notes, tc.notes) {
					t.Fatalf("notes %q lack %q", res.Candidate.Notes, tc.notes)
				}
				return
			}
			if !strings.Contains(res.Reason, tc.reason) {
				t.Fatalf("reason %q lacks %q", res.Reason, tc.reason)
			}
		})
	}
}

func TestGateCheckerNotUsedForUniqueAnswers(t *testing.T) {
	dir := t.TempDir()
	in := writeInput(t, dir, "1\n")
	called := false
	f := &fakeRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-1":       {Verdict: model.VerdictOK, Stdout: "7"},
	}}
	g := &Gate{Runner: f, Repeats: 1, CheckerFor: func(model.Task) string { called = true; return "/nonexistent.py" }}
	task := testTask(model.AnswerUnique)
	res, err := g.Check(context.Background(), task, task.Wrong[0], in, "gen_families", dir)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Accepted || res.Candidate.Score != 80 || called {
		t.Fatalf("unique answers are compared by tokens, got accepted=%v score=%v checker called=%v", res.Accepted, res.Candidate.Score, called)
	}
}
