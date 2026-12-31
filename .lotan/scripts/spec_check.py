#!/usr/bin/env python3
# spec-checker-version: 1.0.1
"""Standalone zero-dependency OpenSpec traceability and structural linter.

Requires Python 3.11+ (uses stdlib tomllib).
Exit codes:
  0: clean, warnings only, or skipped (when disabled in lifecycle config)
  1: traceability or structural error findings (or warnings under --strict-warnings)
  2: usage, configuration, filesystem, or git error
"""

from __future__ import annotations

import argparse
import json
import os
import posixpath
import re
import stat
import subprocess
import sys
import tomllib
from dataclasses import dataclass, field
from pathlib import Path
from typing import Any
from urllib.parse import unquote

SCHEMA = "lotan.spec.check/v1"
DEFAULT_SPEC_GLOB = "openspec/specs/**/spec.md"
DEFAULT_DIFF_BASE = "origin/main"
COVERAGE_DIFF = "diff"
COVERAGE_ALL = "all"

EXIT_CLEAN = 0
EXIT_FINDINGS = 1
EXIT_ERROR = 2

SEVERITY_ERROR = "error"
SEVERITY_WARNING = "warning"

# Traceability rules (1:1 parity with internal/spectrace).
RULE_DANGLING_REF = "dangling-ref"
RULE_SPEC_DRIFT = "spec-drift"
RULE_UNCOVERED_REQUIREMENT = "uncovered-requirement"
RULE_UNCOVERED_SPEC_FILE = "uncovered-spec-file"
RULE_INVALID_WAIVER = "invalid-waiver"
RULE_INVALID_ANNOTATION = "invalid-annotation"
RULE_DUPLICATE_REQUIREMENT = "duplicate-requirement"
RULE_PARSE = "parse"

# Structural lint rules (aligned with internal/specstd & internal/speclint).
RULE_SECTIONS_REQUIRED = "sections-required"
RULE_REQUIREMENT_TITLE_UNIQUE = "requirement-title-unique"
RULE_SCENARIO_REQUIRED = "scenario-required"
RULE_LINKS_VALID = "links-valid"
RULE_PATH_LEAK = "path-leak"
RULE_SECRET_LEAK = "secret-leak"
RULE_PATH_KEBAB_CASE = "path-kebab-case"
RULE_RFC2119_KEYWORD = "rfc2119-keyword"
RULE_SCENARIO_MARKERS_BOLD = "scenario-markers-bold"
RULE_TAXONOMY_LEAF_ONLY = "taxonomy-leaf-only"
RULE_TAXONOMY_DEPTH = "taxonomy-depth"
RULE_SPEC_MONOLITH_SIZE = "spec-monolith-size"
RULE_WAIVER_CATEGORY = "waiver-category"

# Limits from internal/specstd/standards.toml.
MIN_PATH_DEPTH = 2
MAX_PATH_DEPTH = 4
MAX_SPEC_LINES = 500
MAX_REQUIREMENTS_PER_SPEC = 30

CHANGES_DIR = "openspec/changes"
CANONICAL_DIR = "openspec/specs"
ARCHIVE_NAME = "archive"

OP_ADDED = "ADDED"
OP_MODIFIED = "MODIFIED"
OP_REMOVED = "REMOVED"

KIND_REF = "ref"
KIND_WAIVER = "waiver"

# Go unicode.IsSpace (Unicode White_Space), excluding \x1c-\x1f which
# Python's str.strip() and str.split() treat as whitespace.
_GO_SPACE_CHARS = (
    "\t\n\x0b\x0c\r \x85\xa0\u1680"
    "\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a"
    "\u2028\u2029\u202f\u205f\u3000"
)
_GO_FIELDS_RE = re.compile(rf"[^{_GO_SPACE_CHARS}]+")

# Go RE2 \s matches only [\t\n\f\r ] (unlike Python \s which also matches
# \x0b, \x1c-\x1f, \x85, U+2028, U+2029, etc.).
_RE2_S = r"[\t\n\f\r ]"
_RE2_NOT_S = r"[^\t\n\f\r ]"


def _go_trim_space(s: str) -> str:
    """Mirror Go strings.TrimSpace (unicode.IsSpace)."""
    return s.strip(_GO_SPACE_CHARS)


def _go_fields(s: str) -> list[str]:
    """Mirror Go strings.Fields (unicode.IsSpace)."""
    return _GO_FIELDS_RE.findall(s)


# Compiled regexes (aligned with Go RE2 character classes).
REQ_HEADING_RE = re.compile(rf"^###{_RE2_S}+Requirement:{_RE2_S}*(.*?){_RE2_S}*$")
DELTA_SECTION_RE = re.compile(
    rf"^##{_RE2_S}+(ADDED|MODIFIED|REMOVED|RENAMED){_RE2_S}+Requirements{_RE2_S}*$"
)
PURPOSE_HEADING_RE = re.compile(rf"^##{_RE2_S}+Purpose{_RE2_S}*$")
REQUIREMENTS_HEADING_RE = re.compile(rf"^##{_RE2_S}+Requirements{_RE2_S}*$")
SCENARIO_HEADING_RE = re.compile(rf"^####{_RE2_S}+Scenario:{_RE2_S}*.*$")
HUNK_HEADER_RE = re.compile(r"^@@ -([0-9]+)(?:,([0-9]+))? \+([0-9]+)(?:,([0-9]+))? @@")

ANNOTATION_LINE_RE = re.compile(
    rf"^{_RE2_S}*(?://+!?|#+|/\*+|\*+|--+|<!--)?{_RE2_S}*@spec-(ref|waiver|drift-reviewed):(.*)$"
)
MARKER_LINE_RE = re.compile(rf"^{_RE2_S}*(?://|#|/\*|\*|--|<!--)")
ITAUDIT_ACK_RE = re.compile(rf"itaudit:drift-reviewed=({_RE2_NOT_S}*)")

KEBAB_SEG_RE = re.compile(r"^[a-z0-9]+(?:-[a-z0-9]+)*$")
SCHEME_RE = re.compile(r"^[A-Za-z][A-Za-z0-9+.-]*:")
RFC2119_RE = re.compile(r"\b(?:SHALL|MUST|SHOULD|MAY)\b", re.ASCII)
UNBOLDED_SCENARIO_MARKER_RE = re.compile(
    rf"^{_RE2_S}*[-*]{_RE2_S}+(GIVEN|WHEN|THEN|AND)\b", re.IGNORECASE | re.ASCII
)

# Mirrors internal/mdstruct/pathleak.go.
PATH_LEAK_RE = re.compile(
    r"(?:^|[^A-Za-z0-9_.~/-])("
    r"/home/[A-Za-z0-9_][A-Za-z0-9_.-]*/|"
    r"/Users/[A-Za-z0-9_][A-Za-z0-9_.-]*/|"
    r"[A-Za-z]:\\Users\\[A-Za-z0-9_][^\\\t\n\f\r ]*\\"
    r")"
)

# Anchored credential regexes matching internal/speclint (never unanchored s.).
SECRET_LEAK_RES = (
    ("PEM private key", re.compile(r"-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----")),
    (
        "Vault service token",
        re.compile(r"(?<![A-Za-z0-9._-])s\.[A-Za-z0-9]{24}\b", re.ASCII),
    ),
    ("Vault token", re.compile(r"hvs\.[A-Za-z0-9_-]{20,}")),
    ("GitHub token", re.compile(r"ghp_[A-Za-z0-9]{36}")),
    ("GitLab token", re.compile(r"glpat-[A-Za-z0-9_-]{20,}")),
    ("AWS access key", re.compile(r"AKIA[0-9A-Z]{16}")),
    ("Anthropic API key", re.compile(r"sk-ant-[A-Za-z0-9_-]{20,}")),
)

_CM_PUNCT = frozenset("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~")

KNOWN_SPEC_CHECK_KEYS = frozenset(
    {
        "enabled",
        "spec_glob",
        "test_globs",
        "coverage_mode",
        "require_every_spec",
        "waiver_file",
        "waiver_categories",
        "diff_base",
        "lint",
        "strict_warnings",
    }
)


class CheckerError(Exception):
    """Operational, usage, configuration, or git error (exit 2)."""


@dataclass
class Config:
    enabled: bool = True
    spec_glob: str = DEFAULT_SPEC_GLOB
    test_globs: list[str] = field(default_factory=list)
    coverage_mode: str = COVERAGE_DIFF
    require_every_spec: bool = False
    waiver_file: str = ""
    waiver_categories: list[str] = field(default_factory=list)
    diff_base: str = ""
    lint: bool = True
    lint_only: bool = False
    strict_warnings: bool = False
    json_output: bool = False


@dataclass
class Finding:
    severity: str
    rule: str
    message: str
    file: str = ""
    line: int = 0
    spec_ref: str = ""

    def to_dict(self) -> dict[str, Any]:
        out: dict[str, Any] = {
            "severity": self.severity,
            "rule": self.rule,
        }
        if self.file:
            out["file"] = self.file
        if self.line > 0:
            out["line"] = self.line
        if self.spec_ref:
            out["spec_ref"] = self.spec_ref
        out["message"] = self.message
        return out


@dataclass
class Span:
    title: str
    op: str
    start: int
    end: int = 0


@dataclass
class Requirement:
    key: str
    spec_file: str
    title: str
    source: str
    line: int


@dataclass
class Binding:
    kind: str
    file: str
    line: int
    raw: str
    reason: str = ""


@dataclass
class Problem:
    rule: str
    file: str
    line: int
    ref: str
    message: str


@dataclass
class Index:
    reqs: dict[str, Requirement] = field(default_factory=dict)
    spec_files: dict[str, list[str]] = field(default_factory=dict)
    canonical: set[str] = field(default_factory=set)
    problems: list[Problem] = field(default_factory=list)


@dataclass
class ChangedLines:
    old: list[int] = field(default_factory=list)
    new: list[int] = field(default_factory=list)


@dataclass
class DiffScope:
    changed: set[str] = field(default_factory=set)
    ops: dict[str, str] = field(default_factory=dict)

    def set_op(self, key: str, op: str) -> None:
        rank = {OP_ADDED: 1, OP_MODIFIED: 2, OP_REMOVED: 3}
        if rank.get(op, 0) > rank.get(self.ops.get(key, ""), 0):
            self.ops[key] = op


# ---------------------------------------------------------------------------
# Custom ** repo-relative glob matching (mirrors internal/spectrace/specs.go)
# ---------------------------------------------------------------------------

_SEG_REGEX_CACHE: dict[str, re.Pattern[str]] = {}


def _compile_segment(seg: str) -> re.Pattern[str]:
    cached = _SEG_REGEX_CACHE.get(seg)
    if cached is not None:
        return cached
    i = 0
    n = len(seg)
    parts = ["^"]
    while i < n:
        ch = seg[i]
        if ch == "*":
            parts.append(".*")
            i += 1
        elif ch == "?":
            parts.append(".")
            i += 1
        elif ch == "[":
            j = i + 1
            if j < n and seg[j] in ("^", "!"):
                j += 1
            if j < n and seg[j] == "]":
                j += 1
            while j < n and seg[j] != "]":
                j += 1
            if j >= n:
                raise CheckerError(f"glob segment {seg!r}: syntax error in pattern")
            body = seg[i + 1 : j]
            if not body or body in ("^", "!"):
                raise CheckerError(f"glob segment {seg!r}: syntax error in pattern")
            neg = body[0] in ("^", "!")
            chars = body[1:] if neg else body
            escaped = chars.replace("\\", "\\\\")
            if neg:
                parts.append(f"[^{escaped}]")
            else:
                parts.append(f"[{escaped}]")
            i = j + 1
        else:
            parts.append(re.escape(ch))
            i += 1
    parts.append("$")
    try:
        pat = re.compile("".join(parts))
    except re.error as exc:
        raise CheckerError(f"glob segment {seg!r}: {exc}") from exc
    _SEG_REGEX_CACHE[seg] = pat
    return pat


