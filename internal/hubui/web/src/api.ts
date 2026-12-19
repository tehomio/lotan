// The hub's JSON API (docs/scheduler.md, "Hub server"). Every call is
// same-origin and carries the session cookie; failures throw ApiError carrying
// the hub's error code (UnauthorizedError for a 401).
import type {
  ApprovalFilter,
  ApprovalList,
  AuditFilter,
  AuditList,
  BacklogSearchResult,
  BenchCompareResult,
  BenchList,
  BenchRunDetail,
  ClearExhaustedResult,
  ClientList,
  DrainAddResult,
  HubDrainEntry,
  HubDrainList,
  HubInfo,
  HubRepoList,
  HubTokenList,
  KillPaneResult,
  LeaseInfo,
  LeaseList,
  MintTokenResponse,
  ReleaseTrainHoldsRequest,
  ReleaseTrainView,
  ServerApproval,
  RepoState,
  SupervisorApprovalVerdict,
  SupervisorControlAction,
  Terminal,
  TerminalList,
} from "./types";

export class ApiError extends Error {
  readonly status: number;
  readonly code: string;

  constructor(status: number, code: string, message: string) {
    super(message);
    this.name = "ApiError";
    this.status = status;
    this.code = code;
  }
}

/** A 401 from the hub: the browser has no valid session cookie yet. */
export class UnauthorizedError extends ApiError {
  constructor(code: string, message: string) {
    super(401, code, message);
    this.name = "UnauthorizedError";
  }
}

async function call<T>(method: string, path: string, body?: unknown): Promise<T> {
  const init: RequestInit = { method, headers: {}, credentials: "same-origin" };
  if (body !== undefined) {
    init.headers = { "Content-Type": "application/json" };
    init.body = JSON.stringify(body);
  }
  let resp: Response;
  try {
    resp = await fetch(path, init);
  } catch (err) {
    throw new ApiError(0, "network", err instanceof Error ? err.message : String(err));
  }
  if (!resp.ok) {
    let code = "http-" + resp.status;
    let message = resp.statusText || code;
    try {
      const e = (await resp.json()) as { error?: string; message?: string };
      if (e.error) code = e.error;
      if (e.message) message = e.message;
    } catch {
      // Not a JSON error body: keep the status text.
    }
    if (resp.status === 401) throw new UnauthorizedError(code, message);
    throw new ApiError(resp.status, code, message);
  }
  if (resp.status === 204) return undefined as T;
  return (await resp.json()) as T;
}

/** body plus each optional field that is non-empty (the hub treats absent as empty). */
function withOptional<T extends object>(body: T, optional: Record<string, string>): T & Record<string, string> {
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(optional)) if (v) out[k] = v;
  return { ...body, ...out };
}

const supervisor = (id: string) => `/api/v1/supervisors/${encodeURIComponent(id)}`;

const hubRepo = (id: string) => `/api/v1/repos/${encodeURIComponent(id)}`;

const client = (id: string) => `/api/v1/clients/${encodeURIComponent(id)}`;

