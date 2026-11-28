package verify

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"hackagent/internal/model"
	"hackagent/internal/runner"
)

// TestRealTimeoutIsMeasuredNotGuessed runs a real Python busy loop through the
// real runner and checks that a timeout verdict carries the measured CPU time,
// which is the quantity the margin rule is built on.
func TestRealTimeoutIsMeasuredNotGuessed(t *testing.T) {
	if testing.Short() {
		t.Skip("slow")
	}
	dir := t.TempDir()
	slow := filepath.Join(dir, "slow.py")
	os.WriteFile(slow, []byte("n=int(input())\nx=0\nwhile True:\n    x+=1\n"), 0o644)
	ref := filepath.Join(dir, "ref.py")
	os.WriteFile(ref, []byte("print(int(input()))\n"), 0o644)
	in := filepath.Join(dir, "in.txt")
	os.WriteFile(in, []byte("5\n"), 0o644)

	l := runner.NewLocal(filepath.Join(dir, "bin"), dir)
	l.CPUPaddingMS = 300
	g := &Gate{Runner: l, Repeats: 2, MinMargin: 1.0}
	task := model.Task{
		ID:         1,
		Limits:     model.Limits{TimeMS: 200, TLMS: 400},
		AnswerMode: model.AnswerUnique,
		Correct:    model.Solution{Name: "c", Lang: "py", Path: ref, Source: "x"},
	}
	target := model.Solution{Name: "w", Lang: "py", Path: slow, Source: "y"}
	res, err := g.Check(context.Background(), task, target, in, "gen_tl_worstcase", dir)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Accepted {
		t.Fatalf("busy loop was not accepted: %q", res.Reason)
	}
	ev := res.Candidate.Evidence
	if ev.TargetVerdict != model.VerdictTL || ev.TargetCPUMs < 400 {
		t.Fatalf("evidence %+v", ev)
	}
	if ev.Margin < 1.0 {
		t.Fatalf("margin %.2f", ev.Margin)
	}
}
