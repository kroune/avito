// Package pipeline wires the pieces together: for one (problem, broken
// solution) pair it asks the model for an artifact, samples that artifact into
// candidate inputs, pushes every candidate through the gate and stores local
// candidates for submission. Only a server HACKED marks a pair solved.
//
// Every stored candidate carries the local evidence that got it there.
package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/llm"
	"hackagent/internal/model"
	"hackagent/internal/prompts"
	"hackagent/internal/runner"
	"hackagent/internal/sched"
	"hackagent/internal/spec"
	"hackagent/internal/store"
	"hackagent/internal/verify"
)

// Options configures a pipeline run.
type Options struct {
	WorkDir  string
	Gate     *verify.Gate
	Store    *store.Store
	LLM      *llm.Client
	NoTriage bool // skip the diagnosis request (ablation)
	// Hints feeds compiler diagnostics of the target (g++ -Wall -Wextra) to
	// the triage and attack prompts. Opt-in so the effect can be measured.
	Hints bool
	// Lint adds the mechanical lints: the fixed-buffer table in the prompts,
	// a sanitizer run of the target on the samples before triage, and a
	// sanitizer run on every candidate that did not break the target, whose
	// findings go into the feedback round. Opt-in so the effect can be
	// measured.
	Lint bool
	// MaxSanitizedPerRound caps the sanitizer runs per verification round.
	MaxSanitizedPerRound int
	// PairTokens caps the model input tokens spent on one pair. Zero means
	// unlimited. Misses are what blow a quota: a pair that resists costs five
	// to ten times a pair that falls, so the cap is what makes a full pass over
	// every pair affordable before the leftovers get the remaining budget.
	PairTokens int
	MaxSeeds   int // generator samples per verification round
	// RoundBudget bounds the wall clock of one verification round's
	// sampling and gating. Small inputs gate in milliseconds, so hundreds of
	// seeds cost nothing; a 1 MiB timeout attack gates in seconds, and the
	// budget, not the seed count, is what stops it. Default 2 minutes.
	RoundBudget   time.Duration
	Rounds        int // feedback rounds per strategy
	MaxStrategies int // strategies tried per pair
	PairBudget    time.Duration
	GenTimeout    time.Duration
	// SkipProven stops a pair only after the server has accepted a hack for it.
	// Local candidates alone do not close the work.
	SkipProven bool
	// NoCrossGate switches off trying every reference-accepted candidate
	// against the task's other wrong solutions (ablation).
	NoCrossGate bool
	// Sched, when set, is acquired at model priority around every gate check
	// issued for a model-produced input, so that the fuzzer's checks never
	// delay them.
	Sched *sched.Scheduler
	// SpecFor returns the task's compiled C++ spec, or "" when none exists.
	// The standalone executable and its single spec.cpp source are seeded into
	// the attack workspace for validation and profile inspection.
	SpecFor func(t model.Task) string
	// FuzzStatus, when set, returns the fuzzer's snapshot for the attack
	// prompt of one pair; nil means no fuzzer ran.
	FuzzStatus func(t model.Task, target model.Solution) *prompts.FuzzStatus
	// Lifecycle cancels a pair worker after a server HACKED and gives the
	// remaining sessions the changing solved set.
	Lifecycle *Lifecycle
	Logf      func(format string, args ...any)
}

// gateCheck runs one gate check at model priority.
func (o *Options) gateCheck(ctx context.Context, t model.Task, target model.Solution, inputPath, strategy, workDir string) (verify.Result, error) {
	if o.Sched != nil {
		if err := o.Sched.Acquire(ctx, sched.Model); err != nil {
			return verify.Result{}, err
		}
		defer o.Sched.Release(sched.Model)
	}
	return o.Gate.Check(ctx, t, target, inputPath, strategy, workDir)
}

func (o *Options) logf(format string, args ...any) {
	if o.Logf != nil {
		o.Logf(format, args...)
	}
}

func (o *Options) defaults() {
	if o.MaxSeeds <= 0 {
		o.MaxSeeds = 40
	}
	if o.Rounds <= 0 {
		o.Rounds = 2
	}
	if o.MaxStrategies <= 0 {
		o.MaxStrategies = 3
	}
	if o.PairBudget <= 0 {
		o.PairBudget = 15 * time.Minute
	}
	if o.GenTimeout <= 0 {
		o.GenTimeout = 60 * time.Second
	}
	if o.RoundBudget <= 0 {
		o.RoundBudget = 2 * time.Minute
	}
}

// PairResult reports what happened for one pair. Found is reserved for a
// server-confirmed hack; CandidateReady means only that a new local candidate
// passed the gate and was stored for submission.
type PairResult struct {
	TaskID         int
	Target         string
	Found          bool
	CandidateReady bool
	Strategy       string
	Attempts       int
	Rounds         int
	InTokens       int
	OutTokens      int
	Hints          bool // compiler diagnostics were non-empty and shown to the model
	Lint           bool // buffer table and sanitizer evidence were enabled
	Err            error
}

