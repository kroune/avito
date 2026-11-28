package prompts

import (
	"strings"
	"testing"

	"hackagent/internal/model"
)

func testTask() model.Task {
	return model.Task{
		ID:    7,
		Title: "Candy boxes",
		Statement: "The first line holds n, the number of boxes. Each of the next n lines holds " +
			"an integer weight w_i. Print the number of non-empty groups whose total weight is even.",
		Limits: model.Limits{TimeMS: 2000, TLMS: 4000, MemoryMB: 256, MaxInputB: 1 << 20},
		Samples: []model.Sample{
			{Input: "3\n1 2 3\n", Output: "4\n"},
		},
		AnswerMode: model.AnswerUnique,
		Correct: model.Solution{
			Name: "7-correct", Lang: "cpp",
			Source: "int main(){ /* reference */ return 0; }\n",
		},
		Wrong: []model.Solution{{
			Name: "7-3", Lang: "py",
			Source: "n = int(input())\nprint(2 ** (n - 1) - 1)  # BUG: ignores parity of weights\n",
		}},
	}
}

// testStrategies covers the six required ids and is used for every loop below.
var testStrategyNames = []string{
	"gen_boundary",
	"gen_extremes",
	"gen_families",
	"gen_exhaustive_small",
	"gen_tl_worstcase",
	"case_handcrafted",
}

func TestStrategiesCatalogShape(t *testing.T) {
	all := Strategies()
	if len(all) < 6 {
		t.Fatalf("Strategies() returned %d strategies, want at least 6", len(all))
	}

	seen := map[string]bool{}
	for _, s := range all {
		if s.Name == "" {
			t.Errorf("strategy with empty Name: %+v", s)
		}
		if s.Title == "" {
			t.Errorf("strategy %q has empty Title", s.Name)
		}
		if s.Instructions == "" {
			t.Errorf("strategy %q has empty Instructions", s.Name)
		}
		if s.WhenToUse == "" {
			t.Errorf("strategy %q has empty WhenToUse", s.Name)
		}
		if s.Kind != ArtifactGenerator && s.Kind != ArtifactCase {
			t.Errorf("strategy %q has unknown Kind %q", s.Name, s.Kind)
		}
		if len(s.Instructions) < 200 {
			t.Errorf("strategy %q instructions are too thin (%d bytes)", s.Name, len(s.Instructions))
		}
		if seen[s.Name] {
			t.Errorf("duplicate strategy Name %q", s.Name)
		}
		seen[s.Name] = true
	}

	for _, want := range testStrategyNames {
		s, ok := Lookup(want)
		if !ok {
			t.Errorf("Lookup(%q) not found", want)
			continue
		}
		if s.Name != want {
			t.Errorf("Lookup(%q) returned %q", want, s.Name)
		}
	}

	if s, ok := Lookup("nope"); ok || s.Name != "" {
		t.Errorf("Lookup of an unknown name returned %+v, true", s)
	}
}

func TestStrategiesInstructionsDiffer(t *testing.T) {
	all := Strategies()
	bodies := map[string]string{}
	for _, s := range all {
		if prev, dup := bodies[s.Instructions]; dup {
			t.Errorf("strategies %q and %q share identical instructions", s.Name, prev)
		}
		bodies[s.Instructions] = s.Name
	}
}

func TestAttackContainsRequiredParts(t *testing.T) {
	task := testTask()
	target := task.Wrong[0]

	for _, name := range testStrategyNames {
		s, ok := Lookup(name)
		if !ok {
			t.Fatalf("Lookup(%q) failed", name)
		}
		got := Attack(task, target, s)
		cases := []struct {
			what string
			want string
		}{
			{"target source", "ignores parity of weights"},
			{"language label", "written in Python"},
			{"strategy name", s.Name},
			{"strategy instructions", s.Instructions},
			{"statement", "the number of boxes"},
			{"task title", task.Title},
			{"target name", target.Name},
			{"intended limit", "2000 ms"},
			{"kill threshold", "4000 ms"},
			{"memory limit", "256 MiB"},
			{"input size limit", "1048576 bytes"},
			{"canonical rules", "no tabs, no aligned columns, no empty lines"},
			{"hidden validator", "hidden"},
			{"tool reminder", "Reply with one tool block"},
			{"source fence", "```python"},
		}
		for _, c := range cases {
			if !strings.Contains(got, c.want) {
				t.Errorf("%s: missing %s (%q)", name, c.what, c.want)
			}
		}
		if n := strings.Count(got, "## Strategy"); n != 1 {
			t.Errorf("%s: %d strategy sections, want 1", name, n)
		}
		// No other strategy may be restated in the prompt.
		for _, other := range testStrategyNames {
			if other == s.Name {
				continue
			}
			if strings.Contains(got, other) {
				t.Errorf("%s: prompt mentions the other strategy %q", name, other)
			}
		}
		assertNoFormatErrors(t, name, got)
	}
}

