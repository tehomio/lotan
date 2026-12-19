import { afterEach, describe, expect, it, vi } from "vitest";
import { api, ApiError } from "../src/api";
import { connectTerminal, type TerminalClosed } from "../src/terminalSocket";

afterEach(() => vi.unstubAllGlobals());

describe("api", () => {
  it("surfaces the hub's JSON error code and message", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async () =>
        new Response(JSON.stringify({ error: "client-offline", message: "client is stale" }), { status: 409 }),
      ),
    );

    const err = await api.backlog("c1", "drain").catch((e: unknown) => e);

    expect(err).toBeInstanceOf(ApiError);
    expect(err).toMatchObject({ status: 409, code: "client-offline", message: "client is stale" });
  });

  it("posts an answer as protojson and accepts 204", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);

    await api.answer("c 1", "r1", "q1", "yes");

    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/v1/clients/c%201/answers");
    expect(init?.method).toBe("POST");
    expect(JSON.parse(String(init?.body))).toEqual({ run: "r1", questionId: "q1", text: "yes" });
  });

  it("wires sign out and the client, supervisor and shared-drain controls to the hub routes", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);

    await api.deleteSession();
    await api.forget("c 1");
    await api.deleteSupervisor("sup/1");
    await api.allowHubDrain("tehomio/tevel", "tevel-a1", "reviewed by hand");
    await api.allowHubDrain("tehomio/tevel", "tevel-a2");
    await api.clearExhausted("c1", "run-1", "retry after fix");
    await api.drainAdd("c1", "tevel-epic");
    await api.killPane("c1", "run-1", "%3", "wedged");
    await api.killPane("c1", "run-2");

    const sent = fetchMock.mock.calls.map(([url, init]) => ({
      method: init?.method,
      url,
      body: init?.body === undefined ? undefined : JSON.parse(String(init.body)),
    }));
    expect(sent).toEqual([
      { method: "DELETE", url: "/api/v1/auth/session", body: undefined },
      { method: "DELETE", url: "/api/v1/clients/c%201", body: undefined },
      { method: "DELETE", url: "/api/v1/supervisors/sup%2F1", body: undefined },
      {
        method: "POST",
        url: "/api/v1/repos/tehomio%2Ftevel/drains/tevel-a1/allow",
        body: { note: "reviewed by hand" },
      },
      { method: "POST", url: "/api/v1/repos/tehomio%2Ftevel/drains/tevel-a2/allow", body: {} },
      { method: "POST", url: "/api/v1/clients/c1/clear-exhausted", body: { runId: "run-1", reason: "retry after fix" } },
      { method: "POST", url: "/api/v1/clients/c1/drain-add", body: { beadId: "tevel-epic" } },
      { method: "POST", url: "/api/v1/clients/c1/kill-pane", body: { runId: "run-1", paneId: "%3", reason: "wedged" } },
      { method: "POST", url: "/api/v1/clients/c1/kill-pane", body: { runId: "run-2" } },
    ]);
  });

  it("returns a standalone control's result and surfaces its refusal", async () => {
    vi.stubGlobal(
      "fetch",
      vi
        .fn()
        .mockResolvedValueOnce(new Response(JSON.stringify({ killed: true }), { status: 200 }))
        .mockResolvedValueOnce(
          new Response(JSON.stringify({ error: "unsupported", message: "client too old" }), { status: 501 }),
        ),
    );

    await expect(api.killPane("c1", "run-1")).resolves.toEqual({ killed: true });
    await expect(api.drainAdd("c1", "tevel-1")).rejects.toMatchObject({ status: 501, code: "unsupported" });
  });

  it("passes epics_only=1 only when epicsOnly is true", async () => {
    const fetchMock = vi.fn(async (_url: string) =>
      new Response(JSON.stringify({ beads: [], truncated: false }), { status: 200 }),
    );
    vi.stubGlobal("fetch", fetchMock);

    await api.backlog("c1", "", 100, true);
    await api.backlog("c1", "drain", 100, false);

    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/clients/c1/backlog?q=&limit=100&epics_only=1");
    expect(fetchMock.mock.calls[1][0]).toBe("/api/v1/clients/c1/backlog?q=drain&limit=100");
  });
});

class FakeSocket {
  static last: FakeSocket;
  readyState = 0;
  binaryType = "blob";
  sent: (string | Uint8Array)[] = [];
  onopen: (() => void) | null = null;
  onmessage: ((ev: { data: unknown }) => void) | null = null;
  onclose: (() => void) | null = null;

  constructor(readonly url: string) {
    FakeSocket.last = this;
  }
  send(d: string | Uint8Array) {
    this.sent.push(d);
  }
  close() {
    this.onclose?.();
  }
  open() {
    this.readyState = 1;
    this.onopen?.();
  }
}

describe("connectTerminal", () => {
  it("relays bytes both ways, sends resize as text and reports the hub's closed message", () => {
    const output: number[][] = [];
    const closed: (TerminalClosed | null)[] = [];
    const sock = connectTerminal(
      "ws://hub/attach",
      { onOutput: (d) => output.push([...d]), onClosed: (c) => closed.push(c) },
      FakeSocket as unknown as new (url: string) => WebSocket,
    );
    const ws = FakeSocket.last;
    ws.open();

    sock.input("ls\r");
    sock.resize(120, 40);
    ws.onmessage?.({ data: new Uint8Array([104, 105]).buffer });
    ws.onmessage?.({ data: JSON.stringify({ type: "closed", reason: "exited", exitCode: 3 }) });
    ws.onclose?.();

    expect(ws.binaryType).toBe("arraybuffer");
    expect([...(ws.sent[0] as Uint8Array)]).toEqual([108, 115, 13]);
    expect(JSON.parse(ws.sent[1] as string)).toEqual({ type: "resize", cols: 120, rows: 40 });
    expect(output).toEqual([[104, 105]]);
    expect(closed).toEqual([{ reason: "exited", exitCode: 3 }]);
  });

  it("reports a dropped connection without a closed message as null", () => {
    const closed: (TerminalClosed | null)[] = [];
    connectTerminal(
      "ws://hub/attach",
      { onOutput: () => {}, onClosed: (c) => closed.push(c) },
      FakeSocket as unknown as new (url: string) => WebSocket,
    );
    FakeSocket.last.onclose?.();

    expect(closed).toEqual([null]);
  });
});
