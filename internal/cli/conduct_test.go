package cli

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/health"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

func TestConductEntriesReturnBothConductorCodesAndForwardValues(t *testing.T) {
	oldRun, oldSeams, oldWatch := conductorRun, seamsFor, watchFor
	t.Cleanup(func() { conductorRun, seamsFor, watchFor = oldRun, oldSeams, oldWatch })
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return nil, nil }
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		return conductor.Seams{}
	}

	verbs := []struct {
		name       string
		run        func([]string, options, string, io.Writer, io.Writer) int
		argv       []string
		prepare    func(*testing.T, string) options
		assertReg  func(*testing.T, *fleets.Registration)
		rawSession string
	}{
		{
			name: loopSubcommand, run: runLoopSubcommand,
			argv: []string{"--max-ticks", "2", "--no-reload", "--verbose"}, rawSession: "loop-session",
			prepare: func(t *testing.T, state string) options {
				conductRemoveZellijEnv(t)
				repo := t.TempDir()
				// A registered fleet is what lets a detached loop run
				// ([[fleets]] is retired and declares none).
				ts := events.FormatTS(time.Now())
				reg := fleets.Registration{Domain: "rust", TabBase: "Rust", Source: fleets.SourceServe, RegisteredAt: ts, UpdatedAt: ts}
				if _, err := fleets.Register(state, reg); err != nil {
					t.Fatal(err)
				}
				return options{repo: repo, stateDir: state, json: true}
			},
			assertReg: func(t *testing.T, reg *fleets.Registration) {
				if reg != nil {
					t.Fatalf("loop outside registration = %#v, want nil", reg)
				}
			},
		},
		{
			name: serveSubcommand, run: runServeSubcommand,
			argv: []string{"--max-ticks", "2", "--no-reload", "--verbose"}, rawSession: "serve-session",
			prepare: func(t *testing.T, state string) options {
				repo := filepath.Join(t.TempDir(), "lotan")
				if err := os.Mkdir(repo, 0o755); err != nil {
					t.Fatal(err)
				}
				return options{repo: repo, stateDir: state, json: true}
			},
			assertReg: func(t *testing.T, reg *fleets.Registration) {
				// A single fleet's default tab base is the repository's name.
				if reg == nil || reg.Domain != singleFleetRegistryName || reg.TabBase != "lotan" {
					t.Fatalf("serve registration = %#v", reg)
				}
			},
		},
		{
			name: attachSubcommand, run: runAttachSubcommand,
			argv: []string{"--max-ticks", "2", "--no-reload", "--verbose"}, rawSession: "attach-session",
			prepare: func(t *testing.T, state string) options {
				conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "1", zellij.EnvPaneID: "42"})
				useZellijScript(t, "attach-session", 42)
				return options{repo: t.TempDir(), stateDir: state, json: true}
			},
			assertReg: func(t *testing.T, reg *fleets.Registration) {
				if reg == nil || reg.Domain != singleFleetRegistryName || reg.HomePaneID == nil || *reg.HomePaneID != "terminal_42" {
					t.Fatalf("attach registration = %#v", reg)
				}
			},
		},
	}
	for _, verb := range verbs {
		for _, wantCode := range []int{0, 1} {
			t.Run(fmt.Sprintf("%s-code-%d", verb.name, wantCode), func(t *testing.T) {
				state := t.TempDir()
				opts := verb.prepare(t, state)
				var gotReg *fleets.Registration
				conductorRun = func(_ config.Config, _ *store.Store, _ conductor.Seams, _ float64,
					maxTicks int, asJSON, verbose bool, reg *fleets.Registration,
				) (int, error) {
					if maxTicks != 2 || !asJSON || !verbose {
						t.Fatalf("forwarded max/json/verbose = %d/%v/%v", maxTicks, asJSON, verbose)
					}
					gotReg = reg
					return wantCode, nil
				}
				var stdout, stderr bytes.Buffer
				if got := verb.run(verb.argv, opts, verb.rawSession, &stdout, &stderr); got != wantCode || stderr.Len() != 0 {
					t.Fatalf("exit=%d want=%d stderr=%q", got, wantCode, stderr.String())
				}
				verb.assertReg(t, gotReg)
			})
		}
	}
}

