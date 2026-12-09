package balance_test

import (
	"fmt"
	"math"
	"testing"

	"github.com/tehomio/lotan/internal/balance"
	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/fleets"
)

// TestGrantObeysTheDeficitPolicyOnEveryContestedShape checks every property
// in propertyViolations over every shape in scenarios() — including the two
// where the entitlement is 2 rather than a fraction, which is what makes
// Grant's arithmetic reachable at all (see simScenario).
//
// It is one test over a property list rather than one test per property
// because the properties are all checked against a single simulation run
// per shape.
func TestGrantObeysTheDeficitPolicyOnEveryContestedShape(t *testing.T) {
	for _, sc := range scenarios() {
		t.Run(sc.name, func(t *testing.T) {
			for _, violation := range propertyViolations(sc) {
				t.Errorf("%s", violation)
			}
		})
	}
}

const (
	// beadCeiling, beadFleetCounts and beadTicks are the run shape the bead
	// names: a ceiling deliberately smaller
	// than every fleet count, over a long run.
	beadCeiling = 3
	beadTicks   = 3000
)

var beadFleetCounts = []int{5, 7, 8, 13}

// simPaneLifetimeRotations is how many full rotations a granted pane stays
// running before it retires and frees its slot — a fixed lifetime chosen so slots keep freeing over the
// run rather than saturating once and staying that way.
const simPaneLifetimeRotations = 4

// idlePhaseRotations is how many rotations a domain stays the only hungry
// one in oneHungryDomainAtATime.
const idlePhaseRotations = 4

// paneLifetime is how many rotations a pane of this domain stays up.
//
// Every fleet gets the same lifetime (simPaneLifetimeRotations) in the
// rotating-idle shapes in scenarios(). The all-ready shapes stagger it instead —
// odd-numbered domains hold their panes twice as long — because a uniform
// lifetime makes the ask order and the free-slot order the SAME order: a slot frees exactly
// one lifetime after the grant that filled it, so the domain with the oldest
// clock is always the domain with the free slot, and it is therefore always
// under its share when asked. That shape never puts an at/over-share domain
// in front of a free slot, which is the only situation rule 6 has an opinion
// about. Staggering separates the two orders and the rule starts mattering.
func paneLifetime(sc simScenario, domain int) int {
	if !sc.staggeredLifetimes {
		return simPaneLifetimeRotations
	}
	return simPaneLifetimeRotations * (1 + domain%2)
}

// readiness is what a domain's backlog looks like at one tick. It is the
// simulation's stand-in for selection: a domain reading ReadyNo has nothing
// for a pane to pick up, so the conductor would neither spawn for it nor
// count it as wanting a lent slot.
type readiness func(domain, tick, domainCount int) balance.Ready

// everyDomainReady is the plain shape: every
// fleet has work, every rotation. It is also the shape in which rule 6's
// lending arm cannot fire: that arm lends only when every other
// under-share domain reads ReadyNo, and here none ever does.
func everyDomainReady(_, _, _ int) balance.Ready { return balance.ReadyYes }

// oneHungryDomainAtATime leaves exactly one domain with ready work per
// phase, rotating which one every idlePhaseRotations rotations. It is the
// cheapest shape that reaches rule 6's lending arm — the arm needs EVERY
// other under-share domain to read ReadyNo — while still handing every
// domain the same number of phases over a long run, so starvation-freedom
// stays a meaningful thing to assert.
func oneHungryDomainAtATime(domain, tick, domainCount int) balance.Ready {
	phase := tick / (idlePhaseRotations * domainCount)
	if (phase+domain)%domainCount == 0 {
		return balance.ReadyYes
	}
	return balance.ReadyNo
}

// simScenario is one simulation shape.
//
// lendingReachable records whether the shape can reach rule 6's lending
// grant arm at all. It is not a knob: it follows from `ready` (the arm
// needs every other under-share domain to read ReadyNo), and the
// properties differ between the two cases (an all-ready shape asserts the
// arm never fires; an idle shape permits it, so lendingUnreachableViolations
// is skipped there).
type simScenario struct {
	name             string
	domainCount      int
	ceiling          int
	ticks            int
	ready            readiness
	lendingReachable bool
	// staggeredLifetimes gives odd-numbered domains panes that live twice
	// as long. See paneLifetime.
	staggeredLifetimes bool
}

