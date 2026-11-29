// Package model holds the shared data types of the countertest pipeline.
//
// Everything here is deliberately plain data with no behaviour beyond small
// helpers, because the same records are written to disk, fed to the LLM as
// metadata and read back by the final selector.
package model

import (
	"strconv"
	"strings"
	"time"
)

// Limits are the per-problem resource limits as published by the contest.
type Limits struct {
	TimeMS    int // intended limit, e.g. 2000
	TLMS      int // judge kill threshold, e.g. 4000
	MemoryMB  int // e.g. 256
	MaxInputB int // optional, 0 when unknown
}

// Sample is one published input/output pair from the statement.
type Sample struct {
	Input  string
	Output string
}

// Solution is one participant-provided solution file.
type Solution struct {
	Name   string // "1-1", "1-correct"
	Lang   string // "py" | "cpp"
	Path   string // absolute path on disk
	Source string // file contents (small, always kept in memory)
	// Diagnostics holds compiler warnings for the source when the run asked
	// for them (opt-in hints for the model). Never persisted.
	Diagnostics string `json:"-"`
	// SanitizerOnSamples holds ASan/UBSan findings from running the solution
	// on the published samples, when the run asked for them. Never persisted.
	SanitizerOnSamples string `json:"-"`
}

// Task is one problem of the contest with everything the platform publishes.
type Task struct {
	ID         int
	Title      string
	Statement  string // statement text with samples stripped out
	Limits     Limits
	Samples    []Sample
	Correct    Solution
	Wrong      []Solution
	AnswerMode AnswerMode
}

// AnswerMode says how an answer is compared to the reference solution.
type AnswerMode string

const (
	// AnswerUnique means a correct answer is compared by tokens directly.
	AnswerUnique AnswerMode = "unique"
	// AnswerMulti means several correct answers exist (e.g. 0 = "unknown"),
	// so a difference against the reference is not yet a proof.
	AnswerMulti AnswerMode = "multi"
	// AnswerUnknown means we have not decided yet; treated as AnswerMulti.
	AnswerUnknown AnswerMode = "unknown"
)

// Verdict is the classification of a single run of a single solution.
type Verdict string

const (
	VerdictOK      Verdict = "OK"      // ran, exited normally
	VerdictWA      Verdict = "WA"      // wrong answer vs the reference
	VerdictTL      Verdict = "TL"      // exceeded the kill threshold
	VerdictRE      Verdict = "RE"      // non-zero exit / crash
	VerdictML      Verdict = "ML"      // memory limit
	VerdictCE      Verdict = "CE"      // did not compile
	VerdictInvalid Verdict = "INVALID" // input rejected by the reference or the gate
	VerdictError   Verdict = "ERROR"   // harness failure, not the solution's fault
)

// Fails reports whether this verdict breaks the solution. ERROR and CE are
// harness problems, not hacks, and are intentionally excluded.
func (v Verdict) Fails() bool {
	switch v {
	case VerdictWA, VerdictTL, VerdictRE, VerdictML:
		return true
	}
	return false
}

// RunResult is the outcome of one execution.
type RunResult struct {
	Verdict  Verdict
	CPUms    int64
	Wallms   int64
	Stdout   string
	Stderr   string
	ExitCode int
	// PeakRSSMB is the maximum resident set size of the child in MiB, 0 when
	// the platform does not report it.
	PeakRSSMB int64
}

// Evidence is what a candidate is allowed to claim: it is the proof record
// that the final selector reads, so it must be enough to re-rank a candidate
// without asking the model again.
type Evidence struct {
	RefCPUMs      int64   `json:"ref_cpu_ms"`
	TargetCPUMs   int64   `json:"target_cpu_ms"`
	RefVerdict    Verdict `json:"ref_verdict"`
	TargetVerdict Verdict `json:"target_verdict"`
	Margin        float64 `json:"margin"`       // target cpu / tl threshold
	Canonical     bool    `json:"canonical"`    // bytes passed the judge's byte rules unchanged (no CRLF or trailing blank lines to drop)
	SampleCount   int     `json:"sample_count"` // distinct inputs behind this claim
	// InputValid records what the synthesised input validator said: "ok",
	// "rejected", "error: ..." or "" when no validator was available.
	InputValid string `json:"input_valid,omitempty"`
}

// Candidate is a single proposed countertest plus the proof it carries.
type Candidate struct {
	ID         string `json:"id"`
	TaskID     int    `json:"task_id"`
	Target     string `json:"target"` // solution name, e.g. "1-3"
	Strategy   string `json:"strategy"`
	InputPath  string `json:"input_path"`
	InputSHA   string `json:"input_sha"`
	InputBytes int    `json:"input_bytes"`
	InputLines int    `json:"input_lines"`
	// Artifact says what produced the input: "generator" (a Python program
	// sampled with seeds), "literal" (a file used byte for byte) or "fuzz"
	// (the task spec's generator driven by the harness).
	Artifact string   `json:"artifact,omitempty"`
	Evidence Evidence `json:"evidence"`
	Score    float64  `json:"score"`
	Accepted bool     `json:"accepted"`
	// Fallback marks a near miss that is worth submitting only when the pair
	// has no proof: a valid input on which the target's predicted judge time
	// sits at the kill threshold but the local margin was not reached. The
	// judge's own history shows such inputs are accepted as TL hacks.
	Fallback bool   `json:"fallback,omitempty"`
	Reject   string `json:"reject,omitempty"`
	Notes    string `json:"notes,omitempty"`
	// BugClass and Hypothesis come from the triage step and explain why this
	// strategy was chosen for this solution.
	BugClass   string `json:"bug_class,omitempty"`
	Hypothesis string `json:"hypothesis,omitempty"`
	// TokensIn and TokensOut are the model tokens spent on this pair up to and
	// including the strategy that produced the candidate.
	TokensIn  int `json:"tokens_in,omitempty"`
	TokensOut int `json:"tokens_out,omitempty"`
	// Attempts counts candidate inputs that went through the gate for this
	// pair before this one, and Strategies how many strategies were started.
	Attempts   int       `json:"attempts,omitempty"`
	Strategies int       `json:"strategies_tried,omitempty"`
	ElapsedMS  int64     `json:"elapsed_ms,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// SubmissionPair returns the contest's task-solution identifier for a target.
func SubmissionPair(taskID int, target string) string {
	prefix := strconv.Itoa(taskID) + "-"
	return prefix + strings.TrimPrefix(target, prefix)
}

// Pair identifies one unit of work: a task and one of its broken solutions.
type Pair struct {
	TaskID   int
	Solution string
}

func (p Pair) String() string { return itoa(p.TaskID) + "-" + p.Solution }

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [20]byte
	n := len(b)
	neg := i < 0
	if neg {
		i = -i
	}
	for i > 0 {
		n--
		b[n] = byte('0' + i%10)
		i /= 10
	}
	if neg {
		n--
		b[n] = '-'
	}
	return string(b[n:])
}