// RunPair attacks one broken solution and returns the accepted candidate.
func RunPair(ctx context.Context, o *Options, t model.Task, target model.Solution) PairResult {
	// Defaults are pair-local: workers share the configuration pointer.
	options := *o
	o = &options
	o.defaults()
	res := PairResult{TaskID: t.ID, Target: target.Name}
	ctx, cancel := context.WithTimeout(ctx, o.PairBudget)
	defer cancel()

	if c, ok := o.provenMeanwhile(t, target); ok {
		res.Found, res.Strategy = true, c.Strategy
		return res
	}
	if o.Lifecycle != nil {
		ctx, cancel = o.Lifecycle.Bind(ctx, t.ID, target.Name)
		defer cancel()
	}

	// Both programs must build before a single model token is spent: a CE
	// here is an environment problem (the judge accepted both), not a hack.
	for _, sol := range []model.Solution{t.Correct, target} {
		if err := o.Gate.Runner.Prepare(ctx, sol); err != nil {
			res.Err = fmt.Errorf("%s does not build here: %w", sol.Name, err)
			o.logf("[%d-%s] %v", t.ID, shortName(t.ID, target.Name), res.Err)
			return res
		}
	}

	if o.Hints {
		if d, ok := o.Gate.Runner.(runner.Diagnoser); ok {
			diag, err := d.Diagnostics(ctx, target)
			if err != nil {
				o.logf("[%d-%s] diagnostics: %v", t.ID, shortName(t.ID, target.Name), err)
			}
			target.Diagnostics = diag
			res.Hints = len(diag) > 0
		}
	}
	if o.Lint {
		target.SanitizerOnSamples = o.sanitizeSamples(ctx, t, target)
		if target.SanitizerOnSamples != "" {
			o.logf("[%d-%s] sanitizer on samples: %s", t.ID, shortName(t.ID, target.Name), oneLineStr(target.SanitizerOnSamples, 200))
		}
		res.Lint = true
	}

	triage := o.triage(ctx, t, target)
	plan := planStrategies(t, target, triage)
	if len(plan) > o.MaxStrategies {
		plan = plan[:o.MaxStrategies]
	}
	o.logf("[%d-%s] triage: class=%s confidence=%s plan=%s hypothesis=%q",
		t.ID, shortName(t.ID, target.Name), triage.BugClass, triage.Confidence, planNames(plan), triage.Hypothesis)
	started := time.Now()
	// A miss is recorded too: the error analysis needs to know what was
	// tried, and the submission loop needs to know the attack is over before
	// it may send a near-miss fallback for the pair.
	recordMiss := func(reason string) {
		_ = o.Store.Append(model.Candidate{
			TaskID:     t.ID,
			Target:     target.Name,
			Strategy:   "none",
			Accepted:   false,
			Reject:     reason,
			BugClass:   triage.BugClass,
			Hypothesis: triage.Hypothesis,
			TokensIn:   res.InTokens,
			TokensOut:  res.OutTokens,
			Attempts:   res.Attempts,
			Strategies: len(plan),
			ElapsedMS:  time.Since(started).Milliseconds(),
			CreatedAt:  time.Now(),
		})
	}
	for i, st := range plan {
		if c, ok := o.provenMeanwhile(t, target); ok {
			o.logf("[%d-%s] proven meanwhile via %s, %d strategies left untried", t.ID, shortName(t.ID, target.Name), c.Strategy, len(plan)-i)
			res.Found, res.Strategy = true, c.Strategy
			return res
		}
		if ctx.Err() != nil {
			res.Err = ctx.Err()
			if !res.CandidateReady {
				recordMiss("pair budget exhausted: " + ctx.Err().Error())
			}
			return res
		}
		if o.PairTokens > 0 && res.InTokens >= o.PairTokens {
			o.logf("[%d-%s] token budget spent (%d >= %d), %d strategies left untried",
				t.ID, shortName(t.ID, target.Name), res.InTokens, o.PairTokens, len(plan)-i)
			break
		}
		o.logf("[%d-%s] strategy %s", t.ID, shortName(t.ID, target.Name), st.Name)
		remaining := 0
		if o.PairTokens > 0 {
			remaining = o.PairTokens - res.InTokens
			// A session's cost is quadratic in its turns (the history is
			// re-sent on every turn), so one long session can eat the whole
			// pair budget before the second strategy starts. Each strategy
			// gets its share of what is left, and the last one gets the rest.
			if left := len(plan) - i; left > 1 {
				if share := remaining * 2 / left; share < remaining {
					remaining = share
				}
			}
		}
		out := o.runStrategy(ctx, t, target, st, remaining, &triage)
		cand, ok, attempts, rounds, err := out.cand, out.found, out.attempts, out.rounds, out.err
		res.Attempts += attempts
		res.Rounds += rounds
		res.InTokens += out.usage.InputTokens
		res.OutTokens += out.usage.OutputTokens
		if err != nil && ctx.Err() == nil {
			res.Err = err
		}
		if ok {
			res.CandidateReady = true
			res.Strategy = st.Name
			cand.Strategy = st.Name
			cand.BugClass = triage.BugClass
			cand.Hypothesis = triage.Hypothesis
			cand.TokensIn = res.InTokens
			cand.TokensOut = res.OutTokens
			cand.Attempts = res.Attempts
			cand.Strategies = i + 1
			cand.ElapsedMS = time.Since(started).Milliseconds()
			cand.CreatedAt = time.Now()
			if err := o.Store.Append(cand); err != nil {
				res.Err = err
			}
			o.logf("[%d-%s] LOCAL CANDIDATE via %s: verdict=%s margin=%.2f size=%dB",
				t.ID, shortName(t.ID, target.Name), st.Name,
				cand.Evidence.TargetVerdict, cand.Evidence.Margin, cand.InputBytes)
			if o.Lifecycle == nil {
				return res
			}
			if o.Lifecycle.IsSolved(t.ID, target.Name) {
				res.Found = true
				return res
			}
			// No server verdict yet: keep producing distinct alternatives while
			// this pair still has strategy and token budget.
			continue
		}
	}
	if c, ok := o.provenMeanwhile(t, target); ok {
		res.Found, res.Strategy = true, c.Strategy
		return res
	}
	if res.CandidateReady {
		o.logf("[%d-%s] local candidates stored; waiting for a server verdict after %d attempts and %d/%d tokens",
			t.ID, shortName(t.ID, target.Name), res.Attempts, res.InTokens, res.OutTokens)
		return res
	}
	o.logf("[%d-%s] nothing proven after %d attempts, %d strategies, %d/%d tokens",
		t.ID, shortName(t.ID, target.Name), res.Attempts, len(plan), res.InTokens, res.OutTokens)
	recordMiss("no strategy produced a proven countertest")
	return res
}

