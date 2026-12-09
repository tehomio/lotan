package scheduler

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/selection"
)

// The error shapes a claim or read can fail with. Each is errs-family AND
// transport where the real CLI's is, so the absorbed paths treat them alike.
var (
	errClaimAdopted = fmt.Errorf("%w (%w); landed: %w",
		errs.Beadsf("bd exited 1: dolt commit: invalid connection"), beads.ErrTransport, beads.ErrClaimAdopted)
	errClaimUnknown = fmt.Errorf("%w (%w)",
		errs.Beadsf("bd exited 1: invalid connection; claim outcome unknown"), beads.ErrTransport)
	errTrackerRead  = fmt.Errorf("%w (%w)", errs.Beadsf("bd show: i/o timeout"), beads.ErrTransport)
	errClaimRefused = errs.Beadsf("already claimed by bob")
)

const haltRow = "tracker transport error; no further claims this tick"

// claimRetryRig is a bare scheduler ready to run start / retryUnresolvedClaims,
// in the legacy selection mode. LEGACY: kept for the suite outside this file
// that still builds on it; the rows here use claimRetryDrainsRig.
func claimRetryRig(t *testing.T) (*Scheduler, *beads.Fake, *placer, *TickReport) {
	t.Helper()
	s, _, _ := newTestScheduler(t)
	worldDrainsConfig(&s.Config)
	s.Config.Worker.Command = []string{"pi"}
	s.Config.Worktree.Enabled = false
	s.Config.Guardrails.MaxSpawnsPerTick = 10
	return s, mustFakeBeads(t, s), singleTabPlacer(s, "2"), &TickReport{Domain: "rust"}
}

// claimRetryDrainsRig is claimRetryRig in drains mode, with one one-bead drain
// over each bead a row orphans (tevel-a1, tevel-a2) as the tick's drain
// resolution leaves them for the retry.
func claimRetryDrainsRig(t *testing.T) (*Scheduler, *beads.Fake, *placer, *TickReport) {
	t.Helper()
	s, fb, p, report := claimRetryRig(t)
	worldDrainsConfig(&s.Config)
	setTickDrains(s, selection.BeadScope("tevel-a1"), selection.BeadScope("tevel-a2"))
	return s, fb, p, report
}

// setTickDrains sets the drain entries the tick resolved (resolveTickScopes),
// which selectBatch reads, so a retry is judged without resolving them again.
func setTickDrains(s *Scheduler, scopes ...selection.FocusScope) {
	entries := make([]selection.DrainScope, 0, len(scopes))
	for _, scope := range scopes {
		entries = append(entries, selection.DrainScope{Scope: scope, Priority: 1})
	}
	s.tickDrains = &drainSet{entries: entries}
}

var retryFleet = Fleet{Selects: "rust", Owns: "rust"}

func a1() selection.Candidate { return candidateFor("tevel-a1") }

// orphan makes id an in_progress bead whose fresh record still passes
// selection when a one-bead drain (claimRetryDrainsRig) names it, with any extra labels.
func orphan(fb *beads.Fake, id string, extra ...any) {
	fb.Statuses[id] = beads.StatusInProgress
	fb.Records[id] = beads.Bead(id, id, beads.WithLabels(append([]any{}, extra...)))
}

// -- start -----------------------------------------------------------------

func TestClaimRereadStartAdoptsALandedClaim(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	fb.ClaimError, fb.ClaimLands = errClaimAdopted, true
	s.rememberUnresolved(a1(), "rust")

	ok, err := s.start(a1(), p, "rust", report)

	if err != nil || !ok {
		t.Fatalf("start = %v, %v, want true, nil", ok, err)
	}
	if findEvent(readJournal(t, s, "tevel-a1"), events.RunClaimed) == nil {
		t.Error("run.claimed was not journalled for the adopted claim")
	}
	if len(fb.Released) != 0 {
		t.Errorf("Released = %v, want none", fb.Released)
	}
	if !s.claimsHalted {
		t.Error("claimsHalted = false after a transport error")
	}
	if _, pending := s.unresolvedClaims["tevel-a1"]; pending {
		t.Error("an adopted claim stayed in unresolvedClaims")
	}
	want := []string{"tevel-a1: claim adopted after a tracker transport error: " + errClaimAdopted.Error(), "tevel-a1: " + haltRow}
	if !slices.Equal(report.Errors, want) {
		t.Errorf("Errors = %q, want %q", report.Errors, want)
	}
}