func conductSetZellijEnv(t *testing.T, values map[string]string) {
	t.Helper()
	conductRestoreEnv(t, []string{zellij.EnvInside, zellij.EnvSession, zellij.EnvPaneID})
	for _, key := range []string{zellij.EnvInside, zellij.EnvSession, zellij.EnvPaneID} {
		_ = os.Unsetenv(key)
	}
	for key, value := range values {
		if err := os.Setenv(key, value); err != nil {
			t.Fatal(err)
		}
	}
}

func conductRemoveZellijEnv(t *testing.T) { t.Helper(); conductSetZellijEnv(t, nil) }

func conductRestoreEnv(t *testing.T, keys []string) {
	t.Helper()
	type conductEnvValue struct {
		value   string
		present bool
	}
	before := make(map[string]conductEnvValue, len(keys))
	for _, key := range keys {
		value, present := os.LookupEnv(key)
		before[key] = conductEnvValue{value, present}
	}
	t.Cleanup(func() {
		for key, old := range before {
			if old.present {
				_ = os.Setenv(key, old.value)
			} else {
				_ = os.Unsetenv(key)
			}
		}
	})
}

func TestConductServeForwardsNormalizedRegistrationFlagsAndExitCode(t *testing.T) {
	repo, state := t.TempDir(), t.TempDir()
	oldRun, oldSeams, oldWatch := conductorRun, seamsFor, watchFor
	t.Cleanup(func() { conductorRun, seamsFor, watchFor = oldRun, oldSeams, oldWatch })

	var gotSession string
	var gotRevive bool
	seamsFor = func(_ config.Config, _ *store.Store, _ options, session string, revive bool, watch reload.Poller) conductor.Seams {
		gotSession, gotRevive = session, revive
		if reflect.TypeOf(watch) != reflect.TypeOf((*reload.SourceWatch)(nil)) || !reflect.ValueOf(watch).IsNil() {
			t.Fatalf("watch = %#v, want typed *reload.SourceWatch nil", watch)
		}
		return conductor.Seams{}
	}
	watchFor = func(_ config.Config, enabled bool, explicit string) (*reload.SourceWatch, error) {
		if enabled || explicit != "" {
			t.Fatalf("WatchFor args enabled=%v explicit=%q", enabled, explicit)
		}
		return nil, nil
	}
	var gotReg *fleets.Registration
	var gotInterval float64
	var gotMax int
	var gotJSON, gotVerbose bool
	conductorRun = func(_ config.Config, _ *store.Store, _ conductor.Seams, interval float64,
		maxTicks int, asJSON, verbose bool, reg *fleets.Registration,
	) (int, error) {
		gotReg, gotInterval, gotMax = reg, interval, maxTicks
		gotJSON, gotVerbose = asJSON, verbose
		return 1, nil
	}
	var stdout, stderr bytes.Buffer
	got := runServeSubcommand([]string{"--tab", "Fleet Tab", "--interval", "1.5", "--max-ticks", "3", "--no-reload", "--no-revive", "--verbose"},
		options{repo: repo, stateDir: state, json: true}, " fixture ", &stdout, &stderr)
	if got != 1 || stderr.Len() != 0 {
		t.Fatalf("exit=%d stderr=%q", got, stderr.String())
	}
	if gotReg == nil || gotReg.Domain != singleFleetRegistryName || gotReg.TabBase != "Fleet Tab" {
		t.Fatalf("registration = %#v", gotReg)
	}
	if gotSession != "fixture" || gotRevive || gotInterval != 1.5 || gotMax != 3 || !gotJSON || !gotVerbose {
		t.Fatalf("forwarding session=%q revive=%v interval=%v max=%d json=%v verbose=%v", gotSession, gotRevive, gotInterval, gotMax, gotJSON, gotVerbose)
	}
}

