# Experiments and flags

Every opt-in switch of the pipeline, what it does, how it was measured and
what the measurement said. Raw data for each row lives under `data/exp/`
(gitignored, see "Where the data is"). Numbers are from the DeepSeek dev
profile; one run per arm unless stated, so differences of one or two pairs
are run-to-run noise (across identical runs the set of proven pairs moves by
2–3 pairs: 6-5, 7-4, 6-3, 3-3 flip between arms with nothing changed).

Baseline for the ablations: `run -only-pending=false -workers 4 -seeds 20
-rounds 2 -max-strategies 4 -pair-budget 8m`, 50 pairs, no validators,
2026-11-28 afternoon, limits as re-fetched that day (task 2 TL 1.5 s, task 9
TL 2 s, task 3 0.5 s, others 4 s).

## Pipeline flags (`hackagent run`)

| flag | default | what it does | measured impact |
|---|---|---|---|
| (none, plain) | — | triage → strategy sessions → gate | **45/50**, 4.54M in / 421k out, 15 min. Misses 2-5, 3-2, 3-3, 3-4, 6-5. Median proof 24k input tokens, mean 41k; a miss costs ~660k. |
| `-validators` | **true** | one synthesised input validator per task (`internal/validator`), run in the gate before anything else; its reason goes back to the agent as feedback | Demoted **4 of 48** stored proofs (8%): 8-2 isolated vertex, 3-1 digits in names, 3-3 generator debug dump used as input, 6-1 33 numbers instead of 31. Rerun with it on re-proved 8-2, 3-1, 6-1 with valid inputs. Against the team's 92 open-stage submissions: rejects all 19 "Некорректный тест", accepts all 52 successful hacks, stricter than the judge in 3 cases (leading spaces). Cost ~55k input tokens per task once, all 10 on attempt 1 (after the tool-markup fix). |
| `-arbiter` / `-arbiter-validators` | **true** / false | LLM reviewer with a shell after the mechanical floor of checker / validator synthesis (`internal/arbiter`) | Checkers, mutation study (5 planted bugs × 2 reviews): floor caught 0/10, arbiter **6/10**, 0 false rejections on 4 correct checkers; 3k–150k input tokens per review. Validators: 0 real bugs found, 5 rejections all "too strict about leading zeros / double spaces" (wrong direction, inputs are canonical anyway), tokens ×3. Defaults follow this: on for checkers, off for validators. |
| `-hints` | false | g++ `-Wall -Wextra -Wshadow` output of the target in triage and attack prompts | **46/50**, 4.08M in, 18 min. Only 11 of 25 C++ targets have any warning; among them 8 proven vs 7 plain, proofs ~2× tokens. No measurable effect. |
| `-lint` | false | fixed-buffer table (constant-sized arrays with resolved sizes) in prompts; ASan/UBSan run of the target on samples before triage and on up to 6 non-breaking candidates per round, findings into feedback | **46/50**, 3.17M in (cheapest arm, −30%), 19 min. Sanitizer fired once in the run (2-1, division by zero, on an input that was already a proof); nothing on samples for any of 25 C++ targets. On the stored breaking inputs it reports 2-1 ÷0, 2-4 signed overflow, 8-2 stack overflow, 8-3 global-buffer-overflow. Buffer table names 8-3's `edgeB[10002]` directly. Verdict: table worth keeping, sanitizer rarely has an input to work with. |
| `-pair-tokens N` | 0 (unlimited) | input-token cap per pair, across strategies and feedback rounds | Not ablated. Required on the contest quota: 1.91M in/stage, a miss at unlimited costs ~660k. For a 25-pair final: validators 5×55k + checkers 2×70k leave ~60k per pair. |
| `-pair-budget` | 12m | wall clock per pair | 3-3 and task-3 pairs hit the deadline repeatedly at 8–10 min; misses are "right class, not enough attempts", so more wall clock is the first thing to try on them. |
| `-seeds`, `-rounds`, `-max-strategies` | 40 / 2 / 4 | generator samples per round, feedback rounds, strategies per pair | Not ablated separately. |
| `-label X` | — | writes to `data/exp/X/{breakers,work}` instead of `data/{breakers,work}` so arms do not share state | — |
| `-only-pending` | true | skip pairs only after a server `HACKED`; local candidates do not close work | — |
| `-specs` / `-arbiter-specs` | **true** / **true** | synthesise a task spec per task (`internal/spec`: validator + generator on speclib); its validate replaces the plain validator in the gate, its generator feeds the fuzzer | unmeasured against `-validators` alone on a full run; synthesis cost in the table below. Cached specs re-validate in ~2 s, 0 tokens |
| `-fuzz` | **true** | harness-side fuzzer per task over the spec's profiles (`internal/fuzz`), token-free, against every unproven wrong solution; proofs stored as `fuzz:<profile>` | smoke 2026-11-28 (tasks 1+8, `-label fuzz-smoke`, `-only-pending=false`): **8 of 10 pairs proven by the fuzzer** inside its 90 s head start (1-1, 1-3, 1-4, 1-5, 8-1..8-4; WA, 2×ML, TL, RE), 0 reference failures, 300 inputs/task in ~50 s. Run total 10/10, 283k in / 17.6k out for 10 pairs = 28k in/pair vs the 41k mean of the plain arm (and the workers re-attacked fuzz-proven pairs only because `-only-pending=false`). Full 50-pair ablation unmeasured. `data/exp/logs/fuzz-smoke.log` |
| `-fuzz-max` | 300 | generated inputs per task | both smoke tasks hit the cap; unmeasured beyond it |
| `-fuzz-head-start` | 90s | how long a task's pair workers wait for the fuzzer before the first model call; the fuzzer keeps running after | in the smoke all fuzz proofs landed within the head start; sweep unmeasured |
| `-slots` / `-model-slots` | NumCPU-1 / 2 | runner slots shared by all gate checks; fuzz checks only use slots beyond the reserve (`internal/sched`) | unmeasured; starvation covered by a unit test |

