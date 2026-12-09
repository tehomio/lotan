package conductor

import (
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/scheduler"
)

func registerSessionFleet(t *testing.T, cfg config.Config, session *string) {
	t.Helper()
	pane := cycleHomePane
	now := events.FormatTS(events.Utcnow())
	if _, err := fleets.Register(cfg.StateDir, fleets.Registration{
		Domain: testFleet, TabBase: testTab, HomePaneID: &pane,
		HomePaneSession: session, Source: fleets.SourceAttach,
		RegisteredAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
}

func foreignNotes(w *world) int {
	n := 0
	for _, note := range w.rec.notes {
		if strings.Contains(note, `"`+testFleet+`" is supervised from zellij session "B"`) {
			n++
		}
	}
	return n
}

func TestForeignSessionServedHeadlessOncePerEpisode(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Session = "A"
	registerSessionFleet(t, cfg, ptr("B"))
	c := cycleConductor(t, w)

	cycleRotate(t, c)
	cycleRotate(t, c)

	if len(w.compactors[testFleet]) != 0 {
		t.Errorf("compactors built = %d, want 0", len(w.compactors[testFleet]))
	}
	if got := w.rec.domainsServed(); !reflect.DeepEqual(got, []string{testFleet, testFleet}) {
		t.Errorf("domainsServed = %v, want the fleet served once per rotation", got)
	}
	stored, errs := fleets.Scan(cfg.StateDir)
	if len(errs) != 0 || len(stored) != 1 {
		t.Fatalf("scan = %v %v", stored, errs)
	}
	if stored[0].HomePaneID == nil || *stored[0].HomePaneID != cycleHomePane ||
		stored[0].HomePaneSession == nil || *stored[0].HomePaneSession != "B" {
		t.Errorf("stamp changed: %+v", stored[0])
	}
	if n := foreignNotes(w); n != 1 {
		t.Errorf("foreign notes = %d, want 1 (notes %v)", n, w.rec.notes)
	}
}

func TestForeignSessionPredicateCases(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bound   string
		session *string
	}{
		{"same session", "A", ptr("A")},
		{"legacy nil session", "A", nil},
		{"filter off", "", ptr("B")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cycleRepo(t)
			w := buildWorld(t, cfg, worldAttached())
			w.seams.Session = tc.bound
			registerSessionFleet(t, cfg, tc.session)
			cycleRotate(t, cycleConductor(t, w))
			if len(w.compactors[testFleet]) != 1 {
				t.Errorf("compactors built = %d, want 1", len(w.compactors[testFleet]))
			}
			if foreignNotes(w) != 0 {
				t.Errorf("unexpected foreign note: %v", w.rec.notes)
			}
		})
	}
}

func TestForeignSessionUnderBlindSnapshot(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Session = "A"
	inner := w.seams.MakeScheduler
	w.seams.MakeScheduler = func(
		c config.Config, probe func() *pressure.Snapshot, scopeMemory scheduler.ScopeMemoryFunc,
	) (Fleet, error) {
		fleet, err := inner(c, probe, scopeMemory)
		if err != nil {
			return nil, err
		}
		return cycleBlindFleet{Fleet: fleet, err: errors.New("gone")}, nil
	}
	registerSessionFleet(t, cfg, ptr("B"))
	cycleRotate(t, cycleConductor(t, w))

	if len(w.compactors[testFleet]) != 0 {
		t.Errorf("compactors built = %d, want 0", len(w.compactors[testFleet]))
	}
	stored, _ := fleets.Scan(cfg.StateDir)
	if len(stored) != 1 || stored[0].HomePaneID == nil || *stored[0].HomePaneID != cycleHomePane {
		t.Errorf("stamp not kept: %+v", stored)
	}
}

func TestForeignSessionDropsHeldCompactor(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Session = "A"
	registerSessionFleet(t, cfg, ptr("A"))
	c := cycleConductor(t, w)
	cycleRotate(t, c)
	if _, held := c.compactors[testFleet]; !held {
		t.Fatal("compactor not held after first rotation")
	}
	registerSessionFleet(t, cfg, ptr("B"))
	cycleRotate(t, c)
	if _, held := c.compactors[testFleet]; held {
		t.Error("compactor still held after flip to a foreign session")
	}
}

type sessionCtxFleet struct {
	Fleet
	ctxs *[]scheduler.FleetContext
}

func (f sessionCtxFleet) Tick(
	context *scheduler.FleetContext, spawnBudget *int,
) (scheduler.TickReport, error) {
	*f.ctxs = append(*f.ctxs, *context)
	return f.Fleet.Tick(context, spawnBudget)
}

// A foreign registration is served without a pane: its tick context carries no
// home pane (no home-tab retitle) and reserves no core for an attached tab.
func TestForeignSessionIsServedWithNoHomePane(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Session = "A"
	registerSessionFleet(t, cfg, ptr("B"))
	var ctxs []scheduler.FleetContext
	inner := w.seams.MakeScheduler
	w.seams.MakeScheduler = func(
		c config.Config, probe func() *pressure.Snapshot, scopeMemory scheduler.ScopeMemoryFunc,
	) (Fleet, error) {
		fleet, err := inner(c, probe, scopeMemory)
		if err != nil {
			return nil, err
		}
		return sessionCtxFleet{Fleet: fleet, ctxs: &ctxs}, nil
	}
	cycleRotate(t, cycleConductor(t, w))
	if len(ctxs) != 1 || ctxs[0].HomePaneID != nil || ctxs[0].ReserveExtra != 0 {
		t.Errorf("contexts = %+v, want one with nil HomePaneID and no reserved core", ctxs)
	}
}

