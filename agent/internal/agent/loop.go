// Package agent runs the "LLM with an environment" loop: a chat model that can
// read and write files and run shell commands inside a scratch directory.
//
// The protocol is deliberately text based instead of native function calling,
// because the contest proxy may not expose tool calls for the hosted model, and
// the same loop must work against any OpenAI-compatible endpoint.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"hackagent/internal/llm"
)

// Tool is one callable capability handed to the model.
type Tool struct {
	Name string
	Desc string
	Run  func(ctx context.Context, args map[string]any) (string, error)
}

// Loop is the reusable configuration of an agent.
type Loop struct {
	LLM            *llm.Client
	Tools          []Tool
	MaxTurns       int           // tool turns per Step, default 10
	MaxWall        time.Duration // wall clock per Step, default 6 minutes
	MaxResultChars int           // truncation of tool output, default 6000
	// MaxCallsPerTurn bounds the tool calls executed from one reply; the
	// rest are reported as skipped. Default 8. A reply with dozens of bash
	// blocks once produced a 241k-character result that was then re-sent on
	// every later turn.
	MaxCallsPerTurn int
	// MaxTurnResultChars bounds the combined rendered results of one turn,
	// default 3 × MaxResultChars. Results past the budget are replaced by a
	// one-line notice.
	MaxTurnResultChars int
	// WorkDir is the absolute path of the session's workspace, stated at the
	// top of the task message when set.
	WorkDir string
	// MaxInputTokens stops a Step once the session has consumed this many
	// input tokens in total; zero means unlimited. Near the cap the model is
	// told to finish so the work done so far is not lost.
	MaxInputTokens int
	Log            func(format string, args ...any)
	// Hook receives every message of the conversation, which is how a run stays
	// auditable after the fact.
	Hook func(role, content string)
	// Status returns changing task information to inject before the next model
	// request, such as which sibling solutions have already been broken.
	Status func() string
}

// Event is the outcome of one Step.
type Event struct {
	Finished bool
	Notes    string
	Artifact string
	Err      string
	Turns    int
	Usage    llm.Usage
}

// Session is one conversation with the model, kept across verification rounds.
type Session struct {
	l          *Loop
	msgs       []llm.Message
	used       llm.Usage
	lastStatus string
	lastRepeat string
}

// Usage reports the tokens consumed by the session so far.
func (s *Session) Usage() llm.Usage { return s.used }

// NewSession starts a conversation with a system prompt and a first user turn.
func NewSession(l *Loop, system, first string) *Session {
	if l.MaxTurns <= 0 {
		l.MaxTurns = 10
	}
	if l.MaxWall <= 0 {
		l.MaxWall = 6 * time.Minute
	}
	if l.MaxResultChars <= 0 {
		l.MaxResultChars = 6000
	}
	if l.MaxCallsPerTurn <= 0 {
		l.MaxCallsPerTurn = 8
	}
	if l.MaxTurnResultChars <= 0 {
		l.MaxTurnResultChars = 3 * l.MaxResultChars
	}
	// The working directory is stated with its real path at the top of the
	// task: prompts that only said "the scratch directory" had the model
	// guessing a path (cd /scratch, cd /testbed) and losing a turn.
	if l.WorkDir != "" {
		first = "Working directory: " + l.WorkDir + " (every bash command starts here; use relative paths, do not cd elsewhere).\n\n" + first
	}
	s := &Session{
		l: l,
		msgs: []llm.Message{
			{Role: "system", Content: system},
			{Role: "user", Content: first},
		},
	}
	l.hook("system", system)
	l.hook("user", first)
	return s
}

// Messages exposes the transcript for logging.
func (s *Session) Messages() []llm.Message { return s.msgs }

// Continue appends a harness message (verification feedback) and lets the model
// work again.
func (s *Session) Continue(ctx context.Context, msg string) (Event, error) {
	s.msgs = append(s.msgs, llm.Message{Role: "user", Content: msg})
	s.l.hook("feedback", msg)
	return s.Step(ctx)
}

