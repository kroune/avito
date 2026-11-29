# hackagent

Architecture notes. All relative paths below (`data/`, `internal/`, `cmd/`) are
inside `agent/`; the setup and run procedure lives in
`.agents/skills/hackagent-setup/SKILL.md`.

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
   wrong solutions that have no server-confirmed hack yet (cross-gating).
6. Every locally accepted candidate is stored with its evidence and queued for
   submission. Only a server `HACKED` verdict marks a pair solved and stops its
   workers; `NOT_HACKED` and `INVALID_TEST` move the next candidate forward.

Before any of this, a harness-side fuzzer per task draws inputs from the
task spec (below) profile by profile and runs them through the same gate
against every wrong solution without a server-confirmed hack, token-free. The pair
workers of a task wait `-fuzz-head-start` for it, then run alongside it; the
attack prompt shows the model what the fuzzer already covered so it does not
write its own brute-force loops. The fuzzer is unbounded by default: it is
background filler on the runner slots the model is not using, and stops only
when every pair of its task is proven or the run's wall clock ends. On the
2026-11-29 evaluation it closed 42–44 of 50 pairs by itself, so the quality
of the spec's generator (its profiles and seed variety) bounds the result
more than anything the model does.

A timeout the local gate cannot prove at full margin but predicts at ≥ 90 %
of the judge's limit is kept as a fallback and submitted only after the
pair's attack ends without a proof.

The model is called a bounded, not a constant, number of times per pair: turns
per step, rounds per strategy, strategies per pair, `-pair-tokens` (shared
across strategies so one session cannot consume it all) and `-pair-budget`
all cap it. A session's history is kept short on purpose: a reply cut by the
output limit keeps only its head, long derivations are compacted around the
tool blocks they contain, and tool results are capped per turn, because the
whole conversation is re-sent on every turn and input tokens dominate cost.

## The gate (`internal/verify`)

Produces a submission candidate only when: the mandatory compiled C++ task
spec accepts the input; the reference runs OK; and the target fails with a
verdict the judge counts. This local acceptance is not a final hack result. A timeout needs
CPU time of at least the per-language margin of `internal/verify/speed.go`
(0.65 × the kill threshold for C++, 2.11 × for Python), measured on one local
run. The contest server remains the final authority for TL, so the harness does
not repeat timing runs. `MinMargin` only raises that margin. The two numbers come from the
judge's own verdict history: solutions whose local cost was identical were
answered both "Удачный взлом (TL)" and "Неудачный взлом", and at such a
straddle the judge's run lands exactly on the limit, so the ratio of the
judge's speed to this machine's is limit ÷ local CPU. It is 2.30 for tight
integer C++ and 0.71 for CPython, which is why a single 1.4 margin missed C++
timeouts and claimed Python ones that the judge did not reproduce. On other
hardware, re-measure and set `HACK_JUDGE_RATIO=cpp=…,py=…`. A memory verdict comes from the child's peak RSS. For problems
with several correct answers an output difference is not proof until a
synthesised checker rejects the target's output.

The gate never rewrites tokens: the proof is for the bytes that get
submitted. It rejects, naming the rule, what the judge was measured to reject
(BOM, NUL, non-ASCII, lone CR, blank line before the end, a run of blanks
beyond 100 KB) and normalises only what the judge ignores (CRLF and
trailing whitespace-only lines). A missing final newline is left missing: the
judge accepts it, and adding one byte pushed a cap-sized input over the size
cap, which is how a real proof got rejected by our own validator. Numeric plus
signs are rejected by the task spec's integer grammar; a declared string token
such as `+` remains valid. A checker rejection of the target
counts only after the same checker accepts the reference's own output on that
input; otherwise the checker is distrusted for the run and the case is logged
to `data/checkers/<id>.failures.jsonl`.

## Synthesised helpers (`internal/synth`, `checker`, `validator`)

One output checker per multi-answer task is written by the model and accepted
only after a mechanical floor of acceptance cases. Checker synthesis also runs
an LLM arbiter (planted-bug study: floor 0/10, arbiter 6/10). The historical
standalone Python `internal/validator` and `hackagent validator` remain for
ablation/history tooling only; they are not a Gate, Judge, replay or run
fallback and are not a second source of input-format truth.

