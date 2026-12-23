// The operations screens: Benchmarks (interactive Pareto chart with
// collision-free labels, tooltip and arm-table sync, the candidate diff),
// Terminals (Kill and Remove behind a confirmation dialog, an attached
// xterm.js that follows the theme live) and Tokens (copy-once secret,
// the Revoke dialog). Screen data lives here; builders come from ./fixtures.
// Runs in desktop/mobile x dark/light projects (playwright.config.ts).
import { before, client, expect, expectAccessible, isMobile, repoState, snap, test, type HubMock, type MockRequest } from "./fixtures";
import type { Locator, Page, TestInfo } from "@playwright/test";
import path from "node:path";
import type { BenchArmSummary, BenchCompareResult, BenchRunSummary, HubTokenInfo, TerminalList, TokenRole } from "../src/types";

/** Requests the page sent to the mocked hub, by "METHOD path". */
type Sent = Record<string, unknown[]>;

function record(sent: Sent, req: MockRequest) {
  (sent[`${req.method} ${req.path}`] ??= []).push(req.body);
}

/** Like snap(), but only the viewport: an open modal or tooltip is pinned to it. */
async function snapViewport(page: Page, testInfo: TestInfo, name: string) {
  const dir = path.join(path.dirname(testInfo.config.configFile ?? "."), "test-results", "screenshots");
  await page.screenshot({ path: path.join(dir, `${testInfo.project.name}-${name}.png`), animations: "disabled", caret: "hide" });
}

/** A screenshot of one element, for a close look at dense content such as a chart. */
async function snapElement(locator: Locator, testInfo: TestInfo, name: string) {
  const dir = path.join(path.dirname(testInfo.config.configFile ?? "."), "test-results", "screenshots");
  await locator.screenshot({ path: path.join(dir, `${testInfo.project.name}-${name}.png`), animations: "disabled", caret: "hide" });
}

async function expectNoHorizontalScroll(page: Page) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow, "page does not scroll horizontally").toBeLessThanOrEqual(0);
}

/** Opens the sidebar on mobile (drawer); a no-op on desktop. Returns the navigation scope. */
async function openNav(page: Page, testInfo: TestInfo) {
  if (isMobile(testInfo)) {
    await page.getByRole("button", { name: "Open navigation" }).click();
    return page.getByRole("dialog", { name: "Navigation" });
  }
  return page.getByRole("complementary", { name: "Sidebar" });
}

// ---------------------------------------------------------------------------
// Benchmarks

function arm(over: Partial<BenchArmSummary>): BenchArmSummary {
  return {
    arm: "a",
    trials: 24,
    valid: 24,
    passed: 18,
    passRate: 0.75,
    wilsonLo: 0.55,
    wilsonHi: 0.88,
    passAtK: 0.9,
    passPowK: 0.6,
    meanTokens: 48_000,
    meanUsd: 0.05,
    usdKnown: true,
    meanWallMs: 92_000,
    meanCacheHitRatio: 0.42,
    paretoOptimal: false,
    ...over,
  };
}

/** An arm as a current client reports it: medians a little under the means, cost per pass from the median. */
function measured(over: Partial<BenchArmSummary> & Pick<BenchArmSummary, "meanUsd" | "meanTokens" | "passRate">): BenchArmSummary {
  const medianUsd = Number((over.meanUsd * 0.9).toFixed(4));
  return arm({
    medianUsd,
    medianTokens: Math.round(over.meanTokens * 0.9),
    medianKnown: true,
    costPerPassUsd: Number((medianUsd / over.passRate).toFixed(4)),
    costPerPassKnown: true,
    efficiencyPassRate: 0.9,
    efficiencyKnown: true,
    ...over,
  });
}

function benchSummary(id: string, source: string, over: Partial<BenchRunSummary> = {}): BenchRunSummary {
  return {
    id,
    source,
    datasetId: "lotan-core",
    datasetVersion: "3",
    gitSha: "4f2c9e1ab7d03c55e0e1",
    createdAt: before(source === "snapshot" ? 604_800 : 7_200),
    harness: "shachar",
    model: "claude-opus",
    tier: "capable",
    matrix: "ablation",
    repeats: 3,
    status: "",
    verdict: "",
    verdictReason: "",
    harnessVersion: "1.11.0",
    ...over,
  };
}

