import { afterEach, describe, expect, it, vi } from "vitest";
import { act, renderHook } from "@testing-library/react";
import {
  activeQuestions,
  bucketEscalations,
  CHORE_OVERDUE_KIND,
  clientRepoScope,
  exhaustedRunTarget,
  hubReducer,
  initialHubState,
  isBuildClient,
  isEscalationNeedsDecision,
  isEscalationNeedsYou,
  isEscalationTriaging,
  isWatcherRunner,
  partitionClients,
  repoLabel,
  scopedClients,
  supervisorAttentionCount,
  useHubStream,
} from "../src/hub";
import {
  client,
  escalation,
  exhaustedState,
  ownerDecisionEscalation,
  repoState,
  sev1Escalation,
  supervisor,
} from "./fixtures";

describe("repoLabel", () => {
  it("prefers repoName when present", () => {
    const c = client({ repoName: "tehomio/tevel", repoRoot: "/src/other", repoKey: "deadbeef" });
    expect(repoLabel(c, [c])).toBe("tehomio/tevel");
  });

  it("falls back to repoRoot basename, then repoKey, then clientId", () => {
    const fromRoot = client({ repoName: "", repoRoot: "/home/arinn/projects/tevel/", repoKey: "deadbeef" });
    const fromKey = client({ repoName: "", repoRoot: "", repoKey: "deadbeef", clientId: "c1" });
    const fromId = client({ repoName: "", repoRoot: "/", repoKey: "", clientId: "c1" });

    expect(repoLabel(fromRoot, [fromRoot])).toBe("tevel");
    expect(repoLabel(fromKey, [fromKey])).toBe("deadbeef");
    expect(repoLabel(fromId, [fromId])).toBe("c1");
  });

  it("disambiguates colliding display names by host and short clientId", () => {
    const a = client({ clientId: "aaaa1111bbbb", repoName: "tehomio/tevel", host: "host-a" });
    const b = client({ clientId: "bbbb2222cccc", repoName: "tehomio/tevel", host: "host-b" });
    expect(repoLabel(a, [a, b])).toBe("tehomio/tevel (host-a)");
    expect(repoLabel(b, [a, b])).toBe("tehomio/tevel (host-b)");

    const a2 = client({ clientId: "cccc3333dddd", repoName: "tehomio/tevel", host: "host-a" });
    expect(repoLabel(a, [a, a2])).toBe("tehomio/tevel (host-a, aaaa1111)");
    expect(repoLabel(a2, [a, a2])).toBe("tehomio/tevel (host-a, cccc3333)");
  });

  it("does not disambiguate a lone build worker against a watcher-runner on the same repo", () => {
    const worker = client({ clientId: "w1", repoName: "tehomio/tevel", host: "build-01", mode: "worker" });
    const runner = client({ clientId: "wr1", repoName: "tehomio/tevel", host: "lotan-watcher-runner-0", mode: "watcher-runner", repoRoot: "" });

    expect(repoLabel(worker, [worker, runner])).toBe("tehomio/tevel");
    expect(clientRepoScope(runner)).toBe("tehomio/tevel");
  });
});

describe("watcher-runner client separation", () => {
  it("partitions build workers/standalone loops separately from watcher-runner clients", () => {
    const standalone = client({ clientId: "s1", mode: "standalone" });
    const worker = client({ clientId: "w1", mode: "worker", hubRepoId: "tehomio/tevel", freeSlots: 2 });
    const runner = client({ clientId: "wr1", mode: "watcher-runner", repoName: "tehomio/tevel", freeSlots: 0 });

    expect(isWatcherRunner(runner)).toBe(true);
    expect(isBuildClient(runner)).toBe(false);
    expect(isWatcherRunner(worker)).toBe(false);
    expect(isBuildClient(worker)).toBe(true);
    expect(isBuildClient(standalone)).toBe(true);

    const { buildClients, watcherRunners } = partitionClients([standalone, worker, runner]);
    expect(buildClients.map((c) => c.clientId)).toEqual(["s1", "w1"]);
    expect(watcherRunners.map((c) => c.clientId)).toEqual(["wr1"]);
  });

  it("excludes watcher-runner clients from supervisor scopedClients", () => {
    const worker = client({ clientId: "w1", repoName: "tehomio/tevel", mode: "worker" });
    const runner = client({ clientId: "wr1", repoName: "tehomio/tevel", mode: "watcher-runner" });

    expect(scopedClients({ clients: [worker, runner] }, ["tehomio/tevel"]).map((c) => c.clientId)).toEqual(["w1"]);
    expect(scopedClients({ clients: [worker, runner] }, [], { includeStale: true }).map((c) => c.clientId)).toEqual(["w1"]);
  });
});

