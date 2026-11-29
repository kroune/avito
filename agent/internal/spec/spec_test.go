package spec

import (
	"context"
	"errors"
	"fmt"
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

type fakeRunner struct {
	tlAbove int
	crashOn string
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
		return model.RunResult{Verdict: model.VerdictRE, Stderr: "reference boom"}, nil
	}
	return model.RunResult{Verdict: model.VerdictOK, Stdout: string(raw)}, nil
}

func fiveTask() model.Task {
	return model.Task{
		ID: 1, Title: "Скорая помощь",
		Statement: "Five integers.\n\n## Формат ввода\n\nВ единственной строке заданы пять положительных целых чисел, не превышающих 10^6.\n\n## Формат вывода\n\nTwo numbers.\n",
		Limits:    model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256},
		Correct:   model.Solution{Name: "1-correct", Lang: "py", Source: "print(open(0).read())\n"},
		Samples: []model.Sample{
			{Input: "89 20 41 1 11", Output: "2 3"},
			{Input: "11 1 1 1 1", Output: "0 1"},
		},
	}
}

func requireCXX(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("g++"); err != nil {
		t.Skip("g++ not installed")
	}
}

func requirePython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath(runner.PythonPath()); err != nil {
		t.Skip("python not installed")
	}
}

func writeSource(t *testing.T, dir, body string) string {
	t.Helper()
	path := filepath.Join(dir, "spec.cpp")
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

func compileBody(t *testing.T, body string) string {
	t.Helper()
	requireCXX(t)
	dir := t.TempDir()
	source := writeSource(t, dir, body)
	binary := filepath.Join(dir, "spec.bin")
	if err := Compile(context.Background(), source, binary); err != nil {
		t.Fatalf("compile fixture: %v", err)
	}
	return binary
}

func setup(t *testing.T, run runner.Runner) (*Synth, *agent.Workspace) {
	t.Helper()
	requireCXX(t)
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

func TestFloorAcceptsOneSpecInBothModes(t *testing.T) {
	run := &fakeRunner{}
	s, ws := setup(t, run)
	source := writeSource(t, ws.Root, GoodSpec)
	binary := source + ".bin"
	if err := Compile(context.Background(), source, binary); err != nil {
		t.Fatal(err)
	}
	if err := s.floor(context.Background(), fiveTask(), &state{}, binary); err != nil {
		t.Fatalf("correct spec must pass the floor: %v", err)
	}
	if run.runs != len(RequiredProfiles)*FloorSeeds {
		t.Fatalf("reference ran %d times, want %d", run.runs, len(RequiredProfiles)*FloorSeeds)
	}
}

func TestFloorRejectsCrossModeDriftWithOffendingBytes(t *testing.T) {
	s, ws := setup(t, &fakeRunner{})
	source := writeSource(t, ws.Root, DriftSpec)
	binary := source + ".bin"
	if err := Compile(context.Background(), source, binary); err != nil {
		t.Fatal(err)
	}
	ce := caseOf(t, s.floor(context.Background(), fiveTask(), &state{}, binary))
	if ce.Case != "profile tiny seed 0 / validate" || !strings.Contains(ce.Got, "exit 1") {
		t.Fatalf("got %+v", ce)
	}
	if !strings.HasPrefix(ce.Target, "0 ") {
		t.Fatalf("feedback must carry offending input: %q", ce.Target)
	}
}

func TestFloorRejectsReferenceTimeoutAndCrash(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  *fakeRunner
		want string
	}{
		{"timeout", &fakeRunner{tlAbove: 20}, "scale this profile down"},
		{"crash", &fakeRunner{crashOn: "1000000"}, "reference RE"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, ws := setup(t, tc.run)
			source := writeSource(t, ws.Root, GoodSpec)
			binary := source + ".bin"
			if err := Compile(context.Background(), source, binary); err != nil {
				t.Fatal(err)
			}
			ce := caseOf(t, s.floor(context.Background(), fiveTask(), &state{}, binary))
			if !strings.Contains(ce.Case, "reference") || !strings.Contains(ce.Want+ce.Got, tc.want) {
				t.Fatalf("got %+v", ce)
			}
		})
	}
}

func TestCompileErrorsAreConcreteRetryFeedback(t *testing.T) {
	requireCXX(t)
	dir := t.TempDir()
	source := writeSource(t, dir, "#include \"io.hpp\"\nvoid spec(IO& io) { this is not C++; }\n")
	err := Compile(context.Background(), source, filepath.Join(dir, "spec.bin"))
	var ce *CompileError
	if !errors.As(err, &ce) || !strings.Contains(ce.Diagnostics, "error") {
		t.Fatalf("expected compiler diagnostics, got %v", err)
	}
}