// Six arms, four of them crowded near each other, so labels must de-collide.
const ARMS: BenchArmSummary[] = [
  measured({ arm: "full", passRate: 0.83, wilsonLo: 0.64, wilsonHi: 0.93, meanUsd: 0.052, meanTokens: 51_200, paretoOptimal: true }),
  measured({ arm: "full-cached", passRate: 0.81, meanUsd: 0.049, meanTokens: 50_100, paretoOptimal: true }),
  measured({ arm: "full-no-skills", passRate: 0.79, meanUsd: 0.054, meanTokens: 53_900 }),
  measured({ arm: "no-review", passRate: 0.78, meanUsd: 0.05, meanTokens: 49_700 }),
  measured({ arm: "bare", passRate: 0.52, meanUsd: 0.011, meanTokens: 12_400, paretoOptimal: true }),
  measured({ arm: "wasteful", passRate: 0.41, meanUsd: 0.091, meanTokens: 88_000, efficiencyPassRate: 0.38 }),
];

/** A run recorded before medians, cost per pass and efficiency existed. */
const LEGACY_ARMS: BenchArmSummary[] = [
  arm({ arm: "full", passRate: 0.79, meanUsd: 0.055, meanTokens: 53_000, paretoOptimal: true }),
  arm({ arm: "bare", passRate: 0.5, meanUsd: 0.012, meanTokens: 12_900, paretoOptimal: true }),
];

const COMPARE: BenchCompareResult = {
  baseId: "golden-2026-04",
  headId: "run-0429-1",
  verdict: "reject",
  verdictReason: "head regressed on 2 tasks under full",
  signTestP: 0.0312,
  armDeltas: [
    { arm: "full", basePassRate: 0.83, headPassRate: 0.71, passRateDelta: -0.12, passPowKDelta: -0.08, meanTokensDelta: 2_300, meanUsdDelta: 0.004, usdKnown: true, basePareto: true, headPareto: false, medianTokensDelta: 1_900, medianUsdDelta: 0.0031, medianKnown: true },
    { arm: "bare", basePassRate: 0.52, headPassRate: 0.55, passRateDelta: 0.03, passPowKDelta: 0.02, meanTokensDelta: -600, meanUsdDelta: -0.001, usdKnown: true, basePareto: true, headPareto: true, medianTokensDelta: -450, medianUsdDelta: -0.0008, medianKnown: true },
  ],
  taskDeltas: [
    { taskId: "drain-closeout-race", arm: "full", basePassRate: 1, headPassRate: 0, delta: -1 },
    { taskId: "hub-lease-abort", arm: "full", basePassRate: 0.67, headPassRate: 0.33, delta: -0.34 },
    { taskId: "cache-trim-window", arm: "bare", basePassRate: 0.33, headPassRate: 1, delta: 0.67 },
  ],
  datasetId: "lotan-core",
  arm: "full",
  onlyBase: [],
  onlyHead: [],
  wins: 1,
  losses: 6,
  ties: 11,
  baseDatasetVersion: "3",
  headDatasetVersion: "3",
};

/** A compare the user opted into across dataset versions, against the legacy run. */
const CROSS_VERSION: BenchCompareResult = {
  ...COMPARE,
  headId: "run-0428-2",
  armDeltas: COMPARE.armDeltas.map((d) => ({ ...d, medianTokensDelta: 0, medianUsdDelta: 0, medianKnown: false })),
  headDatasetVersion: "2",
  warning: "dataset version mismatch: golden-2026-04 (3) vs run-0428-2 (2)",
};

const LEGACY_RUN = "run-0428-2";

