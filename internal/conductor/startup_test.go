// STARTUP AND CONDUCT-START: the registry rows and the fleet-slice rows.
//
// Composition over the frozen harness, per harness_test.go's surface contract:
// nothing here edits that file. startupWorld wraps buildWorld to record the
// memoryProbe MakeScheduler was handed, which is the one fact the base world
// does not keep and which two rows below are entirely about.
//
// NO ROW HERE MAY CALL t.Parallel(), for two independent reasons. The package
// swaps the process-global telemetry.Current (harness_test.go's header).
// Separately and more strictly, one row below calls t.Chdir to move the
// process cwd, which Go refuses outright in a parallel test — so the rule
// survives even if the telemetry state ever stops being process-global.
package conductor

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/scheduler"
)

// startupControlGroup is the ControlGroup a fake systemctl names for the fleet
// slice.
//
// Deliberately a unit name no real session has: every slice row below points
// Seams.CgroupRoot at a t.TempDir() and seeds this path underneath it, and the
// mutant those rows kill is a cgroupRoot that never reaches limits — which
// would send the read-back to the REAL /sys/fs/cgroup at this same relative
// path. A name that cannot exist there is what makes that mutant fail rather
// than coincidentally agree.
const startupControlGroup = "/user.slice/user-1000.slice/user@1000.service/tevel-conductor-startup-test.slice"

// startupWorld is buildWorld plus the probes MakeScheduler was called with.
type startupWorld struct {
	*world
	probes []func() *pressure.Snapshot
}

// newStartupWorld decorates the world's MakeScheduler seam so the memoryProbe
// it is handed is recorded, then delegates to the world's own seam so every
// piece of its bookkeeping (w.fleets, the fingerprint stamp, the fake clients)
// is unchanged.
func newStartupWorld(t *testing.T, cfg config.Config, opts ...worldOption) *startupWorld {
	t.Helper()
	w := buildWorld(t, cfg, opts...)
	sw := &startupWorld{world: w}
	inner := w.seams.MakeScheduler
	w.seams.MakeScheduler = func(
		c config.Config, memoryProbe func() *pressure.Snapshot, scopeMemory scheduler.ScopeMemoryFunc,
	) (Fleet, error) {
		sw.probes = append(sw.probes, memoryProbe)
		return inner(c, memoryProbe, scopeMemory)
	}
	return sw
}

// startupConductorFor builds the Conductor under test over a world.
func startupConductorFor(w *world) *Conductor {
	return New(w.config, w.store, w.seams, false, false)
}

// sliceConfig turns the fixture into one with the per-pane cgroup layer on and
// a fleet ceiling set — the only configuration in which a slice is imposed at
// all.
func sliceConfig(cfg config.Config) config.Config {
	cfg.Worker.Limits.Cgroup = true
	cfg.Worker.Limits.MemoryHigh = "2G"
	cfg.Fleet = config.FleetSlice{Slice: "tevel-fleet", MemoryHigh: "8G", MemorySwapMax: "0"}
	return cfg
}

// sliceRunner is a systemctl that resolves the fleet slice to
// startupControlGroup. set-property is left unregistered, so it exits 0 the
// way a delegated host's does.
func sliceRunner() *process.RecordingRunner {
	runner := &process.RecordingRunner{}
	runner.Register(
		[]string{"systemctl", "--user", "show", "-p", "ControlGroup"}, startupControlGroup, 0,
	)
	return runner
}

// seededSliceDir is the cgroup directory SliceCgroupDir resolves under root,
// created with the control files named.
func seededSliceDir(t *testing.T, root string, files map[string]string) string {
	t.Helper()
	dir := filepath.Join(
		filepath.Join(root, "sys/fs/cgroup"), strings.TrimLeft(startupControlGroup, "/"),
	)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("seed cgroup dir %s: %v", dir, err)
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o644); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	return dir
}

// startupSelfRegistration is one invocation's own fleet, timestamped now.
func startupSelfRegistration(domain, tabBase string, pane *string, source string) fleets.Registration {
	now := events.FormatTS(events.Utcnow())
	return fleets.Registration{
		Domain:       domain,
		TabBase:      tabBase,
		HomePaneID:   pane,
		Source:       source,
		RegisteredAt: now,
		UpdatedAt:    now,
	}
}

// startupNotesContaining is every notify line holding needle.
func startupNotesContaining(w *world, needle string) []string {
	var found []string
	for _, note := range w.rec.notes {
		if strings.Contains(note, needle) {
			found = append(found, note)
		}
	}
	return found
}

