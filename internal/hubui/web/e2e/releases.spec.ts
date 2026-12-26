// A repository's Releases tab (the agentic release pipeline): the release plan
// card with its risk and collision state, the RC qualification and attestation
// panel, the Ring 0 -> 1 -> 2 tracker, live release-pipeline SSE updates, and
// Promote, Freeze, Waive and the Ring 1 soak report behind confirmation
// dialogs; the running release under release control (steps, attempt, soak
// signals against the baseline, lagging hosts, plan contents, live
// release-runs SSE updates and a waiting step's confirmation); plus the
// enriched release-plan-approve, release-control-approve and release-promote
// approval cards and the release_* audit actions on /supervisors. Every hub
// call is mocked (fixtures.ts). Runs in desktop/mobile x dark/light projects.
//
// @spec-ref: openspec/specs/lotan/web/spec.md#Hub Web UI Releases tab, RC qualification view, and `release-pipeline` SSE
// @spec-ref: openspec/specs/lotan/web/spec.md#The Releases tab shows the running release
import type { Page, TestInfo } from "@playwright/test";
import path from "node:path";
import {
  before,
  client,
  expect,
  expectAccessible,
  releasePlan,
  releasePromotion,
  releaseQualification,
  releaseRun,
  repoState,
  snap,
  test,
  type HubMock,
  type MockRequest,
} from "./fixtures";
import type { ServerApproval } from "../src/types";

const REPO = "tehomio/atlas";
const REPO_PATH = `/api/v1/repos/${encodeURIComponent(REPO)}`;
const HEAD = "ec9bf87a1b2c3d4e5f60718293a4b5c6d7e8f901";

/** Requests the page sent to the mocked hub, by "METHOD path". */
type Sent = Record<string, unknown[]>;

function record(sent: Sent, req: MockRequest) {
  (sent[`${req.method} ${req.path}`] ??= []).push(req.body);
}

/** Like snap(), but only the viewport: an open modal is pinned to it. */
async function snapViewport(page: Page, testInfo: TestInfo, name: string) {
  const dir = path.join(path.dirname(testInfo.config.configFile ?? "."), "test-results", "screenshots");
  await page.screenshot({ path: path.join(dir, `${testInfo.project.name}-${name}.png`), animations: "disabled", caret: "hide" });
}

async function expectNoHorizontalScroll(page: Page) {
  const overflow = await page.evaluate(() => document.documentElement.scrollWidth - document.documentElement.clientWidth);
  expect(overflow, "page does not scroll horizontally").toBeLessThanOrEqual(0);
}

/** A worker-mode client (w01) on REPO and a standalone one (c01); POSTs to the pipeline are recorded. */
function pipeline(hub: HubMock) {
  const sent: Sent = {};
  hub.clients = [
    client({ clientId: "w01", repoKey: REPO, repoName: REPO, repoRoot: "/src/atlas", mode: "worker", hubRepoId: REPO }),
    client({ clientId: "c01", repoKey: "tehomio/tevel", repoName: "tehomio/tevel" }),
  ];
  hub.states = { c01: repoState() };
  hub.releasePlans = [releasePlan()];
  hub.releaseQualifications = [
    releaseQualification({ filedBeads: ["atlas-qa1"] }),
    releaseQualification({ qualId: "qual-0", headSha: "0a1b2c3d4e5f60718293a4b5c6d7e8f901234567", rcTag: "v0.19.0-rc.0.0a1b2c3", status: "superseded", updatedAt: before(5_000) }),
  ];
  hub.releasePromotions = [];
  hub.on("POST", /^\/api\/v1\/repos\/[^/]+\/release-/, (req) => {
    record(sent, req);
    return { json: {} };
  });
  return sent;
}

