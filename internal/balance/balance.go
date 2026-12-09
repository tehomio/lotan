// Package balance answers one question, purely: when it is a domain's turn,
// how many new panes may it start?
//
// One scheduler process serves several domains against a single fleet-wide
// pane ceiling, round-robining between them. Grant is the arithmetic answer
// to "when it's this domain's turn, how many new panes may it start?" —
// pure, no I/O, no clock: the conductor gathers the numbers (who's running
// what, who has ready work) and drives the rotation; this package only does
// the sums.
//
// The policy is deficit round-robin. Each domain is entitled to an equal
// share of the ceiling (ceiling / len(loads), deliberately float division —
// see below). A domain running under its entitlement may always take a free
// slot. A domain at or over its entitlement may ALSO take a free slot, but
// only by lending: only if no other domain is both under its own entitlement
// and plausibly wants the slot (ready != ReadyNo). That makes the policy
// work-conserving: a domain with nothing ready lends its unused share to
// whoever is busy, instead of the slot sitting idle.
//
// Starvation-freedom is NOT a property of this package, and reading the rule
// above as if it were is the mistake worth naming here. Grant never reads a
// clock, and its under-share rule is not capped at the entitlement — an
// under-share domain asked while the fleet is idle is granted
// min(budget, free), which is the whole ceiling. What stops one domain
// holding every slot forever is who gets ASKED first, because the domain
// asked first is the one that consumes the free slots, and that lives
// entirely in the conductor's turn order (longest-since-granted first, ties
// rotating) and its turn cap (a turn bounded by the domain's own equal share
// while other domains exist). The split is deliberate and its behaviour was
// measured against this shape, so moving the order or the cap into this
// package is a change of policy, not a tidy-up, and wants re-measuring. That conductor
// half lives in conductor.TurnOrder/conductor.TurnCap, and this package's own
// starvation simulation (starvation_test.go) drives them directly.
//
// Worked example (the acceptance-6 shape): ceiling 3, two domains A and B.
// Entitlement is 3 / 2 = 1.5 each — this is why the division must be float:
// integer division would floor both A's and B's entitlement to 1, and a
// domain running exactly 1 would then read as "at share" rather than
// "under" it, silently changing which domains can lend and reclaim.
//   - A running=3, B running=0, both ready: total running (3) already meets
//     the ceiling (3), so free <= 0 and grant is 0 for both, regardless of
//     share.
//   - A drops to running=2 (B still running=0, ready): free = 3-2 = 1 now.
//     grant(A): A running=2 >= entitlement 1.5, so A is at/over share. Is
//     anyone else under share and ready? B running=0 < 1.5 and ready is
//     true -> yes -> grant(A) == 0.
//     grant(B): B running=0 < entitlement 1.5, so B is under share ->
//     grant(B) == min(budget, free) == 1. B reclaims its share on its own
//     turn.
//
// Ties between two domains that are both under share and both want a slot
// are NOT resolved inside Grant, and this package holds no clock to resolve
// them with. The conductor's turn order breaks the tie by deciding whose
// turn comes first, keyed on the last time a domain was GRANTED a spawn,
// deliberately not the last time it was served, since every domain is served
// every rotation and a last-served key would be identical for everyone by
// the end of the first one. Grant only ever answers for the single domain
// named by serving and needs no tie-breaking logic of its own.
//
// Ready on DomainLoad has three states: ReadyYes (known ready work waiting),
// ReadyNo (known empty backlog), and ReadyUnknown (unknown — this domain has
// not been asked yet). ReadyUnknown MUST be treated exactly like ReadyYes
// everywhere it is consulted, which is why the lending check below is
// written as load.Ready != ReadyNo rather than a truthiness test on Ready or
// an equality test against ReadyYes: treating an unknown domain as if it had
// nothing ready would let it be lent past indefinitely — which the turn
// order above could not rescue it from, since lending is decided here and
// asking order cannot un-lend a slot already given away.
package balance

// Ready is the three-state readiness of a domain's backlog: known ready
// work, known empty backlog, or unknown because the domain has not been
// asked yet this rotation.
//
// The ZERO VALUE is ReadyUnknown, and that is load-bearing: an unknown
// reading MUST be treated exactly like ready everywhere it is consulted (see
// the package doc comment), so the default must be the ready reading, never
// the empty one. A DomainLoad built without setting Ready reads as ready, not
// as "nothing to do" — the same way a domain the conductor has not yet asked
// reads.
type Ready int

const (
	// ReadyUnknown is the unknown reading: this domain has not been asked whether
	// it has ready work. It is the zero value and MUST be treated exactly
	// like ReadyYes everywhere it is consulted.
	ReadyUnknown Ready = iota
	// ReadyYes is known ready work waiting.
	ReadyYes
	// ReadyNo is a known empty backlog. This is the only
	// state that may block another domain from lending its slot.
	ReadyNo
)

// DomainLoad is one domain's snapshot for a single Grant decision.
//
// Ready is ReadyYes (known ready work), ReadyNo (known empty backlog), or
// ReadyUnknown (unknown — MUST be treated as ready everywhere it is
// consulted; see the package doc comment). ReadyUnknown is the zero value,
// so a DomainLoad built without setting Ready reads as ready.
type DomainLoad struct {
	Domain  string
	Running int
	Ready   Ready
}

// Grant reports how many new spawns the domain named by serving may make
// this turn.
//
// Six rules, applied in order — see the package doc comment for the policy
// they implement:
//  1. budget <= 0 or ceiling <= 0 -> 0.
//  2. free = ceiling - sum(running); free <= 0 -> 0.
//  3. entitlement = ceiling / len(loads) (float division — deliberate, see
//     the package doc comment).
//  4. s = the load for serving; absent -> 0.
//  5. s.Running < entitlement -> min(budget, free).
//  6. Otherwise s is at/over share: lend the slot only if no OTHER domain is
//     both under its entitlement and plausibly ready (Ready != ReadyNo); if
//     one exists -> 0, else -> min(budget, free).
func Grant(loads []DomainLoad, serving string, ceiling, budget int) int {
	if budget <= 0 || ceiling <= 0 {
		return 0
	}
	if len(loads) == 0 {
		return 0
	}

	totalRunning := 0
	for _, load := range loads {
		totalRunning += load.Running
	}
	free := ceiling - totalRunning
	if free <= 0 {
		return 0
	}

	entitlement := float64(ceiling) / float64(len(loads))

	var s *DomainLoad
	for i := range loads {
		if loads[i].Domain == serving {
			s = &loads[i]
			break
		}
	}
	if s == nil {
		return 0
	}

	if float64(s.Running) < entitlement {
		return min(budget, free)
	}

	someoneElseOwed := false
	for _, load := range loads {
		if load.Domain != serving && float64(load.Running) < entitlement && load.Ready != ReadyNo {
			someoneElseOwed = true
			break
		}
	}
	if someoneElseOwed {
		return 0
	}
	return min(budget, free)
}
