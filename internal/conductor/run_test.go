// The run loop, the one-shot rotation and the follower: the election and
// promotion rows, the registration-on-the-way-in rows, plus the two conduct-level
// properties (the ceiling imposed once per conduct, the probe left alone) and
// [RotateOnce]'s own contract.
//
// NO TEST IN THIS FILE MAY CALL t.Parallel() — see harness_test.go's header.
//
// The three promotion rows turn on TIMING, which needs no extra harness
// capability: recorder.hooks fires on every Seams.Sleep, and Seams.Sleep is the
// very function election.TailReports polls through. So "the incumbent dies one
// poll into this invocation's follow" is one hook, deterministically, with no
// goroutine, no wall clock and nothing for -race to see. A hook that appends to
// the stream and THEN releases the lock is likewise the exact handover instant.
package conductor

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/journal"
)

// cycleRun is a Run with no fleet of its own, failing the test on error.
func cycleRun(t *testing.T, w *world, interval float64, maxTicks int) int {
	t.Helper()
	code, err := Run(w.config, w.store, w.seams, interval, maxTicks, false, false, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	return code
}

// cycleSelfRegistration is one invocation's own paneless `serve` fleet.
func cycleSelfRegistration(domain, tabBase string) *fleets.Registration {
	reg := startupSelfRegistration(domain, tabBase, nil, fleets.SourceServe)
	return &reg
}

// cycleHold takes the loop lock on behalf of an incumbent conductor and keeps
// it for the test's lifetime unless a row releases it by hand.
//
// The t.Cleanup below is what makes that sentence TRUE, and it is not
// housekeeping. An Election owns an *os.File, and os.File carries a runtime
// finalizer that closes the fd when the value becomes unreachable — and
// closing the fd releases the flock. Two rows here call cycleHold and discard
// the result ("an incumbent that never dies"), so the incumbent is garbage
// from the moment it is created: any GC during Run can quietly hand the lock
// to the very follower the row is asserting stays a follower, which surfaces
// as `schedulers built = 1, want none`.
//
// That makes it a load-shaped flake — it passed 20/20 locally and failed in
// CI under -race — so it reads as infrastructure noise rather than as this.
// Registering the cleanup fixes every call site at once, whether or not it
// binds the result: the closure holds the only reference that has to survive,
// and releasing by hand at test end beats leaving it to process exit.
//
// Do not "simplify" this to runtime.KeepAlive at the call sites. There are
// six of them, a seventh would be added without it, and the omission is
// invisible until CI is unlucky.
func cycleHold(t *testing.T, stateDir string) *election.Election {
	t.Helper()
	el, err := election.New(stateDir)
	if err != nil {
		t.Fatalf("election.New: %v", err)
	}
	held, err := el.TryAcquire()
	if err != nil || !held {
		t.Fatalf("incumbent could not take the lock: held=%v err=%v", held, err)
	}
	// Keeps el reachable until the test ends; a row that releases the lock by
	// hand first leaves this a no-op, which Release tolerates.
	t.Cleanup(func() { _ = el.Release() })
	return el
}

// cycleBoundSleeps caps how many times a row may reach the sleep seam, so a
// follower whose stop condition never becomes true FAILS rather than hangs.
//
// The follow loop is bounded by its stop() and by nothing else — no wall clock,
// no iteration count — so the natural mutant (a stop that never polls the
// election) turns every row here into an infinite poll and the whole package
// into a ten-minute test-binary timeout with no attribution. This makes that
// mutant fail in milliseconds, naming itself.
//
// Installed by reassigning w.seams.Sleep over the recorder's own, which is the
// established way to get a capability the frozen harness lacks.
func cycleBoundSleeps(t *testing.T, w *world, limit int) {
	t.Helper()
	inner := w.seams.Sleep
	w.seams.Sleep = func(seconds float64) {
		if len(w.rec.slept) >= limit {
			t.Fatalf("the sleep seam was reached %d times; the follow is not bounded by its stop condition", limit+1)
		}
		inner(seconds)
	}
}

// cycleAppendReport publishes one line onto a domain's fan-out stream, the way
// a conductor's own service does.
func cycleAppendReport(t *testing.T, cfg config.Config, domain, text string) {
	t.Helper()
	if err := election.AppendReport(
		ReportsStreamPath(cfg.StateDir, domain),
		map[string]any{"ts": "now", "domain": domain, "text": text, "report": map[string]any{}},
		election.DefaultMaxBytes,
	); err != nil {
		t.Fatalf("append report: %v", err)
	}
}

// -- conduct-level properties ------------------------------------------------

// TestCycleTheCeilingIsImposedOncePerConductNotOncePerRotation pins the
// property nothing else in this package owns: [Conductor.ConductStart] is
// deliberately NOT memoized, so being called once per conduct is the CALLER's
// contract, and this is that caller.
//
// Three rotations under one Run journal exactly one fleet.limits. The mutants
// it kills are ConductStart moved inside Rotate, and a beginConducting that
// does not carry `holding` forward — either one re-imposes the slice every
// thirty seconds and journals the same answer forever.
func TestCycleTheCeilingIsImposedOncePerConductNotOncePerRotation(t *testing.T) {
	cfg := cycleDerivedCeiling(cycleRepo(t), "2G", "8G")
	w := buildWorld(t, cfg, cycleInertPlatform())
	registerTestFleet(t, cfg, nil, fleets.SourceServe)

	cycleRun(t, w, 0.0, 3)

	if got := schedulerEvents(t, w.store, events.FleetLimits); len(got) != 1 {
		t.Errorf("fleet.limits records = %d, want exactly 1 across three rotations", len(got))
	}
	// And the three rotations really happened, so the count above is one out
	// of three rather than one out of one.
	if got := len(w.rec.domainsServed()); got != 3 {
		t.Errorf("services = %d, want 3", got)
	}
	if got := len(w.fleets); got != 1 {
		t.Errorf("schedulers built = %d, want 1 per conduct", got)
	}
}

// -- election and promotion --------------------------------------------------

// TestCycleAFollowerIsPromotedWithinOnePollAndLosesNoRun at engine level.
//
// A conductor already holds the lock and has reconciled a fleet — a claimed
// bead in a live pane. This invocation therefore starts as a FOLLOWER, tailing
// that fleet's report stream. When the holder dies (the lock comes free) it is
// promoted at the next poll, announces itself exactly as a fresh loop does, and
// its first rotation CONTINUES the run: not marked lost, not revived, and above
// all not claimed a second time.
func TestCycleAFollowerIsPromotedWithinOnePollAndLosesNoRun(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	cycleReady(t, &cfg, w, []beads.Record{cycleBead("tevel-a1")}...)

	// The incumbent: one lockless rotation, plus a held lock standing in for
	// the process that made it.
	incumbent := cycleHold(t, cfg.StateDir)
	cycleBoundSleeps(t, w, 4)
	if _, err := RotateOnce(cfg, w.store, w.seams, false, false); err != nil {
		t.Fatalf("RotateOnce: %v", err)
	}
	if got := w.beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Fatalf("incumbent claimed = %v, want [tevel-a1]", got)
	}
	paneBefore := allWorkerPanes(w.zellij)[0].PaneID
	w.rec.printed = nil

	// ...and then it dies, one poll into this invocation's follow.
	w.rec.hooks = append(w.rec.hooks, func() {
		if err := incumbent.Release(); err != nil {
			t.Errorf("incumbent release: %v", err)
		}
	})

	code, err := Run(
		cfg, w.store, w.seams, 0.0, 1, false, false, cycleSelfRegistration(testFleet, testTab),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	// It conducted after promotion — one rotation, one report.
	if got := w.rec.domainsServed(); len(got) != 1 || got[0] != testFleet {
		t.Errorf("domains served = %v, want [%s]", got, testFleet)
	}
	// A promotion is a new supervisor and says so, exactly as a fresh loop
	// does: once at startup, once on taking over.
	if got := schedulerEvents(t, w.store, events.SchedulerStarted); len(got) != 2 {
		t.Errorf("scheduler.started records = %d, want 2 (startup, then promotion)", len(got))
	}
	// And the incumbent's run was continued, not re-run.
	records, err := journal.Read(w.store.JournalPath("tevel-a1"))
	if err != nil {
		t.Fatalf("read tevel-a1 journal: %v", err)
	}
	for _, record := range records {
		if record.Event == events.RunLost || record.Event == events.RunRevived {
			t.Errorf("the promoted conductor %s the incumbent's run", record.Event)
		}
	}
	if got := w.beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("claimed = %v, want the one run, claimed once", got)
	}
	if got := allWorkerPanes(w.zellij)[0].PaneID; got != paneBefore {
		t.Errorf("pane = %q, want the incumbent's %q", got, paneBefore)
	}
}