// Step runs model turns until the model calls finish or a cap is hit.
func (s *Session) Step(ctx context.Context) (Event, error) {
	deadline := time.Now().Add(s.l.MaxWall)
	var ev Event
	for turn := 0; turn < s.l.MaxTurns; turn++ {
		if ctx.Err() != nil {
			return ev, ctx.Err()
		}
		if time.Now().After(deadline) {
			return ev, fmt.Errorf("agent: wall clock exhausted after %d turns", turn)
		}
		if s.l.MaxInputTokens > 0 && s.used.InputTokens >= s.l.MaxInputTokens && turn > 0 {
			ev.Err = fmt.Sprintf("token cap reached after %d turns", turn)
			return ev, nil
		}
		if s.l.Status != nil {
			if status := strings.TrimSpace(s.l.Status()); status != "" && status != s.lastStatus {
				s.msgs = append(s.msgs, llm.Message{Role: "user", Content: status})
				s.l.hook("status", status)
				s.lastStatus = status
			}
		}
		resp, err := s.l.LLM.Complete(ctx, s.msgs)
		if err != nil {
			return ev, err
		}
		ev.Turns++
		ev.Usage.InputTokens += resp.Usage.InputTokens
		ev.Usage.OutputTokens += resp.Usage.OutputTokens
		s.used.InputTokens += resp.Usage.InputTokens
		s.used.OutputTokens += resp.Usage.OutputTokens
		s.msgs = append(s.msgs, llm.Message{Role: "assistant", Content: compactAssistant(resp.Content)})
		if resp.Reasoning != "" {
			s.l.hook("reasoning", resp.Reasoning)
		}
		s.l.hook("assistant", resp.Content)
		s.logf("assistant turn %d: %d bytes out", turn, len(resp.Content))

		// Three identical replies in a row mean the session is reproducing
		// itself, not working: every further turn would re-send the whole
		// conversation to receive the same bytes again.
		if n := len(s.msgs); n >= 5 && s.msgs[n-1].Content == s.msgs[n-3].Content && s.msgs[n-1].Content == s.msgs[n-5].Content &&
			s.msgs[n-1].Role == "assistant" && s.msgs[n-3].Role == "assistant" && s.msgs[n-5].Role == "assistant" {
			ev.Err = "aborted: the model repeated the same reply three times"
			return ev, nil
		}

		calls, ok := parseCalls(resp.Content)
		if !ok {
			// Keep the raw server reply: when a model answers in prose the
			// interesting part is usually a field the text protocol ignores.
			if resp.Raw != "" {
				s.l.hook("raw", truncateRaw(resp.Raw, 4000))
			}
			hint := hintMissingBlock()
			switch {
			case resp.FinishReason == "length":
				// The reply was cut by max_tokens before any tool block. Re-sending
				// the whole truncated analysis on every later turn is what made
				// such sessions cost 60k+ input tokens for nothing, so the history
				// keeps only its head, and the nudge says what happened.
				s.msgs[len(s.msgs)-1].Content = compressTruncated(resp.Content, truncatedKeepChars)
				hint = hintTruncated()
				s.logf("assistant turn %d: cut off by the output limit before a tool block", turn)
			case len(toolBlocks(resp.Content)) > 0:
				// A fence was there, its JSON was not: say so, or the model
				// repeats the same broken block on every remaining turn.
				hint = hintBadJSON(toolBlocks(resp.Content)[0])
				s.logf("assistant turn %d: tool block with unparseable JSON", turn)
			case len(resp.Content) > truncatedKeepChars*4:
				// A long analysis that simply never reached a tool block costs
				// the same as a truncated one on every later turn.
				s.msgs[len(s.msgs)-1].Content = compressTruncated(resp.Content, truncatedKeepChars)
				hint = hintTruncated()
				s.logf("assistant turn %d: %d bytes of prose and no tool block", turn, len(resp.Content))
			}
			s.msgs = append(s.msgs, llm.Message{Role: "user", Content: hint})
			s.l.hook("result", hint)
			continue
		}
		var results []string
		skipped := 0
		for i, c := range calls {
			if c.Tool == "finish" {
				ev.Finished = true
				ev.Notes = str(c.Args["notes"])
				ev.Artifact = str(c.Args["artifact"])
				return ev, nil
			}
			if i >= s.l.MaxCallsPerTurn {
				skipped++
				continue
			}
			out, err := s.exec(ctx, c)
			if err != nil {
				out = "error: " + err.Error()
			}
			results = append(results, fmt.Sprintf("[%s] %s", c.Tool, truncate(out, s.l.MaxResultChars)))
		}
		if skipped > 0 {
			results = append(results, fmt.Sprintf("[harness] only the first %d tool calls of a reply run; %d more were ignored. Batch less and check results before continuing.",
				s.l.MaxCallsPerTurn, skipped))
		}
		results = capResults(results, s.l.MaxTurnResultChars)
		// The same bash command with the same failing output twice in a row:
		// the model is re-running instead of editing. Say so once.
		if key := repeatKey(calls, results); key != "" && key == s.lastRepeat {
			results = append(results, "[harness] that command already produced exactly this output; running it again changes nothing. Edit the file it depends on first.")
		} else {
			s.lastRepeat = key
		}
		nearCap := s.l.MaxInputTokens > 0 && s.used.InputTokens >= s.l.MaxInputTokens*4/5
		rendered := renderResults(results, turn+1, s.l.MaxTurns, nearCap)
		s.msgs = append(s.msgs, llm.Message{Role: "user", Content: rendered})
		s.l.hook("result", rendered)
	}
	ev.Err = "turn cap reached"
	return ev, nil
}

