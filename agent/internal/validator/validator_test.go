package validator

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

// fakeRunner stands in for the reference runner. The floor never calls it;
// it only proves the Synth is wired like checker.Synth.
type fakeRunner struct{}

func (f *fakeRunner) Prepare(context.Context, model.Solution) error { return nil }
func (f *fakeRunner) Name() string                                  { return "fake" }
func (f *fakeRunner) Run(_ context.Context, spec runner.Spec) (model.RunResult, error) {
	raw, err := os.ReadFile(spec.Input)
	if err != nil {
		return model.RunResult{}, err
	}
	return model.RunResult{Verdict: model.VerdictOK, Stdout: string(raw)}, nil
}

// toyTask: a count n in 1..5 on the first line, then n integers in 1..10 on
// the second line.
func toyTask() model.Task {
	return model.Task{
		ID:         42,
		Title:      "Permute",
		Statement:  "Print the numbers in any order.\n\n## Формат ввода\n\nFirst line n (1 ≤ n ≤ 5), second line n integers in 1..10.\n\n## Формат вывода\n\nThe numbers.\n\n## Примеры\n",
		AnswerMode: model.AnswerMulti,
		Correct:    model.Solution{Name: "42-correct", Lang: "py", Source: "print(open(0).read())\n"},
		Samples: []model.Sample{
			{Input: "3\n3 1 2", Output: "1 2 3"},
			{Input: "4\n5 5 1 2", Output: "1 2 5 5"},
		},
	}
}

// strictValidator checks the toy format line by line and never raises.
const strictValidator = `import re
import sys


def fail(msg):
    print(msg)
    sys.exit(1)


try:
    data = open(sys.argv[1], "rb").read()
except Exception as e:
    print("cannot read input: %s" % e)
    sys.exit(2)
try:
    text = data.decode("ascii")
except UnicodeDecodeError:
    fail("non-ascii bytes")
lines = text.split("\n")
if lines and lines[-1] == "":
    lines = lines[:-1]
if len(lines) != 2:
    fail("expected exactly 2 lines, got %d" % len(lines))
if not re.fullmatch(r"[1-9][0-9]*", lines[0]):
    fail("first line is not a positive integer")
if len(lines[0]) > 1 or int(lines[0]) > 5:
    fail("n out of range")
n = int(lines[0])
toks = lines[1].split()
if len(toks) != n:
    fail("expected %d numbers, got %d" % (n, len(toks)))
for t in toks:
    if not re.fullmatch(r"[1-9][0-9]*", t) or len(t) > 2 or int(t) > 10:
        fail("number out of range: %s" % t[:20])
print("ok")
sys.exit(0)
`

const permissiveValidator = `import sys
sys.exit(0)
`

// exitTwoValidator is strict enough for every case except that it treats an
// unparsable token as its own error, which is the checker habit the floor
// must unlearn.
const exitTwoValidator = `import sys
toks = open(sys.argv[1]).read().split()
if not toks:
    print("empty"); sys.exit(1)
try:
    n = int(toks[0])
except ValueError:
    print("cannot parse"); sys.exit(2)
if n < 1 or n > 5 or len(toks) != n + 1:
    print("bad count"); sys.exit(1)
try:
    nums = [int(x) for x in toks[1:]]
except ValueError:
    print("cannot parse"); sys.exit(2)
if any(x < 1 or x > 10 for x in nums):
    print("out of range"); sys.exit(1)
print("ok"); sys.exit(0)
`

