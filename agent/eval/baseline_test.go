package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"hackagent/internal/llm"
	"hackagent/internal/model"
	"hackagent/internal/runner"
	"hackagent/internal/store"
	"hackagent/internal/verify"
)

type oversizedRunner struct{ calls int }

func (r *oversizedRunner) Prepare(context.Context, model.Solution) error { return nil }
func (r *oversizedRunner) Name() string                                  { return "baseline-fixture" }
func (r *oversizedRunner) Run(context.Context, runner.Spec) (model.RunResult, error) {
	r.calls++
	return model.RunResult{Verdict: model.VerdictOK, Stdout: "1"}, nil
}

func TestBaselineRejectsOversizedInputBeforeExecution(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"model": "fixture",
			"choices": []any{map[string]any{"message": map[string]any{
				"role": "assistant", "content": "```input\n12 34\n```",
			}}},
			"usage": map[string]any{"prompt_tokens": 1, "completion_tokens": 1},
		})
	}))
	defer srv.Close()
	client := llm.New(llm.Config{BaseURL: srv.URL, Model: "fixture", MaxTokens: 100}, nil)
	run := &oversizedRunner{}
	gate := &verify.Gate{Runner: run,
		ValidatorFor: func(model.Task) string { return "/fixture/task.spec" },
		Validate: func(context.Context, string, string) (bool, string, error) {
			return true, "ok", nil
		}}
	st, err := store.Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	task := model.Task{ID: 1, AnswerMode: model.AnswerUnique,
		Limits:  model.Limits{TimeMS: 1000, TLMS: 2000, MaxInputB: 5},
		Correct: model.Solution{Name: "1-correct", Lang: "py"}}
	target := model.Solution{Name: "1-1", Lang: "py"}
	ok, reason := one(context.Background(), client, gate, st, task, target)
	if ok || !strings.Contains(reason, "statement limit is 5") {
		t.Fatalf("baseline oversized result ok=%v reason=%q", ok, reason)
	}
	if run.calls != 0 {
		t.Fatalf("oversized baseline input executed %d solutions", run.calls)
	}
	accepted, err := st.Accepted()
	if err != nil || len(accepted) != 0 {
		t.Fatalf("baseline oversized input produced a local acceptance: %+v, %v", accepted, err)
	}
}