function benchmarks(hub: HubMock): Sent {
  const sent: Sent = {};
  hub.clients = [client({ clientId: "c01" })];
  hub.states = { c01: repoState() };
  hub
    .on("GET", "/api/v1/clients/c01/benchmarks", (req) => {
      record(sent, req);
      return {
        json: {
          snapshots: [benchSummary("golden-2026-04", "snapshot", { verdict: "keep", verdictReason: "baseline" })],
          runs: [
            benchSummary("run-0429-1", "run", { verdict: "reject" }),
            benchSummary(LEGACY_RUN, "run", {
              verdict: "run-more",
              status: "partial",
              createdAt: before(90_000),
              datasetVersion: "2",
              harnessVersion: undefined,
            }),
          ],
        },
      };
    })
    .on("GET", /^\/api\/v1\/clients\/c01\/benchmarks\/runs\/[^/]+$/, (req) => {
      record(sent, req);
      const id = decodeURIComponent(req.path.split("/").pop()!);
      if (id === LEGACY_RUN) {
        const summary = benchSummary(id, "run", { verdict: "run-more", datasetVersion: "2", harnessVersion: undefined });
        return { json: { summary, arms: LEGACY_ARMS, tasks: [] } };
      }
      return { json: { summary: benchSummary(id, req.search.get("kind") ?? "run", { verdict: "keep", verdictReason: "Pareto frontier holds" }), arms: ARMS, tasks: [] } };
    })
    .on("GET", "/api/v1/clients/c01/benchmarks/compare", (req) => {
      record(sent, req);
      (sent.compareQueries ??= []).push(req.search.toString());
      if (req.search.get("head") !== LEGACY_RUN && req.search.get("base") !== LEGACY_RUN) return { json: COMPARE };
      if (req.search.get("allow_version_mismatch") === "true") return { json: CROSS_VERSION };
      return {
        status: 400,
        json: {
          error: "bad-request",
          message: `compare: dataset version "2" of ${LEGACY_RUN} differs from "3" of golden-2026-04; pass --allow-version-mismatch to compare anyway`,
        },
      };
    });
  return sent;
}

