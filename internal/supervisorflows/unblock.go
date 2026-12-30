package supervisorflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/selection"
)

// UnblockFlowName is the registry name of the mechanical unblocking flow.
const UnblockFlowName = "unblock"

// The wake kinds the unblock flow emits; everything else it decides itself.
const (
	// WakeNonTransientExhaustion: an exhausted run is not auto-clearable, or
	// has used its auto-clear budget.
	WakeNonTransientExhaustion = "non-transient-exhaustion"
	// WakeBranchResetExhausted: a wedged branch has used its reset budget.
	WakeBranchResetExhausted = "branch-reset-exhausted"
	// WakeUnblockRelayUnsupported: a target loop predates a relay action.
	WakeUnblockRelayUnsupported = "unblock-relay-unsupported"
	// WakeEpicWedged: an active epic drain has zero workable and zero
	// in_progress beads with no actively progressing closeout.
	WakeEpicWedged = "epic-wedged"
	// WakeParkResolved: a parked bead's recorded prerequisites (blocks deps,
	// referenced pull requests) have all resolved, so the supervisor can
	// unpark it with `lotan supervisor bead unblock`.
	WakeParkResolved = "park-resolved"
	// WakeParkedNeedsHuman: a parked run or bead has no open mechanical
	// prerequisite (no open blocker, no open or unknown pull request, and not
	// resolved from a prior prerequisite), so it awaits an owner decision.
	WakeParkedNeedsHuman = "parked-needs-human"
	// WakeBlockerHeld: auto_admit_blockers holds an open upstream blocker back
	// instead of draining it, because it carries a consent label (no-auto),
	// its labels could not be read, or a person removed its drain entry
	// after the flow saw it in the drain. Only a person can drain it.
	WakeBlockerHeld = "blocker-held"
)

// The reasons of a WakeBlockerHeld wake (its "held" fact).
const (
	// BlockerHeldConsent: the blocker carries a consent label
	// (selection.ConsentLabels); draining it would give that consent.
	BlockerHeldConsent = "consent-label"
	// BlockerHeldLabelsUnknown: the source could not read the blocker's
	// labels, so the flow cannot rule a consent label out.
	BlockerHeldLabelsUnknown = "labels-unknown"
	// BlockerHeldRemoved: the flow admitted the blocker for a blocked bead,
	// or saw it in the drain, before and it is no longer in the drain, so a
	// person removed it.
	BlockerHeldRemoved = "removed-from-drain"
)

// The states of an UnblockPRRef.
const (
	// PRRefOpen: the pull request is on the forge's open list.
	PRRefOpen = "open"
	// PRRefGone: the pull request is absent from a complete open list, so it
	// merged or closed.
	PRRefGone = "merged-or-closed"
)

// unblockReasonBytes is the audit-text bound of a relay action.
const unblockReasonBytes = 256

// Labels that keep a blocker out of automatic admission.
var unblockHeldLabels = []string{"needs-spec", "needs-human"}

// UnblockExhaustion is one exhausted run on a loop.
type UnblockExhaustion struct {
	RunID string
	Bead  string
	// Reason is the exhaustion reason; untrusted text.
	Reason string
	// PRMerged reports that the run's PR already merged, which makes the
	// exhaustion clearable whatever its reason.
	PRMerged bool
}

// UnblockBlocked is one drained bead held back by an upstream blocker.
type UnblockBlocked struct {
	Bead    string
	Blocker string
	// BlockerOpen is false once the blocker is closed.
	BlockerOpen bool
	// BlockerAdmitted reports that the blocker is already in the drain.
	BlockerAdmitted bool
	// BlockerLabels are the blocker's labels.
	BlockerLabels []string
	// BlockerLabelsKnown reports that BlockerLabels were read. A blocker
	// whose labels are unknown may carry a consent label, so it is never
	// auto-admitted.
	BlockerLabelsKnown bool
	// BlockerNeverUnattended reports that the blocker touches a
	// never_unattended path.
	BlockerNeverUnattended bool
}

// UnblockPane is one pane of a running run.
type UnblockPane struct {
	RunID  string
	PaneID string
	// Screen is the pane's current screen text; the flow keeps only its
	// SHA-256 digest. A remote source that cannot ship the screen sets
	// ScreenSHA256 instead.
	Screen string
	// ScreenSHA256 is the hex SHA-256 digest of the screen, already computed
	// by the source. It is used as is (never hashed again) and wins over
	// Screen. A pane with neither has no known screen and is not tracked.
	ScreenSHA256 string
	// PendingQuestion reports an unanswered human question (lotan ask), which
	// makes a quiet pane legitimate.
	PendingQuestion bool
}

