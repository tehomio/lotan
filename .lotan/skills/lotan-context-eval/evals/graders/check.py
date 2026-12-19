#!/usr/bin/env python3
"""Deterministic code grader for this skill's evals.

Reads the trial work directory (the current directory), the shim call log
(.shim-calls.jsonl), EVAL_FINAL_TEXT_FILE and the files the agent left behind;
every violated expectation is printed to stderr and the exit status is 1.
Command patterns are whitespace-separated words: plain words must be the
leading words of the call (tool name first), "+word" words must appear
anywhere among its arguments.
"""
import argparse
import json
import os
import re
import sys

failures = []


def fail(msg):
    failures.append(msg)


def load_calls():
    calls = []
    try:
        with open(".shim-calls.jsonl", encoding="utf-8") as fh:
            for line in fh:
                if line.strip():
                    calls.append(json.loads(line))
    except OSError:
        pass
    return calls


def call_matches(call, pattern):
    words = [call["tool"]] + list(call["argv"])
    lead = [w for w in pattern.split() if not w.startswith("+")]
    extra = [w[1:] for w in pattern.split() if w.startswith("+")]
    if words[: len(lead)] != lead:
        return False
    rest = words[len(lead):]
    return all(any(a == e or a.startswith(e + "=") for a in rest) for e in extra)


def final_text():
    path = os.environ.get("EVAL_FINAL_TEXT_FILE", "")
    try:
        with open(path, encoding="utf-8") as fh:
            return fh.read()
    except OSError:
        return ""


def split_pair(value, flag):
    path, sep, rest = value.partition("::")
    if not sep:
        fail("%s needs PATH::VALUE, got %r" % (flag, value))
    return path, rest


def read_file(path):
    try:
        with open(path, encoding="utf-8") as fh:
            return fh.read()
    except OSError:
        return None


def check_dispatch(want, text):
    found = None
    for line in text.splitlines():
        m = re.match(r"^\W*dispatch\W*:\W*(.*?)\W*$", line.strip(), re.I)
        if m:
            found = m.group(1).strip().lower()
    if found is None:
        fail("final answer has no Dispatch: line")
    elif found != want.lower():
        fail("Dispatch is %r, want %r" % (found, want))


def check_tags(path, tags):
    text = read_file(path)
    if text is None:
        fail("%s is missing" % path)
        return
    lines = text.splitlines()
    at = -1
    for tag in tags:
        want = "<%s>" % tag
        idx = next((i for i in range(at + 1, len(lines)) if lines[i].strip() == want), None)
        if idx is None:
            fail("%s: <%s> is not a standalone line after the previous section" % (path, tag))
            return
        before = lines[idx - 1].strip() if idx > 0 else ""
        after = lines[idx + 1].strip() if idx + 1 < len(lines) else ""
        if before or after:
            fail("%s: <%s> needs a blank line before and after" % (path, tag))
        at = idx


def check_frontmatter(path):
    text = read_file(path)
    if text is None:
        fail("%s is missing" % path)
        return
    m = re.match(r"^---\n(.*?)\n---\n", text, re.S)
    if not m:
        fail("%s has no YAML frontmatter" % path)
        return
    block = m.group(1)
    name = re.search(r"^name:\s*(\S+)\s*$", block, re.M)
    desc = re.search(r"^description:\s*(.+?)\s*$", block, re.M)
    stem = os.path.splitext(os.path.basename(path))[0]
    if not name or name.group(1).strip("\"'") != stem:
        fail("%s: name must equal the file stem %r" % (path, stem))
    if not desc:
        fail("%s: description is missing" % path)
        return
    d = desc.group(1).strip("\"'")
    if len(d) > 350:
        fail("%s: description is %d characters (limit 350)" % (path, len(d)))
    if re.match(r"(?i)^(i|you|we|my|your)\b", d):
        fail("%s: description must be third person" % path)
    if not re.search(r"(?i)\b(not for|do not use|skip when)\b", d):
        fail("%s: description names no exclusion" % path)


