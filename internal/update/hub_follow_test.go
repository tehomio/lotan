package update

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/lifecycleconfig"
)

// Order up: no loop updates until every loop on the host finished its work;
// one updater installs the pinned version once; the host setting is written
// only after every loop restarted onto the new binary, and only then do the
// loops take work again; the supervisor restarts last, once.
func TestFollowOrderUp(t *testing.T) {
	h := newFakeHost(t)
	home := h.repoHome("k1")
	drainA, drainB := &fakeDrain{}, &fakeDrain{busy: true}
	a := h.follower(101, FollowLoop, "1.2.0", "o/r", home, drainA)
	b := h.follower(102, FollowLoop, "1.2.0", "o/r", home, drainB)
	sup := h.follower(103, FollowSupervisor, "1.2.0", "", "", nil)

	target := FleetTarget{Version: "1.3.0", Generation: 7, Settings: []HostSetting{
		{Key: "acceptance.mode", Value: "off", Repo: "o/r", MinVersion: "1.3.0"},
	}}
	if err := a.Offer(target); err != nil {
		t.Fatalf("offer: %v", err)
	}
	for range 3 {
		a.Step()
		b.Step()
		if sup.Step() {
			t.Fatal("the supervisor restarted before its loops")
		}
	}
	if drainA.reason == "" || drainB.reason == "" {
		t.Fatalf("loops not draining: %q %q", drainA.reason, drainB.reason)
	}
	if len(h.applied) != 0 {
		t.Fatalf("updated while loop b still had work: %+v", h.applied)
	}

	drainB.busy = false
	for range 2 {
		a.Step()
		b.Step()
	}
	if len(h.applied) != 1 || h.applied[0].Version != "1.3.0" {
		t.Fatalf("applied = %+v, want one pinned 1.3.0 update", h.applied)
	}

	// Loop a restarts onto 1.3.0; b has not yet.
	a = h.follower(101, FollowLoop, "1.3.0", "o/r", home, drainA)
	a.Step()
	b.Step()
	if got := lifecycle(t, home); got != "" {
		t.Fatalf("setting written before every loop ran the new binary:\n%s", got)
	}
	if drainA.reason == "" {
		t.Fatal("loop a took work before the host settled")
	}
	if sup.Step() {
		t.Fatal("the supervisor restarted before every loop ran the target")
	}

	b = h.follower(102, FollowLoop, "1.3.0", "o/r", home, drainB)
	b.Step()
	a.Step()
	if got := lifecycle(t, home); !strings.Contains(got, `mode = "off"`) {
		t.Fatalf("setting not written after the upgrade:\n%s", got)
	}
	if drainA.reason != "" || drainB.reason != "" {
		t.Fatalf("loops still drained after settling: %q %q", drainA.reason, drainB.reason)
	}
	if len(h.applied) != 1 {
		t.Fatalf("updated %d times, want once", len(h.applied))
	}
	if !sup.Step() {
		t.Fatal("the supervisor did not restart once every loop ran the target")
	}
	// A restart that did not land on the target is not repeated.
	sup = h.follower(103, FollowSupervisor, "1.2.0", "", "", nil)
	if sup.Step() {
		t.Fatal("the supervisor restarted twice for one generation")
	}
}

// Order down: the setting the old version refuses is removed before the
// rollback, which restores the target's snapshot and holds the version left.
func TestFollowOrderDownRemovesSettingsFirst(t *testing.T) {
	h := newFakeHost(t)
	home := h.repoHome("k1")
	h.snaps = []SnapshotManifest{{SnapshotID: "snap-120", Version: "1.2.0"}}
	a := h.follower(101, FollowLoop, "1.3.0", "o/r", home, &fakeDrain{})
	a.Step() // the loop's marker names its repository
	if err := lifecycleconfig.WriteHostSetting(home, "acceptance.mode", "off"); err != nil {
		t.Fatal(err)
	}
	var atRollback string
	h.onRollback = func() { atRollback = lifecycle(t, home) }

	if err := a.Offer(FleetTarget{Version: "1.2.0", Rollback: true, Generation: 8, Settings: []HostSetting{
		{Key: "acceptance.mode", Value: "off", Repo: "o/r", MinVersion: "1.3.0"},
	}}); err != nil {
		t.Fatalf("offer: %v", err)
	}
	for range 2 {
		a.Step()
	}
	if len(h.rolled) != 1 {
		t.Fatalf("rollbacks = %+v, want one", h.rolled)
	}
	rb := h.rolled[0]
	if rb.SnapshotID != "snap-120" || rb.BlockedVersion != "1.3.0" {
		t.Errorf("rollback = %+v, want snap-120 blocking 1.3.0", rb)
	}
	if strings.Contains(atRollback, "acceptance") {
		t.Errorf("setting still present when the old binary was restored:\n%s", atRollback)
	}
	if st := h.state(); st.Applied != 8 {
		t.Errorf("state = %+v, want generation 8 applied", st)
	}
}