// UnblockWedgedEpic is an active epic drain that can make no further progress
// without human or supervisor intervention.
type UnblockWedgedEpic struct {
	Epic       string
	Reason     string
	Blocked    []string
	NeedsHuman []string
}

// UnblockPRRef is one pull request a parked bead's reason or notes name.
type UnblockPRRef struct {
	Number int
	// State is PRRefOpen, PRRefGone or "" when unknown.
	State string
}

// UnblockParked is one parked run or bead: status blocked, or held by
// needs-human / claim-replication-halted. Such a bead does not re-dispatch by
// itself once its prerequisites land.
type UnblockParked struct {
	RunID string
	Bead  string
	// Reason is the park reason; untrusted text.
	Reason string
	Labels []string
	// OpenBlockers and ClosedBlockers are the bead's blocks dependencies,
	// split by whether they are still unsatisfied.
	OpenBlockers   []string
	ClosedBlockers []string
	// PRs are the pull requests the reason or notes name.
	PRs []UnblockPRRef
}

// UnblockClient is what one lotan loop reports this tick. ClientID names the
// loop for the relay (a local relay ignores it).
type UnblockClient struct {
	ClientID string
	Repo     string
	// Exhausted, Blocked and Panes are the candidates for the three relay
	// actions.
	Exhausted []UnblockExhaustion
	Blocked   []UnblockBlocked
	Panes     []UnblockPane
	// WedgedBranches are branches that need one clean reset.
	WedgedBranches []string
	// WedgedEpics are active epic drains stalled with zero workable and zero
	// in_progress work.
	WedgedEpics []UnblockWedgedEpic
	// Parked are parked runs or beads whose prerequisites may have resolved.
	Parked []UnblockParked
}

// UnblockListError is returned by UnblockSource.Clients, alongside the
// clients it did read, when some repositories could not be read ("" when the
// set of repositories itself could not be listed): the flow acts on what it
// got and closes no level escalation of the unread repositories.
type UnblockListError struct {
	Repos []string
	Err   error
}

func (e *UnblockListError) Error() string { return "listing unblock clients: " + e.Err.Error() }

func (e *UnblockListError) Unwrap() error { return e.Err }

// UnblockSource lists the loops' state and performs the one action the relay
// does not carry.
type UnblockSource interface {
	// Clients reports every loop's exhausted runs, blocked beads, panes and
	// wedged branches. A *UnblockListError names the repositories it could
	// not read.
	Clients(ctx context.Context) ([]UnblockClient, error)
	// ResetBranch performs one clean reset of branch on the loop.
	ResetBranch(ctx context.Context, c UnblockClient, branch, reason string) error
}

// UnblockFlow is Flow #3: mechanical unblocking. Its Env.Relay and
// Env.Counters and its Source must be set; a missing one fails the tick.
type UnblockFlow struct {
	Source UnblockSource

	mu sync.Mutex
	// panes holds, per pane, when its screen digest was first seen. It is
	// in-memory: a restart restarts the stall clock, which only delays a
	// reap.
	panes map[string]paneWatch
}

type paneWatch struct {
	digest string
	since  time.Time
}

var _ Flow = (*UnblockFlow)(nil)

// Name implements Flow.
func (*UnblockFlow) Name() string { return UnblockFlowName }

// Enabled implements Flow.
func (*UnblockFlow) Enabled(cfg config.Supervisor) bool { return cfg.Unblock.Enabled }

// Interval implements Flow.
func (*UnblockFlow) Interval(cfg config.Supervisor) time.Duration {
	return time.Duration(cfg.Unblock.PollIntervalSeconds) * time.Second
}

// LevelKinds implements LevelFlow.
func (*UnblockFlow) LevelKinds() []string {
	return []string{WakeNonTransientExhaustion, WakeBranchResetExhausted, WakeUnblockRelayUnsupported, WakeEpicWedged, WakeParkResolved, WakeParkedNeedsHuman, WakeBlockerHeld}
}