describe("hubReducer", () => {
  it("applies the stream snapshot and later state events", () => {
    let s = hubReducer(initialHubState, {
      type: "clients",
      data: {
        clients: [
          client({ clientId: "b", repoKey: "aaa", repoName: "tehomio/zeta" }),
          client({ clientId: "a", repoKey: "zzz", repoName: "tehomio/alpha" }),
        ],
      },
    });
    s = hubReducer(s, { type: "state", data: { clientId: "a", state: repoState() } });

    expect(s.clients.map((c) => c.repoName)).toEqual(["tehomio/alpha", "tehomio/zeta"]);
    expect(s.states.a.closedThisSession).toEqual(["tevel-done1"]);
    expect(s.states.b).toBeUndefined();
  });

  it("drops a forgotten client's state when the client list no longer has it", () => {
    let s = hubReducer(initialHubState, { type: "clients", data: { clients: [client({ clientId: "a" })] } });
    s = hubReducer(s, { type: "state", data: { clientId: "a", state: repoState() } });
    s = hubReducer(s, { type: "clients", data: { clients: [] } });

    expect(s.states).toEqual({});
  });

  it("bumps a client's terminals version on each terminals event", () => {
    let s = hubReducer(initialHubState, { type: "terminals", data: { clientId: "a" } });
    s = hubReducer(s, { type: "terminals", data: { clientId: "a" } });

    expect(s.terminalsVersion.a).toBe(2);
  });

  it("bumps only the named repository's defects version on each defects event", () => {
    let s = hubReducer(initialHubState, { type: "defects", data: { hubRepoId: "org/app" } });
    s = hubReducer(s, { type: "defects", data: { hubRepoId: "org/app" } });
    s = hubReducer(s, { type: "defects", data: { hubRepoId: "org/other" } });

    expect(s.defectsVersion).toEqual({ "org/app": 2, "org/other": 1 });
  });

  it("bumps securityVersion on each security event", () => {
    let s = hubReducer(initialHubState, { type: "security", data: { hubRepoId: "tehomio/lotan" } });
    s = hubReducer(s, { type: "security", data: { hubRepoId: "tehomio/lotan" } });

    expect(s.securityVersion).toBe(2);
  });

  it("replaces and sorts supervisors on supervisors events", () => {
    let s = hubReducer(initialHubState, {
      type: "supervisors",
      data: {
        supervisors: [
          supervisor({ supervisorId: "s1", host: "z-host" }),
          supervisor({ supervisorId: "s2", host: "a-host" }),
        ],
      },
    });

    expect(s.supervisors.map((x) => x.supervisorId)).toEqual(["s2", "s1"]);

    s = hubReducer(s, {
      type: "supervisors",
      data: {
        supervisors: [supervisor({ supervisorId: "s3", host: "m-host" })],
      },
    });

    expect(s.supervisors.map((x) => x.supervisorId)).toEqual(["s3"]);
  });
});

describe("activeQuestions", () => {
  const withQuestion = (text: string) => {
    const st = repoState();
    st.board!.fleet!.questions[0].question = text;
    return st;
  };
  const clients = [
    client({ clientId: "c1", repoName: "tehomio/tevel" }),
    client({ clientId: "c2", repoName: "tehomio/other" }),
    client({ clientId: "c3", repoName: "tehomio/stale", status: "CLIENT_STATUS_STALE" }),
  ];
  const states = { c1: withQuestion("q-managed"), c2: withQuestion("q-other"), c3: withQuestion("q-stale") };
  const texts = (managed: string[], cs = clients) =>
    activeQuestions({ clients: cs, states }, managed).map((q) => q.question.question);

  it("scopes to live managed clients, excluding live unmanaged and stale managed ones", () => {
    expect(texts(["tehomio/tevel", "tehomio/stale"])).toEqual(["q-managed"]);
  });

  it("falls back to every live client only when no repos are managed", () => {
    expect(texts([])).toEqual(["q-managed", "q-other"]);
  });

  it("returns nothing, not other repos' questions, when managed repos match no live client", () => {
    expect(texts(["tehomio/gone"])).toEqual([]);
  });
});