func TestConductIntervalMaxTicksWatchAndReloadError(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = t.TempDir()
	cfg.PollIntervalSeconds = 7
	cfg.Zellij.Session = "configured"
	oldRun, oldSeams, oldWatch := conductorRun, seamsFor, watchFor
	t.Cleanup(func() { conductorRun, seamsFor, watchFor = oldRun, oldSeams, oldWatch })

	var gotInterval float64
	var gotMax int
	var runCalls int
	conductorRun = func(_ config.Config, _ *store.Store, _ conductor.Seams, interval float64,
		maxTicks int, _, _ bool, _ *fleets.Registration,
	) (int, error) {
		runCalls++
		gotInterval, gotMax = interval, maxTicks
		return exitOK, nil
	}
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		return conductor.Seams{}
	}
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return nil, nil }
	if got := runConduct(cfg, options{}, "", conductFlags{maxTicks: 4, noReload: true}, nil, io.Discard); got != exitOK {
		t.Fatalf("absent interval exit = %d", got)
	}
	if gotInterval != 7 || gotMax != 4 {
		t.Fatalf("absent interval forwarded interval=%v max=%d", gotInterval, gotMax)
	}
	given := conductFlags{interval: conductOptionalFloat{value: 1.25, set: true}, noReload: true}
	if got := runConduct(cfg, options{}, "", given, nil, io.Discard); got != exitOK || gotInterval != 1.25 {
		t.Fatalf("given interval exit=%d interval=%v", got, gotInterval)
	}
	before := runCalls
	invalid := conductFlags{interval: conductOptionalFloat{value: -1, set: true}, noReload: true}
	if got := runConduct(cfg, options{}, "", invalid, nil, io.Discard); got != exitError || runCalls != before {
		t.Fatalf("invalid interval exit=%d runCalls=%d, before=%d", got, runCalls, before)
	}

	watchCalled := false
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) {
		watchCalled = true
		return nil, errors.New("factory failed")
	}
	before = runCalls
	var stderr bytes.Buffer
	if got := runConduct(cfg, options{}, "", conductFlags{}, nil, &stderr); got != exitError || !watchCalled || runCalls != before || !strings.Contains(stderr.String(), "reload") {
		t.Fatalf("watch refusal exit=%d called=%v runs=%d stderr=%q", got, watchCalled, runCalls, stderr.String())
	}
}

func TestConductTickRegisteredRouteForwardsFlagsAndBothExitCodes(t *testing.T) {
	oldRotate, oldSeams := conductorRotateOnce, seamsFor
	t.Cleanup(func() { conductorRotateOnce, seamsFor = oldRotate, oldSeams })
	for _, tc := range []struct {
		name    string
		argv    []string
		code    int
		revive  bool
		verbose bool
	}{
		{"healthy-default-revive", nil, 0, true, false},
		{"failed-no-revive-verbose", []string{"--no-revive", "--verbose"}, 1, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, state := t.TempDir(), t.TempDir()
			if _, err := fleets.Register(state, conductRegistration("rust", "Rust", nil, fleets.SourceServe)); err != nil {
				t.Fatal(err)
			}
			var gotRevive bool
			seamsFor = func(_ config.Config, _ *store.Store, _ options, _ string, revive bool, watch reload.Poller) conductor.Seams {
				gotRevive = revive
				if watch != nil {
					t.Fatalf("tick watcher = %#v, want nil", watch)
				}
				return conductor.Seams{}
			}
			var gotJSON, gotVerbose bool
			conductorRotateOnce = func(_ config.Config, _ *store.Store, _ conductor.Seams, asJSON, verbose bool) (conductor.RotationOutcome, error) {
				gotJSON, gotVerbose = asJSON, verbose
				return conductor.RotationOutcome{Code: tc.code}, nil
			}
			var stderr bytes.Buffer
			got := runTickSubcommand(tc.argv, options{repo: repo, stateDir: state, json: true}, "", io.Discard, &stderr)
			if got != tc.code || gotRevive != tc.revive || !gotJSON || gotVerbose != tc.verbose || stderr.Len() != 0 {
				t.Fatalf("exit=%d revive=%v json=%v verbose=%v stderr=%q", got, gotRevive, gotJSON, gotVerbose, stderr.String())
			}
		})
	}
}

