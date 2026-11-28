// Package verify is the acceptance gate: it decides whether a proposed input is
// a proof-grade countertest or just a candidate.
//
// The gate deliberately proves three separate things and never confuses them:
// the reference solution accepts the input, the target solution fails on it, and
// the failure class is one the judge will count. Validity is not proved here: the
// judge's own validator is hidden, so the only defence is that inputs are produced
// canonically.
package verify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"hackagent/internal/checker"
	"hackagent/internal/model"
	"hackagent/internal/runner"
)

// Gate runs the reference and the target solutions on candidate inputs.
type Gate struct {
	Runner runner.Runner

	// MinMargin is the required ratio of the target's CPU time to the judge kill
	// threshold for a timeout to count as proven. 1.0 means "just over the line",
	// which is a coin flip on unknown hardware; 1.5 is a reasonable default.
	MinMargin float64
	// Repeats is the number of timed repetitions for the target solution.
	Repeats int
	// MaxInputBytes caps candidate size when the statement states a limit.
	MaxInputBytes int

	// CheckerFor returns the path of a validated checker for the task, or "" when
	// none exists. When it returns a path, multi-answer tasks use it instead of
	// refusing output differences.
	CheckerFor func(t model.Task) string

	// ValidatorFor returns the path of a validated input validator for the task,
	// or "" when none exists. Validate runs it: ok is false with a reason when
	// the input breaks a constraint of the statement; err means the validator
	// itself failed, which is noted but does not reject the candidate.
	ValidatorFor func(t model.Task) string
	Validate     func(ctx context.Context, validatorPath, inputPath string) (ok bool, reason string, err error)
}

// Result of one gate check.
type Result struct {
	Candidate model.Candidate
	Accepted  bool
	Reason    string
}

// Check validates one input file against one target solution.
func (g *Gate) Check(ctx context.Context, t model.Task, target model.Solution, inputPath, strategy, workDir string) (Result, error) {
	raw, err := os.ReadFile(inputPath)
	if err != nil {
		return Result{}, err
	}
	if g.MaxInputBytes > 0 && len(raw) > g.MaxInputBytes {
		return Result{Reason: fmt.Sprintf("input is %d bytes, statement limit is %d", len(raw), g.MaxInputBytes)}, nil
	}
	if len(raw) == 0 {
		return Result{Reason: "empty input"}, nil
	}
	canonical, changed := Canonicalize(string(raw))
	canonPath := filepath.Join(workDir, "candidate.in")
	if err := os.WriteFile(canonPath, []byte(canonical), 0o644); err != nil {
		return Result{}, err
	}
	sum := sha256.Sum256([]byte(canonical))

	res := Result{
		Candidate: model.Candidate{
			TaskID:     t.ID,
			Target:     target.Name,
			Strategy:   strategy,
			InputPath:  canonPath,
			InputSHA:   hex.EncodeToString(sum[:12]),
			InputBytes: len(canonical),
			InputLines: strings.Count(canonical, "\n"),
			Evidence:   model.Evidence{Canonical: !changed},
		},
	}

	// Validity is checked before anything runs: an input the statement forbids
	// is not a countertest whatever the solutions do with it.
	if g.ValidatorFor != nil && g.Validate != nil {
		if vp := g.ValidatorFor(t); vp != "" {
			ok, reason, verr := g.Validate(ctx, vp, canonPath)
			switch {
			case verr != nil:
				res.Candidate.Evidence.InputValid = "error: " + verr.Error()
			case !ok:
				res.Candidate.Evidence.InputValid = "rejected"
				res.Reason = "input violates the statement: " + reason
				return res, nil
			default:
				res.Candidate.Evidence.InputValid = "ok"
			}
		}
	}

	ref, err := g.Runner.Run(ctx, runner.Spec{Sol: t.Correct, Input: canonPath, Limits: t.Limits, Repeats: 1})
	if err != nil {
		return Result{}, err
	}
	res.Candidate.Evidence.RefVerdict = ref.Verdict
	res.Candidate.Evidence.RefCPUMs = ref.CPUms
	switch ref.Verdict {
	case model.VerdictOK:
	case model.VerdictCE, model.VerdictError:
		return Result{Reason: "harness could not run the reference: " + string(ref.Verdict)}, nil
	default:
		return Result{Reason: "reference solution did not accept the input: " + string(ref.Verdict) +
			shortTail(ref.Stderr)}, nil
	}

	// The cheap pass runs once so that many candidates can be screened in
	// parallel. Only a timeout is worth a slow, serialised timing pass: a timeout
	// is the one verdict whose truth depends on the machine being quiet.
	targetRes, err := g.Runner.Run(ctx, runner.Spec{Sol: target, Input: canonPath, Limits: t.Limits, Repeats: 1})
	if err != nil {
		return Result{}, err
	}
	if targetRes.Verdict == model.VerdictTL && g.Repeats > 1 {
		repeats := g.Repeats
		targetRes, err = g.Runner.Run(ctx, runner.Spec{Sol: target, Input: canonPath, Limits: t.Limits, Repeats: repeats})
		if err != nil {
			return Result{}, err
		}
	}
	res.Candidate.Evidence.TargetVerdict = targetRes.Verdict
	res.Candidate.Evidence.TargetCPUMs = targetRes.CPUms
	res.Candidate.Evidence.TargetRepeat = targetRes.CPUList
	tlms := t.Limits.TLMS
	if tlms <= 0 {
		tlms = t.Limits.TimeMS
	}
	if tlms > 0 {
		res.Candidate.Evidence.Margin = float64(targetRes.CPUms) / float64(tlms)
	}

	switch targetRes.Verdict {
	case model.VerdictCE, model.VerdictError:
		return Result{Reason: "target did not execute: " + string(targetRes.Verdict)}, nil

	case model.VerdictTL:
		margin := g.MinMargin
		if margin <= 0 {
			margin = 1.4
		}
		if res.Candidate.Evidence.Margin < margin {
			res.Reason = fmt.Sprintf("timeout margin %.2f below required %.2f", res.Candidate.Evidence.Margin, margin)
			return res, nil
		}
		res.Accepted = true
		res.Candidate.Score = 100 + 10*res.Candidate.Evidence.Margin

	case model.VerdictRE, model.VerdictML:
		res.Accepted = true
		// A crash is the strongest evidence: it cannot be explained by a checker
		// difference. Memory failures on a huge input are slightly weaker.
		if targetRes.Verdict == model.VerdictML {
			res.Candidate.Score = 90
		} else {
			res.Candidate.Score = 95
		}
		res.Candidate.Notes = shortTail(targetRes.Stderr)

	case model.VerdictOK:
		v, same := runner.Compare(ref.Stdout, targetRes.Stdout)
		if v == model.VerdictOK && same {
			res.Reason = "target produced the same answer as the reference"
			return res, nil
		}
		if g.isMultiAnswer(t) {
			path := ""
			if g.CheckerFor != nil {
				path = g.CheckerFor(t)
			}
			if path == "" {
				res.Reason = "outputs differ from the reference (" + diffNote(ref.Stdout, targetRes.Stdout) +
					"), but the problem may have several correct answers; a difference is not proof without a checker"
				return res, nil
			}
			// A checker error is never evidence: the only accepted outcome is an
			// explicit rejection of the target's output.
			ok, reason, err := checker.Run(ctx, path, canonPath, ref.Stdout, targetRes.Stdout)
			if err != nil {
				res.Reason = "checker failed: " + err.Error()
				return res, nil
			}
			if ok {
				res.Reason = "checker accepts the target's output"
				return res, nil
			}
			res.Accepted = true
			res.Candidate.Evidence.TargetVerdict = model.VerdictWA
			res.Candidate.Score = 75
			res.Candidate.Notes = "checker rejected target output: " + reason
			return res, nil
		}
		res.Accepted = true
		res.Candidate.Evidence.TargetVerdict = model.VerdictWA
		res.Candidate.Score = 80
		res.Candidate.Notes = diffNote(ref.Stdout, targetRes.Stdout)
	}
	return res, nil
}

