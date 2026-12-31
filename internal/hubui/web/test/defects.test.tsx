import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { HubContext, initialHubState, type HubState } from "../src/hub";
import { RepoPage } from "../src/screens/RepoPage";
import { client, repoState } from "./fixtures";
import type { DefectDetail, DefectList, DefectView, DeploySoakView } from "../src/types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const REPO = "/api/v1/repos/org%2Fapp";

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

const defect = (over: Partial<DefectView> = {}): DefectView => ({
  defectId: "def-1",
  hubRepoId: "org/app",
  fingerprint: "fp-checkout-500",
  sourceKind: "sentry",
  service: "checkout",
  severity: "p1",
  status: "remediating",
  title: "Checkout returns 500 on empty cart",
  beadId: "app-fix1",
  soakId: "",
  deploySha: "abcdef0123456789",
  fixPrNumber: 0,
  fixDeploySha: "",
  fixAttempts: 1,
  recurrenceCount: 0,
  occurrenceCount: 14,
  origin: { epic: "app-epic7", bead: "app-epic7.3", commit: "1234567890abcdef", confidence: "confirmed" },
  escapeClass: "missing-edge-case",
  firstSeenAt: "2026-01-01T00:00:00Z",
  lastSeenAt: "2026-01-01T00:05:00Z",
  evidence: {},
  ...over,
});

const soak = (over: Partial<DeploySoakView> = {}): DeploySoakView => ({
  soakId: "soak-1",
  hubRepoId: "org/app",
  adapter: "k3s-prod",
  deployBeadId: "app-deploy1",
  deploySha: "feedface00000000",
  previousSha: "cafebabe11111111",
  status: "soaking",
  errorCount: 1,
  errorThreshold: 5,
  startedAt: "2026-01-01T00:00:00Z",
  soakEndsAt: "2999-01-01T00:00:00Z",
  rollbackReason: "",
  detail: {},
  ...over,
});

const list = (over: Partial<DefectList> = {}): DefectList => ({
  hubRepoId: "org/app",
  status: { stormPaused: false, halted: false, autoDrains: 0, maxOpenDefects: 10 },
  defects: [defect()],
  ...over,
});

const detail = (d: DefectView): DefectDetail => ({
  defect: d,
  events: [],
  retros: [
    {
      retroId: "retro-def-1",
      defectId: d.defectId,
      originEpic: "app-epic7",
      escapeStage: "over-mocked-test",
      escapeClass: "missing-edge-case",
      summary: "The cart total divided by the item count.",
      siblingsFound: 2,
      siblingsFiled: 1,
      tier2Eligible: true,
      tier2BeadId: "app-guard1",
      createdAt: "2026-01-01T00:10:00Z",
      report: {
        why_missed: "The test mocked the cart repository.",
        sibling_findings: [
          { file: "src/cart/total.go", line: 42, summary: "Same division in the invoice total", bead_id: "app-sib1" },
          { file: "src/cart/tax.go", summary: "Tax rounding divides by count" },
        ],
        guardrail_proposals: [
          { tier: 2, kind: "lint-rule", target_path: "tools/lint/nodivide.go", rationale: "Flag division by a length" },
        ],
        tier2_trigger_reason: "second escape of this class",
      },
    },
  ],
});