describe("supervisorAttentionCount", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("counts only needs-you escalations, never questions, approvals, open, digest, parked or triaging ones", () => {
    const supervisors = [
      supervisor({ supervisorId: "a", needsYouEscalations: 1, openEscalations: 4, digestEscalations: 9, pendingApprovals: 10 }),
      supervisor({ supervisorId: "b", needsYouEscalations: 2, parkedEscalations: 3, triagingEscalations: 6 }),
    ];
    expect(supervisorAttentionCount({ supervisors })).toBe(3);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub UI excludes `triaging` escalations from operator attention badges
  it("is zero with no needs-you escalation, and tolerates absent counts", () => {
    const supervisors = [
      supervisor({ openEscalations: 5, parkedEscalations: 4, triagingEscalations: 6 }),
      supervisor({ supervisorId: "old" }),
    ];
    expect(supervisorAttentionCount({ supervisors })).toBe(0);
  });
});

describe("escalation dispositions", () => {
  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub UI excludes `triaging` escalations from operator attention badges
  it("needs a decision unless parked, triaging or answered, failing open on empty, absent or unknown dispositions", () => {
    const needs = (disposition?: string) =>
      isEscalationNeedsDecision(escalation({ disposition: disposition as "needs_decision" | undefined }));
    expect([undefined, "", "needs_decision", "future-state"].map(needs)).toEqual([true, true, true, true]);
    expect(needs("parked")).toBe(false);
    expect(needs("triaging")).toBe(false);
    expect(needs("answered")).toBe(false);
    expect(isEscalationTriaging(escalation({ disposition: "triaging" }))).toBe(true);
    expect(isEscalationTriaging(escalation({ disposition: "parked" }))).toBe(false);
  });

  // @spec-ref: openspec/specs/lotan/web/dashboard-ui/spec.md#Hub shows only sev1 as needs-you, digest separately
  it("needs you only when the hub flags it and it still needs a decision", () => {
    expect(isEscalationNeedsYou(sev1Escalation())).toBe(true);
    expect(isEscalationNeedsYou(sev1Escalation({ needsYou: false }))).toBe(false);
    expect(isEscalationNeedsYou(sev1Escalation({ needsYou: undefined }))).toBe(false);
    // The UI never upgrades a sev1 the hub did not flag, nor a flag on an answered or parked record.
    expect(isEscalationNeedsYou(escalation({ severity: "sev1" }))).toBe(false);
    expect(isEscalationNeedsYou(sev1Escalation({ disposition: "answered" }))).toBe(false);
    expect(isEscalationNeedsYou(sev1Escalation({ disposition: "parked" }))).toBe(false);
    // A sev2 owner decision flagged by the hub counts as needs-you.
    expect(isEscalationNeedsYou(ownerDecisionEscalation())).toBe(true);
  });
});

describe("bucketEscalations", () => {
  // Precedence between overlapping signals; the per-group rendering is covered by the Supervisors screen tests.
  it("lets an answer outrank the needs-you flag, the chore kind outrank sev3, and the hub flag outrank severity", () => {
    const answered = sev1Escalation({ id: "esc-answered", disposition: "answered" });
    const chore = escalation({ id: "esc-chore", kind: CHORE_OVERDUE_KIND, flow: "chores", severity: "sev3" });
    const flagged = escalation({ id: "esc-flagged", severity: "sev3", needsYou: true, disposition: "needs_decision" });
    const b = bucketEscalations([answered, chore, flagged]);
    expect(b.digest.answered.map((e) => e.id)).toEqual(["esc-answered"]);
    expect(b.digest.chores.map((e) => e.id)).toEqual(["esc-chore"]);
    expect(b.needsYou.map((e) => e.id)).toEqual(["esc-flagged"]);
    expect(b.digest.inHand).toEqual([]);
  });
});

describe("scopedClients", () => {
  const clients = [
    client({ clientId: "c1", repoName: "tehomio/tevel" }),
    client({ clientId: "c2", repoName: "tehomio/stale", status: "CLIENT_STATUS_STALE" }),
    client({ clientId: "c3", repoName: "tehomio/other", status: "CLIENT_STATUS_STALE" }),
    client({ clientId: "w1", repoName: "local-alias", repoKey: "key1", mode: "worker", hubRepoId: "tehomio/shared" }),
  ];

  it("retains stale managed clients when includeStale is true and matches by hubRepoId", () => {
    const matched = scopedClients({ clients }, ["tehomio/tevel", "tehomio/stale", "tehomio/shared"], {
      includeStale: true,
    });
    expect(matched.map((c) => c.clientId)).toEqual(["c1", "c2", "w1"]);
  });
});

describe("exhaustedRunTarget", () => {
  const live = [client({ clientId: "c1" })];
  const states = { c1: exhaustedState("r1") };

  it("names the run only when a live client lists it as exhausted", () => {
    expect(exhaustedRunTarget({ clients: live, states }, escalation())).toEqual({ clientId: "c1", runId: "r1" });
  });

  it("is null when the escalation lacks a client or run", () => {
    expect(exhaustedRunTarget({ clients: live, states }, escalation({ clientId: "" }))).toBeNull();
    expect(exhaustedRunTarget({ clients: live, states }, escalation({ runId: undefined }))).toBeNull();
  });

  it("is null when the client is stale, unknown, or no longer lists the run as exhausted", () => {
    const stale = [client({ clientId: "c1", status: "CLIENT_STATUS_STALE" })];
    expect(exhaustedRunTarget({ clients: stale, states }, escalation())).toBeNull();
    expect(exhaustedRunTarget({ clients: [], states }, escalation())).toBeNull();
    expect(exhaustedRunTarget({ clients: live, states }, escalation({ runId: "r2" }))).toBeNull();
    const stuck = exhaustedState("r1");
    stuck.board!.fleet!.attention[0].kind = "stuck";
    expect(exhaustedRunTarget({ clients: live, states: { c1: stuck } }, escalation())).toBeNull();
    expect(exhaustedRunTarget({ clients: live, states: {} }, escalation())).toBeNull();
  });
});

class FakeEventSource {
  static instances: FakeEventSource[] = [];
  readyState = 0;
  closed = false;
  onopen: (() => void) | null = null;
  onerror: (() => void) | null = null;
  listeners = new Map<string, ((ev: MessageEvent<string>) => void)[]>();
  constructor(readonly url: string) {
    FakeEventSource.instances.push(this);
  }
  addEventListener(type: string, cb: (ev: MessageEvent<string>) => void) {
    const list = this.listeners.get(type) ?? [];
    list.push(cb);
    this.listeners.set(type, list);
  }
  emit(type: string, data: unknown) {
    const ev = new MessageEvent(type, { data: JSON.stringify(data) });
    for (const cb of this.listeners.get(type) ?? []) cb(ev);
  }
  close() {
    this.closed = true;
    this.readyState = 2;
  }
  open() {
    this.readyState = 1;
    this.onopen?.();
  }
  /** A dropped connection: 0 when the browser will retry it, 2 when it gave up. */
  drop(readyState: 0 | 2) {
    this.readyState = readyState;
    this.onerror?.();
  }
}

describe("useHubStream reconnects", () => {
  afterEach(() => {
    vi.useRealTimers();
    vi.unstubAllGlobals();
  });

  it("bumps reconnectVersion only when the stream opens again after dropping", () => {
    FakeEventSource.instances = [];
    vi.stubGlobal("EventSource", FakeEventSource);
    const { result } = renderHook(() => useHubStream());
    const es = FakeEventSource.instances[0];

    act(() => es.open());
    expect(result.current).toMatchObject({ connected: true, reconnectVersion: 0 });

    act(() => es.drop(0));
    expect(result.current.connected).toBe(false);
    act(() => es.open());
    expect(result.current).toMatchObject({ connected: true, reconnectVersion: 1 });
    expect(FakeEventSource.instances).toHaveLength(1);
  });

  it("subscribes to security SSE events and increments securityVersion", () => {
    FakeEventSource.instances = [];
    vi.stubGlobal("EventSource", FakeEventSource);
    const { result } = renderHook(() => useHubStream());
    const es = FakeEventSource.instances[0];

    act(() => es.open());
    expect(result.current.securityVersion).toBe(0);

    act(() => es.emit("security", { hubRepoId: "tehomio/lotan" }));
    expect(result.current.securityVersion).toBe(1);
  });

  it("reopens a stream the browser gave up on (e.g. a proxy 502) and counts it as a reconnect", () => {
    vi.useFakeTimers();
    FakeEventSource.instances = [];
    vi.stubGlobal("EventSource", FakeEventSource);
    const { result, unmount } = renderHook(() => useHubStream());
    const first = FakeEventSource.instances[0];
    act(() => first.open());

    act(() => first.drop(2));
    expect(result.current.connected).toBe(false);
    expect(first.closed).toBe(true);
    act(() => vi.advanceTimersByTime(999));
    expect(FakeEventSource.instances).toHaveLength(1);
    act(() => vi.advanceTimersByTime(1));
    expect(FakeEventSource.instances).toHaveLength(2);

    act(() => FakeEventSource.instances[1].open());
    expect(result.current).toMatchObject({ connected: true, reconnectVersion: 1 });

    // Unmounting closes the stream and cancels any pending reopen.
    act(() => FakeEventSource.instances[1].drop(2));
    unmount();
    act(() => vi.advanceTimersByTime(60_000));
    expect(FakeEventSource.instances).toHaveLength(2);
  });
});
