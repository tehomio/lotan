import type { ClientInfo, DrainView, RepoState, RunView, SupervisorEscalation, SupervisorInfo } from "../src/types";

export function client(over: Partial<ClientInfo> = {}): ClientInfo {
  return {
    clientId: "c1",
    repoKey: "tevel",
    repoRoot: "/src/tevel",
    repoName: "",
    host: "box",
    clientVersion: "1.2.3",
    status: "CLIENT_STATUS_LIVE",
    registeredAt: "2026-01-01T00:00:00Z",
    lastSeen: "2026-01-01T00:00:00Z",
    ...over,
  };
}

export function supervisor(over: Partial<SupervisorInfo> = {}): SupervisorInfo {
  return {
    supervisorId: "sup-1",
    host: "box",
    statusText: "watching 2 repos",
    terminalClientId: "c1",
    terminalMachine: "",
    terminalId: "term-1",
    managedRepos: ["tehomio/tevel"],
    status: "SUPERVISOR_STATUS_LIVE",
    registeredAt: "2026-01-01T00:00:00Z",
    lastSeen: "2026-01-01T00:00:00Z",
    ...over,
  };
}

export function escalation(over: Partial<SupervisorEscalation> = {}): SupervisorEscalation {
  return {
    id: "esc-0123456789ab",
    dedupKey: "unblock|non-transient-exhaustion|tehomio/tevel|r1",
    flow: "unblock",
    kind: "non-transient-exhaustion",
    repo: "tehomio/tevel",
    target: "r1",
    summary: "Run r1 exhausted its retries",
    diagnosis: "The build keeps failing on a missing fixture.",
    recommendation: "Clear exhaustion once the fixture is restored.",
    suggestedAction: "clear-exhausted",
    clientId: "c1",
    runId: "r1",
    beadId: "tevel-abc",
    createdAt: "2026-01-01T00:00:00Z",
    updatedAt: "2026-01-01T00:00:00Z",
    ...over,
  };
}

/** An escalation the operator parked, with a reason and resume condition. */
export function parkedEscalation(over: Partial<SupervisorEscalation> = {}): SupervisorEscalation {
  return escalation({
    id: "esc-parked000001",
    dedupKey: "unblock|scope-fork|tehomio/tevel|r9",
    kind: "scope-fork",
    target: "r9",
    runId: "r9",
    summary: "Scope fork on the billing epic",
    diagnosis: "Two designs are viable; the choice waits on product.",
    disposition: "parked",
    parkedReason: "Waiting on the product review",
    resumeCondition: "after the Q3 roadmap is published",
    parkedAt: "2026-01-02T00:00:00Z",
    ...over,
  });
}

/** An escalation the supervisor's LLM is still triaging, delivered and extended once. */
export function triagingEscalation(over: Partial<SupervisorEscalation> = {}): SupervisorEscalation {
  return escalation({
    id: "esc-triage000001",
    dedupKey: "unblock|epic-wedged|tehomio/tevel|tevel-e3",
    kind: "epic-wedged",
    target: "tevel-e3",
    runId: "",
    summary: "Epic tevel-e3 looks wedged",
    diagnosis: "",
    disposition: "triaging",
    triageDeliveredAt: "2026-01-03T00:00:00Z",
    triageDeadlineAt: "2026-01-03T00:04:00Z",
    triageExtended: true,
    ...over,
  });
}

/** A repo state whose fleet lists run r1 as exhausted. */
export function exhaustedState(runId = "r1"): RepoState {
  const st = repoState();
  st.board!.fleet!.attention = [run({ run: runId, kind: "exhausted" })];
  return st;
}

export function run(over: Partial<RunView> = {}): RunView {
  return {
    run: "r1",
    bead: "tevel-abc",
    title: "Build the thing",
    stage: "implement",
    lifecycle: "running",
    workflow: "shachar-build-direct",
    pane: "",
    branch: "sched/abc",
    pr: "",
    needsInput: false,
    kind: "",
    reason: "",
    since: "",
    terminal: { machine: "m1", terminal: "t1" },
    ...over,
  };
}

export function drain(over: Partial<DrainView> = {}): DrainView {
  return {
    id: "tevel-epic1",
    kind: "epic",
    title: "The epic",
    status: "open",
    priority: 1,
    rank: 0,
    note: "",
    total: 2,
    closed: 2,
    workable: 0,
    blocked: [],
    needsHuman: [],
    noAuto: [],
    pulledIn: [],
    outside: [],
    done: false,
    setBy: "",
    setAt: "",
    ...over,
  };
}

export function repoState(): RepoState {
  return {
    composedAt: "2026-01-01T00:00:00Z",
    closedThisSession: ["tevel-done1"],
    board: {
      generatedAt: "2026-01-01T00:00:00Z",
      mode: "drains",
      refreshSeconds: 5,
      scheduler: { failing: false, failingSince: "", error: "" },
      tracker: { ok: true, error: "" },
      drains: [],
      fleet: {
        tabBase: "tevel",
        source: "",
        cutoff: 0,
        inProgress: [run()],
        attention: [],
        questions: [
          {
            run: "r1",
            questionId: "q1",
            question: "Ship it?",
            askedBy: "senior-engineer",
            options: ["yes", "no"],
            askedAt: "2026-01-01T00:00:00Z",
          },
        ],
        researchPending: [],
        researchApprovals: [],
        researchEligible: [],
      },
    },
  };
}
