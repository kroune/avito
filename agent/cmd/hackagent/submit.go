package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"hackagent/internal/model"
	"hackagent/internal/pipeline"
	"hackagent/internal/store"
	"hackagent/internal/submit"
)

const defaultSubmissionServer = "https://hack-contest.hse-hack-club.ru"

func cmdSubmit(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("submit", flag.ExitOnError)
	dir := fs.String("dir", "data", "data directory containing breakers/")
	out := fs.String("out", filepath.Join(*dir, "submit"), "staging directory for submission inputs")
	state := fs.String("state", "", "submission state directory (default <dir>/submissions)")
	server := fs.String("server", submissionServerFromEnv(), "contest API origin")
	interval := fs.Duration("interval", 30*time.Second, "delay between submission cycles")
	once := fs.Bool("once", false, "export, poll and submit once, then exit")
	fs.Parse(args)
	if *interval <= 0 {
		return fmt.Errorf("interval must be positive")
	}
	token, err := submissionToken()
	if err != nil {
		return err
	}
	stateDir := *state
	if stateDir == "" {
		stateDir = filepath.Join(*dir, "submissions")
	}
	st, err := store.Open(filepath.Join(*dir, "breakers"))
	if err != nil {
		return err
	}
	service, err := submit.New(submit.Config{Server: *server, Token: token, InputDir: *out, StateDir: stateDir, AllowHTTP: allowHTTPSubmit()})
	if err != nil {
		return err
	}

	if *once {
		return submissionCycle(ctx, st, service)
	}
	return submissionWatch(ctx, st, service, *interval)
}

// onInvalidTest is called with the task id and the SHA-256 of an input the
// judge called INVALID_TEST. The run installs a handler that repairs the
// task's spec; `submit` alone only logs.
var onInvalidTest func(taskID int, pair, inputSHA string)

func submissionCycle(ctx context.Context, st *store.Store, service *submit.Service) error {
	report, err := service.Tick(ctx, func(view submit.QueueState) error {
		return prepareSubmissionInputs(st, service.InputDir(), view)
	})
	for _, verdict := range report.Verdicts {
		log.Printf("server verdict %s (%s): %s", verdict.Pair, verdict.SubmissionID, strings.Join(verdict.Statuses, ", "))
		if onInvalidTest != nil && slices.Contains(verdict.Statuses, submit.StatusInvalidTest) {
			if id, _, ok := strings.Cut(verdict.Pair, "-"); ok {
				if taskID, perr := strconv.Atoi(id); perr == nil {
					onInvalidTest(taskID, verdict.Pair, verdict.InputSHA256)
				}
			}
		}
	}
	if len(report.Submitted) > 0 {
		log.Printf("submitted %d input(s): %s", len(report.Submitted), strings.Join(report.Submitted, ", "))
	}
	if report.Pending > 0 {
		log.Printf("waiting for %d submission(s)", report.Pending)
	}
	return err
}

func submissionWatch(ctx context.Context, st *store.Store, service *submit.Service, interval time.Duration) error {
	if err := submissionCycle(ctx, st, service); err != nil && ctx.Err() == nil {
		log.Printf("submission cycle: %v", err)
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
			if err := submissionCycle(ctx, st, service); err != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				log.Printf("submission cycle: %v", err)
			}
		}
	}
}

func applyServerHacks(view submit.QueueState, tasks []model.Task, lifecycle *pipeline.Lifecycle) {
	if lifecycle == nil {
		return
	}
	for _, t := range tasks {
		for _, w := range t.Wrong {
			if view.Hacked(model.SubmissionPair(t.ID, w.Name)) {
				lifecycle.Proof(model.Candidate{TaskID: t.ID, Target: w.Name, Accepted: true})
			}
		}
	}
}

type submissionCandidate struct {
	candidate model.Candidate
	pair      string
	sha256    string
	data      []byte
}

// prepareSubmissionInputs selects one current input per pair. A pending input
// stays selected until its verdict arrives; a declined input is never selected
// again, so the next best locally verified candidate takes its place.
// taskHold lists tasks whose submissions are paused: the judge called one of
// their inputs INVALID_TEST, so the spec is wrong and every candidate it
// accepted is suspect until a corrected spec has re-validated them.
var taskHold sync.Map // task ID -> reason

