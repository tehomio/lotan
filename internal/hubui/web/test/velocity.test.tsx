import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { HubContext, hubReducer, initialHubState, type HubState } from "../src/hub";
import { RepoPage } from "../src/screens/RepoPage";
import { client, repoState } from "./fixtures";
import type { DevOpsRegression, DevOpsSeries, DevOpsSummary } from "../src/types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

const BASE = "/api/v1/repos/org%2Fapp/devops";

const summary = (over: Partial<DevOpsSummary> = {}): DevOpsSummary => ({
  hubRepoId: "org/app",
  window: "7d",
  generatedAt: "2026-01-01T00:00:00Z",
  hasData: true,
  runs: 3,
  wall: { p50Ms: 330_000, p90Ms: 400_000 },
  run: { p50Ms: 300_000, p90Ms: 372_000 },
  queue: { p50Ms: 30_000, p90Ms: 45_000 },
  cacheHitRatio: 0.82,
  rerunRate: 0.05,
  flakeRate: 0.01,
  flakeWasteMinutes: 12.5,
  topFlakes: [
    { suite: "unit", package: "internal/hub", name: "TestReconnect", executions: 40, flakyExecutions: 4, flakeRate: 0.1, wastedMinutes: 9 },
  ],
  openRegressions: 1,
  slos: [
    {
      indicator: "ci_wall",
      subject: "",
      samples: 3,
      insufficient: false,
      p50Ms: 300_000,
      p90Ms: 372_000,
      cacheHitRatio: 0,
      complianceRatio: 0.8,
      targetCompliance: 0.9,
      errorBudgetRemaining: 0,
      breached: true,
      reasons: ["p90"],
    },
  ],
  testExecutions: 400,
  flakyExecutions: 4,
  rerunWasteMinutes: 3,
  ...over,
});

const series = (kind: "ci_latency" | "ci_queue"): DevOpsSeries => ({
  hubRepoId: "org/app",
  kind,
  subject: "",
  window: "7d",
  hasData: true,
  points: [
    { at: "2025-12-29T00:00:00Z", runId: "r1", headSha: "aaaaaaa1111", value: 240_000 },
    { at: "2025-12-30T00:00:00Z", runId: "r2", headSha: "bbbbbbb2222", value: 250_000 },
    { at: "2025-12-31T00:00:00Z", runId: "r3", headSha: "ccccccc3333", value: 372_000 },
  ],
  changePoints:
    kind === "ci_latency"
      ? [
          {
            index: 2,
            regression: true,
            firstBadSha: "ccccccc3333",
            lastGoodSha: "bbbbbbb2222",
            firstBadRunId: "r3",
            firstBadAt: "2025-12-31T00:00:00Z",
            beforeMean: 245_000,
            afterMean: 372_000,
            deltaPct: 51.8,
            pValue: 0.001,
            severity: "critical",
            fingerprint: "fp-1",
          },
        ]
      : [],
});

const regression: DevOpsRegression = {
  regressionId: "g1",
  fingerprint: "fp-1",
  kind: "ci_latency",
  subject: "ci.yml",
  status: "open",
  severity: "critical",
  firstBadSha: "ccccccc3333",
  lastGoodSha: "bbbbbbb2222",
  firstBadRunId: "r3",
  beforeValue: 245_000,
  afterValue: 372_000,
  deltaPct: 51.8,
  pValue: 0.001,
  wastedMinutes: 6,
  beadId: "app-42",
  detectedAt: "2026-01-01T00:00:00Z",
  lastSeenAt: "2026-01-01T00:00:00Z",
  resolvedAt: null,
};

const train = {
  hubRepoId: "org/app",
  mode: "patch-only",
  lastMajorTag: "",
  deployHold: false,
  releaseHold: false,
  holdReason: "",
  promptApprovalId: "",
  updatedBy: "",
  updatedAt: "",
  forgeConfigured: true,
};