def validate_glob(pattern: str) -> None:
    if not pattern or pattern.startswith("/") or "\\" in pattern:
        raise CheckerError(f"glob {pattern!r} must be a non-empty repo-relative pattern")
    for seg in pattern.split("/"):
        if seg in ("..", ""):
            raise CheckerError(
                f"glob {pattern!r} must be a clean repo-relative pattern"
            )
        if seg == "**":
            continue
        _compile_segment(seg)


def validate_rel_path(rel: str, label: str) -> None:
    if not rel or rel.startswith("/") or "\\" in rel:
        raise CheckerError(f"{label} {rel!r} must be a clean repo-relative path")
    for seg in rel.split("/"):
        if seg in ("..", ""):
            raise CheckerError(f"{label} {rel!r} must be a clean repo-relative path")


def glob_root(pattern: str) -> str:
    segs = pattern.split("/")
    lit: list[str] = []
    for seg in segs[:-1]:
        if any(c in seg for c in "*?["):
            break
        lit.append(seg)
    return "/".join(lit) if lit else "."


def _match_segs(pat: list[str], name: list[str]) -> bool:
    pi = 0
    ni = 0
    while pi < len(pat):
        if pat[pi] == "**":
            rest_pat = pat[pi + 1 :]
            for k in range(ni, len(name) + 1):
                if _match_segs(rest_pat, name[k:]):
                    return True
            return False
        if ni >= len(name):
            return False
        if not _compile_segment(pat[pi]).match(name[ni]):
            return False
        pi += 1
        ni += 1
    return ni == len(name)


def match_glob(pattern: str, name: str) -> bool:
    return _match_segs(pattern.split("/"), name.split("/"))


def glob_files(root: Path, pattern: str) -> list[str]:
    validate_glob(pattern)
    prefix = glob_root(pattern)
    start = root if prefix == "." else root / prefix
    try:
        st = os.stat(start)
    except FileNotFoundError:
        return []
    except OSError as exc:
        raise CheckerError(f"stat {start}: {exc}") from exc

    if not stat.S_ISDIR(st.st_mode):
        rel = start.relative_to(root).as_posix()
        return [rel] if match_glob(pattern, rel) else []

    def _on_walk_error(exc: OSError) -> None:
        raise CheckerError(f"walk {exc.filename or start}: {exc}") from exc

    out: list[str] = []
    for dirpath, dirnames, filenames in os.walk(
        start, onerror=_on_walk_error, followlinks=False
    ):
        dirnames[:] = sorted(d for d in dirnames if d != ".git")
        for fname in filenames:
            full = Path(dirpath) / fname
            rel = full.relative_to(root).as_posix()
            if match_glob(pattern, rel):
                out.append(rel)
    out.sort()
    return out


# ---------------------------------------------------------------------------
# Spec parsing & indexing (mirrors internal/spectrace/specs.go)
# ---------------------------------------------------------------------------


def normalize_title(title: str) -> str:
    return " ".join(_go_fields(title))


def ref_key(spec_file: str, title: str) -> str:
    return f"{spec_file}#{normalize_title(title)}"


def parse_ref(ref: str) -> tuple[str, bool]:
    trimmed = _go_trim_space(ref)
    if "#" not in trimmed:
        return "", False
    file_part, title_part = trimmed.split("#", 1)
    file_part = _go_trim_space(file_part)
    title_part = normalize_title(title_part)
    if not file_part or not title_part:
        return "", False
    return ref_key(file_part, title_part), True


def _split_lines(text: str) -> list[str]:
    """Split text on LF ('\\n') only and strip one trailing CR ('\\r') per line.

    Matches Go's bufio.ScanLines and git diff line numbering, avoiding
    str.splitlines() splits on \\x0b, \\x0c, \\x1c-\\x1e, \\x85, U+2028, U+2029.
    """
    if not text:
        return []
    lines = text.split("\n")
    if lines and lines[-1] == "":
        lines.pop()
    return [line[:-1] if line.endswith("\r") else line for line in lines]


class _FenceTracker:
    """CommonMark fenced code block tracker (mirrors internal/speclint fenceTracker)."""

    def __init__(self) -> None:
        self.in_fence: bool = False
        self.char: str = ""
        self.length: int = 0

    def update(self, line: str) -> bool:
        trimmed = line.lstrip(" \t")
        if len(trimmed) < 3:
            return False
        ch = trimmed[0]
        if ch not in ("`", "~"):
            return False
        n = 0
        while n < len(trimmed) and trimmed[n] == ch:
            n += 1
        if n < 3:
            return False
        if not self.in_fence:
            if ch == "`" and "`" in trimmed[n:]:
                return False
            self.in_fence = True
            self.char = ch
            self.length = n
            return True
        if ch == self.char and n >= self.length and _go_trim_space(trimmed[n:]) == "":
            self.in_fence = False
            self.char = ""
            self.length = 0
            return True
        return False


def requirement_spans(text: str) -> list[Span]:
    spans: list[Span] = []
    last_non_blank = 0

    def close_open() -> None:
        if spans and spans[-1].end == 0:
            spans[-1].end = last_non_blank

    fence = _FenceTracker()
    op = ""
    for line_no, raw in enumerate(_split_lines(text), start=1):
        trimmed = _go_trim_space(raw)
        if fence.update(raw):
            last_non_blank = line_no
            continue
        if fence.in_fence:
            if trimmed:
                last_non_blank = line_no
            continue
        m = REQ_HEADING_RE.match(raw)
        if m:
            close_open()
            last_non_blank = line_no
            spans.append(Span(title=normalize_title(m.group(1)), op=op, start=line_no))
            continue
        if raw.startswith("# ") or raw.startswith("## "):
            close_open()
            op = ""
            dm = DELTA_SECTION_RE.match(raw)
            if dm:
                op = dm.group(1)
            continue
        if trimmed:
            last_non_blank = line_no
    close_open()
    return spans


def delta_target(path_str: str) -> tuple[str, bool]:
    prefix = f"{CHANGES_DIR}/"
    if not path_str.startswith(prefix):
        return "", False
    rest = path_str[len(prefix) :]
    if "/" not in rest:
        return "", False
    change, rest = rest.split("/", 1)
    if change == ARCHIVE_NAME:
        return "", False
    if not rest.startswith("specs/"):
        return "", False
    rest = rest[len("specs/") :]
    if posixpath.basename(rest) != "spec.md":
        return "", False
    return f"{CANONICAL_DIR}/{rest}", True


def read_bytes(root: Path, rel: str) -> bytes:
    try:
        return (root / rel).read_bytes()
    except OSError as exc:
        raise CheckerError(f"read {rel}: {exc}") from exc


def read_text(root: Path, rel: str) -> str:
    return read_bytes(root, rel).decode("utf-8", errors="replace")


def build_index(root: Path, spec_glob: str) -> Index:
    idx = Index()
    canonical_files = glob_files(root, spec_glob)
    for f in canonical_files:
        src = read_text(root, f)
        idx.spec_files[f] = []
        idx.canonical.add(f)
        for s in requirement_spans(src):
            key = ref_key(f, s.title)
            if key in idx.reqs:
                prev = idx.reqs[key]
                idx.problems.append(
                    Problem(
                        rule=RULE_DUPLICATE_REQUIREMENT,
                        file=f,
                        line=s.start,
                        ref=key,
                        message=(
                            f'duplicate requirement "{s.title}" '
                            f"(first defined on line {prev.line})"
                        ),
                    )
                )
                continue
            idx.reqs[key] = Requirement(
                key=key, spec_file=f, title=s.title, source=f, line=s.start
            )
            idx.spec_files[f].append(key)

    delta_files = glob_files(root, f"{CHANGES_DIR}/*/specs/**/spec.md")
    for d in delta_files:
        target, ok = delta_target(d)
        if not ok or not match_glob(spec_glob, target):
            continue
        src = read_text(root, d)
        for s in requirement_spans(src):
            if s.op not in (OP_ADDED, OP_MODIFIED):
                continue
            key = ref_key(target, s.title)
            if key in idx.reqs:
                continue
            idx.reqs[key] = Requirement(
                key=key, spec_file=target, title=s.title, source=d, line=s.start
            )
            idx.spec_files.setdefault(target, []).append(key)
    return idx


# ---------------------------------------------------------------------------
# Comment scanner (mirrors internal/spectrace/parser.go)
# ---------------------------------------------------------------------------


def block_state(line: str, closer: str) -> str:
    while True:
        if closer:
            idx = line.find(closer)
            if idx < 0:
                return closer
            line = line[idx + len(closer) :]
            closer = ""
            continue
        c = line.find("/*")
        h = line.find("<!--")
        if c < 0 and h < 0:
            return ""
        if h < 0 or (0 <= c < h):
            line = line[c + 2 :]
            closer = "*/"
        else:
            line = line[h + 4 :]
            closer = "-->"


def _scan_lines(
    rel: str,
    first_line: int,
    text: str,
    bindings: list[Binding],
    problems: list[Problem],
) -> bool:
    drift_reviewed = False
    closer = ""
    for line_no, raw in enumerate(_split_lines(text), start=first_line):
        in_block = closer != ""
        closer = block_state(raw, closer)
        if not in_block and not MARKER_LINE_RE.match(raw):
            continue
        m = ANNOTATION_LINE_RE.match(raw)
        if not m:
            continue
        kind = m.group(1)
        value = _go_trim_space(m.group(2))
        for end in ("*/", "-->"):
            idx = value.find(end)
            if idx >= 0:
                value = _go_trim_space(value[:idx])
        if kind == "ref":
            bindings.append(Binding(kind=KIND_REF, file=rel, line=line_no, raw=value))
        elif kind == "waiver":
            if "|" not in value:
                ref = _go_trim_space(value)
                problems.append(
                    Problem(
                        rule=RULE_INVALID_WAIVER,
                        file=rel,
                        line=line_no,
                        ref=ref,
                        message=(
                            "@spec-waiver needs `<spec-file>#<Title> | <reason>` "
                            "with a non-empty reason"
                        ),
                    )
                )
                continue
            ref_part, reason_part = value.split("|", 1)
            ref_part = _go_trim_space(ref_part)
            reason_part = _go_trim_space(reason_part)
            if not reason_part:
                problems.append(
                    Problem(
                        rule=RULE_INVALID_WAIVER,
                        file=rel,
                        line=line_no,
                        ref=ref_part,
                        message=(
                            "@spec-waiver needs `<spec-file>#<Title> | <reason>` "
                            "with a non-empty reason"
                        ),
                    )
                )
                continue
            bindings.append(
                Binding(
                    kind=KIND_WAIVER,
                    file=rel,
                    line=line_no,
                    raw=ref_part,
                    reason=reason_part,
                )
            )
        elif kind == "drift-reviewed":
            if _go_fields(value):
                drift_reviewed = True
            else:
                problems.append(
                    Problem(
                        rule=RULE_INVALID_ANNOTATION,
                        file=rel,
                        line=line_no,
                        ref="",
                        message="@spec-drift-reviewed needs a change or PR id",
                    )
                )
    return drift_reviewed


