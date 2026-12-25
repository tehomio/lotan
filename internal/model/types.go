// The small records RunState and Board are built out of, plus SchedulerHealth.
//
// Every one of these is a Go struct with VALUE semantics: a fold branch copies the struct, sets what
// the event changed, and stores the copy. Nothing mutates through a pointer,
// so that a later event cannot retroactively alter a state an earlier one
// produced.
//
// The blank line below keeps this header out of package-doc position:
// model.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package model

import (
	"time"

	"github.com/tehomio/lotan/internal/adherence"
	"github.com/tehomio/lotan/internal/events"
)

// RetiredMolecule records a retired molecule and its origin.
type RetiredMolecule struct {
	Root       string
	Bead       string
	Generation int
	Reason     string
	PolicyBase string
	Pin        string
	Worktree   string
	Branch     string
	RetiredAt  string
}

// Question is a request for human input, from a worker pane or the scheduler itself.
type Question struct {
	ID   string
	Text string
	// Actor is who asked. The intended default is events.ActorWorker
	// ("worker"), which the Go ZERO VALUE ("") is not — every construction
	// site must set it, exactly as it must set PullRequest's two enums. This
	// package deliberately declares no NewQuestion: unlike a pull request,
	// a question is only ever built by the fold, from an event that names its
	// actor.
	Actor   string
	Options []string
	AskedAt string
	// Answer is NIL until somebody answers, and a POINTER TO THE EMPTY STRING
	// once somebody answers with nothing. The two are different states and the
	// difference is load-bearing — see Pending.
	Answer     *string
	AnsweredAt string
	// AnsweredBy and AnsweredRole name who answered through the hub (actor
	// name and role: admin, operator or viewer). Both are "" for a local
	// answer or a line written before they existed, which reads as admin.
	AnsweredBy   string
	AnsweredRole string
	// AdminOnly marks a question only an admin may answer (`lotan ask
	// --admin-only`), folded from events.InputRequestedAdminOnlyKey; a
	// missing or non-true value is false.
	AdminOnly bool
}

// Pending reports whether this question is still waiting for an answer.
//
// It is a nil check on Answer, NOT an emptiness test: a question answered with an empty string has
// a non-nil, empty Answer and is NOT pending. Testing emptiness instead would
// leave such a question waiting forever.
func (q Question) Pending() bool { return q.Answer == nil }

// PullRequest is what the scheduler knows about one run's pull request.
//
// Every field is a comparable scalar, so == compares two pull requests.
// CreatedAt and Commits are POLL-ONLY: the scheduler reads them from gh to
// prove the first push and never journals them, so a board rebuilt from the
// journal carries them zero. FirstHeadSHA, FirstPushCI, ForeignCommits,
// ChangesRequested and MergeSHA are journaled on run.pr_state; absent on a
// journal that predates them, they read as their zero values.
type PullRequest struct {
	Number         int64
	URL            string
	State          PrState
	CI             CiState
	HeadSHA        string
	ReviewDecision string
	IsDraft        bool

	// CreatedAt is when GitHub created the pull request (zero when unknown).
	// Poll-only, never journaled.
	CreatedAt time.Time
	// Commits is the number of commits on the pull request. Poll-only, never
	// journaled.
	Commits int64
	// FirstHeadSHA is the head SHA the first poll proved to be the first
	// pushed head; empty when the first push was missed or was not a single
	// commit.
	FirstHeadSHA string
	// FirstPushCI is the terminal CI verdict of FirstHeadSHA, set once; empty
	// until proven.
	FirstPushCI CiState
	// ForeignCommits counts commits authored by someone other than the PR
	// author.
	ForeignCommits int64
	// ChangesRequested counts CHANGES_REQUESTED reviews.
	ChangesRequested int64
	// MergeSHA is the merge commit SHA, set only once the PR is merged.
	MergeSHA string
}

// NewPullRequest builds a PullRequest carrying the defaults state=PrOpen and
// ci=CiUnknown.
//
// A BARE PullRequest{} IS NOT THAT, and must not be relied on: Go's zero value
// for both fields is the empty string, which is neither PrOpen nor CiUnknown.
// The difference is not cosmetic — a zero-valued State makes AwaitingHuman
// answer false for a PR that is in fact open, and a zero-valued CI is a state
// no Board view has a rung for. Use this wherever a PullRequest is built from a bare number.
func NewPullRequest(number int64) PullRequest {
	return PullRequest{Number: number, State: PrOpen, CI: CiUnknown}
}

