// Deterministic hub mocks and verification helpers for the Playwright suite.
//
// - Data builders (hubInfo, client, supervisor, run, question, escalation,
//   repoState, manyClients, releasePR, releasePlan, releaseQualification,
//   releasePromotion, releaseRun) produce protojson-shaped fixtures;
//   override any field.
// - `test` extends Playwright's with a `hub` fixture (HubMock): every
//   /api/v1/* REST call is answered from its current data (routes added with
//   hub.on() take precedence), EventSource is replaced by an in-page fake that
//   replays the hub's SSE snapshot (hub.stream() adds per-URL streams;
//   hub.emit() pushes live events), and the clock is pinned to NOW.
// - Every test fails on a console error, an uncaught page error or an
//   unmocked API request, unless allowed with hub.allowConsole().
// - expectAccessible() runs axe-core for WCAG 2.2 AA (serious and critical
//   violations fail); snap() writes test-results/screenshots/<project>-<name>.png.
//
// Screen specs keep their own screen-specific data in their spec files and
// compose it with these builders.
import AxeBuilder from "@axe-core/playwright";
import { test as base, expect, type Page, type TestInfo } from "@playwright/test";
import path from "node:path";
import type {
  ClientInfo,
  HubInfo,
  QuestionView,
  ReleaseOwnerView,
  ReleasePlanView,
  ReleasePRView,
  ReleasePromotionView,
  ReleaseQualificationView,
  ReleaseRunView,
  RepoState,
  RunView,
  SupervisorEscalation,
  SupervisorInfo,
} from "../src/types";

/** The pinned wall clock for every test (Date.now() in the page). */
export const NOW = Date.parse("2026-05-01T12:00:00Z");

/** An RFC 3339 time the given seconds before NOW. */
export const before = (seconds: number) => new Date(NOW - seconds * 1000).toISOString();

/** The token the mocked hub accepts when auth is required. */
export const HUB_TOKEN = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef";

export function hubInfo(over: Partial<HubInfo> = {}): HubInfo {
  return { serverVersion: "0.14.0", minVersion: "0.13.0", staleAfter: "30s", ...over };
}

export function client(over: Partial<ClientInfo> = {}): ClientInfo {
  return {
    clientId: "c1",
    repoKey: "tehomio/tevel",
    repoRoot: "/src/tevel",
    repoName: "tehomio/tevel",
    host: "box",
    clientVersion: "0.14.0",
    status: "CLIENT_STATUS_LIVE",
    registeredAt: before(86_400),
    lastSeen: before(4),
    mode: "standalone",
    capabilities: null,
    freeSlots: 0,
    activeLeases: 0,
    hubRepoId: "",
    ...over,
  };
}

/** n distinct clients (c01..cNN), every fourth one stale. */
export function manyClients(n: number, over: (i: number) => Partial<ClientInfo> = () => ({})): ClientInfo[] {
  const names = ["tevel", "lotan", "shachar", "baal-client", "hubspoke", "orchard", "atlas", "quarry", "meridian", "lumen", "harbor", "sable", "cinder", "fable"];
  return Array.from({ length: n }, (_, i) => {
    const id = `c${String(i + 1).padStart(2, "0")}`;
    const name = names[i % names.length] + (i >= names.length ? `-${Math.floor(i / names.length) + 1}` : "");
    return client({
      clientId: id,
      repoKey: `tehomio/${name}`,
      repoName: `tehomio/${name}`,
      repoRoot: `/src/${name}`,
      host: i % 3 === 0 ? "build-01" : "workstation",
      status: i % 4 === 3 ? "CLIENT_STATUS_STALE" : "CLIENT_STATUS_LIVE",
      lastSeen: i % 4 === 3 ? before(5_400) : before(3 + i),
      ...over(i),
    });
  });
}

export function supervisor(over: Partial<SupervisorInfo> = {}): SupervisorInfo {
  return {
    supervisorId: "sup-1",
    host: "box",
    statusText: "watching 2 repos",
    terminalClientId: "c01",
    terminalMachine: "",
    terminalId: "term-1",
    managedRepos: [],
    status: "SUPERVISOR_STATUS_LIVE",
    registeredAt: before(7_200),
    lastSeen: before(5),
    ...over,
  };
}