test.describe("benchmarks", () => {
  test("plots arms with non-overlapping labels and inspects them by hover and keyboard in sync with the table", async ({ page, hub }, testInfo) => {
    benchmarks(hub);
    await page.goto("/repos/c01/benchmarks");

    const chart = page.getByRole("group", { name: /Pareto chart of pass rate against median USD per trial/ });
    await expect(chart).toBeVisible();
    await expect(chart.getByRole("img")).toHaveCount(ARMS.length);

    // Every arm label is drawn, inside the chart, overlapping no other label.
    const svgBox = (await chart.boundingBox())!;
    const boxes = await page.locator("[data-arm-label]").evaluateAll((els) =>
      els.map((el) => {
        const r = el.getBoundingClientRect();
        return { id: el.getAttribute("data-arm-label")!, x: r.x, y: r.y, w: r.width, h: r.height };
      }),
    );
    expect(boxes.map((b) => b.id).sort()).toEqual(ARMS.map((a) => a.arm).sort());
    for (const [i, a] of boxes.entries()) {
      expect(a.x, `${a.id} inside the chart`).toBeGreaterThanOrEqual(svgBox.x - 1);
      expect(a.x + a.w, `${a.id} inside the chart`).toBeLessThanOrEqual(svgBox.x + svgBox.width + 1);
      for (const b of boxes.slice(i + 1)) {
        const apart = a.x + a.w <= b.x || b.x + b.w <= a.x || a.y + a.h <= b.y || b.y + b.h <= a.y;
        expect(apart, `labels ${a.id} and ${b.id} do not overlap`).toBe(true);
      }
    }

    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "benchmarks");
    await snap(page, testInfo, "benchmarks");
    await snapElement(page.locator("figure"), testInfo, "benchmarks-chart");

    // Phones restyle rows as cards (display: block), so find rows by markup, not role.
    const row = (name: string) =>
      page.locator("table").first().locator("tbody tr").filter({ has: page.locator("th > span", { hasText: new RegExp(`^${name}$`) }) });
    const tooltip = page.getByRole("tooltip");

    // Hover: the tooltip names the arm and its table row is highlighted.
    if (!isMobile(testInfo)) {
      await chart.getByRole("img", { name: /^bare:/ }).hover();
      await expect(tooltip).toContainText("bare");
      await expect(tooltip).toContainText("52.0%");
      await expect(row("bare")).toHaveAttribute("aria-current", "true");
      await page.mouse.move(0, 0);
      await expect(tooltip).toHaveCount(0);
      await row("wasteful").hover();
      await expect(tooltip).toContainText("wasteful");
      await page.mouse.move(0, 0);
    }

    // Keyboard: one tab stop, arrows walk the arms by cost, Escape dismisses.
    const first = chart.getByRole("img", { name: /^bare:/ });
    await first.focus();
    await expect(tooltip).toContainText("bare");
    await page.keyboard.press("ArrowRight");
    await expect(chart.getByRole("img", { name: /^full-cached:/ })).toBeFocused();
    await expect(tooltip).toContainText("full-cached");
    await expect(row("full-cached")).toHaveAttribute("aria-current", "true");
    await expect(row("bare")).not.toHaveAttribute("aria-current", "true");
    await expectAccessible(page, testInfo, "benchmarks-tooltip");
    await chart.scrollIntoViewIfNeeded();
    await snapViewport(page, testInfo, "benchmarks-tooltip");
    await page.keyboard.press("Escape");
    await expect(tooltip).toHaveCount(0);
    await expect(chart.getByRole("img", { name: /^full-cached:/ })).toBeFocused();

    // Every arm's tooltip fits inside the chart, even beside its edge points.
    await page.keyboard.press("Home");
    for (let i = 0; i < ARMS.length; i++) {
      await expect(tooltip).toBeVisible();
      const tip = (await tooltip.boundingBox())!;
      const label = await tooltip.locator("p").first().textContent();
      expect(tip.x, `${label} tooltip inside the chart`).toBeGreaterThanOrEqual(svgBox.x - 1);
      expect(tip.x + tip.width, `${label} tooltip inside the chart`).toBeLessThanOrEqual(svgBox.x + svgBox.width + 1);
      await page.keyboard.press("ArrowRight");
    }
  });

  test("compares a candidate with a baseline and lists regressions", async ({ page, hub }, testInfo) => {
    const sent = benchmarks(hub);
    await page.goto("/repos/c01/benchmarks");

    await page.getByRole("button", { name: /^run-0429-1/ }).click();
    await expect(page.getByRole("heading", { name: /Arm comparison — run-0429-1/ })).toBeVisible();

    await page.getByLabel("Baseline", { exact: true }).selectOption({ label: "golden golden-2026-04" });
    await page.getByLabel("Candidate", { exact: true }).selectOption({ label: "run run-0429-1" });
    const verdict = page.getByRole("status").filter({ hasText: "Verdict" });
    await expect(verdict).toContainText("head regressed on 2 tasks under full");
    await expect(page.getByText("drain-closeout-race")).toBeVisible();
    expect(sent["GET /api/v1/clients/c01/benchmarks/compare"]).toHaveLength(1);

    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "benchmarks-compare");
    await page.mouse.move(0, 0);
    await snap(page, testInfo, "benchmarks-compare");
  });

  test("falls back to mean cost for a legacy run and compares across dataset versions only on opt-in", async ({ page, hub }, testInfo) => {
    const sent = benchmarks(hub);
    // The refused compare is an expected 400.
    hub.allowConsole(/status of 400 .*\/benchmarks\/compare\?/);
    await page.goto("/repos/c01/benchmarks");
    await expect(page.getByText("shachar 1.11.0 · tier capable")).toBeVisible();

    await page.getByRole("button", { name: new RegExp(`^${LEGACY_RUN}`) }).click();
    await expect(page.getByRole("heading", { name: new RegExp(`Arm comparison — ${LEGACY_RUN}`) })).toBeVisible();
    await expect(page.getByText("shachar · tier capable")).toBeVisible();
    await expect(page.getByRole("group", { name: /against mean USD per trial/ })).toBeVisible();

    await page.getByLabel("Baseline", { exact: true }).selectOption({ label: "golden golden-2026-04" });
    await page.getByLabel("Candidate", { exact: true }).selectOption({ label: `run ${LEGACY_RUN}` });
    await expect(page.getByRole("alert")).toContainText("dataset version");
    const retry = page.getByRole("button", { name: "Compare across dataset versions" });
    await expect(retry).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "benchmarks-version-mismatch");
    await snap(page, testInfo, "benchmarks-version-mismatch");

    await retry.click();
    const verdict = page.getByRole("status").filter({ hasText: "Verdict" });
    // The retry control goes away; focus lands on the results, not the page.
    await expect(page.locator(":focus")).toContainText("Verdict");
    await expect(verdict).toContainText(`Warning: dataset version mismatch: golden-2026-04 (3) vs ${LEGACY_RUN} (2)`);
    await expect(verdict).toContainText("dataset version 3 → 2");
    await expect(retry).toHaveCount(0);
    expect(sent.compareQueries).toEqual([
      `base=golden-2026-04&head=${LEGACY_RUN}`,
      `base=golden-2026-04&head=${LEGACY_RUN}&allow_version_mismatch=true`,
    ]);

    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "benchmarks-cross-version");
    await page.mouse.move(0, 0);
    await snap(page, testInfo, "benchmarks-cross-version");
  });
});

