package prompts

import (
	"fmt"
	"strings"

	"hackagent/internal/model"
)

// Attack returns the first user message for one unit of work: one task, one
// wrong solution, one chosen strategy. Only that strategy is described, never
// the whole catalog.
func Attack(t model.Task, target model.Solution, s Strategy) string {
	return AttackWith(t, target, s, nil)
}

// AttackWith is Attack plus the fuzzer status of the task, when a harness-side
// fuzzer ran: the model is told what was already tried so it spends its turns
// on the attacks a fuzzer cannot make.
func AttackWith(t model.Task, target model.Solution, s Strategy, fz *FuzzStatus) string {
	return AttackFull(t, target, s, fz, nil)
}

// AttackFull is AttackWith plus the triage diagnosis, when one exists: the
// attack session starts from the named hypothesis instead of re-deriving it,
// which is where the long untested analyses began.
func AttackFull(t model.Task, target model.Solution, s Strategy, fz *FuzzStatus, tr *Triage) string {
	timeMS, tlMS, memMB, maxIn := limitsOr(t.Limits)

	var b strings.Builder
	b.Grow(4096 + len(t.Statement) + len(target.Source))

	fmt.Fprintf(&b, "# Countertest request\n\n")
	fmt.Fprintf(&b, "Problem %d: %s\n\n", t.ID, orDash(t.Title))
	fmt.Fprintf(&b, "Target solution: %s, written in %s. This is the file that must fail on your input.\n\n",
		orDash(target.Name), langLabel(target.Lang))

	b.WriteString("## Limits\n")
	fmt.Fprintf(&b, "- Intended time limit: %d ms of CPU.\n", timeMS)
	fmt.Fprintf(&b, "- Judge kill threshold: %d ms of CPU. A target run past this is a time-limit hit.\n", tlMS)
	fmt.Fprintf(&b, "- Memory limit: %d MiB.\n", memMB)
	if maxIn > 0 {
		fmt.Fprintf(&b, "- Maximum input file size: %d bytes.\n", maxIn)
	} else {
		b.WriteString("- Maximum input file size: not stated, keep it well under 16 MiB.\n")
	}
	b.WriteString("\n")

	b.WriteString(answerModeNote(t.AnswerMode))
	b.WriteString("\n")

	b.WriteString("## Statement\n\n")
	b.WriteString(truncate(orDash(t.Statement), MaxDocBytes))
	b.WriteString("\n\n")

	if len(t.Samples) > 0 {
		b.WriteString("## Published samples\n\n")
		for i, sm := range t.Samples {
			fmt.Fprintf(&b, "Sample %d input:\n", i+1)
			b.WriteString(fence("text", truncate(sm.Input, maxSampleBytes)))
			b.WriteString("\n\n")
			fmt.Fprintf(&b, "Sample %d output:\n", i+1)
			b.WriteString(fence("text", truncate(sm.Output, maxSampleBytes)))
			b.WriteString("\n\n")
		}
	}

	b.WriteString("## Canonical input format\n")
	b.WriteString("- ASCII only. Exactly one newline after the last token, no trailing blank line.\n")
	b.WriteString("- One space between numbers that share a line. No leading or trailing spaces, no tabs, no aligned columns, no empty lines.\n")
	b.WriteString("- One number per line where the format says one per line.\n")
	b.WriteString("- Decimal integers without leading zeros and without a plus sign; negatives with a single minus.\n")
	b.WriteString("- Every size and index inside the statement's constraints. Nothing after the last required token.\n\n")

	b.WriteString("## Target solution source\n\n")
	b.WriteString(fence(fenceLang(target.Lang), truncate(target.Source, MaxDocBytes)))
	b.WriteString("\n\n")
	b.WriteString("## Author's correct solution\n\nRunnable as ./correct.sh; quoted here in full so you never need to read the file:\n\n")
	b.WriteString(fence(fenceLang(t.Correct.Lang), truncate(t.Correct.Source, MaxDocBytes)))
	b.WriteString("\n\n")
	b.WriteString(diagnosticsSection(target))
	b.WriteString(fuzzSection(fz))
	b.WriteString(triageSection(tr))

	b.WriteString("## Strategy\n\n")
	fmt.Fprintf(&b, "Name: %s\n", s.Name)
	fmt.Fprintf(&b, "Title: %s\n", s.Title)
	fmt.Fprintf(&b, "Artifact kind: %s\n\n", s.Kind)
	if s.WhenToUse != "" {
		fmt.Fprintf(&b, "When to use it: %s\n\n", s.WhenToUse)
	}
	b.WriteString(s.Instructions)
	b.WriteString("\n\n## Before you answer\n")
	b.WriteString("- The files in your directory (statement.md, samples/, correct.*, target.*) are byte-identical to what this message quotes. Never read them back: every read costs a full extra turn, and every turn re-sends the whole conversation.\n")
	b.WriteString("- Re-read the target and point at the line or the assumption your input exploits. If you cannot, say so and pick the next hypothesis instead of spraying random data.\n")
	b.WriteString("- Read your own input back and check every count, every index range and every promise the statement makes. The judge's validator is hidden, so a malformed file is discarded no matter how clever the idea was.\n")
	b.WriteString("- The reference solution must stay inside the limits too. A case the correct solution cannot survive is worthless.\n\n")
	b.WriteString("Reply with one tool block. Call finish with the artifact name once the file is in place.\n")

	return b.String()
}

