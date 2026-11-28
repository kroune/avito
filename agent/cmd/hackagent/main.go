// Command hackagent is the driver of the countertest pipeline.
//
// Subcommands:
//
//	hackagent fetch     download problems and solutions from the contest UI
//	hackagent classify  decide per problem whether several answers are correct
//	hackagent run       attack broken solutions and store proven countertests
//	hackagent checker   synthesise and validate the output checker of one problem
//	hackagent gate      check a single input against a single solution
//	hackagent report    summarise what is proven so far
//	hackagent export    write submission files
//	hackagent env       print effective configuration
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/arbiter"
	"hackagent/internal/checker"
	"hackagent/internal/fetch"
	"hackagent/internal/llm"
	"hackagent/internal/model"
	"hackagent/internal/pipeline"
	"hackagent/internal/prompts"
	"hackagent/internal/runner"
	"hackagent/internal/store"
	"hackagent/internal/synth"
	"hackagent/internal/validator"
	"hackagent/internal/verify"
)

func main() {
	log.SetFlags(log.Ltime)
	loadEnv(".env.local")
	if c := readFile(".hack_cookie"); c != "" {
		os.Setenv("HACK_COOKIE", c)
	}
	if os.Getenv("NESTOR_TOKEN") == "" {
		os.Setenv("NESTOR_TOKEN", readToken())
	}

	if len(os.Args) < 2 {
		usage()
		return
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	var err error
	switch os.Args[1] {
	case "fetch":
		err = cmdFetch(ctx, os.Args[2:])
	case "classify":
		err = cmdClassify(ctx, os.Args[2:])
	case "run":
		err = cmdRun(ctx, os.Args[2:])
	case "checker":
		err = cmdChecker(ctx, os.Args[2:])
	case "validator":
		err = cmdValidator(ctx, os.Args[2:])
	case "gate":
		err = cmdGate(ctx, os.Args[2:])
	case "recheck":
		err = cmdRecheck(ctx, os.Args[2:])
	case "report":
		err = cmdReport(os.Args[2:])
	case "export":
		err = cmdExport(os.Args[2:])
	case "env":
		printEnv()
	default:
		usage()
	}
	if err != nil {
		log.Fatalf("error: %v", err)
	}
}

func usage() {
	fmt.Fprintf(os.Stderr, `usage: hackagent <command> [flags]

  fetch     download problems and solutions
  classify  detect problems with several correct answers
  run       attack broken solutions
  checker   synthesise and validate the output checker of one problem
  gate      check one input file against the wrong solutions of a task
  report    summarise the store
  export    write submission files
  env       print configuration
`)
}

func cmdFetch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("fetch", flag.ExitOnError)
	ids := fs.String("tasks", "", "comma separated problem ids, empty means all")
	dir := fs.String("dir", "data", "data directory")
	base := fs.String("base", "https://hack-contest.kroune.tech", "contest UI base url")
	fs.Parse(args)

	opts := fetch.Options{BaseURL: *base, Cookie: os.Getenv("HACK_COOKIE"), Dir: *dir}
	if os.Getenv("HACK_COOKIE") == "" {
		return fmt.Errorf("no session cookie: put it in .hack_cookie or HACK_COOKIE")
	}
	if *ids != "" {
		all, err := fetch.LoadManifest(*dir)
		if err != nil {
			all = nil
		}
		for _, s := range strings.Split(*ids, ",") {
			var id int
			if _, err := fmt.Sscanf(strings.TrimSpace(s), "%d", &id); err != nil {
				return fmt.Errorf("bad task id %q", s)
			}
			t, err := fetch.One(ctx, opts, id)
			if err != nil {
				return err
			}
			all = upsert(all, t)
			log.Printf("task %d: %s", t.ID, t.Title)
		}
		return writeManifest(*dir, all)
	}
	tasks, err := fetch.All(ctx, opts)
	if err != nil {
		return err
	}
	log.Printf("fetched %d problems", len(tasks))
	return nil
}