// TestCycleAFollowerPrintsTheStreamItTailsAndCountsIt — the contract: the same
// command, the same output, the only difference being producing that stream
// versus consuming it.
//
// The mutant it kills is a follower that does not count what it prints: a
// bounded --max-ticks follower would never finish, and "one unit of work"
// would mean something different on each side of the election.
func TestCycleAFollowerPrintsTheStreamItTailsAndCountsIt(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	incumbent := cycleHold(t, cfg.StateDir) // an incumbent that never dies
	t.Cleanup(func() {
		if !t.Failed() {
			return
		}
		t.Logf(
			"follower diagnostics: incumbentHeld=%v domainsServed=%v fleets=%d spawns=%v slept=%v printed=%v",
			incumbent.Held(), w.rec.domainsServed(), len(w.fleets), w.zellij.Spawns, w.rec.slept, w.rec.printed,
		)
	})
	cycleBoundSleeps(t, w, 4)

	w.rec.hooks = append(w.rec.hooks, func() {
		for range 3 {
			runtime.GC()
		}
		cycleAppendReport(t, cfg, testFleet, "report:"+testFleet)
	})

	code, err := Run(
		cfg, w.store, w.seams, 0.0, 1, false, false, cycleSelfRegistration(testFleet, testTab),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	if got := w.rec.domainsServed(); len(got) != 1 || got[0] != testFleet {
		t.Errorf("domains served = %v, want [%s]", got, testFleet)
	}
	// A follower ticks nothing: no scheduler was ever built for it.
	if len(w.fleets) != 0 {
		t.Errorf("schedulers built = %d, want none", len(w.fleets))
	}
	if len(w.zellij.Spawns) != 0 {
		t.Errorf("spawns = %v, want none", w.zellij.Spawns)
	}
}

// TestCycleAFollowerPrintsTheDyingConductorsLastReportBeforePromoting — the
// handover moment: report appended, THEN the lock comes free.
//
// That is the ordinary way a conductor dies — it finishes a service, writes the
// report, the process ends — so the follower's next poll finds the bytes and a
// free lock at the same instant. A follower that honoured the free lock without
// draining first would be promoted having silently dropped the last thing the
// fleet said, and no later poll could recover it: it is the conductor by then,
// producing that stream rather than consuming it.
func TestCycleAFollowerPrintsTheDyingConductorsLastReportBeforePromoting(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	incumbent := cycleHold(t, cfg.StateDir)
	cycleBoundSleeps(t, w, 4)

	w.rec.hooks = append(w.rec.hooks, func() {
		cycleAppendReport(t, cfg, testFleet, "report:last words")
		if err := incumbent.Release(); err != nil {
			t.Errorf("incumbent release: %v", err)
		}
	})

	code, err := Run(
		cfg, w.store, w.seams, 0.0, 1, false, false, cycleSelfRegistration(testFleet, testTab),
	)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if code != 0 {
		t.Errorf("exit code = %d, want 0", code)
	}
	// Printed as a FOLLOWER — it counts as this invocation's one service, and
	// nothing was ticked, because the drain happens before the promotion.
	if got := w.rec.domainsServed(); len(got) != 1 || got[0] != "last words" {
		t.Errorf("domains served = %v, want [last words]", got)
	}
	if len(w.fleets) != 0 {
		t.Errorf("schedulers built = %d, want none", len(w.fleets))
	}
}

// TestCycleAFollowerScrubsTheTextItPrintsAndSurvivesAMissingOne covers the two
// halves of the emit line that a promotion row cannot see.
//
// The scrub is applied on the way OUT as well as in: the render that wrote a
// line is not necessarily the one this build ships. And reports.jsonl is a file
// anything running as this user can append to, so a payload with no `text` at
// all — or one whose text is not a string — must degrade rather than panic.
// The mutant it kills is a bare `payload["text"].(string)` type assertion,
// which panics the whole follower on one hand-appended line.
func TestCycleAFollowerScrubsTheTextItPrintsAndSurvivesAMissingOne(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	cycleHold(t, cfg.StateDir)
	cycleBoundSleeps(t, w, 6)

	path := ReportsStreamPath(cfg.StateDir, testFleet)
	w.rec.hooks = append(w.rec.hooks, func() {
		// An escape sequence a hostile or stale render could have left behind.
		if err := election.AppendReport(path, map[string]any{
			"domain": testFleet, "text": "before\x1b[31mafter", "report": map[string]any{},
		}, election.DefaultMaxBytes); err != nil {
			t.Errorf("append scrubbable report: %v", err)
		}
		// ...and a line with no text key at all.
		if err := election.AppendReport(path, map[string]any{
			"domain": testFleet, "report": map[string]any{},
		}, election.DefaultMaxBytes); err != nil {
			t.Errorf("append textless report: %v", err)
		}
	})

	if _, err := Run(
		cfg, w.store, w.seams, 0.0, 2, false, false, cycleSelfRegistration(testFleet, testTab),
	); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(w.rec.printed) != 2 {
		t.Fatalf("printed %d documents, want 2", len(w.rec.printed))
	}
	if strings.Contains(w.rec.printed[0].text, "\x1b") {
		t.Errorf("printed %q un-scrubbed", w.rec.printed[0].text)
	}
	if w.rec.printed[1].text != "" {
		t.Errorf("textless payload printed %q, want the empty string", w.rec.printed[1].text)
	}
}

// TestCycleAFollowerWithNoDomainOnlyWaits is [Conductor.Follow]'s empty-domain
// arm: a headless conductor that lost the race has no stream to tail.
//
// It cannot count services, so --max-ticks will not end it — which is why the
// row bounds the loop by releasing the lock on the first sleep instead. The
// mutant it kills is a follower that picks somebody else's stream to print, or
// one that counts a service it never performed and lets a bounded run "finish"
// having done nothing.
func TestCycleAFollowerWithNoDomainOnlyWaits(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	cycleAppendReport(t, cfg, testFleet, "report:not yours")
	incumbent := cycleHold(t, cfg.StateDir)
	cycleBoundSleeps(t, w, 6)

	w.rec.hooks = append(w.rec.hooks, func() {
		cycleAppendReport(t, cfg, testFleet, "report:still not yours")
		if err := incumbent.Release(); err != nil {
			t.Errorf("incumbent release: %v", err)
		}
	})

	// No self-registration, so this invocation has no domain of its own.
	if _, err := Run(cfg, w.store, w.seams, 7.0, 1, false, false, nil); err != nil {
		t.Fatalf("Run: %v", err)
	}

	if len(w.rec.slept) == 0 || w.rec.slept[0] != 7.0 {
		t.Fatalf("slept = %v, want the whole interval first — a domainless follower waits",
			w.rec.slept)
	}
	// One service, and it is the rotation after promotion, not a printed
	// report off a stream this process does not own.
	if got := w.rec.domainsServed(); len(got) != 1 || got[0] != testFleet {
		t.Errorf("domains served = %v, want the one conducted rotation", got)
	}
	if len(w.fleets) != 1 {
		t.Errorf("schedulers built = %d, want 1 — it was promoted and conducted", len(w.fleets))
	}
}

// -- RotateOnce --------------------------------------------------------------

// TestCycleRotateOnceTakesNoLockAndWritesNoSchedulerStarted pins both halves of
// RotateOnce's doc comment at once.
//
// The lock is held by the test for the whole call, standing in for a healthy
// running conductor — and the rotation happens anyway. That is the property:
// taking the lock here would either block behind a healthy conductor forever
// or, worse, silently make a hand-run `tick` a no-op on exactly the fleet an
// operator is trying to recover. And no scheduler.started, because this process
// is not a supervisor and must not close anybody's failure episode by claiming
// to be one.
func TestCycleRotateOnceTakesNoLockAndWritesNoSchedulerStarted(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	cycleReady(t, &cfg, w, []beads.Record{cycleBead("tevel-a1")}...)
	holder := cycleHold(t, cfg.StateDir)

	outcome, err := RotateOnce(cfg, w.store, w.seams, false, false)
	if err != nil {
		t.Fatalf("RotateOnce: %v", err)
	}

	if outcome.Code != 0 {
		t.Errorf("code = %d, want 0", outcome.Code)
	}
	if got := w.beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("claimed = %v; the rotation did not happen past the held lock", got)
	}
	if got := schedulerEvents(t, w.store, events.SchedulerStarted); len(got) != 0 {
		t.Errorf("scheduler.started records = %d, want none", len(got))
	}
	// The lock is still the test's: RotateOnce neither took it nor released it.
	if !holder.Held() {
		t.Error("the incumbent's lock was disturbed")
	}
	// Un-paced: no sleep seam call at all on this path.
	if len(w.rec.slept) != 0 {
		t.Errorf("slept = %v, want nothing — a one-shot tick does not pace", w.rec.slept)
	}
}