// repeatKey identifies a turn that was one bash call that failed, so that an
// identical next turn can be flagged as a repeat.
func repeatKey(calls []Call, results []string) string {
	if len(calls) != 1 || len(results) != 1 || calls[0].Tool != "bash" {
		return ""
	}
	// A pipe hides the exit code (`./spec.bin gen 0 max | head` exits 0 on a
	// generation error), so any identical command+output pair counts.
	return str(calls[0].Args["cmd"]) + "\x00" + results[0]
}

func (s *Session) exec(ctx context.Context, c Call) (string, error) {
	for _, t := range s.l.Tools {
		if t.Name == c.Tool {
			if t.Run == nil {
				return "", errors.New("tool is not callable")
			}
			return t.Run(ctx, c.Args)
		}
	}
	return "", fmt.Errorf("unknown tool %q", c.Tool)
}

func (l *Loop) hook(role, content string) {
	if l != nil && l.Hook != nil {
		l.Hook(role, content)
	}
}

func (s *Session) logf(format string, args ...any) {
	if s.l.Log != nil {
		s.l.Log(format, args...)
	}
}

// Call is one parsed tool call.
type Call struct {
	Tool string         `json:"tool"`
	Args map[string]any `json:"args"`
}

// parseCalls extracts every ```tool fenced block from a reply. It is tolerant of
// surrounding prose, of a trailing comma in the JSON object, and of the
// flattened shape {"tool":"write","path":...,"content":...} that models fall
// into and then repeat verbatim when it is refused.
func parseCalls(reply string) ([]Call, bool) {
	calls := parseNativeCalls(reply)
	for _, raw := range toolBlocks(reply) {
		for _, obj := range decodeBlock(raw) {
			if c, ok := callFromObject(obj); ok {
				calls = append(calls, c)
			}
		}
	}
	return calls, len(calls) > 0
}

// decodeBlock turns the text of one tool fence into JSON objects, trying the
// shapes models actually emit: a plain object, an array of objects, a block
// whose quotes were escaped as if it sat inside a JSON string, and any of
// those with trailing commas, missing closers or stray closers.
func decodeBlock(raw string) []map[string]any {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	if objs := decodeJSONObjects(raw); objs != nil {
		return objs
	}
	repaired := balanceBraces(trimTrailingCommas(trimStrayClosers(raw)))
	if objs := decodeJSONObjects(repaired); objs != nil {
		return objs
	}
	// {\"tool\":\"bash\",...}: the block is a JSON string's content.
	if strings.Contains(raw, `\"`) {
		var unescaped string
		if err := json.Unmarshal([]byte(`"`+strings.ReplaceAll(raw, "\n", `\n`)+`"`), &unescaped); err == nil && unescaped != raw {
			return decodeBlock(unescaped)
		}
	}
	return nil
}

// decodeJSONObjects reads an object or an array of objects; nil when the text
// is neither.
func decodeJSONObjects(s string) []map[string]any {
	var one map[string]any
	if err := json.Unmarshal([]byte(s), &one); err == nil {
		return []map[string]any{one}
	}
	var many []map[string]any
	if err := json.Unmarshal([]byte(s), &many); err == nil && len(many) > 0 {
		return many
	}
	return nil
}

