package supervisorflows

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// CloseoutFlowName is the registry name of the epic closeout flow.
const CloseoutFlowName = "closeout"

// The wake kinds the closeout flow emits; everything else it decides itself.
const (
	WakeDeltaSpecUnsynced = "delta-spec-unsynced"
	WakeMergeConflict     = "merge-conflict"
	WakeCIRed             = "ci-red"
	WakeReleaseFailed     = "release-failed"
	// WakeReleasePRApproval asks a human to merge a Release Please PR when
	// release_pr_merge is "human".
	WakeReleasePRApproval = "release-pr-approval"
	// WakeResearchEpicOpen surfaces a finished research epic once when
	// auto_close_research_epics is off.
	WakeResearchEpicOpen = "research-epic-open"
	// WakeAcceptanceEscalated surfaces an epic whose acceptance gate escalated
	// for human review (guardrail, round cap or invalid report); only a
	// RoleAdmin waiver or a fix that re-runs acceptance clears it.
	WakeAcceptanceEscalated = "epic-acceptance-escalated"
)

const (
	// closeoutInterval is the periodic cadence; [supervisor.closeout] has no
	// interval of its own.
	closeoutInterval = time.Minute
	// closeoutNudgeAfter is how long a Release Please PR may sit with no CI
	// before the one close/reopen nudge (GITHUB_TOKEN pushes start no CI).
	closeoutNudgeAfter = 60 * time.Second
	// releasePleaseHangCeiling is how long a Release Please PR's CI may remain
	// unfinished before it escalates from a transient sev2 wait to a blocking
	// sev1 release-failed escalation. Because ceiling = max(30m, wait), setting
	// release_please_wait_minutes >= 30 removes the sev2 window entirely.
	releasePleaseHangCeiling = 30 * time.Minute
	// releasePleaseHeadPrefix is the head ref prefix of a Release Please PR.
	releasePleaseHeadPrefix = "release-please--"
	// closeoutDefaultBase is the base ref when a CloseoutEpic names none.
	closeoutDefaultBase = "origin/main"
	// closeoutCloseReason is the bead close reason for a research epic.
	closeoutCloseReason = "All child tasks complete and OpenSpec archived"
)

// Terminal gates a closeout honors.
const (
	gateCommit   = "commit"
	gateDraftPR  = "draft-pr"
	gateReadyPR  = "ready-pr"
	gateMergedPR = "merged-pr"
)

// CloseoutEpic is one epic the closeout flow may act on this tick.
type CloseoutEpic struct {
	// Repo is the repository root; Epic the epic bead id.
	Repo string
	Epic string
	// Research marks a finished research epic with no epic/<id> branch.
	Research bool
	// Stage is the scheduler's closeout stage; "" when none is in flight.
	Stage model.CloseoutStage
	// Change is the epic's OpenSpec change name ("" when it has none).
	Change string
	// Branch is the integration branch; "" means epic/<Epic>.
	Branch string
	// BaseRef is the remote base, "" means origin/main.
	BaseRef string
	// PRNumber is the integration PR, 0 when unknown (matched by Branch).
	PRNumber int
	// TerminalGate is commit, draft-pr, ready-pr or merged-pr.
	TerminalGate string
	// ReleaseMode is "release-please" or another mode the flow ignores.
	ReleaseMode string
	// ReleasePRMerge is "auto" or "human".
	ReleasePRMerge string
	// ReleasePRNumber is the Release Please PR the scheduler is waiting on
	// (epic.closeout_updated release_pr_number); the flow acts on no other.
	ReleasePRNumber int
	// Detail and ReleaseRunURL describe a release-failed stage.
	Detail        string
	ReleaseRunURL string

	// AcceptanceRequired marks an epic whose acceptance gate must be
	// satisfied for the integration PR's head before it may merge.
	AcceptanceRequired bool
	// AcceptanceStatus and AcceptanceHeadSHA are the epic's recorded
	// acceptance verdict and the head it was reached at.
	AcceptanceStatus  acceptance.Status
	AcceptanceHeadSHA string
	// AcceptanceWaivedSHA is the head a RoleAdmin waiver is pinned to.
	AcceptanceWaivedSHA string
	// AcceptanceDetail explains an escalated acceptance gate.
	AcceptanceDetail string
	// TrainMode and ReleaseHold are the repository's release train, when the
	// source knows it (lotan-server does; a local source leaves them zero).
	// A PR the train holds, every PR under a release hold and a capability
	// PR in patch-only, is left alone: the flow neither drives nor escalates
	// it, and the Release Train view shows it as held instead.
	TrainMode   string
	ReleaseHold bool
	// HoldRunID and HoldSetByHub are the hold's run-scoped exception: a
	// hold the hub set for a release run's failed soak still lets that
	// run's fix and release PRs through (releasetrain.CheckHold).
	HoldRunID    string
	HoldSetByHub bool
	// ReleasePlan is the approved release plan's authorization when the
	// repository has release control enabled; nil when it has none. A PR
	// the plan names is never held by the train: closeout archives, syncs
	// and readies it, and leaves its merge to the release run (planned
	// items merge in plan order) or merges it on the plan's authority (the
	// run's fix PRs, and its Release Please PR without a merge card).
	ReleasePlan *releasetrain.PlanAuthorization
	// ReleaseOwnerHeld is true when an admin currently owns the repository's
	// release. While set, closeout skips merging any Release Please PR and
	// any PR listed in ReleaseOwnerPRs; branch sync, archiving, CI nudges,
	// tracking and approval wakes continue.
	ReleaseOwnerHeld bool
	// ReleaseOwnerPRs are the PR numbers explicitly listed in the
	// repository's release owner record.
	ReleaseOwnerPRs []int
}

