// Live hub state: a reducer over the /api/v1/events server-sent events and
// the hook that feeds it. The stream opens with a snapshot (hub, clients, one
// state per client) and repeats it after a resync, so the reducer only ever
// replaces; it never needs a separate initial fetch.
import { createContext, useContext, useEffect, useReducer } from "react";
import type { ClientInfo, ClientList, HubInfo, RepoState, StateEvent } from "./types";

export interface HubState {
  /** Whether the event stream is open. */
  connected: boolean;
  hub: HubInfo | null;
  clients: ClientInfo[];
  /** Latest RepoState per client id. */
  states: Record<string, RepoState>;
  /** Bumped per client on every terminals event, to trigger a re-list. */
  terminalsVersion: Record<string, number>;
}

export type HubEvent =
  | { type: "connected" }
  | { type: "disconnected" }
  | { type: "hub"; data: HubInfo }
  | { type: "clients"; data: ClientList }
  | { type: "state"; data: StateEvent }
  | { type: "terminals"; data: { clientId: string } };

export const initialHubState: HubState = {
  connected: false,
  hub: null,
  clients: [],
  states: {},
  terminalsVersion: {},
};

export function hubReducer(s: HubState, ev: HubEvent): HubState {
  switch (ev.type) {
    case "connected":
      return { ...s, connected: true };
    case "disconnected":
      return { ...s, connected: false };
    case "hub":
      return { ...s, hub: ev.data };
    case "clients": {
      const clients = [...(ev.data.clients ?? [])].sort(
        (a, b) => a.repoKey.localeCompare(b.repoKey) || a.host.localeCompare(b.host),
      );
      // A forgotten client's state goes with it.
      const ids = new Set(clients.map((c) => c.clientId));
      const states: Record<string, RepoState> = {};
      for (const [id, st] of Object.entries(s.states)) if (ids.has(id)) states[id] = st;
      return { ...s, clients, states };
    }
    case "state": {
      const { clientId, state } = ev.data;
      const states = { ...s.states };
      if (state) states[clientId] = state;
      else delete states[clientId];
      return { ...s, states };
    }
    case "terminals": {
      const id = ev.data.clientId;
      return {
        ...s,
        terminalsVersion: { ...s.terminalsVersion, [id]: (s.terminalsVersion[id] ?? 0) + 1 },
      };
    }
  }
}

export const isLive = (c: ClientInfo | undefined) => c?.status === "CLIENT_STATUS_LIVE";

const STREAM_EVENTS = ["hub", "clients", "state", "terminals"] as const;

/** Subscribes to the hub's event stream for the component's lifetime. */
export function useHubStream(url = "/api/v1/events"): HubState {
  const [state, dispatch] = useReducer(hubReducer, initialHubState);
  useEffect(() => {
    const es = new EventSource(url);
    es.onopen = () => dispatch({ type: "connected" });
    // EventSource reconnects by itself; the next snapshot resyncs everything.
    es.onerror = () => dispatch({ type: "disconnected" });
    for (const name of STREAM_EVENTS) {
      es.addEventListener(name, (msg) => {
        try {
          dispatch({ type: name, data: JSON.parse((msg as MessageEvent<string>).data) } as HubEvent);
        } catch {
          // A malformed event is dropped; the next snapshot corrects state.
        }
      });
    }
    return () => es.close();
  }, [url]);
  return state;
}

export const HubContext = createContext<HubState>(initialHubState);

export const useHub = () => useContext(HubContext);