// TestCycleRotateOnceNamesOnlyTheOwnersWhoseServiceReturned is
// [RotationOutcome.HealthyOwners]' contract at the level that produces it.
//
// A service that THREW is swallowed and journalled scheduler.tick_failed, so
// the caller cannot tell a failing service from a healthy one by the exit code
// alone. Closing a failure episode needs the evidence a tick RETURNED.
//
// The mutant it kills is reading Rotate's error return instead of
// c.lastFailed: serve swallows a failure and hands back nil, so an outcome
// built off the error alone would name the fleet healthy while nothing of its
// was reconciled — the shape of PR #609's defect 1.
func TestCycleRotateOnceNamesOnlyTheOwnersWhoseServiceReturned(t *testing.T) {
	t.Run("a service that returned names its owner", func(t *testing.T) {
		cfg := cycleRepo(t)
		w := buildWorld(t, cfg)
		registerTestFleet(t, cfg, nil, fleets.SourceServe)

		outcome, err := RotateOnce(cfg, w.store, w.seams, false, false)
		if err != nil {
			t.Fatalf("RotateOnce: %v", err)
		}
		if outcome.Code != 0 {
			t.Errorf("code = %d, want 0", outcome.Code)
		}
		// The single fleet's ownership domain is empty: one healthy owner, "".
		if len(outcome.HealthyOwners) != 1 || outcome.HealthyOwners[0] != "" {
			t.Errorf("healthy owners = %q, want the single empty owner", outcome.HealthyOwners)
		}
	})
	t.Run("a service that threw names nobody", func(t *testing.T) {
		cfg := cycleRepo(t)
		w := buildWorld(t, cfg)
		registerTestFleet(t, cfg, nil, fleets.SourceServe)
		w.failing[testFleet] = true

		outcome, err := RotateOnce(cfg, w.store, w.seams, false, false)
		if err != nil {
			t.Fatalf("RotateOnce: %v", err)
		}
		if outcome.Code != 1 {
			t.Errorf("code = %d, want 1 — the service failed", outcome.Code)
		}
		if len(outcome.HealthyOwners) != 0 {
			t.Errorf("healthy owners = %v, want none", outcome.HealthyOwners)
		}
	})
}