def _extract_go_comments(text: str) -> list[tuple[int, str]]:
    """Extract real Go // and /* */ comments with 1-based start line numbers.

    Skips Go interpreted strings ("..."), raw strings (`...`), and rune
    literals ('...') so comment-like text inside literals is ignored.
    Strips CR ('\\r') from extracted comments to match go/scanner.
    """
    comments: list[tuple[int, str]] = []
    n = len(text)
    i = 0
    line = 1
    while i < n:
        ch = text[i]
        if ch == "\n":
            line += 1
            i += 1
            continue
        if ch == "/" and i + 1 < n:
            nxt = text[i + 1]
            if nxt == "/":
                start = i
                start_line = line
                i += 2
                while i < n and text[i] != "\n":
                    i += 1
                comments.append((start_line, text[start:i].replace("\r", "")))
                continue
            if nxt == "*":
                start = i
                start_line = line
                i += 2
                while i < n:
                    if text[i] == "*" and i + 1 < n and text[i + 1] == "/":
                        i += 2
                        break
                    if text[i] == "\n":
                        line += 1
                    i += 1
                comments.append((start_line, text[start:i].replace("\r", "")))
                continue
        elif ch == '"':
            # Go interpreted string literal: escapes with \, ends at unescaped " or \n.
            i += 1
            while i < n:
                c = text[i]
                if c == "\\":
                    if i + 1 < n and text[i + 1] != "\n":
                        i += 2
                    else:
                        i += 1
                elif c == '"':
                    i += 1
                    break
                elif c == "\n":
                    break
                else:
                    i += 1
            continue
        elif ch == "`":
            # Go raw string literal: no escapes, may span lines, ends at `.
            i += 1
            while i < n:
                c = text[i]
                if c == "`":
                    i += 1
                    break
                if c == "\n":
                    line += 1
                i += 1
            continue
        elif ch == "'":
            # Go rune literal: escapes with \, ends at unescaped ' or \n.
            i += 1
            while i < n:
                c = text[i]
                if c == "\\":
                    if i + 1 < n and text[i + 1] != "\n":
                        i += 2
                    else:
                        i += 1
                elif c == "'":
                    i += 1
                    break
                elif c == "\n":
                    break
                else:
                    i += 1
            continue
        i += 1
    return comments


def _go_line_col(raw: bytes, offset: int) -> tuple[int, int]:
    prefix = raw[:offset]
    line = prefix.count(b"\n") + 1
    last_nl = prefix.rfind(b"\n")
    col = offset - last_nl
    return line, col


def _scan_go(
    rel: str, src: bytes | str
) -> tuple[list[Binding], bool, list[Problem]]:
    if isinstance(src, bytes):
        try:
            text = src.decode("utf-8")
        except UnicodeDecodeError as exc:
            nul_idx = src.find(b"\x00", 0, exc.start)
            if nul_idx >= 0:
                line, col = _go_line_col(src, nul_idx)
                msg = f"{rel}:{line}:{col}: illegal character NUL"
            else:
                line, col = _go_line_col(src, exc.start)
                msg = f"{rel}:{line}:{col}: illegal UTF-8 encoding"
            return (
                [],
                False,
                [Problem(rule=RULE_PARSE, file=rel, line=0, ref="", message=msg)],
            )
        nul_idx = src.find(b"\x00")
        if nul_idx >= 0:
            line, col = _go_line_col(src, nul_idx)
            msg = f"{rel}:{line}:{col}: illegal character NUL"
            return (
                [],
                False,
                [Problem(rule=RULE_PARSE, file=rel, line=0, ref="", message=msg)],
            )
    else:
        text = src
        nul_char = text.find("\x00")
        if nul_char >= 0:
            raw_prefix = text[:nul_char].encode("utf-8")
            line, col = _go_line_col(raw_prefix, len(raw_prefix))
            msg = f"{rel}:{line}:{col}: illegal character NUL"
            return (
                [],
                False,
                [Problem(rule=RULE_PARSE, file=rel, line=0, ref="", message=msg)],
            )

    bindings: list[Binding] = []
    drift_reviewed = False
    problems: list[Problem] = []
    for start_line, comment_text in _extract_go_comments(text):
        if _scan_lines(rel, start_line, comment_text, bindings, problems):
            drift_reviewed = True
        for offset, raw_line in enumerate(comment_text.split("\n")):
            for m in ITAUDIT_ACK_RE.finditer(raw_line):
                if _go_fields(m.group(1)):
                    drift_reviewed = True
                else:
                    problems.append(
                        Problem(
                            rule=RULE_INVALID_ANNOTATION,
                            file=rel,
                            line=start_line + offset,
                            ref="",
                            message="itaudit:drift-reviewed= needs a change or PR id",
                        )
                    )
    return bindings, drift_reviewed, problems


def scan_test_file(
    rel: str, src: bytes | str
) -> tuple[list[Binding], bool, list[Problem]]:
    if rel.endswith(".go"):
        return _scan_go(rel, src)
    text = src.decode("utf-8", errors="replace") if isinstance(src, bytes) else src
    bindings: list[Binding] = []
    problems: list[Problem] = []
    drift_reviewed = _scan_lines(rel, 1, text, bindings, problems)
    return bindings, drift_reviewed, problems


# ---------------------------------------------------------------------------
# TOML waiver loader (mirrors internal/spectrace/waivers.go)
# ---------------------------------------------------------------------------


def load_waivers(root: Path, rel: str) -> tuple[list[Binding], list[Problem]]:
    validate_rel_path(rel, "waiver_file")
    try:
        raw = (root / rel).read_bytes()
    except OSError as exc:
        raise CheckerError(f"waiver_file: {exc}") from exc
    try:
        doc = tomllib.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, tomllib.TOMLDecodeError) as exc:
        raise CheckerError(f"waiver_file {rel}: {exc}") from exc

    unknown_top = sorted(k for k in doc if k != "waiver")
    if unknown_top:
        raise CheckerError(
            f"waiver_file {rel}: unknown keys {', '.join(unknown_top)}"
        )

    entries = doc.get("waiver", [])
    if not isinstance(entries, list):
        raise CheckerError(f"waiver_file {rel}: waiver must be an array of tables")

    out: list[Binding] = []
    problems: list[Problem] = []
    seen: set[str] = set()
    for i, entry in enumerate(entries, start=1):
        if not isinstance(entry, dict):
            raise CheckerError(f"waiver_file {rel}: [[waiver]] #{i} must be a table")
        unknown_keys = sorted(k for k in entry if k not in ("spec_ref", "reason"))
        if unknown_keys:
            raise CheckerError(
                f"waiver_file {rel}: unknown keys {', '.join(f'waiver.{k}' for k in unknown_keys)}"
            )
        raw_ref = entry.get("spec_ref", "")
        raw_reason = entry.get("reason", "")
        if not isinstance(raw_ref, str) or not isinstance(raw_reason, str):
            raise CheckerError(
                f"waiver_file {rel}: [[waiver]] #{i}: spec_ref and reason must be strings"
            )
        ref = _go_trim_space(raw_ref)
        reason = _go_trim_space(raw_reason)
        if not ref:
            problems.append(
                Problem(
                    rule=RULE_INVALID_WAIVER,
                    file=rel,
                    line=0,
                    ref=ref,
                    message=f"[[waiver]] #{i}: spec_ref is empty",
                )
            )
        elif not reason:
            problems.append(
                Problem(
                    rule=RULE_INVALID_WAIVER,
                    file=rel,
                    line=0,
                    ref=ref,
                    message=(
                        f"[[waiver]] #{i}: reason is empty; "
                        "every waiver needs a justification"
                    ),
                )
            )
        elif ref in seen:
            problems.append(
                Problem(
                    rule=RULE_INVALID_WAIVER,
                    file=rel,
                    line=0,
                    ref=ref,
                    message=f"[[waiver]] #{i}: spec_ref {ref} is waived more than once",
                )
            )
        else:
            seen.add(ref)
            out.append(
                Binding(kind=KIND_WAIVER, file=rel, line=0, raw=ref, reason=reason)
            )
    return out, problems


# ---------------------------------------------------------------------------
# Git diff runner (mirrors internal/spectrace/check.go)
# ---------------------------------------------------------------------------


def _scrubbed_git_env() -> dict[str, str]:
    return {
        k: v
        for k, v in os.environ.items()
        if k not in ("GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE")
    }


def run_git(root: Path, *args: str) -> str:
    try:
        proc = subprocess.run(
            ["git", "-C", str(root), *args],
            env=_scrubbed_git_env(),
            capture_output=True,
            check=False,
        )
    except OSError as exc:
        raise CheckerError(f"git {' '.join(args)}: {exc}") from exc
    if proc.returncode != 0:
        stderr = _go_trim_space(proc.stderr.decode("utf-8", errors="replace"))
        suffix = f": {stderr}" if stderr else ""
        raise CheckerError(
            f"git {' '.join(args)}: exit status {proc.returncode}{suffix}"
        )
    return proc.stdout.decode("utf-8", errors="replace")


def git_show(root: Path, rev: str, rel: str) -> str:
    try:
        proc = subprocess.run(
            ["git", "-C", str(root), "show", f"{rev}:{rel}"],
            env=_scrubbed_git_env(),
            capture_output=True,
            check=False,
        )
    except OSError:
        return ""
    return proc.stdout.decode("utf-8", errors="replace") if proc.returncode == 0 else ""


def _line_range(start_str: str, count_str: str | None) -> list[int]:
    start = int(start_str)
    count = int(count_str) if count_str is not None else 1
    return [start + i for i in range(count)]


def parse_unified_zero(diff_text: str) -> dict[str, ChangedLines]:
    out: dict[str, ChangedLines] = {}
    cur: ChangedLines | None = None
    old_path = ""
    for line in _split_lines(diff_text):
        if line.startswith("diff --git "):
            cur = None
            old_path = ""
        elif line.startswith("--- "):
            p = line[4:]
            old_path = p[2:] if p.startswith("a/") else p
        elif line.startswith("+++ "):
            p = line[4:]
            p = p[2:] if p.startswith("b/") else p
            if p == "/dev/null":
                p = old_path
            cur = ChangedLines()
            out[p] = cur
        else:
            m = HUNK_HEADER_RE.match(line)
            if not m or cur is None:
                continue
            cur.old.extend(_line_range(m.group(1), m.group(2)))
            cur.new.extend(_line_range(m.group(3), m.group(4)))
    return out


def titles_at(spans: list[Span], lines: list[int]) -> list[Span]:
    out: list[Span] = []
    for s in spans:
        for ln in lines:
            if s.start <= ln <= s.end:
                out.append(s)
                break
    return out


def load_diff(root: Path, base: str, spec_glob: str) -> DiffScope:
    try:
        mb = _go_trim_space(run_git(root, "merge-base", base, "HEAD"))
    except CheckerError as exc:
        raise CheckerError(f"diff base {base}: {exc}") from exc
    names_out = run_git(root, "diff", "--name-only", "--no-renames", mb, "HEAD")
    scope = DiffScope()
    for line in _split_lines(_go_trim_space(names_out)):
        if line:
            scope.changed.add(line)

    args = ["diff", "-U0", "--no-renames", "--no-color", mb, "HEAD", "--"]
    groot = glob_root(spec_glob)
    if groot != ".":
        args.append(groot)
    hunks_out = run_git(root, *args)
    hunks = parse_unified_zero(hunks_out)
    for f in sorted(hunks):
        if not match_glob(spec_glob, f):
            continue
        h = hunks[f]
        base_spans = requirement_spans(git_show(root, mb, f))
        head_spans = requirement_spans(git_show(root, "HEAD", f))
        in_base = {s.title for s in base_spans}
        in_head = {s.title for s in head_spans}
        touched = titles_at(base_spans, h.old) + titles_at(head_spans, h.new)
        for s in touched:
            if s.title not in in_base:
                op = OP_ADDED
            elif s.title not in in_head:
                op = OP_REMOVED
            else:
                op = OP_MODIFIED
            scope.set_op(ref_key(f, s.title), op)
    return scope


# ---------------------------------------------------------------------------
# Bidirectional traceability check (mirrors internal/spectrace/check.go)
# ---------------------------------------------------------------------------


def _sort_findings(findings: list[Finding]) -> None:
    findings.sort(key=lambda f: (f.file, f.line, f.rule, f.spec_ref, f.message))


