import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { AppShell } from "../src/components/AppShell";
import { CommandPalette } from "../src/components/CommandPalette";
import { HubContext, initialHubState, type HubState } from "../src/hub";
import { Backlog } from "../src/screens/Backlog";
import { Overview, WorkerList } from "../src/screens/Overview";
import { RepoPage, type RepoTab } from "../src/screens/RepoPage";
import { Terminals } from "../src/screens/Terminals";
import { Ago } from "../src/ui";
import { client, drain, ownerDecisionEscalation, replayEscalations, replaySupervisor, repoState, run, sev1Escalation, supervisor } from "./fixtures";
import type { ClientInfo, ClientStatus, DrainView, RepoState } from "../src/types";

type FetchMock = ReturnType<typeof vi.fn<(url: string, init?: RequestInit) => Promise<Response>>>;

const json = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status });

/** Stubs fetch with a handler; every call is recorded for assertions. */
function stubFetch(handler: (url: string, method: string, body: unknown) => Response | undefined): FetchMock {
  const fetchMock = vi.fn(async (url: string, init?: RequestInit) => {
    const method = init?.method ?? "GET";
    const body = init?.body ? JSON.parse(String(init.body)) : undefined;
    return handler(url, method, body) ?? json({ error: "not-found", message: "no" }, 404);
  });
  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

/** The calls made with method to url. */
const callsTo = (fetchMock: FetchMock, method: string, url: string) =>
  fetchMock.mock.calls.filter(([u, init]) => u === url && (init?.method ?? "GET") === method);

const bodyOf = (fetchMock: FetchMock, method: string, url: string) => {
  const [call] = callsTo(fetchMock, method, url);
  return call?.[1]?.body ? JSON.parse(String(call[1].body)) : undefined;
};

let confirmSpy: ReturnType<typeof vi.fn>;

beforeEach(() => {
  // No screen may fall back to the native blocking dialog.
  confirmSpy = vi.fn(() => true);
  vi.stubGlobal("confirm", confirmSpy);
});

afterEach(() => {
  expect(confirmSpy).not.toHaveBeenCalled();
  cleanup();
  vi.unstubAllGlobals();
});

function hubWith(status: ClientStatus, over: Partial<HubState> = {}, clientOver: Partial<ClientInfo> = {}): HubState {
  return {
    ...initialHubState,
    connected: true,
    hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
    clients: [client({ status, repoName: "tehomio/tevel", mode: "standalone", ...clientOver })],
    states: { c1: repoState() },
    ...over,
  };
}

function renderRepo(status: ClientStatus, tab: RepoTab, over: Partial<HubState> = {}, clientOver: Partial<ClientInfo> = {}) {
  return render(
    <HubContext.Provider value={hubWith(status, over, clientOver)}>
      <RepoPage clientId="c1" tab={tab} />
    </HubContext.Provider>,
  );
}

function stateWith(edit: (s: RepoState) => void): RepoState {
  const s = repoState();
  edit(s);
  return s;
}

describe("RepoPage", () => {
  it("renders a live client's friendly name and in-progress runs with an attach link", () => {
    renderRepo("CLIENT_STATUS_LIVE", "");

    expect(screen.getByRole("heading", { level: 1 }).textContent).toContain("tehomio/tevel");
    expect(screen.getByText("Build the thing")).toBeTruthy();
    const attach = screen.getByRole("link", { name: "Attach" });
    expect(attach.getAttribute("href")).toBe("/terminals/c1/m1/t1");
  });

  it("marks the current section tab and counts what waits on a person", () => {
    renderRepo("CLIENT_STATUS_LIVE", "questions");

    const nav = screen.getByRole("navigation", { name: "Repository sections" });
    const current = within(nav).getByRole("link", { name: /Questions & research/ });
    expect(current.getAttribute("aria-current")).toBe("page");
    expect(current.textContent).toContain("1");
    expect(within(nav).getByRole("link", { name: "Backlog" }).getAttribute("href")).toBe("/repos/c1/backlog");
  });

  it("renders a stale client read-only with its actions disabled", () => {
    renderRepo("CLIENT_STATUS_STALE", "questions");

    expect(screen.getByText(/This client is stale/)).toBeTruthy();
    expect(screen.getByText("Ship it?")).toBeTruthy();
    expect((screen.getByRole("button", { name: "Answer" }) as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByLabelText("Answer to q1") as HTMLTextAreaElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: "yes" }) as HTMLButtonElement).disabled).toBe(true);
  });

  it("answers a question on a live client by posting to the hub", async () => {
    const fetchMock = stubFetch(() => new Response(null, { status: 204 }));
    renderRepo("CLIENT_STATUS_LIVE", "questions");

    fireEvent.click(screen.getByRole("button", { name: "yes" }));
    fireEvent.click(screen.getByRole("button", { name: "Answer" }));

    await waitFor(() => expect(screen.getByText("Answer sent.")).toBeTruthy());
    expect(bodyOf(fetchMock, "POST", "/api/v1/clients/c1/answers")).toEqual({ run: "r1", questionId: "q1", text: "yes" });
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Accessible confirmation dialogs for destructive Hub UI actions
  it("forgets a stale client from its banner only after confirming in the dialog", async () => {
    const fetchMock = stubFetch((url, method) =>
      url === "/api/v1/clients/c1" && method === "DELETE" ? new Response(null, { status: 204 }) : undefined,
    );
    renderRepo("CLIENT_STATUS_STALE", "");

    fireEvent.click(screen.getByRole("button", { name: "Forget tehomio/tevel" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Forget tehomio/tevel?" });
    expect(fetchMock).not.toHaveBeenCalled();

    fireEvent.click(within(dialog).getByRole("button", { name: "Forget client" }));
    await waitFor(() => expect(callsTo(fetchMock, "DELETE", "/api/v1/clients/c1")).toHaveLength(1));
  });
});

describe("Active work controls", () => {
  const exhausted = run({
    run: "r7",
    bead: "tevel-x9",
    title: "Flaky release gate",
    kind: "exhausted",
    reason: "3 attempts failed",
    pane: "%7",
  });
  const withAttention = { states: { c1: stateWith((s) => (s.board!.fleet!.attention = [exhausted])) } };

  it("shows each attention run's severity and reason", () => {
    renderRepo("CLIENT_STATUS_LIVE", "", withAttention);

    const attention = screen.getByRole("region", { name: /Needs attention/ });
    expect(within(attention).getByText("exhausted")).toBeTruthy();
    expect(within(attention).getByText("3 attempts failed")).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  it("clears an exhausted run with the operator's reason after confirmation", async () => {
    const fetchMock = stubFetch((url) => (url === "/api/v1/clients/c1/clear-exhausted" ? json({ cleared: true }) : undefined));
    renderRepo("CLIENT_STATUS_LIVE", "", withAttention);

    fireEvent.click(screen.getByRole("button", { name: "Clear exhausted on tevel-x9" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.change(within(dialog).getByLabelText(/Reason/), { target: { value: "gate fixed upstream" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Clear exhausted" }));

    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(bodyOf(fetchMock, "POST", "/api/v1/clients/c1/clear-exhausted")).toEqual({
      runId: "r7",
      reason: "gate fixed upstream",
    });
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Accessible confirmation dialogs for destructive Hub UI actions
  it("kills a worker pane only once the dialog is confirmed, naming the pane", async () => {
    const fetchMock = stubFetch((url) => (url === "/api/v1/clients/c1/kill-pane" ? json({ killed: true }) : undefined));
    renderRepo("CLIENT_STATUS_LIVE", "", withAttention);

    fireEvent.click(screen.getByRole("button", { name: "Kill pane of tevel-x9" }));
    let dialog = await screen.findByRole("alertdialog", { name: /Kill the worker pane of tevel-x9/ });
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(fetchMock).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: "Kill pane of tevel-x9" }));
    dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Kill pane" }));

    await waitFor(() => expect(callsTo(fetchMock, "POST", "/api/v1/clients/c1/kill-pane")).toHaveLength(1));
    expect(bodyOf(fetchMock, "POST", "/api/v1/clients/c1/kill-pane")).toEqual({ runId: "r7", paneId: "%7" });
  });

  it("explains a client too old for the control and keeps the dialog open", async () => {
    stubFetch(() => json({ error: "unsupported", message: "kill-pane not supported" }, 501));
    renderRepo("CLIENT_STATUS_LIVE", "", withAttention);

    fireEvent.click(screen.getByRole("button", { name: "Kill pane of tevel-x9" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Kill pane" }));

    expect((await within(dialog).findByRole("alert")).textContent).toMatch(/lotan version cannot kill a worker pane/);
  });

  it("offers no client controls on a stale or worker-mode client", () => {
    renderRepo("CLIENT_STATUS_STALE", "", withAttention);
    expect(screen.queryByRole("button", { name: /Kill pane/ })).toBeNull();
    expect(screen.queryByRole("button", { name: /Clear exhausted/ })).toBeNull();
    cleanup();

    renderRepo("CLIENT_STATUS_LIVE", "", withAttention, { mode: "worker", hubRepoId: "org/app" });
    expect(screen.queryByRole("button", { name: /Kill pane/ })).toBeNull();
    expect(screen.getByRole("link", { name: /Shared drains & leases for org\/app/ }).getAttribute("href")).toBe(
      "/#hub-org/app",
    );
  });
});

describe("Closed & drains", () => {
  const inFlight = drain({
    done: false,
    closeout: { stage: "awaiting-release", prNumber: 7, prUrl: "https://gh/pr/7", detail: "waiting on the release run" },
  });
  const failed = drain({
    id: "tevel-epic2",
    rank: 1,
    done: false,
    closeout: { stage: "release-failed", detail: "release run failed", releaseRunUrl: "https://gh/run/9" },
  });
  const finished = drain({ id: "tevel-epic3", rank: 2, done: true, total: 4, closed: 3 });
  const drains = (list: DrainView[]) => ({ states: { c1: stateWith((s) => (s.board!.drains = list)) } });
  const drainsTab = () =>
    within(screen.getByRole("navigation", { name: "Repository sections" })).getByRole("link", { name: /Closed & drains/ });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Mode and drain progress
  it("renders progress, the closeout stage and its links", () => {
    renderRepo("CLIENT_STATUS_LIVE", "drains", drains([inFlight, failed, finished]));

    expect(screen.getByText("closeout: awaiting-release")).toBeTruthy();
    expect(screen.getByText("closeout: release-failed")).toBeTruthy();
    expect(screen.getByText("release run failed")).toBeTruthy();
    expect(screen.getByRole("link", { name: /PR #7/ }).getAttribute("href")).toBe("https://gh/pr/7");
    expect(screen.getByRole("link", { name: /release run/ }).getAttribute("href")).toBe("https://gh/run/9");
    expect(screen.getByRole("progressbar", { name: "tevel-epic3 progress" }).getAttribute("aria-valuetext")).toBe(
      "3 of 4 closed",
    );
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI surfaces wedged drains, post-merge beads, and `post-merge` closeout
  it("flags a wedged drain with its reason and post-merge beads, and marks the tab badge as needing attention", () => {
    const wedged = drain({
      id: "tevel-epic5",
      closed: 3,
      total: 5,
      blocked: ["tevel-b1"],
      needsHuman: ["tevel-b1"],
      postMerge: ["tevel-d1"],
      wedged: true,
      wedgedReason: "1 blocked, 1 needs-human",
    });
    renderRepo("CLIENT_STATUS_LIVE", "drains", drains([wedged]));

    expect(screen.getByText("wedged")).toBeTruthy();
    expect(screen.getByText("1 blocked, 1 needs-human")).toBeTruthy();
    expect(screen.getByText("Post-merge", { selector: "dt" }).nextElementSibling?.textContent).toBe("tevel-d1");
    expect(drainsTab().textContent).toBe("Closed & drains1 active drains, attention needed");
  });

  it("shows a standalone drain whose epic is blocked as waiting, naming its blockers, and never as wedged", () => {
    const waiting = drain({
      id: "tevel-epic6",
      workable: 0,
      waitingOn: [{ id: "tevel-epic1", title: "Release pipeline", status: "open", priority: 1 }],
      // A stray wedged flag alongside waitingOn still reads as waiting only.
      wedged: true,
      wedgedReason: "stale",
    });
    renderRepo("CLIENT_STATUS_LIVE", "drains", drains([waiting]));

    const row = screen.getByRole("progressbar", { name: "tevel-epic6 progress" }).closest("li")!;
    expect(within(row).getByText("waiting")).toBeTruthy();
    const blockers = within(row).getByRole("list", { name: "Blockers of tevel-epic6" });
    expect(within(blockers).getAllByRole("listitem").map((li) => li.textContent)).toEqual(["Release pipeline (tevel-epic1)"]);
    expect(within(row).queryByText("wedged")).toBeNull();
    expect(within(row).queryByText("stale")).toBeNull();
    expect(drainsTab().textContent).toBe("Closed & drains1 active drains");
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  it("admits a bead to a live standalone client's drains", async () => {
    const fetchMock = stubFetch((url) => (url === "/api/v1/clients/c1/drain-add" ? json({ admitted: true }) : undefined));
    renderRepo("CLIENT_STATUS_LIVE", "drains");

    fireEvent.change(screen.getByLabelText("Bead or epic id"), { target: { value: " tevel-epic4 " } });
    fireEvent.change(screen.getByLabelText(/Reason/), { target: { value: "next up" } });
    fireEvent.click(screen.getByRole("button", { name: "Add drain" }));

    expect((await screen.findByRole("status")).textContent).toContain("Admitted tevel-epic4");
    expect(bodyOf(fetchMock, "POST", "/api/v1/clients/c1/drain-add")).toEqual({ beadId: "tevel-epic4", reason: "next up" });
  });

  it("hides the drain form on a stale client", () => {
    renderRepo("CLIENT_STATUS_STALE", "drains");
    expect(screen.queryByRole("button", { name: "Add drain" })).toBeNull();
  });

  describe("on a worker-mode client", () => {
    const sharedEntry = (beadId: string, over: object = {}) => ({
      hubRepoId: "org/app", beadId, kind: "epic", rank: 0, note: "", setBy: "", setAt: "", allowed: [] as string[],
      closeout: null, closeoutFails: 0, progress: null, ...over,
    });
    const worker = { mode: "worker" as const, hubRepoId: "org/app" };
    // The worker's own journal still lists a pre-worker drain: it must not show.
    const stale = { states: { c1: stateWith((s) => (s.board!.drains = [drain({ id: "lotan-bx7m", done: false })])) } };

    function renderWorker(state: HubState) {
      const ui = (st: HubState) => (
        <HubContext.Provider value={st}>
          <RepoPage clientId="c1" tab="drains" />
        </HubContext.Provider>
      );
      const view = render(ui(state));
      return (next: HubState) => view.rerender(ui(next));
    }
    const drainsBadge = () =>
      within(screen.getByRole("navigation", { name: "Repository sections" })).getByRole("link", { name: /Closed & drains/ });

    it("shows the hub's shared drains and counts the active ones on the tab badge, refreshing on drains events", async () => {
      const shared = [
        sharedEntry("app-9", { progress: { ...drain({ id: "app-9", total: 5, closed: 2, workable: 1 }), noAuto: ["app-12"] } }),
        sharedEntry("app-8", { rank: 1, progress: drain({ id: "app-8", total: 3, closed: 3, done: true }) }),
      ];
      const fetchMock = stubFetch((url, method) =>
        url === "/api/v1/repos/org%2Fapp/drains" && method === "GET" ? json({ hubRepoId: "org/app", drains: [...shared] }) : undefined,
      );
      const state = hubWith("CLIENT_STATUS_LIVE", stale, worker);
      const rerender = renderWorker(state);

      expect(await screen.findByRole("progressbar", { name: "app-9 progress" })).toBeTruthy();
      expect(screen.getByRole("button", { name: "Allow app-12" })).toBeTruthy();
      expect(screen.queryByRole("button", { name: "Remove drain app-8" })).toBeNull();
      expect(screen.getByRole("button", { name: "Completed (1)" }).getAttribute("aria-expanded")).toBe("false");
      fireEvent.click(screen.getByRole("button", { name: "Completed (1)" }));
      expect(screen.getByRole("button", { name: "Remove drain app-8" })).toBeTruthy();
      expect(screen.queryByText("lotan-bx7m")).toBeNull();
      // app-8 is done with no closeout: only app-9 is active.
      expect(drainsBadge().textContent).toBe("Closed & drains1 active drains");
      // The local Add drain form is a standalone client's; a worker adds to the shared drains.
      expect(screen.queryByLabelText("Bead or epic id")).toBeNull();
      expect(screen.getByLabelText("Drain bead for org/app")).toBeTruthy();

      shared.push(sharedEntry("app-10", { rank: 2, progress: drain({ id: "app-10", total: 4, closed: 0, workable: 4 }) }));
      rerender({ ...state, sharedVersion: 1 });
      expect(await screen.findByRole("progressbar", { name: "app-10 progress" })).toBeTruthy();
      expect(drainsBadge().textContent).toBe("Closed & drains2 active drains");
      expect(callsTo(fetchMock, "GET", "/api/v1/repos/org%2Fapp/drains")).toHaveLength(2);
    });

    // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Mode and drain progress
    // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI surfaces wedged drains, post-merge beads, and `post-merge` closeout
    it("surfaces a wedged shared drain's reason, its bead lists and post-merge closeout links, and marks the tab badge", async () => {
      const wedged = sharedEntry("app-9", {
        closeout: { stage: "post-merge", prNumber: 12, prUrl: "https://gh/pr/12" },
        progress: drain({
          id: "app-9",
          total: 6,
          closed: 4,
          blocked: ["app-14"],
          needsHuman: ["app-14"],
          postMerge: ["app-15", "app-16"],
          wedged: true,
          wedgedReason: "app-14 blocked on a person",
        }),
      });
      stubFetch((url, method) =>
        url === "/api/v1/repos/org%2Fapp/drains" && method === "GET" ? json({ hubRepoId: "org/app", drains: [wedged] }) : undefined,
      );
      renderWorker(hubWith("CLIENT_STATUS_LIVE", stale, worker));

      expect(await screen.findByText("app-14 blocked on a person")).toBeTruthy();
      expect(screen.getByText("wedged")).toBeTruthy();
      expect(screen.getByText("closeout: post-merge")).toBeTruthy();
      expect(screen.getByRole("link", { name: /PR #12/ }).getAttribute("href")).toBe("https://gh/pr/12");
      const ids = (label: string) => screen.getByText(label, { selector: "dt" }).nextElementSibling?.textContent;
      expect(ids("Post-merge")).toBe("app-15, app-16");
      expect(ids("Blocked")).toBe("app-14");
      expect(ids("Needs human")).toBe("app-14");
      expect(drainsBadge().textContent).toBe("Closed & drains1 active drains, attention needed");
    });

    it("shows a drain whose epic is blocked as waiting, naming its blockers, and never as wedged", async () => {
      const waitingOn = [
        { id: "lotan-1k5ri", title: "Release pipeline", status: "open", priority: 1 },
        // Hub protojson emits unpopulated fields: an untitled blocker arrives with title "".
        { id: "lotan-xc5p6", title: "", status: "open", priority: 1 },
      ];
      const entries = [
        // A stray wedged flag alongside waitingOn still reads as waiting only.
        sharedEntry("app-9", {
          progress: drain({ id: "app-9", total: 4, closed: 0, workable: 0, waitingOn, wedged: true, wedgedReason: "stale" }),
        }),
        sharedEntry("app-10", { rank: 1, progress: drain({ id: "app-10", total: 3, closed: 1, workable: 2, waitingOn: [] }) }),
        sharedEntry("app-8", { rank: 2, progress: drain({ id: "app-8", total: 3, closed: 3, done: true, waitingOn }) }),
      ];
      stubFetch((url, method) =>
        url === "/api/v1/repos/org%2Fapp/drains" && method === "GET" ? json({ hubRepoId: "org/app", drains: entries }) : undefined,
      );
      renderWorker(hubWith("CLIENT_STATUS_LIVE", stale, worker));

      const blockers = within(await screen.findByRole("list", { name: "Blockers of app-9" })).getAllByRole("listitem");
      expect(blockers.map((li) => li.textContent)).toEqual(["Release pipeline (lotan-1k5ri),", "lotan-xc5p6"]);
      const row = (id: string) => screen.getByRole("progressbar", { name: `${id} progress` }).closest("li")!;
      expect(within(row("app-9")).getByText("waiting")).toBeTruthy();
      expect(within(row("app-9")).getByText("Waiting on")).toBeTruthy();
      expect(within(row("app-9")).getByText("0 workable")).toBeTruthy();
      expect(within(row("app-9")).queryByText("wedged")).toBeNull();
      expect(screen.queryByText("stale")).toBeNull();
      expect(within(row("app-10")).queryByText("waiting")).toBeNull();
      expect(screen.queryByRole("list", { name: "Blockers of app-10" })).toBeNull();

      fireEvent.click(screen.getByRole("button", { name: "Completed (1)" }));
      expect(within(row("app-8")).queryByText("waiting")).toBeNull();
      expect(screen.queryByRole("list", { name: "Blockers of app-8" })).toBeNull();
    });

    it("keeps reading a standalone client's own drain list without asking the hub", () => {
      const fetchMock = stubFetch(() => undefined);
      renderRepo("CLIENT_STATUS_LIVE", "drains", stale);

      expect(screen.getByText("lotan-bx7m")).toBeTruthy();
      expect(drainsBadge().textContent).toBe("Closed & drains1 active drains");
      expect(fetchMock.mock.calls.filter(([u]) => u.endsWith("/drains"))).toHaveLength(0);
    });
  });
});

describe("Questions & research", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart
  it("renders each research approval's findings inline", () => {
    const state = stateWith((s) => {
      s.board!.fleet!.researchApprovals = [
        {
          runId: "rr1",
          root: "tevel-r1",
          title: "Cache invalidation study",
          waitingSince: "2026-01-01T00:00:00Z",
          findings: [
            { id: "F-1", title: "Stale reads after failover", severity: "high", status: "open" },
            { id: "F-2", title: "Missing TTL on hot keys", severity: "medium", status: "open" },
          ],
        },
      ];
    });
    renderRepo("CLIENT_STATUS_LIVE", "questions", { states: { c1: state } });

    const findings = within(screen.getByRole("list", { name: "Findings for tevel-r1" })).getAllByRole("listitem");
    expect(findings).toHaveLength(2);
    expect(findings[0].textContent).toContain("F-1");
    expect(findings[0].textContent).toContain("high");
    expect(findings[0].textContent).toContain("Stale reads after failover");
    expect(findings[0].textContent).toContain("open");
    expect(findings[1].textContent).toContain("F-2");
    expect(findings[1].textContent).toContain("Missing TTL on hot keys");
  });

  it("marks admin-only pending questions with an admin only cue and omits it on routine questions", () => {
    const state = stateWith((s) => {
      s.board!.fleet!.questions = [
        {
          run: "r1",
          questionId: "q-deploy",
          question: "Approve production deploy?",
          askedBy: "lotan-deploy",
          options: ["yes", "no"],
          askedAt: "2026-01-01T00:00:00Z",
          adminOnly: true,
        },
        {
          run: "r2",
          questionId: "q-routine",
          question: "Use the cached fixture?",
          askedBy: "senior-engineer",
          options: ["yes", "no"],
          askedAt: "2026-01-01T00:01:00Z",
        },
      ];
    });
    renderRepo("CLIENT_STATUS_LIVE", "questions", { states: { c1: state } });

    const articles = screen.getAllByRole("article");
    const adminArticle = articles.find((a) => a.textContent?.includes("Approve production deploy?"))!;
    const routineArticle = articles.find((a) => a.textContent?.includes("Use the cached fixture?"))!;
    expect(adminArticle).toBeTruthy();
    expect(routineArticle).toBeTruthy();
    expect(within(adminArticle).getByText("admin only")).toBeTruthy();
    expect(within(routineArticle).queryByText("admin only")).toBeNull();
  });
});

describe("Backlog", () => {
  const backlogReply = (url: string) => {
    if (!url.startsWith("/api/v1/clients/c1/backlog")) return undefined;
    const bead = url.includes("epics_only=1")
      ? { id: "tevel-e1", title: "Top epic", status: "open", priority: 1, type: "epic", labels: [], closedAt: "" }
      : { id: "tevel-t1", title: "Matched task", status: "open", priority: 2, type: "task", labels: [], closedAt: "" };
    return json({ beads: [bead], truncated: false });
  };

  it("auto-loads top-level epics on mount, searches on submit, and reloads epics when cleared", async () => {
    const fetchMock = stubFetch((url) => backlogReply(url));

    render(<Backlog clientId="c1" live={true} />);

    await waitFor(() => expect(screen.getByText("Top epic")).toBeTruthy());
    expect(screen.getByText("Top-level epics")).toBeTruthy();
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/clients/c1/backlog?q=&limit=100&epics_only=1");

    const input = screen.getByRole("searchbox", { name: "Search the backlog" });
    fireEvent.change(input, { target: { value: "Matched" } });
    fireEvent.submit(input.closest("form")!);

    await waitFor(() => expect(screen.getByText("Matched task")).toBeTruthy());
    expect(screen.getByText("Search results")).toBeTruthy();
    expect(fetchMock.mock.calls[1][0]).toBe("/api/v1/clients/c1/backlog?q=Matched&limit=100");

    fireEvent.change(input, { target: { value: "" } });
    await waitFor(() => expect(screen.getByText("Top epic")).toBeTruthy());
    expect(screen.getByText("Top-level epics")).toBeTruthy();
    expect(fetchMock.mock.calls[2][0]).toBe("/api/v1/clients/c1/backlog?q=&limit=100&epics_only=1");
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  it("drains a backlog bead in one click on a standalone client", async () => {
    const fetchMock = stubFetch((url) =>
      url === "/api/v1/clients/c1/drain-add" ? json({ admitted: true }) : backlogReply(url),
    );
    render(<Backlog clientId="c1" live={true} />);

    fireEvent.click(await screen.findByRole("button", { name: "Drain tevel-e1" }));

    expect(await screen.findByRole("button", { name: "tevel-e1 drained" })).toBeTruthy();
    expect(bodyOf(fetchMock, "POST", "/api/v1/clients/c1/drain-add")).toEqual({ beadId: "tevel-e1" });
  });

  it("offers no quick drain on a worker-mode client", async () => {
    stubFetch((url) => backlogReply(url));
    render(<Backlog clientId="c1" live={true} standalone={false} />);

    await screen.findByText("Top epic");
    expect(screen.queryByRole("button", { name: /Drain/ })).toBeNull();
  });
});

describe("Overview", () => {
  const renderOverview = (state: HubState) =>
    render(
      <HubContext.Provider value={state}>
        <Overview />
      </HubContext.Provider>,
    );

  beforeEach(() => {
    stubFetch((url) => {
      if (url === "/api/v1/repos") return json({ repos: [] });
      if (url === "/api/v1/leases") return json({ leases: [] });
      return undefined;
    });
  });

  it("omits the Supervisors section when none are registered", () => {
    renderOverview(hubWith("CLIENT_STATUS_LIVE"));

    expect(screen.queryByRole("heading", { name: /^Supervisors/ })).toBeNull();
    expect(screen.getByRole("link", { name: "tehomio/tevel" })).toBeTruthy();
  });

  it("summarizes the fleet: live loops, running work, attention and pending input", () => {
    const busy = stateWith((s) => {
      s.board!.fleet!.attention = [run({ run: "r2", kind: "blocked" })];
    });
    renderOverview(
      hubWith("CLIENT_STATUS_LIVE", {
        clients: [
          client({ repoName: "tehomio/tevel" }),
          client({ clientId: "c2", repoName: "tehomio/old", status: "CLIENT_STATUS_STALE" }),
        ],
        states: { c1: busy, c2: repoState() },
      }),
    );

    const kpis = screen.getByRole("region", { name: "Fleet summary" });
    const value = (label: string) => within(kpis).getByText(label).closest("div")!.querySelector("dd")!.textContent;
    expect(value("Live loops")).toBe("1/2");
    expect(value("Active runs")).toBe("1");
    expect(value("Needs attention")).toBe("1");
    expect(value("Pending input")).toBe("1");
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("counts only needs-you escalations in the Needs you KPI; approvals and the digest stay neutral", () => {
    renderOverview(
      hubWith("CLIENT_STATUS_LIVE", {
        supervisors: [
          supervisor({ host: "control-01", openEscalations: 4, needsYouEscalations: 0, digestEscalations: 9, pendingApprovals: 2 }),
          supervisor({ supervisorId: "sup-2", host: "quiet-box", openEscalations: 0, parkedEscalations: 3 }),
        ],
      }),
    );

    const kpis = screen.getByRole("region", { name: "Fleet summary" });
    const kpi = (label: string) => within(kpis).getByText(label).closest("div")!.querySelectorAll("dd");
    expect(kpi("Needs you")[0].textContent).toBe("0");
    expect(kpi("Needs you")[1].textContent).toBe("nothing urgent");
    expect(kpi("Live supervisors")[1].textContent).toBe("2 approvals · 9 in digest");
    const busy = screen.getByRole("link", { name: "control-01" }).closest("article")!;
    expect(within(busy).getByText("9 in digest")).toBeTruthy();
    expect(within(busy).getByText("2 pending")).toBeTruthy();
    expect(within(busy).queryByText(/needs you|needs decision/)).toBeNull();
    const quiet = screen.getByRole("link", { name: "quiet-box" }).closest("article")!;
    expect(within(quiet).queryByText(/needs you|pending|digest/)).toBeNull();
    // Nothing needs you: no panel, and no runtime fetch.
    expect(screen.queryByRole("heading", { name: /^Needs you/ })).toBeNull();
    expect(vi.mocked(fetch).mock.calls.some(([u]) => String(u).includes("/runtime"))).toBe(false);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("shows the 2026-12-24 failing disk first with impact and action, fetched from the runtime", async () => {
    const { escalations, recentlyClosed } = replayEscalations();
    const fetchMock = stubFetch((url) => {
      if (url === "/api/v1/repos") return json({ repos: [] });
      if (url === "/api/v1/leases") return json({ leases: [] });
      if (url === "/api/v1/supervisors/sup-1/runtime") return json({ supervisorId: "sup-1", escalations, recentlyClosed });
      return undefined;
    });
    renderOverview(hubWith("CLIENT_STATUS_LIVE", { supervisors: [replaySupervisor()] }));

    const kpis = screen.getByRole("region", { name: "Fleet summary" });
    const kpi = within(kpis).getByText("Needs you").closest("div")!.querySelectorAll("dd");
    expect(kpi[0].textContent).toBe("1");
    expect(kpi[1].textContent).toBe("incident or decision, act now");

    const panel = screen.getByRole("heading", { name: /^Needs you/ }).closest("section")!;
    const card = await within(panel).findByRole("article", { name: "Disk scsi2 is failing in pool leviathan" });
    expect(within(panel).getAllByRole("article")).toHaveLength(1);
    expect(within(card).getByText("sev1")).toBeTruthy();
    expect(within(card).getByText("Pool leviathan has lost redundancy: one more disk failure loses its data.")).toBeTruthy();
    expect(within(within(card).getByRole("list", { name: "Classes at risk" })).getAllByRole("listitem").map((li) => li.textContent)).toEqual([
      "redundancy",
      "data",
    ]);
    expect(within(card).getByText("Do this")).toBeTruthy();
    expect(within(card).getByText("Replace disk scsi2 in pool leviathan.")).toBeTruthy();
    expect(within(card).getByRole("link", { name: "Respond on arinn-desktop" }).getAttribute("href")).toBe("/supervisors/sup-1");
    // The digest never shows on the Overview.
    expect(within(panel).queryByText("Bouncer design needs a direction")).toBeNull();
    // The Needs you panel comes before the Supervisors section.
    const supervisors = screen.getByRole("heading", { name: /^Supervisors/ });
    expect(panel.compareDocumentPosition(supervisors) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(callsTo(fetchMock, "GET", "/api/v1/supervisors/sup-1/runtime")).toHaveLength(1);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("renders what changed on a worsened sev1, and falls back to the count when the runtime is offline", async () => {
    stubFetch((url) => {
      if (url === "/api/v1/repos") return json({ repos: [] });
      if (url === "/api/v1/leases") return json({ leases: [] });
      if (url === "/api/v1/supervisors/sup-1/runtime") {
        return json({
          supervisorId: "sup-1",
          escalations: [sev1Escalation({ whatChanged: "condition 1->2; at risk +data", answer: "Replacement is on the way" })],
        });
      }
      if (url === "/api/v1/supervisors/sup-2/runtime") return json({ error: "supervisor-offline", message: "offline" }, 409);
      return undefined;
    });
    renderOverview(
      hubWith("CLIENT_STATUS_LIVE", {
        supervisors: [replaySupervisor(), supervisor({ supervisorId: "sup-2", host: "far-box", needsYouEscalations: 2 })],
      }),
    );

    const panel = screen.getByRole("heading", { name: /^Needs you/ }).closest("section")!;
    expect(screen.getByRole("heading", { name: /^Needs you/ }).textContent).toContain("3");
    const card = await within(panel).findByRole("article", { name: "Disk scsi2 is failing in pool leviathan" });
    expect(card.textContent).toContain("What changed: condition 1->2; at risk +data");
    expect(card.textContent).toContain("Earlier you said: Replacement is on the way");
    const offline = await within(panel).findByRole("article", { name: "Needs you on far-box" });
    await waitFor(() => expect(offline.textContent).toContain("2 escalations on far-box"));
    expect(within(offline).getByText("2 needs you")).toBeTruthy();
    expect(within(offline).queryByText(/^sev1$/i)).toBeNull();
    expect(within(offline).getByRole("link", { name: "Respond on far-box" })).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("shows non-sev1 owner decisions in Needs you with Decision needed badge alongside sev1 alerts, omitting empty At risk", async () => {
    stubFetch((url) => {
      if (url === "/api/v1/repos") return json({ repos: [] });
      if (url === "/api/v1/leases") return json({ leases: [] });
      if (url === "/api/v1/supervisors/sup-1/runtime") {
        return json({
          supervisorId: "sup-1",
          escalations: [sev1Escalation(), ownerDecisionEscalation()],
        });
      }
      return undefined;
    });
    renderOverview(
      hubWith("CLIENT_STATUS_LIVE", {
        supervisors: [replaySupervisor({ needsYouEscalations: 2 })],
      }),
    );

    const panel = screen.getByRole("heading", { name: /^Needs you/ }).closest("section")!;
    const qCard = await within(panel).findByRole("article", { name: "Approve $15 model run budget for skill eval?" });
    expect(within(panel).getAllByRole("article")).toHaveLength(2);
    expect(within(qCard).getByText("Decision needed")).toBeTruthy();
    expect(within(qCard).queryByText(/^sev1$/i)).toBeNull();
    expect(within(qCard).queryByText("At risk")).toBeNull();
    expect(within(qCard).queryByText("Not stated yet.")).toBeNull();
    expect(within(qCard).getByText("Reply with an owner decision.")).toBeTruthy();

    const sev1Card = within(panel).getByRole("article", { name: "Disk scsi2 is failing in pool leviathan" });
    expect(within(sev1Card).getByText("sev1")).toBeTruthy();
    expect(within(sev1Card).queryByText("Decision needed")).toBeNull();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub UI excludes `triaging` escalations from operator attention badges
  it("excludes triaging and parked escalations from Overview attention hints and cards", () => {
    renderOverview(
      hubWith("CLIENT_STATUS_LIVE", {
        supervisors: [supervisor({ openEscalations: 0, parkedEscalations: 1, triagingEscalations: 2 })],
      }),
    );

    const kpis = screen.getByRole("region", { name: "Fleet summary" });
    expect(within(kpis).getByText("nothing urgent")).toBeTruthy();
    expect(within(kpis).getByText("all quiet")).toBeTruthy();
    expect(screen.queryByText(/needs decision|needs you/)).toBeNull();
  });

  it("renders the Supervisor card with a 3-segment Attach link when its client is live", () => {
    renderOverview(
      hubWith("CLIENT_STATUS_LIVE", {
        supervisors: [supervisor({ terminalMachine: "", terminalClientId: "c1", terminalId: "term-1" })],
      }),
    );

    expect(screen.getByRole("heading", { name: /^Supervisors/ })).toBeTruthy();
    expect(screen.getByText("watching 2 repos")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Attach" }).getAttribute("href")).toBe("/terminals/c1/local/term-1");
    expect(screen.getByRole("link", { name: "box" }).getAttribute("href")).toBe("/supervisors/sup-1");
  });

  it("omits the Supervisor Attach link when the terminal client is stale", () => {
    renderOverview(
      hubWith("CLIENT_STATUS_STALE", {
        supervisors: [supervisor({ terminalClientId: "c1", terminalId: "term-1" })],
      }),
    );

    expect(screen.getByRole("heading", { name: /^Supervisors/ })).toBeTruthy();
    expect(screen.queryByRole("link", { name: "Attach" })).toBeNull();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Accessible confirmation dialogs for destructive Hub UI actions
  it("forgets a stale loop through the confirmation dialog and offers no Forget on live ones", async () => {
    const fetchMock = stubFetch((url, method) => {
      if (url === "/api/v1/repos") return json({ repos: [] });
      if (url === "/api/v1/leases") return json({ leases: [] });
      if (url === "/api/v1/clients/c2" && method === "DELETE") return new Response(null, { status: 204 });
      return undefined;
    });
    renderOverview(
      hubWith("CLIENT_STATUS_LIVE", {
        clients: [
          client({ repoName: "tehomio/tevel" }),
          client({ clientId: "c2", repoName: "tehomio/old", status: "CLIENT_STATUS_STALE" }),
        ],
      }),
    );

    expect(screen.queryByRole("button", { name: "Forget tehomio/tevel" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Forget tehomio/old" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Forget tehomio/old?" });
    expect(callsTo(fetchMock, "DELETE", "/api/v1/clients/c2")).toHaveLength(0);

    fireEvent.click(within(dialog).getByRole("button", { name: "Forget client" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(callsTo(fetchMock, "DELETE", "/api/v1/clients/c2")).toHaveLength(1);
  });

  it("keeps the dialog open with an explanation when the loop reconnected", async () => {
    stubFetch((url, method) => {
      if (url === "/api/v1/repos") return json({ repos: [] });
      if (url === "/api/v1/leases") return json({ leases: [] });
      if (url === "/api/v1/clients/c1" && method === "DELETE") return json({ error: "client-live", message: "live" }, 409);
      return undefined;
    });
    renderOverview(hubWith("CLIENT_STATUS_STALE"));

    fireEvent.click(screen.getByRole("button", { name: "Forget tehomio/tevel" }));
    const dialog = await screen.findByRole("alertdialog");
    fireEvent.click(within(dialog).getByRole("button", { name: "Forget client" }));

    expect((await within(dialog).findByRole("alert")).textContent).toMatch(/reconnected/);
  });

  it("excludes degraded supervisors from the Live supervisors KPI, shows the degraded count in its hint, and renders degraded status and reason on cards", () => {
    const reason = "session recycle loop: 3 consecutive sessions recycled within 10m0s without completing a wake";
    renderOverview(
      hubWith("CLIENT_STATUS_LIVE", {
        supervisors: [
          supervisor({ supervisorId: "sup-live", host: "live-box", status: "SUPERVISOR_STATUS_LIVE", pendingApprovals: 1 }),
          supervisor({
            supervisorId: "sup-deg",
            host: "degraded-box",
            status: "SUPERVISOR_STATUS_DEGRADED",
            managedRuntime: true,
            degradedReason: reason,
          }),
          supervisor({ supervisorId: "sup-stale", host: "stale-box", status: "SUPERVISOR_STATUS_STALE" }),
        ],
      }),
    );

    const kpis = screen.getByRole("region", { name: "Fleet summary" });
    const kpi = (label: string) => within(kpis).getByText(label).closest("div")!.querySelectorAll("dd");
    expect(kpi("Live supervisors")[0].textContent).toBe("1/3");
    expect(kpi("Live supervisors")[1].textContent).toBe("1 degraded · 1 approval");

    const liveCard = screen.getByRole("link", { name: "live-box" }).closest("article")!;
    expect(within(liveCard).getByText("live")).toBeTruthy();

    const degCard = screen.getByRole("link", { name: "degraded-box" }).closest("article")!;
    expect(within(degCard).getByText("degraded")).toBeTruthy();
    expect(within(degCard).queryByText("stale")).toBeNull();
    expect(within(degCard).getByText(reason)).toBeTruthy();

    const staleCard = screen.getByRole("link", { name: "stale-box" }).closest("article")!;
    expect(within(staleCard).getByText("stale")).toBeTruthy();
  });
});

describe("CommandPalette", () => {
  it("labels degraded supervisors as degraded instead of stale while keeping live and stale hints unchanged", () => {
    render(
      <HubContext.Provider
        value={hubWith("CLIENT_STATUS_LIVE", {
          supervisors: [
            supervisor({ supervisorId: "sup-live", host: "live-box", status: "SUPERVISOR_STATUS_LIVE" }),
            supervisor({ supervisorId: "sup-deg", host: "degraded-box", status: "SUPERVISOR_STATUS_DEGRADED" }),
            supervisor({ supervisorId: "sup-stale", host: "stale-box", status: "SUPERVISOR_STATUS_STALE" }),
          ],
        })}
      >
        <CommandPalette open onOpenChange={() => {}} onSignOut={() => {}} />
      </HubContext.Provider>,
    );

    const group = screen.getByRole("group", { name: "Supervisors" });
    const liveOpt = within(group).getByRole("option", { name: /live-box/ });
    expect(liveOpt.textContent).toContain("sup-live");
    expect(liveOpt.textContent).not.toContain("stale");
    expect(liveOpt.textContent).not.toContain("degraded");

    const degOpt = within(group).getByRole("option", { name: /degraded-box/ });
    expect(degOpt.textContent).toContain("sup-deg · degraded");
    expect(degOpt.textContent).not.toContain("stale");

    const staleOpt = within(group).getByRole("option", { name: /stale-box/ });
    expect(staleOpt.textContent).toContain("sup-stale · stale");
  });
});

describe("Overview shared repositories", () => {
  const repo = {
    hubRepoId: "org/app", repoName: "org/app", doltHost: "dolt", doltPort: 3306, doltDatabase: "app", doltPrefix: "",
    gitRemoteUrl: "", defaultBranch: "main", configOverride: false, updatedAt: "2026-01-01T00:00:00Z", tracker: { ok: true, error: "" },
  };
  const lease = {
    leaseId: "l1", hubRepoId: "org/app", beadId: "app-1", workerClientId: "w1", workerSessionId: "s", fencingToken: 2,
    state: "active", workflow: "build", targetBranch: "", drainEpic: "", claimedAt: "2026-01-01T00:00:00Z",
    expiresAt: "2026-01-01T00:05:00Z", updatedAt: "2026-01-01T00:00:00Z", releaseReason: "",
  };
  const worker = client({
    clientId: "w1", host: "mac-1", mode: "worker", hubRepoId: "org/app", freeSlots: 1, activeLeases: 1,
    capabilities: { harnesses: ["claude"], providers: [], models: [], os: "darwin", arch: "arm64", tags: ["xcode"], maxSlots: 2 },
  });
  const entry = (over: object = {}) => ({
    hubRepoId: "org/app", beadId: "app-9", kind: "epic", rank: 0, note: "", setBy: "", setAt: "", allowed: [] as string[],
    closeout: null, closeoutFails: 0, progress: null, ...over,
  });

  /** A hub whose drains list the test mutates; repos, leases and actions are answered from it. */
  function sharedHub(drains: ReturnType<typeof entry>[]) {
    return stubFetch((url, method, body) => {
      if (url === "/api/v1/repos") return json({ repos: [repo] });
      if (url === "/api/v1/leases") return json({ leases: [lease] });
      if (url === "/api/v1/repos/org%2Fapp/drains" && method === "GET") return json({ hubRepoId: "org/app", drains });
      if (url === "/api/v1/repos/org%2Fapp/drains" && method === "POST") {
        drains.push(entry({ beadId: (body as { beadId: string }).beadId }));
        return json({}, 201);
      }
      const allow = /^\/api\/v1\/repos\/org%2Fapp\/drains\/([^/]+)\/allow$/.exec(url);
      if (allow && method === "POST") {
        drains[0].allowed = [...drains[0].allowed, decodeURIComponent(allow[1])];
        return json(drains[0]);
      }
      if (url === "/api/v1/leases/l1/abort" && method === "POST") return json({ ...lease, state: "aborted" });
      return undefined;
    });
  }

  const renderShared = () =>
    render(
      <HubContext.Provider value={{ ...hubWith("CLIENT_STATUS_LIVE"), clients: [worker] }}>
        <Overview />
      </HubContext.Provider>,
    );

  // @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Hub dispatch HTTP+SSE API and dashboard views
  it("groups drains, leases and workers by hub repo and adds a drain", async () => {
    const fetchMock = sharedHub([]);
    renderShared();

    expect(await screen.findByText("No shared drain: nothing is dispatched for this repository.")).toBeTruthy();
    expect(screen.getByText("app-1")).toBeTruthy();
    expect(screen.getByText("1 free / 2 · 1 leased")).toBeTruthy();
    expect(screen.getByText("xcode")).toBeTruthy();
    expect(screen.getByText("darwin/arm64")).toBeTruthy();

    fireEvent.change(screen.getByLabelText("Drain bead for org/app"), { target: { value: "app-9" } });
    fireEvent.click(screen.getByRole("button", { name: "Add drain" }));
    expect(await screen.findByText("app-9")).toBeTruthy();
    expect(bodyOf(fetchMock, "POST", "/api/v1/repos/org%2Fapp/drains")).toEqual({ beadId: "app-9", note: "" });
  });

  // @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Hub dispatch HTTP+SSE API and dashboard views
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Accessible confirmation dialogs for destructive Hub UI actions
  it("aborts a lease with a reason only after confirming in the dialog", async () => {
    const fetchMock = sharedHub([]);
    renderShared();

    fireEvent.click(await screen.findByRole("button", { name: "Abort lease on app-1" }));
    const dialog = await screen.findByRole("alertdialog", { name: /Abort the lease on app-1/ });
    expect(callsTo(fetchMock, "POST", "/api/v1/leases/l1/abort")).toHaveLength(0);

    fireEvent.change(within(dialog).getByLabelText(/Reason/), { target: { value: "wrong worker" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Abort lease" }));
    await waitFor(() => expect(callsTo(fetchMock, "POST", "/api/v1/leases/l1/abort")).toHaveLength(1));
    expect(bodyOf(fetchMock, "POST", "/api/v1/leases/l1/abort")).toEqual({ reason: "wrong worker" });
  });

  it("counts a worker card's drains from its shared drains, not its local journal", async () => {
    const progress = drain({ id: "app-9", total: 5, closed: 2, workable: 1 });
    sharedHub([entry({ progress })]);
    const local = stateWith((st) => (st.board!.drains = [drain({ id: "lotan-bx7m" }), drain({ id: "lotan-bx7n" })]));
    render(
      <HubContext.Provider value={{ ...hubWith("CLIENT_STATUS_LIVE"), clients: [worker], states: { w1: local } }}>
        <Overview />
      </HubContext.Provider>,
    );

    const stat = () => screen.getByText("Drains", { selector: "dt" }).nextElementSibling?.textContent;
    expect(stat()).toBe("–not loaded");
    await screen.findByRole("progressbar", { name: "app-9 progress" });
    expect(stat()).toBe("1");
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  it("allows a no-auto bead on a shared drain and refreshes the drains list", async () => {
    const progress = { ...drain({ id: "app-9", total: 5, closed: 2, workable: 1 }), noAuto: ["app-12"] };
    const fetchMock = sharedHub([entry({ progress })]);
    renderShared();

    fireEvent.click(await screen.findByRole("button", { name: "Allow app-12" }));

    await waitFor(() => expect(screen.queryByRole("button", { name: "Allow app-12" })).toBeNull());
    expect(callsTo(fetchMock, "POST", "/api/v1/repos/org%2Fapp/drains/app-12/allow")).toHaveLength(1);
    expect(callsTo(fetchMock, "GET", "/api/v1/repos/org%2Fapp/drains").length).toBeGreaterThan(1);
    expect(screen.getByText("Allowed:")).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Mode and drain progress
  it("shows active shared drains by default and collapses done drains behind a Completed toggle", async () => {
    const active = entry({
      beadId: "app-active",
      progress: drain({ id: "app-active", title: "Still running", total: 2, closed: 1, workable: 1, done: false }),
    });
    const closingOut = entry({
      beadId: "app-closeout",
      kind: "epic",
      closeout: { stage: "pr-open", prUrl: "", prNumber: 0, releasePrUrl: "", releasePrNumber: 0, tag: "", detail: "" },
      progress: drain({ id: "app-closeout", title: "Awaiting PR merge", total: 2, closed: 2, workable: 0, done: true }),
    });
    const completed = entry({
      beadId: "app-done",
      kind: "bead",
      progress: drain({ id: "app-done", title: "Already closed", total: 1, closed: 1, workable: 0, done: true }),
    });
    sharedHub([active, closingOut, completed]);
    renderShared();

    expect(await screen.findByText("app-active")).toBeTruthy();
    expect(screen.getByText("app-closeout")).toBeTruthy();
    expect(screen.queryByText("app-done")).toBeNull();

    const toggle = screen.getByRole("button", { name: "Completed (1)" });
    expect(toggle.getAttribute("aria-expanded")).toBe("false");

    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    expect(screen.getByText("app-done")).toBeTruthy();

    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    expect(screen.queryByText("app-done")).toBeNull();
  });
});

describe("Watcher runner separation", () => {
  const tevelRepo = {
    hubRepoId: "tehomio/tevel",
    repoName: "tehomio/tevel",
    doltHost: "dolt",
    doltPort: 3306,
    doltDatabase: "tevel",
    doltPrefix: "",
    gitRemoteUrl: "",
    defaultBranch: "main",
    configOverride: false,
    updatedAt: "2026-01-01T00:00:00Z",
    tracker: { ok: true, error: "" },
  };
  const tevelWorker = client({
    clientId: "w-tevel",
    repoName: "tehomio/tevel",
    repoKey: "tehomio/tevel",
    repoRoot: "/work/tevel",
    host: "build-01",
    mode: "worker",
    hubRepoId: "tehomio/tevel",
    freeSlots: 2,
    activeLeases: 1,
    capabilities: { harnesses: ["claude"], providers: [], models: [], os: "linux", arch: "amd64", tags: ["gpu"], maxSlots: 3 },
  });
  const liveRunner = client({
    clientId: "wr-tevel",
    repoName: "tehomio/tevel",
    repoKey: "tehomio/tevel",
    repoRoot: "",
    host: "lotan-watcher-runner-7d9f8",
    clientVersion: "0.25.0",
    mode: "watcher-runner",
    freeSlots: 0,
    activeLeases: 0,
    hubRepoId: "",
    capabilities: { harnesses: [], providers: [], models: [], os: "linux", arch: "amd64", tags: ["in-cluster"], maxSlots: 0 },
  });
  const staleRunner = client({
    clientId: "wr-stale",
    repoName: "tehomio/lotan",
    repoKey: "tehomio/lotan",
    repoRoot: "",
    host: "lotan-watcher-runner-old",
    clientVersion: "0.24.0",
    status: "CLIENT_STATUS_STALE",
    mode: "watcher-runner",
    freeSlots: 0,
    activeLeases: 0,
    hubRepoId: "",
  });

  const mixedState = (over: Partial<HubState> = {}): HubState => ({
    ...initialHubState,
    connected: true,
    hub: { serverVersion: "0.25.0", minVersion: "0.20.0", staleAfter: "30s" },
    clients: [tevelWorker, liveRunner, staleRunner],
    states: { "w-tevel": repoState() },
    ...over,
  });

  it("separates watcher runners from KPIs, shared repo workers, and registered loops on Overview", async () => {
    const fetchMock = stubFetch((url, method) => {
      if (url === "/api/v1/repos") return json({ repos: [tevelRepo] });
      if (url === "/api/v1/leases") return json({ leases: [] });
      if (url === "/api/v1/repos/tehomio%2Ftevel/drains") return json({ hubRepoId: "tehomio/tevel", drains: [] });
      if (url === "/api/v1/watcher/runners") {
        return json({
          runners: [
            {
              clientId: "wr-tevel",
              mode: "watcher-runner",
              repoName: "tehomio/tevel",
              host: "lotan-watcher-runner-7d9f8",
              plugins: ["http", "k8s"],
              tags: ["in-cluster", "eu-west"],
              maxConcurrent: 4,
              activeJobs: 1,
              connectedAt: "2026-01-01T00:00:00Z",
            },
          ],
        });
      }
      if (url === "/api/v1/clients/wr-stale" && method === "DELETE") return new Response(null, { status: 204 });
      return undefined;
    });

    render(
      <HubContext.Provider value={mixedState()}>
        <Overview />
      </HubContext.Provider>,
    );

    // Header and Fleet summary KPI count only the 1 build loop, not the 2 watcher runners.
    expect(screen.getByText(/1 registered loop · 0 supervisors · 2 watcher runners/)).toBeTruthy();
    const kpis = screen.getByRole("region", { name: "Fleet summary" });
    const liveLoops = within(kpis).getByText("Live loops").closest("div")!.querySelector("dd")!.textContent;
    expect(liveLoops).toBe("1/1");

    // Shared repository lists only the 1 build worker and its slot counts, never the watcher runner.
    const sharedCard = await screen.findByRole("article", { name: /tehomio\/tevel/ });
    expect(within(sharedCard).getByText("Workers (1)")).toBeTruthy();
    expect(within(sharedCard).getByText("2 free / 3 · 1 leased")).toBeTruthy();
    expect(within(sharedCard).queryByText("lotan-watcher-runner-7d9f8")).toBeNull();

    // Registered loops shows only the lone tehomio/tevel build loop (clean label, no host disambiguation).
    const loopsSection = screen.getByRole("heading", { name: /^Registered loops/ }).closest("section")!;
    expect(within(loopsSection).getByRole("heading", { name: /^Registered loops/ }).textContent).toContain("1");
    expect(within(loopsSection).getAllByRole("article")).toHaveLength(1);
    expect(within(loopsSection).getByRole("link", { name: "tehomio/tevel" })).toBeTruthy();
    expect(within(loopsSection).queryByText("lotan-watcher-runner-7d9f8")).toBeNull();

    // Dedicated Watcher runners section renders both runners with host, status, repo scope, tags/capabilities and stale Forget.
    const runnersSection = screen.getByRole("heading", { name: /^Watcher runners/ }).closest("section")!;
    expect(within(runnersSection).getByRole("heading", { name: /^Watcher runners/ }).textContent).toContain("2");
    const liveCard = within(runnersSection).getByRole("article", { name: "Watcher runner lotan-watcher-runner-7d9f8" });
    expect(within(liveCard).getByText("live")).toBeTruthy();
    expect(within(liveCard).getByText("tehomio/tevel")).toBeTruthy();
    expect(within(liveCard).getByText("in-cluster")).toBeTruthy();
    expect(within(liveCard).getByText("linux/amd64")).toBeTruthy();
    expect(await within(liveCard).findByText("eu-west")).toBeTruthy();
    expect(within(liveCard).getByText("http")).toBeTruthy();
    expect(within(liveCard).getByText("1 active / 4 max")).toBeTruthy();
    expect(within(liveCard).queryByRole("button", { name: /^Forget/ })).toBeNull();

    const staleCard = within(runnersSection).getByRole("article", { name: "Watcher runner lotan-watcher-runner-old" });
    expect(within(staleCard).getByText("stale")).toBeTruthy();
    expect(within(staleCard).getByText("tehomio/lotan")).toBeTruthy();
    fireEvent.click(within(staleCard).getByRole("button", { name: "Forget lotan-watcher-runner-old" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Forget lotan-watcher-runner-old?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Forget client" }));
    await waitFor(() => expect(callsTo(fetchMock, "DELETE", "/api/v1/clients/wr-stale")).toHaveLength(1));
  });

  it("defensively excludes watcher runners passed directly into WorkerList", () => {
    render(<WorkerList workers={[tevelWorker, liveRunner]} />);

    expect(screen.getByRole("link", { name: "build-01" })).toBeTruthy();
    expect(screen.queryByText("lotan-watcher-runner-7d9f8")).toBeNull();
  });

  it("keeps watcher runners out of the Sidebar Repositories list and CommandPalette Repositories group", () => {
    render(
      <HubContext.Provider value={mixedState()}>
        <AppShell onSignOut={async () => {}}>
          <p>content</p>
        </AppShell>
      </HubContext.Provider>,
    );

    const sidebar = screen.getByRole("complementary", { name: "Sidebar" });
    const repoSection = within(sidebar).getByRole("heading", { name: "Repositories" }).closest("section")!;
    expect(within(repoSection).getAllByRole("link", { name: /tehomio\/tevel/ })).toHaveLength(1);
    expect(within(repoSection).queryByText("lotan-watcher-runner-7d9f8")).toBeNull();
    const runnerLink = within(sidebar).getByRole("link", { name: /Watcher runners/ });
    expect(runnerLink.getAttribute("href")).toBe("/#watcher-runners");
    expect(runnerLink.textContent).toContain("1/2");

    cleanup();
    render(
      <HubContext.Provider value={mixedState()}>
        <CommandPalette open onOpenChange={() => {}} onSignOut={() => {}} />
      </HubContext.Provider>,
    );

    const repoGroup = screen.getByRole("group", { name: "Repositories" });
    expect(within(repoGroup).getAllByRole("option")).toHaveLength(1);
    expect(within(repoGroup).getByRole("option", { name: /tehomio\/tevel/ })).toBeTruthy();

    const runnerGroup = screen.getByRole("group", { name: "Watcher runners" });
    expect(within(runnerGroup).getAllByRole("option")).toHaveLength(2);
    expect(within(runnerGroup).getByRole("option", { name: /lotan-watcher-runner-7d9f8/ })).toBeTruthy();
  });

  it("excludes watcher runners from Terminals and renders a dedicated info view on direct RepoPage navigation", () => {
    const fetchMock = stubFetch((url) =>
      url === "/api/v1/clients/w-tevel/terminals" ? json({ machines: [] }) : undefined,
    );

    render(
      <HubContext.Provider value={mixedState()}>
        <Terminals />
      </HubContext.Provider>,
    );

    expect(screen.getByRole("heading", { name: "tehomio/tevel" })).toBeTruthy();
    expect(screen.queryByText("lotan-watcher-runner-7d9f8")).toBeNull();
    expect(callsTo(fetchMock, "GET", "/api/v1/clients/wr-tevel/terminals")).toHaveLength(0);

    cleanup();
    render(
      <HubContext.Provider value={mixedState()}>
        <RepoPage clientId="wr-tevel" tab="" />
      </HubContext.Provider>,
    );

    expect(screen.getByRole("heading", { level: 1 }).textContent).toContain("lotan-watcher-runner-7d9f8");
    expect(screen.getByText(/dedicated watcher runner scoped to/i)).toBeTruthy();
    expect(screen.getByRole("link", { name: "View all watcher runners on Overview" }).getAttribute("href")).toBe(
      "/#watcher-runners",
    );
    expect(screen.getByRole("link", { name: "Open tehomio/tevel build loop" }).getAttribute("href")).toBe(
      "/repos/w-tevel",
    );
  });
});

describe("AppShell Supervisors badge", () => {
  const renderShell = (state: HubState) =>
    render(
      <HubContext.Provider value={state}>
        <AppShell onSignOut={async () => {}}>
          <p>content</p>
        </AppShell>
      </HubContext.Provider>,
    );
  const supervisorsLinks = () => screen.getAllByRole("link", { name: /^Supervisors/ });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("counts only needs-you escalations, never questions, approvals, open, digest or parked ones", () => {
    renderShell(
      hubWith("CLIENT_STATUS_LIVE", {
        supervisors: [replaySupervisor({ parkedEscalations: 5 })],
      }),
    );
    // The live client still has a worker question; the replay has 10 approvals and 9 digest items.
    for (const link of supervisorsLinks()) expect(link.textContent).toContain("1 escalation needs you");
  });

  it("shows no badge while nothing needs you", () => {
    renderShell(hubWith("CLIENT_STATUS_LIVE", { supervisors: [supervisor({ openEscalations: 3, pendingApprovals: 2 })] }));
    for (const link of supervisorsLinks()) expect(link.textContent).toBe("Supervisors");
  });
});

describe("Ago", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart
  it("renders a relative time and updates periodically as time advances", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-05-01T12:00:10Z"));

    const { container } = render(<Ago iso="2026-05-01T12:00:00Z" />);
    const time = container.querySelector("time")!;
    expect(time.getAttribute("dateTime")).toBe("2026-05-01T12:00:00Z");
    expect(time.textContent).toBe("10s ago");

    act(() => {
      vi.advanceTimersByTime(15_000);
    });
    expect(time.textContent).toBe("25s ago");

    act(() => {
      vi.advanceTimersByTime(45_000);
    });
    expect(time.textContent).toBe("1m ago");
  });
});