func TestClaimRereadStartRemembersAnUnknownOutcome(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	fb.ClaimError = errClaimUnknown

	ok, err := s.start(a1(), p, "rust", report)

	if err != nil || ok {
		t.Fatalf("start = %v, %v, want false, nil", ok, err)
	}
	want := []string{"tevel-a1: claim failed: " + errClaimUnknown.Error(), "tevel-a1: " + haltRow}
	if !slices.Equal(report.Errors, want) {
		t.Errorf("Errors = %q, want %q", report.Errors, want)
	}
	if entry, pending := s.unresolvedClaims["tevel-a1"]; !pending || entry.domain != "rust" {
		t.Errorf("unresolvedClaims = %v, want tevel-a1 remembered under domain rust", s.unresolvedClaims)
	}
	if !s.claimsHalted || len(fb.Released) != 0 {
		t.Errorf("claimsHalted = %v Released = %v, want halted and nothing released", s.claimsHalted, fb.Released)
	}
	if _, err := s.Store.LoadRun("tevel-a1"); err == nil {
		if findEvent(readJournal(t, s, "tevel-a1"), events.RunClaimed) != nil {
			t.Error("run.claimed journalled for an unresolved claim")
		}
	}
}

func TestClaimRereadStartLeavesABeadAlreadyHeldWhenSelected(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	fb.ClaimError = errClaimAdopted
	candidate := a1()
	candidate.Status = beads.StatusInProgress

	ok, err := s.start(candidate, p, "rust", report)

	if err != nil || ok {
		t.Fatalf("start = %v, %v, want false, nil", ok, err)
	}
	if !strings.Contains(report.Errors[0], "already in_progress when selected") {
		t.Errorf("Errors[0] = %q, want the already-held note", report.Errors[0])
	}
	if _, pending := s.unresolvedClaims["tevel-a1"]; pending || !s.claimsHalted || len(fb.Released) != 0 {
		t.Errorf("pending=%v halted=%v released=%v, want not pending, halted, none released",
			pending, s.claimsHalted, fb.Released)
	}
}

func TestClaimRereadStartDoesNothingWhileHalted(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	s.claimsHalted = true

	ok, err := s.start(a1(), p, "rust", report)

	if err != nil || ok || len(fb.ClaimCalls) != 0 || len(report.Errors)+len(report.Rejections) != 0 {
		t.Errorf("ok=%v err=%v calls=%v rows=%v/%v, want a silent no-op", ok, err, fb.ClaimCalls, report.Errors, report.Rejections)
	}
}

func TestClaimRereadStartForgetsAnEntryOnARefusal(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	fb.ClaimError = errClaimRefused
	s.rememberUnresolved(a1(), "rust")

	ok, err := s.start(a1(), p, "rust", report)

	if err != nil || ok {
		t.Fatalf("start = %v, %v", ok, err)
	}
	if _, pending := s.unresolvedClaims["tevel-a1"]; pending {
		t.Error("a refused claim stayed pending")
	}
	if s.claimsHalted {
		t.Error("a refusal is not a transport error and must not halt")
	}
}

// -- retryUnresolvedClaims -------------------------------------------------

func TestClaimRereadRetrySkipsOtherDomainsButProtectsTheirBeads(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	s.rememberUnresolved(a1(), "infra")

	started, _, skip, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

	if err != nil || started != 0 {
		t.Fatalf("started=%d err=%v", started, err)
	}
	if len(fb.ClaimCalls) != 0 {
		t.Errorf("ClaimCalls = %v, want none", fb.ClaimCalls)
	}
	if _, kept := s.unresolvedClaims["tevel-a1"]; !kept {
		t.Error("another domain's entry was dropped")
	}
	if _, ok := skip["tevel-a1"]; !ok {
		t.Errorf("skip = %v, want it to hold the other domain's bead", skip)
	}
}

