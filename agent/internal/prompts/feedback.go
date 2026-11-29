package prompts

import (
	"fmt"
	"strings"

	"hackagent/internal/model"
)

// AttemptReport is one artifact that the pipeline actually ran during a round.
// It carries only what the model needs to decide the next move.
type AttemptReport struct {
	Artifact      string
	Strategy      string
	InputBytes    int
	RefVerdict    model.Verdict
	TargetVerdict model.Verdict
	CPUMs         int64
	TLMS          int
	// TLNeedMS is the local CPU time a timeout verdict needs on this target
	// (the per-language margin times the kill threshold); zero when unknown.
	TLNeedMS   int64
	StdoutDiff string
	StderrTail string
	// Rejected names a gate refusal before the target was judged: bad bytes,
	// a statement violation, a reference failure. The input was not a valid
	// test and the idea was not measured.
	Rejected string
	// Outcome names why a valid input that both programs ran was not a hit:
	// same answer, checker accepted the target, timeout margin too small.
	Outcome string
	// Sanitizer holds what ASan/UBSan reported when the target ran on this
	// input under instrumentation: undefined behaviour that the judge's plain
	// build turns into a wrong answer or a crash only sometimes.
	Sanitizer string
}

// Feedback returns the message that follows a round of local verification. It
// stays compact: one short block per attempt, then one explicit list of what to
// change. An empty attempt slice is a valid round.
func Feedback(round int, attempts []AttemptReport, notes string) string {
	tlMS := thresholdOf(attempts)

	hits := countHits(attempts)

	var b strings.Builder
	b.Grow(512 + 256*len(attempts))

	fmt.Fprintf(&b, "# Round %d verification\n\n", round)
	fmt.Fprintf(&b, "%d %s, %d %s. Kill threshold %d ms CPU.\n\n",
		len(attempts), attemptsWord(len(attempts)), hits, hitsWord(hits), tlMS)

	for i, a := range attempts {
		fmt.Fprintf(&b, "%d. %s | strategy %s | input %s\n",
			i+1, orDash(a.Artifact), orDash(a.Strategy), humanBytes(a.InputBytes))
		fmt.Fprintf(&b, "   reference: %s | target: %s\n",
			verdictLabel(a.RefVerdict), verdictLabel(a.TargetVerdict))
		if a.Rejected == "" {
			fmt.Fprintf(&b, "   %s\n", cpuLine(a, tlMS))
			if o := strings.TrimSpace(a.Outcome); o != "" {
				fmt.Fprintf(&b, "   outcome: %s\n", o)
			}
		} else {
			fmt.Fprintf(&b, "   rejected by the gate: %s\n", strings.TrimSpace(a.Rejected))
		}
		if d := oneLine(a.StdoutDiff, 400); d != "" {
			fmt.Fprintf(&b, "   stdout diff: %s\n", d)
		}
		if s := oneLine(a.StderrTail, 300); s != "" {
			fmt.Fprintf(&b, "   stderr tail: %s\n", s)
		}
		if s := strings.TrimSpace(a.Sanitizer); s != "" {
			b.WriteString("   sanitizer (ASan/UBSan) on this input, not a verdict but the bug's address:\n")
			for _, ln := range strings.Split(truncate(s, 1200), "\n") {
				if ln = strings.TrimSpace(ln); ln != "" {
					fmt.Fprintf(&b, "     %s\n", ln)
				}
			}
		}
		b.WriteString("\n")
	}

	if n := strings.TrimSpace(notes); n != "" {
		b.WriteString("## Gate notes\n")
		b.WriteString(truncate(n, 2000))
		b.WriteString("\n\n")
	}

	b.WriteString("## What to change\n")
	for _, line := range whatToChange(attempts) {
		fmt.Fprintf(&b, "- %s\n", line)
	}
	b.WriteString("\nReply with one tool block. Call finish with the artifact name only when the reference is clean and the target fails.\n")

	return b.String()
}

// thresholdOf returns the kill threshold the round was run under, falling back
// to the contest default when the harness reported none.
func thresholdOf(attempts []AttemptReport) int {
	for _, a := range attempts {
		if a.TLMS > 0 {
			return a.TLMS
		}
	}
	return DefaultTLMS
}

// countHits counts attempts that are real hits: the reference ran cleanly,
// the target did not, and the gate recorded no outcome against it.
func countHits(attempts []AttemptReport) int {
	n := 0
	for _, a := range attempts {
		if a.Rejected != "" || a.Outcome != "" {
			continue
		}
		if a.RefVerdict == model.VerdictOK && a.TargetVerdict.Fails() {
			n++
		}
	}
	return n
}

