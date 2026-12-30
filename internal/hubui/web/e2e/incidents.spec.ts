// The repository Incidents tab: the check health strip (failure streaks,
// maintenance suppression, Run check), the runner-offline alert banner, the
// blast-radius grouped incident list with its filters, the timeline drawer
// (recent changes, beads, children, events and actions), Resolve and Suppress
// behind confirmation, the role refusal that turns the controls off, live
// `incidents` events, and the standalone, 404, empty and error states; then
// the incident-remediate card among the pending approvals on /supervisors.
// Screen data lives here; builders come from ./fixtures. Runs in
// desktop/mobile x dark/light projects (playwright.config.ts).
import { before, client, expect, expectAccessible, repoState, snap, test, type HubMock, type MockRequest } from "./fixtures";
import type { Page, TestInfo } from "@playwright/test";
import path from "node:path";
import type {
  IncidentCheckView,
  IncidentDetail,
  IncidentView,
  ServerApproval,
  WatcherRunnerView,
} from "../src/types";

const REPO = "tehomio/tevel";
const REPO_PATH = `/api/v1/repos/${encodeURIComponent(REPO)}`;

type Sent = Record<string, unknown[]>;

function record(sent: Sent, req: MockRequest) {
  (sent[`${req.method} ${req.path}`] ??= []).push(req.body);
}

async function snapViewport(page: Page, testInfo: TestInfo, name: string) {
  const dir = path.join(path.dirname(testInfo.config.configFile ?? "."), "test-results", "screenshots");
  await page.screenshot({ path: path.join(dir, `${testInfo.project.name}-${name}.png`), animations: "disabled", caret: "hide" });
}

async function expectNoHorizontalScroll(page: Page) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow, "page does not scroll horizontally").toBeLessThanOrEqual(0);
}

function incident(over: Partial<IncidentView>): IncidentView {
  return {
    incidentId: "inc-prowlarr",
    hubRepoId: REPO,
    fingerprint: "probe:prowlarr_health",
    source: "patrol",
    sourceKind: "probe",
    service: "prowlarr",
    checkName: "prowlarr_health",
    severity: "sev2",
    status: "awaiting_approval",
    title: "Prowlarr indexers are failing",
    summary: "3 of 5 indexers report errors after the key rotation",
    approvalId: "appr-rem-01",
    occurrenceCount: 3,
    resolvedCount: 1,
    remediationAttempts: 1,
    firstSeenAt: before(2_700),
    lastSeenAt: before(120),
    updatedAt: before(120),
    ...over,
  };
}

// The Tier 1 circuit of the root stays open for 12 hours; the child's has closed again.
const ROOT = incident({ circuitOpenUntil: before(-43_200) });
const CHILD = incident({
  incidentId: "inc-sonarr",
  fingerprint: "probe:sonarr_queue",
  parentIncidentId: "inc-prowlarr",
  service: "sonarr",
  checkName: "sonarr_queue",
  severity: "sev3",
  status: "open",
  approvalId: "",
  title: "Sonarr import queue is stalled",
  summary: "12 downloads wait on indexers",
  occurrenceCount: 1,
  resolvedCount: 0,
  remediationAttempts: 0,
  circuitOpenUntil: before(3_600),
});
// A grandchild: overseerr -> sonarr -> prowlarr, listed under the top-most root.
const GRANDCHILD = incident({
  incidentId: "inc-overseerr",
  fingerprint: "probe:overseerr_requests",
  parentIncidentId: "inc-sonarr",
  service: "overseerr",
  checkName: "overseerr_requests",
  severity: "info",
  status: "open",
  approvalId: "",
  title: "Overseerr requests are not fulfilled",
  summary: "4 requests wait on the Sonarr queue",
  occurrenceCount: 1,
  resolvedCount: 0,
  remediationAttempts: 0,
});
const TUNNEL = incident({
  incidentId: "inc-tunnel",
  fingerprint: "probe:qbittorrent_tunnel",
  service: "qbittorrent01",
  checkName: "qbittorrent_tunnel",
  severity: "sev1",
  status: "escalated",
  approvalId: "",
  beadId: "tevel-vpn9",
  title: "qBittorrent VPN tunnel is down",
  summary: "openvpn reports AUTH_FAILED for 15 minutes",
  occurrenceCount: 1,
});
const OFFLINE = incident({
  incidentId: "inc-self",
  fingerprint: "self:runner-offline:k8s",
  source: "self_monitor",
  sourceKind: "self",
  service: "watcher",
  checkName: "",
  severity: "sev1",
  status: "open",
  approvalId: "",
  title: "No watcher runner with tags [k8s] connected for 6m0s",
  summary: "checks without a runner: k8s_flux_vso_health",
  occurrenceCount: 1,
  firstSeenAt: before(360),
});

