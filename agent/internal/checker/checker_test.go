package checker

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/model"
	"hackagent/internal/runner"
)

// fakeRunner answers Run by reading the input file and applying out to it, so a
// test can decide what "the reference solution prints" per sample.
type fakeRunner struct {
	out func(input string) string
}

func (f *fakeRunner) Prepare(context.Context, model.Solution) error { return nil }
func (f *fakeRunner) Name() string                                  { return "fake" }
func (f *fakeRunner) Run(_ context.Context, spec runner.Spec) (model.RunResult, error) {
	raw, err := os.ReadFile(spec.Input)
	if err != nil {
		return model.RunResult{}, err
	}
	return model.RunResult{Verdict: model.VerdictOK, Stdout: f.out(string(raw))}, nil
}

// toyTask: print the count and then the input numbers in any order.
func toyTask() model.Task {
	return model.Task{
		ID:         42,
		Title:      "Permute",
		Statement:  "Print n and then the n numbers in any order.\n\n## Формат вывода\n\nFirst line n, second line the numbers in any order.\n\n## Примеры\n",
		AnswerMode: model.AnswerMulti,
		Correct:    model.Solution{Name: "42-correct", Lang: "py"},
		Samples: []model.Sample{
			{Input: "3\n3 1 2", Output: "3\n1 2 3"},
			{Input: "4\n5 5 1 2", Output: "4\n1 2 5 5"},
		},
	}
}

// reversedRef prints the input numbers in reverse, a valid answer that differs
// from both sample outputs.
func reversedRef(input string) string {
	lines := strings.Split(strings.TrimSpace(input), "\n")
	nums := strings.Fields(lines[1])
	for i, j := 0, len(nums)-1; i < j; i, j = i+1, j-1 {
		nums[i], nums[j] = nums[j], nums[i]
	}
	return lines[0] + "\n" + strings.Join(nums, " ") + "\n"
}

const permutationChecker = `import sys
inp, ref, tgt = sys.argv[1:4]
try:
    toks = open(inp).read().split()
    n = int(toks[0]); nums = sorted(int(x) for x in toks[1:1 + n])
except Exception:
    print("bad input"); sys.exit(2)
try:
    lines = open(tgt).read().split("\n")
    lines = [l for l in lines if l.strip() != ""]
    if len(lines) != 2:
        print("expected two lines"); sys.exit(1)
    if int(lines[0]) != n:
        print("count differs"); sys.exit(1)
    got = sorted(int(x) for x in lines[1].split())
except Exception:
    print("malformed"); sys.exit(1)
if got != nums:
    print("not a permutation"); sys.exit(1)
print("ok"); sys.exit(0)
`

const permissiveChecker = `import sys
sys.exit(0)
`

const byteChecker = `import sys
inp, ref, tgt = sys.argv[1:4]
sys.exit(0 if open(ref).read() == open(tgt).read() else 1)
`

func requirePython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
}

