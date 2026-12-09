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
