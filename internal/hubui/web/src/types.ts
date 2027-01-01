// Hand-written mirrors of the hub's protojson shapes
// (proto/lotan/hub/v1/{hub,http}.proto). The hub marshals with
// EmitUnpopulated, so scalars and lists are always present; messages may be
// null when unset. Times are RFC 3339 UTC strings, durations Go duration text.

export type ClientStatus =
  | "CLIENT_STATUS_UNSPECIFIED"
  | "CLIENT_STATUS_LIVE"
  | "CLIENT_STATUS_STALE";

export interface HubInfo {
  serverVersion: string;
  minVersion: string;
  staleAfter: string;
}

/** GET /api/v1/auth/methods: answered without a session (AuthMethods in http.proto). */
export interface AuthMethods {
  serverVersion: string;
  /** "token", plus "oidc" when the hub offers SSO; "none" alone without authentication. */
  methods: string[];
  capabilities: string[];
}

/** Registered client mode: repository build loops ("standalone" or "worker") vs beadless watcher runners. */
export type ClientMode = "standalone" | "worker" | "watcher-runner";

export interface ClientInfo {
  clientId: string;
  repoKey: string;
  repoRoot: string;
  repoName?: string;
  host: string;
  clientVersion: string;
  status: ClientStatus;
  registeredAt: string;
  lastSeen: string;
  /** Dispatch mode: "standalone" (or empty), "worker", or "watcher-runner". */
  mode?: ClientMode | (string & {});
  /** What a worker-mode loop (or runner, when populated) can run; unset for a standalone client. */
  capabilities?: WorkerCapabilities | null;
  /** Worker-mode: slots the loop can take a lease on now (0 for standalone and watcher-runner clients). */
  freeSlots?: number;
  /** Worker-mode: leases the loop holds now (0 for standalone and watcher-runner clients). */
  activeLeases?: number;
  /** Canonical cross-host hub repository id; empty for standalone and watcher-runner clients. */
  hubRepoId?: string;
}

export interface WorkerCapabilities {
  harnesses: string[];
  providers: string[];
  models: string[];
  os: string;
  arch: string;
  tags: string[];
  maxSlots: number;
}

export interface ClientList {
  clients: ClientInfo[];
}

export type SupervisorStatus =
  | "SUPERVISOR_STATUS_UNSPECIFIED"
  | "SUPERVISOR_STATUS_LIVE"
  | "SUPERVISOR_STATUS_STALE"
  | "SUPERVISOR_STATUS_DEGRADED";

export interface SupervisorInfo {
  supervisorId: string;
  host: string;
  statusText: string;
  terminalClientId: string;
  terminalMachine: string;
  terminalId: string;
  managedRepos: string[];
  status: SupervisorStatus;
  registeredAt: string;
  lastSeen: string;
  /** Managed-runtime fields: zero (or absent) unless managedRuntime is true. */
  managedRuntime?: boolean;
  contextTokens?: number;
  contextHighTokens?: number;
  pendingApprovals?: number;
  inFlightSubagents?: number;
  /** Open escalations awaiting an operator decision (never parked ones); absent from older hubs. */
  openEscalations?: number;
  /** Escalations the operator parked out of the active queue; absent from older hubs. */
  parkedEscalations?: number;
  /** Escalations still under the supervisor's LLM triage, never waiting on the operator; absent from older hubs. */
  triagingEscalations?: number;
  /**
   * Escalations that need the operator now: needs_decision, unanswered and
   * checked by the hub — either a sev1 alert or an owner-only decision. The
   * only escalation count that waits on a person; a subset of openEscalations.
   */
  needsYouEscalations?: number;
  /** Escalations in the digest (open but not needs-you or triaging, plus recently closed); never waiting. */
  digestEscalations?: number;
  /** Role of the credential the supervisor authenticated with ("supervisor" or "admin"); empty or absent when unknown. */
  credentialRole?: string;
  /** Why the supervisor is degraded; empty or absent when not degraded. */
  degradedReason?: string;
}

export interface SupervisorList {
  supervisors: SupervisorInfo[];
}

export interface StateEvent {
  clientId: string;
  state: RepoState | null;
}

export interface RepoState {
  board: BoardView | null;
  closedThisSession: string[];
  composedAt: string;
}

export interface BoardView {
  generatedAt: string;
  mode: string;
  refreshSeconds: number;
  scheduler: SchedulerView | null;
  tracker: TrackerView | null;
  drains: DrainView[];
  fleet: FleetView | null;
}

export interface SchedulerView {
  failing: boolean;
  failingSince: string;
  error: string;
}

export interface TrackerView {
  ok: boolean;
  error: string;
}

export interface DrainBlocker {
  id: string;
  status: string;
  priority: number;
  /** Blocker bead title; empty on outside blockers and from older hubs. */
  title?: string;
}

// The epic's closeout in flight (its PR, then its release). protojson omits
// empty strings and zero numbers, so every field but stage may be absent.
export interface DrainCloseout {
  stage: string;
  prNumber?: number;
  prUrl?: string;
  prCi?: string;
  mergeSha?: string;
  releaseMode?: string;
  releasePrMerge?: string;
  releasePrNumber?: number;
  releasePrUrl?: string;
  releaseRunId?: string;
  releaseRunUrl?: string;
  releaseTag?: string;
  detail?: string;
  updatedAt?: string;
}

export interface DrainView {
  id: string;
  kind: string;
  title: string;
  status: string;
  priority: number;
  rank: number;
  maxPriority?: number | null;
  note: string;
  total: number;
  closed: number;
  workable: number;
  blocked: string[];
  needsHuman: string[];
  noAuto: string[];
  pulledIn: string[];
  outside: DrainBlocker[];
  done: boolean;
  setBy: string;
  setAt: string;
  closeout?: DrainCloseout | null;
  // Older hubs and clients omit these; absent reads as none, not wedged.
  /** Unfinished beads that run only after the epic's integration lands on the default branch. */
  postMerge?: string[];
  /** No workable and no in-progress work is left: the drain waits on a person. */
  wedged?: boolean;
  /** One line on what holds a wedged drain. */
  wedgedReason?: string;
  /** Unfinished blockers of the drain's own epic; nothing is workable while any remains. */
  waitingOn?: DrainBlocker[];
}

export interface RunTerminal {
  machine: string;
  terminal: string;
}

export interface RunView {
  run: string;
  bead: string;
  title: string;
  stage: string;
  lifecycle: string;
  workflow: string;
  pane: string;
  branch: string;
  pr: string;
  needsInput: boolean;
  kind: string;
  reason: string;
  since: string;
  terminal: RunTerminal | null;
}

export interface QuestionView {
  run: string;
  questionId: string;
  question: string;
  askedBy: string;
  options: string[];
  askedAt: string;
  /** Whether only an admin may answer this question (`lotan ask --admin-only`). */
  adminOnly?: boolean;
}

export interface RequestView {
  bead: string;
  title: string;
  requestedAt: string;
}

export interface BeadView {
  bead: string;
  title: string;
  priority: number;
}

export interface FindingView {
  id: string;
  title: string;
  severity: string;
  status: string;
}

export interface ApprovalView {
  runId: string;
  root: string;
  title: string;
  waitingSince: string;
  findings: FindingView[];
}

export interface FleetView {
  tabBase: string;
  source: string;
  cutoff: number;
  inProgress: RunView[];
  attention: RunView[];
  questions: QuestionView[];
  researchPending: RequestView[];
  researchApprovals: ApprovalView[];
  researchEligible: BeadView[];
}

export interface BacklogBead {
  id: string;
  title: string;
  status: string;
  priority: number;
  type: string;
  labels: string[];
  closedAt: string;
}

export interface BacklogSearchResult {
  beads: BacklogBead[];
  truncated: boolean;
}

