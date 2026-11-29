package agent

import (
	"context"
	"strings"
	"testing"
	"time"
)

func TestParseCalls(t *testing.T) {
	cases := []struct {
		name  string
		reply string
		want  int
		tool  string
	}{
		{"plain", "```tool\n{\"tool\":\"write\",\"args\":{\"path\":\"a.py\"}}\n```", 1, "write"},
		{"with prose", "I will write it now.\n```tool\n{\"tool\":\"bash\",\"args\":{\"cmd\":\"ls\"}}\n```\nThen check.", 1, "bash"},
		{"several", "```tool\n{\"tool\":\"write\",\"args\":{}}\n```\ntext\n```tool\n{\"tool\":\"finish\",\"args\":{}}\n```", 2, "write"},
		{"trailing comma", "```tool\n{\"tool\":\"bash\",\"args\":{\"cmd\":\"ls\",},}\n```", 1, "bash"},
		{"missing closing brace", "```tool\n{\"tool\":\"bash\",\"args\":{\"cmd\":\"python3 correct.py < case.txt\"}\n```", 1, "bash"},
		{"missing two braces", "```tool\n{\"tool\":\"write\",\"args\":{\"path\":\"a.py\",\"content\":\"x = {1: 2}\"\n```", 1, "write"},
		{"flattened args", "```tool\n{\"tool\":\"write\",\"path\":\"gen.py\",\"content\":\"print(1)\"}\n```", 1, "write"},
		{"array of calls", "```tool\n[{\"tool\":\"write\",\"args\":{\"path\":\"a\"}},{\"tool\":\"bash\",\"args\":{\"cmd\":\"ls\"}}]\n```", 2, "write"},
		{"escaped block", "```tool\n{\\\"tool\\\":\\\"bash\\\",\\\"cmd\\\":\\\"echo hi\\\"}\n```", 1, "bash"},
		{"stray closers", "```tool\n{\"tool\":\"bash\",\"args\":{\"cmd\":\"ls\"}}]}\n```", 1, "bash"},
		{"none", "I have no idea what to do.", 0, ""},
		{"bad json", "```tool\nnot json at all\n```", 0, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			calls, ok := parseCalls(tc.reply)
			if len(calls) != tc.want || ok != (tc.want > 0) {
				t.Fatalf("got %d calls ok=%v want %d", len(calls), ok, tc.want)
			}
			if tc.want > 0 && calls[0].Tool != tc.tool {
				t.Fatalf("first tool %q want %q", calls[0].Tool, tc.tool)
			}
		})
	}
}

func TestWorkspaceEscapes(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"../x", "/etc/passwd/../..", "a/../../b"} {
		if _, err := ws.Resolve(p); err == nil {
			t.Fatalf("path %q should be rejected", p)
		}
	}
	if _, err := ws.Resolve("sub/dir/file.py"); err != nil {
		t.Fatalf("regular path rejected: %v", err)
	}
}

