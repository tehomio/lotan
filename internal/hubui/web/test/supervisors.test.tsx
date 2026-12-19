import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { HubContext, initialHubState, type HubState } from "../src/hub";
import { MarkdownMessage } from "../src/components/MarkdownMessage";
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

  it("renders chat replies as Markdown without injecting HTML or unsafe links", () => {
    const { push } = renderScreen();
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

  it("switching supervisors drops the previous one's chat, approvals and draft", () => {
    const hub = hubWith({
      supervisors: [supervisor({ managedRuntime: true }), supervisor({ supervisorId: "sup-2", managedRuntime: true })],
    });
    const view = (id: string) => (
      <HubContext.Provider value={hub}>
        <SupervisorScreen supervisorId={id} />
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

  it("offers Delete only on stale supervisors and sends it once confirmed", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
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
    expect(fetchMock).not.toHaveBeenCalled();
    fireEvent.click(within(dialog).getByRole("button", { name: "Delete supervisor" }));

    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/supervisors/sup-2");
    expect(fetchMock.mock.calls[0][1]?.method).toBe("DELETE");
    expect(confirm).not.toHaveBeenCalled();
  });
});

describe("MarkdownMessage", () => {
  const md = (text: string) => render(<MarkdownMessage text={text} />).container;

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