// trimStrayClosers drops closing braces and brackets past the point where
// every opener is matched: a "}}]" after a complete object is a typo, not
// structure.
func trimStrayClosers(s string) string {
	depth := 0
	inStr, esc := false, false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case ch == '\\':
				esc = true
			case ch == '"':
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
			if depth == 0 {
				return s[:i+1]
			}
			if depth < 0 {
				return s[:i]
			}
		}
	}
	return s
}

// callFromObject reads {"tool":..., "args":{...}} and the flattened
// {"tool":..., "path":..., "content":...} that models fall into and then
// repeat verbatim when it is refused.
func callFromObject(loose map[string]any) (Call, bool) {
	c := Call{Tool: str(loose["tool"])}
	if c.Tool == "" {
		return Call{}, false
	}
	switch a := loose["args"].(type) {
	case map[string]any:
		c.Args = a
	default:
		c.Args = map[string]any{}
		for k, v := range loose {
			if k != "tool" && k != "args" {
				c.Args[k] = v
			}
		}
	}
	return c, true
}

// parseNativeCalls reads the markup DeepSeek emits when it decides to use its
// own tool-call format instead of the protocol it was given:
//
//	<｜DSML｜invoke name="bash">
//	<｜DSML｜parameter name="cmd" string="true">ls</｜DSML｜parameter>
//	</｜DSML｜invoke>
//
// A reply in that shape carries the same intent as a fenced block, and a
// model that has slipped into it tends to stay there for the rest of the
// session, so refusing it wastes every remaining turn.
func parseNativeCalls(reply string) []Call {
	const inv, invEnd, par, parEnd = "<｜DSML｜invoke name=\"", "</｜DSML｜invoke>", "<｜DSML｜parameter name=\"", "</｜DSML｜parameter>"
	var calls []Call
	rest := reply
	for {
		i := strings.Index(rest, inv)
		if i < 0 {
			break
		}
		rest = rest[i+len(inv):]
		q := strings.Index(rest, "\"")
		if q < 0 {
			break
		}
		c := Call{Tool: rest[:q], Args: map[string]any{}}
		end := strings.Index(rest, invEnd)
		body := rest
		if end >= 0 {
			body = rest[:end]
			rest = rest[end+len(invEnd):]
		} else {
			rest = ""
		}
		for {
			j := strings.Index(body, par)
			if j < 0 {
				break
			}
			body = body[j+len(par):]
			q := strings.Index(body, "\"")
			if q < 0 {
				break
			}
			name := body[:q]
			gt := strings.Index(body, ">")
			if gt < 0 {
				break
			}
			body = body[gt+1:]
			k := strings.Index(body, parEnd)
			if k < 0 {
				break
			}
			c.Args[name] = body[:k]
			body = body[k+len(parEnd):]
		}
		if c.Tool != "" {
			calls = append(calls, c)
		}
	}
	return calls
}

// toolBlocks extracts the raw JSON of every tool block in a reply. The
// protocol asks for a fenced block tagged tool; some models answer with
// <tool>...</tool> instead, and a reply in that shape is worth exactly the
// same, so both spellings are read in the order they appear.
func toolBlocks(reply string) []string {
	type opener struct{ open, close string }
	openers := []opener{{"```tool", "```"}, {"<tool>", "</tool>"}}
	var out []string
	rest := reply
	for {
		best, bestAt := -1, -1
		for k, o := range openers {
			if i := strings.Index(rest, o.open); i >= 0 && (bestAt < 0 || i < bestAt) {
				best, bestAt = k, i
			}
		}
		if best < 0 {
			break
		}
		o := openers[best]
		body := rest[bestAt+len(o.open):]
		body = strings.TrimLeft(body, " \t\r\n")
		j := strings.Index(body, o.close)
		if j < 0 {
			// The model stopped right after its JSON object without closing
			// the fence (finish_reason=stop, not a cut-off). Take the rest of
			// the reply when it looks like one object; decodeBlock repairs
			// missing closers.
			if tail := strings.TrimSpace(body); strings.HasPrefix(tail, "{") || strings.HasPrefix(tail, "[") {
				out = append(out, tail)
			}
			break
		}
		out = append(out, strings.TrimSpace(body[:j]))
		rest = body[j+len(o.close):]
	}
	return out
}