/** A fetch stub: the repo's release train, then the given routes by exact URL; anything else is a 404. */
function stubHub(routes: Record<string, () => Response>) {
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    if (url === `${REPO}/release-train`) return json({ hubRepoId: "org/app", mode: "patch-only", forgeConfigured: true });
    const hit = routes[url];
    if (hit && (init?.method ?? "GET") === "GET") return hit();
    return json({ error: "not-found", message: `no route ${url}` }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

const defectRoutes = (l: () => DefectList, s: () => DeploySoakView[]) => ({
  [`${REPO}/defects?limit=100`]: () => json(l()),
  [`${REPO}/soaks?limit=20`]: () => json({ hubRepoId: "org/app", soaks: s() }),
});

const gets = (fetchMock: ReturnType<typeof stubHub>, prefix: string) =>
  fetchMock.mock.calls.filter(([u]) => u.startsWith(prefix)).length;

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

function renderDefects(state = hubState()) {
  const view = (s: HubState) => (
    <HubContext.Provider value={s}>
      <RepoPage clientId="c1" tab="defects" />
    </HubContext.Provider>
  );
  const r = render(view(state));
  return { rerender: (s: HubState) => r.rerender(view(s)) };
}

describe("Defects tab", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Read-only Defects, Soak, and Retro repository view in Hub Web UI
  it("shows soaks, breaker banners and attributed deduplicated defects with no mutation controls", async () => {
    const fetchMock = stubHub(
      defectRoutes(
        () =>
          list({
            status: { stormPaused: true, stormPausedAt: "2026-01-01T00:00:00Z", halted: true, haltReason: "rollback of soak-0 failed", autoDrains: 2, maxOpenDefects: 10 },
            defects: [defect(), defect({ defectId: "def-2", title: "Login loops", status: "oscillating", severity: "p2", origin: { epic: "", bead: "", commit: "", confidence: "" } })],
          }),
        () => [soak(), soak({ soakId: "soak-0", status: "rollback_failed", deploySha: "0badc0de22222222", rollbackReason: "smoke check exited 1" })],
      ),
    );
    renderDefects();

    const defects = await screen.findByRole("region", { name: /Escaped defects/ });
    const row = within(defects).getByText("Checkout returns 500 on empty cart").closest("li")!;
    expect(within(row).getByText("caused by app-epic7")).toBeTruthy();
    expect(within(row).getByText("commit 1234567")).toBeTruthy();
    expect(within(row).getByText(/×14 occurrences/)).toBeTruthy();
    expect(within(defects).getByText("unattributed")).toBeTruthy();

    const soaks = screen.getByRole("region", { name: /Deploy soak windows/ });
    expect(within(soaks).getByRole("meter", { name: /Soak errors for deploy feedfac/ }).getAttribute("aria-valuetext")).toBe(
      "1 of 5 errors before rollback",
    );
    expect(within(soaks).getByText("rollback failed")).toBeTruthy();

    expect(screen.getByText(/Defect storm: autonomous drains paused/)).toBeTruthy();
    expect(screen.getByText("Autonomous defect actions are halted")).toBeTruthy();
    expect(screen.getByText("rollback of soak-0 failed", { exact: false })).toBeTruthy();
    expect(screen.getByText("1 defect is oscillating")).toBeTruthy();

    // Read-only: the only buttons expand details, and nothing but GETs is sent.
    const tab = screen.getByRole("navigation", { name: "Repository sections" }).nextElementSibling as HTMLElement;
    expect(within(tab).getAllByRole("button").map((b) => b.getAttribute("aria-label"))).toEqual([
      "Details for Checkout returns 500 on empty cart",
      "Details for Login loops",
    ]);
    expect(fetchMock.mock.calls.every(([, init]) => (init?.method ?? "GET") === "GET")).toBe(true);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Read-only Defects, Soak, and Retro repository view in Hub Web UI
  it("expands a defect's drawer with its retro, sibling findings and guardrail proposals", async () => {
    const d = defect();
    stubHub({ ...defectRoutes(() => list(), () => []), [`${REPO}/defects/def-1`]: () => json(detail(d)) });
    renderDefects();

    const row = (await screen.findByText("Checkout returns 500 on empty cart")).closest("li")!;
    const toggle = within(row).getByRole("button", { name: "Details for Checkout returns 500 on empty cart" });
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");

    expect(await screen.findByText("The cart total divided by the item count.")).toBeTruthy();
    const siblings = screen.getByRole("list", { name: /Sibling findings/ });
    expect(within(siblings).getByText("src/cart/total.go:42")).toBeTruthy();
    expect(within(siblings).getByText("filed app-sib1")).toBeTruthy();
    expect(within(siblings).getByText("not filed")).toBeTruthy();
    const guardrails = screen.getByRole("list", { name: "Guardrail proposals" });
    expect(within(guardrails).getByText("tools/lint/nodivide.go")).toBeTruthy();
    expect(screen.getByText(/human-gated guardrail bead/)).toBeTruthy();
    expect(screen.getByText("No post-deploy soak windows recorded yet.")).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Read-only Defects, Soak, and Retro repository view in Hub Web UI
  it("re-fetches on its repository's defects events only", async () => {
    let defects = [defect()];
    const fetchMock = stubHub(defectRoutes(() => list({ defects }), () => []));
    const { rerender } = renderDefects();
    await screen.findByText("Checkout returns 500 on empty cart");
    expect(gets(fetchMock, `${REPO}/defects`)).toBe(1);

    rerender(hubState({ defectsVersion: { "org/other": 1 } }));
    expect(gets(fetchMock, `${REPO}/defects`)).toBe(1);

    defects = [...defects, defect({ defectId: "def-3", title: "Search times out" })];
    rerender(hubState({ defectsVersion: { "org/app": 1 } }));
    expect(await screen.findByText("Search times out")).toBeTruthy();
    expect(gets(fetchMock, `${REPO}/defects`)).toBe(2);
    expect(gets(fetchMock, `${REPO}/soaks`)).toBe(2);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Read-only Defects, Soak, and Retro repository view in Hub Web UI
  it("explains a hub without the defects flow (501) and an empty repository", async () => {
    stubHub({
      [`${REPO}/defects?limit=100`]: () => json({ error: "not-implemented", message: "the defects flow is not enabled on this hub" }, 501),
      [`${REPO}/soaks?limit=20`]: () => json({ error: "not-implemented", message: "the defects flow is not enabled on this hub" }, 501),
    });
    renderDefects();
    expect(await screen.findByText("The defects flow is not enabled on this hub.")).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Retry/ })).toBeNull();
    // The other tabs stay reachable.
    expect(screen.getByRole("link", { name: "Active work" }).getAttribute("href")).toBe("/repos/c1");
    cleanup();

    stubHub(defectRoutes(() => list({ defects: [] }), () => []));
    renderDefects();
    expect(await screen.findByText("No escaped defects recorded for org/app.")).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Read-only Defects, Soak, and Retro repository view in Hub Web UI
  it("asks nothing of the hub for a standalone client", () => {
    const fetchMock = stubHub({});
    renderDefects(hubState({}, ""));

    expect(screen.getByText("Defects are tracked for hub-managed repositories.")).toBeTruthy();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Read-only Defects, Soak, and Retro repository view in Hub Web UI
  it("shows a failed load with Retry, which recovers", async () => {
    let fail = true;
    // A 500 is not retried by the API client, so the failure surfaces at once.
    stubHub({
      ...defectRoutes(() => list(), () => []),
      [`${REPO}/defects?limit=100`]: () =>
        fail ? json({ error: "internal", message: "store unavailable" }, 500) : json(list()),
    });
    renderDefects();

    expect(await screen.findByText("Defects: internal: store unavailable")).toBeTruthy();
    fail = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry loading defects" }));
    expect(await screen.findByText("Checkout returns 500 on empty cart")).toBeTruthy();
    await waitFor(() => expect(screen.queryByText(/store unavailable/)).toBeNull());
  });
});
