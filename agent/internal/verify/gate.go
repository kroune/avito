// Package verify is the acceptance gate: it decides whether a proposed input is
// a proof-grade countertest or just a candidate.
//
// The gate deliberately proves three separate things and never confuses them:
// the reference solution accepts the input, the target solution fails on it, and
// the failure class is one the judge will count. Validity against the statement
// is delegated to the task's mandatory C++ spec; validity against the judge's
// byte rules is checked here, by rejection rather than by rewriting, so that
// the proof is always about the bytes that will be submitted.
package verify

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"hackagent/internal/checker"
	"hackagent/internal/model"
	"hackagent/internal/runner"
)

// Gate runs the reference and the target solutions on candidate inputs.
type Gate struct {
	Runner runner.Runner

	// AlreadyProven lets the caller discard work for a pair solved by another
	// worker while this input was waiting or the reference was running.
	AlreadyProven func(taskID int, target string) bool

	// MinMargin raises the per-language calibrated margin; it never lowers it.
	// It is the required ratio of the target's CPU time to the judge kill
	// threshold for a timeout to count as proven. 1.0 means "just over the line",
	// which is a coin flip on unknown hardware; 1.5 is a reasonable default.
	MinMargin float64
	// CheckerFor returns the path of a validated checker for the task, or "" when
	// none exists. When it returns a path, multi-answer tasks use it instead of
	// refusing output differences.
	CheckerFor func(t model.Task) string

	// ValidatorFor returns the task's mandatory compiled C++ spec. Validate is
	// normally spec.Validate. A missing spec or an execution error fails closed:
	// neither standalone Python validators nor unchecked reference runs are a
	// production fallback.
	ValidatorFor func(t model.Task) string
	Validate     func(ctx context.Context, specPath, inputPath string) (ok bool, reason string, err error)

	// OnCheckerFailure is called when a checker rejects the reference's own
	// output on an input, which proves the checker wrong rather than the
	// target. The checker is then ignored for that task for the rest of the
	// run; the callback lets the caller persist the evidence.
	OnCheckerFailure func(t model.Task, inputPath, reason string)
	suspect          sync.Map // task ID -> reason the checker is distrusted
}

// CheckerSuspect reports whether the task's checker was caught rejecting the
// reference's own output during this run.
func (g *Gate) CheckerSuspect(taskID int) (string, bool) {
	v, ok := g.suspect.Load(taskID)
	if !ok {
		return "", false
	}
	return v.(string), true
}

// RejectionKind identifies why a gate stopped. Callers must not infer spec
// failure from an empty reference verdict: server-solved pairs and target
// execution failures are deliberately unrelated to input-spec repair.
type RejectionKind string

const (
	RejectNone               RejectionKind = ""
	RejectAlreadyProven      RejectionKind = "already_proven"
	RejectInputSize          RejectionKind = "input_size"
	RejectInputBytes         RejectionKind = "input_bytes"
	RejectSpecUnavailable    RejectionKind = "spec_unavailable"
	RejectSpecExecution      RejectionKind = "spec_execution"
	RejectValidation         RejectionKind = "validation"
	RejectReferenceExecution RejectionKind = "reference_execution"
	RejectReferenceFailure   RejectionKind = "reference_failure"
	RejectTargetExecution    RejectionKind = "target_execution"
	RejectTarget             RejectionKind = "target"
)

// Result of one gate check.
type Result struct {
	Candidate model.Candidate
	Accepted  bool
	Reason    string
	Kind      RejectionKind
	// Fallback is set on a rejected result whose input is valid and whose
	// predicted judge time reaches FallbackFraction of the kill threshold.
	// The candidate carries a low score and is only submitted when the pair
	// has nothing proven.
	Fallback bool
}

// FallbackFraction is how close to the kill threshold a predicted judge time
// must be for a non-proof to be kept as a last-resort submission.
const FallbackFraction = 0.9

// RequiredMargin is the fraction of the kill threshold a target must burn in
// local CPU before the gate believes a timeout: the per-language calibration
// raised to MinMargin when that is higher.
func (g *Gate) RequiredMargin(lang string) float64 {
	margin := MarginFor(lang)
	if g.MinMargin > margin {
		margin = g.MinMargin
	}
	return margin
}

