package conductor

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/throttle"
	"github.com/tehomio/lotan/internal/usage"
)

var _ Throttle = (*throttle.FleetController)(nil)

// defaultBeadPriority is bd's default priority, used when a bead's priority
// cannot be read.
const defaultBeadPriority = 2

// throttleCeiling advances the usage throttle once for this rotation and
// returns the ceiling the rotation must use.
//
// The level tables are defined on the CONFIGURED pane width, configured =
// zellij.max_panes, never on a memory-derived ceiling above it: a derived
// ceiling of 9 under max_panes=6 must still throttle 6 -> 4 at 75%. So the
// controller is advanced on min(ceiling, configured), and a level that does
// not lower that width leaves the ceiling untouched. A level that does returns
// a cap strictly below the width, hence strictly below max_panes, which is what
// routes it through budget().
//
// Seams.Throttle == nil is the off switch: no orders, the ceiling untouched,
// every conductor path byte-identical to a build without the feature (the
// scheduler's adoption guard for handoff-retired panes stays on). A ledger the
// controller cannot read or append to HERE (Advance) is NOT a reason to stop
// the fleet — the rotation runs unthrottled and says so. That covers this
// call only: the handoff records a fleet's tick writes (requested, forced,
// dropped, resumed) are journal writes like any other, and a failed one
// fails that tick.
func (c *Conductor) agyCrossFamily() bool {
	return c.Seams.AgyCrossFamily != nil && !c.Config.Usage.APIMode() && c.Seams.AgyCrossFamily()
}

func (c *Conductor) throttleCeiling(reg fleets.Registration, ceiling int) int {
	c.orders = nil
	fallback := c.agyFallbackEffective()
	if c.Seams.Throttle == nil {
		if c.Seams.AgyCrossFamily != nil || fallback.active {
			c.orders = &scheduler.ThrottleOrders{AgyCrossFamily: c.agyCrossFamily(), AgyFallback: fallback.active}
		}
		c.noteAgyFallback(fallback, nil)
		return ceiling
	}
	width := min(ceiling, c.Config.Zellij.MaxPanes)
	dec, err := c.Seams.Throttle.Advance(width)
	if err != nil {
		c.Seams.Notify("usage throttle: ledger unreadable or unwritable, running unthrottled this rotation: " + err.Error())
		if c.Seams.AgyCrossFamily != nil || fallback.active {
			c.orders = &scheduler.ThrottleOrders{AgyCrossFamily: c.agyCrossFamily(), AgyFallback: fallback.active}
		}
		c.noteAgyFallback(fallback, nil)
		return ceiling
	}
	c.orders = &scheduler.ThrottleOrders{
		Level:          dec.Level.String(),
		Pct:            dec.Pct,
		Halted:         dec.Halted,
		Pending:        dec.Pending,
		ResumeFirst:    dec.ResumeFirst,
		GraceSeconds:   c.Seams.HandoffGraceSeconds,
		AgyCrossFamily: c.agyCrossFamily(),
		AgyFallback:    fallback.active,
	}
	capacity := dec.Cap
	if len(dec.Providers) > 0 {
		c.orders.Providers = providerOrders(dec.Providers)
		c.orders.RequestHandoff = c.retireProviderTargets(reg, dec)
		if fallback.active {
			capacity -= adjustAgyFallbackForAnthropic(c.orders)
		}
	} else if dec.ForceCap != nil {
		c.orders.RequestHandoff = c.retireTargets(reg, *dec.ForceCap, dec.Pending)
	}
	var recycled []scheduler.HandoffTarget
	if fallback.active {
		recycled = c.retireNativeGoogleBuildTargets(reg, dec.Pending, c.orders.RequestHandoff)
		c.orders.RequestHandoff = append(c.orders.RequestHandoff, recycled...)
	}
	c.noteAgyFallback(fallback, recycled)
	if capacity >= width {
		return ceiling
	}
	return max(capacity, 0)
}

