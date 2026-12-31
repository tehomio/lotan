// The hub's JSON API (docs/scheduler.md, "Hub server"). Every call is
// same-origin and carries the session cookie; failures throw ApiError carrying
// the hub's error code (UnauthorizedError for a 401).
import type {
  ApprovalFilter,
  ApprovalList,
  AuditFilter,
  AuditList,
  AuthMethods,
  BacklogSearchResult,
  BenchCompareResult,
  BenchList,
  BenchRunDetail,
  ClearExhaustedResult,
  ClientList,
  DefectDetail,
  DefectList,
  DeploySoakList,
  DevOpsRegressionFilter,
  DevOpsRegressionList,
  DevOpsSeries,
  DevOpsSeriesKind,
  DevOpsSummary,
  DevOpsWindow,
  DrainAddResult,
  HubDeployAuthGrantRequest,
  HubDeployAuthStatus,
  HubDrainEntry,
  HubDrainList,
  HubInfo,
  HubRepoList,
  HubTokenList,
  IncidentCheckList,
  IncidentDetail,
  IncidentFilter,
  IncidentList,
  IncidentView,
  KillPaneResult,
  LeaseInfo,
  LeaseList,
  MintTokenResponse,
  PRMergeResult,
  PRUpdateBranchResult,
  ReleaseOwnerPutRequest,
  ReleaseOwnerView,
  ReleasePlanCreateRequest,
  ReleasePlanCreateResult,
  ReleasePlanDetail,
  ReleasePlanFilter,
  ReleasePlanList,
  ReleasePlanView,
  ReleasePRFilter,
  ReleasePRList,
  ReleasePromotionFilter,
  ReleasePromotionList,
  ReleaseQualificationFilter,
  ReleaseQualificationList,
  ReleaseQualificationRecordRequest,
  ReleaseQualificationView,
  ReleaseRunActionResult,
  ReleaseRunFilter,
  ReleaseRunList,
  ReleaseRunView,
  ReleaseSoakResult,
  ReleaseSoakVerdict,
  ReleaseTrainHoldsRequest,
  ReleaseTrainView,
  RunCheckResult,
  SecurityFinding,
  SecurityFindingFilter,
  SecurityFindingsResponse,
  SecurityRotationFilter,
  SecurityRotationsResponse,
  SecuritySummaryResponse,
  ServerApproval,
  RepoState,
  SupervisorApprovalVerdict,
  SupervisorControlAction,
  SupervisorRuntimeState,
  Terminal,
  TerminalList,
  TokenRole,
  WatcherRunnerList,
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

/**
 * The backoff before each retry of an idempotent GET that hit a transient
 * failure (a transport error or a gateway 502/503/504, e.g. a reverse proxy
 * restarting); each delay is jittered by ±20%. Tests may shorten it.
 */
export const retryPolicy: { delaysMs: readonly number[] } = { delaysMs: [250, 750, 1500] };

/** Transport failures (status 0) and gateway errors a retry can outlast. */
const TRANSIENT = new Set([0, 502, 503, 504]);

/** Whether err is a cancellation (an aborted fetch or retry wait), not a failure to show. */
export function isAbortError(err: unknown): boolean {
  return typeof err === "object" && err !== null && (err as { name?: unknown }).name === "AbortError";
}

function abortReason(signal: AbortSignal): unknown {
  return signal.reason ?? new DOMException("The operation was aborted.", "AbortError");
}

/** Waits ms, rejecting with the abort reason as soon as signal aborts. */
function wait(ms: number, signal?: AbortSignal): Promise<void> {
  return new Promise((resolve, reject) => {
    if (signal?.aborted) return reject(abortReason(signal));
    const onAbort = () => {
      clearTimeout(timer);
      reject(abortReason(signal!));
    };
    const timer = setTimeout(() => {
      signal?.removeEventListener("abort", onAbort);
      resolve();
    }, ms);
    signal?.addEventListener("abort", onAbort, { once: true });
  });
}

async function callOnce<T>(method: string, path: string, body: unknown, signal: AbortSignal | undefined): Promise<T> {
  const init: RequestInit = { method, headers: {}, credentials: "same-origin" };
  if (body !== undefined) {
    init.headers = { "Content-Type": "application/json" };
    init.body = JSON.stringify(body);
  }
  if (signal) init.signal = signal;
  let resp: Response;
  try {
    resp = await fetch(path, init);
  } catch (err) {
    // A cancellation is the caller's own doing, not a network failure.
    if (signal?.aborted || isAbortError(err)) throw err;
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

/**
 * One API request. An idempotent GET is retried with bounded, jittered
 * backoff (retryPolicy) on a transport error or a 502/503/504; a mutation, a
 * 4xx, a 500 or a 501 never is. Aborting signal cancels the fetch and any
 * pending retry wait, rejecting with an AbortError (see isAbortError); once
 * signal aborts, the call never resolves.
 */
async function call<T>(method: string, path: string, body?: unknown, signal?: AbortSignal): Promise<T> {
  const delays = method === "GET" ? retryPolicy.delaysMs : [];
  for (let attempt = 0; ; attempt++) {
    let result: T;
    try {
      result = await callOnce<T>(method, path, body, signal);
    } catch (err) {
      if (signal?.aborted) throw abortReason(signal);
      if (!(err instanceof ApiError) || !TRANSIENT.has(err.status) || attempt >= delays.length) throw err;
      await wait(delays[attempt] * (0.8 + Math.random() * 0.4), signal);
      continue;
    }
    // Aborted while the body was read: never hand a superseded caller a result.
    if (signal?.aborted) throw abortReason(signal);
    return result;
  }
}

/** An idempotent read: retried on transient failures, cancellable by signal. */
const get = <T>(path: string, signal?: AbortSignal) => call<T>("GET", path, undefined, signal);

/** body plus each optional field that is non-empty (the hub treats absent as empty). */
function withOptional<T extends object>(body: T, optional: Record<string, string>): T & Record<string, string> {
  const out: Record<string, string> = {};
  for (const [k, v] of Object.entries(optional)) if (v) out[k] = v;
  return { ...body, ...out };
}

/** "?k=v&..." of the non-empty params, or "" when there are none. */
function query(params: Record<string, string>): string {
  const q = new URLSearchParams();
  for (const [k, v] of Object.entries(params)) if (v) q.set(k, v);
  const out = q.toString();
  return out ? `?${out}` : "";
}

const supervisor = (id: string) => `/api/v1/supervisors/${encodeURIComponent(id)}`;

const hubRepo = (id: string) => `/api/v1/repos/${encodeURIComponent(id)}`;

const client = (id: string) => `/api/v1/clients/${encodeURIComponent(id)}`;

/**
 * The hub's OIDC sign-in route: a full-page navigation to it redirects to the
 * identity provider, and the hub returns the browser to returnTo (a path on the
 * hub; the hub sends anything it does not allow to its root) once signed in.
 * reauth asks the identity provider to authenticate the person again, even
 * with a live provider session (the step-up a dangerous action needs).
 */
export function oidcLoginURL(returnTo: string, { reauth = false }: { reauth?: boolean } = {}): string {
  const q = new URLSearchParams(reauth ? { reauth: "1", return: returnTo } : { return: returnTo });
  return `/api/v1/auth/oidc/login?${q}`;
}

export const api = {
  /** Exchanges the hub token for the HttpOnly session cookie. */
  createSession: (token: string) => call<void>("POST", "/api/v1/auth/session", { token }),
  /** Signs out: the hub clears the session cookie. */
  deleteSession: () => call<void>("DELETE", "/api/v1/auth/session"),
  /** The sign-in methods, version and capabilities; answered without a session. */
  authMethods: (signal?: AbortSignal) => get<AuthMethods>("/api/v1/auth/methods", signal),
  /**
   * Whether the hub offers SSO ("oidc" among its sign-in methods). Any failure,
   * an older hub without the route included, means no: admin-token sign-in
   * needs nothing from this call. Rejects only when signal aborts.
   */
  offersSSO: async (signal?: AbortSignal): Promise<boolean> => {
    try {
      const m = await api.authMethods(signal);
      return Array.isArray(m?.methods) && m.methods.includes("oidc");
    } catch (err) {
      if (signal?.aborted || isAbortError(err)) throw err;
      return false;
    }
  },
  hub: (signal?: AbortSignal) => get<HubInfo>("/api/v1/hub", signal),
  clients: (signal?: AbortSignal) => get<ClientList>("/api/v1/clients", signal),
  state: (id: string, signal?: AbortSignal) => get<RepoState>(`${client(id)}/state`, signal),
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
  backlog: (id: string, q: string, limit = 50, epicsOnly = false, signal?: AbortSignal) => {
    const params = new URLSearchParams({ q, limit: String(limit) });
    if (epicsOnly) params.set("epics_only", "1");
    return get<BacklogSearchResult>(`${client(id)}/backlog?${params}`, signal);
  },
  benchmarks: (id: string, limit = 50, signal?: AbortSignal) =>
    get<BenchList>(`${client(id)}/benchmarks?limit=${limit}`, signal),
  benchmarkRun: (id: string, runId: string, kind: "run" | "snapshot", signal?: AbortSignal) =>
    get<BenchRunDetail>(`${client(id)}/benchmarks/runs/${encodeURIComponent(runId)}?${new URLSearchParams({ kind })}`, signal),
  /**
   * Compares head with base. allowVersionMismatch opts in to comparing runs of
   * different dataset versions (the client refuses them otherwise); the query
   * parameter is sent only when set, so older hubs see the same request.
   */
  benchmarkCompare: (id: string, base: string, head: string, allowVersionMismatch = false, signal?: AbortSignal) =>
    get<BenchCompareResult>(
      `${client(id)}/benchmarks/compare?${new URLSearchParams({ base, head, ...(allowVersionMismatch && { allow_version_mismatch: "true" }) })}`,
      signal,
    ),
  answer: (id: string, run: string, questionId: string, text: string) =>
    call<void>("POST", `${client(id)}/answers`, { run, questionId, text }),
  research: (id: string, bead: string) => call<void>("POST", `${client(id)}/research`, { bead }),
  terminals: (id: string, signal?: AbortSignal) => get<TerminalList>(`${client(id)}/terminals`, signal),
  startTerminal: (id: string, machine: string, cwd: string, name: string) =>
    call<Terminal>("POST", `${client(id)}/terminals`, { machine, cwd, name }),
  killTerminal: (id: string, machine: string, terminal: string) =>
    call<void>("POST", `${client(id)}/terminals/kill`, { machine, terminal }),
  /**
   * One managed supervisor's latest runtime state, or null when it has none
   * to show: 404 before its first push, 409 while its runtime is offline.
   */
  supervisorRuntime: async (id: string, signal?: AbortSignal): Promise<SupervisorRuntimeState | null> => {
    try {
      return await get<SupervisorRuntimeState>(`${supervisor(id)}/runtime`, signal);
    } catch (err) {
      if (err instanceof ApiError && (err.status === 404 || err.status === 409)) return null;
      throw err;
    }
  },
  supervisorMessage: (id: string, text: string) => call<void>("POST", `${supervisor(id)}/messages`, { text }),
  supervisorApproval: (id: string, approvalId: string, verdict: SupervisorApprovalVerdict, note = "") =>
    call<void>("POST", `${supervisor(id)}/approvals/${encodeURIComponent(approvalId)}`, { verdict, note }),
  supervisorControl: (id: string, action: SupervisorControlAction) =>
    call<void>("POST", `${supervisor(id)}/control`, { action }),
  /** Removes a stale supervisor's registration. */
  deleteSupervisor: (id: string) => call<void>("DELETE", supervisor(id)),
  supervisorResolveEscalation: (id: string, escalationId: string) =>
    call<void>("POST", `${supervisor(id)}/escalations/${encodeURIComponent(escalationId)}/resolve`),
  /** Parks an open escalation out of the active queue; blank/false fields are omitted. */
  supervisorParkEscalation: (
    id: string,
    escalationId: string,
    reason = "",
    resumeCondition = "",
    opts: { expiresAt?: string; acknowledge?: boolean } = {},
  ) =>
    call<void>(
      "POST",
      `${supervisor(id)}/escalations/${encodeURIComponent(escalationId)}/park`,
      withOptional(opts.acknowledge ? { acknowledge: true } : {}, {
        reason,
        resumeCondition,
        expiresAt: opts.expiresAt ?? "",
      }),
    ),
  /**
   * Records the operator's answer to an open escalation: the runtime marks it
   * answered, remembers it for the subject (quiet until its state gets worse)
   * and forwards the text to the supervisor.
   */
  supervisorAnswerEscalation: (id: string, escalationId: string, text: string) =>
    call<void>("POST", `${supervisor(id)}/escalations/${encodeURIComponent(escalationId)}/answer`, { text }),
  /** Returns a parked escalation to needs_decision. */
  supervisorUnparkEscalation: (id: string, escalationId: string) =>
    call<void>("POST", `${supervisor(id)}/escalations/${encodeURIComponent(escalationId)}/unpark`),
  removeTerminal: (id: string, machine: string, terminal: string) =>
    call<void>("POST", `${client(id)}/terminals/remove`, { machine, terminal }),
  hubRepos: (signal?: AbortSignal) => get<HubRepoList>("/api/v1/repos", signal),
  hubDrains: (repoId: string, signal?: AbortSignal) => get<HubDrainList>(`${hubRepo(repoId)}/drains`, signal),
  addHubDrain: (repoId: string, beadId: string, note = "") =>
    call<HubDrainEntry>("POST", `${hubRepo(repoId)}/drains`, { beadId, note }),
  removeHubDrain: (repoId: string, beadId: string) =>
    call<void>("DELETE", `${hubRepo(repoId)}/drains/${encodeURIComponent(beadId)}`),
  /** Clears a no-auto bead for unattended work under the shared drain holding it. */
  allowHubDrain: (repoId: string, beadId: string, note = "") =>
    call<HubDrainEntry>("POST", `${hubRepo(repoId)}/drains/${encodeURIComponent(beadId)}/allow`, withOptional({}, { note })),
  /** Live leases by default; pass states (or "all") for ended ones too. */
  leases: (states = "", signal?: AbortSignal) =>
    get<LeaseList>(`/api/v1/leases${states ? `?${new URLSearchParams({ state: states })}` : ""}`, signal),
  abortLease: (leaseId: string, reason = "") =>
    call<LeaseInfo>("POST", `/api/v1/leases/${encodeURIComponent(leaseId)}/abort`, { reason }),
  tokens: (signal?: AbortSignal) => get<HubTokenList>("/api/v1/tokens", signal),
  mintToken: (name: string, repos: string[], role: TokenRole = "worker") =>
    call<MintTokenResponse>("POST", "/api/v1/tokens", { name, repos, role }),
  revokeToken: (tokenId: string) => call<void>("DELETE", `/api/v1/tokens/${encodeURIComponent(tokenId)}`),
  /** A repository's blanket deploy authorization, evaluated live against its deploy hold. */
  deployAuth: (hubRepoId: string, signal?: AbortSignal) =>
    get<HubDeployAuthStatus>(`${hubRepo(hubRepoId)}/deploy-auth`, signal),
  /** Human only: grants (or replaces) the blanket deploy authorization; set exactly one lifetime. */
  grantDeployAuth: (hubRepoId: string, req: HubDeployAuthGrantRequest) =>
    call<HubDeployAuthStatus>("PUT", `${hubRepo(hubRepoId)}/deploy-auth`, req),
  /** Human only: revokes the active grant (an idempotent 200 when none is active). */
  revokeDeployAuth: (hubRepoId: string, note = "") =>
    call<HubDeployAuthStatus>("DELETE", `${hubRepo(hubRepoId)}/deploy-auth`, withOptional({}, { note })),
  releaseTrain: (hubRepoId: string, signal?: AbortSignal) =>
    get<ReleaseTrainView>(`${hubRepo(hubRepoId)}/release-train`, signal),
  /** Current release owner for a repository (no record means supervisor). */
  releaseOwner: (hubRepoId: string, signal?: AbortSignal) =>
    get<ReleaseOwnerView>(`${hubRepo(hubRepoId)}/release-owner`, signal),
  /** Human only: takes over release ownership as the calling admin (409 owner-changed on stale generation). */
  takeReleaseOwner: (hubRepoId: string, req: ReleaseOwnerPutRequest = {}) =>
    call<ReleaseOwnerView>("PUT", `${hubRepo(hubRepoId)}/release-owner`, req),
  /** Human only: returns release ownership to the supervisor. */
  returnReleaseOwner: (hubRepoId: string) =>
    call<ReleaseOwnerView>("DELETE", `${hubRepo(hubRepoId)}/release-owner`),
  /** Human only: opens the capability window and approves its pending prompt. */
  openReleaseTrain: (hubRepoId: string, note = "") =>
    call<ReleaseTrainView>("POST", `${hubRepo(hubRepoId)}/release-train/open`, { note }),
  /** Human only: sets or clears deploy/release holds, or enters patch-only. */
  setReleaseTrainHolds: (hubRepoId: string, req: ReleaseTrainHoldsRequest) =>
    call<ReleaseTrainView>("POST", `${hubRepo(hubRepoId)}/release-train/holds`, req),
  /**
   * Merges pull request number pinned to headSha (409 head-moved when it has
   * moved). override: true is an admin's one-off release-train override: still
   * refused 409 under a release hold or unless CI is green and the branch clean.
   */
  mergePR: (hubRepoId: string, number: number, headSha: string, opts: { method?: string; override?: boolean } = {}) =>
    call<PRMergeResult>("POST", `${hubRepo(hubRepoId)}/prs/${number}/merge`, {
      headSha,
      ...(opts.method ? { method: opts.method } : {}),
      ...(opts.override ? { override: true } : {}),
    }),
  /** Merges the base branch into the pull request's branch (409 merge-conflict when it cannot). */
  updatePRBranch: (hubRepoId: string, number: number, headSha = "") =>
    call<PRUpdateBranchResult>("POST", `${hubRepo(hubRepoId)}/prs/${number}/update-branch`, withOptional({}, { headSha })),
  /** DevOps velocity over a window (501 unsupported when the hub has no DevOps store). */
  devopsSummary: (hubRepoId: string, window: DevOpsWindow, signal?: AbortSignal) =>
    get<DevOpsSummary>(`${hubRepo(hubRepoId)}/devops/summary?${new URLSearchParams({ window })}`, signal),
  /** One commit-ordered series with its change points; subject narrows to a workflow (or names the suite). */
  devopsSeries: (hubRepoId: string, kind: DevOpsSeriesKind, window: DevOpsWindow, subject = "", signal?: AbortSignal) => {
    const params = new URLSearchParams({ kind, window });
    if (subject) params.set("subject", subject);
    return get<DevOpsSeries>(`${hubRepo(hubRepoId)}/devops/series?${params}`, signal);
  },
  /** Recorded regressions, newest first. */
  devopsRegressions: (hubRepoId: string, f: DevOpsRegressionFilter = {}, signal?: AbortSignal) => {
    const params = new URLSearchParams();
    if (f.status) params.set("status", f.status);
    if (f.kind) params.set("kind", f.kind);
    if (f.limit) params.set("limit", String(f.limit));
    const q = params.toString();
    return get<DevOpsRegressionList>(`${hubRepo(hubRepoId)}/devops/regressions${q ? `?${q}` : ""}`, signal);
  },
  /** Deduplicated escaped defects and the breaker state, newest first (501 without the defects flow). */
  defects: (hubRepoId: string, limit = 100, signal?: AbortSignal) =>
    get<DefectList>(`${hubRepo(hubRepoId)}/defects?${new URLSearchParams({ limit: String(limit) })}`, signal),
  /** One defect with its recent events and escape retros. */
  defect: (hubRepoId: string, defectId: string, signal?: AbortSignal) =>
    get<DefectDetail>(`${hubRepo(hubRepoId)}/defects/${encodeURIComponent(defectId)}`, signal),
  /** Post-deploy verify and soak windows, newest first (501 without the defects flow). */
  soaks: (hubRepoId: string, limit = 20, signal?: AbortSignal) =>
    get<DeploySoakList>(`${hubRepo(hubRepoId)}/soaks?${new URLSearchParams({ limit: String(limit) })}`, signal),
  approvals: (f: ApprovalFilter = {}, signal?: AbortSignal) => {
    const params = new URLSearchParams();
    if (f.hubRepoId) params.set("hub_repo_id", f.hubRepoId);
    if (f.status) params.set("status", f.status);
    if (f.kind) params.set("kind", f.kind);
    const q = params.toString();
    return get<ApprovalList>(`/api/v1/approvals${q ? `?${q}` : ""}`, signal);
  },
  /** Tracked Release Please pull requests, optionally narrowed to one repository and to states. */
  releasePRs: (f: ReleasePRFilter = {}, signal?: AbortSignal) => {
    const params = new URLSearchParams();
    if (f.hubRepoId) params.set("repo", f.hubRepoId);
    if (f.states?.length) params.set("state", f.states.join(","));
    const q = params.toString();
    return get<ReleasePRList>(`/api/v1/release-prs${q ? `?${q}` : ""}`, signal);
  },
  /** Release plans of one repository, newest first (?state= comma-joined, ?component=). */
  releasePlans: (hubRepoId: string, f: ReleasePlanFilter = {}, signal?: AbortSignal) =>
    get<ReleasePlanList>(
      `${hubRepo(hubRepoId)}/release-plans${query({ state: f.states?.join(",") ?? "", component: f.component ?? "", limit: f.limit ? String(f.limit) : "" })}`,
      signal,
    ),
  /** One release plan with its RC qualifications (404 release-plan-not-found). */
  releasePlan: (hubRepoId: string, planId: string, signal?: AbortSignal) =>
    get<ReleasePlanDetail>(`${hubRepo(hubRepoId)}/release-plans/${encodeURIComponent(planId)}`, signal),
  /**
   * Scores candidates into a plan (risk class and migration collision check);
   * a batchable or solo plan opens a release-plan-approve card (409 release-plan-exists).
   */
  createReleasePlan: (hubRepoId: string, req: ReleasePlanCreateRequest) =>
    call<ReleasePlanCreateResult>("POST", `${hubRepo(hubRepoId)}/release-plans`, req),
  /**
   * Human (admin) only: promotes a plan once headSha (default: the plan's RC
   * head) has a passing or admin-waived attestation (409
   * rc-qualification-required, release-train-blocked,
   * migration-version-collision or invalid-plan-state otherwise).
   */
  promoteReleasePlan: (hubRepoId: string, planId: string, headSha = "", note = "") =>
    call<ReleasePlanView>(
      "POST",
      `${hubRepo(hubRepoId)}/release-plans/${encodeURIComponent(planId)}/promote`,
      withOptional({}, { headSha, note }),
    ),
  /** Freezes a plan (409 invalid-plan-state once released or cancelled). */
  freezeReleasePlan: (hubRepoId: string, planId: string, reason = "") =>
    call<ReleasePlanView>("POST", `${hubRepo(hubRepoId)}/release-plans/${encodeURIComponent(planId)}/freeze`, withOptional({}, { reason })),
  /** RC qualifications of one repository, newest first. */
  releaseQualifications: (hubRepoId: string, f: ReleaseQualificationFilter = {}, signal?: AbortSignal) =>
    get<ReleaseQualificationList>(
      `${hubRepo(hubRepoId)}/release-qualifications${query({
        plan_id: f.planId ?? "",
        head_sha: f.headSha ?? "",
        component: f.component ?? "",
        status: f.status ?? "",
        limit: f.limit ? String(f.limit) : "",
      })}`,
      signal,
    ),
  /** Records or updates an RC qualification and its readiness attestation (CI and the CLI post these). */
  recordReleaseQualification: (hubRepoId: string, req: ReleaseQualificationRecordRequest) =>
    call<ReleaseQualificationView>("POST", `${hubRepo(hubRepoId)}/release-qualifications`, req),
  /**
   * Human (admin) only: waives a qualification, pinned to headSha (409
   * head-mismatch when it moved, qualification-superseded); reason is required.
   */
  waiveReleaseQualification: (hubRepoId: string, qualId: string, headSha: string, reason: string) =>
    call<ReleaseQualificationView>(
      "POST",
      `${hubRepo(hubRepoId)}/release-qualifications/${encodeURIComponent(qualId)}/waive`,
      { headSha, reason },
    ),
  /** Ring 0/1/2 promotion rows of one repository, newest first. */
  releasePromotions: (hubRepoId: string, f: ReleasePromotionFilter = {}, signal?: AbortSignal) =>
    get<ReleasePromotionList>(
      `${hubRepo(hubRepoId)}/release-promotions${query({
        plan_id: f.planId ?? "",
        release_tag: f.releaseTag ?? "",
        component: f.component ?? "",
        ring: f.ring ?? "",
        status: f.status ?? "",
        limit: f.limit ? String(f.limit) : "",
      })}`,
      signal,
    ),
  /**
   * Reports a Ring 1 soak: healthy opens Ring 2 and releases the plan; failed
   * sets the release hold and patch-only and freezes every queued plan.
   */
  reportReleaseSoak: (hubRepoId: string, promoId: string, result: ReleaseSoakVerdict, reason = "") =>
    call<ReleaseSoakResult>(
      "POST",
      `${hubRepo(hubRepoId)}/release-promotions/${encodeURIComponent(promoId)}/soak-result`,
      withOptional({ result }, { reason }),
    ),
  /** Release runs of one repository, newest first, without their details (?state= comma-joined). */
  releaseRuns: (hubRepoId: string, f: ReleaseRunFilter = {}, signal?: AbortSignal) =>
    get<ReleaseRunList>(
      `${hubRepo(hubRepoId)}/release-runs${query({ state: f.states?.join(",") ?? "", limit: f.limit ? String(f.limit) : "" })}`,
      signal,
    ),
  /**
   * One release run with its plan contents, soak and baseline, the current
   * attempt's steps, open requests and, once it updates the fleet, each host
   * group's on-target, lagging and offline hosts (404 release-run-not-found).
   */
  releaseRun: (hubRepoId: string, runId: string, signal?: AbortSignal) =>
    get<ReleaseRunView>(`${hubRepo(hubRepoId)}/release-runs/${encodeURIComponent(runId)}`, signal),
  /**
   * Human only: continues a run that needs a person at its stored step, or
   * with retry starts the next attempt (409 under another release owner or a
   * refused transition).
   */
  resumeReleaseRun: (hubRepoId: string, runId: string, retry: boolean, note = "") =>
    call<ReleaseRunActionResult>(
      "POST",
      `${hubRepo(hubRepoId)}/release-runs/${encodeURIComponent(runId)}/resume`,
      withOptional(retry ? { retry: true } : {}, { note }),
    ),
  /** Human only: ends the run (409 once released or cancelled). */
  cancelReleaseRun: (hubRepoId: string, runId: string, reason = "") =>
    call<ReleaseRunActionResult>("POST", `${hubRepo(hubRepoId)}/release-runs/${encodeURIComponent(runId)}/cancel`, withOptional({}, { reason })),
  /** Human only: records that a person ran the operator step the run waits on (409 release-step-not-waiting). */
  confirmReleaseStep: (hubRepoId: string, runId: string, stepId: string, note = "") =>
    call<ReleaseRunActionResult>(
      "POST",
      `${hubRepo(hubRepoId)}/release-runs/${encodeURIComponent(runId)}/steps/${encodeURIComponent(stepId)}/confirm`,
      withOptional({}, { note }),
    ),
  /** Human only: the first decision wins (409 already-decided afterwards). */
  decideApproval: (approvalId: string, decision: "approve" | "reject", note = "") =>
    call<ServerApproval>("POST", `/api/v1/approvals/${encodeURIComponent(approvalId)}/decide`, { decision, note }),
  /** The action audit log, newest first. */
  audit: (f: AuditFilter = {}, signal?: AbortSignal) => {
    const params = new URLSearchParams();
    if (f.hubRepoId) params.set("hub_repo_id", f.hubRepoId);
    if (f.action) params.set("action", f.action);
    if (f.limit) params.set("limit", String(f.limit));
    const q = params.toString();
    return get<AuditList>(`/api/v1/audit${q ? `?${q}` : ""}`, signal);
  },
  /** Read-only security summary (KPI counts, secret-leak totals, and periodic audits). */
  securitySummary: (hubRepoId: string, signal?: AbortSignal) =>
    get<SecuritySummaryResponse>(`${hubRepo(hubRepoId)}/security/summary`, signal),
  /** Read-only redacted security findings for a hub repository, most recently seen first. */
  securityFindings: (hubRepoId: string, f: SecurityFindingFilter = {}, signal?: AbortSignal) => {
    const params = new URLSearchParams();
    if (f.kind) params.set("kind", f.kind);
    if (f.severity) params.set("severity", f.severity);
    if (f.status) params.set("status", f.status);
    if (f.source) params.set("source", f.source);
    const q = params.toString();
    return get<SecurityFindingsResponse>(`${hubRepo(hubRepoId)}/security/findings${q ? `?${q}` : ""}`, signal);
  },
  /** Read-only redacted detail for a single security finding. */
  securityFinding: (hubRepoId: string, findingId: string, signal?: AbortSignal) =>
    get<SecurityFinding>(`${hubRepo(hubRepoId)}/security/findings/${encodeURIComponent(findingId)}`, signal),
  /** Read-only credential rotation runs for a hub repository, newest first. */
  securityRotations: (hubRepoId: string, f: SecurityRotationFilter = {}, signal?: AbortSignal) => {
    const params = new URLSearchParams();
    if (f.rule) params.set("rule", f.rule);
    if (f.status) params.set("status", f.status);
    const q = params.toString();
    return get<SecurityRotationsResponse>(`${hubRepo(hubRepoId)}/security/rotations${q ? `?${q}` : ""}`, signal);
  },
  /** A repository's incidents, most recently seen first (?status=&active=&service=&sourceKind=&parent=&roots=&limit=). */
  incidents: (hubRepoId: string, f: IncidentFilter = {}, signal?: AbortSignal) =>
    get<IncidentList>(
      `${hubRepo(hubRepoId)}/incidents${query({
        status: f.status ?? "",
        active: f.active ? "true" : "",
        service: f.service ?? "",
        sourceKind: f.sourceKind ?? "",
        parent: f.parent ?? "",
        roots: f.roots ? "true" : "",
        limit: f.limit ? String(f.limit) : "",
      })}`,
      signal,
    ),
  /** One incident with its evidence, event and action timeline and blast-radius children (404 incident-not-found). */
  incident: (hubRepoId: string, incidentId: string, signal?: AbortSignal) =>
    get<IncidentDetail>(`${hubRepo(hubRepoId)}/incidents/${encodeURIComponent(incidentId)}`, signal),
  /** Operator: resolves an incident (resolving a resolved one is a no-op). */
  resolveIncident: (hubRepoId: string, incidentId: string, note = "") =>
    call<IncidentView>("POST", `${hubRepo(hubRepoId)}/incidents/${encodeURIComponent(incidentId)}/resolve`, withOptional({}, { note })),
  /** Operator: suppresses an incident (409 incident-resolved once resolved). */
  suppressIncident: (hubRepoId: string, incidentId: string, note = "") =>
    call<IncidentView>("POST", `${hubRepo(hubRepoId)}/incidents/${encodeURIComponent(incidentId)}/suppress`, withOptional({}, { note })),
  /** The newest run of each patrol check (the health strip), or with check one check's recent runs. */
  watcherChecks: (hubRepoId: string, check = "", signal?: AbortSignal) =>
    get<IncidentCheckList>(`${hubRepo(hubRepoId)}/watcher/checks${query({ check })}`, signal),
  /**
   * Operator: dispatches a check now, whatever its schedule (202; 409
   * check-in-flight, 503 no-runner, 404 check-not-found).
   */
  runWatcherCheck: (hubRepoId: string, check: string) =>
    call<RunCheckResult>("POST", `${hubRepo(hubRepoId)}/watcher/run-check`, { check }),
  /** The connected watcher runners whose repository the session covers. */
  watcherRunners: (signal?: AbortSignal) => get<WatcherRunnerList>("/api/v1/watcher/runners", signal),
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

/**
 * The hub's refusal of a dangerous action (merge, deploy, token
 * administration, ...) from a sign-in-with-SSO session whose sign-in is older
 * than the hub's re-authentication window: signing in again lets it through.
 */
export const STEP_UP_REQUIRED = "step-up-required";

/** Whether text, an errorText, is a step-up-required refusal. */
export function isStepUpText(text: string): boolean {
  return text.startsWith(`${STEP_UP_REQUIRED}: `);
}
