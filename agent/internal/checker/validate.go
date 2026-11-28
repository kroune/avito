package checker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode"

	"hackagent/internal/model"
)

// CaseError names the acceptance case a checker failed. It is the error type
// Ensure returns when synthesis gives up, so a caller can tell a validation
// failure from a harness failure.
type CaseError struct {
	Case   string // e.g. "sample 1 / first-token"
	Want   string // the rule the case enforces
	Got    string // observed exit code and reason
	Target string // the target output the checker saw
}

func (e *CaseError) Error() string {
	return fmt.Sprintf("case %s: want %s, got %s", e.Case, e.Want, e.Got)
}

// acceptanceCase is one mechanical test of a checker on one sample.
type acceptanceCase struct {
	name   string
	target string
	wantOK bool
	rule   string
}

// casesFor lists the acceptance tests for one sample, positives first so that
// a checker that merely crashes is caught before its crash passes a negative.
//
//	a. identity:        checker(in, out, out) exits 0
//	b. reference:       checker(in, out, ref) exits 0, ref being the reference's own output
//	c. empty:           checker(in, out, "") exits 1
//	   first-token:     the sample output with its first token altered exits 1
//	   drop-last-line:  the sample output without its last line exits 1 (multi-line outputs only)
//
// Every run must also finish inside runTimeout.
func casesFor(sm model.Sample, ref string) []acceptanceCase {
	out := withNewline(sm.Output)
	cases := []acceptanceCase{
		{name: "identity", target: out, wantOK: true, rule: "the sample's own output is a correct answer, so the checker must exit 0"},
		{name: "reference", target: ref, wantOK: true, rule: "the reference solution's own output is a correct answer even when it differs from the sample, so the checker must exit 0"},
		{name: "empty", target: "", wantOK: false, rule: "an empty output is a wrong answer, so the checker must exit 1"},
	}
	if m, ok := mutateFirstToken(out); ok {
		cases = append(cases, acceptanceCase{name: "first-token", target: m, wantOK: false,
			rule: "the sample output with its first token altered is a wrong answer, so the checker must exit 1"})
	}
	if d, ok := dropLastLine(out); ok {
		cases = append(cases, acceptanceCase{name: "drop-last-line", target: d, wantOK: false,
			rule: "the sample output without its last line is a wrong answer, so the checker must exit 1"})
	}
	return cases
}

// validate runs every acceptance case against the checker and returns nil when
// all of them hold. Otherwise it returns a *CaseError for the first failure,
// or the context error when the caller gave up.
func validate(ctx context.Context, t model.Task, refs []string, checkerPath string) error {
	if len(t.Samples) == 0 {
		return errors.New("task has no samples to validate against")
	}
	if len(refs) != len(t.Samples) {
		return fmt.Errorf("have %d reference outputs for %d samples", len(refs), len(t.Samples))
	}
	dir, err := os.MkdirTemp("", "checker-validate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	for i, sm := range t.Samples {
		inPath := filepath.Join(dir, fmt.Sprintf("%d.in", i+1))
		if err := os.WriteFile(inPath, []byte(withNewline(sm.Input)), 0o644); err != nil {
			return err
		}
		for _, c := range casesFor(sm, refs[i]) {
			name := fmt.Sprintf("sample %d / %s", i+1, c.name)
			ok, reason, err := Run(ctx, checkerPath, inPath, withNewline(sm.Output), c.target)
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err != nil {
				return &CaseError{Case: name, Want: c.rule, Got: err.Error(), Target: c.target}
			}
			if ok != c.wantOK {
				got := fmt.Sprintf("exit %d", exitOf(ok))
				if reason != "" {
					got += " (" + reason + ")"
				}
				return &CaseError{Case: name, Want: c.rule, Got: got, Target: c.target}
			}
		}
	}

	// A checker that cannot parse the input must say so with exit 2, never
	// with exit 1: a 1 would turn every malformed candidate into a "proof".
	garbage := filepath.Join(dir, "garbage.in")
	if err := os.WriteFile(garbage, []byte("import sys\nprint(\"this is not an input\")\n"), 0o644); err != nil {
		return err
	}
	if ok, reason, err := Run(ctx, checkerPath, garbage, withNewline(t.Samples[0].Output), withNewline(t.Samples[0].Output)); ctx.Err() != nil {
		return ctx.Err()
	} else if err == nil {
		got := fmt.Sprintf("exit %d", exitOf(ok))
		if reason != "" {
			got += " (" + reason + ")"
		}
		return &CaseError{Case: "garbage input", Want: "an input the checker cannot parse is the checker's own problem, so it must exit 2, not 0 or 1", Got: got}
	}
	return nil
}

func exitOf(ok bool) int {
	if ok {
		return 0
	}
	return 1
}

// mutateFirstToken replaces the first whitespace-delimited token of s with one
// that is certainly different: an integer becomes itself plus 5, anything else
// gets an "x" appended. It reports false when s has no token.
func mutateFirstToken(s string) (string, bool) {
	start := -1
	for i, r := range s {
		if !unicode.IsSpace(r) {
			start = i
			break
		}
	}
	if start < 0 {
		return "", false
	}
	end := start
	for end < len(s) && !isSpaceByte(s[end]) {
		end++
	}
	tok := s[start:end]
	repl := tok + "x"
	if n, err := strconv.ParseInt(tok, 10, 64); err == nil {
		repl = strconv.FormatInt(n+5, 10)
	}
	return s[:start] + repl + s[end:], true
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

// dropLastLine removes the last line of a multi-line output and reports false
// when the output has fewer than two lines.
func dropLastLine(s string) (string, bool) {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) < 2 {
		return "", false
	}
	return strings.Join(lines[:len(lines)-1], "\n") + "\n", true
}

// withNewline terminates s with exactly one trailing newline, the shape every
// sample file and every checker argument is written in.
func withNewline(s string) string {
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}