// throttleHold describes a usage cap that denied admission. List the
// non-full providers in auth_keys order, not just the fleet's worst level.
func throttleHold(orders *scheduler.ThrottleOrders, cap, width int) string {
	if len(orders.Providers) == 0 {
		return fmt.Sprintf("throttle cap %d of %d: %s", cap, width, orders.Level)
	}
	var levels []string
	for _, p := range orders.Providers {
		if p.Discovered && p.Level != throttle.LevelFull.String() {
			levels = append(levels, p.Provider+" "+p.Level)
		}
	}
	return fmt.Sprintf("throttle cap %d of %d: %s", cap, width, strings.Join(levels, ", "))
}

// providerOrders mirrors a fleet decision's per-provider slices, in order.
func providerOrders(decs []throttle.ProviderDecision) []scheduler.ProviderOrders {
	out := make([]scheduler.ProviderOrders, len(decs))
	for i, p := range decs {
		out[i] = scheduler.ProviderOrders{
			Provider: p.Provider, Level: p.Level.String(), Pct: p.Pct, Halted: p.Halted,
			Discovered: p.Discovered, Share: p.Share, Cap: p.Cap,
		}
	}
	return out
}

// retireProviderTargets is the multi-provider retireTargets: each provider's
// force cap retires only that provider's own runs (a run with no provider
// reads as the primary, dec.Providers[0]), counting only that provider's
// pending requests. A provider with no force cap contributes nothing. The
// result is the concatenation in provider order.
func (c *Conductor) retireProviderTargets(reg fleets.Registration, dec throttle.Decision) []scheduler.HandoffTarget {
	board := c.boardOrNone()
	if board == nil {
		c.Seams.Notify("usage throttle: board unreadable, no handoffs requested this rotation")
		return nil
	}
	primary := dec.Providers[0].Provider
	asked := make(map[string]bool, len(dec.Pending))
	for _, p := range dec.Pending {
		asked[p.RunID] = true
	}
	var targets []scheduler.HandoffTarget
	for _, pd := range dec.Providers {
		if pd.ForceCap == nil {
			continue
		}
		p := pd.Provider
		of := func(run model.RunState) bool { return accountingProvider(run, primary) == p }
		pending := 0
		for _, h := range dec.Pending {
			if providerOf(h.Provider, primary) == p {
				pending++
			}
		}
		active := c.retireCandidates(reg, board, asked, of)
		excess := len(active) - *pd.ForceCap
		if excess <= 0 {
			if pending == 0 && pd.Hardening {
				c.markProviderHardened(p, primary, *pd.ForceCap)
			}
			continue
		}
		for _, t := range c.pickRetireTargets(reg, active, excess) {
			t.Provider = p
			targets = append(targets, t)
		}
	}
	return targets
}

func providerOf(p, primary string) string {
	if p == "" {
		return primary
	}
	return p
}

// accountingProvider is the provider whose throttle cap and force cap run
// counts toward: anthropic for an agy-fallback run (whose main session is a
// Claude orchestrator), else run.Provider (defaulting to primary when empty).
func accountingProvider(run model.RunState, primary string) string {
	if run.AgyFallback {
		return events.ProviderAnthropic
	}
	return providerOf(run.Provider, primary)
}

func (c *Conductor) markProviderHardened(provider, primary string, forceCap int) {
	if err := c.Seams.Throttle.Ledger().For(provider, primary).Hardened(forceCap); err != nil {
		c.Seams.Notify(fmt.Sprintf("usage throttle: could not journal hardened for %s: %v", provider, err))
	}
}

// retireCandidates collects the live runs a force cap may retire: slot holders
// some registration owns, not already asked, and neither blocked nor exhausted.
// A non-nil include further restricts them (a provider's own runs).
func (c *Conductor) retireCandidates(
	reg fleets.Registration, board *model.Board, asked map[string]bool,
	include func(model.RunState) bool,
) []retireCandidate {
	var active []retireCandidate
	owner := c.owns(reg)
	// A blocked or exhausted run is never retired, and does not count toward
	// the excess: a forced handoff on it would release and archive a run whose
	// claim and worktree are being kept for a person. That covers more than
	// model.RunState.Parked (which needs Lost): park culls the pane in one tick
	// and reconcile marks the run lost only in the next, and a run whose cull
	// was refused (the home pane, a pane outside the worker tabs) is never
	// lost at all. Counting such a run while never choosing it would retire a
	// working run in its place.
	for _, run := range board.SlotHolders() {
		if run.BlockedOrExhausted() || (include != nil && !include(run)) {
			continue
		}
		if run.OwnedBy(owner) && !asked[run.RunID] {
			active = append(active, retireCandidate{run.RunID, run.BeadID, run.StartedAt, c.priority(run.BeadID)})
		}
	}
	return active
}