// Check validates one input file against one target solution.
func (g *Gate) Check(ctx context.Context, t model.Task, target model.Solution, inputPath, strategy, workDir string) (Result, error) {
	if g.AlreadyProven != nil && g.AlreadyProven(t.ID, target.Name) {
		return Result{Reason: "pair already proven", Kind: RejectAlreadyProven}, nil
	}
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	raw, err := os.ReadFile(inputPath)
	if err != nil {
		return Result{}, err
	}
	if t.Limits.MaxInputB > 0 && len(raw) > t.Limits.MaxInputB {
		return Result{Reason: fmt.Sprintf("input is %d bytes, statement limit is %d", len(raw), t.Limits.MaxInputB), Kind: RejectInputSize}, nil
	}
	if len(raw) == 0 {
		return Result{Reason: "empty input", Kind: RejectInputBytes}, nil
	}
	norm, changed, berr := Normalize(raw)
	if berr != nil {
		return Result{Reason: "input violates the judge's byte rules: " + berr.Error(), Kind: RejectInputBytes}, nil
	}
	canonical := string(norm)
	canonPath := filepath.Join(workDir, "candidate.in")
	if err := os.WriteFile(canonPath, norm, 0o644); err != nil {
		return Result{}, err
	}
	sum := sha256.Sum256(norm)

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

	// Validity is mandatory and checked before anything runs. Exit 2, a
	// timeout, or a missing artifact is not a verdict and can never be bypassed.
	if g.ValidatorFor == nil || g.Validate == nil {
		res.Candidate.Evidence.InputValid = "error: mandatory C++ task spec is not configured"
		res.Reason = "mandatory C++ task spec is not configured"
		res.Kind = RejectSpecUnavailable
		return res, nil
	}
	specPath := g.ValidatorFor(t)
	if specPath == "" {
		res.Candidate.Evidence.InputValid = "error: no working C++ task spec"
		res.Reason = "no working C++ task spec for task"
		res.Kind = RejectSpecUnavailable
		return res, nil
	}
	ok, reason, verr := g.Validate(ctx, specPath, canonPath)
	switch {
	case verr != nil:
		res.Candidate.Evidence.InputValid = "error: " + verr.Error()
		res.Reason = "spec execution failed closed: " + verr.Error()
		res.Kind = RejectSpecExecution
		return res, nil
	case !ok:
		res.Candidate.Evidence.InputValid = "rejected"
		res.Reason = "input violates the statement: " + reason
		res.Kind = RejectValidation
		return res, nil
	default:
		res.Candidate.Evidence.InputValid = "ok"
	}

	ref, err := g.Runner.Run(ctx, runner.Spec{Sol: t.Correct, Input: canonPath, Limits: t.Limits})
	if err != nil {
		return Result{}, err
	}
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	res.Candidate.Evidence.RefVerdict = ref.Verdict
	res.Candidate.Evidence.RefCPUMs = ref.CPUms
	switch ref.Verdict {
	case model.VerdictOK:
	case model.VerdictCE, model.VerdictError:
		res.Reason = "harness could not run the reference: " + string(ref.Verdict)
		res.Kind = RejectReferenceExecution
		return res, nil
	default:
		// The evidence stays on the result: a caller that drives a spec's
		// generator needs to know that the reference, not the target, failed.
		res.Reason = "reference solution did not accept the input: " + string(ref.Verdict) + shortTail(ref.Stderr)
		res.Kind = RejectReferenceFailure
		return res, nil
	}

	if g.AlreadyProven != nil && g.AlreadyProven(t.ID, target.Name) {
		res.Reason = "pair already proven while the reference was running"
		res.Kind = RejectAlreadyProven
		return res, nil
	}
	targetRes, err := g.Runner.Run(ctx, runner.Spec{Sol: target, Input: canonPath, Limits: t.Limits})
	if err != nil {
		return Result{}, err
	}
	if ctx.Err() != nil {
		return Result{}, ctx.Err()
	}
	res.Candidate.Evidence.TargetVerdict = targetRes.Verdict
	res.Candidate.Evidence.TargetCPUMs = targetRes.CPUms
	tlms := t.Limits.TLMS
	if tlms <= 0 {
		tlms = t.Limits.TimeMS
	}
	if tlms > 0 {
		res.Candidate.Evidence.Margin = float64(targetRes.CPUms) / float64(tlms)
	}
	res.Kind = RejectTarget

	switch targetRes.Verdict {
	case model.VerdictCE, model.VerdictError:
		res.Reason = "target did not execute: " + string(targetRes.Verdict)
		res.Kind = RejectTargetExecution
		return res, nil

	case model.VerdictTL:
		// The required margin is calibrated per language against the judge's
		// own verdict history (see speed.go); MinMargin only raises it.
		margin := g.RequiredMargin(target.Lang)
		if res.Candidate.Evidence.Margin < margin {
			res.Reason = fmt.Sprintf("timeout margin %.2f below the %.2f required for %s, predicted %d ms of the %d ms limit on the judge",
				res.Candidate.Evidence.Margin, margin, target.Lang, PredictedJudgeMS(target.Lang, targetRes.CPUms), tlms)
			g.markFallback(&res, target.Lang, targetRes.CPUms, tlms)
			return res, nil
		}
		res.Accepted = true
		res.Candidate.Score = 100 + 10*res.Candidate.Evidence.Margin

	case model.VerdictRE, model.VerdictML:
		if targetRes.Verdict == model.VerdictRE && !strings.HasSuffix(string(norm), "\n\n") {
			// Judge quirk, measured in the final stage: on "0\n" four Python
			// solutions that read a second line crashed here with EOFError
			// and were NOT_HACKED there, while a solution with a real logic
			// bug on the same bytes was HACKED. The judge evidently feeds
			// the input with a trailing blank line, so a crash that the
			// padded input does not reproduce is not a proof.
			padded := canonPath + ".padded"
			if werr := os.WriteFile(padded, append(append([]byte(nil), norm...), '\n'), 0o644); werr == nil {
				again, rerr := g.Runner.Run(ctx, runner.Spec{Sol: target, Input: padded, Limits: t.Limits})
				_ = os.Remove(padded)
				if rerr == nil && again.Verdict != model.VerdictRE {
					res.Reason = "target crashes on the exact bytes but not with a trailing blank line, which is what the judge feeds (EOF on a missing line is not reproduced there)"
					res.Candidate.Evidence.TargetVerdict = again.Verdict
					res.Kind = RejectTarget
					if again.Verdict == model.VerdictOK {
						if _, same := runner.Compare(ref.Stdout, again.Stdout); same {
							return res, nil
						}
						res.Reason += "; the padded run's output differs from the reference, resubmit with the blank line"
					}
					return res, nil
				}
			}
		}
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
			g.markFallback(&res, target.Lang, targetRes.CPUms, tlms)
			return res, nil
		}
		if g.isMultiAnswer(t) {
			path := ""
			if g.CheckerFor != nil {
				path = g.CheckerFor(t)
			}
			if why, bad := g.CheckerSuspect(t.ID); bad {
				res.Reason = "outputs differ from the reference, but the task's checker is distrusted since it rejected the reference's own output (" + why + ")"
				return res, nil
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
			// Before a rejection counts, the checker must accept the
			// reference's own output on the same input. A checker that
			// rejects the author's answer is broken, and every rejection it
			// produced would be a manufactured proof.
			selfOK, selfReason, selfErr := checker.Run(ctx, path, canonPath, ref.Stdout, ref.Stdout)
			if selfErr != nil {
				res.Reason = "checker failed on the reference's own output: " + selfErr.Error()
				return res, nil
			}
			if !selfOK {
				why := "checker rejects the reference's own output: " + selfReason
				g.suspect.LoadOrStore(t.ID, why)
				if g.OnCheckerFailure != nil {
					g.OnCheckerFailure(t, canonPath, selfReason)
				}
				res.Reason = "outputs differ, but the " + why + "; checker distrusted for this run"
				return res, nil
			}
			res.Accepted = true
			res.Kind = RejectNone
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
	if res.Accepted {
		res.Kind = RejectNone
	}
	return res, nil
}

func (g *Gate) isMultiAnswer(t model.Task) bool {
	return t.AnswerMode == model.AnswerMulti || t.AnswerMode == model.AnswerUnknown
}

// Normalize applies the judge's byte rules to a candidate. It rejects, naming
// the rule, every shape the judge was measured to reject: a UTF-8 BOM, a NUL
// byte, any non-ASCII byte, a lone carriage return, a blank line before the
// end of the content, and a run of blanks of more than MaxBlankRun bytes on
// one line. Numeric plus signs are rejected by ValidatorIO's integer grammar,
// not here, because a task may legitimately declare a string token such as
// "+". It changes bytes only in the two ways the
// judge demonstrably does not care about: CRLF becomes LF and whitespace-only
// lines after the last content line are dropped. A missing final newline is
// left missing, because the judge accepts it and one extra byte can push a
// cap-sized input over the size cap. It reports whether anything changed. Spacing inside a line is left exactly as given: the judge
// accepts it and the proof must be for the submitted bytes.
func Normalize(raw []byte) ([]byte, bool, error) {
	if len(raw) >= 3 && raw[0] == 0xEF && raw[1] == 0xBB && raw[2] == 0xBF {
		return nil, false, fmt.Errorf("UTF-8 BOM at the start of the file")
	}
	for i, b := range raw {
		switch {
		case b == 0:
			return nil, false, fmt.Errorf("NUL byte at offset %d", i)
		case b >= 0x80:
			return nil, false, fmt.Errorf("non-ASCII byte 0x%02x at offset %d", b, i)
		}
	}
	s := string(raw)
	changed := false
	if strings.Contains(s, "\r\n") {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		changed = true
	}
	if i := strings.IndexByte(s, '\r'); i >= 0 {
		return nil, false, fmt.Errorf("lone carriage return at offset %d", i)
	}
	lines := strings.Split(s, "\n")
	hadFinalNewline := strings.HasSuffix(s, "\n")
	if hadFinalNewline {
		lines = lines[:len(lines)-1]
	}
	last := len(lines)
	for last > 0 && strings.TrimLeft(lines[last-1], " \t") == "" {
		last--
	}
	if last == 0 {
		return nil, false, fmt.Errorf("input holds no tokens")
	}
	if last != len(lines) {
		changed = true
	}
	lines = lines[:last]
	for i, ln := range lines {
		if strings.TrimLeft(ln, " \t") == "" {
			return nil, false, fmt.Errorf("blank line %d before the end of the content", i+1)
		}
		if run := longestBlankRun(ln); run > MaxBlankRun {
			return nil, false, fmt.Errorf("line %d holds a run of %d blanks; the judge rejects a megabyte of padding", i+1, run)
		}
	}
	out := strings.Join(lines, "\n")
	if hadFinalNewline || last != len(lines) {
		out += "\n"
	}
	return []byte(out), changed, nil
}

// MaxBlankRun is the longest run of blanks on one line the gate lets through.
// A submitted input with a run of 102400 blanks was judged a valid test, and
// a 1 MiB run was not, so the line sits at the largest run seen accepted.
const MaxBlankRun = 102400

func longestBlankRun(s string) int {
	best, cur := 0, 0
	for i := 0; i < len(s); i++ {
		if s[i] == ' ' || s[i] == '\t' {
			cur++
			if cur > best {
				best = cur
			}
		} else {
			cur = 0
		}
	}
	return best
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

// markFallback keeps a valid, surviving input as a last-resort submission when
// the target's predicted judge time is within FallbackFraction of the kill
// threshold. The score stays far below any proof so a fallback never outranks
// one, and rises with the predicted time so the closest near miss is chosen.
func (g *Gate) markFallback(res *Result, lang string, cpuMS int64, tlms int) {
	if tlms <= 0 || cpuMS <= 0 {
		return
	}
	pred := PredictedJudgeMS(lang, cpuMS)
	if float64(pred) < FallbackFraction*float64(tlms) {
		return
	}
	res.Fallback = true
	res.Candidate.Fallback = true
	res.Candidate.Score = 10 * float64(pred) / float64(tlms)
	res.Candidate.Notes = fmt.Sprintf("near-miss timeout: %d ms locally predicts %d ms on the judge against a %d ms threshold; not a proof", cpuMS, pred, tlms)
}
