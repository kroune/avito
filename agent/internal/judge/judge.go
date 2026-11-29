// Package judge replays the contest judge locally: same three verdicts, same
// acceptance semantics, so countertests can be checked after the stage closed
// and before the final opens.
//
// The real judge accepts a file named <task>-<solution>.in and answers one of
//
//	Некорректный тест     — the hidden validator rejected the input, or the
//	                        reference solution did not handle it;
//	Неудачный взлом       — valid input, the wrong solution survived it;
//	Удачный взлом         — the wrong solution failed with a wrong answer,
//	                        a crash or a memory failure;
//	Удачный взлом (TL)    — the wrong solution exceeded the kill threshold.
//
// Differences from verify.Gate are deliberate: the judge runs once and has no
// timing margin, so a TL verdict here is what the judge would most likely say
// on quiet hardware, while the gate demands margin before it believes one.
package judge

import (
	"archive/zip"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"hackagent/internal/checker"
	"hackagent/internal/model"
	"hackagent/internal/runner"
	"hackagent/internal/verify"
)

// Verdict strings, byte for byte as the cabinet prints them.
const (
	VerdictInvalid = "Некорректный тест"
	VerdictNoHack  = "Неудачный взлом"
	VerdictHack    = "Удачный взлом"
	VerdictHackTL  = "Удачный взлом (TL)"
)

// Result is the judgement of one submitted file.
type Result struct {
	Name    string `json:"name"` // file name as submitted, e.g. "4-1.in"
	Pair    string `json:"pair"` // "4-1" when the name parses
	Verdict string `json:"verdict"`
	Detail  string `json:"detail,omitempty"` // why, with measured numbers
	CPUMs   int64  `json:"cpu_ms,omitempty"`
	// Lang and LimitMS describe the measurement, so a replay can compare the
	// local CPU time with the judge's own verdict and calibrate the ratio.
	Lang    string `json:"lang,omitempty"`
	LimitMS int    `json:"limit_ms,omitempty"`
	// Uncertain is set when the local judgement can differ from the real
	// judge: a multi-answer task without a trusted checker, or a timeout
	// within 30% of the threshold, where hardware speed decides.
	Uncertain string `json:"uncertain,omitempty"`
}

// Judge evaluates submissions against the local material.
type Judge struct {
	Tasks  []model.Task
	Runner runner.Runner
	// ValidatorFor returns the mandatory compiled C++ task spec. There is no
	// standalone-validator or unchecked fallback in local judgement.
	ValidatorFor func(t model.Task) string
	Validate     func(ctx context.Context, validatorPath, inputPath string) (ok bool, reason string, err error)
	// CheckerFor returns a validated output checker for multi-answer tasks.
	CheckerFor func(t model.Task) string
	// Dir, when set, keeps a history: one JSONL line per judged file plus a
	// copy of the input, mirroring what the cabinet remembers.
	Dir string
}

var nameRe = regexp.MustCompile(`^(\d+)-(\d+)\.in$`)

// File judges one named input. The name must be "<task>-<solution>.in".
func (j *Judge) File(ctx context.Context, name string, data []byte) Result {
	res := Result{Name: filepath.Base(name)}
	m := nameRe.FindStringSubmatch(res.Name)
	if m == nil {
		res.Verdict = VerdictInvalid
		res.Detail = "file name must be <task>-<solution>.in"
		return res
	}
	res.Pair = m[1] + "-" + m[2]
	var task *model.Task
	for i := range j.Tasks {
		if fmt.Sprint(j.Tasks[i].ID) == m[1] {
			task = &j.Tasks[i]
		}
	}
	if task == nil {
		res.Verdict = VerdictInvalid
		res.Detail = "unknown task " + m[1]
		return res
	}
	var target *model.Solution
	for i := range task.Wrong {
		if task.Wrong[i].Name == res.Pair {
			target = &task.Wrong[i]
		}
	}
	if target == nil {
		res.Verdict = VerdictInvalid
		res.Detail = "unknown solution " + res.Pair
		return res
	}
	r := j.judge(ctx, *task, *target, data, res)
	j.remember(r, data)
	return r
}