// tornRegistration writes a half-written registration file for domain and
// returns its path and its bytes, so a row can prove nothing repaired it.
func tornRegistration(t *testing.T, cfg config.Config, domain string) (string, []byte) {
	t.Helper()
	path, err := fleets.RegistrationPath(cfg.StateDir, domain)
	if err != nil {
		t.Fatalf("registration path for %s: %v", domain, err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatalf("make registry dir: %v", err)
	}
	body := []byte(`{"domain": "` + domain + `", "tab_base": `)
	if err := os.WriteFile(path, body, 0o644); err != nil {
		t.Fatalf("write torn %s: %v", path, err)
	}
	return path, body
}

// -- startup: foreign registrations -------------------------------------------

// TestStartupReapsRegistrationsUnderAnotherNameWithOneWarningEach: a
// registration an earlier binary wrote under a tab or domain name is cleared
// when the conductor comes up, one warning line each, and the registration
// named for the fleet is honoured — restamped with this invocation's pane, as
// registerSelf always does, not clobbered or reaped.
func TestStartupReapsRegistrationsUnderAnotherNameWithOneWarningEach(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	w := buildWorld(t, cfg, worldAttached())
	registerFleet(t, cfg, "agentic", "Agentic", nil, fleets.SourceLoop)
	registerFleet(t, cfg, "rust", "Rust", nil, fleets.SourceConfig)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	pane := "terminal_1"

	if err := startupConductorFor(w).Startup(&[]fleets.Registration{
		startupSelfRegistration(testFleet, testTab, &pane, fleets.SourceLoop),
	}[0]); err != nil {
		t.Fatalf("Startup = %v, want nil", err)
	}

	stored, scanErrors := fleets.Scan(cfg.StateDir)
	if len(scanErrors) != 0 {
		t.Fatalf("scan errors = %#v, want none", scanErrors)
	}
	if len(stored) != 1 || stored[0].Domain != testFleet {
		t.Fatalf("registry = %#v, want only the %s registration", stored, testFleet)
	}
	// The matching registration was honoured AND this invocation's pane landed.
	if stored[0].HomePaneID == nil || *stored[0].HomePaneID != pane {
		t.Fatalf("home pane = %v, want %q", stored[0].HomePaneID, pane)
	}
	for _, name := range []string{"agentic", "rust"} {
		if got := startupNotesContaining(w, `reaped "`+name+`" as stale`); len(got) != 1 {
			t.Fatalf("notes = %#v, want exactly one reaping %s", w.rec.notes, name)
		}
	}
	if got := startupNotesContaining(w, "reaped"); len(got) != 2 {
		t.Fatalf("notes = %#v, want no warning for the matching registration", w.rec.notes)
	}
	if len(schedulerEvents(t, w.store, events.SchedulerStarted)) != 1 {
		t.Fatal("startup did not reach the announcement")
	}
}

// -- startup: self-registration ----------------------------------------------

// TestASelfRegistrationWithAnUnusableDomainDoesNotKillStartup: a name that
// cannot become a filename is a registry error, not a crash: it costs the
// registration it belongs to and nothing else.
//
// The mutant it kills is routing fleets.RegisterSelf's scheduler error into
// the fatal branch — which type-checks, reads as careful, and takes down every
// other fleet this process was about to serve.
//
// BOTH of the unusable shapes fleets.NormalizeDomain refuses are run, because
// the acceptance entry names both: a domain that is EMPTY after normalizing,
// and one carrying a path separator. They reach registerSelf through the same
// errors.Is(err, errs.ErrScheduler) branch, so the second case kills no mutant
// the first does not — it is here for COMPLETENESS, and that is reason enough.
// An entry asserted for one of its two named inputs reads as proven and is
// not, and the next person to touch normalization would have no way to know
// the empty path had only ever been checked by hand.
func TestASelfRegistrationWithAnUnusableDomainDoesNotKillStartup(t *testing.T) {
	for _, tt := range []struct{ name, domain string }{
		{"a path separator", "a/b"},
		{"empty after normalizing", ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
			w := buildWorld(t, cfg)
			registerTestFleet(t, cfg, nil, fleets.SourceServe)

			err := startupConductorFor(w).Startup(&[]fleets.Registration{
				startupSelfRegistration(tt.domain, "Bad", nil, fleets.SourceServe),
			}[0])

			if err != nil {
				t.Fatalf("Startup = %v, want nil — an unusable domain is reported, not fatal", err)
			}
			// The notice NAMES the refused domain, quoted — which is the only
			// thing an operator has to go on when the domain is the empty
			// string and every other word in the line is boilerplate.
			named := startupNotesContaining(w, fmt.Sprintf("could not register %q", tt.domain))
			if len(named) != 1 {
				t.Fatalf("notes = %#v, want one naming the refused domain", w.rec.notes)
			}
			// The point: the fleet that WAS registrable is still there to serve.
			stored, _ := fleets.Scan(cfg.StateDir)
			if len(stored) != 1 || stored[0].Domain != testFleet {
				t.Fatalf("registry = %#v, want the other registration untouched", stored)
			}
			if len(schedulerEvents(t, w.store, events.SchedulerStarted)) != 1 {
				t.Fatal("startup did not reach the announcement")
			}
		})
	}
}

