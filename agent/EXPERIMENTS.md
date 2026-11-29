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
| `-arbiter` | **true** | LLM reviewer with a shell after the mechanical floor of checker synthesis (`internal/arbiter`) | Checkers, mutation study (5 planted bugs × 2 reviews): floor caught 0/10, arbiter **6/10**, 0 false rejections on 4 correct checkers; 3k–150k input tokens per review. |
| `-hints` | false | g++ `-Wall -Wextra -Wshadow` output of the target in triage and attack prompts | **46/50**, 4.08M in, 18 min. Only 11 of 25 C++ targets have any warning; among them 8 proven vs 7 plain, proofs ~2× tokens. No measurable effect. |
| `-lint` | false | fixed-buffer table (constant-sized arrays with resolved sizes) in prompts; ASan/UBSan run of the target on samples before triage and on up to 6 non-breaking candidates per round, findings into feedback | **46/50**, 3.17M in (cheapest arm, −30%), 19 min. Sanitizer fired once in the run (2-1, division by zero, on an input that was already a proof); nothing on samples for any of 25 C++ targets. On the stored breaking inputs it reports 2-1 ÷0, 2-4 signed overflow, 8-2 stack overflow, 8-3 global-buffer-overflow. Buffer table names 8-3's `edgeB[10002]` directly. Verdict: table worth keeping, sanitizer rarely has an input to work with. |
| `-pair-tokens N` | 0 (unlimited) | input-token cap per pair, across strategies and feedback rounds; each strategy gets at most `2 × remaining / strategies left` so one long session cannot consume the whole pair | 2026-11-29 (`REPORT-2026-11-29-deepseek-eval.md`): 60k → 42/50 (cap below one session), 120k → 43, 250k with the loop fixes → 48. A model session costs 20–40k input tokens after the truncation/compaction fixes, so 250k is five strategies with feedback. |
| `-pair-budget` | 12m | wall clock per pair | 3-3 and task-3 pairs hit the deadline repeatedly at 8–10 min; misses are "right class, not enough attempts", so more wall clock is the first thing to try on them. |
| `-seeds`, `-rounds`, `-max-strategies` | 300 / 2 / 4 | generator seeds per round (lazy: the round stops at `-round-budget` wall or when the seeds are exhausted), feedback rounds, strategies per pair | 2026-11-29: 20 seeds left 6-1's generator (7.8M-case exhaustive loop) with one dup per round; with 300 seeds and the 2-minute round budget it proved 6-1 on round 1. |
| `-round-budget` | 2m | wall clock of one verification round (generate + gate); a generator whose first seed fails is reported as broken instead of sampled 300 times | see `-seeds` |
| `-label X` | — | writes to `data/exp/X/{breakers,work}` instead of `data/{breakers,work}` so arms do not share state | — |
| `-only-pending` | true | skip pairs only after a server `HACKED`; local candidates do not close work | — |
| `-arbiter-specs` | **false** | optional LLM review after the mechanical floor of the mandatory single C++ `spec(IO&)`; the same function drives ValidatorIO and GeneratorIO | 2026-11-29 baseline: 1.8M input tokens over 10 tasks, zero rejections, two reviews never reached a verdict; turned off. The mechanical floor (profiles, samples, mutations, 5 seeds per profile, variety: 5/5 distinct on random/small/max_size, 2/5 on the rest) is what catches bad specs (task 7's two-shape generator). Cached specs revalidate with 0 tokens; a harness change recompiles them (spec version = source hash + harness hash). |
| `-fuzz` | **true** | harness-side fuzzer per task over the spec's profiles (`internal/fuzz`), token-free, against every unproven wrong solution; proofs stored as `fuzz:<profile>` | smoke 2026-11-28 (tasks 1+8, `-label fuzz-smoke`, `-only-pending=false`): **8 of 10 pairs proven by the fuzzer** inside its 90 s head start (1-1, 1-3, 1-4, 1-5, 8-1..8-4; WA, 2×ML, TL, RE), 0 reference failures, 300 inputs/task in ~50 s. Run total 10/10, 283k in / 17.6k out for 10 pairs = 28k in/pair vs the 41k mean of the plain arm (and the workers re-attacked fuzz-proven pairs only because `-only-pending=false`). Full 50-pair ablation unmeasured. `data/exp/logs/fuzz-smoke.log` |
| `-fuzz-max` | 0 (unbounded) | generated inputs per task; 0 keeps the fuzzer going on spare runner slots until every pair is proven or `-pair-budget` elapses | 2026-11-29: at 300 the fuzzer closed 35/50; unbounded (2–7k inputs per task in 12 min) with the `max_degenerate` profile it closes 42–44/50 at zero model tokens. |
| `-fuzz-head-start` | 90s | how long a task's pair workers wait for the fuzzer before the first model call; the fuzzer keeps running after | in the smoke all fuzz proofs landed within the head start; sweep unmeasured |
| `-slots` / `-model-slots` | NumCPU-1 / 2 | runner slots shared by all gate checks; fuzz checks only use slots beyond the reserve (`internal/sched`) | unmeasured; starvation covered by a unit test |

## Environment switches

| switch | measured impact |
|---|---|
| `HACK_LLM_MAX_TOKENS` (nessy default 6144, contest 8192) | the reply cap. DeepSeek v4 flash writes its reasoning as visible prose; at 12288 the analyses grew to 40k characters and still cut before the tool block. 6144 plus the loop's truncation handling (keep 1.8k chars of a cut reply, nudge once) brought wasted turns per session from 4–6 to 0–2. |
| `HACK_MIN_MARGIN` (default 0) | extra TL margin on top of the per-language calibration (`internal/verify/speed.go`, C++ 2.30×, Python 0.71×, safety 1.5). The old fixed 1.4 floor rejected 3-2's judge-confirmed TL (margin 1.26). |
| `HACK_SUBMIT_ALLOW_HTTP=1` | lets `-submit` talk to a plain-HTTP judge, used only for the local mock (`hackagent judge -serve`). Production stays HTTPS-only. |
| `HACK_PYTHON` (stock CPython 3.12 via uv) | Apple's 3.9 has no int/str digit limit; with stock CPython 9-3 is an RE on any 4301+-digit number (the author's own solution raises the limit). `recheck` kept 46/46 proofs under the switch. |
| judge run parameters (published 29.11) | `g++ -std=c++17 -O2 -pipe -fmax-errors=3`; `/usr/bin/python3 -B` (3.12.3) with `PYTHONINTMAXSTRDIGITS=0` and `LANG=C.UTF-8`. The digit limit is therefore off on the judge: the 9-3 RE above does not reproduce there, and every cached Python verdict was invalidated by adding the env to the run-cache key. |
| g++ `-Wno-narrowing -Wno-c++11-narrowing` | clang errors where GNU g++ warns; 10-1 was a CE here and "unprovable" for 25 attempts until fixed. |
| memory verdict from peak RSS | 8-2 re-proved as ML (16.9 GB peak vs 256 MiB). |
| TL margin 1.4× | Judge calibration from the site: the 2-5 loop takes 0.65 s here and TLs on the judge at 1.5 s but not at 4 s, so the judge is 2.3×–6× slower than this laptop on a tight integer-division loop. A `judge slowdown` multiplier in the gate is the knob that is still missing. |

## Baseline (rubric)

`go run ./eval/baseline.go`: one request per pair, same gate, same checkers
and answer modes → **5/50** (vs 45–48 for the pipeline).

## Historical standalone-validator experiments

The following Python-validator flags were removed by the C++ bidirectional-spec
migration and are not current pipeline options. Their measurements are retained
for ablation history only: `-validators` demoted **4 of 48** stored proofs
(8-2 isolated vertex, 3-1 digits in names, 3-3 generator debug output used as
input, 6-1 wrong element count), and rejected all 19 historical invalid-test
submissions while accepting all 52 successful hacks. `-arbiter-validators`
found no real bugs in five reviews and tripled token cost. These results do not
describe the current mandatory C++ spec path.

## Synthesis costs

The validator rows below are likewise historical Python artifacts, not a
current production fallback.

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