export interface Machine {
  id: string;
  name: string;
  local: boolean;
  reachable: boolean;
}

export interface Terminal {
  machine: string;
  id: string;
  name: string;
  labels: Record<string, string>;
  fleet: string;
  bead: string;
  state: string;
  cwd: string;
}

export interface TerminalList {
  machines: Machine[];
  terminals: Terminal[];
}

// Benchmarks: protojson of the Bench* messages in proto/lotan/hub/v1/hub.proto.
export type BenchVerdict = "keep" | "revise" | "reject" | "run-more" | "";

export interface BenchSnapshotSummary {
  id: string;
  datasetId: string;
  datasetVersion: string;
  gitSha: string;
  createdAt: string;
  harness: string;
  model: string;
  tier: string;
  matrix: string;
  repeats: number;
  verdict: string;
  verdictReason: string;
  /** Harness version the run was measured with; absent from older clients. */
  harnessVersion?: string;
}

export interface BenchRunSummary {
  id: string;
  /** "run" for a stored run, "snapshot" for a committed one. */
  source: string;
  datasetId: string;
  datasetVersion: string;
  gitSha: string;
  createdAt: string;
  harness: string;
  model: string;
  tier: string;
  matrix: string;
  repeats: number;
  status: string;
  verdict: string;
  verdictReason: string;
  /** Harness version the run was measured with; absent from older clients. */
  harnessVersion?: string;
}

export interface BenchList {
  snapshots: BenchSnapshotSummary[];
  runs: BenchRunSummary[];
}

export interface BenchArmSummary {
  arm: string;
  trials: number;
  valid: number;
  passed: number;
  passRate: number;
  wilsonLo: number;
  wilsonHi: number;
  passAtK: number;
  passPowK: number;
  meanTokens: number;
  meanUsd: number;
  usdKnown: boolean;
  meanWallMs: number;
  meanCacheHitRatio: number;
  paretoOptimal: boolean;
  // Additive fields: older clients and legacy runs omit them, so each is
  // optional and meaningful only when its *Known flag is true.
  /** Mean of per-task median tokens per trial. */
  medianTokens?: number;
  /** Mean of per-task median USD per trial; priced only when usdKnown too. */
  medianUsd?: number;
  medianKnown?: boolean;
  /** USD cost per passing trial. */
  costPerPassUsd?: number;
  costPerPassKnown?: boolean;
  /** Fraction of valid trials within the efficiency limits. */
  efficiencyPassRate?: number;
  efficiencyKnown?: boolean;
}

export interface BenchTaskArmMetric {
  taskId: string;
  arm: string;
  passRate: number;
  passPowK: number;
  meanTokens: number;
  meanUsd: number;
  usdKnown: boolean;
  medianTokens?: number;
  medianUsd?: number;
  medianKnown?: boolean;
}

export interface BenchRunDetail {
  summary?: BenchRunSummary;
  arms: BenchArmSummary[];
  tasks: BenchTaskArmMetric[];
}

export interface BenchArmDelta {
  arm: string;
  basePassRate: number;
  headPassRate: number;
  passRateDelta: number;
  passPowKDelta: number;
  meanTokensDelta: number;
  meanUsdDelta: number;
  usdKnown: boolean;
  basePareto: boolean;
  headPareto: boolean;
  medianTokensDelta?: number;
  medianUsdDelta?: number;
  /** Whether both sides have known medians. */
  medianKnown?: boolean;
}

export interface BenchTaskDelta {
  taskId: string;
  arm: string;
  basePassRate: number;
  headPassRate: number;
  delta: number;
}

export interface BenchCompareResult {
  baseId: string;
  headId: string;
  verdict: string;
  verdictReason: string;
  signTestP: number;
  armDeltas: BenchArmDelta[];
  taskDeltas: BenchTaskDelta[];
  datasetId: string;
  arm: string;
  onlyBase: string[];
  onlyHead: string[];
  wins: number;
  losses: number;
  ties: number;
  baseDatasetVersion?: string;
  headDatasetVersion?: string;
  /** Set when the comparison is allowed despite a caveat, e.g. a dataset version mismatch. */
  warning?: string;
}

// Managed supervisor runtime (SupervisorConnect), served per supervisor by
// /api/v1/supervisors/{id}/runtime and .../events.

export interface SupervisorContextMeter {
  estimatedTokens: number;
  trimHighTokens: number;
  trimTargetTokens: number;
  trimCount: number;
  lastTrimAt: string;
}

export interface SupervisorPlugin {
  name: string;
  version: string;
  enabled: boolean;
}

export interface SupervisorSubagent {
  id: string;
  kind: string;
  repo: string;
  target: string;
  persona: string;
  startedAt: string;
  status: string;
}

export interface SupervisorApproval {
  id: string;
  kind: string;
  repo: string;
  summary: string;
  details: string;
  createdAt: string;
}

/** Suggested operator action on an escalation; empty when none. */
export type SupervisorEscalationAction = "" | "clear-exhausted" | "reply" | "close-bead" | "owner-decision";

/**
 * Whether an escalation waits on the operator, was parked, is still under
 * the supervisor's LLM triage (it fails open to needs_decision at its
 * deadline), or was answered (quiet until its state gets worse); empty means
 * needs_decision.
 */
export type SupervisorEscalationDisposition = "needs_decision" | "parked" | "triaging" | "answered";

/** Escalation severity: sev1 needs a person now, sev2 is not urgent, sev3 is FYI; empty from an older runner. */
export type SupervisorEscalationSeverity = "sev1" | "sev2" | "sev3";

/** A condition the supervisor could not resolve and handed to the operator. */
export interface SupervisorEscalation {
  id: string;
  dedupKey: string;
  /** Flow that raised it; empty when the supervisor raised it itself. */
  flow?: string;
  kind: string;
  repo?: string;
  target?: string;
  summary: string;
  /** Empty until the supervisor has a root-cause diagnosis. */
  diagnosis?: string;
  recommendation?: string;
  suggestedAction?: SupervisorEscalationAction | string;
  /** Hub client id of the loop it concerns (or its checkout path). */
  clientId?: string;
  runId?: string;
  beadId?: string;
  createdAt: string;
  updatedAt: string;
  /** Absent or empty on older runners: treat as "needs_decision". */
  disposition?: SupervisorEscalationDisposition | "";
  /** Why the operator parked it; empty when not parked. */
  parkedReason?: string;
  /** When to pick it back up; empty when not parked. */
  resumeCondition?: string;
  /** When it was parked, RFC 3339 UTC; empty when not parked. */
  parkedAt?: string;
  /** When a parked escalation lapses and reopens to needs_decision, RFC 3339 UTC; empty when not parked or no expiry. */
  parkedUntil?: string;
  /** Authenticated operator who acknowledged parking it; empty when not acknowledged. */
  parkedAckBy?: string;
  /** When the triage question reached the supervisor, RFC 3339 UTC; empty while queued or not triaging. */
  triageDeliveredAt?: string;
  /** When the triage fails open to needs_decision, RFC 3339 UTC; empty when not triaging. */
  triageDeadlineAt?: string;
  /** Whether the triage deadline was already extended (at most once). */
  triageExtended?: boolean;
  /** Severity; empty or absent from an older runner. */
  severity?: SupervisorEscalationSeverity | "";
  /** What is at risk, one sentence; empty when unknown. */
  impact?: string;
  /** Classes at risk: production, data, redundancy, security or release. */
  atRisk?: string[];
  /** What the escalation is about, so one subject appears once (e.g. "owner/repo|pr|#3604"). */
  subject?: string;
  /** The condition whose disappearance closes it (e.g. "alert:truenas|disk-1"); empty when none. */
  cause?: string;
  /** What got worse since the operator's answer (e.g. "severity sev2->sev1"); empty unless reopened. */
  whatChanged?: string;
  /** The operator's answer; empty when not answered. */
  answer?: string;
  /** When it was answered, RFC 3339 UTC; empty when not answered. */
  answeredAt?: string;
  /** Hub actor name of who answered (e.g. "oidc:ada"); empty when local or unanswered. */
  answeredBy?: string;
  /** Hub role of who answered (e.g. "admin" or "operator"); empty when local or unanswered. */
  answerRole?: string;
  /** Whether the answer came from a non-admin role and authorizes no privileged action. */
  answerInformationOnly?: boolean;
  /** When it closed, RFC 3339 UTC; set only on recently closed records. */
  closedAt?: string;
  /** Why it closed; set only on recently closed records. */
  closeReason?: string;
  /** When the hub last confirmed its cause still holds, RFC 3339 UTC; empty when never checked. */
  checkedAt?: string;
  /** Set by the hub: needs_decision, not answered, checked (or past grace), and either a sev1 alert or an owner-only decision. */
  needsYou?: boolean;
}