// A failed rollback stops the host: its loops stay drained and it escalates,
// and a newer generation does not move it while hold.json keeps
// failed_rollback; once the operator clears the hold the host follows again.
func TestFollowFailedRollbackStopsTheHost(t *testing.T) {
	h := newFakeHost(t)
	h.snaps = []SnapshotManifest{{SnapshotID: "snap-120", Version: "1.2.0"}}
	h.rbFailed = true
	drain := &fakeDrain{}
	a := h.follower(101, FollowLoop, "1.3.0", "o/r", h.repoHome("k1"), drain)
	sup := h.follower(103, FollowSupervisor, "1.3.0", "", "", nil)
	if err := a.Offer(FleetTarget{Version: "1.2.0", Rollback: true, Generation: 3}); err != nil {
		t.Fatalf("offer: %v", err)
	}
	for range 3 {
		a.Step()
	}
	if !strings.Contains(drain.reason, "host stopped") || !h.noted("ESCALATE") {
		t.Fatalf("drain = %q, notes = %v", drain.reason, h.notes)
	}

	if err := a.Offer(FleetTarget{Version: "1.4.0", Generation: 4}); err != nil {
		t.Fatalf("offer: %v", err)
	}
	h.notes = nil
	for range 3 {
		a.Step()
		if sup.Step() {
			t.Fatal("the supervisor restarted on a stopped host")
		}
	}
	if !strings.Contains(drain.reason, "host stopped") || len(h.applied) != 0 || !h.noted("ESCALATE") {
		t.Fatalf("a newer generation moved a stopped host: drain %q applied %v notes %v", drain.reason, h.applied, h.notes)
	}

	if _, err := ClearHold(); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		a.Step()
	}
	if len(h.applied) != 1 || h.applied[0].Version != "1.4.0" {
		t.Fatalf("applied = %+v after clear-hold, want one 1.4.0 update", h.applied)
	}
}

// On a host with no loop the supervisor is the updater; an update that fails
// is reported, and the supervisor does not restart for it.
func TestFollowSupervisorOnlyHostReportsFailedUpdate(t *testing.T) {
	h := newFakeHost(t)
	h.applyErr = errors.New("pinned version 1.3.0 is not a published release")
	sup := h.follower(103, FollowSupervisor, "1.2.0", "", "", nil)
	if err := sup.Offer(FleetTarget{Version: "1.3.0", Generation: 5}); err != nil {
		t.Fatalf("offer: %v", err)
	}
	for range 3 {
		if sup.Step() {
			t.Fatal("the supervisor restarted for a failed update")
		}
	}
	if len(h.applied) != 1 || !h.noted("the update to 1.3.0 (generation 5) failed: pinned version") {
		t.Fatalf("applied %v, notes %v", h.applied, h.notes)
	}
}

// A target with a setting off the list, an older version that is not a
// rollback, or a rollback to a version the host has no snapshot of is
// refused: nothing is drained, installed or written.
func TestFollowRefusesUnknownSettingAndVersion(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target FleetTarget
		want   string
	}{
		{"unlisted setting", FleetTarget{Version: "1.3.0", Generation: 1,
			Settings: []HostSetting{{Key: "release.command", Value: "x", Repo: "o/r"}}}, "not on the list"},
		{"older without rollback", FleetTarget{Version: "1.1.0", Generation: 1}, "not a rollback"},
		{"rollback without snapshot", FleetTarget{Version: "1.1.0", Rollback: true, Generation: 1}, "not one of this host's rollback snapshots"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHost(t)
			home := h.repoHome("k1")
			drain := &fakeDrain{}
			a := h.follower(101, FollowLoop, "1.2.0", "o/r", home, drain)
			err := a.Offer(tc.target)
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("offer = %v, want %q", err, tc.want)
			}
			for range 3 {
				a.Step()
			}
			if drain.reason != "" || len(h.applied) != 0 || len(h.rolled) != 0 || lifecycle(t, home) != "" {
				t.Fatalf("refused target acted: drain %q applied %v rolled %v", drain.reason, h.applied, h.rolled)
			}
			if !h.noted("refused") {
				t.Errorf("refusal not reported: %v", h.notes)
			}
		})
	}
}

