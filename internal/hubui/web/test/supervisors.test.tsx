import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { HubContext, initialHubState, type HubState } from "../src/hub";
import { SupervisorScreen, Supervisors } from "../src/screens/Supervisors";
import { client, repoState, supervisor } from "./fixtures";
import type { SupervisorEvent, SupervisorRuntimeState } from "../src/types";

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

function renderScreen(hub: HubState = hubWith()) {
  render(
    <HubContext.Provider value={hub}>
      <SupervisorScreen supervisorId="sup-1" />
    </HubContext.Provider>,
  );
  const es = FakeEventSource.instances[0];
  return { es, push: (name: string, data: unknown) => act(() => es.emit(name, data)) };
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

    push("event", event({ kind: "SUPERVISOR_EVENT_KIND_WAKE", wakeReason: "pr merged" }));
    push("event", event({ kind: "SUPERVISOR_EVENT_KIND_CHAT_DELTA", text: "Hello " }));
    push("event", event({ kind: "SUPERVISOR_EVENT_KIND_CHAT_DELTA", text: "world" }));
    expect(screen.getByText("pr merged")).toBeTruthy();
    expect(screen.getByText("Hello world")).toBeTruthy();

    push("event", event({ kind: "SUPERVISOR_EVENT_KIND_MESSAGE_END", text: "Hello world." }));
    expect(screen.getByText("Hello world.")).toBeTruthy();
    expect(screen.queryByText("Hello world")).toBeNull();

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

  it("places Status snapshot between Context and Approvals", () => {
    renderScreen();
    const context = screen.getByRole("heading", { name: /^Context/ });
    const snapshot = screen.getByRole("heading", { name: /^Status snapshot/ });
    const approvals = screen.getByRole("heading", { name: /^Approvals/ });

    expect(context.compareDocumentPosition(snapshot) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
    expect(snapshot.compareDocumentPosition(approvals) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  });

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

  it("sends a message and a control action", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    const { push } = renderScreen();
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

  it("sends self-release only after confirmation", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);
    const confirm = vi.fn(() => false);
    vi.stubGlobal("confirm", confirm);
    const { push } = renderScreen();
    push("snapshot", runtime());

    fireEvent.click(screen.getByRole("button", { name: "Trigger Self-Release" }));
    expect(confirm).toHaveBeenCalledTimes(1);
    await new Promise((r) => setTimeout(r, 0));
    expect(fetchMock).not.toHaveBeenCalled();

    confirm.mockReturnValue(true);
    fireEvent.click(screen.getByRole("button", { name: "Trigger Self-Release" }));
    await waitFor(() => expect(fetchMock).toHaveBeenCalledTimes(1));
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/supervisors/sup-1/control");
    expect(JSON.parse(String(fetchMock.mock.calls[0][1]?.body))).toEqual({ action: "self_release" });
    vi.unstubAllGlobals();
  });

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
        ],
      }),
    );

    expect(screen.getByText("dangerous")).toBeTruthy();
    expect(screen.getByText("Touches schema")).toBeTruthy();
    expect(screen.getByText("migrations/001.sql")).toBeTruthy();
    expect(screen.getByText("plain notes here")).toBeTruthy();
  });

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
    const { push } = renderScreen(hubWith({ supervisors: [supervisor({ managedRuntime: false })] }));
    push("snapshot", runtime());

    expect(screen.getByText(/runtime is not connected/)).toBeTruthy();
    expect((screen.getByRole("button", { name: "Approve" }) as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByRole("button", { name: "Wake" }) as HTMLButtonElement).disabled).toBe(true);
    expect((screen.getByLabelText("Message to supervisor") as HTMLTextAreaElement).disabled).toBe(true);
  });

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

  it("reports an unregistered supervisor", () => {
    renderScreen(hubWith({ supervisors: [] }));
    expect(screen.getByText("This supervisor is not registered with the hub.")).toBeTruthy();
  });
});

describe("Supervisors", () => {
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
});