func TestEnsureUsesOnlyCppCacheAndQuarantinesFailures(t *testing.T) {
	requireCXX(t)
	s := &Synth{Runner: &fakeRunner{}, Dir: t.TempDir()}
	if err := os.MkdirAll(s.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Dir, "1.py"), []byte("old python cache"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := s.Cached(fiveTask()); got != "" {
		t.Fatalf("old Python cache must be invisible, got %q", got)
	}
	source := writeSource(t, t.TempDir(), GoodSpec)
	if _, err := s.Install(context.Background(), fiveTask(), source); err != nil {
		t.Fatal(err)
	}
	p, err := s.Ensure(context.Background(), fiveTask())
	if err != nil || p == "" || s.Cached(fiveTask()) != p {
		t.Fatalf("cached good spec: %q %v", p, err)
	}
	source = writeSource(t, t.TempDir(), DriftSpec)
	if _, err := s.Install(context.Background(), fiveTask(), source); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Ensure(context.Background(), fiveTask()); err == nil || !strings.Contains(err.Error(), "no LLM") {
		t.Fatalf("bad cached spec must be deselected and need synthesis: %v", err)
	}
	if _, err := os.Stat(s.manifestPath(1) + ".rejected"); err != nil {
		t.Fatal("rejected manifest must be moved aside")
	}
	fs := s.loadFailures(1)
	if len(fs) != 1 || fs[0].Source != "floor" || !strings.Contains(fs[0].Case, "tiny") {
		t.Fatalf("failure history %+v", fs)
	}
}

func TestRunHelpersAndValidatorExitContract(t *testing.T) {
	binary := compileBody(t, GoodSpec)
	ctx := context.Background()
	profiles, err := Profiles(ctx, binary)
	if err != nil || strings.Join(profiles, ",") != strings.Join(RequiredProfiles, ",") {
		t.Fatalf("profiles %v %v", profiles, err)
	}
	raw, err := Generate(ctx, binary, 3, "tiny")
	if err != nil || len(strings.Fields(string(raw))) != 5 || !strings.HasSuffix(string(raw), "\n") {
		t.Fatalf("generate %q %v", raw, err)
	}
	again, err := Generate(ctx, binary, 3, "tiny")
	if err != nil || string(raw) != string(again) {
		t.Fatalf("same seed is not deterministic: %q vs %q, %v", raw, again, err)
	}
	other, _ := Generate(ctx, binary, 4, "tiny")
	if string(raw) == string(other) {
		t.Fatal("different seeds must vary the tiny profile")
	}
	if _, err := Generate(ctx, binary, 0, "nope"); err == nil || !strings.Contains(err.Error(), "unknown profile") {
		t.Fatalf("unknown profile: %v", err)
	}
	dir := t.TempDir()
	for body, want := range map[string]string{
		"1 2 3 4\n":               "the line ended after",
		"1 2 3 4 5 6\n":           "expected end of line",
		"+1 2 3 4 5\n":            "plus sign",
		"\n1 2 3 4 5\n":           "blank line",
		"1 2 3 4 5\n\n6\n":        "blank line",
		"1\r2 3 4 5\n":            "carriage return",
		"\xef\xbb\xbf1 2 3 4 5\n": "BOM",
		"1 2 3 4 1000001\n":       "violates the range",
		"0001 2 3 4 5\r\n":        "",
		"1 2   3\t4 5 \n \n":      "",
		"1 2 3 4 5":               "",
	} {
		in := filepath.Join(dir, "in.txt")
		if err := os.WriteFile(in, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
		ok, reason, err := Validate(ctx, binary, in)
		if err != nil {
			t.Fatalf("%q: %v", body, err)
		}
		if want == "" && !ok {
			t.Fatalf("%q must be accepted: %q", body, reason)
		}
		if want != "" && (ok || !strings.Contains(reason, want)) {
			t.Fatalf("%q: ok=%v reason=%q want %q", body, ok, reason, want)
		}
	}

	missingEOF := compileBody(t, "#include \"io.hpp\"\nvoid spec(IO& io) { io.array(5, 1, 1000000); io.eoln(); }\n")
	in := filepath.Join(dir, "in.txt")
	_ = os.WriteFile(in, []byte("1 2 3 4 5\n"), 0o644)
	ok, _, err := Validate(ctx, missingEOF, in)
	if err == nil || ok || !strings.Contains(err.Error(), "exited 2") {
		t.Fatalf("spec error must be exit 2 and fail closed: ok=%v err=%v", ok, err)
	}
}

func TestRangesArraysTreesTokensEnsureAndCustomGeneration(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name, body, valid, invalid string
	}{
		{"tree", treeSpec, "4\n1 2\n2 3\n2 4\n", "4\n1 2\n1 2\n3 4\n"},
		{"token", tokenSpec, "abacaba\n", "abad\n"},
		{"ensure", ensureSpec, "2\n1 1\n", "2\n1 2\n"},
		{"recipes", recipesSpec, "3 2\n2 3 1\n1 2\n2 3\n", "3 2\n2 3 1\n1 2\n1 2\n"},
		{"sumcases", sumCasesSpec, "2\n2\n1 2\n3\n4 5 6\n", "2\n199999\n" + strings.Repeat("1 ", 199998) + "1\n2\n1 2\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			binary := compileBody(t, tc.body)
			dir := t.TempDir()
			for body, wantOK := range map[string]bool{tc.valid: true, tc.invalid: false} {
				in := filepath.Join(dir, "case.in")
				_ = os.WriteFile(in, []byte(body), 0o644)
				ok, reason, err := Validate(ctx, binary, in)
				if err != nil || ok != wantOK {
					t.Fatalf("%q: ok=%v reason=%q err=%v, want %v", body, ok, reason, err, wantOK)
				}
			}
			for _, profile := range RequiredProfiles {
				raw, err := Generate(ctx, binary, 7, profile)
				if err != nil {
					t.Fatalf("%s: %v", profile, err)
				}
				in := filepath.Join(dir, "generated.in")
				_ = os.WriteFile(in, raw, 0o644)
				ok, reason, err := Validate(ctx, binary, in)
				if err != nil || !ok {
					t.Fatalf("generated %s input fails same spec: %q %v\n%s", profile, reason, err, raw)
				}
				if tc.name == "ensure" && profile == "degenerate" && string(raw) != "2\n1 1\n" {
					t.Fatalf("custom is_gen branch not used: %q", raw)
				}
			}
		})
	}
}