// triageSection quotes the diagnosis made before the attack. It is a starting
// hypothesis to test first, not a fact; the model is told both.
func triageSection(tr *Triage) string {
	if tr == nil || strings.TrimSpace(tr.Hypothesis) == "" {
		return ""
	}
	var b strings.Builder
	b.WriteString("## Diagnosis from the triage step\n\n")
	fmt.Fprintf(&b, "Bug class: %s (confidence %s). Hypothesis: %s\n\n", orDash(tr.BugClass), orDash(tr.Confidence), oneLine(tr.Hypothesis, 600))
	b.WriteString("Start from this hypothesis: build the smallest input that exercises it and run both solutions. If the run contradicts it, say so in one line and move to the next hypothesis; do not re-derive the diagnosis in prose.\n\n")
	return b.String()
}

// answerModeNote explains what a difference from the reference actually proves
// for this task.
func answerModeNote(mode model.AnswerMode) string {
	switch mode {
	case model.AnswerUnique:
		return "## Answer comparison\nThe answer is unique and compared token by token with the reference solution, so any difference is a wrong answer.\n"
	default:
		return "## Answer comparison\nThe problem allows several correct answers, so the judge is not a plain diff against the reference: the local harness compares tokens, but a difference there is not proof by itself. Prefer a crash, a memory or time limit, or an input where you can argue the target's answer is invalid.\n"
	}
}

// CandidateNote is a one-line summary of the strategy for logs and candidate
// records, so callers do not re-derive the label.
func CandidateNote(s Strategy) string {
	if s.Title == "" {
		return s.Name
	}
	return s.Name + ": " + s.Title
}

// diagnosticsSection renders compiler warnings for the target when the run
// collected them. Empty when there are none, so prompts without hints are
// byte-identical to prompts of a run that never asked for them.
func diagnosticsSection(target model.Solution) string {
	var b strings.Builder
	if d := strings.TrimSpace(target.Diagnostics); d != "" {
		b.WriteString("## Compiler diagnostics for the target (g++ -Wall -Wextra -Wshadow)\n\n")
		b.WriteString(fence("text", truncate(d, 4000)))
		b.WriteString("\n\nThese are hints, not proof: an unused variable, a shadowed name, a signed/unsigned comparison or an uninitialised read often points straight at the bug, but the warning itself is not a countertest.\n\n")
	}
	if target.Lang == "cpp" {
		if tbl := BufferTable(target.Source); tbl != "" {
			b.WriteString("## Fixed-size buffers in the target\n\n")
			b.WriteString(tbl)
			b.WriteString("\nCompare each capacity with the statement's maxima for the quantity it holds (N, M, values, string length, plus the 1-based offset). A buffer one slot short of the maximum is a crash or a silent overwrite on a maximal input.\n\n")
		}
	}
	if s := strings.TrimSpace(target.SanitizerOnSamples); s != "" {
		b.WriteString("## Sanitizer findings on the published samples\n\n")
		b.WriteString(fence("text", truncate(s, 2000)))
		b.WriteString("\n\nThe target built with ASan/UBSan already misbehaves on the samples; the judge's plain build hides it, so the countertest must make the same bug change the output or crash.\n\n")
	}
	return b.String()
}
