// The read-only Velocity tab of a hub repository: SLO KPIs, execution and
// queue-wait trends with change-point markers and their table fallback,
// confirmed regressions and top flakes, plus the 501 (no DevOps store), empty
// and error states. Screen data lives here; builders come from ./fixtures.
// Runs in desktop/mobile x dark/light projects (playwright.config.ts).
import { before, client, devopsSeries, devopsSummary, expect, expectAccessible, repoState, snap, test, type HubMock } from "./fixtures";
import type { Locator, Page, TestInfo } from "@playwright/test";
import path from "node:path";
import type { DevOpsPoint, DevOpsRegression, DevOpsSeriesKind, DevOpsWindow } from "../src/types";

const HUB_REPO = "tehomio/atlas";
const DEVOPS_PATH = `/api/v1/repos/${encodeURIComponent(HUB_REPO)}/devops`;

async function snapElement(locator: Locator, testInfo: TestInfo, name: string) {
  const dir = path.join(path.dirname(testInfo.config.configFile ?? "."), "test-results", "screenshots");
  await locator.screenshot({ path: path.join(dir, `${testInfo.project.name}-${name}.png`), animations: "disabled", caret: "hide" });
}

async function expectNoHorizontalScroll(page: Page) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow, "page does not scroll horizontally").toBeLessThanOrEqual(0);
}

/** A worker loop for the hub-managed repository HUB_REPO. */
function workerLoop(hub: HubMock) {
  hub.clients = [
    client({
      clientId: "w01",
      repoName: HUB_REPO,
      repoKey: HUB_REPO,
      repoRoot: "/work/atlas",
      host: "mac-studio",
      mode: "worker",
      hubRepoId: HUB_REPO,
    }),
  ];
  hub.states = { w01: repoState() };
}

/** n runs, one every 4 hours up to NOW; values from value(i), commits a deterministic hex per run. */
function points(n: number, value: (i: number) => number): DevOpsPoint[] {
  return Array.from({ length: n }, (_, i) => ({
    at: before((n - 1 - i) * 4 * 3600 + 600),
    runId: `run-${1000 + i}`,
    headSha: (0x1a2b3c0 + i * 7919).toString(16).padStart(7, "0") + "deadbeef",
    value: value(i),
  }));
}

/** Execution time: about 6 minutes, stepping up about 40% from run 22 on. */
const LATENCY = points(36, (i) => (i < 22 ? 360_000 : 505_000) + ((i * 37) % 11) * 4_000);
/** Queue wait: under a minute with jitter. */
const QUEUE = points(36, (i) => 24_000 + ((i * 7) % 13) * 2_500);

const regression: DevOpsRegression = {
  regressionId: "reg-1",
  fingerprint: "ci_latency|ci.yml",
  kind: "ci_latency",
  subject: "ci.yml",
  status: "open",
  severity: "critical",
  firstBadSha: LATENCY[22].headSha,
  lastGoodSha: LATENCY[21].headSha,
  firstBadRunId: LATENCY[22].runId,
  beforeValue: 380_000,
  afterValue: 525_000,
  deltaPct: 38.2,
  pValue: 0.0004,
  wastedMinutes: 34,
  beadId: "atlas-7k2",
  detectedAt: before(9 * 3600),
  lastSeenAt: before(600),
  resolvedAt: null,
};

const cacheRegression: DevOpsRegression = {
  ...regression,
  regressionId: "reg-2",
  fingerprint: "cache_hit|",
  kind: "cache_hit",
  subject: "",
  severity: "warn",
  beforeValue: 0.91,
  afterValue: 0.62,
  deltaPct: -31.9,
  wastedMinutes: 0,
  beadId: "",
  detectedAt: before(30 * 3600),
};

