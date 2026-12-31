// @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub UI surfaces and manages repo-level blanket deploy authorization
// Repo-level blanket deploy authorization in the Hub UI: granting (presets,
// custom lifetimes, a confirmed no-expiry), revoking, the deploy-hold callout,
// the live countdown, and live reloads on deploy-auth and release-train events.
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { ReactNode } from "react";
import { DeployAuthBadge } from "../src/components/DeployAuthPanel";
import { HubContext, hubReducer, initialHubState, type HubState } from "../src/hub";
import { Overview } from "../src/screens/Overview";
import { RepoPage } from "../src/screens/RepoPage";
import { client, repoState } from "./fixtures";
import type { HubDeployAuthStatus, HubRepoInfo } from "../src/types";

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.unstubAllGlobals();
});

const REPO = "/api/v1/repos/org%2Fapp";
const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

function status(over: Partial<HubDeployAuthStatus> = {}): HubDeployAuthStatus {
  return {
    hubRepoId: "org/app",
    active: false,
    effective: false,
    status: "none",
    deployHold: false,
    holdReason: "",
    grant: null,
    revokedBy: "",
    revokedAt: "",
    revokeNote: "",
    evaluatedAt: new Date().toISOString(),
    ...over,
  };
}

const activeFor = (ms: number, over: Partial<HubDeployAuthStatus> = {}) =>
  status({
    active: true,
    effective: true,
    status: "active",
    grant: {
      grantId: "g-1",
      grantedBy: "ops",
      grantedAt: new Date().toISOString(),
      expiresAt: new Date(Date.now() + ms).toISOString(),
      noExpiry: false,
      note: "",
    },
    ...over,
  });

type Route = (init: RequestInit | undefined) => Response;

