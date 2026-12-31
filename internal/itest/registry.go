//go:build integration || integration_live

// doc.go owns this package's doc comment; the blank line below keeps this
// header out of package-doc position.

package itest

import (
	"context"
	"fmt"
	"regexp"
	"runtime/debug"
	"strings"
	"sync"
	"testing"
	"time"
)

// MaxScenarioDuration is the Tier-1 per-scenario wall-clock ceiling and the
// default MaxDuration of every scenario. A binary built with -race gets
// RaceHeadroom times as long.
const MaxScenarioDuration = 15 * time.Second

// MaxLiveScenarioDuration is the ceiling for a Boundary "live" (Tier-2)
// scenario, which drives real external services (Dolt, Postgres, tmux,
// herdr-core, bwrap) and is not held to the Tier-1 PR budget.
const MaxLiveScenarioDuration = 5 * time.Minute

// RaceHeadroom multiplies a scenario's budget when the test binary was built
// with the race detector, which slows the suite's own code and every
// race-built lotan / lotan-server subprocess it starts.
const RaceHeadroom = 2

// MaxQuarantineDays is how far ahead a quarantine may expire.
const MaxQuarantineDays = 30

// Boundaries a Scenario may name (design.md §4.1); "live" is Tier 2.
var Boundaries = []string{"conductor", "hub", "supervisor", "isolation", "trust", "throttle", "live"}

// boundaryLive is the Tier-2 boundary, the one allowed a MaxDuration above
// MaxScenarioDuration.
const boundaryLive = "live"

// InvariantClasses are the prefixes an Invariant must start with, followed by
// ':' and a non-empty name (e.g. "resilience:hub-outage-nonfatal").
var InvariantClasses = []string{"wiring", "concurrency", "isolation", "resilience", "compat"}

// SpecRefPrefix is the directory every SpecRef points into.
const SpecRefPrefix = "openspec/specs/lotan/"

// Scenario is one integration journey's metadata. internal/itaudit reads the
// same literal from source, so keep Register calls' Scenario values literal.
type Scenario struct {
	// ID is unique across the suite: "IT-<SEAM>-<NN>".
	ID string
	// Boundary is one of Boundaries; it is required.
	Boundary string
	// SpecRefs are "openspec/specs/lotan/<path>/spec.md#<Requirement Title>".
	SpecRefs []string
	// Invariant is required when SpecRefs is empty: "<class>:<name>" with
	// class one of InvariantClasses.
	Invariant string
	// RegressionBead optionally names the bead whose regression this guards.
	RegressionBead string
	// MaxDuration is the scenario's wall-clock budget; zero means
	// MaxScenarioDuration. More than that is refused, except for Boundary
	// "live", which may ask for up to MaxLiveScenarioDuration.
	MaxDuration time.Duration
}

var (
	idPattern   = regexp.MustCompile(`^IT-[A-Z][A-Z0-9]*-[0-9]{2,}$`)
	beadPattern = regexp.MustCompile(`^lotan-[a-z0-9.]+$`)
	specPattern = regexp.MustCompile(`^` + regexp.QuoteMeta(SpecRefPrefix) + `[a-z0-9-]+(?:/[a-z0-9-]+)*/spec\.md#\S.*$`)

	registryMu sync.Mutex
	// registered maps a scenario ID to the test that first registered it.
	// The same test registering again (-count=N) is not a duplicate.
	registered = map[string]string{}
)

// raceEnabled reports whether this binary was built with -race.
var raceEnabled = sync.OnceValue(func() bool {
	bi, ok := debug.ReadBuildInfo()
	if !ok {
		return false
	}
	for _, s := range bi.Settings {
		if s.Key == "-race" {
			return s.Value == "true"
		}
	}
	return false
})

// RaceEnabled reports whether the running binary was built with -race.
func RaceEnabled() bool { return raceEnabled() }

// Budget is the wall-clock budget Register enforces for s: its MaxDuration
// (or MaxScenarioDuration), times RaceHeadroom under -race.
func Budget(s Scenario) time.Duration {
	d := s.MaxDuration
	if d == 0 {
		d = MaxScenarioDuration
	}
	if RaceEnabled() {
		d *= RaceHeadroom
	}
	return d
}

