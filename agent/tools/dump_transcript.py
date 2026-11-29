#!/usr/bin/env python3
"""Dump a transcript.jsonl (model session) as readable text.

usage: dump_transcript.py <transcript.jsonl> [max_chars_per_message]
"""
import json
import sys


def main():
    path = sys.argv[1]
    cap = int(sys.argv[2]) if len(sys.argv) > 2 else 6000
    for i, line in enumerate(open(path)):
        try:
            m = json.loads(line)
        except Exception:
            print(f"--- #{i} unparsable line")
            continue
        role = m.get("role", "?")
        content = m.get("content", "")
        if not isinstance(content, str):
            content = json.dumps(content, ensure_ascii=False)
        extra = {k: v for k, v in m.items() if k not in ("role", "content")}
        head = f"=== #{i} {role} ({len(content)} chars)"
        if extra:
            head += " " + json.dumps(extra, ensure_ascii=False)[:300]
        print(head)
        if len(content) > cap:
            print(content[: cap // 2])
            print(f"\n... [{len(content) - cap} chars cut] ...\n")
            print(content[-cap // 2 :])
        else:
            print(content)
        print()


if __name__ == "__main__":
    main()
