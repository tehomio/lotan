// The shapes one tick is built from and reports through: Fleet and
// FleetContext (which fleet a tick serves), Action and TickReport (what it
// did and what it found), and the constants every phase — in this package
// and its five siblings — reads or writes on the report.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"time"

	"github.com/tehomio/lotan/internal/throttle"
)

// ConsolePaneName is the fixed title stamped on every pane created in a
// fresh slaves tab before any run claims one.
const ConsolePaneName = "scheduler console"

// PromptNotice is what a live pane is told when the INSTRUCTIONS it was
// given have been edited since it started — its command template, the
// sentences the scheduler injects into that template, or the documents the
// prompt names.
//
// Generic, exactly like config.GrantsSentence and config.ReloadNotice and
// for the same reason: a fingerprint says THAT the text moved and never what
// it now says. But it is a separate sentence rather than a reuse of either
// of those, because the two facts ask different things of the agent — a
// supervisor that gained a command changes what this pane MAY do, while an
// edited workflow changes what it SHOULD be doing, and only the second is
// worth interrupting current work over.
const PromptNotice = "[scheduler] The instructions this pane was started with have been edited " +
	"since it began. Re-read the workflow and skill files your task named before " +
	"your next step, and follow the versions on disk now — not the ones you read " +
	"at the start. If what you have already done contradicts them, say so in the " +
	"pull request rather than silently reworking it."

// RebasedKind and RefreshSkippedKind are the two action kinds the refresh
// phase puts in a tick report.
//
// Named here rather than reused from the refresh package's own outcome
// constants, which they deliberately do not match: an outcome describes what
// happened to a checkout, while an action kind is a column in the report an
// agent reads, and "skipped" alone would say nothing about which phase
// skipped what.
const (
	RebasedKind        = "rebased"
	RefreshSkippedKind = "refresh-skipped"
)

// SyncedKind is the action kind a checkout that Phase 13 moved puts in a tick
// report: a worker branch that received a targeted sync commit, or the
// primary checkout fast-forwarded or cleanly merged onto the base ref.
const SyncedKind = "synced"

// The action kinds of the primary checkout's short-lived `main-sync` pane
// (mainsync.go): spawned, auto-closed once the base ref is merged, and
// failed or timed out. A failed or timed-out attempt is reported BOTH as a
// MainSyncFailedKind action and as a TickReport.Errors line, so it is never
// lost among routine actions.
const (
	MainSyncStartedKind   = "main-sync-started"
	MainSyncCompletedKind = "main-sync-completed"
	MainSyncFailedKind    = "main-sync-failed"
)

// MainSyncPaneName is the title of the primary checkout's `main-sync` pane.
const MainSyncPaneName = "main-sync"

// SyncNotice is what a live worker pane is told when Phase 13 appended a
// targeted sync commit to its branch. {base} is the base ref, {short_head}
// the sync commit, {updated} the paths written and {skipped} the clause
// naming the pending paths left alone (empty when none were).
//
// Unlike RebaseNotice it needs no reassurance about history: the sync is an
// ordinary commit on top of the agent's own, nothing it staged or edited was
// touched, and a path it changed itself was skipped rather than overwritten.
const SyncNotice = "[scheduler] Synced agent files from {base} ({short_head}): updated {updated}{skipped}. " +
	"Re-read any updated skills or formulas you rely on."

// SpawnedKind is the action kind a successful spawn puts in a tick report.
//
// Named because it crosses a module boundary: the conductor counts these to
// drive grant accounting, the turn-order clock and the rotation's fleet-wide
// spawn budget. As a bare literal on both sides, renaming the kind here
// would leave the conductor counting zero spawns forever, and no test of
// either package alone would notice.
const SpawnedKind = "spawned"

// SpawnDeferredKind is the action kind a claimed bead reports when its pane
// is deferred (paneDeferral): every routable provider is at its throttle cap
// while an unroutable sibling has spare cap. The claim is released, the bead
// is not parked, and a later tick retries it.
const SpawnDeferredKind = "spawn-deferred"

// EpicClosedKind is the action kind a successful epic close puts in a tick
// report: subject = the epic id, detail = the close reason.
const EpicClosedKind = "epic-closed"