type strategyOutcome struct {
	cand     model.Candidate
	found    bool
	attempts int
	rounds   int
	usage    llm.Usage
	err      error
}

func (o *Options) runStrategy(ctx context.Context, t model.Task, target model.Solution, st prompts.Strategy, tokenCap int, tr *prompts.Triage) strategyOutcome {
	cand, found, attempts, rounds, usage, err := o.runStrategyInner(ctx, t, target, st, tokenCap, tr)
	return strategyOutcome{cand: cand, found: found, attempts: attempts, rounds: rounds, usage: usage, err: err}
}

func (o *Options) runStrategyInner(ctx context.Context, t model.Task, target model.Solution, st prompts.Strategy, tokenCap int, tr *prompts.Triage) (model.Candidate, bool, int, int, llm.Usage, error) {
	dir := filepath.Join(o.WorkDir, fmt.Sprintf("%d-%s", t.ID, shortName(t.ID, target.Name)), st.Name)
	var usage llm.Usage
	ws, err := agent.NewWorkspace(dir)
	if err != nil {
		return model.Candidate{}, false, 0, 0, usage, err
	}
	if err := seedWorkspace(t, target, ws); err != nil {
		return model.Candidate{}, false, 0, 0, usage, err
	}
	if o.SpecFor != nil {
		if sp := o.SpecFor(t); sp != "" {
			if err := seedSpec(sp, ws); err != nil {
				return model.Candidate{}, false, 0, 0, usage, err
			}
		}
	}
	var fz *prompts.FuzzStatus
	if o.FuzzStatus != nil {
		fz = o.FuzzStatus(t, target)
	}
	// The harness owns the verification loop, so the scratch directory only
	// keeps artifacts the model itself wrote.
	loop := &agent.Loop{
		LLM:            o.LLM,
		Tools:          ws.Tools(),
		WorkDir:        ws.Root,
		MaxTurns:       7,
		MaxWall:        4 * time.Minute,
		MaxResultChars: 3500,
		MaxInputTokens: tokenCap,
		Log:            o.Logf,
		Hook:           agent.TranscriptHook(filepath.Join(dir, "transcript.jsonl")),
		Status: func() string {
			if o.Lifecycle == nil {
				return ""
			}
			return o.Lifecycle.Status(t.ID, target.Name)
		},
	}
	sess := agent.NewSession(loop, prompts.System(), prompts.AttackFull(t, target, st, fz, tr))

	ev, err := sess.Step(ctx)
	usage.InputTokens += ev.Usage.InputTokens
	usage.OutputTokens += ev.Usage.OutputTokens
	rounds := 0
	attempts := 0
	for {
		rounds++
		reports, cand, found := o.verifyRound(ctx, t, target, st, ws, ev)
		attempts += len(reports)
		if found {
			if err != nil {
				return model.Candidate{}, false, attempts, rounds, usage, err
			}
			if ctx.Err() != nil {
				return model.Candidate{}, false, attempts, rounds, usage, ctx.Err()
			}
			return cand, true, attempts, rounds, usage, nil
		}
		if err != nil || ctx.Err() != nil {
			return model.Candidate{}, false, attempts, rounds, usage, err
		}
		if rounds >= o.Rounds {
			break
		}
		if tokenCap > 0 && usage.InputTokens >= tokenCap {
			o.logf("[%d-%s] %s: no feedback round, token cap reached (%d)", t.ID, shortName(t.ID, target.Name), st.Name, usage.InputTokens)
			break
		}
		notes := ev.Notes
		if ev.Err != "" {
			notes = "previous attempt ended with: " + ev.Err
		}
		ev, err = sess.Continue(ctx, prompts.Feedback(rounds, reports, notes))
		usage.InputTokens += ev.Usage.InputTokens
		usage.OutputTokens += ev.Usage.OutputTokens
	}
	return model.Candidate{}, false, attempts, rounds, usage, err
}