/** A busy repository; records each devops request as "path?window&kind". */
function busyRepo(hub: HubMock): string[] {
  const sent: string[] = [];
  const win = (s: URLSearchParams) => (s.get("window") ?? "7d") as DevOpsWindow;
  hub
    .on("GET", `${DEVOPS_PATH}/summary`, (req) => {
      sent.push(`summary?${win(req.search)}`);
      return {
        json: devopsSummary(HUB_REPO, win(req.search), {
          hasData: true,
          runs: 36,
          wall: { p50Ms: 410_000, p90Ms: 548_000 },
          run: { p50Ms: 384_000, p90Ms: 521_000 },
          queue: { p50Ms: 38_000, p90Ms: 53_000 },
          cacheHitRatio: 0.64,
          rerunRate: 0.083,
          flakeRate: 0.004,
          flakeWasteMinutes: 47.5,
          testExecutions: 14_400,
          flakyExecutions: 58,
          openRegressions: 2,
          topFlakes: [
            { suite: "go-test", package: "internal/hubserver", name: "TestEventsResyncAfterDrop", executions: 36, flakyExecutions: 9, flakeRate: 0.25, wastedMinutes: 31.2 },
            { suite: "go-test", package: "internal/scheduler", name: "TestLeaseExpiryRequeuesWorkUnderLoadWithSlowHarness", executions: 36, flakyExecutions: 4, flakeRate: 0.111, wastedMinutes: 12.1 },
            { suite: "vitest", package: "", name: "Velocity tab re-fetches on a devops event", executions: 36, flakyExecutions: 1, flakeRate: 0.028, wastedMinutes: 4.2 },
          ],
          slos: [
            { indicator: "ci_wall", subject: "", samples: 36, insufficient: false, p50Ms: 384_000, p90Ms: 521_000, cacheHitRatio: 0, complianceRatio: 0.833, targetCompliance: 0.9, errorBudgetRemaining: 0, breached: true, reasons: ["p90", "compliance"] },
            { indicator: "ci_queue", subject: "", samples: 36, insufficient: false, p50Ms: 38_000, p90Ms: 53_000, cacheHitRatio: 0, complianceRatio: 0.972, targetCompliance: 0.9, errorBudgetRemaining: 0.72, breached: false, reasons: [] },
          ],
        }),
      };
    })
    .on("GET", `${DEVOPS_PATH}/series`, (req) => {
      const kind = (req.search.get("kind") ?? "ci_latency") as DevOpsSeriesKind;
      sent.push(`series?${win(req.search)}&${kind}`);
      if (kind === "ci_queue") return { json: devopsSeries(HUB_REPO, kind, win(req.search), { points: QUEUE }) };
      return {
        json: devopsSeries(HUB_REPO, kind, win(req.search), {
          points: LATENCY,
          changePoints: [
            {
              index: 22,
              regression: true,
              firstBadSha: LATENCY[22].headSha,
              lastGoodSha: LATENCY[21].headSha,
              firstBadRunId: LATENCY[22].runId,
              firstBadAt: LATENCY[22].at,
              beforeMean: 380_000,
              afterMean: 525_000,
              deltaPct: 38.2,
              pValue: 0.0004,
              severity: "critical",
              fingerprint: "ci_latency|",
            },
          ],
        }),
      };
    })
    .on("GET", `${DEVOPS_PATH}/regressions`, (req) => {
      sent.push(`regressions?${req.search.get("status")}`);
      return { json: { hubRepoId: HUB_REPO, hasData: true, regressions: [regression, cacheRegression] } };
    });
  return sent;
}

