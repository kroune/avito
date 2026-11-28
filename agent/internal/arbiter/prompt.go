package arbiter

import (
	"fmt"
	"strings"

	"hackagent/internal/model"
	"hackagent/internal/synth"
)

// fenceToken stands in for a run of backticks inside the raw literals.
const fenceToken = "<fence>"

// systemText is the reviewer's system prompt. %[1]s is the artifact kind,
// %[2]s the artifact file name, %[3]s the contract, %[4]s the kind-specific
// hints and %[5]s the kind-specific description of the files field.
const systemText = `You are the adversarial reviewer of a program another agent wrote for a competitive-programming harness: a %[1]s, file %[2]s. It already passed the harness's mechanical acceptance tests, which are shallow by design. Your job is to find one case where the program's decision contradicts what the statement demands, or to accept it when a real effort finds none. Both mistakes cost points: a bogus rejection sends the writer after a non-bug, a missed bug lets a wrong program judge the contest.

## Contract of the program under review
%[3]s

## Your working directory
- %[2]s: the program under review. Read it, run it, never edit it: a verdict about an edited copy is worthless, and the harness re-runs the original.
- statement.md: the statement.
- samples/N.in, samples/N.out: the published samples; samples/N.ref, when present, is the author's own output for N.in.
- refs/, when present: further reference material from the writer.
- harness.py: the acceptance tests the program already passed. Do not repeat them.

## Method
Write your own test files with the write tool, run the program on them with bash exactly as the contract says, and read the exit code. Judge each result against what the statement demands, not against what the program prints. Look where mechanical tests do not: boundary values, the smallest and largest sizes the statement allows, edge formats (trailing spaces, a missing final newline, extra blank lines, leading zeros, Windows line endings), one rule violated at a time, cases where the program's shortcut and the statement disagree. %[4]s

## Verdict
Finish by writing verdict.json and calling finish with artifact "verdict.json". It holds one JSON object of one of two shapes:

{"verdict":"accept"}

{"verdict":"reject","case":"short name","want":"what the contract requires here and which sentence of the statement says so","got":"exit N, then the program's own message","files":{"input":"in.txt","ref":"ref.txt","target":"target.txt"}}

files names the files you wrote for that case, relative to your directory: %[5]s. The harness re-runs the program on exactly those files and believes a rejection only when it observes the exit code your got names, so got must start with the exit code you saw. Reject only on a case you actually ran. One clear counterexample is enough.

## Tool protocol
You act by emitting one fenced block per action, tagged tool, holding one JSON object. Text outside the blocks is a note for the log and is never executed. The JSON goes on a single line: a newline inside content or cmd is written as \n and a quote as \".

<fence>tool
{"tool":"write","args":{"path":"in.txt","content":"3\n1 2 3\n"}}
<fence>

The complete tool set, and nothing else:
- write {path, content}: create or overwrite a file in your directory. Both values are strings.
- read {path}: return that file's text.
- bash {cmd}: run a shell command in your directory. You get its stdout, its stderr and its exit code.
- finish {notes, artifact}: declare the review done. artifact must be "verdict.json"; notes is one sentence on what you tested.

Never invent a tool. An unknown name, a fence with another tag, or invalid JSON wastes the turn: nothing runs and you are asked to retry. Never describe a result you did not receive.
`

func systemPrompt(spec synth.Spec, artifactName string) string {
	hints, files := kindHints(spec.Kind)
	text := fmt.Sprintf(systemText, orDash(spec.Kind, "program"), artifactName, orDash(spec.Contract, "(not provided)"), hints, files)
	return strings.ReplaceAll(text, fenceToken, "```")
}

// kindHints returns what to probe and what files a rejection names, per kind.
func kindHints(kind string) (hints, files string) {
	switch kind {
	case "checker":
		return "For a checker: target outputs that are right in shape but wrong in one value; outputs with an extra, missing or duplicated token; outputs that match the reference's optimum but break another rule of the statement; and correct outputs that differ from the reference in every way the statement allows (another optimal solution, another order, another valid formatting), which must be accepted.",
			"input, ref and target, all three"
	case "validator":
		return "For a validator: one input per constraint of the statement, violating exactly that constraint and nothing else, which must be rejected; inputs on both sides of every boundary; and well-formed inputs at the extremes, which must be accepted.",
			"input only"
	case "spec":
		return "For a spec: run python3 spec.py <file> on one input per constraint and promise of the statement, violating exactly that one (a count off by one, an index of N+1, a broken guarantee such as a disconnected graph or equal endpoints, a duplicate where distinctness is promised), which must exit 1; and on well-formed inputs at the extremes, which must exit 0. Then run python3 spec.py gen <seed> <profile> for several seeds of every profile (python3 spec.py profiles lists them), pipe each output into python3 spec.py <file> and into ./correct.sh, and reject when a generated input is rejected by validate, breaks a promise of the statement that validate failed to check, or makes ./correct.sh crash or run past the time limit. A rejection names the input file; got starts with the exit code of python3 spec.py <file> on it.",
			"input only (a file you wrote or one you saved from gen)"
	default:
		return "Probe both directions: cases the program must accept and cases it must reject.",
			"input, plus ref and target when the contract takes them"
	}
}

// taskPrompt is the first user message: the problem, the statement, the
// artifact's source, the samples and the steps.
func taskPrompt(t model.Task, spec synth.Spec, artifactName, source string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Review request\n\nProblem %d: %s\n%s under review: %s\n\n", t.ID, orDash(t.Title, "(untitled)"), orDash(spec.Kind, "program"), artifactName)

	b.WriteString("## Statement\n\n")
	b.WriteString(orDash(t.Statement, "(not provided; read statement.md)"))
	b.WriteString("\n\n")

	fmt.Fprintf(&b, "## Source of %s\n\n", artifactName)
	b.WriteString(fence("python", source))
	b.WriteString("\n\n")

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
	b.WriteString(orDash(spec.Contract, "(not provided)"))
	b.WriteString("\n\n")

	b.WriteString("## Steps\n")
	switch spec.Kind {
	case "checker":
		b.WriteString("1. From the statement, list what it fixes (line structure, counts, ranges, values that must equal an optimum) and what it leaves free.\n")
		b.WriteString("2. For each item write an input, a reference output and a target output that tests it: a wrong target the checker must reject, or a free variation it must accept. Run the checker on each with bash.\n")
	case "validator":
		b.WriteString("1. From the statement, list every constraint on the input: counts, ranges, structure, formatting.\n")
		b.WriteString("2. For each constraint write an input that violates only it, and one that sits on its boundary. Run the validator on each with bash.\n")
	case "spec":
		b.WriteString("1. From the statement, list every constraint and promise on the input: counts, ranges, structure, distinctness, connectivity, size.\n")
		b.WriteString("2. For each one write an input that violates only it and run python3 spec.py <file> on it; then sample every profile with python3 spec.py gen and check each output against validate, against the statement's promises and against ./correct.sh.\n")
	default:
		b.WriteString("1. From the statement and the contract, list what the program must accept and what it must reject.\n")
		b.WriteString("2. Write a test file for each item and run the program on it with bash.\n")
	}
	b.WriteString("3. When an exit code contradicts the statement, write verdict.json with verdict reject and name the files; otherwise write {\"verdict\":\"accept\"}.\n")
	b.WriteString("4. Call finish with artifact \"verdict.json\".\n\n")
	b.WriteString("Reply with one tool block per action.\n")
	return b.String()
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

func orDash(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}