// verifyRound runs the artifact produced by one model session and returns a
// report per candidate input. The first accepted candidate wins.
func (o *Options) verifyRound(ctx context.Context, t model.Task, target model.Solution, st prompts.Strategy, ws *agent.Workspace, ev agent.Event) ([]prompts.AttemptReport, model.Candidate, bool) {
	artifact := strings.TrimSpace(ev.Artifact)
	if artifact == "" {
		// The session ended without finish. Whatever the model left behind is
		// still worth a look: a half-finished generator often already hits.
		artifact = harvestArtifact(ws.Root, st.Kind)
		if artifact == "" {
			artifact = defaultArtifact(st.Kind)
		}
	}
	path, err := ws.Resolve(artifact)
	if err != nil {
		return []prompts.AttemptReport{{Artifact: artifact, Strategy: st.Name, Rejected: "artifact path: " + err.Error()}}, model.Candidate{}, false
	}
	if _, err := os.Stat(path); err != nil {
		return []prompts.AttemptReport{{Artifact: artifact, Strategy: st.Name, Rejected: "artifact is missing: " + err.Error()}}, model.Candidate{}, false
	}

	// The declared kind is a hint, not a fact: the model is free to answer a
	// generator strategy with a literal case, and that answer is often the better
	// one. The file extension decides, and a Python file that produces nothing
	// falls back to being used as a case.
	kind := "literal"
	next := func(i int) (string, string, bool) { // one literal case
		if i > 0 {
			return "", "", false
		}
		return path, "", true
	}
	if strings.HasSuffix(artifact, ".py") {
		kind = "generator"
		// Python is always a generator. A generator that produces nothing is a
		// failed attempt, never a literal case: its source would be fed to the
		// reference as input, and a lenient reader turns that into a false hack.
		next = o.generatorSampler(ctx, t, ws, path)
	}
	deadline := time.Now().Add(o.RoundBudget)

	var reports []prompts.AttemptReport
	sanitized := 0
	produced, dup := 0, 0
	lastGenErr := ""
	for i := 0; i < o.MaxSeeds; i++ {
		if ctx.Err() != nil || time.Now().After(deadline) {
			break
		}
		in, genErr, ok := next(i)
		if genErr != "" {
			lastGenErr = genErr
		}
		if !ok {
			break
		}
		if in == "" {
			continue
		}
		produced++
		raw, err := os.ReadFile(in)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(raw)
		sha := hex.EncodeToString(sum[:12])
		if !o.Store.MarkSeen(t.ID, target.Name, sha) {
			dup++
			continue
		}

		ver, err := o.gateCheck(ctx, t, target, in, st.Name, ws.Root)
		if err != nil {
			reports = append(reports, prompts.AttemptReport{Artifact: fmt.Sprintf("%s#%d", filepath.Base(in), i), Strategy: st.Name, Rejected: "gate error: " + err.Error()})
			continue
		}
		ver.Candidate.Artifact = kind
		// The input exists now and the reference has already run on it; every
		// other wrong solution of the task gets the same bytes for free. The
		// winning input is persisted first because the cross pass reuses the
		// scratch path.
		if ver.Accepted {
			ver.Candidate = o.persistInput(t, target, ver.Candidate)
		} else if ver.Fallback {
			o.storeFallback(t, target, st.Name, ver.Candidate)
		}
		if !o.NoCrossGate && ver.Candidate.Evidence.RefVerdict == model.VerdictOK {
			o.crossGate(ctx, t, target, st, in, ws.Root)
		}
		rep := prompts.AttemptReport{
			Artifact:      fmt.Sprintf("%s#%d", filepath.Base(in), i),
			Strategy:      st.Name,
			InputBytes:    ver.Candidate.InputBytes,
			RefVerdict:    ver.Candidate.Evidence.RefVerdict,
			TargetVerdict: ver.Candidate.Evidence.TargetVerdict,
			CPUMs:         ver.Candidate.Evidence.TargetCPUMs,
			TLMS:          tlmsOf(t),
			TLNeedMS:      int64(math.Ceil(o.Gate.RequiredMargin(target.Lang) * float64(tlmsOf(t)))),
			StdoutDiff:    ver.Candidate.Notes,
		}
		// A refusal before the target was judged (bytes, statement, reference)
		// is a rejected input; a target that survived a valid input is an
		// outcome. The model's next move differs completely between the two.
		if !ver.Accepted {
			if ver.Kind == verify.RejectTarget {
				rep.Outcome = ver.Reason
			} else {
				rep.Rejected = ver.Reason
			}
		}
		if ver.Accepted {
			cand := ver.Candidate
			cand.Strategy = st.Name
			cand.Accepted = true
			reports = append(reports, rep)
			return reports, cand, true
		}
		if o.Lint && sanitized < o.maxSanitized() && rep.RefVerdict == model.VerdictOK && rep.TargetVerdict == model.VerdictOK {
			if sz, ok := o.Gate.Runner.(runner.Sanitizer); ok {
				sanitized++
				wall := time.Duration(tlmsOf(t)) * time.Millisecond * 6
				if report, err := sz.Sanitize(ctx, target, ver.Candidate.InputPath, wall); err == nil && report != "" {
					rep.Sanitizer = report
					o.logf("[%d-%s] sanitizer on %s: %s", t.ID, shortName(t.ID, target.Name), rep.Artifact, oneLineStr(report, 200))
				}
			}
		}
		o.logf("[%d-%s] attempt %s: ref=%s target=%s cpu=%dms accepted=%v reject=%q outcome=%q",
			t.ID, shortName(t.ID, target.Name), rep.Artifact, rep.RefVerdict, rep.TargetVerdict, rep.CPUMs, false, rep.Rejected, rep.Outcome)
		reports = append(reports, rep)
	}
	if produced == 0 {
		report := prompts.AttemptReport{Artifact: artifact, Strategy: st.Name}
		if lastGenErr != "" {
			report.Rejected = "generator produced nothing: " + lastGenErr
		} else {
			report.Rejected = "generator produced no output"
		}
		return []prompts.AttemptReport{report}, model.Candidate{}, false
	}
	if dup > 0 && len(reports) == 0 {
		return []prompts.AttemptReport{{Artifact: artifact, Strategy: st.Name,
			Rejected: fmt.Sprintf("every one of %d generated inputs had already been tried on this target; the generator ignores its seed or repeats a tiny space", produced)}}, model.Candidate{}, false
	}
	if kind == "generator" && produced >= 3 && len(reports) == 1 {
		// One distinct input out of many seeds: the "generator" is a literal
		// in disguise, and the model must be told, or the next round will
		// again print one case and declare it final.
		reports[0].Outcome = strings.TrimSpace(reports[0].Outcome + fmt.Sprintf(" (the generator printed the same input for all %d seeds; read sys.argv[1] and vary the input with it, or hand in a literal case instead)", produced))
	}
	return compactReports(reports, dup), model.Candidate{}, false
}