export const api = {
  /** Exchanges the hub token for the HttpOnly session cookie. */
  createSession: (token: string) => call<void>("POST", "/api/v1/auth/session", { token }),
  /** Signs out: the hub clears the session cookie. */
  deleteSession: () => call<void>("DELETE", "/api/v1/auth/session"),
  hub: () => call<HubInfo>("GET", "/api/v1/hub"),
  clients: () => call<ClientList>("GET", "/api/v1/clients"),
  state: (id: string) => call<RepoState>("GET", `${client(id)}/state`),
  /** Forgets a stale client (409 client-live while it is still connected). */
  forget: (id: string) => call<void>("DELETE", client(id)),
  /** Clears a standalone client's exhaustion marker on one run. */
  clearExhausted: (id: string, runId: string, reason = "") =>
    call<ClearExhaustedResult>("POST", `${client(id)}/clear-exhausted`, withOptional({ runId }, { reason })),
  /** Admits a bead (or epic) to a standalone client's drain list. */
  drainAdd: (id: string, beadId: string, reason = "") =>
    call<DrainAddResult>("POST", `${client(id)}/drain-add`, withOptional({ beadId }, { reason })),
  /** Kills the worker pane an active run owns; paneId, when set, must be that pane. */
  killPane: (id: string, runId: string, paneId = "", reason = "") =>
    call<KillPaneResult>("POST", `${client(id)}/kill-pane`, withOptional({ runId }, { paneId, reason })),
  backlog: (id: string, q: string, limit = 50, epicsOnly = false) => {
    const params = new URLSearchParams({ q, limit: String(limit) });
    if (epicsOnly) params.set("epics_only", "1");
    return call<BacklogSearchResult>("GET", `${client(id)}/backlog?${params}`);
  },
  benchmarks: (id: string, limit = 50) => call<BenchList>("GET", `${client(id)}/benchmarks?limit=${limit}`),
  benchmarkRun: (id: string, runId: string, kind: "run" | "snapshot") =>
    call<BenchRunDetail>(
      "GET",
      `${client(id)}/benchmarks/runs/${encodeURIComponent(runId)}?${new URLSearchParams({ kind })}`,
    ),
  benchmarkCompare: (id: string, base: string, head: string) =>
    call<BenchCompareResult>("GET", `${client(id)}/benchmarks/compare?${new URLSearchParams({ base, head })}`),
  answer: (id: string, run: string, questionId: string, text: string) =>
    call<void>("POST", `${client(id)}/answers`, { run, questionId, text }),
  research: (id: string, bead: string) => call<void>("POST", `${client(id)}/research`, { bead }),
  terminals: (id: string) => call<TerminalList>("GET", `${client(id)}/terminals`),
  startTerminal: (id: string, machine: string, cwd: string, name: string) =>
    call<Terminal>("POST", `${client(id)}/terminals`, { machine, cwd, name }),
  killTerminal: (id: string, machine: string, terminal: string) =>
    call<void>("POST", `${client(id)}/terminals/kill`, { machine, terminal }),
  supervisorMessage: (id: string, text: string) => call<void>("POST", `${supervisor(id)}/messages`, { text }),
  supervisorApproval: (id: string, approvalId: string, verdict: SupervisorApprovalVerdict, note = "") =>
    call<void>("POST", `${supervisor(id)}/approvals/${encodeURIComponent(approvalId)}`, { verdict, note }),
  supervisorControl: (id: string, action: SupervisorControlAction) =>
    call<void>("POST", `${supervisor(id)}/control`, { action }),
  /** Removes a stale supervisor's registration. */
  deleteSupervisor: (id: string) => call<void>("DELETE", supervisor(id)),
  supervisorResolveEscalation: (id: string, escalationId: string) =>
    call<void>("POST", `${supervisor(id)}/escalations/${encodeURIComponent(escalationId)}/resolve`),
  removeTerminal: (id: string, machine: string, terminal: string) =>
    call<void>("POST", `${client(id)}/terminals/remove`, { machine, terminal }),
  hubRepos: () => call<HubRepoList>("GET", "/api/v1/repos"),
  hubDrains: (repoId: string) => call<HubDrainList>("GET", `${hubRepo(repoId)}/drains`),
  addHubDrain: (repoId: string, beadId: string, note = "") =>
    call<HubDrainEntry>("POST", `${hubRepo(repoId)}/drains`, { beadId, note }),
  removeHubDrain: (repoId: string, beadId: string) =>
    call<void>("DELETE", `${hubRepo(repoId)}/drains/${encodeURIComponent(beadId)}`),
  /** Clears a no-auto bead for unattended work under the shared drain holding it. */
  allowHubDrain: (repoId: string, beadId: string, note = "") =>
    call<HubDrainEntry>("POST", `${hubRepo(repoId)}/drains/${encodeURIComponent(beadId)}/allow`, withOptional({}, { note })),
  /** Live leases by default; pass states (or "all") for ended ones too. */
  leases: (states = "") => call<LeaseList>("GET", `/api/v1/leases${states ? `?${new URLSearchParams({ state: states })}` : ""}`),
  abortLease: (leaseId: string, reason = "") =>
    call<LeaseInfo>("POST", `/api/v1/leases/${encodeURIComponent(leaseId)}/abort`, { reason }),
  tokens: () => call<HubTokenList>("GET", "/api/v1/tokens"),
  mintToken: (name: string, repos: string[], role: "worker" | "admin" = "worker") =>
    call<MintTokenResponse>("POST", "/api/v1/tokens", { name, repos, role }),
  revokeToken: (tokenId: string) => call<void>("DELETE", `/api/v1/tokens/${encodeURIComponent(tokenId)}`),
  releaseTrain: (hubRepoId: string) => call<ReleaseTrainView>("GET", `${hubRepo(hubRepoId)}/release-train`),
  /** Human only: opens the capability window and approves its pending prompt. */
  openReleaseTrain: (hubRepoId: string, note = "") =>
    call<ReleaseTrainView>("POST", `${hubRepo(hubRepoId)}/release-train/open`, { note }),
  /** Human only: sets or clears deploy/release holds, or enters patch-only. */
  setReleaseTrainHolds: (hubRepoId: string, req: ReleaseTrainHoldsRequest) =>
    call<ReleaseTrainView>("POST", `${hubRepo(hubRepoId)}/release-train/holds`, req),
  approvals: (f: ApprovalFilter = {}) => {
    const params = new URLSearchParams();
    if (f.hubRepoId) params.set("hub_repo_id", f.hubRepoId);
    if (f.status) params.set("status", f.status);
    if (f.kind) params.set("kind", f.kind);
    const q = params.toString();
    return call<ApprovalList>("GET", `/api/v1/approvals${q ? `?${q}` : ""}`);
  },
  /** Human only: the first decision wins (409 already-decided afterwards). */
  decideApproval: (approvalId: string, decision: "approve" | "reject", note = "") =>
    call<ServerApproval>("POST", `/api/v1/approvals/${encodeURIComponent(approvalId)}/decide`, { decision, note }),
  /** The action audit log, newest first. */
  audit: (f: AuditFilter = {}) => {
    const params = new URLSearchParams();
    if (f.hubRepoId) params.set("hub_repo_id", f.hubRepoId);
    if (f.action) params.set("action", f.action);
    if (f.limit) params.set("limit", String(f.limit));
    const q = params.toString();
    return call<AuditList>("GET", `/api/v1/audit${q ? `?${q}` : ""}`);
  },
};

/** The server-sent-event URL following one managed supervisor. */
export const supervisorEventsURL = (id: string) => `${supervisor(id)}/events`;

/** The WebSocket URL attaching one terminal, relative to the page's origin. */
export function attachURL(
  clientId: string,
  machine: string,
  terminal: string,
  cols: number,
  rows: number,
  loc: Pick<Location, "protocol" | "host"> = window.location,
): string {
  const scheme = loc.protocol === "https:" ? "wss:" : "ws:";
  const q = new URLSearchParams({
    machine,
    terminal,
    cols: String(cols),
    rows: String(rows),
  });
  return `${scheme}//${loc.host}${client(clientId)}/terminals/attach?${q}`;
}

/** A short human message for any thrown value. */
export function errorText(err: unknown): string {
  if (err instanceof ApiError) return `${err.code}: ${err.message}`;
  return err instanceof Error ? err.message : String(err);
}
