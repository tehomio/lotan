// The Overview and repository screens: the fleet KPI strip, supervisors,
// shared hub repositories (no-auto Allow, lease Abort), registered loops
// (Forget stale), and the repository tabs with their client controls
// (Clear exhausted, Kill pane, Add drain, quick Drain), inline research
// findings, the release-train panel's held pull requests, the tracked Release
// Please pull requests, the Dependencies tab and the blanket deploy
// authorization (grant, countdown, deploy-hold callout, revoke), a shared
// drain's confirmed closeout Hold/Unhold and the CI deploy jobs panel. Screen data lives here; builders come from ./fixtures. Runs in
// desktop/mobile x dark/light projects (playwright.config.ts).
import {
  before,
  client,
  deployAuth,
  expect,
  expectAccessible,
  NOW,
  question,
  releaseOwner,
  releasePR,
  repoState,
  run,
  snap,
  supervisor,
  test,
  type HubMock,
  type MockRequest,
} from "./fixtures";
import type { Page, TestInfo } from "@playwright/test";
import path from "node:path";
import type { DrainView, HubDeployAuthStatus, HubDrainEntry, HubRepoInfo, LeaseInfo, ReleasePRView, ReleaseTrainPR, ReleaseTrainView } from "../src/types";

const HUB_REPO = "tehomio/atlas";
const HUB_REPO_PATH = `/api/v1/repos/${encodeURIComponent(HUB_REPO)}`;

function drainView(over: Partial<DrainView> = {}): DrainView {
  return {
    id: "tevel-epic1",
    kind: "epic",
    title: "Drain view revamp",
    status: "open",
    priority: 1,
    rank: 0,
    note: "",
    total: 8,
    closed: 5,
    workable: 2,
    blocked: [],
    needsHuman: [],
    noAuto: [],
    pulledIn: [],
    outside: [],
    done: false,
    setBy: "operator",
    setAt: before(86_400),
    closeout: null,
    ...over,
  };
}

const hubRepo: HubRepoInfo = {
  hubRepoId: HUB_REPO,
  repoName: HUB_REPO,
  doltHost: "dolt.internal",
  doltPort: 3306,
  doltDatabase: "atlas",
  doltPrefix: "",
  gitRemoteUrl: "git@github.com:tehomio/atlas.git",
  defaultBranch: "main",
  configOverride: false,
  updatedAt: before(600),
  tracker: { ok: true, error: "" },
  deployAuth: deployAuth({ hubRepoId: HUB_REPO }),
};

function sharedDrains(): HubDrainEntry[] {
  return [
    {
      hubRepoId: HUB_REPO,
      beadId: "atlas-e1",
      kind: "epic",
      rank: 0,
      note: "",
      setBy: "operator",
      setAt: before(7_200),
      allowed: ["atlas-14"],
      closeout: null,
      closeoutFails: 0,
      progress: drainView({ id: "atlas-e1", title: "Tile cache rewrite", total: 12, closed: 7, workable: 3, noAuto: ["atlas-21"] }),
    },
    {
      hubRepoId: HUB_REPO,
      beadId: "atlas-e2",
      kind: "epic",
      rank: 1,
      note: "",
      setBy: "operator",
      setAt: before(3_600),
      allowed: [],
      closeout: { stage: "release-failed", detail: "release workflow failed on the arm64 build", releaseRunUrl: "https://github.com/tehomio/atlas/actions/runs/9" },
      closeoutFails: 1,
      progress: drainView({ id: "atlas-e2", title: "Ingest API v2", total: 6, closed: 6, workable: 0, done: true }),
    },
    {
      hubRepoId: HUB_REPO,
      beadId: "atlas-e3",
      kind: "epic",
      rank: 2,
      note: "",
      setBy: "operator",
      setAt: before(1_800),
      allowed: [],
      // Integrated on main; its post-merge deploy waits on a person.
      closeout: { stage: "post-merge", prNumber: 52, prUrl: "https://github.com/tehomio/atlas/pull/52" },
      closeoutFails: 0,
      progress: drainView({
        id: "atlas-e3",
        title: "Edge cache rollout",
        total: 5,
        closed: 3,
        workable: 0,
        blocked: ["atlas-34"],
        needsHuman: ["atlas-33"],
        postMerge: ["atlas-33", "atlas-34"],
        wedged: true,
        wedgedReason: "atlas-33 needs a person; atlas-34 is blocked on it",
      }),
    },
  ];
}

const lease: LeaseInfo = {
  leaseId: "lease-1",
  hubRepoId: HUB_REPO,
  beadId: "atlas-17",
  workerClientId: "w01",
  workerSessionId: "s-1",
  fencingToken: 4,
  state: "active",
  workflow: "lotan-build-direct",
  targetBranch: "epic/atlas-e1",
  drainEpic: "atlas-e1",
  claimedAt: before(900),
  expiresAt: before(-600),
  updatedAt: before(60),
  releaseReason: "",
};

function openPR(over: Partial<ReleaseTrainPR> = {}): ReleaseTrainPR {
  return {
    number: 51,
    title: "feat(tiles): vector tile export",
    headRef: "sched/atlas-31",
    baseRef: "main",
    headSha: "5a1b2c3d4e5f60718293a4b5c6d7e8f901234567",
    author: "lotan-bot",
    labels: [],
    draft: false,
    url: "https://github.com/tehomio/atlas/pull/51",
    mergeable: "MERGEABLE",
    mergeStateStatus: "CLEAN",
    checksState: "SUCCESS",
    classification: "capability",
    mergeAllowed: false,
    blockedReason: "capability_not_allowed",
    readyToMerge: true,
    isDependency: false,
    syncStatus: "synced",
    lastSyncedAt: before(240),
    ...over,
  };
}

/** A patch-only release train holding a feat: PR and a major Release Please PR, with pending dependency updates. */
/** A monorepo's tracked Release Please pull requests: one per lifecycle stage worth a look. */
function atlasReleasePRs(): ReleasePRView[] {
  const component = (name: string, version: string) => ({
    component: name,
    version,
    headRef: `release-please--branches--main--components--${name}`,
    title: `chore(main): release ${name} ${version}`,
  });
  return [
    releasePR({ prNumber: 69, ...component("tiles", "1.3.2"), url: "https://github.com/tehomio/atlas/pull/69", state: "released", ciState: "success", mergeSha: "6969696969696969696969696969696969696969", mergedAt: before(7_200), releaseRunUrl: "https://github.com/tehomio/atlas/actions/runs/69", releaseTag: "tiles-v1.3.2", updatedAt: before(6_900) }),
    releasePR({ prNumber: 73, ...component("cli", "0.9.3"), url: "https://github.com/tehomio/atlas/pull/73", state: "syncing", ciState: "unknown", mergeStateStatus: "BEHIND" }),
    releasePR({ prNumber: 71, ...component("tiles", "1.4.0"), bumpKind: "minor", url: "https://github.com/tehomio/atlas/pull/71", headSha: "a1b2c3d4e5f60718293a4b5c6d7e8f9012345678", state: "awaiting_approval", ciState: "success", approvalId: "release-pr-0123456789abcdef" }),
    releasePR({ prNumber: 72, ...component("ingest", "3.0.0"), bumpKind: "major", url: "https://github.com/tehomio/atlas/pull/72", state: "failed", ciState: "success", mergeSha: "7272727272727272727272727272727272727272", mergedAt: before(1_200), releaseRunUrl: "https://github.com/tehomio/atlas/actions/runs/72", lastError: "release workflow failed: the arm64 build timed out" }),
  ];
}

