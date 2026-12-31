import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { retryPolicy } from "../src/api";
import { HubContext, initialHubState, type HubState } from "../src/hub";
import { MarkdownMessage } from "../src/components/MarkdownMessage";
import {
  SupervisorScreen,
  Supervisors,
  type SupervisorTab,
} from "../src/screens/Supervisors";
import {
  client,
  drain,
  escalation,
  exhaustedState,
  ownerDecisionEscalation,
  parkedEscalation,
  replayEscalations,
  replaySupervisor,
  repoState,
  sev1Escalation,
  supervisor,
  triagingEscalation,
} from "./fixtures";
import type { DrainView, SupervisorEvent, SupervisorRuntimeState } from "../src/types";

class FakeEventSource {
  static instances: FakeEventSource[] = [];
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  closed = false;
  private listeners = new Map<string, ((m: MessageEvent<string>) => void)[]>();
  constructor(readonly url: string) {
    FakeEventSource.instances.push(this);
  }
  addEventListener(name: string, fn: (m: MessageEvent<string>) => void) {
    this.listeners.set(name, [...(this.listeners.get(name) ?? []), fn]);
  }
  close() {
    this.closed = true;
  }
  emit(name: string, data: unknown) {
    for (const fn of this.listeners.get(name) ?? []) fn({ data: JSON.stringify(data) } as MessageEvent<string>);
  }
}

const runtime = (over: Partial<SupervisorRuntimeState> = {}): SupervisorRuntimeState => ({
  supervisorId: "sup-1",
  updatedAt: "2026-01-01T00:00:00Z",
  sessionGeneration: 3,
  pluginFingerprint: "abc",
  recyclePending: false,
  recycleReason: "",
  activeTurn: false,
  context: { estimatedTokens: 5000, trimHighTokens: 10000, trimTargetTokens: 6000, trimCount: 2, lastTrimAt: "" },
  activeSkills: ["supervisor-deploy"],
  activePlugins: [{ name: "notifier", version: "1.0.0", enabled: true }],
  inFlightSubagents: [
    {
      id: "sub-9",
      kind: "deploy",
      repo: "tehomio/tevel",
      target: "tevel-abc",
      persona: "deployer",
      startedAt: "2026-01-01T00:00:00Z",
      status: "running",
    },
  ],
  pendingApprovals: [
    {
      id: "ap-1",
      kind: "deploy",
      repo: "tehomio/tevel",
      summary: "Deploy v1.2.3",
      details: "",
      createdAt: "2026-01-01T00:00:00Z",
    },
  ],
  resetCounters: {},
  lastStatusSnapshot: { generatedAt: "2026-01-01T00:00:00Z", summaryText: "all quiet", instances: [] },
  ...over,
});

const event = (over: Partial<SupervisorEvent>): SupervisorEvent => ({
  kind: "SUPERVISOR_EVENT_KIND_UNSPECIFIED",
  at: "2026-01-01T00:00:00Z",
  text: "",
  wakeReason: "",
  toolName: "",
  recyclePending: false,
  recycleReason: "",
  approval: null,
  context: null,
  statusSnapshot: null,
  ...over,
});

const hubWith = (over: Partial<HubState> = {}): HubState => ({
  ...initialHubState,
  connected: true,
  hub: { serverVersion: "dev", minVersion: "0.0.0", staleAfter: "30s" },
  supervisors: [supervisor({ managedRuntime: true })],
  ...over,
});

function renderScreen(hub: HubState = hubWith(), tab: SupervisorTab = "drains") {
  render(
    <HubContext.Provider value={hub}>
      <SupervisorScreen supervisorId="sup-1" tab={tab} />
    </HubContext.Provider>,
  );
  const es = FakeEventSource.instances[0];
  return { es, push: (name: string, data: unknown) => act(() => es.emit(name, data)) };
}

function openTab(name: RegExp) {
  const tab = screen.getByRole("tab", { name });
  fireEvent.mouseDown(tab);
  fireEvent.click(tab);
}

