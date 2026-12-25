// REST-backed panels recover from transient load failures (a proxy restart, a
// dropped connection) without a page refresh: through an inline Retry and by
// re-fetching when the hub event stream reconnects.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { retryPolicy } from "../src/api";
import { HubContext, initialHubState, type HubState } from "../src/hub";
import { Overview } from "../src/screens/Overview";
import { RepoPage } from "../src/screens/RepoPage";
import { Supervisors } from "../src/screens/Supervisors";
import { Terminals } from "../src/screens/Terminals";
import { client, repoState } from "./fixtures";

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });
const networkError = () => Promise.reject(new TypeError("NetworkError when attempting to fetch resource."));

/** Stubs fetch: while down() holds, every GET fails like an unreachable hub. */
function stubHub(routes: Record<string, () => unknown>, down: () => boolean) {
  const fetchMock = vi.fn(async (url: string, _init?: RequestInit) => {
    if (down()) return networkError();
    const path = url.split("?")[0];
    return path in routes ? json(routes[path]()) : json({ error: "not-found", message: "no" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

const hub = (over: Partial<HubState> = {}): HubState => ({
  ...initialHubState,
  connected: true,
  hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
  ...over,
});

/** Renders ui under a hub state that a test can later replace (e.g. after a reconnect). */
function renderWith(ui: ReactNode, state: HubState) {
  const view = render(<HubContext.Provider value={state}>{ui}</HubContext.Provider>);
  return (next: HubState) => view.rerender(<HubContext.Provider value={next}>{ui}</HubContext.Provider>);
}

const defaultDelays = retryPolicy.delaysMs;

beforeEach(() => {
  retryPolicy.delaysMs = [0, 0, 0];
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  retryPolicy.delaysMs = defaultDelays;
});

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
  forgeConfigured: false,
};

describe("ReleaseTrainPanel", () => {
  const worker = client({ repoName: "org/app", hubRepoId: "org/app", mode: "worker" });
  const routes = {
    "/api/v1/repos/org%2Fapp/release-train": () => train,
  };

  it("offers Retry when the first load fails and recovers on it", async () => {
    let down = true;
    const fetchMock = stubHub(routes, () => down);
    renderWith(<RepoPage clientId="c1" tab="" />, hub({ clients: [worker], states: { c1: repoState() } }));

    expect((await screen.findByRole("alert")).textContent).toBe(
      "Release train: network: NetworkError when attempting to fetch resource.",
    );
    // Each read was retried with backoff before giving up.
    expect(fetchMock.mock.calls.filter(([u]) => u.endsWith("/release-train"))).toHaveLength(4);

    down = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry loading release train" }));
    expect(await screen.findByText("Patch-only (default)")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("re-fetches when the event stream reconnects", async () => {
    let down = true;
    stubHub(routes, () => down);
    const state = hub({ clients: [worker], states: { c1: repoState() } });
    const rerender = renderWith(<RepoPage clientId="c1" tab="" />, state);
    await screen.findByRole("alert");

    down = false;
    rerender({ ...state, reconnectVersion: 1 });
    expect(await screen.findByText("Patch-only (default)")).toBeTruthy();
  });

  it("aborts its in-flight loads (release train, deploy authorization, release owner, CI deploy jobs, release PRs and shared drains) when it unmounts", async () => {
    const signals: AbortSignal[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn((_url: string, init?: RequestInit) => {
        if (init?.signal) signals.push(init.signal);
        return new Promise<Response>(() => {});
      }),
    );
    const view = render(
      <HubContext.Provider value={hub({ clients: [worker], states: { c1: repoState() } })}>
        <RepoPage clientId="c1" tab="" />
      </HubContext.Provider>,
    );
    await waitFor(() => expect(signals).toHaveLength(6));

    view.unmount();
    expect(signals.every((s) => s.aborted)).toBe(true);
  });
});

describe("Worker-mode Closed & drains", () => {
  it("offers Retry when the shared drains fail to load and recovers on it", async () => {
    let down = true;
    stubHub(
      {
        "/api/v1/repos/org%2Fapp/release-train": () => train,
        "/api/v1/repos/org%2Fapp/drains": () => ({ hubRepoId: "org/app", drains: [] }),
      },
      () => down,
    );
    const worker = client({ repoName: "org/app", hubRepoId: "org/app", mode: "worker" });
    renderWith(<RepoPage clientId="c1" tab="drains" />, hub({ clients: [worker], states: { c1: repoState() } }));

    expect(screen.getByRole("status").textContent).toBe("Loading shared drains…");
    expect(await screen.findByRole("button", { name: "Retry loading shared drains" })).toBeTruthy();

    down = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry loading shared drains" }));
    expect(await screen.findByText("No shared drain: nothing is dispatched for this repository.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Retry loading shared drains" })).toBeNull();
  });
});

describe("SharedRepos", () => {
  it("offers Retry on a load failure and re-fetches when the event stream reconnects", async () => {
    let down = true;
    const routes = {
      "/api/v1/repos": () => ({ repos: [{ hubRepoId: "org/app", repoName: "org/app", tracker: { ok: true, error: "" } }] }),
      "/api/v1/leases": () => ({ leases: [] }),
      "/api/v1/repos/org%2Fapp/drains": () => ({ hubRepoId: "org/app", drains: [] }),
    };
    stubHub(routes, () => down);
    const state = hub();
    const rerender = renderWith(<Overview />, state);

    expect((await screen.findByRole("alert")).textContent).toContain("Shared repositories: network:");
    expect(screen.getByRole("button", { name: "Retry loading shared repositories" })).toBeTruthy();

    down = false;
    rerender({ ...state, reconnectVersion: 1 });
    expect(await screen.findByText("No shared drain: nothing is dispatched for this repository.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Retry loading shared repositories" })).toBeNull();
  });
});

describe("Supervisors approvals and audit log", () => {
  it("retry independently, and both re-fetch when the event stream reconnects", async () => {
    let down = true;
    const routes = {
      "/api/v1/approvals": () => ({ approvals: [] }),
      "/api/v1/audit": () => ({ entries: [] }),
    };
    const fetchMock = stubHub(routes, () => down);
    const state = hub();
    const rerender = renderWith(<Supervisors />, state);

    await waitFor(() => expect(screen.getAllByRole("alert")).toHaveLength(2));
    down = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry loading pending approvals" }));
    expect(await screen.findByText("No approvals are waiting on you.")).toBeTruthy();
    expect(screen.getAllByRole("alert")).toHaveLength(1);
    fireEvent.click(screen.getByRole("button", { name: "Retry loading the audit log" }));
    expect(await screen.findByText("No audited actions match.")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();

    const before = fetchMock.mock.calls.length;
    rerender({ ...state, reconnectVersion: 1 });
    await waitFor(() => {
      const after = fetchMock.mock.calls.slice(before).map(([u]) => u.split("?")[0]);
      expect(after.sort()).toEqual(["/api/v1/approvals", "/api/v1/audit", "/api/v1/release-prs"]);
    });
  });
});

describe("ClientTerminals", () => {
  it("offers Retry when listing fails and re-lists when the event stream reconnects", async () => {
    let down = true;
    let terminals = [{ id: "t1", name: "scratch", machine: "m1", cwd: "/src", state: "live" }];
    const routes = {
      "/api/v1/clients/c1/terminals": () => ({
        machines: [{ id: "m1", name: "m1", local: true, reachable: true }],
        terminals,
      }),
    };
    stubHub(routes, () => down);
    const state = hub({ clients: [client({ repoName: "org/app" })] });
    const rerender = renderWith(<Terminals />, state);

    expect((await screen.findByRole("alert")).textContent).toContain("network:");
    down = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry loading terminals of org/app" }));
    expect(await screen.findByText("scratch")).toBeTruthy();

    terminals = [...terminals, { id: "t2", name: "build", machine: "m1", cwd: "/src", state: "live" }];
    rerender({ ...state, reconnectVersion: 1 });
    expect(await screen.findByText("build")).toBeTruthy();
  });
});
