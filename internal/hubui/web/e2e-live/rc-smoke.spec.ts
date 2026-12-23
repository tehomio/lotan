// The live RC smoke (playwright.live.config.ts): the dashboard a real
// lotan-server embeds, with nothing mocked. It signs in through
// /api/v1/auth/session with HUBUI_LIVE_TOKEN (an HttpOnly session cookie),
// follows the hub's event stream with the browser's own EventSource, loads
// dotted SPA routes, checks WCAG 2.2 AA with axe-core, and fails on any
// console or page error. The write journey (skipped under
// HUBUI_LIVE_READONLY=1) creates a throwaway batchable release plan, rejects
// its release-plan-approve card at once and re-asserts the deploy hold
// unchanged, proving release-pipeline, approvals and release-train events
// reach a native EventSource. Every test skips when HUBUI_LIVE_BASE_URL or
// HUBUI_LIVE_TOKEN is unset.
import { test as base, expect, type Page, type TestInfo } from "@playwright/test";
import path from "node:path";
import { expectAccessible } from "../e2e/fixtures";
import type { ClientList, HubInfo, HubRepoList, ReleasePlanCreateResult, ReleaseTrainView } from "../src/types";

const BASE_URL = process.env.HUBUI_LIVE_BASE_URL?.trim() ?? "";
const TOKEN = process.env.HUBUI_LIVE_TOKEN?.trim() ?? "";
const READONLY = process.env.HUBUI_LIVE_READONLY === "1";

/** The browser's console errors and uncaught page errors, minus the allowed ones. */
interface Problems {
  /** Lets console errors matching pattern through until the returned function is called. */
  allow(pattern: RegExp): () => void;
}

const test = base.extend<{ problems: Problems }>({
  problems: async ({ page }, use, testInfo) => {
    const allowed = new Set<RegExp>();
    const found: string[] = [];
    page.on("console", (msg) => {
      if (msg.type() !== "error") return;
      const text = `${msg.text()} @ ${msg.location().url}`;
      if (![...allowed].some((re) => re.test(text))) found.push(`console.error: ${text}`);
    });
    page.on("pageerror", (err) => found.push(`pageerror: ${err.message}`));
    await use({
      allow(pattern) {
        allowed.add(pattern);
        return () => allowed.delete(pattern);
      },
    });
    if (testInfo.status === testInfo.expectedStatus) {
      expect(found, "no console errors or uncaught page errors").toEqual([]);
    }
  },
});

test.skip(!BASE_URL || !TOKEN, "HUBUI_LIVE_BASE_URL and HUBUI_LIVE_TOKEN are unset: no live lotan-server to verify");

const isMobile = (testInfo: TestInfo) => testInfo.project.name.startsWith("mobile");

/** Writes a full-page screenshot to test-results/live/screenshots/<project>-<name>.png. */
async function snap(page: Page, testInfo: TestInfo, name: string) {
  const dir = path.join(path.dirname(testInfo.config.configFile ?? "."), "test-results", "live", "screenshots");
  await page.screenshot({ path: path.join(dir, `${testInfo.project.name}-${name}.png`), fullPage: true, animations: "disabled", caret: "hide" });
}

const pathOf = (url: string) => new URL(url).pathname;

/**
 * Opens the dashboard and, when the hub asks for it, signs in through the real
 * form: POST /api/v1/auth/session must answer 204 and set the HttpOnly session
 * cookie. Resolves once the dashboard's own EventSource stream answered as
 * text/event-stream; "no-auth" means the hub runs --insecure-no-auth.
 */
async function signIn(page: Page, problems: Problems): Promise<"session" | "no-auth"> {
  // The dashboard probes /api/v1/hub first; signed out, that is an expected 401.
  const done = problems.allow(/status of 401/);
  const probe = page.waitForResponse((r) => pathOf(r.url()) === "/api/v1/hub");
  const stream = page.waitForResponse((r) => pathOf(r.url()) === "/api/v1/events");
  await page.goto("/");
  let mode: "session" | "no-auth" = "no-auth";
  if ((await probe).status() === 401) {
    mode = "session";
    await page.getByLabel("Hub token").fill(TOKEN);
    const session = page.waitForResponse((r) => pathOf(r.url()) === "/api/v1/auth/session" && r.request().method() === "POST");
    await page.getByRole("button", { name: "Sign in" }).click();
    expect((await session).status(), "POST /api/v1/auth/session accepts the hub token").toBe(204);
    const cookie = (await page.context().cookies()).find((c) => c.name === "lotan_session");
    expect(cookie, "the hub set its session cookie").toBeTruthy();
    expect(cookie!.httpOnly, "the session cookie is HttpOnly").toBe(true);
  }
  const events = await stream;
  expect(events.status()).toBe(200);
  expect(events.headers()["content-type"] ?? "").toContain("text/event-stream");
  done();
  return mode;
}

