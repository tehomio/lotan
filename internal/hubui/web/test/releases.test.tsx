// @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI Releases tab, RC qualification view, and `release-pipeline` SSE
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, renderHook, screen, waitFor, within } from "@testing-library/react";
import { HubContext, initialHubState, useHubStream, type HubState } from "../src/hub";
import { RepoPage } from "../src/screens/RepoPage";
import { ServerApprovals } from "../src/screens/Supervisors";
import { client, repoState } from "./fixtures";
import type { ReleasePlanView, ReleasePromotionView, ReleaseQualificationView, ReleaseTrainView, ServerApproval } from "../src/types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const REPO = "/api/v1/repos/org%2Fapp";
const HEAD = "ec9bf87a1b2c3d4e5f60718293a4b5c6d7e8f901";

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

const plan = (over: Partial<ReleasePlanView> = {}): ReleasePlanView => ({
  planId: "plan-v019",
  hubRepoId: "org/app",
  archetype: "versioned-artifact",
  component: "",
  trainKind: "solo",
  state: "awaiting_promotion_approval",
  targetVersion: "v0.19.0",
  riskScore: 90,
  riskReasons: ["db-migration: internal/hubstore/migrations.go", "hub UI: internal/hubui/"],
  items: ["#519", "lotan-envxj"],
  migrationVersions: [7],
  requiresPlanApproval: true,
  requiresPromoteApproval: true,
  requiresStaging: true,
  promoteApprovalId: "relprom-0123456789abcdef",
  rcTag: "v0.19.0-rc.1.ec9bf87",
  rcHeadSha: HEAD,
  rcCyclesUsed: 1,
  maxRcCycles: 2,
  createdBy: "admin",
  createdAt: "2026-01-01T00:00:00Z",
  updatedAt: "2026-01-01T01:00:00Z",
  ...over,
});

const qual = (over: Partial<ReleaseQualificationView> = {}): ReleaseQualificationView => ({
  qualId: "qual-1",
  hubRepoId: "org/app",
  planId: "plan-v019",
  headSha: HEAD,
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
  attestation: {},
  filedBeads: ["app-qa1"],
  startedAt: "2026-01-01T00:30:00Z",
  updatedAt: "2026-01-01T00:50:00Z",
  ...over,
});

const promo = (over: Partial<ReleasePromotionView> = {}): ReleasePromotionView => ({
  promoId: "promo-1",
  hubRepoId: "org/app",
  planId: "plan-v019",
  releaseTag: "v0.19.0",
  component: "",
  commitSha: HEAD,
  ring: "ring1_prod_soak",
  status: "soaking",
  startedAt: "2026-01-01T02:00:00Z",
  updatedAt: "2026-01-01T02:00:00Z",
  ...over,
});

interface Pipeline {
  plans: ReleasePlanView[];
  quals: ReleaseQualificationView[];
  promos: ReleasePromotionView[];
  train?: Partial<ReleaseTrainView>;
  /** Answers every pipeline GET with this status and error code instead. */
  refuse?: { status: number; error: string };
  /** POST replies by URL. */
  posts?: Record<string, () => Response>;
}