export interface SupervisorStatusSnapshot {
  generatedAt: string;
  summaryText: string;
  instances: DrainView[];
}

export interface SupervisorRuntimeState {
  supervisorId: string;
  updatedAt: string;
  sessionGeneration: number;
  pluginFingerprint: string;
  recyclePending: boolean;
  recycleReason: string;
  activeTurn: boolean;
  context: SupervisorContextMeter | null;
  activeSkills: string[];
  activePlugins: SupervisorPlugin[];
  inFlightSubagents: SupervisorSubagent[];
  pendingApprovals: SupervisorApproval[];
  resetCounters: Record<string, number>;
  lastStatusSnapshot: SupervisorStatusSnapshot | null;
  /** Open escalations, oldest first; absent from older runners. */
  escalations?: SupervisorEscalation[];
  /** Escalations closed in the last 24 hours, newest first, with closedAt and closeReason; absent from older runners. */
  recentlyClosed?: SupervisorEscalation[];
  /** Whether the supervisor is degraded (connected but not working wakes); absent from older runners. */
  degraded?: boolean;
  /** Why the supervisor is degraded; empty or absent when not degraded. */
  degradedReason?: string;
}

export type SupervisorEventKind =
  | "SUPERVISOR_EVENT_KIND_UNSPECIFIED"
  | "SUPERVISOR_EVENT_KIND_CHAT_DELTA"
  | "SUPERVISOR_EVENT_KIND_MESSAGE_END"
  | "SUPERVISOR_EVENT_KIND_OPERATOR_MESSAGE"
  | "SUPERVISOR_EVENT_KIND_WAKE"
  | "SUPERVISOR_EVENT_KIND_TOOL_START"
  | "SUPERVISOR_EVENT_KIND_TOOL_END"
  | "SUPERVISOR_EVENT_KIND_APPROVAL_CREATED"
  | "SUPERVISOR_EVENT_KIND_APPROVAL_RESOLVED"
  | "SUPERVISOR_EVENT_KIND_CONTEXT_METER"
  | "SUPERVISOR_EVENT_KIND_STATUS_SNAPSHOT"
  | "SUPERVISOR_EVENT_KIND_RECYCLE_STATE";

export interface SupervisorEvent {
  kind: SupervisorEventKind;
  at: string;
  text: string;
  wakeReason: string;
  toolName: string;
  recyclePending: boolean;
  recycleReason: string;
  approval: SupervisorApproval | null;
  context: SupervisorContextMeter | null;
  statusSnapshot: SupervisorStatusSnapshot | null;
}

export type SupervisorApprovalVerdict =
  | "SUPERVISOR_APPROVAL_VERDICT_APPROVED"
  | "SUPERVISOR_APPROVAL_VERDICT_REJECTED";

export type SupervisorControlAction = "trim" | "recycle" | "wake" | "self_release";

// Hub-dispatched shared state: repositories keyed by hubRepoId, their shared
// drains, bead leases and the bearer tokens (GET /api/v1/{repos,leases,tokens}).

export interface HubRepoInfo {
  hubRepoId: string;
  repoName: string;
  doltHost: string;
  doltPort: number;
  doltDatabase: string;
  doltPrefix: string;
  gitRemoteUrl: string;
  defaultBranch: string;
  configOverride: boolean;
  updatedAt: string;
  /** Unset when the hub has no tracker access. */
  tracker: TrackerView | null;
  /** The repository's blanket deploy authorization; unset when it could not be evaluated (or an older hub). */
  deployAuth?: HubDeployAuthStatus | null;
}

// Repo-level blanket deploy authorization (GET/PUT/DELETE
// /api/v1/repos/{id}/deploy-auth). Times are RFC 3339 UTC.

/** A grant's state: none, active, expired or revoked. */
export type DeployAuthState = "none" | "active" | "expired" | "revoked";

/** A repository's stored blanket deploy grant. */
export interface HubDeployAuthGrant {
  /** Opaque id; changes whenever the grant is replaced. */
  grantId: string;
  grantedBy: string;
  grantedAt: string;
  /** Empty when noExpiry. */
  expiresAt: string;
  noExpiry: boolean;
  note: string;
}

/** A repository's deploy authorization, evaluated live against its release train's deploy hold. */
export interface HubDeployAuthStatus {
  hubRepoId: string;
  /** Whether a grant is active now (not expired, not revoked). */
  active: boolean;
  /** Whether deploys are authorized in effect: an active grant and no deploy hold. */
  effective: boolean;
  status: DeployAuthState | (string & {});
  deployHold: boolean;
  /** Why deploys are held; empty when not held. */
  holdReason: string;
  /** The stored grant; null when status is none. */
  grant: HubDeployAuthGrant | null;
  revokedBy: string;
  revokedAt: string;
  revokeNote: string;
  evaluatedAt: string;
}

/** The body of PUT deploy-auth: exactly one of duration, expiresAt or noExpiry. */
export interface HubDeployAuthGrantRequest {
  /** Go duration text, e.g. "4h" or "90m". */
  duration?: string;
  /** Absolute expiry, RFC 3339, in the future. */
  expiresAt?: string;
  noExpiry?: boolean;
  /** Operator note, at most 256 bytes. */
  note?: string;
}

export interface HubRepoList {
  repos: HubRepoInfo[];
}

export interface HubDrainEntry {
  hubRepoId: string;
  beadId: string;
  kind: string;
  rank: number;
  maxPriority?: number | null;
  note: string;
  setBy: string;
  setAt: string;
  allowed: string[];
  closeout: DrainCloseout | null;
  closeoutFails: number;
  /** Live scope progress; unset when the tracker is unreachable. */
  progress: DrainView | null;
}

export interface HubDrainList {
  hubRepoId: string;
  drains: HubDrainEntry[];
  /** The repository's blanket deploy authorization; unset when it could not be evaluated. */
  deployAuth?: HubDeployAuthStatus | null;
}

export type LeaseState = "pending_ack" | "active" | "completing" | "released" | "expired" | "aborted";

export interface LeaseInfo {
  leaseId: string;
  hubRepoId: string;
  beadId: string;
  workerClientId: string;
  workerSessionId: string;
  fencingToken: number;
  state: LeaseState;
  workflow: string;
  targetBranch: string;
  drainEpic: string;
  claimedAt: string;
  expiresAt: string;
  updatedAt: string;
  releaseReason: string;
}

export interface LeaseList {
  leases: LeaseInfo[];
}

/** Bearer token role minted or declared on the hub. */
export type TokenRole = "worker" | "supervisor" | "admin";

/** A bearer token as listed: never the secret or its hash. */
export interface HubTokenInfo {
  tokenId: string;
  name: string;
  role: TokenRole;
  repos: string[];
  source: "db" | "config";
  createdAt: string;
  revokedAt?: string;
  lastUsedAt?: string;
}

