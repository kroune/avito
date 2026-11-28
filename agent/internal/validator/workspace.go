package validator

import (
	"fmt"
	"os"
	"path/filepath"

	"hackagent/internal/agent"
	"hackagent/internal/model"
)

// seedWorkspace mirrors the checker's: the author's solution, the statement
// and the samples, plus harness.py so the model can run the same floor the Go
// side applies. Sample outputs are included for orientation only.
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

// harnessPy is the self-test the model can run. It must stay in step with
// floorCases, replaceFirstToken, dropLastLine and the crash rule in validate:
// the Go side is authoritative, this file only lets the model iterate without
// guessing.
const harnessPy = `#!/usr/bin/env python3
"""Acceptance tests for validator.py.

These are exactly the cases the harness applies before it accepts a validator,
in this order:
  sample N / accept          exit 0 for samples/N.in
  empty                      exit 1 for an empty file
  sample N / extra-token     exit 1 for samples/N.in with "xyz" appended on a new line
  sample N / first-token     exit 1 for samples/N.in with its first token replaced by a 40-digit number
  sample N / drop-last-line  exit 1 for samples/N.in without its last line (two or more lines only)
  garbage                    exit 1, not 2, for a file holding Python source
Each run must finish within 10 seconds, exit 0 or 1, and must not die of an
uncaught exception (a traceback on a negative case is a FAIL even though
CPython exits 1).

Usage: python3 harness.py [validator.py]
"""
import os
import re
import subprocess
import sys
import tempfile

VALIDATOR = sys.argv[1] if len(sys.argv) > 1 else "validator.py"
TIMEOUT = 10
BIG_TOKEN = "9" * 40
EXTRA_TOKEN = "xyz"
GARBAGE = 'import sys\nprint("x")\n'
TRACEBACK = "Traceback (most recent call last)"


def run_validator(text):
    with tempfile.TemporaryDirectory() as d:
        ip = os.path.join(d, "input.txt")
        with open(ip, "w") as f:
            f.write(text)
        try:
            p = subprocess.run([sys.executable, VALIDATOR, ip],
                               capture_output=True, text=True, timeout=TIMEOUT)
        except subprocess.TimeoutExpired:
            return None, "timed out after %ds" % TIMEOUT, False
    out = [l.strip() for l in p.stdout.splitlines() if l.strip()]
    err = [l.strip() for l in p.stderr.splitlines() if l.strip()]
    reason = out[0] if out else (err[-1] if err else "")
    crashed = p.returncode == 1 and TRACEBACK in p.stderr
    return p.returncode, reason[:200], crashed


def with_newline(s):
    return s if s.endswith("\n") else s + "\n"


def replace_first_token(s, repl):
    m = re.search(r"\S+", s)
    if not m:
        return None
    return s[:m.start()] + repl + s[m.end():]


def drop_last_line(s):
    lines = s.rstrip("\n").split("\n")
    if len(lines) < 2:
        return None
    return "\n".join(lines[:-1]) + "\n"


def cases():
    names = sorted((f[:-3] for f in os.listdir("samples") if f.endswith(".in")),
                   key=lambda x: (0, int(x)) if x.isdigit() else (1, x))
    samples = []
    for n in names:
        with open(os.path.join("samples", n + ".in")) as f:
            samples.append((n, with_newline(f.read())))
    out = []
    for n, s in samples:
        out.append(("sample %s / accept" % n, s, 0))
    out.append(("empty", "", 1))
    for n, s in samples:
        out.append(("sample %s / extra-token" % n, s + EXTRA_TOKEN + "\n", 1))
    for n, s in samples:
        m = replace_first_token(s, BIG_TOKEN)
        if m is not None:
            out.append(("sample %s / first-token" % n, m, 1))
    for n, s in samples:
        d = drop_last_line(s)
        if d is not None:
            out.append(("sample %s / drop-last-line" % n, d, 1))
    out.append(("garbage", GARBAGE, 1))
    return out


def main():
    if not os.path.exists(VALIDATOR):
        print("no such validator: %s" % VALIDATOR)
        sys.exit(2)
    if not os.path.isdir("samples"):
        print("no samples")
        sys.exit(2)
    total = failed = 0
    for name, text, want in cases():
        total += 1
        code, reason, crashed = run_validator(text)
        ok = code == want and not crashed
        if not ok:
            failed += 1
        note = reason
        if crashed:
            note = "uncaught exception: " + reason
        elif code not in (0, 1) and code is not None:
            note = "only exit 0 and 1 are verdicts, anything else counts as your own bug; " + reason
        print("%s %s: exit=%s want=%d %s" % ("PASS" if ok else "FAIL", name, code, want, note))
    print("%d of %d cases passed" % (total - failed, total))
    sys.exit(0 if failed == 0 else 1)


if __name__ == "__main__":
    main()
`