## Bidirectional C++ specs and the fuzzer (`internal/spec`, `internal/fuzz`, `internal/sched`)

A task has exactly one task-specific input description: C++17 `void spec(IO&)`.
The harness compiles that same function with `ValidatorIO` (testlib) and
`GeneratorIO` (jngen). Complete immutable source/executable versions live under
`data/specs/versions/<id>/<source-hash>/`; an atomically replaced
`data/specs/<id>.current` manifest selects a coherent pair. Readers retain the
old immutable pair while a new version is installed. Bounded integers/sizes,
arrays, tokens, eoln/eof, DSU-checked trees and generic `ensure` therefore
parse and emit the same format by construction. `if (io.is_gen())` is available
for exceptional constructive output. Generation ensure failures use at most 64
deterministic rejection-sampling attempts; process runtime and stdout are also
bounded. The model never writes separate validator/generator functions.

The harness owns profiles boundary_min, boundary_max, degenerate, tiny, small,
random, max_size (maximal sizes, random payload) and max_degenerate (maximal
sizes, one repeated value or letter, path/star trees: the shape that makes
quadratic string and hash code slow). The floor checks samples and malformed
mutations, then five seeds per profile: each seed is generated twice and must
produce identical bytes within 2 s, output within the size cap, acceptance by
the same spec in ValidatorIO mode, reference survival within task limits, and
seed variety (all five seeds distinct on random, small and max_size, two of
five on the rest). Synthesis has a configurable bounded retry policy
(`run -spec-attempts`, `spec -attempts`; three full attempts by default),
concrete compiler/case feedback, and an optional LLM arbiter (off by default
since 2026-11-29: 1.8M tokens, zero rejections). A spec is versioned by its
source and the harness it was built against, so a harness change recompiles
a cached spec without a model call. A missing or failed spec stops production
work; spec execution errors fail closed and can never produce a locally
Accepted candidate.

Every rejection goes to `data/specs/<id>.failures.jsonl`; the last 12 and the
current failing bytes are shown to the writer. Generator execution failures,
validation disagreement/errors and reference failures all invoke bounded
resynthesis (at most twice per task per run by default). The current case is a
diagnosis input, not an automatic must-reject case. Per-task synthesis locks,
process-unique workspaces, and atomic manifest replacement keep live artifacts
coherent, including across concurrent hackagent processes. Attack
workspaces receive `spec` and `spec.cpp` and use `./spec validate` or
`./spec gen`; no Python spec library is seeded.

testlib 0.9.52 and jngen 0.1 (upstream commit
`8d1e33be29d6c38d7e0777c54fc380d5084e6105`) are vendored under
`internal/spec/cpp/vendor` with hashes and licenses. They are embedded in the
Go binary and materialized only for compilation, so judged runs download
nothing.

Runner slots are shared through `internal/sched`: gate checks for model
inputs take any free slot, fuzzer checks only slots beyond `-model-slots`, so
fuzz work never delays a session that is waiting on its verification.

## Caches

`data/build` holds compiled binaries by source hash and `data/build/runcache`
every conclusive run result keyed by solution, toolchain, input bytes and limits. Harness failures and starved timeouts are never cached. The
same input is run against up to six programs, so the reference runs once.

## Layout

```
cmd/hackagent        CLI: fetch, classify, run, checker, validator, spec, gate, recheck, report, export, submit, env
internal/model       shared records; Candidate carries the proof it earned
internal/fetch       scrapes the cabinet
internal/runner      compile, run, classify WA/TL/RE/ML/CE, CPU time, result cache
internal/verify      the gate
internal/store       append-only local candidate records, concurrent-safe, export
internal/submit      real contest upload/polling with resumable per-input state
internal/agent       text-protocol tool loop with a scratch workspace
internal/llm         OpenAI-compatible client with the token budget governor
internal/prompts     strategy catalog and prompt builders
internal/synth       generate-and-validate loop shared by checker, validator and spec
internal/spec        one C++ spec(IO&) per task, testlib/jngen harness, floor, failure history
internal/fuzz        harness-side generator; feeds generation, validation and reference failures back
internal/sched       runner slots with a reserve for model-assisted gate checks
internal/pipeline    per-pair orchestration, cross-gating, cancellation after server HACKED
eval/baseline.go     the one-request baseline, same gate
```

