package pipeline

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/llm"
	"hackagent/internal/model"
	"hackagent/internal/prompts"
	"hackagent/internal/runner"
	"hackagent/internal/sched"
	"hackagent/internal/spec"
	"hackagent/internal/store"
	"hackagent/internal/verify"
)

// scriptedLLM answers the chat endpoint with a fixed list of assistant replies
// and repeats the last one when the list is exhausted.
func scriptedLLM(t *testing.T, replies []string) (*httptest.Server, *int64) {
	t.Helper()
	var calls int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.ReadAll(r.Body)
		n := atomic.AddInt64(&calls, 1) - 1
		if n >= int64(len(replies)) {
			n = int64(len(replies) - 1)
		}
		resp := map[string]any{
			"model":   "stub",
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": replies[n]}}},
			"usage":   map[string]any{"prompt_tokens": 100, "completion_tokens": 20},
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(resp)
	}))
	t.Cleanup(srv.Close)
	return srv, &calls
}

type scriptRunner struct {
	byName map[string]model.RunResult
}

func (s *scriptRunner) Prepare(context.Context, model.Solution) error { return nil }
func (s *scriptRunner) Name() string                                  { return "stub" }
func (s *scriptRunner) Run(_ context.Context, spec runner.Spec) (model.RunResult, error) {
	if r, ok := s.byName[spec.Sol.Name]; ok {
		return r, nil
	}
	return model.RunResult{Verdict: model.VerdictOK}, nil
}

func testTask() model.Task {
	return model.Task{
		ID:         1,
		Title:      "Скорая помощь",
		Statement:  "Given five integers, print the entrance and the floor.",
		Limits:     model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256},
		AnswerMode: model.AnswerUnique,
		Correct:    model.Solution{Name: "1-correct", Lang: "py", Source: "print(1)"},
		Wrong: []model.Solution{{
			Name:   "1-1",
			Lang:   "py",
			Source: "a,b=map(int,input().split())\nfor i in range(b):\n  for j in range(b):\n    pass\n",
		}},
	}
}

func newOptions(t *testing.T, srvURL string, run *scriptRunner, dir string) *Options {
	t.Helper()
	st, err := store.Open(filepath.Join(dir, "breakers"))
	if err != nil {
		t.Fatal(err)
	}
	client := llm.New(llm.Config{BaseURL: srvURL, Model: "stub", MaxTokens: 1000},
		&llm.Budget{InPerHour: 1 << 20, OutPerHour: 1 << 20, InTotal: 1 << 20, OutTotal: 1 << 20})
	gate := &verify.Gate{Runner: run, MinMargin: 1.4}
	// Most pair tests use a scripted runner and an explicit accepting spec
	// fixture; the C++ spec integration test below installs the real runner.
	gate.ValidatorFor = func(model.Task) string { return "/fixture/task.spec" }
	gate.Validate = func(context.Context, string, string) (bool, string, error) {
		return true, "ok", nil
	}
	return &Options{
		WorkDir:       filepath.Join(dir, "work"),
		Gate:          gate,
		Store:         st,
		LLM:           client,
		NoTriage:      true,
		MaxSeeds:      2,
		Rounds:        1,
		MaxStrategies: 1,
		PairBudget:    60 * time.Second,
		GenTimeout:    20 * time.Second,
		Logf:          t.Logf,
	}
}

func TestRunPairRecordsTriage(t *testing.T) {
	dir := t.TempDir()
	triage := `{"bug_class":"complexity","hypothesis":"quadratic loop","strategies":["gen_tl_worstcase"],"confidence":"high"}`
	write := "```tool\n{\"tool\":\"write\",\"args\":{\"path\":\"gen.py\",\"content\":\"print(1, 2)\\n\"}}\n```"
	finish := "```tool\n{\"tool\":\"finish\",\"args\":{\"artifact\":\"gen.py\"}}\n```"
	srv, calls := scriptedLLM(t, []string{triage, write, finish})
	task := testTask()
	run := &scriptRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-1":       {Verdict: model.VerdictTL, CPUms: 12000}, // 3x the limit: past the calibrated Python margin
	}}
	opts := newOptions(t, srv.URL, run, dir)
	opts.NoTriage = false
	res := RunPair(context.Background(), opts, task, task.Wrong[0])
	if !res.CandidateReady || res.Found || res.Strategy != "gen_tl_worstcase" {
		t.Fatalf("triage order was not followed or local candidate was treated as a server hack: %+v", res)
	}
	if got := atomic.LoadInt64(calls); got != 3 {
		t.Fatalf("model calls %d, want 3 (triage + write + finish)", got)
	}
	best, _ := opts.Store.Best(1, "1-1")
	if best.BugClass != "complexity" || best.Hypothesis != "quadratic loop" {
		t.Fatalf("record lacks the triage rationale: %+v", best)
	}
}