test.describe("releases", () => {
  test("shows the plan, its RC attestation and rings, promotes behind a dialog and follows release-pipeline events", async ({ page, hub }, testInfo) => {
    const sent = pipeline(hub);
    await page.goto("/repos/w01/releases");

    const nav = page.getByRole("navigation", { name: "Repository sections" });
    await expect(nav.getByRole("link", { name: "Releases" })).toHaveAttribute("aria-current", "page");
    const card = page.getByRole("region", { name: /Release plan plan-v019/ });
    await expect(card.getByText("Awaiting promotion approval")).toBeVisible();
    await expect(card.getByRole("meter", { name: "Risk score of plan-v019" })).toHaveAttribute("aria-valuetext", "90, solo train");
    await expect(card.getByText("Ring 0b staging required")).toBeVisible();
    const rc = page.getByRole("region", { name: /RC qualification & attestation/ });
    await expect(rc.getByText("Attested", { exact: true })).toBeVisible();
    await expect(rc.getByRole("meter", { name: "Layer 1 deterministic elapsed" })).toHaveAttribute("aria-valuetext", "12m 30s of the 20m cap");
    await expect(rc.getByText("$3.42")).toBeVisible();
    const rings = page.getByRole("region", { name: /Promotion rings/ }).getByRole("listitem");
    await expect(rings).toHaveCount(4);
    await expect(rings.nth(0)).toContainText("healthy");
    await expect(rings.nth(2)).toContainText("pending");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "releases");
    await snap(page, testInfo, "releases");

    await card.getByRole("button", { name: "Promote" }).click();
    const dialog = page.getByRole("alertdialog", { name: "Promote plan-v019?" });
    await expect(dialog).toContainText("ec9bf87");
    await dialog.getByLabel(/Note/).fill("ship the v7 migration");
    await expectAccessible(page, testInfo, "releases-promote-dialog");
    await snapViewport(page, testInfo, "releases-promote-dialog");
    await dialog.getByRole("button", { name: "Promote release" }).click();
    await expect(dialog).toBeHidden();
    expect(sent[`POST ${REPO_PATH}/release-plans/plan-v019/promote`]).toEqual([{ headSha: HEAD, note: "ship the v7 migration" }]);

    // The hub promoted, published v0.19.0 and opened the Ring 1 soak: one event refreshes the tab.
    hub.releasePlans = [releasePlan({ state: "soaking" })];
    hub.releasePromotions = [releasePromotion()];
    await hub.emit(page, "release-pipeline", { hubRepoId: REPO });
    await expect(card.getByText("State: Soaking")).toBeVisible();
    await expect(rings.nth(2)).toContainText("soaking");
    await expect(rings.nth(2)).toContainText("v0.19.0");
    await expect(rings.nth(2).getByRole("button", { name: "Report failure" })).toBeVisible();
    await expectAccessible(page, testInfo, "releases-soaking");
    await snap(page, testInfo, "releases-soaking");
  });

  test("Waive needs a reason and keeps a refusal in its dialog; Freeze asks first", async ({ page, hub }, testInfo) => {
    const sent = pipeline(hub);
    hub.allowConsole(/403 \(Forbidden\)/);
    hub.releasePlans = [releasePlan({ state: "needs_human", rcCyclesUsed: 2 })];
    hub.releaseQualifications = [releaseQualification({ qualId: "qual-2", cycle: 2, status: "failed", layer2Status: "failed", layer2DurationMs: 860_000, filedBeads: ["atlas-qa7", "atlas-qa8"] })];
    hub.on("POST", `${REPO_PATH}/release-qualifications/qual-2/waive`, (req) => {
      record(sent, req);
      return { status: 403, json: { error: "forbidden", message: "this action is human-only" } };
    });
    await page.goto("/repos/w01/releases");

    const card = page.getByRole("region", { name: /Release plan plan-v019/ });
    await expect(card.getByText("RC cycles exhausted (2/2)")).toBeVisible();
    await expect(card.getByRole("button", { name: "Promote" })).toBeDisabled();
    await expect(card.getByText("Promote needs a passing or admin-waived RC attestation for the plan's head.")).toBeVisible();
    const rc = page.getByRole("region", { name: /RC qualification & attestation/ });
    await expect(rc.getByText("Not attested")).toBeVisible();
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "releases-needs-human");
    await snap(page, testInfo, "releases-needs-human");

    await rc.getByRole("button", { name: "Waive" }).click();
    const waive = page.getByRole("alertdialog", { name: /Waive the RC qualification at ec9bf87/ });
    const confirm = waive.getByRole("button", { name: "Waive qualification" });
    await expect(confirm).toBeDisabled();
    await waive.getByLabel(/Reason/).fill("Layer 2 probe flaked on the runner; verified by hand");
    await expect(confirm).toBeEnabled();
    await confirm.click();
    await expect(waive.getByRole("alert")).toHaveText("forbidden: this action is human-only");
    await expectAccessible(page, testInfo, "releases-waive-refused");
    await snapViewport(page, testInfo, "releases-waive-refused");
    expect(sent[`POST ${REPO_PATH}/release-qualifications/qual-2/waive`]).toEqual([
      { headSha: HEAD, reason: "Layer 2 probe flaked on the runner; verified by hand" },
    ]);
    await waive.getByRole("button", { name: "Cancel" }).click();
    await expect(waive).toBeHidden();

    await card.getByRole("button", { name: "Freeze" }).click();
    const freeze = page.getByRole("alertdialog", { name: "Freeze plan-v019?" });
    await freeze.getByLabel(/Reason/).fill("hold for the v0.18.3 hotfix");
    await freeze.getByRole("button", { name: "Freeze plan" }).click();
    await expect(freeze).toBeHidden();
    expect(sent[`POST ${REPO_PATH}/release-plans/plan-v019/freeze`]).toEqual([{ reason: "hold for the v0.18.3 hotfix" }]);
  });

  test("shows a frozen train, a colliding plan and reports a failed Ring 1 soak behind a dialog", async ({ page, hub }, testInfo) => {
    const sent = pipeline(hub);
    hub.releasePlans = [
      releasePlan({
        planId: "plan-v020",
        state: "awaiting_plan_approval",
        targetVersion: "v0.20.0",
        rcTag: "",
        rcHeadSha: "",
        rcCyclesUsed: 0,
        collisionError: "migration-version-collision: plan claims migration version 7 already claimed by plan plan-v019",
        updatedAt: before(120),
      }),
      releasePlan({ state: "soaking" }),
    ];
    hub.releasePromotions = [releasePromotion()];
    hub.on("GET", `${REPO_PATH}/release-train`, {
      json: { hubRepoId: REPO, mode: "patch-only", lastMajorTag: "", deployHold: false, releaseHold: true, holdReason: "soak failure on v0.18.2: probe 5xx", promptApprovalId: "", updatedBy: "lotan-server", updatedAt: before(300), forgeConfigured: true },
    });
    await page.goto("/repos/w01/releases");

    await expect(page.getByText("Release train frozen: release hold, patch-only")).toBeVisible();
    const colliding = page.getByRole("region", { name: /Release plan plan-v020/ });
    await expect(colliding.getByText("Migration version collision: the plan is blocked")).toBeVisible();
    await expect(colliding.getByRole("button", { name: "Promote" })).toBeDisabled();
    await expect(page.getByRole("region", { name: /RC qualification & attestation/ })).toContainText("No RC has been qualified for this plan yet.");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "releases-collision");
    await snap(page, testInfo, "releases-collision");

    await page.getByRole("button", { name: "Show plan plan-v019" }).click();
    const rings = page.getByRole("region", { name: /Promotion rings/ }).getByRole("listitem");
    await rings.nth(2).getByRole("button", { name: "Report failure" }).click();
    const dialog = page.getByRole("alertdialog", { name: "Report the v0.19.0 soak failed?" });
    await expect(dialog).toContainText("freezes every queued plan");
    await dialog.getByLabel(/Reason/).fill("error budget burned in 4 minutes");
    await expectAccessible(page, testInfo, "releases-soak-failure-dialog");
    await snapViewport(page, testInfo, "releases-soak-failure-dialog");
    await dialog.getByRole("button", { name: "Fail soak and freeze" }).click();
    await expect(dialog).toBeHidden();
    expect(sent[`POST ${REPO_PATH}/release-promotions/promo-1/soak-result`]).toEqual([{ result: "failed", reason: "error budget burned in 4 minutes" }]);
  });

  test("shows the running release with its steps, attempt, soak signals, lagging hosts and Terraform warning; confirms a waiting step and follows release-runs events", async ({ page, hub }, testInfo) => {
    const sent = pipeline(hub);
    hub.releasePlans = [releasePlan({ state: "soaking" })];
    hub.releaseRuns = [releaseRun()];
    await page.goto("/repos/w01/releases");

    const run = page.getByRole("region", { name: /Release run run-7/ });
    await expect(run.getByText("Attempt 2", { exact: true })).toBeVisible();
    await expect(run.getByText("Run state: Soaking")).toBeVisible();
    await expect(run.getByRole("list", { name: "Steps of attempt 2" }).getByRole("listitem")).toHaveCount(10);
    await expect(run.getByText("Terraform plan: 1 to add, 2 to change, 1 to destroy")).toBeVisible();
    await expect(run.getByRole("meter", { name: "Soak elapsed" })).toHaveAttribute("aria-valuetext", "30m of 2h, ends in 1h 30m");
    const signals = run.getByRole("list", { name: /Signals against the baseline/ }).getByRole("listitem");
    await expect(signals).toHaveCount(8);
    await expect(signals.nth(2)).toContainText("Server log");
    await expect(signals.nth(2)).toContainText("Baseline: 0.4 WARN/ERROR lines a minute");
    await expect(signals.nth(7)).toContainText("Probes");
    await expect(signals.nth(7)).toContainText("no data");
    await expect(run.getByRole("list", { name: "Lagging hosts in default" })).toHaveText("atlas-build-2 on 0.18.2");
    const roots = run.getByRole("list", { name: /Terraform roots are applied without another approval/ }).getByRole("listitem");
    await expect(roots).toHaveCount(2);
    await expect(roots.nth(0)).toContainText("tevel/tf/vault-prod");
    await expect(roots.nth(0)).toContainText("Any planned change will be applied, including deletions.");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "releases-run");
    await snap(page, testInfo, "releases-run");

    await run.getByRole("button", { name: "Confirm tevel/tf/dns ran" }).click();
    const confirm = page.getByRole("alertdialog", { name: "Confirm tevel/tf/dns ran?" });
    await confirm.getByLabel(/Note/).fill("applied tf/dns by hand from the runbook");
    await expectAccessible(page, testInfo, "releases-run-confirm-dialog");
    await snapViewport(page, testInfo, "releases-run-confirm-dialog");
    await confirm.getByRole("button", { name: "Confirm step" }).click();
    await expect(confirm).toBeHidden();
    expect(sent[`POST ${REPO_PATH}/release-runs/run-7/steps/s9/confirm`]).toEqual([{ note: "applied tf/dns by hand from the runbook" }]);

    // The soak passed and the fleet update started: one release-runs event refreshes the run.
    // Include an unnumbered ci_rerun bookkeeping step (seq -1) ahead of the numbered steps to verify ordering and its RotateCw badge.
    const baseRun = releaseRun();
    hub.releaseRuns = [
      releaseRun({
        state: "updating_fleet",
        openRequests: [],
        steps: [
          {
            stepId: "run-7:a2:ci-rerun",
            attempt: 2,
            seq: -1,
            kind: "ci_rerun",
            targetRepo: REPO,
            status: "succeeded",
            externalRef: "900123",
            detail: {},
            createdAt: before(1200),
            updatedAt: before(1200),
          },
          ...baseRun.steps,
        ],
        soak: { ...baseRun.soak, outcome: "healthy" },
        fleet: [
          {
            group: "default",
            target: { version: "0.19.0", direction: "up", generation: 3 },
            onTarget: [
              { host: "atlas-build-1", versions: ["0.19.0"], live: true },
              { host: "atlas-build-2", versions: ["0.19.0"], live: true },
            ],
            lagging: [],
            offline: [{ host: "laptop", versions: ["0.18.1"], live: false }],
          },
        ],
      }),
    ];
    await hub.emit(page, "release-runs", { hubRepoId: REPO });
    await expect(run.getByText("Updating the fleet")).toBeVisible();
    await expect(run.getByText("Every live host runs the target.")).toBeVisible();
    await expect(run.getByRole("list", { name: "Lagging hosts in default" })).toHaveCount(0);
    const updatedSteps = run.getByRole("list", { name: "Steps of attempt 2" }).getByRole("listitem");
    await expect(updatedSteps).toHaveCount(11);
    await expect(updatedSteps.last()).toContainText("Rerun failed CI jobs");
    await expect(updatedSteps.last()).toContainText("900123");
    await expect(updatedSteps.last()).not.toContainText("-1");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "releases-run-fleet");
    // The confirmation scrolled the page; a full-page capture starts at the top.
    await page.evaluate(() => window.scrollTo(0, 0));
    await snap(page, testInfo, "releases-run-fleet");
  });

  test("explains a standalone loop, a repository with no plans and a hub without the pipeline", async ({ page, hub }, testInfo) => {
    pipeline(hub);
    hub.releasePlans = [];
    hub.releaseQualifications = [];

    await page.goto("/repos/c01/releases");
    await expect(page.getByText("Releases are planned for hub-managed repositories.")).toBeVisible();

    await page.goto("/repos/w01/releases");
    await expect(page.getByText(`No release plans for ${REPO} yet.`)).toBeVisible();
    await expectAccessible(page, testInfo, "releases-empty");
    await snap(page, testInfo, "releases-empty");

    hub.allowConsole(/404 \(Not Found\)/);
    hub.on("GET", /\/release-(plans|qualifications|promotions)$/, { status: 404, json: { error: "not-found", message: "no such API route" } });
    await page.goto("/repos/w01/releases");
    await expect(page.getByText("This hub does not serve the release pipeline.")).toBeVisible();
    await expect(page.getByRole("button", { name: "Retry loading releases" })).toHaveCount(0);
  });
});