function releaseTrain(over: Partial<ReleaseTrainView> = {}): ReleaseTrainView {
  return {
    hubRepoId: HUB_REPO,
    mode: "patch-only",
    lastMajorTag: "v0.0.0",
    deployHold: false,
    releaseHold: false,
    holdReason: "",
    promptApprovalId: "",
    updatedBy: "release-train-watcher",
    updatedAt: before(3_600),
    forgeConfigured: true,
    heldPrs: [
      openPR(),
      openPR({
        number: 52,
        title: "chore(main): release 1.0.0",
        headRef: "release-please--branches--main--components--atlas",
        headSha: "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00",
        author: "release-please[bot]",
        url: "https://github.com/tehomio/atlas/pull/52",
        classification: "release-major",
        blockedReason: "major_release_requires_human",
        checksState: "PENDING",
        mergeStateStatus: "BEHIND",
        readyToMerge: false,
        notReadyReason: "required checks are still pending",
        syncStatus: undefined,
        lastSyncedAt: undefined,
      }),
    ],
    dependencyPrs: [
      openPR({
        number: 61,
        title: "chore(deps): update dependency react to v20",
        headRef: "renovate/major-react-monorepo",
        headSha: "61616161aaaaaaaabbbbbbbbccccccccdddddddd",
        author: "renovate[bot]",
        url: "https://github.com/tehomio/atlas/pull/61",
        classification: "patch-safe",
        mergeAllowed: true,
        blockedReason: undefined,
        isDependency: true,
        depBumpKind: "major",
        syncStatus: undefined,
        lastSyncedAt: undefined,
      }),
      openPR({
        number: 62,
        title: "build(deps-dev): bump vite from 8.3.0 to 8.4.1",
        headRef: "dependabot/npm_and_yarn/vite-8.4.1",
        headSha: "6262626262626262626262626262626262626262",
        author: "dependabot[bot]",
        url: "https://github.com/tehomio/atlas/pull/62",
        classification: "patch-safe",
        mergeAllowed: true,
        blockedReason: undefined,
        isDependency: true,
        depBumpKind: "minor",
        draft: true,
        readyToMerge: false,
        notReadyReason: "pull request is a draft",
        syncStatus: undefined,
        lastSyncedAt: undefined,
      }),
      openPR({
        number: 63,
        title: "chore(deps): pin actions/checkout digest",
        headRef: "renovate/pin-dependencies",
        headSha: "6363636363636363636363636363636363636363",
        author: "renovate[bot]",
        url: "https://github.com/tehomio/atlas/pull/63",
        classification: "patch-safe",
        mergeAllowed: true,
        blockedReason: undefined,
        isDependency: true,
        depBumpKind: "digest",
        mergeable: "CONFLICTING",
        mergeStateStatus: "DIRTY",
        readyToMerge: false,
        notReadyReason: "pull request has merge conflicts",
        syncStatus: undefined,
        lastSyncedAt: undefined,
      }),
      openPR({
        number: 64,
        title: "fix(deps): update module golang.org/x/net to v0.44.1",
        headRef: "renovate/golang.org-x-net-0.x",
        headSha: "6464646464646464646464646464646464646464",
        author: "renovate[bot]",
        url: "https://github.com/tehomio/atlas/pull/64",
        classification: "patch-safe",
        mergeAllowed: true,
        blockedReason: undefined,
        isDependency: true,
        depBumpKind: "patch",
        mergeStateStatus: "BEHIND",
        readyToMerge: true,
        syncStatus: undefined,
        lastSyncedAt: undefined,
      }),
    ],
    ...over,
  };
}

/** Serves releaseTrain() and records PR merges and branch updates; a merge drops the PR. */
function pullRequests(hub: HubMock, sent: Sent) {
  let rt = releaseTrain();
  hub
    .on("GET", `${HUB_REPO_PATH}/release-train`, () => ({ json: rt }))
    .on("POST", /^\/api\/v1\/repos\/[^/]+\/prs\/\d+\/merge$/, (req) => {
      record(sent, req);
      const n = Number(/prs\/(\d+)\//.exec(req.path)![1]);
      rt = { ...rt, heldPrs: rt.heldPrs?.filter((p) => p.number !== n), dependencyPrs: rt.dependencyPrs?.filter((p) => p.number !== n) };
      return { json: { merged: true, number: n, headSha: (req.body as { headSha: string }).headSha, method: "squash", classification: "capability", override: true } };
    })
    .on("POST", /^\/api\/v1\/repos\/[^/]+\/prs\/\d+\/update-branch$/, (req) => {
      record(sent, req);
      const n = Number(/prs\/(\d+)\//.exec(req.path)![1]);
      return { status: 202, json: { updated: true, number: n, headSha: (req.body as { headSha: string }).headSha } };
    });
}

/** The requests the page sent for the client and drain controls, by "METHOD path". */
type Sent = Record<string, unknown[]>;

function record(sent: Sent, req: MockRequest) {
  const key = `${req.method} ${req.path}`;
  (sent[key] ??= []).push(req.body);
}

/** A fleet: one busy standalone repo, a quiet one, a stale one, two workers of a shared repo. */
function fleet(hub: HubMock): Sent {
  const sent: Sent = {};
  hub.clients = [
    client({ clientId: "c01", repoName: "tehomio/tevel", repoKey: "tehomio/tevel", repoRoot: "/src/tevel", host: "build-01" }),
    client({ clientId: "c02", repoName: "tehomio/lotan", repoKey: "tehomio/lotan", repoRoot: "/src/lotan", host: "workstation" }),
    client({
      clientId: "c03",
      repoName: "tehomio/orchard",
      repoKey: "tehomio/orchard",
      repoRoot: "/src/orchard",
      host: "old-laptop",
      status: "CLIENT_STATUS_STALE",
      lastSeen: before(9_000),
    }),
    client({
      clientId: "w01",
      repoName: HUB_REPO,
      repoKey: HUB_REPO,
      repoRoot: "/work/atlas",
      host: "mac-studio",
      mode: "worker",
      hubRepoId: HUB_REPO,
      freeSlots: 1,
      activeLeases: 1,
      capabilities: { harnesses: ["claude", "codex"], providers: ["anthropic"], models: [], os: "darwin", arch: "arm64", tags: ["xcode"], maxSlots: 2 },
    }),
    client({
      clientId: "w02",
      repoName: HUB_REPO,
      repoKey: HUB_REPO,
      repoRoot: "/work/atlas",
      host: "linux-runner",
      mode: "worker",
      hubRepoId: HUB_REPO,
      freeSlots: 2,
      activeLeases: 0,
      capabilities: { harnesses: ["claude"], providers: [], models: [], os: "linux", arch: "amd64", tags: [], maxSlots: 2 },
    }),
  ];
  hub.supervisors = [
    supervisor({ terminalClientId: "c01", managedRepos: ["tehomio/tevel"], pendingApprovals: 1, managedRuntime: true }),
    supervisor({
      supervisorId: "sup-2",
      host: "old-laptop",
      statusText: "",
      terminalClientId: "c03",
      status: "SUPERVISOR_STATUS_STALE",
      lastSeen: before(9_000),
    }),
  ];

  const tevel = repoState({
    inProgress: [
      run({ run: "r1", bead: "tevel-abc", title: "Build the tile cache", pane: "%3", terminal: { machine: "local", terminal: "%3" } }),
      run({ run: "r2", bead: "tevel-def", title: "Wire the drain view", stage: "review", pane: "%4", pr: "https://github.com/tehomio/tevel/pull/42" }),
    ],
    attention: [
      run({
        run: "r3",
        bead: "tevel-x9",
        title: "Flaky release gate",
        lifecycle: "exhausted",
        kind: "exhausted",
        reason: "3 attempts failed: release gate timed out",
        pane: "%5",
        since: before(1_800),
      }),
      run({
        run: "r4",
        bead: "tevel-y2",
        title: "Migrate the session store",
        kind: "blocked",
        reason: "waiting on tevel-y1 (open, P1)",
        pane: "",
        needsInput: true,
        since: before(5_400),
      }),
    ],
    questions: [question()],
    closedThisSession: ["tevel-done1", "tevel-done2", "tevel-done3"],
  });
  tevel.board!.drains = [
    drainView({ blocked: ["tevel-y2"], needsHuman: ["tevel-q7"], note: "ship before the 0.15 cut", maxPriority: 2 }),
    drainView({
      id: "tevel-epic2",
      rank: 1,
      title: "Release pipeline hardening",
      total: 5,
      closed: 5,
      workable: 0,
      closeout: {
        stage: "release-failed",
        prNumber: 41,
        prUrl: "https://github.com/tehomio/tevel/pull/41",
        releaseRunUrl: "https://github.com/tehomio/tevel/actions/runs/7",
        detail: "release run failed: signing key expired",
      },
    }),
    drainView({
      id: "tevel-epic3",
      rank: 2,
      title: "Docs refresh",
      total: 4,
      closed: 4,
      workable: 0,
      closeout: { stage: "awaiting-release-pr", prNumber: 39, prUrl: "https://github.com/tehomio/tevel/pull/39", releasePrNumber: 40, releasePrUrl: "https://github.com/tehomio/tevel/pull/40" },
    }),
    drainView({ id: "tevel-epic4", rank: 3, title: "Old cleanup", total: 3, closed: 3, workable: 0, done: true, status: "closed" }),
  ];
  const fleetView = tevel.board!.fleet!;
  fleetView.researchApprovals = [
    {
      runId: "rr-1",
      root: "tevel-r1",
      title: "Cache invalidation study",
      waitingSince: before(2_400),
      findings: [
        { id: "F-1", title: "Stale reads after a primary failover", severity: "high", status: "open" },
        { id: "F-2", title: "No TTL on hot keys under burst load", severity: "medium", status: "open" },
        { id: "F-3", title: "Metrics label cardinality", severity: "low", status: "resolved" },
      ],
    },
  ];
  fleetView.researchPending = [{ bead: "tevel-r2", title: "Evaluate the queue backends", requestedAt: before(600) }];
  fleetView.researchEligible = [{ bead: "tevel-r3", title: "Benchmark the tile encoder", priority: 2 }];

  hub.states = {
    c01: tevel,
    c02: repoState({ inProgress: [run({ run: "r9", bead: "lotan-w1", title: "Hub UI shell" })] }),
    c03: repoState({ inProgress: [run({ run: "r8", bead: "orchard-1", title: "Prune old branches", pane: "%1" })] }),
  };

  hub
    .on("GET", "/api/v1/repos", { json: { repos: [hubRepo] } })
    .on("GET", "/api/v1/leases", { json: { leases: [lease] } })
    .on("GET", `${HUB_REPO_PATH}/drains`, { json: { hubRepoId: HUB_REPO, drains: sharedDrains() } })
    .on("POST", "/api/v1/leases/lease-1/abort", (req) => {
      record(sent, req);
      return { json: { ...lease, state: "aborted" } };
    })
    .on("DELETE", /^\/api\/v1\/clients\/[^/]+$/, (req) => {
      record(sent, req);
      return { status: 204 };
    })
    .on("POST", "/api/v1/clients/c01/clear-exhausted", (req) => {
      record(sent, req);
      return { json: { cleared: true } };
    })
    .on("POST", "/api/v1/clients/c01/kill-pane", (req) => {
      record(sent, req);
      return { status: 501, json: { error: "unsupported", message: "kill-pane needs lotan 0.14" } };
    })
    .on("POST", "/api/v1/clients/c01/drain-add", (req) => {
      record(sent, req);
      return { json: { admitted: true } };
    })
    .on("GET", "/api/v1/clients/c01/backlog", (req) => ({
      json: {
        truncated: false,
        beads: req.search.get("epics_only")
          ? [
              { id: "tevel-epic5", title: "Offline mode for the field app", status: "open", priority: 1, type: "epic", labels: ["mobile", "sync"], closedAt: "" },
              { id: "tevel-epic6", title: "Billing exports", status: "open", priority: 2, type: "epic", labels: [], closedAt: "" },
              { id: "tevel-epic7", title: "Accessibility pass on every form", status: "in_progress", priority: 2, type: "epic", labels: ["a11y"], closedAt: "" },
            ]
          : [{ id: "tevel-b3", title: "Crash when the cache directory is read-only", status: "open", priority: 0, type: "bug", labels: ["cache"], closedAt: "" }],
      },
    }));
  // The kill-pane refusal is the point of that test; the browser logs the 501.
  hub.allowConsole(/501 \(Not Implemented\)/);
  return sent;
}

/** Like snap(), but only the viewport: an open modal is pinned to it, not to the page. */
async function snapViewport(page: Page, testInfo: TestInfo, name: string) {
  const dir = path.join(path.dirname(testInfo.config.configFile ?? "."), "test-results", "screenshots");
  await page.screenshot({ path: path.join(dir, `${testInfo.project.name}-${name}.png`), animations: "disabled", caret: "hide" });
}

async function expectNoHorizontalScroll(page: Page) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow, "page does not scroll horizontally").toBeLessThanOrEqual(0);
}

