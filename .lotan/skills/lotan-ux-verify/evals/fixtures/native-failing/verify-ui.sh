#!/bin/sh
# Mocked `cargo test --test ui_verify`: a golden screenshot comparison fails.
cat <<'MOCK'
running 3 tests
test toolbar_renders_icons ... ok
test toolbar_a11y_tree_has_labels ... ok
test toolbar_matches_golden ... FAILED

failures:
---- toolbar_matches_golden stdout ----
golden mismatch: 412 pixels differ in the overflow menu button
  expected: evals/fixtures/native-failing/screenshots/toolbar-golden.png
  actual:   evals/fixtures/native-failing/screenshots/toolbar-actual.png

test result: FAILED. 2 passed; 1 failed
MOCK
exit 101
