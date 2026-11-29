// Package llm is a small OpenAI-compatible chat client with an explicit token
// budget governor.
//
// The governor exists because contest quotas are hourly and per-stage
// (250k input / 500k output per hour, 1.91M / 1.36M per stage), and the
// platform reserves quota with a margin before the call. Ignoring that turns a
// burst of parallel agents into a wall of 429s, which an agent loop interprets
// as a tool error and retries forever.
package llm

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Message is one chat message.
type Message struct {
	Role    string `json:"role"`
	Content string `json:"content"`
}

// Usage is what the provider reports.
type Usage struct {
	InputTokens  int `json:"prompt_tokens"`
	OutputTokens int `json:"completion_tokens"`
}

// Response is a parsed completion.
type Response struct {
	Content string
	// Reasoning carries the provider's reasoning_content when present. It is
	// recorded for post-run analysis and never fed back into the conversation.
	Reasoning string
	// FinishReason is the provider's stop reason: "stop", "length" when the
	// reply hit max_tokens, or whatever else the server says.
	FinishReason string
	Usage        Usage
	Model        string
	Raw          string
}

// Config describes one endpoint profile.
type Config struct {
	Name       string
	BaseURL    string // ends without /chat/completions
	Model      string
	APIKey     string // used as Bearer when HeaderName is empty
	HeaderName string // e.g. "Nestor-Token"
	Headers    map[string]string
	Timeout    time.Duration
	MaxTokens  int
}