func trimTrailingCommas(s string) string {
	var b strings.Builder
	var prev rune
	for _, r := range s {
		if r == '}' || r == ']' {
			out := b.String()
			for len(out) > 0 {
				last := rune(out[len(out)-1])
				if last == ' ' || last == '\n' || last == '\t' || last == '\r' {
					out = out[:len(out)-1]
					continue
				}
				break
			}
			if strings.HasSuffix(out, ",") {
				b.Reset()
				b.WriteString(strings.TrimSuffix(out, ","))
			}
			b.WriteRune(r)
			prev = r
			continue
		}
		b.WriteRune(r)
		prev = r
	}
	_ = prev
	return b.String()
}

// balanceBraces appends the closing braces and brackets a JSON object is
// missing. Models reliably drop the last brace of a nested object; the content
// inside strings is skipped so that braces in code do not count.
func balanceBraces(s string) string {
	var stack []byte
	inStr := false
	esc := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inStr {
			switch {
			case esc:
				esc = false
			case ch == '\\':
				esc = true
			case ch == '"':
				inStr = false
			}
			continue
		}
		switch ch {
		case '"':
			inStr = true
		case '{':
			stack = append(stack, '}')
		case '[':
			stack = append(stack, ']')
		case '}', ']':
			if len(stack) > 0 && stack[len(stack)-1] == ch {
				stack = stack[:len(stack)-1]
			}
		}
	}
	if inStr {
		s += "\""
	}
	for i := len(stack) - 1; i >= 0; i-- {
		s += string(stack[i])
	}
	return s
}

func renderResults(results []string, used, max int, lastTurn bool) string {
	var b strings.Builder
	b.WriteString("Results of your tool calls:\n\n")
	for _, r := range results {
		b.WriteString("```result\n")
		b.WriteString(r)
		b.WriteString("\n```\n\n")
	}
	// Two cheap, model-independent corrections for mistakes seen in
	// transcripts: cd into a directory from the training data, and the same
	// failing command repeated instead of the file being changed.
	for _, r := range results {
		if strings.Contains(r, "cd: ") && strings.Contains(r, "No such file or directory") {
			b.WriteString("The scratch directory is already the working directory of every bash call; use relative paths and do not cd.\n\n")
			break
		}
	}
	left := max - used
	switch {
	case left <= 1 || lastTurn:
		b.WriteString("This is your last turn: call finish now with the best artifact you have, even if it is not verified.")
	case left == 2:
		b.WriteString("Two turns left. Finish on the next turn unless one more check is essential.")
	default:
		fmt.Fprintf(&b, "Turn %d of %d. Continue. Batch related actions as several ```tool blocks in one reply.", used, max)
	}
	return b.String()
}

func hintMissingBlock() string {
	return "Your reply contained no ```tool block, so nothing was executed.\n\n" +
		"Reply with fenced blocks, one JSON object per block (several blocks run in order), for example:\n\n" +
		"```tool\n{\"tool\":\"write\",\"args\":{\"path\":\"gen.py\",\"content\":\"print(1)\"}}\n```\n\n" +
		"When the artifact is ready, call finish:\n\n" +
		"```tool\n{\"tool\":\"finish\",\"args\":{\"notes\":\"why this should work\",\"artifact\":\"gen.py\"}}\n```"
}

// truncatedKeepChars is how much of a reply cut by the output limit stays in
// the conversation: enough to keep the thread of the analysis, not the whole
// derivation.
const truncatedKeepChars = 1800

// hintTruncated follows a reply that hit max_tokens before any tool block.
func hintTruncated() string {
	return "Your reply hit the output length limit before any ```tool block, so nothing was executed, and only its beginning was kept in this conversation.\n\n" +
		"Do not restart the analysis. In at most 15 lines state the bug and the input that reaches it, then act: write the artifact (a generator or a literal case) and run both solutions on it with bash. " +
		"Simulating the program by hand in text is slower and less reliable than running it. Every reply must end with a ```tool block."
}

