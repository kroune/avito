package prompts

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"hackagent/internal/model"
)

const (
	// MaxDocBytes is how much of the statement or of a solution source is shown
	// to the model. Longer texts are cut with an explicit marker.
	MaxDocBytes = 20000
	// maxSampleBytes is the per-field cap for the published samples.
	maxSampleBytes = 1500
	// DefaultTLMS is the judge kill threshold when a task carries no limits.
	DefaultTLMS = 4000
	// DefaultTimeMS is the intended time limit when a task carries no limits.
	DefaultTimeMS = 2000
	// DefaultMemoryMB is the memory limit when a task carries no limits.
	DefaultMemoryMB = 256
	// fenceToken stands in for a run of backticks inside raw string literals.
	fenceToken = "<fence>"
)

// truncate cuts s to at most max bytes on a rune boundary and appends a marker
// that says how much was dropped, so the model can tell an abridged text from a
// short one.
func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("\n[... truncated: %d of %d bytes shown, %d omitted ...]", cut, len(s), len(s)-cut)
}

// fence wraps body in a Markdown fence that is longer than any run of backticks
// inside it, so a source containing fences cannot break out of the block.
func fence(lang, body string) string {
	ticks := "```"
	for strings.Contains(body, ticks) {
		ticks += "`"
	}
	body = strings.TrimRight(body, "\n")
	if strings.TrimSpace(body) == "" {
		body = "(empty)"
	}
	return ticks + lang + "\n" + body + "\n" + ticks
}

// orDash returns s or a dash placeholder, so an empty field never leaves a gap
// the model could misread as a value.
func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "(not provided)"
	}
	return s
}

// countPhrase renders "1 attempt" or "3 attempts" for use inside a sentence.
func countPhrase(n int, noun string) string {
	if n == 1 {
		return "1 " + noun
	}
	return fmt.Sprintf("%d %ss", n, noun)
}

// langLabel spells a solution language the way the model expects to read it.
func langLabel(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "py", "python", "python3":
		return "Python"
	case "cpp", "c++", "cc", "cxx":
		return "C++"
	case "":
		return "unknown language"
	default:
		return lang
	}
}

// limitsOr fills the contest defaults into any limit the task left at zero.
func limitsOr(l model.Limits) (timeMS, tlMS, memMB, maxIn int) {
	timeMS, tlMS, memMB, maxIn = l.TimeMS, l.TLMS, l.MemoryMB, l.MaxInputB
	if timeMS <= 0 {
		timeMS = DefaultTimeMS
	}
	if tlMS <= 0 {
		tlMS = DefaultTLMS
	}
	if memMB <= 0 {
		memMB = DefaultMemoryMB
	}
	return
}

// fenceLang maps a solution language code to a Markdown fence tag.
func fenceLang(lang string) string {
	switch strings.ToLower(strings.TrimSpace(lang)) {
	case "py", "python", "python3":
		return "python"
	case "cpp", "c++", "cc", "cxx":
		return "cpp"
	case "":
		return "text"
	default:
		return "text"
	}
}