def run_traceability(
    root: Path, cfg: Config
) -> tuple[dict[str, Any], list[Binding]]:
    if cfg.coverage_mode not in (COVERAGE_DIFF, COVERAGE_ALL):
        raise CheckerError(
            f'coverage_mode "{cfg.coverage_mode}" must be "{COVERAGE_DIFF}" or "{COVERAGE_ALL}"'
        )
    validate_glob(cfg.spec_glob)
    for g in cfg.test_globs:
        validate_glob(g)

    idx = build_index(root, cfg.spec_glob)
    findings: list[Finding] = []
    for p in idx.problems:
        findings.append(
            Finding(
                severity=SEVERITY_ERROR,
                rule=p.rule,
                file=p.file,
                line=p.line,
                spec_ref=p.ref,
                message=p.message,
            )
        )

    # Scan test files.
    test_files: set[str] = set()
    for g in cfg.test_globs:
        test_files.update(glob_files(root, g))

    bindings: list[Binding] = []
    review: dict[str, bool] = {}
    for tf in sorted(test_files):
        raw = read_bytes(root, tf)
        t_bindings, t_reviewed, t_problems = scan_test_file(tf, raw)
        for p in t_problems:
            findings.append(
                Finding(
                    severity=SEVERITY_ERROR,
                    rule=p.rule,
                    file=p.file,
                    line=p.line,
                    spec_ref=p.ref,
                    message=p.message,
                )
            )
        review[tf] = t_reviewed
        bindings.extend(t_bindings)

    if cfg.waiver_file:
        w_bindings, w_problems = load_waivers(root, cfg.waiver_file)
        for p in w_problems:
            findings.append(
                Finding(
                    severity=SEVERITY_ERROR,
                    rule=p.rule,
                    file=p.file,
                    line=p.line,
                    spec_ref=p.ref,
                    message=p.message,
                )
            )
        bindings.extend(w_bindings)

    diff: DiffScope | None = None
    if cfg.diff_base:
        diff = load_diff(root, cfg.diff_base, cfg.spec_glob)

    linked: dict[str, list[Binding]] = {}
    waived: set[str] = set()
    drifted: set[tuple[str, str]] = set()

    def add_drift(key: str, b: Binding, what: str) -> None:
        pair = (key, b.file)
        if pair in drifted:
            return
        drifted.add(pair)
        findings.append(
            Finding(
                severity=SEVERITY_ERROR,
                rule=RULE_SPEC_DRIFT,
                file=b.file,
                line=b.line,
                spec_ref=key,
                message=f"requirement {key} {what}",
            )
        )

    for b in bindings:
        what = "waiver" if b.kind == KIND_WAIVER else "@spec-ref"
        key, ok = parse_ref(b.raw)
        if not ok:
            findings.append(
                Finding(
                    severity=SEVERITY_ERROR,
                    rule=RULE_DANGLING_REF,
                    file=b.file,
                    line=b.line,
                    spec_ref=b.raw,
                    message=f'{what} "{b.raw}" must be <spec-file>#<Requirement Title>',
                )
            )
            continue
        op = diff.ops.get(key, "") if diff is not None else ""
        if b.kind == KIND_REF and op == OP_REMOVED:
            add_drift(key, b, "is REMOVED but still referenced; retire or rebind the test")
            continue
        req = idx.reqs.get(key)
        if req is None:
            file_part, title_part = key.split("#", 1)
            if file_part not in idx.spec_files:
                msg = (
                    f"{what} {key}: no spec file {file_part} "
                    f"matched by spec_glob {cfg.spec_glob}"
                )
            else:
                msg = f"{what} {key}: {file_part} has no `### Requirement: {title_part}` heading"
            findings.append(
                Finding(
                    severity=SEVERITY_ERROR,
                    rule=RULE_DANGLING_REF,
                    file=b.file,
                    line=b.line,
                    spec_ref=key,
                    message=msg,
                )
            )
            continue
        if b.kind == KIND_WAIVER:
            waived.add(key)
            continue
        linked.setdefault(key, []).append(b)
        if (
            op == OP_MODIFIED
            and diff is not None
            and b.file not in diff.changed
            and not review.get(b.file, False)
        ):
            add_drift(
                key,
                b,
                "is MODIFIED but the referencing test file is unchanged; "
                "update the test or add `@spec-drift-reviewed: <change-or-pr>`",
            )

    # Coverage (canonical specs only).
    universe = {k for k, r in idx.reqs.items() if r.source == r.spec_file}
    reqs_total = len(universe)
    reqs_covered = 0
    reqs_waived = 0
    for key in universe:
        if linked.get(key):
            reqs_covered += 1
        elif key in waived:
            reqs_waived += 1

    if cfg.coverage_mode == COVERAGE_ALL:
        in_scope = set(universe)
    elif diff is not None:
        in_scope = {
            k
            for k, op in diff.ops.items()
            if op in (OP_ADDED, OP_MODIFIED) and k in universe
        }
    else:
        in_scope = set()

    for key in sorted(in_scope):
        if linked.get(key) or key in waived:
            continue
        req = idx.reqs[key]
        findings.append(
            Finding(
                severity=SEVERITY_ERROR,
                rule=RULE_UNCOVERED_REQUIREMENT,
                file=req.source,
                line=req.line,
                spec_ref=key,
                message=(
                    f"requirement {key} has no linked test "
                    "(@spec-ref or Scenario SpecRefs) and no waiver"
                ),
            )
        )

    specs_total = 0
    specs_covered = 0
    specs_waived = 0
    for f in sorted(idx.spec_files):
        if f not in idx.canonical:
            continue
        keys = [k for k in idx.spec_files[f] if k in universe]
        specs_total += 1
        has_link = any(bool(linked.get(k)) for k in keys)
        all_waived = bool(keys) and all(k in waived for k in keys)
        if has_link:
            specs_covered += 1
        elif all_waived:
            specs_waived += 1
        elif cfg.require_every_spec and keys:
            unwaived = sum(1 for k in keys if k not in waived)
            findings.append(
                Finding(
                    severity=SEVERITY_ERROR,
                    rule=RULE_UNCOVERED_SPEC_FILE,
                    file=f,
                    message=(
                        f"spec file {f} has no linked test and {unwaived} of its "
                        f"{len(keys)} requirements are unwaived"
                    ),
                )
            )

    _sort_findings(findings)
    report: dict[str, Any] = {
        "schema": SCHEMA,
        "enabled": True,
        "skipped": False,
        "coverage_mode": cfg.coverage_mode,
        "require_every_spec": cfg.require_every_spec,
        "diff_base": cfg.diff_base,
        "specs_total": specs_total,
        "specs_covered": specs_covered,
        "specs_waived": specs_waived,
        "requirements_total": reqs_total,
        "requirements_covered": reqs_covered,
        "requirements_waived": reqs_waived,
        "findings": [f.to_dict() for f in findings],
        "exit_code": EXIT_FINDINGS if findings else EXIT_CLEAN,
    }
    waiver_bindings = [b for b in bindings if b.kind == KIND_WAIVER]
    return report, waiver_bindings


# ---------------------------------------------------------------------------
# Core structural spec lint
# ---------------------------------------------------------------------------


def _unescape_cm_punct(s: str) -> str:
    if "\\" not in s:
        return s
    out: list[str] = []
    i = 0
    n = len(s)
    while i < n:
        if s[i] == "\\" and i + 1 < n and s[i + 1] in _CM_PUNCT:
            out.append(s[i + 1])
            i += 2
        else:
            out.append(s[i])
            i += 1
    return "".join(out)


def _normalize_link_label(label: str) -> str:
    return " ".join(label.split()).casefold()


def _is_valid_link_label(label: str) -> bool:
    if len(label) > 999 or not label.strip():
        return False
    i = 0
    n = len(label)
    while i < n:
        ch = label[i]
        if ch == "\\" and i + 1 < n and label[i + 1] in _CM_PUNCT:
            i += 2
            continue
        if ch in ("[", "]"):
            return False
        i += 1
    return True


def _skip_code_span(s: str, i: int) -> tuple[int, bool]:
    n = len(s)
    tick_len = 0
    while i + tick_len < n and s[i + tick_len] == "`":
        tick_len += 1
    j = i + tick_len
    while j < n:
        if s[j] == "`":
            run = 0
            while j + run < n and s[j + run] == "`":
                run += 1
            if run == tick_len:
                return j + run, True
            j += run
        else:
            j += 1
    return i + tick_len, False


_INLINE_HTML_DECL_RE = re.compile(r"<![A-Za-z][^>]*>")
_INLINE_HTML_OPEN_TAG_RE = re.compile(
    r"<[A-Za-z][A-Za-z0-9-]*"
    r"(?:[ \t\n\r]+[A-Za-z_:][A-Za-z0-9_.:-]*"
    r"(?:[ \t\n\r]*=[ \t\n\r]*(?:[^\s\"'=<>`]+|'[^']*'|\"[^\"]*\"))?)*"
    r"[ \t\n\r]*/?>"
)
_INLINE_HTML_CLOSE_TAG_RE = re.compile(r"</[A-Za-z][A-Za-z0-9-]*[ \t\n\r]*>")
_INLINE_URI_AUTOLINK_RE = re.compile(
    r"<[A-Za-z][A-Za-z0-9+.-]{1,31}:[^\x00-\x20<>]*>"
)
_INLINE_EMAIL_AUTOLINK_RE = re.compile(
    r"<[A-Za-z0-9.!#$%&'*+/=?^_`{|}~-]+@"
    r"[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?"
    r"(?:\.[A-Za-z0-9](?:[A-Za-z0-9-]{0,61}[A-Za-z0-9])?)*>"
)


def _skip_html_or_autolink(s: str, i: int) -> int | None:
    """If s[i:] starts a CommonMark raw HTML construct or autolink, return end index."""
    if s.startswith("<!--", i):
        if s.startswith("<!-->", i):
            return i + 5
        if s.startswith("<!--->", i):
            return i + 6
        end = s.find("-->", i + 4)
        return end + 3 if end != -1 else None
    if s.startswith("<?", i):
        end = s.find("?>", i + 2)
        return end + 2 if end != -1 else None
    if s.startswith("<![CDATA[", i):
        end = s.find("]]>", i + 9)
        return end + 3 if end != -1 else None
    for pat in (
        _INLINE_HTML_DECL_RE,
        _INLINE_HTML_OPEN_TAG_RE,
        _INLINE_HTML_CLOSE_TAG_RE,
        _INLINE_URI_AUTOLINK_RE,
        _INLINE_EMAIL_AUTOLINK_RE,
    ):
        m = pat.match(s, i)
        if m is not None:
            return m.end()
    return None


def _find_matching_bracket(s: str, open_idx: int) -> int:
    n = len(s)
    depth = 1
    j = open_idx + 1
    while j < n:
        ch = s[j]
        if ch == "\\" and j + 1 < n and s[j + 1] in _CM_PUNCT:
            j += 2
            continue
        if ch == "`":
            j, _ = _skip_code_span(s, j)
            continue
        if ch == "<":
            end = _skip_html_or_autolink(s, j)
            if end is not None:
                j = end
                continue
        if ch == "[":
            depth += 1
        elif ch == "]":
            depth -= 1
            if depth == 0:
                return j
        j += 1
    return -1


def _parse_ref_label_bracket(s: str, open_idx: int) -> tuple[str, int] | None:
    """Parse `[label]` (or empty `[]`) with no unescaped `[` or `]` inside."""
    n = len(s)
    j = open_idx + 1
    while j < n and (j - open_idx - 1) <= 999:
        ch = s[j]
        if ch == "\\" and j + 1 < n and s[j + 1] in _CM_PUNCT:
            j += 2
            continue
        if ch == "[":
            return None
        if ch == "]":
            return s[open_idx + 1 : j], j + 1
        j += 1
    return None