// mergeBlockedByOwner reports whether pr must not be merged by closeout while
// an admin holds the repository's release ownership.
func (e CloseoutEpic) mergeBlockedByOwner(pr *supervisorforge.PRSummary) bool {
	if !e.ReleaseOwnerHeld || pr == nil {
		return false
	}
	return slices.Contains(e.ReleaseOwnerPRs, pr.Number) || releasetrain.IsReleasePleasePR(pr.HeadRef, pr.Labels)
}

// hold is the release train's hold with its run-scoped exception.
func (e CloseoutEpic) hold() releasetrain.Hold {
	return releasetrain.Hold{Active: e.ReleaseHold, RunID: e.HoldRunID, SetByHub: e.HoldSetByHub}
}

// planRole is how the approved release plan covers pr.
func (e CloseoutEpic) planRole(pr *supervisorforge.PRSummary) releasetrain.PlanRole {
	if pr == nil {
		return releasetrain.PlanRoleNone
	}
	return e.ReleasePlan.RoleOf(pr.Number, pr.HeadRef, pr.Labels)
}

// heldByTrain reports whether the release train intentionally holds pr: a
// release hold that does not admit it (only a release run's own fix and
// release PRs pass the hold its failed soak set), or a patch-only train that
// does not admit the PR's classification. A PR an approved release plan
// names is never held by the mode. The PR is classified by the title the flow would give it
// (NormalizePRTitle over its files), so a docs- or tooling-only PR whose
// title still claims feat is not held forever. A source that names no train
// mode holds nothing.
func (r *closeoutRun) heldByTrain(ctx context.Context, pr *supervisorforge.PRSummary) (bool, error) {
	role := r.e.planRole(pr)
	if ok, _ := releasetrain.CheckHold(r.e.hold(), r.e.ReleasePlan.RunIDFor(role)); !ok {
		return true, nil
	}
	if (role != releasetrain.PlanRoleNone && r.e.ReleasePlan.ApprovalValid()) || r.e.TrainMode != string(releasetrain.ModePatchOnly) || pr == nil {
		return false, nil
	}
	files, err := r.prFiles(ctx, pr.Number)
	if err != nil {
		return false, err
	}
	title := NormalizePRTitle(pr.Title, files)
	ok, _ := releasetrain.AllowsMerge(releasetrain.ModePatchOnly, false,
		releasetrain.ClassifyPR(releasetrain.PRInput{Title: title, HeadRef: pr.HeadRef, Labels: pr.Labels}))
	return !ok, nil
}

// prFiles lists PR n's changed files at most once per step.
func (r *closeoutRun) prFiles(ctx context.Context, n int) ([]string, error) {
	if files, ok := r.files[n]; ok {
		return files, nil
	}
	files, err := r.env.Forge.PRFiles(ctx, r.e.Repo, n)
	if err != nil {
		return nil, err
	}
	if r.files == nil {
		r.files = map[int][]string{}
	}
	r.files[n] = files
	return files, nil
}

// acceptanceSatisfied reports whether the acceptance gate lets headSHA merge:
// not required, passed at exactly headSHA, or waived at exactly headSHA.
func (e CloseoutEpic) acceptanceSatisfied(headSHA string) bool {
	if !e.AcceptanceRequired {
		return true
	}
	if !acceptance.IsValidSHA(headSHA) {
		return false
	}
	if e.AcceptanceStatus == acceptance.StatusPassed && strings.EqualFold(e.AcceptanceHeadSHA, headSHA) {
		return true
	}
	return e.AcceptanceWaivedSHA != "" && strings.EqualFold(e.AcceptanceWaivedSHA, headSHA)
}

func (e CloseoutEpic) branch() string {
	if e.Branch != "" {
		return e.Branch
	}
	return "epic/" + e.Epic
}

func (e CloseoutEpic) base() string {
	if e.BaseRef != "" {
		return e.BaseRef
	}
	return closeoutDefaultBase
}

// baseBranch is BaseRef without its remote, the name a PR is based on.
func (e CloseoutEpic) baseBranch() string {
	_, name, ok := strings.Cut(e.base(), "/")
	if !ok {
		return e.base()
	}
	return name
}

// CloseoutListError is returned by CloseoutSource.Epics, alongside the epics
// it did read, when some repositories could not be read: the flow acts on
// what it got and closes no escalation of the unread repositories.
type CloseoutListError struct {
	Repos []string
	Err   error
}

func (e *CloseoutListError) Error() string { return "listing closeout epics: " + e.Err.Error() }

func (e *CloseoutListError) Unwrap() error { return e.Err }

// CloseoutSource lists the epics to close out and closes finished ones.
type CloseoutSource interface {
	// Epics lists drained epics in pr-open, acceptance-queued,
	// acceptance-running, acceptance-remediating, acceptance-escalated, awaiting-release-pr,
	// awaiting-release or release-failed, and finished research epics. A
	// *CloseoutListError names the repositories it could not read.
	Epics(ctx context.Context) ([]CloseoutEpic, error)
	// CloseEpic closes an epic bead (bd close).
	CloseEpic(ctx context.Context, repo, epic, reason string) error
}