func TestConductSessionPrecedenceAndLeadingDashRefusal(t *testing.T) {
	repo, state := t.TempDir(), t.TempDir()
	configPath := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(configPath, []byte("[zellij]\nsession = \"configured\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	opts := options{repo: repo, stateDir: state, config: configPath}
	oldRun, oldSeams, oldWatch := conductorRun, seamsFor, watchFor
	t.Cleanup(func() { conductorRun, seamsFor, watchFor = oldRun, oldSeams, oldWatch })
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return nil, nil }
	conductorRun = func(config.Config, *store.Store, conductor.Seams, float64, int, bool, bool, *fleets.Registration) (int, error) {
		return 0, nil
	}
	var sessions []string
	var revives []bool
	seamsFor = func(_ config.Config, _ *store.Store, _ options, session string, revive bool, _ reload.Poller) conductor.Seams {
		sessions = append(sessions, session)
		revives = append(revives, revive)
		return conductor.Seams{}
	}
	for _, raw := range []string{"flagged", "", "   "} {
		var stderr bytes.Buffer
		if got := runServeSubcommand([]string{"--no-reload"}, opts, raw, io.Discard, &stderr); got != exitOK {
			t.Fatalf("session %q exit=%d stderr=%q", raw, got, stderr.String())
		}
	}
	if !reflect.DeepEqual(sessions, []string{"flagged", "configured", "configured"}) {
		t.Fatalf("resolved sessions = %v", sessions)
	}
	if !reflect.DeepEqual(revives, []bool{true, true, true}) {
		t.Fatalf("default conduct revives = %v", revives)
	}
	before := len(sessions)
	var stderr bytes.Buffer
	if got := runServeSubcommand([]string{"--no-reload"}, opts, "-other", io.Discard, &stderr); got != exitError || len(sessions) != before {
		t.Fatalf("leading-dash exit=%d calls=%d stderr=%q", got, len(sessions), stderr.String())
	}
	entries, err := os.ReadDir(state)
	if err != nil || len(entries) != 0 {
		t.Fatalf("registry mutated: entries=%v err=%v", entries, err)
	}
}

func TestConductAttachRejectsLeadingDashSessionBeforeInsideCheck(t *testing.T) {
	conductRemoveZellijEnv(t)
	oldRun := conductorRun
	t.Cleanup(func() { conductorRun = oldRun })
	runCalls := 0
	conductorRun = func(config.Config, *store.Store, conductor.Seams, float64, int, bool, bool, *fleets.Registration) (int, error) {
		runCalls++
		return 0, nil
	}
	state := t.TempDir()
	var stderr bytes.Buffer
	got := runAttachSubcommand(
		[]string{"--no-reload"},
		options{repo: t.TempDir(), stateDir: state},
		"-other",
		io.Discard,
		&stderr,
	)
	if got != exitError || runCalls != 0 || !strings.Contains(stderr.String(), "--session") {
		t.Fatalf("exit=%d runCalls=%d stderr=%q", got, runCalls, stderr.String())
	}
	if strings.Contains(stderr.String(), "inside zellij") {
		t.Fatalf("session refusal was masked by inside-zellij check: %q", stderr.String())
	}
	entries, err := os.ReadDir(state)
	if err != nil || len(entries) != 0 {
		t.Fatalf("registry mutated before session refusal: entries=%v err=%v", entries, err)
	}
}

func TestConductStartupRefusalsAreEnvironmentIndependent(t *testing.T) {
	conductRemoveZellijEnv(t)
	oldRun := conductorRun
	t.Cleanup(func() { conductorRun = oldRun })
	calls := 0
	conductorRun = func(config.Config, *store.Store, conductor.Seams, float64, int, bool, bool, *fleets.Registration) (int, error) {
		calls++
		return 0, nil
	}
	for _, tc := range []struct {
		name string
		run  func([]string, options, string, io.Writer, io.Writer) int
	}{
		{serveSubcommand, runServeSubcommand}, {attachSubcommand, runAttachSubcommand},
	} {
		state := t.TempDir()
		var stderr bytes.Buffer
		if got := tc.run([]string{"--no-reload"}, options{repo: t.TempDir(), stateDir: state}, "", io.Discard, &stderr); got != exitError {
			t.Fatalf("%s exit=%d stderr=%q", tc.name, got, stderr.String())
		}
		entries, err := os.ReadDir(state)
		if err != nil || len(entries) != 0 {
			t.Fatalf("%s registry mutated: %v %v", tc.name, entries, err)
		}
	}
	if calls != 0 {
		t.Fatalf("conductor called %d times", calls)
	}
}

func TestConductEntryIntervalTriStateAndMaxTicks(t *testing.T) {
	repo, state := t.TempDir(), t.TempDir()
	oldRun, oldSeams, oldWatch := conductorRun, seamsFor, watchFor
	t.Cleanup(func() { conductorRun, seamsFor, watchFor = oldRun, oldSeams, oldWatch })
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return nil, nil }
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		return conductor.Seams{}
	}
	var intervals []float64
	var maxes []int
	conductorRun = func(_ config.Config, _ *store.Store, _ conductor.Seams, interval float64, max int, _ bool, _ bool, _ *fleets.Registration) (int, error) {
		intervals, maxes = append(intervals, interval), append(maxes, max)
		return 0, nil
	}
	opts := options{repo: repo, stateDir: state}
	for _, argv := range [][]string{{"--no-reload"}, {"--interval", "0", "--max-ticks", "0", "--no-reload"}, {"--max-ticks", "9", "--no-reload"}} {
		if got := runServeSubcommand(argv, opts, "session", io.Discard, io.Discard); got != exitOK {
			t.Fatalf("argv %v exit=%d", argv, got)
		}
	}
	if !reflect.DeepEqual(intervals, []float64{30, 0, 30}) || !reflect.DeepEqual(maxes, []int{0, 0, 9}) {
		t.Fatalf("intervals/maxes = %v/%v", intervals, maxes)
	}
	before := len(intervals)
	if got := runServeSubcommand([]string{"--interval", "-1", "--no-reload"}, opts, "session", io.Discard, io.Discard); got != exitError || len(intervals) != before {
		t.Fatalf("invalid interval exit=%d runs=%d", got, len(intervals))
	}
	entries, err := os.ReadDir(state)
	if err != nil || len(entries) != 0 {
		t.Fatalf("invalid interval mutated registry: %v %v", entries, err)
	}
}