// The update starts only after a scan that saw every live loop drained: an
// unreadable marker of a live process or a markers directory that cannot be
// listed blocks it, for a loop and for the supervisor with no loop it can
// see. Once the scan succeeds the host updates.
func TestFollowLoopScanFailsClosed(t *testing.T) {
	for _, tc := range []struct {
		name         string
		breakMarkers func(dir string) error
	}{
		{"unreadable marker", func(dir string) error {
			if err := os.MkdirAll(dir, 0o700); err != nil {
				return err
			}
			return os.WriteFile(filepath.Join(dir, "999.json"), []byte("{"), 0o600)
		}},
		{"unlistable markers", func(dir string) error {
			return os.WriteFile(dir, nil, 0o600)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHost(t)
			markers := filepath.Join(h.dir, fleetMarkersDir)
			if err := os.MkdirAll(h.dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := tc.breakMarkers(markers); err != nil {
				t.Fatal(err)
			}
			sup := h.follower(103, FollowSupervisor, "1.2.0", "", "", nil)
			if err := sup.Offer(FleetTarget{Version: "1.3.0", Generation: 7}); err != nil {
				t.Fatalf("offer: %v", err)
			}
			a := h.follower(101, FollowLoop, "1.2.0", "o/r", h.repoHome("k1"), &fakeDrain{})
			for range 3 {
				sup.Step()
				a.Step()
			}
			if len(h.applied) != 0 {
				t.Fatalf("updated after a failed loop scan: %+v", h.applied)
			}
			if err := os.RemoveAll(markers); err != nil {
				t.Fatal(err)
			}
			for range 3 {
				a.Step()
			}
			if len(h.applied) != 1 {
				t.Fatalf("applied = %+v after the scan recovered, want one update", h.applied)
			}
		})
	}
}

// A corrupt stored target does not block later offers, and an offer whose
// generation went back is ignored with a warning.
func TestFollowOfferRecoversCorruptStateAndWarnsOnStaleGeneration(t *testing.T) {
	h := newFakeHost(t)
	if err := os.MkdirAll(h.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, FleetTargetFile), []byte("not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := h.follower(101, FollowLoop, "1.2.0", "o/r", h.repoHome("k1"), &fakeDrain{})
	if err := a.Offer(FleetTarget{Version: "1.3.0", Generation: 7}); err != nil {
		t.Fatalf("offer over a corrupt state: %v", err)
	}
	if st := h.state(); st.Target.Generation != 7 || st.Target.Version != "1.3.0" {
		t.Fatalf("state = %+v, want generation 7 stored", st)
	}
	if err := a.Offer(FleetTarget{Version: "1.4.0", Generation: 2}); err != nil {
		t.Fatalf("stale offer: %v", err)
	}
	if st := h.state(); st.Target.Generation != 7 {
		t.Fatalf("state = %+v, a stale generation replaced the target", st)
	}
	if !h.noted("WARNING") {
		t.Errorf("stale generation not warned: %v", h.notes)
	}
}

// countingDrain counts the follow steps that set the loop's work gate.
type countingDrain struct{ steps int }

func (d *countingDrain) SetDraining(string) { d.steps++ }
func (d *countingDrain) Drained() bool      { return true }

// A follower's Interval is how often its FollowWatch steps it; zero keeps
// FollowInterval.
func TestFollowWatchStepsOnTheFollowerInterval(t *testing.T) {
	for _, tc := range []struct {
		name     string
		interval time.Duration
		want     time.Duration
	}{
		{"default", 0, FollowInterval},
		{"set", 50 * time.Millisecond, 50 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHost(t)
			drain := &countingDrain{}
			f := h.follower(101, FollowLoop, "1.2.0", "o/r", h.repoHome("k1"), drain)
			f.o.Interval = tc.interval
			if got := f.Interval(); got != tc.want {
				t.Fatalf("Follower.Interval() = %s, want %s", got, tc.want)
			}
			w := NewFollowWatch(nil, f, nil)
			w.inner.pending = false // no reconcile of its own targets here
			start := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
			now := start
			w.now = func() time.Time { return now }
			for _, at := range []time.Duration{0, tc.want - time.Millisecond, tc.want, 2*tc.want - time.Millisecond, 2 * tc.want} {
				now = start.Add(at)
				w.Poll()
			}
			if drain.steps != 3 {
				t.Fatalf("%d follow steps over two intervals; want 3 (one per interval boundary)", drain.steps)
			}
		})
	}
}

// hostConfig is the host's ~/.lotan/config.toml ("" when absent).
func hostConfig(t *testing.T, h *fakeHost) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(h.dir, "config.toml"))
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// A hub host-config tuning setting (disk.gocache_max_gib) is written to the host's
// ~/.lotan/config.toml with mode 0600 once the host settles, keeping the file's other tables, and
// is removed again by a rollback that the setting's minimum version does not cover.
// @spec-ref: openspec/specs/lotan/worker/spec.md#Host fleet targets apply allowlisted operational `config.toml` tuning keys
func TestFollowAppliesHostConfigTuning(t *testing.T) {
	h := newFakeHost(t)
	home := h.repoHome("k1")
	cfg := filepath.Join(h.dir, "config.toml")
	if err := os.WriteFile(cfg, []byte("# local\n[update]\nchannel = \"stable\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := h.follower(101, FollowLoop, "1.2.0", "o/r", home, &fakeDrain{})

	if err := a.Offer(FleetTarget{Version: "1.2.0", Generation: 3, Settings: []HostSetting{
		{Key: "disk.gocache_max_gib", Value: "20"}, // a host setting names no repository
	}}); err != nil {
		t.Fatalf("offer: %v", err)
	}
	for range 3 {
		a.Step()
	}
	got := hostConfig(t, h)
	if !strings.Contains(got, "gocache_max_gib = 20") || !strings.Contains(got, "# local") || !strings.Contains(got, `channel = "stable"`) {
		t.Fatalf("config.toml after settling:\n%s", got)
	}
	if info, err := os.Stat(cfg); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("config.toml mode = %v, %v, want 0600", info.Mode().Perm(), err)
	}
	if st := h.state(); st.Settled != 3 {
		t.Errorf("state = %+v, want generation 3 settled", st)
	}
	if lifecycle(t, home) != "" {
		t.Errorf("a host-config setting reached lifecycle.toml:\n%s", lifecycle(t, home))
	}
}

// A host with no loop has nobody but the supervisor to apply a host-config setting: it writes the
// setting (0600) on a same-version target, and after upgrading it restarts and writes it there.
func TestFollowSupervisorOnlyHostAppliesHostConfig(t *testing.T) {
	h := newFakeHost(t)
	set := []HostSetting{{Key: "disk.gocache_max_gib", Value: "20"}}
	sup := h.follower(103, FollowSupervisor, "1.2.0", "", "", nil)
	if err := sup.Offer(FleetTarget{Version: "1.2.0", Generation: 1, Settings: set}); err != nil {
		t.Fatalf("offer: %v", err)
	}
	sup.Step()
	if got := hostConfig(t, h); !strings.Contains(got, "gocache_max_gib = 20") {
		t.Fatalf("same-version target: config.toml:\n%s", got)
	}
	if info, err := os.Stat(filepath.Join(h.dir, "config.toml")); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("config.toml mode = %v, %v, want 0600", info.Mode().Perm(), err)
	}

	set[0].Value = "30"
	if err := sup.Offer(FleetTarget{Version: "1.3.0", Generation: 2, Settings: set}); err != nil {
		t.Fatalf("offer: %v", err)
	}
	if restart := sup.Step(); !restart || len(h.applied) != 1 {
		t.Fatalf("upgrade: restart = %v, applied = %+v", restart, h.applied)
	}
	if strings.Contains(hostConfig(t, h), "= 30") {
		t.Fatal("setting written by the binary being replaced")
	}
	h.follower(103, FollowSupervisor, "1.3.0", "", "", nil).Step()
	if got := hostConfig(t, h); !strings.Contains(got, "gocache_max_gib = 30") || h.state().Settled != 2 {
		t.Fatalf("after upgrade: config.toml:\n%s\nstate %+v", got, h.state())
	}
}