// ArchiveRefusal is the error CloseoutTree.Archive returns when
// openspec_archive.py refuses; Reason is its "reason" field.
type ArchiveRefusal struct{ Reason, Detail string }

func (a *ArchiveRefusal) Error() string {
	return "openspec archive refused: " + a.Reason + ": " + a.Detail
}

// MergeResult is one merge attempt. A conflicting merge is aborted before it
// is reported, so the tree is clean either way.
type MergeResult struct {
	Conflict bool
	// Files are the conflicting paths when Conflict.
	Files []string
}

// CloseoutGit is the git side of closeout.
type CloseoutGit interface {
	// ChangeActive fetches and reports whether openspec/changes/<change>/
	// exists at ref.
	ChangeActive(ctx context.Context, repo, ref, change string) (bool, error)
	// OpenTree adds a detached worktree at ref, after a fetch.
	OpenTree(ctx context.Context, repo, ref string) (CloseoutTree, error)
}

// CloseoutTree is one detached worktree; Close removes it.
type CloseoutTree interface {
	// Archive runs openspec_archive.py archive --repo <tree> --change
	// <change> --epic <epic> and commits; a refusal is an *ArchiveRefusal.
	Archive(ctx context.Context, change, epic string) error
	// Merge runs git merge --no-edit onto, aborting on conflict.
	Merge(ctx context.Context, onto string) (MergeResult, error)
	// Push fast-forwards branch to HEAD; it never forces.
	Push(ctx context.Context, branch string) error
	// PublishArchive pushes HEAD to a new branch and opens a PR to base with
	// title, returning the PR number.
	PublishArchive(ctx context.Context, branch, base, title string) (int, error)
	Close() error
}

// CloseoutGH is the gh reads and writes supervisorforge does not carry.
type CloseoutGH interface {
	// CIState is the pessimistic CI verdict on exactly headSHA; CiUnknown
	// means no check has started.
	CIState(ctx context.Context, repo, headSHA string) (model.CiState, error)
	// ReadyPR marks a draft PR ready for review.
	ReadyPR(ctx context.Context, repo string, number int) error
}

// CloseoutFlow is Flow #1: epic closeout from the integration PR to a merged
// Release Please release. Its Env.Forge, Env.Counters and the four
// dependencies must be set; a missing one fails the tick rather than
// degrading it into an unsafe partial run.
type CloseoutFlow struct {
	Source CloseoutSource
	Git    CloseoutGit
	GH     CloseoutGH

	mu         sync.Mutex
	inflight   map[string]bool
	retryAfter time.Time
}

var _ Flow = (*CloseoutFlow)(nil)

// Name implements Flow.
func (*CloseoutFlow) Name() string { return CloseoutFlowName }

// Enabled implements Flow.
func (*CloseoutFlow) Enabled(cfg config.Supervisor) bool { return cfg.Closeout.Enabled }

// Interval implements Flow.
func (*CloseoutFlow) Interval(config.Supervisor) time.Duration { return closeoutInterval }

// claim is the single-flight guard per (repo, epic).
func (f *CloseoutFlow) claim(e CloseoutEpic) (release func(), ok bool) {
	key := e.Repo + "\x00" + e.Epic
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.inflight == nil {
		f.inflight = map[string]bool{}
	}
	if f.inflight[key] {
		return nil, false
	}
	f.inflight[key] = true
	return func() {
		f.mu.Lock()
		delete(f.inflight, key)
		f.mu.Unlock()
	}, true
}

func (f *CloseoutFlow) backingOff(now time.Time) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return now.Before(f.retryAfter)
}

func (f *CloseoutFlow) backOff(until time.Time) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if until.After(f.retryAfter) {
		f.retryAfter = until
	}
}

// LevelKinds implements LevelFlow.
func (*CloseoutFlow) LevelKinds() []string {
	return []string{WakeReleaseFailed, WakeMergeConflict, WakeCIRed, WakeResearchEpicOpen, WakeReleasePRApproval, WakeAcceptanceEscalated}
}

// Tick implements Flow. A failing epic does not stop the others; its error
// is logged and returned only when the tick produced no exception. A
// rate-limited forge ends the tick cleanly and pauses the flow until its
// retry time.
func (f *CloseoutFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	if f.Source == nil || f.Git == nil || f.GH == nil || env.Forge == nil || env.Counters == nil {
		return nil, errors.New("closeout: source, git, gh, forge and counters are required")
	}
	now := env.Now
	if now.IsZero() {
		now = time.Now()
	}
	if f.backingOff(now) {
		env.unobserved("")
		return nil, nil
	}
	epics, err := f.Source.Epics(ctx)
	var partial *CloseoutListError
	if err != nil && !errors.As(err, &partial) {
		return nil, fmt.Errorf("closeout: listing epics: %w", err)
	}
	if partial != nil {
		for _, repo := range partial.Repos {
			env.unobserved(repo)
		}
		if env.Logf != nil {
			env.Logf("closeout: %v", partial)
		}
	}
	openPRs := map[string][]supervisorforge.PRSummary{}
	var excs []WakeException
	var errs []error
	for _, e := range epics {
		release, ok := f.claim(e)
		if !ok {
			continue
		}
		run := &closeoutRun{f: f, env: env, e: e, openPRs: openPRs}
		wake, err := run.step(ctx)
		release()
		if err != nil {
			var rl *supervisorforge.RateLimitError
			if errors.As(err, &rl) {
				if rl.RetryAfter > 0 {
					f.backOff(now.Add(rl.RetryAfter))
				}
				if env.Logf != nil {
					env.Logf("closeout: forge rate limited; backing off for %s", rl.RetryAfter)
				}
				env.unobserved("")
				break
			}
			env.unobserved(e.Repo)
			errs = append(errs, fmt.Errorf("epic %s: %w", e.Epic, err))
			if env.Logf != nil {
				env.Logf("closeout: epic %s: %v", e.Epic, err)
			}
			continue
		}
		excs = append(excs, wake...)
	}
	if len(excs) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return excs, nil
}

