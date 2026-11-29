// baseline is the "one request to the model" reference point required by the
// contest rubric. For every pair it asks the model once for a countertest and
// pushes the answer through the same gate as the full system, so the two numbers
// are comparable.
//
//	go run ./eval/baseline.go -tasks 1,2 -out data/baseline
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hackagent/internal/checker"
	"hackagent/internal/fetch"
	"hackagent/internal/llm"
	"hackagent/internal/model"
	"hackagent/internal/runner"
	"hackagent/internal/spec"
	"hackagent/internal/store"
	"hackagent/internal/verify"
)

func main() {
	dir := flag.String("dir", "data", "data directory")
	out := flag.String("out", "data/baseline", "where to store baseline records")
	taskIDs := flag.String("tasks", "", "comma separated problem ids")
	flag.Parse()
	log.SetFlags(log.Ltime)

	loadEnv(".env.local")
	tasks, err := fetch.LoadManifest(*dir)
	if err != nil {
		log.Fatal(err)
	}
	// Same answer modes and same checkers as the full system, so the two
	// numbers differ only in what the model is asked to do.
	if raw, err := os.ReadFile(filepath.Join(*dir, "answer-modes.json")); err == nil {
		modes := map[int]string{}
		if json.Unmarshal(raw, &modes) == nil {
			for i := range tasks {
				if m, ok := modes[tasks[i].ID]; ok {
					tasks[i].AnswerMode = model.AnswerMode(m)
				}
			}
		}
	}
	cfg := llm.FromEnv()
	if cfg.APIKey == "" {
		log.Fatalf("no api key for profile %s", cfg.Name)
	}
	client := llm.New(cfg, nil)
	st, err := store.Open(*out)
	if err != nil {
		log.Fatal(err)
	}
	local := runner.NewLocal(filepath.Join(*dir, "build"), os.TempDir())
	synth := &checker.Synth{Runner: local, Dir: filepath.Join(*dir, "checkers")}
	specs := &spec.Synth{Runner: local, Dir: filepath.Join(*dir, "specs")}
	gate := &verify.Gate{Runner: local, MinMargin: verify.MinMarginFromEnv(), CheckerFor: synth.Cached,
		ValidatorFor: specs.Cached, Validate: spec.Validate}

	sel := map[int]bool{}
	for _, p := range strings.Split(*taskIDs, ",") {
		var n int
		if _, err := fmt.Sscanf(strings.TrimSpace(p), "%d", &n); err == nil {
			sel[n] = true
		}
	}
	ctx := context.Background()
	proven := 0
	total := 0
	for _, t := range tasks {
		if len(sel) > 0 && !sel[t.ID] {
			continue
		}
		for _, w := range t.Wrong {
			total++
			ok, why := one(ctx, client, gate, st, t, w)
			if ok {
				proven++
			}
			log.Printf("[%s] proven=%v %s", w.Name, ok, why)
		}
	}
	log.Printf("baseline: %d/%d proven", proven, total)
}

func one(ctx context.Context, client *llm.Client, gate *verify.Gate, st *store.Store, t model.Task, w model.Solution) (bool, string) {
	prompt := fmt.Sprintf(`You are given a programming problem and a wrong solution. Produce ONE input on which the wrong solution gives a wrong answer, crashes, or runs longer than %d ms of CPU.

Reply with the input file content only, inside a single fenced block tagged input. No explanation.

Problem:
%s

Wrong solution (%s):
`+"```\n%s\n```", t.Limits.TLMS, t.Statement, w.Lang, w.Source)
	resp, err := client.Complete(ctx, []llm.Message{{Role: "user", Content: prompt}})
	if err != nil {
		return false, "llm: " + err.Error()
	}
	body := extract(resp.Content)
	if strings.TrimSpace(body) == "" {
		return false, "no input block in the answer"
	}
	dir, err := os.MkdirTemp("", "baseline-")
	if err != nil {
		return false, err.Error()
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "in.txt")
	if err := os.WriteFile(in, []byte(body), 0o644); err != nil {
		return false, err.Error()
	}
	res, err := gate.Check(ctx, t, w, in, "baseline_single_request", dir)
	if err != nil {
		return false, "gate: " + err.Error()
	}
	c := res.Candidate
	c.Accepted = res.Accepted
	c.Reject = res.Reason
	c.CreatedAt = time.Now()
	if res.Accepted {
		keep := filepath.Join(st.Dir, "inputs")
		os.MkdirAll(keep, 0o755)
		dst := filepath.Join(keep, w.Name+"-"+c.InputSHA+".in")
		raw, _ := os.ReadFile(c.InputPath)
		os.WriteFile(dst, raw, 0o644)
		c.InputPath = dst
	}
	st.Append(c)
	if res.Accepted {
		return true, fmt.Sprintf("%s margin=%.2f", c.Evidence.TargetVerdict, c.Evidence.Margin)
	}
	return false, res.Reason
}

func extract(s string) string {
	for _, tag := range []string{"```input", "```text", "```"} {
		i := strings.Index(s, tag)
		if i < 0 {
			continue
		}
		rest := s[i+len(tag):]
		if nl := strings.Index(rest, "\n"); nl >= 0 {
			rest = rest[nl+1:]
		}
		if j := strings.Index(rest, "```"); j >= 0 {
			return rest[:j]
		}
		return rest
	}
	return s
}

func loadEnv(path string) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	for _, ln := range strings.Split(string(raw), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(ln), "=")
		if !ok || strings.HasPrefix(k, "#") {
			continue
		}
		if os.Getenv(k) == "" {
			os.Setenv(k, v)
		}
	}
	if os.Getenv("NESTOR_TOKEN") == "" {
		if b, err := os.ReadFile(os.Getenv("HOME") + "/.dp/access_token.json"); err == nil && len(b) > 0 {
			// Best effort only; the token script in the CLI does the real work.
			_ = b
		}
	}
}