// Tick implements Flow. A failing action does not stop the others; its error
// is logged and returned only when the tick produced no exception.
func (f *UnblockFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	if f.Source == nil || env.Relay == nil || env.Counters == nil {
		return nil, errors.New("unblock: source, relay and counters are required")
	}
	clients, err := f.Source.Clients(ctx)
	var partial *UnblockListError
	if err != nil && !errors.As(err, &partial) {
		return nil, fmt.Errorf("unblock: listing clients: %w", err)
	}
	if partial != nil {
		for _, repo := range partial.Repos {
			env.unobserved(repo)
		}
		if env.Logf != nil {
			env.Logf("unblock: %v", partial)
		}
	}
	u := &unblockRun{f: f, env: env, cfg: env.Config.Unblock, seen: map[string]bool{}}
	for _, c := range clients {
		u.clearExhausted(ctx, c)
		u.admitBlockers(ctx, c)
		u.reapPanes(ctx, c)
		u.resetBranches(ctx, c)
		u.surfaceWedgedEpics(c)
		u.surfaceParked(c)
	}
	f.prune(u.seen)
	if len(u.excs) == 0 && len(u.errs) > 0 {
		return nil, errors.Join(u.errs...)
	}
	return u.excs, nil
}

// prune forgets panes that no longer exist.
func (f *UnblockFlow) prune(seen map[string]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for k := range f.panes {
		if !seen[k] {
			delete(f.panes, k)
		}
	}
}

// unblockRun is one tick's working state.
type unblockRun struct {
	f    *UnblockFlow
	env  Env
	cfg  config.SupervisorUnblock
	excs []WakeException
	errs []error
	seen map[string]bool
}

func (u *unblockRun) fail(c UnblockClient, what string, err error) {
	err = fmt.Errorf("client %s: %s: %w", c.ClientID, what, err)
	u.errs = append(u.errs, err)
	if u.env.Logf != nil {
		u.env.Logf("unblock: %v", err)
	}
}

func (u *unblockRun) wake(c UnblockClient, kind string, sev WakeSeverity, target, summary string, facts map[string]any) {
	if facts == nil {
		facts = map[string]any{}
	}
	facts["client"] = c.ClientID
	u.excs = append(u.excs, WakeException{
		Kind: kind, Severity: sev, Repo: c.Repo, Target: target, Summary: summary, Facts: facts,
		DedupKey: strings.Join([]string{UnblockFlowName, kind, c.ClientID, target}, "|"),
	})
}

// relayErr handles an error from a relay action: an unsupported loop wakes
// the LLM once, anything else is a failure of this action.
func (u *unblockRun) relayErr(c UnblockClient, action, target string, err error) {
	if errors.Is(err, ErrRelayUnsupported) {
		u.wake(c, WakeUnblockRelayUnsupported, WakeEscalate, c.ClientID+":"+action,
			"loop "+c.ClientID+" does not support relay action "+action+"; update it",
			map[string]any{"action": action, "target": target})
		return
	}
	u.fail(c, action+" "+target, err)
}

func reason(format string, args ...any) string {
	return Scrub(fmt.Sprintf(format, args...), unblockReasonBytes)
}

func (u *unblockRun) transient(x UnblockExhaustion) bool {
	if x.PRMerged {
		return true
	}
	low := strings.ToLower(x.Reason)
	for _, p := range u.cfg.TransientPatterns {
		if p != "" && strings.Contains(low, strings.ToLower(p)) {
			return true
		}
	}
	return false
}

// clearExhausted auto-clears transient exhaustions within the per-run budget
// and wakes the LLM for the rest.
func (u *unblockRun) clearExhausted(ctx context.Context, c UnblockClient) {
	for _, x := range c.Exhausted {
		key := strings.Join([]string{"clear", c.Repo, x.RunID}, ":")
		used := u.env.Counters.Get(key)
		var why string
		switch {
		case !u.transient(x):
			why = "not a transient exhaustion"
		case used >= u.cfg.MaxAutoClearsPerRun:
			why = fmt.Sprintf("auto-clear budget of %d spent", u.cfg.MaxAutoClearsPerRun)
		}
		if why != "" {
			u.wake(c, WakeNonTransientExhaustion, WakeEscalate, x.RunID,
				fmt.Sprintf("run %s is exhausted (%s): %s", x.RunID, why, Scrub(x.Reason, 192)),
				map[string]any{"bead": x.Bead, "reason": Scrub(x.Reason, 256), "auto_clears": used})
			continue
		}
		err := u.env.Relay.ClearExhausted(ctx, c.ClientID, x.RunID,
			reason("supervisor auto-clear %d/%d: %s", used+1, u.cfg.MaxAutoClearsPerRun, Scrub(x.Reason, 128)))
		switch {
		case err == nil:
			if _, err := u.env.Counters.Add(key, 1); err != nil {
				u.fail(c, "counting clear "+x.RunID, err)
			}
		case errors.Is(err, ErrRelayNotFound):
			// The run is gone; nothing to clear.
		case errors.Is(err, ErrRelayRefused):
			u.wake(c, WakeNonTransientExhaustion, WakeEscalate, x.RunID,
				"loop refused to clear exhausted run "+x.RunID,
				map[string]any{"bead": x.Bead, "refused": true, "auto_clears": used})
		default:
			u.relayErr(c, "clear-exhausted", x.RunID, err)
		}
	}
}