func TestRunPairProvesAndStoresACandidate(t *testing.T) {
	dir := t.TempDir()
	write := "Here is a generator.\n```tool\n{\"tool\":\"write\",\"args\":{\"path\":\"gen.py\",\"content\":\"print(1, 2)\\n\"}}\n```"
	finish := "```tool\n{\"tool\":\"finish\",\"args\":{\"notes\":\"small case\",\"artifact\":\"gen.py\"}}\n```"
	srv, calls := scriptedLLM(t, []string{write, finish})

	task := testTask()
	run := &scriptRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-1":       {Verdict: model.VerdictTL, CPUms: 12000}, // 3x the limit: past the calibrated Python margin
	}}
	opts := newOptions(t, srv.URL, run, dir)

	res := RunPair(context.Background(), opts, task, task.Wrong[0])
	if !res.CandidateReady || res.Found {
		t.Fatalf("expected a local candidate, not a server hack, got %+v", res)
	}
	if res.Strategy != "gen_families" {
		t.Fatalf("strategy %q", res.Strategy)
	}
	// Two model calls: one to write the artifact, one to finish. This is the
	// property that keeps the token budget per pair constant.
	if got := atomic.LoadInt64(calls); got != 2 {
		t.Fatalf("model was called %d times, want 2", got)
	}

	best, ok := opts.Store.Best(1, "1-1")
	if !ok {
		t.Fatal("no accepted candidate in the store")
	}
	if !best.Accepted || best.Evidence.TargetVerdict != model.VerdictTL {
		t.Fatalf("stored candidate %+v", best)
	}
	if best.Evidence.Margin < 1.4 {
		t.Fatalf("margin %.2f was accepted although it is below the threshold", best.Evidence.Margin)
	}
	if best.Strategy != "gen_families" || best.InputBytes == 0 {
		t.Fatalf("record is missing proof fields: %+v", best)
	}
	raw, err := os.ReadFile(best.InputPath)
	if err != nil {
		t.Fatalf("winning input is not readable: %v", err)
	}
	if string(raw) != "1 2\n" {
		t.Fatalf("winning input %q", string(raw))
	}
}

func TestRunPairRejectsWhenNothingFails(t *testing.T) {
	dir := t.TempDir()
	write := "```tool\n{\"tool\":\"write\",\"args\":{\"path\":\"gen.py\",\"content\":\"print(3, 4)\\n\"}}\n```"
	finish := "```tool\n{\"tool\":\"finish\",\"args\":{\"artifact\":\"gen.py\"}}\n```"
	srv, _ := scriptedLLM(t, []string{write, finish})

	task := testTask()
	run := &scriptRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-1":       {Verdict: model.VerdictOK, Stdout: "1"},
	}}
	opts := newOptions(t, srv.URL, run, dir)
	res := RunPair(context.Background(), opts, task, task.Wrong[0])
	if res.Found {
		t.Fatal("nothing fails, so nothing may be reported as proven")
	}
	if _, ok := opts.Store.Best(1, "1-1"); ok {
		t.Fatal("store must stay empty")
	}
}

func TestRunPairSurvivesMissingArtifact(t *testing.T) {
	dir := t.TempDir()
	finish := "```tool\n{\"tool\":\"finish\",\"args\":{\"artifact\":\"nothing.py\"}}\n```"
	srv, _ := scriptedLLM(t, []string{finish})
	task := testTask()
	opts := newOptions(t, srv.URL, &scriptRunner{byName: map[string]model.RunResult{}}, dir)
	res := RunPair(context.Background(), opts, task, task.Wrong[0])
	if res.Found {
		t.Fatal("a missing artifact cannot produce a countertest")
	}
}

