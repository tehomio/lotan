package supervisorflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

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

// humanOnlyEscalationPrefixes are lowercase token prefixes that force
// fail-closed escalation to a human regardless of inflection (for example
// deploy/deploys/deployed/deploying/deployment/auto-deploys) even when
// mechanical keywords also appear.
var humanOnlyEscalationPrefixes = []string{
	// Live deploys, rollouts, releases, publishing, and infra mutations.
	"deploy", "redeploy", "rollout", "rollback", "canary", "staging",
	"release", "publish", "ship", "migrat", "terraform", "kubectl", "helm", "prod",
	// Security, secrets, credentials, auth, and permissions.
	"secret", "credential", "token", "apikey", "password", "passwd",
	"vault", "oauth", "oidc", "certif", "rbac", "acl", "permiss", "privileg",
	"authent", "authoriz", "securit", "vulnerab", "waiv", "rotat",
	"firewall", "encrypt", "decrypt",
	// Destructive, irreversible, history-rewriting, or external/cost actions.
	"force", "delet", "drop", "purg", "destroy", "wipe", "wiping",
	"recreat", "truncat", "overwrit", "rewrit", "uninstal",
	"billing", "purchas", "payment", "budget", "pric", "deprecat",
	"customer", "roadmap", "priorit", "prefer", "ambig", "architect", "override",
	// Package registries / external publication targets.
	"npm", "pypi", "cargo", "ghcr", "homebrew",
}

// humanOnlyEscalationTokens are exact normalized tokens that force fail-closed
// escalation without false-matching unrelated words (for example "auth" must
// not match "author", and "commit" must not match "3 commits behind").
var humanOnlyEscalationTokens = []string{
	"auth", "key", "keys", "cert", "certs", "tls", "iam", "cve", "bfg",
	"rm", "tag", "tags", "tagging", "tagged",
	"user", "users", "database", "databases", "db", "schema", "proto",
	"ux", "ui", "cost", "costs", "scope",
	"commit", "committing", "print", "printing", "log", "logs",
	"home", "directory", "directly", "immediately", "package", "packages",
	"bypass", "bypassing", "bypassed",
}

// humanOnlyEscalationPhrases are multi-word normalized phrases that force
// fail-closed escalation to a human even when mechanical keywords also appear.
var humanOnlyEscalationPhrases = []string{
	"roll back", "live cluster", "live host", "live env", "live environment",
	"api key", "api keys", "private key", "ssh key", "signing key",
	"force push", "force pushing", "force pushed", "push f",
	"reset hard", "hard reset", "filter repo", "external account", "admin only",
	"skip ci", "skip checks", "skip check", "skip tests", "skip test",
	"skip review", "without ci", "without review", "ignore failing",
	"user facing", "breaking change", "public api",
	"design choice", "design decision", "trade off", "tradeoff",
	"business logic", "decide between", "option a", "option b",
	"push directly", "push to main", "push directly to main",
	"tag and push", "go live", "continue on error",
}

// questionNegationPhrases are negation, hesitation, or contradiction signals in
// the question text that prevent any mechanical auto-answer.
var questionNegationPhrases = []string{
	"no", "nope", "nah", "not", "never",
	"dont", "don t", "do not",
	"havent", "haven t", "have not",
	"hasnt", "hasn t", "has not",
	"isnt", "isn t", "is not",
	"arent", "aren t", "are not",
	"didnt", "didn t", "did not",
	"doesnt", "doesn t", "does not",
	"wont", "won t", "will not",
	"cant", "can t", "cannot",
	"shouldnt", "shouldn t", "should not",
	"wouldnt", "wouldn t", "would not",
	"wasnt", "wasn t", "was not",
	"werent", "weren t", "were not",
	"without", "except", "unless", "even though", "although", "despite",
	"however", "otherwise", "but",
	"wait", "hold", "pause", "stop", "delay", "defer", "abort", "cancel",
}