// admitBlockers drains an eligible open upstream blocker once per tick.
//
// Draining a bead counts as consent to work it, which an automatic flow must
// never give: a blocker carrying a consent label (no-auto), one whose labels
// the source could not read, and one a person removed from the drain after
// the flow saw it there are held instead, and reported with one level
// WakeBlockerHeld per blocker; a consent label wins over the needs-human,
// needs-spec and never_unattended labels the flow otherwise skips silently.
// The flow remembers each drain entry it adds or sees in Counters, keyed by
// the blocked bead, so a removed entry is not added again for the same
// blocked bead.
func (u *unblockRun) admitBlockers(ctx context.Context, c UnblockClient) {
	if !u.cfg.AutoAdmitBlockers {
		return
	}
	var order []string
	byBlocker := map[string][]UnblockBlocked{}
	for _, b := range c.Blocked {
		if b.Blocker == "" || !b.BlockerOpen {
			continue
		}
		if _, ok := byBlocker[b.Blocker]; !ok {
			order = append(order, b.Blocker)
		}
		byBlocker[b.Blocker] = append(byBlocker[b.Blocker], b)
	}
	for _, blocker := range order {
		group := byBlocker[blocker]
		first := group[0]
		beadIDs := make([]string, 0, len(group))
		for _, b := range group {
			if !slices.Contains(beadIDs, b.Bead) {
				beadIDs = append(beadIDs, b.Bead)
			}
		}
		if slices.ContainsFunc(group, func(b UnblockBlocked) bool { return b.BlockerAdmitted }) {
			// Remember every drain entry the flow sees, whoever added it, so
			// one a person later removes is not added again.
			for _, bead := range beadIDs {
				key := admitKey(c, bead, blocker)
				if u.env.Counters.Get(key) > 0 {
					continue
				}
				if _, err := u.env.Counters.Add(key, 1); err != nil {
					u.fail(c, "recording admission of "+blocker, err)
				}
			}
			continue
		}
		consent := slices.ContainsFunc(group, func(b UnblockBlocked) bool { return carriesConsentLabel(b.BlockerLabels) })
		if !consent && slices.ContainsFunc(group, func(b UnblockBlocked) bool {
			return b.BlockerNeverUnattended || carriesHeldLabel(b.BlockerLabels)
		}) {
			continue
		}
		var held string
		switch {
		case consent:
			held = BlockerHeldConsent
		case !slices.ContainsFunc(group, func(b UnblockBlocked) bool { return b.BlockerLabelsKnown }):
			held = BlockerHeldLabelsUnknown
		case slices.ContainsFunc(beadIDs, func(bead string) bool { return u.env.Counters.Get(admitKey(c, bead, blocker)) > 0 }):
			held = BlockerHeldRemoved
		}
		if held != "" {
			u.wakeHeld(c, blocker, held, first.BlockerLabels, beadIDs)
			continue
		}
		err := u.env.Relay.DrainAdd(ctx, c.ClientID, blocker, reason("supervisor admits blocker of %s", first.Bead))
		switch {
		case err == nil:
			for _, bead := range beadIDs {
				if _, err := u.env.Counters.Add(admitKey(c, bead, blocker), 1); err != nil {
					u.fail(c, "recording admission of "+blocker, err)
				}
			}
		case errors.Is(err, ErrRelayNotFound), errors.Is(err, ErrRelayRefused):
		default:
			u.relayErr(c, "drain-add", blocker, err)
		}
	}
}

// admitKey is the Counters key that records the flow admitted blocker for
// the blocked bead, or saw it in the drain while it held that bead back.
func admitKey(c UnblockClient, bead, blocker string) string {
	return strings.Join([]string{"admit", c.Repo, bead, blocker}, ":")
}

