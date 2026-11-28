// Package pipeline wires the pieces together: for one (problem, broken
// solution) pair it asks the model for an artifact, samples that artifact into
// candidate inputs, pushes every candidate through the gate and keeps whatever
// is proven.
//
// Two properties matter and are enforced here rather than by convention:
// the model is called a constant number of times per pair, and every candidate
// that reaches the store carries the proof that got it there.
package pipeline

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/llm"
	"hackagent/internal/model"
	"hackagent/internal/prompts"
	"hackagent/internal/store"
	"hackagent/internal/verify"
)

// Options configures a pipeline run.
type Options struct {
	WorkDir       string
	Gate          *verify.Gate
	Store         *store.Store
	LLM           *llm.Client
	MaxSeeds      int // generator samples per verification round
	Rounds        int // feedback rounds per strategy
	MaxStrategies int // strategies tried per pair
	PairBudget    time.Duration
	GenTimeout    time.Duration
	Logf          func(format string, args ...any)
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
}

// PairResult reports what happened for one pair.
type PairResult struct {
	TaskID   int
	Target   string
	Found    bool
	Strategy string
	Attempts int
	Rounds   int
	Err      error
}

// RunPair attacks one broken solution and returns the accepted candidate.
func RunPair(ctx context.Context, o *Options, t model.Task, target model.Solution) PairResult {
	o.defaults()
	res := PairResult{TaskID: t.ID, Target: target.Name}
	ctx, cancel := context.WithTimeout(ctx, o.PairBudget)
	defer cancel()

	plan := planStrategies(t, target)
	if len(plan) > o.MaxStrategies {
		plan = plan[:o.MaxStrategies]
	}
	for _, st := range plan {
		if ctx.Err() != nil {
			res.Err = ctx.Err()
			return res
		}
		o.logf("[%d-%s] strategy %s", t.ID, shortName(t.ID, target.Name), st.Name)
		cand, ok, attempts, rounds, err := o.runStrategy(ctx, t, target, st)
		res.Attempts += attempts
		res.Rounds += rounds
		if err != nil && ctx.Err() == nil {
			res.Err = err
		}
		if ok {
			res.Found = true
			res.Strategy = st.Name
			cand.Strategy = st.Name
			if err := o.Store.Append(cand); err != nil {
				res.Err = err
			}
			o.logf("[%d-%s] PROVEN via %s: verdict=%s margin=%.2f size=%dB",
				t.ID, shortName(t.ID, target.Name), st.Name,
				cand.Evidence.TargetVerdict, cand.Evidence.Margin, cand.InputBytes)
			return res
		}
	}
	o.logf("[%d-%s] nothing proven after %d attempts", t.ID, shortName(t.ID, target.Name), res.Attempts)
	return res
}

func (o *Options) runStrategy(ctx context.Context, t model.Task, target model.Solution, st prompts.Strategy) (model.Candidate, bool, int, int, error) {
	dir := filepath.Join(o.WorkDir, fmt.Sprintf("%d-%s", t.ID, shortName(t.ID, target.Name)), st.Name)
	ws, err := agent.NewWorkspace(dir)
	if err != nil {
		return model.Candidate{}, false, 0, 0, err
	}
	if err := seedWorkspace(t, target, ws); err != nil {
		return model.Candidate{}, false, 0, 0, err
	}
	// The harness owns the verification loop, so the scratch directory only
	// keeps artifacts the model itself wrote.
	loop := &agent.Loop{
		LLM:      o.LLM,
		Tools:    ws.Tools(),
		MaxTurns: 8,
		MaxWall:  4 * time.Minute,
		Log:      o.Logf,
		Hook:     transcriptHook(filepath.Join(dir, "transcript.jsonl")),
	}
	sess := agent.NewSession(loop, prompts.System(), prompts.Attack(t, target, st))

	ev, err := sess.Step(ctx)
	rounds := 0
	attempts := 0
	for {
		rounds++
		reports, cand, found := o.verifyRound(ctx, t, target, st, ws, ev)
		attempts += len(reports)
		if found {
			return cand, true, attempts, rounds, nil
		}
		if err != nil || ctx.Err() != nil {
			return model.Candidate{}, false, attempts, rounds, err
		}
		if rounds >= o.Rounds {
			break
		}
		notes := ev.Notes
		if ev.Err != "" {
			notes = "previous attempt ended with: " + ev.Err
		}
		ev, err = sess.Continue(ctx, prompts.Feedback(rounds, reports, notes))
	}
	return model.Candidate{}, false, attempts, rounds, err
}

