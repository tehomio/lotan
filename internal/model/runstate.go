// RunState — everything the scheduler knows about one bead's run — and the
// fifteen derived views read off it.
//
// The views do no work beyond reading the fields: the fold is what puts the
// facts there, and every question the scheduler asks about a run is answered
// from state a journal already carries.
//
// The blank line below keeps this header out of package-doc position:
// model.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package model

import (
	"strings"

	"github.com/tehomio/lotan/internal/events"
)

// MainSyncState is the primary checkout's LLM `main-sync` pane lifecycle, folded
// from the `_scheduler` journal's main_sync.* events (RunState.MainSync, then
// Board.MainSync): which pane is merging the base ref into the primary
// checkout right now, and the last failed or timed-out (HeadSHA, BaseSHA) pair
// the scheduler backs off on until either SHA moves. Persisted in the journal
// rather than held in memory so a reload does not respawn a pane for a pair it
// already gave up on.
type MainSyncState struct {
	Active              bool
	PaneID              string
	StartedAt           string // RFC3339 timestamp of main_sync.started
	HeadSHA             string
	BaseSHA             string
	BaseRef             string
	Reason              string
	BackedOffHead       string // HeadSHA of the last failed/timed-out attempt
	BackedOffBase       string // BaseSHA of the last failed/timed-out attempt
	LastOutcome         string // "completed", "failed", or "timeout"
	LastReason          string
	ConsecutiveFailures int      // consecutive main_sync.failed events on BackedOffHead since last completion
	RecentSpawns        []string // RFC3339 timestamps of recent main_sync.started events
}

// ResearchEndSignal is what a Research pane reported when it ended: outcome
// (for example "published" or "abandoned"), the epic and change it produced,
// and whether it asked for the epic to be auto-drained (drain=yes/true).
// Fields the report omitted are empty / false.
type ResearchEndSignal struct {
	Outcome string
	Epic    string
	Change  string
	Drain   bool
}