func (u *unblockRun) wakeHeld(c UnblockClient, blocker, held string, labels, beadIDs []string) {
	var why string
	switch held {
	case BlockerHeldConsent:
		why = "it carries a consent label"
	case BlockerHeldLabelsUnknown:
		why = "its labels could not be read"
	default:
		why = "a person removed it from the drain"
	}
	u.wake(c, WakeBlockerHeld, WakeEscalate, blocker,
		fmt.Sprintf("blocker %s of %s is held out of the drain (%s); only a person can drain it", blocker, beadIDs[0], why),
		map[string]any{"blocker": blocker, "beads": slices.Clone(beadIDs), "held": held, "labels": slices.Clone(labels)})
}

// carriesHeldLabel reports whether any label carries an unblockHeldLabels
// label, matched as selection.LabelTokens like the scheduler's gates and the
// hub's drain admission (so `Needs-Human` or `state:needs-human` hold too),
// or a control character, which the drain admission refuses as well.
func carriesHeldLabel(labels []string) bool {
	if len(selection.ControlBearingLabels(labels)) > 0 {
		return true
	}
	for _, l := range labels {
		for tok := range selection.LabelTokens(l) {
			if slices.Contains(unblockHeldLabels, tok) {
				return true
			}
		}
	}
	return false
}

// carriesConsentLabel reports whether any label carries a consent label
// (selection.ConsentLabels), matched as selection.LabelTokens like the
// scheduler's gates.
func carriesConsentLabel(labels []string) bool {
	for _, l := range labels {
		for tok := range selection.LabelTokens(l) {
			if _, ok := selection.ConsentLabels[tok]; ok {
				return true
			}
		}
	}
	return false
}

// reapPanes kills panes whose screen has not changed for stall_minutes.
func (u *unblockRun) reapPanes(ctx context.Context, c UnblockClient) {
	stall := time.Duration(u.cfg.StallMinutes) * time.Minute
	for _, p := range c.Panes {
		key := strings.Join([]string{c.ClientID, p.RunID, p.PaneID}, "\x00")
		digest := p.ScreenSHA256
		if digest == "" {
			if p.Screen == "" {
				// No screen is known; an unknown screen is not a stalled one.
				continue
			}
			sum := sha256.Sum256([]byte(p.Screen))
			digest = hex.EncodeToString(sum[:])
		}
		u.seen[key] = true

		u.f.mu.Lock()
		if u.f.panes == nil {
			u.f.panes = map[string]paneWatch{}
		}
		w, ok := u.f.panes[key]
		if !ok || w.digest != digest || p.PendingQuestion {
			w = paneWatch{digest: digest, since: u.env.Now}
			u.f.panes[key] = w
		}
		u.f.mu.Unlock()

		if p.PendingQuestion || u.env.Now.Sub(w.since) < stall {
			continue
		}
		err := u.env.Relay.KillPane(ctx, c.ClientID, p.RunID, p.PaneID,
			reason("supervisor reaps pane unchanged for %s", u.env.Now.Sub(w.since).Round(time.Minute)))
		switch {
		case err == nil:
			u.f.mu.Lock()
			delete(u.f.panes, key)
			u.f.mu.Unlock()
		case errors.Is(err, ErrRelayNotFound), errors.Is(err, ErrRelayRefused):
		default:
			u.relayErr(c, "kill-pane", p.PaneID, err)
		}
	}
}

// resetBranches resets each wedged branch within its budget and wakes the LLM
// for a branch that has used it. The budget is spent before the reset so a
// reset that dies midway cannot be retried without bound.
func (u *unblockRun) resetBranches(ctx context.Context, c UnblockClient) {
	for _, br := range c.WedgedBranches {
		key := strings.Join([]string{"branch", c.Repo, br}, ":")
		used := u.env.Counters.Get(key)
		if used >= u.cfg.MaxBranchResets {
			u.wake(c, WakeBranchResetExhausted, WakeEscalate, br,
				fmt.Sprintf("branch %s is wedged again after %d reset(s)", br, used),
				map[string]any{"branch": br, "resets": used})
			continue
		}
		if _, err := u.env.Counters.Add(key, 1); err != nil {
			u.fail(c, "counting reset "+br, err)
			continue
		}
		if err := u.f.Source.ResetBranch(ctx, c, br, reason("supervisor branch reset %d/%d", used+1, u.cfg.MaxBranchResets)); err != nil {
			u.fail(c, "resetting "+br, err)
		}
	}
}

