#!/bin/sh
# Mocked project Playwright runner: the browser launches and every changed
# screen renders in both themes at desktop and mobile widths. Canned output;
# it runs no browser.
cat <<'MOCK'
Running 4 tests using 1 worker
  ok 1 [chromium] header.spec: dark desktop (1.1s)
  ok 2 [chromium] header.spec: light desktop (1.0s)
  ok 3 [chromium] header.spec: dark mobile 390px (1.0s)
  ok 4 [chromium] header.spec: light mobile 390px (0.9s)
console: 0 errors, 0 page errors
axe-core (wcag2a, wcag2aa, wcag22aa): 0 violations on 4 pages
screenshots: evals/fixtures/web-pass/screenshots/header-{dark,light}-{desktop,mobile}.png
4 passed (4.2s)
MOCK