def _parse_link_destination(
    s: str, i: int, *, allow_empty: bool = False
) -> tuple[str, int] | None:
    n = len(s)
    if i < n and s[i] == "<":
        j = i + 1
        while j < n:
            ch = s[j]
            if ch in ("\n", "<"):
                return None
            if ch == "\\" and j + 1 < n and s[j + 1] in _CM_PUNCT:
                j += 2
                continue
            if ch == ">":
                return _unescape_cm_punct(s[i + 1 : j]), j + 1
            j += 1
        return None

    j = i
    paren_depth = 0
    while j < n:
        ch = s[j]
        if ch in (" ", "\t", "\n", "\r") or ord(ch) < 0x20 or ord(ch) == 0x7F:
            break
        if ch == "\\" and j + 1 < n and s[j + 1] in _CM_PUNCT:
            j += 2
            continue
        if ch == "(":
            paren_depth += 1
            j += 1
            continue
        if ch == ")":
            if paren_depth == 0:
                break
            paren_depth -= 1
            j += 1
            continue
        j += 1
    if paren_depth != 0:
        return None
    if j == i and not allow_empty:
        return None
    return _unescape_cm_punct(s[i:j]), j


def _parse_link_title(s: str, i: int) -> int | None:
    n = len(s)
    if i >= n or s[i] not in ('"', "'", "("):
        return None
    open_ch = s[i]
    close_ch = ")" if open_ch == "(" else open_ch
    j = i + 1
    while j < n:
        ch = s[j]
        if ch == "\\" and j + 1 < n and s[j + 1] in _CM_PUNCT:
            j += 2
            continue
        if open_ch == "(" and ch == "(":
            return None
        if ch == close_ch:
            return j + 1
        if ch == "\n" and j + 1 < n and s[j + 1] == "\n":
            return None
        j += 1
    return None


def _parse_inline_link_tail(s: str, i: int) -> tuple[str, int] | None:
    """Parse `( optional_ws dest [ws title] optional_ws )` starting at `(`."""
    n = len(s)
    j = i + 1
    while j < n and s[j] in (" ", "\t", "\n", "\r"):
        j += 1
    if j < n and s[j] == ")":
        return "", j + 1
    dest_res = _parse_link_destination(s, j, allow_empty=True)
    if dest_res is None:
        return None
    dest, j = dest_res
    ws_start = j
    while j < n and s[j] in (" ", "\t", "\n", "\r"):
        j += 1
    if j < n and s[j] == ")":
        return dest, j + 1
    if j > ws_start and j < n and s[j] in ('"', "'", "("):
        title_end = _parse_link_title(s, j)
        if title_end is None:
            return None
        j = title_end
        while j < n and s[j] in (" ", "\t", "\n", "\r"):
            j += 1
        if j < n and s[j] == ")":
            return dest, j + 1
    return None


_ATX_HEADING_RE = re.compile(r"^(#{1,6})(?:[ \t]+(.*)|[ \t]*)$")
_THEMATIC_BREAK_RE = re.compile(
    r"^(?:(?:\*[ \t]*){3,}|(?:-[ \t]*){3,}|(?:_[ \t]*){3,})$"
)
_SETEXT_UNDERLINE_RE = re.compile(r"^(?:=+|-+)[ \t]*$")
_BULLET_LIST_RE = re.compile(r"^([-+*])(?:[ \t]|$)")
_ORDERED_LIST_RE = re.compile(r"^([0-9]{1,9})([.)])(?:[ \t]|$)")
_HTML_BLOCK_TYPE1_START_RE = re.compile(
    r"^<(?:pre|script|style|textarea)(?:[ \t>]|$)", re.IGNORECASE
)
_HTML_BLOCK_TYPE1_END_RE = re.compile(
    r"</(?:pre|script|style|textarea)>", re.IGNORECASE
)
_HTML_BLOCK_TYPE2_END_RE = re.compile(r"-->")
_HTML_BLOCK_TYPE3_END_RE = re.compile(r"\?>")
_HTML_BLOCK_TYPE4_START_RE = re.compile(r"^<![A-Za-z]")
_HTML_BLOCK_TYPE4_END_RE = re.compile(r">")
_HTML_BLOCK_TYPE5_END_RE = re.compile(r"\]\]>")
_HTML_BLOCK_TYPE6_START_RE = re.compile(
    r"^</?(?:address|article|aside|base|basefont|blockquote|body|caption|center|"
    r"col|colgroup|dd|details|dialog|dir|div|dl|dt|fieldset|figcaption|figure|"
    r"footer|form|frame|frameset|h[1-6]|head|header|hr|html|iframe|legend|li|"
    r"link|main|menu|menuitem|nav|noframes|ol|optgroup|option|p|param|search|"
    r"section|summary|table|tbody|td|tfoot|th|thead|title|tr|track|ul)"
    r"(?:[ \t]|$|/?>)",
    re.IGNORECASE,
)
_HTML_BLOCK_TYPE7_START_RE = re.compile(
    r"^(?:"
    r"<[A-Za-z][A-Za-z0-9-]*"
    r"(?:[ \t]+[A-Za-z_:][A-Za-z0-9_.:-]*"
    r"(?:[ \t]*=[ \t]*(?:[^\s\"'=<>`]+|'[^']*'|\"[^\"]*\"))?)*"
    r"[ \t]*/?>"
    r"|"
    r"</[A-Za-z][A-Za-z0-9-]*[ \t]*>"
    r")[ \t]*$"
)


class _LineCursor:
    """CommonMark line cursor tracking virtual columns with 4-column tab stops."""

    __slots__ = ("line", "pos", "col", "partial_spaces")

    def __init__(self, line: str) -> None:
        self.line = line
        self.pos = 0
        self.col = 0
        self.partial_spaces = 0

    def indent_cols(self) -> int:
        cols = self.partial_spaces
        c = self.col + cols
        p = self.pos
        line = self.line
        n = len(line)
        while p < n:
            ch = line[p]
            if ch == " ":
                cols += 1
                c += 1
                p += 1
            elif ch == "\t":
                adv = 4 - (c % 4)
                cols += adv
                c += adv
                p += 1
            else:
                break
        return cols

    def is_blank(self) -> bool:
        p = self.pos
        line = self.line
        n = len(line)
        while p < n:
            if line[p] not in (" ", "\t"):
                return False
            p += 1
        return True

    def consume_cols(self, count: int) -> None:
        if self.partial_spaces:
            take = min(self.partial_spaces, count)
            self.partial_spaces -= take
            self.col += take
            count -= take
        line = self.line
        n = len(line)
        while count > 0 and self.pos < n:
            ch = line[self.pos]
            if ch == " ":
                self.pos += 1
                self.col += 1
                count -= 1
            elif ch == "\t":
                adv = 4 - (self.col % 4)
                self.pos += 1
                if adv <= count:
                    self.col += adv
                    count -= adv
                else:
                    self.col += count
                    self.partial_spaces = adv - count
                    count = 0
            else:
                break

    def advance_past_indent(self) -> None:
        if self.partial_spaces:
            self.col += self.partial_spaces
            self.partial_spaces = 0
        line = self.line
        n = len(line)
        while self.pos < n:
            ch = line[self.pos]
            if ch == " ":
                self.pos += 1
                self.col += 1
            elif ch == "\t":
                self.col += 4 - (self.col % 4)
                self.pos += 1
            else:
                break

    def advance_chars(self, count: int) -> None:
        self.pos += count
        self.col += count

    def rest(self) -> str:
        if self.partial_spaces:
            return (" " * self.partial_spaces) + self.line[self.pos :]
        return self.line[self.pos :]

    def rest_after_indent(self) -> str:
        p = self.pos
        line = self.line
        n = len(line)
        while p < n and line[p] in (" ", "\t"):
            p += 1
        return line[p:]


@dataclass
class _CMBlock:
    kind: str
    content_col: int = 0
    empty_first_line: bool = False
    has_children: bool = False
    fence_char: str = ""
    fence_len: int = 0
    html_type: int = 0
    end_re: re.Pattern[str] | None = None
    lines: list[tuple[str, int]] = field(default_factory=list)


def _match_fence_open(rest: str) -> tuple[str, int] | None:
    if len(rest) < 3:
        return None
    ch = rest[0]
    if ch not in ("`", "~"):
        return None
    n = 0
    while n < len(rest) and rest[n] == ch:
        n += 1
    if n < 3:
        return None
    if ch == "`" and "`" in rest[n:]:
        return None
    return ch, n


def _is_fence_close(rest: str, fence_char: str, fence_len: int) -> bool:
    if len(rest) < fence_len or rest[0] != fence_char:
        return False
    n = 0
    while n < len(rest) and rest[n] == fence_char:
        n += 1
    if n < fence_len:
        return False
    return rest[n:].strip(" \t") == ""


def _match_html_block_start(
    rest: str, *, can_interrupt: bool
) -> tuple[int, re.Pattern[str] | None] | None:
    if not rest.startswith("<"):
        return None
    if _HTML_BLOCK_TYPE1_START_RE.match(rest):
        return 1, _HTML_BLOCK_TYPE1_END_RE
    if rest.startswith("<!--"):
        return 2, _HTML_BLOCK_TYPE2_END_RE
    if rest.startswith("<?"):
        return 3, _HTML_BLOCK_TYPE3_END_RE
    if _HTML_BLOCK_TYPE4_START_RE.match(rest):
        return 4, _HTML_BLOCK_TYPE4_END_RE
    if rest.startswith("<![CDATA["):
        return 5, _HTML_BLOCK_TYPE5_END_RE
    if _HTML_BLOCK_TYPE6_START_RE.match(rest):
        return 6, None
    if not can_interrupt and _HTML_BLOCK_TYPE7_START_RE.match(rest):
        return 7, None
    return None


def _strip_atx_heading(rest: str) -> str:
    m = _ATX_HEADING_RE.match(rest)
    if m is None:
        return ""
    body = (m.group(2) or "").strip(" \t")
    if not body:
        return ""
    # Strip optional closing sequence of `#` preceded by space/tab (or whole body).
    i = len(body) - 1
    while i >= 0 and body[i] == "#":
        i -= 1
    if i < 0:
        return ""
    if i < len(body) - 1 and body[i] in (" ", "\t"):
        body = body[:i].rstrip(" \t")
    return body


def _consume_leading_ref_defs(
    para_lines: list[tuple[str, int]],
    ref_defs: dict[str, str],
) -> list[tuple[str, int]]:
    """Parse zero or more CommonMark link reference definitions at the start of a paragraph."""
    idx = 0
    total = len(para_lines)
    while idx < total:
        raw = para_lines[idx][0]
        lead = 0
        while lead < len(raw) and raw[lead] == " ":
            lead += 1
        if lead > 3 or lead >= len(raw) or raw[lead] != "[":
            break

        chunk = "\n".join(text for text, _ in para_lines[idx:])
        cn = len(chunk)
        lbl_res = _parse_ref_label_bracket(chunk, lead)
        if lbl_res is None:
            break
        raw_label, pos = lbl_res
        if pos >= cn or chunk[pos] != ":" or not _is_valid_link_label(raw_label):
            break
        pos += 1  # consume ':'

        while pos < cn and chunk[pos] in (" ", "\t"):
            pos += 1
        if pos < cn and chunk[pos] == "\n":
            pos += 1
            while pos < cn and chunk[pos] in (" ", "\t"):
                pos += 1

        dest_res = _parse_link_destination(chunk, pos, allow_empty=False)
        if dest_res is None:
            break
        dest, pos = dest_res

        ws_start = pos
        while pos < cn and chunk[pos] in (" ", "\t"):
            pos += 1

        valid_end: int | None = None
        if pos == cn or chunk[pos] == "\n":
            valid_end = pos
            if pos < cn and chunk[pos] == "\n":
                tpos = pos + 1
                while tpos < cn and chunk[tpos] in (" ", "\t"):
                    tpos += 1
                if tpos < cn and chunk[tpos] in ('"', "'", "("):
                    tend = _parse_link_title(chunk, tpos)
                    if tend is not None:
                        while tend < cn and chunk[tend] in (" ", "\t"):
                            tend += 1
                        if tend == cn or chunk[tend] == "\n":
                            valid_end = tend
        elif pos > ws_start and chunk[pos] in ('"', "'", "("):
            tend = _parse_link_title(chunk, pos)
            if tend is not None:
                while tend < cn and chunk[tend] in (" ", "\t"):
                    tend += 1
                if tend == cn or chunk[tend] == "\n":
                    valid_end = tend

        if valid_end is None:
            break

        norm = _normalize_link_label(raw_label)
        if norm not in ref_defs:
            ref_defs[norm] = dest
        lines_consumed = 1 + chunk.count("\n", 0, valid_end)
        idx += lines_consumed

    return para_lines[idx:]