// A host-config setting that is out of range, unknown or secret refuses the whole target and
// leaves ~/.lotan/config.toml exactly as it was.
// @spec-ref: openspec/specs/lotan/worker/spec.md#Host fleet targets apply allowlisted operational `config.toml` tuning keys
func TestFollowRefusesBadHostConfigSettings(t *testing.T) {
	for _, tc := range []struct {
		name, key, value, want string
	}{
		{"below range", "disk.gocache_max_gib", "-5", "outside the allowed range"},
		{"above range", "disk.gocache_max_gib", "501", "outside the allowed range"},
		{"not a number", "disk.gocache_max_gib", "NaN", "not a finite number"},
		{"unknown key", "disk.npm_cache_max_gib", "5", "not on the list"},
		{"secret key", "vault.token_file", "/tmp/x", "may never set"},
		{"command key", "worker.command", "sh", "may never set"},
		{"environment key", "worker.env.TOKEN", "x", "may never set"},
		{"server key", "server.url", "https://evil", "may never set"},
		{"sandbox key", "sandbox.mode", "off", "may never set"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newFakeHost(t)
			home := h.repoHome("k1")
			cfg := filepath.Join(h.dir, "config.toml")
			const original = "[disk]\nnpm_cache_max_gib = 3\n"
			if err := os.WriteFile(cfg, []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			a := h.follower(101, FollowLoop, "1.2.0", "o/r", home, &fakeDrain{})
			err := a.Offer(FleetTarget{Version: "1.2.0", Generation: 1, Settings: []HostSetting{
				{Key: tc.key, Value: tc.value, Repo: "o/r"},
			}})
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("offer = %v, want %q", err, tc.want)
			}
			for range 3 {
				a.Step()
			}
			if got := hostConfig(t, h); got != original {
				t.Errorf("config.toml changed:\n%s", got)
			}
		})
	}
}