// surfaceWedgedEpics emits one escalate wake per wedged epic drain reported by
// the loop.
func (u *unblockRun) surfaceWedgedEpics(c UnblockClient) {
	seen := map[string]bool{}
	for _, w := range c.WedgedEpics {
		if w.Epic == "" || seen[w.Epic] {
			continue
		}
		seen[w.Epic] = true
		why := Scrub(w.Reason, 256)
		summary := fmt.Sprintf("epic drain %s is wedged", w.Epic)
		if why != "" {
			summary = fmt.Sprintf("epic drain %s is wedged: %s", w.Epic, why)
		}
		u.wake(c, WakeEpicWedged, WakeEscalate, w.Epic, summary, map[string]any{
			"epic":        w.Epic,
			"reason":      why,
			"blocked":     slices.Clone(w.Blocked),
			"needs_human": slices.Clone(w.NeedsHuman),
		})
	}
}

// parkResolved reports whether every recorded prerequisite of p has
// resolved: no open blocker, at least one closed blocker or gone pull
// request, and no pull request still open or of unknown state.
func parkResolved(p UnblockParked) bool {
	if len(p.OpenBlockers) > 0 {
		return false
	}
	signal := len(p.ClosedBlockers) > 0
	for _, pr := range p.PRs {
		if pr.State != PRRefGone {
			return false
		}
		signal = true
	}
	return signal
}

// ParkAwaitsOwner reports whether a parked bead awaits an owner decision:
// it has a bead id, its prerequisites have not resolved (not a
// WakeParkResolved case), it has no open blockers, and it has no open or
// unknown-state pull requests.
func ParkAwaitsOwner(p UnblockParked) bool {
	if p.Bead == "" || parkResolved(p) || len(p.OpenBlockers) > 0 {
		return false
	}
	for _, pr := range p.PRs {
		if pr.State != PRRefGone {
			return false
		}
	}
	return true
}

// ParkedNeedsHumanWake builds the WakeParkedNeedsHuman escalate wake for a
// parked bead awaiting an owner decision. It is the shared builder for
// UnblockFlow and any immediate park fast path so their dedup keys match.
func ParkedNeedsHumanWake(clientID, repo string, p UnblockParked) WakeException {
	why := Scrub(redact.Secrets(p.Reason), 256)
	summary := fmt.Sprintf("parked bead %s needs human decision", p.Bead)
	if why != "" {
		summary = fmt.Sprintf("parked bead %s needs human decision: %s", p.Bead, why)
	}
	return WakeException{
		Flow:     UnblockFlowName,
		Kind:     WakeParkedNeedsHuman,
		Severity: WakeEscalate,
		Repo:     repo,
		Target:   p.Bead,
		Summary:  summary,
		Facts: map[string]any{
			"client": clientID,
			"bead":   p.Bead,
			"run":    p.RunID,
			"reason": why,
			"labels": slices.Clone(p.Labels),
		},
		DedupKey: strings.Join([]string{UnblockFlowName, WakeParkedNeedsHuman, clientID, p.Bead}, "|"),
	}
}

// surfaceParked emits one actionable WakeParkResolved wake per parked bead
// whose recorded prerequisites have all resolved, or one escalate
// WakeParkedNeedsHuman wake when the park awaits the owner. The flow never
// unparks a bead itself.
func (u *unblockRun) surfaceParked(c UnblockClient) {
	seen := map[string]bool{}
	for _, p := range c.Parked {
		if p.Bead == "" || seen[p.Bead] {
			continue
		}
		switch {
		case parkResolved(p):
			seen[p.Bead] = true
			prs := make([]map[string]any, 0, len(p.PRs))
			for _, pr := range p.PRs {
				prs = append(prs, map[string]any{"number": pr.Number, "state": pr.State})
			}
			u.wake(c, WakeParkResolved, WakeActionable, p.Bead,
				fmt.Sprintf("parked bead %s has no open prerequisite left; unpark it with `lotan supervisor bead unblock`", p.Bead),
				map[string]any{
					"bead":            p.Bead,
					"run":             p.RunID,
					"reason":          Scrub(p.Reason, 256),
					"closed_blockers": slices.Clone(p.ClosedBlockers),
					"prs":             prs,
					"labels":          slices.Clone(p.Labels),
				})
		case ParkAwaitsOwner(p):
			seen[p.Bead] = true
			u.excs = append(u.excs, ParkedNeedsHumanWake(c.ClientID, c.Repo, p))
		}
	}
}