## Usage

```bash
cd agent && go build ./...
echo -n '<hc_session>' > .hack_cookie
go run ./cmd/hackagent fetch
go run ./cmd/hackagent classify
go run ./cmd/hackagent spec -task 3                       # C++ source + standalone spec under data/specs
go run ./cmd/hackagent run -tasks 1 -solutions 1,2 -workers 2 -submit
go run ./cmd/hackagent report
go run ./cmd/hackagent gate -task 3 -input some.in        # against all five wrong solutions
go run ./cmd/hackagent recheck                             # re-gate every proof under the current environment
go run ./cmd/hackagent export -out submit
go run ./cmd/hackagent submit                             # export, submit and poll every 30 s
go run ./cmd/hackagent submit -once                       # one submission cycle
go run ./cmd/hackagent judge -in submit                    # replay the judge locally on every file
go run ./cmd/hackagent judge -serve :8714                  # same judge behind the cabinet's endpoint
```

## The local judge (`internal/judge`)

The contest's API and submissions close between the stages, so the judge is
replayed locally: the same three verdicts, the same byte rules, one run and no
timing margin, plus an `uncertain` note wherever the local answer could differ
from the real one (a predicted time within 10% of the threshold, a multi-answer
task with no checker, a killed run whose true cost is only bounded from below).
`judge -serve` answers `POST /submissions` with a multipart `archive` field and
`GET /submissions/{id}`, so the export-upload-verdict loop can be rehearsed
with nothing behind it; every judged file is kept under `data/judge/`.

`tools/replaysite` replays the 92 downloaded submissions that carry a real
verdict and prints the agreement matrix. The historical pre-C++-spec replay
agreed on 88 of 92; that number has not been rerun against the new mandatory
spec architecture. The four misses were the calibration itself: one stale
generated validator for task 2,
and three inputs whose predicted time sits within 0.5% of the threshold, where
the judge's own noise decides. That replay is what found the final-newline bug,
the blank-run cap and the digit-length rule below.

Configuration is read from the environment with `.env.local` as fallback:
`HACK_LLM_PROFILE` (`contest` for the hosted Qwen, `nessy` for the local dev
model), `HACK_TEAM_KEY`, `HACK_COOKIE`, `HACK_PYTHON` (a stock CPython 3.12;
Apple's 3.9 hides real crashes), `HACK_BUDGET_*` caps. `run` writes an
`environment.json` manifest with Python, g++, OS/architecture and compile flags.

Solutions run the way the judge runs them (`internal/runner`): C++ is built
with `g++ -std=c++17 -O2 -pipe` (the judge adds `-fmax-errors=3`, which only
caps the error listing; clang needs `-Wno-narrowing` on top to match GNU
g++), Python runs as `python3 -B solution.py` under `PYTHONINTMAXSTRDIGITS=0`
and `LANG=C.UTF-8`. The digit-limit variable means a number above 4300 digits
is never a crash on the judge, so the prompts no longer treat a missing
`sys.set_int_max_str_digits` call as a bug.

`submit` uses `HACK_TOKEN` (or `HACK_TEAM_KEY`/`HACK_TOKEN_FILE`) and
`HACK_SERVER`, sends new exported inputs through the real `/api/v1/submissions`
API every 30 seconds and stores responses under `data/submissions/`.
`run -submit` starts the same loop inside the agent. There is at most one
`PENDING` input per wrong solution; further local candidates remain queued.
The server state is the only source of solved status used by `run`, Gate,
fuzzer, cross-gating, `report` and LLM cancellation.

Flags, their measured effect and where the raw data lives: `EXPERIMENTS.md` (this directory).

## Tests

`go test ./...`. `runner` and `verify` run real Python and C++ children,
`pipeline` drives a pair with a scripted model and runner. `internal/spec`
compiles reusable C++17 fixtures in both modes, including malformed input,
determinism, generated-input revalidation, arrays/tokens/trees/ensure, custom
constructive generation and bounded failures. C++ tests skip when g++ is
unavailable.
