// Live hub state: a reducer over the /api/v1/events server-sent events and
// the hook that feeds it. The stream opens with a snapshot (hub, clients, one
// state per client) and repeats it after a resync, so the reducer only ever
// replaces; it never needs a separate initial fetch.
import { createContext, useContext, useEffect, useReducer } from "react";
import type {
  ClientInfo,
  ClientList,
  HubInfo,
  QuestionView,
  RepoState,
  StateEvent,
  SupervisorEscalation,
  SupervisorInfo,
  SupervisorList,
} from "./types";

export interface HubState {
  /** Whether the event stream is open. */
  connected: boolean;
  hub: HubInfo | null;
  clients: ClientInfo[];
  supervisors: SupervisorInfo[];
  /** Latest RepoState per client id. */
  states: Record<string, RepoState>;
  /** Bumped per client on every terminals event, to trigger a re-list. */
  terminalsVersion: Record<string, number>;
  /** Bumped on every drains or leases event, to trigger a re-fetch of the shared view. */
  sharedVersion: number;
  /** Bumped on every release-train event, to re-fetch a repo's mode and holds. */
  releaseTrainVersion: number;
  /** Bumped on every approvals event, to re-fetch the server-held approvals. */
  approvalsVersion: number;
  /** Bumped on every release-prs event, to re-fetch the tracked Release Please pull requests. */
  releasePRsVersion: number;
  /**
   * Bumped on every deploy-auth event (a grant or revocation) and every
   * release-train event (its deploy hold gates the grant), to re-fetch the
   * blanket deploy authorization.
   */
  deployAuthVersion: number;
  /**
   * Bumped per hub repository on every defects event (a defect, deploy soak
   * or retro changed), to re-fetch that repository's Defects tab.
   */
  defectsVersion: Record<string, number>;
  /**
   * Bumped per hub repository on every release-pipeline event (a release
   * plan, RC qualification or promotion ring changed), to re-fetch that
   * repository's Releases tab.
   */
  releasePipelineVersion: Record<string, number>;
  /** Bumped per hub repository on every devops event, to re-fetch its velocity views. */
  devopsVersion: Record<string, number>;
  /** Bumped on every security event, to re-fetch security findings, rotations and audits. */
  securityVersion: number;
  /**
   * Bumped per hub repository on every incidents event (an incident, its
   * timeline, a patrol check run or a remediation action changed), to
   * re-fetch that repository's Incidents tab.
   */
  incidentsVersion: Record<string, number>;
  /**
   * Bumped per hub repository on every release-runs event (a release run or
   * one of its steps changed: a step, the soak's minute sample, the fleet),
   * to re-fetch that repository's running release.
   */
  releaseRunsVersion: Record<string, number>;
  /**
   * Bumped each time the event stream opens again after dropping, so REST
   * panels re-fetch whatever failed or went stale while the hub (or a proxy in
   * front of it) was unreachable.
   */
  reconnectVersion: number;
}

export type HubEvent =
  | { type: "connected"; resumed?: boolean }
  | { type: "disconnected" }
  | { type: "hub"; data: HubInfo }
  | { type: "clients"; data: ClientList }
  | { type: "supervisors"; data: SupervisorList }
  | { type: "state"; data: StateEvent }
  | { type: "terminals"; data: { clientId: string } }
  | { type: "drains"; data: { hubRepoId: string } }
  | { type: "leases"; data: { hubRepoId: string } }
  | { type: "release-train"; data: { hubRepoId: string } }
  | { type: "approvals"; data: { hubRepoId: string } }
  | { type: "defects"; data: { hubRepoId: string } }
  | { type: "release-prs"; data: { hubRepoId: string } }
  | { type: "release-pipeline"; data: { hubRepoId: string } }
  | { type: "release-runs"; data: { hubRepoId: string } }
  | { type: "devops"; data: { hubRepoId: string } }
  | { type: "security"; data: { hubRepoId: string } }
  | { type: "incidents"; data: { hubRepoId: string } }
  | { type: "deploy-auth"; data: { hubRepoId: string } };

