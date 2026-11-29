// Command hackagent is the driver of the countertest pipeline.
//
// Subcommands:
//
//	hackagent fetch     download problems and solutions from the contest UI
//	hackagent classify  decide per problem whether several answers are correct
//	hackagent run       attack broken solutions and store proven countertests
//	hackagent checker   synthesise and validate the output checker of one problem
//	hackagent validator synthesise and validate the input validator of one problem
//	hackagent spec      synthesise and validate one bidirectional C++ spec(IO&) of a problem
//	hackagent judge     replay the contest judge locally
//	hackagent gate      check a single input against a single solution
//	hackagent report    summarise what is proven so far
//	hackagent export    write submission files
//	hackagent submit    automatically submit and poll countertests
//	hackagent env       print effective configuration
package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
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
	"hackagent/internal/fuzz"
	"hackagent/internal/judge"
	"hackagent/internal/llm"
	"hackagent/internal/model"
	"hackagent/internal/pipeline"
	"hackagent/internal/prompts"
	"hackagent/internal/runner"
	"hackagent/internal/sched"
	"hackagent/internal/spec"
	"hackagent/internal/store"
	"hackagent/internal/submit"
	"hackagent/internal/synth"
	"hackagent/internal/validator"
	"hackagent/internal/verify"
)

func main() {
	log.SetFlags(log.Ltime)
	// HACK_ENV selects the env file (default .env.local), so a final-stage
	// profile can live next to the development one without editing either.
	loadEnv(envOr("HACK_ENV", ".env.local"))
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
	case "judge":
		err = cmdJudge(ctx, os.Args[2:])
	case "spec":
		err = cmdSpec(ctx, os.Args[2:])
	case "gate":
		err = cmdGate(ctx, os.Args[2:])
	case "recheck":
		err = cmdRecheck(ctx, os.Args[2:])
	case "report":
		err = cmdReport(os.Args[2:])
	case "export":
		err = cmdExport(os.Args[2:])
	case "submit":
		err = cmdSubmit(ctx, os.Args[2:])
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
  validator synthesise and validate the input validator of one problem
  spec      synthesise and validate one bidirectional C++ spec(IO&) of a problem
  judge     replay the contest judge on a file, a ZIP or a directory; -serve starts the local cabinet
  gate      check one input file against the wrong solutions of a task
  report    summarise the store
  export    write submission files
  submit    export and automatically submit new countertests every 30 seconds; poll verdicts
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
		mode := answerModeFromResponse(resp.Content)
		modes[t.ID] = string(mode)
		log.Printf("task %d: answer mode %s (%s)", t.ID, mode, strings.ReplaceAll(strings.TrimSpace(resp.Content), "\n", " / "))
	}
	return writeJSON(filepath.Join(*dir, "answer-modes.json"), modes)
}

func answerModeFromResponse(content string) model.AnswerMode {
	first := strings.ToLower(strings.TrimSpace(strings.SplitN(strings.TrimSpace(content), "\n", 2)[0]))
	if first == "unique" {
		return model.AnswerUnique
	}
	// An unclear answer must keep the output checker in the verification path.
	return model.AnswerMulti
}