func TestGenerationEnsureRetriesAndRuntimeAreBounded(t *testing.T) {
	binary := compileBody(t, ImpossibleSpec)
	started := time.Now()
	_, err := Generate(context.Background(), binary, 0, "random")
	if err == nil || !strings.Contains(err.Error(), "64 attempts") {
		t.Fatalf("impossible ensure must stop after bounded retries: %v", err)
	}
	if time.Since(started) > GenerateTimeout {
		t.Fatalf("bounded retries exceeded process budget: %s", time.Since(started))
	}

	loop := compileBody(t, "#include \"io.hpp\"\nvoid spec(IO& io) { if (io.is_gen()) { for (;;) {} } io.eof(); }\n")
	old := GenerateTimeout
	GenerateTimeout = 50 * time.Millisecond
	defer func() { GenerateTimeout = old }()
	if _, err := Generate(context.Background(), loop, 0, "tiny"); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatalf("runaway generator must be killed: %v", err)
	}
	var buf cappedBuffer
	buf.limit = 2
	_, _ = buf.Write([]byte("abcd"))
	if !buf.overflow || buf.String() != "ab" {
		t.Fatalf("stdout cap failed: %+v", buf)
	}
}

func TestWriterHarnessAgreesWithFloor(t *testing.T) {
	requirePython(t)
	_, ws := setup(t, &fakeRunner{})
	run := func(body string) (string, int) {
		writeSource(t, ws.Root, body)
		cmd := exec.Command(runner.PythonPath(), "harness.py")
		cmd.Dir = ws.Root
		out, _ := cmd.CombinedOutput()
		return string(out), cmd.ProcessState.ExitCode()
	}
	out, code := run(GoodSpec)
	if code != 0 || strings.HasPrefix(out, "FAIL ") || strings.Contains(out, "\nFAIL ") {
		t.Fatalf("writer harness must pass good spec:\n%s", out)
	}
	for _, want := range []string{"PASS compile", "PASS sample 1 / accept", "PASS profile max_size seed 4", "PASS profile random / variety"} {
		if !strings.Contains(out, want) {
			t.Fatalf("harness lacks %q:\n%s", want, out)
		}
	}
	out, code = run(DriftSpec)
	if code == 0 || !strings.Contains(out, "FAIL profile tiny seed 0 / validate") {
		t.Fatalf("harness must catch cross-mode drift:\n%s", out)
	}
	out, code = run(badSumSpec)
	if code == 0 || !strings.Contains(out, "same bounds in both modes") || !strings.Contains(out, "n is drawn from") {
		t.Fatalf("harness must catch a bound applied in one branch only:\n%s", out)
	}
}