export function run(over: Partial<RunView> = {}): RunView {
  return {
    run: "r1",
    bead: "tevel-abc",
    title: "Build the thing",
    stage: "implement",
    lifecycle: "running",
    workflow: "lotan-build-direct",
    pane: "%3",
    branch: "sched/abc",
    pr: "",
    needsInput: false,
    kind: "",
    reason: "",
    since: before(600),
    terminal: null,
    ...over,
  } as RunView;
}

export function question(over: Partial<QuestionView> = {}): QuestionView {
  return {
    run: "r1",
    questionId: "q1",
    question: "Ship it to the epic branch now, or wait for the review panel?",
    askedBy: "senior-engineer",
    options: ["ship", "wait"],
    askedAt: before(180),
    ...over,
  };
}

/** A Release Please pull request the hub tracks: a patch release awaiting CI. */
export function releasePR(over: Partial<ReleasePRView> = {}): ReleasePRView {
  return {
    hubRepoId: "tehomio/atlas",
    prNumber: 70,
    headRef: "release-please--branches--main",
    baseRef: "main",
    component: "",
    version: "2.3.1",
    bumpKind: "patch",
    title: "chore(main): release 2.3.1",
    url: "https://github.com/tehomio/atlas/pull/70",
    headSha: "7070707070707070707070707070707070707070",
    baseSha: "0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b0b",
    state: "awaiting_ci",
    ciState: "pending",
    mergeable: "MERGEABLE",
    mergeStateStatus: "CLEAN",
    approvalId: "",
    mergeSha: "",
    releaseRunUrl: "",
    releaseTag: "",
    lastError: "",
    firstSeenAt: before(1_800),
    updatedAt: before(120),
    ...over,
  };
}

/** A release plan: a solo minor at its RC head, awaiting the admin's promotion approval. */
export function releasePlan(over: Partial<ReleasePlanView> = {}): ReleasePlanView {
  return {
    planId: "plan-v019",
    hubRepoId: "tehomio/atlas",
    archetype: "versioned-artifact",
    component: "",
    trainKind: "solo",
    state: "awaiting_promotion_approval",
    targetVersion: "v0.19.0",
    riskScore: 90,
    riskReasons: ["db-migration: internal/hubstore/migrations.go adds version 7", "hub UI: internal/hubui/web/src/screens/Releases.tsx"],
    items: ["#519", "atlas-envxj"],
    migrationVersions: [7],
    requiresPlanApproval: true,
    requiresPromoteApproval: true,
    requiresStaging: true,
    planApprovalId: "relplan-0123456789abcdef",
    promoteApprovalId: "relprom-0123456789abcdef",
    rcTag: "v0.19.0-rc.1.ec9bf87",
    rcHeadSha: "ec9bf87a1b2c3d4e5f60718293a4b5c6d7e8f901",
    rcCyclesUsed: 1,
    maxRcCycles: 2,
    createdBy: "admin",
    createdAt: before(7_200),
    updatedAt: before(600),
    ...over,
  };
}

/** An RC qualification of releasePlan() that passed every layer at its head. */
export function releaseQualification(over: Partial<ReleaseQualificationView> = {}): ReleaseQualificationView {
  return {
    qualId: "qual-1",
    hubRepoId: "tehomio/atlas",
    planId: "plan-v019",
    headSha: "ec9bf87a1b2c3d4e5f60718293a4b5c6d7e8f901",
    rcTag: "v0.19.0-rc.1.ec9bf87",
    component: "",
    cycle: 1,
    status: "passed",
    layer1Status: "passed",
    layer1DurationMs: 750_000,
    layer2Status: "passed",
    layer2DurationMs: 540_000,
    stagingStatus: "passed",
    goldenTierAStatus: "passed",
    goldenTierBStatus: "passed",
    goldenCostUsd: 3.42,
    attestation: { schema: "lotan.release.readiness/v1", verdict: "passed" },
    filedBeads: [],
    startedAt: before(3_000),
    completedAt: before(1_500),
    updatedAt: before(1_500),
    ...over,
  };
}

/**
 * A release run of releasePlan() under release control, soaking on its second
 * attempt: two Terraform roots applied after the rollout (the second waits for
 * a person), signals against the baseline and one lagging host.
 */
