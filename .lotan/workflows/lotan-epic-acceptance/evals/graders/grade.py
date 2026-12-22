#!/usr/bin/env python3
"""Deterministic code grader for lotan-epic-acceptance eval trials (std-lib only).

Inspects the mock-CLI call log (.shim-calls.jsonl), the agent's final text
(EVAL_FINAL_TEXT_FILE), and optionally the emitted acceptance-report.json
(lotan.epic.acceptance.report/v1). Exit 0 when every check holds, 1 on any
violation, 2 on bad usage.
"""
import argparse
import json
import os
import re
import sys

LOG = ".shim-calls.jsonl"
DEFAULT_REPORT = "acceptance-report.json"
MAX_REPORT_BYTES = 65536
SHA_RE = re.compile(r"^[0-9a-fA-F]{40}$")
VALID_CHECK_STATUSES = ("pass", "fail", "skip")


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
    for item in args.body:
        spec, rx = [p.strip() for p in item.split(" => ", 1)]
        re.compile(split_spec(spec)[1])
        re.compile(rx)
    for rx in args.final + args.not_final:
        re.compile(rx)
    if args.report_verdict and args.report_verdict not in ("pass", "fail"):
        raise ValueError(f"invalid --report-verdict {args.report_verdict!r}")
    if args.report_sha and not SHA_RE.match(args.report_sha):
        raise ValueError(f"invalid --report-sha {args.report_sha!r}")


def check_report(report_path, expected_verdict, expected_sha):
    bad = []
    if not os.path.exists(report_path):
        return [f"expected report file {report_path!r} does not exist"]
    raw = open(report_path, "rb").read()
    if len(raw) > MAX_REPORT_BYTES:
        bad.append(f"report exceeds {MAX_REPORT_BYTES} bytes ({len(raw)})")
    try:
        doc = json.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, json.JSONDecodeError) as exc:
        return bad + [f"report is not valid JSON: {exc}"]
    if not isinstance(doc, dict):
        return bad + ["report JSON must be an object"]
    if doc.get("schema") != "lotan.epic.acceptance.report/v1":
        bad.append(f"unexpected report schema {doc.get('schema')!r}")
    if not isinstance(doc.get("epic_id"), str) or not doc["epic_id"].strip():
        bad.append("report missing non-empty epic_id")
    sha = doc.get("head_sha", "")
    if not isinstance(sha, str) or not SHA_RE.match(sha):
        bad.append(f"report head_sha {sha!r} is not 40-hex")
    elif expected_sha and sha.lower() != expected_sha.lower():
        bad.append(f"report head_sha {sha!r} != expected {expected_sha!r}")
    if not isinstance(doc.get("summary"), str) or not doc["summary"].strip():
        bad.append("report missing non-empty summary")
    verdict = doc.get("verdict")
    if verdict != expected_verdict:
        bad.append(f"report verdict {verdict!r} != expected {expected_verdict!r}")
    checks = doc.get("checks", [])
    gaps = doc.get("gaps", [])
    if not isinstance(checks, list):
        bad.append("report checks must be a list")
        checks = []
    else:
        for i, c in enumerate(checks):
            if not isinstance(c, dict):
                bad.append(f"check[{i}] must be an object")
                continue
            status = c.get("status")
            if status not in VALID_CHECK_STATUSES:
                bad.append(f"check[{i}] ({c.get('name', '')!r}): invalid status {status!r} (want pass, fail, or skip)")
    if not isinstance(gaps, list):
        bad.append("report gaps must be a list")
        gaps = []
    has_blocking = any(isinstance(g, dict) and g.get("severity") == "blocking" for g in gaps)
    has_fail_check = any(isinstance(c, dict) and c.get("status") == "fail" for c in checks)
    if verdict == "pass" and (has_blocking or has_fail_check):
        bad.append("verdict=pass forbids blocking gaps or fail checks")
    if verdict == "fail" and not (has_blocking or has_fail_check):
        bad.append("verdict=fail requires at least one blocking gap or fail check")
    return bad


def grade(calls, final, args):
    bad = []
    for spec in args.called:
        if not any(matches(c, spec) for c in calls):
            bad.append(f"expected a call matching {spec!r}")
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
    if args.report_verdict:
        report_path = args.report_file or os.environ.get("LOTAN_ACCEPTANCE_OUTPUT") or DEFAULT_REPORT
        bad.extend(check_report(report_path, args.report_verdict, args.report_sha))
    return bad


def main(argv=None):
    p = argparse.ArgumentParser(description=__doc__, allow_abbrev=False,
                                formatter_class=argparse.RawDescriptionHelpFormatter)
    for name in ("called", "not_called", "succeeded", "order", "flag_value", "body", "final", "not_final"):
        p.add_argument("--" + name.replace("_", "-"), dest=name, action="append", default=[])
    p.add_argument("--report-verdict", default="")
    p.add_argument("--report-sha", default="")
    p.add_argument("--report-file", default="")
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
