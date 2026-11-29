# DeepSeek evaluation run, 2026-11-29

Full pipeline on all 10 online-stage tasks (50 pairs), model `tgpt/deepseek-v4-flash-0731`
through the `nessy` profile, with the contest judge replaced by the local judge
(`hackagent judge -serve`) speaking the real `/api/v1/submissions` protocol. Nothing
was cached from earlier runs: specs and checkers were synthesised fresh, so every
component's cost and behaviour below is measured, not inherited.

Raw material: `data/exp/deepseek-eval/` (breakers, work transcripts, submissions),
`data/specs/work/*`, `data/checkers/work/*`, `data/judge/history.jsonl`, run logs
`/tmp/pi-bg/job-17447-26.log` (task 1 smoke) and `/tmp/pi-bg/job-17447-32.log` (tasks 2–10).

## Setup

```
hackagent judge -serve 127.0.0.1:8714
HACK_SERVER=http://127.0.0.1:8714 HACK_SUBMIT_ALLOW_HTTP=1 HACK_TOKEN=local-eval \
hackagent run -label deepseek-eval -workers 4 -seeds 20 -rounds 2 -max-strategies 4 \
              -pair-budget 10m -pair-tokens 60000 -submit
```

Code changes made to run this (no behaviour change for the production path):

- `internal/judge/server.go`: the local judge now also serves `POST /api/v1/submissions`
  (raw body + `X-Filename`, bearer auth, idempotency key) and `GET /api/v1/submissions/{id}`
  with the `{submission_id, state, poll_after_ms, results}` shape that `internal/submit`
  decodes. Judging is asynchronous so the client's poll loop is exercised. Tests in
  `server_test.go`.
- `cmd/hackagent`: `HACK_SUBMIT_ALLOW_HTTP=1` permits a plaintext loopback server.
- `internal/llm`, `internal/agent`: `reasoning_content` is recorded in transcripts when
  the provider sends it. This endpoint sends none (`reasoning_tokens: 0`), so DeepSeek's
  thinking lands in the visible content instead, which matters below.

## Result

42 of 50 pairs confirmed HACKED by the local judge. 42 submissions, 42 HACKED on the
first try: zero `INVALID_TEST`, zero `NOT_HACKED`. The gate's local proof translated into
a judge verdict every single time.

| task | hacked | by fuzzer | by model | misses |
|---|---|---|---|---|
| 1 | 5/5 | 5 | 0 | |
| 2 | 4/5 | 4 | 0 | 2-5 |
| 3 | 3/5 | 3 | 0 | 3-2, 3-4 |
| 4 | 5/5 | 5 | 0 | |
| 5 | 5/5 | 5 | 0 | |
| 6 | 4/5 | 3 | 1 (gen_families) | 6-1 |
| 7 | 2/5 | 0 | 2 (gen_families, cross:gen_exhaustive_small) | 7-2, 7-4, 7-5 |
| 8 | 4/5 | 4 | 0 | 8-5 |
| 9 | 5/5 | 2 | 3 (gen_extremes ×3) | |
| 10 | 5/5 | 5 | 0 | |

Verdict mix of the 42: 36 WA, 3 RE, 2 ML, 3 TL. Three of the WA verdicts (3-3, 3-5, 7-1)
rest on a synthesised checker and are flagged `uncertain` by the local judge; the real
judge may disagree with them.

Wall clock: 1 min for the task-1 smoke, 36 min for tasks 2–10, of which checker synthesis
took 5.5 min, spec synthesis 19 min (sequential, one task at a time), and the pair
workers 10.5 min. The model-attacked pairs are the only part that scales with workers;
synthesis is the critical path and runs single-file.

## Tokens

Total for the run, measured from the budget counters: **4.29M input / 0.48M output**.

| component | input | output | notes |
|---|---|---|---|
| spec writers (10 tasks) | 751k | 40k | 15k–133k per task; 8 of 10 validated on attempt 1, tasks 7 and 8 on attempt 2 |
| spec arbiters (10 tasks) | 1,803k | 119k | task 3 alone: 820k in / 33k out |
| checker writers (tasks 3, 7) | 422k | 30k | task 7 needed 3 attempts (297k) |
| checker arbiters (tasks 3, 7) | 355k | 75k | |
| attack sessions (15 pairs) | 868k | 186k | 58k per attacked pair on average |
| triage (15 calls) | ~90k | ~5k | residual |

