// @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#The Releases tab shows the running release
import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { HubContext, initialHubState, type HubState } from "../src/hub";
import { RepoPage } from "../src/screens/RepoPage";
import { ServerApprovals } from "../src/screens/Supervisors";
import { client, repoState } from "./fixtures";
import type { ReleaseControl, ReleasePlanView, ReleaseRunView, ServerApproval } from "../src/types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const REPO = "/api/v1/repos/org%2Fapp";
const WARNING = "Any planned change will be applied, including deletions.";

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

const control: ReleaseControl = {
  items: [{ pr: 510, epic: "lotan-lgw5", coupling: "companion" }],
  companions: [{ repo: "tehomio/tevel", pr: 3598, kind: "rollout" }],
  operatorSteps: [
    { target: "tevel/tf/vault-prod", after: "rollout" },
    { target: "tevel/tf/dns", after: "rollout" },
  ],
  hostSettings: [{ repo: "tehomio/zaphon", key: "acceptance.mode", value: "off", minVersion: "0.16.0" }],
  soakMinutes: 120,
  databaseRollback: "proven",
};

const plan: ReleasePlanView = {
  planId: "plan-v019",
  hubRepoId: "org/app",
  archetype: "versioned-artifact",
  component: "",
  trainKind: "solo",
  state: "active",
  targetVersion: "v0.19.0",
  riskScore: 90,
  riskReasons: [],
  items: ["#510"],
  migrationVersions: [],
  requiresPlanApproval: true,
  requiresPromoteApproval: true,
  requiresStaging: false,
  rcCyclesUsed: 1,
  maxRcCycles: 2,
  createdBy: "admin",
  createdAt: "2026-01-01T00:00:00Z",
  updatedAt: "2026-01-01T01:00:00Z",
};

const runSummary = (over: Partial<ReleaseRunView> = {}): ReleaseRunView => ({
  schema: "lotan.release.run/v1",
  runId: "run-7",
  planId: "plan-v019",
  hubRepoId: "org/app",
  attempt: 2,
  state: "soaking",
  controlDigest: "4f1c9a0b7e2d4f1c9a0b7e2d",
  createdAt: "2026-01-01T02:00:00Z",
  updatedAt: "2026-01-01T03:00:00Z",
  ...over,
});

const soakStart = new Date(Date.now() - 30 * 60_000).toISOString();
const soakEnd = new Date(Date.now() + 90 * 60_000).toISOString();

const runDetail = (over: Partial<ReleaseRunView> = {}): ReleaseRunView =>
  runSummary({
    control,
    baseline: {
      startedAt: "2026-01-01T01:00:00Z",
      windowMinutes: 60,
      samples: 60,
      logWarnErrorPerMin: 0.4,
      liveClients: ["w1", "w2", "w3"],
      stuckWork: { stalled: 1, exhausted: 0, overdue: 0, overdueAcceptance: 0 },
    },
    soak: {
      outcome: "soaking",
      startedAt: soakStart,
      plannedMinutes: 120,
      endAt: soakEnd,
      maxEndAt: soakEnd,
      sampleCount: 30,
      signals: {
        server_log: { status: "borderline", detail: "1.9 lines a minute", everRead: true },
        workers_supervisors: { status: "ok", everRead: true },
        probes: { status: "missing", everRead: false },
      },
    },
    steps: [
      { stepId: "s9", attempt: 2, seq: 9, kind: "soak", status: "running", detail: {}, createdAt: soakStart, updatedAt: soakStart },
      {
        stepId: "s8",
        attempt: 2,
        seq: 8,
        kind: "operator",
        targetRepo: "tehomio/tevel",
        status: "waiting",
        detail: { target: "tevel/tf/dns", waiting: "no workflow is configured for tevel/tf/dns: run it and confirm" },
        createdAt: soakStart,
        updatedAt: soakStart,
      },
      {
        stepId: "s7",
        attempt: 2,
        seq: 7,
        kind: "operator",
        targetRepo: "tehomio/tevel",
        status: "succeeded",
        detail: { target: "tevel/tf/vault-prod", plan: { add: 1, change: 0, destroy: 2 } },
        createdAt: soakStart,
        updatedAt: soakStart,
      },
    ],
    openRequests: [{ kind: "confirm", stepId: "s8", summary: "step operator waits for a person", since: soakStart }],
    fleet: [
      {
        group: "default",
        target: { version: "0.19.0", direction: "up", generation: 3 },
        onTarget: [{ host: "box-a", versions: ["0.19.0"], live: true }],
        lagging: [{ host: "box-b", versions: ["0.18.2"], live: true }],
        offline: [{ host: "box-c", versions: ["0.18.1"], live: false }],
      },
    ],
    ...over,
  });

function hubState(over: Partial<HubState> = {}): HubState {
  return {
    ...initialHubState,
    connected: true,
    hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
    clients: [client({ repoName: "org/app", hubRepoId: "org/app", mode: "worker" })],
    states: { c1: repoState() },
    ...over,
  };
}