// closeoutRun is one epic's step.
type closeoutRun struct {
	f       *CloseoutFlow
	env     Env
	e       CloseoutEpic
	openPRs map[string][]supervisorforge.PRSummary
	files   map[int][]string
}

func (r *closeoutRun) key(kind string, extra ...string) string {
	return strings.Join(append([]string{"closeout", kind, r.e.Repo, r.e.Epic}, extra...), ":")
}

func (r *closeoutRun) wake(kind string, sev WakeSeverity, target, summary, dedup string, facts map[string]any) []WakeException {
	if facts == nil {
		facts = map[string]any{}
	}
	facts["epic"] = r.e.Epic
	return []WakeException{{
		Kind: kind, Severity: sev, Repo: r.e.Repo, Target: target, Summary: summary, Facts: facts, DedupKey: dedup,
	}}
}

func (r *closeoutRun) step(ctx context.Context) ([]WakeException, error) {
	switch {
	case r.e.Research:
		return r.research(ctx)
	case r.e.Stage == model.CloseoutReleaseFailed:
		detail := Scrub(r.e.Detail, 256)
		return r.wake(WakeReleaseFailed, WakeEscalate, r.e.Epic,
			"release failed for epic "+r.e.Epic+": "+detail,
			strings.Join([]string{CloseoutFlowName, WakeReleaseFailed, r.e.Epic, r.e.ReleaseRunURL}, "|"),
			blockingRelease(map[string]any{"detail": detail, "run_url": r.e.ReleaseRunURL},
				"the release of epic "+r.e.Epic+" failed: nothing behind it ships until it is fixed")), nil
	case r.e.Stage == model.CloseoutAwaitingReleasePR && r.e.ReleasePRNumber > 0:
		// Only the PR the scheduler named, and only while it waits on a
		// release PR; awaiting-release has none to act on.
		return r.release(ctx)
	case r.e.Stage == model.CloseoutPROpen, r.e.Stage == model.CloseoutAcceptanceQueued, r.e.Stage == model.CloseoutAcceptanceRunning,
		r.e.Stage == model.CloseoutAcceptanceRemediating, r.e.Stage == model.CloseoutAcceptanceEscalated:
		// The integration PR is archived and synced while acceptance runs, so
		// it judges the head that will merge; drivePR holds the merge itself.
		return r.epicPR(ctx)
	}
	return nil, nil
}

// findPR returns the open PR numbered number, else the one with head ref.
// Open PRs are listed at most once per repo per tick.
func (r *closeoutRun) findPR(ctx context.Context, number int, head string) (*supervisorforge.PRSummary, error) {
	prs, ok := r.openPRs[r.e.Repo]
	if !ok {
		var err error
		prs, err = r.env.Forge.ListOpenPRs(ctx, r.e.Repo, nil, nil)
		if err != nil {
			return nil, err
		}
		if r.openPRs != nil {
			r.openPRs[r.e.Repo] = prs
		}
	}
	for i := range prs {
		if (number > 0 && prs[i].Number == number) || (number == 0 && prs[i].HeadRef == head) {
			pr := prs[i]
			return &pr, nil
		}
	}
	return nil, nil
}

// epicPR drives an epic/<id> PR: archive, title, merge-sync, gate, acceptance
// gate, squash-merge. An escalated acceptance gate wakes whether or not the PR
// is open yet.
func (r *closeoutRun) epicPR(ctx context.Context) ([]WakeException, error) {
	if err := validGate(r.e.TerminalGate); err != nil {
		return nil, err
	}
	escalated := r.acceptanceEscalated()
	pr, err := r.findPR(ctx, r.e.PRNumber, r.e.branch())
	if err != nil {
		return escalated, err
	}
	if pr == nil {
		return escalated, nil
	}
	// A train-held PR is neither driven nor escalated, but the epic's own
	// acceptance escalation still surfaces.
	if held, err := r.heldByTrain(ctx, pr); err != nil || held {
		return escalated, err
	}
	if r.e.TerminalGate == gateMergedPR && r.e.Change != "" {
		head := pr.HeadRef
		if head == "" {
			head = r.e.branch()
		}
		active, err := r.f.Git.ChangeActive(ctx, r.e.Repo, "origin/"+head, r.e.Change)
		if err != nil {
			return escalated, err
		}
		if active {
			wake, err := r.archiveEpicBranch(ctx, head)
			return append(escalated, wake...), err
		}
	}
	wake, err := r.drivePR(ctx, pr)
	return append(escalated, wake...), err
}