func TestAttackTruncatesLongInputs(t *testing.T) {
	task := testTask()
	task.Statement = strings.Repeat("statement line\n", 5000)
	target := task.Wrong[0]
	target.Source = strings.Repeat("x = 1  # padding\n", 5000)
	s, _ := Lookup("gen_boundary")

	got := Attack(task, target, s)
	if !strings.Contains(got, "[... truncated") {
		t.Fatal("expected a truncation marker for oversized statement and source")
	}
	if len(got) > 6*MaxDocBytes {
		t.Fatalf("prompt grew to %d bytes, truncation did not bound it", len(got))
	}
}

func TestFenceSurvivesBackticks(t *testing.T) {
	got := fence("python", "s = \"```\"\nprint(s)\n")
	if !strings.HasPrefix(got, "````python") {
		t.Fatalf("fence did not widen, got:\n%s", got)
	}
	if !strings.HasSuffix(got, "\n````") {
		t.Fatalf("fence did not close with the widened run, got:\n%s", got)
	}
}

func TestFeedbackRendersAnyAttemptCount(t *testing.T) {
	one := AttemptReport{
		Artifact: "gen.py", Strategy: "gen_boundary", InputBytes: 1240,
		RefVerdict: model.VerdictOK, TargetVerdict: model.VerdictWA,
		CPUMs: 9, TLMS: 4000,
		StdoutDiff: "line 1: reference \"5\", target \"4\"",
	}
	rejected := AttemptReport{
		Artifact: "case.txt", Strategy: "case_handcrafted", InputBytes: 12,
		Rejected:   "gate: missing trailing newline",
		RefVerdict: model.VerdictInvalid, TargetVerdict: model.VerdictInvalid,
		TLMS: 4000,
	}
	rerun := AttemptReport{
		Artifact: "gen2.py", Strategy: "gen_families", InputBytes: 40000,
		RefVerdict: model.VerdictTL, TargetVerdict: model.VerdictTL,
		CPUMs: 9000, TLMS: 4000, StderrTail: "TimeoutError: timed out",
	}

	tests := []struct {
		name     string
		round    int
		attempts []AttemptReport
		notes    string
		want     []string
		wantHits string
	}{
		{
			name:  "zero attempts",
			round: 1,
			want:  []string{"0 attempts, 0 hits.", "Kill threshold 4000 ms", "## What to change", "Reply with one tool block"},
		},
		{
			name:     "one hit",
			round:    2,
			attempts: []AttemptReport{one},
			want: []string{
				"1 attempt, 1 hit.", "gen.py", "strategy gen_boundary",
				"1.2 KiB", "reference: OK | target: WA", "9 ms of the 4000 ms kill threshold",
				"line 1: reference", "is already a hit",
			},
		},
		{
			name:     "three attempts",
			round:    3,
			attempts: []AttemptReport{rejected, rerun, one},
			notes:    "the gate also rejects CRLF",
			want: []string{
				"3 attempts, 1 hit.", "rejected by the gate: gate: missing trailing newline",
				"12 B", "39.1 KiB", "reference: TL | target: TL", "9.00 s",
				"## Gate notes", "the gate also rejects CRLF",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := Feedback(tc.round, tc.attempts, tc.notes)
			assertNoFormatErrors(t, tc.name, got)
			for _, w := range tc.want {
				if !strings.Contains(got, w) {
					t.Errorf("missing %q in:\n%s", w, got)
				}
			}
			if !strings.Contains(got, "4000 ms") {
				t.Error("feedback does not state the TL kill threshold")
			}
		})
	}
}