func cmdRun(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("run", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory")
	label := fs.String("label", "", "experiment label: results go to <dir>/exp/<label>/{breakers,work} instead of <dir>/{breakers,work}")
	taskIDs := fs.String("tasks", "", "comma separated problem ids")
	solutions := fs.String("solutions", "", "comma separated solution numbers, e.g. 1,2,5")
	workers := fs.Int("workers", 3, "pairs processed in parallel")
	seeds := fs.Int("seeds", 300, "generator samples per verification round, bounded by -round-budget")
	roundBudget := fs.Duration("round-budget", 2*time.Minute, "wall clock for sampling and gating one verification round")
	rounds := fs.Int("rounds", 2, "verification rounds per strategy")
	maxStrategies := fs.Int("max-strategies", 4, "strategies tried per pair")
	budget := fs.Duration("pair-budget", 12*time.Minute, "wall clock per pair")
	pairTokens := fs.Int("pair-tokens", 0, "model input tokens per pair, 0 means unlimited")
	hints := fs.Bool("hints", false, "show compiler diagnostics of the target to the model")
	lint := fs.Bool("lint", false, "fixed-buffer table in prompts and ASan/UBSan evidence in feedback")
	useArbiter := fs.Bool("arbiter", true, "add an LLM reviewer to checker synthesis (the mechanical floor caught 0/10 planted bugs, the arbiter 6/10)")
	noCross := fs.Bool("no-cross-gate", false, "do not try reference-accepted candidates against the task's other wrong solutions (ablation)")
	onlyPending := fs.Bool("only-pending", true, "skip pairs only after a server HACKED verdict; local candidates do not close work")
	arbiterSpecs := fs.Bool("arbiter-specs", false, "add an LLM reviewer after the C++ spec mechanical floor (2026-11-29: 1.8M input tokens over 10 tasks, zero rejections, two reviews never reached a verdict)")
	specAttempts := fs.Int("spec-attempts", 3, "full writer/floor attempts per mandatory C++ spec synthesis round")
	specWall := fs.Duration("spec-wall", 0, "how long a task keeps retrying its spec in the background after the first round fails; 0 means 3 × -pair-budget")
	useFuzz := fs.Bool("fuzz", true, "run the harness-side fuzzer per task over the spec's profiles, token-free, before and alongside the model")
	fuzzMax := fs.Int("fuzz-max", 0, "generated inputs per task the fuzzer may draw; 0 means unbounded, the fuzzer runs on spare runner slots until its profiles are exhausted, every pair is proven or the pair budget elapses")
	fuzzHead := fs.Duration("fuzz-head-start", 90*time.Second, "how long a task's pair workers wait for the fuzzer before their first model call")
	slots := fs.Int("slots", 0, "runner slots shared by gate checks, 0 means NumCPU-1")
	modelSlots := fs.Int("model-slots", 2, "slots reserved for model-assisted gate checks; the fuzzer only uses slots beyond these")
	autoSubmit := fs.Bool("submit", false, "automatically submit new local candidates and poll server verdicts")
	submitInterval := fs.Duration("submit-interval", 30*time.Second, "delay between automatic submission cycles")
	fs.Parse(args)
	if *specWall <= 0 {
		*specWall = 3 * *budget
	}
	if *specAttempts < 1 {
		return fmt.Errorf("spec attempts must be positive")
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

	runDir := *dir
	if *label != "" {
		runDir = filepath.Join(*dir, "exp", *label)
	}
	environment, err := runner.InspectEnvironment(ctx)
	if err != nil {
		return fmt.Errorf("inspect run environment: %w", err)
	}
	if err := writeJSON(filepath.Join(runDir, "environment.json"), environment); err != nil {
		return err
	}
	client, err := newLLM(filepath.Join(*dir, "budget.json"))
	if err != nil {
		return err
	}
	breakersDir, workDir := filepath.Join(runDir, "breakers"), filepath.Join(runDir, "work")
	st, err := store.Open(breakersDir)
	if err != nil {
		return err
	}
	drainSubmissions := func() {}
	if *autoSubmit {
		if *submitInterval <= 0 {
			return fmt.Errorf("submit interval must be positive")
		}
		token, err := submissionToken()
		if err != nil {
			return err
		}
		service, err := submit.New(submit.Config{
			Server: submissionServerFromEnv(), Token: token, AllowHTTP: allowHTTPSubmit(),
			InputDir: filepath.Join(runDir, "submit"), StateDir: filepath.Join(runDir, "submissions"),
		})
		if err != nil {
			return err
		}
		// Pairs the team hacked by hand or from another machine are not in
		// this run's state; the cabinet knows them, and spending a pair's
		// budget or a submission on them would be waste.
		if learned, err := service.SyncProgress(ctx); err != nil {
			log.Printf("server progress: %v", err)
		} else if len(learned) > 0 {
			log.Printf("server progress: already hacked %s", strings.Join(learned, ", "))
		}
		submitCtx, stopSubmit := context.WithCancel(ctx)
		defer stopSubmit()
		go func() { _ = submissionWatch(submitCtx, st, service, *submitInterval) }()
		// The last pairs end with fallbacks that become submittable only once
		// the pair is finished, so a final cycle runs after the workers and
		// the verdicts are waited for (bounded, the judge answers in ~30 s).
		drainSubmissions = func() {
			deadline := time.Now().Add(3 * time.Minute)
			for time.Now().Before(deadline) && ctx.Err() == nil {
				report, err := service.Tick(ctx, func(view submit.QueueState) error {
					return prepareSubmissionInputs(st, service.InputDir(), view)
				})
				for _, verdict := range report.Verdicts {
					log.Printf("server verdict %s (%s): %s", verdict.Pair, verdict.SubmissionID, strings.Join(verdict.Statuses, ", "))
				}
				if len(report.Submitted) > 0 {
					log.Printf("submitted %d input(s): %s", len(report.Submitted), strings.Join(report.Submitted, ", "))
				}
				if err != nil && ctx.Err() == nil {
					log.Printf("final submission cycle: %v", err)
				}
				if report.Pending == 0 && len(report.Submitted) == 0 {
					return
				}
				select {
				case <-ctx.Done():
					return
				case <-time.After(5 * time.Second):
				}
			}
		}
	}
	var lifecycle *pipeline.Lifecycle
	serverTracker := submit.NewTracker(filepath.Join(runDir, "submissions"))
	syncServerStatus := func() {}
	if *onlyPending {
		lifecycle = pipeline.NewLifecycle()
		lastStatusError := ""
		syncServerStatus = func() {
			view, err := serverTracker.View()
			if err != nil {
				if err.Error() != lastStatusError {
					log.Printf("read server submission state: %v", err)
					lastStatusError = err.Error()
				}
				return
			}
			lastStatusError = ""
			applyServerHacks(view, tasks, lifecycle)
		}
		syncServerStatus()
	}
	local := runner.NewLocal(filepath.Join(*dir, "build"), filepath.Join(*dir, "tmp"))
	if err := os.MkdirAll(filepath.Join(*dir, "tmp"), 0o755); err != nil {
		return err
	}
	gate := &verify.Gate{Runner: local, MinMargin: verify.MinMarginFromEnv()}
	gate.AlreadyProven = func(taskID int, target string) bool {
		return lifecycle != nil && lifecycle.IsSolved(taskID, target)
	}
	// A checker that rejects the reference's own output is logged next to
	// the checker and distrusted by the gate for the rest of the run.
	gate.OnCheckerFailure = func(t model.Task, inputPath, reason string) {
		log.Printf("task %d: CHECKER BROKEN, rejects the reference's own output on %s: %s", t.ID, inputPath, reason)
		appendJSONL(filepath.Join(*dir, "checkers", fmt.Sprintf("%d.failures.jsonl", t.ID)), map[string]any{
			"time": time.Now(), "source": "gate", "case": "reference output rejected", "got": reason, "input": readClip(inputPath, 2000),
		})
	}
	scheduler := sched.New(*slots, *modelSlots)
	opts := &pipeline.Options{
		WorkDir:       workDir,
		Gate:          gate,
		Store:         st,
		LLM:           client,
		MaxSeeds:      *seeds,
		RoundBudget:   *roundBudget,
		Rounds:        *rounds,
		MaxStrategies: *maxStrategies,
		PairBudget:    *budget,
		PairTokens:    *pairTokens,
		Hints:         *hints,
		Lint:          *lint,
		SkipProven:    *onlyPending,
		NoCrossGate:   *noCross,
		Sched:         scheduler,
		Lifecycle:     lifecycle,
		Logf:          func(f string, a ...any) { log.Printf(f, a...) },
	}

	taskSel := parseIntSet(*taskIDs)
	solSel := parseIntSet(*solutions)

	type job struct {
		t   model.Task
		sol model.Solution
	}
	var jobs []job
	serverSolvedSelected := 0
	for _, t := range tasks {
		if len(taskSel) > 0 && !taskSel[t.ID] {
			continue
		}
		for _, sol := range t.Wrong {
			if len(solSel) > 0 && !solSel[solutionNumber(t.ID, sol.Name)] {
				continue
			}
			if lifecycle != nil && lifecycle.IsSolved(t.ID, sol.Name) {
				serverSolvedSelected++
				continue
			}
			jobs = append(jobs, job{t: t, sol: sol})
		}
	}
	if len(jobs) == 0 {
		if serverSolvedSelected > 0 {
			log.Printf("all %d selected solutions are already hacked on the server", serverSolvedSelected)
			return nil
		}
		return fmt.Errorf("no pairs selected")
	}

	// Multi-answer tasks are only hackable by output difference once a validated
	// checker exists. Synthesis runs before the workers so that every pair of a
	// task sees the same checker; a failure just leaves that task without one.
	synth := &checker.Synth{LLM: client, Runner: local, Dir: filepath.Join(*dir, "checkers"), Logf: log.Printf}
	if *useArbiter {
		synth.Arbiter = &arbiter.LLM{Client: client, Logf: log.Printf}
	}
	var distinct, needChecker []model.Task
	seen := map[int]bool{}
	for _, j := range jobs {
		if seen[j.t.ID] {
			continue
		}
		seen[j.t.ID] = true
		distinct = append(distinct, j.t)
		if checker.NeedsChecker(j.t) {
			needChecker = append(needChecker, j.t)
		}
	}
	// Each synthesis is one model session plus local runs, so tasks are
	// synthesised concurrently, bounded by the worker count.
	err = forEachTask(ctx, needChecker, *workers, func(ctx context.Context, t model.Task) error {
		started := time.Now()
		path, err := synth.Ensure(ctx, t)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			log.Printf("task %d: no checker, output differences stay unproven: %v", t.ID, err)
		} else {
			log.Printf("task %d: checker %s", t.ID, path)
		}
		if r, ok := synth.Result(t.ID); ok && r.Attempts > 0 {
			logSynth("checker", t.ID, r, time.Since(started), err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	gate.CheckerFor = synth.Cached

	// A working bidirectional C++ spec is mandatory before any pair of its
	// task can run: without it neither the fuzzer nor the gate can validate
	// an input. It is never a reason to drop the task or the run. A task
	// whose spec is still failing after the first round of attempts keeps
	// synthesising in the background (each round is a fresh session with
	// the failure history) while the other tasks' pairs run, and its own
	// pairs start the moment a spec passes the floor.
	specs := &spec.Synth{LLM: client, Runner: local, Dir: filepath.Join(*dir, "specs"), Logf: log.Printf, MaxAttempts: *specAttempts}
	if *arbiterSpecs {
		specs.Arbiter = &arbiter.LLM{Client: client, Logf: log.Printf}
	}
	specReady := map[int]chan struct{}{}
	for _, t := range distinct {
		specReady[t.ID] = make(chan struct{})
	}
	var specWG sync.WaitGroup
	ensureSpec := func(ctx context.Context, t model.Task) {
		// Bounded so a spec that can never pass does not hold the run open
		// forever; when the bound is hit the pairs are released and fail
		// fast with "no spec", which the report shows as such.
		deadline := time.Now().Add(*specWall)
		defer close(specReady[t.ID])
		for round := 2; ctx.Err() == nil && time.Now().Before(deadline); round++ {
			started := time.Now()
			path, err := specs.Ensure(ctx, t)
			if ctx.Err() != nil {
				return
			}
			if r, ok := specs.Result(t.ID); ok && r.Attempts > 0 {
				logSynth("spec", t.ID, r, time.Since(started), err)
			}
			if err == nil {
				log.Printf("task %d: spec %s", t.ID, path)
				return
			}
			log.Printf("task %d: spec round %d failed, retrying in the background while other tasks run: %v", t.ID, round, err)
		}
		log.Printf("task %d: NO SPEC after %s of retries; its pairs will be reported as unproven", t.ID, *specWall)
	}
	runCtx := ctx
	err = forEachTask(ctx, distinct, *workers, func(ctx context.Context, t model.Task) error {
		started := time.Now()
		path, err := specs.Ensure(ctx, t)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if r, ok := specs.Result(t.ID); ok && r.Attempts > 0 {
			logSynth("spec", t.ID, r, time.Since(started), err)
		}
		if err != nil {
			log.Printf("task %d: spec round 1 failed, retrying in the background while other tasks run: %v", t.ID, err)
			specWG.Add(1)
			go func() {
				defer specWG.Done()
				// The run's context, not forEachTask's: that one is
				// cancelled as soon as the first round is over.
				ensureSpec(runCtx, t)
			}()
			return nil
		}
		log.Printf("task %d: spec %s", t.ID, path)
		close(specReady[t.ID])
		return nil
	})
	if err != nil {
		return err
	}
	gate.ValidatorFor = specs.Cached
	gate.Validate = spec.Validate
	opts.SpecFor = specs.Cached

	// The judge is the final validator. When it calls an input INVALID_TEST
	// the spec accepted something the statement forbids, so the task's
	// submissions pause, the spec is re-synthesised with the rejected bytes
	// as the failure to diagnose, every stored candidate of the task is
	// re-validated against the corrected spec, and only then do submissions
	// resume. Without this, one missed promise burns one submission per
	// pair per cycle (task 4 of the final: 6 INVALID_TEST in two minutes).
	var repairMu sync.Mutex
	repairing := map[int]bool{}
	byID := map[int]model.Task{}
	for _, t := range distinct {
		byID[t.ID] = t
	}
	onInvalidTest = func(taskID int, pair, inputSHA string) {
		t, ok := byID[taskID]
		if !ok {
			return
		}
		holdTask(taskID, "judge: INVALID_TEST on "+pair)
		repairMu.Lock()
		if repairing[taskID] {
			repairMu.Unlock()
			return
		}
		repairing[taskID] = true
		repairMu.Unlock()
		specWG.Add(1)
		go func() {
			defer specWG.Done()
			defer func() {
				repairMu.Lock()
				delete(repairing, taskID)
				repairMu.Unlock()
			}()
			input := ""
			if c, found := candidateBySHA(st, taskID, inputSHA); found {
				if raw, rerr := os.ReadFile(c.InputPath); rerr == nil {
					input = string(raw)
				}
			}
			log.Printf("task %d: judge rejected %s as INVALID_TEST; submissions paused, spec being repaired", taskID, pair)
			f := spec.Failure{Time: time.Now(), Source: "judge", Case: "judge validator: INVALID_TEST",
				Want: "the judge's validator accepts every input this spec generates; it rejected this one, so the spec misses a statement promise (re-read the numbered promises and the input format) or mis-reads the format",
				Got:  "INVALID_TEST for " + pair, Input: input}
			deadline := time.Now().Add(*specWall)
			for round := 1; ctx.Err() == nil && time.Now().Before(deadline); round++ {
				path, err := specs.Resynth(ctx, t, f)
				if ctx.Err() != nil {
					return
				}
				if err == nil {
					log.Printf("task %d: spec repaired after judge rejection: %s", taskID, path)
					break
				}
				log.Printf("task %d: spec repair round %d failed: %v", taskID, round, err)
			}
			current := specs.Cached(t)
			if current == "" {
				log.Printf("task %d: no spec after repair; submissions stay paused", taskID)
				return
			}
			dropped := 0
			_ = st.Rewrite(taskID, func(c model.Candidate) (model.Candidate, bool) {
				if !c.Accepted && !c.Fallback {
					return c, true
				}
				ok, _, verr := spec.Validate(ctx, current, c.InputPath)
				if verr != nil || !ok {
					dropped++
					return c, false
				}
				return c, true
			})
			log.Printf("task %d: re-validated stored candidates against the repaired spec, dropped %d; submissions resumed", taskID, dropped)
			releaseTask(taskID)
		}()
	}

	serverCtx, stopServerWatch := context.WithCancel(ctx)
	defer stopServerWatch()
	if lifecycle != nil {
		go func() {
			ticker := time.NewTicker(time.Second)
			defer ticker.Stop()
			for {
				select {
				case <-serverCtx.Done():
					return
				case <-ticker.C:
					syncServerStatus()
				}
			}
		}()
	}

	// One fuzzer goroutine per task with a spec. Pair workers of that task
	// wait for its head start before the first model call; the fuzzer keeps
	// running in the background until the run ends or every pair is proven.
	ready := map[int]chan struct{}{}
	var fuzzWG sync.WaitGroup
	fuzzCtx, stopFuzz := context.WithCancel(ctx)
	defer stopFuzz()
	var fuzzer *fuzz.Fuzzer
	if *useFuzz {
		fuzzer = &fuzz.Fuzzer{Spec: specs, Gate: gate, Store: st, Sched: scheduler, WorkDir: workDir,
			MaxInputs: *fuzzMax, MaxWall: *budget, HeadStart: *fuzzHead, Resynth: specs.Resynth, Logf: log.Printf,
			Solved: func(taskID int, target string) bool {
				return lifecycle != nil && lifecycle.IsSolved(taskID, target)
			}}
		opts.FuzzStatus = func(t model.Task, target model.Solution) *prompts.FuzzStatus {
			return fuzzer.Status(t.ID).Snapshot(target.Name)
		}
	}
	for _, j := range jobs {
		if _, ok := ready[j.t.ID]; ok {
			continue
		}
		ch := make(chan struct{})
		ready[j.t.ID] = ch
		if fuzzer == nil {
			close(ch)
			continue
		}
		fuzzWG.Add(1)
		go func(t model.Task) {
			defer fuzzWG.Done()
			// The fuzzer needs the spec; it starts when the spec lands.
			select {
			case <-specReady[t.ID]:
			case <-fuzzCtx.Done():
				close(ch)
				return
			}
			fuzzer.Run(fuzzCtx, t, ch)
		}(j.t)
	}

	log.Printf("running %d pairs with %d workers, %d slots (%d reserved for the model), fuzz=%v, model %s",
		len(jobs), *workers, scheduler.Slots(), scheduler.Reserve(), fuzzer != nil, client.Model())

	sem := make(chan struct{}, *workers)
	var wg sync.WaitGroup
	var mu sync.Mutex
	confirmed, candidates, failed := 0, 0, 0
	var inTok, outTok int
	var hinted int
	started := time.Now()
	for _, j := range jobs {
		wg.Add(1)
		go func(j job) {
			defer wg.Done()
			// The pair needs its task's spec (gate validation) and then
			// the fuzzer's head start.
			select {
			case <-specReady[j.t.ID]:
			case <-ctx.Done():
				return
			}
			select {
			case <-ready[j.t.ID]:
			case <-ctx.Done():
				return
			}
			sem <- struct{}{}
			defer func() { <-sem }()
			res := pipeline.RunPair(ctx, opts, j.t, j.sol)
			mu.Lock()
			defer mu.Unlock()
			if res.Found {
				confirmed++
			}
			if res.CandidateReady {
				candidates++
			}
			if !res.Found && !res.CandidateReady {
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
			log.Printf("progress: server hacks %d, new local candidates %d, no candidate %d of %d", confirmed, candidates, failed, len(jobs))
		}(j)
	}
	wg.Wait()
	// The model workers are done; the fuzzer keeps the spare slots busy on
	// the pairs that are still open until its own bounds end it.
	fuzzWG.Wait()
	stopFuzz()
	specWG.Wait()
	drainSubmissions()

	fuzzProofs := 0
	if fuzzer != nil {
		summary := map[string]any{}
		for id, ch := range ready {
			_ = ch
			st := fuzzer.Status(id)
			produced, accepted, proofs := st.Counts()
			fuzzProofs += proofs
			summary[strconv.Itoa(id)] = map[string]any{"produced": produced, "accepted": accepted, "proofs": proofs, "summary": st.Summary()}
			log.Printf("fuzz %d: %s", id, st.Summary())
		}
		_ = writeJSON(filepath.Join(breakersDir, "fuzz-status.json"), summary)
	}

	log.Printf("done: server hacks %d, new local candidates %d, no candidate %d, tokens %d in / %d out, wall %s, pairs with diagnostics shown %d, lint=%v, fuzz candidates during the run %d",
		confirmed, candidates, failed, inTok, outTok, time.Since(started).Round(time.Second), hinted, *lint, fuzzProofs)
	return nil
}

// cmdSpec synthesises (or re-validates) the bidirectional C++ spec of one task.
func cmdSpec(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("spec", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory")
	taskID := fs.Int("task", 0, "problem id")
	fresh := fs.Bool("fresh", false, "discard a cached spec and synthesise again")
	useArbiter := fs.Bool("arbiter", true, "add an LLM reviewer after the mechanical floor")
	attempts := fs.Int("attempts", 3, "full writer/floor attempts for spec synthesis")
	out := fs.String("out", "", "spec directory, default <dir>/specs")
	fs.Parse(args)
	if *attempts < 1 {
		return fmt.Errorf("attempts must be positive")
	}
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
	sdir := filepath.Join(*dir, "specs")
	if *out != "" {
		sdir = *out
	}
	ss := &spec.Synth{LLM: client, Runner: local, Dir: sdir, Logf: log.Printf, MaxAttempts: *attempts}
	if *useArbiter {
		ss.Arbiter = &arbiter.LLM{Client: client, Logf: log.Printf}
	}
	if *fresh {
		if err := ss.Clear(task.ID); err != nil {
			return err
		}
	}
	started := time.Now()
	path, err := ss.Ensure(ctx, *task)
	logSynth("spec", task.ID, ss.LastResult, time.Since(started), err)
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
}

// appendJSONL appends one record to a JSONL file, creating it as needed.
func appendJSONL(path string, v any) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	f.Write(append(raw, '\n'))
}

func readClip(path string, n int) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	if len(raw) > n {
		return string(raw[:n]) + "…"
	}
	return string(raw)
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

// forEachTask calls fn for every task concurrently, at most workers at once.
// The first error cancels the context of the remaining calls and is returned;
// a cancelled parent context takes precedence and yields ctx.Err().
func forEachTask(ctx context.Context, tasks []model.Task, workers int, fn func(context.Context, model.Task) error) error {
	if workers < 1 {
		workers = 1
	}
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, workers)
	var wg sync.WaitGroup
	var once sync.Once
	var first error
	for _, t := range tasks {
		wg.Add(1)
		go func(t model.Task) {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-runCtx.Done():
				return
			}
			defer func() { <-sem }()
			if err := fn(runCtx, t); err != nil {
				once.Do(func() {
					first = err
					cancel()
				})
			}
		}(t)
	}
	wg.Wait()
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return first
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
	ss := &spec.Synth{Runner: local, Dir: filepath.Join(*dir, "specs")}
	gate := &verify.Gate{Runner: local, MinMargin: verify.MinMarginFromEnv(), CheckerFor: synth.Cached,
		ValidatorFor: ss.Cached, Validate: spec.Validate}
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
	runDir := *dir
	if *label != "" {
		runDir = filepath.Join(*dir, "exp", *label)
	}
	breakersDir := filepath.Join(runDir, "breakers")
	serverView, err := submit.NewTracker(filepath.Join(runDir, "submissions")).View()
	if err != nil {
		return fmt.Errorf("read server submission state: %w", err)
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
	fuzzStatus := map[string]map[string]any{}
	if raw, err := os.ReadFile(filepath.Join(breakersDir, "fuzz-status.json")); err == nil {
		_ = json.Unmarshal(raw, &fuzzStatus)
	}
	total, totalFuzz, totalServer := 0, 0, 0
	for id := 1; id <= 10; id++ {
		m := byTask[id]
		total += len(m)
		nfuzz, serverHacked := 0, 0
		for name := range m {
			if serverView.Hacked(model.SubmissionPair(id, name)) {
				serverHacked++
			}
		}
		totalServer += serverHacked
		for _, c := range m {
			if strings.HasPrefix(c.Strategy, "fuzz:") {
				nfuzz++
			}
		}
		totalFuzz += nfuzz
		fmt.Printf("task %2d: %d/5 server hacks; %d/5 local candidates (%d by fuzzer)", id, serverHacked, len(m), nfuzz)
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
		if fs, ok := fuzzStatus[strconv.Itoa(id)]; ok {
			fmt.Printf("  [fuzz: %v produced, %v reference-accepted, %v local candidates in the last run]", fs["produced"], fs["accepted"], fs["proofs"])
		}
		fmt.Println()
	}
	fmt.Printf("total: %d/50 server hacks; %d/50 local candidates (%d by the fuzzer, %d by model strategies incl. cross-gate)\n", totalServer, total, totalFuzz, total-totalFuzz)
	if fbs, err := st.Fallbacks(); err == nil && len(fbs) > 0 {
		byPair := map[string]model.Candidate{}
		for _, c := range fbs {
			k := model.SubmissionPair(c.TaskID, c.Target)
			if cur, ok := byPair[k]; !ok || c.Score > cur.Score {
				byPair[k] = c
			}
		}
		fmt.Printf("near-miss fallbacks kept for %d pairs:", len(byPair))
		for _, k := range sortedKeysC(byPair) {
			c := byPair[k]
			fmt.Printf(" %s(%s, %s)", k, c.Strategy, strings.TrimPrefix(c.Reject, "fallback: "))
		}
		fmt.Println()
	}
	fmt.Println()

	// Contribution of each strategy and diagnosed bug class to local candidates,
	// plus their cost. Only the server counters above are final hack results.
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
			if !c.Accepted && c.Strategy == "none" && !serverView.Hacked(model.SubmissionPair(id, c.Target)) {
				missedByClass[c.BugClass]++
			}
		}
	}
	fmt.Println("local candidates by model strategy:")
	for _, k := range sortedKeys(byStrategy) {
		if !strings.HasPrefix(k, "fuzz:") {
			fmt.Printf("  %-22s %d\n", k, byStrategy[k])
		}
	}
	fmt.Println("local candidates by fuzzer profile:")
	for _, k := range sortedKeys(byStrategy) {
		if strings.HasPrefix(k, "fuzz:") {
			fmt.Printf("  %-22s %d\n", strings.TrimPrefix(k, "fuzz:"), byStrategy[k])
		}
	}
	fmt.Println("local candidates by diagnosed bug class:")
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
		fmt.Printf("cost per local candidate: %d in / %d out tokens, %.0fs wall (pairs with recorded usage; fuzz and cross candidates cost 0 tokens)\n",
			tokIn/int64(proofs), tokOut/int64(proofs), float64(elapsed)/1000/float64(proofs))
	}
	if model := proofs - totalFuzz; model > 0 {
		fmt.Printf("cost per model candidate: %d in / %d out tokens\n", tokIn/int64(model), tokOut/int64(model))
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

func sortedKeysC(m map[string]model.Candidate) []string {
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

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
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
	os.MkdirAll(filepath.Join(*dir, "tmp"), 0o755)
	synth := &checker.Synth{Runner: local, Dir: filepath.Join(*dir, "checkers"), Logf: log.Printf}
	log.Printf("python: %s", runner.PythonPath())
	kept, demoted := 0, 0
	for _, t := range tasks {
		if len(sel) > 0 && !sel[t.ID] {
			continue
		}
		gate := &verify.Gate{Runner: local, MinMargin: verify.MinMarginFromEnv(), CheckerFor: synth.Cached}
		ss := &spec.Synth{Runner: local, Dir: filepath.Join(*dir, "specs")}
		gate.ValidatorFor, gate.Validate = ss.Cached, spec.Validate
		if gate.ValidatorFor(t) == "" {
			log.Printf("task %d: no cached C++ spec; candidates will be demoted", t.ID)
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

// cmdJudge replays the contest judge on saved countertests: same verdict
// vocabulary, no margin, single run. With -serve it answers the cabinet's
// submission endpoint locally.
func cmdJudge(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("judge", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory")
	in := fs.String("in", "", "a .in file, a .zip, or a directory of .in files")
	serve := fs.String("serve", "", "listen address for the local cabinet, e.g. :8714")
	fs.Parse(args)
	if *in == "" && *serve == "" {
		return fmt.Errorf("one of -in or -serve is required")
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
	local := runner.NewLocal(filepath.Join(*dir, "build"), filepath.Join(*dir, "tmp"))
	if err := os.MkdirAll(filepath.Join(*dir, "tmp"), 0o755); err != nil {
		return err
	}
	specs := &spec.Synth{Runner: local, Dir: filepath.Join(*dir, "specs")}
	checkers := &checker.Synth{Runner: local, Dir: filepath.Join(*dir, "checkers")}
	j := &judge.Judge{
		Tasks:        tasks,
		Runner:       local,
		ValidatorFor: specs.Cached,
		Validate:     spec.Validate,
		CheckerFor:   checkers.Cached,
		Dir:          filepath.Join(*dir, "judge"),
	}

	if *serve != "" {
		srv := &judge.Server{Judge: j}
		log.Printf("local judge on %s: POST /submissions (multipart field archive), GET /submissions/{id}; POST/GET /api/v1/submissions for the submit client", *serve)
		httpSrv := &http.Server{Addr: *serve, Handler: srv.Handler()}
		go func() { <-ctx.Done(); httpSrv.Shutdown(context.Background()) }()
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			return err
		}
		return nil
	}

	var results []judge.Result
	st, err := os.Stat(*in)
	if err != nil {
		return err
	}
	switch {
	case st.IsDir():
		entries, err := os.ReadDir(*in)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".in") {
				continue
			}
			raw, err := os.ReadFile(filepath.Join(*in, e.Name()))
			if err != nil {
				return err
			}
			results = append(results, j.File(ctx, e.Name(), raw))
		}
	case strings.HasSuffix(strings.ToLower(*in), ".zip"):
		raw, err := os.ReadFile(*in)
		if err != nil {
			return err
		}
		results, err = j.Zip(ctx, raw)
		if err != nil {
			return err
		}
	default:
		raw, err := os.ReadFile(*in)
		if err != nil {
			return err
		}
		results = append(results, j.File(ctx, filepath.Base(*in), raw))
	}
	hacks := 0
	for _, r := range results {
		line := fmt.Sprintf("%-8s %-22s %s", r.Pair, r.Verdict, r.Detail)
		if r.Uncertain != "" {
			line += " [uncertain: " + r.Uncertain + "]"
		}
		fmt.Println(line)
		if r.Verdict == judge.VerdictHack || r.Verdict == judge.VerdictHackTL {
			hacks++
		}
	}
	fmt.Printf("hacked %d of %d\n", hacks, len(results))
	return nil
}

// candidateBySHA finds a stored candidate of a task by the SHA-256 of its
// input bytes, which is how the submission state identifies inputs.
func candidateBySHA(st *store.Store, taskID int, sha string) (model.Candidate, bool) {
	all, err := st.LoadAll(taskID)
	if err != nil {
		return model.Candidate{}, false
	}
	for _, c := range all {
		if c.InputSHA == sha {
			return c, true
		}
		raw, rerr := os.ReadFile(c.InputPath)
		if rerr != nil {
			continue
		}
		sum := sha256.Sum256(raw)
		if hex.EncodeToString(sum[:]) == sha {
			return c, true
		}
	}
	return model.Candidate{}, false
}