func TestHasLoops(t *testing.T) {
	if !hasLoops("for i in range(n):\n  for j in range(n):\n    pass") {
		t.Fatal("nested loops must look superlinear")
	}
	if hasLoops("print(input())") {
		t.Fatal("straight line code is not superlinear")
	}
	if !hasLoops("while (x < n) { x++; }") {
		t.Fatal("a C++ while loop must count")
	}
}

func TestPlanStrategiesStartsWithCheapFamilies(t *testing.T) {
	plan := planStrategies(testTask(), testTask().Wrong[0], prompts.Triage{BugClass: "unknown"})
	if len(plan) == 0 || plan[0].Name != "gen_families" {
		t.Fatalf("plan %v", plan)
	}
	names := map[string]bool{}
	for _, s := range plan {
		names[s.Name] = true
	}
	if !names["gen_tl_worstcase"] {
		t.Fatal("a superlinear target must get a timeout strategy in the plan")
	}
}

func TestPlanFollowsTriage(t *testing.T) {
	tr := prompts.Triage{BugClass: "complexity", Strategies: []string{"gen_tl_worstcase", "bogus_name"}}
	plan := planStrategies(testTask(), testTask().Wrong[0], tr)
	if plan[0].Name != "gen_tl_worstcase" {
		t.Fatalf("triage order ignored: %s", planNames(plan))
	}
	for _, s := range plan {
		if s.Name == "bogus_name" {
			t.Fatal("unknown strategy names must be dropped")
		}
	}
	seen := map[string]int{}
	for _, s := range plan {
		seen[s.Name]++
		if seen[s.Name] > 1 {
			t.Fatalf("strategy %s planned twice", s.Name)
		}
	}
}

func TestParseTriage(t *testing.T) {
	tr, ok := parseTriage("Sure.\n{\"bug_class\":\"overflow\",\"hypothesis\":\"int32 sum\",\"strategies\":[\"gen_extremes\",\"nope\"],\"confidence\":\"high\"}\n")
	if !ok || tr.BugClass != "overflow" || len(tr.Strategies) != 1 || tr.Strategies[0] != "gen_extremes" {
		t.Fatalf("parsed %+v ok=%v", tr, ok)
	}
	if tr, ok := parseTriage("{\"bug_class\":\"made_up\"}"); !ok || tr.BugClass != "unknown" {
		t.Fatalf("unknown class must normalise: %+v", tr)
	}
	if _, ok := parseTriage("no json here"); ok {
		t.Fatal("garbage must not parse")
	}
}

func TestPairTokenCapStopsFurtherStrategies(t *testing.T) {
	dir := t.TempDir()
	// Every reply is a write that never finishes and never hits, so without a
	// cap the pair would walk through all planned strategies.
	write := "```tool\n{\"tool\":\"write\",\"args\":{\"path\":\"gen.py\",\"content\":\"print(3, 4)\\n\"}}\n```"
	srv, calls := scriptedLLM(t, []string{write})
	task := testTask()
	run := &scriptRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-1":       {Verdict: model.VerdictOK, Stdout: "1"},
	}}
	opts := newOptions(t, srv.URL, run, dir)
	opts.MaxStrategies = 4
	opts.Rounds = 2
	opts.PairTokens = 250 // the stub reports 100 input tokens per call
	res := RunPair(context.Background(), opts, task, task.Wrong[0])
	if res.Found {
		t.Fatal("nothing can be proven here")
	}
	if got := atomic.LoadInt64(calls); got > 6 {
		t.Fatalf("token cap ignored: %d model calls", got)
	}
	if res.InTokens < 250 {
		t.Fatalf("usage not accounted: %d", res.InTokens)
	}
}