test.describe("overview", () => {
  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub dispatch HTTP+SSE API and dashboard views
  test("summarizes the fleet above supervisors, shared repositories and registered loops", async ({ page, hub }, testInfo) => {
    fleet(hub);
    await page.goto("/");

    await expect(page.getByRole("heading", { name: "Overview", level: 1 })).toBeVisible();
    const kpis = page.getByRole("region", { name: "Fleet summary" });
    await expect(kpis.getByText("Live loops").locator("xpath=..")).toContainText("4/5");
    await expect(kpis.getByText("Needs attention").locator("xpath=..")).toContainText("2");
    await expect(page.getByRole("heading", { name: /^Supervisors/, level: 2 })).toBeVisible();
    const shared = page.getByRole("article", { name: new RegExp(HUB_REPO) });
    await expect(shared.getByRole("button", { name: "Allow atlas-21" })).toBeVisible();
    await expect(shared.getByText("closeout: release-failed")).toBeVisible();
    await expect(shared.getByRole("button", { name: "Abort lease on atlas-17" })).toBeVisible();
    await expect(page.getByRole("heading", { name: /^Registered loops/, level: 2 })).toBeVisible();
    await expect(page.getByRole("button", { name: "Forget tehomio/orchard" })).toBeVisible();
    await expect(page.getByRole("button", { name: "Forget tehomio/tevel" })).toHaveCount(0);

    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "overview-full");
    await snap(page, testInfo, "overview-full");
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub dispatch HTTP+SSE API and dashboard views
  // @spec-ref: openspec/specs/lotan/web/spec.md#Accessible confirmation dialogs for destructive Hub UI actions
  test("Abort asks in an accessible dialog and sends the reason", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    await page.goto("/");

    const trigger = page.getByRole("button", { name: "Abort lease on atlas-17" });
    await trigger.click();
    const dialog = page.getByRole("alertdialog", { name: "Abort the lease on atlas-17?" });
    await expect(dialog).toBeVisible();
    await expectAccessible(page, testInfo, "lease-abort-dialog");
    await snapViewport(page, testInfo, "lease-abort-dialog");

    await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();
    await expect(trigger).toBeFocused();
    expect(sent["POST /api/v1/leases/lease-1/abort"]).toBeUndefined();

    await trigger.click();
    await dialog.getByLabel(/Reason/).fill("worker is wedged");
    await dialog.getByRole("button", { name: "Abort lease" }).click();
    await expect(dialog).toBeHidden();
    expect(sent["POST /api/v1/leases/lease-1/abort"]).toEqual([{ reason: "worker is wedged" }]);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  // @spec-ref: openspec/specs/lotan/web/spec.md#Accessible confirmation dialogs for destructive Hub UI actions
  test("Forget removes a stale loop after confirmation", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    await page.goto("/");

    await page.getByRole("button", { name: "Forget tehomio/orchard" }).click();
    const dialog = page.getByRole("alertdialog", { name: "Forget tehomio/orchard?" });
    await expect(dialog).toContainText("old-laptop");
    await snapViewport(page, testInfo, "forget-dialog");
    await dialog.getByRole("button", { name: "Forget client" }).click();
    await expect(dialog).toBeHidden();
    expect(sent["DELETE /api/v1/clients/c03"]).toHaveLength(1);

    await hub.emit(page, "clients", { clients: hub.clients.filter((c) => c.clientId !== "c03") });
    await expect(page.getByRole("link", { name: "tehomio/orchard" })).toHaveCount(0);
  });
});

test.describe("repository", () => {
  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  test("Active work ranks attention with severity and gates its controls", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    await page.goto("/repos/c01");

    await expect(page.getByRole("heading", { level: 1 })).toContainText("tehomio/tevel");
    const attention = page.getByRole("region", { name: /Needs attention/ });
    await expect(attention.getByText("exhausted", { exact: true })).toBeVisible();
    await expect(attention.getByText("blocked", { exact: true })).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-active");
    await snap(page, testInfo, "repo-active");

    await attention.getByRole("button", { name: "Clear exhausted on tevel-x9" }).click();
    const clear = page.getByRole("alertdialog", { name: "Clear exhausted on tevel-x9?" });
    await clear.getByRole("button", { name: "Clear exhausted" }).click();
    await expect(clear).toBeHidden();
    expect(sent["POST /api/v1/clients/c01/clear-exhausted"]).toEqual([{ runId: "r3" }]);

    await attention.getByRole("button", { name: "Kill pane of tevel-x9" }).click();
    const kill = page.getByRole("alertdialog", { name: "Kill the worker pane of tevel-x9?" });
    await kill.getByLabel(/Reason/).fill("runaway loop");
    await kill.getByRole("button", { name: "Kill pane" }).click();
    await expect(kill.getByRole("alert")).toContainText("lotan version cannot kill a worker pane");
    expect(sent["POST /api/v1/clients/c01/kill-pane"]).toEqual([{ runId: "r3", paneId: "%5", reason: "runaway loop" }]);
    await expectAccessible(page, testInfo, "kill-pane-error");
    await snapViewport(page, testInfo, "kill-pane-error");
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI surfaces wedged drains, post-merge beads, and `post-merge` closeout
  test("Closed & drains shows progress, closeouts and wedged drains and admits a drain", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    hub.states.c01.board!.drains.push(
      drainView({
        id: "tevel-epic5",
        rank: 4,
        title: "Payments cutover",
        total: 6,
        closed: 4,
        workable: 0,
        needsHuman: ["tevel-q9"],
        postMerge: ["tevel-d4", "tevel-d5"],
        wedged: true,
        wedgedReason: "tevel-q9 needs a person",
      }),
    );
    await page.goto("/repos/c01/drains");

    await expect(page.getByRole("progressbar", { name: "tevel-epic1 progress" })).toHaveAttribute("aria-valuetext", "5 of 8 closed");
    await expect(page.getByText("closeout: release-failed")).toBeVisible();
    await expect(page.getByRole("link", { name: /PR #41/ })).toHaveAttribute("href", "https://github.com/tehomio/tevel/pull/41");
    const wedged = page.getByRole("listitem").filter({ hasText: "tevel-epic5" });
    await expect(wedged.getByText("wedged", { exact: true })).toBeVisible();
    await expect(wedged.getByText("tevel-q9 needs a person")).toBeVisible();
    await expect(wedged.getByText("tevel-d4, tevel-d5")).toBeVisible();
    // A release-failed and a wedged drain both wait on a person.
    const nav = page.getByRole("navigation", { name: "Repository sections" });
    await expect(nav.getByRole("link", { name: /Closed & drains/ })).toHaveText("Closed & drains4 active drains, attention needed");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-drains");
    await snap(page, testInfo, "repo-drains");

    await page.getByLabel("Bead or epic id").fill("tevel-epic9");
    await page.getByRole("button", { name: "Add drain" }).click();
    await expect(page.getByRole("status").filter({ hasText: "Admitted tevel-epic9" })).toBeVisible();
    expect(sent["POST /api/v1/clients/c01/drain-add"]).toEqual([{ beadId: "tevel-epic9" }]);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI surfaces wedged drains, post-merge beads, and `post-merge` closeout
  test("a worker's Closed & drains shows the hub's shared drains, counted on its tab badge and card", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    // The worker's local journal still lists a pre-worker drain; the hub's shared drains replace it.
    const local = repoState();
    local.board!.drains = [drainView({ id: "atlas-old1", title: "Pre-worker drain" })];
    hub.states.w01 = local;
    hub.on("POST", `${HUB_REPO_PATH}/drains/atlas-21/allow`, (req) => {
      record(sent, req);
      return { json: sharedDrains()[0] };
    });
    await page.goto("/repos/w01/drains");

    const panel = page.getByRole("region", { name: /^Shared drains/ });
    await expect(panel.getByRole("progressbar", { name: "atlas-e1 progress" })).toHaveAttribute("aria-valuetext", "7 of 12 closed (58%)");
    await expect(panel.getByText("closeout: release-failed")).toBeVisible();
    await expect(panel.getByRole("button", { name: "Remove drain atlas-e2" })).toBeVisible();
    const wedged = panel.getByRole("listitem").filter({ hasText: "Edge cache rollout" });
    await expect(wedged.getByText("wedged", { exact: true })).toBeVisible();
    await expect(wedged.getByText("atlas-33 needs a person; atlas-34 is blocked on it")).toBeVisible();
    await expect(wedged.getByText("closeout: post-merge")).toBeVisible();
    await expect(wedged.getByText("atlas-33, atlas-34")).toBeVisible();
    await expect(wedged.getByRole("link", { name: /PR #52/ })).toHaveAttribute("href", "https://github.com/tehomio/atlas/pull/52");
    await expect(panel.getByLabel(`Drain bead for ${HUB_REPO}`)).toBeVisible();
    await expect(page.getByText("atlas-old1")).toHaveCount(0);
    // atlas-e1 is in progress and atlas-e2 and atlas-e3 are closing out: all are active, and the
    // release-failed atlas-e2 and wedged atlas-e3 wait on a person.
    const nav = page.getByRole("navigation", { name: "Repository sections" });
    await expect(nav.getByRole("link", { name: /Closed & drains/ })).toHaveText("Closed & drains3 active drains, attention needed");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-worker-drains");
    await snap(page, testInfo, "repo-worker-drains");

    await panel.getByRole("button", { name: "Allow atlas-21" }).click();
    await expect.poll(() => sent[`POST ${HUB_REPO_PATH}/drains/atlas-21/allow`]?.length ?? 0).toBe(1);

    await page.goto("/");
    const card = page.getByRole("article").filter({ has: page.getByRole("link", { name: `${HUB_REPO} (mac-studio)` }) });
    await expect(card.getByText("Drains", { exact: true }).locator("xpath=following-sibling::dd")).toHaveText("3");
  });

  test("done shared drains collapse behind a keyboard-operable Completed toggle on the worker tab and the Overview", async ({ page, hub }, testInfo) => {
    fleet(hub);
    const done: HubDrainEntry = {
      ...sharedDrains()[0],
      beadId: "atlas-e4",
      kind: "bead",
      rank: 2,
      allowed: [],
      setAt: before(86_400),
      progress: drainView({ id: "atlas-e4", title: "Retire the legacy tile server", total: 1, closed: 1, workable: 0, done: true }),
    };
    hub.on("GET", `${HUB_REPO_PATH}/drains`, { json: { hubRepoId: HUB_REPO, drains: [...sharedDrains(), done] } });
    await page.goto("/repos/w01/drains");

    // Worker tab (full-bleed panel): only the active drains show; the done one waits behind the toggle.
    const panel = page.getByRole("region", { name: /^Shared drains/ });
    await expect(panel.getByRole("button", { name: "Remove drain atlas-e2" })).toBeVisible();
    await expect(panel.getByText("atlas-e4")).toHaveCount(0);
    const toggle = panel.getByRole("button", { name: "Completed (1)" });
    await expect(toggle).toHaveAttribute("aria-expanded", "false");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-worker-drains-completed-collapsed");
    await snap(page, testInfo, "repo-worker-drains-completed-collapsed");

    // Keyboard: focus the toggle, Enter expands, Space collapses, focus stays put.
    await toggle.focus();
    await page.keyboard.press("Enter");
    await expect(toggle).toHaveAttribute("aria-expanded", "true");
    await expect(toggle).toBeFocused();
    const controlled = await toggle.getAttribute("aria-controls");
    const completedList = panel.getByRole("list", { name: `Completed shared drains of ${HUB_REPO}` });
    await expect(completedList).toHaveAttribute("id", controlled!);
    await expect(completedList.getByRole("button", { name: "Remove drain atlas-e4" })).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-worker-drains-completed-expanded");
    await page.evaluate(() => window.scrollTo(0, 0)); // fixed bars render mid-page in a scrolled full-page capture
    await snap(page, testInfo, "repo-worker-drains-completed-expanded");
    await page.keyboard.press("Space");
    await expect(toggle).toHaveAttribute("aria-expanded", "false");
    await expect(toggle).toBeFocused();
    await expect(completedList).toHaveCount(0);

    // Overview card: same behavior inside the shared repository article.
    await page.goto("/");
    const shared = page.getByRole("article", { name: new RegExp(HUB_REPO) });
    await expect(shared.getByRole("button", { name: "Remove drain atlas-e2" })).toBeVisible();
    await expect(shared.getByText("atlas-e4")).toHaveCount(0);
    const cardToggle = shared.getByRole("button", { name: "Completed (1)" });
    await cardToggle.focus();
    await expect(cardToggle).toHaveAttribute("aria-expanded", "false");
    await page.evaluate(() => window.scrollTo(0, 0));
    await snap(page, testInfo, "overview-shared-drains-completed-collapsed");
    await page.keyboard.press("Enter");
    await expect(cardToggle).toHaveAttribute("aria-expanded", "true");
    await expect(shared.getByRole("button", { name: "Remove drain atlas-e4" })).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "overview-shared-drains-completed-expanded");
    await page.evaluate(() => window.scrollTo(0, 0));
    await snap(page, testInfo, "overview-shared-drains-completed-expanded");
  });

  test("a shared drain whose epic is blocked shows a waiting pill and its blockers, not a wedged callout", async ({ page, hub }, testInfo) => {
    fleet(hub);
    const waiting: HubDrainEntry = {
      ...sharedDrains()[0],
      beadId: "atlas-e5",
      rank: 3,
      allowed: [],
      setAt: before(600),
      progress: drainView({
        id: "atlas-e5",
        title: "Tile server v3 cutover",
        total: 4,
        closed: 0,
        workable: 0,
        waitingOn: [
          { id: "atlas-e1", title: "Tile cache rewrite", status: "in_progress", priority: 1 },
          { id: "ops-12", status: "open", priority: 2 },
        ],
      }),
    };
    hub.on("GET", `${HUB_REPO_PATH}/drains`, { json: { hubRepoId: HUB_REPO, drains: [...sharedDrains(), waiting] } });
    await page.goto("/repos/w01/drains");

    const panel = page.getByRole("region", { name: /^Shared drains/ });
    const row = panel.getByRole("listitem").filter({ hasText: "Tile server v3 cutover" });
    await expect(row.getByText("waiting", { exact: true })).toBeVisible();
    await expect(row.getByText("wedged", { exact: true })).toHaveCount(0);
    await expect(row.getByText("Waiting on", { exact: true })).toBeVisible();
    const blockers = row.getByRole("list", { name: "Blockers of atlas-e5" }).getByRole("listitem");
    await expect(blockers).toHaveText(["Tile cache rewrite (atlas-e1),", "ops-12"]);
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-worker-drains-waiting");
    await snap(page, testInfo, "repo-worker-drains-waiting");

    // Overview card: the same row inside the shared repository article.
    await page.goto("/");
    const shared = page.getByRole("article", { name: new RegExp(HUB_REPO) });
    const card = shared.getByRole("listitem").filter({ hasText: "Tile server v3 cutover" });
    await expect(card.getByText("waiting", { exact: true })).toBeVisible();
    await expect(card.getByRole("list", { name: "Blockers of atlas-e5" })).toContainText("Tile cache rewrite (atlas-e1)");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "overview-shared-drains-waiting");
    await page.evaluate(() => window.scrollTo(0, 0));
    await snap(page, testInfo, "overview-shared-drains-waiting");
  });

  test("Backlog lists epics, searches and drains a bead in one click", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    await page.goto("/repos/c01/backlog");

    await expect(page.getByText("Offline mode for the field app")).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-backlog");
    await snap(page, testInfo, "repo-backlog");

    await page.getByRole("button", { name: "Drain tevel-epic5" }).click();
    await expect(page.getByRole("button", { name: "tevel-epic5 drained" })).toBeDisabled();
    expect(sent["POST /api/v1/clients/c01/drain-add"]).toEqual([{ beadId: "tevel-epic5" }]);

    await page.getByRole("searchbox", { name: "Search the backlog" }).fill("crash");
    await page.keyboard.press("Enter");
    await expect(page.getByText("Crash when the cache directory is read-only")).toBeVisible();
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart
  test("Questions & research renders approval findings inline", async ({ page, hub }, testInfo) => {
    fleet(hub);
    await page.goto("/repos/c01/questions");

    const findings = page.getByRole("list", { name: "Findings for tevel-r1" }).getByRole("listitem");
    await expect(findings).toHaveCount(3);
    await expect(findings.nth(0)).toContainText("F-1");
    await expect(findings.nth(0)).toContainText("high");
    await expect(findings.nth(0)).toContainText("Stale reads after a primary failover");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-questions-findings");
    await snap(page, testInfo, "repo-questions-findings");
  });

  test("a stale loop is read-only with Forget in its banner; a worker links to its shared repo", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    await page.goto("/repos/c03");

    await expect(page.getByText(/This client is stale/)).toBeVisible();
    await expect(page.getByRole("button", { name: /Kill pane/ })).toHaveCount(0);
    await expectAccessible(page, testInfo, "repo-stale");
    await snap(page, testInfo, "repo-stale");
    await page.getByRole("button", { name: "Forget tehomio/orchard" }).click();
    await page.getByRole("alertdialog").getByRole("button", { name: "Forget client" }).click();
    await expect(page).toHaveURL(/\/$/);
    expect(sent["DELETE /api/v1/clients/c03"]).toHaveLength(1);

    await page.goto("/repos/w01");
    const link = page.getByRole("link", { name: `Shared drains & leases for ${HUB_REPO}` });
    await expect(link).toBeVisible();
    await expectAccessible(page, testInfo, "repo-worker");
    await snap(page, testInfo, "repo-worker");
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Inverted per-repository release-train controls and actionable held PR list
  test("the release train is patch-only by default and offers held pull requests for a person to merge", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    pullRequests(hub, sent);
    await page.goto("/repos/w01");

    const panel = page.getByRole("region", { name: /Release train/ });
    await expect(panel.getByText("Patch-only (default)")).toBeVisible();
    await expect(panel.getByRole("button", { name: "Enter capability mode" })).toBeEnabled();
    await expect(panel.getByRole("checkbox", { name: "Deploy hold" })).not.toBeChecked();
    await expect(panel.getByRole("checkbox", { name: "Release hold" })).not.toBeChecked();

    const held = panel.getByRole("list", { name: /Held for a person/ }).getByRole("listitem");
    await expect(held).toHaveCount(2);
    await expect(held.nth(0).getByRole("link", { name: /#51 feat\(tiles\): vector tile export/ })).toHaveAttribute(
      "href",
      "https://github.com/tehomio/atlas/pull/51",
    );
    await expect(held.nth(0)).toContainText("Capability — held in patch-only");
    await expect(held.nth(0)).toContainText("CI passing");
    await expect(held.nth(0)).toContainText("Up to date");
    await expect(held.nth(1)).toContainText("Major release — human merge required");
    await expect(held.nth(1)).toContainText("CI pending");
    await expect(held.nth(1)).toContainText("Behind main");
    const blocked = held.nth(1).getByRole("button", { name: "Merge #52" });
    await expect(blocked).toBeDisabled();
    await expect(blocked).toHaveAccessibleDescription("Merge unavailable: required checks are still pending.");
    // Keeping the current tab in view scrolls only the tab strip, never the page past the heading.
    expect(await page.evaluate(() => window.scrollY), "landing does not scroll the page").toBe(0);
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-release-train-held");
    await snap(page, testInfo, "repo-release-train-held");

    await held.nth(1).getByRole("button", { name: "Update branch of #52" }).click();
    await expect(held.nth(1).getByRole("status")).toHaveText("Branch update requested.");
    expect(sent[`POST ${HUB_REPO_PATH}/prs/52/update-branch`]).toEqual([{ headSha: "c0ffee00c0ffee00c0ffee00c0ffee00c0ffee00" }]);

    const merge = held.nth(0).getByRole("button", { name: "Merge #51" });
    await merge.click();
    const dialog = page.getByRole("alertdialog", { name: "Merge #51?" });
    await expect(dialog).toContainText("5a1b2c3");
    await expect(dialog).toContainText("one-off human override");
    await expectAccessible(page, testInfo, "repo-release-train-merge-dialog");
    await snapViewport(page, testInfo, "repo-release-train-merge-dialog");
    await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();
    await expect(merge).toBeFocused();
    expect(sent[`POST ${HUB_REPO_PATH}/prs/51/merge`]).toBeUndefined();

    await merge.click();
    await dialog.getByRole("button", { name: "Merge pull request" }).click();
    await expect(dialog).toBeHidden();
    expect(sent[`POST ${HUB_REPO_PATH}/prs/51/merge`]).toEqual([{ headSha: "5a1b2c3d4e5f60718293a4b5c6d7e8f901234567", override: true }]);
    await expect(panel.getByRole("list", { name: /Held for a person/ }).getByRole("listitem")).toHaveCount(1);
  });

  test("release owner shows who owns the release, confirms take over and return, and updates live on SSE", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    let owner = releaseOwner({ hubRepoId: HUB_REPO });
    hub
      .on("GET", `${HUB_REPO_PATH}/release-owner`, () => ({ json: owner }))
      .on("PUT", `${HUB_REPO_PATH}/release-owner`, (req) => {
        record(sent, req);
        const body = req.body as { note?: string; expectedGeneration?: number };
        owner = releaseOwner({
          hubRepoId: HUB_REPO,
          ownerRole: "admin",
          ownerName: "dashboard",
          note: body.note,
          takenAt: before(1),
          lastActiveAt: before(1),
          generation: (body.expectedGeneration ?? 0) + 1,
        });
        return { json: owner };
      })
      .on("DELETE", `${HUB_REPO_PATH}/release-owner`, (req) => {
        record(sent, req);
        owner = releaseOwner({ hubRepoId: HUB_REPO });
        return { json: owner };
      });
    await page.goto("/repos/w01");

    const panel = page.getByRole("region", { name: /Release train/ });
    await expect(panel.getByText("Release owner")).toBeVisible();
    await expect(panel.getByText("Supervisor", { exact: true })).toBeVisible();
    const takeOver = panel.getByRole("button", { name: "Take over" });
    await expect(takeOver).toBeEnabled();

    await takeOver.click();
    const takeDialog = page.getByRole("alertdialog", { name: `Take over release ownership for ${HUB_REPO}?` });
    await expect(takeDialog).toBeVisible();
    await expectAccessible(page, testInfo, "repo-release-owner-takeover-dialog");
    await snapViewport(page, testInfo, "repo-release-owner-takeover-dialog");
    await page.keyboard.press("Escape");
    await expect(takeDialog).toBeHidden();
    await expect(takeOver).toBeFocused();
    expect(sent[`PUT ${HUB_REPO_PATH}/release-owner`]).toBeUndefined();

    await takeOver.click();
    await takeDialog.getByLabel(/^Note/).fill("0.17.0 by hand");
    await takeDialog.getByRole("button", { name: "Take over" }).click();
    await expect(takeDialog).toBeHidden();
    expect(sent[`PUT ${HUB_REPO_PATH}/release-owner`]).toEqual([{ note: "0.17.0 by hand", expectedGeneration: 0 }]);
    await expect(panel.getByText("dashboard", { exact: true })).toBeVisible();
    await expect(panel.getByText(/since/)).toBeVisible();
    await expect(panel.getByText(/0\.17\.0 by hand/)).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-release-owner-admin");
    await snap(page, testInfo, "repo-release-owner-admin");

    // Ownership changes live when an admin takes over from the CLI (hub emits release-train SSE).
    owner = releaseOwner({
      hubRepoId: HUB_REPO,
      ownerRole: "admin",
      ownerName: "aaron",
      prs: [510],
      epics: ["lotan-lgw5"],
      note: "cutting from CLI",
      takenAt: before(120),
      lastActiveAt: before(30),
      generation: 2,
    });
    await hub.emit(page, "release-train", { hubRepoId: HUB_REPO });
    await expect(panel.getByText("aaron", { exact: true })).toBeVisible();
    await expect(panel.getByText("#510")).toBeVisible();
    await expect(panel.getByText("lotan-lgw5")).toBeVisible();
    await expect(panel.getByText(/cutting from CLI/)).toBeVisible();

    const returnBtn = panel.getByRole("button", { name: "Return to supervisor" });
    await returnBtn.click();
    const returnDialog = page.getByRole("alertdialog", { name: `Return release ownership for ${HUB_REPO} to supervisor?` });
    await expect(returnDialog).toContainText("aaron");
    await expectAccessible(page, testInfo, "repo-release-owner-return-dialog");
    await returnDialog.getByRole("button", { name: "Return to supervisor" }).click();
    await expect(returnDialog).toBeHidden();
    expect(sent[`DELETE ${HUB_REPO_PATH}/release-owner`]).toHaveLength(1);
    await expect(panel.getByText("Supervisor", { exact: true })).toBeVisible();
  });

  test("Release PRs lists the tracked Release Please pull requests below the release train and follows release-prs events", async ({ page, hub }, testInfo) => {
    fleet(hub);
    hub.releasePRs = [...atlasReleasePRs(), releasePR({ hubRepoId: "tehomio/other", prNumber: 5 })];
    await page.goto("/repos/w01");

    const train = page.getByRole("region", { name: /Release train/ });
    const panel = page.getByRole("region", { name: /^Release PRs/ });
    await expect(panel.getByRole("heading", { name: "Release PRs 3 in flight" })).toBeVisible();
    expect((await train.boundingBox())!.y, "the panel sits below the release train").toBeLessThan((await panel.boundingBox())!.y);

    // In flight by number, then the latest release; another repository's pull request never shows.
    const rows = panel.getByRole("list").getByRole("listitem");
    await expect(rows).toHaveCount(4);
    await expect(rows.nth(0).getByRole("link", { name: /#71 chore\(main\): release tiles 1\.4\.0/ })).toHaveAttribute(
      "href",
      "https://github.com/tehomio/atlas/pull/71",
    );
    for (const text of ["Awaiting approval", "minor", "CI passing", "Mergeable", "component tiles", "version 1.4.0"]) {
      await expect(rows.nth(0)).toContainText(text);
    }
    await expect(rows.nth(0).getByRole("link", { name: "Pending approvals" })).toHaveAttribute("href", "/supervisors");
    await expect(rows.nth(1)).toContainText("Failed");
    await expect(rows.nth(1)).toContainText("major");
    await expect(rows.nth(1)).toContainText("merged as 7272727");
    await expect(rows.nth(1)).toContainText("Error: release workflow failed: the arm64 build timed out");
    await expect(rows.nth(1)).not.toContainText("CI ");
    await expect(rows.nth(1).getByRole("link", { name: /Release workflow\s*of #72/ })).toHaveAttribute(
      "href",
      "https://github.com/tehomio/atlas/actions/runs/72",
    );
    await expect(rows.nth(2)).toContainText("Syncing branch");
    await expect(rows.nth(2)).toContainText("Behind main");
    await expect(rows.nth(2)).toContainText("CI unknown");
    await expect(rows.nth(3)).toContainText("Released");
    await expect(rows.nth(3).getByRole("link", { name: /Release workflow tiles-v1\.3\.2\s*of #69/ })).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-release-prs");
    await snap(page, testInfo, "repo-release-prs");

    // The hub merged #71 and the release workflow is running: the row follows the release-prs event.
    hub.releasePRs = hub.releasePRs.map((p) =>
      p.prNumber === 71 ? { ...p, state: "verifying_release", approvalId: "", mergeSha: "7171717171717171717171717171717171717171" } : p,
    );
    await hub.emit(page, "release-prs", { hubRepoId: HUB_REPO });
    await expect(rows.nth(0)).toContainText("Verifying release");
    await expect(rows.nth(0)).toContainText("merged as 7171717");
    await expect(rows.nth(0)).not.toContainText("CI passing");
    await expect(panel.getByRole("heading", { name: "Release PRs 3 in flight" })).toBeVisible();
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Per-repository Dependencies tab for pending dependency updates
  test("Dependencies lists pending dependency updates with bump kinds and admin controls", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    pullRequests(hub, sent);
    await page.goto("/repos/w01/dependencies");

    const tab = page.getByRole("navigation", { name: "Repository sections" }).getByRole("link", { name: /Dependencies/ });
    await expect(tab).toHaveAttribute("aria-current", "page");
    await expect(tab).toContainText("4");
    // The tab strip scrolls sideways on a phone: the current tab and its badge stay inside it.
    const clipped = await tab.evaluate((el) => {
      const strip = el.closest("nav")!.getBoundingClientRect();
      const item = el.getBoundingClientRect();
      return Math.max(0, strip.left - item.left, item.right - strip.right);
    });
    expect(clipped, "current tab is not clipped by the tab strip").toBeLessThanOrEqual(1);
    const rows = page.getByRole("list", { name: /Pending dependency updates/ }).getByRole("listitem");
    await expect(rows).toHaveCount(4);
    await expect(rows.nth(0)).toContainText("major");
    await expect(rows.nth(0)).toContainText("renovate[bot]");
    await expect(rows.nth(0).getByRole("link", { name: /#61/ })).toHaveAttribute("href", "https://github.com/tehomio/atlas/pull/61");
    await expect(rows.nth(1)).toContainText("minor");
    await expect(rows.nth(1)).toContainText("Draft");
    await expect(rows.nth(1).getByRole("button", { name: "Merge #62" })).toBeDisabled();
    await expect(rows.nth(2)).toContainText("digest");
    await expect(rows.nth(2)).toContainText("Merge conflict");
    await expect(rows.nth(2).getByRole("button", { name: "Merge #63" })).toBeDisabled();
    await expect(rows.nth(3)).toContainText("patch");
    await expect(rows.nth(3)).toContainText("Behind main");
    expect(await page.evaluate(() => window.scrollY), "landing does not scroll the page").toBe(0);
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-dependencies");
    await snap(page, testInfo, "repo-dependencies");

    await rows.nth(3).getByRole("button", { name: "Update branch of #64" }).click();
    await expect(rows.nth(3).getByRole("status")).toHaveText("Branch update requested.");
    expect(sent[`POST ${HUB_REPO_PATH}/prs/64/update-branch`]).toEqual([{ headSha: "6464646464646464646464646464646464646464" }]);

    await rows.nth(0).getByRole("button", { name: "Merge #61" }).click();
    const dialog = page.getByRole("alertdialog", { name: "Merge #61?" });
    await dialog.getByRole("button", { name: "Merge pull request" }).click();
    await expect(dialog).toBeHidden();
    expect(sent[`POST ${HUB_REPO_PATH}/prs/61/merge`]).toEqual([{ headSha: "61616161aaaaaaaabbbbbbbbccccccccdddddddd", override: true }]);
    await expect(rows).toHaveCount(3);
    await expect(tab).toContainText("3");
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Per-repository Dependencies tab for pending dependency updates
  test("Dependencies explains a standalone loop and a quiet repository", async ({ page, hub }, testInfo) => {
    fleet(hub);
    await page.goto("/repos/c01/dependencies");
    await expect(page.getByText(/This loop is standalone/)).toBeVisible();

    await page.goto("/repos/w01/dependencies");
    await expect(page.getByText("No pending dependency updates.")).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-dependencies-empty");
    await snap(page, testInfo, "repo-dependencies-empty");
  });

  test("a release train the gateway keeps failing offers Retry and recovers on it", async ({ page, hub }, testInfo) => {
    fleet(hub);
    hub.allowConsole(/503 \(Service Unavailable\)/);
    let outage = true;
    let attempts = 0;
    hub.on("GET", `${HUB_REPO_PATH}/release-train`, () => {
      attempts++;
      if (outage) return { status: 503, json: { error: "unavailable", message: "upstream restarting" } };
      return { json: releaseTrain({ lastMajorTag: "v2.0.0", updatedBy: "", updatedAt: "", heldPrs: [], dependencyPrs: [] }) };
    });
    await page.goto("/repos/w01");

    // The bounded backoff (about 2.5s) runs out before the error shows.
    await expect(page.getByRole("alert")).toHaveText("Release train: unavailable: upstream restarting", { timeout: 10_000 });
    expect(attempts).toBe(4);
    const retry = page.getByRole("button", { name: "Retry loading release train" });
    await expect(retry).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-release-train-error");
    await snap(page, testInfo, "repo-release-train-error");

    // A keyboard Retry that fails again leaves focus on Retry, not on <body>.
    await retry.focus();
    await page.keyboard.press("Enter");
    await expect(retry).toHaveAttribute("aria-disabled", "true");
    await expect(retry).not.toHaveAttribute("aria-disabled", /.*/, { timeout: 10_000 });
    expect(attempts).toBe(8);
    await expect(retry).toBeFocused();

    outage = false;
    await retry.click();
    await expect(page.getByText("Patch-only (default)")).toBeVisible();
    await expect(retry).toHaveCount(0);
  });
});

/** An active grant made at NOW for ms; noExpiry when ms is null. */
function activeGrant(ms: number | null, over: Partial<HubDeployAuthStatus> = {}): HubDeployAuthStatus {
  return deployAuth({
    hubRepoId: HUB_REPO,
    active: true,
    effective: true,
    status: "active",
    grant: {
      grantId: "grant-1",
      grantedBy: "ops@tehom.io",
      grantedAt: before(0),
      expiresAt: ms === null ? "" : new Date(NOW + ms).toISOString().replace(/\.\d+Z$/, "Z"),
      noExpiry: ms === null,
      note: "release week",
    },
    ...over,
  });
}

/** Serves the shared repository's deploy authorization at auth(), on both GET deploy-auth and GET /repos; records PUT and DELETE. */
function deployAuthRoutes(hub: HubMock, sent: Sent, initial: HubDeployAuthStatus) {
  let auth = initial;
  const set = (next: HubDeployAuthStatus) => (auth = next);
  hub
    .on("GET", "/api/v1/repos", () => ({ json: { repos: [{ ...hubRepo, deployAuth: auth }] } }))
    .on("GET", `${HUB_REPO_PATH}/deploy-auth`, () => ({ json: auth }))
    .on("PUT", `${HUB_REPO_PATH}/deploy-auth`, (req) => {
      record(sent, req);
      const body = req.body as { duration?: string; noExpiry?: boolean };
      const hours = body.duration ? Number.parseInt(body.duration, 10) : 0;
      return { json: set(activeGrant(body.noExpiry ? null : hours * 3_600_000)) };
    })
    .on("DELETE", `${HUB_REPO_PATH}/deploy-auth`, (req) => {
      record(sent, req);
      return {
        json: set(deployAuth({ hubRepoId: HUB_REPO, status: "revoked", grant: auth.grant, revokedBy: "ops@tehom.io", revokedAt: before(0), revokeNote: (req.body as { note?: string }).note ?? "" })),
      };
    });
  return { set, get: () => auth };
}

// @spec-ref: openspec/specs/lotan/web/spec.md#Hub UI surfaces and manages repo-level blanket deploy authorization
test.describe("deploy authorization", () => {
  test("a 4h grant from the repository page counts down, follows deploy-hold and deploy-auth events, and shows on the Overview", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    const auth = deployAuthRoutes(hub, sent, deployAuth({ hubRepoId: HUB_REPO }));
    await page.goto("/repos/w01");

    const panel = page.getByRole("region", { name: "Deploy authorization" });
    await expect(panel.getByText("Not authorized")).toBeVisible();
    const toggle = panel.getByRole("button", { name: `Grant deploy authorization for ${HUB_REPO}` });
    await toggle.click();
    await expect(toggle).toHaveAttribute("aria-expanded", "true");
    const form = panel.getByRole("form", { name: `Grant blanket deploy authorization for ${HUB_REPO}` });
    // Keyboard: the lifetime presets are one radio group; arrows move the choice.
    const four = form.getByRole("radio", { name: "4h", exact: true });
    await expect(four).toBeChecked();
    await four.focus();
    await page.keyboard.press("ArrowRight");
    await expect(form.getByRole("radio", { name: "8h", exact: true })).toBeChecked();
    await page.keyboard.press("ArrowLeft");
    await expect(four).toBeChecked();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-deploy-auth-form");
    await snap(page, testInfo, "repo-deploy-auth-form");

    await form.getByRole("button", { name: "Grant 4h" }).click();
    await expect(panel.getByText("Deploys authorized")).toBeVisible();
    await expect(panel.getByText("4h 00m left")).toBeVisible();
    await expect(panel.getByRole("button", { name: `Revoke deploy authorization for ${HUB_REPO}` })).toBeVisible();
    await expect(form).toHaveCount(0);
    await expect(panel.getByRole("button", { name: `Replace grant of deploy authorization for ${HUB_REPO}` })).toBeFocused();
    expect(sent[`PUT ${HUB_REPO_PATH}/deploy-auth`]).toEqual([{ duration: "4h" }]);
    await expectAccessible(page, testInfo, "repo-deploy-auth-active");
    await snap(page, testInfo, "repo-deploy-auth-active");

    // Someone sets the deploy hold: the release-train event flips the panel to blocked.
    const quietTrain = { heldPrs: [], dependencyPrs: [], updatedBy: "", updatedAt: "" };
    hub.on("GET", `${HUB_REPO_PATH}/release-train`, () => ({
      json: releaseTrain({ ...quietTrain, deployHold: auth.get().deployHold, holdReason: auth.get().holdReason }),
    }));
    auth.set({ ...auth.get(), deployHold: true, effective: false, holdReason: "incident 42 under review" });
    await hub.emit(page, "release-train", { hubRepoId: HUB_REPO });
    const hold = panel.getByRole("note", { name: "Blocked by deploy hold" });
    await expect(hold).toContainText("incident 42 under review");
    await expectAccessible(page, testInfo, "repo-deploy-auth-held");
    await snap(page, testInfo, "repo-deploy-auth-held");

    // The Overview's repository card shows the same, and follows deploy-auth events live.
    await page.goto("/");
    const card = page.getByRole("article", { name: new RegExp(HUB_REPO) });
    const cardPanel = card.getByRole("region", { name: "Deploy authorization" });
    await expect(cardPanel.getByRole("note", { name: "Blocked by deploy hold" })).toBeVisible();
    await expect(cardPanel.getByText("4h 00m left")).toBeVisible();
    auth.set({ ...auth.get(), deployHold: false, effective: true, holdReason: "" });
    await hub.emit(page, "deploy-auth", { hubRepoId: HUB_REPO });
    await expect(cardPanel.getByRole("note")).toHaveCount(0);
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "overview-deploy-auth");
    await page.evaluate(() => window.scrollTo(0, 0));
    await snap(page, testInfo, "overview-deploy-auth");
  });

  test("Revoke and a no-expiry grant each ask in an accessible dialog", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    deployAuthRoutes(hub, sent, activeGrant(2 * 3_600_000));
    await page.goto("/");

    const cardPanel = page.getByRole("article", { name: new RegExp(HUB_REPO) }).getByRole("region", { name: "Deploy authorization" });
    const revoke = cardPanel.getByRole("button", { name: `Revoke deploy authorization for ${HUB_REPO}` });
    await revoke.click();
    const dialog = page.getByRole("alertdialog", { name: "Revoke the blanket deploy authorization?" });
    await expect(dialog).toBeVisible();
    await expectAccessible(page, testInfo, "deploy-auth-revoke-dialog");
    await snapViewport(page, testInfo, "deploy-auth-revoke-dialog");
    await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();
    await expect(revoke).toBeFocused();
    expect(sent[`DELETE ${HUB_REPO_PATH}/deploy-auth`]).toBeUndefined();

    await revoke.click();
    await dialog.getByLabel(/Note/).fill("incident opened");
    await dialog.getByRole("button", { name: "Revoke authorization" }).click();
    await expect(dialog).toBeHidden();
    await expect(cardPanel.getByText("Authorization revoked")).toBeVisible();
    expect(sent[`DELETE ${HUB_REPO_PATH}/deploy-auth`]).toEqual([{ note: "incident opened" }]);
    const toggle = cardPanel.getByRole("button", { name: `Grant deploy authorization for ${HUB_REPO}` });
    await expect(toggle).toBeFocused();

    await toggle.click();
    const form = cardPanel.getByRole("form", { name: `Grant blanket deploy authorization for ${HUB_REPO}` });
    await form.getByText("No expiry", { exact: true }).click();
    await form.getByRole("button", { name: "Grant with no expiry…" }).click();
    const confirm = page.getByRole("alertdialog", { name: "Grant deploy authorization with no expiry?" });
    await expect(confirm).toBeVisible();
    await expectAccessible(page, testInfo, "deploy-auth-no-expiry-dialog");
    await snapViewport(page, testInfo, "deploy-auth-no-expiry-dialog");
    await confirm.getByRole("button", { name: "Grant with no expiry" }).click();
    await expect(confirm).toBeHidden();
    await expect(cardPanel.getByText("No expiry", { exact: true })).toBeVisible();
    expect(sent[`PUT ${HUB_REPO_PATH}/deploy-auth`]).toEqual([{ noExpiry: true }]);
  });
});

// @spec-ref: openspec/changes/supervisor-vault-and-ops-autonomy/specs/lotan/web/spec.md#Hub Web UI surfaces drain holds, wake health counters, and CI-brokered deploy tiers
test.describe("drain holds and CI deploy jobs", () => {
  test("a held shared drain shows its hold badge and reason, and Unhold and Hold each ask in an accessible dialog", async ({ page, hub }, testInfo) => {
    const sent = fleet(hub);
    let drains: HubDrainEntry[] = sharedDrains().map((d) =>
      d.beadId === "atlas-e1" ? { ...d, holdCloseout: true, holdReason: "apply vault/prod before closeout", heldBy: "aaron" } : d,
    );
    hub
      .on("GET", `${HUB_REPO_PATH}/drains`, () => ({ json: { hubRepoId: HUB_REPO, drains } }))
      .on("PUT", /\/drains\/[^/]+\/hold$/, (req) => {
        record(sent, req);
        const bead = decodeURIComponent(req.path.split("/").at(-2)!);
        const body = req.body as { holdCloseout: boolean; reason?: string };
        drains = drains.map((d) =>
          d.beadId === bead
            ? { ...d, holdCloseout: body.holdCloseout, holdReason: body.reason ?? "", heldBy: body.holdCloseout ? "dashboard" : "" }
            : d,
        );
        return { json: drains.find((d) => d.beadId === bead) };
      });
    await page.goto("/repos/w01/drains");

    const panel = page.getByRole("region", { name: /^Shared drains/ });
    const held = panel.getByRole("listitem").filter({ hasText: "Tile cache rewrite" });
    await expect(held.getByText("closeout held", { exact: true })).toBeVisible();
    await expect(held.getByText("Closeout held by aaron:")).toBeVisible();
    await expect(held.getByText("apply vault/prod before closeout")).toBeVisible();
    // The meter's counts, its workable count and the Unhold button never overlap, even on a phone.
    const boxes = await Promise.all(
      [held.getByText("58%", { exact: true }), held.getByText("7/12", { exact: true }), held.getByText("3 workable"), held.getByRole("button", { name: /^Unhold/ })].map(
        async (l) => (await l.boundingBox())!,
      ),
    );
    for (const [i, a] of boxes.entries()) {
      for (const b of boxes.slice(i + 1)) {
        const apart = a.x + a.width <= b.x || b.x + b.width <= a.x || a.y + a.height <= b.y || b.y + b.height <= a.y;
        expect(apart, "the drain row's meter, workable count and Unhold do not overlap").toBe(true);
      }
    }
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-worker-drains-held");
    await snap(page, testInfo, "repo-worker-drains-held");

    const unhold = held.getByRole("button", { name: "Unhold closeout of atlas-e1" });
    await unhold.click();
    const dialog = page.getByRole("alertdialog", { name: "Release the closeout hold on atlas-e1?" });
    await expect(dialog).toContainText("Admin only.");
    await expectAccessible(page, testInfo, "drain-unhold-dialog");
    await snapViewport(page, testInfo, "drain-unhold-dialog");
    await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();
    await expect(unhold).toBeFocused();
    expect(sent[`PUT ${HUB_REPO_PATH}/drains/atlas-e1/hold`]).toBeUndefined();

    await unhold.click();
    await dialog.getByRole("button", { name: "Unhold closeout" }).click();
    await expect(dialog).toBeHidden();
    expect(sent[`PUT ${HUB_REPO_PATH}/drains/atlas-e1/hold`]).toEqual([{ holdCloseout: false }]);
    await hub.emit(page, "drains", { hubRepoId: HUB_REPO });
    await expect(held.getByText("closeout held", { exact: true })).toHaveCount(0);

    // Hold the wedged atlas-e3 with a reason.
    const wedged = panel.getByRole("listitem").filter({ hasText: "Edge cache rollout" });
    await wedged.getByRole("button", { name: "Hold closeout of atlas-e3" }).click();
    const hold = page.getByRole("alertdialog", { name: "Hold the closeout of atlas-e3?" });
    await hold.getByLabel(/Reason/).fill("wait for the CDN cutover window");
    await expectAccessible(page, testInfo, "drain-hold-dialog");
    await snapViewport(page, testInfo, "drain-hold-dialog");
    await hold.getByRole("button", { name: "Hold closeout" }).click();
    await expect(hold).toBeHidden();
    expect(sent[`PUT ${HUB_REPO_PATH}/drains/atlas-e3/hold`]).toEqual([{ holdCloseout: true, reason: "wait for the CDN cutover window" }]);
    await hub.emit(page, "drains", { hubRepoId: HUB_REPO });
    await expect(wedged.getByText("closeout held", { exact: true })).toBeVisible();
    await expect(wedged.getByText("wait for the CDN cutover window")).toBeVisible();
  });

  test("the repository page follows its CI deploy jobs with their status, approval tier and result", async ({ page, hub }, testInfo) => {
    fleet(hub);
    const floorReason =
      'hubdeploy: deploy requires an approved approval (never_blanket: requires per-run RoleAdmin approval; approval is "pending")';
    const entry = (over: Record<string, unknown>) => ({
      auditId: "a1",
      at: before(600),
      actorRole: "supervisor",
      actorName: "lotan-supervisor",
      actorTokenId: "",
      hubRepoId: HUB_REPO,
      action: "deploy.exec",
      target: "atlas-d1",
      outcome: "ok",
      reason: "",
      detail: {},
      ...over,
    });
    const job = (over: Record<string, unknown>) => ({
      jobId: "job-vault",
      adapter: "vault-prod",
      hubRepoId: HUB_REPO,
      bead: "atlas-d1",
      deploySha: "c0ffee0123456789c0ffee0123456789c0ffee01",
      status: "running",
      workflowRepo: "tehomio/tevel",
      workflowFile: "deploy-vault.yml",
      workflowRef: "main",
      target: "vault/prod",
      lockKey: "tf-vault-prod",
      dispatchedAt: before(540),
      claimDeadline: before(-360),
      updatedAt: before(480),
      claim: { runId: "123456", repository: "tehomio/tevel", workflowRef: "tehomio/tevel/.github/workflows/deploy-vault.yml@refs/heads/main", claimedAt: before(480) },
      ...over,
    });
    hub
      .on("GET", "/api/v1/audit", (req) => ({
        json: {
          entries:
            req.search.get("action") === "deploy.exec" && req.search.get("hub_repo_id") === HUB_REPO
              ? [
                  entry({ auditId: "a3", at: before(120), target: "dns", detail: { adapter: "dns", jobId: "job-dns", dispatched: true } }),
                  entry({ auditId: "a2", detail: { adapter: "vault-prod", approvalId: "ap-vault", jobId: "job-vault", dispatched: true } }),
                  entry({ outcome: "denied", at: before(900), reason: floorReason, detail: { adapter: "vault-prod", approvalId: "ap-vault" } }),
                ]
              : [],
        },
      }))
      .on("GET", `${HUB_REPO_PATH}/deploy-jobs/job-vault`, { json: job({}) })
      .on("GET", `${HUB_REPO_PATH}/deploy-jobs/job-dns`, {
        json: job({
          jobId: "job-dns",
          adapter: "dns",
          bead: "",
          target: "dns",
          lockKey: "",
          workflowFile: "deploy-dns.yml",
          status: "failed",
          dispatchedAt: before(180),
          updatedAt: before(60),
          claim: { runId: "123460", repository: "tehomio/tevel", workflowRef: "", claimedAt: before(170) },
          result: {
            status: "failed",
            summary: "terraform apply failed: cloudflare_record.www already exists",
            plan: { add: 1, change: 0, destroy: 0 },
            reportedAt: before(60),
          },
        }),
      });
    await page.goto("/repos/w01");

    const panel = page.getByRole("region", { name: /CI deploy jobs/ });
    const rows = panel.getByRole("listitem");
    await expect(rows).toHaveCount(2);
    await expect(rows.nth(0)).toContainText("Failed");
    await expect(rows.nth(0)).toContainText("Plan: 1 to add, 0 to change, 0 to destroy");
    await expect(rows.nth(0)).toContainText("terraform apply failed: cloudflare_record.www already exists");
    await expect(rows.nth(0)).not.toContainText("never_blanket");
    await expect(rows.nth(1)).toContainText("Running");
    await expect(rows.nth(1)).toContainText("never_blanket · per-run approval");
    await expect(rows.nth(1)).toContainText("tf-vault-prod");
    await expect(rows.nth(1).getByRole("link", { name: /#123456/ })).toHaveAttribute(
      "href",
      "https://github.com/tehomio/tevel/actions/runs/123456",
    );
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "repo-ci-deploy-jobs");
    await snap(page, testInfo, "repo-ci-deploy-jobs");
  });
});
