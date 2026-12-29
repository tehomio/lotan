import { afterEach, describe, expect, it, vi } from "vitest";
import { api, ApiError, isAbortError, retryPolicy } from "../src/api";
import { connectTerminal, type TerminalClosed } from "../src/terminalSocket";

const defaultDelays = retryPolicy.delaysMs;

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  retryPolicy.delaysMs = defaultDelays;
});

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

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub Web UI wires existing session, client, supervisor, and drain routes
  it("wires the client, supervisor and shared-drain controls to the hub routes", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);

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

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  // @spec-drift-reviewed: lotan-rshqo (owner-only decisions joining needs-you leave this answer-route call unchanged; new behavior pinned elsewhere)
  it("posts an escalation answer to its answer route", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => new Response(null, { status: 204 }));
    vi.stubGlobal("fetch", fetchMock);

    await api.supervisorAnswerEscalation("sup/1", "esc 1", "replacement is on the way");

    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/v1/supervisors/sup%2F1/escalations/esc%201/answer");
    expect(init?.method).toBe("POST");
    expect(JSON.parse(String(init?.body))).toEqual({ text: "replacement is on the way" });
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("reads a supervisor's runtime, as null before its first push (404) or while offline (409)", async () => {
    const reply = (status: number, body: unknown) => new Response(JSON.stringify(body), { status });
    const fetchMock = vi
      .fn()
      .mockResolvedValueOnce(reply(200, { supervisorId: "sup-1", escalations: [] }))
      .mockResolvedValueOnce(reply(404, { error: "no-state", message: "no state yet" }))
      .mockResolvedValueOnce(reply(409, { error: "supervisor-offline", message: "offline" }))
      .mockResolvedValueOnce(reply(500, { error: "internal", message: "boom" }));
    vi.stubGlobal("fetch", fetchMock);

    expect(await api.supervisorRuntime("sup-1")).toMatchObject({ supervisorId: "sup-1" });
    expect(fetchMock.mock.calls[0][0]).toBe("/api/v1/supervisors/sup-1/runtime");
    expect(await api.supervisorRuntime("sup-1")).toBeNull();
    expect(await api.supervisorRuntime("sup-1")).toBeNull();
    await expect(api.supervisorRuntime("sup-1")).rejects.toMatchObject({ status: 500, code: "internal" });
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

describe("api transient-failure retry", () => {
  const ok = () => new Response(JSON.stringify({ repos: [{ hubRepoId: "org/app" }] }), { status: 200 });
  const status = (code: number) => new Response(JSON.stringify({ error: "gw", message: `status ${code}` }), { status: code });
  const networkError = () => Promise.reject(new TypeError("NetworkError when attempting to fetch resource."));

  it("retries a GET through a network error and gateway 502/503/504 until it succeeds", async () => {
    retryPolicy.delaysMs = [1, 1, 1];
    const fetchMock = vi
      .fn()
      .mockImplementationOnce(networkError)
      .mockResolvedValueOnce(status(502))
      .mockResolvedValueOnce(status(503))
      .mockResolvedValueOnce(ok());
    vi.stubGlobal("fetch", fetchMock);

    await expect(api.hubRepos()).resolves.toEqual({ repos: [{ hubRepoId: "org/app" }] });
    expect(fetchMock).toHaveBeenCalledTimes(4);
  });

  it("gives up after the bounded retries and surfaces the last transient error", async () => {
    retryPolicy.delaysMs = [1, 1, 1];
    const fetchMock = vi.fn(async () => status(504));
    vi.stubGlobal("fetch", fetchMock);

    await expect(api.hubRepos()).rejects.toMatchObject({ status: 504, message: "status 504" });
    expect(fetchMock).toHaveBeenCalledTimes(4);
  });

  it("backs off about 250ms, 750ms and 1500ms between attempts", async () => {
    vi.useFakeTimers();
    vi.spyOn(Math, "random").mockReturnValue(0.5); // no jitter
    const fetchMock = vi.fn(async () => status(503));
    vi.stubGlobal("fetch", fetchMock);

    const done = api.hubRepos().catch((e: unknown) => e);
    await vi.advanceTimersByTimeAsync(249);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(1);
    expect(fetchMock).toHaveBeenCalledTimes(2);
    await vi.advanceTimersByTimeAsync(750);
    expect(fetchMock).toHaveBeenCalledTimes(3);
    await vi.advanceTimersByTimeAsync(1500);
    expect(fetchMock).toHaveBeenCalledTimes(4);
    expect(await done).toMatchObject({ status: 503 });
  });

  it("never retries a mutation, a 4xx, a 500 or a 501", async () => {
    retryPolicy.delaysMs = [1, 1, 1];
    const fetchMock = vi.fn(async () => status(503));
    vi.stubGlobal("fetch", fetchMock);
    await expect(api.addHubDrain("org/app", "app-1")).rejects.toMatchObject({ status: 503 });
    await expect(api.removeHubDrain("org/app", "app-1")).rejects.toMatchObject({ status: 503 });
    expect(fetchMock).toHaveBeenCalledTimes(2);

    fetchMock.mockImplementation(() => networkError());
    await expect(api.answer("c1", "r1", "q1", "yes")).rejects.toMatchObject({ status: 0, code: "network" });
    expect(fetchMock).toHaveBeenCalledTimes(3);

    for (const code of [400, 404, 409, 500, 501]) {
      fetchMock.mockClear();
      fetchMock.mockImplementation(async () => status(code));
      await expect(api.hubRepos()).rejects.toMatchObject({ status: code });
      expect(fetchMock).toHaveBeenCalledTimes(1);
    }
  });

  it("aborting cancels a pending retry without reporting a network error", async () => {
    vi.useFakeTimers();
    const fetchMock = vi.fn(async () => status(502));
    vi.stubGlobal("fetch", fetchMock);
    const ctrl = new AbortController();

    const done = api.releaseTrain("org/app", ctrl.signal).catch((e: unknown) => e);
    await vi.advanceTimersByTimeAsync(0);
    ctrl.abort();
    const err = await done;
    await vi.advanceTimersByTimeAsync(10_000);

    expect(isAbortError(err)).toBe(true);
    expect(err).not.toBeInstanceOf(ApiError);
    expect(fetchMock).toHaveBeenCalledTimes(1);
  });

  it("aborting an in-flight fetch rejects with an AbortError, not a network ApiError", async () => {
    const fetchMock = vi.fn(
      (_url: string, init?: RequestInit) =>
        new Promise<Response>((_resolve, reject) =>
          init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError"))),
        ),
    );
    vi.stubGlobal("fetch", fetchMock);
    const ctrl = new AbortController();

    const done = api.audit({}, ctrl.signal).catch((e: unknown) => e);
    ctrl.abort();
    const err = await done;

    expect(isAbortError(err)).toBe(true);
    expect(err).not.toBeInstanceOf(ApiError);
    expect(fetchMock).toHaveBeenCalledTimes(1);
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
