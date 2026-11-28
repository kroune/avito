package arbiter

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"hackagent/internal/llm"
	"hackagent/internal/model"
	"hackagent/internal/synth"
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

// tool renders one tool block the way the agent protocol expects it.
func tool(name string, args map[string]any) string {
	raw, _ := json.Marshal(map[string]any{"tool": name, "args": args})
	return "```tool\n" + string(raw) + "\n```\n"
}

func write(path, content string) string {
	return tool("write", map[string]any{"path": path, "content": content})
}

func finish() string {
	return tool("finish", map[string]any{"notes": "done", "artifact": "verdict.json"})
}

func verdictJSON(v map[string]any) string {
	raw, _ := json.Marshal(v)
	return write("verdict.json", string(raw))
}

func requirePython(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 not installed")
	}
}

func toyTask() model.Task {
	return model.Task{
		ID:         42,
		Title:      "Permute",
		Statement:  "Print n and then the n numbers in any order. 1 <= n <= 100.",
		AnswerMode: model.AnswerMulti,
		Samples:    []model.Sample{{Input: "3\n3 1 2", Output: "3\n1 2 3"}},
	}
}

// byteChecker accepts only a target identical to the reference, which is wrong
// for a task that allows any order.
const byteChecker = `import sys
inp, ref, tgt = sys.argv[1:4]
if open(ref).read() == open(tgt).read():
    print("same"); sys.exit(0)
print("differs"); sys.exit(1)
`

// smallValidator accepts n up to 10 although the statement allows 100.
const smallValidator = `import sys
toks = open(sys.argv[1]).read().split()
n = int(toks[0])
sys.exit(0 if 1 <= n <= 10 else 1)
`

func checkerSpec() synth.Spec {
	return synth.Spec{
		Kind:     "checker",
		Artifact: "checker.py",
		Contract: "python3 checker.py <input> <reference_output> <target_output>: exit 0 when the target is a correct answer, exit 1 when it is not, exit 2 on an internal error.",
	}
}

func validatorSpec() synth.Spec {
	return synth.Spec{
		Kind:     "validator",
		Artifact: "validator.py",
		Contract: "python3 validator.py <input>: exit 0 when the input satisfies every constraint of the statement, exit 1 otherwise.",
	}
}

const (
	harnessMarker    = "# writer harness marker"
	transcriptMarker = "writer-transcript-marker"
)