// TestATornFileForThisInvocationsOwnFleetIsNeverOverwritten: the registry's
// hard-stop rule covers the SELF registration too — a file that exists but
// cannot be read is a refusal, not a repair.
func TestATornFileForThisInvocationsOwnFleetIsNeverOverwritten(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	w := buildWorld(t, cfg, worldAttached())
	torn, before := tornRegistration(t, cfg, testFleet)
	pane := "terminal_1"

	err := startupConductorFor(w).Startup(&[]fleets.Registration{
		startupSelfRegistration(testFleet, testTab, &pane, fleets.SourceLoop),
	}[0])

	if err != nil {
		t.Fatalf("Startup = %v, want nil", err)
	}
	after, readErr := os.ReadFile(torn)
	if readErr != nil {
		t.Fatalf("read back %s: %v", torn, readErr)
	}
	if string(after) != string(before) {
		t.Fatalf("the torn file was restamped: %q, want %q", after, before)
	}
	// TWO lines, not one, and in this order: the anomaly in scan's own
	// format, then what the refusal costs. A count alone would pass for two
	// copies of either.
	if len(w.rec.notes) != 2 {
		t.Fatalf("notes = %#v, want exactly the two refusal lines", w.rec.notes)
	}
	if !strings.HasPrefix(w.rec.notes[0], "fleet registry: ") ||
		!strings.Contains(w.rec.notes[0], testFleet+".json") {
		t.Fatalf("first note = %q, want the anomaly naming the file", w.rec.notes[0])
	}
	if !strings.Contains(w.rec.notes[1], `refusing to register "`+testFleet+`"`) {
		t.Fatalf("second note = %q, want the refusal", w.rec.notes[1])
	}
}

// TestAnUnwritableRegistryIsFatalWhereTheModeBitsCannotSaySo is the SAME
// fatal branch as the row above, induced by a means root cannot ignore.
//
// It exists because the row above guards on os.Geteuid() == 0 and CI runs as
// UID 0 (fleet memory ci-runs-as-root-privilege-guarded-tests-vanish), and
// `go test` without -v prints nothing for a skip: the chmod row is silently
// DELETED in the one environment that gates the merge, leaving the entire
// fatal branch unproven where it counts. A path component longer than NAME_MAX
// is refused by the kernel for every user, so this row runs everywhere.
//
// Both are kept. The chmod row is the realistic failure an operator hits (a
// read-only mount, a wrong owner); this one is the one that actually executes
// in CI.
func TestAnUnwritableRegistryIsFatalWhereTheModeBitsCannotSaySo(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	// 300 bytes in one component: over NAME_MAX (255) on every Linux
	// filesystem, so the mkdir under it fails ENAMETOOLONG regardless of euid.
	cfg.StateDir = filepath.Join(cfg.StateDir, strings.Repeat("x", 300))
	w := buildWorld(t, cfg)
	registry := fleets.RegistryDir(cfg.StateDir)

	err := startupConductorFor(w).Startup(&[]fleets.Registration{
		startupSelfRegistration("alpha", "Alpha", nil, fleets.SourceServe),
	}[0])

	if err == nil {
		t.Fatal("Startup = nil; a registry that cannot be created must be fatal")
	}
	if !errors.Is(err, errs.ErrScheduler) {
		t.Fatalf("Startup error %v does not read as a scheduler error", err)
	}
	if !strings.Contains(err.Error(), registry) {
		t.Fatalf("Startup error %q does not name the registry directory %q", err, registry)
	}
	// The operator-facing half: the message says what is unserved and where to
	// look, not just that something failed.
	if !strings.Contains(err.Error(), "Every fleet this process would serve") {
		t.Fatalf("Startup error %q does not say what the failure costs", err)
	}
}

// TestReportRegistryErrorsPrefixesEveryLine is reportRegistryErrors on its
// own: one line per anomaly, none merged, none dropped. The mutant it kills is
// reporting only the first — which is what a `if len(errors) > 0` guard around
// a single Notify would do, and which hides every fleet but one.
func TestReportRegistryErrorsPrefixesEveryLine(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	w := buildWorld(t, cfg)
	c := startupConductorFor(w)

	c.reportRegistryErrors([]string{"alpha.json: torn", "beta.json: torn"})

	want := []string{"fleet registry: alpha.json: torn", "fleet registry: beta.json: torn"}
	if len(w.rec.notes) != len(want) {
		t.Fatalf("notes = %#v, want %#v", w.rec.notes, want)
	}
	for i, note := range w.rec.notes {
		if note != want[i] {
			t.Fatalf("note %d = %q, want %q", i, note, want[i])
		}
	}
	// And nothing at all for an empty list: an empty registry is not an
	// anomaly to announce.
	c.reportRegistryErrors(nil)
	if len(w.rec.notes) != len(want) {
		t.Fatalf("notes = %#v; an empty error list said something", w.rec.notes)
	}
}

// -- conduct-start: the fleet slice ------------------------------------------

