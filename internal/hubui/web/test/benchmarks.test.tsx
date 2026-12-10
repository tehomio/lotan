import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { HubContext, initialHubState } from "../src/hub";
import { RepoPage } from "../src/screens/RepoPage";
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

function mockHub() {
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
        summary: summary("snap-1", "snapshot", "keep"),
        arms: [
          arm({ arm: "bare", passRate: 0.5, meanUsd: 0.01, paretoOptimal: true }),
          arm({ arm: "full", passRate: 0.8, meanUsd: 0.05, paretoOptimal: true }),
          arm({ arm: "wasteful", passRate: 0.4, meanUsd: 0.09 }),
        ],
        tasks: [],
      };
    } else if (u.pathname.endsWith("/benchmarks/compare")) {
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
  it("lists baselines and runs, then shows the arm table and Pareto chart for the newest snapshot", async () => {
    mockHub();
    const { container } = renderTab();

    await waitFor(() => expect(screen.getByRole("heading", { name: /Arm comparison/ })).toBeTruthy());
    expect(screen.getByRole("heading", { name: /Golden baselines/ })).toBeTruthy();
    expect(screen.getByRole("heading", { name: /Local run history/ })).toBeTruthy();
    expect(screen.getByText("keep")).toBeTruthy();
    expect(screen.getAllByText("run-more").length).toBeGreaterThan(0);

    const table = screen.getAllByRole("table")[0];
    const full = within(table).getByText("full").closest("tr")!;
    expect(full.textContent).toContain("80.0%");
    expect(full.textContent).toContain("[49.0%–94.0%]");
    expect(full.textContent).toContain("$0.0500");
    expect(within(full).getByText("Pareto")).toBeTruthy();
    expect(within(within(table).getByText("wasteful").closest("tr")!).queryByText("Pareto")).toBeNull();

    const svg = container.querySelector("svg.pareto-chart")!;
    expect(svg.querySelectorAll("circle").length).toBe(3);
    expect(svg.querySelector("polyline.frontier")?.getAttribute("stroke-dasharray")).toBeTruthy();
    expect(svg.textContent).toContain("full: pass rate 80.0%");
  });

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

    const calls = fetchMock.mock.calls as [string, RequestInit | undefined][];
    expect(calls.some(([u]) => u === "/api/v1/clients/c1/benchmarks/compare?base=snap-1&head=run-1")).toBe(true);
    expect(calls.every(([, init]) => (init?.method ?? "GET") === "GET")).toBe(true);
    expect(screen.queryAllByRole("button").every((b) => b.getAttribute("aria-label")?.startsWith("View "))).toBe(true);
  });
});