// verifyRound runs the artifact produced by one model session and returns a
// report per candidate input. The first accepted candidate wins.
func (o *Options) verifyRound(ctx context.Context, t model.Task, target model.Solution, st prompts.Strategy, ws *agent.Workspace, ev agent.Event) ([]prompts.AttemptReport, model.Candidate, bool) {
	artifact := strings.TrimSpace(ev.Artifact)
	if artifact == "" {
		artifact = defaultArtifact(st.Kind)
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
	var inputs []string
	var genErr string
	useGenerator := st.Kind != prompts.ArtifactCase && strings.HasSuffix(artifact, ".py")
	if useGenerator {
		inputs, genErr = o.sampleGenerator(ctx, ws, path, st)
		if len(inputs) == 0 {
			o.logf("[%d-%s] %s did not behave as a generator (%s), using it as a literal case",
				t.ID, shortName(t.ID, target.Name), artifact, genErr)
			useGenerator = false
		}
	}
	if !useGenerator {
		inputs = []string{path}
	}
	if len(inputs) == 0 {
		report := prompts.AttemptReport{Artifact: artifact, Strategy: st.Name}
		if genErr != "" {
			report.Rejected = "generator produced nothing: " + genErr
		} else {
			report.Rejected = "generator produced no output"
		}
		return []prompts.AttemptReport{report}, model.Candidate{}, false
	}

	var reports []prompts.AttemptReport
	for i, in := range inputs {
		if ctx.Err() != nil {
			break
		}
		raw, err := os.ReadFile(in)
		if err != nil {
			continue
		}
		sum := sha256.Sum256(raw)
		sha := hex.EncodeToString(sum[:12])
		if o.Store.Seen(t.ID, target.Name, sha) {
			continue
		}
		o.Store.MarkSeen(t.ID, target.Name, sha)

		ver, err := o.Gate.Check(ctx, t, target, in, st.Name, ws.Root)
		if err != nil {
			reports = append(reports, prompts.AttemptReport{Artifact: fmt.Sprintf("%s#%d", filepath.Base(in), i), Strategy: st.Name, Rejected: "gate error: " + err.Error()})
			continue
		}
		rep := prompts.AttemptReport{
			Artifact:      fmt.Sprintf("%s#%d", filepath.Base(in), i),
			Strategy:      st.Name,
			InputBytes:    ver.Candidate.InputBytes,
			RefVerdict:    ver.Candidate.Evidence.RefVerdict,
			TargetVerdict: ver.Candidate.Evidence.TargetVerdict,
			CPUMs:         ver.Candidate.Evidence.TargetCPUMs,
			TLMS:          tlmsOf(t),
			StdoutDiff:    ver.Candidate.Notes,
			Rejected:      ver.Reason,
		}
		if ver.Accepted {
			cand := ver.Candidate
			cand.Strategy = st.Name
			cand.Accepted = true
			// Keep a stable copy of the winning input: the scratch file may be
			// overwritten by the next attempt.
			persist := filepath.Join(o.Store.Dir, "inputs")
			if err := os.MkdirAll(persist, 0o755); err == nil {
				dst := filepath.Join(persist, fmt.Sprintf("%d-%s-%s.in", t.ID, shortName(t.ID, target.Name), cand.InputSHA))
				if raw, err := os.ReadFile(cand.InputPath); err == nil {
					if err := os.WriteFile(dst, raw, 0o644); err == nil {
						cand.InputPath = dst
					}
				}
			}
			reports = append(reports, rep)
			return reports, cand, true
		}
		o.logf("[%d-%s] attempt %s: ref=%s target=%s cpu=%dms accepted=%v reject=%q",
			t.ID, shortName(t.ID, target.Name), rep.Artifact, rep.RefVerdict, rep.TargetVerdict, rep.CPUMs, false, rep.Rejected)
		reports = append(reports, rep)
	}
	return reports, model.Candidate{}, false
}

// seedWorkspace puts the material the model would otherwise waste turns on into
// the scratch directory: the author's solution, the target, the published samples
// and the statement. The model may still write its own helpers, but it no longer
// has to reconstruct a reference to compare against.
func seedWorkspace(t model.Task, target model.Solution, ws *agent.Workspace) error {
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
	for name, body := range files {
		path, err := ws.Resolve(name)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

// transcriptHook appends every message of an agent session to a JSONL file, so a
// run can be explained later without keeping the model in memory.
func transcriptHook(path string) func(role, content string) {
	return func(role, content string) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		raw, err := json.Marshal(map[string]any{
			"at":      time.Now().Format(time.RFC3339),
			"role":    role,
			"content": content,
		})
		if err != nil {
			return
		}
		f.Write(append(raw, '\n'))
	}
}

// sampleGenerator runs a generator for a range of seeds and returns the produced
// input files. One LLM answer therefore yields many independent candidates,
// which is what keeps the token cost per pair constant.
func (o *Options) sampleGenerator(ctx context.Context, ws *agent.Workspace, genPath string, st prompts.Strategy) ([]string, string) {
	outDir := filepath.Join(ws.Root, "cases")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, err.Error()
	}
	var paths []string
	var lastErr string
	for seed := 0; seed < o.MaxSeeds; seed++ {
		if ctx.Err() != nil {
			break
		}
		out := filepath.Join(outDir, fmt.Sprintf("case-%03d.in", seed))
		f, err := os.Create(out)
		if err != nil {
			return paths, err.Error()
		}
		seedStr := fmt.Sprintf("%d", seed)
		cctx, cancel := context.WithTimeout(ctx, o.GenTimeout)
		cmd := exec.CommandContext(cctx, "python3", genPath, seedStr)
		cmd.Dir = ws.Root
		cmd.Env = append(os.Environ(), "PYTHONHASHSEED=0", "PYTHONDONTWRITEBYTECODE=1")
		var stderr bytes.Buffer
		cmd.Stdout = f
		cmd.Stderr = &stderr
		runErr := cmd.Run()
		cancel()
		f.Close()
		if runErr != nil {
			lastErr = strings.TrimSpace(stderr.String())
			if len(lastErr) > 200 {
				lastErr = lastErr[:200]
			}
			_ = os.Remove(out)
			// A generator that fails on the first seed is broken; failing on a
			// later one is normal for edge-case families.
			if seed == 0 {
				return nil, lastErr
			}
			continue
		}
		st, err := os.Stat(out)
		if err != nil || st.Size() == 0 {
			_ = os.Remove(out)
			continue
		}
		if o.Gate.MaxInputBytes > 0 && st.Size() > int64(o.Gate.MaxInputBytes) {
			_ = os.Remove(out)
			lastErr = fmt.Sprintf("generated %d bytes, above the statement limit", st.Size())
			continue
		}
		paths = append(paths, out)
	}
	_ = st
	return paths, lastErr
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

// planStrategies orders the attacks for one target. A single ordering for every
// pair would be wasteful: timeouts only make sense when the code is superlinear,
// while handcrafted cases only pay off when the bug is visible in the source.
func planStrategies(t model.Task, target model.Solution) []prompts.Strategy {
	var names []string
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