// TestConductStartWithoutCgroupLimitsImposesNothingAndProbesNothing is the
// no-slice configuration: nothing nested under a slice to bound, so nothing
// is journalled and the scheduler keeps its own host-wide probe.
//
// The mutant it kills is dropping either gate — a memoryProbe built anyway
// would point the admission gate at a directory nothing runs in.
func TestConductStartWithoutCgroupLimitsImposesNothingAndProbesNothing(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	cfg.Fleet = config.FleetSlice{Slice: "tevel-fleet", MemoryHigh: "8G", MemorySwapMax: "0"}
	cfg.Worker.Limits.Cgroup = false
	runner := sliceRunner()
	w := newStartupWorld(t, cfg, worldPlatform(limits.Platform{Run: runner}))

	if err := startupConductorFor(w.world).ConductStart(); err != nil {
		t.Fatalf("ConductStart = %v, want nil", err)
	}

	if journalled := schedulerEvents(t, w.store, events.FleetLimits); len(journalled) != 0 {
		t.Fatalf("fleet.limits records = %#v, want none with the cgroup layer off", journalled)
	}
	if len(runner.Calls) != 0 {
		t.Fatalf("systemctl was run %#v times with the cgroup layer off", runner.Calls)
	}
	if len(w.probes) != 1 {
		t.Fatalf("MakeScheduler was called %d times, want once", len(w.probes))
	}
	if w.probes[0] != nil {
		t.Fatal("MakeScheduler got a memoryProbe; with no slice the scheduler keeps its own")
	}
	if len(w.fleets) != 1 {
		t.Fatalf("world.fleets = %d, want the one scheduler conduct-start builds", len(w.fleets))
	}
}

// TestConductStartWithoutAFleetCeilingImposesNothing is ensureSlice's SECOND
// gate, the half the row above does not reach: the cgroup layer is on, but no
// fleet ceiling is configured.
//
// The gate is `cgroup && fleet.memory_high`; the reason is that asking systemd
// to set nothing would journal an empty answer every conduct. The mutant this
// kills is dropping the `&& MemoryHigh != ""` half, which every other slice row
// survives because sliceConfig always sets a ceiling.
//
// MemorySwapMax is deliberately left NON-EMPTY, which is where the mutant
// bites hardest: EnsureSlice would then really ask systemd for
// memory.swap.max and journal a plan for a ceiling nobody configured.
func TestConductStartWithoutAFleetCeilingImposesNothing(t *testing.T) {
	cfg := sliceConfig(newTestConfig(t, filepath.Join(t.TempDir(), "repo")))
	cfg.Fleet.MemoryHigh = ""
	if cfg.Fleet.MemorySwapMax == "" {
		t.Fatal("the fixture must leave MemorySwapMax set; it is what makes the dropped gate observable")
	}
	runner := sliceRunner()
	w := newStartupWorld(t, cfg, worldPlatform(limits.Platform{Run: runner}))
	w.seams.CgroupRoot = t.TempDir()

	if err := startupConductorFor(w.world).ConductStart(); err != nil {
		t.Fatalf("ConductStart = %v, want nil", err)
	}

	if journalled := schedulerEvents(t, w.store, events.FleetLimits); len(journalled) != 0 {
		t.Fatalf("fleet.limits records = %#v, want none: there is no ceiling to impose", journalled)
	}
	// And systemd was never ASKED. The journal assertion alone would pass
	// against an ensureSlice that ran the whole plan and dropped the record.
	for _, call := range runner.Calls {
		if strings.Contains(strings.Join(call, " "), "set-property") {
			t.Fatalf("systemctl calls = %#v; a ceiling was imposed with none configured", runner.Calls)
		}
	}
	// The scheduler is still built — this gate skips the ceiling, not the
	// fleet — and the slice still resolves, because resolveSliceDir's gates
	// are its own two and do not include the ceiling.
	if len(w.probes) != 1 || w.probes[0] == nil {
		t.Fatalf("MakeScheduler got probes %#v, want one non-nil", w.probes)
	}
}

// TestConductStartPropagatesAJournalItCannotWrite is ensureSlice's error
// return AND ConductStart's very first statement, neither of which any other
// row reaches.
//
// Two mutants die here, and both are one character wide: `_, _ = c.Store.Record(...)
// ; return nil` in ensureSlice, and `_ = c.ensureSlice()` in ConductStart. Under
// either, a conductor that could not journal what ceiling it imposed carries
// on and serves the fleet anyway — the operator is left with a running fleet
// and no record of the limit it is under, which is the one artefact the whole
// slice machinery exists to produce.
//
// The failure is induced by occupying the journal FILE's path with a
// DIRECTORY, which no euid can open for writing — so this row, unlike a mode
// bit, survives CI running as root.
func TestConductStartPropagatesAJournalItCannotWrite(t *testing.T) {
	cfg := sliceConfig(newTestConfig(t, filepath.Join(t.TempDir(), "repo")))
	root := t.TempDir()
	seededSliceDir(t, root, map[string]string{"memory.high": "8589934592", "memory.swap.max": "0"})
	w := newStartupWorld(t, cfg, worldPlatform(limits.Platform{Run: sliceRunner()}))
	w.seams.CgroupRoot = root
	journalPath := w.store.JournalPath(config.SchedulerRunID)
	if err := os.MkdirAll(journalPath, 0o755); err != nil {
		t.Fatalf("occupy the journal path %s: %v", journalPath, err)
	}

	err := startupConductorFor(w.world).ConductStart()

	if err == nil {
		t.Fatal("ConductStart = nil; the ceiling was imposed and the record of it was lost silently")
	}
	if !strings.Contains(err.Error(), journalPath) {
		t.Fatalf("ConductStart error %q does not name the journal %q", err, journalPath)
	}
	if !strings.Contains(err.Error(), events.FleetLimits) {
		t.Fatalf("ConductStart error %q does not name the record that was lost", err)
	}
	// The other half, and the reason this is fatal rather than notified: the
	// scheduler is NOT built, so nothing goes on to serve a fleet under an
	// unrecorded ceiling.
	if len(w.probes) != 0 || len(w.fleets) != 0 {
		t.Fatalf("MakeScheduler ran %d times after ensureSlice failed; conduct-start carried on", len(w.probes))
	}
}