func TestCrossGateProvesSiblingsWithoutModelCalls(t *testing.T) {
	dir := t.TempDir()
	write := "```tool\n{\"tool\":\"write\",\"args\":{\"path\":\"gen.py\",\"content\":\"print(1, 2)\\n\"}}\n```"
	finish := "```tool\n{\"tool\":\"finish\",\"args\":{\"artifact\":\"gen.py\"}}\n```"
	srv, calls := scriptedLLM(t, []string{write, finish})

	task := testTask()
	task.Wrong = append(task.Wrong,
		model.Solution{Name: "1-2", Lang: "py", Source: "print(2)"},
		model.Solution{Name: "1-3", Lang: "py", Source: "print(1)"},
		model.Solution{Name: "1-4", Lang: "py", Source: "print(1)"},
	)
	run := &scriptRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-1":       {Verdict: model.VerdictOK, Stdout: "1"}, // the attacked pair survives
		"1-2":       {Verdict: model.VerdictRE},              // a sibling crashes on the same bytes
		"1-3":       {Verdict: model.VerdictOK, Stdout: "1"}, // a sibling survives
		"1-4":       {Verdict: model.VerdictWA, Stdout: "9"}, // already proven, must be skipped
	}}
	opts := newOptions(t, srv.URL, run, dir)
	opts.SkipProven = true
	opts.Lifecycle = NewLifecycle()
	opts.Lifecycle.Proof(model.Candidate{TaskID: 1, Target: "1-4", Strategy: "earlier", Accepted: true})
	if err := opts.Store.Append(model.Candidate{TaskID: 1, Target: "1-4", Strategy: "earlier", Accepted: true, Score: 80, InputSHA: "old", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}

	res := RunPair(context.Background(), opts, task, task.Wrong[0])
	if res.Found {
		t.Fatal("1-1 answers correctly and must not be reported as proven")
	}
	if got := atomic.LoadInt64(calls); got != 2 {
		t.Fatalf("cross-gating must not call the model: %d calls", got)
	}
	best, ok := opts.Store.Best(1, "1-2")
	if !ok || best.Evidence.TargetVerdict != model.VerdictRE || best.Strategy != "cross:gen_families" {
		t.Fatalf("sibling 1-2 not proven by cross-gate: %+v ok=%v", best, ok)
	}
	if raw, err := os.ReadFile(best.InputPath); err != nil || string(raw) != "1 2\n" {
		t.Fatalf("cross proof input not persisted: %q %v", raw, err)
	}
	if _, ok := opts.Store.Best(1, "1-3"); ok {
		t.Fatal("a sibling that survives must not get a record")
	}
	if b, _ := opts.Store.Best(1, "1-4"); b.Strategy != "earlier" {
		t.Fatalf("an already proven sibling was re-gated: %+v", b)
	}
	// A later RunPair stops only after the server confirms the cross-gated
	// candidate; its local presence alone is not enough.
	opts.Lifecycle.Proof(model.Candidate{TaskID: 1, Target: "1-2", Strategy: "server_hacked", Accepted: true})
	res = RunPair(context.Background(), opts, task, task.Wrong[1])
	if !res.Found || res.Strategy != "server_hacked" {
		t.Fatalf("server-confirmed pair was attacked again: %+v", res)
	}
	if got := atomic.LoadInt64(calls); got != 2 {
		t.Fatalf("model called for a pair that was already proven: %d calls", got)
	}
}

func TestRunPairContinuesAfterLocalCandidateUntilServerVerdict(t *testing.T) {
	dir := t.TempDir()
	write := "```tool\n" + `{"tool":"write","args":{"path":"gen.py","content":"print(1, 2)\n"}}` + "\n```"
	finish := "```tool\n{\"tool\":\"finish\",\"args\":{\"artifact\":\"gen.py\"}}\n```"
	srv, calls := scriptedLLM(t, []string{write, finish, write, finish})
	task := testTask()
	run := &scriptRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-1":       {Verdict: model.VerdictRE},
	}}
	opts := newOptions(t, srv.URL, run, dir)
	opts.Lifecycle = NewLifecycle()
	opts.SkipProven = true
	opts.MaxStrategies = 2
	res := RunPair(context.Background(), opts, task, task.Wrong[0])
	if !res.CandidateReady || res.Found {
		raw, _ := os.ReadFile(filepath.Join(dir, "work", "1-1", "gen_families", "gen.py"))
		t.Fatalf("local candidate must not be a server success: %+v; generator=%q", res, raw)
	}
	if got := atomic.LoadInt64(calls); got != 4 {
		t.Fatalf("worker stopped after the first local candidate: %d model calls, want 4", got)
	}
	all, err := opts.Store.LoadAll(1)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range all {
		if !c.Accepted && c.Strategy == "none" {
			t.Fatalf("a pair with local candidates was recorded as a miss: %+v", c)
		}
	}
	opts.Lifecycle.Proof(model.Candidate{TaskID: 1, Target: "1-1", Accepted: true})
	res = RunPair(context.Background(), opts, task, task.Wrong[0])
	if !res.Found || res.Strategy != "server_hacked" {
		t.Fatalf("server verdict did not close the pair: %+v", res)
	}
	if got := atomic.LoadInt64(calls); got != 4 {
		t.Fatalf("server-confirmed pair spent more model calls: %d", got)
	}
}