/** A fetch stub: the repository page, the pipeline lists, the release runs and pending approvals; POSTs are recorded. */
function stubHub(opts: { run: () => ReleaseRunView | null; approvals?: ServerApproval[] }) {
  const posted: { url: string; body: unknown }[] = [];
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    if ((init?.method ?? "GET") === "POST") {
      posted.push({ url, body: JSON.parse(String(init?.body ?? "null")) });
      return json({ run: opts.run() });
    }
    const run = opts.run();
    const routes: Record<string, () => unknown> = {
      [`${REPO}/release-train`]: () => ({ hubRepoId: "org/app", mode: "patch-only", forgeConfigured: true }),
      [`${REPO}/release-plans?limit=50`]: () => ({ plans: [plan] }),
      [`${REPO}/release-qualifications?limit=100`]: () => ({ qualifications: [] }),
      [`${REPO}/release-promotions?limit=100`]: () => ({ promotions: [] }),
      [`${REPO}/release-runs?limit=20`]: () => ({ schema: "lotan.release.run/v1", hubRepoId: "org/app", runs: run ? [runSummary(run)] : [] }),
      [`${REPO}/release-runs?limit=50`]: () => ({ schema: "lotan.release.run/v1", hubRepoId: "org/app", runs: run ? [runSummary(run)] : [] }),
      [`${REPO}/release-runs/run-7`]: () => run,
      "/api/v1/approvals?status=pending": () => ({ approvals: opts.approvals ?? [] }),
    };
    const hit = routes[url];
    return hit ? json(hit()) : json({ error: "not-found", message: `no route ${url}` }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return { fetchMock, posted };
}

const approval = (over: Partial<ServerApproval>): ServerApproval => ({
  approvalId: "relctl-0123456789abcdef",
  hubRepoId: "org/app",
  kind: "release-control-approve",
  targetRef: "run-7",
  summary: "Approve the release contents of plan plan-v019 (run run-7)",
  details: {},
  status: "pending",
  decidedBy: "",
  decisionNote: "",
  createdAt: "2026-01-01T00:00:00Z",
  ...over,
});

/** Asserts card names each Terraform root with the warning, in text before its Approve button. */
function expectRootWarningsBeforeApprove(card: HTMLElement, roots: string[]) {
  const approve = within(card).getByRole("button", { name: "Approve" });
  for (const root of roots) {
    const line = within(card).getByText(root, { selector: "code" }).closest("li")!;
    expect(line.textContent).toContain("Terraform root");
    expect(line.textContent).toContain(WARNING);
    expect(line.compareDocumentPosition(approve) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  }
}

describe("release contents on approval cards", () => {
  it("names every Terraform root of a release-control-approve card with the deletion warning before Approve, and lists companions and host settings", async () => {
    stubHub({
      run: () => null,
      approvals: [
        approval({
          details: {
            run_id: "run-7",
            plan_id: "plan-v019",
            repo: "org/app",
            control,
            control_digest: "4f1c9a0b7e2d4f1c9a0b7e2d",
            changes: ["operator step tevel/tf/dns after rollout added"],
          },
        }),
      ],
    });
    render(
      <HubContext.Provider value={hubState()}>
        <ServerApprovals />
      </HubContext.Provider>,
    );

    const card = (await screen.findByText("Approve the release contents of plan plan-v019 (run run-7)")).closest("article")!;
    expectRootWarningsBeforeApprove(card, ["tevel/tf/vault-prod", "tevel/tf/dns"]);
    expect(within(card).getByRole("list", { name: "Companion pull requests" }).textContent).toContain("tehomio/tevel#3598");
    expect(within(card).getByRole("list", { name: "Host settings" }).textContent).toContain("acceptance.mode = off");
    expect(within(card).getByRole("list", { name: "Changes since the last approval of plan-v019" }).textContent).toContain("tevel/tf/dns");
  });

  it("reads a release-plan-approve card's contents from its plan's run and warns before Approve", async () => {
    stubHub({
      run: () => runDetail({ state: "preparing", controlDigest: "" }),
      approvals: [
        approval({
          approvalId: "relplan-0123456789abcdef",
          kind: "release-plan-approve",
          targetRef: "plan-v019",
          summary: "Approve solo release plan plan-v019 (risk 90)",
          details: { repo: "org/app", plan_id: "plan-v019", train_kind: "solo", risk_score: 90 },
        }),
      ],
    });
    render(
      <HubContext.Provider value={hubState()}>
        <ServerApprovals />
      </HubContext.Provider>,
    );

    const card = (await screen.findByText("Approve solo release plan plan-v019 (risk 90)")).closest("article")!;
    await within(card).findByText("tevel/tf/vault-prod", { selector: "code" });
    expectRootWarningsBeforeApprove(card, ["tevel/tf/vault-prod", "tevel/tf/dns"]);
  });
});

describe("Releases tab running release", () => {
  it("shows the run's steps, attempt, soak signals against the baseline and lagging hosts, confirms a waiting step and follows release-runs events", async () => {
    let current: ReleaseRunView = runDetail();
    const { fetchMock, posted } = stubHub({ run: () => current });
    const view = (s: HubState) => (
      <HubContext.Provider value={s}>
        <RepoPage clientId="c1" tab="releases" />
      </HubContext.Provider>
    );
    const { rerender } = render(view(hubState()));

    const panel = await screen.findByRole("region", { name: /Release run run-7/ });
    expect(within(panel).getByText("Attempt 2")).toBeTruthy();
    expect(within(panel).getByText("Waiting for a person to run an operator step")).toBeTruthy();

    const steps = within(within(panel).getByRole("list", { name: "Steps of attempt 2" })).getAllByRole("listitem");
    expect(steps.map((li) => li.textContent)).toEqual([
      expect.stringMatching(/Operator step.*succeeded.*tevel\/tf\/vault-prod.*1 to add, 0 to change, 2 to destroy/),
      expect.stringMatching(/Operator step.*waiting.*tevel\/tf\/dns/),
      expect.stringMatching(/Soak.*running/),
    ]);

    expect(within(panel).getByRole("meter", { name: "Soak elapsed" }).getAttribute("aria-valuetext")).toMatch(/^30m of 2h, ends in 1h 30m$/);
    const signals = within(within(panel).getByRole("list", { name: /Signals against the baseline/ })).getAllByRole("listitem");
    expect(signals.map((li) => li.textContent)).toEqual([
      expect.stringMatching(/Server log.*borderline.*Baseline: 0\.4 WARN\/ERROR lines a minute.*1\.9 lines a minute/),
      expect.stringMatching(/Workers and supervisors.*ok.*Baseline: 3 live workers and supervisors/),
      expect.stringMatching(/Probes.*no data.*Fails when a configured URL or workflow probe fails/),
    ]);

    expect(within(panel).getByRole("list", { name: "Lagging hosts in default" }).textContent).toBe("box-b on 0.18.2");
    expect(within(panel).getByRole("list", { name: "Offline hosts in default" }).textContent).toBe("box-c on 0.18.1");
    expect(within(panel).getByRole("list", { name: /Terraform roots are applied without another approval/ }).textContent).toContain(WARNING);

    fireEvent.click(within(panel).getByRole("button", { name: "Confirm tevel/tf/dns ran" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Confirm tevel/tf/dns ran?" });
    fireEvent.change(within(dialog).getByLabelText(/Note/), { target: { value: "applied by hand" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Confirm step" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(posted).toEqual([{ url: `${REPO}/release-runs/run-7/steps/s8/confirm`, body: { note: "applied by hand" } }]);

    // The hub's next soak sample lands as a release-runs event for this repository only.
    const reads = () => fetchMock.mock.calls.filter(([u]) => u === `${REPO}/release-runs/run-7`).length;
    const before = reads();
    current = runDetail({
      state: "updating_fleet",
      openRequests: [],
      fleet: [{ group: "default", target: { version: "0.19.0", direction: "up", generation: 3 }, onTarget: [], lagging: [], offline: [] }],
    });
    rerender(view(hubState({ releaseRunsVersion: { "org/other": 1 } })));
    expect(reads()).toBe(before);
    rerender(view(hubState({ releaseRunsVersion: { "org/app": 1 } })));
    expect(await within(panel).findByText("Updating the fleet")).toBeTruthy();
    expect(within(panel).getByText("Every live host runs the target.")).toBeTruthy();
    expect(within(panel).queryByRole("list", { name: "Lagging hosts in default" })).toBeNull();
  });

  it("labels a ci_rerun bookkeeping step as Rerun failed CI jobs and orders it after numbered steps", async () => {
    const current = runDetail({
      state: "retrying",
      openRequests: [],
      steps: [
        {
          stepId: "run-7:a2:ci-rerun",
          attempt: 2,
          seq: -1,
          kind: "ci_rerun",
          targetRepo: "org/app",
          status: "succeeded",
          externalRef: "900123",
          detail: {},
          createdAt: soakStart,
          updatedAt: soakStart,
        },
        { stepId: "s3", attempt: 2, seq: 3, kind: "main_ci", status: "failed", detail: { failure: "workflow failed" }, createdAt: soakStart, updatedAt: soakStart },
        { stepId: "s2", attempt: 2, seq: 2, kind: "merge", status: "succeeded", detail: {}, createdAt: soakStart, updatedAt: soakStart },
      ],
    });
    stubHub({ run: () => current });
    render(
      <HubContext.Provider value={hubState()}>
        <RepoPage clientId="c1" tab="releases" />
      </HubContext.Provider>,
    );

    const panel = await screen.findByRole("region", { name: /Release run run-7/ });
    const steps = within(within(panel).getByRole("list", { name: "Steps of attempt 2" })).getAllByRole("listitem");
    expect(steps.map((li) => li.textContent)).toEqual([
      expect.stringMatching(/Merge planned pull requests.*succeeded/),
      expect.stringMatching(/main CI green.*failed.*workflow failed/),
      expect.stringMatching(/Rerun failed CI jobs.*succeeded.*900123/),
    ]);
    expect(steps[2].textContent).not.toContain("-1");
  });
});
