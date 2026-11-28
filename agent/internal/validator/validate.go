package validator

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"hackagent/internal/model"
	"hackagent/internal/synth"
)

// CaseError is the synth.CaseError the floor returns.
type CaseError = synth.CaseError

// floorCase is one mechanical test: an input the validator must accept or
// reject with exit 1.
type floorCase struct {
	name   string
	input  string
	wantOK bool
	rule   string
}

const (
	// bigToken replaces the first token of a sample: 40 digits exceed every
	// bound a first token has in this problem set (10^9 at most) and int64.
	bigToken = "9999999999999999999999999999999999999999"
	// extraToken is appended on its own line after a sample.
	extraToken = "xyz"
	// garbageInput is a file that is Python source, not an input.
	garbageInput = "import sys\nprint(\"x\")\n"
)

// floorCases lists the acceptance tests in the order they run: positives
// first, so a validator that merely crashes is caught before its crash passes
// a negative; then the negatives, cheapest and least format-dependent first.
//
//	a. accept:          every sample input exits 0
//	b. empty:           the empty file exits 1
//	c. extra-token:     every sample with "xyz" appended on a new line exits 1
//	d. first-token:     every sample with its first token replaced by a 40-digit number exits 1
//	e. drop-last-line:  every sample without its last line exits 1 (samples with two or more lines)
//	f. garbage:         a file holding Python source exits 1, not 2
//
// Every run must finish inside runTimeout, exit 0 or 1, and never die of an
// uncaught exception.
//
// Where a case could be wrong for a legitimate format, and why it is kept:
//
//   - empty (b) is wrong only when the statement allows an input with no
//     tokens at all. Every format here opens with a count or a value, and the
//     gate already refuses empty files, so nothing is lost.
//   - extra-token (c) is wrong only when the input may end in free text, which
//     would make "xyz" a legal continuation. Every format here ends in a
//     counted or fixed sequence of integers or single-token names, so an
//     unexpected trailing token is a violation. Appending on a new line
//     rather than the last line keeps the case meaningful for a validator
//     that reads line by line as well as for one that reads tokens.
//   - first-token (d) is wrong when the first token is an unbounded big
//     integer, for example a 5000-digit number with no count before it. In
//     this set the first token is always a count or a value bounded by 10^9,
//     and the mutated token is still a well-formed integer, so the case tests
//     the range check rather than the parser.
//   - drop-last-line (e) is wrong for formats that read until end of file,
//     where any prefix of lines is itself a valid input. Every format here is
//     driven by counts on the first line or has a fixed line structure, so a
//     missing line is a violation. Single-line samples are skipped because
//     removing the only line is the empty case again.
//   - garbage (f) could only be wrong if Python source were a valid input,
//     which no statement allows.
//
// A wrong case costs feedback rounds and, in the worst case, leaves the task
// without a validator, which is the situation before this package existed;
// a missing case lets a permissive validator through, which burns the one
// judge attempt. The floor therefore keeps every case.
func floorCases(t model.Task) []floorCase {
	var cases []floorCase
	for i, sm := range t.Samples {
		cases = append(cases, floorCase{
			name: fmt.Sprintf("sample %d / accept", i+1), input: withNewline(sm.Input), wantOK: true,
			rule: "a published sample input satisfies every constraint, so the validator must exit 0",
		})
	}
	cases = append(cases, floorCase{
		name: "empty", input: "", wantOK: false,
		rule: "an empty input violates the format, so the validator must exit 1",
	})
	for i, sm := range t.Samples {
		cases = append(cases, floorCase{
			name: fmt.Sprintf("sample %d / extra-token", i+1), input: withNewline(sm.Input) + extraToken + "\n", wantOK: false,
			rule: "a sample input with a token appended after its end has extra content, so the validator must exit 1",
		})
	}
	for i, sm := range t.Samples {
		if m, ok := replaceFirstToken(withNewline(sm.Input), bigToken); ok {
			cases = append(cases, floorCase{
				name: fmt.Sprintf("sample %d / first-token", i+1), input: m, wantOK: false,
				rule: "a sample input with its first token replaced by a 40-digit number is out of range, so the validator must exit 1",
			})
		}
	}
	for i, sm := range t.Samples {
		if d, ok := dropLastLine(withNewline(sm.Input)); ok {
			cases = append(cases, floorCase{
				name: fmt.Sprintf("sample %d / drop-last-line", i+1), input: d, wantOK: false,
				rule: "a sample input without its last line is truncated, so the validator must exit 1",
			})
		}
	}
	cases = append(cases, floorCase{
		name: "garbage", input: garbageInput, wantOK: false,
		rule: "a file holding Python source is not an input, so the validator must reject it with exit 1, not crash or exit 2",
	})
	return cases
}

// validate runs every floor case against the validator and returns nil when
// all of them hold. Otherwise it returns a *CaseError for the first failure,
// or the context error when the caller gave up. state is unused: the floor
// needs nothing beyond the task.
func validate(ctx context.Context, t model.Task, _ any, validatorPath string) error {
	if len(t.Samples) == 0 {
		return errors.New("task has no samples to validate against")
	}
	dir, err := os.MkdirTemp("", "validator-validate-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)

	for i, c := range floorCases(t) {
		inPath := filepath.Join(dir, fmt.Sprintf("case%d.in", i))
		if err := os.WriteFile(inPath, []byte(c.input), 0o644); err != nil {
			return err
		}
		o, err := execute(ctx, validatorPath, inPath)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			return &CaseError{Case: c.name, Want: c.rule, Got: err.Error(), Target: c.input}
		}
		got := fmt.Sprintf("exit %d", o.code)
		if o.reason != "" {
			got += " (" + o.reason + ")"
		}
		switch {
		case o.code != 0 && o.code != 1:
			// Exit 2 anywhere is a failure: the floor feeds only inputs a
			// validator must have an opinion on.
			return &CaseError{Case: c.name, Want: c.rule + "; exit 2 is reserved for the validator's own bugs", Got: got, Target: c.input}
		case o.crashed:
			// CPython exits 1 on an uncaught exception, which the gate would
			// count as a rejection. A validator that only rejects by accident
			// gives no reason and is one input away from exit 0 on garbage.
			return &CaseError{Case: c.name, Want: c.rule + ", by printing a reason, not by dying of an uncaught exception", Got: "uncaught exception: " + o.reason, Target: c.input}
		case (o.code == 0) != c.wantOK:
			return &CaseError{Case: c.name, Want: c.rule, Got: got, Target: c.input}
		}
	}
	return nil
}

// replaceFirstToken swaps the first whitespace-delimited token of s for repl.
// It reports false when s has no token.
func replaceFirstToken(s, repl string) (string, bool) {
	start := 0
	for start < len(s) && isSpaceByte(s[start]) {
		start++
	}
	if start == len(s) {
		return "", false
	}
	end := start
	for end < len(s) && !isSpaceByte(s[end]) {
		end++
	}
	return s[:start] + repl + s[end:], true
}

func isSpaceByte(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

// dropLastLine removes the last line of a multi-line input and reports false
// when the input has fewer than two lines.
func dropLastLine(s string) (string, bool) {
	lines := strings.Split(strings.TrimRight(s, "\n"), "\n")
	if len(lines) < 2 {
		return "", false
	}
	return strings.Join(lines[:len(lines)-1], "\n") + "\n", true
}

// withNewline terminates s with exactly one trailing newline, the shape the
// gate's canonicalisation gives every input before the validator sees it.
func withNewline(s string) string {
	if strings.HasSuffix(s, "\n") {
		return s
	}
	return s + "\n"
}
