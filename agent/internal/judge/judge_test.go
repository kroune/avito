package judge

import (
	"archive/zip"
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"hackagent/internal/model"
	"hackagent/internal/runner"
)

// write puts a Python solution on disk so the real local runner can run it.
func write(t *testing.T, dir, name, body string) model.Solution {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return model.Solution{Name: strings.TrimSuffix(name, ".py"), Lang: "py", Path: p, Source: body}
}

func newJudge(t *testing.T) *Judge {
	t.Helper()
	dir := t.TempDir()
	correct := write(t, dir, "1-correct.py", "a,b=map(int,input().split())\nprint(a+b)\n")
	wrong := write(t, dir, "1-1.py", "a,b=map(int,input().split())\nprint(a-b if a>5 else a+b)\n")
	crash := write(t, dir, "1-2.py", "a,b=map(int,input().split())\nprint(a+b)\nassert a<100\n")
	task := model.Task{
		ID: 1, Title: "sum", AnswerMode: model.AnswerUnique,
		Limits:  model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256},
		Correct: correct,
		Wrong:   []model.Solution{wrong, crash},
	}
	local := runner.NewLocal(filepath.Join(dir, "bin"), dir)
	local.CPUPaddingMS = 500
	return &Judge{
		Tasks: []model.Task{task}, Runner: local,
		ValidatorFor: func(model.Task) string { return "/fixture/task.spec" },
		Validate: func(_ context.Context, _, input string) (bool, string, error) {
			raw, err := os.ReadFile(input)
			if err != nil {
				return false, "read", err
			}
			if strings.HasPrefix(string(raw), "+") {
				return false, "numeric plus sign", nil
			}
			return true, "ok", nil
		},
	}
}

func TestVerdicts(t *testing.T) {
	j := newJudge(t)
	ctx := context.Background()
	for _, tc := range []struct {
		name, input, verdict string
	}{
		{"1-1.in", "1 2\n", VerdictNoHack},        // below the bug's branch
		{"1-1.in", "7 2\n", VerdictHack},          // wrong answer
		{"1-2.in", "200 1\n", VerdictHack},        // assertion, RE
		{"1-1.in", "+1 2\n", VerdictInvalid},      // plus sign, byte rule
		{"1-1.in", "\n1 2\n", VerdictInvalid},     // leading blank line
		{"1-9.in", "1 2\n", VerdictInvalid},       // unknown solution
		{"nonsense.txt", "1 2\n", VerdictInvalid}, // bad name
		{"1-1.in", "1 2 ", VerdictNoHack},         // trailing blank, accepted shape
	} {
		got := j.File(ctx, tc.name, []byte(tc.input))
		if got.Verdict != tc.verdict {
			t.Errorf("%s %q: verdict %q (%s), want %q", tc.name, tc.input, got.Verdict, got.Detail, tc.verdict)
		}
	}
}

func TestJudgeUsesTaskInputLimit(t *testing.T) {
	j := newJudge(t)
	j.Tasks[0].Limits.MaxInputB = 5
	got := j.File(context.Background(), "1-1.in", []byte("12 34\n"))
	if got.Verdict != VerdictInvalid || !strings.Contains(got.Detail, "statement limit is 5") {
		t.Fatalf("oversized task input was not invalid: %+v", got)
	}
	j.Tasks[0].Limits.MaxInputB = 6
	got = j.File(context.Background(), "1-1.in", []byte("12 34\n"))
	if got.Verdict != VerdictHack {
		t.Fatalf("the same bytes must be judged under the new task's own cap: %+v", got)
	}
}

func TestZipAndServer(t *testing.T) {
	j := newJudge(t)
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	for name, body := range map[string]string{"1-1.in": "7 2\n", "1-2.in": "1 2\n", "sub/1-1.in": "7 2\n"} {
		w, _ := zw.Create(name)
		w.Write([]byte(body))
	}
	zw.Close()
	results, err := j.Zip(context.Background(), buf.Bytes())
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]string{}
	for _, r := range results {
		byName[r.Name] = r.Verdict
	}
	if byName["1-1.in"] != VerdictHack || byName["1-2.in"] != VerdictNoHack {
		t.Fatalf("zip verdicts %+v", byName)
	}
	if byName["sub/1-1.in"] != VerdictInvalid {
		t.Fatalf("a nested file must be invalid, got %+v", byName)
	}
}