func TestRetryPolicyAndFailureHistory(t *testing.T) {
	s := &Synth{}
	if got := s.options(); got.MaxRounds != 2 || got.MaxAttempts != 3 {
		t.Fatalf("default must be three full attempts (two retries), got %+v", got)
	}
	s.MaxAttempts = 1
	if got := s.options(); got.MaxRounds != 0 || got.MaxAttempts != 1 {
		t.Fatalf("one attempt must disable retries, got %+v", got)
	}
	var failures []Failure
	for i := 0; i < 15; i++ {
		failures = append(failures, Failure{Case: "case-" + strings.Repeat("x", i+1)})
	}
	current := &Failure{Case: "current", Profile: "tiny", Seed: 4, Got: "validate exit 2", Input: "1 2 3\n"}
	st := &state{failures: failures, current: current}
	history := failureHistory(st)
	if strings.Count(history, "- [] case-") != 12 || strings.Contains(history, "case-xxx\n") {
		t.Fatalf("history must contain exactly the last 12 entries: %s", history)
	}
	prompt := taskPrompt(fiveTask(), st)
	if !strings.Contains(prompt, "Current failing case") || !strings.Contains(prompt, "1 2 3") || !strings.Contains(prompt, "Do not blindly") {
		t.Fatalf("current failure must be visible without forced rejection:\n%s", prompt)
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
}

// A spec installed against another harness must be re-installed by Cached
// without a model, and Ensure (which holds the task lock) must not deadlock
// on it.
func TestStaleHarnessReinstallDoesNotDeadlock(t *testing.T) {
	requireCXX(t)
	dir := t.TempDir()
	s := &Synth{Runner: &fakeRunner{}, Dir: filepath.Join(dir, "specs")}
	task := fiveTask()
	src := filepath.Join(dir, "spec.cpp")
	if err := os.WriteFile(src, []byte(GoodSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	bin, err := s.Install(context.Background(), task, src)
	if err != nil {
		t.Fatal(err)
	}
	// Forge a manifest that points at a version built against another harness.
	raw, _ := os.ReadFile(s.manifestPath(task.ID))
	version := strings.TrimSpace(string(raw))
	stale := strings.TrimSuffix(version, "-"+HarnessHash()) + "-000000000000"
	oldDir := filepath.Dir(bin)
	newDir := filepath.Join(filepath.Dir(oldDir), stale)
	if err := os.Rename(oldDir, newDir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".cpp", ".spec"} {
		from := filepath.Join(newDir, fmt.Sprintf("%d-%s%s", task.ID, version, name))
		to := filepath.Join(newDir, fmt.Sprintf("%d-%s%s", task.ID, stale, name))
		if err := os.Rename(from, to); err != nil {
			t.Fatal(err)
		}
	}
	if err := writeAtomic(s.manifestPath(task.ID), []byte(stale+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() {
		p, err := s.Ensure(context.Background(), task)
		if err != nil {
			done <- "error: " + err.Error()
			return
		}
		done <- p
	}()
	select {
	case p := <-done:
		if !strings.HasSuffix(filepath.Dir(p), "-"+HarnessHash()) {
			t.Fatalf("not re-installed against the current harness: %s", p)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("Ensure deadlocked on a stale spec")
	}
}

// A spec whose generation branch applies a bound the validation branch does
// not (the task-5 shape: the sum budget only under is_gen) must fail the
// floor with the mismatch named, and the shared-total recipe must pass it.
func TestFloorRejectsBranchSpecificBounds(t *testing.T) {
	requireCXX(t)
	ctx := context.Background()
	binary := compileBody(t, badSumSpec)
	dir := t.TempDir()
	raw, genRanges, err := TraceGenerate(ctx, binary, 0, "max_size")
	if err != nil {
		t.Fatal(err)
	}
	in := filepath.Join(dir, "x.in")
	_ = os.WriteFile(in, raw, 0o644)
	ok, valRanges, err := TraceValidate(ctx, binary, in)
	if err != nil || !ok {
		t.Fatalf("validate: ok=%v err=%v", ok, err)
	}
	if msg := RangeMismatch(genRanges, valRanges); !strings.Contains(msg, "n is drawn from") {
		t.Fatalf("mismatch not detected: %q (gen %d, val %d ranges)", msg, len(genRanges), len(valRanges))
	}
	good := compileBody(t, sumCasesSpec)
	raw, genRanges, err = TraceGenerate(ctx, good, 0, "max_size")
	if err != nil {
		t.Fatal(err)
	}
	_ = os.WriteFile(in, raw, 0o644)
	_, valRanges, err = TraceValidate(ctx, good, in)
	if err != nil {
		t.Fatal(err)
	}
	if msg := RangeMismatch(genRanges, valRanges); msg != "" {
		t.Fatalf("recipe flagged: %s", msg)
	}
}