// Register validates s, claims its ID for t, and returns a context bounded by
// the scenario's budget (see Budget). A cleanup fails t when the scenario ran
// past that budget. Call t.Parallel() BEFORE Register: the clock starts here,
// and a paused parallel test would otherwise spend its budget waiting.
// For the same reason a scenario's subtests run sequentially: a parallel
// subtest sits in the -parallel queue behind every other top-level test, and
// that wait would be charged to the budget its parent's context carries.
//
// Register fails t (and stops it) on an invalid ID, a duplicate ID claimed by
// another test, a missing or malformed SpecRef/Invariant binding, an unknown
// missing or unknown Boundary, a malformed RegressionBead, or a MaxDuration
// that is negative or above the boundary's ceiling (MaxScenarioDuration, or
// MaxLiveScenarioDuration for "live").
func Register(t testing.TB, s Scenario) context.Context {
	t.Helper()
	if err := validate(s); err != nil {
		t.Fatalf("itest.Register(%q): %v", s.ID, err)
		return canceled()
	}
	registryMu.Lock()
	owner, taken := registered[s.ID]
	if !taken {
		registered[s.ID] = t.Name()
	}
	registryMu.Unlock()
	if taken && owner != t.Name() {
		t.Fatalf("itest.Register(%q): duplicate scenario ID, already registered by %s", s.ID, owner)
		return canceled()
	}

	budget := Budget(s)
	start := time.Now()
	ctx, cancel := context.WithTimeout(t.Context(), budget)
	t.Cleanup(func() {
		cancel()
		if elapsed := time.Since(start); elapsed > budget {
			t.Errorf("itest: scenario %s ran %s, over its %s budget", s.ID, elapsed.Round(time.Millisecond), budget)
		}
	})
	return ctx
}

func validate(s Scenario) error {
	if !idPattern.MatchString(s.ID) {
		return fmt.Errorf("ID %q must match %s", s.ID, idPattern)
	}
	if len(s.SpecRefs) == 0 && s.Invariant == "" {
		return fmt.Errorf("scenario binds neither SpecRefs nor an Invariant")
	}
	for _, ref := range s.SpecRefs {
		if !specPattern.MatchString(ref) {
			return fmt.Errorf("SpecRef %q must be %s<path>/spec.md#<Requirement Title>", ref, SpecRefPrefix)
		}
	}
	if s.Invariant != "" && !validInvariant(s.Invariant) {
		return fmt.Errorf("invariant %q must be <class>:<name> with class one of %v", s.Invariant, InvariantClasses)
	}
	if !contains(Boundaries, s.Boundary) {
		return fmt.Errorf("boundary %q must be one of %v", s.Boundary, Boundaries)
	}
	if s.RegressionBead != "" && !beadPattern.MatchString(s.RegressionBead) {
		return fmt.Errorf("RegressionBead %q must match %s", s.RegressionBead, beadPattern)
	}
	ceiling := MaxScenarioDuration
	if s.Boundary == boundaryLive {
		ceiling = MaxLiveScenarioDuration
	}
	if s.MaxDuration < 0 || s.MaxDuration > ceiling {
		return fmt.Errorf("MaxDuration %s must be within [0, %s] for boundary %q", s.MaxDuration, ceiling, s.Boundary)
	}
	return nil
}

func validInvariant(inv string) bool {
	class, name, ok := strings.Cut(inv, ":")
	return ok && strings.TrimSpace(name) != "" && contains(InvariantClasses, class)
}

func contains(set []string, v string) bool {
	for _, s := range set {
		if s == v {
			return true
		}
	}
	return false
}

// canceled is the context Register returns after failing a testing.TB whose
// Fatalf did not stop the goroutine; a real *testing.T never reaches it.
func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

// QuarantineSpec time-boxes a known-flaky scenario behind a bug bead.
type QuarantineSpec struct {
	// Bead is the bug bead tracking the flake ("lotan-...").
	Bead string
	// Expires is the last day (UTC, "YYYY-MM-DD") the quarantine skips.
	Expires string
	// Reason says why the scenario is quarantined.
	Reason string
}

// Quarantine skips t while q is in force — through the whole UTC day q.Expires
// names — and fails t closed with "quarantine expired" from the next day on,
// so a forgotten quarantine turns red instead of hiding a regression forever.
// A malformed spec (bead not lotan-*, Expires not YYYY-MM-DD or more than
// MaxQuarantineDays ahead, empty Reason) fails t too.
func Quarantine(t testing.TB, q QuarantineSpec) {
	t.Helper()
	if !beadPattern.MatchString(q.Bead) {
		t.Fatalf("itest.Quarantine: Bead %q must match %s", q.Bead, beadPattern)
		return
	}
	if strings.TrimSpace(q.Reason) == "" {
		t.Fatalf("itest.Quarantine(%s): Reason is required", q.Bead)
		return
	}
	day, err := time.Parse(time.DateOnly, q.Expires)
	if err != nil {
		t.Fatalf("itest.Quarantine(%s): Expires %q is not YYYY-MM-DD", q.Bead, q.Expires)
		return
	}
	now := time.Now().UTC()
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, time.UTC)
	switch {
	case today.After(day):
		t.Fatalf("itest: quarantine expired on %s (%s): %s — fix the scenario or renew the quarantine", q.Expires, q.Bead, q.Reason)
	case day.After(today.AddDate(0, 0, MaxQuarantineDays)):
		t.Fatalf("itest.Quarantine(%s): Expires %s is more than %d days ahead", q.Bead, q.Expires, MaxQuarantineDays)
	default:
		t.Skipf("itest: quarantined until %s (%s): %s", q.Expires, q.Bead, q.Reason)
	}
}