// ---------------------------------------------------------------------------
// Terminals

const TERMINALS: TerminalList = {
  machines: [
    { id: "local", name: "workstation", local: true, reachable: true },
    { id: "gpu-01", name: "gpu-01", local: false, reachable: true },
    { id: "laptop", name: "laptop", local: false, reachable: false },
  ],
  terminals: [
    { machine: "local", id: "t-1", name: "supervisor", labels: {}, fleet: "tevel", bead: "tevel-abc", state: "live", cwd: "/src/tevel" },
    { machine: "gpu-01", id: "t-7", name: "", labels: {}, fleet: "", bead: "", state: "live", cwd: "/data/runs/2026-05-01/very/long/path/to/an/experiment" },
    { machine: "local", id: "t-3", name: "release-dry-run", labels: {}, fleet: "", bead: "tevel-rel", state: "finished", cwd: "/src/tevel" },
  ],
};

function terminals(hub: HubMock): Sent {
  const sent: Sent = {};
  hub.clients = [
    client({ clientId: "c01", repoKey: "tehomio/tevel", repoName: "tehomio/tevel" }),
    client({ clientId: "c02", repoKey: "tehomio/lotan", repoName: "tehomio/lotan", host: "old-box", status: "CLIENT_STATUS_STALE", lastSeen: before(7_200) }),
  ];
  hub
    .on("GET", "/api/v1/clients/c01/terminals", { json: TERMINALS })
    .on("POST", /^\/api\/v1\/clients\/c01\/terminals\/(kill|remove)$/, (req) => {
      record(sent, req);
      return { status: 204 };
    });
  return sent;
}