// retireTargets picks which live runs to ask for a handoff so the fleet comes
// down to forceCap: lowest priority first (numerically highest), then the most
// recently started (least sunk work), then run id. Runs already pending are
// not counted and not asked again, and neither are blocked or exhausted runs
// (see retireCandidates).
//
// A run the fleet's last tick reported kept still counts toward the excess but
// is not chosen; the next candidate is asked instead. (If every remaining
// candidate is kept, fewer than excess targets, possibly none, are returned.)
//
// Only runs the fleet owns are counted or chosen — the same attribution
// budget() counts with. A run of a domain nobody serves has no fleet to hand it
// off, so asking it would retire nobody, and counting it would keep the force
// cap from ever being marked met.
//
// When nothing is left to retire and nothing is pending, a PERSISTED
// hardening is marked met (throttle.hardened), journaling the force cap it
// met at this width. Only the persisted one: during an
// undetected halt Decision.ForceCap is 0 on every rotation without being
// journaled, and acknowledging that each rotation would grow the ledger
// forever.
func (c *Conductor) retireTargets(
	reg fleets.Registration, forceCap int, pending []throttle.PendingHandoff,
) []scheduler.HandoffTarget {
	board := c.boardOrNone()
	if board == nil {
		c.Seams.Notify("usage throttle: board unreadable, no handoffs requested this rotation")
		return nil
	}
	asked := make(map[string]bool, len(pending))
	for _, p := range pending {
		asked[p.RunID] = true
	}
	active := c.retireCandidates(reg, board, asked, nil)
	excess := len(active) - forceCap
	if excess <= 0 {
		if len(pending) == 0 {
			c.markHardened(forceCap)
		}
		return nil
	}
	return c.pickRetireTargets(reg, active, excess)
}

// pickRetireTargets chooses excess candidates in retirement order, passing
// over runs their fleet's last tick reported kept.
func (c *Conductor) pickRetireTargets(
	reg fleets.Registration, active []retireCandidate, excess int,
) []scheduler.HandoffTarget {
	kept := map[string]bool{}
	for _, id := range c.kept[reg.Domain] {
		kept[id] = true
	}
	sortRetireCandidates(active)
	targets := make([]scheduler.HandoffTarget, 0, excess)
	for _, r := range active {
		if len(targets) == excess {
			break
		}
		if kept[r.runID] {
			continue
		}
		targets = append(targets, scheduler.HandoffTarget{RunID: r.runID, BeadID: r.beadID})
	}
	return targets
}

// retireCandidate is the sort key of one candidate for retirement.
type retireCandidate struct {
	runID, beadID, startedAt string
	priority                 int
}

func (c *Conductor) priority(beadID string) int {
	if c.Seams.BeadPriority != nil {
		if p, ok := c.Seams.BeadPriority(beadID); ok {
			return p
		}
	}
	return defaultBeadPriority
}

func (c *Conductor) markHardened(forceCap int) {
	st, err := c.Seams.Throttle.State()
	if err != nil {
		c.Seams.Notify(fmt.Sprintf("usage throttle: ledger unreadable: %v", err))
		return
	}
	if !st.Hardening {
		return
	}
	if err := c.Seams.Throttle.Ledger().Hardened(forceCap); err != nil {
		c.Seams.Notify(fmt.Sprintf("usage throttle: could not journal hardened: %v", err))
	}
}

// sortRetireCandidates orders candidates for retirement: priority descending,
// then most recently started (empty, i.e. unknown, last), then run id.
func sortRetireCandidates(active []retireCandidate) {
	sort.SliceStable(active, func(i, j int) bool {
		a, b := active[i], active[j]
		if a.priority != b.priority {
			return a.priority > b.priority
		}
		if a.startedAt != b.startedAt {
			// ISO timestamps compare as strings; empty (unknown) sorts last.
			if a.startedAt == "" || b.startedAt == "" {
				return b.startedAt == ""
			}
			return a.startedAt > b.startedAt
		}
		return a.runID < b.runID
	})
}