// TestConductStartJournalsTheSliceItImposedUnderTheInjectedCgroupRoot is THE
// row that proves Seams.CgroupRoot is threaded into limits.EnsureSlice.
//
// The mutant it kills is the one this package's own history records (fleet
// memory build-verifier-gates-are-seam-blind, PR #609): an injected CgroupRoot
// that is copied into Seams and never passed on. EnsureSlice would then read
// back under the real /sys/fs/cgroup, find no control file at
// startupControlGroup — a unit name no session has — and classify every key
// UNKNOWN. Only a root that actually reaches limits can produce `applied`
// here, which is why this asserts the verdict rather than "a record exists":
// a read-back reporting success is unverified until something proves the thing
// being measured is the seeded tree.
func TestConductStartJournalsTheSliceItImposedUnderTheInjectedCgroupRoot(t *testing.T) {
	cfg := sliceConfig(newTestConfig(t, filepath.Join(t.TempDir(), "repo")))
	root := t.TempDir()
	seededSliceDir(t, root, map[string]string{"memory.high": "8589934592", "memory.swap.max": "0"})
	runner := sliceRunner()
	w := newStartupWorld(t, cfg, worldPlatform(limits.Platform{Run: runner}))
	w.seams.CgroupRoot = root

	if err := startupConductorFor(w.world).ConductStart(); err != nil {
		t.Fatalf("ConductStart = %v, want nil", err)
	}

	journalled := schedulerEvents(t, w.store, events.FleetLimits)
	if len(journalled) != 1 {
		t.Fatalf("fleet.limits records = %#v, want exactly one", journalled)
	}
	record := journalled[0]
	if record["slice"] != "tevel-fleet" {
		t.Fatalf("slice = %v, want the configured name; JournalFields carries the unit, not the name", record["slice"])
	}
	if record["unit"] != "tevel-fleet.slice" {
		t.Fatalf("unit = %v, want tevel-fleet.slice", record["unit"])
	}
	applied, _ := record["applied"].([]any)
	if len(applied) != 2 {
		t.Fatalf("applied = %#v, want both requested keys read back from the seeded tree", record)
	}
	if dropped, _ := record["dropped"].([]any); len(dropped) != 0 {
		t.Fatalf("dropped = %#v, want none", dropped)
	}
	if unknown, _ := record["unknown"].([]any); len(unknown) != 0 {
		t.Fatalf("unknown = %#v — the read-back did not reach the injected root", unknown)
	}
	// set-property really was asked for, carrying the configured ceiling.
	var imposed []string
	for _, call := range runner.Calls {
		argv := strings.Join(call, " ")
		if strings.Contains(argv, "set-property") {
			imposed = append(imposed, argv)
		}
	}
	if len(imposed) != 1 || !strings.Contains(imposed[0], "MemoryHigh=8G") {
		t.Fatalf("set-property calls = %#v, want one carrying the configured ceiling", imposed)
	}
}

// TestConductStartsProbeReadsTheFleetSlicesOwnPressure is the
// SECOND CgroupRoot reader: limits.SliceCgroupDir.
//
// Asserting the probe is merely non-nil would pass against a probe pointed at
// the host, which is the exact degradation this capability exists to remove —
// the gate would go on asking "is anything on this machine under pressure".
// So the seeded slice file carries a value no host file has, and the row
// asserts the probe RETURNED it.
func TestConductStartsProbeReadsTheFleetSlicesOwnPressure(t *testing.T) {
	cfg := sliceConfig(newTestConfig(t, filepath.Join(t.TempDir(), "repo")))
	root := t.TempDir()
	seededSliceDir(t, root, map[string]string{
		"memory.high":     "8589934592",
		"memory.swap.max": "0",
		"memory.pressure": "some avg10=42.42 avg60=0.00 avg300=0.00 total=0\n" +
			"full avg10=13.13 avg60=0.00 avg300=0.00 total=0\n",
	})
	w := newStartupWorld(t, cfg, worldPlatform(limits.Platform{Run: sliceRunner()}))
	w.seams.CgroupRoot = root

	if err := startupConductorFor(w.world).ConductStart(); err != nil {
		t.Fatalf("ConductStart = %v, want nil", err)
	}

	if len(w.probes) != 1 || w.probes[0] == nil {
		t.Fatalf("MakeScheduler got probes %#v, want one non-nil", w.probes)
	}
	snapshot := w.probes[0]()
	if snapshot == nil {
		// FATAL, not a skip. This is the single strongest proof that
		// Seams.CgroupRoot reaches limits.SliceCgroupDir, and a skip here
		// would silently DELETE it in exactly the environment that gates a
		// merge (see the euid-0 companion below for the same failure shape).
		// An unreadable /proc/meminfo is a broken environment, not a valid
		// pass.
		t.Fatal("pressure.Probe answered nil: /proc/meminfo is unreadable, which is a broken host rather than a passing run")
	}
	if snapshot.SomeAvg10 == nil || *snapshot.SomeAvg10 != 42.42 {
		t.Fatalf("some avg10 = %v, want the fleet slice's own 42.42 rather than the host's", snapshot.SomeAvg10)
	}
	if snapshot.FullAvg10 == nil || *snapshot.FullAvg10 != 13.13 {
		t.Fatalf("full avg10 = %v, want the fleet slice's own 13.13", snapshot.FullAvg10)
	}
}

