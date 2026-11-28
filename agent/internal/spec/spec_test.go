package spec

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"hackagent/internal/agent"
	"hackagent/internal/model"
	"hackagent/internal/runner"
)

// fakeRunner echoes the input as the reference's output and reports a timeout
// when the input is larger than tlAbove bytes, which stands in for a reference
// that cannot take a maximal input.
type fakeRunner struct {
	tlAbove int
	crashOn string // substring of the input that makes the reference crash
	runs    int
}

func (f *fakeRunner) Prepare(context.Context, model.Solution) error { return nil }
func (f *fakeRunner) Name() string                                  { return "fake" }
func (f *fakeRunner) Run(_ context.Context, spec runner.Spec) (model.RunResult, error) {
	f.runs++
	raw, err := os.ReadFile(spec.Input)
	if err != nil {
		return model.RunResult{}, err
	}
	if f.tlAbove > 0 && len(raw) > f.tlAbove {
		return model.RunResult{Verdict: model.VerdictTL, CPUms: 9000}, nil
	}
	if f.crashOn != "" && strings.Contains(string(raw), f.crashOn) {
		return model.RunResult{Verdict: model.VerdictRE, Stderr: "ZeroDivisionError"}, nil
	}
	return model.RunResult{Verdict: model.VerdictOK, Stdout: string(raw)}, nil
}

// fiveTask: five positive integers up to 10^6 on one line, the shape of the
// contest's first problem.
func fiveTask() model.Task {
	return model.Task{
		ID:        1,
		Title:     "Скорая помощь",
		Statement: "Five integers.\n\n## Формат ввода\n\nВ единственной строке заданы пять положительных целых чисел, не превышающих 10^6.\n\n## Формат вывода\n\nTwo numbers.\n",
		Limits:    model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256},
		Correct:   model.Solution{Name: "1-correct", Lang: "py", Source: "print(open(0).read())\n"},
		Samples: []model.Sample{
			{Input: "89 20 41 1 11", Output: "2 3"},
			{Input: "11 1 1 1 1", Output: "0 1"},
		},
	}
}

// GoodSpec is a correct spec for fiveTask. It is exported for the pipeline
// and fuzz tests, which drive the fuzzer with it.
const GoodSpec = `import speclib
from speclib import Gen

LIM = 10**6
PROFILES = ["boundary_min", "boundary_max", "degenerate", "tiny", "small", "random", "max_size"]


def validate(data):
    def body(r):
        r.read_ints(5, 1, LIM, "value")
        r.read_eof()
    return speclib.validate_with(body, data)


def generate(seed, profile):
    g = Gen(seed, profile)
    if profile == "boundary_min":
        v = [1, 1, 1, 1, 1]
        v[seed % 5] = 2
    elif profile == "boundary_max":
        v = [LIM] * 5
        v[seed % 5] = LIM - 1
    elif profile == "degenerate":
        k = g.randint(1, 5)
        v = [k] * 5
    elif profile == "tiny":
        v = [g.randint(1, 3) for _ in range(5)]
    elif profile == "small":
        v = [g.randint(1, 30) for _ in range(5)]
    elif profile == "random":
        v = [g.randint(1, LIM) for _ in range(5)]
    else:
        v = [g.randint(LIM - 10, LIM) for _ in range(5)]
    g.line(*v)
    return g.bytes()


if __name__ == "__main__":
    speclib.cli(validate, generate, PROFILES)
`

// selfContradictingSpec generates a zero in the tiny profile, which its own
// validate forbids.
var selfContradictingSpec = strings.Replace(GoodSpec, "v = [g.randint(1, 3) for _ in range(5)]", "v = [g.randint(0, 3) for _ in range(5)]\n        v[0] = 0", 1)