func cmdClassify(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("classify", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory")
	fs.Parse(args)

	tasks, err := fetch.LoadManifest(*dir)
	if err != nil {
		return err
	}
	client, err := newLLM(filepath.Join(*dir, "budget.json"))
	if err != nil {
		return err
	}
	modes := map[int]string{}
	for _, t := range tasks {
		// The statement itself is the strongest evidence: an output format that
		// says "any order" or "any of them" is multi no matter what a model thinks.
		if phrase := multiAnswerPhrase(t.Statement); phrase != "" {
			modes[t.ID] = string(model.AnswerMulti)
			log.Printf("task %d: answer mode multi (statement says %q)", t.ID, phrase)
			continue
		}
		msg := []llm.Message{
			{Role: "system", Content: "You read competitive programming statements and decide whether the expected output is unique for every valid input. Reply in exactly two lines. Line 1: the word unique or the word multi. Line 2: when multi, quote the phrase of the output format that permits several correct outputs; when unique, write none."},
			{Role: "user", Content: "The output is multi when the output format says that any of several outputs is accepted: elements in any order, any optimal solution, any valid sequence or table, ties broken arbitrarily. The output is unique when the statement defines one exact answer, including sentinel values such as 0 or -1 for an undetermined or contradictory case, because those values are themselves fully determined.\n\nStatement:\n" + clip(t.Statement, 8000)},
		}
		resp, err := client.Complete(ctx, msg)
		if err != nil {
			return err
		}
		first := strings.ToLower(strings.TrimSpace(strings.SplitN(strings.TrimSpace(resp.Content), "\n", 2)[0]))
		mode := model.AnswerUnique
		if strings.HasPrefix(first, "multi") {
			mode = model.AnswerMulti
		}
		modes[t.ID] = string(mode)
		log.Printf("task %d: answer mode %s (%s)", t.ID, mode, strings.ReplaceAll(strings.TrimSpace(resp.Content), "\n", " / "))
	}
	return writeJSON(filepath.Join(*dir, "answer-modes.json"), modes)
}

func cmdRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory")
	label := fs.String("label", "", "experiment label: results go to <dir>/exp/<label>/{breakers,work} instead of <dir>/{breakers,work}")
	taskIDs := fs.String("tasks", "", "comma separated problem ids")
	solutions := fs.String("solutions", "", "comma separated solution numbers, e.g. 1,2,5")
	workers := fs.Int("workers", 3, "pairs processed in parallel")
	seeds := fs.Int("seeds", 40, "generator samples per verification round")
	rounds := fs.Int("rounds", 2, "verification rounds per strategy")
	maxStrategies := fs.Int("max-strategies", 4, "strategies tried per pair")
	budget := fs.Duration("pair-budget", 12*time.Minute, "wall clock per pair")
	pairTokens := fs.Int("pair-tokens", 0, "model input tokens per pair, 0 means unlimited")
	hints := fs.Bool("hints", false, "show compiler diagnostics of the target to the model")
	lint := fs.Bool("lint", false, "fixed-buffer table in prompts and ASan/UBSan evidence in feedback")
	useValidators := fs.Bool("validators", true, "synthesise an input validator per task and reject inputs it refuses")
	useArbiter := fs.Bool("arbiter", true, "add an LLM reviewer to checker synthesis (the mechanical floor caught 0/10 planted bugs, the arbiter 6/10)")
	arbiterValidators := fs.Bool("arbiter-validators", false, "add an LLM reviewer to validator synthesis (measured: no bugs found, tokens x3)")
	noCross := fs.Bool("no-cross-gate", false, "do not try reference-accepted candidates against the task's other wrong solutions (ablation)")
	onlyPending := fs.Bool("only-pending", true, "skip pairs that already have a proven countertest, including ones proven by cross-gating during the run")
	fs.Parse(args)

	tasks, err := fetch.LoadManifest(*dir)
	if err != nil {
		return err
	}
	if modes, err := readModes(filepath.Join(*dir, "answer-modes.json")); err == nil {
		for i := range tasks {
			if m, ok := modes[tasks[i].ID]; ok {
				tasks[i].AnswerMode = model.AnswerMode(m)
			}
		}
	}

	client, err := newLLM(filepath.Join(*dir, "budget.json"))
	if err != nil {
		return err
	}
	breakersDir, workDir := filepath.Join(*dir, "breakers"), filepath.Join(*dir, "work")
	if *label != "" {
		breakersDir = filepath.Join(*dir, "exp", *label, "breakers")
		workDir = filepath.Join(*dir, "exp", *label, "work")
	}
	st, err := store.Open(breakersDir)
	if err != nil {
		return err
	}
	local := runner.NewLocal(filepath.Join(*dir, "build"), filepath.Join(*dir, "tmp"))
	if err := os.MkdirAll(filepath.Join(*dir, "tmp"), 0o755); err != nil {
		return err
	}
	// One serialised lane for measured timing, everything else runs in parallel.
	local.TimingSem = make(chan struct{}, 1)
	gate := &verify.Gate{Runner: local, Repeats: 3, MinMargin: 1.4}
	opts := &pipeline.Options{
		WorkDir:       workDir,
		Gate:          gate,
		Store:         st,
		LLM:           client,
		MaxSeeds:      *seeds,
		Rounds:        *rounds,
		MaxStrategies: *maxStrategies,
		PairBudget:    *budget,
		PairTokens:    *pairTokens,
		Hints:         *hints,
		Lint:          *lint,
		SkipProven:    *onlyPending,
		NoCrossGate:   *noCross,
		Logf:          func(f string, a ...any) { log.Printf(f, a...) },
	}

	taskSel := parseIntSet(*taskIDs)
	solSel := parseIntSet(*solutions)

	type job struct {
		t   model.Task
		sol model.Solution
	}
	var jobs []job
	for _, t := range tasks {
		if len(taskSel) > 0 && !taskSel[t.ID] {
			continue
		}
		gate.MaxInputBytes = t.Limits.MaxInputB
		for _, sol := range t.Wrong {
			if len(solSel) > 0 && !solSel[solutionNumber(t.ID, sol.Name)] {
				continue
			}
			if *onlyPending {
				if _, ok := st.Best(t.ID, sol.Name); ok {
					continue
				}
			}
			jobs = append(jobs, job{t: t, sol: sol})
		}
	}
	if len(jobs) == 0 {
		return fmt.Errorf("no pairs selected")
	}

	// Multi-answer tasks are only hackable by output difference once a validated
	// checker exists. Synthesis runs before the workers so that every pair of a
	// task sees the same checker; a failure just leaves that task without one.
	synth := &checker.Synth{LLM: client, Runner: local, Dir: filepath.Join(*dir, "checkers"), Logf: log.Printf}
	if *useArbiter {
		synth.Arbiter = &arbiter.LLM{Client: client, Logf: log.Printf}
	}
	ensured := map[int]bool{}
	for _, j := range jobs {
		if ensured[j.t.ID] || !checker.NeedsChecker(j.t) {
			continue
		}
		ensured[j.t.ID] = true
		path, err := synth.Ensure(ctx, j.t)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			log.Printf("task %d: no checker, output differences stay unproven: %v", j.t.ID, err)
		default:
			log.Printf("task %d: checker %s", j.t.ID, path)
		}
	}
	gate.CheckerFor = synth.Cached

	// Every task gets an input validator: the judge's own is hidden, and an
	// input outside the statement is not a countertest however lethal it is.
	if *useValidators {
		vs := &validator.Synth{LLM: client, Runner: local, Dir: filepath.Join(*dir, "validators"), Logf: log.Printf}
		if *arbiterValidators {
			vs.Arbiter = &arbiter.LLM{Client: client, Logf: log.Printf}
		}
		done := map[int]bool{}
		for _, j := range jobs {
			if done[j.t.ID] {
				continue
			}
			done[j.t.ID] = true
			path, err := vs.Ensure(ctx, j.t)
			switch {
			case ctx.Err() != nil:
				return ctx.Err()
			case err != nil:
				log.Printf("task %d: no validator, inputs are not checked against the statement: %v", j.t.ID, err)
			default:
				log.Printf("task %d: validator %s", j.t.ID, path)
			}
		}
		gate.ValidatorFor = vs.Cached
		gate.Validate = validator.Run
	}

	log.Printf("running %d pairs with %d workers, model %s", len(jobs), *workers, client.Model())

	sem := make(chan struct{}, *workers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	found, failed := 0, 0
	var inTok, outTok int
	var hinted int
	started := time.Now()
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			res := pipeline.RunPair(ctx, opts, j.t, j.sol)
			mu.Lock()
			defer mu.Unlock()
			if res.Found {
				found++
			} else {
				failed++
			}
			inTok += res.InTokens
			outTok += res.OutTokens
			if res.Hints {
				hinted++
			}
			if res.Err != nil {
				log.Printf("[%s] stopped: %v", res.Target, res.Err)
			}
			log.Printf("progress: proven %d, not proven %d of %d", found, failed, len(jobs))
		}(j)
	}
	wg.Wait()

	// Gate is not safe to share mutable limits across goroutines in general;
	// setting it once per run is fine because every task in this contest has the
	// same limits.
	log.Printf("done: proven %d, not proven %d, tokens %d in / %d out, wall %s, pairs with diagnostics shown %d, lint=%v",
		found, failed, inTok, outTok, time.Since(started).Round(time.Second), hinted, *lint)
	return nil
}