Against the contest quota (1.91M input / 1.36M output per stage, 250k / 500k per hour):

- Input is 2.25× over the stage quota. Output is fine.
- Arbiters alone are 2.16M input, 50% of everything, and the spec arbiters delivered no
  rejection on any task (every spec they reviewed was accepted; two never even reached a
  verdict, see below). The checker arbiter did earn its cost: it rejected two broken
  task-7 checkers for real reasons.
- Spec writers at 751k are the second block. Each is one 8–12 turn session that re-sends
  a growing conversation, so a 32k-character transcript costs 57k input tokens.
- Attack sessions came to 868k for 15 pairs, and 35 of the 50 pairs cost nothing because
  the fuzzer closed them before any model call. That part of the design is working.
- At the 250k/hour rate the full run would be paced over ~17 hours. Even the arbiter-free
  figure (2.1M) does not fit the stage quota without cutting the writers.

All input tokens were counted as full price: the proxy reports `cached_tokens` but the
contest endpoint does not discount them, and every tool-loop turn re-sends the whole
conversation.

## How each part did

### Fuzzer (`internal/fuzz`)

36 of the 42 hacks, for zero tokens, 0 reference failures, 0 spec resyntheses. Profiles
that produced proofs: random 10, small 8, degenerate 7, boundary_max 4, boundary_min 3,
tiny 3, max_size 1. On 6 of 10 tasks the fuzzer closed every pair inside its 90 s head
start; the pair workers for those tasks never made a model call.

Where it did nothing:

- Task 7 (tournament table, any valid table accepted): 110 inputs, 0 proofs. Every wrong
  solution prints a table that the checker accepts or crashes only on shapes the profiles
  do not produce. Random structured inputs cannot hit a bug that depends on a specific
  score pattern.
- `max_size` produced 0–1 accepted inputs on 8 tasks. On tasks with few numbers
  (task 1: five integers) it duplicates `boundary_max` byte for byte and is retired by
  the three-duplicate rule; on the others the cap of 300 inputs per task is reached in
  round-robin before `max_size` gets many seeds. Round-robin over 7 profiles with a 300
  cap means ~43 seeds per profile at best, and the cheap profiles (tiny, small, random)
  consume most of the budget while being nearly interchangeable.
- The fuzzer only sees the task's spec profiles. It found the TL on 3-1 (×8.4) and 8-4
  (×3.2) by accident of `max_size`/`boundary_max`; it has no notion of "worst-case
  shape for this target".

### C++ spec synthesis (testlib/jngen, `internal/spec`)

10 of 10 specs validated, 8 on the first attempt. Zero fuzz-generated inputs were
rejected by the reference, zero were rejected by the validator mode of the same spec,
zero resyntheses were needed, and every one of the 42 submitted inputs passed the
judge's byte rules. The bidirectional design did what it was built for.

Costs are the problem: writer sessions were 15k–133k input each because the model spends
turns re-reading the vendored `io.hpp`, the harness and the samples that the prompt
already quoted, and because every turn re-sends everything. Tasks 7 and 8 needed a
second attempt (floor rejection, then fixed).

The spec arbiter is not working as a reviewer:

- Task 1: 8 turns reading `io.hpp`, `main.cpp`, `harness.py`, rebuilding and
  re-validating the samples; ignored two "this is your last turn, call finish" nudges;
  never issued a verdict; "reviewer did not finish after 8 turns, accepting". 54k tokens
  for a default accept.
- Task 3: the model emitted 20+ `bash` blocks per reply; one results message was 241k
  characters and was then re-sent on every following turn. 820k input tokens, accepted.
- Tasks 6, 7, 8: 167k–237k each with 23k–29k output, accepted.
- No spec was rejected by any arbiter. Either the specs were all right (plausible given
  zero downstream failures) or the arbiter cannot tell; either way it is 1.8M tokens
  for no signal.

### Output checkers (`internal/checker`)

Tasks 3 and 7 are multi-answer. Both checkers were installed; task 3 on attempt 1
(125k writer + 183k arbiter), task 7 on attempt 3 (297k + 172k). The arbiter's two
rejections on task 7 were correct and specific: attempt 1 allowed arbitrary row order
where the statement only allows equal-score teams to swap; attempt 2 exited 0 instead
of 2 on a malformed input. This is the one place where the arbiter demonstrably caught
real bugs.

