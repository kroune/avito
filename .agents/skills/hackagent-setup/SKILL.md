---
name: hackagent-setup
description: Install, configure, run and evaluate hackagent, the countertest-finding agent in this repository (agent/). Use when asked to set up the project, build it, run tests, fetch the contest data, run the pipeline on tasks, reproduce the evaluation, submit countertests, or troubleshoot a failing run.
---

# hackagent: setup and run

hackagent finds countertests for wrong solutions of competitive-programming
problems. For every pair (statement + one wrong solution) it produces one
input on which the wrong solution gives WA, RE, ML or TL while the author's
solution survives. It is a single Go binary (standard library only) that
drives an LLM, a C++/Python runner, a fuzzer and a local verification gate.
Architecture: `docs/ARCHITECTURE.md`. Flags and measurements: `docs/EXPERIMENTS.md`.

All commands below run from `agent/`. The binary reads `.env.local`,
`.hack_cookie` and `data/` relative to the current directory.

Work through the steps in order; each one has a check. Stop and report when
a check fails instead of guessing past it.

## 1. Prerequisites

| Tool | Requirement | Check |
|---|---|---|
| Go | `go.mod` says 1.26; any Go ≥ 1.21 with `GOTOOLCHAIN=auto` (the default) downloads it on first build | `go version` |
| GNU g++ | the judge uses GNU g++; Apple clang answers to `g++` but accepts different code. macOS: `brew install gcc` (gives `g++-16`/`g++-15`, auto-detected). Linux: `g++` is already GNU | `g++-16 --version \|\| g++ --version` must say "g++ (GCC" or "(Homebrew GCC"; "Apple clang" means install gcc |
| CPython 3.12 | the judge runs 3.12.3. Apple's `/usr/bin/python3` is 3.9 and hides real crashes | `uv python install 3.12 && uv python find 3.12` (or any `python3.12` on PATH) |
| Network | `https://hack-contest.kroune.tech` for the model, the submission API and `fetch` (`hse-hack-club.ru` is the original host; some networks block it) | `curl -sI https://hack-contest.kroune.tech \| head -1` |

Nothing else is needed: testlib/jngen are embedded in the binary, there is no
module proxy access and no Python packages.

## 2. Build and test

```bash
cd agent
go build ./...            # must print nothing
go test ./...             # ~2 min; internal/spec compiles C++ fixtures and takes most of it
```

`go test` runs real Python and C++ child processes. If `g++` is absent the C++
tests skip; that is a degraded environment, go back to step 1. The compiled
CLI is `go run ./cmd/hackagent <command>`; `go build -o hackagent ./cmd/hackagent`
produces a standalone binary with the same commands.

Command list: `fetch classify run checker validator spec judge gate recheck
report export submit env`. `go run ./cmd/hackagent` with no arguments prints
one line per command.

## 3. Configuration

```bash
cp .env.example .env.local
```

Fill in:

- `HACK_TEAM_KEY` and `HACK_TOKEN`: the team key (`hc_…`). The same key
  authenticates the model proxy and the submission API. The key used during
  the contest is in the repository root `AGENTS.md`.
- `HACK_PYTHON`: absolute path to a CPython 3.12 (`uv python find 3.12`).
- `HACK_CXX`: only if `g++` on PATH is clang and no `g++-1x` exists.

`HACK_ENV=<file>` selects another env file (the team kept `.env.local` for
development and `.env.final` for the final stage). Shell variables override
the file.

Check:

```bash
go run ./cmd/hackagent env
```

Expected: `model profile : contest`, `api key set : true`, a non-zero
`stage budget`. `api key set : false` means `HACK_TEAM_KEY` is missing.

The budget counters persist in `data/budget.json`; the contest profile stops
calling the model when the per-hour or per-stage quota recorded there is
exhausted. `HACK_BUDGET_IN_HOUR`, `HACK_BUDGET_OUT_HOUR`, `HACK_BUDGET_IN_TOTAL`,
`HACK_BUDGET_OUT_TOTAL` override the caps when the cabinet shows different
numbers.

## 4. Contest data

`data/` is gitignored; the statements and solutions have to be downloaded
from the participants' cabinet, which requires a logged-in session:

1. Log in at https://hack-contest.kroune.tech in a browser.
2. Copy the value of the `hc_session` cookie (DevTools → Application → Cookies).
3. `echo -n '<value>' > .hack_cookie` (or export `HACK_COOKIE`).

```bash
go run ./cmd/hackagent fetch              # all published problems
go run ./cmd/hackagent fetch -tasks 1,2   # a subset
```

Result layout:

```
data/tasks/manifest.json
data/tasks/<id>/statement.md
data/tasks/<id>/samples.json
data/tasks/<id>/correct.{py,cpp}
data/tasks/<id>/wrong-1..5.{py,cpp}
```

Check: `python3 -c 'import json;print(len(json.load(open("data/tasks/manifest.json"))))'`
prints the number of problems (10 on the online stage, 5 on the final).

If a `data/tasks` directory already exists (handed over with the repository),
skip the fetch.

Then, once, detect problems with several correct answers (one short model
call per problem, writes `data/answer-modes.json`). Without it every problem
is treated as single-answer and a WA proof on a multi-answer problem is
unreliable:

```bash
go run ./cmd/hackagent classify
```

## 5. Smoke run on one problem

```bash
go run ./cmd/hackagent run -tasks 1 -workers 2 -pair-budget 6m
go run ./cmd/hackagent report
```

What happens, in order, and what it costs:

1. Both solutions of every pair compile (`data/build`, cached by source hash).
2. The problem's input spec is synthesised: the model writes one C++
   `spec(IO&)` that the harness compiles as both validator and generator,
   validated by a mechanical floor (samples, malformed mutations, 5 seeds per
   profile). First time: several minutes and 15k–130k input tokens per
   problem, then cached under `data/specs/`. A problem without a valid spec
   does no production work.