func TestClaimRereadRetryDropsAClosedBead(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	fb.Statuses["tevel-a1"] = beads.StatusClosed
	s.rememberUnresolved(a1(), "rust")

	_, _, _, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

	if err != nil || len(fb.ClaimCalls) != 0 {
		t.Fatalf("err=%v claims=%v", err, fb.ClaimCalls)
	}
	if _, kept := s.unresolvedClaims["tevel-a1"]; kept {
		t.Error("closed bead stayed pending")
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "dropped") {
		t.Errorf("Errors = %q, want a dropped row", report.Errors)
	}
}

func TestClaimRereadRetryKeepsTheEntryAndHaltsWhenTheReadIsATransportError(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	fb.ShowErrors = map[string]error{"tevel-a1": errTrackerRead}
	s.rememberUnresolved(a1(), "rust")

	_, _, skip, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

	if err != nil || len(fb.ClaimCalls) != 0 {
		t.Fatalf("err=%v claims=%v", err, fb.ClaimCalls)
	}
	if _, kept := s.unresolvedClaims["tevel-a1"]; !kept {
		t.Error("entry forgotten although its outcome is still unknown")
	}
	if _, ok := skip["tevel-a1"]; !ok {
		t.Error("an unresolved bead must stay in skip")
	}
	if !s.claimsHalted || !slices.Contains(report.Errors, "tevel-a1: "+haltRow) {
		t.Errorf("halted=%v Errors=%q, want the halt row", s.claimsHalted, report.Errors)
	}
}

func TestClaimRereadRetryLeavesANeverLandedClaimToSelection(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t) // the fake shows it open
	s.rememberUnresolved(a1(), "rust")

	started, _, skip, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

	if err != nil || started != 0 || len(fb.ClaimCalls) != 0 {
		t.Fatalf("started=%d err=%v claims=%v, want no claim for an open bead", started, err, fb.ClaimCalls)
	}
	if _, kept := s.unresolvedClaims["tevel-a1"]; kept {
		t.Error("an open bead stayed pending")
	}
	if _, ok := skip["tevel-a1"]; ok {
		t.Error("an open bead stayed in skip, so selection could not see it")
	}
}

func TestClaimRereadRetryClaimsAnOrphanAndGuardsOnFreshLabels(t *testing.T) {
	t.Run("starts the orphan from the stored candidate", func(t *testing.T) {
		s, fb, p, report := claimRetryDrainsRig(t)
		s.Config.Worker.ResearchCommand = []string{"pi", "{bead}"}
		orphan(fb, "tevel-a1")
		candidate := a1()
		candidate.Workflow, candidate.Title = events.WorkflowResearch, "research: x"
		s.rememberUnresolved(candidate, "rust")

		started, _, _, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

		if err != nil || started != 1 || !slices.Equal(fb.ClaimCalls, []string{"tevel-a1"}) {
			t.Fatalf("started=%d err=%v claims=%v errors=%q, want the orphan claimed once", started, err, fb.ClaimCalls, report.Errors)
		}
		claimed := findEvent(readJournal(t, s, "tevel-a1"), events.RunClaimed)
		if claimed == nil || claimed.Data["title"] != "research: x" || claimed.Data[events.RunClaimedWorkflowKey] != events.WorkflowResearch {
			t.Errorf("run.claimed = %+v, want the stored Title and Workflow kept", claimed)
		}
		if len(report.Errors) != 0 {
			t.Errorf("Errors = %q, want none: the stored candidate is not 'held when selected'", report.Errors)
		}
	})
	t.Run("a label added meanwhile blocks the claim", func(t *testing.T) {
		s, fb, p, report := claimRetryDrainsRig(t)
		s.Config.Guardrails.NeverUnattended = []string{"human-only"}
		orphan(fb, "tevel-a1", "human-only")
		s.rememberUnresolved(a1(), "rust") // stored candidate carries no label

		started, _, _, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

		if err != nil || started != 0 || len(fb.ClaimCalls) != 0 {
			t.Fatalf("started=%d err=%v claims=%v, want the fresh label to block", started, err, fb.ClaimCalls)
		}
		if len(report.Rejections) != 1 || !strings.Contains(report.Rejections[0]["reason"], "human-only") {
			t.Errorf("Rejections = %v, want the guardrail row", report.Rejections)
		}
		if _, kept := s.unresolvedClaims["tevel-a1"]; !kept {
			t.Error("a guardrail-held orphan must stay pending")
		}
	})
}