// TestCycleRotateOnceNamesNobodyWhenTheRotationServedNothing is the other half
// of the same contract: a fleet this rotation never served is ABSENT rather
// than assumed healthy.
//
// Driven through a registration under another name rather than an empty
// registry, because that is the shape where a registration exists, is known,
// and is still not evidence of anything — an empty registry would also pass a
// HealthyOwners that simply listed every registration it saw.
func TestCycleRotateOnceNamesNobodyWhenTheRotationServedNothing(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerFleet(t, cfg, "agentic", "Agentic", nil, fleets.SourceServe)

	outcome, err := RotateOnce(cfg, w.store, w.seams, false, false)
	if err != nil {
		t.Fatalf("RotateOnce: %v", err)
	}

	if outcome.Code != 0 {
		t.Errorf("code = %d, want 0", outcome.Code)
	}
	if len(outcome.HealthyOwners) != 0 {
		t.Errorf("healthy owners = %v, want none", outcome.HealthyOwners)
	}
}

// TestCycleRotateOnceReportsScanAnomaliesWithoutTreatingThemAsFatal: a torn
// registration file is an anomaly, not a failure. It is reported and the
// readable fleet is still served.
func TestCycleRotateOnceReportsScanAnomaliesWithoutTreatingThemAsFatal(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	torn, err := fleets.RegistrationPath(cfg.StateDir, "beta")
	if err != nil {
		t.Fatalf("registration path: %v", err)
	}
	if err := os.WriteFile(torn, []byte("{ this is not json"), 0o644); err != nil {
		t.Fatalf("write torn registration: %v", err)
	}
	cycleReady(t, &cfg, w, []beads.Record{cycleBead("tevel-a1")}...)

	outcome, err := RotateOnce(cfg, w.store, w.seams, false, false)
	if err != nil {
		t.Fatalf("RotateOnce: %v; a torn existing file is an anomaly, not a fatal error", err)
	}

	if outcome.Code != 0 {
		t.Errorf("code = %d, want 0", outcome.Code)
	}
	if got := w.beads.Claimed; len(got) != 1 || got[0] != "tevel-a1" {
		t.Errorf("claimed = %v, want the readable fleet served", got)
	}
	found := false
	for _, note := range w.rec.notes {
		if strings.Contains(note, "beta.json") {
			found = true
		}
	}
	if !found {
		t.Errorf("notes = %v, want the anomaly reported", w.rec.notes)
	}
}