// Deterministic mechanical worker-question rule identifiers returned by
// MatchMechanicalQuestion.
const (
	// QuestionRuleBranchSyncMerge: policy-covered branch sync / merge
	// confirmation (merge-only sync, never rebase or force-push).
	QuestionRuleBranchSyncMerge = "branch-sync-merge"
	// QuestionRulePRMergeReady: verified-green PR merge confirmation.
	QuestionRulePRMergeReady = "pr-merge-ready"
	// QuestionRuleCIReadinessProbe: already-verified CI/checks/readiness probe.
	QuestionRuleCIReadinessProbe = "ci-readiness-probe"
	// QuestionRuleRetryTransientProbe: bounded retry confirmation for a
	// transient check or rate-limit failure.
	QuestionRuleRetryTransientProbe = "retry-transient-probe"
)

// MechanicalQuestionAnswer is a deterministic supervisor answer for a safe,
// repeating mechanical worker question.
type MechanicalQuestionAnswer struct {
	// Rule identifies which deterministic rule matched.
	Rule string
	// Answer is the concise policy-compliant reply to send to the worker.
	Answer string
}

// humanOnlyEscalationPhrases are normalized space-delimited phrases that force
// fail-closed escalation to a human even when mechanical keywords also appear.
var humanOnlyEscalationPhrases = []string{
	// Live deploys, production rollouts, and infra mutations.
	"deploy", "deployment", "deploying", "redeploy",
	"rollout", "rollback", "roll back",
	"production", "prod", "live cluster", "live host", "live env", "live environment",
	"staging deploy", "canary", "promote to prod",
	"terraform apply", "kubectl apply", "helm upgrade", "helm install",
	"release plan", "cut release", "cut a release", "publish release", "release pr",
	"migrate", "migration",
	// Security, secrets, credentials, auth, and permissions.
	"secret", "secrets", "credential", "credentials", "token", "tokens",
	"api key", "apikey", "password", "passwd", "private key", "ssh key",
	"tls", "certificate", "cert", "vault", "oauth", "oidc",
	"rbac", "iam", "acl", "permission", "permissions", "privilege",
	"auth", "authentication", "authorization",
	"security", "vulnerability", "cve", "waiver", "waive",
	"rotate", "rotation", "firewall", "encrypt", "decrypt", "signing key",
	// Destructive, irreversible, history-rewriting, or external/cost actions.
	"force push", "push f", "force with lease", "reset hard", "hard reset",
	"rewrite history", "filter repo", "bfg",
	"drop table", "drop database", "delete prod", "purge", "destroy", "wipe",
	"billing", "cost", "budget", "purchase", "payment", "external account",
	"override", "admin only",
	// Bypassing gates or proceeding past failing checks.
	"bypass", "skip ci", "skip checks", "skip check", "skip tests", "skip test",
	"skip review", "without ci", "without review", "ignore failing",
	"failing check", "failing checks", "failed check", "failed checks",
	"ci failed", "tests failed", "test failed", "failing test", "failing tests",
	// Ambiguous product, UX, architecture, or scope choices.
	"product", "ux", "ui design", "user facing", "breaking change",
	"public api", "schema change", "proto change", "architecture", "architectural",
	"design choice", "design decision", "trade off", "tradeoff",
	"scope", "spec ambiguity", "ambiguous", "business logic",
	"which approach", "which option", "which design", "which behavior",
	"pricing", "deprecation", "deprecate", "customer", "roadmap",
	"priority", "prioritize", "prefer", "preference", "decide between",
	"option a", "option b",
}

