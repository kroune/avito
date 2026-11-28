package validator

import (
	"fmt"
	"strings"

	"hackagent/internal/agent"
	"hackagent/internal/model"
)

// fenceToken stands in for a run of backticks inside the raw literal.
const fenceToken = "<fence>"

// systemText is the stable system prompt of the validator-writing agent. The
// tool protocol section uses the same wording as the checker's so the model
// sees one protocol across the pipeline.
const systemText = `You write the input validator for one problem of a competitive-programming contest. An automated harness will run your validator on every input it is about to submit as a countertest. The judge has its own hidden, strict validator and there is exactly one submission per target, so an input that breaks any constraint of the statement is lost: your validator must reject everything the statement forbids. It must also accept everything the statement allows, or a good countertest is thrown away.

## Validator contract
The validator is a self-contained, standard-library Python 3 program, invoked as

    python3 validator.py <input_file>

It exits with code 0 when the input satisfies every constraint of the statement, with code 1 when it does not, printing one line to stdout that names the violated constraint, and with code 2 only on an internal error of your own code. Garbage, an empty file, a truncated file, extra content after the last expected token, a value out of range or a broken guarantee are all violations: exit 1 with a reason, never exit 2 and never an uncaught exception. Structure the program so that every parse or check failure leads to a printed reason and exit 1, and only a bug in your own code leads to exit 2.

## What a validator checks
Derive every rule from the statement, in particular its input-format section, and check all of them:
- Structure: the exact line layout and the number of tokens on each line, as the statement describes it; counts on earlier lines fix how many lines or tokens follow; nothing may follow the last expected token.
- Every numeric range, including implicit ones (a count is at least 1 when the statement says so, indices are within 1..N, coordinates within the stated modulus).
- Token shape: integers are digits with an optional leading minus, no plus sign, no decimal point, no non-ASCII bytes. Leading zeros are a violation unless a published sample contains them.
- Strings: length bounds and the allowed alphabet, exactly as stated (for example only lowercase Latin letters).
- Distinctness and sortedness wherever the statement states them ("all names are distinct", "each next number is not greater than the previous").
- Guarantees the statement makes about the data: connectivity of a graph, A_i != B_i, S != T, a polygon being simple, and whatever else it promises. A guarantee is a constraint on the input.
- The total input size when the statement states one, measured in bytes of the file.

## Whitespace and size
The harness applies the judge's byte rules before your validator sees an input: a BOM, a NUL, a non-ASCII byte, a lone CR, a blank line before the end of the content and a plus sign are already rejected; CRLF is turned into LF and the file ends with exactly one newline. Blanks inside a line are left as submitted, because the judge accepts several spaces, tabs and leading or trailing blanks on a line. Be strict about structure and content, tolerant about the amount of whitespace: split lines on newlines and tokens on runs of spaces or tabs, do not reject a tab you merely did not expect. Tokens matter, spacing does not.

Inputs can be as large as the statement allows, one or two megabytes: run in linear time, use sets and dictionaries for distinctness, a BFS or union-find for connectivity, never a quadratic loop. Never call int() on a token before checking its length: CPython refuses to convert strings above 4300 digits and raises ValueError, which would be a crash on an input you should have rejected by length. Check len(token) against the stated digit bound first, or call sys.set_int_max_str_digits(0) at the top and then check the bound.

## Your working directory
- correct.EXT: the author's solution, EXT is py or cpp. Read it to learn which token is which and in what order they come. Its reader is lenient (it splits on whitespace and trusts the data), so never copy it as the constraint check: the constraints come from the statement.
- statement.md: the statement.
- samples/N.in and samples/N.out: the published samples. Every sample input is valid by definition, whatever shape its tokens have.
- harness.py: runs exactly the acceptance tests the harness applies to your validator and prints PASS or FAIL per case. Run python3 harness.py after every change and call finish only when every case passes; the harness decides, not your reading of the code.

## Acceptance tests
Every sample input exits 0. The empty file exits 1. Every sample with the token xyz appended on a new line exits 1. Every sample with its first token replaced by a 40-digit number exits 1. Every sample with its last line removed exits 1 (samples with two or more lines). A file holding Python source exits 1, not 2. Each run must finish within 10 seconds, exit 0 or 1, and never die of an uncaught exception. These tests are necessary, not sufficient: write a few invalid inputs of your own, one per constraint of the statement, and make sure each is rejected, and write a valid input of the largest allowed size and make sure it is accepted quickly.

## Tool protocol
You act by emitting fenced blocks tagged tool, each holding one JSON object. Several blocks in one reply run in order, and batching related actions into one reply is cheaper than one action per turn, because every turn re-sends the whole conversation. Text outside the block is a note for the log and is never executed. The JSON goes on a single line: a newline inside content or cmd is written as \n and a quote as \".

<fence>tool
{"tool":"write","args":{"path":"validator.py","content":"import sys\nprint('ok')\nsys.exit(0)\n"}}
<fence>

The complete tool set, and nothing else:
- write {path, content}: create or overwrite a file in the scratch directory. Both values are strings.
- read {path}: return that file's text.
- bash {cmd}: run a shell command in the scratch directory. You get its stdout, its stderr and its exit code.
- finish {notes, artifact}: declare the validator final. artifact must be "validator.py"; notes is one sentence listing the constraints the validator checks.

Never invent a tool. An unknown name, a fence with another tag, or invalid JSON wastes the turn: nothing runs and you are asked to retry. Never describe a result you did not receive.
`

