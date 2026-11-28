package checker

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"hackagent/internal/agent"
	"hackagent/internal/model"
	"hackagent/internal/runner"
)

// seedWorkspace mirrors pipeline.seedWorkspace: the author's solution, the
// statement and the samples, plus harness.py so the model can run the same
// acceptance tests the Go side applies.
func seedWorkspace(t model.Task, ws *agent.Workspace) error {
	files := map[string]string{
		"correct" + extOf(t.Correct.Lang): t.Correct.Source,
		"statement.md":                    t.Statement,
		"harness.py":                      harnessPy,
	}
	for i, sm := range t.Samples {
		files[fmt.Sprintf("samples/%d.in", i+1)] = withNewline(sm.Input)
		files[fmt.Sprintf("samples/%d.out", i+1)] = withNewline(sm.Output)
	}
	return writeAll(ws, files)
}

// writeRefs stores the reference solution's own sample outputs as
// samples/N.ref, which harness.py reads for the "reference" case.
func writeRefs(ws *agent.Workspace, refs []string) error {
	files := map[string]string{}
	for i, r := range refs {
		files[fmt.Sprintf("samples/%d.ref", i+1)] = r
	}
	return writeAll(ws, files)
}

func writeAll(ws *agent.Workspace, files map[string]string) error {
	for name, body := range files {
		path, err := ws.Resolve(name)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			return err
		}
	}
	return nil
}

func extOf(lang string) string {
	if lang == "cpp" {
		return ".cpp"
	}
	return ".py"
}

// referenceOutputs runs the correct solution on every seeded sample input and
// returns its stdout per sample. A reference that fails on its own samples
// cannot anchor a checker, so that is an error rather than a skipped case.
func (s *Synth) referenceOutputs(ctx context.Context, t model.Task, ws *agent.Workspace) ([]string, error) {
	refs := make([]string, 0, len(t.Samples))
	tmp := ""
	if ws == nil {
		d, err := os.MkdirTemp("", "checker-refs-")
		if err != nil {
			return nil, err
		}
		defer os.RemoveAll(d)
		tmp = d
	}
	for i, sm := range t.Samples {
		var in string
		if ws != nil {
			p, err := ws.Resolve(fmt.Sprintf("samples/%d.in", i+1))
			if err != nil {
				return nil, err
			}
			in = p
		} else {
			in = filepath.Join(tmp, fmt.Sprintf("%d.in", i+1))
			if err := os.WriteFile(in, []byte(withNewline(sm.Input)), 0o644); err != nil {
				return nil, err
			}
		}
		res, err := s.Runner.Run(ctx, runner.Spec{Sol: t.Correct, Input: in, Limits: t.Limits, Repeats: 1})
		if err != nil {
			return nil, err
		}
		if res.Verdict != model.VerdictOK {
			return nil, fmt.Errorf("reference solution of task %d gave %s on sample %d", t.ID, res.Verdict, i+1)
		}
		if strings.TrimSpace(res.Stdout) == "" {
			return nil, fmt.Errorf("reference solution of task %d printed nothing on sample %d", t.ID, i+1)
		}
		refs = append(refs, res.Stdout)
	}
	return refs, nil
}

// transcriptHook appends every message of the session to a JSONL file.
func transcriptHook(path string) func(role, content string) {
	return func(role, content string) {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return
		}
		defer f.Close()
		raw, err := json.Marshal(map[string]any{
			"at":      time.Now().Format(time.RFC3339),
			"role":    role,
			"content": content,
		})
		if err != nil {
			return
		}
		f.Write(append(raw, '\n'))
	}
}

// harnessPy is the self-test the model can run. It must stay in step with
// casesFor, mutateFirstToken and dropLastLine: the Go side is authoritative,
// this file only lets the model iterate without guessing.
const harnessPy = `#!/usr/bin/env python3
"""Acceptance tests for checker.py.

These are exactly the cases the harness applies before it accepts a checker.
For every samples/N.in it requires:
  identity        exit 0 for samples/N.out
  reference       exit 0 for samples/N.ref (the reference solution's own output)
  empty           exit 1 for an empty output
  first-token     exit 1 for N.out with its first token altered
  drop-last-line  exit 1 for N.out without its last line (multi-line outputs only)
Each run must finish within 10 seconds.

Usage: python3 harness.py [checker.py]
"""
import os
import re
import subprocess
import sys
import tempfile

CHECKER = sys.argv[1] if len(sys.argv) > 1 else "checker.py"
TIMEOUT = 10


def run_checker(inp, ref, target):
    with tempfile.TemporaryDirectory() as d:
        rp = os.path.join(d, "ref.out")
        tp = os.path.join(d, "target.out")
        with open(rp, "w") as f:
            f.write(ref)
        with open(tp, "w") as f:
            f.write(target)
        try:
            p = subprocess.run([sys.executable, CHECKER, inp, rp, tp],
                               capture_output=True, text=True, timeout=TIMEOUT)
        except subprocess.TimeoutExpired:
            return None, "timed out after %ds" % TIMEOUT
    out = [l.strip() for l in p.stdout.splitlines() if l.strip()]
    err = [l.strip() for l in p.stderr.splitlines() if l.strip()]
    reason = out[0] if out else (err[-1] if err else "")
    return p.returncode, reason[:200]


def mutate_first_token(s):
    m = re.search(r"\S+", s)
    if not m:
        return None
    tok = m.group(0)
    if re.fullmatch(r"[+-]?\d+", tok) and abs(int(tok)) < 2 ** 63 - 5:
        rep = str(int(tok) + 5)
    else:
        rep = tok + "x"
    return s[:m.start()] + rep + s[m.end():]


def drop_last_line(s):
    lines = s.rstrip("\n").split("\n")
    if len(lines) < 2:
        return None
    return "\n".join(lines[:-1]) + "\n"


def main():
    if not os.path.exists(CHECKER):
        print("no such checker: %s" % CHECKER)
        sys.exit(2)
    names = sorted((f[:-3] for f in os.listdir("samples") if f.endswith(".in")),
                   key=lambda x: (0, int(x)) if x.isdigit() else (1, x))
    if not names:
        print("no samples")
        sys.exit(2)
    total = failed = 0
    for n in names:
        inp = os.path.join("samples", n + ".in")
        with open(os.path.join("samples", n + ".out")) as f:
            out = f.read()
        refp = os.path.join("samples", n + ".ref")
        if os.path.exists(refp):
            with open(refp) as f:
                ref = f.read()
        else:
            ref = out
        cases = [("identity", out, 0), ("reference", ref, 0), ("empty", "", 1)]
        m = mutate_first_token(out)
        if m is not None:
            cases.append(("first-token", m, 1))
        d = drop_last_line(out)
        if d is not None:
            cases.append(("drop-last-line", d, 1))
        for name, target, want in cases:
            total += 1
            code, reason = run_checker(inp, out, target)
            ok = code == want
            if not ok:
                failed += 1
            print("%s sample %s / %s: exit=%s want=%d %s" % ("PASS" if ok else "FAIL", n, name, code, want, reason))
    print("%d of %d cases passed" % (total - failed, total))
    sys.exit(0 if failed == 0 else 1)


if __name__ == "__main__":
    main()
`
