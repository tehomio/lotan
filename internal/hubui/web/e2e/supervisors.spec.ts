// The Supervisors list and the /supervisors/:id workstation: Delete on stale
// supervisors, the fleet's active Release Please pull requests beside the
// release-pr-merge approval cards, the two-column layout (Drains-first tabbed primary column with
// Chat & wakes on demand beside a sticky rail), safe Markdown chat that
// follows the end with "Jump to latest", the Cmd/Ctrl+Enter composer,
// dialog-confirmed controls, the dangerous deploy badge, and escalations split
// into Needs decision (with Park), a quiet Parked panel and a collapsed
// Triaging panel. Screen data lives
// here; builders come from ./fixtures. Runs in desktop/mobile x dark/light
// projects (playwright.config.ts).
import {
  before,
  client,
  escalation,
  expect,
  expectAccessible,
  question,
  releasePR,
  repoState,
  snap,
  supervisor,
  test,
  type HubMock,
  type MockRequest,
} from "./fixtures";
import type { Locator, Page, TestInfo } from "@playwright/test";
import path from "node:path";
import type { ServerApproval, SupervisorEvent, SupervisorRuntimeState } from "../src/types";

const EVENTS = "/api/v1/supervisors/sup-1/events";

function runtime(over: Partial<SupervisorRuntimeState> = {}): SupervisorRuntimeState {
  return {
    supervisorId: "sup-1",
    updatedAt: before(5),
    sessionGeneration: 4,
    pluginFingerprint: "f1",
    recyclePending: false,
    recycleReason: "",
    activeTurn: true,
    context: { estimatedTokens: 61_200, trimHighTokens: 80_000, trimTargetTokens: 48_000, trimCount: 3, lastTrimAt: before(2_700) },
    activeSkills: ["supervisor-deploy", "lotan-ux-verify"],
    activePlugins: [
      { name: "notifier", version: "1.4.0", enabled: true },
      { name: "pager", version: "0.9.2", enabled: false },
    ],
    inFlightSubagents: [
      { id: "sub-41", kind: "deploy", repo: "tehomio/tevel", target: "tevel-d1", persona: "deployer", startedAt: before(240), status: "running" },
    ],
    pendingApprovals: [
      {
        id: "ap-1",
        kind: "deploy",
        repo: "tehomio/tevel",
        summary: "Deploy tevel-d1: ingress change to prod",
        details: JSON.stringify({
          dangerous: true,
          matches: ["infra/terraform/prod/main.tf"],
          callout: "Touches the prod terraform root",
          bead: "tevel-d1",
          title: "Roll out the ingress change to prod",
          epic: { id: "tevel-e1", title: "Ingress rework" },
          labels: ["deploy", "infra"],
          description: "Apply the terraform root\n- run the smoke probe",
          files: ["infra/terraform/prod"],
        }),
        createdAt: before(420),
      },
      {
        id: "ap-2",
        kind: "research",
        repo: "tehomio/tevel",
        summary: "Start the cache invalidation study",
        details: "Budget: 2 runs",
        createdAt: before(900),
      },
    ],
    resetCounters: {},
    lastStatusSnapshot: {
      generatedAt: before(60),
      summaryText:
        "tehomio/tevel: 2 drains, 2 running, 1 attention, 1 questions\ntehomio/lotan: 2 drains, 1 running, 0 attention, 0 questions\ntehomio/shachar: 0 drains, 0 running, 0 attention, 0 questions",
      instances: [],
    },
    ...over,
  };
}

function event(over: Partial<SupervisorEvent>): SupervisorEvent {
  return {
    kind: "SUPERVISOR_EVENT_KIND_UNSPECIFIED",
    at: before(30),
    text: "",
    wakeReason: "",
    toolName: "",
    recyclePending: false,
    recycleReason: "",
    approval: null,
    context: null,
    statusSnapshot: null,
    ...over,
  };
}

const REPLY = [
  "## Deploy status",
  "**tevel-d1** is waiting on your approval; see [PR #42](https://github.com/tehomio/tevel/pull/42).",
  "",
  "- the smoke probe passed on staging",
  "- `infra/terraform/prod` changes the ingress",
  "",
  "```sh",
  "terraform -chdir=infra/terraform/prod plan",
  "```",
  "",
  "<img src=x onerror=alert(1)> [not a link](javascript:alert(1))",
].join("\n");