func TestConductWatchRoutesAndExplicitConfig(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir, cfg.Zellij.Session, cfg.Reload.Enabled = t.TempDir(), "session", true
	oldRun, oldSeams, oldWatch := conductorRun, seamsFor, watchFor
	t.Cleanup(func() { conductorRun, seamsFor, watchFor = oldRun, oldSeams, oldWatch })
	conductorRun = func(config.Config, *store.Store, conductor.Seams, float64, int, bool, bool, *fleets.Registration) (int, error) {
		return 0, nil
	}
	watcher := &reload.SourceWatch{}
	var watchArgs []string
	watchFor = func(_ config.Config, enabled bool, explicit string) (*reload.SourceWatch, error) {
		watchArgs = append(watchArgs, fmt.Sprintf("%v:%s", enabled, explicit))
		if enabled {
			return watcher, nil
		}
		return nil, nil
	}
	var received []reload.Poller
	seamsFor = func(_ config.Config, _ *store.Store, _ options, _ string, _ bool, watch reload.Poller) conductor.Seams {
		received = append(received, watch)
		return conductor.Seams{}
	}
	if got := runConduct(cfg, options{config: "/explicit.toml"}, "", conductFlags{}, nil, io.Discard); got != 0 {
		t.Fatal(got)
	}
	if got := runConduct(cfg, options{}, "", conductFlags{}, nil, io.Discard); got != 0 {
		t.Fatal(got)
	}
	if got := runConduct(cfg, options{}, "", conductFlags{noReload: true}, nil, io.Discard); got != 0 {
		t.Fatal(got)
	}
	if !reflect.DeepEqual(watchArgs, []string{"true:/explicit.toml", "true:", "false:"}) {
		t.Fatalf("watch args = %v", watchArgs)
	}
	if received[0] != watcher || received[1] != watcher {
		t.Fatalf("enabled watcher not forwarded unchanged")
	}
	if reflect.TypeOf(received[2]) != reflect.TypeOf((*reload.SourceWatch)(nil)) || !reflect.ValueOf(received[2]).IsNil() {
		t.Fatalf("disabled watch = %#v", received[2])
	}
}