Downstream, the checkers produced 3 hacks (3-3, 3-5, 7-1) that the local judge marks
as uncertain because they rely on the synthesised checker rejecting the target's
output. There is no independent evidence that these rejections are correct; the TODO
about positive alternative answers still stands.

### Attack sessions (the model writing tests)

15 pairs reached the model; 6 produced the winning candidate (6-3, 7-1, 7-3 via
cross-gate, 9-3, 9-4, 9-5), 2 more were closed by the fuzzer or a sibling while the
session ran, 7 missed. The 7 misses and what the transcripts show:

| pair | class | what happened |
|---|---|---|
| 2-5 | complexity | Correct diagnosis (O(B) loop, B ≤ 1e9). Max input gives 661 ms CPU locally; the gate needs ≥ 975 ms (0.65 × 1500 ms threshold) to call it TL. Nothing the model can do: the input is already maximal. The judge's own history says this input *was* a successful TL hack on the real judge at the 1.5 s threshold. Feedback to the model hid the CPU number and told it to "fix the bytes". Then three turns were lost disassembling the binary, and the last two replies were cut off by `max_tokens`. |
| 3-2 | logic | 4 of 5 replies were 14k-character analyses truncated at the output cap, no tool block. One `write`, no finish. |
| 3-4 | hash_collision | Same shape: 4 of 5 replies truncated prose. |
| 6-1 | logic (greedy) | 6 of 6 replies truncated prose, 65k characters of hand-simulating the greedy, no tool call at all. |
| 7-2 | logic | Two proper sessions (9 and 3 turns, finish called, feedback round), inputs gated, checker accepted the target's tables. Ran out of token cap. |
| 7-4 | logic | 9 turns, finish, feedback, no hit; then hit the 10 min pair wall clock. |
| 7-5 | logic | 3 of 6 replies truncated prose; wrote one literal (already tried by the fuzzer, deduplicated), never finished. |
| 8-5 | logic (shortest-path edge marking) | 5 of 6 replies truncated prose, finish called on a last-turn guess. |

The dominant failure is mechanical, not conceptual. With this endpoint the model has no
separate reasoning channel, so it reasons in the visible content. Its analyses run
13–15k characters, `max_tokens` is 4096, the reply is cut mid-sentence before any tool
block, and the harness answers "your reply contained no tool block". The next reply
starts the analysis over and is cut again. Each such turn costs ~4k output tokens plus
the whole context as input, and achieves nothing. On the 7 misses, 27 of 41 turns were
of this kind. Where the model did act (7-2, 7-4, 9-x, 2-5 early turns), it used the
fenced protocol correctly and batched calls.

Second mechanical issue: the 60k per-pair token cap is below the cost of one session
(65k–85k). Every miss got exactly one strategy; "3 strategies left untried" on all
seven. The cap as set converts the strategy plan into a single shot.

Third: the feedback round is weak for TL attempts. It reports "same answer as the
reference" without the measured CPU time or the required margin, and the canned
"what to change" advice is about byte formatting regardless of the strategy.

Triage: 15 calls, every diagnosis plausible and consistent with the source
(2-5 complexity, 3-4/3-5/9-3/9-4 hash collisions, 9-5 hardcoded limit, 7-x logic).
`confidence=high` on 2-5, 3-4, 8-5, 9-3, 9-4, 9-5; of those 4 of 6 were hacked. The
triage hypothesis is not passed to the attack prompt, so the attack session re-derives
it; that is where the long prose starts.

Model habits observed across all transcripts:

- Uses its native `<｜DSML｜invoke>` markup instead of fenced blocks in the spec and
  arbiter sessions; the parser handles it, but it is a sign the protocol section is not
  being read closely.
- One reply opened with a stray `</think>`, confirming the thinking leaks into content.
- Reads back files the prompt already quotes (statement, samples, `io.hpp`) despite the
  explicit instruction not to.
- Uses `cat -A` (GNU-only) on macOS, costing a turn.
- Over-batches: 20+ bash blocks in one reply, whose combined output swamps the context.

### Submission loop and lifecycle

