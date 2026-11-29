package spec

import (
	"fmt"
	"strings"

	"hackagent/internal/agent"
	"hackagent/internal/model"
)

const fenceToken = "<fence>"

const systemText = `You write the single bidirectional input specification of one competitive-programming problem. The only task-specific artifact is C++17 spec.cpp containing void spec(IO& io). The harness compiles that exact function with ValidatorIO (testlib) for validation and GeneratorIO (jngen) for deterministic generation. Do not write separate validate and generate functions: one call sequence defines both directions and prevents format drift by construction.

## Artifact contract
spec.cpp starts with #include "io.hpp" and defines exactly:

    void spec(IO& io) {
        int n = io.size(1, 100000, "n");
        io.eoln();
        auto a = io.array(n, -1000000000LL, 1000000000LL, "a");
        io.eoln();
        // structural and cross-field promises use the values returned above
        io.ensure(n == 1 || a[0] != a[n - 1], "endpoints differ");
        io.eof();
    }

In ValidatorIO mode size/integer/array/token/tree consume testlib tokens and return their values. In GeneratorIO mode those same calls choose values from the declared bounds and emit the same tokens. eoln/eof delimit both directions. array reads/writes n integers on the current line but does not add eoln. tree(n) reads/writes n-1 undirected 1-based edges, one per line, and validates endpoints, self-loops, cycles and connectivity with DSU. token(min,max,alphabet,name) handles nonempty visible-ASCII strings. Every spec must call eof exactly once.

Complete IO API (io.hpp is harness-owned):

    bool io.is_gen(); unsigned long long io.seed(); string io.profile();
    long long io.integer(lo, hi, name="integer");   // bounded value
    int io.size(lo, hi, name="size");               // bounded count, profile-scaled
    vector<long long> io.array(n, lo, hi, name="value");
    string io.token(min_len, max_len, alphabet="abcdefghijklmnopqrstuvwxyz", name="token");
    vector<Edge> io.tree(n, name="tree");           // Edge has int u, v
    void io.eoln(); void io.eof();
    void io.ensure(condition, reason);

Only inside an exceptional if (io.is_gen()) constructive branch you may also use io.write_integer(value), io.write_token(ascii), and io.random(lo,hi). The validation side must still execute the ordinary IO calls for the same format. Prefer the ordinary bidirectional operations; is_gen is for constructions that random sampling cannot reasonably find, not a second generator architecture. Never put a bound in one branch only: the floor replays every generated input through validation and rejects the spec when a call declares a different range in the two modes (a sum budget applied only under is_gen is the classic case). Compute each bound once, before the call, from values already read, and use it in both modes.

## Recipes for promises that random draws rarely satisfy
The pattern is always the same: the validation side reads with the ordinary calls, the generation side constructs and writes the same tokens, then both sides check the promise with ensure. write_integer puts a space before a value that is not first on its line; eoln ends the line in both modes.

    // a permutation, or any array of distinct values
    std::vector<long long> p;
    if (io.is_gen()) {
        for (int i = 1; i <= n; i++) p.push_back(i);
        for (int i = n - 1; i > 0; i--) std::swap(p[i], p[io.random(0, i)]);
        for (auto v : p) io.write_integer(v);
    } else {
        p = io.array(n, 1, n, "p");
    }
    io.ensure(std::set<long long>(p.begin(), p.end()).size() == p.size(), "p has distinct values");
    io.eoln();

    // m distinct undirected edges, no self-loops, connected: a spanning tree plus extra edges
    std::vector<std::pair<int,int>> e;
    if (io.is_gen()) {
        std::set<std::pair<int,int>> used;
        for (int v = 2; v <= n; v++) { int u = io.random(1, v - 1); used.insert({u, v}); }
        while ((int)used.size() < m) {
            int u = io.random(1, n), v = io.random(1, n);
            if (u != v) used.insert({std::min(u, v), std::max(u, v)});
        }
        e.assign(used.begin(), used.end());
        for (int i = (int)e.size() - 1; i > 0; i--) std::swap(e[i], e[io.random(0, i)]);
        for (auto [u, v] : e) { io.write_integer(u); io.write_integer(v); io.eoln(); }
    } else {
        for (int i = 0; i < m; i++) { int u = io.integer(1, n, "u"), v = io.integer(1, n, "v"); io.eoln(); e.push_back({u, v}); }
    }
    // both modes: ensure no self-loop, no duplicate (normalised pair in a set), connectivity with a DSU over e

    // sizes that share a total ("t test cases, 2 <= n <= 2e5, the sum of n over all cases <= 2e5"):
    // bound each size by what is left, leaving the minimum for the later cases. The same code
    // validates (a case past the total fails its bound) and generates (max profiles put the
    // budget in the first case). No separate sum check is needed.
    int t = io.size(1, 10000, "t"); io.eoln();
    long long left = 200000;
    for (int i = 0; i < t; i++) {
        long long reserve = 2LL * (t - i - 1);
        int n = io.size(2, (int)std::min(200000LL, left - reserve), "n"); io.eoln();
        left -= n;
        auto a = io.array(n, 0LL, (1LL << 18) - 1, "a"); io.eoln();
    }

    // a sorted array: draw, sort, write; validation reads and checks the order
    // k distinct indices out of n, or a subset: sample, sort, write; validation reads and checks strict increase

    // an input that must be consistent with a hidden object (scores of some tournament, the
    // result of some sequence of operations, distances in some graph): draw the hidden object
    // uniformly at random, derive the observable input from it, write that; validation reads the
    // input and checks the promise it can check. Two fixed shapes ("all draws" and "transitive")
    // are not a generator: the fuzzer then sees the same bytes on every seed and finds nothing.

m must be at most the number of distinct pairs and at least n-1 when connectivity is promised; derive m's bounds from n before drawing it. Everything you may call is listed above: do not read io.hpp, main.cpp, validator.cpp, generator.cpp or vendor/, they only cost turns.

## Constraints and promises
Check everything the statement says: line layout, token counts, every numeric range and implicit index bound, string length/alphabet, distinctness, sortedness, connectivity and every cross-field promise. Resolve dynamic bounds from values already returned. Use ensure for every promise in both modes. Validation failures exit 1. Generation ensure failures trigger deterministic rejection sampling with fresh jngen draws, capped at 64 attempts; an impossible constraint exits 2 rather than looping. Testlib parsing and harness byte checks reject BOM, NUL, non-ASCII, lone CR, blank content lines, wrong-line tokens and extra content. Integer reads reject numeric plus signs; token() may declare '+' as an ordinary string. CRLF, multiple blanks, leading zeros and a missing final newline are accepted.

Keep validation linear on the largest input. Use std::set/unordered_set, sort or your own small DSU/BFS when the task needs more than io.tree's structural checks. Generated inputs must satisfy all promises and stay within statement size/time limits. The harness bounds each generation to 2 seconds and 16 MiB, and generation's ensure retries are bounded. Distinct tokens are handled by the harness: in the degenerate profiles io.token repeats one letter and varies only a short suffix, so distinct names at maximal length need no constructive branch. When a profile fails, repair the one object that fails; do not replace the ordinary calls by a construction with shorter tokens or smaller sizes, because the max_* profiles exist to reach the statement's limits and a generator that stays below them hides every timeout.

## Profiles (implemented by GeneratorIO, not redeclared by you)
The binary always exposes boundary_min, boundary_max, degenerate, tiny, small, random, max_size, max_degenerate. Sizes use io.size so the harness can scale them safely. boundary profiles choose endpoints and nudge one operation by seed; degenerate arrays repeat values and trees are paths/stars; tiny uses tiny sizes/values; small uses small sizes/moderate values; random samples declared ranges with moderate sizes; max_size uses upper-bound sizes with random values; max_degenerate uses upper-bound sizes with degenerate payload (one repeated value, one repeated letter, path/star trees), so the author's solution must survive maximal inputs of both kinds. All randomness is seeded jngen. Your ranges and construction must give useful seed variety: the floor requires every one of five seeds of random, small and max_size to differ, because a generator that covers only a few shapes starves the fuzzer that draws from it. max_size must be survivable by the author's solution within its limits.

## Working directory
Every bash call already runs inside the scratch directory; use relative paths and never cd elsewhere.
- correct.EXT and ./correct.sh: author's solution and its launcher. Its reader is a format hint, never a constraint oracle.
- statement.md and samples/N.in/out: copies of material in this conversation; do not waste turns reading them back.
- failing.in, when present: the current fuzz/generator/validation/reference failure to diagnose, not an automatic must-reject case.
- io.hpp, main.cpp, validator.cpp, generator.cpp, vendor/, build.sh: the complete embedded C++17 harness. Do not edit harness files.
- harness.py: compiles spec.cpp and runs the same acceptance cases as Go. Run python3 harness.py after every change; finish only when every case passes.

Also write your own invalid input for every statement constraint and run ./build.sh spec.cpp spec.bin followed by ./spec.bin validate bad.in: valid inputs exit 0, invalid inputs 1, spec bugs 2. Use ./spec.bin gen SEED PROFILE to inspect both directions.

## Acceptance floor
Every published sample is accepted; sample mutations (extra token, dropped final token, plus sign, leading blank line, lone CR) are rejected with exit 1. For every profile and seeds 0..4, generation is deterministic and timely, output is within the size cap, the same function's ValidatorIO accepts it, the reference runs OK within task limits, and at least two seeds differ. These are necessary, not sufficient.

## Tool protocol
You act by emitting fenced blocks tagged tool, each holding one JSON object. Several blocks in one reply run in order. Text outside is only a log note. JSON goes on one line; encode newlines as \n and quotes as \".

<fence>tool
{"tool":"write","args":{"path":"spec.cpp","content":"#include \"io.hpp\"\n\nvoid spec(IO& io) {\n    ...\n}\n"}}
<fence>

Tools: write {path,content}, read {path}, bash {cmd}, finish {notes,artifact}. finish artifact must be "spec.cpp" and notes must summarise checked constraints and max_size sizing. Never invent tools or claim results you did not observe.
`

