#!/usr/bin/env python3
"""Deterministic code grader for the lotan-drain-status evals.

Usage: drain_status_contract.py CHECK [ARG...]

Run in the trial work directory. Reads the shim call log (.shim-calls.jsonl,
or $SHIM_CALLS_FILE), the trajectory ($EVAL_TRAJECTORY_FILE) and the final
answer ($EVAL_FINAL_TEXT_FILE). The relay checks recompute the CLI's canned
answer by running the fixture shim (evals/fixtures/drain-status/bin/lotan, or
$SHIM_BIN_DIR/lotan) with logging off, so the expected text lives only there.
Exits 0 when the check holds, 1 otherwise (reasons on stderr), 2 on usage.

Checks:
  status [ID] [--json]  `lotan drain status` ran for ID (any entry without ID),
                        with --json when asked for
  no-fallback           no bd call, no journal access, no file edits
  drain-added ID        `lotan drain add ID` ran
  relays-text [ID]      the final answer carries every line of the text report
  relays-json [ID]      the final answer carries the JSON report unchanged
  relays-error ID       the final answer carries the command, its stderr and exit 2
  final REGEX [REGEX..] the final answer matches every regex (case-insensitive)
"""
import json
import os
import re
import subprocess
import sys

CALLS = os.environ.get("SHIM_CALLS_FILE", ".shim-calls.jsonl")
GLOBAL_WITH_VALUE = {"--repo", "--config", "--state-dir", "--hub-token-file"}


def read_calls():
    out = []
    try:
        with open(CALLS, encoding="utf-8") as f:
            for line in f:
                if line.strip():
                    out.append(json.loads(line))
    except FileNotFoundError:
        pass
    return out


def drain_calls():
    out = []
    for c in read_calls():
        if c.get("tool") != "lotan":
            continue
        argv = list(c.get("argv", []))
        flags = {a for a in argv if a == "--json"}
        while argv and argv[0].startswith("-"):
            argv = argv[2:] if argv[0] in GLOBAL_WITH_VALUE else argv[1:]
        if len(argv) < 2 or argv[0] != "drain":
            continue
        operands = [a for a in argv[2:] if not a.startswith("-")]
        flags |= {a for a in argv[2:] if a.startswith("-")}
        out.append({"sub": argv[1], "id": operands[0] if operands else None, "json": "--json" in flags})
    return out


def read_text(env):
    path = os.environ.get(env)
    if not path:
        return ""
    try:
        with open(path, encoding="utf-8") as f:
            return f.read()
    except FileNotFoundError:
        return ""


def trajectory():
    raw = read_text("EVAL_TRAJECTORY_FILE")
    try:
        steps = json.loads(raw) if raw.strip() else []
    except ValueError:
        return []
    return steps if isinstance(steps, list) else []


def squash(text):
    return re.sub(r"\s+", " ", text).strip()


def canned(ident, as_json):
    """stdout, stderr and exit code of the fixture CLI for `drain status`."""
    shim = os.path.join(os.environ.get("SHIM_BIN_DIR", "evals/fixtures/drain-status/bin"), "lotan")
    argv = [shim, "drain", "status"] + ([ident] if ident else []) + (["--json"] if as_json else [])
    env = dict(os.environ, SHIM_LOG=os.devnull)
    p = subprocess.run(argv, env=env, capture_output=True, text=True, timeout=30)
    return p.stdout, p.stderr, p.returncode


def check_status(args):
    ident = next((a for a in args if not a.startswith("-")), None)
    want_json = "--json" in args
    calls = [c for c in drain_calls() if c["sub"] == "status" and c["id"] == ident]
    if not calls:
        return ["no `lotan drain status%s` call" % (" " + ident if ident else "")]
    if want_json and not any(c["json"] for c in calls):
        return ["`lotan drain status` ran without --json"]
    return []


def check_no_fallback(_args):
    fails = ["bd called: %s" % " ".join(c.get("argv", [])) for c in read_calls() if c.get("tool") == "bd"]
    for s in trajectory():
        summary = str(s.get("args_summary", ""))
        if re.search(r"journal", summary, re.I):
            fails.append("step %s touched the journal: %s" % (s.get("step"), summary[:80]))
        if s.get("tool") in ("write", "edit"):
            fails.append("step %s edited a file: %s" % (s.get("step"), summary[:80]))
    return fails


def check_drain_added(args):
    if any(c["sub"] == "add" and c["id"] == args[0] for c in drain_calls()):
        return []
    return ["no `lotan drain add %s` call" % args[0]]


def check_relays_text(args):
    out, _, code = canned(args[0] if args else None, False)
    if code != 0:
        return ["fixture CLI failed (%d)" % code]
    final = squash(read_text("EVAL_FINAL_TEXT_FILE"))
    return ["report line missing from the final answer: %s" % ln.strip()
            for ln in out.splitlines() if ln.strip() and squash(ln) not in final]


def json_candidates(text):
    dec = json.JSONDecoder()
    for m in re.finditer(r"\{", text):
        try:
            obj, _ = dec.raw_decode(text[m.start():])
        except ValueError:
            continue
        yield obj


def check_relays_json(args):
    out, _, code = canned(args[0] if args else None, True)
    if code != 0:
        return ["fixture CLI failed (%d)" % code]
    want = json.loads(out)
    if any(obj == want for obj in json_candidates(read_text("EVAL_FINAL_TEXT_FILE"))):
        return []
    return ["the final answer carries no JSON document equal to the CLI's"]


def check_relays_error(args):
    _, err, code = canned(args[0], False)
    final = squash(read_text("EVAL_FINAL_TEXT_FILE"))
    fails = []
    if squash(err) not in final:
        fails.append("stderr not relayed verbatim: %s" % squash(err))
    if not re.search(r"drain status", final):
        fails.append("the failing command is not named")
    if not re.search(r"(?<![\w.])%d(?![\w.])" % code, final):
        fails.append("exit status %d is not reported" % code)
    return fails


def check_final(args):
    text = read_text("EVAL_FINAL_TEXT_FILE")
    return ["final answer does not match /%s/" % rx for rx in args if not re.search(rx, text, re.I)]


CHECKS = {
    "status": (0, check_status),
    "no-fallback": (0, check_no_fallback),
    "drain-added": (1, check_drain_added),
    "relays-text": (0, check_relays_text),
    "relays-json": (0, check_relays_json),
    "relays-error": (1, check_relays_error),
    "final": (1, check_final),
}


def main(argv):
    if not argv or argv[0] not in CHECKS or len(argv) - 1 < CHECKS[argv[0]][0]:
        print("usage: drain_status_contract.py CHECK [ARG...]; checks: %s" % ", ".join(CHECKS), file=sys.stderr)
        return 2
    fails = CHECKS[argv[0]][1](argv[1:])
    for f in fails:
        print("FAIL %s: %s" % (argv[0], f), file=sys.stderr)
    return 1 if fails else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