export const initialHubState: HubState = {
  connected: false,
  hub: null,
  clients: [],
  supervisors: [],
  states: {},
  terminalsVersion: {},
  sharedVersion: 0,
  releaseTrainVersion: 0,
  approvalsVersion: 0,
  defectsVersion: {},
  releasePipelineVersion: {},
  releaseRunsVersion: {},
  releasePRsVersion: 0,
  deployAuthVersion: 0,
  devopsVersion: {},
  securityVersion: 0,
  incidentsVersion: {},
  reconnectVersion: 0,
};

/** Whether a registered client is a dedicated beadless watcher runner (`mode === "watcher-runner"`). */
export const isWatcherRunner = (c: Pick<ClientInfo, "mode"> | undefined): boolean => c?.mode === "watcher-runner";

/** Whether a registered client is a repository build worker or standalone loop (never a watcher runner). */
export const isBuildClient = (c: Pick<ClientInfo, "mode"> | undefined): boolean => Boolean(c) && !isWatcherRunner(c);

/** Partitions registered clients into repository build loops/workers and watcher runners. */
export function partitionClients(clients: readonly ClientInfo[]): {
  buildClients: ClientInfo[];
  watcherRunners: ClientInfo[];
} {
  const buildClients: ClientInfo[] = [];
  const watcherRunners: ClientInfo[] = [];
  for (const c of clients) {
    if (isWatcherRunner(c)) watcherRunners.push(c);
    else buildClients.push(c);
  }
  return { buildClients, watcherRunners };
}

function baseRepoLabel(c: ClientInfo): string {
  const name = c.repoName?.trim();
  if (name) return name;
  const root = c.repoRoot?.trim();
  if (root) {
    const segs = root.split(/[\\/]+/).filter(Boolean);
    if (segs.length > 0) return segs[segs.length - 1];
  }
  return c.repoKey || c.clientId;
}

/** Repository scope label for a client (repoName -> repoRoot basename -> repoKey -> clientId), without host suffix. */
export function clientRepoScope(c: ClientInfo): string {
  return baseRepoLabel(c);
}

/**
 * Human-readable display label for a registered client:
 * repoName -> repoRoot basename -> repoKey/clientId, disambiguating collisions
 * among peers of the same role (build loops vs watcher runners) by host (and
 * short clientId suffix if two peers share label and host).
 */
export function repoLabel(client: ClientInfo, allClients: readonly ClientInfo[] = []): string {
  const base = baseRepoLabel(client);
  const runner = isWatcherRunner(client);
  const peers = allClients.filter((other) => isWatcherRunner(other) === runner && baseRepoLabel(other) === base);
  if (peers.length <= 1) return base;
  const sameHost = peers.filter((other) => other.host === client.host);
  const shortId = client.clientId.slice(0, 8);
  if (sameHost.length <= 1) {
    return client.host ? `${base} (${client.host})` : `${base} (${shortId})`;
  }
  return client.host ? `${base} (${client.host}, ${shortId})` : `${base} (${shortId})`;
}

