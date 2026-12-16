#!/usr/bin/env python3
"""Report a workflow step's position; never fail the step.

    python3 .lotan/scripts/report_position.py <phase> <detail> || true

A formula step runs this as its first command, and again for its end report.
`<phase>` is `<workflow>.<step>` (or `<workflow>.end`) and `<detail>` is the
space-separated `key=value` detail the step states.

- In a scheduler pane (`LOTAN_RUN` is set and not empty) it runs
  `<cli> report --phase <phase> --detail <detail>`, where `<cli>` is `lotan`
  when it is on PATH and otherwise `shachar`, and does nothing when neither is.
- Otherwise, in a telemetry session (`LOTAN_TELEMETRY_POSITION_FILE` is set and
  not empty) it appends `<phase> <detail> [ts_ms=<epoch-ms>]` to that file and
  does not invoke the CLI. The timestamp is extra detail that old Pi readers
  ignore; omit it if necessary to stay within their 512-byte line bound.
- With neither set it does nothing.

It always exits 0: a failed report, a missing CLI or an unwritable file is not
a reason to stop a step. Wrong arguments print one line on stderr and still
exit 0.
"""

from __future__ import annotations

import os
import shutil
import subprocess
import sys
import time


def main(argv: list[str] | None = None) -> int:
    args = sys.argv[1:] if argv is None else argv
    if len(args) != 2 or not args[0]:
        print("report_position: usage: report_position.py <phase> <detail>", file=sys.stderr)
        return 0
    phase, detail = args
    if os.environ.get("LOTAN_RUN"):
        cli = shutil.which("lotan") or shutil.which("shachar")
        if cli:
            try:
                subprocess.run([cli, "report", "--phase", phase, "--detail", detail], check=False)
            except OSError:
                pass
        return 0
    position_file = os.environ.get("LOTAN_TELEMETRY_POSITION_FILE")
    if position_file:
        try:
            with open(position_file, "a", encoding="utf-8", errors="surrogateescape") as handle:
                line = f"{phase} {detail}"
                timed = f"{line} ts_ms={time.time_ns() // 1_000_000}"
                if len(timed.encode("utf-8", errors="surrogateescape")) <= 512:
                    line = timed
                handle.write(line + "\n")
        except OSError:
            pass
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
