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
