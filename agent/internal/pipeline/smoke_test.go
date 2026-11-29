package pipeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hackagent/internal/llm"
	"hackagent/internal/model"
	"hackagent/internal/runner"
	"hackagent/internal/spec"
	"hackagent/internal/store"
	"hackagent/internal/verify"
)

// TestSmokeAgainstRealModel is a manual end-to-end check: a real model, real
// Python and C++ child processes, a real gate. It is skipped unless HACK_SMOKE
// is set, because it spends contest quota.
//
//	HACK_SMOKE=1 go test ./internal/pipeline -run TestSmoke -v -timeout 900s
func TestSmokeAgainstRealModel(t *testing.T) {
	if os.Getenv("HACK_SMOKE") == "" {
		t.Skip("set HACK_SMOKE=1 to run against a real model")
	}
	dir := os.Getenv("HACK_SMOKE_DIR")
	if dir == "" {
		dir = "../../data-smoke"
	}
	raw, err := os.ReadFile(filepath.Join(dir, "tasks", "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	var tasks []model.Task
	if err := json.Unmarshal(raw, &tasks); err != nil {
		t.Fatal(err)
	}
	if len(tasks) == 0 || len(tasks[0].Wrong) == 0 {
		t.Fatal("fixture has no pairs")
	}
	task := tasks[0]

	cfg := llm.FromEnv()
	if cfg.APIKey == "" {
		t.Fatalf("no api key for profile %s", cfg.Name)
	}
	client := llm.New(cfg, nil)
	st, err := store.Open(filepath.Join(t.TempDir(), "breakers"))
	if err != nil {
		t.Fatal(err)
	}
	local := runner.NewLocal(filepath.Join(dir, "build"), os.TempDir())
	specs := &spec.Synth{LLM: client, Runner: local, Dir: filepath.Join(dir, "specs")}
	if _, err := specs.Ensure(context.Background(), task); err != nil {
		t.Fatalf("mandatory C++ spec: %v", err)
	}
	opts := &Options{
		WorkDir: filepath.Join(dir, "work"),
		Gate: &verify.Gate{Runner: local, MinMargin: 1.4,
			ValidatorFor: specs.Cached, Validate: spec.Validate},
		SpecFor:       specs.Cached,
		Store:         st,
		LLM:           client,
		MaxSeeds:      3,
		Rounds:        1,
		MaxStrategies: 1,
		PairBudget:    6 * time.Minute,
		Logf:          t.Logf,
	}
	res := RunPair(context.Background(), opts, task, task.Wrong[0])
	t.Logf("result: %+v, model calls: %d", res, client.Calls())
	if res.Err != nil {
		t.Fatalf("run failed: %v", res.Err)
	}
}