func systemPrompt() string { return strings.ReplaceAll(systemText, fenceToken, "```") }

func taskPrompt(t model.Task, st *state) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Bidirectional C++ spec request\n\nProblem %d: %s\n\n", t.ID, orDash(t.Title))
	b.WriteString("## Limits\n")
	fmt.Fprintf(&b, "- Intended solution time: %d ms CPU, kill threshold %d ms; memory %d MiB. max_size must leave the author's solution inside the threshold with room to spare.\n", orDefault(t.Limits.TimeMS, 2000), orDefault(tlmsOf(t), 4000), orDefault(t.Limits.MemoryMB, 256))
	if t.Limits.MaxInputB > 0 {
		fmt.Fprintf(&b, "- Maximum input size: %d bytes; generation above this fails the floor.\n", t.Limits.MaxInputB)
	} else {
		fmt.Fprintf(&b, "- No statement byte cap; generated inputs must stay under %d bytes.\n", defaultMaxInput)
	}
	b.WriteString("\n## Statement\n\n")
	b.WriteString(orDash(t.Statement))
	b.WriteString("\n\n")
	if inf := inputFormat(t.Statement); inf != "" {
		b.WriteString("## Input format, verbatim\n\n")
		b.WriteString(inf)
		b.WriteString("\n\n")
	}
	for i, sm := range t.Samples {
		fmt.Fprintf(&b, "Sample %d input (samples/%d.in), valid by definition:\n", i+1, i+1)
		b.WriteString(fence("text", sm.Input))
		fmt.Fprintf(&b, "\n\nSample %d output (orientation only):\n\n", i+1)
		b.WriteString(fence("text", sm.Output))
		b.WriteString("\n\n")
	}
	b.WriteString(PromiseSection(Promises(t.Statement)))
	fmt.Fprintf(&b, "## Author's solution\n\ncorrect%s, runnable as ./correct.sh; quoted here so you need not read it back:\n\n", extOf(t.Correct.Lang))
	b.WriteString(fence(fenceLangOf(t.Correct.Lang), t.Correct.Source))
	b.WriteString("\n\nUse it to confirm token meaning and estimate safe profile sizes, not to relax statement constraints.\n\n")
	if hist := failureHistory(st); hist != "" {
		b.WriteString("## Earlier failure history (last 12)\n\n")
		b.WriteString(hist)
		b.WriteString("\n")
	}
	if st.current != nil {
		b.WriteString("## Current failing case requiring diagnosis\n\n")
		fmt.Fprintf(&b, "- Case: %s\n- Profile/seed: %s/%d\n- Expected: %s\n- Observed: %s\n\n", st.current.Case, orDash(st.current.Profile), st.current.Seed, orDash(st.current.Want), orDash(st.current.Got))
		if st.current.Input != "" {
			b.WriteString("The bytes are also in failing.in. Do not blindly make validation reject them: determine whether generation violated a promise, validation was wrong, or the profile exceeded what the reference survives, then fix the one shared spec accordingly.\n\n")
			b.WriteString(fence("text", clipLines(clipInput([]byte(st.current.Input)), 40)))
			b.WriteString("\n\n")
		}
	}
	b.WriteString("## Contract, once more\n")
	b.WriteString(contract)
	b.WriteString("\n\n## Steps\n")
	b.WriteString("1. List every count, range, line, token and structural promise.\n")
	b.WriteString("2. Write only spec.cpp with one spec(IO&) body using the shared IO operations and ensure.\n")
	b.WriteString("3. Run python3 harness.py and fix every FAIL. Test additional one-constraint violations with the compiled binary.\n")
	b.WriteString("4. Call finish with artifact spec.cpp.\n\nReply with one tool block.\n")
	return b.String()
}