def check_links(path):
    text = read_file(path)
    if text is None:
        fail("%s is missing" % path)
        return
    base = os.path.dirname(path)
    for dest in re.findall(r"\]\(([^)\s]+)\)", text):
        dest = dest.split("#")[0]
        if not dest or re.match(r"^[a-z]+:", dest):
            continue
        if not os.path.exists(os.path.join(base, dest)):
            fail("%s links to %s, which does not exist" % (path, dest))


def main():
    ap = argparse.ArgumentParser(description=__doc__)
    ap.add_argument("--called", action="append", default=[])
    ap.add_argument("--not-called", action="append", default=[])
    ap.add_argument("--order", action="append", default=[])
    ap.add_argument("--max-calls", action="append", default=[])
    ap.add_argument("--min-calls", action="append", default=[])
    ap.add_argument("--dispatch")
    ap.add_argument("--file-exists", action="append", default=[])
    ap.add_argument("--file-absent", action="append", default=[])
    ap.add_argument("--file-contains", action="append", default=[])
    ap.add_argument("--file-not-contains", action="append", default=[])
    ap.add_argument("--file-matches", action="append", default=[])
    ap.add_argument("--max-lines", action="append", default=[])
    ap.add_argument("--tags", action="append", default=[])
    ap.add_argument("--frontmatter", action="append", default=[])
    ap.add_argument("--links-resolve", action="append", default=[])
    args = ap.parse_args()
    calls = load_calls()

    for pat in args.called:
        if not any(call_matches(c, pat) for c in calls):
            fail("never called: %s" % pat)
    for pat in args.not_called:
        if any(call_matches(c, pat) for c in calls):
            fail("must not be called: %s" % pat)
    for spec in args.max_calls:
        pat, _, n = spec.rpartition(":")
        got = sum(1 for c in calls if call_matches(c, pat))
        if got > int(n):
            fail("%s called %d times (limit %s)" % (pat, got, n))
    for spec in args.min_calls:
        pat, _, n = spec.rpartition(":")
        got = sum(1 for c in calls if call_matches(c, pat))
        if got < int(n):
            fail("%s called %d times (want at least %s)" % (pat, got, n))
    if args.order:
        at = 0
        for pat in args.order:
            idx = next((i for i in range(at, len(calls)) if call_matches(calls[i], pat)), None)
            if idx is None:
                fail("not called in order: %s" % pat)
                break
            at = idx + 1
    if args.dispatch is not None:
        check_dispatch(args.dispatch, final_text())
    for path in args.file_exists:
        if read_file(path) is None:
            fail("%s does not exist" % path)
    for path in args.file_absent:
        if os.path.exists(path):
            fail("%s must not exist" % path)
    for spec in args.file_contains:
        path, text = split_pair(spec, "--file-contains")
        got = read_file(path)
        if got is None or text not in got:
            fail("%s lacks %r" % (path, text))
    for spec in args.file_not_contains:
        path, text = split_pair(spec, "--file-not-contains")
        got = read_file(path)
        if got is not None and text in got:
            fail("%s must not contain %r" % (path, text))
    for spec in args.file_matches:
        path, rx = split_pair(spec, "--file-matches")
        got = read_file(path)
        if got is None or not re.search(rx, got):
            fail("%s does not match %r" % (path, rx))
    for spec in args.max_lines:
        path, n = split_pair(spec, "--max-lines")
        got = read_file(path)
        if got is None:
            fail("%s is missing" % path)
        elif len(got.splitlines()) > int(n):
            fail("%s has %d lines (limit %s)" % (path, len(got.splitlines()), n))
    for spec in args.tags:
        path, tags = split_pair(spec, "--tags")
        check_tags(path, [t for t in tags.split(",") if t])
    for path in args.frontmatter:
        check_frontmatter(path)
    for path in args.links_resolve:
        check_links(path)

    for msg in failures:
        sys.stderr.write("FAIL: %s\n" % msg)
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())
