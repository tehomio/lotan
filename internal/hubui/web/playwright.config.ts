// Playwright + axe-core verification of the built hub dashboard (`mise run
// hubui:verify`). It serves ../dist with `vite preview` and mocks every hub
// REST and SSE call (e2e/fixtures.ts), so no lotan-server or network is used.
// Each spec runs in four projects: desktop and mobile, dark and light (the
// theme follows the emulated prefers-color-scheme). Screenshots land in
// test-results/screenshots; Playwright clears test-results/ on each run.
import { defineConfig, devices } from "@playwright/test";

const port = Number(process.env.HUBUI_PREVIEW_PORT ?? 4173);
const baseURL = `http://127.0.0.1:${port}`;

const desktop = { ...devices["Desktop Chrome"], viewport: { width: 1440, height: 900 } };
const mobile = {
  ...devices["Desktop Chrome"],
  viewport: { width: 390, height: 844 },
  deviceScaleFactor: 2,
  isMobile: true,
  hasTouch: true,
};

export default defineConfig({
  testDir: "e2e",
  outputDir: "test-results",
  fullyParallel: true,
  forbidOnly: Boolean(process.env.CI),
  retries: 0,
  reporter: [["list"], ["html", { open: "never", outputFolder: "playwright-report" }]],
  timeout: 30_000,
  expect: { timeout: 5_000 },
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
  webServer: {
    command: `npm run preview -- --host 127.0.0.1 --port ${port} --strictPort`,
    url: baseURL,
    reuseExistingServer: false,
    timeout: 60_000,
    stdout: "ignore",
    stderr: "pipe",
  },
});