// The action kinds the research pass (research.go) puts in a tick report: a
// pending research request the fleet admitted as a workflow=research run, and
// one it withdrew because the request failed the eligibility predicate. A
// dispatched request ALSO reports start's own SpawnedKind action, so the
// conductor's grant accounting counts a research pane like any other.
const (
	ResearchDispatchedKind = "research-dispatched"
	ResearchWithdrawnKind  = "research-withdrawn"
)

// The action kinds enrollResearchEpic puts in a tick report when a published
// Research run asked for its epic to be drained: one for an epic it added to
// the drain list, one for an epic it left alone because it was already
// drained or covered by an active parent drain. Warning skips and errors go to
// TickReport.Errors instead.
const (
	ResearchDrainAddedKind   = "research-drain-added"
	ResearchDrainSkippedKind = "research-drain-skipped"
)

// RebaseNotice is what a live pane is told when its own checkout was moved
// underneath it.
//
// The third notice, and the only one about a change to the pane's FILES
// rather than to what it was told — config.ReloadNotice says the supervisor
// moved, PromptNotice says the instructions were edited, and both point an
// agent at documents its worktree may not have had yet. No fingerprint and
// no once-per-version stamp behind this one, because unlike those two it is
// not a comparison that can hold true for hours: it is sent on the tick a
// rebase actually happened, which is the whole of its idempotency.
//
// It states what was NOT touched as well as what was. An agent that finds
// its base commit changed has no way to tell a rebase from someone reaching
// into its worktree, and the refusals in the refresh package — clean tree,
// unpublished branch, abort on conflict — are exactly the reassurance it
// cannot derive on its own.
const RebaseNotice = "[scheduler] Your worktree was rebased onto {base}: agent-facing files " +
	"(skills, workflows, formulas, the scheduler CLI) had landed there that your " +
	"checkout did not have. Your working tree was clean and your branch was " +
	"unpushed, so nothing uncommitted was touched; your commits were replayed on " +
	"top, except any whose change is already in {base}, which git drops as " +
	"redundant. Re-read any workflow or skill file your task named before your " +
	"next step, check `git log` if you need to know exactly what you now carry, " +
	"and re-run anything whose result depended on the old base."

// Unarchived stands in for a dead run's archive path when the move itself
// failed. It goes into the tally and into the block note, so it has to read
// as an absent journal rather than as a path somebody will go looking for.
const Unarchived = "(journal could not be archived)"

// RemedyLeaveAlone marks an unattributed run whose pane is alive in another
// fleet's tab — an agent is working it right now, so the only correct advice
// is to leave it alone. Produced by unattributedRunSummary; shipped over
// TickReport's JSON surface, so it is a contract with external
// readers, not an internal detail.
const RemedyLeaveAlone = "leave-alone"

// RemedyAdoptOrRelease marks an unattributed run with no live pane anywhere:
// nobody is working it, so it may be adopted or released. See
// RemedyLeaveAlone.
const RemedyAdoptOrRelease = "adopt-or-release"

// NoNamedBlocker is how a block that names no bead is shown. Such a block is
// a real report — an agent knows about things the tracker never recorded —
// but it is not a claim `bd` can check, so it is the one kind nothing here
// retracts on its own. Deliberately NOT phrased as a blocker: see
// BlockedByPhrase.
const NoNamedBlocker = "blocked (no blocking bead named)"

// UnnamedReason is how an exhaustion or block nobody gave a reason for is shown.
// The CLI refuses to record one, but `done --bead-status <not-closed>`
// synthesises the report on an agent's behalf and a hand-written journal
// line can say anything.
const UnnamedReason = "(no reason given)"

// StallDigestChars is how many hex characters of a frozen screen's SHA-256
// are journalled with a stall. Enough to tell two frozen screens apart when
// comparing stalls across a clear; the digest identifies a screen, it never
// authenticates one.
const StallDigestChars = 12

// Fleet is the one fleet every tick runs as. The single fleet owns every run
// on the board and stamps none, so Selects and Owns are always empty; the
// fields stay only so the phases that still read them compile.
type Fleet struct {
	// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
	Selects string
	Owns    string
	// MaxPriority is always nil for the single fleet (the global
	// [selection] max_priority applies).
	//
	// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
	MaxPriority *int
}