export interface HubTokenList {
  tokens: HubTokenInfo[];
}

/** The mint response: the stored token plus its raw secret, shown once. */
export type MintTokenResponse = HubTokenInfo & { token: string };

// Release train, server-held approvals and the action audit log
// (GET /api/v1/repos/{id}/release-train, /api/v1/approvals, /api/v1/audit).

export type ReleaseTrainMode = "patch-only" | "accepting-capabilities";

/** The release-train class of a pull request. */
export type PRClassification =
  | "patch-safe"
  | "capability"
  | "release-patch"
  | "release-minor"
  | "release-major"
  | "unknown";

/** The semver magnitude of a dependency-update pull request. */
export type DepBumpKind = "major" | "minor" | "patch" | "digest" | "unknown";

/** The last server-side branch sync outcome for a pull request. */
export type PRSyncStatus = "synced" | "conflict" | "failed";

/**
 * An open pull request as the hub sees it (GET .../release-train heldPrs and
 * dependencyPrs, GET .../prs): its GitHub state, release-train gate and merge
 * readiness, dependency match and last branch sync.
 */
export interface ReleaseTrainPR {
  number: number;
  title: string;
  headRef: string;
  baseRef: string;
  headSha: string;
  baseSha?: string;
  author: string;
  labels: string[];
  draft: boolean;
  url: string;
  /** GitHub's mergeable: MERGEABLE, CONFLICTING or UNKNOWN. */
  mergeable: string;
  /** GitHub's mergeStateStatus: CLEAN, BEHIND, DIRTY, BLOCKED, UNSTABLE, ... */
  mergeStateStatus: string;
  /** The rolled-up check state: SUCCESS, FAILURE, PENDING or empty. */
  checksState: string;
  classification: PRClassification | (string & {});
  /** Whether the release train lets it merge now; blockedReason is the gate's code when not. */
  mergeAllowed: boolean;
  blockedReason?: string;
  /** Whether CI is green and the branch clean and mergeable; notReadyReason says why not. */
  readyToMerge: boolean;
  notReadyReason?: string;
  isDependency: boolean;
  depBumpKind?: DepBumpKind | (string & {});
  syncStatus?: PRSyncStatus | (string & {});
  syncError?: string;
  lastSyncedAt?: string;
}

/** The hub's view of one open pull request. */
export type PRView = ReleaseTrainPR;

/** The reply of POST .../prs/{number}/merge. */
export interface PRMergeResult {
  merged: boolean;
  number: number;
  headSha: string;
  method: string;
  classification: string;
  override: boolean;
}

/** The reply (202) of POST .../prs/{number}/update-branch. */
export interface PRUpdateBranchResult {
  updated: boolean;
  number: number;
  headSha: string;
}

export interface ReleaseTrainView {
  hubRepoId: string;
  mode: ReleaseTrainMode;
  lastMajorTag: string;
  deployHold: boolean;
  releaseHold: boolean;
  holdReason: string;
  /** The pending capability-window prompt's approval, when one is open. */
  promptApprovalId: string;
  updatedBy: string;
  updatedAt: string;
  /** Whether the hub has a forge client to list and act on pull requests. */
  forgeConfigured: boolean;
  /** Open non-dependency pull requests the release train holds back. */
  heldPrs?: ReleaseTrainPR[];
  /** Open pull requests matching the hub's [dependencies] matchers. */
  dependencyPrs?: ReleaseTrainPR[];
  /** Why open pull requests could not be listed. */
  prsError?: string;
}

/** The body of POST release-train/holds: set at least one field. */
export interface ReleaseTrainHoldsRequest {
  deployHold?: boolean;
  releaseHold?: boolean;
  /** Only true is accepted: opening the window is release-train/open. */
  patchOnly?: true;
  reason?: string;
}

/** Role currently holding release ownership for a repository. */
export type ReleaseOwnerRole = "supervisor" | "admin";

/** Current release owner for a hub repository (GET/PUT/DELETE .../release-owner). */
export interface ReleaseOwnerView {
  schema: string;
  hubRepoId: string;
  ownerRole: ReleaseOwnerRole | (string & {});
  ownerName: string;
  ownerTokenId?: string;
  prs: number[];
  epics: string[];
  note?: string;
  takenAt?: string;
  lastActiveAt?: string;
  generation: number;
}

/** Request body for PUT /api/v1/repos/{repoId}/release-owner. */
export interface ReleaseOwnerPutRequest {
  prs?: number[];
  epics?: string[];
  note?: string;
  expectedGeneration?: number;
}

export type ApprovalStatus = "pending" | "approved" | "rejected" | "withdrawn";

export interface ServerApproval {
  approvalId: string;
  hubRepoId: string;
  kind: string;
  targetRef: string;
  summary: string;
  details: unknown;
  status: ApprovalStatus;
  decidedBy: string;
  decisionNote: string;
  createdAt: string;
  resolvedAt?: string;
}

export interface ApprovalList {
  approvals: ServerApproval[];
}

export interface ApprovalFilter {
  hubRepoId?: string;
  status?: ApprovalStatus;
  kind?: string;
}

// Release Please pull requests the hub's lifecycle manager tracks (GET /api/v1/release-prs).

/** Where a tracked Release Please pull request is in the hub's lifecycle. */
export type ReleasePRState =
  | "discovered"
  | "syncing"
  | "nudged"
  | "awaiting_ci"
  | "awaiting_approval"
  | "merging"
  | "verifying_release"
  | "released"
  | "failed"
  | "held";

/** The semver magnitude of a Release Please release. */
export type ReleaseBumpKind = "patch" | "minor" | "major";

/** One tracked Release Please pull request and its lifecycle state. */
export interface ReleasePRView {
  hubRepoId: string;
  prNumber: number;
  headRef: string;
  baseRef: string;
  /** The monorepo component from the head ref; empty for a single-package repository. */
  component: string;
  version: string;
  bumpKind: ReleaseBumpKind | (string & {});
  title: string;
  url: string;
  headSha: string;
  baseSha: string;
  state: ReleasePRState | (string & {});
  /** The head commit's CI: unknown, pending, success or failure. */
  ciState: string;
  /** GitHub's mergeable: MERGEABLE, CONFLICTING or UNKNOWN. */
  mergeable: string;
  /** GitHub's mergeStateStatus: CLEAN, BEHIND, DIRTY, BLOCKED, UNSTABLE, ... */
  mergeStateStatus: string;
  /** The pending release-pr-merge approval card, when a person must merge it. */
  approvalId: string;
  mergeSha: string;
  mergedAt?: string;
  /** The post-merge release workflow run. */
  releaseRunUrl: string;
  releaseTag: string;
  lastError: string;
  firstSeenAt: string;
  updatedAt: string;
}

export interface ReleasePRList {
  releasePrs: ReleasePRView[];
}

/** GET /api/v1/release-prs filters: one repository and/or a set of states. */
export interface ReleasePRFilter {
  hubRepoId?: string;
  states?: readonly ReleasePRState[];
}

export interface AuditEntry {
  auditId: string;
  at: string;
  actorRole: string;
  actorName: string;
  actorTokenId: string;
  hubRepoId: string;
  action: string;
  target: string;
  outcome: string;
  reason: string;
  detail: unknown;
}

export interface AuditList {
  entries: AuditEntry[];
}

export interface AuditFilter {
  hubRepoId?: string;
  action?: string;
  limit?: number;
}

// Standalone client controls (POST /api/v1/clients/{clientId}/...): the
// client's reply to an applied ClearExhausted, DrainAdd or KillPane.

export interface ClearExhaustedResult {
  cleared: boolean;
}

export interface DrainAddResult {
  admitted: boolean;
}

