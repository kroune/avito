package agent

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"hackagent/internal/llm"
)

func TestStatusIsInjectedBeforeChangedModelTurn(t *testing.T) {
	type message struct {
		Role    string `json:"role"`
		Content string `json:"content"`
	}
	var mu sync.Mutex
	var requests [][]message
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Messages []message `json:"messages"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		mu.Lock()
		requests = append(requests, body.Messages)
		call := len(requests)
		mu.Unlock()
		content := "```tool\n{\"tool\":\"finish\",\"args\":{\"artifact\":\"x\"}}\n```"
		if call == 1 {
			content = "```tool\n{\"tool\":\"noop\",\"args\":{}}\n```"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": content}}},
			"usage":   map[string]any{"prompt_tokens": 1, "completion_tokens": 1},
		})
	}))
	defer srv.Close()

	var statusCalls int64
	loop := &Loop{
		LLM: llm.New(llm.Config{BaseURL: srv.URL, Model: "stub", MaxTokens: 100}, nil),
		Tools: []Tool{{Name: "noop", Run: func(context.Context, map[string]any) (string, error) {
			return "done", nil
		}}},
		Status: func() string {
			if atomic.AddInt64(&statusCalls, 1) == 1 {
				return "solved: 1-1"
			}
			return "solved: 1-1, 1-2"
		},
	}
	ev, err := NewSession(loop, "system", "attack 1-3").Step(context.Background())
	if err != nil || !ev.Finished {
		t.Fatalf("session failed: event=%+v err=%v", ev, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 2 {
		t.Fatalf("requests = %d, want 2", len(requests))
	}
	for i, want := range []string{"solved: 1-1", "solved: 1-1, 1-2"} {
		msgs := requests[i]
		if len(msgs) == 0 || msgs[len(msgs)-1].Content != want {
			t.Fatalf("request %d does not end with status %q: %+v", i+1, want, msgs)
		}
	}
}