// crashingValidator rejects correctly but by dying: an IndexError on the empty
// file, a ValueError on anything that is not an integer.
const crashingValidator = `import sys
toks = open(sys.argv[1]).read().split()
n = int(toks[0])
nums = [int(x) for x in toks[1:]]
if n < 1 or n > 5 or len(nums) != n or any(x < 1 or x > 10 for x in nums):
    print("bad"); sys.exit(1)
print("ok"); sys.exit(0)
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

// setup seeds a workspace for the toy task the way Spec.Seed does.
func setup(t *testing.T) (*Synth, *agent.Workspace) {
	t.Helper()
	requirePython(t)
	s := &Synth{Runner: &fakeRunner{}, Dir: t.TempDir()}
	ws, err := agent.NewWorkspace(filepath.Join(s.Dir, "work", "42"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Spec().Seed(context.Background(), toyTask(), ws); err != nil {
		t.Fatal(err)
	}
	return s, ws
}

func caseOf(t *testing.T, err error) *CaseError {
	t.Helper()
	var ce *CaseError
	if !errors.As(err, &ce) {
		t.Fatalf("expected a CaseError, got %v", err)
	}
	return ce
}

func TestValidateAcceptsStrictValidator(t *testing.T) {
	_, ws := setup(t)
	p := writeScript(t, ws.Root, "validator.py", strictValidator)
	if err := validate(context.Background(), toyTask(), nil, p); err != nil {
		t.Fatalf("a correct validator must validate, got %v", err)
	}
}

func TestValidateRejectsPermissiveValidator(t *testing.T) {
	_, ws := setup(t)
	p := writeScript(t, ws.Root, "validator.py", permissiveValidator)
	ce := caseOf(t, validate(context.Background(), toyTask(), nil, p))
	if ce.Case != "empty" {
		t.Fatalf("the first negative case must catch it, got %q", ce.Case)
	}
	if !strings.Contains(ce.Got, "exit 0") {
		t.Fatalf("the error must show the observed exit, got %q", ce.Got)
	}
}

func TestValidateRejectsExitTwoOnGarbage(t *testing.T) {
	_, ws := setup(t)
	p := writeScript(t, ws.Root, "validator.py", exitTwoValidator)
	ce := caseOf(t, validate(context.Background(), toyTask(), nil, p))
	if ce.Case != "garbage" || !strings.Contains(ce.Got, "exit 2") {
		t.Fatalf("exit 2 on Python source must fail the garbage case, got %v", ce)
	}
}

func TestValidateRejectsUncaughtException(t *testing.T) {
	_, ws := setup(t)
	p := writeScript(t, ws.Root, "validator.py", crashingValidator)
	ce := caseOf(t, validate(context.Background(), toyTask(), nil, p))
	if ce.Case != "empty" || !strings.Contains(ce.Got, "uncaught exception") || !strings.Contains(ce.Got, "IndexError") {
		t.Fatalf("a traceback on a negative case must be reported as a crash, got %v", ce)
	}
}

func TestValidateRejectsAcceptingEveryNonEmptyInput(t *testing.T) {
	_, ws := setup(t)
	// Rejects only the empty file: the extra-token case is the next in line.
	p := writeScript(t, ws.Root, "validator.py", `import sys
if open(sys.argv[1]).read().strip() == "":
    print("empty"); sys.exit(1)
