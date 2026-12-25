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
    needsYou: false,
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
    needsYou: false,
    triageDeliveredAt: "2026-01-03T00:00:00Z",
    triageDeadlineAt: "2026-01-03T00:04:00Z",
    triageExtended: true,
    ...over,
  });
}

/** A sev1 the hub flags as needs-you: the failing disk in pool leviathan (tevel-j7xx), checked and unanswered. */
export function sev1Escalation(over: Partial<SupervisorEscalation> = {}): SupervisorEscalation {
  return escalation({
    id: "esc-j7xx00000001",
    dedupKey: "alerts|new-alert|tehomio/tevel|truenas-scsi2",
    flow: "alerts",
    kind: "new-alert",
    target: "truenas-scsi2",
    summary: "Disk scsi2 is failing in pool leviathan",
    diagnosis: "TrueNAS reports CRITICAL SMART errors on scsi2; the pool is degraded.",
    recommendation: "Replace disk scsi2 in pool leviathan.",
    suggestedAction: "reply",
    clientId: "",
    runId: "",
    beadId: "tevel-j7xx",
    disposition: "needs_decision",
    severity: "sev1",
    impact: "Pool leviathan has lost redundancy: one more disk failure loses its data.",
    atRisk: ["redundancy", "data"],
    subject: "tehomio/tevel|alert|truenas-scsi2",
    cause: "alert:truenas|scsi2",
    checkedAt: "2026-12-24T10:00:05Z",
    needsYou: true,
    ...over,
  });
}

/** A sev2 worker-question the hub flags as needs-you: its own question text, no alert impact. */
export function ownerDecisionEscalation(over: Partial<SupervisorEscalation> = {}): SupervisorEscalation {
  return escalation({
    id: "esc-q00000000001",
    dedupKey: "question|worker-question|tehomio/tevel|q-a5797f95",
    flow: "question",
    kind: "worker-question",
    target: "q-a5797f95",
    summary: "Approve $15 model run budget for skill eval?",
    diagnosis: "",
    recommendation: "",
    suggestedAction: "owner-decision",
    clientId: "",
    runId: "",
    beadId: "tevel-cost1",
    disposition: "needs_decision",
    severity: "sev2",
    impact: "",
    atRisk: [],
    subject: "tehomio/tevel|question|q-a5797f95",
    cause: "",
    checkedAt: "2026-12-25T07:06:00Z",
    needsYou: true,
    ...over,
  });
}

/**
 * The 20 escalations of 2026-12-24 as the hub shows them once severity,
 * dedup, self-closing and answer memory are in place: the ten Renovate PRs
 * with a pending approval card raise no escalation, so 10 records remain.
 * One needs you (the failing disk); the rest is the digest: two decisions
 * that are not urgent, one in hand, the two accepted reboots answered, and
 * four that closed by themselves.
 */
export function replayEscalations(): { escalations: SupervisorEscalation[]; recentlyClosed: SupervisorEscalation[] } {
  const digest = (over: Partial<SupervisorEscalation>) =>
    escalation({ clientId: "", runId: "", suggestedAction: "", disposition: "needs_decision", needsYou: false, ...over });
  return {
    escalations: [
      digest({
        id: "esc-254tjl000001",
        flow: "",
        kind: "design-question",
        target: "tevel-254tjl",
        beadId: "tevel-254tjl",
        summary: "Bouncer design needs a direction",
        diagnosis: "Two designs are viable; neither is urgent.",
        recommendation: "Pick a bouncer design when convenient.",
        severity: "sev2",
      }),
      digest({
        id: "esc-pr628000001",
        flow: "",
        kind: "parked-epic-pr",
        target: "#628",
        beadId: "",
        summary: "PR #628 belongs to a parked epic",
        diagnosis: "",
        recommendation: "",
        severity: "sev2",
      }),
      digest({
        id: "esc-9ysr00000001",
        flow: "alerts",
        kind: "new-alert",
        target: "tevel-9ysr",
        beadId: "tevel-9ysr",
        summary: "Backup job warning; fix PR #3652 is open",
        diagnosis: "The supervisor opened #3652 and follows it.",
        recommendation: "",
        severity: "sev3",
      }),
      sev1Escalation(),
      digest({
        id: "esc-greenboi0001",
        flow: "",
        kind: "reboot",
        target: "greenboi",
        beadId: "tevel-gb01",
        summary: "greenboi needs a reboot for a kernel update",
        severity: "sev2",
        disposition: "answered",
        answer: "I reboot it myself on Saturday",
        answeredAt: "2026-12-21T09:00:00Z",
      }),
      digest({
        id: "esc-mac01000001",
        flow: "",
        kind: "reboot",
        target: "mac01",
        beadId: "tevel-mc01",
        summary: "mac01 needs a reboot for a macOS update",
        severity: "sev2",
        disposition: "answered",
        answer: "Replacement is on the way",
        answeredAt: "2026-12-22T09:00:00Z",
      }),
    ],
    recentlyClosed: [
      digest({ id: "esc-i2u19t00001", flow: "drift", kind: "terraform-drift", target: "tevel-i2u19t", summary: "Terraform drift on prod", closedAt: "2026-12-24T09:30:00Z", closeReason: "check passed: the next two drift runs succeeded" }),
      digest({ id: "esc-ncwy0000001", flow: "alerts", kind: "new-alert", target: "tevel-ncwy", summary: "/boot/efi at 42% free", closedAt: "2026-12-24T09:00:00Z", closeReason: "alert resolved" }),
      digest({ id: "esc-keoyec00001", flow: "alerts", kind: "new-alert", target: "tevel-keoyec", summary: "Alert keoyec stopped firing", closedAt: "2026-12-24T08:00:00Z", closeReason: "alert quiet for 6h" }),
      digest({ id: "esc-sbpkay00001", flow: "alerts", kind: "new-alert", target: "tevel-sbpkay", summary: "Alert sbpkay stopped firing", closedAt: "2026-12-24T07:00:00Z", closeReason: "alert quiet for 6h" }),
    ],
  };
}

/** The supervisor of the 2026-12-24 replay: 1 needs you, 9 in the digest (5 open, 4 recently closed). */
export function replaySupervisor(over: Partial<SupervisorInfo> = {}): SupervisorInfo {
  return supervisor({
    host: "arinn-desktop",
    managedRuntime: true,
    openEscalations: 4,
    needsYouEscalations: 1,
    digestEscalations: 9,
    parkedEscalations: 0,
    triagingEscalations: 0,
    pendingApprovals: 10,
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