export function releaseRun(over: Partial<ReleaseRunView> = {}): ReleaseRunView {
  const soakStart = before(1_800);
  return {
    schema: "lotan.release.run/v1",
    runId: "run-7",
    planId: "plan-v019",
    hubRepoId: "tehomio/atlas",
    attempt: 2,
    state: "soaking",
    controlDigest: "4f1c9a0b7e2d4f1c9a0b7e2d",
    createdAt: before(14_400),
    updatedAt: before(60),
    control: {
      items: [
        { pr: 519, epic: "atlas-envxj", coupling: "companion" },
        { pr: 524, coupling: "none" },
      ],
      companions: [{ repo: "tehomio/tevel", pr: 3598, kind: "rollout" }],
      operatorSteps: [
        { target: "tevel/tf/vault-prod", after: "rollout" },
        { target: "tevel/tf/dns", after: "rollout" },
      ],
      hostSettings: [{ repo: "tehomio/zaphon", key: "acceptance.mode", value: "off", minVersion: "0.19.0" }],
      soakMinutes: 120,
      databaseRollback: "proven",
    },
    baseline: {
      startedAt: before(9_000),
      completedAt: before(5_400),
      windowMinutes: 60,
      samples: 60,
      logWarnErrorPerMin: 0.4,
      liveClients: ["w01", "w02", "sup-1"],
      stuckWork: { stalled: 1, exhausted: 0, overdue: 0, overdueAcceptance: 0 },
      activeAlertIds: [],
    },
    soak: {
      outcome: "soaking",
      startedAt: soakStart,
      plannedMinutes: 120,
      endAt: new Date(NOW + 90 * 60_000).toISOString(),
      maxEndAt: new Date(NOW + 210 * 60_000).toISOString(),
      lastSampleAt: before(30),
      sampleCount: 30,
      signals: {
        service_health: { status: "ok", everRead: true },
        restarts: { status: "ok", everRead: true },
        server_log: { status: "borderline", detail: "1.9 WARN/ERROR lines a minute", everRead: true },
        workers_supervisors: { status: "ok", everRead: true },
        drains: { status: "ok", everRead: true },
        stuck_work: { status: "ok", everRead: true },
        alerts: { status: "ok", everRead: true },
        probes: { status: "missing", everRead: false, unreadableSince: before(240) },
      },
    },
    steps: [
      { stepId: "s1", attempt: 2, seq: 1, kind: "prepare", status: "succeeded", detail: {}, createdAt: before(14_000), updatedAt: before(13_000) },
      { stepId: "s2", attempt: 2, seq: 2, kind: "merge", status: "succeeded", detail: {}, createdAt: before(13_000), updatedAt: before(12_000) },
      { stepId: "s3", attempt: 2, seq: 3, kind: "main_ci", status: "succeeded", externalRef: "run 9134", detail: {}, createdAt: before(12_000), updatedAt: before(11_000) },
      { stepId: "s4", attempt: 2, seq: 4, kind: "qualification", status: "succeeded", detail: {}, createdAt: before(11_000), updatedAt: before(9_000) },
      { stepId: "s5", attempt: 2, seq: 5, kind: "promote", status: "succeeded", detail: { approved_by: "admin" }, createdAt: before(9_000), updatedAt: before(8_000) },
      { stepId: "s6", attempt: 2, seq: 6, kind: "release", status: "succeeded", detail: { tag: "v0.19.0", release_pr: 527 }, createdAt: before(8_000), updatedAt: before(6_000) },
      {
        stepId: "s7",
        attempt: 2,
        seq: 7,
        kind: "rollout",
        targetRepo: "tehomio/tevel",
        status: "succeeded",
        detail: { rollout_repo: "tehomio/tevel", rollout_pr: 3598 },
        createdAt: before(6_000),
        updatedAt: before(3_000),
      },
      {
        stepId: "s8",
        attempt: 2,
        seq: 8,
        kind: "operator",
        targetRepo: "tehomio/tevel",
        status: "succeeded",
        externalRef: "12345678901",
        detail: { target: "tevel/tf/vault-prod", plan: { add: 1, change: 2, destroy: 1, addresses: ["vault_policy.lotan"] }, result: { status: "succeeded", summary: "Apply complete! Resources: 1 added, 2 changed, 1 destroyed." } },
        createdAt: before(3_000),
        updatedAt: before(2_400),
      },
      {
        stepId: "s9",
        attempt: 2,
        seq: 9,
        kind: "operator",
        targetRepo: "tehomio/tevel",
        status: "waiting",
        detail: { target: "tevel/tf/dns", waiting: "No workflow is configured for tevel/tf/dns: run it by hand and confirm." },
        createdAt: before(2_400),
        updatedAt: before(2_000),
      },
      { stepId: "s10", attempt: 2, seq: 10, kind: "soak", status: "running", detail: {}, createdAt: soakStart, updatedAt: before(30) },
    ],
    openRequests: [{ kind: "confirm", stepId: "s9", summary: "step operator waits for a person", since: before(2_000) }],
    fleet: [
      {
        group: "default",
        target: { version: "0.19.0", direction: "up", generation: 3, early: true },
        onTarget: [{ host: "atlas-build-1", versions: ["0.19.0"], live: true }],
        lagging: [{ host: "atlas-build-2", versions: ["0.18.2"], live: true }],
        offline: [{ host: "laptop", versions: ["0.18.1"], live: false }],
      },
    ],
    ...over,
  };
}