function check(over: Partial<IncidentCheckView>): IncidentCheckView {
  return {
    checkRunId: "run-p",
    checkName: "prowlarr_health",
    plugin: "http",
    runnerClientId: "watch-lan-01",
    status: "failing",
    severity: "sev2",
    consecutiveFailures: 3,
    incidentId: "inc-prowlarr",
    durationMs: 412,
    summary: "GET /api/v1/health: 3 indexer errors",
    evidence: {},
    checkedAt: before(120),
    ...over,
  };
}

const CHECKS: IncidentCheckView[] = [
  check({}),
  check({
    checkRunId: "run-q",
    checkName: "qbittorrent_tunnel",
    plugin: "k8s",
    status: "suppressed",
    severity: "info",
    consecutiveFailures: 0,
    incidentId: "",
    suppressedBy: "tevel-maint:vpn-provider-swap",
    summary: "maintenance window until 14:00",
    checkedAt: before(300),
  }),
  check({
    checkRunId: "run-d",
    checkName: "capacity_runway_disks",
    plugin: "prometheus",
    status: "ok",
    severity: "info",
    consecutiveFailures: 0,
    incidentId: "",
    summary: "leviathan has 41 days of runway",
    durationMs: 88,
    checkedAt: before(60),
  }),
  check({
    checkRunId: "run-s",
    checkName: "sonarr_radarr_queue",
    plugin: "http",
    status: "degraded",
    severity: "sev3",
    consecutiveFailures: 1,
    incidentId: "inc-sonarr",
    summary: "12 items waiting",
    checkedAt: before(90),
  }),
];

const RUNNERS: WatcherRunnerView[] = [
  {
    clientId: "watch-lan-01",
    mode: "runner",
    repoName: REPO,
    host: "watch-lan-01",
    plugins: ["http", "prometheus"],
    tags: ["lan"],
    maxConcurrent: 4,
    activeJobs: 1,
    connectedAt: before(86_400),
  },
];

const DETAIL: IncidentDetail = {
  incident: {
    ...ROOT,
    runbookRef: "https://runbooks.tehom.io/prowlarr-indexers",
    postmortemBeadId: "tevel-pm42",
    diagnosis: "Indexer API keys rotated by VSO at 11:20; Prowlarr still holds the old keys.",
    evidence: {
      recent_changes: [
        { source: "k8s", kind: "vso_rotation", name: "prowlarr-indexer-keys", namespace: "media", summary: "VSO rotated the secret", timestamp: before(2_900) },
        { source: "hub", kind: "deploy", name: "media-stack", revision: "9f8e7d6", summary: "deploy soak passed", timestamp: before(3_400) },
      ],
    },
  },
  events: [
    { eventId: "e1", kind: "detected", actor: "watcher", summary: "prowlarr_health failed 3 times in a row", detail: {}, occurredAt: before(2_700) },
    { eventId: "e2", kind: "change_correlated", actor: "watcher", summary: "2 recent changes within 60m", detail: {}, occurredAt: before(2_690) },
    { eventId: "e3", kind: "correlated", actor: "watcher", summary: "sonarr_queue linked as blast radius", detail: {}, occurredAt: before(2_400) },
    { eventId: "e4", kind: "approval_requested", actor: "watcher", summary: "Tier 1 prowlarr_sync awaits approval", detail: {}, occurredAt: before(600) },
  ],
  actions: [
    {
      actionId: "a1",
      playbook: "prowlarr_sync",
      plugin: "http",
      targetRef: "prowlarr",
      tier: 1,
      status: "failed",
      preCheckOk: true,
      postVerifyOk: false,
      actor: "admin@tehom.io",
      error: "post-verify: 2 indexers still failing",
      params: { forceSync: true },
      result: {},
      startedAt: before(1_800),
      completedAt: before(1_740),
    },
    {
      actionId: "a2",
      playbook: "prowlarr_sync",
      plugin: "http",
      targetRef: "prowlarr",
      tier: 1,
      status: "pending_approval",
      approvalId: "appr-rem-01",
      actor: "watcher",
      params: { forceSync: true },
      result: {},
      startedAt: before(600),
    },
  ],
  children: [CHILD],
};