// -- registration, on the way in ---------------------------------------------

// TestCycleAPanelessSelfRegistrationNeverDetachesALiveTab: a `serve` for a
// fleet somebody is already watching from a tab must not evict that tab — the
// same non-clobber rule config materialization follows.
func TestCycleAPanelessSelfRegistrationNeverDetachesALiveTab(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	pane := cycleHomePane
	registerTestFleet(t, cfg, &pane, fleets.SourceAttach)

	if _, err := Run(
		cfg, w.store, w.seams, 0.0, 1, false, false, cycleSelfRegistration(testFleet, testTab),
	); err != nil {
		t.Fatalf("Run: %v", err)
	}

	stored, errs := fleets.Scan(cfg.StateDir)
	if len(errs) != 0 {
		t.Fatalf("scan errors = %v, want none", errs)
	}
	if len(stored) != 1 {
		t.Fatalf("registry = %+v, want one registration", stored)
	}
	if stored[0].HomePaneID == nil || *stored[0].HomePaneID != pane {
		t.Errorf("home pane = %v, want the watcher's %q", stored[0].HomePaneID, pane)
	}
	if stored[0].Source != fleets.SourceAttach {
		t.Errorf("source = %q, want %q", stored[0].Source, fleets.SourceAttach)
	}
}

// TestCycleAnUnknownSelfRegistrationIsCreatedBeforeAnythingStampsIt: restamping
// a pane refuses a domain with no file rather than inventing the rest of a
// record from a pane id, so the conductor registers first — and says nothing on
// the notify channel, because nothing went wrong.
func TestCycleAnUnknownSelfRegistrationIsCreatedBeforeAnythingStampsIt(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	pane := cycleHomePane
	reg := startupSelfRegistration(testFleet, testTab, &pane, fleets.SourceLoop)

	if _, err := Run(cfg, w.store, w.seams, 0.0, 1, false, false, &reg); err != nil {
		t.Fatalf("Run: %v", err)
	}

	stored, errs := fleets.Scan(cfg.StateDir)
	if len(errs) != 0 {
		t.Fatalf("scan errors = %v, want none", errs)
	}
	if len(stored) != 1 {
		t.Fatalf("registry = %+v, want one registration", stored)
	}
	if stored[0].Domain != testFleet || stored[0].Source != fleets.SourceLoop ||
		stored[0].HomePaneID == nil || *stored[0].HomePaneID != pane {
		t.Errorf("stored = %+v, want (%s, %q, %q)", stored[0], testFleet, pane, fleets.SourceLoop)
	}
	if len(w.rec.notes) != 0 {
		t.Errorf("notes = %v, want none", w.rec.notes)
	}
}

