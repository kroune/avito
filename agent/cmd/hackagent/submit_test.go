package main

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"testing"
	"time"

	"hackagent/internal/model"
	"hackagent/internal/pipeline"
	"hackagent/internal/store"
	"hackagent/internal/submit"
)

func TestPrepareSubmissionInputsFollowsServerState(t *testing.T) {
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "breakers"))
	if err != nil {
		t.Fatal(err)
	}
	inputA := filepath.Join(dir, "a.in")
	inputB := filepath.Join(dir, "b.in")
	inputC := filepath.Join(dir, "c.in")
	for path, body := range map[string]string{inputA: "A\n", inputB: "B\n", inputC: "C\n"} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []model.Candidate{
		{TaskID: 1, Target: "1-1", InputPath: inputA, InputSHA: "a", Score: 80, Accepted: true, CreatedAt: time.Now()},
		{TaskID: 1, Target: "1-1", InputPath: inputB, InputSHA: "b", Score: 90, Accepted: true, CreatedAt: time.Now()},
		{TaskID: 2, Target: "2-1", InputPath: inputC, InputSHA: "c", Score: 70, Accepted: true, CreatedAt: time.Now()},
	} {
		if err := st.Append(c); err != nil {
			t.Fatal(err)
		}
	}
	hash := func(body string) string {
		sum := sha256.Sum256([]byte(body))
		return hex.EncodeToString(sum[:])
	}
	stateDir := filepath.Join(dir, "state")
	view := func() submit.QueueState {
		v, err := submit.NewTracker(stateDir).View()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	writeState := func(entries map[string]map[string]any) {
		if err := writeJSON(filepath.Join(stateDir, "state.json"), map[string]any{"version": 1, "entries": entries}); err != nil {
			t.Fatal(err)
		}
	}
	entry := func(pair, hash, state string, verdicts ...string) map[string]any {
		return map[string]any{
			"pair": pair, "input_sha256": hash, "filename": pair + ".in",
			"submission_id": "id-" + hash[:4], "state": state, "verdicts": verdicts,
		}
	}
	out := filepath.Join(dir, "out")
	if err := prepareSubmissionInputs(st, out, view()); err != nil {
		t.Fatal(err)
	}
	assertInput := func(pair, want string) {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(out, pair+".in"))
		if err != nil {
			t.Fatal(err)
		}
		if string(raw) != want {
			t.Fatalf("%s contains %q, want %q", pair, raw, want)
		}
	}
	assertInput("1-1", "B\n")
	assertInput("2-1", "C\n")

	// A newly arrived higher-scoring candidate cannot displace PENDING, and an
	// already hacked pair disappears from the staging directory.
	writeState(map[string]map[string]any{
		"1-1": {hash("B\n"): entry("1-1", hash("B\n"), "PENDING")},
		"2-1": {hash("C\n"): entry("2-1", hash("C\n"), "DONE", submit.StatusHacked)},
	})
	if err := prepareSubmissionInputs(st, out, view()); err != nil {
		t.Fatal(err)
	}
	assertInput("1-1", "B\n")
	if _, err := os.Stat(filepath.Join(out, "2-1.in")); !os.IsNotExist(err) {
		t.Fatalf("hacked pair is still staged: %v", err)
	}

	// A declined candidate is not retried; the next local candidate is used.
	writeState(map[string]map[string]any{
		"1-1": {hash("B\n"): entry("1-1", hash("B\n"), "DONE", submit.StatusNotHacked)},
	})
	if err := prepareSubmissionInputs(st, out, view()); err != nil {
		t.Fatal(err)
	}
	assertInput("1-1", "A\n")

	writeState(map[string]map[string]any{
		"1-1": {hash("B\n"): entry("1-1", hash("B\n"), "DONE", submit.StatusHacked)},
	})
	if err := prepareSubmissionInputs(st, out, view()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(out, "1-1.in")); !os.IsNotExist(err) {
		t.Fatalf("server-hacked pair is still staged: %v", err)
	}

	lifecycle := pipeline.NewLifecycle()
	applyServerHacks(view(), []model.Task{{ID: 1, Wrong: []model.Solution{{Name: "1-1"}, {Name: "1-2"}}}}, lifecycle)
	if !lifecycle.IsSolved(1, "1-1") || lifecycle.IsSolved(1, "1-2") {
		t.Fatal("server HACKED was not propagated only to the matching solution")
	}
}
