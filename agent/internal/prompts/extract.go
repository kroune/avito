package prompts

import "strings"

// ExtractHint is the retry message used when a reply carried no parsable tool
// block. It names the defect, states the contract, and shows the exact syntax.
func ExtractHint(err string) string {
	reason := oneLine(err, 200)
	if reason == "" {
		reason = "no tool block was found"
	}
	var b strings.Builder
	b.WriteString("That reply could not be executed: ")
	b.WriteString(reason)
	b.WriteString(". Send exactly one fenced block tagged tool that holds one single-line JSON object, with newlines inside content escaped as \\n and any explanation outside the block.\n\n")
	b.WriteString(fence("tool", `{"tool":"write","args":{"path":"gen.py","content":"print(1)\n"}}`))
	b.WriteString("\n")
	return b.String()
}