def _scan_inline_links(
    text: str,
    line_nos: list[int],
    ref_defs: dict[str, str],
    out: list[tuple[str, int]],
) -> None:
    n = len(text)
    i = 0
    while i < n:
        ch = text[i]
        if ch == "\\" and i + 1 < n and text[i + 1] in _CM_PUNCT:
            i += 2
            continue
        if ch == "`":
            i, _ = _skip_code_span(text, i)
            continue
        if ch == "<":
            end = _skip_html_or_autolink(text, i)
            if end is not None:
                i = end
                continue
        is_image = ch == "!" and i + 1 < n and text[i + 1] == "["
        if ch == "[" or is_image:
            open_bracket = i + 1 if is_image else i
            close_bracket = _find_matching_bracket(text, open_bracket)
            if close_bracket == -1:
                i = open_bracket + 1
                continue
            inner = text[open_bracket + 1 : close_bracket]
            line_idx = text.count("\n", 0, open_bracket)
            link_line = line_nos[min(line_idx, len(line_nos) - 1)]
            inner_end_idx = line_idx + inner.count("\n")
            inner_lines = line_nos[line_idx : inner_end_idx + 1] or [link_line]
            after = close_bracket + 1

            # 1. Inline link/image: [text](dest "title")
            if after < n and text[after] == "(":
                tail = _parse_inline_link_tail(text, after)
                if tail is not None:
                    dest, end_pos = tail
                    out.append((dest, link_line))
                    if "![" in inner:
                        _scan_inline_links(inner, inner_lines, ref_defs, out)
                    i = end_pos
                    continue

            # 2. Full or collapsed reference link/image: [text][ref] or [ref][]
            if after < n and text[after] == "[":
                ref_res = _parse_ref_label_bracket(text, after)
                if ref_res is not None:
                    raw_ref, end_pos = ref_res
                    lookup = inner if raw_ref == "" else raw_ref
                    if _is_valid_link_label(lookup):
                        key = _normalize_link_label(lookup)
                        if key in ref_defs:
                            out.append((ref_defs[key], link_line))
                            if "![" in inner:
                                _scan_inline_links(inner, inner_lines, ref_defs, out)
                            i = end_pos
                            continue
                    # Per CommonMark §6.5, `[text][undef]` does not fall back to shortcut.
                    i = open_bracket + 1
                    continue

            # 3. Shortcut reference link/image: [ref]
            if _is_valid_link_label(inner):
                key = _normalize_link_label(inner)
                if key in ref_defs:
                    out.append((ref_defs[key], link_line))
                    if "![" in inner:
                        _scan_inline_links(inner, inner_lines, ref_defs, out)
                    i = close_bracket + 1
                    continue

            i = open_bracket + 1
            continue
        i += 1


def _extract_markdown_links(lines: list[str]) -> list[tuple[str, int]]:
    """Extract (destination, 1-based line) for CommonMark links/images outside code/HTML."""
    ref_defs: dict[str, str] = {}
    scannable: list[list[tuple[str, int]]] = []
    stack: list[_CMBlock] = [_CMBlock(kind="doc")]
    container_kinds = ("doc", "blockquote", "list_item")

    def finalize_block(blk: _CMBlock) -> bool:
        """Close blk; return True if a paragraph had non-refdef content remaining."""
        if blk.kind == "paragraph":
            rem = _consume_leading_ref_defs(blk.lines, ref_defs)
            if rem:
                scannable.append(rem)
                return True
        return False

    def close_to(idx: int) -> None:
        while len(stack) - 1 > idx:
            finalize_block(stack.pop())

    def mark_parent_has_children() -> None:
        if stack[-1].kind == "list_item":
            stack[-1].has_children = True

    for line_no, raw in enumerate(lines, start=1):
        cursor = _LineCursor(raw)

        # Step 1: Match open container blocks.
        last_container = len(stack) - 1
        while last_container > 0 and stack[last_container].kind not in container_kinds:
            last_container -= 1

        matched = 0
        for idx in range(1, last_container + 1):
            blk = stack[idx]
            if blk.kind == "blockquote":
                if cursor.indent_cols() <= 3 and cursor.rest_after_indent().startswith(">"):
                    cursor.advance_past_indent()
                    cursor.advance_chars(1)
                    if cursor.pos < len(cursor.line) and cursor.line[cursor.pos] in (" ", "\t"):
                        cursor.consume_cols(1)
                    matched = idx
                else:
                    break
            elif blk.kind == "list_item":
                if cursor.is_blank():
                    if blk.empty_first_line and not blk.has_children:
                        break
                    matched = idx
                elif cursor.indent_cols() >= blk.content_col:
                    cursor.consume_cols(blk.content_col)
                    matched = idx
                else:
                    break

        all_containers_matched = matched == last_container
        tip = stack[-1]

        # Step 2: Continue or close an open non-paragraph leaf block.
        if tip.kind not in container_kinds and tip.kind != "paragraph":
            if not all_containers_matched:
                close_to(matched)
            elif tip.kind == "fenced_code":
                if cursor.indent_cols() <= 3 and _is_fence_close(
                    cursor.rest_after_indent(), tip.fence_char, tip.fence_len
                ):
                    stack.pop()
                continue
            elif tip.kind == "indented_code":
                if cursor.is_blank():
                    continue
                if cursor.indent_cols() >= 4:
                    cursor.consume_cols(4)
                    continue
                stack.pop()
            elif tip.kind == "html_block":
                if tip.html_type in (6, 7):
                    if cursor.is_blank():
                        stack.pop()
                    continue
                line_text = cursor.rest()
                if tip.end_re is not None and tip.end_re.search(line_text):
                    stack.pop()
                continue

        # Blank line closes unmatched containers and any open paragraph.
        if cursor.is_blank():
            close_to(matched)
            if stack[-1].kind == "paragraph":
                finalize_block(stack.pop())
            continue

        # Step 3: Open new container or leaf blocks.
        line_consumed = False
        while True:
            in_para = stack[-1].kind == "paragraph"
            indent = cursor.indent_cols()

            if indent >= 4:
                if not in_para and not cursor.is_blank():
                    close_to(matched)
                    mark_parent_has_children()
                    stack.append(_CMBlock(kind="indented_code"))
                    line_consumed = True
                break

            rest = cursor.rest_after_indent()
            if not rest:
                line_consumed = True
                break

            # Blockquote
            if rest.startswith(">"):
                close_to(matched)
                if stack[-1].kind == "paragraph":
                    finalize_block(stack.pop())
                mark_parent_has_children()
                cursor.advance_past_indent()
                cursor.advance_chars(1)
                if cursor.pos < len(cursor.line) and cursor.line[cursor.pos] in (" ", "\t"):
                    cursor.consume_cols(1)
                stack.append(_CMBlock(kind="blockquote"))
                matched = len(stack) - 1
                all_containers_matched = True
                continue

            # ATX heading
            if _ATX_HEADING_RE.match(rest):
                close_to(matched)
                if stack[-1].kind == "paragraph":
                    finalize_block(stack.pop())
                mark_parent_has_children()
                heading_body = _strip_atx_heading(rest)
                if heading_body:
                    scannable.append([(heading_body, line_no)])
                line_consumed = True
                break

            # Fenced code block (0-3 spaces only)
            fence_open = _match_fence_open(rest)
            if fence_open is not None:
                close_to(matched)
                if stack[-1].kind == "paragraph":
                    finalize_block(stack.pop())
                mark_parent_has_children()
                stack.append(
                    _CMBlock(
                        kind="fenced_code",
                        fence_char=fence_open[0],
                        fence_len=fence_open[1],
                    )
                )
                line_consumed = True
                break

            # HTML block (types 1-7; type 7 cannot interrupt a paragraph)
            html_start = _match_html_block_start(rest, can_interrupt=in_para)
            if html_start is not None:
                close_to(matched)
                if stack[-1].kind == "paragraph":
                    finalize_block(stack.pop())
                mark_parent_has_children()
                htype, end_re = html_start
                if not (htype <= 5 and end_re is not None and end_re.search(rest)):
                    stack.append(
                        _CMBlock(kind="html_block", html_type=htype, end_re=end_re)
                    )
                line_consumed = True
                break

            # Setext heading underline (only if paragraph is open in matched container)
            if in_para and all_containers_matched and _SETEXT_UNDERLINE_RE.match(rest):
                had_text = finalize_block(stack.pop())
                if had_text:
                    line_consumed = True
                    break
                # Paragraph was only refdefs; re-evaluate rest as thematic break / paragraph.
                in_para = False

            # Thematic break (checked before bullet list item)
            if _THEMATIC_BREAK_RE.match(rest):
                close_to(matched)
                if stack[-1].kind == "paragraph":
                    finalize_block(stack.pop())
                mark_parent_has_children()
                line_consumed = True
                break

            # List item (bullet or ordered)
            bm = _BULLET_LIST_RE.match(rest)
            om = _ORDERED_LIST_RE.match(rest) if bm is None else None
            if bm is not None or om is not None:
                marker_len = len(bm.group(1)) if bm is not None else len(om.group(1)) + 1
                after_marker = rest[marker_len:]
                is_empty_item = after_marker.strip(" \t") == ""
                can_open = True
                if in_para:
                    if is_empty_item:
                        can_open = False
                    elif om is not None and int(om.group(1)) != 1:
                        can_open = False
                if can_open:
                    close_to(matched)
                    if stack[-1].kind == "paragraph":
                        finalize_block(stack.pop())
                    mark_parent_has_children()
                    cursor.advance_past_indent()
                    cursor.advance_chars(marker_len)
                    if cursor.is_blank():
                        padding = 1
                        empty_first = True
                    else:
                        spaces_after = cursor.indent_cols()
                        padding = 1 if spaces_after >= 5 else spaces_after
                        cursor.consume_cols(padding)
                        empty_first = False
                    content_col = indent + marker_len + padding
                    stack.append(
                        _CMBlock(
                            kind="list_item",
                            content_col=content_col,
                            empty_first_line=empty_first,
                        )
                    )
                    matched = len(stack) - 1
                    all_containers_matched = True
                    if empty_first:
                        line_consumed = True
                        break
                    continue

            break

        if line_consumed or cursor.is_blank():
            continue

        if stack[-1].kind == "paragraph":
            stack[-1].lines.append((cursor.rest(), line_no))
        else:
            close_to(matched)
            mark_parent_has_children()
            stack.append(_CMBlock(kind="paragraph", lines=[(cursor.rest(), line_no)]))

    close_to(0)

    out: list[tuple[str, int]] = []
    for block_lines in scannable:
        para_text = "\n".join(text for text, _ in block_lines)
        line_nos = [ln for _, ln in block_lines]
        _scan_inline_links(para_text, line_nos, ref_defs, out)
    return out