/** Requests the page sent to the supervisor endpoints, by "METHOD path". */
type Sent = Record<string, unknown[]>;

function record(sent: Sent, req: MockRequest) {
  (sent[`${req.method} ${req.path}`] ??= []).push(req.body);
}

/** One managed live supervisor with 3 repos (active drains + busy stream), a plain live one and a stale one. */
function workstation(hub: HubMock): Sent {
  const sent: Sent = {};
  const tevelState = repoState({ questions: [question()] });
  tevelState.board!.drains = [
    {
      id: "tevel-e1",
      kind: "epic",
      title: "Ingress rework",
      status: "in_progress",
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
      setAt: before(3_600),
      closeout: null,
    },
    {
      id: "tevel-e2",
      kind: "epic",
      title: "Session cookie rotation",
      status: "in_progress",
      priority: 2,
      rank: 1,
      note: "",
      total: 5,
      closed: 2,
      workable: 0,
      blocked: ["tevel-e2.4"],
      needsHuman: ["tevel-e2.3"],
      noAuto: [],
      pulledIn: [],
      outside: [],
      done: false,
      setBy: "operator",
      setAt: before(1_800),
      closeout: null,
      postMerge: ["tevel-e2.5"],
      wedged: true,
      wedgedReason: "tevel-e2.3 needs a person; tevel-e2.4 is blocked on it",
    },
    {
      id: "tevel-e0",
      kind: "epic",
      title: "Completed baseline",
      status: "closed",
      priority: 2,
      rank: 2,
      note: "",
      total: 4,
      closed: 4,
      workable: 0,
      blocked: [],
      needsHuman: [],
      noAuto: [],
      pulledIn: [],
      outside: [],
      done: true,
      setBy: "operator",
      setAt: before(7_200),
      closeout: null,
    },
  ];
  hub.clients = [
    client({ clientId: "c01", repoName: "tehomio/tevel", repoKey: "tehomio/tevel" }),
    client({
      clientId: "c02",
      repoName: "tehomio/lotan",
      repoKey: "tehomio/lotan",
      mode: "worker",
      hubRepoId: "tehomio/lotan",
    }),
    client({ clientId: "c03", repoName: "tehomio/shachar", repoKey: "tehomio/shachar" }),
  ];
  hub.states = { c01: tevelState, c03: repoState() };
  hub.supervisors = [
    supervisor({
      host: "control-01",
      statusText: "watching 3 repos",
      terminalClientId: "c01",
      managedRepos: ["tehomio/tevel", "tehomio/lotan", "tehomio/shachar"],
      managedRuntime: true,
      contextTokens: 61_200,
      contextHighTokens: 80_000,
      pendingApprovals: 2,
      inFlightSubagents: 1,
    }),
    supervisor({ supervisorId: "sup-3", host: "ci-runner", statusText: "", terminalClientId: "" }),
    supervisor({
      supervisorId: "sup-2",
      host: "old-laptop",
      statusText: "",
      terminalClientId: "",
      status: "SUPERVISOR_STATUS_STALE",
      lastSeen: before(9_000),
    }),
  ];
  hub.stream(EVENTS, [
    { event: "snapshot", data: runtime() },
    { event: "event", data: event({ kind: "SUPERVISOR_EVENT_KIND_WAKE", wakeReason: "PR #42 checks passed", at: before(200) }) },
    { event: "event", data: event({ kind: "SUPERVISOR_EVENT_KIND_TOOL_START", toolName: "lotan_status", at: before(190) }) },
    { event: "event", data: event({ kind: "SUPERVISOR_EVENT_KIND_OPERATOR_MESSAGE", text: "What is blocking tevel-d1?", at: before(120) }) },
    { event: "event", data: event({ kind: "SUPERVISOR_EVENT_KIND_MESSAGE_END", text: REPLY, at: before(90) }) },
  ]);
  hub
    .on("GET", "/api/v1/repos", {
      json: {
        repos: [
          {
            hubRepoId: "tehomio/lotan",
            repoName: "tehomio/lotan",
            doltHost: "127.0.0.1",
            doltPort: 3306,
            doltDatabase: "lotan",
            doltPrefix: "lotan",
            gitRemoteUrl: "",
            defaultBranch: "main",
            configOverride: false,
            updatedAt: before(15),
            tracker: { ok: true, error: "" },
          },
        ],
      },
    })
    .on("GET", "/api/v1/repos/tehomio%2Flotan/drains", {
      json: {
        hubRepoId: "tehomio/lotan",
        drains: [
          {
            hubRepoId: "tehomio/lotan",
            beadId: "lotan-e4",
            kind: "epic",
            rank: 0,
            note: "",
            setBy: "operator",
            setAt: before(3_600),
            allowed: [],
            closeout: null,
            closeoutFails: 0,
            progress: {
              id: "lotan-e4",
              kind: "epic",
              title: "Hub dispatch lease fencing",
              status: "in_progress",
              priority: 1,
              rank: 0,
              note: "",
              total: 4,
              closed: 3,
              workable: 1,
              blocked: [],
              needsHuman: [],
              noAuto: [],
              pulledIn: [],
              outside: [],
              done: false,
              setBy: "operator",
              setAt: before(3_600),
              closeout: null,
            },
          },
          {
            hubRepoId: "tehomio/lotan",
            beadId: "lotan-e7",
            kind: "epic",
            rank: 1,
            note: "",
            setBy: "operator",
            setAt: before(900),
            allowed: [],
            closeout: null,
            closeoutFails: 0,
            progress: {
              id: "lotan-e7",
              kind: "epic",
              title: "Supervisor drain dashboard",
              status: "in_progress",
              priority: 2,
              rank: 1,
              note: "",
              total: 6,
              closed: 1,
              workable: 4,
              blocked: [],
              needsHuman: [],
              noAuto: [],
              pulledIn: [],
              outside: [],
              done: false,
              setBy: "operator",
              setAt: before(900),
              closeout: null,
            },
          },
        ],
      },
    })
    .on("POST", "/api/v1/supervisors/sup-1/messages", (req) => {
      record(sent, req);
      return { status: 204 };
    })
    .on("POST", "/api/v1/supervisors/sup-1/control", (req) => {
      record(sent, req);
      return { status: 204 };
    })
    .on("DELETE", /^\/api\/v1\/supervisors\/[^/]+$/, (req) => {
      record(sent, req);
      return { status: 204 };
    });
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

/** Pixels between the log's bottom edge and the end of its content. */
const distanceFromEnd = (log: Locator) => log.evaluate((el) => el.scrollHeight - el.scrollTop - el.clientHeight);

test.describe("supervisors list", () => {
  // @spec-ref: openspec/specs/lotan/web/spec.md#Native Supervisor screen in `hubui`
  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  // @spec-ref: openspec/specs/lotan/web/spec.md#Accessible confirmation dialogs for destructive Hub UI actions
  test("shows each supervisor's state and deletes a stale one after confirmation", async ({ page, hub }, testInfo) => {
    const sent = workstation(hub);
    await page.goto("/supervisors");

    await expect(page.getByRole("heading", { name: /^Supervisors/, level: 1 })).toBeVisible();
    const managed = page.getByRole("article", { name: "control-01" });
    await expect(managed.getByRole("meter", { name: "Context tokens for control-01" })).toHaveAttribute("aria-valuenow", "61200");
    await expect(managed.getByText("2 pending approvals")).toBeVisible();
    await expect(managed.getByText("1 active question")).toBeVisible();
    await expect(page.getByRole("button", { name: "Delete supervisor control-01" })).toHaveCount(0);
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "supervisors-list");
    await snap(page, testInfo, "supervisors-list");

    const trigger = page.getByRole("button", { name: "Delete supervisor old-laptop" });
    await trigger.click();
    const dialog = page.getByRole("alertdialog", { name: "Delete supervisor old-laptop?" });
    await expect(dialog).toContainText("sup-2");
    await expectAccessible(page, testInfo, "supervisor-delete-dialog");
    await snapViewport(page, testInfo, "supervisor-delete-dialog");
    await page.keyboard.press("Escape");
    await expect(trigger).toBeFocused();
    expect(sent["DELETE /api/v1/supervisors/sup-2"]).toBeUndefined();

    await trigger.click();
    await dialog.getByRole("button", { name: "Delete supervisor" }).click();
    await expect(dialog).toBeHidden();
    expect(sent["DELETE /api/v1/supervisors/sup-2"]).toHaveLength(1);
    await hub.emit(page, "supervisors", { supervisors: hub.supervisors.filter((s) => s.supervisorId !== "sup-2") });
    await expect(page.getByRole("article", { name: "old-laptop" })).toHaveCount(0);
  });

  test("warns with Admin token while a supervisor is connected with an admin token, and clears live on reconnect", async ({ page, hub }, testInfo) => {
    workstation(hub);
    hub.supervisors[0] = { ...hub.supervisors[0], credentialRole: "admin" };
    hub.supervisors[1] = { ...hub.supervisors[1], credentialRole: "supervisor" };
    hub.supervisors[2] = { ...hub.supervisors[2], credentialRole: "admin" }; // stale: must not warn

    await page.goto("/supervisors");
    const adminCard = page.getByRole("article", { name: "control-01" });
    await expect(adminCard.getByText("Admin token")).toBeVisible();
    await expect(page.getByRole("article", { name: "ci-runner" }).getByText("Admin token")).toHaveCount(0);
    await expect(page.getByRole("article", { name: "old-laptop" }).getByText("Admin token")).toHaveCount(0);
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "supervisors-admin-token");
    await snap(page, testInfo, "supervisors-admin-token");

    await page.goto("/supervisors/sup-1");
    await expect(page.getByRole("heading", { level: 1 }).getByText("Admin token")).toBeVisible();
    await expect(page.getByText(/connected with an admin token instead of a scoped supervisor token/i)).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "supervisor-workstation-admin-token");
    await snap(page, testInfo, "supervisor-workstation-admin-token");

    // Reconnecting with a scoped supervisor token clears the warning live without reload.
    hub.supervisors[0] = { ...hub.supervisors[0], credentialRole: "supervisor" };
    await hub.emit(page, "supervisors", { supervisors: hub.supervisors });
    await expect(page.getByText("Admin token")).toHaveCount(0);
  });
});