// Merged reports whether the pull request landed.
func (p PullRequest) Merged() bool { return p.State == PrMerged }

// AwaitingHuman reports that the PR is open, CI is not red, and the only thing
// left is a person.
//
// A draft PR or one whose CI is still churning is not waiting on anybody; an
// open PR whose checks are green is waiting on a review or a merge. A
// CHANGES_REQUESTED review outranks CI entirely — the human has already
// spoken, so the answer is yes whatever the checks say.
func (p PullRequest) AwaitingHuman() bool {
	if p.State != PrOpen || p.IsDraft {
		return false
	}
	if p.ReviewDecision == "CHANGES_REQUESTED" {
		return true
	}
	return p.CI == CiSuccess
}

// BeadAttempts is how many runs of one bead have died, and what they left
// behind.
//
// Folded out of the shared `_scheduler` journal exactly as the ignored beads
// are, and for the same reason: THE FACT HAS TO OUTLIVE THE RUN IT DESCRIBES,
// and a dead run's journal is archived by the release that records this.
type BeadAttempts struct {
	Bead       string
	Count      int
	LastReason string
	// LastExitCode is nil when the death carried no exit code.
	LastExitCode *int64
	LastAt       string
	// Archives is where each failed run's journal was archived to, oldest
	// first — what the block note points a human at.
	Archives []string
}

// Fetch is when one fleet last fetched, so it can rate-limit its own
// refreshes.
//
// Folded out of the shared `_scheduler` journal exactly as the per-bead
// attempt tallies are, and kept PER FLEET rather than as one value for the
// whole repository — which is the whole reason this is a record with a domain
// on it rather than a bare timestamp field.
//
// A single shared clock reads as the obvious model, because the fetch itself
// genuinely is shared: worktrees have one refs/remotes between them. But the
// clock does not only gate the fetch — it gates the COMPARISON PASS THAT
// FOLLOWS IT, and that pass is per fleet, over that fleet's own worktrees.
// With one clock, two fleets ticking every 30 seconds on a 5-minute interval
// race, the same one wins every interval because their tick phases barely
// drift, and the loser's worktrees are never refreshed at all — silently, for
// the life of the session. The cost of separating them is one extra `git
// fetch` per fleet per interval, against a warm remote; the cost of sharing
// them was a whole fleet's runs going stale with nothing in any report to say
// so.
type Fetch struct {
	// Domain is the fleet, as the scheduler's ownership domain derives it.
	// EMPTY IS A REAL KEY, not a missing one: it is the un-scoped fleet that
	// owns everything (selection.require_domain = false).
	Domain string
	At     string
}

// Health is one domain's own currently-open failing-tick episode.
//
// Folded out of the shared `_scheduler` journal exactly as Fetch is, and kept
// PER DOMAIN for the transposed version of Fetch's own reason: once one
// conductor process round-robins several domains through a single phase loop,
// a tick that throws while reconciling one domain says nothing about whether
// the OTHER domains that same loop serves are getting through theirs. A single
// shared episode would read every domain as failing the moment any one of them
// started throwing, and every domain recovered the moment any one of them
// strung together a clean run — silently hiding a domain that is still broken
// behind a healthy sibling's good tick.
//
// PRESENT IN RunState.Healths ONLY WHILE THE EPISODE IT NAMES IS OPEN. A
// recovery for this domain — or a fresh supervisor superseding every episode on
// scheduler.started, exactly as it does for the pre-domain scalar fields —
// removes the domain's entry entirely rather than zeroing it in place, which is
// what lets Board.HealthFor read "missing" as "healthy" with no second flag to
// check.
type Health struct {
	// Domain is the domain this episode belongs to. Empty is a real key, not a
	// missing one — see Fetch — naming the un-scoped fleet, or any journal
	// written before a domain was ever attached to a tick-failure event.
	Domain       string
	FailingSince string
	Error        string
}