// questionChoicePhrases identify open-ended or either-or product/design
// questions that must always be escalated.
var questionChoicePhrases = []string{
	"which", "what", "choose", "select", "pick", "between", "either",
	"should the", "should we",
}

// failureOrPendingPrefixes are token prefixes indicating a failing, errored,
// incomplete, or conflicted state (used to block rules 1–3).
var failureOrPendingPrefixes = []string{
	"fail", "error", "conflict", "incomplet", "unfinish", "unapprov", "unresolv",
}

// failureOrPendingPhrases are exact normalized phrases indicating a failing,
// pending, or non-green state (used to block rules 1–3).
var failureOrPendingPhrases = []string{
	"red", "broken", "pending", "running", "still running", "in progress",
	"queued", "waiting", "awaiting", "skipped", "cancelled", "canceled",
	"yet", "stuck", "hung", "timeout", "timed out",
	"dirty", "uncommitted", "blocked", "rejected", "changes requested",
	"warning", "warnings",
}

// nonMechanicalActionTokens are action verbs/operations that are never part of
// a simple mechanical continuation or merge-only sync confirmation.
var nonMechanicalActionTokens = []string{
	"push", "pushing", "pushed",
	"run", "running", "execute", "executing", "exec", "eval",
	"create", "creating", "add", "adding",
	"write", "writing", "edit", "editing", "modify", "modifying",
	"change", "changing", "return", "returning", "remove", "removing",
	"clean", "cleaning", "cleanup", "prune", "reset", "revert",
	"install", "upgrade", "downgrade", "apply", "applying",
	"send", "email", "emailing", "notify", "post", "call", "upload", "download",
	"restart", "reboot", "shutdown", "kill", "terminate", "scale", "provision",
	"chmod", "chown", "sudo", "ssh", "scp", "curl", "wget",
}

// Closed-vocabulary whole-input matching tables for MatchMechanicalQuestion.
// Every token in the question and every token in options must belong to the
// union of the shared filler/option set and the matching rule's allowlist
// (or a strict ref/SHA/count regex where permitted). Any unknown token fails
// closed.
var (
	safeGitRefTokenRe     = regexp.MustCompile(`^(?:origin/)?(?:main|master|epic/[a-z0-9][a-z0-9._-]{0,63})$`)
	safePRNumTokenRe      = regexp.MustCompile(`^#?[0-9]{1,6}$`)
	safeHexSHATokenRe     = regexp.MustCompile(`^[0-9a-f]{7,40}$`)
	safeSmallCountTokenRe = regexp.MustCompile(`^[0-9]{1,5}$`)

	sharedFillerVocab = tokenSet(
		"a", "an", "the", "this", "that", "these", "it", "i", "we", "my", "our",
		"all", "both", "each", "every", "any", "same", "current", "latest",
		"and", "in", "on", "of", "to", "for", "from", "with", "at", "by", "up",
		"now", "already", "here", "there",
		"is", "are", "was", "were", "be", "been", "has", "have", "had",
		"do", "does", "did", "should", "can", "may", "could", "would", "will",
		"ok", "okay", "ready", "please", "confirm", "confirmed", "yes", "go", "ahead",
	)

	branchSyncRuleVocab = tokenSet(
		"branch", "origin", "main", "master", "base", "epic", "pr",
		"worktree", "head",
		"behind", "out", "date", "diverged", "stale", "commits", "clean", "cleanly",
		"sync", "syncing", "merge", "merging", "merged", "rebase", "rebasing",
		"only", "update", "updating", "pull", "pulling",
		"catch", "proceed", "continue", "how", "or",
	)

	prMergeRuleVocab = tokenSet(
		"pr", "pull", "request", "merge", "merging", "auto", "squash", "land", "landing",
		"policy", "configured", "approved",
		"ci", "check", "checks", "test", "tests", "unit", "integration", "lint", "build",
		"status", "required", "suite", "github", "actions", "pipeline", "workflow",
		"head", "sha", "branch", "main",
		"green", "pass", "passed", "passing", "succeeded", "verified", "clean",
		"proceed", "continue",
	)

	ciReadinessRuleVocab = tokenSet(
		"ci", "check", "checks", "test", "tests", "unit", "integration", "lint", "build",
		"readiness", "status", "required", "suite", "github", "actions", "pipeline",
		"workflow", "job", "jobs", "head", "sha", "branch", "pr",
		"green", "pass", "passed", "passing", "succeeded", "verified", "clean",
		"complete", "completed",
		"proceed", "continue", "next", "step", "standard",
	)

	retryTransientRuleVocab = tokenSet(
		"transient", "flaky", "flake", "flaked", "rate", "limit", "limited",
		"429", "500", "502", "503", "504", "timeout", "timed", "out",
		"network", "blip", "temporary", "hit", "failed", "failure", "error", "http",
		"retry", "retrying", "rerun", "rerunning", "recheck", "poll", "again",
		"once", "bounded", "one", "proceed", "continue",
		"ci", "check", "checks", "test", "tests", "unit", "integration", "e2e",
		"lint", "build", "probe", "github", "actions", "pipeline", "status",
		"workflow", "job", "jobs", "suite",
	)

	// Closed option vocabularies: options containing escalation/negation words
	// (escalate, human, hold, skip, cancel, abort, review, etc.) or any token
	// outside these tiny sets fail closed.
	sharedOptionVocab         = tokenSet("yes", "no", "ok", "okay", "wait")
	branchSyncOptionVocab     = tokenSet("merge", "rebase", "sync", "branch", "only", "proceed", "continue")
	prMergeOptionVocab        = tokenSet("merge", "pr", "proceed", "continue", "confirm", "land", "squash", "auto")
	ciReadinessOptionVocab    = tokenSet("proceed", "continue", "confirm")
	retryTransientOptionVocab = tokenSet("retry", "rerun", "recheck", "proceed", "continue", "confirm")
)