// FleetContext is what a caller that holds no pane environment states about
// the one fleet it ticks: the tab the fleet lives in, its optional home pane
// and the conductor's per-rotation orders. The tab names no domain.
//
// HomePaneID is deliberately optional. A tab a human is attached to has a
// home pane worth retitling and worth restoring focus to; a detached session
// has neither, and nil is that absence rather than an error.
//
// ReserveExtra is CPU headroom, in cores, added on top of
// [worker.limits] reserve_cores for the panes this fleet spawns.
type FleetContext struct {
	// Domain is ignored by the single fleet.
	//
	// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
	Domain       string
	TabBase      string
	HomePaneID   *string
	ReserveExtra int
	// MaxPriority is the registration's stated priority cutoff
	// (`attach --max-priority`); nil means the global [selection] max_priority.
	MaxPriority *int
	// Throttle is the usage-throttle orders for this rotation; nil means no
	// throttle (the tick is then byte-identical to one without the feature,
	// except that reconcile still refuses to adopt a pane an earlier forced
	// handoff retired).
	Throttle *ThrottleOrders
}

// HandoffTarget names a run the conductor wants asked to write a handoff.
// Provider is the provider whose threshold asked for the handoff ("" for a
// single-provider decision). Reason is "" for an ordinary usage-threshold
// handoff and HandoffReasonAgyFallback when the run is recycled onto the
// google-ai-ultra -> agy fallback.
type HandoffTarget struct{ RunID, BeadID, Provider, Reason string }

// HandoffReasonAgyFallback is the HandoffTarget.Reason of a native
// google-ai-ultra Build run recycled because the agy fallback became effective.
const HandoffReasonAgyFallback = "agy-fallback"

// ProviderOrders is one provider's slice of the throttle orders, in
// usage.auth_keys order.
type ProviderOrders struct {
	Provider   string  // auth key = provider name (anthropic, openai-codex)
	Level      string  // throttle.Level.String() of this provider's pooled level
	Pct        float64 // pooled used% on its binding window
	Halted     bool
	Discovered bool // always true for Providers[0]; for a later key: the auth store holds the key or one of its -account-N slots
	Share      int  // baseline width share (0 when not discovered or halted)
	Cap        int  // level cap on Share, plus any slots redistributed to this full-speed provider
}

// ThrottleOrders is what the conductor's usage controller asks of one
// fleet's tick. RequestHandoff is the fleet-wide list; a tick acts only on
// the runs of its own owned board.
type ThrottleOrders struct {
	Level string
	Pct   float64
	// Halted is true iff every DISCOVERED provider is halted; an undiscovered
	// provider never counts toward it.
	Halted bool
	// AdmissionHold explains a zero spawn budget attributable to the usage cap.
	AdmissionHold string
	// Providers is in auth_keys order; empty when the controller is
	// single-provider.
	Providers      []ProviderOrders
	RequestHandoff []HandoffTarget
	// Pending is every run already asked; the tick finalises each when due.
	// An entry's Domain is the domain of the run when it was asked ("" for a
	// request that predates it): only that domain's fleet may drop it.
	Pending      []throttle.PendingHandoff
	ResumeFirst  []string
	GraceSeconds float64
	// AgyCrossFamily reports whether Antigravity Gemini quota allows
	// cross-family reviewers for this tick. Zero value (false) fails closed.
	AgyCrossFamily bool
	// AgyFallback reports whether the google-ai-ultra -> Claude + agy fallback
	// is effective this rotation. Zero value (false) is native routing.
	AgyFallback bool
}

// HandoffLedger records the handoff lifecycle durably (throttle.Ledger
// satisfies it). nil on the Scheduler is the throttle's off switch.
type HandoffLedger interface {
	Requested(r throttle.HandoffRequest) error
	Forced(runID, beadID string, at time.Time, resumable bool, detail string) error
	Dropped(runID, beadID, reason string) error
	Resumed(beadID, runID string) error
	ResumeDropped(beadID, reason string) error
}

// Action is one thing the tick actually did, for the report the agent reads.
type Action struct {
	Kind   string
	RunID  string
	Detail string
}

// HumanGatedPark is one parked run waiting on a person whose park episode has not been alerted.
type HumanGatedPark struct {
	RunID, BeadID string
	Blockers      []string
	Kind, Action  string
	ParkedAt      string
}