func (j *Judge) judge(ctx context.Context, t model.Task, target model.Solution, data []byte, res Result) Result {
	if t.Limits.MaxInputB > 0 && len(data) > t.Limits.MaxInputB {
		res.Verdict = VerdictInvalid
		res.Detail = fmt.Sprintf("input is %d bytes, statement limit is %d", len(data), t.Limits.MaxInputB)
		return res
	}
	// The byte rules measured on the real validator come first, exactly as
	// they bind there: reject hard violations, tolerate CRLF and trailing
	// whitespace-only lines.
	normalized, _, err := verify.Normalize(data)
	if err != nil {
		res.Verdict = VerdictInvalid
		res.Detail = "byte rules: " + err.Error()
		return res
	}
	dir, derr := os.MkdirTemp("", "judge-")
	if derr != nil {
		res.Verdict = VerdictInvalid
		res.Detail = "harness: " + derr.Error()
		return res
	}
	defer os.RemoveAll(dir)
	in := filepath.Join(dir, "candidate.in")
	if err := os.WriteFile(in, normalized, 0o644); err != nil {
		res.Verdict = VerdictInvalid
		res.Detail = "harness: " + err.Error()
		return res
	}

	if j.ValidatorFor == nil || j.Validate == nil {
		res.Verdict = VerdictInvalid
		res.Detail = "mandatory C++ task spec is not configured"
		return res
	}
	specPath := j.ValidatorFor(t)
	if specPath == "" {
		res.Verdict = VerdictInvalid
		res.Detail = "no working C++ task spec"
		return res
	}
	ok, reason, verr := j.Validate(ctx, specPath, in)
	if verr != nil {
		res.Verdict = VerdictInvalid
		res.Detail = "spec execution failed closed: " + verr.Error()
		return res
	}
	if !ok {
		res.Verdict = VerdictInvalid
		res.Detail = "spec: " + reason
		return res
	}

	ref, err := j.Runner.Run(ctx, runner.Spec{Sol: t.Correct, Input: in, Limits: t.Limits})
	if err != nil {
		res.Verdict = VerdictInvalid
		res.Detail = "reference did not run: " + err.Error()
		return res
	}
	if ref.Verdict != model.VerdictOK {
		res.Verdict = VerdictInvalid
		res.Detail = "reference solution: " + string(ref.Verdict)
		return res
	}

	got, err := j.Runner.Run(ctx, runner.Spec{Sol: target, Input: in, Limits: t.Limits})
	if err != nil {
		res.Verdict = VerdictInvalid
		res.Detail = "target did not run: " + err.Error()
		return res
	}
	res.CPUMs = got.CPUms
	res.Lang = target.Lang
	tlms := t.Limits.TLMS
	if tlms <= 0 {
		tlms = t.Limits.TimeMS
	}
	res.LimitMS = tlms

	switch got.Verdict {
	case model.VerdictTL:
		// The local kill stops the clock, so the measurement is a lower bound
		// on the true cost; the judge's own box may be faster than this one.
		pred := verify.PredictedJudgeMS(target.Lang, got.CPUms)
		res.Detail = fmt.Sprintf("CPU at least %d ms locally, predicting at least %d ms on the judge, threshold %d ms", got.CPUms, pred, tlms)
		if tlms > 0 && pred < int64(tlms) {
			res.Verdict = VerdictNoHack
			res.Uncertain = "killed locally, yet the judge's faster box is predicted to finish inside the limit; the true cost is only bounded from below"
			return res
		}
		res.Verdict = VerdictHackTL
		if tlms > 0 && float64(pred) < float64(tlms)*verify.SafetyFactor {
			res.Uncertain = "the prediction is inside the judge's own run-to-run noise at the threshold"
		}
	case model.VerdictRE, model.VerdictML:
		res.Verdict = VerdictHack
		res.Detail = string(got.Verdict)
	case model.VerdictCE, model.VerdictError:
		res.Verdict = VerdictInvalid
		res.Detail = "target did not execute: " + string(got.Verdict)
	default: // ran clean: compare outputs
		if _, same := runner.Compare(ref.Stdout, got.Stdout); same {
			res.Verdict = VerdictNoHack
			res.Detail = "same answer as the reference"
			if pred := verify.PredictedJudgeMS(target.Lang, got.CPUms); tlms > 0 && pred > int64(tlms) {
				res.Verdict = VerdictHackTL
				res.Detail = fmt.Sprintf("same answer as the reference, but %d ms locally predicts %d ms on the judge, past the %d ms threshold", got.CPUms, pred, tlms)
				res.Uncertain = "a predicted timeout, not an observed one"
			}
			return res
		}
		multi := t.AnswerMode == model.AnswerMulti || t.AnswerMode == model.AnswerUnknown
		if !multi {
			res.Verdict = VerdictHack
			res.Detail = "wrong answer (token diff vs the reference)"
			return res
		}
		path := ""
		if j.CheckerFor != nil {
			path = j.CheckerFor(t)
		}
		if path == "" {
			res.Verdict = VerdictNoHack
			res.Detail = "outputs differ, but the task allows several answers and no checker exists"
			res.Uncertain = "the real judge's checker may accept or reject this difference"
			return res
		}
		ok, reason, cerr := checker.Run(ctx, path, in, ref.Stdout, got.Stdout)
		switch {
		case cerr != nil:
			res.Verdict = VerdictNoHack
			res.Detail = "checker failed: " + cerr.Error()
			res.Uncertain = "checker error, the real judge may disagree"
		case ok:
			res.Verdict = VerdictNoHack
			res.Detail = "checker accepts the target's output"
		default:
			res.Verdict = VerdictHack
			res.Detail = "checker rejects the target's output: " + reason
			res.Uncertain = "synthesised checker, not the judge's"
		}
	}
	// Within a few percent of the threshold the judge's own run-to-run noise
	// picks the verdict: both of the submissions this judge still gets wrong
	// sit there. Say so rather than pretend the answer is settled.
	if res.Uncertain == "" && tlms > 0 && got.CPUms > 0 {
		if pred := verify.PredictedJudgeMS(target.Lang, got.CPUms); withinPercent(pred, int64(tlms), 10) {
			res.Uncertain = fmt.Sprintf("predicted %d ms against a %d ms threshold: too close to call", pred, tlms)
		}
	}
	return res
}