// RunState is everything the scheduler knows about one bead's run.
//
// Optional fields are POINTERS, because absent and zero are different facts for
// every one of them: an exit code of 0 is a clean exit while no exit code at
// all means the wrapper has not spoken, and a tab id of 0 is a real tab.
// Everything else takes its zero default — "", 0, false — with the two
// exceptions NewRunState exists for.
type RunState struct {
	DeployAuth       *DeployAuth
	Generation       int
	Retired          bool
	RetiredRoot      string
	RetiredMolecules []RetiredMolecule
	RunID            string
	BeadID           string
	Title            string
	Lifecycle        Lifecycle
	// PaneID is nil when the run holds no pane. Note that "" is ALSO not a
	// pane as far as Briefable is concerned: Briefable tests the
	// id for non-emptiness, so an empty string is as good as absent there.
	PaneID *string
	TabID  *int64
	// Worktree and Branch are where the run's work happens.
	Worktree string
	Branch   string
	// BaseRef and TargetBranch are the ref the worktree was branched off and the
	// branch its pull request targets, folded from run.worktree_ready. Empty
	// means the configured [worktree] base_ref and its branch.
	BaseRef      string
	TargetBranch string
	// Domain is the domain of the scheduler that owns this run. EMPTY MEANS
	// OWNED BY NOBODY — never "owned by whoever is looking", which is the bug
	// this field exists to fix. See OwnedBy.
	Domain string
	// Workflow is the workflow the run executes, folded from run.claimed's
	// events.RunClaimedWorkflowKey: events.WorkflowBuild or
	// events.WorkflowResearch. A claim without the key, or with it empty,
	// folds to events.WorkflowBuild, so a journal written before the key
	// existed reads exactly as it always did. Empty only for a run no claim has
	// been folded into. Read through IsResearch.
	Workflow string
	// TerminalGate is the lifecycle terminal gate the run was claimed under,
	// folded from run.claimed's events.RunClaimedTerminalGateKey. Empty when
	// the claim recorded none (a legacy journal, a Research run or an adopted
	// pane); consumers then resolve the gate from the lifecycle declaration.
	TerminalGate string
	// ExternalRef is the bead's external tracker reference, folded from
	// run.claimed's events.RunClaimedExternalRefKey. Empty when the claim
	// recorded none (a legacy journal or a bead without one).
	ExternalRef string
	// Phase is what the agent inside the pane last said it was doing.
	Phase string
	PR    *PullRequest
	// ReviewFeedbackCursor is the RFC 3339 time of the newest pull-request
	// review feedback the review loop has acted on (seen or dispatched);
	// older feedback is never acted on again. Empty before any.
	ReviewFeedbackCursor string
	// ReviewLoopRounds counts run.pr_feedback_dispatched: the review-response
	// rounds the run has been given.
	ReviewLoopRounds int
	// ReviewQuestionID is the id of the "ask"-mode question a
	// run.pr_feedback_seen is waiting on; empty when none is.
	ReviewQuestionID string
	// BudgetWarned is set by budget.warn: the run's API spend reached
	// [usage.api_budget] warn_ratio and the operator was told, once. It is
	// never cleared, so a restart does not warn twice.
	BudgetWarned bool
	// Questions holds every question ever asked on this run, answered or not.
	// PendingQuestions is the filtered read.
	Questions []Question
	// IgnoredBeads holds beads an agent reported as belonging to a molecule it
	// poured. Only ever populated on the scheduler's own run, which is never
	// archived.
	IgnoredBeads []string
	// BeadAttempts holds per-bead death tallies. Only ever populated on the
	// scheduler's own run, which is never archived.
	BeadAttempts []BeadAttempts
	// Focuses is every epic drain the fleet is working, in journal order; nil
	// for the ordinary backlog. Only ever populated on the scheduler's own run.
	Focuses []Focus
	// Pauses is every operator pause on admission, in journal order; nil when
	// admission is open. Only ever populated on the scheduler's own run.
	Pauses []Pause
	// ResearchRequests is every pending research request, in journal order;
	// nil when none is pending. Only ever populated on the scheduler's own run.
	ResearchRequests []ResearchRequest
	// EpicCloseouts is every epic mid-closeout (integration PR, release
	// confirmation), in first-seen order; nil when none. Only ever populated on
	// the scheduler's own run.
	EpicCloseouts []EpicCloseout
	// MainSync is the primary checkout's `main-sync` pane lifecycle; nil until
	// the first main_sync.* event folds. Only ever populated on the scheduler's
	// own run. Treat the pointee as read-only: the fold copies before it writes.
	MainSync *MainSyncState
	// Completed is the pane reporting it has landed the PR and closed its bead.
	Completed bool
	// BeadClosed is `bd` confirming the bead is closed. THIS — not the merge —
	// is what makes a run reapable, because closing the bead is the pane's own
	// last act. See Reapable.
	BeadClosed bool
	// Lost is set when the pane the run was spawned into is gone but the run is
	// live.
	Lost       bool
	LostReason string
	// Blocked means the run has nothing it may legally do next: another bead
	// has to land first. Usually an open blocking dependency `bd` can see, but
	// an agent may also report one the tracker never recorded. Orthogonal to
	// lifecycle — the pane and the claim are still held — and cleared by
	// run.unblocked.
	Blocked       bool
	BlockedReason string
	// BlockedBy holds the bead ids blocking it, when whoever reported knew
	// them.
	BlockedBy []string
	// BlockedSource is who noticed: the pane's agent, or the scheduler reading
	// `bd`.
	BlockedSource string
	BlockedAt     string
	// Exhausted means the run gave up short of its goal: a bounded loop ran out
	// of rounds, or it hit a fork it had no grant to resolve. Orthogonal to
	// lifecycle exactly as Blocked is — the pane and the claim are still held —
	// but unlike a block, NOTHING CLEARS IT ON ITS OWN. `bd` cannot notice this
	// and no answer moves it; only run.resumed does.
	Exhausted       bool
	ExhaustedReason string
	// ExhaustedNode is where it ran out — the node, phase, or bound — when the
	// reporter knew.
	ExhaustedNode   string
	ExhaustedSource string
	ExhaustedAt     string
	// Stalled is the scheduler having INFERRED that the agent inside the pane
	// has stopped: this journal has been silent, and the pane's screen is not
	// repainting. The fifth fact orthogonal to lifecycle (the package doc
	// comment enumerates all five), and the only one nobody reported — which is
	// the whole point, because an agent frozen at a prompt cannot report
	// anything. Nothing about the run's claim, worktree or pane changes; only
	// what the board says about it. Cleared by run.unstalled the moment the
	// screen moves again.
	//
	// There is deliberately no StalledSource: unlike a block or an exhaustion,
	// only the scheduler can ever write this one.
	Stalled       bool
	StalledReason string
	StalledAt     string
	// MemoryWedged is the pane's cgroup ceiling having become arithmetically
	// unsatisfiable — swap forbidden for its scope, and the memory that cannot
	// be reclaimed without swap already meeting MemoryHigh on its own. Unlike
	// Stalled beside it this is MEASURED, not inferred: no grace, no settle,
	// no screen sample, because the arithmetic settles it outright.
	//
	// Resets wherever Stalled does, and for a sharper reason: the fact is
	// about a SCOPE, and a respawned or revived pane gets a brand-new one, so
	// carrying it across would describe a cgroup that no longer exists.
	MemoryWedged       bool
	MemoryWedgedDetail string
	MemoryWedgedAt     string
	// HandoffStuck is the scheduler's assertion that a pending forced handoff
	// cannot finish because the run's present pane is one it never closes
	// (kind "not-worker-pane" or "home-pane"). Written only by the scheduler from its snapshot;
	// resets wherever Stalled does (lost, re-attach) because it describes a
	// pane; retracted by run.handoff_unstuck.
	HandoffStuck       bool
	HandoffStuckKind   string
	HandoffStuckReason string
	HandoffStuckAt     string
	// ParkFlagged: the scheduler has flagged this run's bead for follow-up
	// (run.parked) and not yet unflagged it (run.unparked).
	ParkFlagged bool
	// ParkLabel is the label run.parked claimed for the scheduler ("" when the
	// bead already carried it, so it is not the scheduler's to remove). While
	// ParkLabelPending holds, bd may not have added it yet.
	ParkLabel string
	// ParkLabelPending: run.parked journaled ParkLabel as parking's (label_pending) and no
	// run.park_labeled has yet confirmed bd added it; park retries the add while it holds.
	// False for a run.parked written before label_pending existed (it was written after the add).
	ParkLabelPending bool
	// ParkedAt is the timestamp of the run.parked record.
	ParkedAt string
	// HumanGate is the human_gate a run.parked record carried: nil when the park is not human-gated
	// (including every run.parked written before the key existed). Replaced by every run.parked,
	// cleared by run.unparked.
	HumanGate *HumanGate
	// HumanAlertedAt is the parked_at of the episode run.human_alerted alerted ("" when not alerted).
	// Reset by a run.parked with a new non-empty TS and by run.unparked.
	HumanAlertedAt string
	// BlockerCommented holds blocker ids run.blocker_commented recorded in the current episode; nil
	// when none. Same reset rules as HumanAlertedAt. Never mutated in place: a fold clones it.
	BlockerCommented map[string]bool
	// SpawnFingerprint is the scheduler source fingerprint current when this
	// pane was spawned. A pane is a long-lived agent holding instructions it
	// read once, so this is how a run whose supervisor has since been updated
	// is told apart from one started by the code now running. EMPTY for a pane
	// spawned before the scheduler recorded this, or adopted — unknown, and
	// treated as STALE. See NeedsBriefing.
	SpawnFingerprint string
	// BriefedFingerprint is the fingerprint the last briefing was sent for.
	// Equal to the current one means this pane has already been told; that is
	// the whole idempotency.
	BriefedFingerprint string
	// SpawnPromptFingerprint is the fingerprint of the INSTRUCTIONS this pane
	// was given, current when it was spawned — its command template, the
	// sentences the scheduler injected into it, and the documents that prompt
	// names. Its sibling above tracks the scheduler's own source; a prompt can
	// change without the source moving (a workflow document edited in another
	// terminal) and the source can change without the prompt moving, so
	// neither answers for the other.
	SpawnPromptFingerprint string
	// BriefedPromptFingerprint is the prompt fingerprint the last briefing was
	// sent for — the same once-per-pane-per-version idempotency as
	// BriefedFingerprint, kept separately so a source notice does not silence a
	// prompt notice or the reverse.
	BriefedPromptFingerprint string
	// StartedAt is when the current pane was spawned or revived — the clock the
	// silent-pane check runs against.
	StartedAt string
	// PaneAttachedAt is when this run was attached to the pane it currently
	// holds — spawned, adopted or revived alike. Deliberately NOT gated on a
	// fresh wrapper process, unlike every field that describes the wrapper
	// PROCESS itself (foldRunAttached's `freshProcess` gate is the definitive
	// list — a list repeated here would drift out of date the first time the gate
	// grew a field). Those an adoption genuinely inherits, whereas this answers
	// "how long have I been watching this pane", whose answer for an adoption is
	// "since now". Without it the stall check judges a second-old pane on the
	// previous agent's clock.
	PaneAttachedAt string
	// SpawnToken identifies the wrapper PROCESS the scheduler launched into the
	// current pane. Minted per spawn and per revive, passed to the wrapper on
	// its own argv, and stamped by it on every worker.* event it writes — which
	// is what lets a report be matched to the wrapper that made it instead of
	// to whatever came last in the journal. See WorkerExited.
	//
	// An adoption does not mint one — it inherits a wrapper somebody else
	// launched — so it reads back the token this journal minted for the pane it
	// is adopting, which is the real identity of what is running there. It must
	// never keep the token it was wearing: that names the wrapper the run was
	// REPLACED by, and no exit could ever match it again.
	//
	// Empty means unnamed — a pane no spawn here ever launched into, and every
	// journal written before this existed. Empty is not a wildcard either.
	SpawnToken string
	// SpawnEnv is true when the current wrapper was launched by a scheduler
	// that exports SpawnToken to the agent as LOTAN_SPAWN, so the
	// own-run guard (refuseForeignRun) requires that token. False for legacy
	// journals and panes, which keep the env-only rule. The token is readable
	// by same-user code, and the guard is NOT authentication: it stops a
	// misdirected report, not a determined one.
	SpawnEnv bool
	// Provider is the Pi auth key or the native quota pool folded from the latest run.spawned/run.revived
	// (events.RunSpawnedProviderKey); "" for a run journaled before the key
	// existed, read as anthropic. Read through EffectiveProvider.
	Provider string

	// Native worker provenance at the last spawn or revive. Empty fields
	// mean the journal predates native workers or uses the legacy Pi path.
	WorkerHarness    string
	WorkerExecutable string
	WorkerVersion    string
	// CrossFamily is the run.spawned/run.revived events.RunSpawnedCrossFamilyKey
	// bool: the selected reviewer route differs from the pane's own family.
	CrossFamily bool
	// AgyFallback is the run.spawned/run.revived events.RunSpawnedAgyFallbackKey
	// bool: the pane runs a Claude orchestrator with agy subagents because the
	// google-ai-ultra fallback was active at launch. false when absent.
	AgyFallback bool
	// Tier is the resolved tier folded from run.spawned
	// (events.RunSpawnedTierKey) and never changed by run.revived. "" for a
	// persona with no tier and for a run journaled before the key existed; no
	// default is substituted (unlike Provider there is no EffectiveTier).
	Tier string
	// WorkerStarted means the wrapper inside the pane has spoken at least once
	// since that spawn. A pane whose command never even parsed is otherwise
	// indistinguishable from one quietly working: zellij keeps the pane open
	// either way. It is the safety half of Briefable.
	WorkerStarted bool
	// WorkerPID is the OS pid of the wrapper process the run's CURRENT pane is
	// running, reported once by that wrapper's own worker.started. Gated by
	// identity exactly as an exit is, because a pid from a wrapper this run has
	// since been replaced by (or no longer has) is not this run's pid to hand
	// anyone. Cleared on a fresh spawn or revive like ExitCode: a new process
	// has not reported one yet either, and a lost-then-revived run must not keep
	// pointing at a pid that belonged to whatever was in the pane before. An
	// adoption keeps it only when the adopted pane's wrapper is the one the run
	// already had (same spawn token, or none known on either side); adopting a
	// different wrapper drops it, since that pid belonged to the one replaced.
	WorkerPID *int64
	// LastWorkerEventTS is when the agent INSIDE the pane last wrote anything —
	// the clock the stall check runs against. Distinct from LastEventTS, which
	// the scheduler's own writes also move: a run whose pull request changed
	// state has not heard from its agent, and reading that as a sign of life is
	// exactly how a stalled pane stays hidden.
	LastWorkerEventTS string
	// AwaitingFirstReport means the current pane's wrapper was launched by a
	// spawn or revive and its agent has not yet journalled anything of its own
	// — only the wrapper's own events (wrapperOnlyEvents in fold.go) have been
	// seen. The stall check judges such a pane on
	// stall.first_report_grace_seconds, so an agent stuck before its first
	// report (a harness project-trust prompt) is marked in minutes rather than
	// after grace_seconds. False after an adoption: that pane's history is
	// unknown, so it gets the normal grace.
	AwaitingFirstReport bool
	// ExitCode is nil until the wrapper in the CURRENT pane reports its agent
	// exiting. A POINTER TO 0 is a clean exit and a real fact; nil is silence.
	// See WorkerExited.
	ExitCode    *int64
	Failure     string
	ArchivePath string
	LastEventTS string
	// TickFailedAt is the ts the CURRENT scheduler.tick_failed episode began;
	// empty when not failing — cleared by scheduler.tick_recovered OR
	// scheduler.started. Only ever populated on the scheduler's own run, and
	// read through Board.SchedulerHealth.
	TickFailedAt string
	// TickFailure is the one-line error the current failure episode began with.
	TickFailure string
	// Healths is the same failure episode as TickFailedAt/TickFailure above,
	// but PER DOMAIN, holding every domain with an episode currently open — see
	// Health for why one shared pair of scalars is not enough once a conductor
	// serves several domains. The two scalars above keep folding exactly as
	// they always have (domain plays no part in them), which is what makes a
	// journal written by today's code replay to byte-identical scalars; this
	// slice is the new, additive read. Read through Board.HealthFor, never
	// directly — a domain must not answer this question with another domain's
	// episode.
	Healths []Health
	// CompactedAt is when the loop last reset its own supervisor's pane. Only
	// ever populated on the scheduler's own run, and read for one purpose: it is
	// the cooldown clock, so a loop that re-execs into new code mid-cooldown
	// does not reset the pane again the moment it comes up.
	CompactedAt string
	// CompactNonce is the marker the last brief typed into that pane. Handed to
	// the token probe, which is the only way it can tell the session it should
	// be measuring from an older one the same agent left behind on the same
	// repository. Empty until the first reset.
	CompactNonce string
	// Compactions is the same reset clock as CompactedAt/CompactNonce above,
	// but PER DOMAIN — see Compaction. The two scalars above are unaffected by
	// this and keep folding exactly as they always have; read this slice
	// through CompactedFor, which falls back to the scalars for domain "" so a
	// pre-domain journal (and the single-fleet path) answers exactly as it
	// always did.
	Compactions []Compaction
	// PromptsSupervisor is the fingerprint of the SUPERVISOR's instructions
	// this fleet has acted on. Only ever populated on the scheduler's own run,
	// and read for one purpose: a value that differs from the current reading
	// means the runbook was edited under a running fleet. Journalled rather
	// than held in memory because the process that notices may not be the
	// process that was running when the edit landed.
	PromptsSupervisor string
	// PromptsSeen is the same reading as PromptsSupervisor above, but PER
	// DOMAIN — see PromptsSeen. Read through PromptsSeenFor, which falls back
	// to the scalar for domain "" for the same compatibility reason
	// CompactedFor does.
	PromptsSeen []PromptsSeen
	// Fetches is when each fleet last fetched to look for agent-facing commits
	// its live checkouts were missing. Only ever populated on the scheduler's
	// own run, and read for one purpose: it is the interval clock, so a loop
	// re-execed by `reload` does not fetch again the moment it comes up. Per
	// fleet — see Fetch for why that is not one value — and read through
	// Board.FetchedAtFor.
	Fetches []Fetch
	// RebaseConflicted means a rebase of this run's branch onto the base ref
	// would not apply, and was aborted. Terminal for the run's participation in
	// the refresh phase: the same rebase would conflict the same way next
	// interval, and retrying it means checking the base ref out over a working
	// agent's tree once per interval for the rest of the run. DELIBERATELY
	// WITHOUT A RETRACTION EVENT, unlike the blocked/exhausted/stalled facts:
	// the escape hatch is that the run itself is transient, and a human who
	// wants the branch moved can rebase it in the worktree by hand.
	RebaseConflicted bool
	// RefreshHeld is the journal-folded hold: the latest valid hold or release wins.
	// Nothing clears it automatically, including a push or a run ending.
	RefreshHeld bool
	// BuildPositionReported is the first off-workflow sign: some worker.phase
	// this run folded is a Build position, as adherence.IsBuildPosition
	// defines one ("Off-workflow detection reads the whole run", contracts
	// off-workflow-park and scheduler-package-split). Set by the first such
	// report and NEVER CLEARED — not by a spawn, a revive, a respawn or a later
	// non-Build phase — because a run keeps one journal across all of them,
	// and the sign is about the whole run, not its current pane.
	BuildPositionReported bool
	// ResearchEnd is the Research pane's own completion signal: the latest
	// worker.phase whose phase is "research.end", parsed from its key=value
	// detail. Nil when the run never reported one (every legacy journal).
	// Latest report wins; it is never cleared.
	ResearchEnd *ResearchEndSignal
	// MoleculeDeclarations is the second sign's history: the root and
	// poured_by of every molecule.poured, in journal order. Only ever
	// populated on the scheduler's own run, where declarations live, and
	// NEVER SHRUNK by molecule.forgotten, which releases a molecule's beads
	// from IgnoredBeads but cannot undo that a run declared it. Read through
	// Board.MoleculeDeclaredBy, never directly. The fold appends to it in
	// place, so copies of a RunState (and a board given the slice through
	// Board.WithMoleculeDeclarations) share its backing array: treat it as
	// read-only, and never fold further events into two copies that started
	// from the same state, or one copy's append can overwrite the other's.
	MoleculeDeclarations []MoleculeDeclaration
	// OffWorkflowParked is set when a run.blocked whose off_workflow is the
	// boolean true folds: the scheduler parked this Build run for leaving its
	// workflow ("Off-workflow detection reads the whole run", contract
	// off-workflow-park). NEVER CLEARED — run.unblocked clears Blocked and
	// every blocked field but not this one — so the park rule fires at most
	// once per run.
	OffWorkflowParked bool
}