## Environment switches

| switch | measured impact |
|---|---|
| `HACK_PYTHON` (stock CPython 3.12 via uv) | Apple's 3.9 has no int/str digit limit; with stock CPython 9-3 is an RE on any 4301+-digit number (the author's own solution raises the limit). `recheck` kept 46/46 proofs under the switch. |
| g++ `-Wno-narrowing -Wno-c++11-narrowing` | clang errors where GNU g++ warns; 10-1 was a CE here and "unprovable" for 25 attempts until fixed. |
| memory verdict from peak RSS | 8-2 re-proved as ML (16.9 GB peak vs 256 MiB). |
| TL margin 1.4× | Judge calibration from the site: the 2-5 loop takes 0.65 s here and TLs on the judge at 1.5 s but not at 4 s, so the judge is 2.3×–6× slower than this laptop on a tight integer-division loop. A `judge slowdown` multiplier in the gate is the knob that is still missing. |

## Baseline (rubric)

`go run ./eval/baseline.go`: one request per pair, same gate, same checkers
and answer modes → **5/50** (vs 45–48 for the pipeline).

## Synthesis costs

| artifact | arm | tasks | attempts | writer tokens in | arbiter tokens in |
|---|---|---|---|---|---|
| checker | floor | 3, 7 (×3 runs) | 1–4, one failure out of 6 runs | 42k–220k | 0 |
| checker | floor + arbiter | 3, 7 (×3 runs) | 1–2 | 46k–137k | 44k–153k |
| validator | floor | all 10 | 1 (10 a.m. failure before the markup fix) | 37k–96k | 0 |
| validator | floor + arbiter | all 10 | 1–3 | 32k–388k | 46k–268k |
| spec | floor + arbiter | 1, 8 | 1 each | 121k / 130k | 48k / 56k |

## Judge facts from the submission history (`data/site/subs/index.json`)

92 submissions: 46 hacks, 6 TL hacks, 21 failed, 19 invalid. Judge validator
is line-structured: empty or whitespace-only lines rejected, leading spaces
inside a line tolerated, missing final newline tolerated, 1 MiB exactly
accepted on task 9, 2 MB accepted on task 3, a space-padded task-2 file
rejected at 1 MiB and 15 MiB but accepted at 100 KB (unstated per-task cap).
No sign the validator changed during the stage; the TL thresholds did
(4 s → 1.5 s on task 2, → 2 s on task 9), which is why the same 2-5 input
failed at 06:17 and passed at 14:22.

## Where the data is

- `data/exp/<label>/breakers/*.jsonl` — every candidate of an arm with evidence and tokens; `report -label <label>` summarises.
- `data/exp/checkers-{floor,arbiter}-{1,2}/`, `data/exp/validators-arbiter/` — synthesis arms, transcripts under `work/`.
- `data/exp/mutants/*.py` and `data/exp/review-{1,2}/` — the mutation study (`checker -review <file> -arbiter`).
- `data/site/subs/` — the downloaded open-stage submissions with verdicts.
- Logs of the runs quoted above: `data/exp/logs/job-17447-*.log` (318 hints/nohints, 338 checker arms, 343 validators, 359 mutants, 363 validators+arbiter, 391 lint, 199 baseline).

## Still unmeasured

- `-pair-budget` and `-pair-tokens` sweeps on the misses.
- A second triage pass with the first pass's failures as context.
- Cross-gating is now on by default (`-no-cross-gate` to ablate): every reference-accepted candidate is run against the task's other wrong solutions without a server HACKED. Not yet measured on a full run.
- Collecting more than one proof per pair for the single-attempt final.