// setup builds a writer workspace the way synth leaves it, installs the
// artifact there and returns its path and the arbiter's workspace directory.
func setup(t *testing.T, artifactName, source string) (artifact, wsDir string) {
	t.Helper()
	requirePython(t)
	writer := filepath.Join(t.TempDir(), "work", "42")
	files := map[string]string{
		"statement.md":     toyTask().Statement,
		"samples/1.in":     "3\n3 1 2\n",
		"samples/1.out":    "3\n1 2 3\n",
		"samples/1.ref":    "3\n2 1 3\n",
		"refs/extra.txt":   "ref material",
		"harness.py":       harnessMarker + "\n",
		"transcript.jsonl": transcriptMarker + "\n",
		artifactName:       source,
	}
	for name, body := range files {
		p := filepath.Join(writer, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return filepath.Join(writer, artifactName), writer + "-arbiter"
}

func newArbiter(t *testing.T, replies []string) (*LLM, *int64) {
	t.Helper()
	srv, calls := scriptedLLM(t, replies)
	client := llm.New(llm.Config{BaseURL: srv.URL, Model: "stub", MaxTokens: 1000}, nil)
	return &LLM{Client: client, Logf: t.Logf}, calls
}

func TestAcceptVerdictSeedsWorkspaceAndReportsUsage(t *testing.T) {
	artifact, wsDir := setup(t, "checker.py", byteChecker)
	arb, calls := newArbiter(t, []string{
		verdictJSON(map[string]any{"verdict": "accept"}),
		finish(),
	})
	used, err := arb.Review(context.Background(), toyTask(), checkerSpec(), nil, artifact, wsDir)
	if err != nil {
		t.Fatalf("accept verdict must yield nil, got %v", err)
	}
	if got := atomic.LoadInt64(calls); got != 2 {
		t.Fatalf("model calls %d, want 2", got)
	}
	if used.InputTokens != 200 || used.OutputTokens != 40 {
		t.Fatalf("usage %+v, want the session's 200/40", used)
	}

	// The reviewer sees the writer's material and the artifact, not the
	// writer's transcript.
	for _, f := range []string{"statement.md", "samples/1.in", "samples/1.out", "samples/1.ref", "refs/extra.txt", "harness.py", "checker.py", "verdict.json"} {
		if _, err := os.Stat(filepath.Join(wsDir, f)); err != nil {
			t.Fatalf("workspace lacks %s: %v", f, err)
		}
	}
	if raw, _ := os.ReadFile(filepath.Join(wsDir, "harness.py")); !strings.Contains(string(raw), harnessMarker) {
		t.Fatal("harness.py was not copied from the writer")
	}
	if raw, _ := os.ReadFile(filepath.Join(wsDir, "checker.py")); string(raw) != byteChecker {
		t.Fatal("artifact copy differs from the original")
	}
	if raw, _ := os.ReadFile(filepath.Join(wsDir, "transcript.jsonl")); strings.Contains(string(raw), transcriptMarker) {
		t.Fatal("the writer's transcript leaked into the reviewer's workspace")
	}
}

func TestRejectConfirmedByExitCode(t *testing.T) {
	artifact, wsDir := setup(t, "checker.py", byteChecker)
	arb, _ := newArbiter(t, []string{
		write("in.txt", "3\n3 1 2\n") +
			write("ref.txt", "3\n1 2 3\n") +
			write("target.txt", "3\n3 2 1\n") +
			verdictJSON(map[string]any{
				"verdict": "reject",
				"case":    "reordered answer",
				"want":    "exit 0: the statement allows the numbers in any order",
				"got":     "exit 1 (differs)",
				"files":   map[string]any{"input": "in.txt", "ref": "ref.txt", "target": "target.txt"},
			}),
		finish(),
	})
	used, err := arb.Review(context.Background(), toyTask(), checkerSpec(), nil, artifact, wsDir)
	var ce *synth.CaseError
	if !errors.As(err, &ce) {
		t.Fatalf("expected a CaseError, got %v", err)
	}
	if ce.Case != "arbiter: reordered answer" {
		t.Fatalf("case %q", ce.Case)
	}
	if ce.Target != "3\n3 1 2\n" {
		t.Fatalf("Target must carry the input, got %q", ce.Target)
	}
	if !strings.HasPrefix(ce.Want, "exit 0") || !strings.HasPrefix(ce.Got, "exit 1") {
		t.Fatalf("want/got not passed through: %q / %q", ce.Want, ce.Got)
	}
	if used.InputTokens != 200 {
		t.Fatalf("usage %+v", used)
	}
}

func TestRejectWithWrongExitCodeIsIgnored(t *testing.T) {
	artifact, wsDir := setup(t, "checker.py", byteChecker)
	// The reviewer claims the checker accepted a wrong answer; it did not.
	arb, _ := newArbiter(t, []string{
		write("in.txt", "3\n3 1 2\n") +
			write("ref.txt", "3\n1 2 3\n") +
			write("target.txt", "3\n9 9 9\n") +
			verdictJSON(map[string]any{
				"verdict": "reject",
				"case":    "not a permutation",
				"want":    "exit 1: the numbers must be those of the input",
				"got":     "exit 0 (same)",
				"files":   map[string]any{"input": "in.txt", "ref": "ref.txt", "target": "target.txt"},
			}),
		finish(),
	})
	used, err := arb.Review(context.Background(), toyTask(), checkerSpec(), nil, artifact, wsDir)
	if err != nil {
		t.Fatalf("an unconfirmed rejection must be ignored, got %v", err)
	}
	if used.InputTokens == 0 {
		t.Fatal("usage must be reported on the accept path too")
	}
}

func TestRejectOnEditedCopyIsIgnored(t *testing.T) {
	artifact, wsDir := setup(t, "checker.py", byteChecker)
	// The reviewer rewrites its copy to fail, then reports the copy's exit
	// code. Confirmation runs the original, which accepts an identical target.
	arb, _ := newArbiter(t, []string{
		write("checker.py", "import sys\nsys.exit(1)\n") +
			write("in.txt", "3\n3 1 2\n") +
			write("ref.txt", "3\n1 2 3\n") +
			write("target.txt", "3\n1 2 3\n") +
			verdictJSON(map[string]any{
				"verdict": "reject",
				"case":    "identity",
				"want":    "exit 0: the reference itself is correct",
				"got":     "exit 1",
				"files":   map[string]any{"input": "in.txt", "ref": "ref.txt", "target": "target.txt"},
			}),
		finish(),
	})
	if _, err := arb.Review(context.Background(), toyTask(), checkerSpec(), nil, artifact, wsDir); err != nil {
		t.Fatalf("a claim about an edited copy must not reject the original, got %v", err)
	}
	if raw, _ := os.ReadFile(artifact); string(raw) != byteChecker {
		t.Fatal("the original artifact was modified")
	}
}

func TestSelfContradictoryRejectIsIgnored(t *testing.T) {
	artifact, wsDir := setup(t, "checker.py", byteChecker)
	arb, _ := newArbiter(t, []string{
		write("in.txt", "3\n3 1 2\n") +
			write("ref.txt", "3\n1 2 3\n") +
			write("target.txt", "3\n3 2 1\n") +
			verdictJSON(map[string]any{
				"verdict": "reject",
				"case":    "confused",
				"want":    "exit 1 for a wrong answer",
				"got":     "exit 1 (differs)",
				"files":   map[string]any{"input": "in.txt", "ref": "ref.txt", "target": "target.txt"},
			}),
		finish(),
	})
	if _, err := arb.Review(context.Background(), toyTask(), checkerSpec(), nil, artifact, wsDir); err != nil {
		t.Fatalf("want and got naming the same exit code is no rejection, got %v", err)
	}
}

func TestValidatorRejectUsesSingleInput(t *testing.T) {
	artifact, wsDir := setup(t, "validator.py", smallValidator)
	arb, _ := newArbiter(t, []string{
		write("big.txt", "11\n1 2 3 4 5 6 7 8 9 10 11\n") +
			verdictJSON(map[string]any{
				"verdict": "reject",
				"case":    "n above 10",
				"want":    "exit 0: the statement allows n up to 100",
				"got":     "exit 1",
				"files":   map[string]any{"input": "big.txt"},
			}),
		finish(),
	})
	_, err := arb.Review(context.Background(), toyTask(), validatorSpec(), nil, artifact, wsDir)
	var ce *synth.CaseError
	if !errors.As(err, &ce) || ce.Case != "arbiter: n above 10" {
		t.Fatalf("expected the validator rejection, got %v", err)
	}
	if !strings.HasPrefix(ce.Target, "11\n") {
		t.Fatalf("Target %q", ce.Target)
	}
}

func TestRejectWithoutExitCodeIsTakenAsIs(t *testing.T) {
	artifact, wsDir := setup(t, "validator.py", smallValidator)
	arb, _ := newArbiter(t, []string{
		write("in.txt", "5\n1 2 3 4 5\n") +
			verdictJSON(map[string]any{
				"verdict": "reject",
				"case":    "vague",
				"want":    "accept a valid input",
				"got":     "it was rejected",
				"files":   map[string]any{"input": "in.txt"},
			}),
		finish(),
	})
	_, err := arb.Review(context.Background(), toyTask(), validatorSpec(), nil, artifact, wsDir)
	var ce *synth.CaseError
	if !errors.As(err, &ce) || ce.Case != "arbiter: vague" {
		t.Fatalf("a claim without an exit code is taken at its word, got %v", err)
	}
}

func TestRejectNamingMissingFilesIsIgnored(t *testing.T) {
	artifact, wsDir := setup(t, "checker.py", byteChecker)
	arb, _ := newArbiter(t, []string{
		verdictJSON(map[string]any{
			"verdict": "reject",
			"case":    "phantom",
			"want":    "exit 0",
			"got":     "exit 1",
			"files":   map[string]any{"input": "nope.txt", "ref": "nope.txt", "target": "nope.txt"},
		}),
		finish(),
	})
	if _, err := arb.Review(context.Background(), toyTask(), checkerSpec(), nil, artifact, wsDir); err != nil {
		t.Fatalf("files that were never written cannot back a rejection, got %v", err)
	}
}

func TestMissingVerdictAccepts(t *testing.T) {
	artifact, wsDir := setup(t, "checker.py", byteChecker)
	arb, _ := newArbiter(t, []string{finish()})
	used, err := arb.Review(context.Background(), toyTask(), checkerSpec(), nil, artifact, wsDir)
	if err != nil {
		t.Fatalf("missing verdict.json must accept, got %v", err)
	}
	if used.InputTokens != 100 {
		t.Fatalf("usage %+v", used)
	}
}

func TestMalformedVerdictAccepts(t *testing.T) {
	artifact, wsDir := setup(t, "checker.py", byteChecker)
	arb, _ := newArbiter(t, []string{write("verdict.json", "reject!!"), finish()})
	if _, err := arb.Review(context.Background(), toyTask(), checkerSpec(), nil, artifact, wsDir); err != nil {
		t.Fatalf("malformed verdict.json must accept, got %v", err)
	}
	arb, _ = newArbiter(t, []string{verdictJSON(map[string]any{"verdict": "maybe"}), finish()})
	if _, err := arb.Review(context.Background(), toyTask(), checkerSpec(), nil, artifact, wsDir); err != nil {
		t.Fatalf("an unknown verdict must accept, got %v", err)
	}
}

func TestUnfinishedReviewAccepts(t *testing.T) {
	artifact, wsDir := setup(t, "checker.py", byteChecker)
	arb, calls := newArbiter(t, []string{write("in.txt", "1\n1\n")})
	arb.MaxTurns = 2
	used, err := arb.Review(context.Background(), toyTask(), checkerSpec(), nil, artifact, wsDir)
	if err != nil {
		t.Fatalf("a reviewer that never finishes must accept, got %v", err)
	}
	if got := atomic.LoadInt64(calls); got != 2 {
		t.Fatalf("model calls %d, want the turn cap of 2", got)
	}
	if used.InputTokens != 200 {
		t.Fatalf("usage %+v", used)
	}
}

func TestArtifactInsideArbiterWorkspaceIsRefused(t *testing.T) {
	requirePython(t)
	wsDir := filepath.Join(t.TempDir(), "x-arbiter")
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	inside := filepath.Join(wsDir, "checker.py")
	if err := os.WriteFile(inside, []byte(byteChecker), 0o644); err != nil {
		t.Fatal(err)
	}
	arb, _ := newArbiter(t, []string{finish()})
	if _, err := arb.Review(context.Background(), toyTask(), checkerSpec(), nil, inside, wsDir); err == nil {
		t.Fatal("an artifact inside the workspace about to be wiped must be refused")
	}
}

func TestExitCodeIn(t *testing.T) {
	for _, tc := range []struct {
		in   string
		code int
		ok   bool
	}{
		{"exit 1 (differs)", 1, true},
		{"Exit code: 0", 0, true},
		{"the checker exited with status 2 on this input", 2, true},
		{"exit=1", 1, true},
		{"exit 0, although 1 was required", 0, true},
		{"it rejected the output", 0, false},
		{"", 0, false},
	} {
		code, ok := exitCodeIn(tc.in)
		if ok != tc.ok || code != tc.code {
			t.Fatalf("exitCodeIn(%q) = %d, %v; want %d, %v", tc.in, code, ok, tc.code, tc.ok)
		}
	}
}

func TestPromptsCarryContractAndVerdictShape(t *testing.T) {
	sys := systemPrompt(checkerSpec(), "checker.py")
	for _, want := range []string{"```tool", "verdict.json", "<reference_output>", "\"reject\"", "never edit it", "input, ref and target"} {
		if !strings.Contains(sys, want) {
			t.Fatalf("system prompt lacks %q", want)
		}
	}
	if sys := systemPrompt(validatorSpec(), "validator.py"); !strings.Contains(sys, "input only") {
		t.Fatal("validator prompt must say files needs only input")
	}
	tp := taskPrompt(toyTask(), checkerSpec(), "checker.py", byteChecker)
	for _, want := range []string{"Problem 42", "any order", "open(ref).read()", "samples/1.in", "artifact \"verdict.json\""} {
		if !strings.Contains(tp, want) {
			t.Fatalf("task prompt lacks %q", want)
		}
	}
}
