import { describe, expect, it } from "vitest";
import { activeQuestions, exhaustedRunTarget, hubReducer, initialHubState, repoLabel, scopedClients } from "../src/hub";
import { client, escalation, exhaustedState, repoState, supervisor } from "./fixtures";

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