3. The token-free fuzzer runs the spec's profiles against every wrong
   solution for `-fuzz-head-start` (90 s) before the model is called; on the
   evaluation run it closed 42–44 of 50 pairs by itself.
4. Pair workers run triage → attack strategies → feedback rounds, every
   candidate through the gate (spec accepts, reference OK, target fails).
5. The run ends with `done: server hacks N, new local candidates M, …`.

`report` prints per-task lines such as `task 1: 0/5 server hacks; 5/5 local
candidates (3 by fuzzer) 1-1 WA/fuzz:max_degenerate …`. "Local candidate"
means the gate accepted a proof; "server hack" means the judge confirmed it,
which only `submit` can produce.

Useful flags (`go run ./cmd/hackagent run -h` lists all):

| flag | default | meaning |
|---|---|---|
| `-tasks 1,3` / `-solutions 2,5` | all | restrict the pairs |
| `-workers` | 3 | pairs attacked in parallel |
| `-pair-budget` | 12m | wall clock per pair |
| `-pair-tokens` | 0 | model input tokens per pair (250k is a reasonable cap) |
| `-label X` | — | write to `data/exp/X/` instead of `data/` so experiments do not share state |
| `-only-pending=false` | true | re-attack pairs that already have a local candidate |
| `-fuzz=false`, `-no-cross-gate`, `-arbiter=false` | | ablations |
| `-submit` | false | upload candidates to the real judge, see step 7 |

## 6. Results and artifacts

- `data/breakers/<task>-<n>.jsonl`: every accepted candidate with its input,
  verdict, strategy, evidence and token cost (append-only).
- `data/work/<task>-<n>/`: scratch workspaces and model transcripts per pair.
- `data/specs/`, `data/checkers/`: synthesised spec and checker sources, their
  failure histories (`*.failures.jsonl`) and transcripts under `work/`.
- `go run ./cmd/hackagent export -out submit` writes one `.in` file per pair
  for upload.
- `go run ./cmd/hackagent gate -task 3 -input some.in` checks any input
  against all five wrong solutions of a task.
- `go run ./cmd/hackagent recheck` re-gates every stored proof under the
  current toolchain and demotes the ones that no longer hold.

## 7. Submitting to the judge

Real submissions are consumed quota: during the final exactly one test per
pair counts, and a `PENDING` input blocks further candidates for that pair.
Never add `-submit` to a run against the real server unless the user has
asked for a real submission.

```bash
go run ./cmd/hackagent submit -once     # export, upload new candidates, poll once
go run ./cmd/hackagent submit           # same every 30 s until interrupted
go run ./cmd/hackagent run … -submit    # the loop inside the run; stops a pair's workers on HACKED
```

Responses are kept in `data/submissions/`; the server verdict is the only
thing that marks a pair solved for `run`, `report` and the fuzzer.

## 8. Offline rehearsal with the local judge

The contest API closes between stages, so the judge is replayed locally with
the same three verdicts and the same byte rules. This is how the evaluation
in `docs/REPORT-2026-11-29-deepseek-eval.md` was run.

```bash
# terminal 1
go run ./cmd/hackagent judge -serve 127.0.0.1:8714

# terminal 2
HACK_SERVER=http://127.0.0.1:8714 HACK_SUBMIT_ALLOW_HTTP=1 HACK_TOKEN=local-eval \
  go run ./cmd/hackagent run -label rehearsal -workers 4 -submit
go run ./cmd/hackagent report -label rehearsal
```

`go run ./cmd/hackagent judge -in submit` judges a file, a ZIP or a directory
of `.in` files directly; everything judged lands under `data/judge/`.

## 9. Baseline and experiments

- Rubric baseline (one model request per pair, same gate):
  `go run ./eval/baseline.go -tasks 1,2 -out data/baseline`.
- Ablations: run with `-label <arm>` and one flag changed, compare with
  `report -label <arm>`. `python3 tools/analyze_run.py <label> [logfile…]`
  prints proofs, tokens, strategies and misses for a label.
- `go run ./tools/replaysite` replays the downloaded site submissions
  through the local judge (needs `data/site/subs/`).
- Measured numbers and the meaning of every flag: `docs/EXPERIMENTS.md`.

## Troubleshooting

| symptom | cause / fix |
|---|---|
| `no api key for profile contest` | `HACK_TEAM_KEY` empty or `.env.local` not in the cwd; run from `agent/` |
| `no session cookie` on `fetch` | `.hack_cookie` missing or expired; log in again and copy `hc_session` |
| C++ solution is CE locally but the judge compiles it | clang used as `g++`; install GNU gcc or set `HACK_CXX` (`env` does not print it; `data/environment.json` written by `run` does) |
| Python crash that the judge does not reproduce, or the reverse | wrong interpreter; set `HACK_PYTHON` to a stock 3.12 and `recheck` |
| run stops calling the model, log mentions budget | quota in `data/budget.json` exhausted for the hour/stage; wait, or raise `HACK_BUDGET_*` if the cabinet shows more |
| `task N: no cached C++ spec; candidates will be demoted` | spec synthesis failed `-spec-attempts` times; inspect `data/specs/N.failures.jsonl` and `data/specs/work/`, rerun `spec -task N` |
| TL verdicts disagree with the judge on other hardware | re-measure the speed ratio and set `HACK_JUDGE_RATIO=cpp=…,py=…` (see `internal/verify/speed.go`) |
| `hse-hack-club.ru` unreachable | use the `kroune.tech` mirror for `HACK_LLM_BASE`, `HACK_SERVER` and `fetch -base` |