// compactReports keeps the feedback readable when a round sampled hundreds
// of seeds: the first few reports in full, then one summary line. Every
// report still counts as an attempt for the token/attempt statistics.
func compactReports(reports []prompts.AttemptReport, dup int) []prompts.AttemptReport {
	const keep = 6
	if len(reports) <= keep {
		return reports
	}
	same, differ, refBad, slowest := 0, 0, 0, int64(0)
	for _, r := range reports[keep:] {
		switch {
		case r.RefVerdict != model.VerdictOK:
			refBad++
		case strings.Contains(r.Outcome, "same answer"):
			same++
		default:
			differ++
		}
		if r.CPUMs > slowest {
			slowest = r.CPUMs
		}
	}
	summary := prompts.AttemptReport{
		Artifact: fmt.Sprintf("%d more seeds", len(reports)-keep), Strategy: reports[0].Strategy,
		RefVerdict: model.VerdictOK, TargetVerdict: model.VerdictOK, CPUMs: slowest, TLMS: reports[0].TLMS, TLNeedMS: reports[0].TLNeedMS,
		Outcome: fmt.Sprintf("%d same answer as the reference, %d differ without proof, %d reference failures, %d duplicates of earlier inputs; slowest target run %d ms", same, differ, refBad, dup, slowest),
	}
	return append(reports[:keep:keep], summary)
}

func (o *Options) maxSanitized() int {
	if o.MaxSanitizedPerRound > 0 {
		return o.MaxSanitizedPerRound
	}
	return 6
}

// persistInput keeps a stable copy of a winning input under the store.
func (o *Options) persistInput(t model.Task, target model.Solution, cand model.Candidate) model.Candidate {
	return o.Store.KeepInput(t.ID, target.Name, cand)
}