// scenarios is the shape matrix every property below is measured over.
//
// Two ceilings on purpose. The bead's own ceiling of 3 against 5+ domains
// puts the entitlement below 1, which collapses rule 5 to "is this domain
// running nothing" and gives every turn a budget of 1, which is too degenerate to distinguish
// policies. A ceiling of 2*count puts the entitlement at exactly 2 and the turn budget at 2, so a domain
// can sit AT its share while another is still under it, and a single turn
// can move more than one slot. Both readiness shapes run against both.
func scenarios() []simScenario {
	var out []simScenario
	for _, domainCount := range beadFleetCounts {
		for _, ceiling := range []struct {
			label string
			value int
		}{
			{"ceiling=3", beadCeiling},
			{fmt.Sprintf("ceiling=%d", 2*domainCount), 2 * domainCount},
		} {
			out = append(out,
				simScenario{
					name:               fmt.Sprintf("domains=%d/%s/all-ready", domainCount, ceiling.label),
					domainCount:        domainCount,
					ceiling:            ceiling.value,
					ticks:              beadTicks,
					ready:              everyDomainReady,
					staggeredLifetimes: true,
				},
				simScenario{
					name:             fmt.Sprintf("domains=%d/%s/rotating-idle", domainCount, ceiling.label),
					domainCount:      domainCount,
					ceiling:          ceiling.value,
					ticks:            beadTicks,
					ready:            oneHungryDomainAtATime,
					lendingReachable: true,
				},
			)
		}
	}
	return out
}

// propertyViolations returns every property of the deficit policy this run
// broke, as sentences, or nothing for a policy that obeys them all.
//
// The two property groups below are independent of each other (one only
// applies when rule 6's lending arm is unreachable; the other runs on every
// shape), so they are split into their own functions rather than nested
// here — a mechanical extraction, not a behavior change.
func propertyViolations(sc simScenario) []string {
	result := runStarvationSimulation(sc)
	var bad []string

	// The fleet-wide ceiling, which is the whole point of asking.
	if result.peakTotal > sc.ceiling {
		bad = append(bad, fmt.Sprintf("the fleet ran %d panes at once against a ceiling of %d", result.peakTotal, sc.ceiling))
	}

	if !sc.lendingReachable {
		bad = append(bad, lendingUnreachableViolations(sc, result)...)
	}

	bad = append(bad, starvationViolations(sc, result)...)

	return bad
}

// lendingUnreachableViolations is propertyViolations's half that only
// applies on an all-ready shape, where rule 6's grant arm is unreachable:
// every grant here must have come from rule 5, i.e. from under share, and
// the consequence of that in terms of concurrency is that a domain can
// overshoot its share by at most one turn's budget, because it is only
// ever admitted from under share and a turn is capped.
//
// The bound below is measured against turnCapTable/wantTurnCap, an
// INDEPENDENT hardcoded oracle — deliberately not the production cap
// function this file's simulation runs under (see turnCapTable's own doc
// comment). Computing the bound with that same function would make a cap
// mutant move both sides together and self-cancel.
func lendingUnreachableViolations(sc simScenario, result simResult) []string {
	var bad []string
	if result.overShareGrants > 0 {
		bad = append(bad, fmt.Sprintf("%d grants went to a domain already at or over its share, with no idle domain to lend from", result.overShareGrants))
	}

	entitlement := float64(sc.ceiling) / float64(sc.domainCount)
	highestUnderShare := int(math.Ceil(entitlement)) - 1
	// A missing turnCapTable row is a FIXTURE defect, not a policy
	// violation, and must not travel the same channel as one: every string
	// this function returns is reported as a property Grant broke, so a
	// missing row would surface as a wrong-shaped "violation" that says
	// nothing about the policy. Panicking — the same choice askOrder makes
	// for its own impossible-shim state — fails loudly instead if a
	// scenarios() shape is ever added without a matching row.
	budget, ok := wantTurnCap(sc.ceiling, sc.domainCount)
	if !ok {
		panic(fmt.Sprintf("wantTurnCap has no row for ceiling=%d count=%d; turnCapTable has drifted out of coverage with scenarios()", sc.ceiling, sc.domainCount))
	}
	for domain, peak := range result.peakRunning {
		if peak > highestUnderShare+budget {
			bad = append(bad, fmt.Sprintf("d%d peaked at %d running, over the deficit rule's bound of %d (highest under-share count %d plus one turn's budget %d)",
				domain, peak, highestUnderShare+budget, highestUnderShare, budget))
		}
	}
	return bad
}

