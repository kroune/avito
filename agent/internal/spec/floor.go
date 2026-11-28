package spec

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"hackagent/internal/model"
	"hackagent/internal/runner"
	"hackagent/internal/synth"
)

// CaseError is the synth.CaseError the floor returns.
type CaseError = synth.CaseError

// defaultMaxInput bounds generated inputs when the statement states no cap.
const defaultMaxInput = 16 << 20

// floor is the mechanical acceptance test of a spec, in this order:
//
//  1. profiles: PROFILES lists every RequiredProfiles name.
//  2. sample N / accept: every published sample passes validate.
//  3. sample N / <mutation>: each mutation of a sample is rejected with exit 1
//     (extra token on a new line, last token dropped, plus sign on the first
//     integer, blank first line, lone CR). A spec that bypasses speclib's
//     reader fails here.
//  4. fuzz-reject: inputs on which the reference crashed during a previous
//     fuzz run are rejected.
//  5. profile P seed K, for every profile and seeds 0..FloorSeeds-1: generate
//     finishes within GenerateTimeout, the output is within the size cap,
//     validate accepts it, the reference solution runs OK within the task's
//     limits (a timeout on max_size means "scale down"), and at least two of
//     the seeds produce different bytes.
//
// Every validate run must exit 0 or 1 without an uncaught exception; exit 2
// anywhere is a failure of the spec.
func (s *Synth) floor(ctx context.Context, t model.Task, st *state, specPath string) error {
	if len(t.Samples) == 0 {
		return errors.New("task has no samples to validate against")
	}
	dir, err := os.MkdirTemp("", "spec-floor-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	profiles, err := Profiles(ctx, specPath)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return &CaseError{Case: "profiles", Want: "python3 spec.py profiles lists PROFILES", Got: err.Error()}
	}
	have := map[string]bool{}
	for _, p := range profiles {
		have[p] = true
	}
	for _, p := range RequiredProfiles {
		if !have[p] {
			return &CaseError{Case: "profiles", Want: "PROFILES contains every required profile: " + strings.Join(RequiredProfiles, ", "), Got: "missing " + p + " in " + strings.Join(profiles, ", ")}
		}
	}

	for i, c := range floorCases(t, st) {
		inPath := filepath.Join(dir, fmt.Sprintf("case%d.in", i))
		if err := os.WriteFile(inPath, []byte(c.input), 0o644); err != nil {
			return err
		}
		if err := expectVerdict(ctx, specPath, inPath, c.name, c.rule, c.wantOK, c.input); err != nil {
			return err
		}
	}

	maxBytes := t.Limits.MaxInputB
	if maxBytes <= 0 {
		maxBytes = defaultMaxInput
	}
	for _, profile := range profiles {
		seen := map[[32]byte]bool{}
		for seed := 0; seed < FloorSeeds; seed++ {
			name := fmt.Sprintf("profile %s seed %d", profile, seed)
			raw, err := Generate(ctx, specPath, seed, profile)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return &CaseError{Case: name + " / generate", Want: fmt.Sprintf("generate(%d, %q) writes one input within %s", seed, profile, GenerateTimeout), Got: err.Error()}
			}
			if len(raw) > maxBytes {
				return &CaseError{Case: name + " / size", Want: fmt.Sprintf("generated input within %d bytes", maxBytes), Got: fmt.Sprintf("%d bytes", len(raw)), Target: clipInput(raw)}
			}
			inPath := filepath.Join(dir, fmt.Sprintf("%s-%d.in", profile, seed))
			if err := os.WriteFile(inPath, raw, 0o644); err != nil {
				return err
			}
			if err := expectVerdict(ctx, specPath, inPath, name+" / validate", "every generated input passes the spec's own validate", true, string(raw)); err != nil {
				return err
			}
			res, err := s.Runner.Run(ctx, runner.Spec{Sol: t.Correct, Input: inPath, Limits: t.Limits, Repeats: 1})
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return err
			}
			switch res.Verdict {
			case model.VerdictOK:
			case model.VerdictCE, model.VerdictError:
				return fmt.Errorf("reference solution of task %d could not run: %s %s", t.ID, res.Verdict, strings.TrimSpace(res.Stderr))
			case model.VerdictTL:
				return &CaseError{Case: name + " / reference", Want: fmt.Sprintf("the author's solution finishes within the limits (kill threshold %d ms CPU) on every generated input; scale this profile down", tlmsOf(t)), Got: fmt.Sprintf("reference TL after %d ms CPU on a %d-byte input", res.CPUms, len(raw)), Target: clipInput(raw)}
			default:
				return &CaseError{Case: name + " / reference", Want: "the author's solution runs OK on every generated input: a crash means the input breaks a promise of the statement that validate did not check", Got: fmt.Sprintf("reference %s: %s", res.Verdict, tail(res.Stderr)), Target: clipInput(raw)}
			}
			seen[sha256.Sum256(raw)] = true
		}
		if len(seen) < 2 {
			return &CaseError{Case: "profile " + profile + " / variety", Want: fmt.Sprintf("at least 2 of %d seeds produce different inputs", FloorSeeds), Got: "every seed produced the same bytes"}
		}
	}
	return nil
}