export interface KillPaneResult {
  killed: boolean;
}

// DevOps velocity (GET /api/v1/repos/{repoId}/devops/{summary,series,regressions}):
// read-only CI telemetry, SLO verdicts and confirmed change-point regressions.
// Durations are milliseconds; ratios are in [0, 1]. 501 unsupported means the
// hub has no DevOps store.

export type DevOpsWindow = "7d" | "14d" | "30d";

/** A series ?kind= the hub accepts (suite_latency also needs ?subject=). */
export type DevOpsSeriesKind = "ci_latency" | "ci_queue" | "cache_hit" | "suite_latency";

export interface DevOpsLatency {
  p50Ms: number;
  p90Ms: number;
}

/** One SLO's verdict over the window. */
export interface DevOpsSLO {
  /** ci_wall, ci_queue or cache_hit. */
  indicator: string;
  /** A workflow for a per-workflow objective; empty for the repository. */
  subject: string;
  samples: number;
  /** Too few samples to judge: never breached, full budget. */
  insufficient: boolean;
  p50Ms: number;
  p90Ms: number;
  cacheHitRatio: number;
  complianceRatio: number;
  targetCompliance: number;
  errorBudgetRemaining: number;
  breached: boolean;
  reasons: string[];
}

export interface DevOpsFlake {
  suite: string;
  package: string;
  name: string;
  executions: number;
  flakyExecutions: number;
  flakeRate: number;
  wastedMinutes: number;
}

export interface DevOpsSummary {
  hubRepoId: string;
  window: DevOpsWindow;
  generatedAt: string;
  /** False when the window holds no runs and no tests. */
  hasData: boolean;
  runs: number;
  /** Wall time (queue wait included). */
  wall: DevOpsLatency;
  /** Execution time (queue wait excluded). */
  run: DevOpsLatency;
  queue: DevOpsLatency;
  /** Null when no run reported a cache result. */
  cacheHitRatio: number | null;
  rerunRate: number;
  flakeRate: number;
  flakeWasteMinutes: number;
  topFlakes: DevOpsFlake[];
  openRegressions: number;
  slos: DevOpsSLO[];
  testExecutions: number;
  flakyExecutions: number;
  rerunWasteMinutes: number;
}

export interface DevOpsPoint {
  at: string;
  runId: string;
  headSha: string;
  value: number;
}

export interface DevOpsChangePoint {
  /** Index into points of the first sample after the shift. */
  index: number;
  /** True for a shift the wrong way (slower, or fewer cache hits). */
  regression: boolean;
  firstBadSha: string;
  lastGoodSha: string;
  firstBadRunId: string;
  firstBadAt: string;
  beforeMean: number;
  afterMean: number;
  deltaPct: number;
  pValue: number;
  severity: string;
  fingerprint: string;
}

/** One commit-ordered series (oldest first) and its detected change points. */
export interface DevOpsSeries {
  hubRepoId: string;
  kind: DevOpsSeriesKind;
  subject: string;
  window: DevOpsWindow;
  hasData: boolean;
  points: DevOpsPoint[];
  changePoints: DevOpsChangePoint[];
}

export type DevOpsRegressionStatus = "open" | "resolved" | "suppressed";

export interface DevOpsRegression {
  regressionId: string;
  fingerprint: string;
  kind: string;
  subject: string;
  status: DevOpsRegressionStatus;
  severity: string;
  firstBadSha: string;
  lastGoodSha: string;
  firstBadRunId: string;
  beforeValue: number;
  afterValue: number;
  deltaPct: number;
  pValue: number;
  wastedMinutes: number;
  beadId: string;
  detectedAt: string;
  lastSeenAt: string;
  resolvedAt: string | null;
}

export interface DevOpsRegressionList {
  hubRepoId: string;
  hasData: boolean;
  regressions: DevOpsRegression[];
}

export interface DevOpsRegressionFilter {
  status?: DevOpsRegressionStatus;
  kind?: string;
  limit?: number;
}

// Escaped defects, deploy soaks and escape retros (read-only GETs under
// /api/v1/repos/{hubRepoId}/defects and /soaks; 501 when the hub runs no
// defects flow).

export type DefectStatus =
  | "open"
  | "remediating"
  | "fixed"
  | "soaking"
  | "resolved"
  | "unreproducible"
  | "oscillating"
  | "suppressed";

export type SoakStatus = "verifying" | "soaking" | "healthy" | "rolled_back" | "rollback_failed";

/** Where an escaped defect came from: the epic, bead and commit it is caused by. */
export interface DefectOrigin {
  epic: string;
  bead: string;
  commit: string;
  /** immediate, correlated, confirmed or legacy-unattributed; empty when unattributed. */
  confidence: string;
}

/** One deduplicated defect: every occurrence of a fingerprint folds into it. */
export interface DefectView {
  defectId: string;
  hubRepoId: string;
  fingerprint: string;
  sourceKind: string;
  service: string;
  /** p0 (worst) to p4. */
  severity: string;
  status: DefectStatus | string;
  title: string;
  beadId: string;
  soakId: string;
  deploySha: string;
  fixPrNumber: number;
  fixDeploySha: string;
  fixAttempts: number;
  recurrenceCount: number;
  occurrenceCount: number;
  origin: DefectOrigin;
  escapeClass: string;
  firstSeenAt: string;
  lastSeenAt: string;
  resolvedAt?: string;
  evidence: unknown;
}

/** A repository's defect circuit breakers. */
export interface DefectsBreakerStatus {
  stormPaused: boolean;
  stormPausedAt?: string;
  /** Autonomous defect actions stopped, e.g. after a failed rollback. */
  halted: boolean;
  haltReason?: string;
  autoDrains: number;
  maxOpenDefects: number;
}

export interface DefectList {
  hubRepoId: string;
  status: DefectsBreakerStatus;
  defects: DefectView[];
}

export interface DefectEventView {
  eventId: string;
  source: string;
  sourceKind: string;
  fingerprint: string;
  deploySha: string;
  soakId: string;
  severity: string;
  occurredAt: string;
  ingestedAt: string;
  payload: unknown;
}

/** A latent sibling of the escaped defect the retro's sweep found. */
export interface RetroSiblingFinding {
  fingerprint?: string;
  file: string;
  line?: number;
  symbol?: string;
  summary: string;
  confidence?: string;
  bead_id?: string;
}

/** A guardrail the retro proposes: tier 1 automatic, tier 2 human-gated. */
export interface RetroGuardrailProposal {
  tier: number;
  kind: string;
  target_path: string;
  rationale: string;
}

/** The stored lotan.defect.retro/v1 report (snake_case, as the retro wrote it). */
export interface RetroReport {
  schema?: string;
  origin_epic?: string;
  origin_bead?: string;
  origin_commit?: string;
  origin_confidence?: string;
  escape_stage?: string;
  escape_class?: string;
  root_cause_summary?: string;
  why_missed?: string;
  sibling_findings?: RetroSiblingFinding[];
  guardrail_proposals?: RetroGuardrailProposal[];
  tier2_eligible?: boolean;
  tier2_trigger_reason?: string;
}

export interface DefectRetroView {
  retroId: string;
  defectId: string;
  originEpic: string;
  escapeStage: string;
  escapeClass: string;
  summary: string;
  siblingsFound: number;
  siblingsFiled: number;
  tier2Eligible: boolean;
  tier2BeadId: string;
  createdAt: string;
  report: RetroReport | null;
}

export interface DefectDetail {
  defect: DefectView;
  events: DefectEventView[];
  retros: DefectRetroView[];
}

/** One deploy's post-deploy verify and soak window. */
export interface DeploySoakView {
  soakId: string;
  hubRepoId: string;
  adapter: string;
  deployBeadId: string;
  deploySha: string;
  previousSha: string;
  status: SoakStatus | string;
  errorCount: number;
  errorThreshold: number;
  startedAt: string;
  soakEndsAt: string;
  completedAt?: string;
  rollbackReason: string;
  detail: unknown;
}