// storeFallback records a near-miss timeout as a non-accepted candidate. It
// is submitted only when the pair ends with nothing proven.
func (o *Options) storeFallback(t model.Task, target model.Solution, strategy string, cand model.Candidate) {
	cand = o.persistInput(t, target, cand)
	cand.Strategy = strategy
	cand.Accepted = false
	cand.Fallback = true
	cand.Reject = "fallback: " + cand.Notes
	cand.CreatedAt = time.Now()
	kept, err := o.Store.KeepFallback(cand)
	if err != nil {
		o.logf("[%d-%s] fallback store: %v", t.ID, shortName(t.ID, target.Name), err)
		return
	}
	if kept {
		o.logf("[%d-%s] FALLBACK kept via %s: %s", t.ID, shortName(t.ID, target.Name), strategy, cand.Notes)
	}
}

// provenMeanwhile reports a server HACKED observed by the lifecycle watcher.
func (o *Options) provenMeanwhile(t model.Task, target model.Solution) (model.Candidate, bool) {
	if !o.SkipProven {
		return model.Candidate{}, false
	}
	if o.Lifecycle != nil && o.Lifecycle.IsSolved(t.ID, target.Name) {
		return model.Candidate{TaskID: t.ID, Target: target.Name, Strategy: "server_hacked", Accepted: true}, true
	}
	return model.Candidate{}, false
}

// crossGate runs one reference-accepted input against every other wrong
// solution of the task that has no server HACKED and stores local candidates.
// One input hacked three of the five task-3 solutions on the judge; the model
// never has to be asked for an input it has already produced.
func (o *Options) crossGate(ctx context.Context, t model.Task, origin model.Solution, st prompts.Strategy, inputPath, workDir string) {
	raw, err := os.ReadFile(inputPath)
	if err != nil {
		return
	}
	sum := sha256.Sum256(raw)
	sha := hex.EncodeToString(sum[:12])
	for _, other := range t.Wrong {
		if other.Name == origin.Name || ctx.Err() != nil {
			continue
		}
		if _, proven := o.provenMeanwhile(t, other); proven {
			continue
		}
		if !o.Store.MarkSeen(t.ID, other.Name, sha) {
			continue
		}
		if err := o.Gate.Runner.Prepare(ctx, other); err != nil {
			continue
		}
		ver, err := o.gateCheck(ctx, t, other, inputPath, "cross:"+st.Name, workDir)
		if err != nil || !ver.Accepted {
			continue
		}
		cand := o.persistInput(t, other, ver.Candidate)
		cand.Strategy = "cross:" + st.Name
		cand.Artifact = "cross"
		cand.Accepted = true
		cand.Hypothesis = "input produced while attacking " + origin.Name
		cand.CreatedAt = time.Now()
		if err := o.Store.Append(cand); err != nil {
			o.logf("[%d-%s] cross-gate store: %v", t.ID, shortName(t.ID, other.Name), err)
			continue
		}
		o.logf("[%d-%s] LOCAL CANDIDATE by cross-gate from %s via %s: verdict=%s margin=%.2f size=%dB",
			t.ID, shortName(t.ID, other.Name), origin.Name, st.Name,
			cand.Evidence.TargetVerdict, cand.Evidence.Margin, cand.InputBytes)
	}
}

// sanitizeSamples runs the target under ASan/UBSan on every published sample
// and joins the findings. Samples are tiny, so this costs a build and a few
// milliseconds, and a finding here is the cheapest possible diagnosis.
func (o *Options) sanitizeSamples(ctx context.Context, t model.Task, target model.Solution) string {
	sz, ok := o.Gate.Runner.(runner.Sanitizer)
	if !ok || target.Lang != "cpp" {
		return ""
	}
	dir, err := os.MkdirTemp("", "san-samples-")
	if err != nil {
		return ""
	}
	defer os.RemoveAll(dir)
	var b strings.Builder
	for i, sm := range t.Samples {
		p := filepath.Join(dir, fmt.Sprintf("%d.in", i+1))
		if err := os.WriteFile(p, []byte(strings.TrimRight(sm.Input, "\n")+"\n"), 0o644); err != nil {
			continue
		}
		report, err := sz.Sanitize(ctx, target, p, 20*time.Second)
		if err != nil {
			o.logf("[%d-%s] sanitizer build failed: %v", t.ID, shortName(t.ID, target.Name), err)
			return ""
		}
		if report != "" {
			fmt.Fprintf(&b, "sample %d:\n%s", i+1, report)
		}
	}
	return b.String()
}

func oneLineStr(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// seedWorkspace puts the material the model would otherwise waste turns on into
// the scratch directory: the author's solution, the target, the published samples
// and the statement. The model may still write its own helpers, but it no longer
// has to reconstruct a reference to compare against.
func seedWorkspace(t model.Task, target model.Solution, ws *agent.Workspace) error {
	if err := removeLegacySpecFiles(ws.Root); err != nil {
		return err
	}
	ext := func(lang string) string {
		if lang == "cpp" {
			return ".cpp"
		}
		return ".py"
	}
	files := map[string]string{
		"correct" + ext(t.Correct.Lang): t.Correct.Source,
		"target" + ext(target.Lang):     target.Source,
		"statement.md":                  t.Statement,
	}
	for i, sm := range t.Samples {
		files[fmt.Sprintf("samples/%d.in", i+1)] = sm.Input + "\n"
		files[fmt.Sprintf("samples/%d.out", i+1)] = sm.Output + "\n"
	}
	// Uniform launchers: the model runs ./correct.sh and ./target.sh and never
	// has to know or guess how a C++ file is compiled.
	files["correct.sh"] = runner.Launcher("correct", t.Correct.Lang)
	files["target.sh"] = runner.Launcher("target", target.Lang)
	for name, body := range files {
		path, err := ws.Resolve(name)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(name, ".sh") {
			mode = 0o755
		}
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
			return err
		}
	}
	return nil
}

