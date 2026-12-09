package conductor

import (
	"bytes"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
)

const staleDeadPID = 4242

func staleDeadSignal(pid int) error {
	if pid == staleDeadPID {
		return syscall.ESRCH
	}
	return nil
}

// staleRegister writes one source=loop registration with the given pid and pane.
func staleRegister(t *testing.T, cfg config.Config, domain, tab string, pane *string, pid *int) {
	t.Helper()
	now := events.FormatTS(events.Utcnow())
	if _, err := fleets.Register(cfg.StateDir, fleets.Registration{
		Domain: domain, TabBase: tab, HomePaneID: pane, Source: fleets.SourceLoop,
		LoopPID: pid, RegisteredAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("register %s: %v", domain, err)
	}
}

func staleFile(t *testing.T, cfg config.Config, domain string) []byte {
	t.Helper()
	p, err := fleets.RegistrationPath(cfg.StateDir, domain)
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %s: %v", p, err)
	}
	return b
}

func staleNotes(w *world, sub string) int {
	n := 0
	for _, note := range w.rec.notes {
		if strings.Contains(note, sub) {
			n++
		}
	}
	return n
}

func staleCount(served []string, domain string) int {
	n := 0
	for _, d := range served {
		if d == domain {
			n++
		}
	}
	return n
}

// staleWorld is an attached world with the fleet's loop registration stamped
// with pid on pane.
func staleWorld(t *testing.T, pane *string, pid *int, signal fleets.ProcessSignal) (*world, *Conductor) {
	t.Helper()
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Signal = signal
	staleRegister(t, cfg, testFleet, testTab, pane, pid)
	return w, cycleConductor(t, w)
}

func staleRotations(t *testing.T, c *Conductor, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		cycleRotate(t, c)
	}
}

func staleDeadRows(t *testing.T, pane *string) {
	dead := staleDeadPID
	w, c := staleWorld(t, pane, &dead, staleDeadSignal)
	before := staleFile(t, w.config, testFleet)
	staleRotations(t, c, 3)

	if served := w.rec.domainsServed(); len(served) != 0 {
		t.Errorf("served = %v, want nothing: the fleet's loop is gone", served)
	}
	if c.Services() != 3 {
		t.Errorf("services = %d, want 3 — a rotation serving nothing still costs a tick", c.Services())
	}
	if n := staleNotes(w, `not serving "`+testFleet+`"`); n != 1 {
		t.Errorf("stale notes = %d, want 1: %v", n, w.rec.notes)
	}
	if staleNotes(w, "pid 4242") != 1 {
		t.Errorf("note does not name pid 4242: %v", w.rec.notes)
	}
	if after := staleFile(t, w.config, testFleet); !bytes.Equal(before, after) {
		t.Errorf("%s.json changed:\nbefore %s\nafter  %s", testFleet, before, after)
	}
	if len(w.compactors[testFleet]) != 0 {
		t.Errorf("compactor built for the stale fleet: %v", w.compactors[testFleet])
	}
}

func TestStaleLoopRegistrationWithALivePaneIsNotServedAcrossThreeRotations(t *testing.T) {
	pane := cycleHomePane
	staleDeadRows(t, &pane)
}

func TestStaleLoopRegistrationWhosePaneIsGoneIsNeitherServedNorPaneCleared(t *testing.T) {
	pane := "terminal_999"
	staleDeadRows(t, &pane)
}

func TestLoopRegistrationWithoutPidIsServedAsBefore(t *testing.T) {
	pane := "terminal_999"
	w, c := staleWorld(t, &pane, nil, staleDeadSignal)
	staleRotations(t, c, 3)
	if staleCount(w.rec.domainsServed(), testFleet) != 3 {
		t.Errorf("served = %v, want the fleet 3 times", w.rec.domainsServed())
	}
	if staleNotes(w, "not serving") != 0 {
		t.Errorf("unexpected stale note: %v", w.rec.notes)
	}
	regs, _ := fleets.Scan(w.config.StateDir)
	for _, r := range regs {
		if r.Domain == testFleet && r.HomePaneID != nil {
			t.Errorf("pane not cleared: %v", *r.HomePaneID)
		}
	}
}