// hintBadJSON follows a reply whose tool fence did not hold a JSON object the
// loop could read. The head of the offending text is quoted so the model
// fixes that block rather than re-emitting it.
func hintBadJSON(block string) string {
	head := strings.Join(strings.Fields(block), " ")
	if len(head) > 160 {
		head = head[:160] + "…"
	}
	return "Your ```tool block was not valid JSON, so nothing was executed. It began: " + head + "\n\n" +
		"Each block holds exactly one JSON object on one line: {\"tool\":NAME,\"args\":{...}}. " +
		"Inside content and cmd strings every newline is \\n and every double quote is \\\", with no raw line breaks. " +
		"For a long file, write it with the write tool rather than a shell heredoc. Resend the corrected block now."
}

// compressTruncated keeps the head of a cut-off reply and says what was dropped.
func compressTruncated(s string, keep int) string {
	if len(s) <= keep {
		return s
	}
	return s[:keep] + fmt.Sprintf("\n[... reply cut off by the output limit; %d characters of analysis dropped from the conversation ...]", len(s)-keep)
}

// compactLimit is the reply length past which the prose around the tool
// blocks is shortened in the conversation. Tool blocks are kept verbatim;
// the model's long derivations are not re-read by anyone and were costing
// up to 30k input tokens per later turn.
const compactLimit = 6000

// compactAssistant keeps every tool block of a long reply and the first
// truncatedKeepChars of its prose.
func compactAssistant(s string) string {
	if len(s) <= compactLimit {
		return s
	}
	blocks := rawToolBlocks(s)
	prose := s
	for _, b := range blocks {
		prose = strings.Replace(prose, b, "", 1)
	}
	prose = strings.TrimSpace(prose)
	if len(prose) > truncatedKeepChars {
		prose = prose[:truncatedKeepChars] + fmt.Sprintf("\n[... %d characters of analysis omitted from the conversation; the tool blocks below ran ...]", len(prose)-truncatedKeepChars)
	}
	var b strings.Builder
	b.WriteString(prose)
	for _, blk := range blocks {
		b.WriteString("\n\n")
		b.WriteString(blk)
	}
	return b.String()
}

// rawToolBlocks returns every fenced tool block of a reply with its fences,
// so it can be quoted back verbatim.
func rawToolBlocks(reply string) []string {
	var out []string
	rest := reply
	for {
		i := strings.Index(rest, "```tool")
		if i < 0 {
			break
		}
		j := strings.Index(rest[i+7:], "```")
		if j < 0 {
			break
		}
		end := i + 7 + j + 3
		out = append(out, rest[i:end])
		rest = rest[end:]
	}
	return out
}

// capResults bounds the combined size of one turn's rendered results. The
// per-call truncation alone does not protect the context: forty calls of
// 3500 characters each are still 140k characters re-sent on every later turn.
func capResults(results []string, budget int) []string {
	if budget <= 0 {
		return results
	}
	used := 0
	for i, r := range results {
		if used+len(r) <= budget {
			used += len(r)
			continue
		}
		left := budget - used
		if left > 200 {
			results[i] = truncate(r, left)
			used = budget
			continue
		}
		dropped := len(results) - i
		results = append(results[:i], fmt.Sprintf("[harness] %d result(s) omitted: this turn's output budget of %d characters is spent. Run fewer commands per reply and filter their output.", dropped, budget))
		break
	}
	return results
}

func str(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case json.Number:
		return t.String()
	case float64:
		return fmt.Sprintf("%g", t)
	default:
		raw, _ := json.Marshal(t)
		return string(raw)
	}
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + fmt.Sprintf("\n…truncated %d bytes", len(s)-n)
}

// Guard is a mutex that serialises expensive steps when several sessions run.
type Guard struct{ mu sync.Mutex }

// Lock blocks until exclusive access is granted.
func (g *Guard) Lock(ctx context.Context) error {
	done := make(chan struct{})
	go func() { g.mu.Lock(); close(done) }()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// Unlock releases the guard.
func (g *Guard) Unlock() { g.mu.Unlock() }

// TranscriptHook appends every message of a session to a JSONL file, one
// object per line with the time, the role and the content.
func TranscriptHook(path string) func(role, content string) {
	return func(role, content string) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		raw, err := json.Marshal(map[string]any{
			"at":      time.Now().Format(time.RFC3339),
			"role":    role,
			"content": content,
		})
		if err != nil {
			return
		}
		f.Write(append(raw, '\n'))
	}
}

func truncateRaw(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}
