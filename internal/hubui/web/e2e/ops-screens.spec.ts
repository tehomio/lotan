// The operations screens: Benchmarks (interactive Pareto chart with
// collision-free labels, tooltip and arm-table sync, the candidate diff),
// Terminals (Kill and Remove behind a confirmation dialog, an attached
// xterm.js that follows the theme live) and Tokens (copy-once secret,
// the Revoke dialog). Screen data lives here; builders come from ./fixtures.
// Runs in desktop/mobile x dark/light projects (playwright.config.ts).
import { before, client, expect, expectAccessible, isMobile, repoState, snap, test, type HubMock, type MockRequest } from "./fixtures";
import type { Locator, Page, TestInfo } from "@playwright/test";
import path from "node:path";
import type {
  BenchArmSummary,
  BenchCompareResult,
  BenchRunSummary,
  HubTokenInfo,
  SecurityAudit,
  SecurityFinding,
  SecurityRotation,
  SecuritySummaryResponse,
  TerminalList,
} from "../src/types";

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
    ...over,
  };
}

// Six arms, four of them crowded near each other, so labels must de-collide.
const ARMS: BenchArmSummary[] = [
  arm({ arm: "full", passRate: 0.83, wilsonLo: 0.64, wilsonHi: 0.93, meanUsd: 0.052, meanTokens: 51_200, paretoOptimal: true }),
  arm({ arm: "full-cached", passRate: 0.81, meanUsd: 0.049, meanTokens: 50_100, paretoOptimal: true }),
  arm({ arm: "full-no-skills", passRate: 0.79, meanUsd: 0.054, meanTokens: 53_900 }),
  arm({ arm: "no-review", passRate: 0.78, meanUsd: 0.05, meanTokens: 49_700 }),
  arm({ arm: "bare", passRate: 0.52, meanUsd: 0.011, meanTokens: 12_400, paretoOptimal: true }),
  arm({ arm: "wasteful", passRate: 0.41, meanUsd: 0.091, meanTokens: 88_000 }),
];

const COMPARE: BenchCompareResult = {
  baseId: "golden-2026-04",
  headId: "run-0429-1",
  verdict: "reject",
  verdictReason: "head regressed on 2 tasks under full",
  signTestP: 0.0312,
  armDeltas: [
    { arm: "full", basePassRate: 0.83, headPassRate: 0.71, passRateDelta: -0.12, passPowKDelta: -0.08, meanTokensDelta: 2_300, meanUsdDelta: 0.004, usdKnown: true, basePareto: true, headPareto: false },
    { arm: "bare", basePassRate: 0.52, headPassRate: 0.55, passRateDelta: 0.03, passPowKDelta: 0.02, meanTokensDelta: -600, meanUsdDelta: -0.001, usdKnown: true, basePareto: true, headPareto: true },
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
};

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
            benchSummary("run-0428-2", "run", { verdict: "run-more", status: "partial", createdAt: before(90_000) }),
          ],
        },
      };
    })
    .on("GET", /^\/api\/v1\/clients\/c01\/benchmarks\/runs\/[^/]+$/, (req) => {
      record(sent, req);
      const id = decodeURIComponent(req.path.split("/").pop()!);
      return { json: { summary: benchSummary(id, req.search.get("kind") ?? "run", { verdict: "keep", verdictReason: "Pareto frontier holds" }), arms: ARMS, tasks: [] } };
    })
    .on("GET", "/api/v1/clients/c01/benchmarks/compare", (req) => {
      record(sent, req);
      return { json: COMPARE };
    });
  return sent;
}