// TestAnUndelegatedHostReportsADroppedCeilingAndKeepsGoing: `systemctl --user
// set-property` failing is journalled as dropped and the fleet runs on
// unconfined rather than refusing to start.
//
// The mutant it kills is treating a failed ceiling as fatal — which would take
// every fleet down on a host that simply has no cgroup delegation, the
// commonest deployment this conductor has to survive.
func TestAnUndelegatedHostReportsADroppedCeilingAndKeepsGoing(t *testing.T) {
	cfg := sliceConfig(newTestConfig(t, filepath.Join(t.TempDir(), "repo")))
	runner := sliceRunner()
	runner.Register([]string{"systemctl", "--user", "set-property"}, "", 1)
	w := newStartupWorld(t, cfg, worldPlatform(limits.Platform{Run: runner}))
	w.seams.CgroupRoot = t.TempDir()

	if err := startupConductorFor(w.world).ConductStart(); err != nil {
		t.Fatalf("ConductStart = %v, want nil — an undelegated host still gets a fleet", err)
	}

	journalled := schedulerEvents(t, w.store, events.FleetLimits)
	if len(journalled) != 1 {
		t.Fatalf("fleet.limits records = %#v, want exactly one", journalled)
	}
	record := journalled[0]
	if dropped, _ := record["dropped"].([]any); len(dropped) != 2 {
		t.Fatalf("dropped = %#v, want both keys reported observed-missing", record)
	}
	if applied, _ := record["applied"].([]any); len(applied) != 0 {
		t.Fatalf("applied = %#v, want none", applied)
	}
	// UNKNOWN too, alongside dropped/applied. Dropped means "observed missing"
	// and unknown means "could not observe"; a read-back that had lost the
	// injected root would report the SAME two keys as unknown, and a row
	// checking only dropped/applied could not tell the two verdicts apart.
	if unknown, _ := record["unknown"].([]any); len(unknown) != 0 {
		t.Fatalf("unknown = %#v, want none — every key was observed, just missing", unknown)
	}
	// The point of the row: the fleet still got its scheduler.
	if len(w.fleets) != 1 {
		t.Fatalf("world.fleets = %d, want the one scheduler conduct-start builds", len(w.fleets))
	}
}

// TestConductStartImposesTheSliceEveryTimeItIsCalled pins that this method is
// not memoized. Once-per-conduct is the CALLER's contract — conduct-start runs
// at the first acquisition and again on promotion — and a cached plan here
// would make a promoted follower inherit the ceiling of the process it
// replaced rather than imposing its own.
func TestConductStartImposesTheSliceEveryTimeItIsCalled(t *testing.T) {
	cfg := sliceConfig(newTestConfig(t, filepath.Join(t.TempDir(), "repo")))
	root := t.TempDir()
	seededSliceDir(t, root, map[string]string{"memory.high": "8589934592", "memory.swap.max": "0"})
	w := newStartupWorld(t, cfg, worldPlatform(limits.Platform{Run: sliceRunner()}))
	w.seams.CgroupRoot = root
	c := startupConductorFor(w.world)

	for attempt := 0; attempt < 2; attempt++ {
		if err := c.ConductStart(); err != nil {
			t.Fatalf("ConductStart #%d = %v, want nil", attempt+1, err)
		}
	}

	if journalled := schedulerEvents(t, w.store, events.FleetLimits); len(journalled) != 2 {
		t.Fatalf("fleet.limits records = %d, want one per call", len(journalled))
	}
	if len(w.fleets) != 2 {
		t.Fatalf("world.fleets = %d, want a fresh scheduler per conduct-start", len(w.fleets))
	}
}

