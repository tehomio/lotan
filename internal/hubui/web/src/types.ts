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
  /** Dispatch mode: "standalone" (or empty) or "worker". */
  mode?: string;
  /** What a worker-mode loop can run; unset for a standalone client. */
  capabilities?: WorkerCapabilities | null;
  /** Worker-mode: slots the loop can take a lease on now. */
  freeSlots?: number;
  /** Worker-mode: leases the loop holds now. */
  activeLeases?: number;
  /** Canonical cross-host hub repository id; empty for a standalone client. */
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
  | "SUPERVISOR_STATUS_STALE";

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
  /** Open escalations awaiting an operator decision; absent from older hubs. */
  openEscalations?: number;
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
}

export interface BenchTaskArmMetric {
  taskId: string;
  arm: string;
  passRate: number;
  passPowK: number;
  meanTokens: number;
  meanUsd: number;
  usdKnown: boolean;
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
export type SupervisorEscalationAction = "" | "clear-exhausted" | "reply" | "close-bead";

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

/** A bearer token as listed: never the secret or its hash. */
export interface HubTokenInfo {
  tokenId: string;
  name: string;
  role: "worker" | "admin";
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