// NewRunState is the state a journal folds FROM.
//
// It exists because Lifecycle's Go zero value ("") is NOT LifecycleQueued,
// which is the intended default — so a bare RunState{} is a run in a
// lifecycle nothing recognises, active under no predicate and terminal under
// none either. The bead id defaults to the run id: a run is named after the bead it works until an event says
// otherwise.
func NewRunState(runID string) RunState {
	return RunState{RunID: runID, BeadID: runID, Lifecycle: LifecycleQueued}
}

// PendingQuestions returns the questions still waiting for an answer, in the
// order they were asked. The result is non-nil and empty when there are none,
// so a caller may range over it without a nil check.
func (r RunState) PendingQuestions() []Question {
	pending := make([]Question, 0, len(r.Questions))
	for _, q := range r.Questions {
		if q.Pending() {
			pending = append(pending, q)
		}
	}
	return pending
}

// NeedsInput reports whether anything on this run is waiting for a human.
func (r RunState) NeedsInput() bool { return len(r.PendingQuestions()) > 0 }

// EffectiveProvider is Provider, or events.ProviderAnthropic when it is empty.
func (r RunState) EffectiveProvider() string {
	if r.Provider == "" {
		return events.ProviderAnthropic
	}
	return r.Provider
}

// IsResearch reports whether the run executes the Research workflow — a run
// the scheduler dispatched from a research request — rather than Build.
func (r RunState) IsResearch() bool { return r.Workflow == events.WorkflowResearch }

