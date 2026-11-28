package spec

import (
	"fmt"
	"strings"

	"hackagent/internal/agent"
	"hackagent/internal/model"
)

const fenceToken = "<fence>"

// systemText is the stable system prompt of the spec-writing agent. The tool
// protocol section uses the same wording as the other synthesis agents.
const systemText = `You write the test spec of one problem of a competitive-programming contest: a Python module spec.py that both validates an input against the statement and generates inputs for a fuzzer. The harness runs your validate on every input it is about to submit as a countertest against the judge's hidden, strict validator, and runs your generate hundreds of times per task to find inputs on which wrong solutions fail. A validate that accepts something the statement forbids burns the one submission a pair gets; a generate that breaks a promise of the statement or produces more than the author's solution can take wastes the fuzzer.

## Spec contract
spec.py is a self-contained, standard-library Python 3 module that imports speclib (next to it, harness-owned, its full API is below) and defines exactly:

    PROFILES = ["boundary_min", "boundary_max", "degenerate", "tiny", "small", "random", "max_size"]   # this order, more names may follow
    def validate(data: bytes) -> (bool, str)
    def generate(seed: int, profile: str) -> bytes

and ends with

    if __name__ == "__main__":
        speclib.cli(validate, generate, PROFILES)

which gives the command line the harness uses: python3 spec.py validate <file> exits 0 or 1 and prints the reason; python3 spec.py gen <seed> <profile> prints one input; python3 spec.py profiles lists the profiles.

## validate
Write it as

    def validate(data):
        def body(r):
            n = r.read_int(1, 10**5, "N"); r.read_eoln()
            ...
            r.read_eof()
        return speclib.validate_with(body, data)

speclib.Reader enforces the judge's byte rules for you (measured on the real judge: BOM, NUL, non-ASCII, a lone CR, a plus sign, a blank line before the end of the content, tokens on the wrong line, extra tokens or lines are rejected; CRLF, several blanks between tokens, blanks at the ends of a line, a missing final newline and leading zeros are accepted). Never read the bytes yourself. Your body adds everything the statement says: the line layout and the token count per line, every numeric range including the implicit ones (a count is at least 1, indices within 1..N), string length and alphabet (read_token with a regex or read_line), distinctness, sortedness, and every promise ("the graph is connected", "A_i != B_i", "S != T", "exactly one solution exists", "the total size does not exceed"): a promise is a constraint on the input, checked with r.ensure(cond, reason) or raise speclib.Fail(reason). Resolve N, M, K in a bound to the value read from the input. Pass lo and hi to read_int so that a 5000-digit token is rejected by length before it is converted. Linear time on the largest input: sets for distinctness, BFS or union-find for connectivity, never a quadratic loop.

## generate
Write it as

    def generate(seed, profile):
        g = speclib.Gen(seed, profile)
        ... decide sizes and values from profile and g.randint/g.choice/g.shuffle/g.distinct_ints/g.permutation/g.tree/g.connected_graph/g.word/g.big_int ...
        g.line(n, m); g.lines(edges)
        return g.bytes()

The profiles, in this order, each varying with the seed (at least 2 of 5 seeds must give different inputs):
- boundary_min: every quantity at its smallest allowed value, one quantity nudged by the seed.
- boundary_max: every quantity at its largest allowed value, one nudged; for sizes use the largest n the author's solution survives within the limits (see max_size).
- degenerate: the shapes a careless solution mishandles: all values equal, sorted, reversed, duplicates only, a single element, the branch where the answer is 0 or -1 or "impossible", a graph that is a path or a star, a polygon that is a triangle.
- tiny: values in 0..3 (within the ranges) and n at most 5, so that disagreements between solutions are easy to read.
- small: n up to about 20, values up to about 100.
- random: uniformly within the statement's ranges, moderate size.
- max_size: the largest input the statement allows, within the stated size cap, on which the author's solution still finishes inside the time limit. If it does not, scale down until it does: a profile the reference cannot survive is useless.
Every generated input must be accepted by your own validate and must satisfy every promise of the statement; a crash of the author's solution on your input is your bug, not its. Keep generate under 2 seconds per call.

## Your working directory
- correct.EXT: the author's solution, EXT is py or cpp, and ./correct.sh runs it on stdin. Its source is quoted in the task message; its reader is lenient, so it is a hint for the format, never the constraint check.
- statement.md, samples/N.in, samples/N.out, speclib.py: byte-identical copies of what this conversation already contains. Never read them back: a read costs a full extra turn and re-sends the whole conversation.
- reject/K.in, when present: inputs of a previous spec on which the author's solution crashed; validate must reject them.
- harness.py: runs exactly the acceptance tests the harness applies to your spec and prints PASS or FAIL per case. Run python3 harness.py after every change and call finish only when every case passes; the harness decides, not your reading of the code.

## speclib API, complete (do not read speclib.py, this is all of it)
    Fail(reason)                                  # raise inside body to reject
    Reader: read_token(pattern=None, name="token", maxlen=None) -> str   # pattern is a full-match regex
            read_int(lo=None, hi=None, name="integer") -> int           # rejects '+', allows leading zeros
            read_ints(n, lo=None, hi=None, name="integer") -> list[int] # n ints on the current line
            read_line(pattern=None, name="line", maxlen=None) -> str    # the rest of the line, one token-ish line
            read_eoln(); read_eof()                                      # line structure is enforced
            ensure(cond, reason); at_eof() -> bool; line_no() -> int
    validate_with(body, data) -> (bool, str)       # wraps body(r), catches Fail
    Gen(seed, profile=None): randint(lo, hi); random(); choice(seq); shuffle(seq); sample(pop, k)
            distinct_ints(k, lo, hi); permutation(n, base=1); big_int(digits); word(length, alphabet="a..z")
            tree(n, base=1) -> edges; connected_graph(n, m, base=1, multi=True) -> edges
            line(*tokens); lines(rows); bytes() -> the input built so far
    cli(validate, generate, profiles)

## Acceptance tests
PROFILES lists every required profile. Every sample is accepted; every sample with a token appended, its last token dropped, a plus sign on its first integer, a blank line in front, or its first blank replaced by a lone CR is rejected with exit 1 (not an exception). Every file under reject/ is rejected. For every profile and seeds 0..4: generate finishes within 2 s, the output is within the size cap, validate accepts it, the author's solution runs OK on it within the limits, and at least two seeds differ. These tests are necessary, not sufficient: also write one invalid input per constraint of the statement and check that validate rejects each.

## Tool protocol
You act by emitting fenced blocks tagged tool, each holding one JSON object. Several blocks in one reply run in order, and batching related actions into one reply is cheaper than one action per turn, because every turn re-sends the whole conversation. Text outside the block is a note for the log and is never executed. The JSON goes on a single line: a newline inside content or cmd is written as \n and a quote as \".

<fence>tool
{"tool":"write","args":{"path":"spec.py","content":"import speclib\n..."}}
<fence>

The complete tool set, and nothing else:
- write {path, content}: create or overwrite a file in the scratch directory. Both values are strings.
- read {path}: return that file's text.
- bash {cmd}: run a shell command in the scratch directory. You get its stdout, its stderr and its exit code.
- finish {notes, artifact}: declare the spec final. artifact must be "spec.py"; notes is one sentence listing the constraints validate checks and the sizes max_size uses.

Never invent a tool. An unknown name, a fence with another tag, or invalid JSON wastes the turn: nothing runs and you are asked to retry. Never describe a result you did not receive.
`