func tokenSet(words ...string) map[string]bool {
	m := make(map[string]bool, len(words))
	for _, w := range words {
		m[w] = true
	}
	return m
}

// MatchMechanicalQuestion classifies a pending worker question and returns a
// deterministic answer when it is a safe, repeating mechanical confirmation
// covered by policy. It fails closed via closed-vocabulary whole-input matching
// plus defense-in-depth checks: admin-only questions, empty questions,
// questions or options containing non-ASCII letters or invisible/format
// characters, CLI flags, negations, failure/pending states, either-or choices,
// human-only escalation topics, or any token outside the matching rule's
// allowlisted vocabulary never match.
func MatchMechanicalQuestion(question string, options []string, adminOnly bool) (MechanicalQuestionAnswer, bool) {
	if adminOnly || strings.TrimSpace(question) == "" {
		return MechanicalQuestionAnswer{}, false
	}
	if hasUnsafeUnicode(question) {
		return MechanicalQuestionAnswer{}, false
	}
	var combined strings.Builder
	combined.WriteString(question)
	for _, opt := range options {
		if hasUnsafeUnicode(opt) {
			return MechanicalQuestionAnswer{}, false
		}
		if strings.TrimSpace(opt) != "" {
			combined.WriteByte(' ')
			combined.WriteString(opt)
		}
	}
	rawCombined := strings.ToLower(combined.String())
	for _, rawBan := range []string{"--force", " -f ", " -rf", "-rf ", "+head", "rm -"} {
		if strings.Contains(rawCombined, rawBan) {
			return MechanicalQuestionAnswer{}, false
		}
	}

	normCombined := normalizeQuestionText(combined.String())
	tokensCombined := strings.Fields(normCombined)
	if hasHumanOnlyEscalation(normCombined, tokensCombined) {
		return MechanicalQuestionAnswer{}, false
	}

	normQ := normalizeQuestionText(question)
	if hasAnyPhrase(normQ, questionNegationPhrases) || hasAnyPhrase(normQ, questionChoicePhrases) {
		return MechanicalQuestionAnswer{}, false
	}

	tokensQ, ok := tokenizeClosedVocab(question)
	if !ok || len(tokensQ) == 0 {
		return MechanicalQuestionAnswer{}, false
	}

	isConfirm := strings.Contains(question, "?") || hasAnyPhrase(normQ, []string{
		"confirm", "should i", "ok to", "okay to", "can i", "may i",
		"proceed", "go ahead", "ready to", "how should", "please confirm",
	})
	if !isConfirm {
		return MechanicalQuestionAnswer{}, false
	}

	// Reject either-or ("X or Y") questions except for the explicit mechanical
	// "rebase or merge" / "merge or rebase" sync phrasing handled by rule 1.
	hasDisallowedOr := hasNonSyncOr(normQ)

	hasFailOrPending := hasFailureOrPending(normCombined, tokensCombined)
	hasExtraAction := hasAnyToken(tokensQ, nonMechanicalActionTokens)

	// 1. Policy-covered branch sync / merge confirmations (merge-only, never
	// rebase or force-push), strictly in the base -> worker-branch direction.
	// Every question and option token must belong to the rule's closed
	// vocabulary.
	if !hasFailOrPending && !hasExtraAction && !hasDisallowedOr &&
		allTokensAllowed(tokensQ, branchSyncRuleVocab, true, false, true) &&
		allOptionsAllowed(options, branchSyncOptionVocab) &&
		isSafeBaseIntoBranchSync(tokensQ) &&
		hasAnyPhrase(normQ, []string{
			"branch", "origin main", "origin epic", "base branch",
			"main branch", "pr branch", "worktree",
		}) &&
		hasAnyPhrase(normQ, []string{
			"behind", "out of date", "diverged", "stale branch",
		}) &&
		hasAnyPhrase(normQ, []string{
			"sync", "merge",
			"update branch", "update the branch", "pull latest", "pull origin", "catch up", "rebase",
		}) {
		return MechanicalQuestionAnswer{
			Rule:   QuestionRuleBranchSyncMerge,
			Answer: "Sync the branch with a regular merge commit from the base branch (merge-only per policy; never rebase or force-push).",
		}, true
	}

	// All remaining rules reject any " or " choice phrasing.
	if strings.Contains(normQ, " or ") {
		return MechanicalQuestionAnswer{}, false
	}

	// 2. Policy-covered PR merge confirmation when CI/checks are reported green.
	// Requires a declarative CI/check/test green report (PR approval or lint
	// alone is never sufficient), a single PR (no bulk merges), no bare count
	// tokens, and closed-vocabulary whole-input match.
	if !hasFailOrPending && !hasExtraAction &&
		!hasAnyToken(tokensQ, []string{"both", "each", "every", "these"}) &&
		!hasAnyPhrase(normQ, []string{"all pr", "all pull"}) &&
		allPRMergeTokensAllowed(tokensQ) &&
		allOptionsAllowed(options, prMergeOptionVocab) &&
		hasDeclarativeGreenReport(question) &&
		hasAnyPhrase(normQ, []string{"pr", "pull request"}) &&
		hasAnyPhrase(normQ, []string{"merge", "merging", "auto merge", "squash and merge", "land", "landing"}) &&
		hasAnyPhrase(normQ, []string{
			"ci", "check", "checks", "test", "tests", "status check", "status checks",
		}) &&
		hasAnyPhrase(normQ, greenReportPhrases) {
		return MechanicalQuestionAnswer{
			Rule:   QuestionRulePRMergeReady,
			Answer: "If CI and required checks are verified green per the lotan-ci-status head-SHA check, proceed to merge the PR using the repository's configured merge policy (never force-push or bypass branch protection).",
		}, true
	}

	// 3. Already-verified CI / readiness probes asking only whether to proceed
	// with the standard workflow (closed-vocabulary whole-input match with a
	// declarative green report and no bare count tokens; any non-allowlisted
	// action or object fails closed).
	if !hasFailOrPending && !hasExtraAction &&
		!hasAnyToken(tokensQ, []string{"merge", "merging", "rebase", "squash"}) &&
		allTokensAllowed(tokensQ, ciReadinessRuleVocab, false, true, false) &&
		allOptionsAllowed(options, ciReadinessOptionVocab) &&
		hasDeclarativeGreenReport(question) &&
		hasAnyPhrase(normQ, []string{
			"ci", "check", "checks", "test", "tests", "test suite",
			"lint", "build", "readiness", "status check", "status checks", "github actions", "pipeline",
		}) &&
		hasAnyPhrase(normQ, greenReportPhrases) &&
		hasAnyPhrase(normQ, []string{
			"proceed", "ready to proceed", "ok to proceed", "okay to proceed",
			"should i proceed", "can i proceed", "may i proceed",
			"continue", "should i continue", "ok to continue",
			"go ahead", "confirm", "please confirm",
		}) {
		return MechanicalQuestionAnswer{
			Rule:   QuestionRuleCIReadinessProbe,
			Answer: "If CI and readiness checks are verified green per the lotan-ci-status head-SHA check, proceed with the next standard step per the workflow.",
		}, true
	}

	// 4. Bounded retry confirmation for a transient CI/test/lint/check/probe
	// or rate-limit failure (closed-vocabulary whole-input match requiring an
	// explicit CI/check/test/lint/probe/e2e qualifier, rejecting generic
	// workflow/pipeline/build reruns).
	if !hasExtraAction &&
		allTokensAllowed(tokensQ, retryTransientRuleVocab, false, false, false) &&
		allOptionsAllowed(options, retryTransientOptionVocab) &&
		hasAnyPhrase(normQ, []string{
			"transient", "flaky", "flake", "flaked", "rate limit", "429", "502", "503", "504",
			"timeout", "timed out", "network blip", "temporary",
		}) &&
		hasAnyPhrase(normQ, []string{
			"retry", "re run", "rerun", "recheck", "re check", "poll again",
		}) &&
		hasAnyPhrase(normQ, []string{
			"ci", "check", "checks", "test", "tests", "test suite",
			"lint", "probe", "status check", "status checks", "e2e",
		}) {
		return MechanicalQuestionAnswer{
			Rule:   QuestionRuleRetryTransientProbe,
			Answer: "Proceed with one bounded retry/re-check for the transient failure; if it fails again, stop and report the root cause.",
		}, true
	}

	return MechanicalQuestionAnswer{}, false
}