/** A worker loop on REPO with the incident ledger above; returns the mutable state and what was sent. */
function incidentsHub(hub: HubMock) {
  const state = { incidents: [ROOT, CHILD, GRANDCHILD, TUNNEL], self: [OFFLINE], checks: CHECKS };
  const sent: Sent = {};
  hub.clients = [client({ clientId: "c01", mode: "worker", hubRepoId: REPO, repoName: REPO })];
  hub.states = { c01: repoState() };
  hub
    .on("GET", `${REPO_PATH}/incidents`, (req) => {
      if (req.search.get("sourceKind") === "self" && req.search.get("active") === "true") {
        return { json: { hubRepoId: REPO, incidents: state.self } };
      }
      const status = req.search.get("status") ?? "";
      const active = req.search.get("active") === "true";
      const service = req.search.get("service") ?? "";
      const list = state.incidents.filter(
        (i) =>
          (!status || i.status === status) &&
          (!active || (i.status !== "resolved" && i.status !== "suppressed")) &&
          (!service || i.service === service),
      );
      return { json: { hubRepoId: REPO, incidents: list } };
    })
    .on("GET", new RegExp(`^${REPO_PATH.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}/incidents/([^/]+)$`), (req) => {
      const id = decodeURIComponent(req.path.split("/").pop()!);
      if (id === ROOT.incidentId) {
        const now = state.incidents.find((i) => i.incidentId === id) ?? ROOT;
        return { json: { ...DETAIL, incident: { ...DETAIL.incident, status: now.status } } };
      }
      const hit = [...state.incidents, ...state.self].find((i) => i.incidentId === id);
      return hit
        ? { json: { incident: hit, events: [], actions: [], children: [] } }
        : { status: 404, json: { error: "incident-not-found", message: "no such incident" } };
    })
    .on("GET", `${REPO_PATH}/watcher/checks`, () => ({ json: { hubRepoId: REPO, checks: state.checks } }))
    .on("GET", "/api/v1/watcher/runners", () => ({ json: { runners: RUNNERS } }));
  return { state, sent };
}