/** A promotion ring of releasePlan()'s stable release: Ring 1 soaking in production. */
export function releasePromotion(over: Partial<ReleasePromotionView> = {}): ReleasePromotionView {
  return {
    promoId: "promo-1",
    hubRepoId: "tehomio/atlas",
    planId: "plan-v019",
    releaseTag: "v0.19.0",
    component: "",
    commitSha: "ec9bf87a1b2c3d4e5f60718293a4b5c6d7e8f901",
    ring: "ring1_prod_soak",
    status: "soaking",
    startedAt: before(900),
    updatedAt: before(900),
    ...over,
  };
}

/** Current release owner for a repository (defaults to supervisor). */
export function releaseOwner(over: Partial<ReleaseOwnerView> = {}): ReleaseOwnerView {
  return {
    schema: "lotan.release.owner/v1",
    hubRepoId: "tehomio/atlas",
    ownerRole: "supervisor",
    ownerName: "supervisor",
    prs: [],
    epics: [],
    generation: 0,
    ...over,
  };
}

/** An open (needs_decision) supervisor escalation; pass disposition "parked" and its fields to park it. */
export function escalation(over: Partial<SupervisorEscalation> = {}): SupervisorEscalation {
  return {
    id: "esc-0123456789ab",
    dedupKey: "unblock|non-transient-exhaustion|tehomio/tevel|r1",
    flow: "unblock",
    kind: "non-transient-exhaustion",
    repo: "tehomio/tevel",
    target: "r1",
    summary: "Run r1 exhausted its retries",
    diagnosis: "The build keeps failing on a missing fixture.",
    recommendation: "Restore the fixture, then clear the exhaustion.",
    suggestedAction: "reply",
    clientId: "",
    runId: "r1",
    beadId: "tevel-abc",
    createdAt: before(1_200),
    updatedAt: before(600),
    disposition: "needs_decision",
    ...over,
  };
}

export interface FleetParts {
  inProgress?: RunView[];
  attention?: RunView[];
  questions?: QuestionView[];
  closedThisSession?: string[];
}

export function repoState(parts: FleetParts = {}): RepoState {
  return {
    composedAt: before(2),
    closedThisSession: parts.closedThisSession ?? [],
    board: {
      generatedAt: before(2),
      mode: "drains",
      refreshSeconds: 5,
      scheduler: { failing: false, failingSince: "", error: "" },
      tracker: { ok: true, error: "" },
      drains: [],
      fleet: {
        tabBase: "tevel",
        source: "",
        cutoff: 0,
        inProgress: parts.inProgress ?? [],
        attention: parts.attention ?? [],
        questions: parts.questions ?? [],
        researchPending: [],
        researchApprovals: [],
        researchEligible: [],
      },
    },
  } as RepoState;
}

/** A mocked request as the hub saw it. */
export interface MockRequest {
  method: string;
  path: string;
  search: URLSearchParams;
  body: unknown;
}

/** A reply: a status (default 200) and JSON body (none for 204). */
export interface MockReply {
  status?: number;
  json?: unknown;
}

export type MockHandler = MockReply | ((req: MockRequest) => MockReply | Promise<MockReply>);

export interface SseEvent {
  event: string;
  data: unknown;
}

interface CustomRoute {
  method: string;
  pattern: string | RegExp;
  handler: MockHandler;
}

const json = (status: number, body?: unknown): MockReply => ({ status, json: body });
const unauthenticated = () => json(401, { error: "unauthenticated", message: "sign in to the hub" });

