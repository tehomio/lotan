// Grant is pure deficit round-robin arithmetic, no fakes needed.
//
// Every case here is a direct call against DomainLoad/Grant; there is no I/O
// seam to fake because the package has none. Each test below is a direct
// call whose name states the behaviour it pins.
package balance

import "testing"

// TestSingleDomainGrantMatchesFreeSlotMath: with one domain in the
// rotation, grant is just min(budget, free) — the rotation-of-1 case must
// behave like today's plain free-slot math.
func TestSingleDomainGrantMatchesFreeSlotMath(t *testing.T) {
	loads := []DomainLoad{{Domain: "a", Running: 2, Ready: ReadyYes}}
	if got := Grant(loads, "a", 5, 10); got != 3 {
		t.Errorf("Grant() = %d, want 3", got)
	}
	if got := Grant(loads, "a", 5, 2); got != 2 {
		t.Errorf("Grant() = %d, want 2", got)
	}
	if got := Grant(loads, "a", 2, 10); got != 0 {
		t.Errorf("Grant() = %d, want 0", got)
	}
}

// TestAcceptanceSixOverShareDomainYieldsToReadyUnderShareDomain:
// A drops to running=2 (entitlement 1.5): A is now over share and B is under
// share and ready, so A must not be granted the freed slot.
func TestAcceptanceSixOverShareDomainYieldsToReadyUnderShareDomain(t *testing.T) {
	loads := []DomainLoad{
		{Domain: "a", Running: 2, Ready: ReadyYes},
		{Domain: "b", Running: 0, Ready: ReadyYes},
	}
	if got := Grant(loads, "a", 3, 1); got != 0 {
		t.Errorf("Grant(a) = %d, want 0", got)
	}
}

// TestOverShareDomainMayLendWhenTheOtherDomainIsNotReady: B is
// under share but ReadyNo (known empty backlog) — nobody is owed the slot,
// so over-share A may lend it.
func TestOverShareDomainMayLendWhenTheOtherDomainIsNotReady(t *testing.T) {
	loads := []DomainLoad{
		{Domain: "a", Running: 2, Ready: ReadyYes},
		{Domain: "b", Running: 0, Ready: ReadyNo},
	}
	if got := Grant(loads, "a", 3, 1); got != 1 {
		t.Errorf("Grant(a) = %d, want 1", got)
	}
}

// TestZeroValueDomainLoadReadsAsUnknownAndBlocksLending catches the mutant a
// `*bool` or plain `bool` Ready field would silently pass — a DomainLoad
// built without ever touching Ready must block lending exactly as ReadyYes does, because the zero value of Ready IS
// ReadyUnknown (see the package doc comment).
func TestZeroValueDomainLoadReadsAsUnknownAndBlocksLending(t *testing.T) {
	loads := []DomainLoad{
		{Domain: "a", Running: 2, Ready: ReadyYes},
		{Domain: "b", Running: 0}, // Ready left unset: zero value.
	}
	if got := Grant(loads, "a", 3, 1); got != 0 {
		t.Errorf("Grant(a) = %d, want 0 (zero-value Ready must block lending like ReadyYes)", got)
	}
}

// TestZeroOrNegativeBudgetGrantsNothing: a zero or negative budget grants
// nothing.
func TestZeroOrNegativeBudgetGrantsNothing(t *testing.T) {
	loads := []DomainLoad{{Domain: "a", Running: 0, Ready: ReadyYes}}
	if got := Grant(loads, "a", 5, 0); got != 0 {
		t.Errorf("Grant(budget=0) = %d, want 0", got)
	}
	if got := Grant(loads, "a", 5, -1); got != 0 {
		t.Errorf("Grant(budget=-1) = %d, want 0", got)
	}
}

// TestZeroOrNegativeCeilingGrantsNothing: a zero or negative ceiling grants
// nothing.
func TestZeroOrNegativeCeilingGrantsNothing(t *testing.T) {
	loads := []DomainLoad{{Domain: "a", Running: 0, Ready: ReadyYes}}
	if got := Grant(loads, "a", 0, 5); got != 0 {
		t.Errorf("Grant(ceiling=0) = %d, want 0", got)
	}
	if got := Grant(loads, "a", -1, 5); got != 0 {
		t.Errorf("Grant(ceiling=-1) = %d, want 0", got)
	}
}

