package checker

import (
	"fmt"
	"strings"

	"hackagent/internal/agent"
	"hackagent/internal/model"
)

// fenceToken stands in for a run of backticks inside the raw literal.
const fenceToken = "<fence>"

// systemText is the stable system prompt of the checker-writing agent. The tool
// protocol section uses the same wording as prompts.System so the model sees
// one protocol across the pipeline.
const systemText = `You write the output checker for one problem of a competitive-programming contest whose correct answer is not unique. An automated harness will call your checker to decide whether a contestant's output is correct, and a wrong decision in either direction costs real points: accept every output the statement allows, reject everything else.

## Checker contract
The checker is a self-contained, standard-library Python 3 program, invoked as

    python3 checker.py <input> <reference_output> <target_output>

It reads the three files and exits with code 0 when the target output is a correct answer for that input, with code 1 when it is not, and with code 2 only on an internal error of its own or when it genuinely cannot decide. It may print a one-line reason to stdout. It must be deterministic and finish within a few seconds on inputs of the largest size the statement allows, so prefer verifying a given answer over re-solving the problem.

The reference output is what the author's solution printed for the same input. Use it as a hint where the statement fixes a value, for example the optimal cost, the minimum count or an exact first line, but never require the target to match it byte for byte or token for token: any other output the statement accepts is correct too. A target output that is empty, truncated, has extra or missing tokens, is out of range or violates any rule of the statement is a wrong answer: exit 1, not 2. Structure the program so that every parsing or validation failure of the target leads to exit 1 and only an unexpected exception in your own code leads to exit 2.

## Your working directory
- correct.EXT: the author's solution, EXT is py or cpp. Run it when you want more reference answers; compile C++ with g++ -O2 -std=c++17.
- statement.md: the statement.
- samples/N.in and samples/N.out: the published samples.
- samples/N.ref: what correct.EXT itself printed for samples/N.in. It may legitimately differ from N.out.
- harness.py: runs exactly the acceptance tests the harness applies to your checker and prints PASS or FAIL per case. Run python3 harness.py after every change and call finish only when every case passes; the harness decides, not your reading of the code.

## Acceptance tests
For every sample: exit 0 for the sample's own output; exit 0 for the reference solution's output; exit 1 for an empty output; exit 1 for the sample output with its first token altered; exit 1 for the sample output with its last line removed when it has more than one line. Each run must finish within 10 seconds. These tests are necessary, not sufficient: write a few wrong outputs of your own and make sure they are rejected too.

## Tool protocol
You act by emitting fenced blocks tagged tool, each holding one JSON object. Several blocks in one reply run in order, and batching related actions into one reply is cheaper than one action per turn, because every turn re-sends the whole conversation. Text outside the block is a note for the log and is never executed. The JSON goes on a single line: a newline inside content or cmd is written as \n and a quote as \".

<fence>tool
{"tool":"write","args":{"path":"checker.py","content":"import sys\nprint('ok')\nsys.exit(0)\n"}}
<fence>

The complete tool set, and nothing else:
- write {path, content}: create or overwrite a file in the scratch directory. Both values are strings.
- read {path}: return that file's text.
- bash {cmd}: run a shell command in the scratch directory. You get its stdout, its stderr and its exit code.
- finish {notes, artifact}: declare the checker final. artifact must be "checker.py"; notes is one sentence saying what the checker verifies.

Never invent a tool. An unknown name, a fence with another tag, or invalid JSON wastes the turn: nothing runs and you are asked to retry. Never describe a result you did not receive.
`

func systemPrompt() string {
	return strings.ReplaceAll(systemText, fenceToken, "```")
}