func TestClaimRereadRetryResolvesABeadThatAlreadyHasARun(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	s.rememberUnresolved(a1(), "rust")
	run := model.RunState{RunID: "tevel-a1", BeadID: "tevel-a1", Lifecycle: model.LifecycleRunning}
	if !run.Active() {
		t.Fatal("fixture: the run is not active")
	}
	board := model.Board{Runs: map[string]model.RunState{"tevel-a1": run}}

	_, _, skip, err := s.retryUnresolvedClaims(board, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

	if err != nil || len(fb.ClaimCalls) != 0 {
		t.Fatalf("err=%v claims=%v", err, fb.ClaimCalls)
	}
	if _, kept := s.unresolvedClaims["tevel-a1"]; kept {
		t.Error("a bead with a run stayed pending")
	}
	if _, ok := skip["tevel-a1"]; ok {
		t.Error("a resolved bead stayed in skip")
	}
}

// showCounter records every Show, so a test can prove which beads the claim
// phase re-read (a guard that stops the loop shows as a missing read).
type showCounter struct {
	*beads.Fake
	shows []string
}

func (c *showCounter) Show(id string) (beads.Record, error) {
	c.shows = append(c.shows, id)
	return c.Fake.Show(id)
}

func (c *showCounter) ShowBounded(id string) (beads.Record, error) {
	c.shows = append(c.shows, id)
	return c.Fake.ShowBounded(id)
}

// countShows swaps the rig's tracker for a showCounter over the same Fake.
func countShows(s *Scheduler, fb *beads.Fake) *showCounter {
	c := &showCounter{Fake: fb}
	s.Beads = c
	return c
}

// candidateFor is id as selection stored it: open when it was claimed.
func candidateFor(id string) selection.Candidate {
	return selection.Candidate{BeadID: id, Title: id, Status: beads.StatusOpen}
}

func TestClaimRereadRetryStopsTheLoopOnceHalted(t *testing.T) {
	t.Run("a transport-errored read halts before the next id is read", func(t *testing.T) {
		s, fb, p, report := claimRetryDrainsRig(t)
		fb.ShowErrors = map[string]error{"tevel-a1": errTrackerRead}
		orphan(fb, "tevel-a2")
		counter := countShows(s, fb)
		s.rememberUnresolved(candidateFor("tevel-a1"), "rust")
		s.rememberUnresolved(candidateFor("tevel-a2"), "rust")

		_, _, _, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

		if err != nil || !s.claimsHalted {
			t.Fatalf("err=%v halted=%v, want a halt and no error", err, s.claimsHalted)
		}
		if !slices.Equal(counter.shows, []string{"tevel-a1"}) || len(fb.ClaimCalls) != 0 {
			t.Errorf("shows=%v claims=%v, want only a1 read and nothing claimed", counter.shows, fb.ClaimCalls)
		}
		if len(s.unresolvedClaims) != 2 {
			t.Errorf("unresolvedClaims = %v, want both kept", s.unresolvedClaims)
		}
	})
	t.Run("an adopted claim halts before the next id is read", func(t *testing.T) {
		s, fb, p, report := claimRetryDrainsRig(t)
		fb.ClaimError, fb.ClaimLands = errClaimAdopted, true
		orphan(fb, "tevel-a1")
		orphan(fb, "tevel-a2")
		counter := countShows(s, fb)
		s.rememberUnresolved(candidateFor("tevel-a1"), "rust")
		s.rememberUnresolved(candidateFor("tevel-a2"), "rust")

		started, _, _, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

		if err != nil || started != 1 || !s.claimsHalted {
			t.Fatalf("started=%d err=%v halted=%v, want the adopted run started and a halt", started, err, s.claimsHalted)
		}
		if slices.Contains(counter.shows, "tevel-a2") || !slices.Equal(fb.ClaimCalls, []string{"tevel-a1"}) {
			t.Errorf("shows=%v claims=%v, want a2 neither read nor claimed", counter.shows, fb.ClaimCalls)
		}
		if _, kept := s.unresolvedClaims["tevel-a2"]; !kept {
			t.Error("a2 was forgotten without being tried")
		}
	})
}

func TestClaimRereadResearchDispatchStopsOnceHalted(t *testing.T) {
	w := researchDrainsWorld(t)
	w.addRequest("tevel-r2")
	w.Beads.ClaimError = errClaimUnknown
	counter := &showCounter{Fake: w.Beads}
	w.S.Beads = counter

	w.tick()

	if !slices.Equal(w.Beads.ClaimCalls, []string{researchBead}) {
		t.Errorf("ClaimCalls = %v, want exactly the first request's claim", w.Beads.ClaimCalls)
	}
	if slices.Contains(counter.shows, "tevel-r2") {
		t.Errorf("shows = %v, want no read for the second request", counter.shows)
	}
	if got := w.pendingResearch(); !slices.Equal(got, []string{researchBead, "tevel-r2"}) {
		t.Errorf("pending = %v, want both requests kept", got)
	}
}

func TestClaimRereadRetryDropsAMoleculeMember(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	orphan(fb, "tevel-a1")
	counter := countShows(s, fb)
	s.rememberUnresolved(a1(), "rust")
	board := model.Board{IgnoredBeads: []string{"tevel-a1"}}

	started, _, skip, err := s.retryUnresolvedClaims(board, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

	if err != nil || started != 0 || len(counter.shows) != 0 || len(fb.ClaimCalls) != 0 {
		t.Fatalf("started=%d err=%v shows=%v claims=%v, want no read and no claim", started, err, counter.shows, fb.ClaimCalls)
	}
	if _, kept := s.unresolvedClaims["tevel-a1"]; kept {
		t.Error("a molecule member stayed pending")
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "molecule member") {
		t.Errorf("Errors = %q, want the molecule-member row", report.Errors)
	}
	// Still in skip: the research pass must not claim a member either.
	if _, ok := skip["tevel-a1"]; !ok {
		t.Errorf("skip = %v, want the ignored bead kept out of the research pass", skip)
	}
}

func TestClaimRereadRetryHoldsAllOrphansUnderMemoryPressure(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	s.Config.Guardrails.MinMemoryAvailableMB = 1024
	s.MemoryProbe = func() *pressure.Snapshot { return admissionSnapshot(512) }
	orphan(fb, "tevel-a1")
	orphan(fb, "tevel-a2")
	counter := countShows(s, fb)
	s.rememberUnresolved(candidateFor("tevel-a1"), "rust")
	s.rememberUnresolved(candidateFor("tevel-a2"), "rust")
	want := pressure.HoldReason(admissionSnapshot(512), 1024, 0)

	started, _, _, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

	if err != nil || started != 0 || len(fb.ClaimCalls) != 0 {
		t.Fatalf("started=%d err=%v claims=%v, want the hold to claim nothing", started, err, fb.ClaimCalls)
	}
	if rows := rejectionRows(*report, "tevel-a1"); len(rows) != 1 || rows[0] != want {
		t.Errorf("a1 rejections = %q, want the memory hold %q", rows, want)
	}
	if !slices.Equal(counter.shows, []string{"tevel-a1"}) || len(report.Rejections) != 1 {
		t.Errorf("shows=%v rejections=%v, want the hold to end the loop (break), a2 untried", counter.shows, report.Rejections)
	}
	if len(s.unresolvedClaims) != 2 {
		t.Errorf("unresolvedClaims = %v, want both kept", s.unresolvedClaims)
	}
}

func TestClaimRereadRetryRespectsTheSpawnBudget(t *testing.T) {
	cases := []struct {
		name string
		max  int
		free int
	}{
		{"MaxSpawnsPerTick", 1, 5},
		{"free ramp", 10, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s, fb, p, report := claimRetryDrainsRig(t)
			s.Config.Guardrails.MaxSpawnsPerTick = tc.max
			orphan(fb, "tevel-a1")
			orphan(fb, "tevel-a2")
			counter := countShows(s, fb)
			s.rememberUnresolved(candidateFor("tevel-a1"), "rust")
			s.rememberUnresolved(candidateFor("tevel-a2"), "rust")

			started, freeLeft, skip, err := s.retryUnresolvedClaims(model.Board{}, p, tc.free, retryFleet, nil, &memoryGate{s: s}, report)

			if err != nil || started != 1 || freeLeft != tc.free-1 {
				t.Fatalf("started=%d free=%d err=%v, want exactly one start", started, freeLeft, err)
			}
			if !slices.Equal(fb.ClaimCalls, []string{"tevel-a1"}) || slices.Contains(counter.shows, "tevel-a2") {
				t.Errorf("claims=%v shows=%v, want a2 untouched", fb.ClaimCalls, counter.shows)
			}
			if _, kept := s.unresolvedClaims["tevel-a2"]; !kept {
				t.Error("a2 was forgotten")
			}
			if _, ok := skip["tevel-a2"]; !ok {
				t.Error("a2 left skip although still pending")
			}
		})
	}
}

func TestClaimRereadRetryReadErrorHandling(t *testing.T) {
	t.Run("a non-transport tracker error keeps the entry and goes on", func(t *testing.T) {
		s, fb, p, report := claimRetryDrainsRig(t)
		fb.ShowErrors = map[string]error{"tevel-a1": errs.Beadsf("boom")}
		orphan(fb, "tevel-a2")
		s.rememberUnresolved(candidateFor("tevel-a1"), "rust")
		s.rememberUnresolved(candidateFor("tevel-a2"), "rust")

		started, _, skip, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

		if err != nil || s.claimsHalted {
			t.Fatalf("err=%v halted=%v, want neither", err, s.claimsHalted)
		}
		if _, kept := s.unresolvedClaims["tevel-a1"]; !kept {
			t.Error("entry forgotten although its outcome is still unknown")
		}
		if _, ok := skip["tevel-a1"]; !ok {
			t.Error("an unresolved bead must stay in skip")
		}
		hit := false
		for _, e := range report.Errors {
			hit = hit || (strings.HasPrefix(e, "tevel-a1: could not re-read") && strings.Contains(e, "kept for the next tick") && strings.Contains(e, "boom"))
		}
		if !hit {
			t.Errorf("Errors = %q, want the could-not-re-read row", report.Errors)
		}
		if started != 1 || !slices.Equal(fb.ClaimCalls, []string{"tevel-a2"}) {
			t.Errorf("started=%d claims=%v, want the loop to go on to a2", started, fb.ClaimCalls)
		}
	})
	t.Run("a plain error propagates", func(t *testing.T) {
		s, fb, p, report := claimRetryDrainsRig(t)
		plain := errors.New("disk on fire")
		fb.ShowErrors = map[string]error{"tevel-a1": plain}
		orphan(fb, "tevel-a2")
		s.rememberUnresolved(candidateFor("tevel-a1"), "rust")
		s.rememberUnresolved(candidateFor("tevel-a2"), "rust")

		started, _, _, err := s.retryUnresolvedClaims(model.Board{}, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

		if !errors.Is(err, plain) || started != 0 || len(fb.ClaimCalls) != 0 {
			t.Errorf("err=%v started=%d claims=%v, want the plain error to fail the tick", err, started, fb.ClaimCalls)
		}
		if _, kept := s.unresolvedClaims["tevel-a1"]; !kept {
			t.Error("entry forgotten on a failed read")
		}
	})
}

// -- whole ticks ------------------------------------------------------------

func orphanedWorld(t *testing.T, ids ...string) *world {
	t.Helper()
	w := newDrainsWorld(t)
	for _, id := range ids {
		w.ready(append(w.Beads.ReadyBeads, drainBead(id, "bead "+id))...)
		w.Beads.Records[id] = drainBead(id, "bead "+id)
	}
	return w
}

func rejectionRows(report TickReport, bead string) []string {
	var out []string
	for _, row := range report.Rejections {
		if row["bead"] == bead {
			out = append(out, row["reason"])
		}
	}
	return out
}

// AC1: a claim that exits non-zero after committing is not left orphaned.
func TestClaimRereadTickAdoptsAnOrphanedClaimNextTick(t *testing.T) {
	w := orphanedWorld(t, "tevel-a1")
	w.Beads.ClaimError, w.Beads.ClaimLands = errClaimUnknown, true

	w.tick()

	if got, _ := w.Beads.StatusOf("tevel-a1"); got != beads.StatusInProgress {
		t.Fatalf("status = %q, want the landed claim in_progress", got)
	}
	if findEvent(w.journal("tevel-a1"), events.RunClaimed) != nil {
		t.Fatal("a run was journalled for an unresolved claim")
	}
	if len(w.Beads.Released) != 0 {
		t.Fatalf("Released = %v, want nothing released", w.Beads.Released)
	}

	w.Beads.ReadyBeads = nil // bd ready never offers an in_progress bead
	w.Beads.ClaimError, w.Beads.ClaimLands = nil, false
	report := w.tick()

	if findEvent(w.journal("tevel-a1"), events.RunClaimed) == nil {
		t.Error("the retry did not start the orphaned claim's run")
	}
	if !hasAction(report, SpawnedKind) {
		t.Errorf("Actions = %v, want a spawn", report.Actions)
	}
	if !slices.Equal(w.Beads.ClaimCalls, []string{"tevel-a1", "tevel-a1"}) {
		t.Errorf("ClaimCalls = %v, want the claim then its retry", w.Beads.ClaimCalls)
	}
	if len(w.S.unresolvedClaims) != 0 {
		t.Errorf("unresolvedClaims = %v, want empty", w.S.unresolvedClaims)
	}
}

func TestClaimRereadTickStopsClaimingAndLaterTickResumes(t *testing.T) {
	w := orphanedWorld(t, "tevel-a1", "tevel-a2")
	w.Beads.ClaimError = errClaimUnknown // never landed

	w.tick()

	if !slices.Equal(w.Beads.ClaimCalls, []string{"tevel-a1"}) {
		t.Fatalf("ClaimCalls = %v, want only the first claim: the latch stops the rest", w.Beads.ClaimCalls)
	}
	w.Beads.ClaimError = nil
	w.tick()

	// The never-landed bead is open, so the retry forgets it and selection
	// claims both: the latch reset with the tick.
	if !slices.Equal(w.Beads.ClaimCalls, []string{"tevel-a1", "tevel-a1", "tevel-a2"}) {
		t.Errorf("ClaimCalls = %v, want a1 re-claimed by selection, then a2", w.Beads.ClaimCalls)
	}
	if len(w.S.unresolvedClaims) != 0 {
		t.Errorf("unresolvedClaims = %v, want empty", w.S.unresolvedClaims)
	}
}

func TestClaimRereadTickDoesNotReportAPendingBeadAsHavingARun(t *testing.T) {
	w := orphanedWorld(t, "tevel-a1")
	w.Beads.ClaimError, w.Beads.ClaimLands = errClaimUnknown, true
	w.tick()
	w.Beads.ClaimError, w.Beads.ClaimLands = nil, false
	w.Beads.ShowErrors = map[string]error{"tevel-a1": errTrackerRead} // outcome still unknowable; the bead is still offered by bd ready

	report := w.tick()

	if rows := rejectionRows(report, "tevel-a1"); len(rows) != 0 {
		t.Errorf("rejections for the pending bead = %q, want none (it has no run)", rows)
	}
	if !slices.Equal(w.Beads.ClaimCalls, []string{"tevel-a1"}) {
		t.Errorf("ClaimCalls = %v, want no claim while the outcome is unreadable", w.Beads.ClaimCalls)
	}
	if _, kept := w.S.unresolvedClaims["tevel-a1"]; !kept {
		t.Error("entry forgotten although the re-read failed")
	}
	if !hasError(report, "tevel-a1: "+haltRow) {
		t.Errorf("Errors = %q, want the halt row", report.Errors)
	}
}

func TestClaimRereadTickForgetsARefusedRetry(t *testing.T) {
	w := orphanedWorld(t, "tevel-a1")
	w.Beads.ClaimError, w.Beads.ClaimLands = errClaimUnknown, true
	w.tick()
	w.Beads.ReadyBeads = nil
	w.Beads.ClaimError, w.Beads.ClaimLands = errClaimRefused, false

	report := w.tick()

	if len(w.S.unresolvedClaims) != 0 {
		t.Fatalf("unresolvedClaims = %v, want the refused retry forgotten", w.S.unresolvedClaims)
	}
	if hasError(report, haltRow) {
		t.Errorf("Errors = %q, a refusal is not a transport error", report.Errors)
	}
	w.Beads.ClaimError = nil
	w.tick()
	if !slices.Equal(w.Beads.ClaimCalls, []string{"tevel-a1", "tevel-a1"}) {
		t.Errorf("ClaimCalls = %v, want no further claim once forgotten", w.Beads.ClaimCalls)
	}
}

func TestClaimRereadTickResearchClaimLatchStopsSelection(t *testing.T) {
	w := researchDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "ordinary"))
	w.Beads.ClaimError = errClaimUnknown

	w.tick()

	if !slices.Equal(w.Beads.ClaimCalls, []string{researchBead}) {
		t.Errorf("ClaimCalls = %v, want only the research claim", w.Beads.ClaimCalls)
	}
	if got := w.pendingResearch(); !slices.Equal(got, []string{researchBead}) {
		t.Errorf("pending = %v, want the request kept", got)
	}
}

