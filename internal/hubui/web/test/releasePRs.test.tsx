// The tracked Release Please pull requests: the repository page's Release PRs
// panel, the Supervisors page's fleet-wide Active release PRs, and the
// release-pr-merge approval card's pinned merge details.
import { afterEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import type { ReactNode } from "react";
import { HubContext, initialHubState, useHubStream, type HubState } from "../src/hub";
import { RepoPage } from "../src/screens/RepoPage";
import { Supervisors } from "../src/screens/Supervisors";
import { client, repoState } from "./fixtures";
import type { ReleasePRView, ServerApproval } from "../src/types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

const releasePR = (over: Partial<ReleasePRView> = {}): ReleasePRView => ({
  hubRepoId: "org/app",
  prNumber: 40,
  headRef: "release-please--branches--main--components--web",
  baseRef: "main",
  component: "web",
  version: "1.4.0",
  bumpKind: "minor",
  title: "chore(main): release web 1.4.0",
  url: "https://github.com/org/app/pull/40",
  headSha: "abcdef0123456789",
  baseSha: "0123456789abcdef",
  state: "awaiting_ci",
  ciState: "pending",
  mergeable: "MERGEABLE",
  mergeStateStatus: "BEHIND",
  approvalId: "",
  mergeSha: "",
  releaseRunUrl: "",
  releaseTag: "",
  lastError: "",
  firstSeenAt: "2026-01-01T00:00:00Z",
  updatedAt: "2026-01-01T00:00:00Z",
  ...over,
});

const train = {
  hubRepoId: "org/app",
  mode: "patch-only",
  lastMajorTag: "",
  deployHold: false,
  releaseHold: false,
  holdReason: "",
  promptApprovalId: "",
  updatedBy: "",
  updatedAt: "",
  forgeConfigured: true,
};

/** A fetch stub: the release train, GET /release-prs from releasePRs(url), the given routes; anything else is a 404. */
function stubHub(releasePRs: (url: string) => Response, routes: Record<string, () => Response> = {}) {
  const fetchMock = vi.fn(async (url: string) => {
    if (url === "/api/v1/repos/org%2Fapp/release-train") return json(train);
    if (url.startsWith("/api/v1/release-prs")) return releasePRs(url);
    const hit = routes[url.split("?")[0]];
    return hit ? hit() : json({ error: "not-found", message: "no" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

const releasePRCalls = (fetchMock: ReturnType<typeof stubHub>) =>
  fetchMock.mock.calls.map(([u]) => u).filter((u) => u.startsWith("/api/v1/release-prs"));

const query = (url: string) => Object.fromEntries(new URLSearchParams(url.split("?")[1] ?? ""));

const worker = client({ repoName: "org/app", hubRepoId: "org/app", mode: "worker" });

const hubState = (over: Partial<HubState> = {}): HubState => ({
  ...initialHubState,
  connected: true,
  hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
  clients: [worker],
  states: { c1: repoState() },
  ...over,
});

function renderWith(ui: ReactNode, state: HubState = hubState()) {
  return render(<HubContext.Provider value={state}>{ui}</HubContext.Provider>);
}

const panel = () => screen.getByRole("region", { name: /^Release PRs/ });

describe("Release PRs panel", () => {
  it("lists the repository's tracked Release Please pull requests below the release train, in flight first", async () => {
    const fetchMock = stubHub(() =>
      json({
        releasePrs: [
          releasePR({
            prNumber: 38,
            title: "chore(main): release web 1.3.0",
            state: "released",
            mergeSha: "3838383838383838",
            releaseRunUrl: "https://github.com/org/app/actions/runs/38",
            releaseTag: "web-v1.3.0",
          }),
          releasePR(),
          releasePR({
            prNumber: 41,
            component: "api",
            version: "2.0.0",
            bumpKind: "major",
            title: "chore(main): release api 2.0.0",
            url: "javascript:alert(1)",
            state: "failed",
            ciState: "failure",
            mergeable: "CONFLICTING",
            mergeStateStatus: "DIRTY",
            lastError: "branch update conflicts with main",
          }),
        ],
      }),
    );
    renderWith(<RepoPage clientId="c1" tab="" />);

    const rows = await within(await screen.findByRole("list", { name: /^Release PRs/ })).findAllByRole("listitem");
    expect(rows.map((r) => r.textContent?.match(/#(\d+)/)?.[1])).toEqual(["40", "41", "38"]);
    const train = screen.getByRole("region", { name: /Release train/ });
    expect(train.compareDocumentPosition(panel()) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(within(panel()).getByRole("heading").textContent).toBe("Release PRs 2 in flight");

    const open = within(rows[0]);
    expect(open.getByRole("link", { name: /#40 chore\(main\): release web 1\.4\.0/ }).getAttribute("href")).toBe(
      "https://github.com/org/app/pull/40",
    );
    for (const text of ["Awaiting CI", "minor", "CI pending", "Behind main", "component web", "version 1.4.0"]) {
      expect(rows[0].textContent).toContain(text);
    }
    const behindBadge = open.getByText("Behind main");
    expect(behindBadge.className).toContain("bg-neutral-tint");
    expect(behindBadge.className).not.toContain("bg-warn-tint");

    // An unsafe URL is never a link; the error is spelled out.
    expect(within(rows[1]).queryByRole("link")).toBeNull();
    for (const text of ["Failed", "major", "CI failing", "Merge conflict", "Error: branch update conflicts with main"]) {
      expect(rows[1].textContent).toContain(text);
    }
    expect(within(rows[1]).getByText("Merge conflict").className).toContain("bg-danger-tint");

    // Once merged, CI and mergeability give way to the merge commit and the release workflow run.
    expect(rows[2].textContent).toContain("Released");
    expect(rows[2].textContent).toContain("merged as 3838383");
    expect(rows[2].textContent).not.toContain("CI ");
    expect(within(rows[2]).getByRole("link", { name: /Release workflow web-v1\.3\.0\s*of #38/ }).getAttribute("href")).toBe(
      "https://github.com/org/app/actions/runs/38",
    );

    expect(releasePRCalls(fetchMock).map(query)).toEqual([{ repo: "org/app" }]);
  });

  it("lists only the five latest releases and says how many older ones it leaves out", async () => {
    stubHub(() =>
      json({
        releasePrs: Array.from({ length: 7 }, (_, i) =>
          releasePR({ prNumber: 30 + i, state: "released", updatedAt: `2026-01-0${i + 1}T00:00:00Z` }),
        ),
      }),
    );
    renderWith(<RepoPage clientId="c1" tab="" />);

    const rows = await within(await screen.findByRole("list", { name: /^Release PRs/ })).findAllByRole("listitem");
    expect(rows.map((r) => r.textContent?.match(/#(\d+)/)?.[1])).toEqual(["36", "35", "34", "33", "32"]);
    expect(panel().textContent).toContain("2 older releases are not shown.");
  });

  it("stays hidden when nothing is tracked, when the hub predates the endpoint, and for a standalone loop", async () => {
    const quiet = stubHub(() => json({ releasePrs: [] }));
    const view = renderWith(<RepoPage clientId="c1" tab="" />);
    expect(await screen.findByText("Patch-only (default)")).toBeTruthy();
    await waitFor(() => expect(releasePRCalls(quiet)).toHaveLength(1));
    expect(screen.queryByRole("region", { name: /^Release PRs/ })).toBeNull();
    view.unmount();

    const older = stubHub(() => json({ error: "http-404", message: "404 page not found" }, 404));
    renderWith(<RepoPage clientId="c1" tab="" />);
    expect(await screen.findByText("Patch-only (default)")).toBeTruthy();
    await waitFor(() => expect(releasePRCalls(older)).toHaveLength(1));
    expect(screen.queryByRole("region", { name: /^Release PRs/ })).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
    cleanup();

    const standalone = stubHub(() => json({ releasePrs: [releasePR()] }));
    renderWith(<RepoPage clientId="c1" tab="" />, hubState({ clients: [client({ repoName: "org/app" })] }));
    expect(screen.getByRole("heading", { level: 1 }).textContent).toContain("org/app");
    expect(releasePRCalls(standalone)).toEqual([]);
  });

  it("offers Retry when a refresh fails over listed pull requests, and recovers on it", async () => {
    let down = false;
    stubHub(() => (down ? json({ error: "internal", message: "store unavailable" }, 500) : json({ releasePrs: [releasePR()] })));
    const view = renderWith(<RepoPage clientId="c1" tab="" />);
    await screen.findByRole("list", { name: /^Release PRs/ });

    down = true;
    view.rerender(
      <HubContext.Provider value={hubState({ releasePRsVersion: 1 })}>
        <RepoPage clientId="c1" tab="" />
      </HubContext.Provider>,
    );
    expect((await within(panel()).findByRole("alert")).textContent).toBe("internal: store unavailable");
    expect(within(panel()).getAllByRole("listitem")).toHaveLength(1);

    down = false;
    fireEvent.click(within(panel()).getByRole("button", { name: "Retry loading release pull requests" }));
    await waitFor(() => expect(within(panel()).queryByRole("alert")).toBeNull());
  });
});

/** An EventSource the test drives: open() then emit() named hub events. */
class FakeEventSource {
  static last: FakeEventSource | null = null;
  readyState = 0;
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  private readonly listeners = new Map<string, ((e: MessageEvent<string>) => void)[]>();
  constructor(readonly url: string) {
    FakeEventSource.last = this;
  }
  addEventListener(name: string, fn: (e: MessageEvent<string>) => void) {
    this.listeners.set(name, [...(this.listeners.get(name) ?? []), fn]);
  }
  close() {
    this.readyState = 2;
  }
  open() {
    this.readyState = 1;
    this.onopen?.();
  }
  emit(name: string, data: unknown) {
    for (const fn of this.listeners.get(name) ?? []) fn(new MessageEvent(name, { data: JSON.stringify(data) }));
  }
}

function LiveHub({ children }: { children: ReactNode }) {
  return <HubContext.Provider value={useHubStream()}>{children}</HubContext.Provider>;
}

describe("release-prs events", () => {
  it("re-fetch the repository's release pull requests when the hub's event stream reports a change", async () => {
    vi.stubGlobal("EventSource", FakeEventSource);
    let prs = [releasePR({ state: "awaiting_approval", ciState: "success", mergeStateStatus: "CLEAN" })];
    const fetchMock = stubHub(() => json({ releasePrs: prs }));
    render(
      <LiveHub>
        <RepoPage clientId="c1" tab="" />
      </LiveHub>,
    );
    const es = FakeEventSource.last!;
    act(() => {
      es.open();
      es.emit("hub", { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" });
      es.emit("clients", { clients: [worker] });
    });
    const row = () => within(screen.getByRole("list", { name: /^Release PRs/ })).getByRole("listitem");
    await screen.findByRole("list", { name: /^Release PRs/ });
    expect(row().textContent).toContain("Awaiting approval");
    expect(within(row()).getByRole("link", { name: "Pending approvals" }).getAttribute("href")).toBe("/supervisors");

    prs = [releasePR({ state: "verifying_release", mergeSha: "4040404040404040" })];
    act(() => es.emit("release-prs", { hubRepoId: "org/app" }));
    await waitFor(() => expect(row().textContent).toContain("Verifying release"));
    expect(row().textContent).toContain("merged as 4040404");
    expect(releasePRCalls(fetchMock)).toHaveLength(2);
  });
});

const releaseApproval = (over: Partial<ServerApproval> = {}): ServerApproval => ({
  approvalId: "release-pr-0123456789abcdef",
  hubRepoId: "org/app",
  kind: "release-pr-merge",
  targetRef: "#40",
  summary: "Merge Release Please PR #40 (web 2.0.0)",
  details: {
    repo: "org/app",
    pr_number: 40,
    head_sha: "abcdef0123456789",
    merge_method: "squash",
    component: "web",
    version: "2.0.0",
    bump_kind: "major",
    url: "https://github.com/org/app/pull/40",
    gate: "major-release",
  },
  status: "pending",
  decidedBy: "",
  decisionNote: "",
  createdAt: "2026-01-01T00:00:00Z",
  ...over,
});

describe("Supervisors release pull requests", () => {
  it("lists every repository's active release pull requests, asking the hub for all but released ones", async () => {
    const fetchMock = stubHub(
      () =>
        json({
          releasePrs: [
            releasePR({ state: "awaiting_approval" }),
            releasePR({ hubRepoId: "org/lib", prNumber: 9, component: "", title: "chore(main): release 0.2.1", state: "held" }),
            releasePR({ hubRepoId: "org/lib", prNumber: 8, state: "released" }),
          ],
        }),
      { "/api/v1/approvals": () => json({ approvals: [] }), "/api/v1/audit": () => json({ entries: [] }) },
    );
    renderWith(<Supervisors />, hubState({ clients: [] }));

    const rows = await within(await screen.findByRole("list", { name: "Active release PRs" })).findAllByRole("listitem");
    expect(rows).toHaveLength(2);
    expect(rows[0].textContent).toContain("org/app");
    expect(rows[0].textContent).toContain("A person decides the merge under Pending approvals.");
    expect(rows[1].textContent).toContain("org/lib");
    expect(rows[1].textContent).toContain("Release hold");
    expect(screen.getByRole("region", { name: /^Active release PRs/ }).textContent).not.toContain("#8");

    const states = query(releasePRCalls(fetchMock)[0]).state.split(",");
    expect(states).not.toContain("released");
    expect(states).toEqual(expect.arrayContaining(["discovered", "awaiting_approval", "verifying_release", "failed", "held"]));
  });

  it("hides Active release PRs while none are in flight and on a hub without the endpoint", async () => {
    const older = stubHub(() => json({ error: "http-404", message: "404 page not found" }, 404), {
      "/api/v1/approvals": () => json({ approvals: [] }),
      "/api/v1/audit": () => json({ entries: [] }),
    });
    renderWith(<Supervisors />, hubState({ clients: [] }));
    expect(await screen.findByText("No approvals are waiting on you.")).toBeTruthy();
    await waitFor(() => expect(releasePRCalls(older)).toHaveLength(1));
    expect(screen.queryByRole("region", { name: /^Active release PRs/ })).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("shows what a release-pr-merge approval merges and approves it through the decide endpoint", async () => {
    let approvals = [
      releaseApproval(),
      releaseApproval({ approvalId: "release-pr-2", targetRef: "#41", summary: "Merge a malformed card", details: { pr_number: "41" } }),
    ];
    const fetchMock = stubHub(() => json({ releasePrs: [] }), {
      "/api/v1/approvals": () => json({ approvals }),
      "/api/v1/audit": () => json({ entries: [] }),
      "/api/v1/approvals/release-pr-0123456789abcdef/decide": () => {
        approvals = approvals.slice(1);
        return json(releaseApproval({ status: "approved" }));
      },
    });
    renderWith(<Supervisors />, hubState({ clients: [] }));

    const card = (await screen.findByText(/Merge Release Please PR #40/)).closest("article")!;
    const facts = within(card);
    expect(facts.getByRole("link", { name: /#40/ }).getAttribute("href")).toBe("https://github.com/org/app/pull/40");
    expect(card.textContent).toContain("Componentweb");
    expect(card.textContent).toContain("Version2.0.0");
    expect(card.textContent).toContain("Release bump: major");
    expect(card.textContent).toContain("Headabcdef0");
    expect(facts.getByText("abcdef0").getAttribute("title")).toBe("abcdef0123456789");
    expect(card.textContent).toContain("A major release: approving merges it and publishes a new major version.");

    // Details that are not a release-pr-merge payload leave the card as it was.
    const malformed = screen.getByText("Merge a malformed card").closest("article")!;
    expect(malformed.querySelector("dl")).toBeNull();

    fireEvent.click(facts.getByRole("button", { name: "Approve" }));
    await waitFor(() => expect(screen.queryByText(/Merge Release Please PR #40/)).toBeNull());
    const decide = fetchMock.mock.calls.find(([u]) => u.endsWith("/decide"));
    expect(decide?.[0]).toBe("/api/v1/approvals/release-pr-0123456789abcdef/decide");
  });
});