// TickReport is everything one tick found and did, and the JSON surface
// several outside readers depend on — see TickReportDocument.
//
// Field order matters, because TickReportDocument emits its keys in this same order and that order is part
// of the pinned contract (see TickReportDocument's declaration order).
type TickReport struct {
	HomeTab   string
	SlavesTab string
	// Domain is the domain label this scheduler serves, derived from its
	// home tab.
	Domain string
	// Owns is the domain runs are attributed to. Empty means this scheduler
	// is un-scoped and owns every run on the shared board.
	Owns string
	// BillingMode is the fleet's billing mode, config.UsageModeAPI or
	// config.UsageModeSubscription, as the tick's configuration states it.
	BillingMode string
	// Foreign is how many active runs on the shared board belong to another
	// fleet.
	Foreign int
	// Unattributed is how many active runs nobody has claimed ownership of.
	Unattributed int
	// ForeignPanes are panes sitting in OUR slaves tab that belong to
	// another fleet's run. The dragged-pane disaster: fleet A reclaims the
	// run via lost -> revive and spawns a fresh pane, while the dragged one
	// keeps running here. Two live agents then share one worktree and one
	// branch, and until this existed neither fleet's report said so.
	ForeignPanes []map[string]any
	// ForeignRuns are the runs behind Foreign — BY ID, with the command
	// that recovers each. The count answers "is the queue short?"; the id
	// answers "what do I do?", which is the only question a reader of a
	// stranded run can act on.
	ForeignRuns []map[string]any
	// UnattributedRuns are the runs behind Unattributed — by id, each with
	// the remedy that fits it. Deliberately a list rather than one error per
	// run per tick: every non-holding fleet used to emit one of those every
	// tick until somebody attributed the run.
	UnattributedRuns []map[string]any
	MaxPanes         int
	Active           int
	FreeSlots        int
	// ReadyCandidates is how many beads selection would have taken had
	// there been slots and no admission gate — the queue's depth, as
	// against FreeSlots, which is the fleet's appetite. A conductor
	// round-robining several domains needs the difference to decide who
	// gets the next slot: a fleet with two free slots and nothing ready
	// wants none of them, and a fleet with none free and forty ready is
	// where the next one should go. Zero on a tick that never reached
	// selection (no free slots, or spawn refused outright), which reads as
	// "not measured" rather than "the queue is empty" — the conductor is
	// expected to weigh it against FreeSlots, which is zero in exactly that
	// case.
	ReadyCandidates int
	// WorkableUnevaluated says why this tick never ran selection, and so
	// never counted what each drain has workable now; "" when selection
	// ran. While it is set, every Focuses entry's "ready" is its 0
	// placeholder, not a count, and the FOCUS line says "not evaluated"
	// instead of "0 workable now" (tevel-iw6l22). Go-internal: not part of
	// Document, whose "ready" keeps its documented shape.
	WorkableUnevaluated string
	// HumanGateNotice is ONE scrubbed line (control whitespace such as tab/newline is deleted by ScrubName; only runs of spaces collapse) batching THIS tick's new human-gated parks; "" when none. Go-internal: not part of Document. The conductor emits it (tevel-5eheos.6).
	HumanGateNotice string
	// CloseoutNotice is ONE scrubbed line batching the closeout alerts
	// (CloseoutAlerts) whose closeout THIS tick wrote; "" when none. Kept
	// apart from HumanGateNotice so neither phase overwrites the other.
	// Go-internal: not part of Document.
	CloseoutNotice string
	// CloseoutAlerts: every epic closeout on the full board waiting on a
	// person (release-failed, or a Release Please PR awaiting a human merge)
	// whose episode has no epic.closeout_alerted. Go-internal: not part of
	// Document.
	CloseoutAlerts []EpicCloseoutAlert
	Actions        []Action
	Questions      []map[string]string
	// Blocked holds the runs that are parked on a blocker (their pane is
	// culled; claim and worktree kept). Not a summary
	// line: each one needs the agent driving the fleet to look at the
	// blocker and decide.
	Blocked []map[string]any
	// Exhausted holds the runs that gave up short of their goal (parked: their
	// pane is culled; claim and worktree kept). Like
	// Blocked, never summarised — and unlike it, nothing but a person will
	// ever clear one.
	Exhausted []map[string]any
	// HumanGated: every active, flagged, human-gated owned run whose episode has no run.human_alerted (HumanGatedParks of the folded owned board).
	HumanGated []HumanGatedPark
	// Stalled holds the runs whose panes have stopped moving. Like Blocked
	// and Exhausted, never summarised — and unlike either, nobody reported
	// it, so the pane id is part of the payload: acting on one means going
	// and looking at it.
	Stalled []map[string]any
	// StuckHandoffs holds the forced usage-throttle handoffs that cannot finish because their
	// run's pane is present but is one the scheduler never closes (not a worker pane, or the
	// supervisor's home pane), and this tick's reconcile will not mark the run lost (a pane it
	// loses is not listed). One entry per run per tick — deliberately a list rather than a
	// pane-kept action plus an error every tick. The handoff stays pending, the bead as it is, the
	// run active, and the pane untouched until the pane is gone, or (for a pane outside this
	// fleet's worker tabs) its worker reports exiting and reconcile marks the run lost. Not being an error,
	// an entry leaves the tick's exit status 0; traceTick emits one WARN log per entry instead
	// (stuckHandoffWarnings).
	StuckHandoffs []map[string]any
	// KeptRunIDs holds the ids of the runs this tick's reconcile kept with their pane outside
	// this fleet's worker tabs. Go-internal: the conductor reads it to pass those runs over when choosing
	// handoff targets; it is not part of Document.
	KeptRunIDs []string
	Runs       []map[string]any
	// Focuses holds one entry per live drain, in journal order: the epic, who
	// aimed the fleet at it, how much unfinished work is left, how much is
	// workable now ("ready"), what awaits consent, and how many runs it holds
	// ("active"). Empty means no drain resolved this tick; a drain whose bd
	// read failed still holds the backlog back (see Errors).
	Focuses []map[string]any
	// Pauses holds the operator pauses in effect for this fleet, in journal
	// order (scope "global" or "domain", domain, set_by, set_at, note).
	// Empty means admission is open.
	Pauses     []map[string]any
	Rejections []map[string]string
	// OpenPullRequests holds every pull request this scheduler's runs have
	// open — it watches them, it does not merge them.
	OpenPullRequests []map[string]any
	// PromptsSupervisor is the fingerprint of the SUPERVISOR's instructions
	// as this tick read them. Carried on the report rather than resolved
	// twice because the reset that acts on it happens after the tick, and
	// two independent readings of a file that is being edited can
	// disagree. Not rendered by any human-facing view — it is a hash — but
	// it is here for the loop and for anyone reading --json.
	PromptsSupervisor string
	// PromptsSupervisorSkill is the fingerprint of the supervisor SKILL
	// surface (prompts.Prompts.SupervisorSkill) as this tick read it. It
	// never drives a pane reset — only a soft-refresh notice to live
	// supervisors — and is "" when no supervisor skill files exist.
	PromptsSupervisorSkill string
	Errors                 []string
}