// Active reports whether the run still occupies a pane slot (or is owed one, if
// lost).
func (r RunState) Active() bool { return IsActiveLifecycle(r.Lifecycle) }

// BlockedOrExhausted reports whether the run is blocked or exhausted, whatever its lifecycle,
// Lost flag or pane — the condition on which park takes a run out of the pane pool. Parked
// narrows it to a live run whose pane is gone.
func (r RunState) BlockedOrExhausted() bool { return r.Blocked || r.Exhausted }

// HumanGate is the human_gate of a run.parked record: why the park needs a person.
type HumanGate struct {
	// Kind is one of needs-spec, excluded-label, outside-focus, exhausted, unnamed-block, strand, or ""
	// (absent or unknown; a renderer shows the generic "needs a person" for it).
	Kind string
	// Action is the suggested next step for the person ("" when none was given).
	Action string
	// Blockers are the bead ids blocking the run, in journal order; nil when none.
	Blockers []string
}

// HumanAlertPending reports whether a flagged, human-gated park has a current episode (ParkedAt) not yet
// alerted. A park with an empty ParkedAt is never pending.
func (r RunState) HumanAlertPending() bool {
	return r.ParkFlagged && r.HumanGate != nil && r.HumanAlertedAt != r.ParkedAt
}

// BlockerWasCommented reports whether id was commented in the current park episode.
func (r RunState) BlockerWasCommented(id string) bool { return r.BlockerCommented[id] }