// bypassingSpec parses the bytes itself instead of using the reader, so it
// accepts a plus sign and a leading blank line.
var bypassingSpec = strings.Replace(GoodSpec, `    def body(r):
        r.read_ints(5, 1, LIM, "value")
        r.read_eof()
    return speclib.validate_with(body, data)`, `    toks = data.split()
    if len(toks) != 5:
        return False, "need 5 tokens"
    try:
        vals = [int(t) for t in toks]
    except ValueError:
        return False, "not integers"
    if any(v < 1 or v > LIM for v in vals):
        return False, "out of range"
    return True, "ok"`, 1)

// constantSpec gives the same bytes for every seed of boundary_min.
var constantSpec = strings.Replace(GoodSpec, "        v[seed % 5] = 2\n", "", 1)

// noProfilesSpec drops max_size from PROFILES.
var noProfilesSpec = strings.Replace(GoodSpec, `, "max_size"]`, `]`, 1)

func requirePython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath(runner.PythonPath()); err != nil {
		t.Skip("python not installed")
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

func setup(t *testing.T, run runner.Runner) (*Synth, *agent.Workspace) {
	t.Helper()
	requirePython(t)
	s := &Synth{Runner: run, Dir: t.TempDir()}
	ws, err := agent.NewWorkspace(filepath.Join(s.Dir, "work", "1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Spec().Seed(context.Background(), fiveTask(), ws); err != nil {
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

func TestFloorAcceptsGoodSpec(t *testing.T) {
	run := &fakeRunner{}
	s, ws := setup(t, run)
	p := writeScript(t, ws.Root, "spec.py", GoodSpec)
	if err := s.floor(context.Background(), fiveTask(), &state{}, p); err != nil {
		t.Fatalf("a correct spec must pass the floor, got %v", err)
	}
	if run.runs != len(RequiredProfiles)*FloorSeeds {
		t.Fatalf("reference ran %d times, want one per profile and seed (%d)", run.runs, len(RequiredProfiles)*FloorSeeds)
	}
}

func TestFloorRejectsGenerateThatViolatesItsOwnValidate(t *testing.T) {
	s, ws := setup(t, &fakeRunner{})
	p := writeScript(t, ws.Root, "spec.py", selfContradictingSpec)
	ce := caseOf(t, s.floor(context.Background(), fiveTask(), &state{}, p))
	if ce.Case != "profile tiny seed 0 / validate" || !strings.Contains(ce.Got, "below 1") {
		t.Fatalf("got %v", ce)
	}
	if !strings.HasPrefix(ce.Target, "0 ") {
		t.Fatalf("feedback must carry the offending input, got %q", ce.Target)
	}
}

func TestFloorRejectsSpecThatBypassesTheReader(t *testing.T) {
	s, ws := setup(t, &fakeRunner{})
	p := writeScript(t, ws.Root, "spec.py", bypassingSpec)
	ce := caseOf(t, s.floor(context.Background(), fiveTask(), &state{}, p))
	if ce.Case != "sample 1 / plus-sign" || !strings.Contains(ce.Got, "exit 0") {
		t.Fatalf("a plus sign must be the first case to fail, got %v", ce)
	}
	if ce.Target != "+89 20 41 1 11\n" {
		t.Fatalf("mutated input %q", ce.Target)
	}
}

func TestFloorRejectsReferenceTimeoutWithScaleDown(t *testing.T) {
	s, ws := setup(t, &fakeRunner{tlAbove: 20})
	p := writeScript(t, ws.Root, "spec.py", GoodSpec)
	ce := caseOf(t, s.floor(context.Background(), fiveTask(), &state{}, p))
	if !strings.HasPrefix(ce.Case, "profile boundary_max seed 0 / reference") || !strings.Contains(ce.Want, "scale this profile down") {
		t.Fatalf("got %v", ce)
	}
}

func TestFloorRejectsReferenceCrashAndMustRejectCases(t *testing.T) {
	s, ws := setup(t, &fakeRunner{crashOn: "999999 "})
	p := writeScript(t, ws.Root, "spec.py", GoodSpec)
	ce := caseOf(t, s.floor(context.Background(), fiveTask(), &state{}, p))
	if !strings.Contains(ce.Case, "boundary_max") || !strings.Contains(ce.Got, "reference RE") {
		t.Fatalf("got %v", ce)
	}
	// After a fuzz failure the same input becomes a case the next spec must
	// reject; GoodSpec accepts it and fails there.
	st := &state{mustReject: []Failure{{Profile: "boundary_max", Seed: 0, Got: "reference RE", Input: "999999 1000000 1000000 1000000 1000000\n"}}}
	ce = caseOf(t, s.floor(context.Background(), fiveTask(), st, p))
	if !strings.HasPrefix(ce.Case, "fuzz-reject 1") {
		t.Fatalf("got %v", ce)
	}
}

func TestFloorRequiresVarietyAndProfiles(t *testing.T) {
	s, ws := setup(t, &fakeRunner{})
	p := writeScript(t, ws.Root, "spec.py", constantSpec)
	ce := caseOf(t, s.floor(context.Background(), fiveTask(), &state{}, p))
	if ce.Case != "profile boundary_min / variety" {
		t.Fatalf("got %v", ce)
	}
	p = writeScript(t, ws.Root, "spec.py", noProfilesSpec)
	ce = caseOf(t, s.floor(context.Background(), fiveTask(), &state{}, p))
	if ce.Case != "profiles" || !strings.Contains(ce.Got, "missing max_size") {
		t.Fatalf("got %v", ce)
	}
}

func TestEnsureRevalidatesCachedSpecAndRecordsFailures(t *testing.T) {
	requirePython(t)
	s := &Synth{Runner: &fakeRunner{}, Dir: t.TempDir()}
	if err := os.WriteFile(s.Path(1), []byte(GoodSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	p, err := s.Ensure(context.Background(), fiveTask())
	if err != nil || p != s.Path(1) {
		t.Fatalf("cached good spec must be accepted without an LLM: %q %v", p, err)
	}
	if _, err := os.Stat(filepath.Join(s.Dir, SpecLibName)); err != nil {
		t.Fatal("speclib must be installed next to the spec")
	}
	if err := os.WriteFile(s.Path(1), []byte(selfContradictingSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ensure(context.Background(), fiveTask()); err == nil || !strings.Contains(err.Error(), "no LLM") {
		t.Fatalf("a cached spec that fails the floor must be quarantined and need the model: %v", err)
	}
	if _, err := os.Stat(s.Path(1) + ".rejected"); err != nil {
		t.Fatal("rejected spec must be moved aside")
	}
	fs := s.loadFailures(1)
	if len(fs) != 1 || fs[0].Source != "floor" || !strings.Contains(fs[0].Case, "tiny") {
		t.Fatalf("failure history %+v", fs)
	}
	if !strings.Contains(failureHistory(&state{failures: fs}), "tiny") {
		t.Fatal("the next prompt must show the history")
	}
}

func TestRunHelpers(t *testing.T) {
	requirePython(t)
	dir := t.TempDir()
	writeScript(t, dir, SpecLibName, SpecLib)
	p := writeScript(t, dir, "spec.py", GoodSpec)
	ctx := context.Background()
	profiles, err := Profiles(ctx, p)
	if err != nil || strings.Join(profiles, ",") != strings.Join(RequiredProfiles, ",") {
		t.Fatalf("profiles %v %v", profiles, err)
	}
	raw, err := Generate(ctx, p, 3, "tiny")
	if err != nil || len(strings.Fields(string(raw))) != 5 || !strings.HasSuffix(string(raw), "\n") {
		t.Fatalf("generate %q %v", raw, err)
	}
	if _, err := Generate(ctx, p, 0, "nope"); err == nil || !strings.Contains(err.Error(), "unknown profile") {
		t.Fatalf("unknown profile must fail: %v", err)
	}
	in := writeScript(t, dir, "in.txt", string(raw))
	ok, reason, err := Validate(ctx, p, in)
	if err != nil || !ok || reason != "ok" {
		t.Fatalf("validate: ok=%v reason=%q err=%v", ok, reason, err)
	}
	for body, want := range map[string]string{
		"1 2 3 4\n":               "found end of line",
		"1 2 3 4 5 6\n":           "extra token",
		"+1 2 3 4 5\n":            "plus sign",
		"\n1 2 3 4 5\n":           "blank line",
		"1 2 3 4 5\n\n6\n":        "blank line",
		"1\r2 3 4 5\n":            "lone CR",
		"\xef\xbb\xbf1 2 3 4 5\n": "BOM",
		"1 2 3 4 1000001\n":       "above",
		"0001 2 3 4 5\r\n":        "", // leading zeros and CRLF are accepted
		"1 2   3\t4 5 \n \n":      "",
	} {
		in := writeScript(t, dir, "in.txt", body)
		ok, reason, err := Validate(ctx, p, in)
		if err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		if want == "" && !ok {
			t.Fatalf("%q must be accepted, got %q", body, reason)
		}
		if want != "" && (ok || !strings.Contains(reason, want)) {
			t.Fatalf("%q: ok=%v reason=%q want %q", body, ok, reason, want)
		}
	}
	crash := writeScript(t, dir, "crash.py", "import speclib\nPROFILES=['a']\ndef validate(d):\n    raise ValueError('boom')\ndef generate(s,p):\n    return b'1\\n'\nif __name__=='__main__':\n    speclib.cli(validate, generate, PROFILES)\n")
	ok, reason, err = Validate(ctx, crash, in)
	if err != nil || ok || !strings.Contains(reason, "ValueError") {
		t.Fatalf("crash: ok=%v reason=%q err=%v", ok, reason, err)
	}
}

// TestHarnessAgreesWithFloor runs the seeded harness.py and checks its
// verdicts against the Go floor for the same specs.
func TestHarnessAgreesWithFloor(t *testing.T) {
	_, ws := setup(t, &fakeRunner{})
	run := func(body string) (string, int) {
		writeScript(t, ws.Root, "spec.py", body)
		cmd := exec.Command(runner.PythonPath(), "harness.py")
		cmd.Dir = ws.Root
		cmd.Env = append(os.Environ(), "PYTHONDONTWRITEBYTECODE=1")
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	out, code := run(GoodSpec)
	if code != 0 || strings.Contains(out, "FAIL") {
		t.Fatalf("harness must pass the good spec:\n%s", out)
	}
	for _, want := range []string{"PASS profiles", "PASS sample 1 / accept", "PASS sample 2 / plus-sign", "PASS sample 1 / lone-cr", "PASS profile max_size seed 4", "PASS profile random / variety"} {
		if !strings.Contains(out, want) {
			t.Fatalf("harness lacks %q:\n%s", want, out)
		}
	}
	out, code = run(selfContradictingSpec)
	if code == 0 || !strings.Contains(out, "FAIL profile tiny seed 0 / validate") {
		t.Fatalf("harness must fail the self-contradicting spec:\n%s", out)
	}
	out, code = run(bypassingSpec)
	if code == 0 || !strings.Contains(out, "FAIL sample 1 / plus-sign") {
		t.Fatalf("harness must fail the bypassing spec:\n%s", out)
	}
}

func TestMutations(t *testing.T) {
	if got, ok := dropLastToken("1 2 3\n"); !ok || got != "1 2\n" {
		t.Fatalf("dropLastToken = %q %v", got, ok)
	}
	if got, ok := dropLastToken("12\n14\n"); !ok || got != "12\n" {
		t.Fatalf("dropLastToken = %q %v", got, ok)
	}
	if _, ok := dropLastToken("7\n"); ok {
		t.Fatal("a single token cannot be dropped")
	}
	if got, ok := plusFirstInt("ab 12 3\n"); !ok || got != "ab +12 3\n" {
		t.Fatalf("plusFirstInt = %q %v", got, ok)
	}
	if got, ok := loneCR("12\n14\n"); !ok || got != "12\r14\n" {
		t.Fatalf("loneCR = %q %v", got, ok)
	}
	if got, ok := loneCR("1 2\n"); !ok || got != "1\r2\n" {
		t.Fatalf("loneCR = %q %v", got, ok)
	}
}