/** A fetch stub answering the devops routes with reply() and a quiet release train. */
function stubDevOps(reply: (path: string, q: URLSearchParams) => Response) {
  const fetchMock = vi.fn(async (url: string, _init?: RequestInit) => {
    const u = new URL(url, "http://hub");
    if (u.pathname.startsWith(BASE)) return reply(u.pathname.slice(BASE.length), u.searchParams);
    if (u.pathname === "/api/v1/repos/org%2Fapp/release-train") return json(train);
    return json({ error: "not-found", message: "no" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

const healthy = (over: Partial<DevOpsSummary> = {}) => (path: string, q: URLSearchParams) => {
  if (path === "/summary") return json(summary({ window: (q.get("window") ?? "7d") as DevOpsSummary["window"], ...over }));
  if (path === "/series") return json(series(q.get("kind") as "ci_latency" | "ci_queue"));
  return json({ hubRepoId: "org/app", hasData: true, regressions: [regression] });
};

function hubState(over: Partial<HubState> = {}): HubState {
  return {
    ...initialHubState,
    connected: true,
    clients: [client({ repoName: "org/app", hubRepoId: "org/app", mode: "worker" })],
    states: { c1: repoState() },
    ...over,
  };
}

function renderVelocity(state: HubState = hubState()) {
  const page = (s: HubState) => (
    <HubContext.Provider value={s}>
      <RepoPage clientId="c1" tab="velocity" />
    </HubContext.Provider>
  );
  const r = render(page(state));
  return { rerender: (s: HubState) => r.rerender(page(s)) };
}

describe("Velocity tab", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Read-only Velocity tab on Hub Web UI RepoPage
  it("shows SLO KPIs, trends with change points and a table fallback, regressions and flakes", async () => {
    const fetchMock = stubDevOps(healthy());
    renderVelocity();

    const kpis = await screen.findByRole("region", { name: "Velocity indicators" });
    expect(kpis.textContent).toContain("SLO compliance");
    expect(kpis.textContent).toContain("80.0%");
    expect(kpis.textContent).toContain("1 breached");
    expect(kpis.textContent).toContain("6m 12s");

    const chart = screen.getByRole("img", { name: "CI execution time" });
    expect(chart.textContent).toContain("Regression +51.8%");
    expect(chart.textContent).toContain("SLO breached");
    expect(screen.getByRole("list", { name: "CI execution time change points" }).textContent).toContain("Slower by 51.8%");

    fireEvent.click(screen.getByRole("button", { name: "Table view" }));
    expect(screen.getByRole("button", { name: "Table view" }).getAttribute("aria-pressed")).toBe("true");
    const table = within(screen.getByRole("region", { name: "CI execution time by run" })).getByRole("table");
    expect(within(table).getAllByRole("row")).toHaveLength(4);
    expect(within(table).getAllByRole("row")[1].textContent).toContain("Regression +51.8%");
    expect(screen.queryByRole("img", { name: "CI execution time" })).toBeNull();

    const regressions = screen.getByRole("table", { name: "Confirmed regressions, newest first" });
    expect(regressions.textContent).toContain("CI execution time");
    expect(regressions.textContent).toContain("app-42");
    expect(screen.getByRole("table", { name: "Top flaky tests by wasted time" }).textContent).toContain("TestReconnect");

    // Read-only: every request is a GET.
    expect(fetchMock.mock.calls.every(([, init]) => (init?.method ?? "GET") === "GET")).toBe(true);

    fireEvent.click(screen.getByRole("radio", { name: "30 days" }));
    await waitFor(() => expect(screen.getByText(/in the last 30 days/)).toBeTruthy());
    const windows = fetchMock.mock.calls.map(([u]) => new URL(u, "http://hub")).filter((u) => u.pathname === `${BASE}/summary`);
    expect(windows.map((u) => u.searchParams.get("window"))).toEqual(["7d", "30d"]);
  });

  it("re-fetches on a devops event for its repository only", async () => {
    const fetchMock = stubDevOps(healthy());
    const state = hubState();
    const { rerender } = renderVelocity(state);
    await screen.findByRole("img", { name: "CI execution time" });
    const summaries = () => fetchMock.mock.calls.filter(([u]) => u.startsWith(`${BASE}/summary`)).length;
    expect(summaries()).toBe(1);

    const other = hubReducer(state, { type: "devops", data: { hubRepoId: "org/other" } });
    rerender(other);
    const mine = hubReducer(other, { type: "devops", data: { hubRepoId: "org/app" } });
    rerender(mine);
    await waitFor(() => expect(summaries()).toBe(2));
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Read-only Velocity tab on Hub Web UI RepoPage
  it("shows 501 unsupported as an informational state, not an error", async () => {
    stubDevOps(() => json({ error: "unsupported", message: "no DevOps store is configured" }, 501));
    renderVelocity();

    expect(await screen.findByText("DevOps velocity is not enabled on this hub.")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    // The rest of the repository page keeps working.
    expect(screen.getByRole("navigation", { name: "Repository sections" })).toBeTruthy();
  });

  it("explains an empty window", async () => {
    stubDevOps((path, q) => {
      if (path === "/summary") return json(summary({ hasData: false, runs: 0, topFlakes: [], slos: [] }));
      if (path === "/series") return json({ ...series(q.get("kind") as "ci_latency"), hasData: false, points: [], changePoints: [] });
      return json({ hubRepoId: "org/app", hasData: false, regressions: [] });
    });
    renderVelocity();

    expect(await screen.findByText("No CI telemetry in the last 7 days.")).toBeTruthy();
    expect(screen.getByText("No confirmed regressions.")).toBeTruthy();
    expect(screen.queryByRole("img")).toBeNull();
  });

  it("shows a load error with Retry, and recovers on it", async () => {
    let failing = true;
    const ok = healthy();
    stubDevOps((path, q) => (failing ? json({ error: "internal", message: "store down" }, 500) : ok(path, q)));
    renderVelocity();

    expect((await screen.findByRole("alert")).textContent).toBe("Velocity: internal: store down");
    failing = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry loading velocity" }));
    expect(await screen.findByRole("img", { name: "CI execution time" })).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("explains that a standalone loop has no velocity", () => {
    const fetchMock = stubDevOps(healthy());
    renderVelocity(hubState({ clients: [client({ repoName: "org/app", hubRepoId: "", mode: "standalone" })] }));

    expect(screen.getByText(/This loop is standalone/)).toBeTruthy();
    expect(fetchMock.mock.calls.some(([u]) => u.includes("/devops/"))).toBe(false);
  });
});
