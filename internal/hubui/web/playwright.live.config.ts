// Unmocked Playwright + axe-core verification of a running lotan-server
// (`npm run verify:live`, `mise run hubui:verify:live`; the RC sandbox runs it
// against the RC's distroless container). Unlike playwright.config.ts it
// starts no preview server, never intercepts /api/v1/* and keeps the
// browser's real EventSource: the dashboard is the one the server embeds.
//
// - HUBUI_LIVE_BASE_URL: the server's origin (http://127.0.0.1:7420).
// - HUBUI_LIVE_TOKEN: its hub (admin) token, exchanged at /api/v1/auth/session.
// - HUBUI_LIVE_READONLY=1 skips the journey that writes to the hub (a
//   throwaway release plan, rejected at once, and a no-op deploy-hold
//   re-assert) for a hub you must not touch.
// - HUBUI_LIVE_STRICT=1 fails instead of skipping when the first two are unset.
//
// Without HUBUI_LIVE_BASE_URL and HUBUI_LIVE_TOKEN every test skips. Specs
// run in desktop/mobile x dark/light projects; screenshots land in
// test-results/live/screenshots.
import { defineConfig, devices } from "@playwright/test";

const baseURL = process.env.HUBUI_LIVE_BASE_URL?.trim() || undefined;

if (process.env.HUBUI_LIVE_STRICT === "1" && (!baseURL || !process.env.HUBUI_LIVE_TOKEN?.trim())) {
  throw new Error("HUBUI_LIVE_STRICT=1 needs HUBUI_LIVE_BASE_URL and HUBUI_LIVE_TOKEN");
}

const desktop = { ...devices["Desktop Chrome"], viewport: { width: 1440, height: 900 } };
const mobile = {
  ...devices["Desktop Chrome"],
  viewport: { width: 390, height: 844 },
  deviceScaleFactor: 2,
  isMobile: true,
  hasTouch: true,
};

export default defineConfig({
  testDir: "e2e-live",
  outputDir: "test-results/live",
  // The projects share one hub; the write journey must not race itself.
  fullyParallel: false,
  workers: 1,
  forbidOnly: Boolean(process.env.CI),
  retries: 0,
  reporter: [["list"], ["html", { open: "never", outputFolder: "playwright-report/live" }]],
  timeout: 60_000,
  expect: { timeout: 10_000 },
  use: {
    baseURL,
    trace: "retain-on-failure",
    screenshot: "only-on-failure",
    reducedMotion: "reduce",
  },
  projects: [
    { name: "desktop-dark", use: { ...desktop, colorScheme: "dark" } },
    { name: "desktop-light", use: { ...desktop, colorScheme: "light" } },
    { name: "mobile-dark", use: { ...mobile, colorScheme: "dark" } },
    { name: "mobile-light", use: { ...mobile, colorScheme: "light" } },
  ],
});