test.describe("terminals", () => {
  test("Kill and Remove each ask in a dialog before they are sent", async ({ page, hub }, testInfo) => {
    const sent = terminals(hub);
    await page.goto("/terminals");

    const live = page.getByRole("region", { name: /tehomio\/tevel/ });
    await expect(live.getByText("release-dry-run")).toBeVisible();
    await expect(page.getByRole("region", { name: /tehomio\/lotan/ })).toContainText("terminals are read-only");
    // A finished terminal can be removed, not killed or attached; a live one the reverse.
    await expect(page.getByRole("button", { name: "Kill release-dry-run" })).toHaveCount(0);
    await expect(page.getByRole("button", { name: "Remove supervisor" })).toHaveCount(0);
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "terminals");
    await snap(page, testInfo, "terminals");

    const kill = page.getByRole("button", { name: "Kill supervisor" });
    await kill.click();
    const dialog = page.getByRole("alertdialog", { name: "Kill terminal supervisor?" });
    await expect(dialog).toContainText("machine local");
    await expectAccessible(page, testInfo, "terminal-kill-dialog");
    await snapViewport(page, testInfo, "terminal-kill-dialog");
    await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();
    await expect(kill).toBeFocused();
    expect(sent["POST /api/v1/clients/c01/terminals/kill"]).toBeUndefined();

    await kill.click();
    await dialog.getByRole("button", { name: "Kill terminal" }).click();
    await expect(dialog).toBeHidden();
    expect(sent["POST /api/v1/clients/c01/terminals/kill"]).toEqual([{ machine: "local", terminal: "t-1" }]);

    await page.getByRole("button", { name: "Remove release-dry-run" }).click();
    const remove = page.getByRole("alertdialog", { name: "Remove terminal release-dry-run?" });
    await remove.getByRole("button", { name: "Cancel" }).click();
    expect(sent["POST /api/v1/clients/c01/terminals/remove"]).toBeUndefined();
    await page.getByRole("button", { name: "Remove release-dry-run" }).click();
    await remove.getByRole("button", { name: "Remove terminal" }).click();
    await expect(remove).toBeHidden();
    expect(sent["POST /api/v1/clients/c01/terminals/remove"]).toEqual([{ machine: "local", terminal: "t-3" }]);
  });

  test("an attached terminal repaints with the theme without reconnecting", async ({ page, hub }, testInfo) => {
    terminals(hub);
    let connections = 0;
    await page.routeWebSocket(/\/terminals\/attach/, (ws) => {
      connections++;
      ws.send(Buffer.from("\x1b[32mlotan\x1b[0m ready on \x1b[1mworkstation\x1b[0m\r\n$ "));
    });
    await page.goto("/terminals/c01/local/t-1");

    await expect(page.getByRole("heading", { level: 1 })).toContainText("local/t-1");
    await expect(page.getByRole("status").filter({ hasText: "connected" })).toBeVisible();
    await expect(page.locator(".xterm-rows")).toContainText("lotan ready on workstation");

    const initial = testInfo.project.name.endsWith("light") ? "light" : "dark";
    const other = initial === "dark" ? "light" : "dark";
    // The terminal's background and text colors are the active hub theme's
    // tokens (--surface-inset in dark, --surface-panel in light; --text in
    // both), resolved from the page's own stylesheet.
    const terminalColors = () =>
      page.evaluate(() => {
        const screen = document.querySelector(".xterm-scrollable-element")!;
        const rows = document.querySelector(".xterm-rows")!;
        return { background: getComputedStyle(screen).backgroundColor, foreground: getComputedStyle(rows).color };
      });
    const themeColors = () =>
      page.evaluate(() => {
        const dark = document.documentElement.dataset.theme === "dark";
        const probe = document.createElement("div");
        probe.style.background = `var(${dark ? "--surface-inset" : "--surface-panel"})`;
        probe.style.color = "var(--text)";
        document.body.append(probe);
        const { backgroundColor, color } = getComputedStyle(probe);
        probe.remove();
        return { background: backgroundColor, foreground: color };
      });
    const initialColors = await themeColors();
    await expect.poll(terminalColors).toEqual(initialColors);
    await expectAccessible(page, testInfo, "terminal-attach");
    await snap(page, testInfo, "terminal-attach");

    const nav = await openNav(page, testInfo);
    await nav.getByRole("button", { name: /^Theme:/ }).click();
    await page.getByRole("menuitemradio", { name: other === "dark" ? "Dark" : "Light" }).click();
    await expect(page.locator("html")).toHaveAttribute("data-theme", other);
    if (isMobile(testInfo)) await page.keyboard.press("Escape");
    const otherColors = await themeColors();
    expect(otherColors.background, "dark and light terminals differ").not.toBe(initialColors.background);
    expect(otherColors.foreground, "dark and light terminals differ").not.toBe(initialColors.foreground);
    await expect.poll(terminalColors).toEqual(otherColors);
    await expect(page.locator(".xterm-rows")).toContainText("lotan ready on workstation");
    expect(connections, "the theme switch keeps the same session").toBe(1);
    await snap(page, testInfo, `terminal-attach-toggled-${other}`);
  });
});