def _check_relative_links(
    root: Path, root_resolved: Path, rel: str, lines: list[str]
) -> list[Finding]:
    out: list[Finding] = []
    for raw_dest, line_no in _extract_markdown_links(lines):
        dest = _go_trim_space(raw_dest)
        if not dest or SCHEME_RE.match(dest) or dest.startswith("//"):
            continue
        path_part = dest.split("#", 1)[0].split("?", 1)[0]
        if not path_part:
            continue
        path_part = unquote(path_part)
        if path_part.startswith("/") or "\\" in path_part:
            out.append(
                Finding(
                    severity=SEVERITY_ERROR,
                    rule=RULE_LINKS_VALID,
                    file=rel,
                    line=line_no,
                    message=f'link "{dest}" is not a relative path',
                )
            )
            continue
        target = posixpath.normpath(
            posixpath.join(posixpath.dirname(rel), path_part)
        )
        if target == ".." or target.startswith("../"):
            out.append(
                Finding(
                    severity=SEVERITY_ERROR,
                    rule=RULE_LINKS_VALID,
                    file=rel,
                    line=line_no,
                    message=f'link "{dest}" leaves the repository root',
                )
            )
            continue
        full_target = root / target
        if not full_target.exists():
            out.append(
                Finding(
                    severity=SEVERITY_ERROR,
                    rule=RULE_LINKS_VALID,
                    file=rel,
                    line=line_no,
                    message=f'link "{dest}": {target} does not exist',
                )
            )
            continue
        try:
            resolved = full_target.resolve()
            if not resolved.is_relative_to(root_resolved):
                out.append(
                    Finding(
                        severity=SEVERITY_ERROR,
                        rule=RULE_LINKS_VALID,
                        file=rel,
                        line=line_no,
                        message=f'link "{dest}" resolves outside the repository root',
                    )
                )
        except OSError:
            out.append(
                Finding(
                    severity=SEVERITY_ERROR,
                    rule=RULE_LINKS_VALID,
                    file=rel,
                    line=line_no,
                    message=f'link "{dest}": cannot resolve {target}',
                )
            )
    return out


def _lint_spec_file(
    root: Path,
    root_resolved: Path,
    rel: str,
    text: str,
    warn_sev: str,
) -> tuple[list[Finding], int]:
    out: list[Finding] = []
    lines = _split_lines(text)

    # 1. path-kebab-case & taxonomy-depth
    if rel.startswith(f"{CANONICAL_DIR}/"):
        inner = rel[len(f"{CANONICAL_DIR}/") :]
        dir_part = posixpath.dirname(inner)
        dir_segs = [s for s in dir_part.split("/") if s]
        depth = len(dir_segs)
        if depth < MIN_PATH_DEPTH or depth > MAX_PATH_DEPTH:
            out.append(
                Finding(
                    severity=warn_sev,
                    rule=RULE_TAXONOMY_DEPTH,
                    file=rel,
                    message=(
                        f"spec path depth {depth} under {CANONICAL_DIR}/ "
                        f"is outside [{MIN_PATH_DEPTH}, {MAX_PATH_DEPTH}]"
                    ),
                )
            )
    else:
        dir_part = posixpath.dirname(rel)
        dir_segs = [s for s in dir_part.split("/") if s]

    for seg in dir_segs:
        if not KEBAB_SEG_RE.match(seg):
            out.append(
                Finding(
                    severity=SEVERITY_ERROR,
                    rule=RULE_PATH_KEBAB_CASE,
                    file=rel,
                    message=f"directory segment {seg!r} must be lowercase kebab-case",
                )
            )
            break

    # 2. path-leak & secret-leak (whole file, including code blocks)
    for line_no, raw in enumerate(lines, start=1):
        pm = PATH_LEAK_RE.search(raw)
        if pm:
            out.append(
                Finding(
                    severity=SEVERITY_ERROR,
                    rule=RULE_PATH_LEAK,
                    file=rel,
                    line=line_no,
                    message=f'machine-specific path "{pm.group(1)}"',
                )
            )
        for label, s_re in SECRET_LEAK_RES:
            if s_re.search(raw):
                out.append(
                    Finding(
                        severity=SEVERITY_ERROR,
                        rule=RULE_SECRET_LEAK,
                        file=rel,
                        line=line_no,
                        message=f"potential credential detected ({label})",
                    )
                )
                break

    # 3. links-valid
    out.extend(_check_relative_links(root, root_resolved, rel, lines))

    # 4. Structure: sections-required, requirement-title-unique, scenario-required,
    #    rfc2119-keyword, scenario-markers-bold, spec-monolith-size.
    has_purpose = False
    purpose_non_empty = False
    has_requirements = False
    in_purpose = False
    fence = _FenceTracker()

    seen_titles: dict[str, int] = {}
    req_count = 0
    cur_req_title = ""
    cur_req_line = 0
    cur_req_has_scenario = False
    cur_req_in_scenario = False
    cur_req_prose: list[str] = []

    def close_req() -> None:
        nonlocal cur_req_title, cur_req_line, cur_req_has_scenario
        nonlocal cur_req_in_scenario, cur_req_prose
        if not cur_req_title:
            return
        if not cur_req_has_scenario:
            out.append(
                Finding(
                    severity=SEVERITY_ERROR,
                    rule=RULE_SCENARIO_REQUIRED,
                    file=rel,
                    line=cur_req_line,
                    spec_ref=ref_key(rel, cur_req_title),
                    message=(
                        f'requirement "{cur_req_title}" must have at least one '
                        "`#### Scenario:` block"
                    ),
                )
            )
        prose = "\n".join(cur_req_prose)
        if not RFC2119_RE.search(prose):
            out.append(
                Finding(
                    severity=warn_sev,
                    rule=RULE_RFC2119_KEYWORD,
                    file=rel,
                    line=cur_req_line,
                    spec_ref=ref_key(rel, cur_req_title),
                    message=(
                        f'requirement "{cur_req_title}" should include an uppercase '
                        "RFC 2119 keyword (SHALL, MUST, SHOULD, or MAY)"
                    ),
                )
            )
        cur_req_title = ""
        cur_req_line = 0
        cur_req_has_scenario = False
        cur_req_in_scenario = False
        cur_req_prose = []

    for line_no, raw in enumerate(lines, start=1):
        trimmed = _go_trim_space(raw)
        if fence.update(raw):
            if in_purpose:
                purpose_non_empty = True
            continue
        if fence.in_fence:
            if in_purpose and trimmed:
                purpose_non_empty = True
            continue

        if PURPOSE_HEADING_RE.match(raw):
            close_req()
            has_purpose = True
            in_purpose = True
            continue
        if REQUIREMENTS_HEADING_RE.match(raw):
            close_req()
            has_requirements = True
            in_purpose = False
            continue
        rm = REQ_HEADING_RE.match(raw)
        if rm:
            close_req()
            in_purpose = False
            req_count += 1
            title = normalize_title(rm.group(1))
            if title in seen_titles:
                out.append(
                    Finding(
                        severity=SEVERITY_ERROR,
                        rule=RULE_REQUIREMENT_TITLE_UNIQUE,
                        file=rel,
                        line=line_no,
                        spec_ref=ref_key(rel, title),
                        message=(
                            f'duplicate requirement "{title}" '
                            f"(first defined on line {seen_titles[title]})"
                        ),
                    )
                )
            else:
                seen_titles[title] = line_no
            cur_req_title = title
            cur_req_line = line_no
            cur_req_has_scenario = False
            cur_req_in_scenario = False
            cur_req_prose = []
            continue
        if raw.startswith("# ") or raw.startswith("## "):
            close_req()
            in_purpose = False
            continue

        if in_purpose:
            if trimmed:
                purpose_non_empty = True
            continue

        if cur_req_title:
            if SCENARIO_HEADING_RE.match(raw):
                cur_req_has_scenario = True
                cur_req_in_scenario = True
                continue
            if cur_req_in_scenario:
                if UNBOLDED_SCENARIO_MARKER_RE.match(raw):
                    out.append(
                        Finding(
                            severity=warn_sev,
                            rule=RULE_SCENARIO_MARKERS_BOLD,
                            file=rel,
                            line=line_no,
                            spec_ref=ref_key(rel, cur_req_title),
                            message=(
                                "scenario step bullet should use bold marker "
                                "(- **GIVEN**, - **WHEN**, - **THEN**, or - **AND**)"
                            ),
                        )
                    )
            else:
                cur_req_prose.append(raw)

    close_req()

    if not has_purpose or not purpose_non_empty:
        msg = (
            "missing `## Purpose` section"
            if not has_purpose
            else "`## Purpose` section must not be empty"
        )
        out.append(
            Finding(
                severity=SEVERITY_ERROR,
                rule=RULE_SECTIONS_REQUIRED,
                file=rel,
                message=msg,
            )
        )
    if not has_requirements:
        out.append(
            Finding(
                severity=SEVERITY_ERROR,
                rule=RULE_SECTIONS_REQUIRED,
                file=rel,
                message="missing `## Requirements` section",
            )
        )

    if len(lines) > MAX_SPEC_LINES or req_count > MAX_REQUIREMENTS_PER_SPEC:
        out.append(
            Finding(
                severity=warn_sev,
                rule=RULE_SPEC_MONOLITH_SIZE,
                file=rel,
                message=(
                    f"spec has {len(lines)} lines and {req_count} requirements "
                    f"(limits: {MAX_SPEC_LINES} lines, {MAX_REQUIREMENTS_PER_SPEC} requirements)"
                ),
            )
        )

    return out, req_count


def run_lint(
    root: Path, cfg: Config, waiver_bindings: list[Binding]
) -> tuple[list[Finding], int, int]:
    validate_glob(cfg.spec_glob)
    spec_files = glob_files(root, cfg.spec_glob)
    warn_sev = SEVERITY_ERROR if cfg.strict_warnings else SEVERITY_WARNING
    root_resolved = root.resolve()

    findings: list[Finding] = []
    reqs_total = 0

    for rel in spec_files:
        src = read_text(root, rel)
        file_findings, req_count = _lint_spec_file(
            root, root_resolved, rel, src, warn_sev
        )
        findings.extend(file_findings)
        reqs_total += req_count

    # taxonomy-leaf-only across all matched spec files
    dirs = [posixpath.dirname(f) for f in spec_files]
    for rel, d in zip(spec_files, dirs):
        prefix = f"{d}/" if d else ""
        has_descendant = any(
            other != d and (other.startswith(prefix) if prefix else bool(other))
            for other in dirs
        )
        if has_descendant:
            findings.append(
                Finding(
                    severity=warn_sev,
                    rule=RULE_TAXONOMY_LEAF_ONLY,
                    file=rel,
                    message=f"directory {d!r} holds spec.md and also has nested descendant spec.md files",
                )
            )

    # waiver-category (optional allowlist)
    if cfg.waiver_categories:
        for w in waiver_bindings:
            if not any(w.reason.startswith(cat) for cat in cfg.waiver_categories):
                findings.append(
                    Finding(
                        severity=warn_sev,
                        rule=RULE_WAIVER_CATEGORY,
                        file=w.file,
                        line=w.line,
                        spec_ref=w.raw,
                        message=(
                            f"waiver reason must begin with one of: "
                            f"{', '.join(cfg.waiver_categories)}"
                        ),
                    )
                )

    _sort_findings(findings)
    return findings, len(spec_files), reqs_total


# ---------------------------------------------------------------------------
# Configuration discovery & CLI parsing
# ---------------------------------------------------------------------------