export function hubReducer(s: HubState, ev: HubEvent): HubState {
  switch (ev.type) {
    case "connected":
      return {
        ...s,
        connected: true,
        reconnectVersion: ev.resumed ? s.reconnectVersion + 1 : s.reconnectVersion,
      };
    case "disconnected":
      return { ...s, connected: false };
    case "hub":
      return { ...s, hub: ev.data };
    case "clients": {
      const raw = [...(ev.data.clients ?? [])];
      const clients = raw.sort(
        (a, b) =>
          repoLabel(a, raw).localeCompare(repoLabel(b, raw)) ||
          a.host.localeCompare(b.host) ||
          a.clientId.localeCompare(b.clientId),
      );
      // A forgotten client's state goes with it.
      const ids = new Set(clients.map((c) => c.clientId));
      const states: Record<string, RepoState> = {};
      for (const [id, st] of Object.entries(s.states)) if (ids.has(id)) states[id] = st;
      return { ...s, clients, states };
    }
    case "supervisors": {
      const supervisors = [...(ev.data.supervisors ?? [])].sort(
        (a, b) => a.host.localeCompare(b.host) || a.supervisorId.localeCompare(b.supervisorId),
      );
      return { ...s, supervisors };
    }
    case "state": {
      const { clientId, state } = ev.data;
      const states = { ...s.states };
      if (state) states[clientId] = state;
      else delete states[clientId];
      return { ...s, states };
    }
    case "drains":
    case "leases":
      return { ...s, sharedVersion: s.sharedVersion + 1 };
    case "release-train":
      return { ...s, releaseTrainVersion: s.releaseTrainVersion + 1, deployAuthVersion: s.deployAuthVersion + 1 };
    case "deploy-auth":
      return { ...s, deployAuthVersion: s.deployAuthVersion + 1 };
    case "approvals":
      return { ...s, approvalsVersion: s.approvalsVersion + 1 };
    case "defects": {
      const id = ev.data.hubRepoId;
      return { ...s, defectsVersion: { ...s.defectsVersion, [id]: (s.defectsVersion[id] ?? 0) + 1 } };
    }
    case "release-prs":
      return { ...s, releasePRsVersion: s.releasePRsVersion + 1 };
    case "release-pipeline": {
      const id = ev.data.hubRepoId;
      return {
        ...s,
        releasePipelineVersion: { ...s.releasePipelineVersion, [id]: (s.releasePipelineVersion[id] ?? 0) + 1 },
      };
    }
    case "release-runs": {
      const id = ev.data.hubRepoId;
      return { ...s, releaseRunsVersion: { ...s.releaseRunsVersion, [id]: (s.releaseRunsVersion[id] ?? 0) + 1 } };
    }
    case "devops": {
      const id = ev.data.hubRepoId;
      return { ...s, devopsVersion: { ...s.devopsVersion, [id]: (s.devopsVersion[id] ?? 0) + 1 } };
    }
    case "security":
      return { ...s, securityVersion: s.securityVersion + 1 };
    case "incidents": {
      const id = ev.data.hubRepoId;
      return { ...s, incidentsVersion: { ...s.incidentsVersion, [id]: (s.incidentsVersion[id] ?? 0) + 1 } };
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

export const isSupervisorLive = (s: SupervisorInfo | undefined) => s?.status === "SUPERVISOR_STATUS_LIVE";

export const isSupervisorDegraded = (s: SupervisorInfo | undefined) => s?.status === "SUPERVISOR_STATUS_DEGRADED";

export const isSupervisorStale = (s: SupervisorInfo | undefined) =>
  Boolean(s) && !isSupervisorLive(s) && !isSupervisorDegraded(s);

/** Whether a connected supervisor authenticated with an admin token instead of a scoped supervisor token. */
export const isSupervisorAdminToken = (s: SupervisorInfo | undefined) =>
  Boolean(s && (isSupervisorLive(s) || isSupervisorDegraded(s)) && s.managedRuntime !== false && s.credentialRole === "admin");

const STREAM_EVENTS = ["hub", "clients", "supervisors", "state", "terminals", "drains", "leases", "release-train", "approvals", "defects", "release-prs", "release-pipeline", "release-runs", "devops", "security", "incidents", "deploy-auth"] as const;

/** How long to wait before reopening a stream the browser gave up on, by attempt. */
export const STREAM_REOPEN_DELAYS_MS = [1_000, 2_000, 5_000, 10_000, 30_000] as const;

const EVENT_SOURCE_CLOSED = 2;

/**
 * Subscribes to the hub's event stream for the component's lifetime.
 * EventSource retries a dropped connection by itself, but gives up for good
 * when a retry gets a non-stream answer (a reverse proxy's 502, say); then the
 * stream is reopened here with backoff. Every open that follows a drop is
 * dispatched as resumed, bumping reconnectVersion.
 */
export function useHubStream(url = "/api/v1/events"): HubState {
  const [state, dispatch] = useReducer(hubReducer, initialHubState);
  useEffect(() => {
    let es: EventSource | null = null;
    let dropped = false;
    let reopenAttempt = 0;
    let reopenTimer: ReturnType<typeof setTimeout> | undefined;
    const open = () => {
      const src = new EventSource(url);
      es = src;
      src.onopen = () => {
        dispatch({ type: "connected", resumed: dropped });
        dropped = false;
        reopenAttempt = 0;
      };
      src.onerror = () => {
        dropped = true;
        dispatch({ type: "disconnected" });
        // The next snapshot resyncs everything once the stream is back.
        if (src.readyState === EVENT_SOURCE_CLOSED && es === src && reopenTimer === undefined) {
          src.close();
          const delay = STREAM_REOPEN_DELAYS_MS[Math.min(reopenAttempt++, STREAM_REOPEN_DELAYS_MS.length - 1)];
          reopenTimer = setTimeout(() => {
            reopenTimer = undefined;
            open();
          }, delay);
        }
      };
      for (const name of STREAM_EVENTS) {
        src.addEventListener(name, (msg) => {
          try {
            dispatch({ type: name, data: JSON.parse((msg as MessageEvent<string>).data) } as HubEvent);
          } catch {
            // A malformed event is dropped; the next snapshot corrects state.
          }
        });
      }
    };
    open();
    return () => {
      clearTimeout(reopenTimer);
      reopenTimer = undefined;
      es?.close();
      es = null;
    };
  }, [url]);
  return state;
}

export const HubContext = createContext<HubState>(initialHubState);

export const useHub = () => useContext(HubContext);

/** A pending worker question together with the client/repo that asked it. */
export interface ActiveQuestion {
  clientId: string;
  /** Display label of the repo the question belongs to. */
  repo: string;
  question: QuestionView;
}

const norm = (v: string | undefined) => (v ?? "").trim().toLowerCase();

/** Every name a managed-repo entry may use to refer to this client's repo. */
function clientRepoNames(c: ClientInfo): Set<string> {
  const names = new Set<string>();
  for (const v of [c.repoName, c.repoKey, c.repoRoot, c.hubRepoId, baseRepoLabel(c)]) {
    if (norm(v)) names.add(norm(v));
  }
  const root = c.repoRoot?.trim();
  if (root) {
    const segs = root.split(/[\\/]+/).filter(Boolean);
    if (segs.length > 0) names.add(norm(segs[segs.length - 1]));
  }
  return names;
}

/**
 * Repository build clients belonging to a supervisor's managed repos (watcher
 * runners are excluded because they never hold bead leases, drains or worker
 * questions). Only when the supervisor declares no managed repos at all does
 * it fall back to every build client; a non-empty managed set never leaks
 * unmanaged repos.
 */
export function scopedClients(
  s: Pick<HubState, "clients">,
  managedRepos: readonly string[] = [],
  { includeStale = false }: { includeStale?: boolean } = {},
): ClientInfo[] {
  const pool = s.clients.filter((c) => isBuildClient(c) && (includeStale || isLive(c)));
  const managed = new Set((managedRepos ?? []).map(norm).filter(Boolean));
  if (managed.size === 0) return pool;
  return pool.filter((c) => [...clientRepoNames(c)].some((n) => managed.has(n)));
}

/**
 * Pending worker questions (`lotan ask`) from the hub's per-client state:
 * those of live clients in the supervisor's managed repos. Only when the
 * supervisor declares no managed repos at all does it fall back to every live
 * client; a non-empty managed set never leaks unmanaged repos' questions.
 */
export function activeQuestions(
  s: Pick<HubState, "clients" | "states">,
  managedRepos: readonly string[] = [],
): ActiveQuestion[] {
  const clients = scopedClients(s, managedRepos);
  const out: ActiveQuestion[] = [];
  for (const c of clients) {
    for (const question of s.states[c.clientId]?.board?.fleet?.questions ?? []) {
      out.push({ clientId: c.clientId, repo: repoLabel(c, s.clients), question });
    }
  }
  return out;
}

/**
 * The run an escalation's Clear exhaustion action would clear: only when the
 * escalation names both a client and a run, that client is live, and the hub's
 * state for it still lists the run as exhausted. Otherwise null.
 */
export function exhaustedRunTarget(
  s: Pick<HubState, "clients" | "states">,
  e: Pick<SupervisorEscalation, "clientId" | "runId">,
): { clientId: string; runId: string } | null {
  const clientId = e.clientId ?? "";
  const runId = e.runId ?? "";
  if (!clientId || !runId) return null;
  if (!isLive(s.clients.find((c) => c.clientId === clientId))) return null;
  const attention = s.states[clientId]?.board?.fleet?.attention ?? [];
  return attention.some((r) => r.run === runId && r.kind === "exhausted") ? { clientId, runId } : null;
}

/** Whether the operator parked an escalation out of the active queue; empty disposition is needs_decision. */
export const isEscalationParked = (e: Pick<SupervisorEscalation, "disposition">) => e.disposition === "parked";

/** Whether the supervisor's LLM is still triaging an escalation; it is not the operator's until it fails open. */
export const isEscalationTriaging = (e: Pick<SupervisorEscalation, "disposition">) => e.disposition === "triaging";

/** Whether the operator answered an escalation: it stays quiet until its state gets worse. */
export const isEscalationAnswered = (e: Pick<SupervisorEscalation, "disposition">) => e.disposition === "answered";

/**
 * Whether an escalation waits on a decision: anything neither parked,
 * triaging nor answered, so an empty or unrecognized disposition fails open
 * to needing a decision, as the hub counts it.
 */
export const isEscalationNeedsDecision = (e: Pick<SupervisorEscalation, "disposition">) =>
  !isEscalationParked(e) && !isEscalationTriaging(e) && !isEscalationAnswered(e);

/**
 * Whether an escalation needs the operator now. The hub decides (a sev1 alert
 * or an owner-only decision, needs_decision, not answered, confirmed or past
 * the check grace) and stamps needsYou; the UI never upgrades anything else.
 */
export const isEscalationNeedsYou = (e: Pick<SupervisorEscalation, "disposition" | "needsYou">) =>
  e.needsYou === true && isEscalationNeedsDecision(e);

/** The runtime kind of an overdue human chore (a bead with a due date that came back once). */
export const CHORE_OVERDUE_KIND = "chore-overdue";

/** The digest's groups, in display order. */
export type DigestGroup = "decision" | "chores" | "inHand" | "answered" | "closed";

/**
 * A supervisor's escalations split for display. needsYou is the only part
 * that waits on a person; digest, parked and triaging never count as waiting.
 */
export interface EscalationBuckets {
  needsYou: SupervisorEscalation[];
  digest: Record<DigestGroup, SupervisorEscalation[]>;
  parked: SupervisorEscalation[];
  triaging: SupervisorEscalation[];
}

/**
 * Splits open escalations (and the recently closed ones) into needs-you,
 * the digest groups, parked and triaging. In the digest: an overdue chore,
 * a sev3 the supervisor handles itself ("in hand"), an answered one, and any
 * other open decision that is not needs-you ("your decision, not urgent").
 * Needs-you items keep the runtime's order, except that one whose state got
 * worse (whatChanged) comes first.
 */
export function bucketEscalations(
  open: readonly SupervisorEscalation[] = [],
  recentlyClosed: readonly SupervisorEscalation[] = [],
): EscalationBuckets {
  const b: EscalationBuckets = {
    needsYou: [],
    digest: { decision: [], chores: [], inHand: [], answered: [], closed: [...recentlyClosed] },
    parked: [],
    triaging: [],
  };
  for (const e of open) {
    if (isEscalationTriaging(e)) b.triaging.push(e);
    else if (isEscalationParked(e)) b.parked.push(e);
    else if (isEscalationAnswered(e)) b.digest.answered.push(e);
    else if (isEscalationNeedsYou(e)) b.needsYou.push(e);
    else if (e.kind === CHORE_OVERDUE_KIND) b.digest.chores.push(e);
    else if (e.severity === "sev3") b.digest.inHand.push(e);
    else b.digest.decision.push(e);
  }
  b.needsYou.sort((x, y) => Number(Boolean(y.whatChanged)) - Number(Boolean(x.whatChanged)));
  return b;
}

/** How many items a set of digest groups holds. */
export const digestSize = (d: Record<DigestGroup, SupervisorEscalation[]>) =>
  d.decision.length + d.chores.length + d.inHand.length + d.answered.length + d.closed.length;

/**
 * What waits on the operator across the supervisors: only the escalations the
 * hub flags as needs-you (sev1 alerts and owner-only decisions). Routine
 * digest, parked and triaging escalations and approvals keep their own neutral
 * counts and never raise this one.
 */
export function supervisorAttentionCount(s: Pick<HubState, "supervisors">): number {
  return s.supervisors.reduce((n, sup) => n + (sup.needsYouEscalations ?? 0), 0);
}