// Parked reports a live run that is blocked or exhausted and holds no pane: its pane is gone
// (culled, or died) and revive will not respawn it until the state clears.
func (r RunState) Parked() bool { return r.Active() && r.Lost && r.BlockedOrExhausted() }

// HoldsSlot reports whether the run counts against the fleet's pane slots: every active run
// (a lost one is owed a pane) except a parked one, which is owed nothing until it clears.
func (r RunState) HoldsSlot() bool { return r.Active() && !r.Parked() }

// Finished reports whether the run is reaped, archived, or handed back —
// nothing about it is actionable.
func (r RunState) Finished() bool { return IsTerminalLifecycle(r.Lifecycle) }

// Attributed reports whether some scheduler has named itself the owner of this
// run.
//
// The trim is strings.TrimSpace (unicode.IsSpace), so a domain made only of
// whitespace is UNATTRIBUTED. U+001C-U+001F are not whitespace to it and stay
// attached.
func (r RunState) Attributed() bool { return strings.TrimSpace(r.Domain) != "" }

// OwnedBy reports whether the scheduler serving domain may act on this run.
//
// An empty domain is an UN-SCOPED scheduler — the single-fleet case, which owns
// everything exactly as it did before this field existed. A non-empty one
// requires an exact match after both sides are trimmed and folded, so an
// UNATTRIBUTED RUN IS OWNED BY NOBODY: guessing is the bug.
//
// Both sides are trimmed with strings.TrimSpace and folded with
// strings.ToLower, so they fold identically.
func (r RunState) OwnedBy(domain string) bool {
	wanted := strings.ToLower(strings.TrimSpace(domain))
	if wanted == "" {
		return true
	}
	return strings.ToLower(strings.TrimSpace(r.Domain)) == wanted
}