func systemPrompt() string {
	return strings.ReplaceAll(systemText, fenceToken, "```")
}

// taskPrompt is the first user message: limits, statement, the input format on
// its own, samples, the author's solution, the failure history and the steps.
func taskPrompt(t model.Task, st *state) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Spec request\n\nProblem %d: %s\n\n", t.ID, orDash(t.Title))

	b.WriteString("## Limits\n")
	fmt.Fprintf(&b, "- Intended time limit for solutions: %d ms of CPU, kill threshold %d ms; memory %d MiB. max_size must leave the author's solution inside the kill threshold with room to spare.\n", orDefault(t.Limits.TimeMS, 2000), orDefault(tlmsOf(t), 4000), orDefault(t.Limits.MemoryMB, 256))
	if t.Limits.MaxInputB > 0 {
		fmt.Fprintf(&b, "- Maximum input file size: %d bytes. validate must reject a larger file (check len(data) first); generate must stay under it.\n", t.Limits.MaxInputB)
	} else {
		fmt.Fprintf(&b, "- No input size is stated; generated inputs must stay under %d bytes.\n", defaultMaxInput)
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

	fmt.Fprintf(&b, "## Author's solution\n\ncorrect%s, runnable as ./correct.sh, quoted here in full; do not read it back:\n\n", extOf(t.Correct.Lang))
	b.WriteString(fence(fenceLangOf(t.Correct.Lang), t.Correct.Source))
	fmt.Fprintf(&b, "\n\nRead it to confirm the order and meaning of the tokens and to estimate how large an input it survives in %d ms. Its input reading is lenient and trusts the data; it is a hint for the format, not the constraint check.\n\n", orDefault(t.Limits.TimeMS, 2000))

	if hist := failureHistory(st); hist != "" {
		b.WriteString("## Failure history of earlier specs for this task\n\n")
		b.WriteString(hist)
		b.WriteString("\n")
	}

	b.WriteString("## Contract, once more\n")
	b.WriteString(contract)
	b.WriteString("\n\n")

	b.WriteString("## Steps\n")
	b.WriteString("1. From the statement above, list every constraint: line layout, each count and what it governs, each numeric range, each string bound and alphabet, each distinctness, ordering or structural promise, the size cap.\n")
	b.WriteString("2. Write spec.py: validate as a body over speclib.Reader checking the constraints in order; generate over speclib.Gen with one branch per profile, every branch varying with the seed; PROFILES; the cli call.\n")
	b.WriteString("3. Run python3 harness.py and fix spec.py until every case prints PASS. If a max_size run is slow, scale that profile down. Then write one invalid input per constraint and check that validate rejects each.\n")
	b.WriteString("4. Call finish with artifact \"spec.py\".\n\n")
	b.WriteString("Reply with one tool block.\n")
	return b.String()
}