// starvationViolations checks two assertions on every shape rather than only
// the bead's: every domain's grant count non-zero, and min*4 >= max.
func starvationViolations(sc simScenario, result simResult) []string {
	var bad []string
	minCount, maxCount := result.grants[0], result.grants[0]
	for domain, count := range result.grants {
		if count == 0 {
			bad = append(bad, fmt.Sprintf("d%d was starved (0 grants over %d ticks): %v", domain, sc.ticks, result.grants))
		}
		if count < minCount {
			minCount = count
		}
		if count > maxCount {
			maxCount = count
		}
	}
	if minCount*4 < maxCount {
		bad = append(bad, fmt.Sprintf("starvation: min*4 (%d) < max (%d), counts=%v", minCount*4, maxCount, result.grants))
	}
	return bad
}

// simPane is one granted, not-yet-retired pane in the simulation.
type simPane struct {
	domain   int
	retireAt int
}

// simResult is what one simulation run observed: what each domain was
// granted in total, the highest concurrency each domain and the fleet
// reached, and how many grants went to a domain that was already at or over
// its share — the only ones rule 6's lending arm can produce.
type simResult struct {
	grants          []int
	peakRunning     []int
	peakTotal       int
	overShareGrants int
}

func (r *simResult) observe(running []int) {
	total := 0
	for domain, count := range running {
		total += count
		if count > r.peakRunning[domain] {
			r.peakRunning[domain] = count
		}
	}
	if total > r.peakTotal {
		r.peakTotal = total
	}
}

// runStarvationSimulation drives balance.Grant through sc.ticks admission
// decisions across sc.domainCount domains competing for sc.ceiling slots.
// askOrder supplies the ask order each rotation, from the real
// conductor.TurnOrder policy, and each ask is capped at
// conductor.TurnCap(sc.ceiling, sc.domainCount).
//
// A domain whose backlog reads ReadyNo is not ASKED — the conductor selects
// nothing for it, so there is nothing to spawn — but it is still passed to
// the policy in loads, since whether it wants a slot is exactly what the
// lending rule consults.
func runStarvationSimulation(sc simScenario) simResult {
	running := make([]int, sc.domainCount)
	result := simResult{grants: make([]int, sc.domainCount), peakRunning: make([]int, sc.domainCount)}
	lastGrantedAt := make([]int, sc.domainCount) // zero value: every domain starts at clock 0.
	var pending []simPane

	entitlement := float64(sc.ceiling) / float64(sc.domainCount)
	turnCap := conductor.TurnCap(sc.ceiling, sc.domainCount)
	sweep := 0
	tick := 0
	for tick < sc.ticks {
		asked := askOrder(sc.domainCount, lastGrantedAt, sweep)
		sweep++
		for _, d := range asked {
			if tick >= sc.ticks {
				return result
			}

			pending = retirePanes(pending, running, tick)

			loads := make([]balance.DomainLoad, sc.domainCount)
			for i := range loads {
				loads[i] = balance.DomainLoad{
					Domain:  domainName(i),
					Running: running[i],
					Ready:   sc.ready(i, tick, sc.domainCount),
				}
			}
			if loads[d].Ready == balance.ReadyNo {
				tick++
				continue
			}

			atOrOverShare := float64(running[d]) >= entitlement
			granted := balance.Grant(loads, domainName(d), sc.ceiling, turnCap)
			if granted > 0 {
				if atOrOverShare {
					result.overShareGrants++
				}
				running[d] += granted
				result.grants[d] += granted
				lastGrantedAt[d] = tick
				retireAt := tick + paneLifetime(sc, d)*sc.domainCount
				for i := 0; i < granted; i++ {
					pending = append(pending, simPane{domain: d, retireAt: retireAt})
				}
			}
			result.observe(running)
			tick++
		}
	}
	return result
}