test.describe("incidents", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub dashboard Incidents tab and incident-remediate approval cards
  test("shows check health, the runner-offline alert, blast-radius groups and the timeline drawer, and follows incidents events", async ({ page, hub }, testInfo) => {
    const { state } = incidentsHub(hub);
    await page.goto("/repos/c01/incidents");

    await expect(page.getByRole("link", { name: "Incidents" })).toHaveAttribute("aria-current", "page");
    const banner = page.getByRole("alert").filter({ hasText: "Watcher runner offline" });
    await expect(banner).toContainText("No watcher runner with tags [k8s] connected for 6m0s");
    await expect(banner).toContainText("checks without a runner: k8s_flux_vso_health");

    const strip = page.getByRole("region", { name: /^Check health/ });
    await expect(strip).toContainText("1 runner connected");
    const prowlarr = strip.getByRole("listitem").filter({ has: page.getByRole("heading", { name: "prowlarr_health" }) });
    await expect(prowlarr).toContainText("Failing");
    await expect(prowlarr).toContainText("3 failures in a row");
    const tunnel = strip.getByRole("listitem").filter({ has: page.getByRole("heading", { name: "qbittorrent_tunnel" }) });
    await expect(tunnel).toContainText("Maintenance");
    await expect(tunnel).toContainText("Suppressed by tevel-maint:vpn-provider-swap");

    const list = page.getByRole("list", { name: "Incidents" });
    const radius = list.getByRole("list", { name: "Blast radius of Prowlarr indexers are failing" });
    await expect(radius).toContainText("Sonarr import queue is stalled");
    await expect(radius).toContainText("Overseerr requests are not fulfilled");
    await expect(list).toContainText("Root of 2 linked");
    // Only the circuit still open is pilled, with when it closes.
    await expect(list.getByText(/Circuit open/)).toHaveCount(1);
    await expect(list.getByText(/Circuit open/)).toHaveText("Circuit open, closes in 12h 0m");
    await expect(list).toContainText("A Tier 1 remediation waits on a person under Pending approvals.");
    await expect(list).toContainText("tevel-vpn9");

    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "incidents");
    await snap(page, testInfo, "incidents");

    // The timeline drawer: changes, beads, blast radius, events and actions; Escape returns focus.
    const trigger = list.getByRole("button", { name: "Timeline for Prowlarr indexers are failing" });
    await trigger.click();
    const drawer = page.getByRole("dialog", { name: "Prowlarr indexers are failing" });
    await expect(drawer.getByRole("list", { name: "Correlated recent changes" }).getByRole("listitem")).toHaveCount(2);
    await expect(drawer).toContainText("media/prowlarr-indexer-keys");
    await expect(drawer).toContainText("tevel-pm42");
    await expect(drawer.getByText("Circuit closes")).toBeVisible();
    await expect(drawer.getByText("in 12h 0m")).toBeVisible();
    await expect(drawer.getByRole("list", { name: "Incident timeline" }).getByRole("listitem")).toHaveCount(6);
    await expect(drawer).toContainText("post-verify: 2 indexers still failing");
    await expect(drawer.getByRole("list", { name: "Linked incidents" })).toContainText("Sonarr import queue is stalled");
    await expectAccessible(page, testInfo, "incidents-drawer");
    await snapViewport(page, testInfo, "incidents-drawer");
    await page.keyboard.press("Escape");
    await expect(drawer).toBeHidden();
    await expect(trigger).toBeFocused();

    // A runner reconnects and the tunnel recovers: the incidents event refreshes the tab live.
    state.self = [];
    state.incidents = [ROOT, CHILD];
    state.checks = CHECKS.map((c) => (c.checkName === "prowlarr_health" ? { ...c, status: "ok", consecutiveFailures: 0, summary: "all indexers healthy" } : c));
    await hub.emit(page, "incidents", { hubRepoId: REPO });
    await expect(banner).toHaveCount(0);
    await expect(page.getByText("qBittorrent VPN tunnel is down")).toHaveCount(0);
    await expect(prowlarr).toContainText("all indexers healthy");

    // Filters narrow the list on the hub.
    await page.getByLabel("Filter by service").fill("sonarr");
    await expect(list.getByText("Prowlarr indexers are failing")).toHaveCount(0);
    await expect(list).toContainText("Linked to a root incident");
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub dashboard Incidents tab and incident-remediate approval cards
  test("resolves and suppresses behind a confirmation, runs a check, and turns the controls off on a role refusal", async ({ page, hub }, testInfo) => {
    const { state, sent } = incidentsHub(hub);
    let role: "operator" | "viewer" = "operator";
    hub
      .on("POST", `${REPO_PATH}/incidents/inc-tunnel/resolve`, (req) => {
        record(sent, req);
        state.incidents = state.incidents.filter((i) => i.incidentId !== "inc-tunnel");
        return { json: { ...TUNNEL, status: "resolved" } };
      })
      .on("POST", `${REPO_PATH}/incidents/inc-sonarr/suppress`, (req) => {
        record(sent, req);
        state.incidents = state.incidents.map((i) => (i.incidentId === "inc-sonarr" ? { ...i, status: "suppressed", suppressedBy: "dashboard" } : i));
        return { json: { ...CHILD, status: "suppressed" } };
      })
      .on("POST", `${REPO_PATH}/watcher/run-check`, (req) => {
        record(sent, req);
        return role === "operator"
          ? { status: 202, json: { hubRepoId: REPO, check: "capacity_runway_disks", status: "dispatched" } }
          : { status: 403, json: { error: "forbidden-role", message: "the viewer role cannot use this route" } };
      });
    hub.allowConsole(/Failed to load resource: the server responded with a status of 403/);
    await page.goto("/repos/c01/incidents");
    const list = page.getByRole("list", { name: "Incidents" });

    await list.getByRole("button", { name: "Resolve qBittorrent VPN tunnel is down" }).click();
    const resolve = page.getByRole("alertdialog", { name: "Resolve this incident?" });
    await resolve.getByLabel(/Note/).fill("provider swap done");
    await expectAccessible(page, testInfo, "incidents-resolve");
    await snapViewport(page, testInfo, "incidents-resolve");
    await resolve.getByRole("button", { name: "Resolve incident" }).click();
    await expect(resolve).toBeHidden();
    await expect(list.getByText("qBittorrent VPN tunnel is down")).toHaveCount(0);
    expect(sent[`POST ${REPO_PATH}/incidents/inc-tunnel/resolve`]).toEqual([{ note: "provider swap done" }]);

    await list.getByRole("button", { name: "Suppress Sonarr import queue is stalled" }).click();
    await page.getByRole("alertdialog", { name: "Suppress this incident?" }).getByRole("button", { name: "Suppress incident" }).click();
    await expect(list.getByText("Sonarr import queue is stalled")).toHaveCount(0);
    expect(sent[`POST ${REPO_PATH}/incidents/inc-sonarr/suppress`]).toEqual([{}]);

    const disks = page.getByRole("region", { name: /^Check health/ }).getByRole("listitem").filter({ has: page.getByRole("heading", { name: "capacity_runway_disks" }) });
    await disks.getByRole("button", { name: "Run check capacity_runway_disks" }).click();
    await expect(disks).toContainText("Dispatched: the result arrives as a new check run.");
    expect(sent[`POST ${REPO_PATH}/watcher/run-check`]).toEqual([{ check: "capacity_runway_disks" }]);

    // The session's role changes to viewer: the hub's refusal turns every operator control off.
    role = "viewer";
    await disks.getByRole("button", { name: "Run check capacity_runway_disks" }).click();
    await expect(disks.getByRole("alert")).toHaveText("forbidden-role: the viewer role cannot use this route");
    await expect(page.getByText(/need the operator or admin role for this repository/)).toBeVisible();
    await expect(page.getByRole("button", { name: "Run check prowlarr_health" })).toBeDisabled();
    await expect(list.getByRole("button", { name: "Resolve Prowlarr indexers are failing" })).toBeDisabled();
    await expect(list.getByRole("button", { name: "Timeline for Prowlarr indexers are failing" })).toBeEnabled();
    await expectAccessible(page, testInfo, "incidents-refused");
  });

  test("explains a standalone loop, a hub without the incident API, a quiet repository and a failed load", async ({ page, hub }, testInfo) => {
    hub.clients = [client({ clientId: "c-solo", mode: "standalone", hubRepoId: "" })];
    hub.states = { "c-solo": repoState() };
    await page.goto("/repos/c-solo/incidents");
    await expect(page.getByText(/This loop is standalone/)).toBeVisible();
    await expectAccessible(page, testInfo, "incidents-standalone");

    // A quiet repository (the fixtures' default incident API).
    hub.clients = [client({ clientId: "c01", mode: "worker", hubRepoId: REPO, repoName: REPO })];
    hub.states = { c01: repoState() };
    await page.goto("/repos/c01/incidents");
    await expect(page.getByText("No patrol check has reported for this repository yet.")).toBeVisible();
    await expect(page.getByText(/No active incident/)).toBeVisible();
    await expect(page.getByText("No watcher runner connected")).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "incidents-empty");
    await snap(page, testInfo, "incidents-empty");

    // A hub that predates the incident API.
    hub.allowConsole(/Failed to load resource: the server responded with a status of 404/);
    hub
      .on("GET", `${REPO_PATH}/incidents`, { status: 404, json: { error: "not-found", message: "404 page not found" } })
      .on("GET", `${REPO_PATH}/watcher/checks`, { status: 404, json: { error: "not-found", message: "404 page not found" } });
    await page.goto("/repos/c01/incidents");
    await expect(page.getByText("This hub does not serve the incident API (HTTP 404).")).toBeVisible();
    await expectAccessible(page, testInfo, "incidents-404");

    // A failing hub, recovering on Retry.
    hub.allowConsole(/Failed to load resource: the server responded with a status of 500/);
    let fail = true;
    hub
      .on("GET", `${REPO_PATH}/incidents`, () =>
        fail ? { status: 500, json: { error: "internal", message: "db busy" } } : { json: { hubRepoId: REPO, incidents: [] } },
      )
      .on("GET", `${REPO_PATH}/watcher/checks`, () =>
        fail ? { status: 500, json: { error: "internal", message: "db busy" } } : { json: { hubRepoId: REPO, checks: [] } },
      );
    await page.goto("/repos/c01/incidents");
    await expect(page.getByRole("button", { name: "Retry loading incidents" })).toBeVisible();
    await expect(page.getByRole("button", { name: "Retry loading patrol checks" })).toBeVisible();
    await expectAccessible(page, testInfo, "incidents-error");
    fail = false;
    await page.getByRole("button", { name: "Retry loading incidents" }).click();
    await page.getByRole("button", { name: "Retry loading patrol checks" }).click();
    await expect(page.getByText(/No active incident/)).toBeVisible();
    await expect(page.getByText("No patrol check has reported for this repository yet.")).toBeVisible();
  });
});

