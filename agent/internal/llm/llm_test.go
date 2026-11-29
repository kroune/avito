package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCompleteParsesUsageAndSendsAuth(t *testing.T) {
	var gotAuth, gotBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		raw, _ := io.ReadAll(r.Body)
		gotBody = string(raw)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"m","choices":[{"message":{"content":"hello"}}],"usage":{"prompt_tokens":11,"completion_tokens":3}}`)
	}))
	defer srv.Close()

	c := New(Config{BaseURL: srv.URL, Model: "m", APIKey: "secret", MaxTokens: 100}, nil)
	resp, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "hi"}})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Content != "hello" || resp.Usage.InputTokens != 11 || resp.Usage.OutputTokens != 3 {
		t.Fatalf("response %+v", resp)
	}
	if gotAuth != "Bearer secret" {
		t.Fatalf("auth header %q", gotAuth)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(gotBody), &body); err != nil {
		t.Fatal(err)
	}
	if body["model"] != "m" || body["max_tokens"].(float64) != 100 {
		t.Fatalf("request body %v", body)
	}
}

func TestCustomHeaderProfile(t *testing.T) {
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Get("Nestor-Token")
		io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL, Model: "m", APIKey: "tok", HeaderName: "Nestor-Token"}, nil)
	if _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}); err != nil {
		t.Fatal(err)
	}
	if got != "tok" {
		t.Fatalf("custom header %q", got)
	}
}

func TestHTTPErrorIsReported(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(400)
		io.WriteString(w, "bad request")
	}))
	defer srv.Close()
	c := New(Config{BaseURL: srv.URL, Model: "m"}, nil)
	if _, err := c.Complete(context.Background(), []Message{{Role: "user", Content: "x"}}); err == nil {
		t.Fatal("expected an error")
	}
}

func TestBudgetBlocksAndPersists(t *testing.T) {
	dir := t.TempDir()
	b := &Budget{InPerHour: 100, OutPerHour: 100, InTotal: 1000, OutTotal: 1000, Path: filepath.Join(dir, "b.json")}
	if err := b.Acquire(context.Background(), 50, 10); err != nil {
		t.Fatal(err)
	}
	b.Settle(50, 10, 40, 5)
	in, out := b.Remaining()
	if in != 960 || out != 995 {
		t.Fatalf("remaining in=%d out=%d", in, out)
	}

	b2 := &Budget{InPerHour: 100, OutPerHour: 100, InTotal: 1000, OutTotal: 1000, Path: b.Path}
	if err := b2.Open(); err != nil {
		t.Fatal(err)
	}
	in2, _ := b2.Remaining()
	if in2 != 960 {
		t.Fatalf("state was not persisted: %d", in2)
	}

	// A reservation above the hourly cap must block, and the context must be
	// able to break the wait.
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	if err := b2.Acquire(ctx, 5000, 0); err == nil {
		t.Fatal("expected the acquire to be cut short")
	}

	// Stage exhaustion fails immediately instead of waiting forever.
	b3 := &Budget{InPerHour: 1 << 20, OutPerHour: 1 << 20, InTotal: 10, OutTotal: 10}
	if err := b3.Acquire(context.Background(), 100, 100); err == nil {
		t.Fatal("expected stage budget exhaustion")
	}
}

func TestFailedCallKeepsReservation(t *testing.T) {
	b := &Budget{InPerHour: 1000, OutPerHour: 1000, InTotal: 1000, OutTotal: 1000}
	b.Settle(100, 20, 0, 0) // unknown usage
	in, out := b.Remaining()
	if in != 900 || out != 980 {
		t.Fatalf("reservation was not kept: in=%d out=%d", in, out)
	}
}

func TestBudgetCapsFollowProfile(t *testing.T) {
	t.Setenv("HACK_LLM_PROFILE", "nessy")
	if b := BudgetFromEnv(); b.InPerHour < 1<<30 {
		t.Fatalf("development profile must not block: %d", b.InPerHour)
	}
	t.Setenv("HACK_LLM_PROFILE", "contest")
	if b := BudgetFromEnv(); b.InPerHour != 7_000_000 || b.InTotal != 9_500_000 {
		t.Fatalf("contest caps %+v", b)
	}
}

func TestFromEnvProfile(t *testing.T) {
	t.Setenv("HACK_LLM_PROFILE", "nessy")
	t.Setenv("NESTOR_TOKEN", "abc")
	cfg := FromEnv()
	if cfg.Name != "nessy" || cfg.HeaderName != "Nestor-Token" || cfg.APIKey != "abc" {
		t.Fatalf("cfg %+v", cfg)
	}
	t.Setenv("HACK_LLM_PROFILE", "")
	cfg = FromEnv()
	if cfg.Name != "contest" || cfg.Model != "Qwen/Qwen3-Coder-Next" {
		t.Fatalf("cfg %+v", cfg)
	}
	t.Setenv("HACK_TEAM_KEY", "hc_x")
	if got := FromEnv().APIKey; got != "hc_x" {
		t.Fatalf("team key %q", got)
	}
	_ = os.Getenv
}