// Merged reports whether the run's pull request landed.
func (r RunState) Merged() bool { return r.PR != nil && r.PR.Merged() }

// Reapable reports that the run is finished and still holding a pane — the
// trigger to cull and archive.
//
// Finished means the BEAD is closed, not that the PR merged. The pane merges its
// own work and then closes its bead; that close is the run's agreed completion
// signal, and it is the last thing the pane does.
func (r RunState) Reapable() bool { return r.Active() && r.BeadClosed }

// NeedsBriefing reports whether this is a live agent pane that predates the
// running scheduler, identified by fingerprint.
//
// Three conditions, and each rules out a way this could type into the wrong
// thing or say nothing worth saying:
//
//   - A PANE, WITH A WRAPPER THAT HAS SPOKEN — Briefable below. A pane adopted
//     from a title alone might be a bare shell, where an injected line and a
//     carriage return is a command someone never typed.
//   - IT PREDATES THIS SCHEDULER. A pane spawned or revived by the code now
//     running already started with whatever the briefing would say. AN UNKNOWN
//     (EMPTY) SPAWN STAMP COUNTS AS STALE, deliberately: a pane from before the
//     scheduler recorded this has, by definition, not been told.
//   - IT HAS NOT ALREADY BEEN TOLD. One notice per pane per version.
//
// An empty fingerprint — the scheduler not knowing its own — brief nothing:
// there is nothing to compare against, and guessing types into a live agent.
func (r RunState) NeedsBriefing(fingerprint string) bool {
	if fingerprint == "" {
		return false // nothing to compare against; never guess
	}
	if !r.Briefable() {
		return false
	}
	if r.SpawnFingerprint == fingerprint {
		return false
	}
	return r.BriefedFingerprint != fingerprint
}

