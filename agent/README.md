# hackagent

Finds countertests for the wrong solutions of the contest's problems. For one
pair (statement + one wrong solution) it produces one input on which that
solution gives a wrong answer, crashes, runs out of memory, or exceeds the
judge's kill threshold. Go, standard library only: one binary, no module proxy.

## What the platform gives and hides

- statement, samples, per-problem limits (intended time, kill threshold, 256 MiB);
- the author's correct solution (Python or C++) and five wrong ones per problem;
- the judge answers per file with one of three verdicts: successful hack (WA or
  TL), unsuccessful hack, invalid test. No diagnostics, no validator, no way to
  query it. On the final stage exactly one test per pair is submitted.
- Hosted model: `Qwen/Qwen3-Coder-Next` behind an OpenAI-compatible proxy;
  quota per hour and per stage is shown in the cabinet and changes between stages.

Everything below follows from treating the judge as an oracle that can only be
observed, so the burden of proof sits on local evidence.

## How a pair is processed

1. Both solutions are built; a compile error here is an environment problem.
2. One triage request diagnoses the bug class and orders the strategies.
3. For each planned strategy an agent session (text tool protocol over a
   scratch workspace seeded with both solutions, launchers, samples and the
   statement) produces an artifact: a Python generator or a literal input.
4. The harness samples a generator with consecutive seeds and pushes every
   input through the gate. A feedback round reports the results to the same
   session, up to `-rounds` times.
5. Every input the reference accepts is also run against the task's other
   wrong solutions that have no proof yet (cross-gating); a pair proven this way
   is skipped by its own worker.
6. The first accepted candidate per pair is stored with its evidence.

The model is called a bounded, not a constant, number of times per pair: turns
per step, rounds per strategy, strategies per pair, `-pair-tokens` and
`-pair-budget` all cap it. A miss costs five to ten times a hit.

## The gate (`internal/verify`)

Accepts an input only when: the synthesised validator accepts it; the reference
runs OK; and the target fails with a verdict the judge counts. A timeout needs
CPU time of at least `MinMargin` (1.4) × the kill threshold, measured on a
serialised timing lane with repeats, because CPU time moves by tens of percent
under load. A memory verdict comes from the child's peak RSS. For problems
with several correct answers an output difference is not proof until a
synthesised checker rejects the target's output.

Every input is rewritten into canonical bytes (single spaces, no padding, no
empty lines, one trailing newline) before anything runs: the judge's validator
is line-structured and rejects shapes a token reader accepts.

## Synthesised helpers (`internal/synth`, `checker`, `validator`)

One input validator per task and one output checker per multi-answer task,
written by the model and accepted only after a mechanical floor of acceptance
cases. Checker synthesis also runs an LLM arbiter (planted-bug study: floor
0/10, arbiter 6/10); validators do not (no bugs found, tokens ×3).

## Caches

`data/build` holds compiled binaries by source hash and `data/build/runcache`
every conclusive run result keyed by solution, toolchain, input bytes, limits
and repeat count. Harness failures and starved timeouts are never cached. The
same input is run against up to six programs, so the reference runs once.

## Layout

```
cmd/hackagent        CLI: fetch, classify, run, checker, validator, gate, recheck, report, export, env
internal/model       shared records; Candidate carries the proof it earned
internal/fetch       scrapes the cabinet
internal/runner      compile, run, classify WA/TL/RE/ML/CE, CPU time, result cache
internal/verify      the gate
internal/store       append-only proof records, concurrent-safe, export
internal/agent       text-protocol tool loop with a scratch workspace
internal/llm         OpenAI-compatible client with the token budget governor
internal/prompts     strategy catalog and prompt builders
internal/synth       generate-and-validate loop shared by checker and validator
internal/pipeline    per-pair orchestration, cross-gating
eval/baseline.go     the one-request baseline, same gate
```

## Usage

```bash
cd agent && go build ./...
echo -n '<hc_session>' > .hack_cookie
go run ./cmd/hackagent fetch
go run ./cmd/hackagent classify
go run ./cmd/hackagent run -tasks 1 -solutions 1,2 -workers 2
go run ./cmd/hackagent report
go run ./cmd/hackagent gate -task 3 -input some.in        # against all five wrong solutions
go run ./cmd/hackagent recheck                             # re-gate every proof under the current environment
go run ./cmd/hackagent export -out submit
```

Configuration is read from the environment with `.env.local` as fallback:
`HACK_LLM_PROFILE` (`contest` for the hosted Qwen, `nessy` for the local dev
model), `HACK_TEAM_KEY`, `HACK_COOKIE`, `HACK_PYTHON` (a stock CPython 3.11+;
Apple's 3.9 hides real crashes), `HACK_BUDGET_*` caps. Nothing here submits
anything; `export` writes files.

Flags, their measured effect and where the raw data lives: `EXPERIMENTS.md`.

## Tests

`go test ./...`. `runner` and `verify` run real Python and C++ children,
`pipeline` drives a pair with a scripted model and runner.
