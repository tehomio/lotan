import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { HubContext, initialHubState } from "../src/hub";
import { RepoPage } from "../src/screens/RepoPage";
import { placeLabels, segmentBoxes, type LabelRequest } from "../src/screens/Benchmarks";
import { client, repoState } from "./fixtures";
import type { BenchArmSummary, BenchCompareResult } from "../src/types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const arm = (over: Partial<BenchArmSummary>): BenchArmSummary => ({
  arm: "a",
  trials: 10,
  valid: 10,
  passed: 8,
  passRate: 0.8,
  wilsonLo: 0.49,
  wilsonHi: 0.94,
  passAtK: 0.9,
  passPowK: 0.6,
  meanTokens: 12000,
  meanUsd: 0.05,
  usdKnown: true,
  meanWallMs: 2500,
  meanCacheHitRatio: 0.4,
  paretoOptimal: false,
  ...over,
});

const summary = (id: string, source: string, verdict: string) => ({
  id,
  source,
  datasetId: "lotan",
  datasetVersion: "1",
  gitSha: "abcdef0123456789",
  createdAt: "2026-01-01T00:00:00Z",
  harness: "shachar",
  model: "model-x",
  tier: "t1",
  matrix: "ablation",
  repeats: 3,
  status: "",
  verdict,
  verdictReason: "",
});

const compare: BenchCompareResult = {
  baseId: "snap-1",
  headId: "run-1",
  verdict: "reject",
  verdictReason: "head regressed on 1 task",
  signTestP: 0.0312,
  armDeltas: [
    {
      arm: "full",
      basePassRate: 0.8,
      headPassRate: 0.6,
      passRateDelta: -0.2,
      passPowKDelta: -0.1,
      meanTokensDelta: 500,
      meanUsdDelta: 0.01,
      usdKnown: true,
      basePareto: true,
      headPareto: false,
    },
  ],
  taskDeltas: [
    { taskId: "task-bad", arm: "full", basePassRate: 1, headPassRate: 0, delta: -1 },
    { taskId: "task-good", arm: "full", basePassRate: 0, headPassRate: 1, delta: 1 },
  ],
  datasetId: "lotan",
  arm: "full",
  onlyBase: [],
  onlyHead: [],
  wins: 1,
  losses: 5,
  ties: 2,
};