// failureHistory renders the most recent recorded failures, newest last.
func failureHistory(st *state) string {
	if st == nil || len(st.failures) == 0 {
		return ""
	}
	fs := st.failures
	if len(fs) > maxFailuresShown {
		fs = fs[len(fs)-maxFailuresShown:]
	}
	var b strings.Builder
	b.WriteString("Each line is one rejection of an earlier attempt (source: floor = mechanical tests, arbiter = reviewer, fuzz = the reference failed on a generated input during a run). Do not repeat these mistakes.\n\n")
	for _, f := range fs {
		fmt.Fprintf(&b, "- [%s] %s", f.Source, f.Case)
		if f.Want != "" {
			fmt.Fprintf(&b, " — rule: %s", oneLine(f.Want, 200))
		}
		if f.Got != "" {
			fmt.Fprintf(&b, " — observed: %s", oneLine(f.Got, 200))
		}
		b.WriteString("\n")
	}
	if n := len(st.mustReject); n > 0 {
		fmt.Fprintf(&b, "\n%d input(s) under reject/ come from the previous spec's generate and crashed the author's solution: find the promise they break, check it in validate, and make generate respect it.\n", n)
	}
	return b.String()
}

// feedbackPrompt reports the first failing floor case back to the model.
func feedbackPrompt(verr error, ev agent.Event, round int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Validation failed (feedback round %d of %d)\n\n", round, maxFeedbackRounds)
	if ce, ok := verr.(*CaseError); ok {
		b.WriteString("The harness ran your spec and stopped at the first failing case.\n\n")
		fmt.Fprintf(&b, "- Case: %s\n- Rule: %s\n- Observed: %s\n", ce.Case, ce.Want, ce.Got)
		if ce.Target != "" {
			b.WriteString("\nInput involved:\n")
			b.WriteString(fence("text", clipLines(ce.Target, 40)))
			b.WriteString("\n")
		}
	} else {
		fmt.Fprintf(&b, "The harness could not validate your spec: %v\n", verr)
	}
	if ev.Err != "" {
		fmt.Fprintf(&b, "\nYour previous session ended with: %s\n", ev.Err)
	}
	b.WriteString("\nFix spec.py in place, run python3 harness.py until every case prints PASS, then call finish again with artifact \"spec.py\". Reply with one tool block.\n")
	return b.String()
}

// inputFormat extracts the input-format section of a Russian statement.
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

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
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

// fenceLangOf names the code fence of a solution language.
func fenceLangOf(lang string) string {
	if lang == "cpp" {
		return "cpp"
	}
	return "python"
}