func TestLoopRegistrationWithALivePidIsServed(t *testing.T) {
	pid := os.Getpid()
	w, c := staleWorld(t, nil, &pid, fleets.KillSignal())
	cycleRotate(t, c)
	if staleCount(w.rec.domainsServed(), testFleet) != 1 {
		t.Errorf("served = %v, want the fleet", w.rec.domainsServed())
	}
	if staleNotes(w, "not serving") != 0 {
		t.Errorf("unexpected stale note: %v", w.rec.notes)
	}
}

func TestNilSignalServesEverything(t *testing.T) {
	dead := staleDeadPID
	w, c := staleWorld(t, nil, &dead, nil)
	cycleRotate(t, c)
	if staleCount(w.rec.domainsServed(), testFleet) != 1 {
		t.Errorf("served = %v, want the fleet", w.rec.domainsServed())
	}
	if staleNotes(w, "not serving") != 0 {
		t.Errorf("unexpected stale note: %v", w.rec.notes)
	}
}

func TestConductorsOwnStaleStampIsHealedNotDropped(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Signal = staleDeadSignal
	own := os.Getpid()
	now := events.FormatTS(events.Utcnow())
	pane := cycleHomePane
	self := fleets.Registration{
		Domain: testFleet, TabBase: testTab, Source: fleets.SourceLoop,
		HomePaneID: &pane, LoopPID: &own, RegisteredAt: now, UpdatedAt: now,
	}
	c := New(w.config, w.store, w.seams, false, false)
	if err := c.Startup(&self); err != nil {
		t.Fatalf("Startup: %v", err)
	}
	if err := c.ConductStart(); err != nil {
		t.Fatal(err)
	}
	dead := staleDeadPID
	staleRegister(t, cfg, testFleet, testTab, &pane, &dead)

	cycleRotate(t, c)

	if got := w.rec.domainsServed(); len(got) != 1 || got[0] != testFleet {
		t.Errorf("served = %v, want [%s]", got, testFleet)
	}
	regs, err := fleets.Scan(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range regs {
		if r.Domain == testFleet {
			found = true
			if r.LoopPID == nil || *r.LoopPID != own {
				t.Errorf("LoopPID not re-stamped to %d", own)
			}
		}
	}
	if !found {
		t.Errorf("the fleet is not registered: %v", regs)
	}
	if staleNotes(w, "not serving") != 0 {
		t.Errorf("own domain was noted as stale: %v", w.rec.notes)
	}
}

// The stale self stamp here names a DIFFERENT pane than self's — a dead
// sibling's, absent from the snapshot — so serving the scanned stamp would make
// reconcileLiveness clear the pane registerSelf just wrote back.
func TestOwnStaleStampWithASiblingsPaneIsServedThroughSelfsPane(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Signal = staleDeadSignal
	own := os.Getpid()
	now := events.FormatTS(events.Utcnow())
	pane := cycleHomePane
	self := fleets.Registration{
		Domain: testFleet, TabBase: testTab, Source: fleets.SourceLoop,
		HomePaneID: &pane, LoopPID: &own, RegisteredAt: now, UpdatedAt: now,
	}
	c := New(w.config, w.store, w.seams, false, false)
	if err := c.Startup(&self); err != nil {
		t.Fatalf("Startup: %v", err)
	}
	if err := c.ConductStart(); err != nil {
		t.Fatal(err)
	}
	dead := staleDeadPID
	siblingPane := "terminal_9999"
	staleRegister(t, cfg, testFleet, testTab, &siblingPane, &dead)

	cycleRotate(t, c)

	regs, err := fleets.Scan(cfg.StateDir)
	if err != nil {
		t.Fatal(err)
	}
	var stored *fleets.Registration
	for i := range regs {
		if regs[i].Domain == testFleet {
			stored = &regs[i]
		}
	}
	if stored == nil {
		t.Fatalf("the fleet is not registered: %v", regs)
	}
	if stored.HomePaneID == nil || *stored.HomePaneID != pane {
		t.Errorf("on-disk HomePaneID = %v, want %q", stored.HomePaneID, pane)
	}
	if stored.LoopPID == nil || *stored.LoopPID != own {
		t.Errorf("on-disk LoopPID = %v, want %d", stored.LoopPID, own)
	}
	built := w.compactors[testFleet]
	if len(built) == 0 {
		t.Fatalf("no compactor built: attempts %v", w.compactorAttempts)
	}
	if got := built[len(built)-1].homePaneID; got != pane {
		t.Errorf("served through pane %q, want self's %q", got, pane)
	}
	if got := w.rec.domainsServed(); len(got) != 1 || got[0] != testFleet {
		t.Errorf("served = %v, want [%s]", got, testFleet)
	}
}

func TestOwnStaleStampThatCannotBeReRegisteredIsNotedOncePerEpisode(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root ignores directory permissions")
	}
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Signal = staleDeadSignal
	own := os.Getpid()
	now := events.FormatTS(events.Utcnow())
	pane := cycleHomePane
	self := fleets.Registration{
		Domain: testFleet, TabBase: testTab, Source: fleets.SourceLoop,
		HomePaneID: &pane, LoopPID: &own, RegisteredAt: now, UpdatedAt: now,
	}
	c := New(w.config, w.store, w.seams, false, false)
	if err := c.Startup(&self); err != nil {
		t.Fatalf("Startup: %v", err)
	}
	if err := c.ConductStart(); err != nil {
		t.Fatal(err)
	}
	dead := staleDeadPID
	staleRegister(t, cfg, testFleet, testTab, &pane, &dead)
	dir := fleets.RegistryDir(cfg.StateDir)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })

	staleRotations(t, c, 2)

	if n := staleNotes(w, `could not re-register "`+testFleet+`"`); n != 1 {
		t.Errorf("re-register notes after two rotations = %d, want 1: %v", n, w.rec.notes)
	}
}