/** The mocked hub: mutate its fields before page.goto (or reload) to shape it. */
export class HubMock {
  hub: HubInfo = hubInfo();
  clients: ClientInfo[] = [];
  supervisors: SupervisorInfo[] = [];
  states: Record<string, RepoState> = {};
  /** Tracked Release Please pull requests, served by GET /api/v1/release-prs (?repo=, ?state=). */
  releasePRs: ReleasePRView[] = [];
  /** Release plans, RC qualifications and promotion rings, served per repository by GET .../release-plans, release-qualifications and release-promotions. */
  releasePlans: ReleasePlanView[] = [];
  releaseQualifications: ReleaseQualificationView[] = [];
  releasePromotions: ReleasePromotionView[] = [];
  /** Release runs with their details, served by GET .../release-runs (summaries) and .../release-runs/{runId}. */
  releaseRuns: ReleaseRunView[] = [];
  /** When true, every call but POST /api/v1/auth/session needs a session. */
  authRequired = false;
  signedIn = true;
  readonly unmocked: string[] = [];
  readonly consoleAllow: RegExp[] = [];
  private readonly routes: CustomRoute[] = [];
  private readonly streams = new Map<string, SseEvent[]>();

  /** Requires sign-in and starts signed out. */
  requireAuth(): this {
    this.authRequired = true;
    this.signedIn = false;
    return this;
  }

  /** Answers method + path (exact string or RegExp on the path) before the defaults. */
  on(method: string, pattern: string | RegExp, handler: MockHandler): this {
    this.routes.unshift({ method: method.toUpperCase(), pattern, handler });
    return this;
  }

  /** Replays events on an EventSource opened at path (besides /api/v1/events). */
  stream(path: string, events: SseEvent[]): this {
    this.streams.set(path, events);
    return this;
  }

  /** Lets console errors matching pattern through (e.g. an expected 401). */
  allowConsole(pattern: RegExp): this {
    this.consoleAllow.push(pattern);
    return this;
  }

  /** Pushes a live event to every open EventSource on path. */
  async emit(page: Page, event: string, data: unknown, path = "/api/v1/events") {
    await page.evaluate(([p, e, d]) => (window as unknown as HubWindow).__hubEmit(p, e, d), [path, event, data] as const);
  }

  /** The SSE replay for path: the hub snapshot, or a registered stream. */
  sse(path: string): { ok: boolean; events: SseEvent[] } {
    if (this.authRequired && !this.signedIn) return { ok: false, events: [] };
    if (path === "/api/v1/events") {
      return {
        ok: true,
        events: [
          { event: "hub", data: this.hub },
          { event: "clients", data: { clients: this.clients } },
          { event: "supervisors", data: { supervisors: this.supervisors } },
          ...this.clients.map((c) => ({ event: "state", data: { clientId: c.clientId, state: this.states[c.clientId] ?? null } })),
        ],
      };
    }
    const events = this.streams.get(path);
    return events ? { ok: true, events } : { ok: false, events: [] };
  }