func TestBashAndWriteTools(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	tools := map[string]Tool{}
	for _, tl := range ws.Tools() {
		tools[tl.Name] = tl
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	if _, err := tools["write"].Run(ctx, map[string]any{"path": "gen.py", "content": "print(41+1)"}); err != nil {
		t.Fatal(err)
	}
	out, err := tools["bash"].Run(ctx, map[string]any{"cmd": "python3 gen.py"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "42") || !strings.Contains(out, "exit=0") {
		t.Fatalf("bash output %q", out)
	}
	fail, err := tools["bash"].Run(ctx, map[string]any{"cmd": "exit 7"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(fail, "exit=7") {
		t.Fatalf("non zero exit not reported: %q", fail)
	}
	read, err := tools["read"].Run(ctx, map[string]any{"path": "gen.py"})
	if err != nil || !strings.Contains(read, "41+1") {
		t.Fatalf("read returned %q err %v", read, err)
	}
}

func TestBashKillsGrandchildren(t *testing.T) {
	ws, err := NewWorkspace(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ws.BashWall = 1 * time.Second
	var bash Tool
	for _, tl := range ws.Tools() {
		if tl.Name == "bash" {
			bash = tl
		}
	}
	start := time.Now()
	// A pipeline whose grandchild would keep the pipe open for a minute.
	out, err := bash.Run(context.Background(), map[string]any{"cmd": "python3 -c 'import time; time.sleep(60)' | cat"})
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(start); d > 6*time.Second {
		t.Fatalf("bash tool hung for %s on a grandchild: %q", d, out)
	}
	if !strings.Contains(out, "timeout") {
		t.Fatalf("timeout not reported: %q", out)
	}
}

func TestParseCallsAcceptsXMLToolTags(t *testing.T) {
	reply := "thinking\n\n<tool>\n{\"tool\":\"bash\",\"args\":{\"cmd\":\"ls\"}}\n</tool>\nthen\n```tool\n{\"tool\":\"finish\",\"args\":{\"artifact\":\"x.py\"}}\n```"
	calls, ok := parseCalls(reply)
	if !ok || len(calls) != 2 || calls[0].Tool != "bash" || calls[1].Tool != "finish" {
		t.Fatalf("got %+v ok=%v", calls, ok)
	}
}

func TestParseCallsAcceptsDeepSeekNativeMarkup(t *testing.T) {
	reply := "thinking</think>\n\n<｜DSML｜tool_calls>\n<｜DSML｜invoke name=\"bash\">\n<｜DSML｜parameter name=\"cmd\" string=\"true\">ls -la && cat a.py</｜DSML｜parameter>\n</｜DSML｜invoke>\n<｜DSML｜invoke name=\"write\">\n<｜DSML｜parameter name=\"path\" string=\"true\">v.py</｜DSML｜parameter>\n<｜DSML｜parameter name=\"content\" string=\"true\">import sys\nprint(1)\n</｜DSML｜parameter>\n</｜DSML｜invoke>\n</｜DSML｜tool_calls>"
	calls, ok := parseCalls(reply)
	if !ok || len(calls) != 2 {
		t.Fatalf("got %+v ok=%v", calls, ok)
	}
	if calls[0].Tool != "bash" || calls[0].Args["cmd"] != "ls -la && cat a.py" {
		t.Fatalf("bash call %+v", calls[0])
	}
	if calls[1].Tool != "write" || calls[1].Args["path"] != "v.py" || calls[1].Args["content"] != "import sys\nprint(1)\n" {
		t.Fatalf("write call %+v", calls[1])
	}
}

func TestCompressTruncatedKeepsHeadOnly(t *testing.T) {
	long := strings.Repeat("analysis ", 1000)
	got := compressTruncated(long, 100)
	if !strings.HasPrefix(got, long[:100]) || !strings.Contains(got, "cut off by the output limit") || len(got) > 300 {
		t.Fatalf("bad compression: %d chars, %q", len(got), got[:120])
	}
	if compressTruncated("short", 100) != "short" {
		t.Fatal("short replies must be untouched")
	}
}

func TestCapResultsBoundsTheTurn(t *testing.T) {
	results := []string{strings.Repeat("a", 500), strings.Repeat("b", 500), strings.Repeat("c", 500), strings.Repeat("d", 500)}
	got := capResults(results, 1300)
	total := 0
	for _, r := range got {
		total += len(r)
	}
	if len(got) != 4 || total > 1300+200 {
		t.Fatalf("capped to %d results, %d chars", len(got), total)
	}
	if !strings.Contains(got[3], "omitted") && !strings.Contains(got[2], "truncated") {
		t.Fatalf("no notice about the cap: %q", got[len(got)-1][:80])
	}
	if got := capResults([]string{"x"}, 0); len(got) != 1 || got[0] != "x" {
		t.Fatal("zero budget means unlimited")
	}
}

func TestFlattenedArgsAreLifted(t *testing.T) {
	calls, ok := parseCalls("```tool\n{\"tool\":\"write\",\"path\":\"gen.py\",\"content\":\"print(1)\"}\n```")
	if !ok || len(calls) != 1 || calls[0].Args["path"] != "gen.py" || calls[0].Args["content"] != "print(1)" {
		t.Fatalf("flattened args not lifted: %+v", calls)
	}
}

func TestCompactAssistantKeepsToolBlocks(t *testing.T) {
	block := "```tool\n{\"tool\":\"bash\",\"args\":{\"cmd\":\"ls\"}}\n```"
	long := strings.Repeat("reasoning ", 1000) + "\n" + block + "\nmore text\n" + block
	got := compactAssistant(long)
	if strings.Count(got, block) != 2 || len(got) > truncatedKeepChars+2*len(block)+300 {
		t.Fatalf("compacted badly: %d chars, %d blocks", len(got), strings.Count(got, block))
	}
	if compactAssistant("short "+block) != "short "+block {
		t.Fatal("short replies must be untouched")
	}
}

func TestParseCallsUnclosedFence(t *testing.T) {
	reply := "Let me look.\n\n```tool\n{\"tool\":\"bash\",\"cmd\":\"python3 -c \\\"print(1)\\\"\\n\"}"
	calls, ok := parseCalls(reply)
	if !ok || len(calls) != 1 || calls[0].Tool != "bash" || calls[0].Args["cmd"] != "python3 -c \"print(1)\"\n" {
		t.Fatalf("calls=%+v ok=%v", calls, ok)
	}
}

func TestRepeatKeyFlagsIdenticalCommand(t *testing.T) {
	calls := []Call{{Tool: "bash", Args: map[string]any{"cmd": "./spec.bin gen 0 max | head"}}}
	k1 := repeatKey(calls, []string{"[bash] exit=0\nspec generation error"})
	k2 := repeatKey(calls, []string{"[bash] exit=0\nspec generation error"})
	if k1 == "" || k1 != k2 {
		t.Fatalf("keys %q %q", k1, k2)
	}
	if repeatKey(calls, []string{"[bash] exit=0\nother"}) == k1 {
		t.Fatal("different output must not match")
	}
	if repeatKey([]Call{{Tool: "write"}}, []string{"x"}) != "" {
		t.Fatal("only bash turns are keyed")
	}
}