sys.exit(0)
`)
	ce := caseOf(t, validate(context.Background(), toyTask(), nil, p))
	if ce.Case != "sample 1 / extra-token" {
		t.Fatalf("got %q", ce.Case)
	}
	if !strings.HasSuffix(ce.Target, "3 1 2\nxyz\n") {
		t.Fatalf("the feedback must carry the mutated input, got %q", ce.Target)
	}
}

func TestFloorCasesOrderAndShape(t *testing.T) {
	cases := floorCases(toyTask())
	var names []string
	for _, c := range cases {
		names = append(names, c.name)
	}
	want := []string{
		"sample 1 / accept", "sample 2 / accept",
		"empty",
		"sample 1 / extra-token", "sample 2 / extra-token",
		"sample 1 / first-token", "sample 2 / first-token",
		"sample 1 / drop-last-line", "sample 2 / drop-last-line",
		"garbage",
	}
	if strings.Join(names, ",") != strings.Join(want, ",") {
		t.Fatalf("cases = %v", names)
	}
	if cases[5].input != bigToken+"\n3 1 2\n" {
		t.Fatalf("first-token = %q", cases[5].input)
	}
	if cases[7].input != "3\n" {
		t.Fatalf("drop-last-line = %q", cases[7].input)
	}
	if cases[2].input != "" || cases[9].input != garbageInput {
		t.Fatal("empty and garbage inputs are fixed")
	}

	// A single-line sample has no drop-last-line case.
	one := toyTask()
	one.Samples = []model.Sample{{Input: "1 2 3"}}
	for _, c := range floorCases(one) {
		if strings.Contains(c.name, "drop-last-line") {
			t.Fatal("single-line sample must not get a drop-last-line case")
		}
	}
}

func TestMutations(t *testing.T) {
	if got, ok := replaceFirstToken("  12 x\n", "Q"); !ok || got != "  Q x\n" {
		t.Fatalf("replaceFirstToken = %q, %v", got, ok)
	}
	if _, ok := replaceFirstToken("  \n", "Q"); ok {
		t.Fatal("no token must report false")
	}
	if got, ok := dropLastLine("a\nb\nc\n"); !ok || got != "a\nb\n" {
		t.Fatalf("dropLastLine = %q, %v", got, ok)
	}
	if _, ok := dropLastLine("only\n"); ok {
		t.Fatal("single line must report false")
	}
}

// TestHarnessAgreesWithValidate runs the seeded harness.py the model sees and
// checks that its verdicts match the Go floor for the same validators.
func TestHarnessAgreesWithValidate(t *testing.T) {
	_, ws := setup(t)
	harness := filepath.Join(ws.Root, "harness.py")
	run := func(body string) (string, int) {
		writeScript(t, ws.Root, "validator.py", body)
		cmd := exec.Command("python3", harness)
		cmd.Dir = ws.Root
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	out, code := run(strictValidator)
	if code != 0 || strings.Contains(out, "FAIL") {
		t.Fatalf("harness must pass the correct validator:\n%s", out)
	}
	for _, want := range []string{"PASS sample 1 / accept", "PASS empty", "PASS sample 2 / extra-token", "PASS sample 1 / first-token", "PASS sample 2 / drop-last-line", "PASS garbage", "10 of 10 cases passed"} {
		if !strings.Contains(out, want) {
			t.Fatalf("harness must run every case, lacks %q:\n%s", want, out)
		}
	}
	out, code = run(permissiveValidator)
	if code == 0 || !strings.Contains(out, "FAIL empty") {
		t.Fatalf("harness must fail the permissive validator on the empty case:\n%s", out)
	}
	out, code = run(exitTwoValidator)
	if code == 0 || !strings.Contains(out, "FAIL garbage: exit=2") {
		t.Fatalf("harness must fail the exit-2 validator on garbage:\n%s", out)
	}
	out, code = run(crashingValidator)
	if code == 0 || !strings.Contains(out, "FAIL empty") || !strings.Contains(out, "uncaught exception") {
		t.Fatalf("harness must report a crash on the empty case:\n%s", out)
	}
}

func TestRunExitCodes(t *testing.T) {
	requirePython(t)
	dir := t.TempDir()
	in := writeScript(t, dir, "in.txt", "1\n")
	ok, reason, err := Run(context.Background(), writeScript(t, dir, "zero.py", "print('fine')\n"), in)
	if err != nil || !ok || reason != "fine" {
		t.Fatalf("exit 0: ok=%v reason=%q err=%v", ok, reason, err)
	}
	ok, reason, err = Run(context.Background(), writeScript(t, dir, "one.py", "import sys\nprint('nope'); sys.exit(1)\n"), in)
	if err != nil || ok || reason != "nope" {
		t.Fatalf("exit 1: ok=%v reason=%q err=%v", ok, reason, err)
	}
	ok, _, err = Run(context.Background(), writeScript(t, dir, "two.py", "import sys\nprint('bug'); sys.exit(2)\n"), in)
	if err == nil || ok || !strings.Contains(err.Error(), "exited 2: bug") {
		t.Fatalf("exit 2 must be an error, got ok=%v err=%v", ok, err)
	}
	ok, reason, err = Run(context.Background(), writeScript(t, dir, "crash.py", "raise ValueError('boom')\n"), in)
	if err != nil || ok || !strings.Contains(reason, "ValueError") {
		// Python exits 1 on an uncaught exception, which Run reports as a
		// rejection with the exception as the reason; only the floor is
		// stricter.
		t.Fatalf("crash: ok=%v reason=%q err=%v", ok, reason, err)
	}
	ok, _, err = Run(context.Background(), filepath.Join(dir, "missing.py"), in)
	if err == nil || ok {
		t.Fatalf("a missing validator exits 2 from the interpreter, got ok=%v err=%v", ok, err)
	}
	// The validator sees the file it was promised.
	p := writeScript(t, dir, "files.py", "import sys\nprint(open(sys.argv[1]).read().strip())\n")
	_, reason, err = Run(context.Background(), p, in)
	if err != nil || reason != "1" {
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
	ok, _, err := Run(context.Background(), slow, in)
	if err == nil || ok || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("slow validator must time out, got ok=%v err=%v", ok, err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("timeout did not kill the validator")
	}
	// The floor reports a timeout as the failing case, not a harness error.
	ce := caseOf(t, validate(context.Background(), toyTask(), nil, slow))
	if ce.Case != "sample 1 / accept" || !strings.Contains(ce.Got, "timed out") {
		t.Fatalf("got %v", ce)
	}
}

func TestEnsureUsesCacheWithoutLLM(t *testing.T) {
	requirePython(t)
	s := &Synth{Dir: t.TempDir()}
	task := toyTask()
	if _, err := s.Ensure(context.Background(), task); err == nil {
		t.Fatal("without an LLM and no cache Ensure must fail")
	}
	if s.Path(task.ID) != filepath.Join(s.Dir, "42.py") {
		t.Fatalf("Path = %q", s.Path(task.ID))
	}
	if s.Cached(task) != "" {
		t.Fatal("nothing is cached yet")
	}
	cached := writeScript(t, s.Dir, "42.py", strictValidator)
	p, err := s.Ensure(context.Background(), task)
	if err != nil || p != cached {
		t.Fatalf("cached validator must be returned, got %q %v", p, err)
	}
	if s.Cached(task) != cached {
		t.Fatal("Cached must see the file")
	}

	// A cached validator that no longer passes the floor is quarantined, not
	// used: here the permissive one that accepts everything.
	writeScript(t, s.Dir, "42.py", permissiveValidator)
	if _, err := s.Ensure(context.Background(), task); err == nil {
		t.Fatal("a cached validator that fails validation must not be returned")
	}
	if _, err := os.Stat(cached + ".rejected"); err != nil {
		t.Fatal("the failing validator must be moved aside")
	}
	if s.Cached(task) != "" {
		t.Fatal("the quarantined file must not count as cached")
	}

	// A cancelled context is not a verdict: the file stays in place.
	good := writeScript(t, s.Dir, "42.py", strictValidator)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := s.Ensure(ctx, task); err == nil {
		t.Fatal("a cancelled Ensure must fail")
	}
	if s.Cached(task) != good {
		t.Fatal("cancellation must not quarantine the cached validator")
	}

	task.Samples = nil
	if _, err := s.Ensure(context.Background(), task); err == nil {
		t.Fatal("a task without samples cannot be validated against")
	}
}

func TestSpecIsComplete(t *testing.T) {
	spec := (&Synth{}).Spec()
	if spec.Kind != "validator" || spec.Artifact != "validator.py" || spec.Contract != contract {
		t.Fatalf("spec = %+v", spec)
	}
	if spec.Seed == nil || spec.System == nil || spec.Task == nil || spec.Validate == nil || spec.Feedback == nil {
		t.Fatal("spec must be complete for synth.Run")
	}
	for _, want := range []string{"python3 validator.py <input_file>", "exit 0", "exit 1", "exit 2"} {
		if !strings.Contains(spec.Contract, want) {
			t.Fatalf("contract lacks %q", want)
		}
	}
}

func TestSeedWorkspaceFiles(t *testing.T) {
	_, ws := setup(t)
	for _, name := range []string{"correct.py", "statement.md", "harness.py", "samples/1.in", "samples/2.in", "samples/1.out"} {
		p := filepath.Join(ws.Root, name)
		if st, err := os.Stat(p); err != nil || st.Size() == 0 {
			t.Fatalf("workspace lacks %s", name)
		}
	}
	raw, _ := os.ReadFile(filepath.Join(ws.Root, "samples/2.in"))
	if string(raw) != "4\n5 5 1 2\n" {
		t.Fatalf("sample input must be newline-terminated, got %q", raw)
	}
}

func TestPromptsMentionContract(t *testing.T) {
	sys := systemPrompt()
	for _, want := range []string{"```tool", "python3 validator.py <input_file>", "exit 1", "exit 2", "harness.py", "finish", "4300", "canonicalises", "correct.EXT", "40-digit", "xyz"} {
		if !strings.Contains(sys, want) {
			t.Fatalf("system prompt lacks %q", want)
		}
	}
	task := toyTask()
	task.Limits.MaxInputB = 1 << 20
	tp := taskPrompt(task)
	for _, want := range []string{"Формат ввода", "samples/2.in", "artifact \"validator.py\"", "<input_file>", "correct.py", "1048576 bytes", "3 1 2"} {
		if !strings.Contains(tp, want) {
			t.Fatalf("task prompt lacks %q", want)
		}
	}
	if strings.Contains(taskPrompt(toyTask()), "Maximum input file size") {
		t.Fatal("no size line without a stated limit")
	}
	fb := feedbackPrompt(&CaseError{Case: "empty", Want: "must exit 1", Got: "exit 0", Target: ""}, agent.Event{Err: "ran out of turns"}, 1)
	for _, want := range []string{"- Case: empty", "(empty)", "ran out of turns", "artifact \"validator.py\"", "round 1 of 3"} {
		if !strings.Contains(fb, want) {
			t.Fatalf("feedback lacks %q:\n%s", want, fb)
		}
	}
	fb = feedbackPrompt(errors.New("disk full"), agent.Event{}, 2)
	if !strings.Contains(fb, "disk full") {
		t.Fatalf("feedback must relay a harness error:\n%s", fb)
	}
}

func TestInputFormat(t *testing.T) {
	st := "# T\n\n## Описание\n\nx\n\n## Формат ввода\n\nFirst line N.\nSecond line.\n\n## Формат вывода\n\ny\n"
	if got := inputFormat(st); got != "Формат ввода\n\nFirst line N.\nSecond line." {
		t.Fatalf("inputFormat = %q", got)
	}
	if inputFormat("no headings") != "" {
		t.Fatal("absent heading must give empty")
	}
}