test.describe("release pull requests", () => {
  test("lists active Release Please pull requests across repositories and shows what a release-pr-merge approval merges", async ({ page, hub }, testInfo) => {
    const sent = workstation(hub);
    hub.releasePRs = [
      releasePR({
        prNumber: 71,
        component: "tiles",
        version: "1.4.0",
        bumpKind: "minor",
        title: "chore(main): release tiles 1.4.0",
        url: "https://github.com/tehomio/atlas/pull/71",
        state: "awaiting_approval",
        ciState: "success",
        approvalId: "release-pr-0123456789abcdef",
      }),
      releasePR({
        hubRepoId: "tehomio/lotan",
        prNumber: 507,
        version: "0.15.0",
        bumpKind: "minor",
        title: "chore(main): release 0.15.0",
        url: "https://github.com/tehomio/lotan/pull/507",
        state: "failed",
        ciState: "failure",
        lastError: "required check build failed on a1b2c3d",
      }),
      releasePR({ prNumber: 69, state: "released", mergeSha: "6969696969696969696969696969696969696969" }),
    ];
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
        createdAt: before(300),
      },
    ];
    hub
      .on("GET", "/api/v1/approvals", () => ({ json: { approvals } }))
      .on("POST", /^\/api\/v1\/approvals\/[^/]+\/decide$/, (req) => {
        record(sent, req);
        const decided = { ...approvals[0], status: "approved" as const };
        approvals = [];
        return { json: decided };
      });
    await page.goto("/supervisors");

    const card = page.getByRole("article").filter({ hasText: "release-pr-merge" });
    await expect(card.getByRole("link", { name: /#71/ })).toHaveAttribute("href", "https://github.com/tehomio/atlas/pull/71");
    for (const text of ["Componenttiles", "Version1.4.0", "minor", "Heada1b2c3d", "Mergesquash"]) {
      await expect(card).toContainText(text);
    }

    const panel = page.getByRole("region", { name: /^Active release PRs/ });
    const rows = panel.getByRole("list", { name: "Active release PRs" }).getByRole("listitem");
    await expect(rows).toHaveCount(2);
    await expect(rows.nth(0)).toContainText("tehomio/atlas");
    await expect(rows.nth(0)).toContainText("Awaiting approval");
    await expect(rows.nth(0)).toContainText("A person decides the merge under Pending approvals.");
    await expect(rows.nth(1)).toContainText("tehomio/lotan");
    await expect(rows.nth(1).getByRole("link", { name: /#507 chore\(main\): release 0\.15\.0/ })).toHaveAttribute(
      "href",
      "https://github.com/tehomio/lotan/pull/507",
    );
    await expect(rows.nth(1)).toContainText("Failed");
    await expect(rows.nth(1)).toContainText("CI failing");
    await expect(rows.nth(1)).toContainText("Error: required check build failed on a1b2c3d");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "supervisors-release-prs");
    await snap(page, testInfo, "supervisors-release-prs");

    await card.getByRole("button", { name: "Approve" }).click();
    await expect(page.getByText("No approvals are waiting on you.")).toBeVisible();
    expect(sent["POST /api/v1/approvals/release-pr-0123456789abcdef/decide"]).toEqual([{ decision: "approve", note: "" }]);

    // The hub merged #71: its row follows the release-prs event; a release leaves the list.
    hub.releasePRs = hub.releasePRs.map((p) => (p.prNumber === 71 ? { ...p, state: "verifying_release", approvalId: "" } : p));
    await hub.emit(page, "release-prs", { hubRepoId: "tehomio/atlas" });
    await expect(rows.nth(0)).toContainText("Verifying release");
    hub.releasePRs = hub.releasePRs.map((p) => (p.prNumber === 71 ? { ...p, state: "released" } : p));
    await hub.emit(page, "release-prs", { hubRepoId: "tehomio/atlas" });
    await expect(rows).toHaveCount(1);
    await expect(rows.nth(0)).toContainText("tehomio/lotan");
  });
});

test.describe("supervisor workstation", () => {
  // @spec-ref: openspec/specs/lotan/web/spec.md#Native Supervisor screen in `hubui`
  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub self-release control action and deploy blast-radius approval cards
  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart
  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI surfaces wedged drains, post-merge beads, and `post-merge` closeout
  test("leads with active per-epic drains beside the rail, and opens Chat & wakes on demand", async ({ page, hub }, testInfo) => {
    workstation(hub);
    await page.goto("/supervisors/sup-1");

    await expect(page.getByRole("heading", { level: 1 })).toContainText("control-01");
    await expect(page.getByRole("tab", { name: /^Drains/ })).toHaveAttribute("aria-selected", "true");

    const drainsSection = page.getByRole("heading", { name: /^Active drains/ }).locator("xpath=ancestor::section[1]");
    await expect(drainsSection.getByText("Ingress rework")).toBeVisible();
    await expect(drainsSection.getByText("63%")).toBeVisible();
    await expect(drainsSection.getByText("Session cookie rotation")).toBeVisible();
    await expect(drainsSection.getByText("40%")).toBeVisible();
    const wedged = drainsSection.getByRole("listitem").filter({ hasText: "Session cookie rotation" });
    await expect(wedged.getByText("wedged", { exact: true })).toBeVisible();
    await expect(wedged.getByText("tevel-e2.3 needs a person; tevel-e2.4 is blocked on it")).toBeVisible();
    await expect(wedged.getByText("1 post-merge")).toBeVisible();
    await expect(drainsSection.getByText("Hub dispatch lease fencing")).toBeVisible();
    await expect(drainsSection.getByText("75%")).toBeVisible();
    await expect(drainsSection.getByText("Supervisor drain dashboard")).toBeVisible();
    await expect(drainsSection.getByText("17%")).toBeVisible();
    await expect(drainsSection.getByText("No active drains")).toBeVisible();
    await expect(drainsSection.getByText("Completed baseline")).toHaveCount(0);

    const rail = page.getByRole("complementary", { name: "Supervisor controls" });
    await expect(rail.getByRole("meter", { name: "Context tokens" })).toHaveAttribute("aria-valuenow", "61200");
    const dangerous = rail.getByRole("article", { name: "Deploy tevel-d1: ingress change to prod" });
    await expect(dangerous.getByText("dangerous", { exact: true })).toBeVisible();
    await expect(rail.getByRole("article", { name: "Start the cache invalidation study" }).getByText("dangerous", { exact: true })).toHaveCount(0);
    await expect(rail.getByText("sub-41")).toBeVisible();
    await expect(page.getByRole("heading", { name: /Active questions/ })).toContainText("1");

    // Two columns on desktop (rail right of the drains workspace), one stacked column on mobile.
    const drainsBox = (await drainsSection.boundingBox())!;
    const railBox = (await rail.boundingBox())!;
    if (testInfo.project.name.startsWith("desktop")) {
      expect(railBox.x).toBeGreaterThan(drainsBox.x + drainsBox.width);
      expect(Math.abs(railBox.y - drainsBox.y)).toBeLessThan(120);
    } else {
      expect(railBox.y).toBeGreaterThan(drainsBox.y + drainsBox.height);
    }

    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "supervisor-workstation");
    await snap(page, testInfo, "supervisor-workstation");
    await snapViewport(page, testInfo, "supervisor-workstation-viewport");

    // Opening Chat & wakes reveals the accumulated stream without losing events.
    const chatTab = page.getByRole("tab", { name: /Chat & wakes/ });
    await expect(chatTab).toContainText("2");
    await chatTab.click();
    await expect(page).toHaveURL(/\/supervisors\/sup-1\/chat$/);

    const chat = page.getByRole("log", { name: "Supervisor chat" });
    await expect(chat.getByText("PR #42 checks passed")).toBeVisible();
    // The reply renders as Markdown elements; its raw HTML stays text.
    await expect(chat.locator("strong", { hasText: "tevel-d1" })).toBeVisible();
    await expect(chat.getByRole("link", { name: /PR #42/ })).toHaveAttribute("href", "https://github.com/tehomio/tevel/pull/42");
    await expect(chat.locator("pre code")).toHaveText("terraform -chdir=infra/terraform/prod plan");
    await expect(chat.getByText("<img src=x onerror=alert(1)>", { exact: false })).toBeVisible();
    await expect(chat.locator("img")).toHaveCount(0);
    await expect(chat.getByRole("link", { name: "not a link" })).toHaveCount(0);

    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "supervisor-workstation-chat");
    await snap(page, testInfo, "supervisor-workstation-chat");
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart
  test("follows new chat at the end, offers Jump to latest when scrolled up, and sends with Cmd/Ctrl+Enter", async ({ page, hub }) => {
    const sent = workstation(hub);
    await page.goto("/supervisors/sup-1/chat");
    const chat = page.getByRole("log", { name: "Supervisor chat" });
    await expect(chat.getByText("PR #42 checks passed")).toBeVisible();

    for (let i = 1; i <= 20; i++) {
      await hub.emit(page, "event", event({ kind: "SUPERVISOR_EVENT_KIND_TOOL_END", toolName: `step_${i}`, at: before(20) }), EVENTS);
    }
    await expect(chat.getByText("step_20 finished")).toBeVisible();
    expect(await distanceFromEnd(chat)).toBeLessThanOrEqual(48);

    const jump = page.getByRole("button", { name: "Jump to latest" });
    await expect(jump).toHaveCount(0);
    await chat.evaluate((el) => el.scrollTo({ top: 0 }));
    await expect(jump).toBeVisible();
    await hub.emit(page, "event", event({ kind: "SUPERVISOR_EVENT_KIND_MESSAGE_END", text: "All green.", at: before(5) }), EVENTS);
    await expect(chat.getByText("All green.")).toBeAttached();
    expect(await distanceFromEnd(chat), "a reader scrolled up is not yanked to the end").toBeGreaterThan(48);

    await jump.click();
    await expect(jump).toHaveCount(0);
    await expect(chat).toBeFocused();
    expect(await distanceFromEnd(chat)).toBeLessThanOrEqual(48);

    const composer = page.getByLabel("Message to supervisor");
    await composer.fill("Hold the deploy until 17:00.");
    await composer.press("ControlOrMeta+Enter");
    await expect(composer).toHaveValue("");
    expect(sent["POST /api/v1/supervisors/sup-1/messages"]).toEqual([{ text: "Hold the deploy until 17:00." }]);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Native Supervisor screen in `hubui`
  // @spec-ref: openspec/specs/lotan/web/spec.md#Accessible confirmation dialogs for destructive Hub UI actions
  test("Recycle asks in an accessible dialog before it is sent", async ({ page, hub }, testInfo) => {
    const sent = workstation(hub);
    await page.goto("/supervisors/sup-1");

    const trigger = page.getByRole("button", { name: "Recycle session" });
    await trigger.click();
    const dialog = page.getByRole("alertdialog", { name: "Recycle the supervisor session?" });
    await expect(dialog).toBeVisible();
    await expectAccessible(page, testInfo, "supervisor-recycle-dialog");
    await snapViewport(page, testInfo, "supervisor-recycle-dialog");
    await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();
    await expect(trigger).toBeFocused();
    expect(sent["POST /api/v1/supervisors/sup-1/control"]).toBeUndefined();

    await trigger.click();
    await dialog.getByRole("button", { name: "Recycle session" }).click();
    await expect(dialog).toBeHidden();
    await expect(page.getByRole("status").filter({ hasText: "Recycle session requested." })).toBeVisible();
    expect(sent["POST /api/v1/supervisors/sup-1/control"]).toEqual([{ action: "recycle" }]);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  test("a stale supervisor is read-only and can be deleted from its header", async ({ page, hub }, testInfo) => {
    const sent = workstation(hub);
    await page.goto("/supervisors/sup-2");

    await expect(page.getByText(/runtime is not connected/)).toBeVisible();
    await expect(page.getByRole("button", { name: "Wake" })).toBeDisabled();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "supervisor-stale");
    await snap(page, testInfo, "supervisor-stale");

    await page.getByRole("tab", { name: /Chat & wakes/ }).click();
    await expect(page.getByLabel("Message to supervisor")).toBeDisabled();

    await page.getByRole("button", { name: "Delete supervisor old-laptop" }).click();
    await page.getByRole("alertdialog").getByRole("button", { name: "Delete supervisor" }).click();
    await expect(page).toHaveURL(/\/supervisors$/);
    expect(sent["DELETE /api/v1/supervisors/sup-2"]).toHaveLength(1);
  });

  test("keeps parked escalations out of Needs decision, and parks and unparks from the rail", async ({ page, hub }, testInfo) => {
    const sent = workstation(hub);
    const active = escalation();
    const parked = escalation({
      id: "esc-parked000001",
      dedupKey: "unblock|scope-fork|tehomio/tevel|tevel-e2",
      kind: "scope-fork",
      target: "tevel-e2",
      runId: "",
      summary: "Scope fork on session cookie rotation",
      diagnosis: "Two rotation schemes are viable; the choice waits on security review.",
      recommendation: "",
      suggestedAction: "",
      disposition: "parked",
      parkedReason: "Security review is booked for next week",
      resumeCondition: "after the security review signs off",
      parkedAt: before(3_000),
    });
    hub.supervisors[0] = { ...hub.supervisors[0], openEscalations: 1, parkedEscalations: 1 };
    hub.stream(EVENTS, [{ event: "snapshot", data: runtime({ escalations: [active, parked] }) }]);
    hub.on("POST", /^\/api\/v1\/supervisors\/sup-1\/escalations\/[^/]+\/(park|unpark)$/, (req) => {
      record(sent, req);
      return { status: 204 };
    });

    // The list flags the open escalation and shows the parked one as a quiet count.
    await page.goto("/supervisors");
    const card = page.getByRole("article", { name: "control-01" });
    await expect(card.getByText("needs decision")).toBeVisible();
    await expect(card.getByText("1 escalation", { exact: true })).toBeVisible();
    await expect(card.getByText("1 parked")).toBeVisible();
    await expectAccessible(page, testInfo, "supervisors-list-parked");

    await page.goto("/supervisors/sup-1");
    await expect(page.getByRole("heading", { level: 1 })).toContainText("1 needs decision");
    const rail = page.getByRole("complementary", { name: "Supervisor controls" });
    const needs = rail.getByRole("region", { name: /^Needs decision/ });
    await expect(needs.getByRole("heading")).toContainText("1");
    await expect(needs.getByText("Run r1 exhausted its retries")).toBeVisible();
    await expect(needs.getByText("Scope fork on session cookie rotation")).toHaveCount(0);
    const parkedPanel = rail.getByRole("region", { name: /^Parked/ });
    const parkedCard = parkedPanel.getByRole("article", { name: "Scope fork on session cookie rotation" });
    await expect(parkedCard.getByText("Security review is booked for next week")).toBeVisible();
    await expect(parkedCard.getByText("after the security review signs off")).toBeVisible();
    await expect(parkedCard.locator("time")).toHaveAttribute("datetime", before(3_000));

    await parkedPanel.scrollIntoViewIfNeeded();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "supervisor-escalations");
    await snap(page, testInfo, "supervisor-escalations");

    // Park asks for an optional reason and resume condition in an accessible dialog.
    const park = needs.getByRole("button", { name: "Park" });
    await park.click();
    const dialog = page.getByRole("dialog", { name: "Park escalation" });
    await expect(dialog).toContainText("Run r1 exhausted its retries");
    await expect(dialog.getByLabel(/^Reason/)).toBeVisible();
    await expectAccessible(page, testInfo, "supervisor-park-dialog");
    await snapViewport(page, testInfo, "supervisor-park-dialog");
    await page.keyboard.press("Escape");
    await expect(dialog).toBeHidden();
    await expect(park).toBeFocused();
    expect(sent["POST /api/v1/supervisors/sup-1/escalations/esc-0123456789ab/park"]).toBeUndefined();

    await park.click();
    await dialog.getByLabel(/^Reason/).fill("Fixture owner is out today");
    await dialog.getByLabel(/^Resume condition/).fill("when the fixture is restored");
    await dialog.getByRole("button", { name: "Park" }).click();
    await expect(dialog).toBeHidden();
    expect(sent["POST /api/v1/supervisors/sup-1/escalations/esc-0123456789ab/park"]).toEqual([
      { reason: "Fixture owner is out today", resumeCondition: "when the fixture is restored" },
    ]);

    // The supervisor's next snapshot moves it to Parked: nothing is left needing a decision.
    const nowParked = {
      ...active,
      disposition: "parked" as const,
      parkedReason: "Fixture owner is out today",
      resumeCondition: "when the fixture is restored",
      parkedAt: before(1),
    };
    await hub.emit(page, "snapshot", runtime({ escalations: [nowParked, parked] }), EVENTS);
    await expect(needs.getByText("Nothing is waiting on your decision.")).toBeVisible();
    await expect(page.getByRole("heading", { level: 1 })).not.toContainText("needs decision");
    await expect(parkedPanel.getByRole("article")).toHaveCount(2);

    await parkedCard.getByRole("button", { name: "Unpark" }).click();
    await expect.poll(() => sent["POST /api/v1/supervisors/sup-1/escalations/esc-parked000001/unpark"]?.length).toBe(1);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Hub UI excludes `triaging` escalations from operator attention badges
  test("keeps triaging escalations out of every attention count, in a collapsed Triaging panel", async ({ page, hub }, testInfo) => {
    workstation(hub);
    const triaging = escalation({
      id: "esc-triage000001",
      dedupKey: "unblock|epic-wedged|tehomio/tevel|tevel-e3",
      kind: "epic-wedged",
      target: "tevel-e3",
      runId: "",
      summary: "Epic tevel-e3 looks wedged",
      diagnosis: "",
      recommendation: "",
      suggestedAction: "",
      disposition: "triaging",
      triageDeliveredAt: before(60),
      triageDeadlineAt: before(-180),
      triageExtended: true,
    });
    hub.supervisors[0] = { ...hub.supervisors[0], openEscalations: 0, triagingEscalations: 1 };
    hub.stream(EVENTS, [{ event: "snapshot", data: runtime({ pendingApprovals: [], escalations: [triaging] }) }]);

    await page.goto("/supervisors");
    const card = page.getByRole("article", { name: "control-01" });
    await expect(card.getByText("1 triaging")).toBeVisible();
    await expect(card.getByText("needs decision")).toHaveCount(0);

    await page.goto("/supervisors/sup-1");
    await expect(page.getByRole("heading", { level: 1 })).not.toContainText("needs decision");
    const rail = page.getByRole("complementary", { name: "Supervisor controls" });
    await expect(rail.getByRole("region", { name: /^Needs decision/ }).getByText("Nothing is waiting on your decision.")).toBeVisible();
    const toggle = rail.getByRole("button", { name: /^Triaging/ });
    await expect(toggle).toHaveAttribute("aria-expanded", "false");
    await expect(rail.getByText("Epic tevel-e3 looks wedged")).toBeHidden();
    await expectAccessible(page, testInfo, "supervisor-triaging-collapsed");

    await toggle.focus();
    await page.keyboard.press("Enter");
    await expect(toggle).toHaveAttribute("aria-expanded", "true");
    const panel = rail.getByRole("region", { name: /^Triaging/ });
    const triageCard = panel.getByRole("article", { name: "Epic tevel-e3 looks wedged" });
    await expect(triageCard.getByText("Extended once")).toBeVisible();
    await expect(triageCard.getByText("in 3m")).toBeVisible();
    await panel.scrollIntoViewIfNeeded();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "supervisor-triaging");
    await snapViewport(page, testInfo, "supervisor-triaging");
  });
});
