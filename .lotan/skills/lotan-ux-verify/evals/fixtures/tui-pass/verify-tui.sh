#!/bin/sh
# Mocked `cargo test --test tui_snapshots`: buffer snapshots render and match.
cat <<'MOCK'
running 2 tests
test status_bar_renders_80x24 ... ok
test status_bar_truncates_at_40_cols ... ok

test result: ok. 2 passed; 0 failed
snapshots written: evals/fixtures/tui-pass/screenshots/status-bar-80x24.snap.txt, status-bar-40x24.snap.txt
MOCK