/** The event stream's state in the sidebar (or the mobile top bar). */
const liveStatus = (page: Page) => page.getByRole("status").filter({ hasText: /^Live$/ }).first();

test.describe("live RC smoke", () => {
  test("signs in with a real session cookie, follows the live event stream and passes WCAG 2.2 AA", async ({ page, problems }, testInfo) => {
    const mode = await signIn(page, problems);
    testInfo.annotations.push({ type: "auth", description: mode });

    await expect(liveStatus(page)).toBeAttached();
    expect(await page.evaluate(() => /\[native code\]/.test(String(window.EventSource))), "the browser's own EventSource").toBe(true);
    // The server version is only ever set from the stream's hub snapshot.
    const hub = (await (await page.request.get("/api/v1/hub")).json()) as HubInfo;
    const version = /^\d/.test(hub.serverVersion) ? `v${hub.serverVersion}` : hub.serverVersion;
    await expect(page.getByLabel(`Server version ${version}`).first()).toBeAttached();
    await expectAccessible(page, testInfo, "live-overview");
    await snap(page, testInfo, "live-overview");

    if (isMobile(testInfo)) {
      await page.getByRole("button", { name: "Open navigation" }).click();
      await page.getByRole("dialog", { name: "Navigation" }).getByRole("link", { name: /^Supervisors/ }).click();
    } else {
      await page.getByRole("complementary", { name: "Sidebar" }).getByRole("link", { name: /^Supervisors/ }).click();
    }
    await expect(page.getByRole("heading", { level: 1, name: /Supervisors/ })).toBeVisible();
    await expect(page.getByRole("region", { name: /Pending approvals/ }).or(page.getByText("Pending approvals")).first()).toBeVisible();
    await expect(liveStatus(page)).toBeAttached();
    await expectAccessible(page, testInfo, "live-supervisors");
    await snap(page, testInfo, "live-supervisors");
  });

  test("serves dotted SPA routes", async ({ page, problems }, testInfo) => {
    await signIn(page, problems);
    // An unregistered supervisor's page still opens its event stream, which the hub answers 404.
    problems.allow(/status of 404 \(Not Found\) @ \S+\/api\/v1\/supervisors\/rc-smoke\.supervisor\.example\.lan\/events$/);

    for (const [route, text] of [
      ["/supervisors/rc-smoke.supervisor.example.lan", "This supervisor is not registered with the hub."],
      ["/repos/rc-smoke.client.example.lan/releases", "This client is not registered with the hub."],
    ] as const) {
      const resp = await page.goto(route);
      expect(resp?.status(), `${route} loads the dashboard`).toBe(200);
      expect(resp?.headers()["content-type"] ?? "").toContain("text/html");
      await expect(page.getByText(text)).toBeVisible();
    }
    await expectAccessible(page, testInfo, "live-dotted-route");
  });

  test("opens a registered repository's Releases tab", async ({ page, problems }, testInfo) => {
    await signIn(page, problems);
    const clients = ((await (await page.request.get("/api/v1/clients")).json()) as ClientList).clients ?? [];
    const managed = clients.find((c) => c.hubRepoId);
    test.skip(!managed, "no loop with a hub repository is registered: nothing to open the Releases tab of");
    await page.goto(`/repos/${encodeURIComponent(managed!.clientId)}/releases`);
    await expect(page.getByRole("navigation", { name: "Repository sections" }).getByRole("link", { name: "Releases" })).toHaveAttribute("aria-current", "page");
    await expect(page.getByRole("button", { name: "Retry loading releases" })).toHaveCount(0);
    await expect(page.getByRole("status", { name: "Loading releases…" })).toHaveCount(0);
    await expectAccessible(page, testInfo, "live-releases");
    await snap(page, testInfo, "live-releases");
  });

  test("streams release-pipeline, approvals and release-train events to a native EventSource", async ({ page, problems }, testInfo) => {
    test.skip(READONLY, "HUBUI_LIVE_READONLY=1: the journey that writes to the hub is skipped");
    await signIn(page, problems);
    const repos = ((await (await page.request.get("/api/v1/repos")).json()) as HubRepoList).repos ?? [];
    test.skip(repos.length === 0, "the hub has no repositories to plan a release for");
    const repo = repos[0].hubRepoId;
    const repoPath = `/api/v1/repos/${encodeURIComponent(repo)}`;

    // Watch the Releases tab update live when a loop on the repository is registered.
    const clients = ((await (await page.request.get("/api/v1/clients")).json()) as ClientList).clients ?? [];
    const client = clients.find((c) => c.hubRepoId === repo);
    if (client) await page.goto(`/repos/${encodeURIComponent(client.clientId)}/releases`);

    await page.evaluate(
      () =>
        new Promise<void>((resolve, reject) => {
          const w = window as unknown as { __liveEvents: { kind: string; hubRepoId: string }[] };
          w.__liveEvents = [];
          const es = new EventSource("/api/v1/events");
          for (const kind of ["release-pipeline", "approvals", "release-train"]) {
            es.addEventListener(kind, (msg) => w.__liveEvents.push({ kind, hubRepoId: JSON.parse((msg as MessageEvent<string>).data).hubRepoId }));
          }
          es.onopen = () => resolve();
          setTimeout(() => reject(new Error("the event stream did not open")), 10_000);
        }),
    );
    const seen = (kind: string) =>
      page.evaluate(
        ([k, r]) => (window as unknown as { __liveEvents: { kind: string; hubRepoId: string }[] }).__liveEvents.filter((e) => e.kind === k && e.hubRepoId === r).length,
        [kind, repo] as const,
      );
    const send = (method: string, url: string, body: unknown) =>
      page.evaluate(
        async ([m, u, b]) => {
          const r = await fetch(u, { method: m, credentials: "same-origin", headers: { "Content-Type": "application/json" }, body: JSON.stringify(b) });
          return { status: r.status, body: (await r.json().catch(() => null)) as unknown };
        },
        [method, url, body] as const,
      );

    const planId = `rc-smoke-${testInfo.project.name}-${Date.now()}`;
    const created = await send("POST", `${repoPath}/release-plans`, { planId, title: "feat: rc smoke probe", headRef: "rc-smoke/probe" });
    expect(created.status, JSON.stringify(created.body)).toBe(201);
    const plan = created.body as ReleasePlanCreateResult;
    try {
      expect(plan.trainKind).toBe("batchable");
      expect(plan.state).toBe("awaiting_plan_approval");
      await expect.poll(() => seen("release-pipeline")).toBeGreaterThan(0);
      await expect.poll(() => seen("approvals")).toBeGreaterThan(0);
      if (client) {
        await expect(page.getByRole("region", { name: new RegExp(`Release plan ${planId}`) })).toBeVisible();
        await expectAccessible(page, testInfo, "live-releases-plan");
        await snap(page, testInfo, "live-releases-plan");
      }
    } finally {
      // Rejecting the card cancels the throwaway plan.
      const before = await seen("release-pipeline");
      const rejected = await send("POST", `/api/v1/approvals/${encodeURIComponent(plan.planApprovalId ?? "")}/decide`, { decision: "reject", note: "rc smoke cleanup" });
      expect(rejected.status, JSON.stringify(rejected.body)).toBe(200);
      await expect.poll(() => seen("release-pipeline")).toBeGreaterThan(before);
    }

    const train = (await (await page.request.get(`${repoPath}/release-train`)).json()) as ReleaseTrainView;
    const held = await send("POST", `${repoPath}/release-train/holds`, { deployHold: train.deployHold });
    expect(held.status, JSON.stringify(held.body)).toBe(200);
    await expect.poll(() => seen("release-train")).toBeGreaterThan(0);
  });
});