export interface DeploySoakList {
  hubRepoId: string;
  soaks: DeploySoakView[];
}

// The agentic release pipeline (GET/POST /api/v1/repos/{repoId}/release-plans,
// release-qualifications and release-promotions; internal/hubserver/release_pipeline.go).

/** Where a release plan is in hub_release_plans' state machine. */
export type ReleasePlanState =
  | "draft"
  | "awaiting_plan_approval"
  | "active"
  | "qualifying"
  | "awaiting_promotion_approval"
  | "promoting"
  | "soaking"
  | "released"
  | "frozen"
  | "needs_human"
  | "cancelled";

/** The deterministic risk class: patch is auto-admitted, batchable and solo need a person. */
export type ReleaseTrainKind = "patch" | "batchable" | "solo";

export type ReleaseArchetype = "versioned-artifact" | "staged-monorepo" | "continuous-gitops";

/** One release plan: its risk profile, migration collision state and RC progress. */
export interface ReleasePlanView {
  planId: string;
  hubRepoId: string;
  archetype: ReleaseArchetype | (string & {});
  component: string;
  trainKind: ReleaseTrainKind | (string & {});
  state: ReleasePlanState | (string & {});
  targetVersion: string;
  riskScore: number;
  riskReasons: string[];
  /** Pull requests (#N, pr:N) and epics the plan admits. */
  items: string[];
  migrationVersions: number[];
  /** Non-empty when a migration version collides: the plan is blocked. */
  collisionError?: string;
  requiresPlanApproval: boolean;
  requiresPromoteApproval: boolean;
  requiresStaging: boolean;
  planApprovalId?: string;
  promoteApprovalId?: string;
  rcTag?: string;
  rcHeadSha?: string;
  rcCyclesUsed: number;
  maxRcCycles: number;
  freezeReason?: string;
  waitingReason?: string;
  createdBy: string;
  createdAt: string;
  updatedAt: string;
}

export interface ReleasePlanList {
  plans: ReleasePlanView[];
}

/** GET .../release-plans/{planId}: the plan with its qualifications. */
export interface ReleasePlanDetail extends ReleasePlanView {
  qualifications: ReleaseQualificationView[];
}

/** GET .../release-plans filters (state is sent comma-joined). */
export interface ReleasePlanFilter {
  states?: readonly ReleasePlanState[];
  component?: string;
  limit?: number;
}

export interface ReleasePlanRiskPaths {
  soloPrefixes?: string[];
  soloTokens?: string[];
  migrationFiles?: string[];
  protoFiles?: string[];
}

/** One candidate pull request or epic the hub scores into a plan. */
export interface ReleasePlanCandidate {
  ref?: string;
  title?: string;
  headRef?: string;
  labels?: string[];
  beadType?: string;
  beadLabels?: string[];
  changedFiles?: string[];
  diffLines?: number;
  priorEscapes?: number;
  targetRepos?: string[];
  companionRepo?: string;
  companionEpic?: string;
  migrationsContent?: string;
  mainMigrationVersions?: number[];
  baseMigrationVersions?: number[];
  riskPaths?: ReleasePlanRiskPaths;
}

/** The body of POST .../release-plans: candidates, or one candidate's fields inline. */
export interface ReleasePlanCreateRequest extends Omit<ReleasePlanCandidate, "ref" | "baseMigrationVersions"> {
  planId?: string;
  archetype?: ReleaseArchetype;
  component?: string;
  targetVersion?: string;
  maxRcCycles?: number;
  items?: string[];
  candidates?: ReleasePlanCandidate[];
}

export interface ReleaseMigrationCollision {
  code: string;
  ref: string;
  version: number;
  /** The other candidate or plan claiming version, or "main". */
  conflict?: string;
  detail: string;
}

export interface ReleaseMigrationAssignment {
  ref: string;
  versions: number[];
}

/** The reply (201) of POST .../release-plans. */
export interface ReleasePlanCreateResult extends ReleasePlanView {
  collisions?: ReleaseMigrationCollision[];
  rebaseOrder?: ReleaseMigrationAssignment[];
}

export type ReleaseQualStatus = "queued" | "running" | "passed" | "failed" | "waived" | "superseded";

/** One RC qualification and its lotan.release.readiness/v1 attestation, pinned to headSha. */
export interface ReleaseQualificationView {
  qualId: string;
  hubRepoId: string;
  planId?: string;
  headSha: string;
  rcTag?: string;
  component: string;
  cycle: number;
  status: ReleaseQualStatus | (string & {});
  layer1Status: string;
  layer1DurationMs: number;
  layer2Status: string;
  layer2DurationMs: number;
  /**
   * Ring 0b staging (lotan-server-staging) status. The hub stores "skipped" when
   * unset, so on a plan that requires staging "skipped" (or empty) still means
   * pending; only on a plan without staging does it mean not required.
   */
  stagingStatus: string;
  goldenTierAStatus: string;
  goldenTierBStatus: string;
  goldenCostUsd: number;
  attestation: unknown;
  filedBeads: string[];
  waivedBy?: string;
  waiverRole?: string;
  waiverReason?: string;
  startedAt: string;
  completedAt?: string;
  updatedAt: string;
}

export interface ReleaseQualificationList {
  qualifications: ReleaseQualificationView[];
}

/** GET .../release-qualifications filters. */
export interface ReleaseQualificationFilter {
  planId?: string;
  headSha?: string;
  component?: string;
  status?: ReleaseQualStatus;
  limit?: number;
}

/** The body of POST .../release-qualifications (waived is refused: use waive). */
export interface ReleaseQualificationRecordRequest {
  qualId?: string;
  planId?: string;
  headSha?: string;
  rcTag?: string;
  component?: string;
  cycle?: number;
  status?: Exclude<ReleaseQualStatus, "waived">;
  layer1Status?: string;
  layer1DurationMs?: number;
  layer2Status?: string;
  layer2DurationMs?: number;
  stagingStatus?: string;
  goldenTierAStatus?: string;
  goldenTierBStatus?: string;
  goldenCostUsd?: number;
  attestation?: unknown;
  filedBeads?: string[];
}

export type ReleaseRing = "ring0_rc" | "ring0_staging" | "ring1_prod_soak" | "ring2_fleet";

export type ReleasePromoStatus = "pending" | "deploying" | "soaking" | "healthy" | "rolled_back" | "rollback_failed" | "frozen";

/** One ring of a stable release's promotion. */
export interface ReleasePromotionView {
  promoId: string;
  hubRepoId: string;
  planId?: string;
  releaseTag: string;
  component: string;
  commitSha: string;
  ring: ReleaseRing | (string & {});
  status: ReleasePromoStatus | (string & {});
  soakId?: string;
  originEpic?: string;
  /** The repro-first caused-by fix bead a failed soak filed. */
  fixBeadId?: string;
  failureReason?: string;
  startedAt: string;
  completedAt?: string;
  updatedAt: string;
}

export interface ReleasePromotionList {
  promotions: ReleasePromotionView[];
}

/** GET .../release-promotions filters. */
export interface ReleasePromotionFilter {
  planId?: string;
  releaseTag?: string;
  component?: string;
  ring?: ReleaseRing;
  status?: ReleasePromoStatus;
  limit?: number;
}

export type ReleaseSoakVerdict = "healthy" | "failed";

/**
 * The reply of POST .../release-promotions/{promoId}/soak-result: healthy
 * answers the promotion and the Ring 2 row it opened; failed answers the
 * frozen train (release hold, patch-only) and the plans it froze.
 */