// -- Run's own error paths ---------------------------------------------------

// TestCycleRunPropagatesAConductStartFailure pins the one thing a conductor
// cannot degrade past: it could not build the scheduler it serves every fleet
// through.
//
// The mutant it kills is a Run that swallows beginConducting's error and loops:
// TryAcquire would keep succeeding, ConductStart would keep failing, and the
// process would spin at full speed reconciling nothing, which is the exact
// outcome every fail-fast in this package exists to prevent.
func TestCycleRunPropagatesAConductStartFailure(t *testing.T) {
	cfg := cycleRepo(t)
	refusal := errors.New("no terminal to build a scheduler over")
	w := buildWorld(t, cfg, worldSchedulerFails(refusal))
	registerTestFleet(t, cfg, nil, fleets.SourceServe)

	code, err := Run(cfg, w.store, w.seams, 0.0, 1, false, false, nil)

	if !errors.Is(err, refusal) {
		t.Fatalf("Run() error = %v, want the seam's refusal", err)
	}
	if code != 0 {
		t.Errorf("code = %d, want 0 alongside the error", code)
	}
}

// TestCycleRunAnnouncesOnceWhenItNeverLosesTheRace is beginConducting's
// `promoted` half from the other side: the FIRST acquisition must not announce,
// because Startup already did.
//
// The mutant it kills is announcing on every take-over including the first —
// two scheduler.started records for one process, misreporting a handover that
// never happened and closing every domain's episode twice.
func TestCycleRunAnnouncesOnceWhenItNeverLosesTheRace(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)

	cycleRun(t, w, 0.0, 2)

	if got := schedulerEvents(t, w.store, events.SchedulerStarted); len(got) != 1 {
		t.Errorf("scheduler.started records = %d, want 1 (startup only)", len(got))
	}
}

