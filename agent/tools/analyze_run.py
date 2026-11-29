#!/usr/bin/env python3
"""Analyse one hackagent experiment label: proofs, tokens, strategies, misses.

Usage: python3 tools/analyze_run.py [label] [logfile...]
Reads data/exp/<label>/{breakers,submissions,work} and the run logs, prints a
structured summary used for the evaluation report.
"""
import json
import os
import re
import sys
from collections import defaultdict

LABEL = sys.argv[1] if len(sys.argv) > 1 else "deepseek-eval"
LOGS = sys.argv[2:]
BASE = os.path.join("data", "exp", LABEL)


def read_jsonl(path):
    out = []
    try:
        with open(path) as f:
            for ln in f:
                ln = ln.strip()
                if ln:
                    try:
                        out.append(json.loads(ln))
                    except json.JSONDecodeError:
                        pass
    except FileNotFoundError:
        pass
    return out


def main():
    # --- server verdicts ---
    state = {}
    try:
        state = json.load(open(os.path.join(BASE, "submissions", "state.json")))
    except FileNotFoundError:
        pass
    hacked, not_hacked, invalid = set(), defaultdict(int), defaultdict(int)
    submitted = defaultdict(int)
    for pair, by_hash in state.get("entries", {}).items():
        for sha, e in by_hash.items():
            submitted[pair] += 1
            for v in e.get("verdicts") or []:
                if v == "HACKED":
                    hacked.add(pair)
                elif v == "NOT_HACKED":
                    not_hacked[pair] += 1
                elif v == "INVALID_TEST":
                    invalid[pair] += 1

    print(f"== server (local judge) results for label {LABEL}")
    print(f"hacked pairs: {len(hacked)}/50")
    all_pairs = [f"{t}-{s}" for t in range(1, 11) for s in range(1, 6)]
    missing = [p for p in all_pairs if p not in hacked]
    print("not hacked:", " ".join(missing) if missing else "none")
    rej = {p: n for p, n in invalid.items() if n}
    if rej:
        print("INVALID_TEST rejections:", json.dumps(rej))
    nh = {p: n for p, n in not_hacked.items() if n}
    if nh:
        print("NOT_HACKED declines:", json.dumps(nh))
    print("total uploads:", sum(submitted.values()))

    # --- local candidates ---
    by_pair_best = {}
    strat = defaultdict(int)
    bugclass = defaultdict(int)
    miss_class = defaultdict(int)
    tok_by_pair = {}
    misses = []
    for tid in range(1, 11):
        for c in read_jsonl(os.path.join(BASE, "breakers", f"task-{tid}.jsonl")):
            pair = c.get("target")
            if c.get("accepted"):
                key = (pair, c.get("input_sha"))
                strat[c.get("strategy", "?")] += 0  # count distinct below
                cur = by_pair_best.get(pair)
                if cur is None or c.get("score", 0) > cur.get("score", 0):
                    by_pair_best[pair] = c
            if c.get("strategy") == "none" and not c.get("accepted"):
                misses.append(c)
                miss_class[c.get("bug_class", "?")] += 1
            ti, to = c.get("tokens_in", 0), c.get("tokens_out", 0)
            if ti or to:
                prev = tok_by_pair.get(pair, (0, 0))
                tok_by_pair[pair] = (max(prev[0], ti), max(prev[1], to))

    strat_counts = defaultdict(int)
    class_counts = defaultdict(int)
    verdict_counts = defaultdict(int)
    for pair, c in sorted(by_pair_best.items()):
        strat_counts[c.get("strategy", "?")] += 1
        class_counts[c.get("bug_class", "?")] += 1
        verdict_counts[c.get("evidence", {}).get("target_verdict", "?")] += 1

    print(f"\n== local candidates: {len(by_pair_best)} pairs with at least one accepted")
    print("best-candidate strategy distribution:")
    for k in sorted(strat_counts, key=lambda k: -strat_counts[k]):
        print(f"  {k:28s} {strat_counts[k]}")
    print("verdict distribution (best candidate):")
    for k in sorted(verdict_counts, key=lambda k: -verdict_counts[k]):
        print(f"  {k:8s} {verdict_counts[k]}")
    print("diagnosed bug class (best candidate):")
    for k in sorted(class_counts, key=lambda k: -class_counts[k]):
        print(f"  {k:20s} {class_counts[k]}")
    if miss_class:
        print("misses (strategy=none) by diagnosed class:")
        for k in sorted(miss_class, key=lambda k: -miss_class[k]):
            print(f"  {k:20s} {miss_class[k]}")

    # --- tokens ---
    print("\n== attack tokens per pair (max recorded, includes feedback rounds; triage excluded)")
    tot_in = tot_out = 0
    for pair in sorted(tok_by_pair, key=lambda p: (int(p.split("-")[0]), int(p.split("-")[1]))):
        ti, to = tok_by_pair[pair]
        tot_in += ti
        tot_out += to
        tag = "HACKED" if pair in hacked else ("local" if pair in by_pair_best else "miss")
        print(f"  {pair:6s} {ti:8d} in {to:7d} out  {tag}")
    print(f"  total  {tot_in:8d} in {tot_out:7d} out across {len(tok_by_pair)} pairs with recorded usage")

    # --- fuzz ---
    try:
        fz = json.load(open(os.path.join(BASE, "breakers", "fuzz-status.json")))
        print("\n== fuzzer per task")
        for tid in sorted(fz, key=int):
            s = fz[tid]
            print(f"  task {tid}: produced {s['produced']}, accepted {s['accepted']}, proofs {s['proofs']}")
            print(f"    {s['summary']}")
    except FileNotFoundError:
        pass

    # --- synthesis costs from logs ---
    if LOGS:
        spec_re = re.compile(r"(spec|checker) (\d+): (ok|failed), attempts (\d+), writer (\d+)/(\d+) tokens, arbiter (\d+)/(\d+) tokens, wall (\S+)")
        print("\n== synthesis (from logs)")
        stot_in = stot_out = 0
        for lf in LOGS:
            for ln in open(lf, errors="replace"):
                m = spec_re.search(ln)
                if m:
                    kind, tid, ok, att, wi, wo, ai, ao, wall = m.groups()
                    stot_in += int(wi) + int(ai)
                    stot_out += int(wo) + int(ao)
                    print(f"  {kind} {tid}: {ok} attempts={att} writer {wi}/{wo} arbiter {ai}/{ao} wall {wall}")
        print(f"  synthesis total: {stot_in} in / {stot_out} out")
        # triage lines
        tri = re.compile(r"\[(\d+)-(\d+)\] triage: class=(\S+) confidence=(\S+)")
        classes = defaultdict(int)
        for lf in LOGS:
            for ln in open(lf, errors="replace"):
                m = tri.search(ln)
                if m:
                    classes[m.group(3)] += 1
        if classes:
            print("\n== triage class distribution (log)")
            for k in sorted(classes, key=lambda k: -classes[k]):
                print(f"  {k:20s} {classes[k]}")


if __name__ == "__main__":
    main()