// FromEnv builds the default profile: the contest model unless HACK_LLM_PROFILE
// selects another one. Profile "nessy" targets the local development model.
func FromEnv() Config {
	profile := os.Getenv("HACK_LLM_PROFILE")
	switch profile {
	case "nessy":
		c := Config{
			Name:       "nessy",
			BaseURL:    envOr("HACK_LLM_BASE", "https://code-completion-nestor.tcsbank.ru/api/v1/cli/openai-like/v1"),
			Model:      envOr("HACK_LLM_MODEL", "tgpt/deepseek-v4-flash-0731"),
			HeaderName: "Nestor-Token",
			Timeout:    300 * time.Second,
			// This endpoint exposes no reasoning channel, so the model reasons
			// in the visible content. Raising the cap to 12k did not help: the
			// analyses grew to 40k characters and were still cut before the
			// tool block. The cap stays moderate and the loop compresses a
			// cut-off reply so the waste is one turn, not the whole session.
			MaxTokens: envInt("HACK_LLM_MAX_TOKENS", 6144),
		}
		c.APIKey = os.Getenv("NESTOR_TOKEN")
		if c.APIKey == "" {
			c.APIKey = readTokenFile(os.Getenv("HACK_NESTOR_TOKEN_FILE"))
		}
		return c
	case "openai":
		return Config{
			Name:      "openai",
			BaseURL:   envOr("HACK_LLM_BASE", "https://api.openai.com/v1"),
			Model:     envOr("HACK_LLM_MODEL", "gpt-4o-mini"),
			APIKey:    os.Getenv("OPENAI_API_KEY"),
			Timeout:   180 * time.Second,
			MaxTokens: 8192,
		}
	default: // contest
		return Config{
			Name:      "contest",
			BaseURL:   envOr("HACK_LLM_BASE", "https://hack-contest.hse-hack-club.ru/v1"),
			Model:     envOr("HACK_LLM_MODEL", "Qwen/Qwen3-Coder-Next"),
			APIKey:    envOr("HACK_TEAM_KEY", ""),
			Timeout:   300 * time.Second,
			MaxTokens: envInt("HACK_LLM_MAX_TOKENS", 8192),
		}
	}
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func readTokenFile(path string) string {
	if path == "" {
		return ""
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

// Client is safe for concurrent use.
type Client struct {
	cfg    Config
	http   *http.Client
	budget *Budget

	mu    sync.Mutex
	calls int
}

// New builds a client. budget may be nil, in which case no limits are applied.
func New(cfg Config, budget *Budget) *Client {
	if cfg.Timeout == 0 {
		cfg.Timeout = 180 * time.Second
	}
	if cfg.MaxTokens == 0 {
		cfg.MaxTokens = 8192
	}
	return &Client{
		cfg:    cfg,
		http:   &http.Client{Timeout: cfg.Timeout},
		budget: budget,
	}
}

// Model returns the model id in use.
func (c *Client) Model() string { return c.cfg.Model }

// Calls returns how many successful calls were made.
func (c *Client) Calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

// Complete sends one chat completion request, waiting for budget when needed.
func (c *Client) Complete(ctx context.Context, msgs []Message) (Response, error) {
	maxOut := c.cfg.MaxTokens
	est := EstimateInput(msgs)
	if c.budget != nil {
		if err := c.budget.Acquire(ctx, est, maxOut); err != nil {
			return Response{}, err
		}
	}
	body := map[string]any{
		"model":       c.cfg.Model,
		"messages":    msgs,
		"max_tokens":  maxOut,
		"temperature": 0.3,
		"stream":      false,
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return Response{}, err
	}
	var lastErr error
	for attempt := 0; attempt < 8; attempt++ {
		if attempt > 0 {
			// A 5xx is transient and retried quickly; a 429 means the server-side
			// hourly window is full, and only waiting it out helps. The governor
			// paces below the published quota, so a 429 should be rare; when one
			// arrives anyway the wait is long enough for the window to move.
			wait := time.Duration(1<<attempt) * time.Second
			var se *statusError
			if errors.As(lastErr, &se) && se.Code == 429 {
				wait = 90 * time.Second
			}
			select {
			case <-ctx.Done():
				return Response{}, ctx.Err()
			case <-time.After(wait):
			}
		}
		resp, err := c.post(ctx, payload)
		if err != nil {
			lastErr = err
			var se *statusError
			if errors.As(err, &se) && (se.Code == 429 || se.Code >= 500) {
				continue
			}
			break
		}
		if c.budget != nil {
			c.budget.Settle(est, maxOut, resp.Usage.InputTokens, resp.Usage.OutputTokens)
		}
		c.mu.Lock()
		c.calls++
		c.mu.Unlock()
		return resp, nil
	}
	if c.budget != nil {
		// Failed calls still consume the reservation in our accounting, which
		// matches the platform's documented behaviour.
		c.budget.Settle(est, maxOut, 0, 0)
	}
	return Response{}, lastErr
}

type statusError struct {
	Code int
	Body string
}

func (e *statusError) Error() string {
	return fmt.Sprintf("llm: http %d: %s", e.Code, truncate(e.Body, 400))
}

func (c *Client) post(ctx context.Context, payload []byte) (Response, error) {
	url := strings.TrimRight(c.cfg.BaseURL, "/") + "/chat/completions"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return Response{}, err
	}
	req.Header.Set("Content-Type", "application/json")
	if c.cfg.HeaderName != "" {
		req.Header.Set(c.cfg.HeaderName, c.cfg.APIKey)
	} else if c.cfg.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.cfg.APIKey)
	}
	for k, v := range c.cfg.Headers {
		req.Header.Set(k, v)
	}
	res, err := c.http.Do(req)
	if err != nil {
		return Response{}, fmt.Errorf("llm: request: %w", err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 32<<20))
	if err != nil {
		return Response{}, err
	}
	if res.StatusCode/100 != 2 {
		return Response{}, &statusError{Code: res.StatusCode, Body: string(raw)}
	}
	var parsed struct {
		Model   string `json:"model"`
		Choices []struct {
			Message struct {
				Content          string           `json:"content"`
				ReasoningContent string           `json:"reasoning_content"`
				ToolCalls        []nativeToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage Usage `json:"usage"`
	}
	if err := json.Unmarshal(raw, &parsed); err != nil {
		return Response{}, fmt.Errorf("llm: decode: %w (body %.200s)", err, string(raw))
	}
	if len(parsed.Choices) == 0 {
		return Response{}, fmt.Errorf("llm: empty choices: %.400s", string(raw))
	}
	content := parsed.Choices[0].Message.Content
	// No tools are declared in the request, yet some servers still parse the
	// model's native tool markup out of the text and hand it back here. The
	// calls are rewritten into the text protocol so that the agent loop sees
	// exactly what it would have seen from a plain reply.
	for _, tc := range parsed.Choices[0].Message.ToolCalls {
		if tc.Function.Name == "" {
			continue
		}
		args := strings.TrimSpace(tc.Function.Arguments)
		if args == "" {
			args = "{}"
		}
		content += "\n```tool\n{\"tool\":" + strconv.Quote(tc.Function.Name) + ",\"args\":" + args + "}\n```\n"
	}
	return Response{
		Content:      content,
		Reasoning:    parsed.Choices[0].Message.ReasoningContent,
		FinishReason: parsed.Choices[0].FinishReason,
		Usage:        parsed.Usage,
		Model:        parsed.Model,
		Raw:          string(raw),
	}, nil
}

// EstimateInput is a cheap token estimate: bytes over three is close enough to
// the truth for mixed English, Russian and code, and always overestimates a
// little, which is the safe direction for a reservation.
func EstimateInput(msgs []Message) int {
	n := 0
	for _, m := range msgs {
		n += len(m.Content)
	}
	return n/3 + 16*len(msgs) + 32
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// Budget tracks token usage against hourly and per-stage caps. State is
// persisted so a restart does not silently reset the counters.
type Budget struct {
	mu sync.Mutex

	InPerHour  int
	OutPerHour int
	InTotal    int
	OutTotal   int

	Path string

	events []event // settled usage
	spent  usage
}

type usage struct {
	In  int
	Out int
}

type event struct {
	At  time.Time
	In  int
	Out int
}

// BudgetFromEnv reads caps from the environment, falling back to the published
// contest quotas.
func BudgetFromEnv() *Budget {
	// The published caps only bind the contest endpoint. Development endpoints
	// are still metered, so the same numbers can be compared, but they never
	// block.
	// Final-stage numbers from the team cabinet on 2026-11-29 (the online
	// stage had 250k/500k per hour and 1.9M/1.36M per stage). Override with
	// HACK_BUDGET_* when the cabinet shows something else.
	inHour, outHour, inTotal, outTotal := 7_000_000, 7_000_000, 9_500_000, 4_800_000
	if p := os.Getenv("HACK_LLM_PROFILE"); p != "" && p != "contest" {
		inHour, outHour, inTotal, outTotal = 1<<40, 1<<40, 1<<40, 1<<40
	}
	return &Budget{
		InPerHour:  envInt("HACK_BUDGET_IN_HOUR", inHour),
		OutPerHour: envInt("HACK_BUDGET_OUT_HOUR", outHour),
		InTotal:    envInt("HACK_BUDGET_IN_TOTAL", inTotal),
		OutTotal:   envInt("HACK_BUDGET_OUT_TOTAL", outTotal),
		Path:       os.Getenv("HACK_BUDGET_PATH"),
	}
}

// Open loads persisted state when Path is set.
func (b *Budget) Open() error {
	if b.Path == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(b.Path), 0o755); err != nil {
		return err
	}
	raw, err := os.ReadFile(b.Path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var st struct {
		Events []event `json:"events"`
		Spent  usage   `json:"spent"`
	}
	if err := json.Unmarshal(raw, &st); err != nil {
		return nil // a corrupt counter is not worth failing the run
	}
	b.events, b.spent = st.Events, st.Spent
	return nil
}

func (b *Budget) save() {
	if b.Path == "" {
		return
	}
	st := map[string]any{"events": b.events, "spent": b.spent}
	raw, err := json.Marshal(st)
	if err != nil {
		return
	}
	_ = os.WriteFile(b.Path, raw, 0o644)
}

// Acquire blocks until the reservation fits both the hourly and the total caps.
func (b *Budget) Acquire(ctx context.Context, in, out int) error {
	if b == nil {
		return nil
	}
	for {
		b.mu.Lock()
		b.trimLocked(time.Now())
		hourIn, hourOut := b.hourLocked()
		okIn := hourIn+in <= b.InPerHour && b.spent.In+in <= b.InTotal
		okOut := hourOut+out <= b.OutPerHour && b.spent.Out+out <= b.OutTotal
		if okIn && okOut {
			b.mu.Unlock()
			return nil
		}
		if b.spent.In+in > b.InTotal || b.spent.Out+out > b.OutTotal {
			b.mu.Unlock()
			return fmt.Errorf("llm: stage token budget exhausted (in %d/%d, out %d/%d)",
				b.spent.In, b.InTotal, b.spent.Out, b.OutTotal)
		}
		wait := b.waitLocked(in, out)
		b.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(wait):
		}
	}
}

// Settle records the real usage of a finished call.
func (b *Budget) Settle(reservedIn, reservedOut, usedIn, usedOut int) {
	if b == nil {
		return
	}
	if usedIn == 0 && usedOut == 0 {
		// Unknown usage keeps the reservation, as the platform documents.
		usedIn, usedOut = reservedIn, reservedOut
	}
	b.mu.Lock()
	b.events = append(b.events, event{At: time.Now(), In: usedIn, Out: usedOut})
	b.spent.In += usedIn
	b.spent.Out += usedOut
	b.trimLocked(time.Now())
	b.save()
	b.mu.Unlock()
}

// Remaining reports the stage budget left.
func (b *Budget) Remaining() (in, out int) {
	if b == nil {
		return 0, 0
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.InTotal - b.spent.In, b.OutTotal - b.spent.Out
}

func (b *Budget) trimLocked(now time.Time) {
	cut := now.Add(-time.Hour)
	i := 0
	for ; i < len(b.events); i++ {
		if b.events[i].At.After(cut) {
			break
		}
	}
	if i > 0 {
		b.events = append([]event(nil), b.events[i:]...)
	}
}

func (b *Budget) hourLocked() (in, out int) {
	for _, e := range b.events {
		in += e.In
		out += e.Out
	}
	return in, out
}

func (b *Budget) waitLocked(in, out int) time.Duration {
	// The oldest event that must expire before the reservation fits.
	hourIn, hourOut := b.hourLocked()
	needIn := hourIn + in - b.InPerHour
	needOut := hourOut + out - b.OutPerHour
	if needIn <= 0 && needOut <= 0 {
		return time.Second
	}
	var freedIn, freedOut int
	for _, e := range b.events {
		freedIn += e.In
		freedOut += e.Out
		if freedIn >= needIn && freedOut >= needOut {
			d := time.Until(e.At.Add(time.Hour)) + 500*time.Millisecond
			if d < time.Second {
				d = time.Second
			}
			return d
		}
	}
	return 30 * time.Second
}

func envInt(k string, def int) int {
	v := os.Getenv(k)
	if v == "" {
		return def
	}
	n := 0
	for _, r := range v {
		if r < '0' || r > '9' {
			return def
		}
		n = n*10 + int(r-'0')
	}
	return n
}

// nativeToolCall is the OpenAI-style tool call object some servers attach to
// a reply even when the request declared no tools.
type nativeToolCall struct {
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}