// TestConductStartPropagatesASchedulerThatCannotBeBuilt is MakeScheduler's
// error path: a conductor that cannot build its scheduler has nothing to serve
// any fleet with, so the error leaves conduct-start rather than being notified
// and swallowed.
func TestConductStartPropagatesASchedulerThatCannotBeBuilt(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	boom := errors.New("no scheduler for you")
	w := buildWorld(t, cfg, worldSchedulerFails(boom))
	c := startupConductorFor(w)

	err := c.ConductStart()

	if !errors.Is(err, boom) {
		t.Fatalf("ConductStart = %v, want the seam's own failure", err)
	}
	if c.fleet != nil {
		t.Fatalf("conduct-start kept %#v as its fleet after the seam failed", c.fleet)
	}
	if len(w.rec.notes) != 0 {
		t.Fatalf("notes = %#v; the failure was swallowed onto the notify channel", w.rec.notes)
	}
}

// -- cgroupRoot --------------------------------------------------------------

// TestResolveSliceDirComposesTheInjectedRootWithSystemdsAnswer is
// resolveSliceDir's own row: both gates, and the ROOT in the answer. Without
// the last assertion a resolveSliceDir that dropped the root would still
// return true, and every consumer would silently read the host's tree.
func TestResolveSliceDirComposesTheInjectedRootWithSystemdsAnswer(t *testing.T) {
	base := sliceConfig(newTestConfig(t, filepath.Join(t.TempDir(), "repo")))
	root := t.TempDir()
	want := filepath.Join(
		filepath.Join(root, "sys/fs/cgroup"), strings.TrimLeft(startupControlGroup, "/"),
	)

	for _, tt := range []struct {
		name   string
		mutate func(*config.Config)
		ok     bool
	}{
		{"resolved", func(*config.Config) {}, true},
		{"cgroup layer off", func(c *config.Config) { c.Worker.Limits.Cgroup = false }, false},
		{"no slice name", func(c *config.Config) { c.Fleet.Slice = "" }, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg := base
			tt.mutate(&cfg)
			w := buildWorld(t, cfg, worldPlatform(limits.Platform{Run: sliceRunner()}))
			w.seams.CgroupRoot = root

			got, ok := startupConductorFor(w).resolveSliceDir()

			if ok != tt.ok {
				t.Fatalf("resolveSliceDir ok = %v, want %v (dir %q)", ok, tt.ok, got)
			}
			if !tt.ok {
				if got != "" {
					t.Fatalf("resolveSliceDir = %q alongside false", got)
				}
				return
			}
			if got != want {
				t.Fatalf("resolveSliceDir = %q, want %q — the injected root is missing", got, want)
			}
		})
	}
}

// TestAnEmptyCgroupRootReachesEnsureSliceAsTheFilesystemRoot is the SECOND
// call site's half of the same default, and it exists because the
// resolveSliceDir row below cannot see this one.
//
// cgroupRoot() has two callers — limits.EnsureSlice's read-back and
// limits.SliceCgroupDir — and a mutant that reads the raw Seams.CgroupRoot at
// ONLY the EnsureSlice site survives every other row in this file. That is
// precisely how PR #609 happened (fleet memory
// build-verifier-gates-are-seam-blind): the parameter was threaded at three
// sites and missed at the one that mattered. "Right in one place, wrong in the
// other" is the shape, so each site needs its own row.
//
// What the surviving mutant costs on a REAL delegated host, where CgroupRoot
// is "": the read-back resolves a cwd-relative "sys/fs/cgroup/…", finds no
// control file, and journals every key UNKNOWN for a ceiling that ACTUALLY
// APPLIED. An operator is told the machine has no delegation when it has.
//
// THE CHDIR IS THE EXPERIMENT. The tree is seeded under root, CgroupRoot is
// left empty, and the process cwd is moved to root — so a relative path would
// land INSIDE the seed and read back `applied`, while the correct absolute
// "/sys/fs/cgroup/…" finds nothing (startupControlGroup is a unit name no real
// session has). The verdict is therefore INVERTED from the row below: unknown
// populated and applied empty is the PASSING answer here.
//
// Safe because no row in this file may call t.Parallel, for two independent
// reasons: the package swaps the process-global telemetry.Current (see
// harness_test.go's header), and t.Chdir itself panics in a parallel test. The second is the stronger one and it is THIS
// row's — the cwd is process-wide, so a parallel sibling would see it move.
func TestAnEmptyCgroupRootReachesEnsureSliceAsTheFilesystemRoot(t *testing.T) {
	cfg := sliceConfig(newTestConfig(t, filepath.Join(t.TempDir(), "repo")))
	root := t.TempDir()
	seededSliceDir(t, root, map[string]string{"memory.high": "8589934592", "memory.swap.max": "0"})
	w := newStartupWorld(t, cfg, worldPlatform(limits.Platform{Run: sliceRunner()}))
	// LEFT EMPTY: production's value, and injecting anything hides the mutant.
	w.seams.CgroupRoot = ""
	t.Chdir(root)

	if err := startupConductorFor(w.world).ConductStart(); err != nil {
		t.Fatalf("ConductStart = %v, want nil", err)
	}

	journalled := schedulerEvents(t, w.store, events.FleetLimits)
	if len(journalled) != 1 {
		t.Fatalf("fleet.limits records = %#v, want exactly one", journalled)
	}
	record := journalled[0]
	// APPLIED EMPTY is the assertion. Under the mutant the relative path
	// resolves into the seeded tree and both keys read back as applied.
	if applied, _ := record["applied"].([]any); len(applied) != 0 {
		t.Fatalf(
			"applied = %#v — the read-back reached the seeded tree from the CWD, so an unset CgroupRoot arrived at EnsureSlice unnormalized",
			applied,
		)
	}
	// And it really did try: unknown populated is the honest verdict for an
	// absolute /sys/fs/cgroup path this unit name cannot exist at. Without
	// this the row would also pass against an ensureSlice that read back
	// nothing at all.
	if unknown, _ := record["unknown"].([]any); len(unknown) == 0 {
		t.Fatalf("unknown = %#v, want the keys the absolute path could not observe: %#v", unknown, record)
	}
}