func TestStaleNoteIsSaidOncePerEpisode(t *testing.T) {
	dead := staleDeadPID
	w, c := staleWorld(t, nil, &dead, staleDeadSignal)
	staleRotations(t, c, 2)
	if n := staleNotes(w, `not serving "`+testFleet+`"`); n != 1 {
		t.Fatalf("notes after two rotations = %d, want 1", n)
	}
	p, _ := fleets.RegistrationPath(w.config.StateDir, testFleet)
	if err := os.Remove(p); err != nil {
		t.Fatal(err)
	}
	cycleRotate(t, c)
	staleRegister(t, w.config, testFleet, testTab, nil, &dead)
	cycleRotate(t, c)
	if n := staleNotes(w, `not serving "`+testFleet+`"`); n != 2 {
		t.Errorf("notes after a new episode = %d, want 2: %v", n, w.rec.notes)
	}
}

// A compactor built while the loop was live is forgotten when the loop dies, so
// the next live episode builds a fresh one rather than reusing the old entry.
func TestStaleLoopForgetsItsCompactorSoALaterLiveEpisodeBuildsANewOne(t *testing.T) {
	pane := cycleHomePane
	live := os.Getpid()
	dead := staleDeadPID
	w, c := staleWorld(t, &pane, &live, func(pid int) error {
		if pid == staleDeadPID {
			return syscall.ESRCH
		}
		return nil
	})
	staleRotations(t, c, 2)
	if got := len(w.compactors[testFleet]); got != 1 {
		t.Fatalf("compactors built while live = %d, want 1", got)
	}

	staleRegister(t, w.config, testFleet, testTab, &pane, &dead)
	staleRotations(t, c, 2)
	if _, held := c.compactors[testFleet]; held {
		t.Errorf("the stale fleet still holds a compactor")
	}

	staleRegister(t, w.config, testFleet, testTab, &pane, &live)
	cycleRotate(t, c)
	if got := len(w.compactors[testFleet]); got != 2 {
		t.Errorf("compactors built after the live episode resumed = %d, want 2", got)
	}
}
