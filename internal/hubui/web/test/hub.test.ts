import { describe, expect, it } from "vitest";
import { hubReducer, initialHubState } from "../src/hub";
import { client, repoState } from "./fixtures";

describe("hubReducer", () => {
  it("applies the stream snapshot and later state events", () => {
    let s = hubReducer(initialHubState, {
      type: "clients",
      data: { clients: [client({ clientId: "b", repoKey: "zeta" }), client({ clientId: "a", repoKey: "alpha" })] },
    });
    s = hubReducer(s, { type: "state", data: { clientId: "a", state: repoState() } });

    expect(s.clients.map((c) => c.repoKey)).toEqual(["alpha", "zeta"]);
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
});