// TestEmptyLoadsGrantsNothing: an empty load list grants nothing.
func TestEmptyLoadsGrantsNothing(t *testing.T) {
	if got := Grant(nil, "a", 5, 5); got != 0 {
		t.Errorf("Grant(nil loads) = %d, want 0", got)
	}
}

// TestServingDomainAbsentFromLoadsGrantsNothing: a serving domain with no
// entry in loads grants nothing.
func TestServingDomainAbsentFromLoadsGrantsNothing(t *testing.T) {
	loads := []DomainLoad{{Domain: "a", Running: 0, Ready: ReadyYes}}
	if got := Grant(loads, "z", 5, 5); got != 0 {
		t.Errorf("Grant(absent serving) = %d, want 0", got)
	}
}

// TestDomainExactlyAtEntitlementTakesTheLendingPathNotAutoGrant:
// ceiling=4, two domains -> entitlement is exactly 2.0. A running=2 sits ON
// the boundary and must NOT satisfy rule 5's strict < (auto-grant); it falls
// through to rule 6 (lending), where B is under share and ready blocks the
// loan, so Grant(a) == 0. <= in rule 5 would wrongly grant.
func TestDomainExactlyAtEntitlementTakesTheLendingPathNotAutoGrant(t *testing.T) {
	loads := []DomainLoad{
		{Domain: "a", Running: 2, Ready: ReadyYes},
		{Domain: "b", Running: 0, Ready: ReadyYes},
	}
	if got := Grant(loads, "a", 4, 1); got != 0 {
		t.Errorf("Grant(a) = %d, want 0", got)
	}
}

// TestOtherDomainExactlyAtEntitlementDoesNotBlockLending: the mirror of
// the above for rule 6's < on the OTHER domain. Three domains, ceiling=9 ->
// entitlement exactly 3. A running=3 (at share, takes rule 6). B running=3
// sits exactly ON the boundary and must NOT count as "owed" (<= would
// wrongly treat it as under share and block the loan). C running=2 is
// genuinely under share but ReadyNo, so it doesn't block either — isolating
// B as the only thing under test while still leaving a free slot
// (free = 9 - 8 = 1) for A to lend.
func TestOtherDomainExactlyAtEntitlementDoesNotBlockLending(t *testing.T) {
	loads := []DomainLoad{
		{Domain: "a", Running: 3, Ready: ReadyYes},
		{Domain: "b", Running: 3, Ready: ReadyYes},
		{Domain: "c", Running: 2, Ready: ReadyNo},
	}
	if got := Grant(loads, "a", 9, 1); got != 1 {
		t.Errorf("Grant(a) = %d, want 1", got)
	}
}

// TestRunningOneReadsAsUnderShareOnlyWithFloatDivision:
// ceiling=3, two domains -> entitlement is 1.5 under float division but
// would floor to 1 under integer division. A domain at running=1 is the one
// value where those two readings disagree: float division reads it as under
// share (1 < 1.5) and auto-grants; integer division would read it as AT
// share (1 < 1 is false) and fall through to lending, which B's readiness
// would then block. This pins the float reading.
func TestRunningOneReadsAsUnderShareOnlyWithFloatDivision(t *testing.T) {
	loads := []DomainLoad{
		{Domain: "a", Running: 1, Ready: ReadyYes},
		{Domain: "b", Running: 0, Ready: ReadyYes},
	}
	if got := Grant(loads, "a", 3, 1); got != 1 {
		t.Errorf("Grant(a) = %d, want 1", got)
	}
}

// TestOverProvisionedFleetGrantsZeroNotANegativeNumber:
// sum(running) > ceiling happens when the ceiling shrinks under
// already-running panes. Without the rule-2 free <= 0 guard this would
// compute free = ceiling - total < 0 and return min(budget, free) — a
// NEGATIVE grant a caller could try to spawn. Must clamp to exactly 0.
func TestOverProvisionedFleetGrantsZeroNotANegativeNumber(t *testing.T) {
	loads := []DomainLoad{{Domain: "a", Running: 9, Ready: ReadyYes}}
	if got := Grant(loads, "a", 5, 3); got != 0 {
		t.Errorf("Grant() = %d, want 0", got)
	}
}
