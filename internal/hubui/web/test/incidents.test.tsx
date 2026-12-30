// The repository Incidents tab (check health strip, runner-offline banner,
// blast-radius grouped incident list, timeline drawer, Resolve, Suppress and
// Run check with their role refusal, live `incidents` refresh) and the
// incident-remediate approval card among the pending approvals.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { retryPolicy } from "../src/api";
import { HubContext, hubReducer, initialHubState, type HubState } from "../src/hub";
import { groupIncidents, Incidents } from "../src/screens/Incidents";
import { RepoPage } from "../src/screens/RepoPage";
import { ServerApprovals } from "../src/screens/Supervisors";
import { client, repoState } from "./fixtures";
import type {
  IncidentActionView,
  IncidentCheckView,
  IncidentDetail,
  IncidentEventView,
  IncidentView,
  ServerApproval,
  WatcherRunnerView,
} from "../src/types";

const defaultDelays = retryPolicy.delaysMs;

beforeEach(() => {
  retryPolicy.delaysMs = [0, 0, 0];
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  retryPolicy.delaysMs = defaultDelays;
});

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

const REPO = "/api/v1/repos/org%2Fapp";

const incident = (over: Partial<IncidentView> = {}): IncidentView => ({
  incidentId: "inc-root",
  hubRepoId: "org/app",
  fingerprint: "probe:prowlarr_health",
  source: "patrol",
  sourceKind: "probe",
  service: "prowlarr",
  checkName: "prowlarr_health",
  severity: "sev2",
  status: "open",
  title: "Prowlarr indexers are failing",
  summary: "3 of 5 indexers report errors",
  occurrenceCount: 2,
  resolvedCount: 0,
  remediationAttempts: 0,
  firstSeenAt: "2026-05-01T10:00:00Z",
  lastSeenAt: "2026-05-01T11:00:00Z",
  updatedAt: "2026-05-01T11:00:00Z",
  ...over,
});

const childIncident = () =>
  incident({
    incidentId: "inc-child",
    fingerprint: "probe:sonarr_queue",
    parentIncidentId: "inc-root",
    service: "sonarr",
    checkName: "sonarr_queue",
    severity: "sev3",
    title: "Sonarr queue is stalled",
    summary: "12 items waiting on indexers",
  });

const runnerOffline = () =>
  incident({
    incidentId: "inc-self",
    fingerprint: "self:runner-offline:k8s",
    source: "self_monitor",
    sourceKind: "self",
    service: "watcher",
    checkName: "",
    severity: "sev1",
    title: "No watcher runner with tags [k8s] connected for 6m0s",
    summary: "checks without a runner: k8s_flux_vso_health",
  });

const check = (over: Partial<IncidentCheckView> = {}): IncidentCheckView => ({
  checkRunId: "run-1",
  checkName: "prowlarr_health",
  plugin: "http",
  runnerClientId: "runner-01",
  status: "failing",
  severity: "sev2",
  consecutiveFailures: 3,
  incidentId: "inc-root",
  durationMs: 412,
  summary: "GET /api/v1/health: 3 indexer errors",
  evidence: {},
  checkedAt: "2026-05-01T11:00:00Z",
  ...over,
});

const runner = (over: Partial<WatcherRunnerView> = {}): WatcherRunnerView => ({
  clientId: "runner-01",
  mode: "runner",
  repoName: "org/app",
  host: "watch-01",
  plugins: ["http"],
  tags: ["lan"],
  maxConcurrent: 4,
  activeJobs: 0,
  connectedAt: "2026-05-01T09:00:00Z",
  ...over,
});

const event = (over: Partial<IncidentEventView>): IncidentEventView => ({
  eventId: "ev",
  kind: "detected",
  actor: "watcher",
  summary: "",
  detail: {},
  occurredAt: "2026-05-01T10:00:00Z",
  ...over,
});