// agyFallbackEval is one rotation's evaluation of the google-ai-ultra -> agy
// fallback: whether it is effective, why, and whether this rotation cleared an
// expired auto-latch.
type agyFallbackEval struct {
	active bool
	// source is "force" (config), or the latch's source ("auto", "manual").
	source, reason string
	// expiresAtMs is the latch's expiry (0 for force, manual or none).
	expiresAtMs int64
	// expiredCleared is set when this rotation cleared an expired auto-latch.
	expiredCleared bool
}

// agyFallbackEffective evaluates the fallback for this rotation. It is
// effective iff billing is subscription, google-ai-ultra is in auth_keys,
// [usage] agy_fallback is not "off", agy is available, and either the policy
// is "force" or the latch file is active now. An auto-latch past its month
// reset is cleared atomically here (under the latch lock, re-checked there so
// a concurrent re-latch is never undone). A latch file that cannot be read
// fails closed to inactive.
func (c *Conductor) agyFallbackEffective() agyFallbackEval {
	u := c.Config.Usage
	if u.APIMode() || !slices.Contains(u.AuthKeys, events.ProviderGoogleAIUltra) || u.AgyFallback == config.UsageAgyFallbackOff {
		return agyFallbackEval{}
	}
	now := c.now()
	var ev agyFallbackEval
	var latch usage.AgyFallbackState
	if path := c.Seams.AgyFallbackPath; path != "" {
		latch, _ = usage.ReadAgyFallback(path) // unreadable reads as inactive
		if latch.IsExpired(now) {
			ev.expiredCleared = c.clearExpiredAgyFallback(path, now)
			latch = usage.AgyFallbackState{}
		}
	}
	available := c.Seams.AgyAvailable != nil && c.Seams.AgyAvailable()
	switch {
	case u.AgyFallback == config.UsageAgyFallbackForce:
		if !available {
			if !c.agyForceWarned {
				c.agyForceWarned = true
				c.Seams.Notify(`agy fallback: [usage] agy_fallback = "force" but agy is not available on PATH; fallback stays off`)
			}
			return ev
		}
		ev.active, ev.source, ev.reason = true, config.UsageAgyFallbackForce, config.UsageAgyFallbackForce
	case available && latch.IsActive(now):
		ev.active, ev.source, ev.reason, ev.expiresAtMs = true, latch.Source, latch.Reason, latch.ExpiresAtMs
	}
	return ev
}

// clearExpiredAgyFallback clears the latch at path if it is still an expired
// auto-latch under the lock, reporting whether it did.
func (c *Conductor) clearExpiredAgyFallback(path string, now time.Time) bool {
	cleared := false
	err := usage.UpdateAgyFallback(path, func(cur usage.AgyFallbackState) (usage.AgyFallbackState, bool) {
		if !cur.IsExpired(now) {
			return cur, false
		}
		cleared = true
		return usage.AgyFallbackState{Version: usage.AgyFallbackVersion, Recent429Ms: []int64{}}, true
	})
	if err != nil {
		c.Seams.Notify("agy fallback: could not clear the expired latch: " + err.Error())
		return false
	}
	return cleared
}

func (c *Conductor) now() time.Time {
	if c.Seams.Now != nil {
		return c.Seams.Now()
	}
	return time.Now()
}

// noteAgyFallback journals the fallback's transitions on _scheduler: a cleared
// expired auto-latch always (reason "month-reset"); otherwise an activation or
// a deactivation relative to the previous rotation. The first rotation only
// sets the baseline. Journal failures are notes, never a failed rotation.
func (c *Conductor) noteAgyFallback(ev agyFallbackEval, recycled []scheduler.HandoffTarget) {
	prev, seen := c.agyFallback, c.agyFallbackSeen
	c.agyFallback, c.agyFallbackSeen = ev.active, true
	switch {
	case ev.expiredCleared && !ev.active:
		c.recordAgyFallback(events.UsageAgyFallbackCleared, map[string]any{"reason": "month-reset"})
	case !seen || prev == ev.active:
	case ev.active:
		runs := make([]string, 0, len(recycled))
		for _, t := range recycled {
			runs = append(runs, t.RunID)
		}
		expires := ""
		if ev.expiresAtMs != 0 {
			expires = time.UnixMilli(ev.expiresAtMs).UTC().Format(time.RFC3339)
		}
		c.recordAgyFallback(events.UsageAgyFallbackActivated, map[string]any{
			"source": ev.source, "reason": ev.reason, "expires_at": expires, "recycled_runs": runs,
		})
	default:
		c.recordAgyFallback(events.UsageAgyFallbackCleared, map[string]any{"reason": "inactive"})
	}
}