test.describe("incident-remediate approvals", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub dashboard Incidents tab and incident-remediate approval cards
  test("lists the card beside a pull request card with its playbook details and decides it", async ({ page, hub }, testInfo) => {
    hub.clients = [client({ clientId: "c01", mode: "worker", hubRepoId: REPO, repoName: REPO })];
    hub.states = { c01: repoState() };
    const sent: Sent = {};
    let approvals: ServerApproval[] = [
      {
        approvalId: "release-pr-0123456789abcdef",
        hubRepoId: "tehomio/atlas",
        kind: "release-pr-merge",
        targetRef: "#71",
        summary: "Merge Release Please PR #71 (tiles 1.4.0)",
        details: {
          repo: "tehomio/atlas",
          pr_number: 71,
          head_sha: "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678",
          merge_method: "squash",
          component: "tiles",
          version: "1.4.0",
          bump_kind: "minor",
          url: "https://github.com/tehomio/atlas/pull/71",
          gate: "human-policy",
        },
        status: "pending",
        decidedBy: "",
        decisionNote: "",
        createdAt: before(900),
      },
      {
        approvalId: "appr-rem-01",
        hubRepoId: REPO,
        kind: "incident-remediate",
        targetRef: "inc-prowlarr:prowlarr_sync:2",
        summary: "Run Tier 1 prowlarr_sync for prowlarr: Prowlarr indexers are failing",
        details: {
          incident_id: "inc-prowlarr",
          playbook: "prowlarr_sync",
          attempt: 2,
          action: "arr_command",
          plugin: "http",
          params: { command: "ApplicationIndexerSync", forceSync: true },
          runbook_ref: "https://runbooks.tehom.io/prowlarr-indexers",
          severity: "sev2",
          service: "prowlarr",
          recent_changes: 2,
        },
        status: "pending",
        decidedBy: "",
        decisionNote: "",
        createdAt: before(600),
      },
    ];
    hub
      .on("GET", "/api/v1/approvals", () => ({ json: { approvals } }))
      .on("POST", /^\/api\/v1\/approvals\/[^/]+\/decide$/, (req) => {
        record(sent, req);
        const id = decodeURIComponent(req.path.split("/")[4]);
        const card = approvals.find((a) => a.approvalId === id)!;
        approvals = approvals.filter((a) => a.approvalId !== id);
        return { json: { ...card, status: "approved" } };
      });
    await page.goto("/supervisors");

    const panel = page.getByRole("region", { name: /^Pending approvals/ });
    await expect(panel.getByRole("article")).toHaveCount(2);
    const card = panel.getByRole("article").filter({ hasText: "incident-remediate" });
    for (const text of ["Serviceprowlarr", "Playbookprowlarr_sync", "Actionarr_command via http", "Attempt2", "Incidentinc-prowlarr", "Recent changes2"]) {
      await expect(card).toContainText(text);
    }
    await expect(card).toContainText("commandApplicationIndexerSync");
    await expect(card).toContainText("forceSynctrue");
    await expect(card.getByRole("link", { name: /runbooks\.tehom\.io/ })).toHaveAttribute("href", "https://runbooks.tehom.io/prowlarr-indexers");
    await expect(card.getByRole("link", { name: /Open in Incidents/ })).toHaveAttribute("href", "/repos/c01/incidents");
    await expect(panel.getByRole("article").filter({ hasText: "release-pr-merge" })).toContainText("Componenttiles");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "supervisors-incident-remediate");
    await snap(page, testInfo, "supervisors-incident-remediate");

    await card.getByRole("button", { name: "Approve" }).click();
    await expect(panel.getByRole("article")).toHaveCount(1);
    await expect(panel.getByRole("article")).toContainText("release-pr-merge");
    expect(sent["POST /api/v1/approvals/appr-rem-01/decide"]).toEqual([{ decision: "approve", note: "" }]);
  });
});