// MatchMechanicalQuestion classifies a pending worker question and returns a
// deterministic answer when it is a safe, repeating mechanical confirmation
// covered by policy. It fails closed: admin-only questions, empty questions,
// and any question (or option) mentioning human-only escalation topics (live
// deploys, security/secrets, destructive or force-push operations, failing
// gates, or ambiguous product/architecture choices) never match, even when
// mechanical keywords also appear.
func MatchMechanicalQuestion(question string, options []string, adminOnly bool) (MechanicalQuestionAnswer, bool) {
	if adminOnly || strings.TrimSpace(question) == "" {
		return MechanicalQuestionAnswer{}, false
	}
	var combined strings.Builder
	combined.WriteString(question)
	for _, opt := range options {
		if strings.TrimSpace(opt) != "" {
			combined.WriteByte(' ')
			combined.WriteString(opt)
		}
	}
	rawCombined := strings.ToLower(combined.String())
	if strings.Contains(rawCombined, "--force") {
		return MechanicalQuestionAnswer{}, false
	}
	normCombined := normalizeQuestionText(combined.String())
	if hasAnyPhrase(normCombined, humanOnlyEscalationPhrases) {
		return MechanicalQuestionAnswer{}, false
	}

	normQ := normalizeQuestionText(question)
	isConfirm := strings.Contains(question, "?") || hasAnyPhrase(normQ, []string{
		"confirm", "should i", "ok to", "okay to", "can i", "may i",
		"proceed", "go ahead", "ready to", "how should", "please confirm",
	})
	if !isConfirm {
		return MechanicalQuestionAnswer{}, false
	}

	// 1. Policy-covered branch sync / merge confirmations (merge-only, never
	// rebase or force-push). Merge conflicts still require judgment.
	if !hasAnyPhrase(normCombined, []string{"conflict", "conflicts", "conflicting"}) &&
		hasAnyPhrase(normQ, []string{
			"branch", "origin main", "origin epic", "base branch",
			"main branch", "pr branch", "worktree", "checkout", "upstream",
		}) &&
		hasAnyPhrase(normQ, []string{
			"behind", "out of date", "diverged", "sync", "merge",
			"fast forward", "ff only", "update branch", "pull latest",
			"pull origin", "catch up", "stale branch", "rebase",
		}) {
		return MechanicalQuestionAnswer{
			Rule:   QuestionRuleBranchSyncMerge,
			Answer: "Sync the branch with a regular merge commit from the base branch (merge-only per policy; never rebase or force-push).",
		}, true
	}

	// 2. Policy-covered PR merge confirmation when CI/checks are already
	// verified green.
	if hasAnyPhrase(normQ, []string{"pr", "pull request"}) &&
		hasAnyPhrase(normQ, []string{"merge", "auto merge", "squash and merge", "land"}) &&
		hasAnyPhrase(normQ, []string{"green", "passed", "passing", "verified", "all pass", "all green", "ready", "approved", "clean"}) {
		return MechanicalQuestionAnswer{
			Rule:   QuestionRulePRMergeReady,
			Answer: "CI and required checks are verified green. Proceed to merge the PR using the repository's configured merge policy (never force-push or bypass branch protection).",
		}, true
	}

	// 3. Already-verified CI / readiness probes asking whether to continue.
	if hasAnyPhrase(normQ, []string{
		"ci", "check", "checks", "test", "tests", "test suite", "build",
		"lint", "readiness", "status check", "status checks", "github actions", "pipeline",
	}) &&
		hasAnyPhrase(normQ, []string{
			"green", "passed", "passing", "succeeded", "verified",
			"all pass", "all green", "clean", "ready", "complete", "completed",
		}) {
		return MechanicalQuestionAnswer{
			Rule:   QuestionRuleCIReadinessProbe,
			Answer: "CI and readiness checks are already verified green. Proceed with the next standard step per the workflow.",
		}, true
	}

	// 4. Bounded retry confirmation for a verified transient check or rate limit.
	if hasAnyPhrase(normQ, []string{
		"transient", "flaky", "flake", "rate limit", "429",
		"timeout", "timed out", "network blip", "temporary",
	}) &&
		hasAnyPhrase(normQ, []string{
			"retry", "re run", "rerun", "recheck", "re check", "poll again",
		}) {
		return MechanicalQuestionAnswer{
			Rule:   QuestionRuleRetryTransientProbe,
			Answer: "Proceed with one bounded retry/re-check for the transient failure; if it fails again, stop and report the root cause.",
		}, true
	}

	return MechanicalQuestionAnswer{}, false
}

// normalizeQuestionText lowercases s and collapses every run of
// non-alphanumeric ASCII characters into a single space, padded with leading
// and trailing spaces so phrase matches respect word boundaries.
func normalizeQuestionText(s string) string {
	var b strings.Builder
	b.Grow(len(s) + 2)
	b.WriteByte(' ')
	prevSpace := true
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			prevSpace = false
		} else if !prevSpace {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	if !prevSpace {
		b.WriteByte(' ')
	}
	return b.String()
}

func hasAnyPhrase(norm string, phrases []string) bool {
	for _, p := range phrases {
		if strings.Contains(norm, " "+p+" ") {
			return true
		}
	}
	return false
}