// ---------------------------------------------------------------------------
// Tokens

const SECRET = "lt_9f8e7d6c5b4a39281706f5e4d3c2b1a0ffeeddccbbaa99887766554433221100";

function tokenInfo(over: Partial<HubTokenInfo>): HubTokenInfo {
  return { tokenId: "t1", name: "ci-mac", role: "worker", repos: ["tehomio/tevel"], source: "db", createdAt: before(86_400 * 12), ...over };
}

function tokens(hub: HubMock): Sent {
  const sent: Sent = {};
  let list: HubTokenInfo[] = [
    tokenInfo({ tokenId: "t1", name: "ci-mac", repos: ["tehomio/tevel", "tehomio/lotan"], lastUsedAt: before(40) }),
    tokenInfo({ tokenId: "t2", name: "ops-admin", role: "admin", repos: ["*"], lastUsedAt: before(3_600) }),
    tokenInfo({ tokenId: "t5", name: "sup-prod", role: "supervisor", repos: ["tehomio/lotan"], lastUsedAt: before(120) }),
    tokenInfo({ tokenId: "t3", name: "k3s-worker", source: "config", repos: ["tehomio/shachar"] }),
    tokenInfo({ tokenId: "t4", name: "old-laptop", revokedAt: before(86_400 * 3), lastUsedAt: before(86_400 * 4) }),
  ];
  hub
    .on("GET", "/api/v1/tokens", () => ({ json: { tokens: list } }))
    .on("POST", "/api/v1/tokens", (req) => {
      record(sent, req);
      const body = req.body as { name: string; repos: string[]; role: TokenRole };
      const minted = tokenInfo({ tokenId: "t9", name: body.name, repos: body.repos, role: body.role, createdAt: before(1) });
      list = [...list, minted];
      return { status: 201, json: { ...minted, token: SECRET } };
    });
  return sent;
}

test.describe("tokens", () => {
  test("mints a token, shows its secret once with Copy, then forgets it", async ({ page, hub, context }, testInfo) => {
    const sent = tokens(hub);
    await context.grantPermissions(["clipboard-read", "clipboard-write"]);
    await page.goto("/tokens");

    await expect(page.getByRole("rowheader", { name: /ci-mac/ })).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "tokens");
    await snap(page, testInfo, "tokens");

    await page.getByRole("textbox", { name: "Name" }).fill("ci-linux");
    await page.getByRole("textbox", { name: "Repositories" }).fill("tehomio/tevel, tehomio/lotan");
    await page.getByRole("button", { name: "Mint token" }).click();

    const secret = page.getByLabel("Token secret");
    await expect(secret).toHaveValue(SECRET);
    const copy = page.getByRole("button", { name: "Copy", exact: true });
    await expect(copy).toBeFocused();
    expect(sent["POST /api/v1/tokens"]).toEqual([{ name: "ci-linux", repos: ["tehomio/tevel", "tehomio/lotan"], role: "worker" }]);
    await copy.click();
    await expect(page.getByText("Copied to the clipboard.")).toBeVisible();
    expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(SECRET);
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "tokens-secret");
    await snap(page, testInfo, "tokens-secret");

    await page.getByRole("button", { name: "I have saved it" }).click();
    await expect(secret).toHaveCount(0);
    expect(await page.content()).not.toContain(SECRET);

    // The Revoke confirmation, open: its behavior is covered by the unit suite.
    const revoke = page.getByRole("button", { name: "Revoke k3s-worker" });
    await revoke.click();
    await expect(page.getByRole("alertdialog", { name: "Revoke token k3s-worker?" })).toBeVisible();
    await expectAccessible(page, testInfo, "token-revoke-dialog");
    await snapViewport(page, testInfo, "token-revoke-dialog");
    await page.keyboard.press("Escape");
    await expect(revoke).toBeFocused();
  });
});