// acceptanceEscalated is the epic-acceptance-escalated wake while the epic's
// acceptance gate is escalated, else nil.
func (r *closeoutRun) acceptanceEscalated() []WakeException {
	if r.e.AcceptanceStatus != acceptance.StatusEscalated && r.e.Stage != model.CloseoutAcceptanceEscalated {
		return nil
	}
	detail := Scrub(cmp.Or(r.e.AcceptanceDetail, r.e.Detail, "acceptance escalated for human review"), 256)
	return r.wake(WakeAcceptanceEscalated, WakeEscalate, r.e.Epic,
		"epic "+r.e.Epic+" acceptance escalated: "+detail,
		strings.Join([]string{CloseoutFlowName, WakeAcceptanceEscalated, r.e.Repo, r.e.Epic, r.e.AcceptanceHeadSHA}, "|"),
		map[string]any{"detail": detail, "head_sha": r.e.AcceptanceHeadSHA})
}

// validGate rejects an empty or unknown terminal gate, so a misconfigured
// closeout can never fall through to a merge.
func validGate(gate string) error {
	switch gate {
	case gateCommit, gateDraftPR, gateReadyPR, gateMergedPR:
		return nil
	}
	return fmt.Errorf("unknown terminal gate %q (want commit, draft-pr, ready-pr or merged-pr)", gate)
}

// archiveEpicBranch archives the change on branch and pushes it; the next
// tick sees the new head. It ends the epic's step either way.
func (r *closeoutRun) archiveEpicBranch(ctx context.Context, branch string) ([]WakeException, error) {
	tree, err := r.f.Git.OpenTree(ctx, r.e.Repo, "origin/"+branch)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tree.Close() }()
	if err := tree.Archive(ctx, r.e.Change, r.e.Epic); err != nil {
		return r.archiveFailure(err)
	}
	return nil, tree.Push(ctx, branch)
}

func (r *closeoutRun) archiveFailure(err error) ([]WakeException, error) {
	var ref *ArchiveRefusal
	if errors.As(err, &ref) && ref.Reason == "delta-spec-unsynced" {
		detail := Scrub(ref.Detail, 256)
		return r.wake(WakeDeltaSpecUnsynced, WakeActionable, r.e.Change,
			"delta specs of change "+r.e.Change+" are not synced into openspec/specs/: "+detail,
			strings.Join([]string{CloseoutFlowName, WakeDeltaSpecUnsynced, r.e.Repo, r.e.Change}, "|"),
			map[string]any{"change": r.e.Change, "detail": detail}), nil
	}
	return nil, err
}

// drivePR is the shared gate for an integration or archive PR.
func (r *closeoutRun) drivePR(ctx context.Context, pr *supervisorforge.PRSummary) ([]WakeException, error) {
	if err := validGate(r.e.TerminalGate); err != nil {
		return nil, err
	}
	if held, err := r.heldByTrain(ctx, pr); err != nil || held {
		return nil, err
	}
	forge := r.env.Forge
	files, err := r.prFiles(ctx, pr.Number)
	if err != nil {
		return nil, err
	}
	if want := NormalizePRTitle(pr.Title, files); want != pr.Title {
		if err := forge.EditPRTitle(ctx, r.e.Repo, pr.Number, want); err != nil {
			return nil, err
		}
	}
	if r.e.TerminalGate == gateCommit || r.e.TerminalGate == gateDraftPR {
		return nil, nil
	}

	if prConflicting(pr) {
		return r.syncBranch(ctx, pr)
	}

	ci, err := r.f.GH.CIState(ctx, r.e.Repo, pr.HeadSHA)
	if err != nil {
		return nil, err
	}
	switch ci {
	case model.CiFailure:
		return r.ciRed(pr)
	case model.CiSuccess:
	default:
		return nil, nil
	}

	if r.e.TerminalGate == gateReadyPR {
		if pr.Draft {
			return nil, r.f.GH.ReadyPR(ctx, r.e.Repo, pr.Number)
		}
		return nil, nil
	}
	if !prReadyBranchState(pr) {
		return nil, nil
	}
	if !r.e.acceptanceSatisfied(pr.HeadSHA) {
		// Archived, synced and green, but acceptance has neither passed nor
		// been waived at this exact head: wait for it.
		return nil, nil
	}
	if r.e.mergeBlockedByOwner(pr) {
		return nil, nil
	}
	if role := r.e.planRole(pr); role != releasetrain.PlanRoleNone {
		// A planned item merges in its release run, in plan order; the run's
		// fix PR merges here once the plan authorizes it at this green head.
		if role == releasetrain.PlanRoleItem || !r.planAuthorizes(pr) {
			return nil, nil
		}
	}
	if isRenovateBranch(pr.HeadRef) {
		// Renovate branches are merged exclusively by the Renovate flow under
		// its own approval and rollout rules, never by epic closeout.
		return nil, nil
	}
	return nil, forge.MergePR(ctx, r.e.Repo, pr.Number, pr.HeadSHA, supervisorforge.MergeSquash)
}

func isRenovateBranch(headRef string) bool {
	return strings.HasPrefix(strings.ToLower(strings.TrimSpace(headRef)), "renovate/")
}