// retirePanes drops every pane due at or before tick, decrementing its
// domain's running count, and returns the panes still in flight.
func retirePanes(pending []simPane, running []int, tick int) []simPane {
	retained := pending[:0]
	for _, p := range pending {
		if p.retireAt <= tick {
			running[p.domain]--
		} else {
			retained = append(retained, p)
		}
	}
	return retained
}

func domainName(index int) string {
	return fmt.Sprintf("d%d", index)
}

// askOrder is the index<->Registration shim: the simulation thinks in
// domain INDEXES, conductor.TurnOrder thinks in fleets.Registration plus a
// domain-keyed clock map, which is what the Conductor actually holds
// (order.go:162 passes c.grantedAt). The shim belongs here and not in the
// production signature — this bead's own constraint is behavior-preserving
// maintenance, and a signature change is a production change it forbids.
func askOrder(count int, lastGrantedAt []int, sweep int) []int {
	regs := make([]fleets.Registration, count)
	index := make(map[string]int, count)
	clocks := make(map[string]float64, count)
	// regs is built by indexing this slice, never by ranging a map:
	// TurnOrder's answer is a function of the registration scan's order,
	// and ranging a Go map here would make the simulation
	// non-deterministic.
	for i := range regs {
		regs[i] = fleets.Registration{Domain: domainName(i)}
		index[domainName(i)] = i
		clocks[domainName(i)] = float64(lastGrantedAt[i])
	}
	ordered := conductor.TurnOrder(regs, clocks, sweep)
	// LOAD-BEARING, do not delete as a redundant sanity check: without this,
	// a TurnOrder that DROPPED a registration would leave trailing
	// zero-valued entries in out below, silently duplicating domain index 0
	// rather than failing loudly, and one that returned MORE than count
	// would panic on the write below with an unhelpful out-of-range message
	// instead of naming the mismatch. TurnOrder is production code this
	// bead deliberately does not touch; if it ever stops returning exactly
	// len(regs) entries, this shim must say so by name rather than quietly
	// normalizing the defect away — that is precisely the failure mode
	// (a stand-in wearing the real function's name) this bead exists to
	// delete.
	if len(ordered) != count {
		panic(fmt.Sprintf("askOrder: conductor.TurnOrder(count=%d) returned %d entries, want %d", count, len(ordered), count))
	}
	out := make([]int, count)
	for i, r := range ordered {
		out[i] = index[r.Domain]
	}
	return out
}

// turnCapTable states, in literals, the per-turn cap each shape this file
// runs under. Deliberately NOT conductor.TurnCap: it is the oracle
// lendingUnreachableViolations's peak bound (reached through
// propertyViolations) is measured against, and an oracle that calls the
// code under test cannot fail.
//
// The rows are exactly the shapes scenarios() produces (ceiling=3 and
// ceiling=2*count for each of 5, 7, 8, 13).
var turnCapTable = []struct{ ceiling, count, want int }{
	{3, 5, 1}, {3, 7, 1}, {3, 8, 1}, {3, 13, 1},
	{10, 5, 2}, {14, 7, 2}, {16, 8, 2}, {26, 13, 2},
}

// wantTurnCap looks up turnCapTable for the given shape. ok is false when no
// row covers the shape, so a shape that gains a scenario without a matching
// row is loud rather than silently bounded at zero.
func wantTurnCap(ceiling, count int) (int, bool) {
	for _, row := range turnCapTable {
		if row.ceiling == ceiling && row.count == count {
			return row.want, true
		}
	}
	return 0, false
}
