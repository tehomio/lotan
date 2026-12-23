package cli

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/herdr"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

func TestFleetSessionNamePrecedenceAndRefusal(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	cfg.Zellij.Session = " configured "

	got, err := sessionName(" flag ", cfg)
	if err != nil || got != "flag" {
		t.Fatalf("sessionName(flag) = %q, %v; want flag", got, err)
	}
	got, err = sessionName(" \t ", cfg)
	if err != nil || got != "configured" {
		t.Fatalf("sessionName(whitespace) = %q, %v; want configured", got, err)
	}
	if _, err := sessionName(" -steal", cfg); err == nil || !strings.Contains(err.Error(), "--session") {
		t.Fatalf("sessionName(leading dash) error = %v; want --session refusal", err)
	}
}

// [zellij] session is the configured session for EITHER backend: on herdr the
// resolved name reaches every call as --session and so outranks
// HERDR_SESSION, while an empty one leaves HERDR_SESSION in charge. This is
// the documented contract (tevel-mmt3jw.30), pinned so a backend-aware
// fallback is a deliberate contract change rather than a drive-by.
func TestFleetZellijSessionFallbackAddressesHerdr(t *testing.T) {
	cases := []struct {
		name, flag, configured, want string
	}{
		{name: "configured outranks HERDR_SESSION", configured: "zsess", want: "zsess"},
		{name: "flag outranks configured", flag: "fsess", configured: "zsess", want: "fsess"},
		{name: "empty falls back to HERDR_SESSION", want: "hsess"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			script := useHerdrScript(t, "rust")
			cfg := config.DefaultConfig(t.TempDir())
			cfg.Zellij.Session = tc.configured
			session, err := sessionName(tc.flag, cfg)
			if err != nil {
				t.Fatalf("sessionName: %v", err)
			}
			env := map[string]string{"HERDR_ENV": "1", "HERDR_SESSION": "hsess"}
			client, err := buildMultiplexer(cfg, "herdr", session, env)
			if err != nil {
				t.Fatalf("buildMultiplexer: %v", err)
			}
			if _, err := client.Snapshot(); err != nil {
				t.Fatalf("Snapshot: %v", err)
			}
			if len(script.calls) == 0 {
				t.Fatal("no herdr call recorded")
			}
			for _, argv := range script.calls {
				if len(argv) < 3 || argv[1] != "--session" || argv[2] != tc.want {
					t.Fatalf("herdr argv = %q; want --session %s", argv, tc.want)
				}
			}
		})
	}
}