export interface ReleaseSoakResult {
  promotion: ReleasePromotionView;
  ring2?: ReleasePromotionView | null;
  frozenPlans?: number;
  releaseHold?: boolean;
  mode?: string;
  holdReason?: string;
  fixBeadId?: string;
}

// Security findings, credential rotations, and periodic AppSec audits
// (GET /api/v1/repos/{id}/security/{summary,findings,findings/{id},rotations}).

export type SecurityFindingKind = "cve" | "secret_leak" | "sast" | "appsec_audit";

export type SecuritySeverity = "critical" | "high" | "medium" | "low" | "info";

export type SecurityFindingStatus =
  | "open"
  | "triaged"
  | "pr_linked"
  | "fixed"
  | "dismissed"
  | "contained";

export interface SecurityFinding {
  findingId: string;
  hubRepoId: string;
  fingerprint: string;
  kind: SecurityFindingKind | (string & {});
  source: string;
  externalId?: string;
  severity: SecuritySeverity | (string & {});
  status: SecurityFindingStatus | (string & {});
  title: string;
  advisoryId?: string;
  packageName?: string;
  ecosystem?: string;
  installedVersion?: string;
  fixedVersion?: string;
  filePath?: string;
  lineNumber?: number;
  commitSha?: string;
  ruleId?: string;
  secretType?: string;
  beadId?: string;
  prNumber?: number;
  rotationId?: string;
  occurrenceCount: number;
  firstSeenAt: string;
  lastSeenAt: string;
  resolvedAt?: string;
  /** Redacted non-secret detail; omitted by the server for secret_leak findings. */
  detail?: unknown;
}

export interface SecurityFindingsResponse {
  hubRepoId: string;
  findings: SecurityFinding[];
}

export interface SecurityFindingFilter {
  kind?: string;
  severity?: string;
  status?: string;
  source?: string;
}

export type SecurityRotationTrigger = "secret_leak" | "scheduled" | "manual";

export type SecurityRotationBackend =
  | "vault_lease_revoke"
  | "vault_approle"
  | "vault_kv_v2"
  | "adapter";

export type SecurityRotationStatus =
  | "pending_approval"
  | "running"
  | "succeeded"
  | "failed"
  | "rejected"
  | "cooldown_blocked";

export interface SecurityRotation {
  rotationId: string;
  hubRepoId: string;
  ruleName: string;
  triggerKind: SecurityRotationTrigger | (string & {});
  findingId?: string;
  approvalId?: string;
  backend: SecurityRotationBackend | (string & {});
  targetRef?: string;
  status: SecurityRotationStatus | (string & {});
  verifyPassed?: boolean;
  actor?: string;
  errorMessage?: string;
  startedAt: string;
  completedAt?: string;
}

export interface SecurityRotationsResponse {
  hubRepoId: string;
  rotations: SecurityRotation[];
}

export interface SecurityRotationFilter {
  rule?: string;
  status?: string;
}

export type SecurityAuditTrigger = "scheduled" | "manual";

export type SecurityAuditStatus = "scheduled" | "completed" | "skipped" | "failed";

export interface SecurityAudit {
  auditId: string;
  hubRepoId: string;
  headSha?: string;
  triggerKind: SecurityAuditTrigger | (string & {});
  beadId?: string;
  status: SecurityAuditStatus | (string & {});
  matchedPathsCount: number;
  findingsCount: number;
  startedAt: string;
  completedAt?: string;
  summary?: string;
}

export interface SecuritySummaryResponse {
  hubRepoId: string;
  openTotal: number;
  openSecretLeaks: number;
  bySeverity: Record<string, number>;
  byKind: Record<string, number>;
  byStatus: Record<string, number>;
  pendingRotations: number;
  lastAudit?: SecurityAudit;
  audits: SecurityAudit[];
}

// Supervisor release control (GET /api/v1/repos/{repoId}/release-runs and
// .../release-runs/{runId}, lotan.release.run/v1; internal/hubserver/release_runs.go,
// internal/releasecontrol, internal/releasesoak and the fleet target in
// internal/hubserver/fleet_target.go).

/** Where a release run is in hub_release_runs' state machine. */
export type ReleaseRunState =
  | "preparing"
  | "merging"
  | "qualifying"
  | "awaiting_promotion"
  | "releasing"
  | "rolling_out"
  | "soaking"
  | "updating_fleet"
  | "released"
  | "rolling_back"
  | "fixing"
  | "retrying"
  | "needs_human"
  | "cancelled";

/** The kind of one release step, in the design's step table order, plus rollback and the fix bookkeeping step. */
export type ReleaseStepKind =
  | "prepare"
  | "merge"
  | "main_ci"
  | "qualification"
  | "promote"
  | "release"
  | "rollout"
  | "operator"
  | "soak"
  | "fleet"
  | "rollback"
  | "fix";

export type ReleaseStepStatus = "pending" | "dispatched" | "running" | "waiting" | "succeeded" | "failed" | "skipped" | "cancelled";

/** One planned pull request or epic of a release plan's contents; an empty coupling is undeclared and blocks approval. */
export interface ReleaseControlItem {
  pr?: number;
  epic?: string;
  coupling?: "none" | "companion" | (string & {});
  minClientVersion?: string;
}

/** A pull request in another repository that ships with the release. */
export interface ReleaseControlCompanion {
  repo: string;
  pr: number;
  kind: "rollout" | "change" | (string & {});
}

/** An operator-only step (a Terraform root or a scripted deploy) run in a locked CI job after the named step. */
export interface ReleaseControlOperatorStep {
  target: string;
  after: ReleaseStepKind | (string & {});
}

/** A local setting hosts write once they follow the released version. */
export interface ReleaseControlHostSetting {
  repo: string;
  key: string;
  value: string;
  minVersion: string;
}

/** The lotan.release.control/v1 document a plan carries: what one approval covers. */
export interface ReleaseControl {
  schema?: string;
  items: ReleaseControlItem[];
  companions?: ReleaseControlCompanion[];
  operatorSteps?: ReleaseControlOperatorStep[];
  hostSettings?: ReleaseControlHostSetting[];
  /** The planned soak length; 0 or absent takes the configured default. */
  soakMinutes?: number;
  databaseRollback?: "proven" | "unproven" | (string & {});
  earlyHostGroup?: string;
}

/** A Terraform operator step's reported plan: counts and addresses, never values. */
export interface ReleaseStepPlan {
  add: number;
  change: number;
  destroy: number;
  addresses?: string[];
}

/**
 * The detail_json of a step (nonce hash removed by the hub). Only the keys
 * the dashboard reads are typed; others pass through.
 */
export interface ReleaseStepDetail {
  waiting?: string;
  failure?: string;
  target?: string;
  workflow?: string;
  workflow_repo?: string;
  plan?: ReleaseStepPlan;
  result?: { status: string; summary?: string; reportedAt?: string };
  version?: string;
  tag?: string;
  release_pr?: number;
  rollout_repo?: string;
  rollout_pr?: number;
  failed_step?: string;
  fix_prs?: number[];
  [key: string]: unknown;
}

/** One step of a release run's current attempt. */
export interface ReleaseRunStepView {
  stepId: string;
  attempt: number;
  seq: number;
  kind: ReleaseStepKind | (string & {});
  targetRepo?: string;
  status: ReleaseStepStatus | (string & {});
  externalRef?: string;
  detail: ReleaseStepDetail;
  createdAt: string;
  updatedAt: string;
}

/** What a run waits for: a person's confirmation or decision, or the supervisor's review or diagnosis. */
export interface ReleaseRunRequest {
  kind: "confirm" | "review" | "diagnosis" | "decision" | (string & {});
  stepId?: string;
  pr?: number;
  headSha?: string;
  summary?: string;
  since?: string;
}