func failureHistory(st *state) string {
	if st == nil || len(st.failures) == 0 {
		return ""
	}
	fs := st.failures
	if len(fs) > maxFailuresShown {
		fs = fs[len(fs)-maxFailuresShown:]
	}
	var b strings.Builder
	b.WriteString("floor = mechanical tests, arbiter = reviewer, fuzz = runtime generation/validation/reference diagnosis. Do not repeat these mistakes.\n\n")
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
	return b.String()
}

func feedbackPrompt(verr error, ev agent.Event, round, maxAttempts int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# Spec validation failed (feedback round %d; at most %d full attempts)\n\n", round, maxAttempts)
	if ce, ok := verr.(*CaseError); ok {
		b.WriteString("The harness stopped at this concrete case.\n\n")
		fmt.Fprintf(&b, "- Case: %s\n- Rule: %s\n- Observed: %s\n", ce.Case, ce.Want, ce.Got)
		if ce.Target != "" {
			b.WriteString("\nInput involved:\n")
			b.WriteString(fence("text", clipLines(ce.Target, 40)))
			b.WriteString("\n")
		}
	} else {
		fmt.Fprintf(&b, "Harness/spec error: %v\n", verr)
	}
	if ev.Err != "" {
		fmt.Fprintf(&b, "\nPrevious session ended with: %s\n", ev.Err)
	}
	b.WriteString("\nFix spec.cpp, rerun python3 harness.py until all cases pass, then finish with artifact spec.cpp. Reply with one tool block.\n")
	return b.String()
}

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

func fenceLangOf(lang string) string {
	if lang == "cpp" {
		return "cpp"
	}
	return "python"
}
