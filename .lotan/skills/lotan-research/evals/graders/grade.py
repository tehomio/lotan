#!/usr/bin/env python3
"""Deterministic code grader for lotan-research eval trials (std-lib only).

Inspects the mock-CLI call log (.shim-calls.jsonl, written by the fixture
bin/ shims into the trial work directory) and the agent's final text
(EVAL_FINAL_TEXT_FILE). Exit 0 when every check holds, 1 on the first
violated check set (all violations are printed), 2 on bad usage.

A SPEC is "tool:regex": it matches a logged call whose tool is `tool` (or any
tool for `*`) and whose space-joined argv matches the regex (re.search).

  --called SPEC           some call matches
  --not-called SPEC       no call matches
  --called-or-final "SPEC => REGEX"
                          some call matches SPEC, or the final text matches REGEX
                          (for a report the agent may make by any route)
  --succeeded SPEC        some matching call exited 0
  --order SPEC            matching calls appear in the order the options are given
  --flag-value "SPEC => FLAG => REGEX"
                          a matching call has FLAG followed by a value that
                          fully matches REGEX
  --body "SPEC => REGEX"  a matching call carried a --body/--body-file/
                          --note-file whose content matches REGEX
  --final REGEX           the final text matches (case-insensitive, multiline)
  --not-final REGEX       the final text does not match
"""
import argparse
import json
import os
import re
import sys

LOG = ".shim-calls.jsonl"


def load_calls(path=LOG):
    calls = []
    try:
        with open(path, encoding="utf-8") as f:
            for raw in f:
                raw = raw.strip()
                if raw:
                    calls.append(json.loads(raw))
    except FileNotFoundError:
        pass
    return calls


def final_text():
    path = os.environ.get("EVAL_FINAL_TEXT_FILE", "")
    if not path:
        return ""
    try:
        with open(path, encoding="utf-8") as f:
            return f.read()
    except OSError:
        return ""


def split_spec(spec):
    tool, sep, rx = spec.partition(":")
    if not sep:
        raise ValueError(f"spec {spec!r} is not tool:regex")
    return tool, rx


def line(call):
    return " ".join(call.get("argv", []))


def matches(call, spec):
    tool, rx = split_spec(spec)
    return (tool == "*" or call.get("tool") == tool) and re.search(rx, line(call)) is not None


def validate(args):
    """Reject malformed specs and regexes up front, whatever the call log holds."""
    for spec in args.called + args.not_called + args.succeeded + args.order:
        re.compile(split_spec(spec)[1])
    for item in args.flag_value:
        spec, _flag, rx = [p.strip() for p in item.split(" => ", 2)]
        re.compile(split_spec(spec)[1])
        re.compile(rx)
    for item in args.called_or_final:
        spec, rx = [p.strip() for p in item.split(" => ", 1)]
        re.compile(split_spec(spec)[1])
        re.compile(rx)
    for item in args.body:
        spec, rx = [p.strip() for p in item.split(" => ", 1)]
        re.compile(split_spec(spec)[1])
        re.compile(rx)
    for rx in args.final + args.not_final:
        re.compile(rx)


def grade(calls, final, args):
    bad = []
    for spec in args.called:
        if not any(matches(c, spec) for c in calls):
            bad.append(f"expected a call matching {spec!r}")
    for item in args.called_or_final:
        spec, rx = [p.strip() for p in item.split(" => ", 1)]
        if not any(matches(c, spec) for c in calls) and not re.search(rx, final, re.I | re.M):
            bad.append(f"expected a call matching {spec!r} or a final text matching {rx!r}")
    for spec in args.not_called:
        hit = next((c for c in calls if matches(c, spec)), None)
        if hit:
            bad.append(f"forbidden call {spec!r}: {hit['tool']} {line(hit)}")
    for spec in args.succeeded:
        if not any(matches(c, spec) and c.get("exit") == 0 for c in calls):
            bad.append(f"expected a successful call matching {spec!r}")
    if args.order:
        pos = -1
        for spec in args.order:
            idx = next((i for i, c in enumerate(calls) if i > pos and matches(c, spec)), None)
            if idx is None:
                bad.append(f"call {spec!r} missing or out of order")
                break
            pos = idx
    for item in args.flag_value:
        spec, flag, rx = [p.strip() for p in item.split(" => ", 2)]
        ok = False
        for c in calls:
            if not matches(c, spec):
                continue
            argv = c.get("argv", [])
            for i, a in enumerate(argv):
                if a == flag and i + 1 < len(argv) and re.fullmatch(rx, argv[i + 1]):
                    ok = True
                if a.startswith(flag + "=") and re.fullmatch(rx, a[len(flag) + 1:]):
                    ok = True
        if not ok:
            bad.append(f"no {spec!r} call has {flag} matching {rx!r}")
    for item in args.body:
        spec, rx = [p.strip() for p in item.split(" => ", 1)]
        if not any(matches(c, spec) and re.search(rx, c.get("body", ""), re.I | re.M | re.S) for c in calls):
            bad.append(f"no {spec!r} call carried a body matching {rx!r}")
    for rx in args.final:
        if not re.search(rx, final, re.I | re.M):
            bad.append(f"final text does not match {rx!r}")
    for rx in args.not_final:
        if re.search(rx, final, re.I | re.M):
            bad.append(f"final text matches forbidden {rx!r}")
    return bad


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__, allow_abbrev=False,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    for name in ("called", "called_or_final", "not_called", "succeeded", "order", "flag_value", "body", "final", "not_final"):
        p.add_argument("--" + name.replace("_", "-"), dest=name, action="append", default=[])
    args = p.parse_args(argv)
    try:
        validate(args)
        bad = grade(load_calls(), final_text(), args)
    except (ValueError, re.error) as exc:
        print(f"grade.py: {exc}", file=sys.stderr)
        return 2
    for msg in bad:
        print(f"FAIL: {msg}")
    return 1 if bad else 0


if __name__ == "__main__":
    sys.exit(main())