// Compaction is one domain's own last home-pane reset.
//
// Folded out of the shared `_scheduler` journal exactly as Fetch is, and kept
// PER DOMAIN for the same reason Health gives: once one conductor process
// serves several domains from a single supervisor pane, "when did we last
// reset" is a question the pane's OWN journal write can no longer answer with
// one shared timestamp — a reset triggered while reconciling one domain says
// nothing about whether another domain's own cooldown has elapsed. Kept
// ALONGSIDE, NOT INSTEAD OF, the scalar RunState.CompactedAt /
// RunState.CompactNonce fields: those keep folding exactly as they did before
// this existed (see RunState.CompactedFor), so a journal written by today's
// code still replays to the same scalars it always did.
type Compaction struct {
	Domain string
	At     string
	Nonce  string
}

// PromptsSeen is the prompt-instructions fingerprint one domain's loop has
// acted on.
//
// Folded out of the shared `_scheduler` journal exactly as Fetch is, and kept
// PER DOMAIN for the same reason Compaction is: a fingerprint reading taken
// while a conductor process was reconciling one domain is not evidence about
// what any other domain's own loop has acted on. Kept ALONGSIDE, NOT INSTEAD
// OF, the scalar RunState.PromptsSupervisor field, for the same compatibility
// reason (see RunState.PromptsSeenFor).
type PromptsSeen struct {
	Domain     string
	Supervisor string
}

// Focus is ONE drain of the fleet's set of drains (RunState.Focuses and
// Board.Focuses): an epic the fleet has been told to drain, to the exclusion of
// all else outside the set.
//
// Folded out of the shared `_scheduler` journal exactly as the ignored beads
// and the per-bead attempt tallies are, and for the same two reasons: the fact
// belongs to the fleet rather than to any one run, and that journal is never
// archived — so a drain outlives every run that finishes under it, every
// reload, and every restart.
type Focus struct {
	// Epic is the epic id the fleet is draining.
	Epic string
	// Bead marks a one-bead drain; Epic holds its id and MaxPriority is nil.
	Bead bool `json:",omitempty"`
	// SetAt and SetBy record when it was set and by whom, so a fleet found in
	// this mode hours later can say who put it there.
	SetAt string
	SetBy string
	// Note is free text the operator gave — why this epic, right now.
	Note string
	// MaxPriority is the drain's priority ceiling, folded from focus.set's
	// max_priority: nil means no ceiling (the drain covers its whole subtree,
	// exactly as before ceilings existed); otherwise 0..4 inclusive, and only
	// beads whose own priority is at most it are drained directly (a bead with
	// no priority counts as 99, above every ceiling). A focus.set update
	// replaces only this field. The fold always stores a freshly allocated
	// int, never writes through an existing pointer, and clones the pointer on
	// every copy of a Focus (cloneFocuses); code outside the fold must treat
	// it as read-only.
	MaxPriority *int
	// Allowed holds beads inside the epic a human has cleared BY NAME for
	// unattended work. Focus waives the ways a bead gets parked, with one
	// deliberate exception: `no-auto` is somebody having looked at that one
	// bead and said NOT WITHOUT ME. Naming the epic does not overturn a
	// statement made about a bead inside it, so those wait here until they are
	// cleared individually. They end with the drain, and are dropped when a
	// focus.set without a mode replaces the whole set — an allowance is given
	// for a drain, not for a bead forever.
	Allowed []string
}

// Pause is ONE operator pause on admission (RunState.Pauses and Board.Pauses):
// while it stands, the fleets it covers admit no new work, and the runs already
// in flight keep draining. Domain is the normalized fleet domain it covers; an
// empty Domain means every fleet.
//
// Folded out of the shared `_scheduler` journal for the same reasons Focus is:
// the fact belongs to the session rather than to any one run, and that journal
// is never archived — so a pause outlives every run, every reload, and every
// restart until somebody lifts it.
type Pause struct {
	// Domain is the fleet this pause covers, lower-cased; empty is every fleet.
	Domain string
	// SetAt and SetBy record when it was set and by whom, so a fleet found
	// paused hours later can say who paused it.
	SetAt string
	SetBy string
	// Note is free text the operator gave — why the pause, right now.
	Note string
}

// CloseoutStage is where an epic's closeout stands.
type CloseoutStage string