// Add appends one Action to the report.
func (r *TickReport) Add(kind, runID, detail string) {
	r.Actions = append(r.Actions, Action{Kind: kind, RunID: runID, Detail: detail})
}

// nonNil returns v, or a non-nil empty slice of the same type when v is nil.
//
// EVERY LIST FIELD OF [TickReportDocument] GOES THROUGH THIS. A
// zero-valued TickReport has nil slices, which encoding/json renders as
// `null` — a different wire shape a JSON reader would have to special-case.
// Coalescing in [TickReport.Document], the one place a report leaves the
// package, holds that whether the report was built by the tick phases or as a
// bare struct literal in a test.
func nonNil[T any](v []T) []T {
	if v == nil {
		return []T{}
	}
	return v
}

// actionDicts renders actions as one map per action, keyed by the Action
// struct's three fields — kind, run_id, detail. Actions is the one nested slice of
// structs on the report, so it is converted to the same map shape the
// summary functions (blockedSummary, runSummary, ...) build for every other
// list, rather than left for encoding/json to name the fields.
func actionDicts(actions []Action) []map[string]any {
	out := make([]map[string]any, 0, len(actions))
	for _, action := range actions {
		out = append(out, map[string]any{
			"kind":   action.Kind,
			"run_id": action.RunID,
			"detail": action.Detail,
		})
	}
	return out
}