// withinPercent reports whether a is within pct percent of b.
func withinPercent(a, b int64, pct float64) bool {
	if b == 0 {
		return false
	}
	d := float64(a-b) / float64(b)
	if d < 0 {
		d = -d
	}
	return d*100 <= pct
}

// Zip judges every file of a ZIP archive, mirroring the cabinet's rule: files
// sit at the archive root, one per pair.
func (j *Judge) Zip(ctx context.Context, data []byte) ([]Result, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	var out []Result
	for _, f := range zr.File {
		if f.FileInfo().IsDir() || strings.Contains(f.Name, "/") {
			out = append(out, Result{Name: f.Name, Verdict: VerdictInvalid, Detail: "files must sit at the archive root"})
			continue
		}
		rc, err := f.Open()
		if err != nil {
			out = append(out, Result{Name: f.Name, Verdict: VerdictInvalid, Detail: err.Error()})
			continue
		}
		raw, err := io.ReadAll(io.LimitReader(rc, 64<<20))
		rc.Close()
		if err != nil {
			out = append(out, Result{Name: f.Name, Verdict: VerdictInvalid, Detail: err.Error()})
			continue
		}
		out = append(out, j.File(ctx, f.Name, raw))
	}
	return out, nil
}

// remember appends the judgement and keeps the input bytes, so a later export
// or a dispute can replay exactly what was judged.
func (j *Judge) remember(r Result, data []byte) {
	if j.Dir == "" {
		return
	}
	if err := os.MkdirAll(filepath.Join(j.Dir, "inputs"), 0o755); err != nil {
		return
	}
	stamp := time.Now().Format("20060102-150405.000")
	_ = os.WriteFile(filepath.Join(j.Dir, "inputs", stamp+"-"+r.Name), data, 0o644)
	f, err := os.OpenFile(filepath.Join(j.Dir, "history.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	fmt.Fprintf(f, `{"at":%q,"name":%q,"pair":%q,"verdict":%q,"detail":%q,"cpu_ms":%d,"uncertain":%q}`+"\n",
		time.Now().Format(time.RFC3339), r.Name, r.Pair, r.Verdict, r.Detail, r.CPUMs, r.Uncertain)
}