func TestFeedbackAlwaysSaysWhatToChange(t *testing.T) {
	attempts := []AttemptReport{
		{Artifact: "a.py", Strategy: "gen_families", RefVerdict: model.VerdictOK, TargetVerdict: model.VerdictOK, InputBytes: 300, CPUMs: 120, TLMS: 4000},
		{Artifact: "b.py", Strategy: "gen_extremes", RefVerdict: model.VerdictOK, TargetVerdict: model.VerdictTL, InputBytes: 900000, CPUMs: 4500, TLMS: 4000},
	}
	got := Feedback(4, attempts, "")
	head := got[strings.Index(got, "## What to change"):]
	if strings.Count(head, "\n- ") == 0 {
		t.Fatalf("no actionable item under What to change:\n%s", got)
	}
	if !strings.Contains(head, "Change the shape") {
		t.Errorf("survived-small advice missing:\n%s", head)
	}
}

func TestFeedbackDefaultsMissingThreshold(t *testing.T) {
	got := Feedback(1, []AttemptReport{{Artifact: "g.py", CPUMs: 5}}, "")
	if !strings.Contains(got, "4000 ms") {
		t.Fatalf("zero TLMS was not replaced by the default:\n%s", got)
	}
	assertNoFormatErrors(t, "default tl", got)
}

func TestSystemDocuments(t *testing.T) {
	got := System()
	if strings.Contains(got, fenceToken) {
		t.Error("system prompt still contains the fence placeholder")
	}
	if !strings.Contains(got, "```tool") {
		t.Error("system prompt lacks the ```tool protocol marker")
	}
	for _, tool := range []string{"write", "read", "bash", "finish"} {
		if !strings.Contains(got, tool+" {") {
			t.Errorf("system prompt does not document tool %q", tool)
		}
	}
	for _, want := range []string{
		"4000 ms", "2000 ms", "256 MiB", "Canonical input format",
		"Never invent a tool", "finish", "artifact",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("system prompt missing %q", want)
		}
	}
	if n := len(strings.Fields(got)); n > 1200 {
		t.Errorf("system prompt is %d words, budget is 1200", n)
	}
	assertNoFormatErrors(t, "System", got)
}

func TestExtractHint(t *testing.T) {
	got := ExtractHint("unexpected end of JSON input")
	for _, want := range []string{
		"unexpected end of JSON input",
		"```tool",
		`{"tool":"write","args":{"path":"gen.py","content":"print(1)\n"}}`,
	} {
		if !strings.Contains(got, want) {
			t.Errorf("ExtractHint missing %q", want)
		}
	}
	if strings.Count(got, "```tool") != 1 {
		t.Errorf("ExtractHint should show exactly one syntax example:\n%s", got)
	}
	assertNoFormatErrors(t, "ExtractHint", got)

	empty := ExtractHint("")
	if !strings.Contains(empty, "no tool block was found") {
		t.Errorf("empty error text not handled: %s", empty)
	}
}

func TestBuildersSurviveEmptyTask(t *testing.T) {
	var task model.Task
	var sol model.Solution
	zero := Strategy{}

	defer func() {
		if r := recover(); r != nil {
			t.Fatalf("builder panicked on a zero Task: %v", r)
		}
	}()

	for _, s := range append([]Strategy{zero}, Strategies()...) {
		got := Attack(task, sol, s)
		if got == "" {
			t.Fatalf("Attack returned an empty prompt for strategy %q", s.Name)
		}
		assertNoFormatErrors(t, "Attack/empty", got)
	}
	if Feedback(0, nil, "") == "" {
		t.Fatal("Feedback returned empty output for a zero round")
	}
	if System() == "" || ExtractHint("") == "" {
		t.Fatal("static builders returned empty output")
	}
}

func TestLookupTrimsAndLowercases(t *testing.T) {
	if _, ok := Lookup("  GEN_BOUNDARY\n"); !ok {
		t.Fatal("Lookup should ignore case and surrounding spaces")
	}
}

// assertNoFormatErrors catches unrendered verbs, which is what a mismatched
// argument list leaves behind instead of panicking.
func assertNoFormatErrors(t *testing.T, name, out string) {
	t.Helper()
	if strings.Contains(out, "%!") {
		t.Errorf("%s: fmt produced an error marker:\n%s", name, out)
	}
}

func TestStrategiesReturnsCopy(t *testing.T) {
	first := Strategies()
	first[0].Name = "mutated"
	if _, ok := Lookup("mutated"); ok {
		t.Fatal("Strategies() exposed the internal catalog")
	}
}
