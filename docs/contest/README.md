# HSE FCS × Avito Hack Contest — product context

Source snapshot: 2026-11-21. This is the primary handoff for designing and implementing the product. Facts from the organizers are separated from recommendations and unknowns so that future implementation does not accidentally treat guesses as official requirements.

## Official sources

- [Task description and judging criteria](https://cs.hse.ru/olymp/hackcontest/aboutcontest)
- [Event overview and schedule](https://cs.hse.ru/olymp/hackcontest/)
- [Registration page](https://cs.hse.ru/olymp/hackcontest/registration)
- [Russian transcription of the relevant official pages](./official-pages.ru.md)

The official pages are in Russian. The event is called **Хак-контест ФКН х Авито**.

## Product goal

Build an AI agent that automatically finds countertests for incorrect solutions to algorithmic programming problems.

For each input pair consisting of:

1. a programming/algorithm problem statement; and
2. source code for an incorrect solution,

the system must produce **one final countertest** for that pair. A countertest is valid input data on which the incorrect solution:

- returns a wrong answer;
- terminates with an error; or
- exceeds its time limit.

This is analogous to a successful hack on Codeforces, performed automatically by the agent.

A countertest is accepted by the automatic judge only when all of the following hold:

- it satisfies the problem constraints;
- the judge's reference solution handles it correctly; and
- the supplied incorrect solution fails on it in one of the ways listed above.

Generating countertests for competition submissions must be automatic. Manual construction of the final submitted tests is not the intended workflow.

## Competition format and quantities

| Stage | Problems | Incorrect solutions per problem | Expected pair count |
|---|---:|---:|---:|
| Online | 10 problems from olympiads and educational courses | 5 | 50 |
| Onsite final | 5 new problems | 5 | 25 |

The pair counts above are arithmetic derived from the published quantities, not a separately published scoring formula.

Important format details:

- Different incorrect solutions to the same problem contain different errors. A solution that works for one pair cannot be assumed to work for another pair sharing the same statement.
- Final-stage problems do not overlap with online-stage problems. The system must generalize to unseen statements and bugs rather than rely on problem-specific hardcoding.
- Teams contain 2–5 bachelor's or master's students.
- Up to 20 teams are invited to the final based on the online leaderboard.
- The online metric determines finalist selection.
- A finalist's overall result is split equally between the onsite automatic result and expert assessment.

## Model and tooling constraints

Confirmed by the official task description:

- In competition runs, every team uses the **same open model provided by HSE FCS**.
- The main engineering challenge is the system around that model, not training a new model.
- Training a custom model is not required, and prior machine-learning experience is not necessary.
- Teams may choose their development tools and local testing methods.
- The description explicitly anticipates stress testing, exhaustive search, code analysis, worst-case construction, and combinations of strategies.

The model name and exact runtime/tooling rules were not present on the pages inspected. Do not assume that external models, external APIs, network access, or arbitrary runtime dependencies are allowed during judged runs.

## Scoring

### Final score

| Criterion | Weight | What it measures |
|---|---:|---|
| Onsite automatic metric | 50% | Automatic result, normalized relative to the best team |
| System architecture | 20% | Countertest strategies, self-checking, and tool selection |
| Experiments and error analysis | 20% | Contribution of individual techniques, baseline comparison, and limitations |
| Defense | 10% | Clarity and answers to questions |

For the automatic portion, the team with the best nonzero metric receives the maximum automatic score. Other teams receive a score proportional to their result. If no team finds any countertest, all teams receive zero for this portion.

The pages do not specify the exact per-pair metric aggregation, tie-breaking rules, or how the 0–3 rubric levels map numerically into the 20-point criterion weights.

### Architecture and experiment rubric

Both architecture and experiments/error analysis are graded on a 0–3 scale:

| Level | Architecture | Experiments and error analysis |
|---:|---|---|
| 0 | One model request with no additional mechanisms | No measurements |
| 1 | Self-checking exists: validator and naive solution | Final result shown without baseline comparison |
| 2 | Stress testing or exhaustive search implemented | Individual techniques shown and their contribution measured |
| 3 | Several strategies combined with justified selection between them, including targeted attacks | Classes of missed errors analyzed and reasons explained |

A single model prompt is therefore only a baseline, not a competitive final architecture. The defense must explain which engineering decisions improved the metric, how hypotheses were tested, and which limitations remain.

## Event schedule

The published event dates are **27–29 November 2026**.

- **27 November, onsite**, Pokrovsky Boulevard 11, Building 5, Entrance 3, room R201:
  - 18:30–19:30 — welcome coffee;
  - 19:30–20:30 — opening, task announcement, open Avito lecture;
  - 20:30–21:00 — free time and networking.
- **28 November, online**: mentor sessions of 5–10 minutes with each team and event-chat support throughout the day.
- **29 November, onsite**, same venue:
  - 11:00–11:30 — welcome coffee and finalist registration;
  - 11:30–14:00 — finish projects and prepare presentations;
  - 14:00–18:00 — lunch, Avito interactive zone and expert lecture, relaxation area, jury review;
  - 18:00–19:30 — project defenses and scoring;
  - 19:30–20:00 — results and awards;
  - 20:00–20:30 — closing, group photo, and networking.

The overview also says the case can become coursework or a research project, describes the data as public, and mentions merchandise/prizes from HSE FCS, the Hackers Club, and Avito. No public dataset URL was exposed in the inspected content.

## Engineering implications

The following are **recommendations derived from the requirements**, not additional official rules.

### 1. Build a verified generation pipeline, not a prompt wrapper

A strong pipeline should:

1. Parse the statement, input format, constraints, and suspicious solution.
2. Form hypotheses about the bug and select an appropriate attack.
3. Generate candidate tests using more than one strategy.
4. Validate every candidate against the statement's input grammar and constraints.
5. Check candidates with a trusted oracle/naive solution where one can be constructed.
6. Execute the incorrect solution in a controlled runner and classify wrong answer, runtime error, or timeout.
7. Return exactly one validated final test, with a deterministic fallback/retry path when candidates fail verification.

The judge has a reference solution, but the public description does **not** say that this reference is provided to the agent. Likewise, the rubric's validator and naive solution should not be assumed to be supplied inputs; the agent may need to construct them.

### 2. Implement complementary strategies and justified routing

To target rubric level 3, combine techniques such as:

- **Targeted attacks:** infer boundary, overflow, indexing, initialization, greedy, graph, precision, and algorithmic edge cases from the code and statement.
- **Small-domain exhaustive search:** enumerate bounded inputs where a simple oracle can establish correctness.
- **Randomized stress testing:** generate valid randomized and structured cases, compare against an oracle, and minimize failing candidates when useful.
- **Worst-case construction:** target pathological complexity and timeout behavior based on the solution's asymptotics.
- **Adaptive selection:** choose strategies using statement properties, code features, earlier failures, and resource budgets; record why a route was selected.

Do not add strategies merely for a checklist. Measure which ones find unique successful hacks and use those measurements to justify the router.

### 3. Treat self-checking as a correctness gate

Invalid input or an incorrect oracle can waste the only final submission for a pair. Keep generation, validation, execution, and final selection separate. Timeouts need explicit, configurable limits, and crashes/timeouts should be distinguished from wrong output in logs.

A locally synthesized oracle is evidence, not proof of correctness. Log disagreements and uncertain parsing/validation cases rather than silently submitting an unverified candidate.

### 4. Make experiments a first-class output

Preserve a reproducible evaluation harness and per-pair records. Useful fields include:

- problem and incorrect-solution identifiers;
- strategies attempted and selected;
- candidate validity, oracle agreement, and observed failure class;
- whether the final countertest succeeded;
- elapsed time, model usage, and execution-resource usage where available;
- failure reason when no hack was found.

Run at least:

- a simple one-request model baseline;
- the complete system on identical pairs and budgets;
- ablations removing each major strategy, self-checking, and routing;
- analysis by bug/failure class, including missed classes and why the system misses them.

Keep the online leaderboard metric separate from local proxy metrics. Local success should use the same acceptance semantics as the published judge whenever possible.

### 5. Optimize for unseen problems and reproducibility

Avoid hardcoding tests or answers for online problems. Keep strategy parameters, prompts, seeds, model configuration, and judge limits versioned and configurable. The final uses new problems, and half of the final result depends on engineering evaluation rather than automatic hacks alone.

Prepare the defense alongside the implementation: architecture diagram, strategy-selection rationale, baseline/ablation results, limitations, and concrete examples of successful and missed hacks.

## Information still required before implementation is integrated with the judge

These details were **not found on the official pages inspected** and must be obtained from the task announcement, starter kit, rules, organizers, or Q&A:

- exact request/response schemas, input encoding, output serialization, and submission API;
- supported solution languages, compilers/interpreters, and build commands;
- whether a validator, checker, naive/reference solution, samples, or public tests are supplied to the agent;
- whether generated tests may contain multiple test cases and how multi-test input is represented;
- model identity/version, endpoint or SDK, context limit, inference parameters, quotas, and whether fine-tuning or local inference is permitted;
- per-pair and total time budgets, attempt limits, CPU/RAM/GPU/disk limits, and timeout thresholds;
- sandbox rules, available binaries/libraries, filesystem access, and network access;
- policy on external APIs/models and human intervention during judged runs;
- exact automatic metric aggregation and tie-breaking;
- repository/package/presentation deliverables and defense duration;
- public dataset/starter-repository links and sample judged requests;
- registration deadlines and any additional Q&A not exposed in the extracted page content.

Until these are answered, keep adapters and limits configurable. Do not invent a fixed API contract or select infrastructure that depends on unavailable network services.

## Proposed implementation acceptance checklist

This is a local product checklist, not an official one:

- [ ] End-to-end processing of a statement + incorrect solution returns one serialized countertest without manual test construction.
- [ ] Candidate input is checked for syntax and constraints before submission.
- [ ] Wrong answer, runtime error, and timeout paths are exercised end to end.
- [ ] Exhaustive/stress testing and targeted attacks are implemented with justified strategy selection.
- [ ] The simple model baseline and all major ablations are reproducible under matched budgets.
- [ ] Results and missed-error classes are analyzed rather than only reporting an aggregate score.
- [ ] Unseen-problem evaluation demonstrates that no online-answer hardcoding is required.
- [ ] Final artifacts include reproducible configuration, architecture rationale, experiment results, limitations, and defense material.
- [ ] Every judge-integration unknown above is resolved from official material before the corresponding adapter is finalized.