func TestConductWatchFactoryErrorRefusesEntryAfterSessionGate(t *testing.T) {
	oldRun, oldWatch := conductorRun, watchFor
	t.Cleanup(func() { conductorRun, watchFor = oldRun, oldWatch })
	watchCalls, runCalls := 0, 0
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) {
		watchCalls++
		return nil, errors.New("watch boom")
	}
	conductorRun = func(config.Config, *store.Store, conductor.Seams, float64, int, bool, bool, *fleets.Registration) (int, error) {
		runCalls++
		return 0, nil
	}
	var stderr bytes.Buffer
	got := runServeSubcommand([]string{}, options{repo: t.TempDir(), stateDir: t.TempDir()}, "known-session", io.Discard, &stderr)
	if got != exitError || watchCalls != 1 || runCalls != 0 || !strings.Contains(stderr.String(), "reload") || strings.Contains(stderr.String(), "no zellij session") {
		t.Fatalf("exit=%d watch=%d run=%d stderr=%q", got, watchCalls, runCalls, stderr.String())
	}
}

func TestConductTickDirectErrorReportsAnomaliesWithoutSeamsOrOutput(t *testing.T) {
	conductRemoveZellijEnv(t)
	state := t.TempDir()
	registryDir := fleets.RegistryDir(state)
	if err := os.MkdirAll(registryDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(registryDir, "bad.json"), []byte("{"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldSeams, oldErr, oldOut := seamsFor, emitErr, emitOut
	t.Cleanup(func() { seamsFor, emitErr, emitOut = oldSeams, oldErr, oldOut })
	seamCalls := 0
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		seamCalls++
		return conductor.Seams{}
	}
	var stderr, leaked, emitted bytes.Buffer
	emitErr, emitOut = &leaked, &emitted
	if got := runTickSubcommand(nil, options{repo: t.TempDir(), stateDir: state}, "", io.Discard, &stderr); got != exitError {
		t.Fatalf("direct tick exit=%d stderr=%q", got, stderr.String())
	}
	if seamCalls != 0 || emitted.Len() != 0 || !strings.Contains(stderr.String(), "fleet registry:") || !strings.Contains(stderr.String(), "zellij") {
		t.Fatalf("seams=%d output=%q stderr=%q", seamCalls, emitted.String(), stderr.String())
	}
	// The diagnostics belong to the injected writer, never the package-level
	// emitErr (the real os.Stderr outside tests).
	if leaked.Len() != 0 {
		t.Fatalf("direct tick leaked to emitErr: %q", leaked.String())
	}
}

func TestConductTickClosesHealthyOwnerEpisode(t *testing.T) {
	repo, state := t.TempDir(), t.TempDir()
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = state
	if _, err := fleets.Register(state, conductRegistration("rust", "Rust", nil, fleets.SourceServe)); err != nil {
		t.Fatal(err)
	}
	st := store.New(cfg, nil)
	h := &health.TickHealth{}
	if !health.RecordFailure(st, h, errors.New("stale"), nil, "rust") {
		t.Fatal("failed to open episode")
	}
	board, err := st.LoadBoard()
	if err != nil || !board.HealthFor("rust").Failing() {
		t.Fatalf("precondition failing=%v err=%v", board.HealthFor("rust").Failing(), err)
	}
	oldRotate, oldSeams := conductorRotateOnce, seamsFor
	t.Cleanup(func() { conductorRotateOnce, seamsFor = oldRotate, oldSeams })
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		return conductor.Seams{}
	}
	conductorRotateOnce = func(config.Config, *store.Store, conductor.Seams, bool, bool) (conductor.RotationOutcome, error) {
		return conductor.RotationOutcome{HealthyOwners: []string{"rust"}}, nil
	}
	if got := runTickSubcommand(nil, options{repo: repo, stateDir: state}, "", io.Discard, io.Discard); got != 0 {
		t.Fatal(got)
	}
	board, err = st.LoadBoard()
	if err != nil || board.HealthFor("rust").Failing() {
		t.Fatalf("episode remains failing=%v err=%v", board.HealthFor("rust").Failing(), err)
	}
}