function mockHub({
  arms,
  harnessVersion,
  onCompare,
}: {
  arms?: BenchArmSummary[];
  harnessVersion?: string;
  /** Answers a compare request; the default answers with `compare`. */
  onCompare?: (u: URL) => Response;
} = {}) {
  const fetchMock = vi.fn(async (url: string, _init?: RequestInit) => {
    const u = new URL(url, "http://hub");
    let body: unknown = {};
    if (u.pathname.endsWith("/benchmarks")) {
      body = {
        snapshots: [{ ...summary("snap-1", "snapshot", "keep"), verdictReason: "" }],
        runs: [summary("run-1", "run", "run-more")],
      };
    } else if (u.pathname.endsWith("/benchmarks/runs/snap-1")) {
      body = {
        summary: { ...summary("snap-1", "snapshot", "keep"), ...(harnessVersion && { harnessVersion }) },
        arms: arms ?? [
          arm({ arm: "bare", passRate: 0.5, meanUsd: 0.01, paretoOptimal: true }),
          arm({ arm: "full", passRate: 0.8, meanUsd: 0.05, paretoOptimal: true }),
          arm({ arm: "wasteful", passRate: 0.4, meanUsd: 0.09 }),
        ],
        tasks: [],
      };
    } else if (u.pathname.endsWith("/benchmarks/compare")) {
      if (onCompare) return onCompare(u);
      body = compare;
    }
    return new Response(JSON.stringify(body), { status: 200 });
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

function renderTab() {
  return render(
    <HubContext.Provider
      value={{
        ...initialHubState,
        connected: true,
        clients: [client({ repoName: "tehomio/tevel" })],
        states: { c1: repoState() },
      }}
    >
      <RepoPage clientId="c1" tab="benchmarks" />
    </HubContext.Provider>,
  );
}

describe("Benchmarks tab", () => {
  // @spec-ref: openspec/specs/lotan/bench/spec.md#Read-Only Hub Inspection Relay & UI
  it("lists baselines and runs, then shows the arm table and Pareto chart for the newest snapshot", async () => {
    mockHub();
    renderTab();

    await waitFor(() => expect(screen.getByRole("heading", { name: /Arm comparison/ })).toBeTruthy());
    expect(screen.getByRole("heading", { name: /Golden baselines/ })).toBeTruthy();
    expect(screen.getByRole("heading", { name: /Local run history/ })).toBeTruthy();
    expect(screen.getByRole("button", { name: /^snap-1/ }).getAttribute("aria-current")).toBe("true");
    expect(screen.getByRole("button", { name: /^run-1/ }).getAttribute("aria-current")).toBeNull();
    expect(screen.getAllByText("keep").length).toBeGreaterThan(0);
    expect(screen.getAllByText("run-more").length).toBeGreaterThan(0);

    const table = screen.getByRole("table");
    const full = within(table).getByRole("rowheader", { name: /full/ }).closest("tr")!;
    expect(full.textContent).toContain("80.0%");
    expect(full.textContent).toContain("[49.0%–94.0%]");
    expect(full.textContent).toContain("$0.0500");
    expect(within(full).getAllByText("Pareto").length).toBeGreaterThan(0);
    const wasteful = within(table).getByRole("rowheader", { name: /wasteful/ }).closest("tr")!;
    expect(within(wasteful).queryByText("Pareto")).toBeNull();

    const chart = screen.getByRole("group", { name: /Pareto chart of pass rate against mean USD per trial/ });
    const points = within(chart).getAllByRole("img");
    expect(points.map((p) => p.getAttribute("aria-label"))).toEqual([
      "bare: pass rate 50.0%, $0.0100 per trial, Pareto-optimal",
      "full: pass rate 80.0%, $0.0500 per trial, Pareto-optimal",
      "wasteful: pass rate 40.0%, $0.0900 per trial",
    ]);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart
  it("inspects a point by focus or hover, in sync with the arm table, and moves between points by keyboard", async () => {
    mockHub({
      arms: [
        arm({ arm: "bare", passRate: 0.5, meanUsd: 0.01, paretoOptimal: true }),
        arm({ arm: "full", passRate: 0.8, meanUsd: 0.05, paretoOptimal: true }),
        arm({ arm: "wasteful", passRate: 0.4, meanUsd: 0.09 }),
      ],
    });
    renderTab();
    const chart = await screen.findByRole("group", { name: /Pareto chart/ });
    const point = (name: string) => within(chart).getByRole("img", { name: new RegExp(`^${name}:`) });
    const row = (name: string) => within(screen.getByRole("table")).getByRole("rowheader", { name: new RegExp(name) }).closest("tr")!;

    // One tab stop for the chart: the cheapest arm.
    expect(point("bare").getAttribute("tabindex")).toBe("0");
    expect(point("full").getAttribute("tabindex")).toBe("-1");
    expect(screen.queryByRole("tooltip")).toBeNull();

    act(() => point("bare").focus());
    expect(screen.getByRole("tooltip").textContent).toContain("bare");
    expect(screen.getByRole("tooltip").textContent).toContain("50.0%");
    expect(point("bare").getAttribute("aria-describedby")).toBe(screen.getByRole("tooltip").id);
    expect(row("bare").getAttribute("aria-current")).toBe("true");

    fireEvent.keyDown(point("bare"), { key: "ArrowRight" });
    expect(document.activeElement).toBe(point("full"));
    expect(screen.getByRole("tooltip").textContent).toContain("full");
    expect(row("full").getAttribute("aria-current")).toBe("true");
    expect(row("bare").getAttribute("aria-current")).toBeNull();

    fireEvent.keyDown(point("full"), { key: "End" });
    expect(document.activeElement).toBe(point("wasteful"));

    fireEvent.keyDown(point("wasteful"), { key: "Escape" });
    expect(screen.queryByRole("tooltip")).toBeNull();
    expect(row("wasteful").getAttribute("aria-current")).toBeNull();
    act(() => point("wasteful").blur());

    // Hovering a table row inspects the same arm in the chart.
    fireEvent.mouseEnter(row("full"));
    expect(screen.getByRole("tooltip").textContent).toContain("full");
    fireEvent.mouseLeave(row("full"));
    expect(screen.queryByRole("tooltip")).toBeNull();

    fireEvent.mouseEnter(point("wasteful"));
    expect(row("wasteful").getAttribute("aria-current")).toBe("true");
  });

  it("plots tokens when any arm lacks a USD cost", async () => {
    mockHub({
      arms: [arm({ arm: "a", meanTokens: 9000, usdKnown: false }), arm({ arm: "b", meanTokens: 15000, paretoOptimal: true })],
    });
    renderTab();
    const chart = await screen.findByRole("group", { name: /against mean tokens per trial/ });
    expect(within(chart).getByRole("img", { name: /^a:/ }).getAttribute("aria-label")).toBe(
      "a: pass rate 80.0%, 9,000 tokens per trial",
    );
  });

  it("shows median cost, cost per pass, efficiency and the harness version when the client reports them", async () => {
    mockHub({
      harnessVersion: "1.11.0",
      arms: [
        arm({
          arm: "bare",
          passRate: 0.5,
          meanUsd: 0.04,
          medianUsd: 0.01,
          medianTokens: 4000,
          medianKnown: true,
          costPerPassUsd: 0.02,
          costPerPassKnown: true,
          efficiencyPassRate: 0.75,
          efficiencyKnown: true,
          paretoOptimal: true,
        }),
        arm({ arm: "full", meanUsd: 0.09, medianUsd: 0.03, medianTokens: 9000, medianKnown: true, paretoOptimal: true }),
      ],
    });
    renderTab();

    await waitFor(() => expect(screen.getByText(/shachar 1\.11\.0 · tier t1/)).toBeTruthy());
    const table = screen.getByRole("table");
    expect(within(table).getByRole("columnheader", { name: "Median USD" })).toBeTruthy();
    const bare = within(table).getByRole("rowheader", { name: /bare/ }).closest("tr")!;
    expect(bare.textContent).toContain("$0.0100");
    expect(bare.textContent).not.toContain("$0.0400");
    expect(bare.textContent).toContain("$0.0200");
    expect(bare.textContent).toContain("75.0%");

    // Every arm knows its median, so the chart plots medians; the tooltip shows both.
    const chart = screen.getByRole("group", { name: /against median USD per trial/ });
    const point = within(chart).getByRole("img", { name: /^bare:/ });
    expect(point.getAttribute("aria-label")).toBe("bare: pass rate 50.0%, median $0.0100 per trial, Pareto-optimal");
    act(() => point.focus());
    const tip = screen.getByRole("tooltip").textContent!;
    expect(tip).toContain("Median cost$0.0100");
    expect(tip).toContain("Mean cost$0.0400");
    expect(tip).toContain("Cost / pass$0.0200");
  });

  it("falls back to mean cost and leaves cost per pass and efficiency unknown for a legacy run", async () => {
    mockHub({
      arms: [
        arm({ arm: "legacy", meanUsd: 0.04 }),
        arm({ arm: "new", meanUsd: 0.09, medianUsd: 0.03, medianKnown: true, paretoOptimal: true }),
      ],
    });
    renderTab();

    // One arm lacks a median, so the chart falls back to mean cost for all.
    const chart = await screen.findByRole("group", { name: /against mean USD per trial/ });
    expect(within(chart).getByRole("img", { name: /^new:/ }).getAttribute("aria-label")).toBe(
      "new: pass rate 80.0%, $0.0900 per trial, Pareto-optimal",
    );
    expect(screen.getByText(/shachar · tier t1/)).toBeTruthy();
    const table = screen.getByRole("table");
    const legacy = within(table).getByRole("rowheader", { name: /legacy/ }).closest("tr")!;
    expect(legacy.textContent).toContain("$0.0400 mean");
    expect(within(legacy).getAllByText("—")).toHaveLength(2);
  });

  // @spec-ref: openspec/specs/lotan/bench/spec.md#Read-Only Hub Inspection Relay & UI
  it("compares two picked entries and shows the verdict, regressions and improvements — read-only", async () => {
    const fetchMock = mockHub();
    renderTab();
    await waitFor(() => expect(screen.getByLabelText("Baseline")).toBeTruthy());

    fireEvent.change(screen.getByLabelText("Baseline"), { target: { value: "snapshot:snap-1" } });
    fireEvent.change(screen.getByLabelText("Candidate"), { target: { value: "run:run-1" } });

    await waitFor(() => expect(screen.getByRole("status").textContent).toContain("head regressed on 1 task"));
    expect(screen.getByRole("status").textContent).toContain("p = 0.0312");
    expect(screen.getByText("task-bad")).toBeTruthy();
    expect(screen.getByText("task-good")).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "Swap baseline and candidate" }));
    expect((screen.getByLabelText("Baseline") as HTMLSelectElement).value).toBe("run:run-1");
    expect((screen.getByLabelText("Candidate") as HTMLSelectElement).value).toBe("snapshot:snap-1");
    await waitFor(() =>
      expect(
        (fetchMock.mock.calls as [string][]).some(([u]) => u === "/api/v1/clients/c1/benchmarks/compare?base=run-1&head=snap-1"),
      ).toBe(true),
    );

    const calls = fetchMock.mock.calls as [string, RequestInit | undefined][];
    expect(calls.some(([u]) => u === "/api/v1/clients/c1/benchmarks/compare?base=snap-1&head=run-1")).toBe(true);
    expect(calls.every(([, init]) => (init?.method ?? "GET") === "GET")).toBe(true);
  });

  // Covers the non-fatal degradation half of the older-client 501 behavior
  // (the UI shows the server's error text inline; no client-authored upgrade
  // hint exists yet).
  // @spec-ref: openspec/specs/lotan/bench/spec.md#Read-Only Hub Inspection Relay & UI
  it("degrades inline on HTTP 501 from an older client", async () => {
    const fetchMock = vi.fn(async () =>
      new Response(JSON.stringify({ error: "unsupported", message: "unsupported request" }), { status: 501 }),
    );
    vi.stubGlobal("fetch", fetchMock);
    renderTab();

    expect((await screen.findByRole("alert")).textContent).toBe("unsupported: unsupported request");
    expect(screen.getByRole("heading", { level: 1 }).textContent).toContain("tehomio/tevel");
    expect(screen.getByRole("navigation", { name: "Repository sections" })).toBeTruthy();
  });
});

describe("Benchmarks compare across dataset versions", () => {
  const refusal = () =>
    new Response(
      JSON.stringify({
        error: "bad-request",
        message: 'compare: dataset version "2" of run-1 differs from "1" of snap-1; pass --allow-version-mismatch to compare anyway',
      }),
      { status: 400 },
    );

  async function pickPair() {
    renderTab();
    await waitFor(() => expect(screen.getByLabelText("Baseline")).toBeTruthy());
    fireEvent.change(screen.getByLabelText("Baseline"), { target: { value: "snapshot:snap-1" } });
    fireEvent.change(screen.getByLabelText("Candidate"), { target: { value: "run:run-1" } });
  }

  it("offers an opt-in retry after a version-mismatch refusal and shows the comparison's warning", async () => {
    const warned = { ...compare, baseDatasetVersion: "1", headDatasetVersion: "2", warning: "dataset version mismatch: snap-1 (1) vs run-1 (2)" };
    const fetchMock = mockHub({
      onCompare: (u) =>
        u.searchParams.get("allow_version_mismatch") === "true"
          ? new Response(JSON.stringify(warned), { status: 200 })
          : refusal(),
    });
    await pickPair();

    const retry = await screen.findByRole("button", { name: "Compare across dataset versions" });
    expect(screen.getByRole("alert").textContent).toContain("dataset version");
    fireEvent.click(retry);

    await waitFor(() => expect(screen.getByRole("status").textContent).toContain("Warning: dataset version mismatch: snap-1 (1) vs run-1 (2)"));
    expect(screen.getByRole("status").textContent).toContain("head regressed on 1 task");
    expect(screen.queryByRole("button", { name: "Compare across dataset versions" })).toBeNull();
    const urls = (fetchMock.mock.calls as [string][]).map(([u]) => u);
    expect(urls).toContain("/api/v1/clients/c1/benchmarks/compare?base=snap-1&head=run-1&allow_version_mismatch=true");

    // The opt-in covers that pair only: picking again asks without it.
    fireEvent.click(screen.getByRole("button", { name: "Swap baseline and candidate" }));
    expect(await screen.findByRole("button", { name: "Compare across dataset versions" })).toBeTruthy();
    expect((fetchMock.mock.calls as [string][]).map(([u]) => u)).toContain(
      "/api/v1/clients/c1/benchmarks/compare?base=run-1&head=snap-1",
    );
  });

  it("offers no cross-version retry for other compare failures", async () => {
    mockHub({
      onCompare: () =>
        new Response(JSON.stringify({ error: "bad-request", message: 'compare: dataset "x" of run-1 differs from dataset "lotan" of snap-1' }), {
          status: 400,
        }),
    });
    await pickPair();

    await waitFor(() => expect(screen.getByRole("alert").textContent).toContain('dataset "x"'));
    expect(screen.queryByRole("button", { name: "Compare across dataset versions" })).toBeNull();
  });
});

describe("placeLabels", () => {
  const intersects = (a: { x: number; y: number; w: number; h: number }, b: typeof a) =>
    a.x < b.x + b.w && b.x < a.x + a.w && a.y < b.y + b.h && b.y < a.y + a.h;

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart
  it("keeps crowded labels apart, off every point and inside the plot", () => {
    const bounds = { x: 50, y: 0, w: 550, h: 280 };
    const points: LabelRequest[] = [
      { id: "full", x: 300, y: 100, w: 32, h: 15 },
      { id: "full-cached", x: 304, y: 103, w: 80, h: 15 },
      { id: "full-no-skills", x: 298, y: 108, w: 100, h: 15 },
      { id: "bare", x: 306, y: 96, w: 32, h: 15 },
      { id: "edge", x: 596, y: 4, w: 32, h: 15 },
    ];
    const placed = placeLabels(points, bounds, 6);

    expect(placed.map((l) => l.id)).toEqual(points.map((p) => p.id));
    for (const [i, a] of placed.entries()) {
      expect(a.box.x).toBeGreaterThanOrEqual(bounds.x);
      expect(a.box.y).toBeGreaterThanOrEqual(bounds.y);
      expect(a.box.x + a.box.w).toBeLessThanOrEqual(bounds.x + bounds.w);
      expect(a.box.y + a.box.h).toBeLessThanOrEqual(bounds.y + bounds.h);
      for (const p of points) expect(intersects(a.box, { x: p.x - 6, y: p.y - 6, w: 12, h: 12 })).toBe(false);
      for (const b of placed.slice(i + 1)) expect(intersects(a.box, b.box), `${a.id} vs ${b.id}`).toBe(false);
    }
    // A label pushed away from its point is drawn with a leader line.
    expect(placed.some((l) => l.leader)).toBe(true);
  });

  it("still places labels off a frontier with coincident points", () => {
    // Two arms at the same cost and pass rate give a zero-length frontier segment.
    const bounds = { x: 50, y: 0, w: 550, h: 280 };
    const frontier = segmentBoxes([
      [100, 200],
      [100, 200],
      [300, 80],
    ]);
    expect(frontier.every((b) => Number.isFinite(b.x) && Number.isFinite(b.y))).toBe(true);
    const points: LabelRequest[] = [
      { id: "a", x: 100, y: 200, w: 40, h: 15 },
      { id: "b", x: 100, y: 200, w: 60, h: 15 },
      { id: "c", x: 300, y: 80, w: 40, h: 15 },
    ];
    const placed = placeLabels(points, bounds, 6, frontier);

    expect(placed.map((l) => l.id)).toEqual(points.map((p) => p.id));
    for (const [i, a] of placed.entries()) {
      expect(a.box.x).toBeGreaterThanOrEqual(bounds.x);
      expect(a.box.y).toBeGreaterThanOrEqual(bounds.y);
      expect(a.box.x + a.box.w).toBeLessThanOrEqual(bounds.x + bounds.w);
      expect(a.box.y + a.box.h).toBeLessThanOrEqual(bounds.y + bounds.h);
      for (const seg of frontier) expect(intersects(a.box, seg), `${a.id} on the frontier`).toBe(false);
      for (const b of placed.slice(i + 1)) expect(intersects(a.box, b.box), `${a.id} vs ${b.id}`).toBe(false);
    }
  });
});