// NeedsPromptBriefing reports whether this pane was given instructions that
// have since been edited.
//
// The same three conditions as NeedsBriefing, against the other fingerprint —
// and THE REASON IT IS A SECOND METHOD RATHER THAN A PARAMETER is that the two
// facts are independent. A workflow document edited in another terminal moves
// this one and not the source; a scheduler bug fix moves the source and not
// this one. Sharing one stamp would let either notice silence the other.
//
// An UNKNOWN stamp is treated as stale here too, deliberately, and it is the
// common case for one tick after this field is introduced: every pane already
// running was spawned without one. Telling a pane its instructions may have
// changed when they may not have is a line of prose; leaving an agent working
// from superseded instructions is the failure this exists to prevent.
func (r RunState) NeedsPromptBriefing(promptFingerprint string) bool {
	if promptFingerprint == "" {
		return false // nothing to compare against; never guess
	}
	if !r.Briefable() {
		return false
	}
	if r.SpawnPromptFingerprint == promptFingerprint {
		return false
	}
	return r.BriefedPromptFingerprint != promptFingerprint
}

// Briefable reports whether anything may be typed into this run's pane at all.
//
// Shared by both staleness checks above, and it is the safety half of both:
// WorkerStarted is written only by the wrapper inside a worker pane, so it is
// the one thing that proves an AGENT is reading that stdin. A pane adopted from
// a title alone might be a bare shell, where an injected line and a carriage
// return is a command nobody typed.
//
// The PaneID check is a non-empty test, so an empty string
// fails it exactly as a nil pointer does.
func (r RunState) Briefable() bool {
	return r.Active() && r.PaneID != nil && *r.PaneID != "" && r.WorkerStarted
}

// WorkerExited reports that the wrapper in the run's CURRENT pane reported its
// agent exiting.
//
// worker.finished sets an exit code, worker.failed sets a failure, and either
// means the command inside the pane is over while zellij keeps the pane on
// screen. AN EXIT CODE OF 0 IS SUCH A REPORT — so it
// must be a nil check and never a comparison against 0.
//
// CURRENT is the whole point, and it is enforced by IDENTITY rather than by
// position in the journal. Two things establish it, and the second exists
// because the first is not enough: every fresh wrapper process clears both
// fields in the fold, which handles the run that exits and is revived
// AFTERWARDS (a SIGHUP'd pane, exit 129); and an exit is only applied at all
// when it carries the CURRENT SpawnToken, which handles the reverse — a wrapper
// that OUTLIVES the revive. Nothing kills the process behind a pane that was
// dragged to another tab, so the old wrapper keeps running, reaches its wait()
// long after a fresh agent was spawned into a new pane, and appends its
// worker.finished to the very same journal. By position that exit is the latest
// word; by identity it belongs to a wrapper this run no longer has.
func (r RunState) WorkerExited() bool { return r.ExitCode != nil || r.Failure != "" }