// A config.toml the host's own validation refuses is never replaced by the setting.
func TestFollowLeavesAnInvalidHostConfigUntouched(t *testing.T) {
	h := newFakeHost(t)
	home := h.repoHome("k1")
	cfg := filepath.Join(h.dir, "config.toml")
	const original = "[disk]\nhygiene_interval_minutes = -3\n"
	if err := os.WriteFile(cfg, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	a := h.follower(101, FollowLoop, "1.2.0", "o/r", home, &fakeDrain{})
	if err := a.Offer(FleetTarget{Version: "1.2.0", Generation: 1, Settings: []HostSetting{
		{Key: "disk.gocache_max_gib", Value: "20"},
	}}); err != nil {
		t.Fatalf("offer: %v", err)
	}
	for range 3 {
		a.Step()
	}
	if got := hostConfig(t, h); got != original {
		t.Errorf("config.toml changed:\n%s", got)
	}
	if st := h.state(); st.Settled != 0 || !h.noted("writing host setting disk.gocache_max_gib failed") {
		t.Errorf("state = %+v notes = %v, want an unsettled generation and a reported failure", st, h.notes)
	}
}

// A rollback removes the hub's host-config setting before restoring the old binary.
func TestFollowRollbackRemovesHostConfigTuning(t *testing.T) {
	h := newFakeHost(t)
	home := h.repoHome("k1")
	h.snaps = []SnapshotManifest{{SnapshotID: "snap-120", Version: "1.2.0"}}
	cfg := filepath.Join(h.dir, "config.toml")
	if err := os.WriteFile(cfg, []byte("[disk]\ngocache_max_gib = 20\nnpm_cache_max_gib = 3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	a := h.follower(101, FollowLoop, "1.3.0", "o/r", home, &fakeDrain{})
	var atRollback string
	h.onRollback = func() { atRollback = hostConfig(t, h) }
	if err := a.Offer(FleetTarget{Version: "1.2.0", Rollback: true, Generation: 4, Settings: []HostSetting{
		{Key: "disk.gocache_max_gib", Value: "20"},
	}}); err != nil {
		t.Fatalf("offer: %v", err)
	}
	for range 3 {
		a.Step()
	}
	if len(h.rolled) != 1 || strings.Contains(atRollback, "gocache_max_gib") || !strings.Contains(atRollback, "npm_cache_max_gib = 3") {
		t.Errorf("rolled %d times; config at rollback:\n%s", len(h.rolled), atRollback)
	}
}