func writeScript(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// setup seeds a workspace for the toy task and computes the reference outputs
// through a Synth with the fake runner, the way Ensure does.
func setup(t *testing.T, ref func(string) string) (*Synth, *agent.Workspace, []string) {
	t.Helper()
	requirePython(t)
	s := &Synth{Runner: &fakeRunner{out: ref}, Dir: t.TempDir()}
	ws, err := agent.NewWorkspace(filepath.Join(s.Dir, "work", "42"))
	if err != nil {
		t.Fatal(err)
	}
	if err := seedWorkspace(toyTask(), ws); err != nil {
		t.Fatal(err)
	}
	refs, err := s.referenceOutputs(context.Background(), toyTask(), ws)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeRefs(ws, refs); err != nil {
		t.Fatal(err)
	}
	return s, ws, refs
}

func TestValidateAcceptsPermutationChecker(t *testing.T) {
	_, ws, refs := setup(t, reversedRef)
	p := writeScript(t, ws.Root, "checker.py", permutationChecker)
	if err := validate(context.Background(), toyTask(), refs, p); err != nil {
		t.Fatalf("a correct checker must validate, got %v", err)
	}
}

func TestValidateRejectsPermissiveChecker(t *testing.T) {
	_, ws, refs := setup(t, reversedRef)
	p := writeScript(t, ws.Root, "checker.py", permissiveChecker)
	err := validate(context.Background(), toyTask(), refs, p)
	var ce *CaseError
	if !errors.As(err, &ce) {
		t.Fatalf("expected a CaseError, got %v", err)
	}
	if ce.Case != "sample 1 / empty" {
		t.Fatalf("the first negative case must catch it, got %q", ce.Case)
	}
}

func TestValidateRejectsByteComparisonOnReferenceCase(t *testing.T) {
	_, ws, refs := setup(t, reversedRef)
	p := writeScript(t, ws.Root, "checker.py", byteChecker)
	err := validate(context.Background(), toyTask(), refs, p)
	var ce *CaseError
	if !errors.As(err, &ce) {
		t.Fatalf("expected a CaseError, got %v", err)
	}
	if ce.Case != "sample 1 / reference" {
		t.Fatalf("a byte-for-byte checker must fail on the reference's own output, got %q", ce.Case)
	}
}

func TestValidateRejectsExitTwoOnNegative(t *testing.T) {
	_, ws, refs := setup(t, reversedRef)
	// Accepts anything non-empty, crashes with 2 on empty: a negative must exit
	// exactly 1, so this is rejected too.
	p := writeScript(t, ws.Root, "checker.py", `import sys
if open(sys.argv[3]).read() == "": sys.exit(2)
sys.exit(0)
`)
	err := validate(context.Background(), toyTask(), refs, p)
	var ce *CaseError
	if !errors.As(err, &ce) || ce.Case != "sample 1 / empty" || !strings.Contains(ce.Got, "exited 2") {
		t.Fatalf("exit 2 on a negative case must be reported, got %v", err)
	}
}

// TestHarnessAgreesWithValidate runs the seeded harness.py the model sees and
// checks that its verdicts match the Go validation for the same checkers.
func TestHarnessAgreesWithValidate(t *testing.T) {
	_, ws, _ := setup(t, reversedRef)
	harness := filepath.Join(ws.Root, "harness.py")
	run := func(body string) (string, int) {
		writeScript(t, ws.Root, "checker.py", body)
		cmd := exec.Command("python3", harness)
		cmd.Dir = ws.Root
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	out, code := run(permutationChecker)
	if code != 0 || strings.Contains(out, "FAIL") {
		t.Fatalf("harness must pass the correct checker:\n%s", out)
	}
	if !strings.Contains(out, "PASS sample 1 / drop-last-line") || !strings.Contains(out, "PASS sample 2 / first-token") {
		t.Fatalf("harness must run every case:\n%s", out)
	}
	out, code = run(permissiveChecker)
	if code == 0 || !strings.Contains(out, "FAIL sample 1 / empty") {
		t.Fatalf("harness must fail the permissive checker on the empty case:\n%s", out)
	}
	out, code = run(byteChecker)
	if code == 0 || !strings.Contains(out, "FAIL sample 1 / reference") {
		t.Fatalf("harness must fail the byte checker on the reference case:\n%s", out)
	}
}

func TestMutations(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"3\n1 2 3\n", "8\n1 2 3\n"},
		{"  -1 x\n", "  4 x\n"},
		{"Alt\nd\n", "Altx\nd\n"},
		{"0 2 2 2\n", "5 2 2 2\n"},
	} {
		got, ok := mutateFirstToken(tc.in)
		if !ok || got != tc.want {
			t.Fatalf("mutateFirstToken(%q) = %q, %v", tc.in, got, ok)
		}
	}
	if _, ok := mutateFirstToken("  \n"); ok {
		t.Fatal("no token must report false")
	}
	if got, ok := dropLastLine("a\nb\nc\n"); !ok || got != "a\nb\n" {
		t.Fatalf("dropLastLine = %q, %v", got, ok)
	}
	if _, ok := dropLastLine("only\n"); ok {
		t.Fatal("single line must report false")
	}
}