func TestReusedWorkspacePurgesAndNeverHarvestsLegacyPythonSpecs(t *testing.T) {
	root := t.TempDir()
	ws, err := agent.NewWorkspace(root)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"spec.py", "speclib.py"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte("legacy executable Python"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	task := testTask()
	if err := seedWorkspace(task, task.Wrong[0], ws); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"spec.py", "speclib.py"} {
		if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
			t.Fatalf("legacy %s survived workspace reuse: %v", name, err)
		}
		// Even if a stale file is introduced between seeding and harvesting,
		// it is permanently ineligible as an attack artifact.
		if err := os.WriteFile(filepath.Join(root, name), []byte("stale"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got := harvestArtifact(root, prompts.ArtifactGenerator); got != "" {
		t.Fatalf("legacy Python spec harvested as %q", got)
	}
}

func TestRunPairSeedsSpecAndReportsFuzzerStatus(t *testing.T) {
	dir := t.TempDir()
	write := "```tool\n{\"tool\":\"write\",\"args\":{\"path\":\"gen.py\",\"content\":\"print(1, 2, 3, 4, 5)\\n\"}}\n```"
	finish := "```tool\n{\"tool\":\"finish\",\"args\":{\"artifact\":\"gen.py\"}}\n```"
	srv, _ := scriptedLLM(t, []string{write, finish})
	task := testTask()
	run := &scriptRunner{byName: map[string]model.RunResult{
		"1-correct": {Verdict: model.VerdictOK, Stdout: "1"},
		"1-1":       {Verdict: model.VerdictRE},
	}}
	opts := newOptions(t, srv.URL, run, dir)
	specPath := filepath.Join(dir, "specs", "1.spec")
	if err := os.MkdirAll(filepath.Dir(specPath), 0o755); err != nil {
		t.Fatal(err)
	}
	sourcePath := filepath.Join(dir, "specs", "1.cpp")
	if err := os.WriteFile(sourcePath, []byte(spec.GoodSpec), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := spec.Compile(context.Background(), sourcePath, specPath); err != nil {
		t.Fatal(err)
	}
	opts.SpecFor = func(model.Task) string { return specPath }
	opts.Gate.ValidatorFor = func(model.Task) string { return specPath }
	opts.Gate.Validate = spec.Validate
	opts.FuzzStatus = func(model.Task, model.Solution) *prompts.FuzzStatus {
		return &prompts.FuzzStatus{Running: true, Profiles: []prompts.FuzzProfile{{Name: "tiny", Tried: 7, Survived: 7}}}
	}
	opts.Sched = sched.New(2, 1)
	res := RunPair(context.Background(), opts, task, task.Wrong[0])
	if !res.CandidateReady || res.Found {
		t.Fatalf("expected a local candidate, got %+v", res)
	}
	wsDir := filepath.Join(dir, "work", "1-1", "gen_families")
	for _, name := range []string{"spec", "spec.cpp"} {
		if _, err := os.Stat(filepath.Join(wsDir, name)); err != nil {
			t.Fatalf("%s must be seeded into the workspace: %v", name, err)
		}
	}
	transcript, err := os.ReadFile(filepath.Join(wsDir, "transcript.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"Fuzzer status", "| tiny | 7 | 7 |", "do not write a brute-force loop", "./spec validate"} {
		if !strings.Contains(string(transcript), want) {
			t.Fatalf("prompt lacks %q", want)
		}
	}
	best, _ := opts.Store.Best(1, "1-1")
	if best.Artifact != "generator" {
		t.Fatalf("artifact kind %q, want generator", best.Artifact)
	}
	if raw, _ := os.ReadFile(best.InputPath); string(raw) != "1 2 3 4 5\n" {
		t.Fatalf("attack generator must produce the input: %q", raw)
	}
}