func (c *Conductor) recordAgyFallback(event string, data map[string]any) {
	if _, err := c.Store.Record(config.SchedulerRunID, event, data, events.ActorScheduler); err != nil {
		c.Seams.Notify(fmt.Sprintf("agy fallback: could not journal %s: %v", event, err))
	}
}

// adjustAgyFallbackForAnthropic binds google-ai-ultra to anthropic's throttle
// while the agy fallback is effective, because every fallback Build pane runs a
// Claude orchestrator and spends anthropic's window:
//   - When anthropic is halted (95%), google-ai-ultra is halted too (Share and
//     Cap 0) and fleet Halted is recomputed over discovered providers so any
//     unaffected non-Claude provider keeps running.
//   - When anthropic is throttled (75%, 80%, 90%), google-ai-ultra contributes
//     no extra slots above anthropic's cap: its cap is withdrawn from the fleet
//     ceiling and its per-provider Cap is clamped to anthropic's Cap so
//     fallback panes may still run within anthropic's cap.
//
// It returns the cap withdrawn from the fleet ceiling.
func adjustAgyFallbackForAnthropic(orders *scheduler.ThrottleOrders) int {
	var anth *scheduler.ProviderOrders
	for i := range orders.Providers {
		if orders.Providers[i].Provider == events.ProviderAnthropic {
			anth = &orders.Providers[i]
			break
		}
	}
	if anth == nil || (!anth.Halted && anth.Level == throttle.LevelFull.String()) {
		return 0
	}
	withdrawn := 0
	if anth.Halted {
		halted := true
		for i := range orders.Providers {
			p := &orders.Providers[i]
			if p.Provider == events.ProviderGoogleAIUltra {
				withdrawn = p.Cap
				p.Halted, p.Share, p.Cap = true, 0, 0
			}
			if p.Discovered && !p.Halted {
				halted = false
			}
		}
		orders.Halted = halted
		return withdrawn
	}
	for i := range orders.Providers {
		p := &orders.Providers[i]
		if p.Provider == events.ProviderGoogleAIUltra {
			withdrawn = p.Cap
			p.Cap = min(p.Cap, anth.Cap)
		}
	}
	return withdrawn
}

// retireNativeGoogleBuildTargets asks every owned, slot-holding, non-parked
// Build run running natively on google-ai-ultra to hand off, so it is
// recycled onto a Claude orchestrator with agy. Already-recycled fallback runs
// (AgyFallback), Research runs, runs already pending or already targeted this
// rotation, and runs the fleet's last tick kept are passed over.
func (c *Conductor) retireNativeGoogleBuildTargets(
	reg fleets.Registration, pending []throttle.PendingHandoff, targeted []scheduler.HandoffTarget,
) []scheduler.HandoffTarget {
	board := c.boardOrNone()
	if board == nil {
		c.Seams.Notify("agy fallback: board unreadable, no runs recycled this rotation")
		return nil
	}
	skip := make(map[string]bool, len(pending)+len(targeted))
	for _, p := range pending {
		skip[p.RunID] = true
	}
	for _, t := range targeted {
		skip[t.RunID] = true
	}
	for _, id := range c.kept[reg.Domain] {
		skip[id] = true
	}
	native := func(run model.RunState) bool {
		return !run.IsResearch() && !run.AgyFallback && run.EffectiveProvider() == events.ProviderGoogleAIUltra
	}
	var targets []scheduler.HandoffTarget
	for _, r := range c.retireCandidates(reg, board, skip, native) {
		targets = append(targets, scheduler.HandoffTarget{
			RunID: r.runID, BeadID: r.beadID,
			Provider: events.ProviderGoogleAIUltra, Reason: scheduler.HandoffReasonAgyFallback,
		})
	}
	return targets
}