// seedSpec copies the standalone spec executable and its one C++ source. The
// attack model can run ./spec validate case.in or ./spec gen SEED PROFILE;
// there is no Python format library to import or reimplement.
func seedSpec(specPath string, ws *agent.Workspace) error {
	if err := removeLegacySpecFiles(ws.Root); err != nil {
		return err
	}
	sourcePath := spec.SourceForBinary(specPath)
	if sourcePath == "" {
		return fmt.Errorf("not a compiled task spec path: %s", specPath)
	}
	binary, err := os.ReadFile(specPath)
	if err != nil {
		return err
	}
	source, err := os.ReadFile(sourcePath)
	if err != nil {
		return err
	}
	for name, item := range map[string]struct {
		body []byte
		mode os.FileMode
	}{"spec": {binary, 0o755}, "spec.cpp": {source, 0o644}} {
		path, err := ws.Resolve(name)
		if err != nil {
			return err
		}
		if err := os.WriteFile(path, item.body, item.mode); err != nil {
			return err
		}
	}
	return nil
}

func removeLegacySpecFiles(root string) error {
	for _, name := range []string{"spec.py", "speclib.py"} {
		if err := os.Remove(filepath.Join(root, name)); err != nil && !os.IsNotExist(err) {
			return fmt.Errorf("remove legacy Python spec %s: %w", name, err)
		}
	}
	return nil
}

// generatorSampler runs a generator lazily, one seed per call, so the round
// can stop on the first hit or when its wall budget ends instead of producing
// every input up front. It returns the input path, a generator error for the
// seed (the first seed failing means a broken generator and ends the
// sampling), and whether sampling may continue.
func (o *Options) generatorSampler(ctx context.Context, t model.Task, ws *agent.Workspace, genPath string) func(int) (string, string, bool) {
	outDir := filepath.Join(ws.Root, "cases")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return func(int) (string, string, bool) { return "", err.Error(), false }
	}
	return func(seed int) (string, string, bool) {
		if ctx.Err() != nil {
			return "", "", false
		}
		out := filepath.Join(outDir, fmt.Sprintf("case-%03d.in", seed))
		f, err := os.Create(out)
		if err != nil {
			return "", err.Error(), false
		}
		cctx, cancel := context.WithTimeout(ctx, o.GenTimeout)
		cmd := exec.CommandContext(cctx, runner.PythonPath(), runner.PythonArgs(genPath, fmt.Sprintf("%d", seed))...)
		agent.IsolateProcess(cmd)
		cmd.Dir = ws.Root
		cmd.Env = append(os.Environ(), runner.PythonEnv()...)
		var stderr bytes.Buffer
		cmd.Stdout = f
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		cancel()
		f.Close()
		if runErr != nil {
			msg := strings.TrimSpace(stderr.String())
			if len(msg) > 200 {
				msg = msg[:200]
			}
			_ = os.Remove(out)
			// A generator that fails on the first seed is broken; failing on a
			// later one is normal for edge-case families.
			return "", msg, seed > 0
		}
		st, err := os.Stat(out)
		if err != nil || st.Size() == 0 {
			_ = os.Remove(out)
			return "", "", true
		}
		if t.Limits.MaxInputB > 0 && st.Size() > int64(t.Limits.MaxInputB) {
			_ = os.Remove(out)
			return "", fmt.Sprintf("generated %d bytes, above the statement limit", st.Size()), true
		}
		return out, "", true
	}
}