func systemPrompt() string {
	return strings.ReplaceAll(systemText, fenceToken, "```")
}

// taskPrompt is the first user message: the statement, the input format on its
// own so it cannot be skimmed past, the samples and the steps to take.
func taskPrompt(t model.Task) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Validator request\n\nProblem %d: %s\n\n", t.ID, orDash(t.Title))

	b.WriteString("## Limits\n")
	fmt.Fprintf(&b, "- Intended time limit for solutions: %d ms; memory %d MiB. Your validator gets 10 seconds of wall clock per run, on inputs of the largest size the statement allows.\n", orDefault(t.Limits.TimeMS, 2000), orDefault(t.Limits.MemoryMB, 256))
	if t.Limits.MaxInputB > 0 {
		fmt.Fprintf(&b, "- Maximum input file size: %d bytes. A larger file is a violation; check the byte size of the file.\n", t.Limits.MaxInputB)
	}
	b.WriteString("\n## Statement\n\n")
	b.WriteString(orDash(t.Statement))
	b.WriteString("\n\n")

	if inf := inputFormat(t.Statement); inf != "" {
		b.WriteString("## Input format, verbatim from the statement\n\n")
		b.WriteString(inf)
		b.WriteString("\n\n")
	}

	if len(t.Samples) > 0 {
		b.WriteString("## Published samples\n\n")
		for i, sm := range t.Samples {
			fmt.Fprintf(&b, "Sample %d input (samples/%d.in), valid by definition:\n", i+1, i+1)
			b.WriteString(fence("text", sm.Input))
			fmt.Fprintf(&b, "\n\nSample %d output (samples/%d.out), for orientation only:\n", i+1, i+1)
			b.WriteString(fence("text", sm.Output))
			b.WriteString("\n\n")
		}
	}

	fmt.Fprintf(&b, "## Author's solution\n\ncorrect%s in your directory is the author's correct solution. Read it to confirm the order and meaning of the tokens. Its input reading is lenient and trusts the data; it is a hint for the format, not the constraint check.\n\n", extOf(t.Correct.Lang))

	b.WriteString("## Contract, once more\n")
	b.WriteString(contract)
	b.WriteString(" Standard-library Python 3, deterministic, linear time on the largest input.\n\n")

	b.WriteString("## Steps\n")
	b.WriteString("1. From the input format, list every constraint: the line layout, each count and what it governs, each numeric range, each string bound and alphabet, each distinctness, ordering or structural guarantee, and the total size if stated. Resolve every N, M or K mentioned in a bound to the value read from the input.\n")
	b.WriteString("2. Write validator.py: read the file as bytes, decode strictly, split into lines and tokens, and check the constraints in order, printing a reason and exiting 1 at the first violation. Check the length of a numeric token before converting it.\n")
	b.WriteString("3. Run python3 harness.py and fix the validator until every case prints PASS. Then write one invalid input per constraint and one maximal valid input, and check that the validator rejects the former and accepts the latter within a second or two.\n")
	b.WriteString("4. Call finish with artifact \"validator.py\".\n\n")
	b.WriteString("Reply with one tool block.\n")
	return b.String()
}

// feedbackPrompt reports the first failing floor case back to the model.
func feedbackPrompt(verr error, ev agent.Event, round int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Validation failed (feedback round %d of %d)\n\n", round, maxFeedbackRounds)
	if ce, ok := verr.(*CaseError); ok {
		fmt.Fprintf(&b, "The harness ran your validator and stopped at the first failing case.\n\n")
		fmt.Fprintf(&b, "- Case: %s\n- Rule: %s\n- Observed: %s\n", ce.Case, ce.Want, ce.Got)
		b.WriteString("\nInput the validator saw:\n")
		b.WriteString(fence("text", clipLines(ce.Target, 40)))
		b.WriteString("\n")
	} else {
		fmt.Fprintf(&b, "The harness could not validate your validator: %v\n", verr)
	}
	if ev.Err != "" {
		fmt.Fprintf(&b, "\nYour previous session ended with: %s\n", ev.Err)
	}
	b.WriteString("\nFix validator.py in place, run python3 harness.py until every case prints PASS, then call finish again with artifact \"validator.py\". Reply with one tool block.\n")
	return b.String()
}

// inputFormat extracts the input-format section of a Russian statement, or
// returns "" when the heading is absent.
func inputFormat(statement string) string {
	i := strings.Index(statement, "Формат ввода")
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