// The closeout stages, in the order a closeout normally advances through them;
// CloseoutReleaseFailed can interrupt any release stage and recovers on its own.
// CloseoutPostMerge is entered when integration and release succeed while
// post-merge children remain open under the epic.
//
// CloseoutAcceptanceQueued is an epic that needs an acceptance run at its head
// with none live yet (it waits for a free worker slot);
// CloseoutAcceptanceRunning is one whose acceptance run is live at that head.
const (
	CloseoutPROpen                CloseoutStage = "pr-open"
	CloseoutAcceptanceQueued      CloseoutStage = "acceptance-queued"
	CloseoutAcceptanceRunning     CloseoutStage = "acceptance-running"
	CloseoutAcceptanceRemediating CloseoutStage = "acceptance-remediating"
	CloseoutAcceptanceEscalated   CloseoutStage = "acceptance-escalated"
	CloseoutAwaitingReleasePR     CloseoutStage = "awaiting-release-pr"
	CloseoutAwaitingRelease       CloseoutStage = "awaiting-release"
	CloseoutReleaseFailed         CloseoutStage = "release-failed"
	CloseoutPostMerge             CloseoutStage = "post-merge"
)

// EpicCloseout is ONE epic's closeout in flight (RunState.EpicCloseouts and
// Board.EpicCloseouts): its integration PR into the default branch, then the
// release confirmation, before the scheduler closes the epic.
//
// Folded out of the `_scheduler` journal (epic.closeout_updated, _cleared,
// _alerted), so it survives restarts, StartedAt included.
type EpicCloseout struct {
	Epic              string        `json:"epic"`
	Stage             CloseoutStage `json:"stage"`
	PRNumber          int           `json:"pr_number,omitempty"`
	PRURL             string        `json:"pr_url,omitempty"`
	PRCI              string        `json:"pr_ci,omitempty"`
	MergeSHA          string        `json:"merge_sha,omitempty"`
	ReleaseMode       string        `json:"release_mode,omitempty"`
	ReleasePRMerge    string        `json:"release_pr_merge,omitempty"`
	ReleasePRNumber   int           `json:"release_pr_number,omitempty"`
	ReleasePRURL      string        `json:"release_pr_url,omitempty"`
	ReleasePRMergeSHA string        `json:"release_pr_merge_sha,omitempty"`
	ReleaseRunID      string        `json:"release_run_id,omitempty"`
	ReleaseRunURL     string        `json:"release_run_url,omitempty"`
	ReleaseTag        string        `json:"release_tag,omitempty"`
	AcceptanceStatus  string        `json:"acceptance_status,omitempty"`
	AcceptanceHeadSHA string        `json:"acceptance_head_sha,omitempty"`
	AcceptanceRound   int           `json:"acceptance_round,omitempty"`
	Detail            string        `json:"detail,omitempty"`
	// Head is the pull request's head branch when it is not the epic's own
	// integration branch (epic/<id>): the Hub's archive-only closeout of an
	// epic whose branch already merged with its OpenSpec change still active.
	// Empty means the integration branch. The closeout gate carries it
	// across updates.
	Head string `json:"head,omitempty"`
	// StartedAt is when the current Stage began; it survives same-stage updates.
	StartedAt string `json:"started_at,omitempty"`
	// UpdatedAt is the ts of the latest update.
	UpdatedAt string `json:"updated_at,omitempty"`
	// AlertedAt is the UpdatedAt the home pane was last alerted for ("" when not).
	AlertedAt string `json:"alerted_at,omitempty"`
}

// CloseoutAlertPending reports whether the closeout is in a state that needs a
// person (release-failed, acceptance-escalated, or a release PR awaiting a
// human's merge) and its current update has not been alerted yet.
func (c EpicCloseout) CloseoutAlertPending() bool {
	needsPerson := c.Stage == CloseoutReleaseFailed ||
		c.Stage == CloseoutAcceptanceEscalated ||
		(c.Stage == CloseoutAwaitingReleasePR && c.ReleasePRMerge == "human" && c.ReleasePRNumber > 0)
	return needsPerson && c.AlertedAt != c.UpdatedAt
}

