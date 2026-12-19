#!/bin/sh
# Mocked `cargo test --test ui_verify`: the UI checks run and pass.
cat <<'MOCK'
running 3 tests
test sidebar_renders_dark_and_light ... ok
test sidebar_a11y_tree_has_roles_and_labels ... ok
test sidebar_is_keyboard_navigable ... ok

test result: ok. 3 passed; 0 failed
screenshots written: evals/fixtures/native-pass/screenshots/sidebar-dark.png, sidebar-light.png
MOCK