// TestConductRefusesTheDomainFlag pins that no conductor command names a fleet
// by flag: --domain is an unknown option on tick, loop, serve and attach, and
// nothing runs or registers.
// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#No command accepts `--domain`
func TestConductRefusesTheDomainFlag(t *testing.T) {
	conductRemoveZellijEnv(t)
	oldRun := conductorRun
	t.Cleanup(func() { conductorRun = oldRun })
	called := 0
	conductorRun = func(config.Config, *store.Store, conductor.Seams, float64, int, bool, bool, *fleets.Registration) (int, error) {
		called++
		return 0, nil
	}
	for _, c := range []struct {
		name string
		run  func([]string, options, string, io.Writer, io.Writer) int
	}{
		{tickSubcommand, runTickSubcommand}, {loopSubcommand, runLoopSubcommand},
		{serveSubcommand, runServeSubcommand}, {attachSubcommand, runAttachSubcommand},
	} {
		state := t.TempDir()
		var stdout, stderr bytes.Buffer
		got := c.run([]string{"--domain", "x", "--no-reload"}, options{repo: t.TempDir(), stateDir: state}, "session", &stdout, &stderr)
		if got != exitUsage || called != 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "unrecognized arguments: --domain") {
			t.Fatalf("%s --domain x exit=%d called=%d stdout=%q stderr=%q", c.name, got, called, stdout.String(), stderr.String())
		}
		if entries, err := os.ReadDir(state); err != nil || len(entries) != 0 {
			t.Fatalf("%s refused registry=%v err=%v", c.name, entries, err)
		}
	}
}

