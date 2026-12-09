package conductor

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/throttle"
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
	if c.Seams.Throttle == nil {
		if c.Seams.AgyCrossFamily != nil {
			c.orders = &scheduler.ThrottleOrders{AgyCrossFamily: c.agyCrossFamily()}
		}
		return ceiling
	}
	width := min(ceiling, c.Config.Zellij.MaxPanes)
	dec, err := c.Seams.Throttle.Advance(width)
	if err != nil {
		c.Seams.Notify("usage throttle: ledger unreadable or unwritable, running unthrottled this rotation: " + err.Error())
		if c.Seams.AgyCrossFamily != nil {
			c.orders = &scheduler.ThrottleOrders{AgyCrossFamily: c.agyCrossFamily()}
		}
		return ceiling
	}
	pauseOnAnthropicHalt(&dec)
	c.orders = &scheduler.ThrottleOrders{
		Level:          dec.Level.String(),
		Pct:            dec.Pct,
		Halted:         dec.Halted,
		Pending:        dec.Pending,
		ResumeFirst:    dec.ResumeFirst,
		GraceSeconds:   c.Seams.HandoffGraceSeconds,
		AgyCrossFamily: c.agyCrossFamily(),
	}
	if len(dec.Providers) > 0 {
		c.orders.Providers = providerOrders(dec.Providers)
		c.orders.RequestHandoff = c.retireProviderTargets(reg, dec)
	} else if dec.ForceCap != nil {
		c.orders.RequestHandoff = c.retireTargets(reg, *dec.ForceCap, dec.Pending)
	}
	if dec.Cap >= width {
		return ceiling
	}
	return dec.Cap
}

// pauseOnAnthropicHalt closes antigravity-gemini admission while anthropic is
// halted: an antigravity-gemini Build pane runs its Pi orchestrator on
// anthropic, so it cannot start without anthropic quota. The paused provider
// gets Cap 0 and Halted; the fleet cap is recomputed over the providers left
// un-halted, and the fleet is halted when every discovered provider is. The
// provider's force cap is untouched, so its in-flight panes retire only on
// its own hardening.
func pauseOnAnthropicHalt(dec *throttle.Decision) {
	anthropicHalted := slices.ContainsFunc(dec.Providers, func(p throttle.ProviderDecision) bool {
		return p.Provider == events.ProviderAnthropic && p.Discovered && p.Halted
	})
	if !anthropicHalted {
		return
	}
	dec.Cap, dec.Halted = 0, true
	discovered := false
	for i := range dec.Providers {
		p := &dec.Providers[i]
		if p.Provider == events.ProviderAntigravityGemini && p.Discovered {
			p.Cap, p.Halted = 0, true
		}
		if !p.Discovered {
			continue
		}
		discovered = true
		if !p.Halted {
			dec.Cap += p.Cap
			dec.Halted = false
		}
	}
	dec.Halted = dec.Halted && discovered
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
		of := func(run model.RunState) bool { return providerOf(run.Provider, primary) == p }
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