beforeEach(() => {
  FakeEventSource.instances = [];
  vi.stubGlobal("EventSource", FakeEventSource);
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("SupervisorScreen", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Native Supervisor screen in `hubui`
  it("renders the snapshot and folds live events into chat, approvals and the meter", () => {
    const { es, push } = renderScreen();
    expect(es.url).toBe("/api/v1/supervisors/sup-1/events");

    push("snapshot", runtime());
    expect(screen.getByRole("meter", { name: "Context tokens" }).getAttribute("aria-valuenow")).toBe("5000");
    expect(screen.getByText("Deploy v1.2.3")).toBeTruthy();
    expect(screen.getByText("supervisor-deploy")).toBeTruthy();
    expect(screen.getByText("notifier")).toBeTruthy();
    expect(screen.getByText("sub-9")).toBeTruthy();
    expect(screen.getByText("all quiet")).toBeTruthy();
    expect(screen.getByText(/0 drains/)).toBeTruthy();

    push("event", event({ kind: "SUPERVISOR_EVENT_KIND_WAKE", wakeReason: "pr merged" }));
    push("event", event({ kind: "SUPERVISOR_EVENT_KIND_CHAT_DELTA", text: "Hello " }));
    push("event", event({ kind: "SUPERVISOR_EVENT_KIND_CHAT_DELTA", text: "world" }));
    // Unread activity accumulates while on the default Drains tab and clears once Chat & wakes is opened.
    expect(screen.getByRole("tab", { name: /Chat & wakes/ }).textContent).toContain("2");
    openTab(/Chat & wakes/);
    expect(screen.getByRole("tab", { name: /Chat & wakes/ }).textContent).not.toContain("2");
    expect(screen.getByText("pr merged")).toBeTruthy();
    expect(screen.getByText("Hello world")).toBeTruthy();

    push("event", event({ kind: "SUPERVISOR_EVENT_KIND_MESSAGE_END", text: "Hello world." }));
    expect(screen.getByText("Hello world.")).toBeTruthy();
    expect(screen.queryByText("Hello world")).toBeNull();

    // Returning to Drains keeps previously read messages cleared, then counts only new activity.
    openTab(/Drains/);
    expect(screen.getByRole("tab", { name: /Chat & wakes/ }).textContent).toBe("Chat & wakes");
    push("event", event({ kind: "SUPERVISOR_EVENT_KIND_WAKE", wakeReason: "new wake" }));
    expect(screen.getByRole("tab", { name: /Chat & wakes/ }).textContent).toContain("1");
    openTab(/Chat & wakes/);

    push(
      "event",
      event({
        kind: "SUPERVISOR_EVENT_KIND_CONTEXT_METER",
        context: { estimatedTokens: 9000, trimHighTokens: 10000, trimTargetTokens: 6000, trimCount: 2, lastTrimAt: "" },
      }),
    );
    expect(screen.getByRole("meter", { name: "Context tokens" }).getAttribute("aria-valuenow")).toBe("9000");

    push(
      "event",
      event({ kind: "SUPERVISOR_EVENT_KIND_APPROVAL_RESOLVED", approval: runtime().pendingApprovals[0] }),
    );
    expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Native Supervisor screen in `hubui`
  it("posts an approval decision with its note", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    const { push } = renderScreen();
    push("snapshot", runtime());

    fireEvent.change(screen.getByLabelText("Note for ap-1"), { target: { value: "ship it" } });
    fireEvent.click(screen.getByRole("button", { name: "Approve" }));

    await waitFor(() => expect(fetchMock).toHaveBeenCalled());
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/v1/supervisors/sup-1/approvals/ap-1");
    expect(JSON.parse(String(init?.body))).toEqual({
      verdict: "SUPERVISOR_APPROVAL_VERDICT_APPROVED",
      note: "ship it",
    });
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Native Supervisor screen in `hubui`
  it("sends a message and a control action", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    const { push } = renderScreen(hubWith(), "chat");
    push("snapshot", runtime());

    fireEvent.change(screen.getByLabelText("Message to supervisor"), { target: { value: "status?" } });
    fireEvent.click(screen.getByRole("button", { name: "Send" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/supervisors/sup-1/messages");
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toEqual({ text: "status?" });

    fireEvent.click(screen.getByRole("button", { name: "Trim context" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    expect(fetchMock.mock.calls[1][0]).toBe("/api/v1/supervisors/sup-1/control");
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toEqual({ action: "trim" });
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Native Supervisor screen in `hubui`
  // @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Hub self-release control action and deploy blast-radius approval cards
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Accessible confirmation dialogs for destructive Hub UI actions
  it.each([
    ["Recycle session", "Recycle session", "recycle"],
    ["Self-release", "Trigger self-release", "self_release"],
  ])("sends %s only after confirming in a dialog, never window.confirm", async (trigger, confirmLabel, action) => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    const confirm = vi.fn(() => true);
    vi.stubGlobal("confirm", confirm);
    const { push } = renderScreen();
    push("snapshot", runtime());

    fireEvent.click(screen.getByRole("button", { name: trigger }));
    fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(fetchMock).not.toHaveBeenCalled();

    fireEvent.click(screen.getByRole("button", { name: trigger }));
    fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: confirmLabel }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/supervisors/sup-1/control");
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toEqual({ action });
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(confirm).not.toHaveBeenCalled();
  });

  // @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Hub self-release control action and deploy blast-radius approval cards
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart
  it("shows the deploy callout and matches from JSON details, and raw text otherwise", () => {
    const { push } = renderScreen();
    push(
      "snapshot",
      runtime({
        pendingApprovals: [
          {
            id: "ap-2",
            kind: "deploy",
            repo: "tehomio/tevel",
            summary: "Deploy v2",
            details: JSON.stringify({ dangerous: true, matches: ["migrations/001.sql"], callout: "Touches schema" }),
            createdAt: "2026-01-01T00:00:00Z",
          },
          {
            id: "ap-3",
            kind: "deploy",
            repo: "tehomio/tevel",
            summary: "Deploy v3",
            details: "plain notes here",
            createdAt: "2026-01-01T00:00:00Z",
          },
          {
            id: "ap-5",
            kind: "deploy",
            repo: "tehomio/tevel",
            summary: "Deploy v5",
            details: JSON.stringify({ dangerous: false, matches: [], callout: "Docs only" }),
            createdAt: "2026-01-01T00:00:00Z",
          },
        ],
      }),
    );

    // Only the dangerous deploy carries the danger badge.
    expect(screen.getAllByText("dangerous")).toHaveLength(1);
    expect(within(screen.getByRole("article", { name: "Deploy v2" })).getByText("dangerous")).toBeTruthy();
    expect(screen.getByText("Docs only")).toBeTruthy();
    expect(screen.getByText("Touches schema")).toBeTruthy();
    expect(screen.getByText("migrations/001.sql")).toBeTruthy();
    expect(screen.getByText("plain notes here")).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/hub-api-and-auth/spec.md#Hub self-release control action and deploy blast-radius approval cards
  it("shows a deploy card's bead, epic, labels, files and description before the decision buttons", () => {
    const { push } = renderScreen();
    push(
      "snapshot",
      runtime({
        pendingApprovals: [
          {
            id: "ap-4",
            kind: "deploy",
            repo: "tehomio/tevel",
            summary: "Deploy tevel-d1: roll out",
            details: JSON.stringify({
              dangerous: true,
              matches: ["infra/terraform/prod/main.tf"],
              callout: "Touches prod terraform",
              bead: "tevel-d1",
              title: "Roll out the ingress change to prod",
              epic: { id: "tevel-e1", title: "Ingress rework" },
              labels: ["deploy", "infra"],
              description: "Apply the terraform root\n- run the probe",
              files: ["infra/terraform/prod"],
            }),
            createdAt: "2026-01-01T00:00:00Z",
          },
        ],
      }),
    );

    expect(screen.getByText("dangerous")).toBeTruthy();
    expect(screen.getByText("Touches prod terraform")).toBeTruthy();
    expect(screen.getByText("infra/terraform/prod/main.tf")).toBeTruthy();
    expect(screen.getByText(/Roll out the ingress change to prod/)).toBeTruthy();
    expect(screen.getByText("tevel-e1")).toBeTruthy();
    expect(screen.getByText(/Ingress rework/)).toBeTruthy();
    expect(screen.getByText("infra")).toBeTruthy();
    expect(screen.getByText("infra/terraform/prod")).toBeTruthy();
    const description = screen.getByLabelText("Deploy description");
    expect(description.textContent).toBe("Apply the terraform root\n- run the probe");
    const approve = screen.getByRole("button", { name: "Approve" });
    expect(description.compareDocumentPosition(approve) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

  it("disables commands while the runtime is not connected", () => {
    const { push } = renderScreen(hubWith({ supervisors: [supervisor({ managedRuntime: false })] }), "chat");
    push("snapshot", runtime());

    expect(screen.getByText(/runtime is not connected/)).toBeTruthy();
    expect((screen.getByRole("button", { name: "Approve" }) as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: "Wake" }) as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByLabelText("Message to supervisor") as HTMLTextAreaElement).disabled).toBe(true);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart
  it("lists pending worker questions across managed repos and answers via the client endpoint", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    const other = repoState();
    other.board!.fleet!.questions = [
      { run: "r9", questionId: "q9", question: "Deploy to prod?", askedBy: "deployer", options: [], askedAt: "" },
    ];
    const { push } = renderScreen(
      hubWith({
        clients: [
          client({ clientId: "c1", repoName: "tehomio/tevel" }),
          client({ clientId: "c2", repoName: "tehomio/other" }),
        ],
        states: { c1: repoState(), c2: other },
        supervisors: [supervisor({ managedRuntime: true, managedRepos: ["tehomio/tevel"] })],
      }),
    );
    push("snapshot", runtime());

    // Scoped to the managed repo: c2 (live, unmanaged) is left out.
    expect(screen.getByRole("heading", { name: /Active questions/ }).textContent).toContain("1");
    const section = screen.getByRole("heading", { name: /Active questions/ }).closest("section")!;
    expect(within(section).getByText("tehomio/tevel")).toBeTruthy();
    expect(screen.getByText("Ship it?")).toBeTruthy();
    expect(screen.queryByText("Deploy to prod?")).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "yes" }));
    fireEvent.click(screen.getByRole("button", { name: "Answer" }));
    await waitFor(() => expect(screen.getByText("Answer sent.")).toBeTruthy());
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/v1/clients/c1/answers");
    expect(JSON.parse(String(init?.body))).toEqual({ run: "r1", questionId: "q1", text: "yes" });
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart
  it("renders chat replies as Markdown without injecting HTML or unsafe links", () => {
    const { push } = renderScreen(hubWith(), "chat");
    push("snapshot", runtime());
    push(
      "event",
      event({
        kind: "SUPERVISOR_EVENT_KIND_MESSAGE_END",
        text: "**Merged** [PR 12](https://github.com/tehomio/tevel/pull/12)\n<img src=x onerror=alert(1)> [run](javascript:alert(1))",
      }),
    );

    const chat = screen.getByRole("log", { name: "Supervisor chat" });
    expect(within(chat).getByText("Merged").tagName).toBe("STRONG");
    expect(within(chat).getByRole("link", { name: /PR 12/ }).getAttribute("href")).toBe(
      "https://github.com/tehomio/tevel/pull/12",
    );
    expect(chat.querySelector("img")).toBeNull();
    expect(chat.textContent).toContain("<img src=x onerror=alert(1)>");
    expect(within(chat).queryByRole("link", { name: "run" })).toBeNull();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  it("deletes a stale supervisor after confirmation and returns to the list", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    window.history.replaceState(null, "", "/supervisors/sup-1");
    renderScreen(hubWith({ supervisors: [supervisor({ status: "SUPERVISOR_STATUS_STALE" })] }));

    fireEvent.click(screen.getByRole("button", { name: "Delete supervisor box" }));
    const dialog = screen.getByRole("alertdialog", { name: "Delete supervisor box?" });
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete supervisor" }));

    await waitFor(() => expect(window.location.pathname).toBe("/supervisors"));
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/v1/supervisors/sup-1");
    expect(init?.method).toBe("DELETE");
  });

  it("renders a degraded supervisor workstation with a degraded pill, reason banner, enabled controls and no Delete", () => {
    const reason = "session recycle loop: 3 consecutive sessions recycled within 10m0s without completing a wake";
    const { push } = renderScreen(
      hubWith({
        supervisors: [
          supervisor({
            status: "SUPERVISOR_STATUS_DEGRADED",
            managedRuntime: true,
            degradedReason: reason,
          }),
        ],
      }),
    );
    push("snapshot", runtime({ degraded: true, degradedReason: reason }));

    const heading = screen.getByRole("heading", { level: 1 });
    expect(within(heading).getByText("degraded")).toBeTruthy();
    expect(within(heading).queryByText("live")).toBeNull();
    expect(within(heading).queryByText("stale")).toBeNull();
    expect(screen.getByText(reason)).toBeTruthy();
    expect(screen.queryByRole("button", { name: /Delete supervisor/ })).toBeNull();
    expect((screen.getByRole("button", { name: "Wake" }) as HTMLButtonElement).disabled).toBe(false);
  });

  it("switching supervisors drops the previous one's chat, approvals and draft", () => {
    const hub = hubWith({
      supervisors: [supervisor({ managedRuntime: true }), supervisor({ supervisorId: "sup-2", managedRuntime: true })],
    });
    const view = (id: string) => (
      <HubContext.Provider value={hub}>
        <SupervisorScreen supervisorId={id} tab="chat" />
      </HubContext.Provider>
    );
    const { rerender } = render(view("sup-1"));
    const first = FakeEventSource.instances[0];
    act(() => {
      first.emit("snapshot", runtime());
      first.emit("event", event({ kind: "SUPERVISOR_EVENT_KIND_MESSAGE_END", text: "sup-1 secret" }));
    });
    fireEvent.change(screen.getByLabelText("Message to supervisor"), { target: { value: "draft for sup-1" } });
    expect(screen.getByText("sup-1 secret")).toBeTruthy();
    expect(screen.getByRole("button", { name: "Approve" })).toBeTruthy();

    rerender(view("sup-2"));
    expect(first.closed).toBe(true);
    expect(FakeEventSource.instances.at(-1)?.url).toBe("/api/v1/supervisors/sup-2/events");
    expect(screen.queryByText("sup-1 secret")).toBeNull();
    expect(screen.queryByText("Deploy v1.2.3")).toBeNull();
    expect(screen.queryByRole("button", { name: "Approve" })).toBeNull();
    expect((screen.getByLabelText("Message to supervisor") as HTMLTextAreaElement).value).toBe("");
  });

  it("reports an unregistered supervisor without fetching worker drains", () => {
    const fetchMock = vi.fn();
    vi.stubGlobal("fetch", fetchMock);
    renderScreen(
      hubWith({
        supervisors: [],
        clients: [client({ clientId: "w1", mode: "worker", hubRepoId: "tehomio/lotan" })],
      }),
    );
    expect(screen.getByText("This supervisor is not registered with the hub.")).toBeTruthy();
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("shows live active drains grouped by managed repo with per-epic completion %, filtering done drains", () => {
    const tevel = repoState();
    tevel.board!.drains = [
      drain({ id: "tevel-e1", title: "Ingress rework", closed: 5, total: 8, rank: 0, done: false }),
      drain({ id: "tevel-e2", title: "Cookie rotation", closed: 1, total: 4, rank: 1, done: false }),
      drain({ id: "tevel-done", title: "Finished epic", closed: 3, total: 3, rank: 2, done: true }),
    ];
    const lotan = repoState();
    lotan.board!.drains = [
      drain({
        id: "lotan-e3",
        title: "Release closeout",
        closed: 4,
        total: 4,
        rank: 0,
        done: true,
        closeout: { stage: "release-failed", detail: "tag push rejected" },
      }),
      drain({
        id: "lotan-e4",
        title: "Pending release PR",
        closed: 2,
        total: 2,
        rank: 1,
        done: true,
        closeout: { stage: "awaiting-release-pr" },
      }),
    ];
    const shachar = repoState();
    const other = repoState();
    other.board!.drains = [drain({ id: "other-e9", title: "Unmanaged epic", closed: 1, total: 2, done: false })];

    renderScreen(
      hubWith({
        clients: [
          client({ clientId: "c1", repoName: "tehomio/tevel" }),
          client({ clientId: "c2", repoName: "tehomio/lotan" }),
          client({ clientId: "c3", repoName: "tehomio/shachar" }),
          client({ clientId: "c4", repoName: "tehomio/other" }),
        ],
        states: { c1: tevel, c2: lotan, c3: shachar, c4: other },
        supervisors: [
          supervisor({ managedRuntime: true, managedRepos: ["tehomio/tevel", "tehomio/lotan", "tehomio/shachar"] }),
        ],
      }),
    );

    const panel = screen.getByRole("heading", { name: /^Active drains/ }).closest("section")!;
    expect(within(panel).getByRole("link", { name: "Open drains for tehomio/tevel" }).getAttribute("href")).toBe(
      "/repos/c1/drains",
    );
    expect(within(panel).getByText("Ingress rework")).toBeTruthy();
    expect(within(panel).getByText("63%")).toBeTruthy();
    expect(within(panel).getByText("5/8")).toBeTruthy();
    expect(within(panel).getByRole("progressbar", { name: "tevel-e1 Ingress rework progress" }).getAttribute("aria-valuetext")).toBe(
      "5 of 8 closed (63%)",
    );
    expect(within(panel).getByText("25%")).toBeTruthy();
    expect(within(panel).getByText("Release closeout")).toBeTruthy();
    expect(within(panel).getByText("release failed")).toBeTruthy();
    expect(within(panel).getByText("Pending release PR")).toBeTruthy();
    expect(within(panel).getByText("awaiting release PR")).toBeTruthy();
    expect(within(panel).getByText("No active drains")).toBeTruthy();
    expect(within(panel).getByText("67% overall")).toBeTruthy();
    // Completed drains without closeout and unmanaged repos are excluded.
    expect(within(panel).queryByText("Finished epic")).toBeNull();
    expect(within(panel).queryByText("Unmanaged epic")).toBeNull();
  });

  it("loads and deduplicates shared drains for worker-mode repos and handles partial tracker failures", async () => {
    const fetchMock = vi.fn(async (url: string) => {
      if (url === "/api/v1/repos") {
        return Response.json({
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
              updatedAt: "",
              tracker: { ok: false, error: "dolt timeout" },
            },
          ],
        });
      }
      if (url === "/api/v1/repos/tehomio%2Flotan/drains") {
        return Response.json({
          hubRepoId: "tehomio/lotan",
          drains: [
            {
              hubRepoId: "tehomio/lotan",
              beadId: "lotan-e4",
              kind: "epic",
              rank: 0,
              note: "",
              setBy: "",
              setAt: "",
              allowed: [],
              closeout: null,
              closeoutFails: 0,
              progress: drain({ id: "lotan-e4", title: "Lease fencing", closed: 3, total: 4, done: false }),
            },
            {
              hubRepoId: "tehomio/lotan",
              beadId: "lotan-e5",
              kind: "epic",
              rank: 1,
              note: "",
              setBy: "",
              setAt: "",
              allowed: [],
              closeout: null,
              closeoutFails: 0,
              progress: null,
            },
          ],
        });
      }
      return new Response(null, { status: 404 });
    });
    vi.stubGlobal("fetch", fetchMock);

    renderScreen(
      hubWith({
        clients: [
          client({ clientId: "w1", host: "box-a", mode: "worker", hubRepoId: "tehomio/lotan", repoName: "tehomio/lotan" }),
          client({ clientId: "w2", host: "box-b", mode: "worker", hubRepoId: "tehomio/lotan", repoName: "tehomio/lotan" }),
        ],
        supervisors: [supervisor({ managedRuntime: true, managedRepos: ["tehomio/lotan"] })],
      }),
    );

    await waitFor(() => expect(screen.getByText("Lease fencing")).toBeTruthy());
    expect(screen.getByText("75%")).toBeTruthy();
    expect(screen.getByText("lotan-e5")).toBeTruthy();
    expect(screen.getByText("no tracker read")).toBeTruthy();
    expect(screen.getByText("tracker down")).toBeTruthy();
    expect(screen.getByRole("link", { name: "Open drains for tehomio/lotan" }).getAttribute("href")).toBe(
      "/#hub-tehomio/lotan",
    );
    // Deduplicated across the two workers: one /repos call + one /drains call.
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it("falls back to snapshot drains for local-only repos, deduplicates live/done Hub drains, and preserves chat draft across tab switches", () => {
    const tevel = repoState();
    tevel.board!.drains = [
      drain({ id: "tevel-live", title: "Live Hub epic", closed: 3, total: 4, done: false }),
      drain({ id: "tevel-just-finished", title: "Just finished on Hub", closed: 2, total: 2, done: true }),
    ];
    const { es, push } = renderScreen(
      hubWith({
        clients: [client({ clientId: "c1", repoName: "tehomio/tevel" })],
        states: { c1: tevel },
        supervisors: [supervisor({ managedRuntime: true, managedRepos: ["tehomio/tevel"] })],
      }),
    );
    push(
      "snapshot",
      runtime({
        lastStatusSnapshot: {
          generatedAt: "2026-01-01T00:00:00Z",
          summaryText: "local-repo: 1 drains, 0 running, 0 attention, 0 questions",
          instances: [
            // Overlapping live drain and stale snapshot of a drain already done on the Hub must not duplicate/resurrect.
            drain({ id: "tevel-live", title: "Stale live epic", closed: 1, total: 4, done: false }),
            drain({ id: "tevel-just-finished", title: "Just finished on Hub", closed: 1, total: 2, done: false }),
            drain({ id: "local-e1", title: "Offline local epic", closed: 2, total: 5, done: false }),
            drain({ id: "local-done", title: "Already done", closed: 2, total: 2, done: true }),
          ],
        },
      }),
    );

    const activePanel = () => screen.getByRole("heading", { name: /^Active drains/ }).closest("section")!;
    expect(within(activePanel()).getAllByText("tevel-live")).toHaveLength(1);
    expect(within(activePanel()).getByText("Live Hub epic")).toBeTruthy();
    expect(within(activePanel()).queryByText("Just finished on Hub")).toBeNull();
    expect(within(activePanel()).getByText("Offline local epic")).toBeTruthy();
    expect(within(activePanel()).getByText("40%")).toBeTruthy();
    expect(within(activePanel()).queryByText("Already done")).toBeNull();

    // Switching tabs keeps the single SSE connection open, unmounts/remounts panels cleanly, and retains composer drafts.
    openTab(/Chat & wakes/);
    fireEvent.change(screen.getByLabelText("Message to supervisor"), { target: { value: "hold deploy" } });
    openTab(/Drains/);
    expect(screen.queryByLabelText("Message to supervisor")).toBeNull();
    expect(within(activePanel()).getByText("Offline local epic")).toBeTruthy();
    openTab(/Chat & wakes/);
    expect((screen.getByLabelText("Message to supervisor") as HTMLTextAreaElement).value).toBe("hold deploy");
    expect(FakeEventSource.instances).toHaveLength(1);
    expect(es.closed).toBe(false);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI surfaces wedged drains, post-merge beads, and `post-merge` closeout
  it("flags wedged drains with a readable reason and counts post-merge beads across worker, standalone and snapshot drains", async () => {
    const hubEntry = (beadId: string, progress: DrainView) => ({
      hubRepoId: "tehomio/lotan", beadId, kind: "epic", rank: 0, note: "", setBy: "", setAt: "", allowed: [],
      closeout: null, closeoutFails: 0, progress,
    });
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (url === "/api/v1/repos") return Response.json({ repos: [] });
        if (url === "/api/v1/repos/tehomio%2Flotan/drains") {
          return Response.json({
            hubRepoId: "tehomio/lotan",
            drains: [
              hubEntry(
                "lotan-e4",
                drain({ id: "lotan-e4", title: "Lease fencing", closed: 3, total: 5, wedged: true, wedgedReason: "lotan-e4.2 needs a person" }),
              ),
            ],
          });
        }
        return new Response(null, { status: 404 });
      }),
    );
    const tevel = repoState();
    tevel.board!.drains = [
      drain({ id: "tevel-e1", title: "Ingress rework", closed: 2, total: 4, postMerge: ["tevel-d1", "tevel-d2"] }),
      // An older client may leave wedged set on a done drain; it is not wedged.
      drain({ id: "tevel-e2", title: "Closing out", closed: 2, total: 2, done: true, wedged: true, closeout: { stage: "post-merge" } }),
    ];
    const { push } = renderScreen(
      hubWith({
        clients: [
          client({ clientId: "c1", repoName: "tehomio/tevel" }),
          client({ clientId: "w1", mode: "worker", hubRepoId: "tehomio/lotan", repoName: "tehomio/lotan" }),
        ],
        states: { c1: tevel },
        supervisors: [supervisor({ managedRuntime: true, managedRepos: ["tehomio/tevel", "tehomio/lotan"] })],
      }),
    );
    push(
      "snapshot",
      runtime({
        lastStatusSnapshot: {
          generatedAt: "2026-01-01T00:00:00Z",
          summaryText: "",
          instances: [drain({ id: "local-e1", title: "Offline local epic", wedged: true, postMerge: ["local-d1"] })],
        },
      }),
    );

    const panel = screen.getByRole("heading", { name: /^Active drains/ }).closest("section")!;
    const row = (title: string) => within(panel).getByText(title).closest("li")!;
    await waitFor(() => expect(within(panel).getByText("Lease fencing")).toBeTruthy());
    expect(within(row("Lease fencing")).getByText("wedged")).toBeTruthy();
    expect(within(row("Lease fencing")).getByText("lotan-e4.2 needs a person")).toBeTruthy();
    expect(within(row("Ingress rework")).getByText("2 post-merge")).toBeTruthy();
    expect(within(row("Ingress rework")).queryByText("wedged")).toBeNull();
    expect(within(row("Closing out")).getByText("post-merge")).toBeTruthy();
    expect(within(row("Closing out")).queryByText("wedged")).toBeNull();
    expect(within(row("Offline local epic")).getByText("wedged")).toBeTruthy();
    expect(within(row("Offline local epic")).getByText("1 post-merge")).toBeTruthy();
  });

  it("refreshes worker drains on sharedVersion bumps, isolates worker fetch failures from standalone repos and retries them", async () => {
    const defaultDelays = retryPolicy.delaysMs;
    retryPolicy.delaysMs = [0, 0, 0];
    onTestFinished(() => {
      retryPolicy.delaysMs = defaultDelays;
    });
    let closed = 1;
    let fail = false;
    const fetchMock = vi.fn(async (url: string) => {
      if (fail) return Response.json({ error: "unavailable", message: "hub busy" }, { status: 503 });
      if (url === "/api/v1/repos") {
        return Response.json({ repos: [] });
      }
      if (url === "/api/v1/repos/tehomio%2Flotan/drains") {
        return Response.json({
          hubRepoId: "tehomio/lotan",
          drains: [
            {
              hubRepoId: "tehomio/lotan",
              beadId: "lotan-e4",
              kind: "epic",
              rank: 0,
              note: "",
              setBy: "",
              setAt: "",
              allowed: [],
              closeout: null,
              closeoutFails: 0,
              progress: drain({ id: "lotan-e4", title: "Lease fencing", closed, total: 4, done: false }),
            },
          ],
        });
      }
      return new Response(null, { status: 404 });
    });
    vi.stubGlobal("fetch", fetchMock);

    const standaloneState = repoState();
    standaloneState.board!.drains = [drain({ id: "tevel-e1", title: "Standalone epic", closed: 2, total: 4, done: false })];
    const makeHub = (sharedVersion: number) =>
      hubWith({
        sharedVersion,
        clients: [
          client({ clientId: "c1", repoName: "tehomio/tevel" }),
          client({ clientId: "w1", mode: "worker", hubRepoId: "tehomio/lotan", repoName: "tehomio/lotan" }),
        ],
        states: { c1: standaloneState },
        supervisors: [supervisor({ managedRuntime: true, managedRepos: ["tehomio/tevel", "tehomio/lotan"] })],
      });

    const { rerender } = render(
      <HubContext.Provider value={makeHub(0)}>
        <SupervisorScreen supervisorId="sup-1" />
      </HubContext.Provider>,
    );
    await waitFor(() => expect(screen.getByText("25%")).toBeTruthy());

    closed = 3;
    rerender(
      <HubContext.Provider value={makeHub(1)}>
        <SupervisorScreen supervisorId="sup-1" />
      </HubContext.Provider>,
    );
    await waitFor(() => expect(screen.getByText("75%")).toBeTruthy());

    fail = true;
    rerender(
      <HubContext.Provider value={makeHub(2)}>
        <SupervisorScreen supervisorId="sup-1" />
      </HubContext.Provider>,
    );
    await waitFor(() => expect(screen.getByRole("alert").textContent).toContain("hub busy"));
    expect(screen.getByText("Standalone epic")).toBeTruthy();

    fail = false;
    closed = 2;
    fireEvent.click(screen.getByRole("button", { name: "Retry loading shared drains" }));
    await waitFor(() => expect(screen.getByText("50%")).toBeTruthy());
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("isolates one failing worker repo drain fetch so healthy worker repos still render", async () => {
    const fetchMock = vi.fn(async (url: string) => {
      if (url === "/api/v1/repos") return Response.json({ repos: [] });
      if (url === "/api/v1/repos/tehomio%2Fgood/drains") {
        return Response.json({
          hubRepoId: "tehomio/good",
          drains: [
            {
              hubRepoId: "tehomio/good",
              beadId: "good-e1",
              kind: "epic",
              rank: 0,
              note: "",
              setBy: "",
              setAt: "",
              allowed: [],
              closeout: null,
              closeoutFails: 0,
              progress: drain({ id: "good-e1", title: "Healthy worker epic", closed: 1, total: 2, done: false }),
            },
          ],
        });
      }
      if (url === "/api/v1/repos/tehomio%2Fbad/drains") {
        return Response.json({ error: "not-found", message: "repo removed" }, { status: 404 });
      }
      return new Response(null, { status: 404 });
    });
    vi.stubGlobal("fetch", fetchMock);

    renderScreen(
      hubWith({
        clients: [
          client({ clientId: "w1", mode: "worker", hubRepoId: "tehomio/good", repoName: "tehomio/good" }),
          client({ clientId: "w2", mode: "worker", hubRepoId: "tehomio/bad", repoName: "tehomio/bad" }),
        ],
        supervisors: [supervisor({ managedRuntime: true, managedRepos: ["tehomio/good", "tehomio/bad"] })],
      }),
    );

    await waitFor(() => expect(screen.getByText("Healthy worker epic")).toBeTruthy());
    expect(screen.getByText("50%")).toBeTruthy();
    expect(screen.getByRole("alert").textContent).toContain("tehomio/bad");
  });
});

describe("Needs you", () => {
  const ok = () => new Response(null, { status: 204 });
  const stubFetch = (impl: (url: string, init?: RequestInit) => Response | Promise<Response> = ok) => {
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => impl(url, init));
    vi.stubGlobal("fetch", fetchMock);
    return fetchMock;
  };
  const exhaustedHub = (over: Partial<HubState> = {}) =>
    hubWith({
      clients: [client({ clientId: "c1", repoName: "tehomio/tevel" })],
      states: { c1: exhaustedState("r1") },
      ...over,
    });
  const btn = (name: string) => screen.getByRole("button", { name }) as HTMLButtonElement;
  // The sev1 on an exhausted run r1 of client c1, so Clear exhaustion can apply.
  const EXHAUSTED = { clientId: "c1", runId: "r1" };

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("leads the workstation with the sev1: what happened, what is at risk and the one thing to do", () => {
    const { push } = renderScreen();
    const { escalations, recentlyClosed } = replayEscalations();
    push("snapshot", runtime({ escalations, recentlyClosed }));

    const heading = screen.getByRole("heading", { name: /^Needs you/ });
    expect(heading.textContent).toContain("1");
    // First on the page, before the primary tabs and the rail.
    const tabs = screen.getByRole("tablist", { name: "Supervisor views" });
    expect(heading.compareDocumentPosition(tabs) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

    const section = heading.closest("section")!;
    const card = within(section).getByRole("article", { name: "Disk scsi2 is failing in pool leviathan" });
    expect(within(section).getAllByRole("article")).toHaveLength(1);
    expect(within(card).getByText("sev1")).toBeTruthy();
    expect(within(card).getByText("alerts/new-alert")).toBeTruthy();
    expect(within(card).getByText("tehomio/tevel")).toBeTruthy();
    expect(within(card).getByText("truenas-scsi2")).toBeTruthy();
    expect(within(card).getByText("TrueNAS reports CRITICAL SMART errors on scsi2; the pool is degraded.")).toBeTruthy();
    expect(within(card).getByText("Pool leviathan has lost redundancy: one more disk failure loses its data.")).toBeTruthy();
    expect(
      within(within(card).getByRole("list", { name: "Classes at risk" }))
        .getAllByRole("listitem")
        .map((li) => li.textContent),
    ).toEqual(["redundancy", "data"]);
    expect(within(card).getByText("Replace disk scsi2 in pool leviathan.")).toBeTruthy();
    expect(within(card).queryByText(/What changed/)).toBeNull();
    expect(screen.getByRole("heading", { level: 1 }).textContent).toContain("1 needs you");
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("shows a sev2 owner-decision in Needs you with Decision needed badge alongside a sev1 alert", () => {
    const { push } = renderScreen();
    const questionEsc = ownerDecisionEscalation();
    const legacyEsc = sev1Escalation({ id: "esc-legacy000001", summary: "Legacy escalation without severity", severity: "", impact: "", atRisk: [] });
    push("snapshot", runtime({ escalations: [sev1Escalation(), questionEsc, legacyEsc] }));

    const section = screen.getByRole("heading", { name: /^Needs you/ }).closest("section")!;
    expect(within(section).getAllByRole("article")).toHaveLength(3);

    const qCard = within(section).getByRole("article", { name: "Approve $15 model run budget for skill eval?" });
    expect(within(qCard).getByText("Decision needed")).toBeTruthy();
    expect(within(qCard).queryByText(/^sev1$/i)).toBeNull();
    expect(within(qCard).queryByText("At risk")).toBeNull();
    expect(within(qCard).queryByText("Not stated yet.")).toBeNull();
    expect(within(qCard).getByText("Reply with an owner decision.")).toBeTruthy();

    const sev1Card = within(section).getByRole("article", { name: "Disk scsi2 is failing in pool leviathan" });
    expect(within(sev1Card).getByText("sev1")).toBeTruthy();
    expect(within(sev1Card).queryByText("Decision needed")).toBeNull();

    const legacyCard = within(section).getByRole("article", { name: "Legacy escalation without severity" });
    expect(within(legacyCard).getByText("sev1")).toBeTruthy();
    expect(within(legacyCard).getByText("Not stated yet.")).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("shows the At risk row on a non-sev1 owner decision when impact or atRisk is stated", () => {
    const { push } = renderScreen();
    const esc = ownerDecisionEscalation({
      summary: "Release run run-7 stopped at qualification: staging failed",
      impact: "Release v0.20 is blocked until staging checks pass.",
      atRisk: ["release"],
    });
    push("snapshot", runtime({ escalations: [esc] }));

    const section = screen.getByRole("heading", { name: /^Needs you/ }).closest("section")!;
    const card = within(section).getByRole("article", { name: "Release run run-7 stopped at qualification: staging failed" });
    expect(within(card).getByText("Decision needed")).toBeTruthy();
    expect(within(card).queryByText(/^sev1$/i)).toBeNull();
    expect(within(card).getByText("At risk")).toBeTruthy();
    expect(within(card).getByText("Release v0.20 is blocked until staging checks pass.")).toBeTruthy();
    expect(
      within(within(card).getByRole("list", { name: "Classes at risk" }))
        .getAllByRole("listitem")
        .map((li) => li.textContent),
    ).toEqual(["release"]);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("says what changed on a sev1 that got worse after an answer, and lists it first", () => {
    const { push } = renderScreen();
    push(
      "snapshot",
      runtime({
        escalations: [
          sev1Escalation({ id: "esc-other", summary: "Prod ingress is down" }),
          sev1Escalation({ whatChanged: "condition 1->2; at risk +data", answer: "Replacement is on the way" }),
        ],
      }),
    );
    const cards = within(screen.getByRole("heading", { name: /^Needs you/ }).closest("section")!).getAllByRole("article");
    expect(cards).toHaveLength(2);
    expect(cards[0].textContent).toContain("What changed: condition 1->2; at risk +data");
    expect(cards[0].textContent).toContain("Earlier you said: Replacement is on the way");
    expect(cards[1].textContent).toContain("Prod ingress is down");
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("attributes a reopened sev1 answer to its actor and role and marks non-admin answers information only", () => {
    const { push } = renderScreen();
    push(
      "snapshot",
      runtime({
        escalations: [
          sev1Escalation({
            id: "esc-op-reopen",
            summary: "Deploy gate escalated",
            whatChanged: "severity sev2->sev1",
            answer: "Looks fine to me",
            answeredBy: "oidc:ada",
            answerRole: "operator",
            answerInformationOnly: true,
          }),
          sev1Escalation({
            id: "esc-anon-info",
            summary: "Pool degraded again",
            whatChanged: "second disk failed",
            answer: "Checking",
            answeredBy: "",
            answerRole: "operator",
            answerInformationOnly: true,
          }),
          sev1Escalation({
            id: "esc-admin-reopen",
            summary: "Ingress flapped again",
            whatChanged: "5xx rate rose",
            answer: "Hold rollout",
            answeredBy: "oidc:boss",
            answerRole: "admin",
            answerInformationOnly: false,
          }),
        ],
      }),
    );
    const needs = screen.getByRole("heading", { name: /^Needs you/ }).closest("section")!;
    const opCard = within(needs).getByRole("article", { name: "Deploy gate escalated" });
    expect(opCard.textContent).toContain("oidc:ada");
    expect(opCard.textContent).toContain("operator");
    expect(opCard.textContent).toContain("information only");
    expect(opCard.textContent).not.toContain("Earlier you said");

    const anonInfoCard = within(needs).getByRole("article", { name: "Pool degraded again" });
    expect(anonInfoCard.textContent).toContain("Earlier answer (operator):");
    expect(anonInfoCard.textContent).toContain("information only");
    expect(anonInfoCard.textContent).not.toContain("Earlier you said");

    const adminCard = within(needs).getByRole("article", { name: "Ingress flapped again" });
    expect(adminCard.textContent).toContain("oidc:boss");
    expect(adminCard.textContent).toContain("admin");
    expect(adminCard.textContent).not.toContain("Earlier you said");
    expect(adminCard.textContent).not.toContain("information only");
  });

  it("says nothing needs you without a needs-you escalation, and with the field absent", () => {
    const { push } = renderScreen();
    expect(screen.getByText(/No runtime state yet/)).toBeTruthy();
    push("snapshot", runtime());
    expect(screen.getByText("Nothing needs you now.")).toBeTruthy();
    expect(screen.getByRole("heading", { level: 1 }).textContent).not.toContain("needs you");
    push("snapshot", runtime({ escalations: [escalation({ severity: "sev2" })] }));
    expect(screen.getByText(/Nothing needs you now\. The rest is in the digest/)).toBeTruthy();
    expect(screen.getByRole("heading", { name: /^Needs you/ }).textContent).toContain("0");
  });

  it("says what is not known yet, and renders a flowless kind bare", () => {
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [sev1Escalation({ diagnosis: "", flow: "", kind: "scope-fork", impact: "", atRisk: [], recommendation: "", suggestedAction: "" })] }));
    expect(screen.getByText("scope-fork")).toBeTruthy();
    expect(screen.queryByText("/scope-fork")).toBeNull();
    expect(screen.getByText("Not stated yet.")).toBeTruthy();
    expect(screen.getByText("The supervisor has not named an action yet.")).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("posts the answer to the answer route and keeps the card until the supervisor marks it answered", async () => {
    const fetchMock = stubFetch();
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [sev1Escalation(EXHAUSTED)] }));

    expect(btn("Send answer").disabled).toBe(true);
    fireEvent.change(screen.getByLabelText("Answer for esc-j7xx00000001"), { target: { value: " replacement is on the way " } });
    fireEvent.click(btn("Send answer"));

    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/supervisors/sup-1/escalations/esc-j7xx00000001/answer");
    expect(fetchMock.mock.calls[0][1]?.method).toBe("POST");
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toEqual({ text: "replacement is on the way" });
    await waitFor(() => expect(screen.getByText("Answer sent. It stays quiet until its state gets worse.")).toBeTruthy());
    expect(screen.getByText("Disk scsi2 is failing in pool leviathan")).toBeTruthy();
  });

  it("prefills a close-bead answer only when the escalation names a bead", () => {
    const { push } = renderScreen();
    push(
      "snapshot",
      runtime({
        escalations: [
          sev1Escalation({ id: "esc-aaaaaaaaaaaa", suggestedAction: "close-bead", beadId: "tevel-abc" }),
          sev1Escalation({ id: "esc-bbbbbbbbbbbb", suggestedAction: "close-bead", beadId: "" }),
        ],
      }),
    );
    expect((screen.getByLabelText("Answer for esc-aaaaaaaaaaaa") as HTMLInputElement).value).toBe(
      "Close bead tevel-abc.",
    );
    expect((screen.getByLabelText("Answer for esc-bbbbbbbbbbbb") as HTMLInputElement).value).toBe("");
  });

  it("dismisses through the resolve route", async () => {
    const fetchMock = stubFetch();
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [sev1Escalation(EXHAUSTED)] }));

    fireEvent.click(btn("Dismiss"));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/supervisors/sup-1/escalations/esc-j7xx00000001/resolve");
    expect(fetchMock.mock.calls[0][1]?.method).toBe("POST");
    expect(fetchMock.mock.calls[0][1]?.body).toBeUndefined();
  });

  it("disables Send answer and Dismiss while the runtime is offline", () => {
    const { push } = renderScreen(hubWith({ supervisors: [supervisor({ managedRuntime: false })] }));
    push("snapshot", runtime({ escalations: [sev1Escalation(EXHAUSTED)] }));

    expect((screen.getByLabelText("Answer for esc-j7xx00000001") as HTMLInputElement).disabled).toBe(true);
    expect(btn("Send answer").disabled).toBe(true);
    expect(btn("Dismiss").disabled).toBe(true);
  });

  it("offers Clear exhaustion only when a live client lists the run as exhausted", () => {
    const { push } = renderScreen(hubWith({ clients: [client({ clientId: "c1" })], states: { c1: repoState() } }));
    push("snapshot", runtime({ escalations: [sev1Escalation(EXHAUSTED)] }));
    expect(screen.queryByRole("button", { name: "Clear exhaustion" })).toBeNull();
  });

  it("clears exhaustion after confirmation in a dialog, never window.confirm, then closes the card best-effort", async () => {
    const fetchMock = stubFetch((url) =>
      url.endsWith("/clear-exhausted") ? Response.json({ cleared: true }) : ok(),
    );
    const confirm = vi.fn(() => true);
    vi.stubGlobal("confirm", confirm);
    const { push } = renderScreen(exhaustedHub());
    push("snapshot", runtime({ escalations: [sev1Escalation(EXHAUSTED)] }));

    fireEvent.click(btn("Clear exhaustion"));
    fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Clear exhaustion" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/clients/c1/clear-exhausted");
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toEqual({
      runId: "r1",
      reason: "operator clear from hub (escalation esc-j7xx00000001)",
    });
    expect(fetchMock.mock.calls[1][0]).toBe("/api/v1/supervisors/sup-1/escalations/esc-j7xx00000001/resolve");
    expect(confirm).not.toHaveBeenCalled();
  });

  it("sends nothing when the operator declines to clear", async () => {
    const fetchMock = stubFetch();
    const { push } = renderScreen(exhaustedHub());
    push("snapshot", runtime({ escalations: [sev1Escalation(EXHAUSTED)] }));

    fireEvent.click(btn("Clear exhaustion"));
    fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("shows no error when the best-effort resolve fails after a successful clear", async () => {
    const fetchMock = stubFetch((url) =>
      url.endsWith("/clear-exhausted")
        ? Response.json({ cleared: true })
        : Response.json({ error: "supervisor-offline", message: "offline" }, { status: 409 }),
    );
    const { push } = renderScreen(exhaustedHub());
    push("snapshot", runtime({ escalations: [sev1Escalation(EXHAUSTED)] }));

    fireEvent.click(btn("Clear exhaustion"));
    fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Clear exhaustion" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    await waitFor(() => expect(screen.getByText("Exhaustion cleared.")).toBeTruthy());
    expect(document.querySelector(".error")).toBeNull();
  });

  it("clears while the supervisor is offline without calling resolve", async () => {
    const fetchMock = stubFetch((url) =>
      url.endsWith("/clear-exhausted") ? Response.json({ cleared: true }) : ok(),
    );
    const { push } = renderScreen(
      exhaustedHub({ supervisors: [supervisor({ managedRuntime: false })] }),
    );
    push("snapshot", runtime({ escalations: [sev1Escalation(EXHAUSTED)] }));

    fireEvent.click(btn("Clear exhaustion"));
    fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Clear exhaustion" }));
    await waitFor(() => expect(screen.getByText("Exhaustion cleared.")).toBeTruthy());
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/clients/c1/clear-exhausted");
  });

  it("reports a failed clear and does not resolve", async () => {
    const fetchMock = stubFetch(() => Response.json({ error: "client-timeout", message: "slow" }, { status: 504 }));
    const { push } = renderScreen(exhaustedHub());
    push("snapshot", runtime({ escalations: [sev1Escalation(EXHAUSTED)] }));

    fireEvent.click(btn("Clear exhaustion"));
    fireEvent.click(within(screen.getByRole("alertdialog")).getByRole("button", { name: "Clear exhaustion" }));
    await waitFor(() => expect(screen.getByText(/client-timeout/)).toBeTruthy());
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });
});

describe("Parked escalations", () => {
  const stubFetch = (impl: (url: string, init?: RequestInit) => Response = () => new Response(null, { status: 204 })) => {
    const fetchMock = vi.fn(async (url: string, init?: RequestInit) => impl(url, init));
    vi.stubGlobal("fetch", fetchMock);
    return fetchMock;
  };
  const section = (name: RegExp) => screen.getByRole("heading", { name }).closest("section")!;
  const parkedCard = () => within(section(/^Parked/)).getByRole("article", { name: "Scope fork on the billing epic" });

  it("keeps parked escalations out of the h1 pill and Needs you, in a quiet Parked panel below the hot panels", () => {
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [sev1Escalation(), parkedEscalation()] }));

    expect(screen.getByRole("heading", { level: 1 }).textContent).toContain("1 needs you");
    const needs = section(/^Needs you/);
    expect(screen.getByRole("heading", { name: /^Needs you/ }).textContent).toContain("1");
    expect(within(needs).getByText("Disk scsi2 is failing in pool leviathan")).toBeTruthy();
    expect(within(needs).queryByText("Scope fork on the billing epic")).toBeNull();

    const heading = screen.getByRole("heading", { name: /^Parked/ });
    expect(heading.textContent).toContain("1");
    const questions = screen.getByRole("heading", { name: /^Active questions/ });
    expect(questions.compareDocumentPosition(heading) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();

    const card = parkedCard();
    expect(within(card).getByText("parked")).toBeTruthy();
    expect(within(card).getByText("Two designs are viable; the choice waits on product.")).toBeTruthy();
    expect(within(card).getByText("Waiting on the product review")).toBeTruthy();
    expect(within(card).getByText("after the Q3 roadmap is published")).toBeTruthy();
    expect(card.querySelector("time")?.getAttribute("dateTime")).toBe("2026-01-02T00:00:00Z");
  });

  it("shows the empty Needs you text and no h1 pill when only parked escalations remain", () => {
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [parkedEscalation()] }));

    expect(within(section(/^Needs you/)).getByText(/^Nothing needs you now\./)).toBeTruthy();
    expect(screen.getByRole("heading", { name: /^Needs you/ }).textContent).toContain("0");
    expect(screen.getByRole("heading", { level: 1 }).textContent).not.toContain("needs you");
    expect(parkedCard()).toBeTruthy();
  });

  it("omits the Parked panel when nothing is parked", () => {
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [sev1Escalation()] }));
    expect(screen.queryByRole("heading", { name: /^Parked/ })).toBeNull();
  });

  it("parks a non-sev1 escalation from a dialog, posting the trimmed reason and resume condition", async () => {
    const fetchMock = stubFetch();
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [ownerDecisionEscalation()] }));

    fireEvent.click(within(section(/^Needs you/)).getByRole("button", { name: "Park" }));
    const dialog = screen.getByRole("dialog", { name: "Park escalation" });
    expect(within(dialog).getByText("Approve $15 model run budget for skill eval?")).toBeTruthy();
    expect(within(dialog).queryByRole("checkbox", { name: "Acknowledge SEV1 park" })).toBeNull();
    fireEvent.change(within(dialog).getByLabelText(/^Reason/), { target: { value: " waiting on the fixture owner " } });
    fireEvent.change(within(dialog).getByLabelText(/^Resume condition/), { target: { value: "after the fixture lands" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Park" }));

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/supervisors/sup-1/escalations/esc-q00000000001/park");
    expect(fetchMock.mock.calls[0][1]?.method).toBe("POST");
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toEqual({
      reason: "waiting on the fixture owner",
      resumeCondition: "after the fixture lands",
    });
  });

  it("parks a non-sev1 escalation with an empty body when both fields are left blank, and sends nothing on Cancel", async () => {
    const fetchMock = stubFetch();
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [ownerDecisionEscalation()] }));
    const park = () => within(section(/^Needs you/)).getByRole("button", { name: "Park" });

    fireEvent.click(park());
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(fetchMock).not.toHaveBeenCalled();

    fireEvent.click(park());
    fireEvent.click(within(screen.getByRole("dialog")).getByRole("button", { name: "Park" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toEqual({});
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub UI guards sev1 escalation parking with expiry or operator acknowledgement
  it("guards sev1 park with a 24h default expiry and applies the 5m clock-skew margin to the 72h preset", async () => {
    const CAP = 72 * 3600_000 - 5 * 60_000;
    const fetchMock = stubFetch();
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [sev1Escalation()] }));
    const park = () => within(section(/^Needs you/)).getByRole("button", { name: "Park" });

    const before24h = Date.now();
    fireEvent.click(park());
    let dialog = screen.getByRole("dialog", { name: "Park escalation" });
    expect(within(dialog).getByRole("note")).toBeTruthy();
    expect((within(dialog).getByRole("radio", { name: "24h" }) as HTMLInputElement).checked).toBe(true);
    fireEvent.change(within(dialog).getByLabelText(/^Reason/), { target: { value: " disk ordered " } });
    fireEvent.change(within(dialog).getByLabelText(/^Resume condition/), { target: { value: "when disk arrives" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Park" }));

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    const after24h = Date.now();
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const body24h = JSON.parse(String(fetchMock.mock.calls[0][1]?.body)) as Record<string, unknown>;
    expect(body24h.reason).toBe("disk ordered");
    expect(body24h.resumeCondition).toBe("when disk arrives");
    expect(body24h.acknowledge).toBeUndefined();
    expect(body24h.operatorAck).toBeUndefined();
    const ts24h = Date.parse(String(body24h.expiresAt));
    expect(ts24h).toBeGreaterThan(before24h + 24 * 3600_000 - 2000);
    expect(ts24h).toBeLessThanOrEqual(after24h + 24 * 3600_000);

    // 72h preset stays within now + 72h - 5m margin.
    const before72h = Date.now();
    fireEvent.click(park());
    dialog = screen.getByRole("dialog", { name: "Park escalation" });
    fireEvent.click(within(dialog).getByRole("radio", { name: "72h" }));
    fireEvent.click(within(dialog).getByRole("button", { name: "Park" }));

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    const after72h = Date.now();
    expect(fetchMock).toHaveBeenCalledTimes(2);
    const body72h = JSON.parse(String(fetchMock.mock.calls[1][1]?.body)) as Record<string, unknown>;
    expect(body72h.acknowledge).toBeUndefined();
    expect(body72h.operatorAck).toBeUndefined();
    const ts72h = Date.parse(String(body72h.expiresAt));
    expect(ts72h).toBeGreaterThanOrEqual(before72h + CAP - 1000);
    expect(ts72h).toBeLessThanOrEqual(after72h + CAP);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub UI guards sev1 escalation parking with expiry or operator acknowledgement
  it("requires ack for No expiry and Custom beyond 72h minus margin, and treats unknown severity as sev1", async () => {
    const fetchMock = stubFetch();
    const { push } = renderScreen();
    // Empty/unknown severity must be guarded as sev1 (matching runtime IsSev1).
    push("snapshot", runtime({ escalations: [sev1Escalation({ severity: "" })] }));
    const park = () => within(section(/^Needs you/)).getByRole("button", { name: "Park" });

    fireEvent.click(park());
    let dialog = screen.getByRole("dialog", { name: "Park escalation" });
    const submitBtn = () => within(dialog).getByRole("button", { name: "Park" }) as HTMLButtonElement;
    const ackBox = () => within(dialog).getByRole("checkbox", { name: "Acknowledge SEV1 park" }) as HTMLInputElement;

    // No expiry blocks until ack is checked, then posts acknowledge: true (no expiresAt or operatorAck).
    fireEvent.click(within(dialog).getByRole("radio", { name: "No expiry" }));
    expect(submitBtn().disabled).toBe(true);
    const guardId = ackBox().getAttribute("aria-describedby");
    expect(guardId).toBeTruthy();
    expect(document.getElementById(guardId!)?.textContent?.trim()).toBeTruthy();
    fireEvent.click(ackBox());
    expect(submitBtn().disabled).toBe(false);
    fireEvent.click(submitBtn());

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toEqual({ acknowledge: true });

    // Custom: past/invalid blocked; beyond 72h-5m (even if <72h) blocked until ack checked.
    fireEvent.click(park());
    dialog = screen.getByRole("dialog", { name: "Park escalation" });
    fireEvent.click(within(dialog).getByRole("radio", { name: "Custom" }));
    const customInput = within(dialog).getByLabelText(/Custom expiry/);
    expect(submitBtn().disabled).toBe(true);

    const pastIso = new Date(Date.now() - 60_000).toISOString().replace(/\.\d{3}Z$/, "Z");
    fireEvent.change(customInput, { target: { value: pastIso } });
    expect(customInput.getAttribute("aria-invalid")).toBe("true");
    expect(submitBtn().disabled).toBe(true);

    const insideSkewIso = new Date(Date.now() + 72 * 3600_000 - 2 * 60_000)
      .toISOString()
      .replace(/\.\d{3}Z$/, "Z");
    fireEvent.change(customInput, { target: { value: insideSkewIso } });
    expect(customInput.getAttribute("aria-invalid")).toBe("true");
    expect(submitBtn().disabled).toBe(true);

    fireEvent.click(ackBox());
    expect(submitBtn().disabled).toBe(false);
    fireEvent.click(submitBtn());

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(JSON.parse(String(fetchMock.mock.calls[1][1]?.body))).toEqual({
      expiresAt: insideSkewIso,
      acknowledge: true,
    });

    // Valid Custom within 72h-5m enables Park without ack and posts { expiresAt } only.
    fireEvent.click(park());
    dialog = screen.getByRole("dialog", { name: "Park escalation" });
    fireEvent.click(within(dialog).getByRole("radio", { name: "Custom" }));
    const validCustomInput = within(dialog).getByLabelText(/Custom expiry/);
    const validCustomIso = new Date(Date.now() + 12 * 3600_000).toISOString().replace(/\.\d{3}Z$/, "Z");
    fireEvent.change(validCustomInput, { target: { value: validCustomIso } });
    expect(validCustomInput.getAttribute("aria-invalid")).toBeNull();
    expect(submitBtn().disabled).toBe(false);
    fireEvent.click(submitBtn());

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(JSON.parse(String(fetchMock.mock.calls[2][1]?.body))).toEqual({
      expiresAt: validCustomIso,
    });
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub UI guards sev1 escalation parking with expiry or operator acknowledgement
  it("shows server 409 refused inline without closing the Park dialog and resets state on close", async () => {
    stubFetch(
      () =>
        new Response(JSON.stringify({ error: "refused", message: "cannot park sev1 beyond 72h without ack" }), {
          status: 409,
          headers: { "Content-Type": "application/json" },
        }),
    );
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [sev1Escalation()] }));
    const park = () => within(section(/^Needs you/)).getByRole("button", { name: "Park" });

    fireEvent.click(park());
    let dialog = screen.getByRole("dialog", { name: "Park escalation" });
    fireEvent.click(within(dialog).getByRole("radio", { name: "72h" }));
    fireEvent.click(within(dialog).getByRole("checkbox", { name: "Acknowledge SEV1 park" }));
    fireEvent.change(within(dialog).getByLabelText(/^Reason/), { target: { value: "maintenance window" } });
    fireEvent.click(within(dialog).getByRole("button", { name: "Park" }));

    await waitFor(() => expect(within(dialog).getByRole("alert").textContent).toContain("refused: cannot park sev1 beyond 72h without ack"));
    expect(screen.getByRole("dialog", { name: "Park escalation" })).toBeTruthy();

    // Closing resets selection, inputs, checkbox, and error.
    fireEvent.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    fireEvent.click(park());
    dialog = screen.getByRole("dialog", { name: "Park escalation" });
    expect((within(dialog).getByRole("radio", { name: "24h" }) as HTMLInputElement).checked).toBe(true);
    expect((within(dialog).getByRole("checkbox", { name: "Acknowledge SEV1 park" }) as HTMLInputElement).checked).toBe(false);
    expect((within(dialog).getByLabelText(/^Reason/) as HTMLTextAreaElement).value).toBe("");
    expect(within(dialog).queryByRole("alert")).toBeNull();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub UI guards sev1 escalation parking with expiry or operator acknowledgement
  it("renders Expires and Acknowledged by on ParkedEscalationCard when present", () => {
    const { push } = renderScreen();
    const until = new Date(Date.now() + 6 * 3600_000).toISOString().replace(/\.\d{3}Z$/, "Z");
    push("snapshot", runtime({ escalations: [parkedEscalation({ parkedUntil: until, parkedAckBy: "oidc:ada" })] }));

    const card = parkedCard();
    expect(within(card).getByText("Expires")).toBeTruthy();
    const times = Array.from(card.querySelectorAll("time"));
    expect(times.some((t) => t.getAttribute("dateTime") === until)).toBe(true);
    expect(within(card).getByText("Acknowledged by")).toBeTruthy();
    expect(within(card).getByText("oidc:ada")).toBeTruthy();
  });

  it("refuses an over-long reason before sending", () => {
    const fetchMock = stubFetch();
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [sev1Escalation()] }));

    fireEvent.click(within(section(/^Needs you/)).getByRole("button", { name: "Park" }));
    const dialog = screen.getByRole("dialog");
    const reason = within(dialog).getByLabelText(/^Reason/);
    fireEvent.change(reason, { target: { value: "x".repeat(513) } });
    expect(reason.getAttribute("aria-invalid")).toBe("true");
    expect(within(dialog).getByText("Too long: at most 512 bytes.")).toBeTruthy();
    expect((within(dialog).getByRole("button", { name: "Park" }) as HTMLButtonElement).disabled).toBe(true);
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it("unparks and dismisses a parked escalation through their routes", async () => {
    const fetchMock = stubFetch();
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [parkedEscalation()] }));

    fireEvent.click(within(parkedCard()).getByRole("button", { name: "Unpark" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/supervisors/sup-1/escalations/esc-parked000001/unpark");
    expect(fetchMock.mock.calls[0][1]?.method).toBe("POST");
    expect(fetchMock.mock.calls[0][1]?.body).toBeUndefined();

    fireEvent.click(within(parkedCard()).getByRole("button", { name: "Dismiss" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    expect(fetchMock.mock.calls[1][0]).toBe("/api/v1/supervisors/sup-1/escalations/esc-parked000001/resolve");
  });

  it("disables Park, Unpark and Dismiss while the runtime is offline", () => {
    const { push } = renderScreen(hubWith({ supervisors: [supervisor({ managedRuntime: false })] }));
    push("snapshot", runtime({ escalations: [sev1Escalation(), parkedEscalation()] }));

    const park = within(section(/^Needs you/)).getByRole("button", { name: "Park" }) as HTMLButtonElement;
    expect(park.disabled).toBe(true);
    for (const name of ["Unpark", "Dismiss"]) {
      expect((within(parkedCard()).getByRole("button", { name }) as HTMLButtonElement).disabled).toBe(true);
    }
  });
});

describe("Triaging escalations", () => {
  const region = (name: RegExp) => screen.getByRole("region", { name });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub UI excludes `triaging` escalations from operator attention badges
  it("never counts toward Needs you or the h1 pill, and sits collapsed in a Triaging panel below Parked", () => {
    const deadline = new Date(Date.now() + 3 * 60_000 + 30_000).toISOString();
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [triagingEscalation({ triageDeadlineAt: deadline }), parkedEscalation()] }));

    expect(screen.getByRole("heading", { level: 1 }).textContent).not.toContain("needs you");
    expect(screen.getByRole("heading", { name: /^Needs you/ }).textContent).toContain("0");
    expect(within(region(/^Needs you/)).getByText(/^Nothing needs you now\./)).toBeTruthy();
    expect(screen.getByRole("heading", { name: /^Parked/ }).textContent).toContain("1");

    const toggle = screen.getByRole("button", { name: /^Triaging/ });
    expect(toggle.textContent).toContain("1");
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    const parkedHeading = screen.getByRole("heading", { name: /^Parked/ });
    expect(parkedHeading.compareDocumentPosition(toggle) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(screen.queryByRole("article", { name: "Epic tevel-e3 looks wedged" })).toBeNull();

    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    const card = within(region(/^Triaging/)).getByRole("article", { name: "Epic tevel-e3 looks wedged" });
    expect(within(card).getByText("unblock/epic-wedged")).toBeTruthy();
    expect(within(card).getByText("in 3m")).toBeTruthy();
    expect(within(card).getByText("Extended once")).toBeTruthy();
    expect(card.querySelector(`time[datetime="${deadline}"]`)).toBeTruthy();
    expect(within(card).queryByRole("button")).toBeNull();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub UI excludes `triaging` escalations from operator attention badges
  it("shows a queued, unextended triage, and omits the panel when nothing is triaging", () => {
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [triagingEscalation({ triageDeliveredAt: "", triageExtended: false })] }));
    fireEvent.click(screen.getByRole("button", { name: /^Triaging/ }));
    const card = within(region(/^Triaging/)).getByRole("article", { name: "Epic tevel-e3 looks wedged" });
    expect(within(card).getByText("Queued")).toBeTruthy();
    expect(within(card).getByText("Not extended")).toBeTruthy();

    push("snapshot", runtime({ escalations: [sev1Escalation()] }));
    expect(screen.queryByRole("region", { name: /^Triaging/ })).toBeNull();
    expect(screen.getByRole("heading", { level: 1 }).textContent).toContain("1 needs you");
  });
});

describe("Digest", () => {
  const region = (name: RegExp) => screen.getByRole("region", { name });
  const openDigest = () => {
    const toggle = screen.getByRole("button", { name: /^Digest/ });
    expect(toggle.getAttribute("aria-expanded")).toBe("false");
    fireEvent.click(toggle);
    expect(toggle.getAttribute("aria-expanded")).toBe("true");
    return region(/^Digest/);
  };

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("lists the other nine 2026-12-24 escalations, grouped and collapsed, adding nothing to any count", () => {
    const { push } = renderScreen();
    const { escalations, recentlyClosed } = replayEscalations();
    push("snapshot", runtime({ pendingApprovals: [], escalations, recentlyClosed }));

    const toggle = screen.getByRole("button", { name: /^Digest/ });
    expect(toggle.textContent).toContain("9");
    expect(screen.queryByRole("article", { name: "Bouncer design needs a direction" })).toBeNull();
    const digest = openDigest();
    expect(within(digest).getByText(/Nothing here counts as waiting on you/)).toBeTruthy();
    const group = (name: RegExp) => within(digest).getByRole("region", { name });
    const decision = group(/^Your decision, not urgent/);
    const bouncer = within(decision).getByRole("article", { name: "Bouncer design needs a direction" });
    const pr628 = within(decision).getByRole("article", { name: "PR #628 belongs to a parked epic" });
    expect(within(decision).getAllByRole("article")).toEqual([bouncer, pr628]);
    expect(within(decision).getAllByText("sev2")).toHaveLength(2);
    expect(within(decision).getByText("Pick a bouncer design when convenient.")).toBeTruthy();
    const inHand = group(/^In hand/);
    expect(within(inHand).getByText("Backup job warning; fix PR #3652 is open")).toBeTruthy();
    expect(within(inHand).getByText("FYI")).toBeTruthy();
    const answered = group(/^Answered/);
    const greenboi = within(answered).getByRole("article", { name: "greenboi needs a reboot for a kernel update" });
    expect(greenboi.textContent).toContain("You said: I reboot it myself on Saturday");
    expect(within(answered).getByRole("article", { name: "mac01 needs a reboot for a macOS update" }).textContent).toContain(
      "You said: Replacement is on the way",
    );
    const closed = group(/^Recently closed/);
    expect(within(closed).getAllByRole("listitem")).toHaveLength(4);
    expect(within(closed).getByText("check passed: the next two drift runs succeeded")).toBeTruthy();
    expect(within(closed).getByText("alert resolved")).toBeTruthy();
    expect(within(digest).queryByRole("region", { name: /^Overdue chores/ })).toBeNull();
    // Only the sev1 counts: the h1 pill and Needs you say 1, the digest is never in Needs you.
    expect(screen.getByRole("heading", { level: 1 }).textContent).toContain("1 needs you");
    const needs = screen.getByRole("heading", { name: /^Needs you/ }).closest("section")!;
    expect(within(needs).getAllByRole("article")).toHaveLength(1);
    expect(within(needs).queryByText("Bouncer design needs a direction")).toBeNull();
  });

  it("answers a not-urgent decision through the answer route, and dismisses an answered one", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    const { push } = renderScreen();
    const { escalations } = replayEscalations();
    push("snapshot", runtime({ escalations }));
    const digest = openDigest();

    fireEvent.change(within(digest).getByLabelText("Answer for esc-254tjl000001"), { target: { value: "go with the queue" } });
    fireEvent.click(within(within(digest).getByRole("region", { name: /^Your decision/ })).getAllByRole("button", { name: "Send answer" })[0]);
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/supervisors/sup-1/escalations/esc-254tjl000001/answer");
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toEqual({ text: "go with the queue" });

    const greenboi = within(digest).getByRole("article", { name: "greenboi needs a reboot for a kernel update" });
    fireEvent.click(within(greenboi).getByRole("button", { name: "Dismiss" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(2));
    expect(fetchMock.mock.calls[1][0]).toBe("/api/v1/supervisors/sup-1/escalations/esc-greenboi0001/resolve");
  });

  it("files an overdue chore under Overdue chores, and says when the digest is empty", () => {
    const { push } = renderScreen();
    push("snapshot", runtime({ escalations: [] }));
    expect(screen.getByRole("button", { name: /^Digest/ }).textContent).toContain("0");
    const digest = openDigest();
    expect(within(digest).getByText("The digest is empty.")).toBeTruthy();

    push(
      "snapshot",
      runtime({
        escalations: [
          escalation({ id: "esc-chore", flow: "chores", kind: "chore-overdue", severity: "sev2", summary: "Reboot greenboi is overdue", needsYou: false }),
        ],
      }),
    );
    const chores = within(region(/^Digest/)).getByRole("region", { name: /^Overdue chores/ });
    expect(within(chores).getByText("Reboot greenboi is overdue")).toBeTruthy();
    expect(screen.getByRole("heading", { name: /^Needs you/ }).textContent).toContain("0");
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("attributes answered digest cards to the actual actor and role, with an information-only cue only for non-admins", () => {
    const { push } = renderScreen();
    push(
      "snapshot",
      runtime({
        escalations: [
          escalation({
            id: "esc-op",
            severity: "sev2",
            disposition: "answered",
            needsYou: false,
            summary: "Deploy staging candidate",
            answer: "Looks ready",
            answeredAt: "2026-12-24T12:00:00Z",
            answeredBy: "oidc:ada",
            answerRole: "operator",
            answerInformationOnly: true,
          }),
          escalation({
            id: "esc-admin",
            severity: "sev2",
            disposition: "answered",
            needsYou: false,
            summary: "Rotate cluster cert",
            answer: "Approved for maintenance window",
            answeredAt: "2026-12-24T12:05:00Z",
            answeredBy: "oidc:boss",
            answerRole: "admin",
            answerInformationOnly: false,
          }),
          escalation({
            id: "esc-no-role",
            severity: "sev2",
            disposition: "answered",
            needsYou: false,
            summary: "Actor without role reply",
            answer: "Noted",
            answeredAt: "2026-12-24T12:10:00Z",
            answeredBy: "oidc:ada",
            answerRole: "",
          }),
        ],
      }),
    );

    const digest = openDigest();
    const answered = within(digest).getByRole("region", { name: /^Answered/ });

    const opCard = within(answered).getByRole("article", { name: "Deploy staging candidate" });
    expect(opCard.textContent).toContain("oidc:ada");
    expect(opCard.textContent).toContain("operator");
    expect(opCard.textContent).toContain("information only");
    expect(opCard.textContent).not.toContain("You said");

    const adminCard = within(answered).getByRole("article", { name: "Rotate cluster cert" });
    expect(adminCard.textContent).toContain("oidc:boss");
    expect(adminCard.textContent).toContain("admin");
    expect(adminCard.textContent).not.toContain("You said");
    expect(adminCard.textContent).not.toContain("information only");

    const noRoleCard = within(answered).getByRole("article", { name: "Actor without role reply" });
    expect(noRoleCard.textContent).toContain("oidc:ada said:");
    expect(noRoleCard.textContent).not.toContain("You said");
    expect(noRoleCard.textContent).not.toContain("information only");
  });
});

describe("Supervisors", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("flags only a supervisor with a needs-you escalation; the digest, parked and triaging counts stay quiet", () => {
    render(
      <HubContext.Provider
        value={hubWith({
          supervisors: [
            supervisor({ supervisorId: "a", host: "a-host", managedRuntime: true, openEscalations: 3, digestEscalations: 5, parkedEscalations: 3, triagingEscalations: 2 }),
            replaySupervisor({ supervisorId: "b", host: "b-host" }),
          ],
        })}
      >
        <Supervisors />
      </HubContext.Provider>,
    );

    const quiet = screen.getByRole("article", { name: "a-host" });
    expect(within(quiet).getByText("5 in digest")).toBeTruthy();
    expect(within(quiet).getByText("3 parked")).toBeTruthy();
    expect(within(quiet).getByText("2 triaging")).toBeTruthy();
    expect(within(quiet).queryByText(/needs you|sev1|needs decision/)).toBeNull();
    const busy = screen.getByRole("article", { name: "b-host" });
    expect(within(busy).queryByText(/^sev1$/i)).toBeNull();
    expect(within(busy).getByText("1 needs you")).toBeTruthy();
    expect(within(busy).getByText("9 in digest")).toBeTruthy();
    expect(within(busy).queryByText(/parked/)).toBeNull();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub UI excludes `triaging` escalations from operator attention badges
  it("shows no digest count when the hub omits it", () => {
    render(
      <HubContext.Provider
        value={hubWith({ supervisors: [supervisor({ supervisorId: "a", host: "a-host", managedRuntime: true, triagingEscalations: 2 })] })}
      >
        <Supervisors />
      </HubContext.Provider>,
    );

    const card = screen.getByRole("article", { name: "a-host" });
    expect(within(card).getByText("2 triaging")).toBeTruthy();
    expect(within(card).queryByText(/in digest|needs you/)).toBeNull();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Native Supervisor screen in `hubui`
  it("lists each supervisor with a link to its screen and managed-runtime counts", () => {
    render(
      <HubContext.Provider
        value={hubWith({
          supervisors: [
            supervisor({
              managedRuntime: true,
              contextTokens: 5000,
              contextHighTokens: 10000,
              pendingApprovals: 1,
              inFlightSubagents: 2,
            }),
          ],
          clients: [client({ repoName: "tehomio/tevel" })],
          states: { c1: repoState() },
        })}
      >
        <Supervisors />
      </HubContext.Provider>,
    );

    expect(screen.getByRole("link", { name: "box" }).getAttribute("href")).toBe("/supervisors/sup-1");
    expect(screen.getByText(/1 pending approval/)).toBeTruthy();
    expect(screen.getByText(/2 subagents/)).toBeTruthy();
    expect(screen.getByText("1 active question")).toBeTruthy();
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Accessible confirmation dialogs for destructive Hub UI actions
  it("offers Delete only on stale supervisors and sends it once confirmed", async () => {
    const fetchMock = vi.fn(async (url: string, _init?: RequestInit) => {
      if (url.startsWith("/api/v1/approvals")) return new Response(JSON.stringify({ approvals: [] }), { status: 200 });
      if (url.startsWith("/api/v1/audit")) return new Response(JSON.stringify({ entries: [] }), { status: 200 });
      return new Response(null, { status: 204 });
    });
    vi.stubGlobal("fetch", fetchMock);
    const confirm = vi.fn(() => true);
    vi.stubGlobal("confirm", confirm);
    render(
      <HubContext.Provider
        value={hubWith({
          supervisors: [
            supervisor({ managedRuntime: true }),
            supervisor({ supervisorId: "sup-2", host: "old-laptop", status: "SUPERVISOR_STATUS_STALE" }),
          ],
        })}
      >
        <Supervisors />
      </HubContext.Provider>,
    );

    expect(screen.queryByRole("button", { name: "Delete supervisor box" })).toBeNull();
    fireEvent.click(screen.getByRole("button", { name: "Delete supervisor old-laptop" }));
    const dialog = screen.getByRole("alertdialog", { name: "Delete supervisor old-laptop?" });
    const deletes = () => fetchMock.mock.calls.filter(([, init]) => init?.method === "DELETE");
    expect(deletes()).toHaveLength(0);
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete supervisor" }));

    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(deletes()).toHaveLength(1);
    expect(deletes()[0][0]).toBe("/api/v1/supervisors/sup-2");
    expect(confirm).not.toHaveBeenCalled();
  });

  it("shows an Admin token text warning only while a supervisor is connected with an admin token", () => {
    vi.stubGlobal("fetch", vi.fn(async (url: string) => {
      if (url.startsWith("/api/v1/approvals")) return Response.json({ approvals: [] });
      if (url.startsWith("/api/v1/audit")) return Response.json({ entries: [] });
      return new Response(null, { status: 404 });
    }));
    render(
      <HubContext.Provider
        value={hubWith({
          supervisors: [
            supervisor({ supervisorId: "sup-admin", host: "admin-box", managedRuntime: true, credentialRole: "admin" }),
            supervisor({
              supervisorId: "sup-deg-admin",
              host: "deg-admin-box",
              status: "SUPERVISOR_STATUS_DEGRADED",
              managedRuntime: true,
              credentialRole: "admin",
            }),
            supervisor({ supervisorId: "sup-scoped", host: "scoped-box", managedRuntime: true, credentialRole: "supervisor" }),
            supervisor({ supervisorId: "sup-offline", host: "offline-box", managedRuntime: false, credentialRole: "admin" }),
            supervisor({ supervisorId: "sup-stale", host: "stale-box", status: "SUPERVISOR_STATUS_STALE", credentialRole: "admin" }),
          ],
        })}
      >
        <Supervisors />
      </HubContext.Provider>,
    );

    const adminCard = screen.getByRole("article", { name: "admin-box" });
    expect(within(adminCard).getByText("Admin token")).toBeTruthy();
    expect(within(screen.getByRole("article", { name: "deg-admin-box" })).getByText("Admin token")).toBeTruthy();
    expect(within(screen.getByRole("article", { name: "scoped-box" })).queryByText("Admin token")).toBeNull();
    expect(within(screen.getByRole("article", { name: "offline-box" })).queryByText("Admin token")).toBeNull();
    expect(within(screen.getByRole("article", { name: "stale-box" })).queryByText("Admin token")).toBeNull();

    cleanup();
    renderScreen(hubWith({ supervisors: [supervisor({ managedRuntime: true, credentialRole: "admin" })] }));
    expect(screen.getByText("Admin token")).toBeTruthy();
    expect(screen.getByText(/connected with an admin token instead of a scoped supervisor token/i)).toBeTruthy();

    cleanup();
    renderScreen(hubWith({ supervisors: [supervisor({ managedRuntime: true, credentialRole: "supervisor" })] }));
    expect(screen.queryByText("Admin token")).toBeNull();
  });

  it("shows live/degraded/stale pills, degradedReason on cards, and restricts Delete and stale count to stale supervisors", () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (url: string) => {
        if (url.startsWith("/api/v1/approvals")) return Response.json({ approvals: [] });
        if (url.startsWith("/api/v1/audit")) return Response.json({ entries: [] });
        return new Response(null, { status: 404 });
      }),
    );
    const reason = "session recycle loop: 3 consecutive sessions recycled within 10m0s without completing a wake";
    const { rerender } = render(
      <HubContext.Provider
        value={hubWith({
          supervisors: [
            supervisor({ supervisorId: "sup-live", host: "live-box", status: "SUPERVISOR_STATUS_LIVE", managedRuntime: true }),
            supervisor({
              supervisorId: "sup-deg",
              host: "degraded-box",
              status: "SUPERVISOR_STATUS_DEGRADED",
              managedRuntime: true,
              degradedReason: reason,
            }),
            supervisor({ supervisorId: "sup-stale", host: "stale-box", status: "SUPERVISOR_STATUS_STALE" }),
            supervisor({ supervisorId: "sup-unspec", host: "unspec-box", status: "SUPERVISOR_STATUS_UNSPECIFIED" }),
          ],
        })}
      >
        <Supervisors />
      </HubContext.Provider>,
    );

    expect(screen.getByText(/2 stale supervisors can be deleted\./)).toBeTruthy();

    const liveCard = screen.getByRole("article", { name: "live-box" });
    expect(within(liveCard).getByText("live")).toBeTruthy();
    expect(within(liveCard).queryByRole("button", { name: /Delete supervisor/ })).toBeNull();

    const degCard = screen.getByRole("article", { name: "degraded-box" });
    expect(within(degCard).getByText("degraded")).toBeTruthy();
    expect(within(degCard).queryByText("stale")).toBeNull();
    expect(within(degCard).getByText(reason)).toBeTruthy();
    expect(within(degCard).queryByRole("button", { name: /Delete supervisor/ })).toBeNull();

    const staleCard = screen.getByRole("article", { name: "stale-box" });
    expect(within(staleCard).getByText("stale")).toBeTruthy();
    expect(within(staleCard).getByRole("button", { name: "Delete supervisor stale-box" })).toBeTruthy();

    const unspecCard = screen.getByRole("article", { name: "unspec-box" });
    expect(within(unspecCard).getByText("stale")).toBeTruthy();
    expect(within(unspecCard).getByRole("button", { name: "Delete supervisor unspec-box" })).toBeTruthy();

    // Without any stale supervisors, degraded alone never triggers the stale-can-be-deleted hint.
    rerender(
      <HubContext.Provider
        value={hubWith({
          supervisors: [
            supervisor({ supervisorId: "sup-live", host: "live-box", status: "SUPERVISOR_STATUS_LIVE", managedRuntime: true }),
            supervisor({
              supervisorId: "sup-deg",
              host: "degraded-box",
              status: "SUPERVISOR_STATUS_DEGRADED",
              managedRuntime: true,
              degradedReason: reason,
            }),
          ],
        })}
      >
        <Supervisors />
      </HubContext.Provider>,
    );
    expect(screen.queryByText(/stale supervisor/i)).toBeNull();
  });
});

describe("MarkdownMessage", () => {
  const md = (text: string) => render(<MarkdownMessage text={text} />).container;

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI Supervisor workstation, inline findings, live timestamps, and Pareto chart
  it("renders raw HTML as literal text, never as elements", () => {
    const el = md('<script>alert(1)</script>\n\n<iframe src="https://evil.test"></iframe> <b onclick="x()">hi</b>');
    expect(el.querySelector("script, iframe, b, [onclick]")).toBeNull();
    expect(el.textContent).toContain("<script>alert(1)</script>");
    expect(el.textContent).toContain('<b onclick="x()">hi</b>');
  });

  it("links only absolute http(s) and mailto targets, opened without opener or referrer", () => {
    const el = md(
      "[ok](https://example.com/a) see https://example.com/b. [mail](mailto:ops@example.com)\n" +
        "[js](javascript:alert(1)) [JS](JaVaScRiPt:alert(1)) [data](data:text/html,x) [rel](/api/v1/hub) [vb](vbscript:x)",
    );
    const hrefs = [...el.querySelectorAll("a")].map((a) => a.getAttribute("href"));
    expect(hrefs).toEqual(["https://example.com/a", "https://example.com/b", "mailto:ops@example.com"]);
    for (const a of el.querySelectorAll("a")) {
      expect(a.getAttribute("target")).toBe("_blank");
      expect(a.getAttribute("rel")).toContain("noopener");
      expect(a.getAttribute("rel")).toContain("noreferrer");
    }
    expect(el.textContent).toContain("[js](javascript:alert(1))");
  });

  it("renders fenced code verbatim, including an unclosed fence while streaming", () => {
    const el = md("Run:\n\n```sh\nmise run hubui:verify **not bold** <b>x</b>\n```\n\n- one\n- `two`\n\n```go\nfunc main() {");
    const code = [...el.querySelectorAll("pre code")].map((c) => c.textContent);
    expect(code).toEqual(["mise run hubui:verify **not bold** <b>x</b>", "func main() {"]);
    expect(el.querySelector("pre strong")).toBeNull();
    expect([...el.querySelectorAll("li")].map((li) => li.textContent)).toEqual(["one", "two"]);
    expect(el.querySelector("li code")?.textContent).toBe("two");
  });

  it("does not open a fence on a line with further backticks", () => {
    const el = md("```foo``` is inline\n\nafter");
    expect(el.querySelector("pre")).toBeNull();
    expect(el.textContent).toContain("after");
  });
});