func holdTask(taskID int, reason string) { taskHold.Store(taskID, reason) }
func releaseTask(taskID int)             { taskHold.Delete(taskID) }
func taskHeld(taskID int) bool {
	_, ok := taskHold.Load(taskID)
	return ok
}

func prepareSubmissionInputs(st *store.Store, out string, view submit.QueueState) error {
	all, err := st.Accepted()
	if err != nil {
		return err
	}
	all = slices.DeleteFunc(all, func(c model.Candidate) bool { return taskHeld(c.TaskID) })
	// A pair whose model attack has ended without a proof is allowed its best
	// near miss. While the attack is still running, only proofs go out, so a
	// fallback never pre-empts a proof that may arrive a minute later.
	fallbacks, err := st.Fallbacks()
	if err != nil {
		return err
	}
	hasProof := map[string]bool{}
	for _, c := range all {
		hasProof[model.SubmissionPair(c.TaskID, c.Target)] = true
	}
	for _, c := range fallbacks {
		pair := model.SubmissionPair(c.TaskID, c.Target)
		if hasProof[pair] || !st.Finished(c.TaskID, c.Target) || taskHeld(c.TaskID) {
			continue
		}
		all = append(all, c)
	}
	byPair := map[string][]submissionCandidate{}
	for _, c := range all {
		raw, err := os.ReadFile(c.InputPath)
		if err != nil {
			return fmt.Errorf("read candidate %s: %w", c.InputPath, err)
		}
		sum := sha256.Sum256(raw)
		pair := model.SubmissionPair(c.TaskID, c.Target)
		byPair[pair] = append(byPair[pair], submissionCandidate{
			candidate: c, pair: pair, sha256: hex.EncodeToString(sum[:]), data: raw,
		})
	}
	selected := make([]submissionCandidate, 0, len(byPair))
	for pair, candidates := range byPair {
		if view.Hacked(pair) {
			continue
		}
		sort.Slice(candidates, func(i, j int) bool {
			if candidates[i].candidate.Score != candidates[j].candidate.Score {
				return candidates[i].candidate.Score > candidates[j].candidate.Score
			}
			if !candidates[i].candidate.CreatedAt.Equal(candidates[j].candidate.CreatedAt) {
				return candidates[i].candidate.CreatedAt.Before(candidates[j].candidate.CreatedAt)
			}
			return candidates[i].sha256 < candidates[j].sha256
		})
		pending := view.PendingSHA(pair)
		if pending != "" {
			for _, c := range candidates {
				if c.sha256 == pending {
					selected = append(selected, c)
					break
				}
			}
			continue
		}
		for _, c := range candidates {
			if !view.Tried(pair, c.sha256) {
				selected = append(selected, c)
				break
			}
		}
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	entries, err := os.ReadDir(out)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() && filepath.Ext(entry.Name()) == ".in" {
			if err := os.Remove(filepath.Join(out, entry.Name())); err != nil {
				return err
			}
		}
	}
	for _, c := range selected {
		if err := os.WriteFile(filepath.Join(out, c.pair+".in"), c.data, 0o644); err != nil {
			return err
		}
	}
	return nil
}

func submissionServerFromEnv() string {
	if server := strings.TrimSpace(os.Getenv("HACK_SERVER")); server != "" {
		return server
	}
	return defaultSubmissionServer
}

// allowHTTPSubmit permits plaintext HTTP submission endpoints, which only a
// local rehearsal against `judge -serve` needs. Production stays HTTPS-only.
func allowHTTPSubmit() bool {
	return os.Getenv("HACK_SUBMIT_ALLOW_HTTP") == "1"
}

func submissionToken() (string, error) {
	if token := strings.TrimSpace(os.Getenv("HACK_TOKEN")); token != "" {
		return token, nil
	}
	if token := strings.TrimSpace(os.Getenv("HACK_TEAM_KEY")); token != "" {
		return token, nil
	}
	if path := strings.TrimSpace(os.Getenv("HACK_TOKEN_FILE")); path != "" {
		raw, err := os.ReadFile(path)
		if err != nil {
			return "", fmt.Errorf("read HACK_TOKEN_FILE: %w", err)
		}
		if token := strings.TrimSpace(string(raw)); token != "" {
			return token, nil
		}
		return "", fmt.Errorf("HACK_TOKEN_FILE is empty")
	}
	return "", fmt.Errorf("set HACK_TOKEN, HACK_TEAM_KEY or HACK_TOKEN_FILE before submitting")
}