const action = (over: Partial<IncidentActionView> = {}): IncidentActionView => ({
  actionId: "act-1",
  playbook: "prowlarr_sync",
  plugin: "http",
  targetRef: "prowlarr",
  tier: 1,
  status: "failed",
  preCheckOk: true,
  postVerifyOk: false,
  actor: "admin@example.com",
  error: "post-verify: 2 indexers still failing",
  params: { forceSync: true },
  result: {},
  startedAt: "2026-05-01T10:30:00Z",
  completedAt: "2026-05-01T10:31:00Z",
  ...over,
});

const detail = (over: Partial<IncidentDetail> = {}): IncidentDetail => ({
  incident: incident({
    postmortemBeadId: "app-pm7",
    beadId: "app-t2",
    runbookRef: "https://runbooks.example.com/prowlarr",
    diagnosis: "Indexer API keys rotated at 09:55.",
    evidence: {
      recent_changes: [
        { source: "hub", kind: "deploy", name: "media", revision: "a1b2c3d", summary: "deploy soak passed", timestamp: "2026-05-01T09:50:00Z" },
        { source: "k8s", kind: "vso_rotation", name: "prowlarr-keys", namespace: "media", summary: "VSO rotated the secret", timestamp: "2026-05-01T09:55:00Z" },
      ],
      probe: { status: 503 },
    },
  }),
  events: [
    event({ eventId: "e1", kind: "detected", summary: "prowlarr_health failed 3 times", occurredAt: "2026-05-01T10:00:00Z" }),
    event({ eventId: "e2", kind: "change_correlated", summary: "2 recent changes", occurredAt: "2026-05-01T10:01:00Z" }),
    event({ eventId: "e3", kind: "escalated", summary: "Tier 2 bead app-t2", occurredAt: "2026-05-01T10:32:00Z" }),
  ],
  actions: [action()],
  children: [childIncident()],
  ...over,
});

interface Hub {
  checks: IncidentCheckView[];
  incidents: IncidentView[];
  self: IncidentView[];
  runners: WatcherRunnerView[];
  detail: IncidentDetail;
  posts: Record<string, (body: unknown) => Response>;
}