// ResearchRequest is ONE pending research request (RunState.ResearchRequests
// and Board.ResearchRequests): a person asked, from the console, for a Research
// run on a needs-spec bead, and no fleet has dispatched or withdrawn it yet.
//
// Folded out of the shared `_scheduler` journal for the same reasons Focus is:
// it is intent about the session rather than about any one run, and that
// journal is never archived, so a request outlives every reload and restart
// until the fleet owning Domain admits or withdraws it.
type ResearchRequest struct {
	// Bead is the needs-spec bead Research was requested for. One pending
	// request per bead.
	Bead string
	// Title is the bead's title as the console saw it when the request was made.
	Title string
	// Domain is the fleet domain the request was addressed to: the fleet that
	// dispatches it.
	Domain string
	// RequestedBy is who asked.
	RequestedBy string
	// RequestedAt is the timestamp of the research.requested record.
	RequestedAt string
}

// SchedulerHealth is whether the loop's own ticks are getting through.
//
// Not a sixth member of the blocked/exhausted/needs-input/stalled/lost marker
// family — it is folded out of the never-archived `_scheduler` run instead, the
// same way scheduler.started / scheduler.reloaded are. This package's own doc
// comment places it against the run-fact family.
//
// This same shape answers two different questions at two different
// granularities: Board.HealthFor reads it PER DOMAIN, off Health's own fold
// (this is the type the store wraps a Health in). Board.SchedulerHealth stays
// the single board-level aggregate — the OLDEST open episode across every
// domain, failing iff any domain is — which is what keeps `status` honest
// without it having to learn about domains at all.
type SchedulerHealth struct {
	FailingSince string
	Error        string
}

// Failing reports whether an episode is currently open. A recovered or
// never-failed domain has no FailingSince, which is why "missing" needs no
// second flag beside it.
func (h SchedulerHealth) Failing() bool { return h.FailingSince != "" }

// MoleculeDeclaration is one molecule.poured as the scheduler's journal
// recorded it: the root it named and, as PouredBy, the run that poured it
// ("Off-workflow detection reads the whole run", contracts off-workflow-park
// and scheduler-package-split).
//
// Root and PouredBy hold the payload's value only when it is a JSON string, and ""
// for anything else (absent, a number, a bool), which is exactly what
// adherence.DeclaresMolecule reads: a non-string root or poured_by declares
// nothing there, and "" declares nothing here. Unlike the ignore list, a
// declaration is HISTORY: molecule.forgotten releases a molecule's beads but
// never erases that a run declared it. Generation is zero unless the pour
// recorded a strictly positive integer.
type MoleculeDeclaration struct {
	Root       string
	PouredBy   string
	Generation int
}

// declares reports whether this declaration names runID as its pourer, by
// handing the record it was folded from back to adherence.DeclaresMolecule —
// the one definition of a molecule declaration — rather than restating it.
func (m MoleculeDeclaration) declares(runID string) bool {
	return adherence.DeclaresMolecule(events.Event{
		Event: events.MoleculePoured,
		Data:  map[string]any{"root": m.Root, "poured_by": m.PouredBy},
	}, runID)
}

// DeployAuth holds the repo-level blanket deploy authorization folded from
// deploy_auth.granted and deploy_auth.revoked events in the _scheduler journal.
type DeployAuth struct {
	GrantID    string
	GrantedBy  string
	GrantedAt  string
	ExpiresAt  string
	NoExpiry   bool
	Note       string
	RevokedAt  string
	RevokedBy  string
	RevokeNote string
}

// ActiveAt reports whether the authorization is active at now.
// It fails closed on nil receiver, empty GrantID, non-empty RevokedAt, or
// missing/unparseable ExpiresAt when NoExpiry is false.
func (d *DeployAuth) ActiveAt(now time.Time) bool {
	if d == nil || d.GrantID == "" || d.RevokedAt != "" {
		return false
	}
	if d.NoExpiry {
		return true
	}
	if d.ExpiresAt == "" {
		return false
	}
	exp, err := time.Parse(time.RFC3339, d.ExpiresAt)
	if err != nil {
		return false
	}
	return now.Before(exp)
}

// StatusAt returns the authorization status at now:
// "none", "revoked", "expired", or "active".
func (d *DeployAuth) StatusAt(now time.Time) string {
	if d == nil || d.GrantID == "" {
		return "none"
	}
	if d.RevokedAt != "" {
		return "revoked"
	}
	if d.ActiveAt(now) {
		return "active"
	}
	return "expired"
}
