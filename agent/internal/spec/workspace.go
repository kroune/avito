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

// seedWorkspace gives the writer the reference, statement, samples, vendored
// C++ harness and a harness.py that invokes the same compiled binary as Go.
func seedWorkspace(t model.Task, ws *agent.Workspace, st *state) error {
	files := map[string]string{
		"correct" + extOf(t.Correct.Lang): t.Correct.Source,
		"correct.sh":                      runner.Launcher("correct", t.Correct.Lang),
		"statement.md":                    t.Statement,
		"harness.py":                      harnessFor(t),
	}
	for i, sm := range t.Samples {
		files[fmt.Sprintf("samples/%d.in", i+1)] = withNewline(sm.Input)
		files[fmt.Sprintf("samples/%d.out", i+1)] = withNewline(sm.Output)
	}
	if st.current != nil && st.current.Input != "" {
		files["failing.in"] = st.current.Input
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
	return MaterializeSupport(ws.Root)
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

// harnessPy mirrors floor.go but is writer-facing. Python is only the test
// driver here; the task format itself exists exclusively in spec.cpp.
const harnessPy = `#!/usr/bin/env python3
"""Acceptance tests for one bidirectional C++ spec.cpp.

Usage: python3 harness.py [spec.cpp]
"""
import hashlib
import os
import re
import subprocess
import tempfile
import sys
import time

SPEC = sys.argv[1] if len(sys.argv) > 1 else "spec.cpp"
BINARY = ".harness-spec.bin"
TL_MS = __TL_MS__
MAX_BYTES = __MAX_BYTES__
SEEDS = __SEEDS__
GEN_TIMEOUT = __GEN_TIMEOUT__
REQUIRED = __REQUIRED__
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
        p = subprocess.run([os.path.abspath(BINARY), "validate", path],
                           capture_output=True, text=True, timeout=10)
    except subprocess.TimeoutExpired:
        return None, "timed out"
    out = [l.strip() for l in p.stdout.splitlines() if l.strip()]
    err = [l.strip() for l in p.stderr.splitlines() if l.strip()]
    reason = out[0] if out else (err[-1] if err else "")
    return p.returncode, reason[:200]


def expect(name, data, want_ok, rule):
    code, reason = run_validate(data)
    if code is None:
        report(False, name, "validate timed out")
    elif code not in (0, 1):
        report(False, name, "exit %s is a spec/harness error: %s" % (code, reason))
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
    try:
        build = subprocess.run(["./build.sh", SPEC, BINARY], capture_output=True,
                               text=True, timeout=90)
    except subprocess.TimeoutExpired:
        report(False, "compile", "C++17 compilation timed out")
        sys.exit(1)
    report(build.returncode == 0, "compile", (build.stderr or build.stdout)[-4000:])
    if build.returncode != 0:
        sys.exit(1)

    p = subprocess.run([os.path.abspath(BINARY), "profiles"], capture_output=True, text=True)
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
            expect("sample %s / plus-sign" % n, pl.encode(), False, "a plus sign must be rejected")
        expect("sample %s / blank-first-line" % n, ("\n" + s).encode(), False, "a leading blank line must be rejected")
        c = lone_cr(s)
        if c is not None:
            expect("sample %s / lone-cr" % n, c.encode(), False, "a lone CR must be rejected")

    def ranges(args, data=None):
        p = subprocess.run([os.path.abspath(BINARY)] + args, input=data, capture_output=True, timeout=GEN_TIMEOUT * 5)
        _, _, body = p.stderr.decode(errors="replace").partition("--trace--\n")
        out = []
        for ln in body.splitlines():
            f = ln.split()
            if len(f) >= 3:
                out.append((" ".join(f[:-2]), f[-2], f[-1]))
        return out

    def range_mismatch(data, profile):
        # Both branches must declare the same bounds for the same call. A
        # bound applied only under is_gen (a sum budget, a dynamic limit)
        # keeps the generator below what the validator accepts.
        path = os.path.join(tempfile.gettempdir(), "harness-trace-%d.in" % os.getpid())
        with open(path, "wb") as fh:
            fh.write(data)
        try:
            gen = ranges(["trace-gen", "0", profile])
            val = ranges(["trace-validate", path])
        finally:
            os.unlink(path)
        for i, (g, v) in enumerate(zip(gen, val)):
            if g[0] != v[0]:
                return "call %d is %s when generating but %s when validating; both modes must make the same IO calls in the same order" % (i + 1, g[0], v[0])
            if g[1:] != v[1:]:
                return "%s is drawn from [%s, %s] when generating but accepted from [%s, %s] when validating; compute the bound once before the call, from values already read, and use it in both modes" % (g[0], g[1], g[2], v[1], v[2])
        return ""

    for profile in profiles:
        seen = set()
        for seed in range(SEEDS):
            name = "profile %s seed %d" % (profile, seed)
            try:
                g = subprocess.run([os.path.abspath(BINARY), "gen", str(seed), profile],
                                   capture_output=True, timeout=GEN_TIMEOUT)
            except subprocess.TimeoutExpired:
                report(False, name + " / generate", "slower than %.1f s" % GEN_TIMEOUT)
                break
            if g.returncode != 0 or not g.stdout:
                err = g.stderr.decode(errors="replace").strip().splitlines()
                report(False, name + " / generate", "exit %d %s" % (g.returncode, err[-1] if err else "no output"))
                break
            data = g.stdout
            try:
                repeat = subprocess.run([os.path.abspath(BINARY), "gen", str(seed), profile],
                                        capture_output=True, timeout=GEN_TIMEOUT)
            except subprocess.TimeoutExpired:
                report(False, name + " / determinism", "repeat generation timed out")
                break
            if repeat.returncode != 0 or repeat.stdout != data:
                report(False, name + " / determinism", "identical seed/profile produced different bytes")
                break
            if len(data) > MAX_BYTES:
                report(False, name + " / size", "%d bytes, cap %d" % (len(data), MAX_BYTES))
                break
            code, reason = run_validate(data)
            if code != 0:
                report(False, name + " / validate", "the spec rejects its own output: %s" % reason)
                break
            if seed == 0:
                msg = range_mismatch(data, profile)
                if msg:
                    report(False, name + " / same bounds in both modes", msg)
                    break
            try:
                t0 = time.time()
                r = subprocess.run(["./correct.sh"], input=data, capture_output=True,
                                   timeout=TL_MS / 1000.0 * 2 + 2)
                ms = int((time.time() - t0) * 1000)
            except subprocess.TimeoutExpired:
                report(False, name + " / reference", "reference timeout: scale this profile down")
                break
            if r.returncode != 0:
                err = r.stderr.decode(errors="replace").strip().splitlines()
                report(False, name + " / reference", "reference exit %d: %s" % (r.returncode, err[-1] if err else ""))
                break
            if ms > TL_MS:
                report(False, name + " / reference", "reference took %d ms: scale down" % ms)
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