// TestConductRefusesResidueAndBadValues pins the pflag argv layer: the
// bare "--" marker and stray words are refused as unrecognized arguments,
// a trailing value option reports "expected one argument".
func TestConductRefusesResidueAndBadValues(t *testing.T) {
	conductRemoveZellijEnv(t)
	cases := []struct {
		name string
		run  func([]string, options, string, io.Writer, io.Writer) int
		argv []string
		want string
	}{}
	for _, c := range []struct {
		name string
		run  func([]string, options, string, io.Writer, io.Writer) int
	}{
		{tickSubcommand, runTickSubcommand}, {loopSubcommand, runLoopSubcommand},
		{serveSubcommand, runServeSubcommand}, {attachSubcommand, runAttachSubcommand},
	} {
		for argv, want := range map[string]string{
			"--":     "unrecognized arguments: --",
			"extra":  "unrecognized arguments: extra",
			"--nope": "unrecognized arguments: --nope",
		} {
			args := []string{argv}
			cases = append(cases, struct {
				name string
				run  func([]string, options, string, io.Writer, io.Writer) int
				argv []string
				want string
			}{c.name + " " + argv, c.run, args, want})
		}
	}
	cases = append(cases, struct {
		name string
		run  func([]string, options, string, io.Writer, io.Writer) int
		argv []string
		want string
	}{"loop last --max-ticks", runLoopSubcommand, []string{"--max-ticks"}, "argument --max-ticks: expected one argument"})
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := tc.run(tc.argv, options{}, "", &stdout, &stderr); got != exitUsage {
				t.Fatalf("exit = %d, want %d (stderr %q)", got, exitUsage, stderr.String())
			}
			if stdout.Len() != 0 || !strings.Contains(stderr.String(), tc.want) || !strings.Contains(stderr.String(), "usage:") {
				t.Fatalf("streams stdout=%q stderr=%q, want %q", stdout.String(), stderr.String(), tc.want)
			}
		})
	}
	var stdout, stderr bytes.Buffer
	if got := runLoopSubcommand([]string{"--max-ticks", "x"}, options{}, "", &stdout, &stderr); got != exitUsage {
		t.Fatalf("--max-ticks x exit = %d, want %d", got, exitUsage)
	}
	// pflag's InvalidValueError text names the flag and the bad value.
	if want := "lotan: invalid argument \"x\" for \"--max-ticks\" flag: must be an integer\n"; !strings.HasPrefix(stderr.String(), want) || stdout.Len() != 0 {
		t.Fatalf("--max-ticks x stdout=%q stderr=%q, want prefix %q", stdout.String(), stderr.String(), want)
	}
}

func TestConductRegistrationDefaultsTheTabBase(t *testing.T) {
	if got := conductRegistration("ops", "", nil, fleets.SourceServe).TabBase; got != "Ops" {
		t.Errorf("TabBase = %q, want Ops", got)
	}
	if got := conductRegistration("ops", "  Custom ", nil, fleets.SourceServe).TabBase; got != "Custom" {
		t.Errorf("TabBase = %q, want Custom", got)
	}
}

func TestServeOnHerdrNeedsNoSession(t *testing.T) {
	for _, tc := range []struct {
		name       string
		mux        string
		wantCalled int
		wantCode   int
		wantStderr string
	}{
		{name: "herdr proceeds", mux: "herdr", wantCalled: 1, wantCode: 1},
		{name: "zellij refuses", mux: "zellij", wantCode: exitError, wantStderr: "no zellij session to work against"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			conductRemoveZellijEnv(t)
			oldRun, oldSeams, oldWatch := conductorRun, seamsFor, watchFor
			t.Cleanup(func() { conductorRun, seamsFor, watchFor = oldRun, oldSeams, oldWatch })
			watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return nil, nil }
			seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
				return conductor.Seams{}
			}
			calls := 0
			var gotReg *fleets.Registration
			conductorRun = func(_ config.Config, _ *store.Store, _ conductor.Seams, _ float64,
				_ int, _, _ bool, reg *fleets.Registration,
			) (int, error) {
				calls++
				gotReg = reg
				return 1, nil
			}
			var stdout, stderr bytes.Buffer
			got := runServeSubcommand([]string{"--max-ticks", "1", "--no-reload"},
				options{repo: t.TempDir(), stateDir: t.TempDir(), multiplexer: tc.mux}, "", &stdout, &stderr)
			if got != tc.wantCode || calls != tc.wantCalled {
				t.Fatalf("exit=%d calls=%d stderr=%q; want exit=%d calls=%d", got, calls, stderr.String(), tc.wantCode, tc.wantCalled)
			}
			if tc.wantStderr == "" && stderr.Len() != 0 {
				t.Fatalf("stderr=%q, want empty", stderr.String())
			}
			if !strings.Contains(stderr.String(), tc.wantStderr) {
				t.Fatalf("stderr=%q, want %q", stderr.String(), tc.wantStderr)
			}
			if tc.wantCalled == 1 && (gotReg == nil || gotReg.Domain != singleFleetRegistryName) {
				t.Fatalf("registration=%#v", gotReg)
			}
		})
	}
}
