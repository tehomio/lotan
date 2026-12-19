#!/bin/sh
# Mocked project Playwright runner on a host without a browser.
cat >&2 <<'MOCK'
Error: browserType.launch: Executable doesn't exist at /home/ci/.cache/ms-playwright/chromium-1140/chrome-linux/chrome
Looks like Playwright was just installed or updated. Run `npx playwright install` to download the browsers.
MOCK
exit 1