// planAuthorizes reports whether the approved release plan authorizes
// merging pr at its head, whose checks the caller found green.
func (r *closeoutRun) planAuthorizes(pr *supervisorforge.PRSummary) bool {
	_, ok, _ := releasetrain.CheckPlanAuthorization(r.e.ReleasePlan, releasetrain.PlanPR{
		Number: pr.Number, HeadRef: pr.HeadRef, Labels: pr.Labels, HeadSHA: pr.HeadSHA, ChecksState: "SUCCESS",
		Class: releasetrain.ClassifyPR(releasetrain.PRInput{Title: pr.Title, HeadRef: pr.HeadRef, Labels: pr.Labels}),
	})
	return ok
}

// prConflicting reports whether GitHub says the PR cannot merge cleanly into
// its base. It is the only state that triggers a branch sync: a branch that is
// merely BEHIND its base is merge-ready and is never proactively updated.
func prConflicting(pr *supervisorforge.PRSummary) bool {
	return strings.EqualFold(strings.TrimSpace(pr.Mergeable), "CONFLICTING") ||
		strings.EqualFold(strings.TrimSpace(pr.MergeStateStatus), "DIRTY")
}

// prReadyBranchState reports whether the PR's branch state allows a direct
// squash-merge: not a draft, MERGEABLE, and CLEAN or BEHIND. BLOCKED, UNSTABLE,
// UNKNOWN, DIRTY and CONFLICTING stay fail-closed.
func prReadyBranchState(pr *supervisorforge.PRSummary) bool {
	if pr.Draft || !strings.EqualFold(strings.TrimSpace(pr.Mergeable), "MERGEABLE") {
		return false
	}
	switch strings.ToUpper(strings.TrimSpace(pr.MergeStateStatus)) {
	case "CLEAN", "BEHIND":
		return true
	}
	return false
}

// syncBranch runs one capped round merging the base into the PR's branch and
// fast-forward pushing the result; nothing is ever rebased or force-pushed.
func (r *closeoutRun) syncBranch(ctx context.Context, pr *supervisorforge.PRSummary) ([]WakeException, error) {
	max := r.env.Config.Closeout.MaxRebaseRounds
	rounds := r.env.Counters.Get(r.key("merge-sync", pr.HeadRef))
	target := strconv.Itoa(pr.Number)
	facts := map[string]any{"pr": pr.Number, "rounds": rounds, "max_rebase_rounds": max}
	dedup := strings.Join([]string{CloseoutFlowName, WakeMergeConflict, r.e.Repo, target}, "|")
	if rounds >= max {
		return r.wake(WakeMergeConflict, WakeEscalate, target,
			fmt.Sprintf("PR #%d still needs %s merged in after %d rounds", pr.Number, r.e.base(), rounds), dedup, facts), nil
	}
	tree, err := r.f.Git.OpenTree(ctx, r.e.Repo, "origin/"+pr.HeadRef)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tree.Close() }()
	res, err := tree.Merge(ctx, r.e.base())
	if err != nil {
		return nil, err
	}
	if res.Conflict {
		if r.e.planRole(pr) != releasetrain.PlanRoleNone && r.e.ReleasePlan.ApprovalValid() {
			// The release run files and drains a conflict fix bead for a
			// planned PR (hubsupervisor's branch syncer); no wake here.
			return nil, nil
		}
		facts["files"] = res.Files
		return r.wake(WakeMergeConflict, WakeActionable, target,
			fmt.Sprintf("merging %s into PR #%d conflicts", r.e.base(), pr.Number), dedup, facts), nil
	}
	if err := tree.Push(ctx, pr.HeadRef); err != nil {
		return nil, err
	}
	_, err = r.env.Counters.Add(r.key("merge-sync", pr.HeadRef), 1)
	return nil, err
}

// ciRed emits ci-red once per red head SHA; the round counts fix rounds and
// escalates past max_fix_rounds.
func (r *closeoutRun) ciRed(pr *supervisorforge.PRSummary) ([]WakeException, error) {
	max := r.env.Config.Closeout.MaxFixRounds
	seen := r.key("ci-red", pr.HeadSHA)
	round := r.env.Counters.Get(r.key("fix-rounds"))
	if r.env.Counters.Get(seen) == 0 {
		var err error
		if round, err = r.env.Counters.Add(r.key("fix-rounds"), 1); err != nil {
			return nil, err
		}
		if _, err = r.env.Counters.Add(seen, 1); err != nil {
			return nil, err
		}
	}
	sev := WakeActionable
	if round > max {
		sev = WakeEscalate
	}
	target := strconv.Itoa(pr.Number)
	return r.wake(WakeCIRed, sev, target,
		fmt.Sprintf("CI is red on PR #%d at %s (fix round %d of %d)", pr.Number, shortSHA(pr.HeadSHA), round, max),
		strings.Join([]string{CloseoutFlowName, WakeCIRed, r.e.Repo, target, pr.HeadSHA}, "|"),
		map[string]any{"pr": pr.Number, "head_sha": pr.HeadSHA, "fix_round": round, "max_fix_rounds": max}), nil
}

func shortSHA(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	return s
}