// TestAnEmptyCgroupRootReachesLimitsAsTheFilesystemRoot is the row every other
// CgroupRoot row structurally cannot be: the one that exercises the CALL SITES
// with the condition the default exists for.
//
// TestCgroupRootDefaultsToTheFilesystemRootOnlyWhenEmpty proves the helper in
// ISOLATION, and every slice row above injects a non-empty root — so nothing
// proved that the "" -> "/" default actually reaches limits. The surviving
// mutant is replacing both `c.cgroupRoot()` call sites with the raw field
// `c.Seams.CgroupRoot`: it compiles, go vet is silent, and all eighteen other
// rows pass, because they all inject a root.
//
// What it costs in PRODUCTION, where the field is "": filepath.Join("",
// "sys/fs/cgroup") yields the RELATIVE "sys/fs/cgroup/…". EnsureSlice's
// read-back then finds no control file and classifies every key unknown, and
// SliceCgroupDir returns that bogus relative directory alongside TRUE — so the
// probe is non-nil, pressure.Probe cannot read <rel>/memory.pressure, and it
// falls back to the HOST's /proc/pressure/memory. A fleet-scoped brake
// silently measuring the whole machine, wired and type-checked and green: the
// exact defect fleet memory build-verifier-gates-are-seam-blind records.
//
// No filesystem and no privilege are needed: SliceCgroupDir only runs the fake
// systemctl and joins strings, so the LEADING SLASH is assertable directly.
func TestAnEmptyCgroupRootReachesLimitsAsTheFilesystemRoot(t *testing.T) {
	cfg := sliceConfig(newTestConfig(t, filepath.Join(t.TempDir(), "repo")))
	w := buildWorld(t, cfg, worldPlatform(limits.Platform{Run: sliceRunner()}))
	// LEFT EMPTY on purpose — this is production's value, and injecting
	// anything at all is what hides the mutant.
	w.seams.CgroupRoot = ""

	got, ok := startupConductorFor(w).resolveSliceDir()

	if !ok {
		t.Fatalf("resolveSliceDir ok = false (dir %q), want the slice resolved", got)
	}
	want := "/sys/fs/cgroup" + startupControlGroup
	if got != want {
		t.Fatalf(
			"resolveSliceDir = %q, want %q — an unset CgroupRoot reached limits unnormalized, making the path RELATIVE",
			got, want,
		)
	}
	if !strings.HasPrefix(got, "/") {
		t.Fatalf("resolveSliceDir = %q is relative; every reader of it would resolve against the process cwd", got)
	}
}

// TestStartupPropagatesAnAnnouncementItCannotWrite is reload.AnnounceStart's
// error, the last of Startup's three statements and the only one no row
// reached.
//
// The mutant it kills is `_ = reload.AnnounceStart(c.Store); return nil`,
// which survives every other row in this file at both uids. Under it a
// conductor comes up reporting success with NO scheduler.started record — and
// that record is the only thing that closes an episode opened by a loop that
// then died, which is the whole reason Startup announces before the first
// rotation rather than after it.
//
// Induced by the same root-proof fixture the conduct-start row uses: the
// journal FILE's path occupied by a DIRECTORY, unopenable for any euid.
func TestStartupPropagatesAnAnnouncementItCannotWrite(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	// No self-registration: registerSelf cannot be the source of the error, so
	// only AnnounceStart can be.
	w := buildWorld(t, cfg)
	journalPath := w.store.JournalPath(config.SchedulerRunID)
	if err := os.MkdirAll(journalPath, 0o755); err != nil {
		t.Fatalf("occupy the journal path %s: %v", journalPath, err)
	}

	err := startupConductorFor(w).Startup(nil)

	if err == nil {
		t.Fatal("Startup(nil) = nil; the announcement was lost and the conductor reported success")
	}
	if !strings.Contains(err.Error(), journalPath) {
		t.Fatalf("Startup error %q does not name the journal %q", err, journalPath)
	}
	if !strings.Contains(err.Error(), events.SchedulerStarted) {
		t.Fatalf("Startup error %q does not name the record that was lost", err)
	}
}