export type ReleaseSoakSignal =
  | "service_health"
  | "restarts"
  | "server_log"
  | "workers_supervisors"
  | "drains"
  | "stuck_work"
  | "alerts"
  | "probes";

/** The latest status of one soak signal; missing data is never a pass. */
export interface ReleaseSoakSignalState {
  status: "ok" | "borderline" | "failed" | "missing" | (string & {});
  detail?: string;
  everRead: boolean;
  lastReadAt?: string;
  unreadableSince?: string;
}

export interface ReleaseStuckWork {
  stalled: number;
  exhausted: number;
  overdue: number;
  overdueAcceptance: number;
}

/** One soak extension; by is a Go duration in nanoseconds. */
export interface ReleaseSoakExtension {
  by: number;
  reason: string;
  actor: string;
  at: string;
}

/** The persisted soak (hub_release_runs.soak_json); {} before the rollout is verified. */
export interface ReleaseSoakState {
  outcome?: "soaking" | "healthy" | "failed" | "escalate" | (string & {});
  reason?: string;
  failedSignal?: ReleaseSoakSignal | (string & {});
  startedAt?: string;
  plannedMinutes?: number;
  endAt?: string;
  maxEndAt?: string;
  lastSampleAt?: string;
  sampleCount?: number;
  signals?: Partial<Record<ReleaseSoakSignal | (string & {}), ReleaseSoakSignalState>>;
  extensions?: ReleaseSoakExtension[];
}

/** The pre-rollout baseline (hub_release_runs.baseline_json); {} until recorded. */
export interface ReleaseSoakBaseline {
  startedAt?: string;
  completedAt?: string;
  windowMinutes?: number;
  samples?: number;
  readings?: Partial<Record<ReleaseSoakSignal | (string & {}), number>>;
  logWarnErrorPerMin?: number;
  liveClients?: string[];
  stuckWork?: ReleaseStuckWork;
  activeAlertIds?: string[];
}

export interface FleetHost {
  host: string;
  versions: string[];
  live: boolean;
}

export interface FleetTargetView {
  version: string;
  direction: "up" | "rollback" | (string & {});
  generation: number;
  early?: boolean;
}

/** One host group against its target: on target, lagging (a live loop on another version) and offline (never blocks). */
export interface FleetStatus {
  group: string;
  target?: FleetTargetView;
  onTarget: FleetHost[];
  lagging: FleetHost[];
  offline: FleetHost[];
}

/** A release run (lotan.release.run/v1). The list omits control, soak, baseline, steps, requests and fleet. */
export interface ReleaseRunView {
  schema: string;
  runId: string;
  planId: string;
  hubRepoId: string;
  attempt: number;
  state: ReleaseRunState | (string & {});
  /** The digest the approval covers; empty until a person approved the contents. */
  controlDigest: string;
  createdAt: string;
  updatedAt: string;
  control?: ReleaseControl | Record<string, never>;
  soak?: ReleaseSoakState;
  baseline?: ReleaseSoakBaseline;
  steps?: ReleaseRunStepView[];
  openRequests?: ReleaseRunRequest[];
  fleet?: FleetStatus[];
}

export interface ReleaseRunList {
  schema: string;
  hubRepoId: string;
  runs: ReleaseRunView[];
}

/** GET .../release-runs filters (state is sent comma-joined). */
export interface ReleaseRunFilter {
  states?: readonly ReleaseRunState[];
  limit?: number;
}

/** The reply of a release run write: the run as it is now. */
export interface ReleaseRunActionResult {
  run: ReleaseRunView;
  warnings?: string[];
}

// The incident ledger, patrol checks and watcher runners
// (GET /api/v1/repos/{id}/incidents[/{incidentId}], .../watcher/checks,
// GET /api/v1/watcher/runners; hubserver incidents.go).

export type IncidentSeverity = "sev1" | "sev2" | "sev3" | "info";

export type IncidentStatus =
  | "open"
  | "triaging"
  | "awaiting_approval"
  | "remediating"
  | "resolved"
  | "suppressed"
  | "escalated";

export type IncidentSourceKind = "probe" | "webhook" | "poll" | "manual" | "self";

export interface IncidentView {
  incidentId: string;
  hubRepoId: string;
  fingerprint: string;
  /** The root incident of this one's blast radius; absent on a root. */
  parentIncidentId?: string;
  source: string;
  sourceKind: IncidentSourceKind | (string & {});
  service: string;
  checkName: string;
  severity: IncidentSeverity | (string & {});
  status: IncidentStatus | (string & {});
  title: string;
  summary: string;
  diagnosis?: string;
  runbookRef?: string;
  /** The deduplicated Tier 2 bead, once escalated. */
  beadId?: string;
  /** The preventative engineering bead a postmortem filed. */
  postmortemBeadId?: string;
  /** The pending incident-remediate card, while awaiting approval. */
  approvalId?: string;
  occurrenceCount: number;
  resolvedCount: number;
  remediationAttempts: number;
  circuitOpenUntil?: string;
  /** The maintenance silence (or person) that suppressed it. */
  suppressedBy?: string;
  firstSeenAt: string;
  lastSeenAt: string;
  resolvedAt?: string;
  updatedAt: string;
  /** Scrubbed evidence (recent_changes among it); only on the detail view. */
  evidence?: unknown;
}

export interface IncidentList {
  hubRepoId: string;
  incidents: IncidentView[];
}

/** GET .../incidents filters; empty fields are omitted. */
export interface IncidentFilter {
  status?: IncidentStatus | "";
  active?: boolean;
  service?: string;
  sourceKind?: string;
  parent?: string;
  roots?: boolean;
  limit?: number;
}

export interface IncidentEventView {
  eventId: string;
  kind: string;
  actor: string;
  summary: string;
  detail: unknown;
  occurredAt: string;
}

export interface IncidentActionView {
  actionId: string;
  playbook: string;
  plugin: string;
  targetRef: string;
  tier: number;
  status: string;
  approvalId?: string;
  jobId?: string;
  runnerClientId?: string;
  preCheckOk?: boolean;
  postVerifyOk?: boolean;
  actor: string;
  error?: string;
  params: unknown;
  result: unknown;
  startedAt: string;
  deadlineAt?: string;
  completedAt?: string;
}

/** GET .../incidents/{incidentId}: the incident, its timeline and its blast-radius children. */
export interface IncidentDetail {
  incident: IncidentView;
  events: IncidentEventView[];
  actions: IncidentActionView[];
  children: IncidentView[];
}

/** One change correlated with a root incident (evidence.recent_changes). */
export interface IncidentRecentChange {
  source: string;
  kind: string;
  name: string;
  namespace?: string;
  revision?: string;
  summary: string;
  timestamp: string;
}

export type IncidentCheckStatus = "ok" | "degraded" | "failing" | "suppressed" | "error" | "timeout";

export interface IncidentCheckView {
  checkRunId: string;
  checkName: string;
  plugin: string;
  runnerClientId?: string;
  status: IncidentCheckStatus | (string & {});
  severity?: IncidentSeverity | (string & {});
  consecutiveFailures: number;
  suppressedBy?: string;
  incidentId?: string;
  durationMs: number;
  summary: string;
  evidence: unknown;
  checkedAt: string;
}

export interface IncidentCheckList {
  hubRepoId: string;
  checks: IncidentCheckView[];
}

/** The 202 reply of POST .../watcher/run-check. */
export interface RunCheckResult {
  hubRepoId: string;
  check: string;
  status: string;
}

export interface WatcherRunnerView {
  clientId: string;
  mode: string;
  repoName: string;
  host: string;
  plugins: string[];
  tags: string[];
  maxConcurrent: number;
  activeJobs: number;
  holdReason?: string;
  connectedAt: string;
}

export interface WatcherRunnerList {
  runners: WatcherRunnerView[];
}