// Stage is one short human-facing word for the current situation.
//
// THE ORDER IS THE BEHAVIOUR. `exhausted` leads, ahead of `blocked`, which is
// itself ahead of `needs-input`, and all three ahead of the phase the agent
// last reported: they rank by HOW LITTLE WILL FIX THEM ON THEIR OWN. A question
// has an answer somebody can type; a block clears itself when its blocker
// lands; an exhausted run has neither exit and will read as whatever phase it
// died in otherwise.
//
// `stalled` sits below those three and above everything else. By the same "how
// little will fix this on its own" principle it would rank first — the marker
// retracts itself as soon as the screen moves, but what usually makes the
// screen move is a person unsticking the pane, so the underlying condition
// rarely ends on its own. IT RANKS FOURTH INSTEAD BECAUSE THE THREE ABOVE IT
// ARE THINGS SOMEBODY ASSERTED, each with a reason attached, WHILE A STALL IS
// THE ONLY ENTRY THE SCHEDULER INFERS, with no reason to offer. In practice the
// two cannot collide: the detection phase refuses to judge a run that is
// already exhausted, blocked, or awaiting an answer (a report that already
// explains the silence), so this rank only decides what a run reads as during
// the single tick a report arrives on top of a stall — and in that tick, the
// fact with a reason is the one a human should see. It still outranks pr-* and
// the reported phase deliberately: a stalled pane reading as `pr-success` or as
// whatever phase it last claimed is the lie this whole fact exists to stop.
func (r RunState) Stage() string {
	// The three terminal lifecycles answer for themselves, before any of the
	// orthogonal facts get a say: a reaped run's stall or block is history.
	if r.Retired {
		return "retired"
	}
	if r.Lifecycle == LifecycleArchived {
		return "archived"
	}
	if r.Lifecycle == LifecycleReaped {
		return "reaped"
	}
	if r.Lifecycle == LifecycleReleased {
		return "released"
	}
	switch {
	case r.Exhausted:
		return "exhausted"
	case r.Blocked:
		return "blocked"
	case r.NeedsInput():
		return "needs-input"
	case r.Stalled:
		return "stalled"
	case r.BeadClosed:
		return "done"
	case r.Lost:
		return "lost"
	case r.Failure != "":
		return "failed"
	}
	if r.PR != nil {
		return r.prStage()
	}
	if r.Phase != "" {
		return r.Phase
	}
	return string(r.Lifecycle)
}

// prStage is the word a run with a pull request reads as. Only ever reached with
// a non-nil PR.
//
// Split out of Stage because this is the ONE branch group whose ordering is not
// part of Stage's argument above: merged/closed/ci are three mutually exclusive
// states of one pull request rather than three competing facts being ranked, so
// lifting them costs the doc comment nothing. UNEXPORTED deliberately — the
// corpus golden comparison (corpus_golden_test.go) censuses exported methods as
// derived views, and an exported PrStage would be a view the folded state has no
// counterpart for.
func (r RunState) prStage() string {
	switch {
	case r.PR.Merged():
		return "merged"
	case r.PR.State == PrClosed:
		return "pr-closed"
	}
	return "pr-" + string(r.PR.CI)
}

// CompactedFor returns this domain's own last home-pane reset; a domain never
// reset reads empty.
//
// DOMAIN "" IS ANSWERED FROM THE SCALAR FIELDS (CompactedAt/CompactNonce), not
// from Compactions, deliberately: those two keep folding on every
// scheduler.compacted regardless of domain, exactly as they did before this
// method existed, so this is the one read guaranteed to agree with a pre-domain
// journal and with the single-fleet path — both of which only ever write domain
// "". A non-empty domain has no scalar to fall back to, so it is answered from
// Compactions, and a domain with no entry there reads as never having been
// reset.
func (r RunState) CompactedFor(domain string) Compaction {
	if domain == "" {
		return Compaction{Domain: "", At: r.CompactedAt, Nonce: r.CompactNonce}
	}
	for _, compaction := range r.Compactions {
		if compaction.Domain == domain {
			return compaction
		}
	}
	return Compaction{Domain: domain}
}

// PromptsSeenFor returns the prompt fingerprint this domain's own loop has
// acted on.
//
// Same fallback as CompactedFor, for the same reason: domain "" is answered
// from the scalar PromptsSupervisor field, which keeps folding on every
// scheduler.prompts_seen regardless of domain, so a pre-domain journal and the
// single-fleet path answer exactly as they always did.
func (r RunState) PromptsSeenFor(domain string) PromptsSeen {
	if domain == "" {
		return PromptsSeen{Domain: "", Supervisor: r.PromptsSupervisor}
	}
	for _, seen := range r.PromptsSeen {
		if seen.Domain == domain {
			return seen
		}
	}
	return PromptsSeen{Domain: domain}
}