// taskPrompt is the first user message: the statement, the output format on
// its own so it cannot be skimmed past, the samples and the steps to take.
func taskPrompt(t model.Task) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Checker request\n\nProblem %d: %s\n\n", t.ID, orDash(t.Title))

	b.WriteString("## Limits\n")
	fmt.Fprintf(&b, "- Intended time limit for solutions: %d ms; memory %d MiB. Your checker gets 10 seconds of wall clock per run, on inputs of the largest size the statement allows.\n", orDefault(t.Limits.TimeMS, 2000), orDefault(t.Limits.MemoryMB, 256))
	if t.Limits.MaxInputB > 0 {
		fmt.Fprintf(&b, "- Maximum input file size: %d bytes.\n", t.Limits.MaxInputB)
	}
	b.WriteString("\n## Statement\n\n")
	b.WriteString(orDash(t.Statement))
	b.WriteString("\n\n")

	if of := outputFormat(t.Statement); of != "" {
		b.WriteString("## Output format, verbatim from the statement\n\n")
		b.WriteString(of)
		b.WriteString("\n\n")
	}

	if len(t.Samples) > 0 {
		b.WriteString("## Published samples\n\n")
		for i, sm := range t.Samples {
			fmt.Fprintf(&b, "Sample %d input (samples/%d.in):\n", i+1, i+1)
			b.WriteString(fence("text", sm.Input))
			fmt.Fprintf(&b, "\n\nSample %d output (samples/%d.out):\n", i+1, i+1)
			b.WriteString(fence("text", sm.Output))
			b.WriteString("\n\n")
		}
	}

	b.WriteString("## Contract, once more\n")
	b.WriteString("python3 checker.py <input> <reference_output> <target_output>: exit 0 when the target output is a correct answer for that input, exit 1 when it is not, exit 2 on your own internal error or when you cannot decide. Standard-library Python 3, deterministic, a few seconds at most. The reference output is a hint for values the statement fixes, never a byte-for-byte expectation.\n\n")

	b.WriteString("## Steps\n")
	b.WriteString("1. From the output format, list what the statement fixes (line structure, counts, value ranges, anything that must equal an optimum) and what it leaves free (order among ties, the choice among optimal solutions). Where a fixed value is hard to compute, read it from the reference output.\n")
	b.WriteString("2. Write checker.py: read the input to know the instance, parse the target strictly against the format, verify every rule the statement states, and consult the reference output only for the values it fixes.\n")
	b.WriteString("3. Run python3 harness.py and fix the checker until every case prints PASS. Then try a few wrong outputs of your own, for example a valid-looking answer with one swapped value, and make sure they exit 1.\n")
	b.WriteString("4. Call finish with artifact \"checker.py\".\n\n")
	b.WriteString("Reply with one tool block.\n")
	return b.String()
}

// feedbackPrompt reports the first failing acceptance case back to the model.
func feedbackPrompt(verr error, ev agent.Event, round int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Validation failed (feedback round %d of %d)\n\n", round, maxFeedbackRounds)
	if ce, ok := verr.(*CaseError); ok {
		fmt.Fprintf(&b, "The harness ran your checker and stopped at the first failing case.\n\n")
		fmt.Fprintf(&b, "- Case: %s\n- Rule: %s\n- Observed: %s\n", ce.Case, ce.Want, ce.Got)
		if ce.Target != "" || strings.HasSuffix(ce.Case, "/ empty") {
			b.WriteString("\nTarget output the checker saw:\n")
			b.WriteString(fence("text", clipLines(ce.Target, 40)))
			b.WriteString("\n")
		}
	} else {
		fmt.Fprintf(&b, "The harness could not validate your checker: %v\n", verr)
	}
	if ev.Err != "" {
		fmt.Fprintf(&b, "\nYour previous session ended with: %s\n", ev.Err)
	}
	b.WriteString("\nFix checker.py in place, run python3 harness.py until every case prints PASS, then call finish again with artifact \"checker.py\". Reply with one tool block.\n")
	return b.String()
}

// outputFormat extracts the output-format section of a Russian statement, or
// returns "" when the heading is absent.
func outputFormat(statement string) string {
	i := strings.Index(statement, "Формат вывода")
	if i < 0 {
		return ""
	}
	seg := statement[i:]
	if j := strings.Index(seg, "\n## "); j >= 0 {
		seg = seg[:j]
	}
	return strings.TrimSpace(seg)
}

func fence(lang, body string) string {
	ticks := "```"
	for strings.Contains(body, ticks) {
		ticks += "`"
	}
	body = strings.TrimRight(body, "\n")
	if strings.TrimSpace(body) == "" {
		body = "(empty)"
	}
	return ticks + lang + "\n" + body + "\n" + ticks
}

func clipLines(s string, n int) string {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) <= n {
		return s
	}
	return strings.Join(lines[:n], "\n") + fmt.Sprintf("\n[... %d more lines ...]", len(lines)-n)
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(not provided)"
	}
	return s
}

func orDefault(v, def int) int {
	if v <= 0 {
		return def
	}
	return v
}
