import { afterEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { HubContext, initialHubState } from "../src/hub";
import { RepoPage, type RepoTab } from "../src/screens/RepoPage";
import { Supervisors } from "../src/screens/Supervisors";
import { client, repoState } from "./fixtures";
import type { AuditEntry, ReleaseOwnerView, ReleaseTrainPR, ReleaseTrainView, ServerApproval } from "../src/types";

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

const train = (over: Partial<ReleaseTrainView> = {}): ReleaseTrainView => ({
  hubRepoId: "org/app",
  mode: "patch-only",
  lastMajorTag: "v1.0.0",
  deployHold: false,
  releaseHold: false,
  holdReason: "",
  promptApprovalId: "",
  updatedBy: "",
  updatedAt: "",
  forgeConfigured: true,
  ...over,
});

const pr = (over: Partial<ReleaseTrainPR> = {}): ReleaseTrainPR => ({
  number: 7,
  title: "feat: add the export button",
  headRef: "feat/export",
  baseRef: "main",
  headSha: "abcdef0123456789",
  author: "dev",
  labels: [],
  draft: false,
  url: "https://github.com/org/app/pull/7",
  mergeable: "MERGEABLE",
  mergeStateStatus: "CLEAN",
  checksState: "SUCCESS",
  classification: "capability",
  mergeAllowed: false,
  blockedReason: "capability_not_allowed",
  readyToMerge: true,
  isDependency: false,
  ...over,
});

const majorRelease = pr({
  number: 9,
  title: "chore(main): release 1.0.0",
  headRef: "release-please--branches--main",
  headSha: "9999999aaaaaaa",
  author: "release-please[bot]",
  url: "https://github.com/org/app/pull/9",
  classification: "release-major",
  blockedReason: "major_release_requires_human",
  checksState: "PENDING",
  readyToMerge: false,
  notReadyReason: "required checks are still pending",
});

const dep = (over: Partial<ReleaseTrainPR> = {}): ReleaseTrainPR =>
  pr({
    number: 21,
    title: "chore(deps): update react to v20",
    headRef: "renovate/react-20.x",
    headSha: "dddddddeeeeeee",
    author: "renovate[bot]",
    url: "https://github.com/org/app/pull/21",
    classification: "patch-safe",
    mergeAllowed: true,
    blockedReason: undefined,
    isDependency: true,
    depBumpKind: "major",
    ...over,
  });

const approval = (over: Partial<ServerApproval> = {}): ServerApproval => ({
  approvalId: "ap-1",
  hubRepoId: "org/app",
  kind: "release-train",
  targetRef: "v1.1.0",
  summary: "Open the capability window for v1.1.0",
  details: {},
  status: "pending",
  decidedBy: "",
  decisionNote: "",
  createdAt: "2026-01-01T00:00:00Z",
  ...over,
});

const audit = (over: Partial<AuditEntry> = {}): AuditEntry => ({
  auditId: "au-1",
  at: "2026-01-01T00:00:00Z",
  actorRole: "admin",
  actorName: "ops",
  actorTokenId: "t1",
  hubRepoId: "org/app",
  action: "release_train.open",
  target: "org/app",
  outcome: "ok",
  reason: "",
  detail: {},
  ...over,
});

const body = (init?: RequestInit) => JSON.parse(String(init?.body));

type Route = (init: RequestInit | undefined, method: string) => Response | undefined;

/** A fetch stub answering the release train at rt() and the given extra routes; anything else is a 404. */
function stubHub(rt: () => ReleaseTrainView, routes: Record<string, Route> = {}) {
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    if (url === "/api/v1/repos/org%2Fapp/release-train" && method === "GET") return json(rt());
    const hit = routes[url]?.(init, method);
    if (hit) return hit;
    return json({ error: "not-found", message: "no" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

const calls = (fetchMock: ReturnType<typeof stubHub>, suffix: string, method = "POST") =>
  fetchMock.mock.calls.filter(([u, init]) => u.endsWith(suffix) && (init?.method ?? "GET") === method);

function renderRepo({
  clientStatus = "CLIENT_STATUS_LIVE" as const,
  connected = true,
  tab = "" as RepoTab,
  hubRepoId = "org/app",
}: {
  clientStatus?: "CLIENT_STATUS_LIVE" | "CLIENT_STATUS_STALE";
  connected?: boolean;
  tab?: RepoTab;
  hubRepoId?: string;
} = {}) {
  render(
    <HubContext.Provider
      value={{
        ...initialHubState,
        connected,
        hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
        clients: [client({ repoName: "org/app", hubRepoId, status: clientStatus, mode: hubRepoId ? "worker" : "standalone" })],
        states: { c1: repoState() },
      }}
    >
      <RepoPage clientId="c1" tab={tab} />
    </HubContext.Provider>,
  );
}

describe("ReleaseTrainPanel", () => {
  // @spec-ref: openspec/specs/lotan/web/spec.md#Inverted per-repository release-train controls and actionable held PR list
  it("defaults to patch-only and enters capability mode with the typed reason, without listing approvals", async () => {
    let rt = train();
    const fetchMock = stubHub(() => rt, {
      "/api/v1/repos/org%2Fapp/release-train/open": (init) => {
        rt = train({ mode: "accepting-capabilities" });
        return json({ ...rt, note: body(init).note });
      },
    });
    renderRepo();

    expect(await screen.findByText("Patch-only (default)")).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Reason for the next change"), { target: { value: "ship it" } });
    fireEvent.click(screen.getByRole("button", { name: "Enter capability mode" }));

    expect(await screen.findByText("Capability mode")).toBeTruthy();
    expect(await screen.findByRole("button", { name: "Return to patch-only" })).toBeTruthy();
    expect(calls(fetchMock, "/release-train/open").map(([, init]) => body(init))).toEqual([{ note: "ship it" }]);
    expect(fetchMock.mock.calls.some(([u]) => u.startsWith("/api/v1/approvals"))).toBe(false);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Inverted per-repository release-train controls and actionable held PR list
  it("returns to patch-only through the holds endpoint", async () => {
    let rt = train({ mode: "accepting-capabilities" });
    const fetchMock = stubHub(() => rt, {
      "/api/v1/repos/org%2Fapp/release-train/holds": (init) => {
        if (body(init).patchOnly) rt = train();
        return json(rt);
      },
    });
    renderRepo();

    fireEvent.click(await screen.findByRole("button", { name: "Return to patch-only" }));
    expect(await screen.findByText("Patch-only (default)")).toBeTruthy();
    expect(calls(fetchMock, "/release-train/holds").map(([, init]) => body(init))).toEqual([{ patchOnly: true }]);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Inverted per-repository release-train controls and actionable held PR list
  it("toggles the deploy and release holds with the typed reason", async () => {
    let rt = train({ mode: "accepting-capabilities" });
    const fetchMock = stubHub(() => rt, {
      "/api/v1/repos/org%2Fapp/release-train/holds": (init) => {
        rt = { ...rt, ...body(init), holdReason: body(init).reason ?? "" };
        return json(rt);
      },
    });
    renderRepo();

    const deploy = (await screen.findByLabelText("Deploy hold")) as HTMLInputElement;
    fireEvent.change(screen.getByLabelText("Reason for the next change"), { target: { value: "incident" } });
    fireEvent.click(deploy);
    await waitFor(() => expect((screen.getByLabelText("Deploy hold") as HTMLInputElement).checked).toBe(true));
    fireEvent.click(screen.getByLabelText("Release hold"));
    await waitFor(() => expect((screen.getByLabelText("Release hold") as HTMLInputElement).checked).toBe(true));

    expect(calls(fetchMock, "/release-train/holds").map(([, init]) => body(init))).toEqual([
      { deployHold: true, reason: "incident" },
      { releaseHold: true, reason: "incident" },
    ]);
    expect(screen.getByText("incident")).toBeTruthy();
  });

  it("shows the server's refusal when a non-human token toggles a hold", async () => {
    stubHub(() => train(), {
      "/api/v1/repos/org%2Fapp/release-train/holds": () => json({ error: "human-only", message: "needs a human session" }, 403),
    });
    renderRepo();

    fireEvent.click(await screen.findByLabelText("Release hold"));
    expect(await screen.findByText("human-only: needs a human session")).toBeTruthy();
  });

  it("keeps server-owned controls clickable while the worker client is stale, and disables them only when disconnected from the hub", async () => {
    let rt = train({ mode: "accepting-capabilities", heldPrs: [pr()] });
    stubHub(() => rt, {
      "/api/v1/repos/org%2Fapp/release-train/holds": (init) => {
        rt = { ...rt, mode: body(init).patchOnly ? "patch-only" : rt.mode };
        return json(rt);
      },
    });

    renderRepo({ clientStatus: "CLIENT_STATUS_STALE", connected: true });
    const back = (await screen.findByRole("button", { name: "Return to patch-only" })) as HTMLButtonElement;
    expect(back.disabled).toBe(false);
    expect((screen.getByLabelText("Release hold") as HTMLInputElement).disabled).toBe(false);
    expect((screen.getByRole("button", { name: "Merge #7" }) as HTMLButtonElement).disabled).toBe(false);
    fireEvent.click(back);
    expect(await screen.findByText("Patch-only (default)")).toBeTruthy();

    cleanup();
    renderRepo({ clientStatus: "CLIENT_STATUS_LIVE", connected: false });
    expect(((await screen.findByLabelText("Release hold")) as HTMLInputElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: "Enter capability mode" }) as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: "Merge #7" }) as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: "Update branch of #7" }) as HTMLButtonElement).disabled).toBe(true);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Inverted per-repository release-train controls and actionable held PR list
  it("lists held pull requests with safe links, hold reasons and state badges", async () => {
    stubHub(() =>
      train({
        heldPrs: [
          pr({ mergeStateStatus: "BEHIND", syncStatus: "synced", lastSyncedAt: "2026-01-01T00:00:00Z" }),
          majorRelease,
          pr({
            number: 8,
            title: "feat: sneaky",
            url: "javascript:alert(1)",
            mergeable: "CONFLICTING",
            mergeStateStatus: "DIRTY",
            readyToMerge: false,
            notReadyReason: "pull request has merge conflicts",
            syncStatus: "conflict",
            syncError: "merge conflict in go.mod",
          }),
        ],
      }),
    );
    renderRepo();

    const held = await screen.findByRole("list", { name: /Held for a person/ });
    const rows = within(held).getAllByRole("listitem");
    expect(rows).toHaveLength(3);

    expect(within(rows[0]).getByRole("link", { name: /#7 feat: add the export button/ }).getAttribute("href")).toBe(
      "https://github.com/org/app/pull/7",
    );
    expect(within(rows[0]).getByText("Capability — held in patch-only")).toBeTruthy();
    expect(within(rows[0]).getByText("CI passing")).toBeTruthy();
    expect(within(rows[0]).getByText("Behind main")).toBeTruthy();

    expect(within(rows[1]).getByText("Major release — human merge required")).toBeTruthy();
    expect(within(rows[1]).getByText("CI pending")).toBeTruthy();
    const merge = within(rows[1]).getByRole("button", { name: "Merge #9" }) as HTMLButtonElement;
    expect(merge.disabled).toBe(true);
    expect(document.getElementById(merge.getAttribute("aria-describedby")!)?.textContent).toBe(
      "Merge unavailable: required checks are still pending.",
    );

    expect(within(rows[2]).queryByRole("link")).toBeNull();
    expect(within(rows[2]).getByText("feat: sneaky")).toBeTruthy();
    expect(within(rows[2]).getByText("Merge conflict")).toBeTruthy();
    expect(within(rows[2]).getByText("merge conflict in go.mod")).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Inverted per-repository release-train controls and actionable held PR list
  it("disables Merge with the reason while a release hold is on", async () => {
    stubHub(() => train({ releaseHold: true, heldPrs: [pr({ blockedReason: "release_hold" })] }));
    renderRepo();

    const merge = (await screen.findByRole("button", { name: "Merge #7" })) as HTMLButtonElement;
    expect(merge.disabled).toBe(true);
    expect(screen.getByText("Merge unavailable: a release hold is on.")).toBeTruthy();
    expect(within(merge.closest("li")!).getByText("Release hold")).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Inverted per-repository release-train controls and actionable held PR list
  it("merges a held pull request as a confirmed one-off override pinned to its head, then refreshes", async () => {
    let rt = train({ heldPrs: [pr()] });
    const fetchMock = stubHub(() => rt, {
      "/api/v1/repos/org%2Fapp/prs/7/merge": () => {
        rt = train();
        return json({ merged: true, number: 7, headSha: "abcdef0123456789", method: "squash", classification: "capability", override: true });
      },
    });
    renderRepo();

    fireEvent.click(await screen.findByRole("button", { name: "Merge #7" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Merge #7?" });
    expect(dialog.textContent).toContain("abcdef0");
    expect(dialog.textContent).toContain("one-off human override");
    expect(calls(fetchMock, "/prs/7/merge")).toHaveLength(0);

    fireEvent.click(within(dialog).getByRole("button", { name: "Merge pull request" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(calls(fetchMock, "/prs/7/merge").map(([, init]) => body(init))).toEqual([
      { headSha: "abcdef0123456789", override: true },
    ]);
    await waitFor(() => expect(screen.queryByRole("button", { name: "Merge #7" })).toBeNull());
  });

  it("keeps the merge dialog open with the server's refusal", async () => {
    stubHub(() => train({ heldPrs: [pr()] }), {
      "/api/v1/repos/org%2Fapp/prs/7/merge": () => json({ error: "head-moved", message: "#7 head is ffff" }, 409),
    });
    renderRepo();

    fireEvent.click(await screen.findByRole("button", { name: "Merge #7" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Merge pull request" }));
    expect((await within(dialog).findByRole("alert")).textContent).toBe("head-moved: #7 head is ffff");
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Inverted per-repository release-train controls and actionable held PR list
  it("updates a held branch pinned to its head and reports a merge conflict", async () => {
    let conflict = false;
    const fetchMock = stubHub(() => train({ heldPrs: [pr({ mergeStateStatus: "BEHIND" })] }), {
      "/api/v1/repos/org%2Fapp/prs/7/update-branch": () =>
        conflict
          ? json({ error: "merge-conflict", message: "update branch: merge conflict" }, 409)
          : json({ updated: true, number: 7, headSha: "abcdef0123456789" }, 202),
    });
    renderRepo();

    const update = await screen.findByRole("button", { name: "Update branch of #7" });
    fireEvent.click(update);
    expect(await screen.findByText("Branch update requested.")).toBeTruthy();
    expect(calls(fetchMock, "/prs/7/update-branch").map(([, init]) => body(init))).toEqual([{ headSha: "abcdef0123456789" }]);

    conflict = true;
    fireEvent.click(update);
    expect(await screen.findByText("merge-conflict: update branch: merge conflict")).toBeTruthy();
    expect(screen.queryByText("Branch update requested.")).toBeNull();
  });
});

describe("ReleaseTrainPanel release ownership", () => {
  const releaseOwner = (over: Partial<ReleaseOwnerView> = {}): ReleaseOwnerView => ({
    schema: "lotan.release.owner/v1",
    hubRepoId: "org/app",
    ownerRole: "supervisor",
    ownerName: "supervisor",
    prs: [],
    epics: [],
    generation: 0,
    ...over,
  });

  it("takes over and returns release ownership through confirmation dialogs, sending expectedGeneration and note", async () => {
    let owner = releaseOwner();
    const fetchMock = stubHub(() => train(), {
      "/api/v1/repos/org%2Fapp/release-owner": (init, method) => {
        if (method === "GET") return json(owner);
        if (method === "PUT") {
          const req = body(init) as { note?: string; expectedGeneration?: number };
          owner = releaseOwner({
            ownerRole: "admin",
            ownerName: "dashboard",
            note: req.note,
            takenAt: "2026-01-01T12:00:00Z",
            lastActiveAt: "2026-01-01T12:00:00Z",
            generation: (req.expectedGeneration ?? 0) + 1,
          });
          return json(owner);
        }
        if (method === "DELETE") {
          owner = releaseOwner();
          return json(owner);
        }
        return undefined;
      },
    });
    renderRepo();

    expect(await screen.findByText("Supervisor")).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Return to supervisor" })).toBeNull();

    // Cancelling Take over sends nothing.
    fireEvent.click(screen.getByRole("button", { name: "Take over" }));
    let dialog = await screen.findByRole("alertdialog", { name: "Take over release ownership for org/app?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(calls(fetchMock, "/release-owner", "PUT")).toHaveLength(0);

    // Confirming Take over sends PUT with note and expectedGeneration.
    fireEvent.click(screen.getByRole("button", { name: "Take over" }));
    dialog = await screen.findByRole("alertdialog", { name: "Take over release ownership for org/app?" });
    fireEvent.change(within(dialog).getByLabelText(/Note/), { target: { value: "0.17.0 by hand" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Take over" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());

    expect(calls(fetchMock, "/release-owner", "PUT").map(([, init]) => body(init))).toEqual([
      { note: "0.17.0 by hand", expectedGeneration: 0 },
    ]);
    expect(await screen.findByText("dashboard")).toBeTruthy();
    expect(screen.getByText(/0\.17\.0 by hand/)).toBeTruthy();
    expect(screen.getByText(/since/)).toBeTruthy();
    expect(screen.queryByRole("button", { name: "Take over" })).toBeNull();

    // Return to supervisor asks for confirmation before DELETE.
    fireEvent.click(screen.getByRole("button", { name: "Return to supervisor" }));
    dialog = await screen.findByRole("alertdialog", { name: "Return release ownership for org/app to supervisor?" });
    expect(calls(fetchMock, "/release-owner", "DELETE")).toHaveLength(0);
    fireEvent.click(within(dialog).getByRole("button", { name: "Return to supervisor" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());

    expect(calls(fetchMock, "/release-owner", "DELETE")).toHaveLength(1);
    expect(await screen.findByText("Supervisor")).toBeTruthy();
  });

  it("shows another admin's PRs/epics, surfaces 409 owner-changed while refreshing, and updates live on release-train SSE", async () => {
    let owner = releaseOwner();
    let conflict = false;
    stubHub(() => train(), {
      "/api/v1/repos/org%2Fapp/release-owner": (_init, method) => {
        if (method === "GET") return json(owner);
        if (method === "PUT" && conflict) {
          return json({ error: "owner-changed", message: "release owner changed concurrently; re-read and retry" }, 409);
        }
        return undefined;
      },
    });
    const state = {
      ...initialHubState,
      connected: true,
      hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
      clients: [client({ repoName: "org/app", hubRepoId: "org/app", mode: "worker" })],
      states: { c1: repoState() },
    };
    const { rerender } = render(
      <HubContext.Provider value={state}>
        <RepoPage clientId="c1" tab="" />
      </HubContext.Provider>,
    );

    expect(await screen.findByText("Supervisor")).toBeTruthy();

    // CLI admin takes over -> hub emits release-train SSE -> releaseTrainVersion bumps -> updates live without reload.
    owner = releaseOwner({
      ownerRole: "admin",
      ownerName: "aaron",
      prs: [510],
      epics: ["lotan-lgw5"],
      note: "cutting release",
      takenAt: "2026-01-01T12:00:00Z",
      generation: 3,
    });
    rerender(
      <HubContext.Provider value={{ ...state, releaseTrainVersion: 1 }}>
        <RepoPage clientId="c1" tab="" />
      </HubContext.Provider>,
    );

    expect(await screen.findByText("aaron")).toBeTruthy();
    expect(screen.getByText("#510")).toBeTruthy();
    expect(screen.getByText("lotan-lgw5")).toBeTruthy();
    expect(screen.getByText(/cutting release/)).toBeTruthy();
    expect(screen.getByRole("button", { name: "Take over" })).toBeTruthy();
    expect(screen.getByRole("button", { name: "Return to supervisor" })).toBeTruthy();

    // Stale generation returns 409 owner-changed: dialog stays open with the error and triggers refresh.
    conflict = true;
    owner = releaseOwner({ ownerRole: "admin", ownerName: "bob", takenAt: "2026-01-01T12:05:00Z", generation: 4 });
    fireEvent.click(screen.getByRole("button", { name: "Take over" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Take over" }));
    expect((await within(dialog).findByRole("alert")).textContent).toContain("owner-changed");
    await waitFor(() => expect(within(dialog).getByText("bob")).toBeTruthy());
  });

  it("keeps owner controls clickable when a worker is stale, disables them when disconnected, and retries a failed load", async () => {
    let fail = true;
    const owner = releaseOwner();
    stubHub(() => train(), {
      "/api/v1/repos/org%2Fapp/release-owner": () =>
        fail ? json({ error: "unavailable", message: "corrupt record" }, 500) : json(owner),
    });

    renderRepo({ clientStatus: "CLIENT_STATUS_STALE", connected: true });
    expect((await screen.findByRole("alert")).textContent).toContain("Release owner: unavailable: corrupt record");
    fail = false;
    fireEvent.click(screen.getByRole("button", { name: "Retry loading release owner" }));
    const takeOver = (await screen.findByRole("button", { name: "Take over" })) as HTMLButtonElement;
    expect(takeOver.disabled).toBe(false);

    cleanup();
    renderRepo({ clientStatus: "CLIENT_STATUS_LIVE", connected: false });
    expect(((await screen.findByRole("button", { name: "Take over" })) as HTMLButtonElement).disabled).toBe(true);
  });
});

describe("Dependencies tab", () => {
  // @spec-ref: openspec/specs/lotan/web/spec.md#Per-repository Dependencies tab for pending dependency updates
  it("lists pending dependency updates with bump kinds, draft and state, from the one shared release-train load", async () => {
    const fetchMock = stubHub(() =>
      train({
        heldPrs: [pr()],
        dependencyPrs: [
          dep(),
          dep({ number: 22, title: "chore(deps): bump vite", author: "dependabot[bot]", depBumpKind: "minor", draft: true, readyToMerge: false, notReadyReason: "pull request is a draft" }),
          dep({ number: 23, title: "chore(deps): pin digests", depBumpKind: "digest" }),
          dep({ number: 24, title: "fix(deps): update lodash", depBumpKind: "patch", mergeStateStatus: "BEHIND", readyToMerge: true }),
        ],
      }),
    );
    renderRepo({ tab: "dependencies" });

    const list = await screen.findByRole("list", { name: /Pending dependency updates/ });
    const rows = within(list).getAllByRole("listitem");
    expect(rows).toHaveLength(4);
    expect(rows.map((r) => within(r).getByText(/^(major|minor|patch|digest|unknown)$/).textContent)).toEqual([
      "Version bump: major",
      "Version bump: minor",
      "Version bump: digest",
      "Version bump: patch",
    ]);
    expect(within(rows[0]).getByText("renovate[bot]")).toBeTruthy();
    expect(within(rows[0]).getByText(/renovate\/react-20\.x/)).toBeTruthy();
    expect(within(rows[1]).getByText("Draft")).toBeTruthy();
    expect(within(rows[1]).getByText("Merge unavailable: pull request is a draft.")).toBeTruthy();
    expect(within(rows[3]).getByText("Behind main").className).toContain("bg-neutral-tint");
    expect((within(rows[0]).getByRole("button", { name: "Merge #21" }) as HTMLButtonElement).disabled).toBe(false);

    expect(screen.getByRole("link", { name: /^Dependencies\s*4\s*pending dependency updates$/ })).toBeTruthy();
    expect(calls(fetchMock, "/release-train", "GET")).toHaveLength(1);
  });

  // @spec-ref: openspec/specs/lotan/web/spec.md#Per-repository Dependencies tab for pending dependency updates
  it("merges a dependency update with a confirmed override", async () => {
    let rt = train({ dependencyPrs: [dep()] });
    const fetchMock = stubHub(() => rt, {
      "/api/v1/repos/org%2Fapp/prs/21/merge": () => {
        rt = train({ dependencyPrs: [] });
        return json({ merged: true, number: 21, headSha: "dddddddeeeeeee", method: "squash", classification: "patch-safe", override: true });
      },
    });
    renderRepo({ tab: "dependencies" });

    fireEvent.click(await screen.findByRole("button", { name: "Merge #21" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Merge #21?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Merge pull request" }));
    expect(await screen.findByText("No pending dependency updates.")).toBeTruthy();
    expect(calls(fetchMock, "/prs/21/merge").map(([, init]) => body(init))).toEqual([{ headSha: "dddddddeeeeeee", override: true }]);
  });

  it("explains each empty state", async () => {
    stubHub(() => train({ forgeConfigured: false }));
    renderRepo({ tab: "dependencies" });
    expect(await screen.findByText(/No forge is configured on this hub/)).toBeTruthy();
    cleanup();

    stubHub(() => train({ prsError: "GitHub API rate limited" }));
    renderRepo({ tab: "dependencies" });
    expect(await screen.findByText("Could not list pull requests from the forge: GitHub API rate limited")).toBeTruthy();
    cleanup();

    stubHub(() => train());
    renderRepo({ tab: "dependencies" });
    expect(await screen.findByText("No pending dependency updates.")).toBeTruthy();
    cleanup();

    const fetchMock = stubHub(() => train());
    renderRepo({ tab: "dependencies", hubRepoId: "" });
    expect(screen.getByText(/This loop is standalone/)).toBeTruthy();
    expect(fetchMock).not.toHaveBeenCalled();
  });
});

describe("Supervisors server approvals and audit log", () => {
  it("approves and rejects pending approvals through the decide endpoint", async () => {
    let list = [approval(), approval({ approvalId: "ap-2", kind: "deploy", summary: "Deploy v1.1.0", targetRef: "" })];
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
      const method = init?.method ?? "GET";
      if (url === "/api/v1/approvals?status=pending") return json({ approvals: list });
      if (url.startsWith("/api/v1/audit")) return json({ entries: [] });
      const m = /^\/api\/v1\/approvals\/([^/]+)\/decide$/.exec(url);
      if (m && method === "POST") {
        list = list.filter((a) => a.approvalId !== m[1]);
        return json(approval({ approvalId: m[1], status: "approved" }));
      }
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(
      <HubContext.Provider value={initialHubState}>
        <Supervisors />
      </HubContext.Provider>,
    );

    expect(await screen.findByText("Deploy v1.1.0")).toBeTruthy();
    fireEvent.change(screen.getByLabelText("Note for ap-1"), { target: { value: "lgtm" } });
    const first = screen.getByText(/Open the capability window/).closest("article")!;
    fireEvent.click(within(first).getByRole("button", { name: "Approve" }));
    await waitFor(() => expect(screen.queryByText(/Open the capability window/)).toBeNull());

    const second = screen.getByText("Deploy v1.1.0").closest("article")!;
    fireEvent.click(within(second).getByRole("button", { name: "Reject" }));
    expect(await screen.findByText("No approvals are waiting on you.")).toBeTruthy();

    const decides = fetchMock.mock.calls.filter(([u]) => u.endsWith("/decide"));
    expect(decides.map(([u, init]) => [u, init?.method, body(init)])).toEqual([
      ["/api/v1/approvals/ap-1/decide", "POST", { decision: "approve", note: "lgtm" }],
      ["/api/v1/approvals/ap-2/decide", "POST", { decision: "reject", note: "" }],
    ]);
  });

  it("lists audited actions and re-queries with the repository and action filters", async () => {
    const fetchMock = vi.fn(async (url: string) => {
      if (url.startsWith("/api/v1/approvals")) return json({ approvals: [] });
      if (url === "/api/v1/audit") return json({ entries: [audit(), audit({ auditId: "au-2", action: "deploy.exec", outcome: "denied", reason: "hold" })] });
      if (url.startsWith("/api/v1/audit?")) return json({ entries: [audit({ auditId: "au-3", action: "deploy.exec", outcome: "denied", reason: "hold" })] });
      return json({ error: "not-found", message: "no" }, 404);
    });
    vi.stubGlobal("fetch", fetchMock);
    render(
      <HubContext.Provider value={initialHubState}>
        <Supervisors />
      </HubContext.Provider>,
    );

    expect(await screen.findByRole("cell", { name: "release_train.open" })).toBeTruthy();
    expect(screen.getAllByRole("row")).toHaveLength(3); // header + two entries

    fireEvent.change(screen.getByLabelText("Filter by action"), { target: { value: "deploy.exec" } });
    fireEvent.change(screen.getByLabelText("Filter by repository"), { target: { value: "org/app" } });
    await waitFor(() => expect(screen.getAllByRole("row")).toHaveLength(2));
    expect(screen.queryByRole("cell", { name: "release_train.open" })).toBeNull();
    const last = fetchMock.mock.calls.map(([u]) => u).filter((u) => u.startsWith("/api/v1/audit")).at(-1)!;
    expect(Object.fromEntries(new URLSearchParams(last.split("?")[1]))).toEqual({
      hub_repo_id: "org/app",
      action: "deploy.exec",
    });

    fireEvent.change(screen.getByLabelText("Filter by action"), { target: { value: "release_run.rerun_failed_jobs" } });
    await waitFor(() => {
      const rerunUrl = fetchMock.mock.calls.map(([u]) => u).filter((u) => u.startsWith("/api/v1/audit")).at(-1)!;
      expect(Object.fromEntries(new URLSearchParams(rerunUrl.split("?")[1]))).toEqual({
        hub_repo_id: "org/app",
        action: "release_run.rerun_failed_jobs",
      });
    });
  });
});