test.describe("release approvals", () => {
  test("a release-control-approve card names every Terraform root with the deletion warning before Approve", async ({ page, hub }, testInfo) => {
    pipeline(hub);
    const approvals: ServerApproval[] = [
      {
        approvalId: "relctl-0123456789abcdef",
        hubRepoId: REPO,
        kind: "release-control-approve",
        targetRef: "run-7",
        summary: "Re-approve plan plan-v019 (run run-7): operator step tevel/tf/dns after rollout added",
        details: {
          run_id: "run-7",
          plan_id: "plan-v019",
          repo: REPO,
          control: releaseRun().control,
          control_digest: "4f1c9a0b7e2d4f1c9a0b7e2d",
          changes: ["operator step tevel/tf/dns after rollout added"],
        },
        status: "pending",
        decidedBy: "",
        decisionNote: "",
        createdAt: before(120),
      },
    ];
    hub.on("GET", "/api/v1/approvals", () => ({ json: { approvals } }));
    await page.goto("/supervisors");

    const card = page.getByRole("article").filter({ hasText: "release-control-approve" });
    const roots = card.getByRole("list", { name: /Terraform roots are applied without another approval/ }).getByRole("listitem");
    await expect(roots).toHaveCount(2);
    for (const [i, root] of ["tevel/tf/vault-prod", "tevel/tf/dns"].entries()) {
      await expect(roots.nth(i)).toContainText(`Terraform root ${root}`);
      await expect(roots.nth(i)).toContainText("Any planned change will be applied, including deletions.");
    }
    const warningBottom = await roots.last().evaluate((el) => el.getBoundingClientRect().bottom);
    const approveTop = await card.getByRole("button", { name: "Approve" }).evaluate((el) => el.getBoundingClientRect().top);
    expect(warningBottom, "the warning sits above the approve button").toBeLessThan(approveTop);
    await expect(card.getByRole("list", { name: "Companion pull requests" })).toContainText("tehomio/tevel#3598");
    await expect(card.getByRole("list", { name: "Host settings" })).toContainText("acceptance.mode = off");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "release-control-approval");
    await snap(page, testInfo, "release-control-approval");
  });

  test("release-plan-approve and release-promote cards show the plan's risk and pinned head; the audit log filters release actions", async ({ page, hub }, testInfo) => {
    pipeline(hub);
    const approvals: ServerApproval[] = [
      {
        approvalId: "relplan-0123456789abcdef",
        hubRepoId: REPO,
        kind: "release-plan-approve",
        targetRef: "plan-v020",
        summary: "Approve batchable release plan plan-v020 (risk 35)",
        details: { repo: REPO, plan_id: "plan-v020", train_kind: "batchable", risk_score: 35, risk_reasons: ["capability: new hub endpoint", "diff over 800 lines"], target_version: "v0.20.0", items: ["#530", "#531"] },
        status: "pending",
        decidedBy: "",
        decisionNote: "",
        createdAt: before(600),
      },
      {
        approvalId: "relprom-0123456789abcdef",
        hubRepoId: REPO,
        kind: "release-promote",
        targetRef: "plan-v019",
        summary: "Promote solo release plan plan-v019 at ec9bf87",
        details: { repo: REPO, plan_id: "plan-v019", head_sha: HEAD, train_kind: "solo", rc_tag: "v0.19.0-rc.1.ec9bf87", target_version: "v0.19.0" },
        status: "pending",
        decidedBy: "",
        decisionNote: "",
        createdAt: before(300),
      },
    ];
    const audits: string[] = [];
    hub
      .on("GET", "/api/v1/approvals", () => ({ json: { approvals } }))
      .on("GET", "/api/v1/audit", (req) => {
        audits.push(req.search.get("action") ?? "");
        return { json: { entries: [] } };
      });
    await page.goto("/supervisors");

    const planCard = page.getByRole("article").filter({ hasText: "release-plan-approve" });
    await expect(planCard.getByRole("list", { name: "Risk reasons for plan-v020" })).toContainText("diff over 800 lines");
    await expect(planCard).toContainText("#530, #531");
    await expect(planCard.getByRole("link", { name: `Open in Releases for ${REPO}` })).toHaveAttribute("href", "/repos/w01/releases");
    const promoteCard = page.getByRole("article").filter({ hasText: "release-promote" });
    await expect(promoteCard.getByTitle(HEAD)).toHaveText("ec9bf87");
    await expect(promoteCard).toContainText("Approving promotes ec9bf87 to a stable release");

    const actionFilter = page.getByRole("combobox", { name: "Filter by action" });
    await actionFilter.selectOption("release_qual.waive");
    await expect.poll(() => audits.at(-1)).toBe("release_qual.waive");
    await actionFilter.selectOption("release_run.rerun_failed_jobs");
    await expect.poll(() => audits.at(-1)).toBe("release_run.rerun_failed_jobs");
    await expectNoHorizontalScroll(page);
    await expectAccessible(page, testInfo, "release-approvals");
    await snap(page, testInfo, "release-approvals");
  });
});