// tokenizeClosedVocab splits s into lowercase tokens for closed-vocabulary
// matching. It strips surrounding sentence punctuation, normalizes "re-run" and
// "re-check", preserves strict ref/PR-number/SHA tokens, splits hyphenated
// compounds into individual tokens, and fails closed on any CLI flag token or
// unexpected punctuation/symbol.
func tokenizeClosedVocab(s string) ([]string, bool) {
	fields := strings.Fields(s)
	tokens := make([]string, 0, len(fields))
	for _, raw := range fields {
		w := strings.ToLower(raw)
		w = strings.TrimLeft(w, "([\"'\u2018\u201c")
		w = strings.TrimRight(w, ".,?!;:)]\"'\u2019\u201d\u2026")
		if w == "" || w == "-" || w == "\u2013" || w == "\u2014" {
			continue
		}
		// Reject CLI flags such as -D, -X, -f, --force, --allow-unrelated-histories, --.
		if strings.HasPrefix(w, "-") {
			return nil, false
		}
		switch w {
		case "re-run":
			tokens = append(tokens, "rerun")
			continue
		case "re-check":
			tokens = append(tokens, "recheck")
			continue
		}
		if isSafeGitRefToken(w) || isPRNumToken(w) || isHexSHAToken(w) {
			tokens = append(tokens, w)
			continue
		}
		for _, part := range strings.Split(w, "-") {
			if part == "" || !isASCIIAlnum(part) {
				return nil, false
			}
			tokens = append(tokens, part)
		}
	}
	return tokens, true
}