func TestFleetExplicitConfigPath(t *testing.T) {
	if got := explicitConfigPath(options{}); got != "" {
		t.Fatalf("explicitConfigPath(empty) = %q", got)
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	if got := explicitConfigPath(options{config: "~/extra.toml"}); got != filepath.Join(home, "extra.toml") {
		t.Fatalf("explicitConfigPath = %q", got)
	}
}

func TestFleetNamedAndAmbientZellijClientsAreDistinct(t *testing.T) {
	env := map[string]string{}
	cfg := config.DefaultConfig(t.TempDir())
	ambient, err := buildMultiplexer(cfg, "zellij", "", env)
	if err != nil {
		t.Fatal(err)
	}
	bound, err := buildMultiplexer(cfg, "zellij", "named", env)
	if err != nil {
		t.Fatal(err)
	}
	if ambient == bound {
		t.Fatal("ambient and session-bound clients are the same value")
	}
	if ambient.Inside() {
		t.Fatal("ambient client was steered by the named session")
	}
	if !bound.Inside() {
		t.Fatal("session-bound client does not recognize its named session")
	}
}

func TestMultiplexerFlagOverridesConfig(t *testing.T) {
	herdrLayout := multiplexer.Layout{Grouped: true, WorkersPerTab: 3, TabsCloseWithLastWorker: true, TypesLaunchIntoShell: true}
	for _, tc := range []struct {
		name    string
		flag    string
		backend string
		env     map[string]string
		want    multiplexer.Layout
		wantErr bool
	}{
		{name: "flag herdr beats config zellij", flag: "herdr", backend: "zellij", env: map[string]string{}, want: herdrLayout},
		{name: "auto detects herdr", backend: "auto", env: map[string]string{"HERDR_ENV": "1"}, want: herdrLayout},
		{name: "auto falls back to zellij", backend: "auto", env: map[string]string{}, want: multiplexer.Layout{}},
		{name: "flag zellij beats config herdr", flag: "zellij", backend: "herdr", env: map[string]string{"HERDR_ENV": "1"}, want: multiplexer.Layout{}},
		{name: "bogus flag", flag: "bogus", backend: "auto", env: map[string]string{}, wantErr: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig(t.TempDir())
			cfg.Multiplexer.Backend = tc.backend
			cfg.Multiplexer.PanesPerTab = 3
			client, err := buildMultiplexer(cfg, tc.flag, "", tc.env)
			if tc.wantErr {
				if err == nil || client != nil {
					t.Fatalf("buildMultiplexer = %v, %v; want error and nil client", client, err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := client.Layout(); got != tc.want {
				t.Fatalf("Layout() = %+v, want %+v", got, tc.want)
			}
		})
	}
}

type fleetRoutingClient struct {
	multiplexer.Client
	insideCalls   int
	snapshotCalls int
	layoutCalls   int
}

func (c *fleetRoutingClient) Inside() bool {
	c.insideCalls++
	return false
}

func (c *fleetRoutingClient) RequireInside() error {
	c.insideCalls++
	return nil
}

func (c *fleetRoutingClient) Snapshot() (multiplexer.Snapshot, error) {
	c.snapshotCalls++
	return multiplexer.Snapshot{}, nil
}

func (c *fleetRoutingClient) Layout() multiplexer.Layout {
	c.layoutCalls++
	return multiplexer.Layout{}
}

func TestFleetSessionClientRoutesInsideChecksToAmbientAndOperationsToBound(t *testing.T) {
	ambient, bound := &fleetRoutingClient{}, &fleetRoutingClient{}
	client := buildSessionClient{ambient: ambient, operations: bound}
	_ = client.Inside()
	if err := client.RequireInside(); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Snapshot(); err != nil {
		t.Fatal(err)
	}
	_ = client.Layout()
	if ambient.insideCalls != 2 || ambient.snapshotCalls != 0 || ambient.layoutCalls != 0 ||
		bound.insideCalls != 0 || bound.snapshotCalls != 1 || bound.layoutCalls != 1 {
		t.Fatalf("routing ambient=%+v bound=%+v", ambient, bound)
	}
}

func TestFleetCompactorHasTwoPaneModesAndAnExplicitEnvironment(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	st := store.New(cfg, nil)
	outside, err := buildMultiplexer(cfg, "zellij", "", map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{"FLEET_TEST": "kept"}

	cfg.Compact.Enabled = false
	if _, err := buildCompactor(cfg, outside, st, "", "rust", env); err != nil {
		t.Fatalf("disabled no-pane compactor: %v", err)
	}
	cfg.Compact.Enabled = true
	if _, err := buildCompactor(cfg, outside, st, "", "rust", env); err == nil {
		t.Fatal("enabled no-pane compactor did not consult the launching pane")
	}
	if _, err := buildCompactor(cfg, outside, st, "terminal_7", "rust", env); err != nil {
		t.Fatalf("explicit-pane compactor: %v", err)
	}
}

func TestFleetSchedulerForwardsConstructorInputsAndAlwaysFingerprints(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	st := store.New(cfg, nil)
	revive := false
	probe := func() *pressure.Snapshot { return &pressure.Snapshot{} }
	memory := &limits.MemoryState{}
	scope := func(_, _ string) *limits.MemoryState { return memory }

	built, err := buildScheduler(cfg, zellij.Adapt(zellij.NewFake()), "session:test", st, revive, "", probe, scope)
	if err != nil {
		t.Fatalf("buildScheduler: %v", err)
	}
	if built.MuxEndpoint != "session:test" {
		t.Fatalf("MuxEndpoint = %q, want session:test", built.MuxEndpoint)
	}
	if built.SourceFingerprint == "" {
		t.Fatal("SourceFingerprint is empty with reloading disabled")
	}
	if built.MemoryProbe() == nil || built.ScopeMemory("run", "token") != memory {
		t.Fatal("constructor inputs were not forwarded")
	}
	if built.ReviveEnabled {
		t.Fatal("revive false did not reach the optional constructor field")
	}

	withDefaults, err := buildScheduler(cfg, zellij.Adapt(zellij.NewFake()), "", st, true, "", nil, nil)
	if err != nil {
		t.Fatalf("buildScheduler(nil probes): %v", err)
	}
	if withDefaults.MemoryProbe == nil {
		t.Fatal("nil memory probe was assigned after construction instead of resolved by scheduler.New")
	}
	if withDefaults.ScopeMemory != nil {
		t.Fatal("nil scope-memory reader was not forwarded verbatim")
	}
}

func TestFleetSeamsBindSchedulerToHerdrEndpoint(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	seams := buildSeams(cfg, store.New(cfg, nil), options{multiplexer: "herdr"}, "fleetA", true, nil)
	fleet, err := seams.MakeScheduler(cfg, nil, nil)
	if err != nil {
		t.Fatalf("MakeScheduler: %v", err)
	}
	got := fleet.(conductor.SchedulerFleet).MuxEndpoint
	if got != "session:fleetA" {
		t.Fatalf("MuxEndpoint = %q, want session:fleetA", got)
	}
}

func TestFleetReturnedSeamsBindRealOutputSymbols(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	seams := buildSeams(cfg, store.New(cfg, nil), options{}, "", true, nil)
	report := scheduler.TickReport{}
	for _, verbose := range []bool{false, true} {
		if got, want := seams.Render(report, verbose), renderReport(report, verbose); got != want {
			t.Fatalf("Render(verbose=%v) differs from renderReport", verbose)
		}
	}

	oldOut, oldErr := emitOut, emitErr
	t.Cleanup(func() { emitOut, emitErr = oldOut, oldErr })
	for _, asJSON := range []bool{false, true} {
		var through, direct bytes.Buffer
		emitOut = &through
		seams.Emit(map[string]any{"value": 1}, "human", asJSON)
		emitOut = &direct
		emit(map[string]any{"value": 1}, "human", asJSON)
		if through.String() != direct.String() {
			t.Fatalf("Emit(asJSON=%v) = %q, want %q", asJSON, through.String(), direct.String())
		}
	}
	var stderr bytes.Buffer
	emitErr = &stderr
	seams.Notify("registry anomaly")
	if stderr.String() != "registry anomaly\n" {
		t.Fatalf("Notify wrote %q", stderr.String())
	}
}

func TestBuildMultiplexerValidatesEnvHerdrSession(t *testing.T) {
	cfg := config.DefaultConfig(t.TempDir())
	for _, tc := range []struct {
		name, flag, session string
		env                 map[string]string
		wantErr             bool
	}{
		{"bad env session", "herdr", "", map[string]string{"HERDR_ENV": "", "HERDR_SESSION": "-bad"}, true},
		{"explicit session wins", "herdr", "named", map[string]string{"HERDR_ENV": "", "HERDR_SESSION": "-bad"}, false},
		{"valid env session", "herdr", "", map[string]string{"HERDR_ENV": "", "HERDR_SESSION": "fleet-1"}, false},
		{"no env session", "herdr", "", map[string]string{"HERDR_ENV": ""}, false},
		{"zellij unchanged", "zellij", "", map[string]string{"ZELLIJ": "0", "ZELLIJ_SESSION_NAME": "-bad"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, err := buildMultiplexer(cfg, tc.flag, tc.session, tc.env)
			if !tc.wantErr {
				if err != nil || client == nil {
					t.Fatalf("buildMultiplexer = %v, %v; want client", client, err)
				}
				return
			}
			if err == nil || !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "HERDR_SESSION") {
				t.Fatalf("err = %v; want ErrConfig naming HERDR_SESSION", err)
			}
			if msg := err.Error(); !strings.Contains(msg, "multiplexer's `--session`") || strings.Contains(msg, "zellij --session") {
				t.Fatalf("err = %q; want neutral multiplexer wording, not zellij-specific", msg)
			}
		})
	}
}

// fleetTieClient answers PaneIDFromEnv with a fixed tag so a test can tell
// which of two clients a call reached.
type fleetTieClient struct {
	multiplexer.Client
	tag string
}

func (c fleetTieClient) PaneIDFromEnv(map[string]string) string { return c.tag }

func (c fleetTieClient) ServerInstance(reuse bool) (string, error) {
	return fmt.Sprintf("%s/%t", c.tag, reuse), nil
}

func TestFleetSessionClientRoutesServerInstanceToOperations(t *testing.T) {
	client := buildSessionClient{ambient: fleetTieClient{tag: "ambient"}, operations: fleetTieClient{tag: "bound"}}
	for reuse, want := range map[bool]string{true: "bound/true", false: "bound/false"} {
		if got, err := client.ServerInstance(reuse); got != want || err != nil {
			t.Fatalf("ServerInstance(%t) reached %q, %v; want %s", reuse, got, err, want)
		}
	}
}

func TestFleetSessionClientRoutesPaneIDFromEnvToOperations(t *testing.T) {
	client := buildSessionClient{ambient: fleetTieClient{tag: "ambient"}, operations: fleetTieClient{tag: "bound"}}
	if got := client.PaneIDFromEnv(map[string]string{}); got != "bound" {
		t.Fatalf("PaneIDFromEnv reached %q, want bound", got)
	}
}

func TestDirectSchedulerBindsHerdrEndpoint(t *testing.T) {
	cases := []struct {
		name, session string
		env           map[string]string
		want          string
	}{
		{"explicit session", "fleetB", map[string]string{}, "session:fleetB"},
		{"session from env", "", map[string]string{herdr.EnvSession: "envS"}, "session:envS"},
		{"socket fallback", "", map[string]string{herdr.EnvSocketPath: "/s"}, "socket:/s"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig(t.TempDir())
			e := tickExecution{cfg: cfg, commandOptions: options{multiplexer: "herdr"}, session: tc.session, store: store.New(cfg, nil)}
			s, err := e.directScheduler(tc.env)
			if err != nil {
				t.Fatalf("directScheduler: %v", err)
			}
			if s.MuxEndpoint != tc.want {
				t.Fatalf("MuxEndpoint = %q, want %q", s.MuxEndpoint, tc.want)
			}
		})
	}
}

// TestFleetSeamsBindSchedulerToEnvHerdrSession pins buildSeams' env-derived
// path: with no explicit session, the scheduler binds to the process
// environment's HERDR_SESSION.
func TestFleetSeamsBindSchedulerToEnvHerdrSession(t *testing.T) {
	t.Setenv(herdr.EnvSession, "envS")
	t.Setenv(herdr.EnvSocketPath, "/s")
	cfg := config.DefaultConfig(t.TempDir())
	seams := buildSeams(cfg, store.New(cfg, nil), options{multiplexer: "herdr"}, "", true, nil)
	fleet, err := seams.MakeScheduler(cfg, nil, nil)
	if err != nil {
		t.Fatalf("MakeScheduler: %v", err)
	}
	if got := fleet.(conductor.SchedulerFleet).MuxEndpoint; got != "session:envS" {
		t.Fatalf("MuxEndpoint = %q, want session:envS", got)
	}
}

// TestFleetSchedulerCarriesTheAssetRoots: buildScheduler hands the scheduler
// the resolved asset roots — the rendered/core directories under the home for
// a consumer repository, whatever its [repo] mode.
func TestFleetSchedulerCarriesTheAssetRoots(t *testing.T) {
	repo, home := verifyEnv(t)
	cfg := config.DefaultConfig(repo)
	cfg.Repo.Mode = config.RepoModeStealth
	st := store.New(cfg, nil)

	built, err := buildScheduler(cfg, zellij.Adapt(zellij.NewFake()), "", st, false, "", nil, nil)
	if err != nil {
		t.Fatalf("buildScheduler: %v", err)
	}
	if built.Roots == nil || !built.Roots.Stealth {
		t.Fatalf("stealth Roots = %+v, want non-nil with Stealth set", built.Roots)
	}
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(layout.RepoDir, config.RenderedDirName); built.Roots.RenderedRoot != want || !strings.HasPrefix(want, home) {
		t.Errorf("RenderedRoot = %q, want %q under %q", built.Roots.RenderedRoot, want, home)
	}

	// Outside the Lotan source checkout the [repo] mode never moves the roots
	// back into the checkout.
	cfg.Repo.Mode = config.RepoModeCommitted
	committed, err := buildScheduler(cfg, zellij.Adapt(zellij.NewFake()), "", st, false, "", nil, nil)
	if err != nil {
		t.Fatalf("buildScheduler(committed): %v", err)
	}
	if committed.Roots == nil || !committed.Roots.Stealth || committed.Roots.RenderedRoot != built.Roots.RenderedRoot {
		t.Errorf("committed-mode Roots = %+v, want the consumer roots %+v", committed.Roots, built.Roots)
	}
}