  async reply(req: MockRequest): Promise<MockReply | null> {
    for (const r of this.routes) {
      const hit = typeof r.pattern === "string" ? r.pattern === req.path : r.pattern.test(req.path);
      if (hit && r.method === req.method) return typeof r.handler === "function" ? r.handler(req) : r.handler;
    }
    const key = `${req.method} ${req.path}`;
    if (key === "POST /api/v1/auth/session") {
      const token = (req.body as { token?: string } | null)?.token;
      if (this.authRequired && token !== HUB_TOKEN) return unauthenticated();
      this.signedIn = true;
      return json(204);
    }
    if (key === "DELETE /api/v1/auth/session") {
      this.signedIn = false;
      return json(204);
    }
    if (this.authRequired && !this.signedIn) return unauthenticated();
    if (req.method !== "GET") return null;
    const state = /^\/api\/v1\/clients\/([^/]+)\/state$/.exec(req.path);
    if (state) {
      const s = this.states[decodeURIComponent(state[1])];
      return s ? json(200, s) : json(404, { error: "not-found", message: "no state" });
    }
    if (/^\/api\/v1\/clients\/[^/]+\/terminals$/.test(req.path)) return json(200, { machines: [], terminals: [] });
    if (/^\/api\/v1\/clients\/[^/]+\/backlog$/.test(req.path)) return json(200, { beads: [], truncated: false });
    const drains = /^\/api\/v1\/repos\/([^/]+)\/drains$/.exec(req.path);
    if (drains) return json(200, { hubRepoId: decodeURIComponent(drains[1]), drains: [] });
    const rt = /^\/api\/v1\/repos\/([^/]+)\/release-train$/.exec(req.path);
    if (rt) {
      return json(200, {
        hubRepoId: decodeURIComponent(rt[1]),
        mode: "patch-only",
        lastMajorTag: "",
        deployHold: false,
        releaseHold: false,
        holdReason: "",
        promptApprovalId: "",
        updatedBy: "",
        updatedAt: "",
        forgeConfigured: true,
      });
    }
    const pipeline = /^\/api\/v1\/repos\/([^/]+)\/(release-plans|release-qualifications|release-promotions)$/.exec(req.path);
    if (pipeline) {
      const repo = decodeURIComponent(pipeline[1]);
      const mine = <T extends { hubRepoId: string }>(rows: T[]) => rows.filter((r) => r.hubRepoId === repo);
      if (pipeline[2] === "release-plans") return json(200, { plans: mine(this.releasePlans) });
      if (pipeline[2] === "release-qualifications") return json(200, { qualifications: mine(this.releaseQualifications) });
      return json(200, { promotions: mine(this.releasePromotions) });
    }
    const runs = /^\/api\/v1\/repos\/([^/]+)\/release-runs(?:\/([^/]+))?$/.exec(req.path);
    if (runs) {
      const repo = decodeURIComponent(runs[1]);
      const mine = this.releaseRuns.filter((r) => r.hubRepoId === repo);
      if (runs[2]) {
        const run = mine.find((r) => r.runId === decodeURIComponent(runs[2]));
        return run ? json(200, run) : json(404, { error: "release-run-not-found", message: "no such release run" });
      }
      const summaries = mine.map((r) => {
        const { control: _c, soak: _s, baseline: _b, steps: _st, openRequests: _o, fleet: _f, ...summary } = r;
        return summary;
      });
      return json(200, { schema: "lotan.release.run/v1", hubRepoId: repo, runs: summaries });
    }
    const ro = /^\/api\/v1\/repos\/([^/]+)\/release-owner$/.exec(req.path);
    if (ro) return json(200, releaseOwner({ hubRepoId: decodeURIComponent(ro[1]) }));
    switch (req.path) {
      case "/api/v1/hub":
        return json(200, this.hub);
      case "/api/v1/clients":
        return json(200, { clients: this.clients });
      case "/api/v1/supervisors":
        return json(200, { supervisors: this.supervisors });
      case "/api/v1/repos":
        return json(200, { repos: [] });
      case "/api/v1/leases":
        return json(200, { leases: [] });
      case "/api/v1/tokens":
        return json(200, { tokens: [] });
      case "/api/v1/approvals":
        return json(200, { approvals: [] });
      case "/api/v1/audit":
        return json(200, { entries: [] });
      case "/api/v1/release-prs": {
        const repo = req.search.get("repo");
        const states = req.search.get("state")?.split(",");
        return json(200, {
          releasePrs: this.releasePRs.filter((p) => (!repo || p.hubRepoId === repo) && (!states || states.includes(p.state))),
        });
      }
    }
    return null;
  }
}

interface HubWindow {
  __hubEmit: (path: string, event: string, data: unknown) => void;
  __hubMockSse: (path: string) => Promise<{ ok: boolean; events: SseEvent[] }>;
}

/** Runs in the page before any app script: an EventSource fed by the HubMock. */
function installFakeEventSource() {
  type Ev = { event: string; data: unknown };
  const w = window as unknown as Window & HubWindow & { __hubSources: FakeEventSource[] };
  w.__hubSources = [];
  class FakeEventSource extends EventTarget {
    static readonly CONNECTING = 0;
    static readonly OPEN = 1;
    static readonly CLOSED = 2;
    readonly CONNECTING = 0;
    readonly OPEN = 1;
    readonly CLOSED = 2;
    readonly url: string;
    readonly withCredentials = false;
    readyState = 0;
    onopen: ((ev: Event) => void) | null = null;
    onerror: ((ev: Event) => void) | null = null;
    onmessage: ((ev: MessageEvent) => void) | null = null;
    constructor(url: string | URL) {
      super();
      this.url = new URL(String(url), window.location.href).toString();
      w.__hubSources.push(this);
      void w.__hubMockSse(new URL(this.url).pathname).then((r) => {
        if (this.readyState === 2) return;
        if (!r.ok) {
          // Like a real EventSource the hub refused: stay CONNECTING, report it.
          this.fire("error", new Event("error"));
          return;
        }
        this.readyState = 1;
        this.fire("open", new Event("open"));
        for (const e of r.events as Ev[]) this.deliver(e.event, e.data);
      });
    }
    fire(type: string, ev: Event) {
      this.dispatchEvent(ev);
      const handler = (this as unknown as Record<string, ((e: Event) => void) | null>)[`on${type}`];
      handler?.call(this, ev);
    }
    deliver(event: string, data: unknown) {
      if (this.readyState !== 1) return;
      this.fire(event, new MessageEvent(event, { data: JSON.stringify(data) }));
    }
    close() {
      this.readyState = 2;
      w.__hubSources = w.__hubSources.filter((s) => s !== this);
    }
  }
  w.__hubEmit = (path, event, data) => {
    for (const s of w.__hubSources) if (new URL(s.url).pathname === path) s.deliver(event, data);
  };
  (window as unknown as { EventSource: unknown }).EventSource = FakeEventSource;
}