func (g *Gate) isMultiAnswer(t model.Task) bool {
	return t.AnswerMode == model.AnswerMulti || t.AnswerMode == model.AnswerUnknown
}

// Canonicalize rewrites an input into the shape the judge's validator is most
// likely to accept: single spaces, no padding, no empty lines, one trailing
// newline. It reports whether anything changed, which is worth keeping in the
// proof record because the judge demonstrably cares about byte shape.
func Canonicalize(s string) (string, bool) {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	out := make([]string, 0, len(lines))
	for _, ln := range lines {
		ln = strings.TrimRight(ln, " \t")
		ln = collapseSpaces(strings.TrimLeft(ln, " \t"))
		out = append(out, ln)
	}
	// Empty lines carry no meaning in this problem set and are the shape most
	// likely to be rejected by a strict validator, so they are dropped entirely.
	compact := out[:0]
	for _, ln := range out {
		if ln == "" {
			continue
		}
		compact = append(compact, ln)
	}
	out = compact
	res := strings.Join(out, "\n")
	if res != "" {
		res += "\n"
	}
	return res, res != s
}

func collapseSpaces(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	space := false
	for _, r := range s {
		if r == ' ' || r == '\t' {
			if space {
				continue
			}
			space = true
			b.WriteRune(' ')
			continue
		}
		space = false
		b.WriteRune(r)
	}
	return strings.TrimRight(b.String(), " ")
}

func diffNote(ref, got string) string {
	rt, gt := strings.Fields(ref), strings.Fields(got)
	for i := 0; i < len(rt) && i < len(gt); i++ {
		if rt[i] != gt[i] {
			return fmt.Sprintf("first difference at token %d: ref=%q target=%q", i+1, clip(rt[i]), clip(gt[i]))
		}
	}
	return fmt.Sprintf("token counts differ: ref=%d target=%d", len(rt), len(gt))
}

func clip(s string) string {
	if len(s) <= 40 {
		return s
	}
	return s[:40] + "…"
}

func shortTail(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	lines := strings.Split(s, "\n")
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	out := strings.Join(lines, " | ")
	if len(out) > 300 {
		out = out[:300]
	}
	return " (" + out + ")"
}