// A paneless registration carrying a session stamp (hand-written: Register
// drops the session when there is no pane) is never foreign.
func TestForeignSessionPanelessStampIsNotForeign(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Session = "A"
	now := events.FormatTS(events.Utcnow())
	if _, err := fleets.Register(cfg.StateDir, fleets.Registration{
		Domain: testFleet, TabBase: testTab, Source: fleets.SourceServe,
		RegisteredAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("register: %v", err)
	}
	path, err := fleets.RegistrationPath(cfg.StateDir, testFleet)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	m["home_pane_session"] = "B"
	raw, _ = json.Marshal(m)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if stored, errs := fleets.Scan(cfg.StateDir); len(errs) != 0 || len(stored) != 1 ||
		stored[0].HomePaneSession == nil || stored[0].HomePaneID != nil {
		t.Fatalf("fixture not as intended: %+v %v", stored, errs)
	}
	cycleRotate(t, cycleConductor(t, w))
	if foreignNotes(w) != 0 {
		t.Errorf("paneless registration noted as foreign: %v", w.rec.notes)
	}
}

// foreign -> local -> foreign is two episodes, so two notes.
func TestForeignSessionNotesAgainOnANewEpisode(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Session = "A"
	c := cycleConductor(t, w)
	registerSessionFleet(t, cfg, ptr("B"))
	cycleRotate(t, c)
	registerSessionFleet(t, cfg, ptr("A"))
	cycleRotate(t, c)
	registerSessionFleet(t, cfg, ptr("B"))
	cycleRotate(t, c)
	if n := foreignNotes(w); n != 2 {
		t.Errorf("foreign notes = %d, want 2 (notes %v)", n, w.rec.notes)
	}
}

// A domain that deregisters and later re-attaches from a foreign session gets a
// fresh note: its episode ended with its registration.
func TestForeignSessionNoteForgottenWhenDomainDeregisters(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Session = "A"
	c := cycleConductor(t, w)
	registerSessionFleet(t, cfg, ptr("B"))
	cycleRotate(t, c)
	if n := foreignNotes(w); n != 1 {
		t.Fatalf("foreign notes = %d, want 1", n)
	}
	path, err := fleets.RegistrationPath(cfg.StateDir, testFleet)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	cycleRotate(t, c)
	if len(c.foreignNoted) != 0 {
		t.Errorf("foreignNoted = %v, want empty after deregistration", c.foreignNoted)
	}
	registerSessionFleet(t, cfg, ptr("B"))
	cycleRotate(t, c)
	if n := foreignNotes(w); n != 2 {
		t.Errorf("foreign notes = %d, want 2 (notes %v)", n, w.rec.notes)
	}
}

func unverifiedNotes(w *world) int {
	n := 0
	for _, note := range w.rec.notes {
		if strings.Contains(note, `"`+testFleet+`" has a home pane stamped with no zellij session`) {
			n++
		}
	}
	return n
}

// A no-session stamp seen by a session-bound conductor is still served with its
// pane (fail-open) but noted once per episode; a stamped or unbound one is not.
func TestUnverifiedSessionServedAndNotedOncePerEpisode(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Session = "A"
	registerSessionFleet(t, cfg, nil)
	c := cycleConductor(t, w)
	cycleRotate(t, c)
	cycleRotate(t, c)
	if len(w.compactors[testFleet]) != 1 {
		t.Errorf("compactors built = %d, want 1 (still served with its pane)", len(w.compactors[testFleet]))
	}
	if n := unverifiedNotes(w); n != 1 {
		t.Errorf("unverified notes = %d, want 1 (notes %v)", n, w.rec.notes)
	}
	registerSessionFleet(t, cfg, ptr("A"))
	cycleRotate(t, c)
	registerSessionFleet(t, cfg, nil)
	cycleRotate(t, c)
	if n := unverifiedNotes(w); n != 2 {
		t.Errorf("unverified notes = %d, want 2 after a new episode (notes %v)", n, w.rec.notes)
	}
}

func TestUnverifiedSessionNotNotedWhenStampedOrUnbound(t *testing.T) {
	for _, tc := range []struct {
		name    string
		bound   string
		session *string
	}{
		{"stamped same session", "A", ptr("A")},
		{"stamped foreign session", "A", ptr("B")},
		{"unbound conductor", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := cycleRepo(t)
			w := buildWorld(t, cfg, worldAttached())
			w.seams.Session = tc.bound
			registerSessionFleet(t, cfg, tc.session)
			cycleRotate(t, cycleConductor(t, w))
			if n := unverifiedNotes(w); n != 0 {
				t.Errorf("unverified notes = %d, want 0 (notes %v)", n, w.rec.notes)
			}
		})
	}
}

// A domain that deregisters drops its unverified episode with it.
func TestUnverifiedNoteForgottenWhenDomainDeregisters(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, worldAttached())
	w.seams.Session = "A"
	c := cycleConductor(t, w)
	registerSessionFleet(t, cfg, nil)
	cycleRotate(t, c)
	path, err := fleets.RegistrationPath(cfg.StateDir, testFleet)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	cycleRotate(t, c)
	if len(c.unverifiedNoted) != 0 {
		t.Errorf("unverifiedNoted = %v, want empty after deregistration", c.unverifiedNoted)
	}
}