export const test = base.extend<{ hub: HubMock }>({
  hub: async ({ page }, use, testInfo) => {
    const hub = new HubMock();
    const problems: string[] = [];
    page.on("console", (msg) => {
      if (msg.type() !== "error") return;
      const text = `${msg.text()} @ ${msg.location().url}`;
      if (!hub.consoleAllow.some((re) => re.test(text))) problems.push(`console.error: ${text}`);
    });
    page.on("pageerror", (err) => problems.push(`pageerror: ${err.message}`));

    await page.clock.setFixedTime(NOW);
    await page.exposeFunction("__hubMockSse", (p: string) => hub.sse(p));
    await page.addInitScript(installFakeEventSource);
    await page.route(/\/api\/v1\//, async (route) => {
      const r = route.request();
      const url = new URL(r.url());
      let body: unknown = null;
      try {
        body = r.postDataJSON();
      } catch {
        body = r.postData();
      }
      const req: MockRequest = { method: r.method(), path: url.pathname, search: url.searchParams, body };
      const reply = await hub.reply(req);
      if (!reply) {
        hub.unmocked.push(`${req.method} ${req.path}${url.search}`);
        await route.fulfill({ status: 501, json: { error: "unmocked", message: `no mock for ${req.method} ${req.path}` } });
        return;
      }
      const status = reply.status ?? 200;
      if (reply.json === undefined || status === 204) await route.fulfill({ status });
      else await route.fulfill({ status, json: reply.json });
    });

    await use(hub);

    if (testInfo.status === testInfo.expectedStatus) {
      expect(hub.unmocked, "every hub request the page made is mocked").toEqual([]);
      expect(problems, "no console errors or uncaught page errors").toEqual([]);
    }
  },
});

export { expect };

/** True for the 390px mobile projects. */
export const isMobile = (testInfo: TestInfo) => testInfo.project.name.startsWith("mobile");

/** Fails on serious or critical WCAG 2.2 AA violations; attaches the full axe report. */
export async function expectAccessible(page: Page, testInfo: TestInfo, label: string) {
  const results = await new AxeBuilder({ page })
    .withTags(["wcag2a", "wcag2aa", "wcag21a", "wcag21aa", "wcag22aa"])
    .analyze();
  await testInfo.attach(`axe-${label}.json`, { body: JSON.stringify(results.violations, null, 2), contentType: "application/json" });
  for (const v of results.violations.filter((x) => x.impact !== "serious" && x.impact !== "critical")) {
    testInfo.annotations.push({ type: `axe-${v.impact}`, description: `${label}: ${v.id} (${v.nodes.length})` });
  }
  const blocking = results.violations
    .filter((v) => v.impact === "serious" || v.impact === "critical")
    .map((v) => `${v.impact} ${v.id}: ${v.help} -> ${v.nodes.map((n) => n.target.join(" ")).slice(0, 5).join(" | ")}`);
  expect(blocking, `WCAG 2.2 AA violations on ${label}`).toEqual([]);
}

/** Writes a full-page screenshot to test-results/screenshots/<project>-<name>.png. */
export async function snap(page: Page, testInfo: TestInfo, name: string) {
  const dir = path.join(path.dirname(testInfo.config.configFile ?? "."), "test-results", "screenshots");
  await page.screenshot({
    path: path.join(dir, `${testInfo.project.name}-${name}.png`),
    fullPage: true,
    animations: "disabled",
    caret: "hide",
  });
}