func TestRunExitCodes(t *testing.T) {
	requirePython(t)
	dir := t.TempDir()
	in := writeScript(t, dir, "in.txt", "1\n")
	ok, reason, err := Run(context.Background(), writeScript(t, dir, "zero.py", "print('fine')\n"), in, "a", "b")
	if err != nil || !ok || reason != "fine" {
		t.Fatalf("exit 0: ok=%v reason=%q err=%v", ok, reason, err)
	}
	ok, reason, err = Run(context.Background(), writeScript(t, dir, "one.py", "import sys\nprint('nope'); sys.exit(1)\n"), in, "a", "b")
	if err != nil || ok || reason != "nope" {
		t.Fatalf("exit 1: ok=%v reason=%q err=%v", ok, reason, err)
	}
	ok, _, err = Run(context.Background(), writeScript(t, dir, "two.py", "import sys\nsys.exit(2)\n"), in, "a", "b")
	if err == nil || ok {
		t.Fatalf("exit 2 must be an error, got ok=%v err=%v", ok, err)
	}
	ok, reason, err = Run(context.Background(), writeScript(t, dir, "crash.py", "raise ValueError('boom')\n"), in, "a", "b")
	if err != nil || ok || !strings.Contains(reason, "ValueError") {
		// Python exits 1 on an uncaught exception, which is a rejection with
		// the exception as the reason.
		t.Fatalf("crash: ok=%v reason=%q err=%v", ok, reason, err)
	}
	// The checker sees the files it was promised.
	p := writeScript(t, dir, "files.py", "import sys\nprint(open(sys.argv[1]).read().strip(), open(sys.argv[2]).read(), open(sys.argv[3]).read())\n")
	_, reason, err = Run(context.Background(), p, in, "REF", "TGT")
	if err != nil || reason != "1 REF TGT" {
		t.Fatalf("files: reason=%q err=%v", reason, err)
	}
}

func TestRunTimeout(t *testing.T) {
	requirePython(t)
	old := runTimeout
	runTimeout = 300 * time.Millisecond
	defer func() { runTimeout = old }()
	dir := t.TempDir()
	in := writeScript(t, dir, "in.txt", "1\n")
	slow := writeScript(t, dir, "slow.py", "import time\ntime.sleep(5)\n")
	start := time.Now()
	ok, _, err := Run(context.Background(), slow, in, "", "")
	if err == nil || ok || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("slow checker must time out, got ok=%v err=%v", ok, err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("timeout did not kill the checker")
	}
}

func TestEnsureSkipsUniqueAndUsesCache(t *testing.T) {
	requirePython(t)
	s := &Synth{Dir: t.TempDir(), Runner: &fakeRunner{out: reversedRef}}
	task := toyTask()
	task.AnswerMode = model.AnswerUnique
	if p, err := s.Ensure(context.Background(), task); p != "" || err != nil {
		t.Fatalf("unique answers need no checker, got %q %v", p, err)
	}
	task.AnswerMode = model.AnswerMulti
	if _, err := s.Ensure(context.Background(), task); err == nil {
		t.Fatal("without an LLM and no cache Ensure must fail")
	}
	cached := writeScript(t, s.Dir, "42.py", permutationChecker)
	p, err := s.Ensure(context.Background(), task)
	if err != nil || p != cached {
		t.Fatalf("cached checker must be returned, got %q %v", p, err)
	}
	if s.Cached(task) != cached {
		t.Fatal("Cached must see the file")
	}

	// A cached checker that no longer passes validation is quarantined, not
	// used: here the permissive one that accepts everything.
	writeScript(t, s.Dir, "42.py", permissiveChecker)
	if _, err := s.Ensure(context.Background(), task); err == nil {
		t.Fatal("a cached checker that fails validation must not be returned")
	}
	if _, err := os.Stat(cached + ".rejected"); err != nil {
		t.Fatal("the failing checker must be moved aside")
	}
}

func TestPromptsMentionContract(t *testing.T) {
	sys := systemPrompt()
	for _, want := range []string{"```tool", "exit 1", "exit 2", "harness.py", "finish"} {
		if !strings.Contains(sys, want) {
			t.Fatalf("system prompt lacks %q", want)
		}
	}
	tp := taskPrompt(toyTask())
	for _, want := range []string{"Формат вывода", "samples/2.out", "artifact \"checker.py\"", "<reference_output>"} {
		if !strings.Contains(tp, want) {
			t.Fatalf("task prompt lacks %q", want)
		}
	}
	fb := feedbackPrompt(&CaseError{Case: "sample 1 / empty", Want: "must exit 1", Got: "exit 0"}, agent.Event{}, 1)
	if !strings.Contains(fb, "sample 1 / empty") || !strings.Contains(fb, "(empty)") {
		t.Fatalf("feedback must name the case and show the target:\n%s", fb)
	}
}