test.describe("velocity", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Read-only Velocity tab on Hub Web UI RepoPage
  test("shows SLO KPIs, trends with change points, regressions and flakes, read-only", async ({ page, hub }, testInfo) => {
    workerLoop(hub);
    const sent = busyRepo(hub);
    await page.goto("/repos/w01/velocity");

    const tab = page.getByRole("navigation", { name: "Repository sections" }).getByRole("link", { name: "Velocity" });
    await expect(tab).toHaveAttribute("aria-current", "page");
    const kpis = page.getByRole("region", { name: "Velocity indicators" });
    await expect(kpis).toContainText("83.3%");
    await expect(kpis).toContainText("1 of 2 met · 1 breached");
    await expect(kpis).toContainText("8m 41s");
    const chart = page.getByRole("img", { name: "CI execution time" });
    await expect(chart).toBeVisible();
    await expect(page.getByRole("list", { name: "CI execution time change points" })).toContainText("Slower by 38.2%");
    await expect(page.getByRole("img", { name: "Queue wait" })).toBeVisible();
    const regressions = page.getByRole("table", { name: "Confirmed regressions, newest first" });
    await expect(regressions.getByRole("row")).toHaveCount(3);
    await expect(regressions).toContainText("atlas-7k2");
    await expect(regressions).toContainText("91.0% → 62.0%");
    await expect(page.getByRole("table", { name: "Top flaky tests by wasted time" })).toContainText("TestEventsResyncAfterDrop");
    expect(sent.sort()).toEqual(["regressions?open", "series?7d&ci_latency", "series?7d&ci_queue", "summary?7d"]);

    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "velocity");
    await snap(page, testInfo, "velocity");
    await snapElement(page.getByRole("figure").first(), testInfo, "velocity-chart");

    // The tabular fallback replaces both charts with keyboard-scrollable tables.
    await page.getByRole("button", { name: "Table view" }).click();
    await expect(page.getByRole("button", { name: "Table view" })).toHaveAttribute("aria-pressed", "true");
    const table = page.getByRole("region", { name: "CI execution time by run" });
    await expect(table.getByRole("row")).toHaveCount(LATENCY.length + 1);
    await expect(table.getByRole("row").filter({ hasText: "Regression +38.2%" })).toHaveCount(1);
    await expect(chart).toHaveCount(0);
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "velocity-table");
    // The click scrolled the page; a full-page capture of a scrolled page draws
    // the sticky mobile header and the off-screen skip link mid-image.
    await page.evaluate(() => window.scrollTo(0, 0));
    await snap(page, testInfo, "velocity-table");

    // A wider window re-queries; a devops event for this repository refreshes.
    sent.length = 0;
    await page.getByRole("radio", { name: "30 days" }).check({ force: true });
    await expect(page.getByText(/36 runs in the last 30 days/)).toBeVisible();
    expect(sent).toContain("summary?30d");
    sent.length = 0;
    await hub.emit(page, "devops", { hubRepoId: HUB_REPO });
    await expect.poll(() => sent.filter((s) => s.startsWith("summary")).length).toBe(1);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Read-only Velocity tab on Hub Web UI RepoPage
  test("a hub without a DevOps store shows an informational state and the other tabs keep working", async ({ page, hub }, testInfo) => {
    workerLoop(hub);
    hub.allowConsole(/501 \(Not Implemented\)/);
    hub.on("GET", /\/devops\/(summary|series|regressions)$/, { status: 501, json: { error: "unsupported", message: "no DevOps store is configured" } });
    await page.goto("/repos/w01/velocity");

    await expect(page.getByText("DevOps velocity is not enabled on this hub.")).toBeVisible();
    await expect(page.getByRole("alert")).toHaveCount(0);
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "velocity-unsupported");
    await snap(page, testInfo, "velocity-unsupported");

    await page.getByRole("navigation", { name: "Repository sections" }).getByRole("link", { name: "Dependencies" }).click();
    await expect(page.getByText("No pending dependency updates.")).toBeVisible();
  });

  test("a quiet repository explains the empty window", async ({ page, hub }, testInfo) => {
    workerLoop(hub);
    await page.goto("/repos/w01/velocity");

    await expect(page.getByText("No CI telemetry in the last 7 days.")).toBeVisible();
    await expect(page.getByText("No confirmed regressions.")).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "velocity-empty");
    await snap(page, testInfo, "velocity-empty");
  });

  test("a failing store shows the error with Retry and recovers on it", async ({ page, hub }, testInfo) => {
    workerLoop(hub);
    hub.allowConsole(/500 \(Internal Server Error\)/);
    let failing = true;
    hub.on("GET", `${DEVOPS_PATH}/summary`, (req) =>
      failing
        ? { status: 500, json: { error: "internal", message: "devops store read failed" } }
        : { json: devopsSummary(HUB_REPO, (req.search.get("window") ?? "7d") as DevOpsWindow) },
    );
    await page.goto("/repos/w01/velocity");

    await expect(page.getByRole("alert")).toHaveText("Velocity: internal: devops store read failed");
    const retry = page.getByRole("button", { name: "Retry loading velocity" });
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "velocity-error");
    await snap(page, testInfo, "velocity-error");

    failing = false;
    await retry.click();
    await expect(page.getByText("No CI telemetry in the last 7 days.")).toBeVisible();
    await expect(retry).toHaveCount(0);
  });
});