func TestClaimRereadTickResearchReadErrorStopsEveryClaim(t *testing.T) {
	w := researchDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "ordinary"))
	scripted(w).showErr[researchBead] = errTrackerRead

	report := w.tick()

	if len(w.Beads.ClaimCalls) != 0 {
		t.Errorf("ClaimCalls = %v, want none after the transport error", w.Beads.ClaimCalls)
	}
	if got := w.pendingResearch(); !slices.Equal(got, []string{researchBead}) {
		t.Errorf("pending = %v, want the request kept", got)
	}
	if !hasError(report, researchBead+": "+haltRow) {
		t.Errorf("Errors = %q, want the halt row against the research bead", report.Errors)
	}
}

func TestClaimRereadTickResearchRootsReadErrorStopsEveryClaim(t *testing.T) {
	w := researchDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "ordinary"))
	scripted(w).goalsErr = errTrackerRead

	report := w.tick()

	if len(w.Beads.ClaimCalls) != 0 || !hasError(report, "the Research roots: "+haltRow) {
		t.Errorf("ClaimCalls = %v Errors = %q, want no claim and the roots halt row", w.Beads.ClaimCalls, report.Errors)
	}
}

func TestClaimRereadTickUnfinishedListingTransportErrorStopsClaims(t *testing.T) {
	w := orphanedWorld(t, "tevel-a1")
	w.Beads.UnfinishedErr = errTrackerRead

	report := w.tick()

	if len(w.Beads.ClaimCalls) != 0 {
		t.Errorf("ClaimCalls = %v, want none", w.Beads.ClaimCalls)
	}
	n := 0
	for _, e := range report.Errors {
		if strings.HasSuffix(e, haltRow) {
			n++
		}
	}
	if n != 1 || !hasError(report, "the unfinished listing: "+haltRow) {
		t.Errorf("Errors = %q, want the listing halt row exactly once", report.Errors)
	}
}