test.describe("benchmarks", () => {
  test("plots arms with non-overlapping labels and inspects them by hover and keyboard in sync with the table", async ({ page, hub }, testInfo) => {
    benchmarks(hub);
    await page.goto("/repos/c01/benchmarks");

    const chart = page.getByRole("group", { name: /Pareto chart of pass rate against mean USD per trial/ });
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
    tokenInfo({ tokenId: "t3", name: "k3s-worker", source: "config", repos: ["tehomio/shachar"] }),
    tokenInfo({ tokenId: "t4", name: "old-laptop", revokedAt: before(86_400 * 3), lastUsedAt: before(86_400 * 4) }),
  ];
  hub
    .on("GET", "/api/v1/tokens", () => ({ json: { tokens: list } }))
    .on("POST", "/api/v1/tokens", (req) => {
      record(sent, req);
      const body = req.body as { name: string; repos: string[]; role: "worker" | "admin" };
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

// ---------------------------------------------------------------------------
// Security (read-only tab)

const SEC_REPO = "tehomio/tevel";
const SEC_REPO_PATH = `/api/v1/repos/${encodeURIComponent(SEC_REPO)}`;

const SEC_AUDIT_1: SecurityAudit = {
  auditId: "audit-01",
  hubRepoId: SEC_REPO,
  headSha: "8a1b2c3d4e5f67890123",
  triggerKind: "scheduled",
  beadId: "tevel-aud1",
  status: "completed",
  matchedPathsCount: 24,
  findingsCount: 1,
  startedAt: before(86_400),
  completedAt: before(85_600),
  summary: "Weekly review-appsec audit completed across 24 security-sensitive paths",
};

const SEC_FINDINGS: SecurityFinding[] = [
  {
    findingId: "f-leak-01",
    hubRepoId: SEC_REPO,
    fingerprint: "fp11223344556677",
    kind: "secret_leak",
    source: "gitleaks",
    severity: "critical",
    status: "open",
    title: "GitHub Personal Access Token exposed in deploy config",
    filePath: "config/deploy.env",
    lineNumber: 14,
    commitSha: "deadbeef1234567890",
    ruleId: "github-pat",
    secretType: "github-pat",
    beadId: "tevel-p01",
    rotationId: "rot-01",
    occurrenceCount: 1,
    firstSeenAt: before(3_600),
    lastSeenAt: before(1_200),
  },
  {
    findingId: "f-cve-02",
    hubRepoId: SEC_REPO,
    fingerprint: "fpaabbccddeeff00",
    kind: "cve",
    source: "dependabot",
    externalId: "dep-108",
    severity: "high",
    status: "pr_linked",
    title: "HTTP/2 rapid reset DoS in golang.org/x/net",
    advisoryId: "GHSA-4374-p667-p6c8",
    packageName: "golang.org/x/net",
    ecosystem: "go",
    installedVersion: "0.24.0",
    fixedVersion: "0.33.0",
    beadId: "tevel-cve2",
    prNumber: 418,
    occurrenceCount: 3,
    firstSeenAt: before(172_800),
    lastSeenAt: before(600),
    detail: { cvss: 7.5, vector: "CVSS:3.1/AV:N/AC:L/PR:N/UI:N/S:U/C:N/I:N/A:H" },
  },
  {
    findingId: "f-sast-03",
    hubRepoId: SEC_REPO,
    fingerprint: "fp99887766554433",
    kind: "sast",
    source: "trivy",
    severity: "medium",
    status: "fixed",
    title: "Container runs as root in Dockerfile",
    filePath: "Dockerfile",
    lineNumber: 8,
    ruleId: "DS002",
    occurrenceCount: 1,
    firstSeenAt: before(432_000),
    lastSeenAt: before(86_400),
    resolvedAt: before(43_200),
  },
];

const SEC_ROTATIONS: SecurityRotation[] = [
  {
    rotationId: "rot-01",
    hubRepoId: SEC_REPO,
    ruleName: "github-deploy-token",
    triggerKind: "secret_leak",
    findingId: "f-leak-01",
    approvalId: "ap-rot-01",
    backend: "vault_kv_v2",
    targetRef: "secret/data/tevel/github",
    status: "pending_approval",
    actor: "security-flow",
    startedAt: before(1_100),
  },
  {
    rotationId: "rot-02",
    hubRepoId: SEC_REPO,
    ruleName: "db-approle",
    triggerKind: "scheduled",
    backend: "vault_approle",
    targetRef: "auth/approle/role/tevel",
    status: "succeeded",
    verifyPassed: true,
    actor: "security-flow",
    startedAt: before(172_800),
    completedAt: before(172_740),
  },
  {
    rotationId: "rot-03",
    hubRepoId: SEC_REPO,
    ruleName: "eso-sync",
    triggerKind: "manual",
    backend: "adapter",
    targetRef: "k8s/eso-sync",
    status: "cooldown_blocked",
    actor: "admin",
    errorMessage: "rotation cooldown active until next window",
    startedAt: before(3_000),
    completedAt: before(2_999),
  },
];

function securityHub(hub: HubMock) {
  let findings = [...SEC_FINDINGS];
  let summary: SecuritySummaryResponse = {
    hubRepoId: SEC_REPO,
    openTotal: 2,
    openSecretLeaks: 1,
    bySeverity: { critical: 1, high: 1 },
    byKind: { secret_leak: 1, cve: 1 },
    byStatus: { open: 1, pr_linked: 1, fixed: 1 },
    pendingRotations: 1,
    lastAudit: SEC_AUDIT_1,
    audits: [SEC_AUDIT_1],
  };

  hub.clients = [client({ clientId: "c01", mode: "worker", hubRepoId: SEC_REPO, repoName: SEC_REPO })];
  hub.states = { c01: repoState() };
  hub
    .on("GET", `${SEC_REPO_PATH}/security/summary`, () => ({ json: summary }))
    .on("GET", `${SEC_REPO_PATH}/security/findings`, (req) => {
      const kind = req.search.get("kind") ?? "";
      const severity = req.search.get("severity") ?? "";
      const status = req.search.get("status") ?? "";
      const source = req.search.get("source") ?? "";
      const list = findings.filter(
        (f) =>
          (!kind || f.kind === kind) &&
          (!severity || f.severity === severity) &&
          (!status || f.status === status) &&
          (!source || f.source === source),
      );
      return { json: { hubRepoId: SEC_REPO, findings: list } };
    })
    .on("GET", new RegExp(`^${SEC_REPO_PATH.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}/security/findings/([^/]+)$`), (req) => {
      const id = decodeURIComponent(req.path.split("/").pop()!);
      const hit = findings.find((f) => f.findingId === id);
      return hit ? { json: hit } : { status: 404, json: { error: "finding-not-found", message: "not found" } };
    })
    .on("GET", `${SEC_REPO_PATH}/security/rotations`, () => ({ json: { hubRepoId: SEC_REPO, rotations: SEC_ROTATIONS } }));

  return {
    updateAfterSSE(nextFindings: SecurityFinding[], nextSummary: SecuritySummaryResponse) {
      findings = nextFindings;
      summary = nextSummary;
    },
  };
}

test.describe("security", () => {
  test("renders read-only security KPIs, P0 leak banner, filterable findings, redacted drawer, rotations, audits and live SSE refresh", async ({ page, hub }, testInfo) => {
    const state = securityHub(hub);
    await page.goto("/repos/c01/security");

    // Urgent P0 containment banner visible without raw secret bytes.
    const p0Banner = page.getByRole("alert").filter({ hasText: "P0 Containment" });
    await expect(p0Banner).toBeVisible();
    await expect(p0Banner).toContainText("1 active secret leak detected");
    await expect(p0Banner).toContainText("config/deploy.env:14");

    // Findings, rotations & audits tables populated.
    await expect(page.getByText("HTTP/2 rapid reset DoS in golang.org/x/net")).toBeVisible();
    await expect(page.getByText("github-deploy-token").first()).toBeVisible();
    await expect(page.getByText("Weekly review-appsec audit completed")).toBeVisible();

    // Strictly read-only: zero mutation buttons inside the Security tab panel.
    await expect(page.getByRole("button", { name: /^(Rotate|Dismiss|Trigger audit|Approve|Reject)/i })).toHaveCount(0);

    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "security");
    await snap(page, testInfo, "security");

    // Filter findings by kind=cve.
    await page.getByLabel("Filter by kind").selectOption("cve");
    await expect(page.getByText("HTTP/2 rapid reset DoS in golang.org/x/net")).toBeVisible();
    await expect(page.getByText("GitHub Personal Access Token exposed in deploy config")).toHaveCount(0);

    // Open the redacted detail drawer and verify Escape restores focus.
    const inspectBtn = page.getByRole("button", { name: "Details for HTTP/2 rapid reset DoS in golang.org/x/net" });
    await inspectBtn.click();
    const drawer = page.getByRole("dialog", { name: "HTTP/2 rapid reset DoS in golang.org/x/net" });
    await expect(drawer).toBeVisible();
    await expect(drawer).toContainText("GHSA-4374-p667-p6c8");
    await expect(drawer).toContainText("CVSS:3.1");
    await expectAccessible(page, testInfo, "security-drawer");
    await snapViewport(page, testInfo, "security-drawer");
    await page.keyboard.press("Escape");
    await expect(drawer).toBeHidden();
    await expect(inspectBtn).toBeFocused();

    // Clear filters and verify SSE `event: security` refreshes the view live without reload.
    await page.getByRole("button", { name: "Clear filters" }).click();
    await expect(page.getByText("GitHub Personal Access Token exposed in deploy config")).toBeVisible();

    state.updateAfterSSE(
      SEC_FINDINGS.filter((f) => f.findingId !== "f-leak-01"),
      {
        hubRepoId: SEC_REPO,
        openTotal: 1,
        openSecretLeaks: 0,
        bySeverity: { high: 1 },
        byKind: { cve: 1 },
        byStatus: { pr_linked: 1, fixed: 1 },
        pendingRotations: 0,
        lastAudit: SEC_AUDIT_1,
        audits: [SEC_AUDIT_1],
      },
    );
    await hub.emit(page, "security", { hubRepoId: SEC_REPO });
    await expect(p0Banner).toHaveCount(0);
    await expect(page.getByText("zero exposed")).toBeVisible();
  });

  test("handles standalone, HTTP 501, empty, and retryable error states accessibly", async ({ page, hub }, testInfo) => {
    // 1. Standalone loop (no hubRepoId).
    hub.clients = [client({ clientId: "c-solo", mode: "standalone", hubRepoId: "" })];
    hub.states = { "c-solo": repoState() };
    await page.goto("/repos/c-solo/security");
    await expect(page.getByText(/This loop is standalone/)).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "security-standalone");

    // 2. HTTP 501 unsupported hub.
    hub.allowConsole(/Failed to load resource: the server responded with a status of 501/);
    hub.clients = [client({ clientId: "c01", mode: "worker", hubRepoId: SEC_REPO, repoName: SEC_REPO })];
    hub.states = { c01: repoState() };
    hub
      .on("GET", `${SEC_REPO_PATH}/security/summary`, { status: 501, json: { error: "not-implemented", message: "unsupported" } })
      .on("GET", `${SEC_REPO_PATH}/security/findings`, { status: 501, json: { error: "not-implemented", message: "unsupported" } })
      .on("GET", `${SEC_REPO_PATH}/security/rotations`, { status: 501, json: { error: "not-implemented", message: "unsupported" } });
    await page.goto("/repos/c01/security");
    await expect(page.getByText(/Security API is not supported by this hub \(HTTP 501\)/)).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "security-501");

    // 3. Retryable error recovering to empty state on Retry.
    hub.allowConsole(/Failed to load resource: the server responded with a status of 500/);
    let fail = true;
    hub
      .on("GET", `${SEC_REPO_PATH}/security/summary`, () =>
        fail
          ? { status: 500, json: { error: "internal", message: "db busy" } }
          : { json: { hubRepoId: SEC_REPO, openTotal: 0, openSecretLeaks: 0, bySeverity: {}, byKind: {}, byStatus: {}, pendingRotations: 0, audits: [] } },
      )
      .on("GET", `${SEC_REPO_PATH}/security/findings`, () =>
        fail ? { status: 500, json: { error: "internal", message: "db busy" } } : { json: { hubRepoId: SEC_REPO, findings: [] } },
      )
      .on("GET", `${SEC_REPO_PATH}/security/rotations`, () =>
        fail ? { status: 500, json: { error: "internal", message: "db busy" } } : { json: { hubRepoId: SEC_REPO, rotations: [] } },
      );
    await page.goto("/repos/c01/security");
    await expect(page.getByRole("button", { name: "Retry loading security summary" })).toBeVisible();
    await expectAccessible(page, testInfo, "security-error");

    fail = false;
    await page.getByRole("button", { name: "Retry loading security summary" }).click();
    await page.getByRole("button", { name: "Retry loading security findings" }).click();
    await page.getByRole("button", { name: "Retry loading credential rotations" }).click();
    await expect(page.getByText("No security findings recorded for this repository.")).toBeVisible();
    await expect(page.getByText("No credential rotations recorded for this repository.")).toBeVisible();
    await expect(page.getByText("No periodic AppSec audits recorded for this repository.")).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "security-empty");
    await page.evaluate(() => window.scrollTo(0, 0));
    await snap(page, testInfo, "security-empty");
  });
});