/** A fetch stub: "METHOD path" routes; anything else is a 404. */
function stubHub(routes: Record<string, Route>) {
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    const hit = routes[`${init?.method ?? "GET"} ${url.split("?")[0]}`];
    return hit ? hit(init) : json({ error: "not-found", message: "no" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

const sent = (fetchMock: ReturnType<typeof stubHub>, method: string) =>
  fetchMock.mock.calls
    .filter(([u, init]) => u === `${REPO}/deploy-auth` && (init?.method ?? "GET") === method)
    .map(([, init]) => (init?.body ? JSON.parse(String(init.body)) : undefined));

const hub = (over: Partial<HubState> = {}): HubState => ({
  ...initialHubState,
  connected: true,
  hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
  clients: [client({ repoName: "org/app", hubRepoId: "org/app", mode: "worker" })],
  states: { c1: repoState() },
  ...over,
});

function renderWith(ui: ReactNode, state: HubState) {
  const view = render(<HubContext.Provider value={state}>{ui}</HubContext.Provider>);
  return (next: HubState) => view.rerender(<HubContext.Provider value={next}>{ui}</HubContext.Provider>);
}

/** RepoPage over a stubbed deploy-auth whose GET answers current(). */
function renderRepo(current: () => HubDeployAuthStatus, routes: Record<string, Route> = {}) {
  const fetchMock = stubHub({ [`GET ${REPO}/deploy-auth`]: () => json(current()), ...routes });
  renderWith(<RepoPage clientId="c1" tab="" />, hub());
  return fetchMock;
}

const panel = () => screen.getByRole("region", { name: "Deploy authorization" });

async function openGrantForm() {
  fireEvent.click(await screen.findByRole("button", { name: "Grant deploy authorization for org/app" }));
  return screen.getByRole("form", { name: "Grant blanket deploy authorization for org/app" });
}

describe("DeployAuthPanel on RepoPage", () => {
  it("grants a 4h preset and then shows the active badge, countdown and Revoke", async () => {
    let current = status();
    const fetchMock = renderRepo(() => current, {
      [`PUT ${REPO}/deploy-auth`]: () => {
        current = activeFor(4 * 3600_000);
        return json(current);
      },
    });
    expect(await screen.findByText("Not authorized")).toBeTruthy();

    const form = await openGrantForm();
    fireEvent.click(within(form).getByRole("radio", { name: "4h" }));
    fireEvent.click(within(form).getByRole("button", { name: "Grant 4h" }));

    await waitFor(() => expect(within(panel()).getByText("Deploys authorized")).toBeTruthy());
    expect(sent(fetchMock, "PUT")).toEqual([{ duration: "4h" }]);
    expect(within(panel()).getByText(/^\d+h \d{2}m left$/)).toBeTruthy();
    expect(within(panel()).getByRole("button", { name: "Revoke deploy authorization for org/app" })).toBeTruthy();
    expect(screen.queryByRole("form", { name: /Grant blanket deploy authorization/ })).toBeNull();
  });

  it("refuses a malformed custom lifetime inline and sends a valid one with its note", async () => {
    const fetchMock = renderRepo(status, { [`PUT ${REPO}/deploy-auth`]: () => json(activeFor(9000_000)) });
    const form = await openGrantForm();
    fireEvent.click(within(form).getByRole("radio", { name: "Custom" }));
    const input = within(form).getByLabelText("Custom duration or expiry");

    fireEvent.change(input, { target: { value: "tomorrow" } });
    fireEvent.click(within(form).getByRole("button", { name: "Grant custom lifetime" }));
    expect(input.getAttribute("aria-invalid")).toBe("true");
    expect(within(form).getByText(/Use a duration such as 90m/)).toBeTruthy();
    expect(sent(fetchMock, "PUT")).toEqual([]);

    const future = new Date(Date.now() + 86_400_000).toISOString().replace(/\.\d+Z$/, "Z");
    fireEvent.change(input, { target: { value: future } });
    fireEvent.change(within(form).getByLabelText(/Note/), { target: { value: "release week" } });
    fireEvent.click(within(form).getByRole("button", { name: "Grant custom lifetime" }));
    await waitFor(() => expect(sent(fetchMock, "PUT")).toEqual([{ expiresAt: future, note: "release week" }]));
  });

  it("grants with no expiry only after an explicit confirmation", async () => {
    let current = status();
    const fetchMock = renderRepo(() => current, {
      [`PUT ${REPO}/deploy-auth`]: () => {
        current = status({
          active: true,
          effective: true,
          status: "active",
          grant: { grantId: "g-2", grantedBy: "ops", grantedAt: new Date().toISOString(), expiresAt: "", noExpiry: true, note: "" },
        });
        return json(current);
      },
    });
    const form = await openGrantForm();
    fireEvent.click(within(form).getByRole("radio", { name: "No expiry" }));
    const grant = within(form).getByRole("button", { name: "Grant with no expiry…" });

    fireEvent.click(grant);
    const dialog = screen.getByRole("alertdialog", { name: "Grant deploy authorization with no expiry?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(sent(fetchMock, "PUT")).toEqual([]);

    fireEvent.click(grant);
    fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Grant with no expiry" }));
    await waitFor(() => expect(within(panel()).getByText("No expiry")).toBeTruthy());
    expect(sent(fetchMock, "PUT")).toEqual([{ noExpiry: true }]);
  });

  it("revokes after confirmation, sending the note", async () => {
    let current = activeFor(3600_000);
    const fetchMock = renderRepo(() => current, {
      [`DELETE ${REPO}/deploy-auth`]: () => {
        current = status({ status: "revoked", grant: current.grant, revokedBy: "ops", revokedAt: new Date().toISOString() });
        return json(current);
      },
    });
    fireEvent.click(await screen.findByRole("button", { name: "Revoke deploy authorization for org/app" }));
    const dialog = screen.getByRole("alertdialog", { name: "Revoke the blanket deploy authorization?" });
    fireEvent.change(within(dialog).getByLabelText(/Note/), { target: { value: "incident open" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Revoke authorization" }));

    await waitFor(() => expect(within(panel()).getByText("Authorization revoked")).toBeTruthy());
    expect(sent(fetchMock, "DELETE")).toEqual([{ note: "incident open" }]);
    expect(within(panel()).queryByRole("button", { name: /Revoke deploy authorization/ })).toBeNull();
  });

  it("calls out a deploy hold over an active grant, with its reason", async () => {
    renderRepo(() => activeFor(3600_000, { effective: false, deployHold: true, holdReason: "incident 42" }));
    const note = await screen.findByRole("note", { name: "Blocked by deploy hold" });
    expect(note.textContent).toContain("incident 42");
    expect(within(panel()).getByText("Deploys authorized")).toBeTruthy();
  });
});

describe("DeployAuthBadge", () => {
  it("counts down live and reads expired once the grant runs out", () => {
    vi.useFakeTimers({ now: Date.parse("2026-05-01T12:00:00Z") });
    render(<DeployAuthBadge status={activeFor(90_000)} />);
    expect(screen.getByText("1m 30s left")).toBeTruthy();

    act(() => vi.advanceTimersByTime(30_000));
    expect(screen.getByText("1m 00s left")).toBeTruthy();

    act(() => vi.advanceTimersByTime(61_000));
    expect(screen.getByText("Authorization expired")).toBeTruthy();
    expect(screen.queryByText(/left$/)).toBeNull();
  });

  it("shows the deploy hold over an active grant", () => {
    render(<DeployAuthBadge status={activeFor(3600_000, { effective: false, deployHold: true })} />);
    expect(screen.getByText("Blocked by deploy hold")).toBeTruthy();
  });
});

describe("live updates", () => {
  it("bumps deployAuthVersion on deploy-auth and release-train events", () => {
    let s = hubReducer(initialHubState, { type: "deploy-auth", data: { hubRepoId: "org/app" } });
    expect(s.deployAuthVersion).toBe(1);
    s = hubReducer(s, { type: "release-train", data: { hubRepoId: "org/app" } });
    expect(s.deployAuthVersion).toBe(2);
    expect(s.releaseTrainVersion).toBe(1);
  });

  it("reloads the Overview's repository panels when deployAuthVersion changes", async () => {
    const repo = (deployAuth: HubDeployAuthStatus): HubRepoInfo => ({
      hubRepoId: "org/app",
      repoName: "org/app",
      doltHost: "dolt",
      doltPort: 3306,
      doltDatabase: "app",
      doltPrefix: "",
      gitRemoteUrl: "",
      defaultBranch: "main",
      configOverride: false,
      updatedAt: "",
      tracker: null,
      deployAuth,
    });
    let current = status();
    stubHub({
      "GET /api/v1/repos": () => json({ repos: [repo(current)] }),
      "GET /api/v1/leases": () => json({ leases: [] }),
      [`GET ${REPO}/drains`]: () => json({ hubRepoId: "org/app", drains: [] }),
    });
    const state = hub();
    const rerender = renderWith(<Overview />, state);
    expect(await screen.findByText("Not authorized")).toBeTruthy();

    current = activeFor(3600_000, { effective: false, deployHold: true });
    rerender({ ...state, deployAuthVersion: 1 });
    expect(await screen.findByRole("note", { name: "Blocked by deploy hold" })).toBeTruthy();
    expect(screen.getByText("Deploys authorized")).toBeTruthy();
  });
});