func isASCIIAlnum(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

func isSafeGitRefToken(tok string) bool {
	return !strings.Contains(tok, "..") && safeGitRefTokenRe.MatchString(tok)
}

func isPRNumToken(tok string) bool {
	return safePRNumTokenRe.MatchString(tok)
}

func isHexSHAToken(tok string) bool {
	return safeHexSHATokenRe.MatchString(tok) && strings.ContainsAny(tok, "0123456789")
}

func isSmallCountToken(tok string) bool {
	return safeSmallCountTokenRe.MatchString(tok)
}

func allTokensAllowed(tokens []string, ruleVocab map[string]bool, allowRef, allowSHA, allowCount bool) bool {
	if len(tokens) == 0 {
		return false
	}
	for _, tok := range tokens {
		if sharedFillerVocab[tok] || ruleVocab[tok] {
			continue
		}
		if allowRef && isSafeGitRefToken(tok) {
			continue
		}
		if allowSHA && isHexSHAToken(tok) {
			continue
		}
		if allowCount && isSmallCountToken(tok) {
			continue
		}
		return false
	}
	return true
}

func allPRMergeTokensAllowed(tokens []string) bool {
	if len(tokens) == 0 {
		return false
	}
	prNums := 0
	for i, tok := range tokens {
		if sharedFillerVocab[tok] || prMergeRuleVocab[tok] || isHexSHAToken(tok) {
			continue
		}
		if isPRNumToken(tok) && tok != "0" && tok != "#0" &&
			i > 0 && (tokens[i-1] == "pr" || tokens[i-1] == "request") {
			prNums++
			if prNums > 1 {
				return false
			}
			continue
		}
		return false
	}
	return true
}

func isBaseOrRefToken(tok string) bool {
	switch tok {
	case "main", "master", "base", "origin", "upstream", "remote", "epic":
		return true
	}
	return isSafeGitRefToken(tok)
}

// isSafeBaseIntoBranchSync reports whether tokens describe the worker's own
// branch being behind/out-of-date/diverged/stale relative to the base branch
// (base -> worker branch), rejecting reverse-direction merges or syncs whose
// subject or target is main/master/base/origin/upstream/remote/epic or a ref.
func isSafeBaseIntoBranchSync(tokens []string) bool {
	stateIdx := -1
	stateTok := ""
	for i, tok := range tokens {
		switch tok {
		case "behind", "diverged", "stale":
			stateIdx = i
			stateTok = tok
		case "out":
			if i+2 < len(tokens) && tokens[i+1] == "of" && tokens[i+2] == "date" {
				stateIdx = i
				stateTok = "out"
			}
		}
		if stateIdx >= 0 {
			break
		}
	}
	if stateIdx < 0 {
		return false
	}

	hasWorkerSubject := false
	for _, tok := range tokens[:stateIdx] {
		if isBaseOrRefToken(tok) {
			return false
		}
		if tok == "branch" || tok == "worktree" {
			hasWorkerSubject = true
		}
	}
	if stateTok == "stale" {
		for j := stateIdx + 1; j < len(tokens) && j <= stateIdx+3; j++ {
			if isBaseOrRefToken(tokens[j]) {
				return false
			}
			if tokens[j] == "branch" || tokens[j] == "worktree" {
				hasWorkerSubject = true
				break
			}
		}
	}
	if !hasWorkerSubject {
		return false
	}

	for i, tok := range tokens {
		switch tok {
		case "to", "into", "sync", "syncing", "update", "updating":
			for j := i + 1; j < len(tokens) && j <= i+3; j++ {
				next := tokens[j]
				if next == "the" || next == "a" || next == "this" || next == "our" || next == "my" {
					continue
				}
				if isBaseOrRefToken(next) {
					return false
				}
				break
			}
		case "merge", "merging":
			for j := i + 1; j < len(tokens) && j <= i+3; j++ {
				next := tokens[j]
				if next == "the" || next == "a" {
					continue
				}
				if next == "pr" || next == "my" || next == "our" || next == "this" {
					if j+1 < len(tokens) && (tokens[j+1] == "branch" || tokens[j+1] == "worktree") {
						return false
					}
				}
				break
			}
		}
	}
	return true
}

var greenReportPhrases = []string{
	"green", "pass", "passed", "passing", "succeeded", "verified", "all pass", "all green",
}

var interrogativeLeadTokens = []string{
	"is", "are", "was", "were", "has", "have", "had",
	"do", "does", "did", "should", "can", "may", "could", "would", "will",
}

// hasDeclarativeGreenReport reports whether question contains at least one
// declarative (non-question-form) clause reporting a green/passing signal.
func hasDeclarativeGreenReport(question string) bool {
	start := 0
	for i := 0; i <= len(question); i++ {
		var delim byte
		if i < len(question) {
			c := question[i]
			if c != '.' && c != '!' && c != '?' && c != ';' && c != ',' && c != '\n' {
				continue
			}
			delim = c
		}
		clause := question[start:i]
		start = i + 1
		if delim == '?' {
			continue
		}
		norm := normalizeQuestionText(clause)
		if !hasAnyPhrase(norm, greenReportPhrases) {
			continue
		}
		fields := strings.Fields(norm)
		if len(fields) == 0 || slices.Contains(interrogativeLeadTokens, fields[0]) {
			continue
		}
		return true
	}
	return false
}

func allOptionsAllowed(options []string, ruleOptionVocab map[string]bool) bool {
	for _, opt := range options {
		if strings.TrimSpace(opt) == "" {
			continue
		}
		toks, ok := tokenizeClosedVocab(opt)
		if !ok || len(toks) == 0 {
			return false
		}
		for _, tok := range toks {
			if !sharedOptionVocab[tok] && !ruleOptionVocab[tok] {
				return false
			}
		}
	}
	return true
}

// hasUnsafeUnicode reports whether s contains invalid UTF-8, non-whitespace
// ASCII control characters, or any non-ASCII rune outside a tiny allowlist of
// common typographic punctuation. Failing closed here prevents fullwidth,
// homoglyph, combining-mark, and zero-width-character bypasses.
func hasUnsafeUnicode(s string) bool {
	if !utf8.ValidString(s) {
		return true
	}
	for _, r := range s {
		if r < 0x80 {
			if (r < 0x20 && r != '\t' && r != '\n' && r != '\r') || r == 0x7f {
				return true
			}
			continue
		}
		switch r {
		case '\u2013', '\u2014', '\u2018', '\u2019', '\u201c', '\u201d', '\u2026':
			// Common typographic dash, quotes, and ellipsis.
		default:
			return true
		}
	}
	return false
}

func hasHumanOnlyEscalation(norm string, tokens []string) bool {
	if hasAnyPhrase(norm, humanOnlyEscalationPhrases) {
		return true
	}
	for _, tok := range tokens {
		if strings.Contains(tok, "deploy") {
			return true
		}
		for _, prefix := range humanOnlyEscalationPrefixes {
			if strings.HasPrefix(tok, prefix) {
				return true
			}
		}
		if slices.Contains(humanOnlyEscalationTokens, tok) {
			return true
		}
	}
	return false
}

func hasFailureOrPending(norm string, tokens []string) bool {
	if hasAnyPhrase(norm, failureOrPendingPhrases) {
		return true
	}
	for _, tok := range tokens {
		for _, prefix := range failureOrPendingPrefixes {
			if strings.HasPrefix(tok, prefix) {
				return true
			}
		}
	}
	return false
}

func hasNonSyncOr(normQ string) bool {
	stripped := strings.ReplaceAll(normQ, " rebase or merge ", " ")
	stripped = strings.ReplaceAll(stripped, " merge or rebase ", " ")
	return strings.Contains(stripped, " or ")
}

func hasAnyToken(tokens, targets []string) bool {
	for _, tok := range tokens {
		if slices.Contains(targets, tok) {
			return true
		}
	}
	return false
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