// floorCase is one input the spec must accept or reject.
type floorCase struct {
	name   string
	input  string
	wantOK bool
	rule   string
}

func floorCases(t model.Task, st *state) []floorCase {
	var cases []floorCase
	for i, sm := range t.Samples {
		in := withNewline(sm.Input)
		cases = append(cases, floorCase{fmt.Sprintf("sample %d / accept", i+1), in, true, "a published sample satisfies every constraint, so validate must accept it"})
	}
	for i, sm := range t.Samples {
		in := withNewline(sm.Input)
		n := i + 1
		cases = append(cases,
			floorCase{fmt.Sprintf("sample %d / extra-token", n), in + "xyz\n", false, "a token after the last expected one is extra content, which the judge rejects"},
		)
		if d, ok := dropLastToken(in); ok {
			cases = append(cases, floorCase{fmt.Sprintf("sample %d / drop-last-token", n), d, false, "an input missing its last token is truncated"})
		}
		if p, ok := plusFirstInt(in); ok {
			cases = append(cases, floorCase{fmt.Sprintf("sample %d / plus-sign", n), p, false, "the judge rejects a plus sign on a number; speclib's read_int does too"})
		}
		cases = append(cases, floorCase{fmt.Sprintf("sample %d / blank-first-line", n), "\n" + in, false, "the judge rejects a blank line before the content; speclib's reader does too"})
		if c, ok := loneCR(in); ok {
			cases = append(cases, floorCase{fmt.Sprintf("sample %d / lone-cr", n), c, false, "the judge rejects a carriage return that is not followed by a newline; speclib's reader does too"})
		}
	}
	for i, f := range st.mustReject {
		if f.Input == "" {
			continue
		}
		cases = append(cases, floorCase{fmt.Sprintf("fuzz-reject %d (%s seed %d)", i+1, f.Profile, f.Seed), f.Input, false,
			"the author's solution failed on this input of the previous spec (" + f.Got + "), so it breaks a promise of the statement and validate must reject it"})
	}
	return cases
}

// expectVerdict runs validate on one case and turns a disagreement into a
// CaseError.
func expectVerdict(ctx context.Context, specPath, inPath, name, rule string, wantOK bool, input string) error {
	o, err := execute(ctx, specPath, ValidateTimeout, "validate", inPath)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil {
		return &CaseError{Case: name, Want: rule, Got: err.Error(), Target: clipInput([]byte(input))}
	}
	got := fmt.Sprintf("exit %d", o.code)
	if o.reason != "" {
		got += " (" + o.reason + ")"
	}
	switch {
	case o.code != 0 && o.code != 1:
		return &CaseError{Case: name, Want: rule + "; exit 2 is reserved for the spec's own bugs", Got: got, Target: clipInput([]byte(input))}
	case o.crashed:
		return &CaseError{Case: name, Want: rule + ", by returning (False, reason), not by dying of an uncaught exception", Got: "uncaught exception: " + o.reason, Target: clipInput([]byte(input))}
	case (o.code == 0) != wantOK:
		return &CaseError{Case: name, Want: rule, Got: got, Target: clipInput([]byte(input))}
	}
	return nil
}

// dropLastToken removes the last whitespace-delimited token of s.
func dropLastToken(s string) (string, bool) {
	trimmed := strings.TrimRight(s, " \t\r\n")
	i := strings.LastIndexAny(trimmed, " \t\n")
	if i < 0 {
		return "", false
	}
	return strings.TrimRight(trimmed[:i], " \t") + "\n", true
}

// plusFirstInt prefixes the first integer token of s with a plus sign.
func plusFirstInt(s string) (string, bool) {
	for i := 0; i < len(s); i++ {
		atStart := i == 0 || isSpaceByte(s[i-1])
		if atStart && s[i] >= '0' && s[i] <= '9' {
			return s[:i] + "+" + s[i:], true
		}
	}
	return "", false
}

func isSpaceByte(b byte) bool { return b == ' ' || b == '\t' || b == '\n' || b == '\r' }

// loneCR replaces the first whitespace byte of s with a carriage return.
func loneCR(s string) (string, bool) {
	i := strings.IndexAny(strings.TrimRight(s, "\n"), " \t\n")
	if i < 0 {
		return "", false
	}
	return s[:i] + "\r" + s[i+1:], true
}

func withNewline(s string) string {
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}

func clipInput(raw []byte) string {
	if len(raw) > 2000 {
		return string(raw[:2000]) + fmt.Sprintf("\n[... %d more bytes ...]", len(raw)-2000)
	}
	return string(raw)
}

func tail(s string) string {
	s = strings.TrimSpace(s)
	lines := strings.Split(s, "\n")
	if len(lines) > 3 {
		lines = lines[len(lines)-3:]
	}
	out := strings.Join(lines, " | ")
	if len(out) > 300 {
		out = out[:300]
	}
	return out
}

func tlmsOf(t model.Task) int {
	if t.Limits.TLMS > 0 {
		return t.Limits.TLMS
	}
	return t.Limits.TimeMS
}