// TestCycleRunIsFatalWhenStartupFails pins Run's FIRST statement, and it is not
// covered by the ConductStart row above: that one fails at the seam, three
// statements later and inside the loop, where this one fails before the
// election object even exists.
//
// [Conductor.Startup]'s fatal condition is a registry that cannot be written,
// and there is nothing to reconcile then — a conductor that carried on would
// rotate over a registry that does not describe the fleet, forever, while its
// pane looks alive.
//
// The mutant it kills is `_ = c.Startup(selfRegistration)`, i.e. deleting the
// `return 0, err`. Nothing else in the package sees it: every other row's
// Startup succeeds, so the whole suite stays green while a doomed conductor
// spins.
//
// The registry is made unwritable by a path component longer than NAME_MAX,
// which the kernel refuses for every user (a chmod fixture would pass nothing
// as root).
func TestCycleRunIsFatalWhenStartupFails(t *testing.T) {
	cfg := cycleRepo(t)
	cfg.StateDir = filepath.Join(cfg.StateDir, strings.Repeat("x", 300))
	w := buildWorld(t, cfg)

	code, err := Run(cfg, w.store, w.seams, 0.0, 1, false, false, cycleSelfRegistration(testFleet, testTab))

	if err == nil {
		t.Fatal("Run() error = nil; a registry that cannot be written must abort the run")
	}
	if code != 0 {
		t.Errorf("code = %d, want 0 alongside the error", code)
	}
	// It died at the first statement: no scheduler, no rotation, and — the
	// half that separates this from a Startup that merely reported — nothing
	// reconciled and no announcement.
	if len(w.fleets) != 0 {
		t.Errorf("schedulers built = %d, want none", len(w.fleets))
	}
	if len(w.beads.Claimed) != 0 {
		t.Errorf("claimed = %v; nothing may be reconciled past a fatal startup", w.beads.Claimed)
	}
}

