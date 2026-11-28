package spec

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"hackagent/internal/agent"
	"hackagent/internal/model"
	"hackagent/internal/runner"
)

// seedWorkspace gives the writer what the floor will use: the author's
// solution and a launcher for it, the statement, the samples, speclib.py and
// harness.py, which runs the same acceptance tests the Go side applies.
// Inputs a fresh spec must reject are written under reject/.
func seedWorkspace(t model.Task, ws *agent.Workspace, st *state) error {
	files := map[string]string{
		"correct" + extOf(t.Correct.Lang): t.Correct.Source,
		"correct.sh":                      runner.Launcher("correct", t.Correct.Lang),
		"statement.md":                    t.Statement,
		SpecLibName:                       SpecLib,
		"harness.py":                      harnessFor(t),
	}
	for i, sm := range t.Samples {
		files[fmt.Sprintf("samples/%d.in", i+1)] = withNewline(sm.Input)
		files[fmt.Sprintf("samples/%d.out", i+1)] = withNewline(sm.Output)
	}
	for i, f := range st.mustReject {
		if f.Input != "" {
			files[fmt.Sprintf("reject/%d.in", i+1)] = f.Input
		}
	}
	for name, body := range files {
		path, err := ws.Resolve(name)
		if err != nil {
			return err
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		mode := os.FileMode(0o644)
		if strings.HasSuffix(name, ".sh") {
			mode = 0o755
		}
		if err := os.WriteFile(path, []byte(body), mode); err != nil {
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

func harnessFor(t model.Task) string {
	maxBytes := t.Limits.MaxInputB
	if maxBytes <= 0 {
		maxBytes = defaultMaxInput
	}
	r := strings.NewReplacer(
		"__TL_MS__", strconv.Itoa(tlmsOf(t)),
		"__MAX_BYTES__", strconv.Itoa(maxBytes),
		"__SEEDS__", strconv.Itoa(FloorSeeds),
		"__GEN_TIMEOUT__", fmt.Sprintf("%.1f", GenerateTimeout.Seconds()),
		"__REQUIRED__", "["+quoteAll(RequiredProfiles)+"]",
	)
	return r.Replace(harnessPy)
}

func quoteAll(xs []string) string {
	q := make([]string, len(xs))
	for i, x := range xs {
		q[i] = strconv.Quote(x)
	}
	return strings.Join(q, ", ")
}

// harnessPy mirrors floor.go: the Go side is authoritative, this file lets
// the writer iterate without guessing. Placeholders are filled per task.
const harnessPy = `#!/usr/bin/env python3
"""Acceptance tests for spec.py, the same ones the harness applies.

  profiles                     PROFILES lists every required profile
  sample N / accept            validate accepts samples/N.in
  sample N / extra-token       rejects the sample with "xyz" appended on a new line
  sample N / drop-last-token   rejects the sample without its last token
  sample N / plus-sign         rejects the sample with "+" before its first integer
  sample N / blank-first-line  rejects the sample with a blank line in front
  sample N / lone-cr           rejects the sample with its first blank replaced by CR
  reject/K.in                  rejects every file under reject/ (previous spec outputs the author's solution crashed on)
  profile P seed K             generate finishes within __GEN_TIMEOUT__ s, output within __MAX_BYTES__ bytes,
                               validate accepts it, ./correct.sh survives it within __TL_MS__ ms,
                               and at least 2 of __SEEDS__ seeds differ

Usage: python3 harness.py [spec.py]
"""
import hashlib
import os
import re
import subprocess
import sys
import time

SPEC = sys.argv[1] if len(sys.argv) > 1 else "spec.py"
PY = sys.executable
TL_MS = __TL_MS__
MAX_BYTES = __MAX_BYTES__
SEEDS = __SEEDS__
GEN_TIMEOUT = __GEN_TIMEOUT__
REQUIRED = __REQUIRED__
TRACEBACK = "Traceback (most recent call last)"

failed = 0
total = 0


def report(ok, name, note=""):
    global failed, total
    total += 1
    if not ok:
        failed += 1
    print("%s %s%s" % ("PASS" if ok else "FAIL", name, (": " + note) if note else ""))


def run_validate(data):
    path = ".harness.in"
    with open(path, "wb") as f:
        f.write(data)
    try:
        p = subprocess.run([PY, SPEC, "validate", path], capture_output=True, text=True, timeout=10)
    except subprocess.TimeoutExpired:
        return None, "timed out", False
    out = [l.strip() for l in p.stdout.splitlines() if l.strip()]
    err = [l.strip() for l in p.stderr.splitlines() if l.strip()]
    reason = out[0] if out else (err[-1] if err else "")
    return p.returncode, reason[:200], TRACEBACK in p.stderr


def expect(name, data, want_ok, rule):
    code, reason, crashed = run_validate(data)
    if code is None:
        report(False, name, "validate " + reason)
    elif code not in (0, 1):
        report(False, name, "exit %d is a bug of the spec (only 0 and 1 are verdicts): %s" % (code, reason))
    elif crashed:
        report(False, name, "uncaught exception: " + reason)
    elif (code == 0) != want_ok:
        report(False, name, "exit %d (%s); %s" % (code, reason, rule))
    else:
        report(True, name, reason)


def with_newline(s):
    return s if s.endswith("\n") else s + "\n"


def drop_last_token(s):
    t = s.rstrip(" \t\r\n")
    i = max(t.rfind(" "), t.rfind("\t"), t.rfind("\n"))
    if i < 0:
        return None
    return t[:i].rstrip(" \t") + "\n"


def plus_first_int(s):
    for i, ch in enumerate(s):
        if ch.isdigit() and (i == 0 or s[i - 1] in " \t\r\n"):
            return s[:i] + "+" + s[i:]
    return None


def lone_cr(s):
    m = re.search(r"[ \t\n]", s.rstrip("\n"))
    if not m:
        return None
    return s[:m.start()] + "\r" + s[m.end():]


def main():
    if not os.path.exists(SPEC):
        print("no such spec: %s" % SPEC)
        sys.exit(2)
    p = subprocess.run([PY, SPEC, "profiles"], capture_output=True, text=True)
    profiles = [l.strip() for l in p.stdout.splitlines() if l.strip()]
    missing = [r for r in REQUIRED if r not in profiles]
    report(p.returncode == 0 and not missing, "profiles",
           ("missing " + ", ".join(missing)) if missing else ", ".join(profiles))

    names = sorted((f[:-3] for f in os.listdir("samples") if f.endswith(".in")),
                   key=lambda x: (0, int(x)) if x.isdigit() else (1, x))
    samples = []
    for n in names:
        with open(os.path.join("samples", n + ".in")) as f:
            samples.append((n, with_newline(f.read())))
    for n, s in samples:
        expect("sample %s / accept" % n, s.encode(), True, "a published sample must be accepted")
    for n, s in samples:
        expect("sample %s / extra-token" % n, (s + "xyz\n").encode(), False, "extra content must be rejected")
        d = drop_last_token(s)
        if d is not None:
            expect("sample %s / drop-last-token" % n, d.encode(), False, "a truncated input must be rejected")
        pl = plus_first_int(s)
        if pl is not None:
            expect("sample %s / plus-sign" % n, pl.encode(), False, "a plus sign must be rejected (use speclib.Reader.read_int)")
        expect("sample %s / blank-first-line" % n, ("\n" + s).encode(), False, "a leading blank line must be rejected (use speclib.Reader)")
        c = lone_cr(s)
        if c is not None:
            expect("sample %s / lone-cr" % n, c.encode(), False, "a lone CR must be rejected (use speclib.Reader)")
    if os.path.isdir("reject"):
        for f in sorted(os.listdir("reject")):
            with open(os.path.join("reject", f), "rb") as fh:
                expect("reject/" + f, fh.read(), False, "the author's solution crashed on this input of the previous spec, so it breaks a promise of the statement")

    for profile in profiles:
        seen = set()
        for seed in range(SEEDS):
            name = "profile %s seed %d" % (profile, seed)
            t0 = time.time()
            try:
                g = subprocess.run([PY, SPEC, "gen", str(seed), profile], capture_output=True, timeout=GEN_TIMEOUT)
            except subprocess.TimeoutExpired:
                report(False, name + " / generate", "slower than %.1f s" % GEN_TIMEOUT)
                break
            if g.returncode != 0 or not g.stdout:
                err = g.stderr.decode(errors="replace").strip().splitlines()
                report(False, name + " / generate", "exit %d %s" % (g.returncode, err[-1] if err else "no output"))
                break
            data = g.stdout
            if len(data) > MAX_BYTES:
                report(False, name + " / size", "%d bytes, cap %d" % (len(data), MAX_BYTES))
                break
            code, reason, crashed = run_validate(data)
            if code != 0 or crashed:
                report(False, name + " / validate", "the spec rejects its own output: %s" % reason)
                break
            try:
                t1 = time.time()
                r = subprocess.run(["./correct.sh"], input=data, capture_output=True, timeout=TL_MS / 1000.0 * 2 + 2)
                ms = int((time.time() - t1) * 1000)
            except subprocess.TimeoutExpired:
                report(False, name + " / reference", "the author's solution did not finish in %d ms: scale this profile down" % (TL_MS * 2 + 2000))
                break
            if r.returncode != 0:
                err = r.stderr.decode(errors="replace").strip().splitlines()
                report(False, name + " / reference", "the author's solution crashed (exit %d: %s): the input breaks a promise of the statement that validate does not check" % (r.returncode, err[-1] if err else ""))
                break
            if ms > TL_MS:
                report(False, name + " / reference", "the author's solution took %d ms wall, kill threshold %d ms: scale this profile down" % (ms, TL_MS))
                break
            seen.add(hashlib.sha256(data).hexdigest())
            report(True, name, "%d bytes, reference OK in %d ms" % (len(data), ms))
        else:
            report(len(seen) >= 2, "profile %s / variety" % profile,
                   "%d distinct inputs over %d seeds" % (len(seen), SEEDS))
    print("%d of %d cases passed" % (total - failed, total))
    sys.exit(0 if failed == 0 else 1)


if __name__ == "__main__":
    main()
`