func cmdChecker(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("checker", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory")
	taskID := fs.Int("task", 0, "problem id")
	fresh := fs.Bool("fresh", false, "discard a cached checker and synthesise again")
	force := fs.Bool("force", false, "synthesise even when the task is classified as unique")
	useArbiter := fs.Bool("arbiter", true, "add an LLM reviewer after the mechanical floor")
	out := fs.String("out", "", "checker directory, default <dir>/checkers")
	review := fs.String("review", "", "do not synthesise: run the floor and the arbiter on this checker file and report")
	fs.Parse(args)
	if *taskID <= 0 {
		return fmt.Errorf("--task is required")
	}
	tasks, err := fetch.LoadManifest(*dir)
	if err != nil {
		return err
	}
	if modes, err := readModes(filepath.Join(*dir, "answer-modes.json")); err == nil {
		for i := range tasks {
			if m, ok := modes[tasks[i].ID]; ok {
				tasks[i].AnswerMode = model.AnswerMode(m)
			}
		}
	}
	var task *model.Task
	for i := range tasks {
		if tasks[i].ID == *taskID {
			task = &tasks[i]
		}
	}
	if task == nil {
		return fmt.Errorf("task %d not found", *taskID)
	}
	if *force {
		task.AnswerMode = model.AnswerMulti
	}
	client, err := newLLM(filepath.Join(*dir, "budget.json"))
	if err != nil {
		return err
	}
	local := runner.NewLocal(filepath.Join(*dir, "build"), filepath.Join(*dir, "tmp"))
	if err := os.MkdirAll(filepath.Join(*dir, "tmp"), 0o755); err != nil {
		return err
	}
	cdir := filepath.Join(*dir, "checkers")
	if *out != "" {
		cdir = *out
	}
	synth := &checker.Synth{LLM: client, Runner: local, Dir: cdir, Logf: log.Printf}
	if *useArbiter {
		synth.Arbiter = &arbiter.LLM{Client: client, Logf: log.Printf}
	}
	if *fresh {
		if err := os.Remove(synth.Path(task.ID)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	if *review != "" {
		return reviewArtifact(ctx, *task, synth.Spec(), synth.Arbiter, *review, filepath.Join(cdir, "review", strconv.Itoa(task.ID)))
	}
	started := time.Now()
	path, err := synth.Ensure(ctx, *task)
	logSynth("checker", task.ID, synth.LastResult, time.Since(started), err)
	if err != nil {
		return err
	}
	if path == "" {
		log.Printf("task %d has answer mode %q, no checker needed (use -force to synthesise anyway)", task.ID, task.AnswerMode)
		return nil
	}
	fmt.Println(path)
	return nil
}

// logSynth prints one comparable line per synthesis: attempts, cost of the
// writer and of the arbiter, wall time and every rejection reason. This is the
// row of the "mechanical floor vs floor plus arbiter" table.
func logSynth(kind string, taskID int, r synth.Result, wall time.Duration, err error) {
	status := "ok"
	if err != nil {
		status = "failed"
	}
	log.Printf("%s %d: %s, attempts %d, writer %d/%d tokens, arbiter %d/%d tokens, wall %s",
		kind, taskID, status, r.Attempts, r.Usage.InputTokens, r.Usage.OutputTokens,
		r.Arbiter.InputTokens, r.Arbiter.OutputTokens, wall.Round(time.Second))
	for i, rej := range r.Rejections {
		log.Printf("%s %d: rejection %d: %s", kind, taskID, i+1, rej)
	}
}

func cmdGate(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("gate", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory")
	taskID := fs.Int("task", 1, "problem id")
	solution := fs.String("solution", "", "solution name, e.g. 1-1; empty means every wrong solution of the task")
	input := fs.String("input", "", "input file to check")
	strategy := fs.String("strategy", "manual", "strategy label stored with the record")
	keep := fs.Bool("keep", false, "append the results to the store (accepted or not)")
	fs.Parse(args)
	if *input == "" {
		return fmt.Errorf("--input is required")
	}
	tasks, err := fetch.LoadManifest(*dir)
	if err != nil {
		return err
	}
	if modes, err := readModes(filepath.Join(*dir, "answer-modes.json")); err == nil {
		for i := range tasks {
			if m, ok := modes[tasks[i].ID]; ok {
				tasks[i].AnswerMode = model.AnswerMode(m)
			}
		}
	}
	var task *model.Task
	for i := range tasks {
		if tasks[i].ID == *taskID {
			task = &tasks[i]
		}
	}
	if task == nil {
		return fmt.Errorf("task %d not found", *taskID)
	}
	var targets []model.Solution
	for _, w := range task.Wrong {
		if *solution == "" || w.Name == *solution {
			targets = append(targets, w)
		}
	}
	if len(targets) == 0 {
		return fmt.Errorf("solution %s not found", *solution)
	}
	local := runner.NewLocal(filepath.Join(*dir, "build"), filepath.Join(*dir, "tmp"))
	os.MkdirAll(filepath.Join(*dir, "tmp"), 0o755)
	synth := &checker.Synth{Runner: local, Dir: filepath.Join(*dir, "checkers")}
	vs := &validator.Synth{Runner: local, Dir: filepath.Join(*dir, "validators")}
	gate := &verify.Gate{Runner: local, Repeats: 3, MinMargin: 1.4, MaxInputBytes: task.Limits.MaxInputB,
		CheckerFor: synth.Cached, ValidatorFor: vs.Cached, Validate: validator.Run}
	var st *store.Store
	if *keep {
		if st, err = store.Open(filepath.Join(*dir, "breakers")); err != nil {
			return err
		}
	}
	for _, target := range targets {
		res, err := gate.Check(ctx, *task, target, *input, *strategy, filepath.Join(*dir, "tmp"))
		if err != nil {
			return err
		}
		log.Printf("[%s] accepted=%v reason=%q evidence=%+v notes=%s", target.Name, res.Accepted, res.Reason, res.Candidate.Evidence, res.Candidate.Notes)
		if st == nil {
			continue
		}
		c := res.Candidate
		c.Accepted = res.Accepted
		c.Reject = res.Reason
		c.CreatedAt = time.Now()
		c.Hypothesis = "hand-made input gated with the same rules as the pipeline"
		keepDir := filepath.Join(st.Dir, "inputs")
		os.MkdirAll(keepDir, 0o755)
		dst := filepath.Join(keepDir, c.Target+"-"+c.InputSHA+".in")
		raw, err := os.ReadFile(c.InputPath)
		if err != nil {
			return err
		}
		if err := os.WriteFile(dst, raw, 0o644); err != nil {
			return err
		}
		c.InputPath = dst
		if err := st.Append(c); err != nil {
			return err
		}
	}
	return nil
}

func cmdReport(args []string) error {
	fs := flag.NewFlagSet("report", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory")
	label := fs.String("label", "", "experiment label, see run -label")
	fs.Parse(args)
	breakersDir := filepath.Join(*dir, "breakers")
	if *label != "" {
		breakersDir = filepath.Join(*dir, "exp", *label, "breakers")
	}
	st, err := store.Open(breakersDir)
	if err != nil {
		return err
	}
	acc, err := st.Accepted()
	if err != nil {
		return err
	}
	byTask := map[int]map[string]model.Candidate{}
	for _, c := range acc {
		if byTask[c.TaskID] == nil {
			byTask[c.TaskID] = map[string]model.Candidate{}
		}
		if cur, ok := byTask[c.TaskID][c.Target]; !ok || c.Score > cur.Score {
			byTask[c.TaskID][c.Target] = c
		}
	}
	total := 0
	for id := 1; id <= 10; id++ {
		m := byTask[id]
		total += len(m)
		fmt.Printf("task %2d: %d/5 proven", id, len(m))
		names := make([]string, 0, len(m))
		for name := range m {
			names = append(names, name)
		}
		sort.Strings(names)
		for _, name := range names {
			c := m[name]
			fmt.Printf("  %s %s/%s", name, c.Evidence.TargetVerdict, c.Strategy)
			if c.Evidence.TargetVerdict == model.VerdictTL {
				fmt.Printf("(x%.1f)", c.Evidence.Margin)
			}
		}
		fmt.Println()
	}
	fmt.Printf("total %d/50\n\n", total)

	// Contribution of each strategy and each diagnosed bug class, plus the
	// cost of a proof. These are the numbers the error analysis is built on.
	byStrategy := map[string]int{}
	byClass := map[string]int{}
	missedByClass := map[string]int{}
	var tokIn, tokOut, elapsed int64
	var proofs int
	for id := 1; id <= 10; id++ {
		for _, c := range byTask[id] {
			byStrategy[c.Strategy]++
			byClass[c.BugClass]++
			tokIn += int64(c.TokensIn)
			tokOut += int64(c.TokensOut)
			elapsed += c.ElapsedMS
			proofs++
		}
		all, _ := st.LoadAll(id)
		for _, c := range all {
			if !c.Accepted && c.Strategy == "none" {
				if _, proven := byTask[id][c.Target]; !proven {
					missedByClass[c.BugClass]++
				}
			}
		}
	}
	fmt.Println("proofs by strategy:")
	for _, k := range sortedKeys(byStrategy) {
		fmt.Printf("  %-22s %d\n", k, byStrategy[k])
	}
	fmt.Println("proofs by diagnosed bug class:")
	for _, k := range sortedKeys(byClass) {
		fmt.Printf("  %-22s %d\n", k, byClass[k])
	}
	if len(missedByClass) > 0 {
		fmt.Println("misses by diagnosed bug class:")
		for _, k := range sortedKeys(missedByClass) {
			fmt.Printf("  %-22s %d\n", k, missedByClass[k])
		}
	}
	if proofs > 0 {
		fmt.Printf("cost per proof: %d in / %d out tokens, %.0fs wall (pairs with recorded usage)\n",
			tokIn/int64(proofs), tokOut/int64(proofs), float64(elapsed)/1000/float64(proofs))
	}
	return nil
}

func sortedKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func cmdExport(args []string) error {
	fs := flag.NewFlagSet("export", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory")
	out := fs.String("out", "submit", "output directory")
	fs.Parse(args)
	st, err := store.Open(filepath.Join(*dir, "breakers"))
	if err != nil {
		return err
	}
	files, err := st.Export(*out)
	if err != nil {
		return err
	}
	for _, f := range files {
		fmt.Println(f)
	}
	return nil
}

func printEnv() {
	cfg := llm.FromEnv()
	b := llm.BudgetFromEnv()
	fmt.Printf("model profile : %s\n", cfg.Name)
	fmt.Printf("base url      : %s\n", cfg.BaseURL)
	fmt.Printf("model         : %s\n", cfg.Model)
	fmt.Printf("api key set   : %v\n", cfg.APIKey != "")
	fmt.Printf("cookie set    : %v\n", os.Getenv("HACK_COOKIE") != "")
	in, out := b.Remaining()
	fmt.Printf("stage budget  : in %d, out %d\n", in, out)
	fmt.Printf("strategies    : %d\n", len(prompts.Strategies()))
}

func newLLM(budgetPath string) (*llm.Client, error) {
	cfg := llm.FromEnv()
	if cfg.APIKey == "" {
		return nil, fmt.Errorf("no api key for profile %s", cfg.Name)
	}
	b := llm.BudgetFromEnv()
	b.Path = budgetPath
	if err := b.Open(); err != nil {
		return nil, err
	}
	return llm.New(cfg, b), nil
}

func solutionNumber(taskID int, name string) int {
	prefix := fmt.Sprintf("%d-", taskID)
	n := 0
	if _, err := fmt.Sscanf(strings.TrimPrefix(name, prefix), "%d", &n); err != nil {
		return 0
	}
	return n
}

func parseIntSet(s string) map[int]bool {
	out := map[int]bool{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		var n int
		if _, err := fmt.Sscanf(part, "%d", &n); err == nil {
			out[n] = true
		}
	}
	return out
}

func loadEnv(path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, ln := range strings.Split(string(raw), "\n") {
		ln = strings.TrimSpace(ln)
		if ln == "" || strings.HasPrefix(ln, "#") {
			continue
		}
		k, v, ok := strings.Cut(ln, "=")
		if !ok {
			continue
		}
		if os.Getenv(k) == "" {
			os.Setenv(strings.TrimSpace(k), strings.TrimSpace(v))
		}
	}
}

func readFile(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

func readToken() string {
	out, err := runCmd("python3", os.Getenv("HOME")+"/.pi/bin/nessy-token.py")
	if err != nil {
		return ""
	}
	return strings.TrimSpace(out)
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}

// cmdRecheck pushes every accepted record through the gate again under the
// current environment (interpreter, compiler flags, checkers) and demotes the
// ones that no longer hold. A proof is only as good as the environment it was
// measured in, so this runs after every change to the runner.
func cmdRecheck(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("recheck", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory")
	taskIDs := fs.String("tasks", "", "comma separated problem ids, default all")
	useValidators := fs.Bool("validators", true, "apply cached input validators")
	dry := fs.Bool("dry", false, "report only, do not rewrite the store")
	fs.Parse(args)
	tasks, err := fetch.LoadManifest(*dir)
	if err != nil {
		return err
	}
	if modes, err := readModes(filepath.Join(*dir, "answer-modes.json")); err == nil {
		for i := range tasks {
			if m, ok := modes[tasks[i].ID]; ok {
				tasks[i].AnswerMode = model.AnswerMode(m)
			}
		}
	}
	sel := parseIntSet(*taskIDs)
	st, err := store.Open(filepath.Join(*dir, "breakers"))
	if err != nil {
		return err
	}
	local := runner.NewLocal(filepath.Join(*dir, "build"), filepath.Join(*dir, "tmp"))
	local.TimingSem = make(chan struct{}, 1)
	os.MkdirAll(filepath.Join(*dir, "tmp"), 0o755)
	synth := &checker.Synth{Runner: local, Dir: filepath.Join(*dir, "checkers"), Logf: log.Printf}
	log.Printf("python: %s", runner.PythonPath())
	kept, demoted := 0, 0
	for _, t := range tasks {
		if len(sel) > 0 && !sel[t.ID] {
			continue
		}
		gate := &verify.Gate{Runner: local, Repeats: 3, MinMargin: 1.4, MaxInputBytes: t.Limits.MaxInputB, CheckerFor: synth.Cached}
		if *useValidators {
			vs := &validator.Synth{Runner: local, Dir: filepath.Join(*dir, "validators")}
			gate.ValidatorFor = vs.Cached
			gate.Validate = validator.Run
			if vs.Cached(t) == "" {
				log.Printf("task %d: no cached validator", t.ID)
			}
		}
		wrong := map[string]model.Solution{}
		for _, w := range t.Wrong {
			wrong[w.Name] = w
		}
		verdicts := map[string]verify.Result{}
		all, err := st.LoadAll(t.ID)
		if err != nil {
			return err
		}
		for _, c := range all {
			if !c.Accepted {
				continue
			}
			w, ok := wrong[c.Target]
			if !ok {
				continue
			}
			res, err := gate.Check(ctx, t, w, c.InputPath, c.Strategy, filepath.Join(*dir, "tmp"))
			if err != nil {
				return err
			}
			verdicts[c.InputSHA+c.Target] = res
			if res.Accepted {
				kept++
				continue
			}
			demoted++
			log.Printf("[%s] DEMOTED %s/%s: %s", c.Target, c.Evidence.TargetVerdict, c.Strategy, res.Reason)
		}
		if *dry {
			continue
		}
		if err := st.Rewrite(t.ID, func(c model.Candidate) (model.Candidate, bool) {
			res, ok := verdicts[c.InputSHA+c.Target]
			if !ok || !c.Accepted {
				return c, true
			}
			if res.Accepted {
				c.Evidence = res.Candidate.Evidence
				c.Score = res.Candidate.Score
				return c, true
			}
			c.Accepted = false
			c.Reject = "recheck: " + res.Reason
			return c, true
		}); err != nil {
			return err
		}
	}
	log.Printf("recheck: %d kept, %d demoted", kept, demoted)
	return nil
}

// cmdValidator synthesises (or re-validates) the input validator of one task.
func cmdValidator(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("validator", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory")
	taskID := fs.Int("task", 0, "problem id")
	fresh := fs.Bool("fresh", false, "discard a cached validator and synthesise again")
	useArbiter := fs.Bool("arbiter", false, "add an LLM reviewer after the mechanical floor")
	out := fs.String("out", "", "validator directory, default <dir>/validators")
	fs.Parse(args)
	if *taskID <= 0 {
		return fmt.Errorf("--task is required")
	}
	tasks, err := fetch.LoadManifest(*dir)
	if err != nil {
		return err
	}
	var task *model.Task
	for i := range tasks {
		if tasks[i].ID == *taskID {
			task = &tasks[i]
		}
	}
	if task == nil {
		return fmt.Errorf("task %d not found", *taskID)
	}
	client, err := newLLM(filepath.Join(*dir, "budget.json"))
	if err != nil {
		return err
	}
	local := runner.NewLocal(filepath.Join(*dir, "build"), filepath.Join(*dir, "tmp"))
	if err := os.MkdirAll(filepath.Join(*dir, "tmp"), 0o755); err != nil {
		return err
	}
	vdir := filepath.Join(*dir, "validators")
	if *out != "" {
		vdir = *out
	}
	vs := &validator.Synth{LLM: client, Runner: local, Dir: vdir, Logf: log.Printf}
	if *useArbiter {
		vs.Arbiter = &arbiter.LLM{Client: client, Logf: log.Printf}
	}
	if *fresh {
		if err := os.Remove(vs.Path(task.ID)); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	started := time.Now()
	path, err := vs.Ensure(ctx, *task)
	logSynth("validator", task.ID, vs.LastResult, time.Since(started), err)
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
}

// reviewArtifact applies a spec's floor and, when set, the arbiter to an
// existing file and prints what each of them decided. It is the tool for
// measuring what the arbiter adds: plant a bug, see who catches it.
func reviewArtifact(ctx context.Context, t model.Task, spec synth.Spec, arb synth.Arbiter, file, wsDir string) error {
	if err := os.RemoveAll(wsDir); err != nil {
		return err
	}
	ws, err := agent.NewWorkspace(wsDir)
	if err != nil {
		return err
	}
	state, err := spec.Seed(ctx, t, ws)
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		return err
	}
	artifact := filepath.Join(wsDir, spec.Artifact)
	if err := os.WriteFile(artifact, raw, 0o644); err != nil {
		return err
	}
	started := time.Now()
	ferr := spec.Validate(ctx, t, state, artifact)
	if ferr != nil {
		log.Printf("floor: REJECT in %s: %v", time.Since(started).Round(time.Millisecond), ferr)
	} else {
		log.Printf("floor: accept in %s", time.Since(started).Round(time.Millisecond))
	}
	if arb == nil {
		return nil
	}
	started = time.Now()
	used, aerr := arb.Review(ctx, t, spec, state, artifact, wsDir+"-arbiter")
	if aerr != nil {
		log.Printf("arbiter: REJECT in %s, %d/%d tokens: %v", time.Since(started).Round(time.Second), used.InputTokens, used.OutputTokens, aerr)
	} else {
		log.Printf("arbiter: accept in %s, %d/%d tokens", time.Since(started).Round(time.Second), used.InputTokens, used.OutputTokens)
	}
	return nil
}