/** A fetch stub serving the repository page's release train and the pipeline's three lists; POSTs are recorded. */
function stubHub(p: Pipeline) {
  const posted: { url: string; body: unknown }[] = [];
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    if (method === "POST") {
      posted.push({ url, body: JSON.parse(String(init?.body ?? "null")) });
      return p.posts?.[url]?.() ?? json({}, 200);
    }
    if (url === `${REPO}/release-train`) return json({ hubRepoId: "org/app", mode: "patch-only", forgeConfigured: true, ...p.train });
    const lists: Record<string, () => unknown> = {
      [`${REPO}/release-plans?limit=50`]: () => ({ plans: p.plans }),
      [`${REPO}/release-qualifications?limit=100`]: () => ({ qualifications: p.quals }),
      [`${REPO}/release-promotions?limit=100`]: () => ({ promotions: p.promos }),
    };
    const hit = lists[url];
    if (hit) return p.refuse ? json({ error: p.refuse.error, message: "refused" }, p.refuse.status) : json(hit());
    return json({ error: "not-found", message: `no route ${url}` }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return { fetchMock, posted };
}

const gets = (fetchMock: ReturnType<typeof stubHub>["fetchMock"], prefix: string) =>
  fetchMock.mock.calls.filter(([u, init]) => u.startsWith(prefix) && (init?.method ?? "GET") === "GET").length;

function hubState(over: Partial<HubState> = {}, hubRepoId = "org/app"): HubState {
  return {
    ...initialHubState,
    connected: true,
    hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
    clients: [client({ repoName: "org/app", hubRepoId, mode: hubRepoId ? "worker" : "standalone" })],
    states: { c1: repoState() },
    ...over,
  };
}

function renderReleases(state = hubState()) {
  const view = (s: HubState) => (
    <HubContext.Provider value={s}>
      <RepoPage clientId="c1" tab="releases" />
    </HubContext.Provider>
  );
  const r = render(view(state));
  return { rerender: (s: HubState) => r.rerender(view(s)) };
}

describe("Releases tab", () => {
  it("shows the plan's risk, the RC attestation and the rings, and promotes behind a confirmation pinned to the RC head", async () => {
    const { fetchMock, posted } = stubHub({ plans: [plan()], quals: [qual(), qual({ qualId: "qual-0", headSha: "0ld0ld0", status: "superseded", rcTag: "" })], promos: [] });
    renderReleases();

    const card = await screen.findByRole("region", { name: /Release plan plan-v019/ });
    expect(within(card).getByText("Awaiting promotion approval")).toBeTruthy();
    expect(within(card).getByRole("meter", { name: "Risk score of plan-v019" }).getAttribute("aria-valuetext")).toBe("90, solo train");
    expect(within(card).getByText("db-migration: internal/hubstore/migrations.go")).toBeTruthy();
    expect(within(card).getByText("v7")).toBeTruthy();

    const rc = screen.getByRole("region", { name: /RC qualification & attestation/ });
    expect(within(rc).getByText("Attested")).toBeTruthy();
    expect(within(rc).getByRole("meter", { name: "Layer 1 deterministic elapsed" }).getAttribute("aria-valuetext")).toBe("12m 30s of the 20m cap");
    expect(within(rc).getByRole("meter", { name: "Layer 2 agentic QA elapsed" }).getAttribute("aria-valuetext")).toBe("9m of the 15m cap");
    expect(within(rc).getByText("$3.42")).toBeTruthy();
    expect(within(rc).getByText("app-qa1")).toBeTruthy();
    expect(within(within(rc).getByRole("list", { name: "Earlier qualifications" })).getByText("superseded")).toBeTruthy();

    const rings = within(screen.getByRole("region", { name: /Promotion rings/ })).getAllByRole("listitem");
    expect(rings.map((li) => li.textContent)).toEqual([
      expect.stringMatching(/Ring 0RC sandbox.*healthy/),
      expect.stringMatching(/Ring 0bStaging.*passed/),
      expect.stringMatching(/Ring 1Production soak.*pending/),
      expect.stringMatching(/Ring 2Fleet rollout.*pending/),
    ]);

    const loads = gets(fetchMock, `${REPO}/release-plans`);
    fireEvent.click(within(card).getByRole("button", { name: "Promote" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Promote plan-v019?" });
    fireEvent.change(within(dialog).getByLabelText(/Note/), { target: { value: "ship the v5 migration" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Promote release" }));

    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(posted).toEqual([{ url: `${REPO}/release-plans/plan-v019/promote`, body: { headSha: HEAD, note: "ship the v5 migration" } }]);
    await waitFor(() => expect(gets(fetchMock, `${REPO}/release-plans`)).toBe(loads + 1));
  });

  it("requires a reason to waive a failed RC and keeps a refusal in the dialog", async () => {
    const waiveURL = `${REPO}/release-qualifications/qual-2/waive`;
    const { posted } = stubHub({
      plans: [plan({ state: "needs_human", rcCyclesUsed: 2 })],
      quals: [qual({ qualId: "qual-2", cycle: 2, status: "failed", layer2Status: "failed" })],
      promos: [],
      posts: { [waiveURL]: () => json({ error: "forbidden", message: "this action is human-only" }, 403) },
    });
    renderReleases();

    const card = await screen.findByRole("region", { name: /Release plan plan-v019/ });
    expect(within(card).getByText("RC cycles exhausted (2/2)")).toBeTruthy();
    const promote = within(card).getByRole("button", { name: "Promote" }) as HTMLButtonElement;
    expect(promote.disabled).toBe(true);
    expect(promote.getAttribute("aria-describedby")).toBeTruthy();
    expect(document.getElementById(promote.getAttribute("aria-describedby")!)?.textContent).toBe(
      "Promote needs a passing or admin-waived RC attestation for the plan's head.",
    );

    const rc = screen.getByRole("region", { name: /RC qualification & attestation/ });
    expect(within(rc).getByText("Not attested")).toBeTruthy();
    fireEvent.click(within(rc).getByRole("button", { name: "Waive" }));
    const dialog = await screen.findByRole("alertdialog", { name: /Waive the RC qualification at ec9bf87/ });
    const confirm = within(dialog).getByRole("button", { name: "Waive qualification" }) as HTMLButtonElement;
    expect(confirm.disabled).toBe(true);
    fireEvent.change(within(dialog).getByLabelText(/Reason/), { target: { value: "flaky Layer 2 probe, verified by hand" } });
    expect(confirm.disabled).toBe(false);
    fireEvent.click(confirm);

    expect(await within(dialog).findByRole("alert")).toHaveProperty("textContent", "forbidden: this action is human-only");
    expect(screen.getByRole("alertdialog")).toBeTruthy();
    expect(posted).toEqual([{ url: waiveURL, body: { headSha: HEAD, reason: "flaky Layer 2 probe, verified by hand" } }]);
  });

  it("blocks a colliding plan, shows the frozen train, and reports a Ring 1 soak failure behind a confirmation", async () => {
    const { posted } = stubHub({
      plans: [
        plan({ planId: "plan-v020", state: "awaiting_plan_approval", collisionError: "migration-version-collision: plan claims migration version 7 already claimed by plan plan-v019" }),
        plan({ state: "soaking" }),
      ],
      quals: [qual()],
      promos: [promo()],
      train: { releaseHold: true, holdReason: "soak failure on v0.18.2: probe 5xx" },
    });
    renderReleases();

    const frozen = (await screen.findByText("Release train frozen: release hold, patch-only")).closest('[role="status"]')!;
    expect(frozen.textContent).toContain("soak failure on v0.18.2: probe 5xx");
    const card = screen.getByRole("region", { name: /Release plan plan-v020/ });
    expect(within(card).getByText("Migration version collision: the plan is blocked")).toBeTruthy();
    expect((within(card).getByRole("button", { name: "Promote" }) as HTMLButtonElement).disabled).toBe(true);

    fireEvent.click(screen.getByRole("button", { name: "Show plan plan-v019" }));
    const soaking = await screen.findByRole("region", { name: /Release plan plan-v019/ });
    expect(within(soaking).getByText("Soaking")).toBeTruthy();
    fireEvent.click(screen.getByRole("button", { name: "Report failure" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Report the v0.19.0 soak failed?" });
    fireEvent.change(within(dialog).getByLabelText(/Reason/), { target: { value: "error budget burned" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Fail soak and freeze" }));

    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(posted).toEqual([{ url: `${REPO}/release-promotions/promo-1/soak-result`, body: { result: "failed", reason: "error budget burned" } }]);
  });

  it("keeps Ring 0b pending on a plan that requires staging while the hub reports the default skipped", async () => {
    stubHub({ plans: [plan({ state: "qualifying" })], quals: [qual({ status: "running", layer2Status: "running", stagingStatus: "skipped" })], promos: [] });
    renderReleases();

    const rc = await screen.findByRole("region", { name: /RC qualification & attestation/ });
    expect(within(rc).getByText("Ring 0b staging").nextElementSibling?.textContent).toBe("pending");
    const rings = within(screen.getByRole("region", { name: /Promotion rings/ })).getAllByRole("listitem");
    expect(rings[1].textContent).toMatch(/Ring 0bStaging.*pending/);
    expect(rings[1].textContent).not.toMatch(/not required/);
  });

  it("reads the rings from the live RC at the plan's head only, never from a stale or superseded one", async () => {
    stubHub({ plans: [plan({ state: "qualifying" })], quals: [qual({ headSha: "0ld0ld0", status: "failed", stagingStatus: "failed" })], promos: [] });
    renderReleases();

    const rings = within(await screen.findByRole("region", { name: /Promotion rings/ })).getAllByRole("listitem");
    expect(rings[0].textContent).toMatch(/Ring 0RC sandbox.*pending/);
    expect(rings[1].textContent).toMatch(/Ring 0bStaging.*pending/);
  });

  it("never lets another component's unlinked attestation at the same head enable Promote", async () => {
    stubHub({ plans: [plan({ component: "api" })], quals: [qual({ planId: undefined, component: "web" })], promos: [] });
    renderReleases();

    const card = await screen.findByRole("region", { name: /Release plan plan-v019/ });
    expect((within(card).getByRole("button", { name: "Promote" }) as HTMLButtonElement).disabled).toBe(true);
    expect(screen.getByText(/No RC has been qualified for this plan yet/)).toBeTruthy();
  });

  it("renders repeated risk reasons, items and filed beads without key collisions", async () => {
    const errors = vi.spyOn(console, "error").mockImplementation(() => {});
    stubHub({
      plans: [plan({ riskReasons: ["hub UI: internal/hubui/", "hub UI: internal/hubui/"], items: ["#519", "#519"] })],
      quals: [qual({ filedBeads: ["app-qa1", "app-qa1"] })],
      promos: [],
    });
    renderReleases();

    const card = await screen.findByRole("region", { name: /Release plan plan-v019/ });
    expect(within(card).getAllByText("hub UI: internal/hubui/")).toHaveLength(2);
    expect(within(card).getAllByText("#519")).toHaveLength(2);
    expect(screen.getAllByText("app-qa1")).toHaveLength(2);
    expect(errors.mock.calls.flat().join(" ")).not.toMatch(/same key/);
    errors.mockRestore();
  });

  it("re-fetches on its repository's release-pipeline events only", async () => {
    let quals = [qual({ status: "running", layer1Status: "running" })];
    const { fetchMock } = stubHub({
      plans: [plan({ state: "qualifying" })],
      get quals() {
        return quals;
      },
      promos: [],
    });
    const { rerender } = renderReleases();
    const rc = await screen.findByRole("region", { name: /RC qualification & attestation/ });
    expect(within(rc).getByText("Not attested")).toBeTruthy();
    expect(gets(fetchMock, `${REPO}/release-qualifications`)).toBe(1);

    rerender(hubState({ releasePipelineVersion: { "org/other": 1 } }));
    expect(gets(fetchMock, `${REPO}/release-qualifications`)).toBe(1);

    quals = [qual()];
    rerender(hubState({ releasePipelineVersion: { "org/app": 1 } }));
    expect(await within(rc).findByText("Attested")).toBeTruthy();
    expect(gets(fetchMock, `${REPO}/release-plans`)).toBe(2);
    expect(gets(fetchMock, `${REPO}/release-promotions`)).toBe(2);
  });

  it("explains a standalone loop, a hub without the pipeline and a repository with no plans", async () => {
    const standalone = stubHub({ plans: [], quals: [], promos: [] });
    renderReleases(hubState({}, ""));
    expect(screen.getByText("Releases are planned for hub-managed repositories.")).toBeTruthy();
    expect(standalone.fetchMock).not.toHaveBeenCalled();
    cleanup();

    stubHub({ plans: [], quals: [], promos: [], refuse: { status: 404, error: "not-found" } });
    renderReleases();
    expect(await screen.findByText("This hub does not serve the release pipeline.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Retry/ })).toBeNull();
    cleanup();

    stubHub({ plans: [], quals: [], promos: [] });
    renderReleases();
    expect(await screen.findByText("No release plans for org/app yet.")).toBeTruthy();
  });

  it("bumps only the named repository's pipeline version when the hub streams a release-pipeline event", () => {
    const listeners = new Map<string, (msg: MessageEvent<string>) => void>();
    class StreamStub {
      readyState = 1;
      onopen: (() => void) | null = null;
      onerror: (() => void) | null = null;
      addEventListener(name: string, cb: (msg: MessageEvent<string>) => void) {
        listeners.set(name, cb);
      }
      close() {}
    }
    vi.stubGlobal("EventSource", StreamStub);
    const { result } = renderHook(() => useHubStream());

    act(() => listeners.get("release-pipeline")?.(new MessageEvent("release-pipeline", { data: JSON.stringify({ hubRepoId: "org/app" }) })));
    act(() => listeners.get("release-pipeline")?.(new MessageEvent("release-pipeline", { data: JSON.stringify({ hubRepoId: "org/app" }) })));
    expect(result.current.releasePipelineVersion).toEqual({ "org/app": 2 });
  });

  it("renders waitingReason as a non-danger status banner on a non-frozen plan", async () => {
    stubHub({
      plans: [plan({ state: "qualifying", waitingReason: "waiting: release owned by aaron" })],
      quals: [qual({ status: "running" })],
      promos: [],
    });
    renderReleases();
    const msg = await screen.findByText("waiting: release owned by aaron");
    const banner = msg.closest('[role="status"]');
    expect(banner).not.toBeNull();
    expect(banner!.className).toContain("bg-neutral-tint");
    expect(banner!.className).not.toContain("bg-danger-tint");
    expect(screen.queryByText("This plan is frozen")).toBeNull();
  });
});

describe("release approval cards", () => {
  const approval = (over: Partial<ServerApproval>): ServerApproval => ({
    approvalId: "relplan-0123456789abcdef",
    hubRepoId: "org/app",
    kind: "release-plan-approve",
    targetRef: "plan-v019",
    summary: "Approve solo release plan plan-v019 (risk 90)",
    details: {},
    status: "pending",
    decidedBy: "",
    decisionNote: "",
    createdAt: "2026-01-01T00:00:00Z",
    ...over,
  });

  it("names the plan's risk on a release-plan-approve card and the pinned head on a release-promote card", async () => {
    const approvals = [
      approval({
        details: {
          repo: "org/app",
          plan_id: "plan-v019",
          train_kind: "solo",
          risk_score: 90,
          risk_reasons: ["db-migration: internal/hubstore/migrations.go"],
          target_version: "v0.19.0",
          items: ["#519"],
        },
      }),
      approval({
        approvalId: "relprom-0123456789abcdef",
        kind: "release-promote",
        summary: "Promote solo release plan plan-v019 at ec9bf87",
        details: { repo: "org/app", plan_id: "plan-v019", head_sha: HEAD, train_kind: "solo", rc_tag: "v0.19.0-rc.1.ec9bf87" },
      }),
    ];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => (url.startsWith("/api/v1/approvals") ? json({ approvals }) : json({ error: "not-found", message: url }, 404))),
    );
    render(
      <HubContext.Provider value={hubState()}>
        <ServerApprovals />
      </HubContext.Provider>,
    );

    const planCard = (await screen.findByText("Approve solo release plan plan-v019 (risk 90)")).closest("article")!;
    expect(within(planCard).getByText("90")).toBeTruthy();
    expect(within(planCard).getByRole("list", { name: "Risk reasons for plan-v019" }).textContent).toContain("db-migration");
    expect(within(planCard).getByText(/A solo release: approving admits it alone/)).toBeTruthy();
    expect(within(planCard).getByRole("link", { name: "Open in Releases for org/app" }).getAttribute("href")).toBe("/repos/c1/releases");

    const promoteCard = screen.getByText("Promote solo release plan plan-v019 at ec9bf87").closest("article")!;
    expect(within(promoteCard).getByTitle(HEAD).textContent).toBe("ec9bf87");
    expect(within(promoteCard).getByText("v0.19.0-rc.1.ec9bf87")).toBeTruthy();
    expect(within(promoteCard).getByText(/Approving promotes ec9bf87 to a stable release/)).toBeTruthy();
  });
});