/** A hub answering the incident routes from h; posts override the POST answers. */
function stubIncidentHub(h: Partial<Hub> = {}) {
  const hub: Hub = {
    checks: [check(), check({ checkRunId: "run-2", checkName: "qbittorrent_tunnel", status: "suppressed", consecutiveFailures: 0, incidentId: "", suppressedBy: "tevel-maint:vpn-swap", summary: "maintenance window" }), check({ checkRunId: "run-3", checkName: "disk_runway", status: "ok", consecutiveFailures: 0, incidentId: "", summary: "40 days of runway" })],
    incidents: [incident(), childIncident()],
    self: [],
    runners: [runner({ repoName: "Org/App" }), runner({ clientId: "runner-other", repoName: "org/other", host: "elsewhere" })],
    detail: detail(),
    posts: {},
    ...h,
  };
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    const [path, qs = ""] = url.split("?");
    if (method === "POST") {
      const handler = hub.posts[path];
      const body = init?.body ? JSON.parse(String(init.body)) : undefined;
      return handler ? handler(body) : json({ error: "not-found", message: "no" }, 404);
    }
    const q = new URLSearchParams(qs);
    if (path === `${REPO}/watcher/checks`) return json({ hubRepoId: "org/app", checks: hub.checks });
    if (path === "/api/v1/watcher/runners") return json({ runners: hub.runners });
    if (path === `${REPO}/incidents`) {
      if (q.get("sourceKind") === "self" && q.get("active") === "true" && !q.get("status")) {
        return json({ hubRepoId: "org/app", incidents: hub.self });
      }
      const list = hub.incidents.filter(
        (i) =>
          (!q.get("status") || i.status === q.get("status")) &&
          (!q.get("sourceKind") || i.sourceKind === q.get("sourceKind")) &&
          (!q.get("service") || i.service === q.get("service")),
      );
      return json({ hubRepoId: "org/app", incidents: list });
    }
    if (path.startsWith(`${REPO}/incidents/`)) {
      const id = decodeURIComponent(path.slice(`${REPO}/incidents/`.length));
      if (id === hub.detail.incident.incidentId) return json(hub.detail);
      const known = [...hub.incidents, ...hub.self].find((i) => i.incidentId === id);
      return known
        ? json({ incident: known, events: [], actions: [], children: [] })
        : json({ error: "incident-not-found", message: "no such incident" }, 404);
    }
    return json({ error: "not-found", message: "no" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return { hub, fetchMock };
}

const incidentCalls = (fetchMock: ReturnType<typeof vi.fn>) =>
  fetchMock.mock.calls
    .map(([u, init]) => ({ url: String(u), method: (init as RequestInit | undefined)?.method ?? "GET" }))
    .filter((c) => c.method === "GET" && c.url.startsWith(`${REPO}/incidents?`) && !c.url.includes("sourceKind=self"));

function renderIncidents(state: Partial<HubState> = {}, hubRepoId = "org/app") {
  const value: HubState = {
    ...initialHubState,
    connected: true,
    hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
    ...state,
  };
  const ui = (v: HubState) => (
    <HubContext.Provider value={v}>
      <Incidents hubRepoId={hubRepoId} repoName="org/app" />
    </HubContext.Provider>
  );
  const view = render(ui(value));
  return {
    ...view,
    rerenderHub(next: Partial<HubState>) {
      view.rerender(ui({ ...value, ...next }));
    },
  };
}

const checkCard = (name: string) => screen.getByRole("heading", { name }).closest("li")!;

describe("Incidents tab", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub dashboard Incidents tab and incident-remediate approval cards
  it("shows check health, the runner-offline alert and blast-radius groups, and refreshes them on incidents events", async () => {
    const { hub, fetchMock } = stubIncidentHub({ self: [runnerOffline()] });
    const view = renderIncidents({ incidentsVersion: { "org/app": 0 } });

    // The check health strip: status, failure streak, maintenance suppression, runners of this repository only.
    const failing = await screen.findByRole("heading", { name: "prowlarr_health" });
    const card = failing.closest("li")!;
    expect(card.textContent).toContain("Failing");
    expect(card.textContent).toContain("3 failures in a row");
    expect(card.textContent).toContain("GET /api/v1/health: 3 indexer errors");
    const suppressed = checkCard("qbittorrent_tunnel");
    expect(suppressed.textContent).toContain("Maintenance");
    expect(suppressed.textContent).toContain("Suppressed by tevel-maint:vpn-swap");
    expect(screen.getByRole("region", { name: /^Check health/ }).textContent).toContain("1 runner connected");
    expect(screen.getByRole("region", { name: /^Check health/ }).textContent).toContain("1 ok · 1 failing · 1 suppressed");

    // The runner-offline banner is an alert naming the runner group and the checks it starves.
    const banner = screen.getByRole("alert");
    expect(banner.textContent).toContain("Watcher runner offline");
    expect(banner.textContent).toContain("No watcher runner with tags [k8s] connected for 6m0s");
    expect(banner.textContent).toContain("checks without a runner: k8s_flux_vso_health");

    // The child sits under its root in a blast-radius list.
    const list = await screen.findByRole("list", { name: "Incidents" });
    const radius = within(list).getByRole("list", { name: "Blast radius of Prowlarr indexers are failing" });
    expect(within(radius).getByText("Sonarr queue is stalled")).toBeTruthy();
    expect(list.textContent).toContain("Root of 1 linked");
    // The default view asks only for active incidents.
    expect(Object.fromEntries(new URLSearchParams(incidentCalls(fetchMock)[0].url.split("?")[1]))).toEqual({ active: "true" });

    // A new incident and check run arrive: the incidents event refreshes every view without a reload.
    hub.incidents = [incident({ incidentId: "inc-new", title: "qBittorrent tunnel is down", service: "qbittorrent", severity: "sev1" }), ...hub.incidents];
    hub.checks = hub.checks.map((c) => (c.checkName === "prowlarr_health" ? { ...c, status: "ok", consecutiveFailures: 0, summary: "all indexers healthy" } : c));
    hub.self = [];
    view.rerenderHub({ incidentsVersion: { "org/app": 1 } });
    expect(await screen.findByText("qBittorrent tunnel is down")).toBeTruthy();
    await waitFor(() => expect(checkCard("prowlarr_health").textContent).toContain("all indexers healthy"));
    await waitFor(() => expect(screen.queryByRole("alert")).toBeNull());

    // Another repository's incidents event changes nothing.
    const calls = fetchMock.mock.calls.length;
    view.rerenderHub({ incidentsVersion: { "org/app": 1, "org/other": 4 } });
    expect(fetchMock.mock.calls.length).toBe(calls);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub dashboard Incidents tab and incident-remediate approval cards
  it("keeps a grandchild of a multi-level blast radius under its top-most root and pills only a circuit still open", async () => {
    const hour = 3_600_000;
    stubIncidentHub({
      incidents: [
        incident({ incidentId: "inc-pg", title: "Postgres is down", service: "postgres", checkName: "postgres_up" }),
        incident({ parentIncidentId: "inc-pg", circuitOpenUntil: new Date(Date.now() + 12 * hour).toISOString() }),
        { ...childIncident(), circuitOpenUntil: new Date(Date.now() - hour).toISOString() },
      ],
    });
    renderIncidents();
    const list = await screen.findByRole("list", { name: "Incidents" });
    const radius = within(list).getByRole("list", { name: "Blast radius of Postgres is down" });
    // sonarr -> prowlarr -> postgres: the grandchild is listed, not dropped.
    expect(within(radius).getByText("Prowlarr indexers are failing")).toBeTruthy();
    expect(within(radius).getByText("Sonarr queue is stalled")).toBeTruthy();
    expect(list.textContent).toContain("Root of 2 linked");
    // The open circuit says when it closes; the expired one is not shown as open.
    const pills = within(list).getAllByText(/Circuit open/);
    expect(pills).toHaveLength(1);
    expect(pills[0].textContent).toMatch(/^Circuit open, closes in 1[12]h \d+m$/);
    expect(pills[0].closest("li")!.textContent).toContain("Prowlarr indexers are failing");
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub dashboard Incidents tab and incident-remediate approval cards
  it("groups a parent cycle once, under the member listed first", () => {
    const a = incident({ incidentId: "a", parentIncidentId: "b" });
    const b = incident({ incidentId: "b", parentIncidentId: "a" });
    expect(groupIncidents([a, b])).toEqual([{ root: a, children: [b] }]);
  });

  it("filters incidents through the hub's query parameters and clears the filters", async () => {
    const { fetchMock } = stubIncidentHub({
      incidents: [incident(), incident({ incidentId: "inc-old", status: "resolved", title: "Radarr was down", service: "radarr", sourceKind: "webhook" })],
    });
    renderIncidents();
    expect(await screen.findByText("Prowlarr indexers are failing")).toBeTruthy();

    fireEvent.change(screen.getByLabelText("Filter by status"), { target: { value: "resolved" } });
    fireEvent.change(screen.getByLabelText("Filter by source"), { target: { value: "webhook" } });
    fireEvent.change(screen.getByLabelText("Filter by service"), { target: { value: " radarr " } });
    expect(await screen.findByText("Radarr was down")).toBeTruthy();
    await waitFor(() => expect(screen.queryByText("Prowlarr indexers are failing")).toBeNull());
    const last = incidentCalls(fetchMock).at(-1)!;
    expect(Object.fromEntries(new URLSearchParams(last.url.split("?")[1]))).toEqual({
      status: "resolved",
      sourceKind: "webhook",
      service: "radarr",
    });

    fireEvent.change(screen.getByLabelText("Filter by service"), { target: { value: "sonarr" } });
    expect(await screen.findByText("No incident matches the current filters.")).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "Clear filters" }));
    expect(await screen.findByText("Prowlarr indexers are failing")).toBeTruthy();
    expect((screen.getByLabelText("Filter by status") as HTMLSelectElement).value).toBe("active");
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub dashboard Incidents tab and incident-remediate approval cards
  it("opens a timeline drawer with correlated recent changes, beads, the blast radius and the merged event and action timeline", async () => {
    stubIncidentHub();
    renderIncidents();
    const list = await screen.findByRole("list", { name: "Incidents" });
    const trigger = within(list).getByRole("button", { name: "Timeline for Prowlarr indexers are failing" });
    fireEvent.click(trigger);

    const drawer = await screen.findByRole("dialog", { name: "Prowlarr indexers are failing" });
    const changes = await within(drawer).findByRole("list", { name: "Correlated recent changes" });
    const changeRows = within(changes).getAllByRole("listitem");
    // Newest first: the VSO rotation (09:55) before the deploy (09:50).
    expect(changeRows[0].textContent).toContain("media/prowlarr-keys");
    expect(changeRows[0].textContent).toContain("VSO rotated the secret");
    expect(changeRows[1].textContent).toContain("media @ a1b2c3d");
    expect(drawer.textContent).toContain("Postmortem bead");
    expect(drawer.textContent).toContain("app-pm7");
    expect(drawer.textContent).toContain("app-t2");
    expect(drawer.textContent).toContain("Indexer API keys rotated at 09:55.");
    expect(within(drawer).getByRole("link", { name: /runbooks\.example\.com\/prowlarr/ }).getAttribute("href")).toBe(
      "https://runbooks.example.com/prowlarr",
    );

    // The event and action timeline, newest first, with the Tier 1 outcome.
    const steps = within(within(drawer).getByRole("list", { name: "Incident timeline" })).getAllByRole("listitem");
    expect(steps).toHaveLength(4);
    ["Escalated to Tier 2", "Tier 1 prowlarr_sync", "Recent changes correlated", "Detected"].forEach((label, n) =>
      expect(steps[n].textContent).toContain(label),
    );
    expect(steps[1].textContent).toContain("Pre-check passed");
    expect(steps[1].textContent).toContain("Post-verify failed");
    expect(steps[1].textContent).toContain("post-verify: 2 indexers still failing");

    // A linked child opens in place, and its root is one click back.
    const radius = within(drawer).getByRole("list", { name: "Linked incidents" });
    fireEvent.click(within(radius).getByRole("button", { name: "View Sonarr queue is stalled" }));
    const child = await screen.findByRole("dialog", { name: "Sonarr queue is stalled" });
    expect(child.textContent).toContain("Part of the blast radius of inc-root");
    fireEvent.click(within(child).getByRole("button", { name: "Open root incident" }));
    expect(await screen.findByRole("dialog", { name: "Prowlarr indexers are failing" })).toBeTruthy();

    fireEvent.click(screen.getByRole("button", { name: "Close incident timeline" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(document.activeElement).toBe(trigger);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub dashboard Incidents tab and incident-remediate approval cards
  it("resolves and suppresses with an audited note and runs a check now", async () => {
    const sent: Record<string, unknown[]> = {};
    const record = (path: string, reply: () => Response) => (body: unknown) => {
      (sent[path] ??= []).push(body);
      return reply();
    };
    const { hub } = stubIncidentHub();
    hub.posts = {
      [`${REPO}/incidents/inc-root/resolve`]: record(`${REPO}/incidents/inc-root/resolve`, () => {
        hub.incidents = hub.incidents.filter((i) => i.incidentId !== "inc-root");
        return json(incident({ status: "resolved" }));
      }),
      [`${REPO}/incidents/inc-child/suppress`]: record(`${REPO}/incidents/inc-child/suppress`, () =>
        json(childIncident()),
      ),
      [`${REPO}/watcher/run-check`]: record(`${REPO}/watcher/run-check`, () =>
        json({ hubRepoId: "org/app", check: "prowlarr_health", status: "dispatched" }, 202),
      ),
    };
    renderIncidents();
    const list = await screen.findByRole("list", { name: "Incidents" });

    fireEvent.click(within(list).getByRole("button", { name: "Suppress Sonarr queue is stalled" }));
    let dialog = await screen.findByRole("alertdialog", { name: "Suppress this incident?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Suppress incident" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(sent[`${REPO}/incidents/inc-child/suppress`]).toEqual([{}]);

    fireEvent.click(within(list).getByRole("button", { name: "Resolve Prowlarr indexers are failing" }));
    dialog = await screen.findByRole("alertdialog", { name: "Resolve this incident?" });
    fireEvent.change(within(dialog).getByLabelText(/Note/), { target: { value: "keys re-synced by hand" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Resolve incident" }));
    await waitFor(() => expect(screen.queryByText("Prowlarr indexers are failing")).toBeNull());
    expect(sent[`${REPO}/incidents/inc-root/resolve`]).toEqual([{ note: "keys re-synced by hand" }]);

    fireEvent.click(within(checkCard("prowlarr_health")).getByRole("button", { name: "Run check prowlarr_health" }));
    await waitFor(() => expect(checkCard("prowlarr_health").textContent).toContain("Dispatched: the result arrives as a new check run."));
    expect(sent[`${REPO}/watcher/run-check`]).toEqual([{ check: "prowlarr_health" }]);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub dashboard Incidents tab and incident-remediate approval cards
  it("turns the operator controls off once the hub refuses the role, and shows other refusals inline", async () => {
    const { hub } = stubIncidentHub();
    hub.posts = {
      [`${REPO}/watcher/run-check`]: () => json({ error: "no-runner", message: "no connected watcher runner matches the check" }, 503),
    };
    renderIncidents();
    const run = await screen.findByRole("button", { name: "Run check prowlarr_health" });

    // A 503 no-runner is the action's own error; the controls stay on.
    fireEvent.click(run);
    expect(await within(checkCard("prowlarr_health")).findByRole("alert")).toHaveProperty(
      "textContent",
      "no-runner: no connected watcher runner matches the check",
    );
    expect((run as HTMLButtonElement).disabled).toBe(false);

    hub.posts = {
      [`${REPO}/watcher/run-check`]: () => json({ error: "forbidden-role", message: "the viewer role cannot use this route" }, 403),
    };
    fireEvent.click(run);
    expect(await screen.findByText(/need the operator or admin role for this repository/)).toBeTruthy();
    expect(checkCard("prowlarr_health").textContent).toContain("forbidden-role: the viewer role cannot use this route");
    const list = screen.getByRole("list", { name: "Incidents" });
    for (const name of ["Run check prowlarr_health", "Run check disk_runway"]) {
      expect((screen.getByRole("button", { name }) as HTMLButtonElement).disabled).toBe(true);
    }
    expect((within(list).getByRole("button", { name: "Resolve Prowlarr indexers are failing" }) as HTMLButtonElement).disabled).toBe(true);
    expect((within(list).getByRole("button", { name: "Suppress Prowlarr indexers are failing" }) as HTMLButtonElement).disabled).toBe(true);
    // Reads stay available.
    expect((within(list).getByRole("button", { name: "Timeline for Prowlarr indexers are failing" }) as HTMLButtonElement).disabled).toBe(false);
  });

  it("explains a standalone loop, a hub without the incident API, a quiet repository and a failed load", async () => {
    const standalone = vi.fn();
    vi.stubGlobal("fetch", standalone);
    renderIncidents({}, "");
    expect(screen.getByText(/This loop is standalone/)).toBeTruthy();
    expect(standalone).not.toHaveBeenCalled();
    cleanup();

    vi.stubGlobal("fetch", vi.fn(async () => json({ error: "not-found", message: "404 page not found" }, 404)));
    renderIncidents();
    expect(await screen.findByText("This hub does not serve the incident API (HTTP 404).")).toBeTruthy();
    expect(screen.queryByRole("alert")).toBeNull();
    cleanup();

    stubIncidentHub({ checks: [], incidents: [], runners: [] });
    renderIncidents();
    expect(await screen.findByText("No patrol check has reported for this repository yet.")).toBeTruthy();
    expect(screen.getByText(/No active incident/)).toBeTruthy();
    expect(screen.getByText("No watcher runner connected")).toBeTruthy();
    cleanup();

    let down = true;
    const healthy = stubIncidentHub({ checks: [], incidents: [] }).fetchMock.getMockImplementation()!;
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => (down ? Promise.reject(new TypeError("Hub unreachable")) : healthy(url, init))),
    );
    renderIncidents();
    const retry = await screen.findByRole("button", { name: "Retry loading incidents" });
    expect(await screen.findByRole("button", { name: "Retry loading patrol checks" })).toBeTruthy();
    down = false;
    fireEvent.click(retry);
    fireEvent.click(screen.getByRole("button", { name: "Retry loading patrol checks" }));
    expect(await screen.findByText(/No active incident/)).toBeTruthy();
    expect(await screen.findByText("No patrol check has reported for this repository yet.")).toBeTruthy();
  });

  it("is a repository tab, and an incidents event bumps only its repository's version", async () => {
    expect(hubReducer(initialHubState, { type: "incidents", data: { hubRepoId: "org/app" } }).incidentsVersion).toEqual({ "org/app": 1 });

    stubIncidentHub();
    const fetchMock = vi.mocked(fetch);
    const base = fetchMock.getMockImplementation()!;
    fetchMock.mockImplementation(async (url, init) => {
      const u = String(url);
      if (u.endsWith("/release-train")) {
        return json({ hubRepoId: "org/app", mode: "patch-only", lastMajorTag: "", deployHold: false, releaseHold: false, holdReason: "", promptApprovalId: "", updatedBy: "", updatedAt: "", forgeConfigured: false });
      }
      if (u.endsWith("/drains")) return json({ hubRepoId: "org/app", drains: [] });
      return base(u, init);
    });
    render(
      <HubContext.Provider
        value={{
          ...initialHubState,
          connected: true,
          hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
          clients: [client({ repoName: "org/app", hubRepoId: "org/app", mode: "worker" })],
          states: { c1: repoState() },
        }}
      >
        <RepoPage clientId="c1" tab="incidents" />
      </HubContext.Provider>,
    );
    expect(screen.getByRole("link", { name: "Incidents" }).getAttribute("aria-current")).toBe("page");
    expect(await screen.findByText("Prowlarr indexers are failing")).toBeTruthy();
  });
});

const remediateCard = (over: Partial<ServerApproval> = {}): ServerApproval => ({
  approvalId: "appr-rem-1",
  hubRepoId: "org/app",
  kind: "incident-remediate",
  targetRef: "inc-root:prowlarr_sync:1",
  summary: "Run Tier 1 prowlarr_sync for prowlarr: Prowlarr indexers are failing",
  details: {
    incident_id: "inc-root",
    playbook: "prowlarr_sync",
    attempt: 1,
    action: "arr_command",
    plugin: "http",
    params: { forceSync: true, command: "ApplicationIndexerSync" },
    runbook_ref: "https://runbooks.example.com/prowlarr",
    severity: "sev2",
    service: "prowlarr",
    recent_changes: 2,
  },
  status: "pending",
  decidedBy: "",
  decisionNote: "",
  createdAt: "2026-05-01T11:00:00Z",
  ...over,
});

const deployCard: ServerApproval = {
  approvalId: "release-pr-1",
  hubRepoId: "org/app",
  kind: "release-pr-merge",
  targetRef: "#40",
  summary: "Merge Release Please PR #40 (web 2.0.0)",
  details: { repo: "org/app", pr_number: 40, head_sha: "abcdef0123456789", url: "https://github.com/org/app/pull/40", bump_kind: "minor" },
  status: "pending",
  decidedBy: "",
  decisionNote: "",
  createdAt: "2026-05-01T10:00:00Z",
};

describe("incident-remediate approval cards", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub dashboard Incidents tab and incident-remediate approval cards
  it("lists the card beside the PR cards with its playbook details and decides it through the decide endpoint", async () => {
    let approvals: ServerApproval[] = [deployCard, remediateCard()];
    const decided: { url: string; body: unknown }[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string, init?: RequestInit) => {
        if (url.startsWith("/api/v1/approvals?")) return json({ approvals });
        if (url.endsWith("/decide")) {
          decided.push({ url, body: JSON.parse(String(init?.body)) });
          if (decided.length === 1) {
            return json({ error: "step-up-required", message: "approving needs a sign-in within the last 15m0s" }, 403);
          }
          approvals = approvals.filter((a) => a.approvalId !== "appr-rem-1");
          return json({ ...remediateCard(), status: "rejected" });
        }
        return json({ error: "not-found", message: "no" }, 404);
      }),
    );
    render(
      <HubContext.Provider
        value={{ ...initialHubState, connected: true, clients: [client({ hubRepoId: "org/app", repoName: "org/app", mode: "worker" })] }}
      >
        <ServerApprovals />
      </HubContext.Provider>,
    );

    const card = (await screen.findByText(/Run Tier 1 prowlarr_sync for prowlarr/)).closest("article")!;
    expect(screen.getByText(/Merge Release Please PR #40/).closest("article")).not.toBe(card);
    for (const text of ["incident-remediate", "Serviceprowlarr", "Severity: SEV2", "Playbookprowlarr_sync", "Actionarr_command via http", "Attempt1", "Incidentinc-root", "Recent changes2"]) {
      expect(card.textContent).toContain(text);
    }
    const params = within(card).getByText("Allowlisted parameters").parentElement!;
    expect(params.textContent).toContain("commandApplicationIndexerSync");
    expect(params.textContent).toContain("forceSynctrue");
    expect(within(card).getByRole("link", { name: /runbooks\.example\.com/ }).getAttribute("href")).toBe("https://runbooks.example.com/prowlarr");
    expect(within(card).getByRole("link", { name: /Open in Incidents/ }).getAttribute("href")).toBe("/repos/c1/incidents");
    expect(card.textContent).toContain("needs the admin role and a recent sign-in");

    // Approving without a recent sign-in is refused with a way to sign in again.
    fireEvent.click(within(card).getByRole("button", { name: "Approve" }));
    const refusal = await within(card).findByRole("alert");
    expect(within(refusal).getByRole("link", { name: /Sign in again/ })).toBeTruthy();

    fireEvent.change(within(card).getByLabelText("Note for appr-rem-1"), { target: { value: "fix the keys first" } });
    fireEvent.click(within(card).getByRole("button", { name: "Reject" }));
    await waitFor(() => expect(screen.queryByText(/Run Tier 1 prowlarr_sync/)).toBeNull());
    expect(decided).toEqual([
      { url: "/api/v1/approvals/appr-rem-1/decide", body: { decision: "approve", note: "" } },
      { url: "/api/v1/approvals/appr-rem-1/decide", body: { decision: "reject", note: "fix the keys first" } },
    ]);
    expect(screen.getByText(/Merge Release Please PR #40/)).toBeTruthy();
  });

  it("leaves a card whose details name no incident and playbook without playbook facts", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () => json({ approvals: [remediateCard({ details: { playbook: "x" } })] })),
    );
    render(
      <HubContext.Provider value={{ ...initialHubState, connected: true }}>
        <ServerApprovals />
      </HubContext.Provider>,
    );
    const card = (await screen.findByText(/Run Tier 1 prowlarr_sync/)).closest("article")!;
    expect(within(card).queryByText("Playbook")).toBeNull();
    expect(within(card).queryByText("The playbook runs without parameters.")).toBeNull();
    expect(within(card).getByRole("button", { name: "Approve" })).toBeTruthy();
  });
});