// TestCycleRunsExitCodeIsOneWhenTheLastServiceOfADomainFailed is Run's central
// claim, and until now no row drove Run to a non-zero code at all — only
// RotateOnce did, through outcome.Code.
//
// One fleet, one rotation, one thrown tick. That is well under
// health.UnhealedTickLimit (3), so the failure is SWALLOWED — serve returns
// (0, nil) and Rotate returns nil — which is exactly the shape that makes the
// exit code the only channel left: the conductor completed its --max-ticks
// worth of work and still has nothing reconciled to show for it.
//
// The mutant it kills is `return 0, nil` at the end of Run. For a single fleet
// this IS the exit code a `loop` has always given, so a conductor that always
// reported success would silently break every caller that branches on it.
func TestCycleRunsExitCodeIsOneWhenTheLastServiceOfADomainFailed(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	w.failing[testFleet] = true

	code, err := Run(cfg, w.store, w.seams, 0.0, 1, false, false, nil)
	if err != nil {
		t.Fatalf("Run: %v; one failure is far short of the fail-fast", err)
	}

	if code != 1 {
		t.Errorf("code = %d, want 1 — the last service of alpha failed", code)
	}
	// The rotation really happened and really failed: one document, and it is
	// the failure render rather than a report.
	if len(w.rec.printed) != 1 {
		t.Fatalf("printed %d documents, want 1", len(w.rec.printed))
	}
	if !strings.Contains(w.rec.printed[0].text, "TICK FAILED") {
		t.Errorf("printed %q, want the failure document", w.rec.printed[0].text)
	}
}

// TestCycleRunsExitCodeIsZeroWhenADomainRecovered is the other side of the same
// bit, and it is what stops the row above from passing for a Run hardwired to
// 1: the code tracks the LAST service of each domain, not whether anything ever
// failed.
func TestCycleRunsExitCodeIsZeroWhenADomainRecovered(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	w.failing[testFleet] = true
	// The second rotation succeeds: the hook clears the failure between them.
	w.rec.hooks = append(w.rec.hooks, func() { delete(w.failing, testFleet) })

	code, err := Run(cfg, w.store, w.seams, 0.0, 2, false, false, nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}

	if code != 0 {
		t.Errorf("code = %d, want 0 — alpha's LAST service returned", code)
	}
	if len(w.rec.printed) != 2 {
		t.Errorf("printed %d documents, want 2", len(w.rec.printed))
	}
}