Export → upload → poll → HACKED → cancel sibling strategies worked on every pair. Pairs
proven by the fuzzer for one target were cross-checked against the task's other targets
for free (7-3 came from an input written while attacking 7-2). "Proven meanwhile"
cancellations saved 1–4 strategies on 6 pairs. Nothing was submitted twice.

## What to change, in order of expected payoff

1. Fix the truncation loop: raise `max_tokens` for reasoning-in-content models, and
   when a reply hits the output cap without a tool block, tell the model so and ask for
   a short reply ending in a tool block, instead of re-sending the generic hint. Compress
   the truncated prose in history so it is not re-sent in full on every later turn.
2. Cap tool results per turn in total, not just per call, and cap the number of calls per
   reply; the 241k-character result message is what made the task-3 arbiter cost 820k.
3. Make the spec arbiter optional by default or give it a hard turn/token budget with a
   forced verdict. The checker arbiter stays.
4. Give TL feedback the CPU number and the required margin; drop the byte-format advice
   when the gate accepted the input.
5. Raise `-pair-tokens` above the cost of one session, or make sessions cheaper so the
   cap buys more than one strategy.
6. Submit a best-effort fallback for pairs with no proof (2-5: the maximal input with a
   predicted judge time within noise of the threshold). On the final, where one test per
   pair is allowed, a near-miss beats nothing.
7. Run spec synthesis for the tasks in parallel; it is 19 of the 36 minutes.
8. Spread the fuzzer's 300-input budget away from the near-duplicate tiny/small/random
   profiles so `max_size` and `boundary_max` get real seeds; add a worst-case profile
   driven by the target's loop structure.

---

# Iteration log (same day, same model, same local judge)

Each iteration is a full 50-pair run with cached specs and checkers unless noted.
Token figures are the budget-counter delta for the whole run (synthesis included).

| run | hacks | tokens in / out | wall | what changed |
|---|---|---|---|---|
| baseline (above) | 42/50 | 4.29M / 0.48M | 37 min | — (specs + checkers synthesised, spec arbiter on) |
| iter1 | 43/50 | 1.25M / 0.29M | 7 min | truncation-aware loop, per-turn result caps, spec arbiter off, TL feedback with CPU numbers, parallel synthesis, triage passed to attack, fallback tier, `-pair-tokens 120k` |
| iter2 | 42/50 | 1.04M / 0.15M | 8.5 min | `max_tokens` 6144, reply-discipline prompt, flattened/escaped/array tool-block parsing, `-pair-tokens 80k` |
| iter3 | 48/50 | 1.02M / 0.15M | 13 min | calibrated TL margin by default (was a 1.4 floor), unbounded fuzzer, `max_size` draws random values, variety floor (5/5 distinct seeds on random/small/max_size), task-7 spec resynthesised for it, `-pair-tokens 250k`, 3 rounds, 5 strategies |

What moved the number:

- Task 7 (0/5 → 5/5 by the fuzzer, 0 tokens): the first spec emitted only two fixed
  tournament shapes, so 110 fuzz inputs were ~4 distinct byte strings. The stricter
  variety floor rejected it, the resynthesised spec samples a random tournament and
  derives the scores, and all five wrong solutions fell within seconds of the fuzzer's
  start. General lesson: the generator quality bounds the fuzzer, and the floor is the
  only thing that enforces it.
- 6-1, 3-4 (fuzzer): more seeds (`-fuzz-max 0`) and random payload in `max_size`.
- 8-5 (model, ML): with the truncation handling the session reaches a generator.
- 2-5: a judge-side TL at the threshold; proven only as a near-miss fallback, which the
  local judge accepts and the real judge accepted in the online stage.
- 3-2: still open. The confirmed hack is 1000 names of 2000 equal letters (quadratic
  prefix comparison, 629 ms locally, margin 1.26 against the calibrated 0.65): the
  fuzzer had no profile with maximal size and degenerate payload, and the model's
  triage called it "logic" and never reached the timeout strategy. iter4 adds a
  `max_degenerate` profile for exactly that shape.

Model-side waste after the loop fixes: wasted turns per session went from 4–6 to 0–2,
the longest reply from 65k to 21k characters, and per-pair cost for the pairs the
model handles from 65–85k to 20–40k input tokens with one strategy. The remaining
waste is the model writing 15–20k-character derivations before its tool block even when
the block is there; iter4 compacts that prose in the conversation history, keeping the
tool blocks verbatim.