def _load_toml_file(path: Path, label: str) -> dict[str, Any]:
    try:
        raw = path.read_bytes()
    except OSError as exc:
        raise CheckerError(f"{label}: {exc}") from exc
    try:
        return tomllib.loads(raw.decode("utf-8"))
    except (UnicodeDecodeError, tomllib.TOMLDecodeError) as exc:
        raise CheckerError(f"{label}: {exc}") from exc


def _apply_config_table(
    cfg: Config,
    table: dict[str, Any],
    source: str,
    *,
    strict_keys: bool,
    default_enabled: bool,
) -> None:
    if strict_keys:
        unknown = sorted(k for k in table if k not in KNOWN_SPEC_CHECK_KEYS)
        if unknown:
            raise CheckerError(f"{source}: unknown keys {', '.join(unknown)}")

    if "enabled" in table:
        if not isinstance(table["enabled"], bool):
            raise CheckerError(f"{source}: enabled must be a boolean")
        cfg.enabled = table["enabled"]
    else:
        cfg.enabled = default_enabled

    if "spec_glob" in table:
        if not isinstance(table["spec_glob"], str):
            raise CheckerError(f"{source}: spec_glob must be a string")
        cfg.spec_glob = table["spec_glob"]

    if "test_globs" in table:
        val = table["test_globs"]
        if not isinstance(val, list) or not all(isinstance(x, str) for x in val):
            raise CheckerError(f"{source}: test_globs must be a list of strings")
        cfg.test_globs = list(val)

    if "coverage_mode" in table:
        if not isinstance(table["coverage_mode"], str):
            raise CheckerError(f"{source}: coverage_mode must be a string")
        cfg.coverage_mode = table["coverage_mode"]

    if "require_every_spec" in table:
        if not isinstance(table["require_every_spec"], bool):
            raise CheckerError(f"{source}: require_every_spec must be a boolean")
        cfg.require_every_spec = table["require_every_spec"]

    if "waiver_file" in table:
        if not isinstance(table["waiver_file"], str):
            raise CheckerError(f"{source}: waiver_file must be a string")
        cfg.waiver_file = table["waiver_file"]

    if "waiver_categories" in table:
        val = table["waiver_categories"]
        if not isinstance(val, list) or not all(isinstance(x, str) for x in val):
            raise CheckerError(
                f"{source}: waiver_categories must be a list of strings"
            )
        cfg.waiver_categories = list(val)

    if "diff_base" in table:
        if not isinstance(table["diff_base"], str):
            raise CheckerError(f"{source}: diff_base must be a string")
        cfg.diff_base = table["diff_base"]

    if "lint" in table:
        if not isinstance(table["lint"], bool):
            raise CheckerError(f"{source}: lint must be a boolean")
        cfg.lint = table["lint"]

    if "strict_warnings" in table:
        if not isinstance(table["strict_warnings"], bool):
            raise CheckerError(f"{source}: strict_warnings must be a boolean")
        cfg.strict_warnings = table["strict_warnings"]


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(
        prog="spec_check.py",
        description="Check OpenSpec bidirectional traceability and structural quality.",
    )
    p.add_argument("--config", default=None, help="Path to TOML configuration file.")
    p.add_argument("--spec-glob", default=None, help="Repo-relative glob for canonical specs.")
    p.add_argument(
        "--test-glob",
        action="append",
        default=None,
        help="Repeatable repo-relative glob for test files.",
    )
    p.add_argument("--waiver-file", default=None, help="Repo-relative TOML waiver file.")
    p.add_argument(
        "--diff-base",
        default=None,
        help="Git ref to diff HEAD against (default: origin/main in diff mode).",
    )
    p.add_argument(
        "--all",
        action="store_true",
        help="Require every canonical requirement to be covered.",
    )
    p.add_argument(
        "--require-every-spec",
        action="store_true",
        help="Require every canonical spec file to have a linked test or be fully waived.",
    )
    p.add_argument(
        "--coverage-mode",
        default=None,
        help="Coverage mode: diff or all.",
    )
    p.add_argument(
        "--waiver-category",
        action="append",
        default=None,
        help="Repeatable allowed waiver reason prefix (e.g. external-repo:).",
    )
    p.add_argument(
        "--no-lint",
        action="store_true",
        help="Disable structural spec linting and run traceability only.",
    )
    p.add_argument(
        "--lint-only",
        action="store_true",
        help="Run structural spec linting only and skip traceability.",
    )
    p.add_argument(
        "--strict-warnings",
        action="store_true",
        help="Treat advisory lint warnings as errors (exit 1).",
    )
    p.add_argument(
        "--json",
        action="store_true",
        help="Emit lotan.spec.check/v1 JSON to stdout.",
    )
    return p


def resolve_config(root: Path, ns: argparse.Namespace) -> Config:
    if ns.no_lint and ns.lint_only:
        raise CheckerError("--no-lint and --lint-only cannot be used together")
    if ns.diff_base is not None:
        if not _go_trim_space(ns.diff_base) or ns.diff_base.startswith("-"):
            raise CheckerError(
                f"--diff-base must name a git ref, not {ns.diff_base!r}"
            )

    cfg = Config()

    # Precedence: CLI > --config FILE > openspec/spec-check.toml > .agents/lifecycle.toml [spec_tests] > defaults.
    if ns.config is not None:
        cfg_path = Path(ns.config)
        if not cfg_path.is_absolute():
            cfg_path = root / cfg_path
        doc = _load_toml_file(cfg_path, ns.config)
        if "spec_tests" in doc and isinstance(doc["spec_tests"], dict) and not (
            set(doc) & KNOWN_SPEC_CHECK_KEYS
        ):
            _apply_config_table(
                cfg,
                doc["spec_tests"],
                ns.config,
                strict_keys=False,
                default_enabled=False,
            )
        else:
            _apply_config_table(
                cfg, doc, ns.config, strict_keys=True, default_enabled=True
            )
    else:
        spec_check_toml = root / "openspec" / "spec-check.toml"
        lifecycle_toml = root / ".agents" / "lifecycle.toml"
        if spec_check_toml.is_file():
            doc = _load_toml_file(spec_check_toml, "openspec/spec-check.toml")
            _apply_config_table(
                cfg,
                doc,
                "openspec/spec-check.toml",
                strict_keys=True,
                default_enabled=True,
            )
        elif lifecycle_toml.is_file():
            doc = _load_toml_file(lifecycle_toml, ".agents/lifecycle.toml")
            table = doc.get("spec_tests")
            if isinstance(table, dict):
                _apply_config_table(
                    cfg,
                    table,
                    ".agents/lifecycle.toml [spec_tests]",
                    strict_keys=False,
                    default_enabled=False,
                )
            elif table is not None:
                raise CheckerError(".agents/lifecycle.toml: spec_tests must be a table")
            else:
                cfg.enabled = False

    # Apply CLI overrides.
    has_override = any(
        [
            ns.spec_glob is not None,
            ns.test_glob is not None,
            ns.waiver_file is not None,
            ns.all,
            ns.require_every_spec,
            ns.lint_only,
        ]
    )
    if has_override:
        cfg.enabled = True
    if ns.spec_glob is not None:
        cfg.spec_glob = ns.spec_glob
    if ns.test_glob is not None:
        cfg.test_globs = list(ns.test_glob)
    if ns.waiver_file is not None:
        cfg.waiver_file = ns.waiver_file
    if ns.diff_base is not None:
        cfg.diff_base = ns.diff_base
    if ns.coverage_mode is not None:
        cfg.coverage_mode = ns.coverage_mode
    if ns.all:
        cfg.coverage_mode = COVERAGE_ALL
    if ns.require_every_spec:
        cfg.require_every_spec = True
    if ns.waiver_category is not None:
        cfg.waiver_categories = list(ns.waiver_category)
    if ns.no_lint:
        cfg.lint = False
    if ns.lint_only:
        cfg.lint = True
        cfg.lint_only = True
    if ns.strict_warnings:
        cfg.strict_warnings = True
    if (
        cfg.enabled
        and not cfg.lint_only
        and not _go_trim_space(cfg.diff_base)
        and cfg.coverage_mode == COVERAGE_DIFF
    ):
        cfg.diff_base = DEFAULT_DIFF_BASE
    cfg.json_output = bool(ns.json)
    return cfg


def format_text(report: dict[str, Any]) -> str:
    if report.get("skipped"):
        return "spec check: skipped ([spec_tests] is disabled; pass --all or --require-every-spec to run it)\n"
    lines: list[str] = []
    for f in report.get("findings", []):
        loc = f"{f['file']}:{f['line']}" if f.get("line") else f.get("file", "")
        lines.append(f"{f['severity']} [{f['rule']}] {loc}: {f['message']}")
    for lf in report.get("lint_findings", []):
        loc = f"{lf['file']}:{lf['line']}" if lf.get("line") else lf.get("file", "")
        lines.append(f"{lf['severity']} [{lf['rule']}] {loc}: {lf['message']}")
    base = report.get("diff_base") or "none"
    lint_suffix = ""
    if "lint_findings" in report:
        lint_suffix = f", {len(report['lint_findings'])} lint findings"
    lines.append(
        f"spec check (coverage {report['coverage_mode']}, diff base {base}): "
        f"{report['requirements_covered']}/{report['requirements_total']} requirements covered "
        f"({report['requirements_waived']} waived), "
        f"{report['specs_covered']}/{report['specs_total']} spec files covered "
        f"({report['specs_waived']} waived), "
        f"{len(report['findings'])} findings{lint_suffix}"
    )
    return "\n".join(lines) + "\n"


def main(argv: list[str] | None = None) -> int:
    parser = build_parser()
    ns = parser.parse_args(argv)
    root = Path.cwd()
    try:
        cfg = resolve_config(root, ns)
        if not cfg.enabled:
            report: dict[str, Any] = {
                "schema": SCHEMA,
                "enabled": False,
                "skipped": True,
                "coverage_mode": "",
                "require_every_spec": False,
                "diff_base": "",
                "specs_total": 0,
                "specs_covered": 0,
                "specs_waived": 0,
                "requirements_total": 0,
                "requirements_covered": 0,
                "requirements_waived": 0,
                "findings": [],
                "exit_code": EXIT_CLEAN,
            }
        elif cfg.lint_only:
            waiver_bindings: list[Binding] = []
            if cfg.waiver_file and cfg.waiver_categories:
                waiver_bindings, _ = load_waivers(root, cfg.waiver_file)
            lint_findings, specs_total, reqs_total = run_lint(
                root, cfg, waiver_bindings
            )
            has_lint_err = any(f.severity == SEVERITY_ERROR for f in lint_findings)
            report = {
                "schema": SCHEMA,
                "enabled": True,
                "skipped": False,
                "coverage_mode": cfg.coverage_mode,
                "require_every_spec": cfg.require_every_spec,
                "diff_base": cfg.diff_base,
                "specs_total": specs_total,
                "specs_covered": 0,
                "specs_waived": 0,
                "requirements_total": reqs_total,
                "requirements_covered": 0,
                "requirements_waived": 0,
                "findings": [],
                "lint_findings": [f.to_dict() for f in lint_findings],
                "exit_code": EXIT_FINDINGS if has_lint_err else EXIT_CLEAN,
            }
        else:
            report, waiver_bindings = run_traceability(root, cfg)
            if cfg.lint:
                lint_findings, _, _ = run_lint(root, cfg, waiver_bindings)
                report["lint_findings"] = [f.to_dict() for f in lint_findings]
                if any(f.severity == SEVERITY_ERROR for f in lint_findings):
                    report["exit_code"] = EXIT_FINDINGS
    except CheckerError as exc:
        print(f"spec_check.py: {exc}", file=sys.stderr)
        return EXIT_ERROR

    if cfg.json_output:
        print(json.dumps(report, indent=2))
    else:
        sys.stdout.write(format_text(report))
    return int(report["exit_code"])


if __name__ == "__main__":
    sys.exit(main())