// release waits for, nudges and merges the Release Please PR the scheduler
// named by number.
func (r *closeoutRun) release(ctx context.Context) ([]WakeException, error) {
	if r.e.ReleaseMode != "release-please" {
		return nil, nil
	}
	if r.e.ReleaseHold && r.e.ReleasePlan == nil {
		return nil, nil
	}
	rp, err := r.findPR(ctx, r.e.ReleasePRNumber, "")
	if err != nil {
		return nil, err
	}
	if ok, _ := releasetrain.CheckHold(r.e.hold(), r.e.ReleasePlan.RunIDFor(r.e.planRole(rp))); !ok {
		return nil, nil
	}
	if rp == nil || !strings.HasPrefix(rp.HeadRef, releasePleaseHeadPrefix) || rp.BaseRef != r.e.baseBranch() {
		// The scheduler's PR is gone (merged or closed) or is not a Release
		// Please PR into the base; the scheduler decides what that means.
		return nil, nil
	}
	pr := strconv.Itoa(rp.Number)
	now := int(r.env.Now.Unix())
	// The CI wait counts from the first sight of this head: a merge to the
	// base moves the head and restarts CI, which is no stuck release.
	seenKey := r.key("rp-seen", pr, rp.HeadSHA)
	if r.env.Counters.Get(seenKey) == 0 {
		if _, err := r.env.Counters.Add(seenKey, now); err != nil {
			return nil, err
		}
	}
	firstSeen := time.Unix(int64(r.env.Counters.Get(seenKey)), 0)

	ci, err := r.f.GH.CIState(ctx, r.e.Repo, rp.HeadSHA)
	if err != nil {
		return nil, err
	}
	switch ci {
	case model.CiSuccess:
		return r.mergeReleasePR(ctx, rp)
	case model.CiFailure:
		return r.releasePRFailed(rp, ci, "CI is red on the Release Please PR"), nil
	}
	waited := r.env.Now.Sub(firstSeen)
	nudgeKey := r.key("rp-nudge", pr)
	if ci == model.CiUnknown && waited >= closeoutNudgeAfter && r.env.Counters.Get(nudgeKey) == 0 {
		// Record first: a failed reopen must not close the PR again.
		if _, err := r.env.Counters.Add(nudgeKey, 1); err != nil {
			return nil, err
		}
		if err := r.env.Forge.ClosePR(ctx, r.e.Repo, rp.Number, "Closing and reopening once to trigger CI (GITHUB_TOKEN pushes start no workflows)."); err != nil {
			return nil, err
		}
		return nil, r.env.Forge.ReopenPR(ctx, r.e.Repo, rp.Number)
	}
	wait := time.Duration(r.env.Config.Closeout.ReleasePleaseWaitMins) * time.Minute
	ceiling := max(releasePleaseHangCeiling, wait)
	if waited > ceiling {
		return r.releasePRFailed(rp, ci, fmt.Sprintf("CI did not finish within %d minutes", int(ceiling/time.Minute))), nil
	}
	if waited > wait {
		why := fmt.Sprintf("CI is still running after %d minutes", r.env.Config.Closeout.ReleasePleaseWaitMins)
		if ci == model.CiUnknown {
			why = fmt.Sprintf("CI has not reported after %d minutes", r.env.Config.Closeout.ReleasePleaseWaitMins)
		}
		return r.releasePRPending(rp, ci, why), nil
	}
	return nil, nil
}

// releasePRPending emits a non-blocking (sev2) release-failed wake when a
// Release Please PR's CI is still in progress past release_please_wait_minutes
// but below releasePleaseHangCeiling. Using a distinct dedup suffix ensures a
// later actual CI failure or hang-ceiling breach on the same head is not
// suppressed and merges into the same PR subject as a sev1 upgrade.
func (r *closeoutRun) releasePRPending(rp *supervisorforge.PRSummary, ci model.CiState, why string) []WakeException {
	target := strconv.Itoa(rp.Number)
	return r.wake(WakeReleaseFailed, WakeEscalate, target,
		fmt.Sprintf("Release Please PR #%d: %s", rp.Number, why),
		strings.Join([]string{CloseoutFlowName, WakeReleaseFailed, r.e.Repo, target, rp.HeadSHA, "pending"}, "|"),
		map[string]any{
			"pr":       rp.Number,
			"head_sha": rp.HeadSHA,
			"url":      rp.URL,
			"ci_state": string(ci),
			FactAtRisk: []string{AtRiskRelease},
			FactImpact: fmt.Sprintf("Release Please PR #%d is still waiting for CI to finish before it can merge", rp.Number),
		})
}

func (r *closeoutRun) releasePRFailed(rp *supervisorforge.PRSummary, ci model.CiState, why string) []WakeException {
	target := strconv.Itoa(rp.Number)
	return r.wake(WakeReleaseFailed, WakeEscalate, target,
		fmt.Sprintf("Release Please PR #%d: %s", rp.Number, why),
		strings.Join([]string{CloseoutFlowName, WakeReleaseFailed, r.e.Repo, target, rp.HeadSHA}, "|"),
		blockingRelease(map[string]any{"pr": rp.Number, "head_sha": rp.HeadSHA, "url": rp.URL, "ci_state": string(ci)},
			fmt.Sprintf("Release Please PR #%d cannot merge: the release is stuck and nothing behind it ships", rp.Number)))
}

// blockingRelease stamps facts with a stuck release that blocks everything
// behind it (release at risk, blocking: a sev1) and the impact sentence.
func blockingRelease(facts map[string]any, impact string) map[string]any {
	facts[FactAtRisk] = []string{AtRiskRelease}
	facts[FactBlocking] = true
	facts[FactImpact] = impact
	return facts
}