func TestClaimRereadTickResearchRetryDispatchesTheRequest(t *testing.T) {
	w := researchDrainsWorld(t)
	w.Beads.ClaimError, w.Beads.ClaimLands = errClaimUnknown, true
	w.tick()
	if got := w.pendingResearch(); !slices.Equal(got, []string{researchBead}) {
		t.Fatalf("pending = %v, want the request kept after an unresolved claim", got)
	}
	w.Beads.ClaimError, w.Beads.ClaimLands = nil, false
	w.S.Config.Worker.ResearchCommand = []string{"agy"}
	if report := w.tick(); len(w.Beads.ClaimCalls) != 1 || !hasError(report, "research_command must start with pi") {
		t.Fatalf("invalid binding did not hold the retry: claims=%v errors=%v", w.Beads.ClaimCalls, report.Errors)
	}
	w.S.Config.Worker.ResearchCommand = researchCommand
	w.tick()

	if got := w.schedulerEvents(events.ResearchDispatched); len(got) != 1 {
		t.Errorf("research.dispatched = %d, want 1", len(got))
	}
	if got := w.pendingResearch(); len(got) != 0 {
		t.Errorf("pending = %v, want the request consumed", got)
	}
	if got := w.schedulerEvents(events.ResearchWithdrawn); len(got) != 0 {
		t.Errorf("research.withdrawn = %v, want none", got)
	}
	if !w.run(researchBead).IsResearch() {
		t.Error("the retry did not start a research run")
	}
}
