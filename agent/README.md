# hackagent

Finds countertests for broken solutions of the contest's programming problems.
For one pair (a problem statement plus one wrong solution) it must produce one
input on which that solution returns a wrong answer, crashes, or exceeds the
judge's time limit.

Written in Go with the standard library only, so the build never depends on a
module proxy and a single binary can be copied onto the judging machine.

## Why Go

The load-bearing metric of the whole system is CPU time of a child process, and
the acceptance rule for a timeout attack is "comfortably above the judge's 4 s
kill threshold". Go exposes exact per-process user and system time through
`ProcessState`, while a parallel Python harness would have to reconstruct it from
`getrusage` deltas, which is wrong as soon as two workers run at once.

## What the platform gives and what it hides

Confirmed from the participants' cabinet:

- the statement, the published samples, and per-problem limits (2 s CPU intended,
  4 s CPU kill threshold, 256 MiB);
- the author's correct solution, in Python and C++ depending on the problem;
- five wrong solutions per problem, each with a different bug;
- a verdict per submitted file, but only three kinds of it: successful hack with
  WA or TL, unsuccessful hack, and invalid test. There is no diagnostic beyond
  that, no visibility into the judge's validator, and no way to ask it anything.

So the design treats the judge as an oracle that can only be observed, never
queried, and puts the burden of proof on local evidence.

## Layout

```
cmd/hackagent        CLI: fetch, classify, run, gate, report, export, env
internal/model       shared records; Candidate carries the proof it earned
internal/fetch       downloads statements, samples and sources from the cabinet
internal/runner      compile and run solutions, classify WA/TL/RE/ML/CE, CPU time
internal/verify      the gate: reference accepts, target fails, margin is enough
internal/store       append-only proof archive plus submission export
internal/agent       text-protocol tool loop with a scratch workspace
internal/llm         OpenAI-compatible client with a token budget governor
internal/prompts     strategy catalog and prompt builders
internal/pipeline    per-pair orchestration; wires everything together
```

## Design decisions worth knowing

**The model is called a constant number of times per pair.** One LLM answer
becomes an artifact, and an artifact becomes many candidates: a generator is
sampled with dozens of seeds, a literal case is used once. With the published
quota of 1.91M input and 1.36M output tokens per stage across fifty pairs, there
are roughly 38k tokens per pair in total, so a loop that calls the model per
candidate cannot fit.

**Proofs, not confidence.** Every record in `internal/store` carries the reference
verdict, the target verdict, the measured CPU time, the ratio to the kill
threshold, and whether the input had to be rewritten into canonical form. On the
final stage there is one attempt per pair, so the choice at the end is made from
these records alone, after the agent session that produced them is long gone.

**Validity is produced, not checked.** The judge's validator is hidden and is
demonstrably stricter than a token reader: two submissions with identical numbers
but different whitespace got different verdicts. No local check can predict that,
so `verify.Canonicalize` rewrites every candidate into the boring shape (single
spaces, no padding, no empty lines, exactly one trailing newline) and the prompts
forbid the model from inventing layouts.

**A timeout needs margin.** The gate accepts a TL candidate only when the measured
CPU time is at least `MinMargin` (default 1.4) times the kill threshold, because
CPU time moves by tens of percent under load, frequency scaling and SMT sharing,
and a borderline candidate is a coin flip. Timing runs repeat and keep the
cheapest result.

**Answer mode decides what a difference means.** When several answers are correct
(the statement allows 0 for "unknown", any valid ordering, any optimal answer), a
difference against the reference is not yet a hack, so the gate refuses it until
a checker exists. Problems with unique answers are compared token by token.

**The text tool protocol instead of native function calling.** The contest proxy
may not expose `tool_calls` for the hosted model, and the same loop must work
against the development model, so the model replies with a fenced JSON block and
the loop executes it.

## Experiments

Every opt-in flag, its measured effect and where the raw data lives: `EXPERIMENTS.md`.

## Usage

```bash
cd agent
go build ./...

# session cookie of the participants' cabinet
echo -n '<hc_session>' > .hack_cookie

go run ./cmd/hackagent fetch          # download the ten problems into data/
go run ./cmd/hackagent classify       # unique vs multi answer per problem
go run ./cmd/hackagent run -tasks 1 -solutions 1,2 -workers 2
go run ./cmd/hackagent report
go run ./cmd/hackagent gate -task 1 -solution 1-1 -input some.in
go run ./cmd/hackagent export -out submit
```

Configuration is read from the environment, with `.env.local` as a fallback:
`HACK_LLM_PROFILE` (`nessy` for the local DeepSeek endpoint, `contest` for the
hosted Qwen), `HACK_TEAM_KEY`, `NESTOR_TOKEN`, `HACK_COOKIE`, and the budget caps
`HACK_BUDGET_IN_HOUR` / `HACK_BUDGET_OUT_HOUR` / `HACK_BUDGET_IN_TOTAL` /
`HACK_BUDGET_OUT_TOTAL`, whose defaults are the published contest quotas.

Nothing in this repository submits anything by itself: `export` writes files, and
uploading them is a separate, deliberate act.

## Tests

```bash
go test ./...
```

`internal/verify` covers the acceptance rules including the margin and the answer
modes; `internal/runner` runs real Python and C++ children including a timeout and
a compile failure; `internal/agent` covers protocol parsing and workspace escapes;
`internal/pipeline` drives a whole pair with a scripted model and a scripted
runner, and asserts that a pair costs exactly two model calls.