// whatToChange turns the round into explicit next steps. Every rule is driven
// by a failure mode the pipeline can actually observe.
func whatToChange(attempts []AttemptReport) []string {
	tlMS := thresholdOf(attempts)

	if len(attempts) == 0 {
		return []string{
			"No artifact reached the harness this round, so nothing was measured. Write the artifact and call finish with its name.",
		}
	}

	var out []string
	var rejected, refBad, survived, shortTL, checkerOK []AttemptReport
	var hits []int
	for i, a := range attempts {
		switch {
		case a.Rejected != "":
			rejected = append(rejected, a)
		case a.RefVerdict != model.VerdictOK:
			refBad = append(refBad, a)
		case a.Outcome == "" && a.TargetVerdict.Fails():
			hits = append(hits, i+1)
		case a.TargetVerdict == model.VerdictTL:
			shortTL = append(shortTL, a)
		case strings.Contains(a.Outcome, "checker accepts"):
			checkerOK = append(checkerOK, a)
		default:
			survived = append(survived, a)
		}
	}

	if len(hits) > 0 {
		names := make([]string, 0, len(hits))
		for _, i := range hits {
			names = append(names, fmt.Sprintf("#%d (%s)", i, orDash(attempts[i-1].Artifact)))
		}
		out = append(out, fmt.Sprintf("Attempt %s is already a hit. Stop tuning it: call finish with that artifact name and one sentence on the bug it exposes.", strings.Join(names, ", ")))
	}
	if len(rejected) > 0 {
		out = append(out, fmt.Sprintf("The gate refused %s, the first because %q. Fix the bytes before changing the idea: one space between numbers that share a line, one newline at the end, nothing else.",
			countPhrase(len(rejected), "attempt"), strings.TrimSpace(rejected[0].Rejected)))
	}
	if len(refBad) > 0 {
		worst := refBad[0]
		out = append(out, fmt.Sprintf("The reference solution did not finish cleanly on %s (it reported %s, first on %s). Those inputs are invalid rather than promising: stay inside the stated constraints and keep the case small enough for the reference to survive.",
			countPhrase(len(refBad), "attempt"), verdictLabel(worst.RefVerdict), orDash(worst.Artifact)))
	}
	if len(shortTL) > 0 {
		a := shortTL[0]
		need := a.TLNeedMS
		if need <= 0 {
			need = int64(tlMS)
		}
		out = append(out, fmt.Sprintf("The target was killed on %s but only after %s of CPU; a timeout verdict here needs at least %s measured locally, because the judge's machine is faster. Keep the shape that is slow and make it bigger or more adversarial, up to the statement's maximum.",
			orDash(a.Artifact), humanMS(a.CPUMs), humanMS(need)))
	}
	if len(checkerOK) > 0 {
		out = append(out, fmt.Sprintf("On %s the target's answer differs from the reference but the task's checker accepts it, so it is a valid alternative answer, not a bug. A hit on this task needs an answer the checker rejects, a crash, or a timeout.",
			countPhrase(len(checkerOK), "attempt")))
	}
	if len(survived) > 0 {
		biggest := 0
		var slowest int64
		var slowestNeed int64
		for _, a := range survived {
			if a.InputBytes > biggest {
				biggest = a.InputBytes
			}
			if a.CPUMs > slowest {
				slowest = a.CPUMs
				slowestNeed = a.TLNeedMS
			}
		}
		if biggest < 1000 {
			out = append(out, "The target answered correctly, and every input stayed tiny. Change the shape rather than the size: the edge of a range, a duplicate, an overflow, a degenerate branch, or the maximum allowed n.")
		} else {
			out = append(out, "The target answered correctly on inputs up to "+humanBytes(biggest)+". Either the bug needs a different structure, or this is a time problem and the input must grow toward the maximum the statement allows.")
		}
		if p := percentOf(slowest, tlMS); p >= 25 {
			need := slowestNeed
			if need <= 0 {
				need = int64(tlMS)
			}
			out = append(out, fmt.Sprintf("The target already spends %s of the %d ms kill threshold on the biggest case, so size is producing time: keep the shape and push the parameters to their stated maximum. A timeout verdict needs at least %s of local CPU.", humanMS(slowest), tlMS, humanMS(need)))
		}
	}
	if len(out) == 0 {
		out = append(out, "Nothing conclusive came back. Re-read the target for an assumption you have not exercised and change the hypothesis, not the parameters.")
	}
	return out
}

// verdictLabel renders an empty verdict as unknown instead of leaving a blank.
func verdictLabel(v model.Verdict) string {
	if v == "" {
		return "unknown"
	}
	return string(v)
}

// cpuLine states the target's CPU time against the kill threshold, which is the
// only number that decides a time-limit hit.
func cpuLine(a AttemptReport, tlMS int) string {
	if tlMS <= 0 {
		tlMS = DefaultTLMS
	}
	return fmt.Sprintf("cpu: target %s of the %d ms kill threshold (%s)",
		humanMS(a.CPUMs), tlMS, humanPercent(percentOf(a.CPUMs, tlMS)))
}

// percentOf is a safe percentage, because a zero threshold must not divide.
func percentOf(v int64, of int) float64 {
	if of <= 0 {
		return 0
	}
	return float64(v) * 100 / float64(of)
}

// humanPercent keeps the percentage readable at both ends of the scale, where a
// deterministic run is exactly zero and a blow-up is many times the threshold.
func humanPercent(p float64) string {
	if p >= 100 {
		return fmt.Sprintf("%.0f%%, over the threshold", p)
	}
	if p >= 10 {
		return fmt.Sprintf("%.0f%%", p)
	}
	return fmt.Sprintf("%.1f%%", p)
}

// attemptsWord pluralises the attempt count without the "(s)" shorthand.
func attemptsWord(n int) string {
	if n == 1 {
		return "attempt"
	}
	return "attempts"
}

// hitsWord pluralises the hit count.
func hitsWord(n int) string {
	if n == 1 {
		return "hit"
	}
	return "hits"
}

// humanMS renders milliseconds with a unit that reads well at any magnitude.
func humanMS(ms int64) string {
	switch {
	case ms < 1000:
		return fmt.Sprintf("%d ms", ms)
	default:
		return fmt.Sprintf("%.2f s", float64(ms)/1000)
	}
}

// humanBytes renders a size in the unit the model can compare at a glance.
func humanBytes(n int) string {
	switch {
	case n < 1024:
		return fmt.Sprintf("%d B", n)
	case n < 1024*1024:
		return fmt.Sprintf("%.1f KiB", float64(n)/1024)
	default:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1024*1024))
	}
}

// oneLine collapses a multi-line excerpt into one trimmed line of at most max
// runes, so a long diff cannot swallow the round report.
func oneLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > max {
		return string(r[:max]) + " [...]"
	}
	return s
}