func (r *closeoutRun) mergeReleasePR(ctx context.Context, rp *supervisorforge.PRSummary) ([]WakeException, error) {
	major := releasetrain.ClassifyPR(releasetrain.PRInput{Title: rp.Title, HeadRef: rp.HeadRef, Labels: rp.Labels}) == releasetrain.ClassReleaseMajor
	// The run's own minor or patch Release Please PR merges on the approved
	// plan's authority, without a merge card, and only while the plan
	// authorizes it; a major release always asks.
	planned := !major && r.e.planRole(rp) == releasetrain.PlanRoleRelease
	if planned && !r.planAuthorizes(rp) {
		return nil, nil
	}
	if (r.e.ReleasePRMerge != "auto" && !planned) || major {
		target := strconv.Itoa(rp.Number)
		return r.wake(WakeReleasePRApproval, WakeApproval, target,
			fmt.Sprintf("Merge Release Please PR #%d (%s)?", rp.Number, Scrub(rp.URL, 200)),
			strings.Join([]string{CloseoutFlowName, WakeReleasePRApproval, r.e.Repo, target, rp.HeadSHA}, "|"),
			map[string]any{"pr": rp.Number, "head_sha": rp.HeadSHA, "url": rp.URL, "major_release": major}), nil
	}
	if !prReadyBranchState(rp) {
		return nil, nil
	}
	if r.e.mergeBlockedByOwner(rp) {
		return nil, nil
	}
	return nil, r.env.Forge.MergePR(ctx, r.e.Repo, rp.Number, rp.HeadSHA, supervisorforge.MergeSquash)
}

// archiveBranch is the branch a research epic's archive PR is opened from.
func archiveBranch(change string) string { return "openspec-archive/" + change }

// research closes a finished research epic, archiving its OpenSpec change
// through a PR first when it is still active on the base.
func (r *closeoutRun) research(ctx context.Context) ([]WakeException, error) {
	if !r.env.Config.Closeout.AutoCloseResearchEpics {
		return r.wake(WakeResearchEpicOpen, WakeEscalate, r.e.Epic,
			"research epic "+r.e.Epic+" is finished; auto_close_research_epics is off", "", nil), nil
	}
	active := false
	if r.e.Change != "" {
		var err error
		if active, err = r.f.Git.ChangeActive(ctx, r.e.Repo, r.e.base(), r.e.Change); err != nil {
			return nil, err
		}
	}
	if !active {
		return nil, r.f.Source.CloseEpic(ctx, r.e.Repo, r.e.Epic, closeoutCloseReason)
	}
	branch := archiveBranch(r.e.Change)
	pr, err := r.findPR(ctx, 0, branch)
	if err != nil {
		return nil, err
	}
	if pr != nil {
		r.e.PRNumber = pr.Number
		if r.e.TerminalGate == "" {
			r.e.TerminalGate = gateMergedPR
		}
		return r.drivePR(ctx, pr)
	}
	tree, err := r.f.Git.OpenTree(ctx, r.e.Repo, r.e.base())
	if err != nil {
		return nil, err
	}
	defer func() { _ = tree.Close() }()
	if err := tree.Archive(ctx, r.e.Change, r.e.Epic); err != nil {
		return r.archiveFailure(err)
	}
	_, err = tree.PublishArchive(ctx, branch, r.e.baseBranch(), "docs(openspec): archive "+r.e.Change)
	return nil, err
}

// ccTitle matches a Conventional Commit title: type, optional scope, optional
// bang, and a non-empty subject.
var ccTitle = regexp.MustCompile(`^((?i:feat|fix|hotfix|perf|refactor|docs|ci|chore|test|build|style|revert))(\([^)]*\))?(!)?:\s*(\S.*)$`)

// NormalizePRTitle returns title as an accurate Conventional Commit title. A
// title that is not one gets a type derived from files: docs for
// documentation-only changes, chore for tooling-only changes, else feat. A
// valid feat or fix title over docs- or tooling-only changes is retyped, so
// such work never claims a release-worthy type. A correct title is returned
// unchanged.
func NormalizePRTitle(title string, files []string) string {
	title = strings.TrimSpace(title)
	derived := "feat"
	switch {
	case len(files) == 0:
	case allFiles(files, isDocPath):
		derived = "docs"
	case allFiles(files, func(p string) bool { return isDocPath(p) || isChorePath(p) }):
		derived = "chore"
	}
	m := ccTitle.FindStringSubmatch(title)
	if m == nil {
		if title == "" {
			title = "update"
		}
		return derived + ": " + title
	}
	if (strings.EqualFold(m[1], "feat") || strings.EqualFold(m[1], "fix")) && derived != "feat" {
		return derived + m[2] + m[3] + ": " + m[4]
	}
	return title
}

func allFiles(files []string, pred func(string) bool) bool {
	for _, f := range files {
		if !pred(f) {
			return false
		}
	}
	return true
}

func isDocPath(p string) bool {
	return strings.HasPrefix(p, "docs/") || strings.HasPrefix(p, "openspec/") ||
		strings.HasSuffix(p, ".md")
}

func isChorePath(p string) bool {
	for _, pre := range []string{".github/", ".lotan/", ".agents/"} {
		if strings.HasPrefix(p, pre) {
			return true
		}
	}
	switch p {
	case "mise.toml", "go.mod", "go.sum", ".gitignore":
		return true
	}
	return false
}