// harvestArtifact picks the most plausible artifact left in a workspace whose
// session did not call finish: the newest generator-looking Python file, else
// the newest small input-looking file. Seeded material is never picked.
func harvestArtifact(root string, kind prompts.ArtifactKind) string {
	entries, err := os.ReadDir(root)
	if err != nil {
		return ""
	}
	seeded := map[string]bool{
		"correct.py": true, "correct.cpp": true, "correct.sh": true, "correct.bin": true,
		"target.py": true, "target.cpp": true, "target.sh": true, "target.bin": true,
		"statement.md": true, "transcript.jsonl": true,
		"spec": true, "spec.cpp": true,
		// Permanently exclude legacy executable Python format descriptions,
		// including files left by a pre-migration workspace.
		"spec.py": true, "speclib.py": true,
	}
	var bestGen, bestCase string
	var genTime, caseTime time.Time
	for _, e := range entries {
		if e.IsDir() || seeded[e.Name()] {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		name := e.Name()
		switch {
		case strings.HasSuffix(name, ".py"):
			if info.ModTime().After(genTime) {
				bestGen, genTime = name, info.ModTime()
			}
		case strings.HasSuffix(name, ".in") || strings.HasSuffix(name, ".txt"):
			if info.Size() > 0 && info.ModTime().After(caseTime) {
				bestCase, caseTime = name, info.ModTime()
			}
		}
	}
	if kind == prompts.ArtifactCase && bestCase != "" {
		return bestCase
	}
	if bestGen != "" {
		return bestGen
	}
	return bestCase
}

func defaultArtifact(kind prompts.ArtifactKind) string {
	if kind == prompts.ArtifactCase {
		return "case.in"
	}
	return "gen.py"
}

func tlmsOf(t model.Task) int {
	if t.Limits.TLMS > 0 {
		return t.Limits.TLMS
	}
	return t.Limits.TimeMS
}

func shortName(taskID int, name string) string {
	prefix := fmt.Sprintf("%d-", taskID)
	if strings.HasPrefix(name, prefix) {
		return strings.TrimPrefix(name, prefix)
	}
	return name
}

// triage asks the model once what is wrong with the target. A failed or
// malformed answer degrades to the static plan, never to an error.
func (o *Options) triage(ctx context.Context, t model.Task, target model.Solution) prompts.Triage {
	if o.LLM == nil || o.NoTriage {
		return prompts.Triage{BugClass: "unknown"}
	}
	parts := prompts.TriagePrompt(t, target)
	resp, err := o.LLM.Complete(ctx, []llm.Message{
		{Role: "system", Content: parts[0]},
		{Role: "user", Content: parts[1]},
	})
	if err != nil {
		o.logf("[%d-%s] triage failed: %v", t.ID, shortName(t.ID, target.Name), err)
		return prompts.Triage{BugClass: "unknown"}
	}
	tr, ok := parseTriage(resp.Content)
	if !ok {
		return prompts.Triage{BugClass: "unknown", Hypothesis: strings.TrimSpace(truncateStr(resp.Content, 200))}
	}
	return tr
}

func parseTriage(s string) (prompts.Triage, bool) {
	i := strings.Index(s, "{")
	j := strings.LastIndex(s, "}")
	if i < 0 || j <= i {
		return prompts.Triage{}, false
	}
	var tr prompts.Triage
	if err := json.Unmarshal([]byte(s[i:j+1]), &tr); err != nil {
		return prompts.Triage{}, false
	}
	known := map[string]bool{}
	for _, c := range prompts.BugClasses {
		known[c] = true
	}
	if !known[tr.BugClass] {
		tr.BugClass = "unknown"
	}
	var clean []string
	for _, n := range tr.Strategies {
		if _, ok := prompts.Lookup(n); ok {
			clean = append(clean, n)
		}
	}
	tr.Strategies = clean
	return tr, true
}

func planNames(plan []prompts.Strategy) string {
	names := make([]string, 0, len(plan))
	for _, s := range plan {
		names = append(names, s.Name)
	}
	return strings.Join(names, ">")
}

func truncateStr(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// planStrategies orders the attacks for one target. The triage order comes
// first when it exists; the static tail guarantees that a wrong diagnosis still
// leaves the cheap, broad strategies in the plan.
func planStrategies(t model.Task, target model.Solution, triage prompts.Triage) []prompts.Strategy {
	var names []string
	names = append(names, triage.Strategies...)
	switch triage.BugClass {
	case "complexity":
		names = append(names, "gen_tl_worstcase")
	case "boundary", "missing_case", "hardcoded_limit":
		names = append(names, "gen_boundary", "gen_exhaustive_small")
	case "overflow", "hash_collision", "environment":
		names = append(names, "gen_extremes")
	case "precision", "io_format", "uninitialized":
		names = append(names, "case_handcrafted")
	}
	names = append(names, "gen_families", "gen_boundary")
	// A timeout attack is cheap to try and decisive when it lands, but it only
	// makes sense when there is a loop whose bound comes from the input.
	if hasLoops(target.Source) {
		names = append(names, "gen_tl_worstcase")
	}
	names = append(names, "gen_extremes", "case_handcrafted", "gen_exhaustive_small")
	seen := map[string]bool{}
	var out []prompts.Strategy
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		if s, ok := prompts.Lookup(n); ok {
			out = append(out, s)
		}
	}
	return out
}

// hasLoops is a cheap syntactic hint, not a judgement: any explicit loop in a
// short olympiad solution is usually bounded by a value read from the input, so a
// large input may cost more than the judge allows.
func hasLoops(src string) bool {
	loops := 0
	for _, ln := range strings.Split(src, "\n") {
		t := strings.TrimSpace(ln)
		if strings.HasPrefix(t, "for ") || strings.HasPrefix(t, "while ") ||
			strings.Contains(t, "for (") || strings.Contains(t, "while (") {
			loops++
		}
	}
	return loops >= 1
}
