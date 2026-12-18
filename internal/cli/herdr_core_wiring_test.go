package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/herdr"
	"github.com/tehomio/lotan/internal/herdrcore"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

// refusingBackendRunner fails the test if anything runs a command through the
// backend runner it is installed as.
type refusingBackendRunner struct {
	t       *testing.T
	backend string
}

func (r refusingBackendRunner) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	r.t.Helper()
	r.t.Errorf("%s command attempted on herdr-core: %q", r.backend, argv)
	return process.CommandResult{}, &process.CommandFailed{Result: process.CommandResult{Argv: argv, ReturnCode: 1}}
}

// installHerdrCore makes every herdr-core client this package builds drive a
// fresh FakeHC and refuses any herdr or zellij invocation. It also scrubs the
// ambient hc markers so a test sees only the environment it sets itself
// (markers count by presence: os.Unsetenv, never Setenv(k, "")).
func installHerdrCore(t *testing.T) *herdrcore.FakeHC {
	t.Helper()
	fake := herdrcore.NewFakeHC()
	herdrCoreRunner = fake
	herdrRunner = refusingBackendRunner{t: t, backend: "herdr"}
	zellijRunner = refusingBackendRunner{t: t, backend: "zellij"}
	t.Cleanup(func() {
		herdrCoreRunner = nil
		herdrRunner = nil
		zellijRunner = nil
	})
	for _, k := range []string{herdrcore.EnvTerminalID, herdrcore.EnvTerminalSocket, herdrcore.EnvScope} {
		if v, ok := os.LookupEnv(k); ok {
			t.Cleanup(func() { _ = os.Setenv(k, v) })
			_ = os.Unsetenv(k)
		}
	}
	return fake
}

// homeTerminal seeds the fake with an operator-labelled home terminal and
// returns an env that places this process inside it.
func homeTerminal(fake *herdrcore.FakeHC) (string, map[string]string) {
	home := fake.AddTerminal("home", map[string]string{herdrcore.LabelFleet: "infra"})
	return home, map[string]string{
		herdrcore.EnvTerminalID:     home,
		herdrcore.EnvTerminalSocket: "/run/hc/test.sock",
	}
}

func herdrCoreCfg(t *testing.T) config.Config {
	t.Helper()
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = t.TempDir()
	return cfg
}

// requireHerdrCoreClient asserts mux is the real hc client: grouped, and every
// operation reaches the FakeHC.
func requireHerdrCoreClient(t *testing.T, fake *herdrcore.FakeHC, mux multiplexer.Client) {
	t.Helper()
	if !mux.Layout().Grouped {
		t.Fatalf("Layout().Grouped = false, want the grouped herdr-core client (got %T)", mux)
	}
	before := len(fake.Calls())
	if _, err := mux.Snapshot(); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if len(fake.Calls()) == before {
		t.Fatal("Snapshot ran no hc command; the client does not drive herdr-core")
	}
}

func TestConstructMultiplexerBuildsHerdrCoreClient(t *testing.T) {
	fake := installHerdrCore(t)
	_, env := homeTerminal(fake)
	cfg := herdrCoreCfg(t)
	cfg.Multiplexer.PanesPerTab = 3

	mux := constructMultiplexer(cfg, multiplexer.BackendHerdrCore, "ignored", env)
	if _, ok := mux.(*herdrcore.CLI); !ok {
		t.Fatalf("constructMultiplexer(herdr-core) = %T, want *herdrcore.CLI", mux)
	}
	if got := mux.Layout().WorkersPerTab; got != 3 {
		t.Errorf("Layout().WorkersPerTab = %d, want [multiplexer] panes_per_tab 3", got)
	}
	requireHerdrCoreClient(t, fake, mux)
	if home, err := mux.HomePaneID(); err != nil || home != env[herdrcore.EnvTerminalID] {
		t.Errorf("HomePaneID = %q, %v; want the env's terminal %q", home, err, env[herdrcore.EnvTerminalID])
	}
}

func TestHerdrCoreFlagDrivesHerdrCore(t *testing.T) {
	cases := []struct {
		name       string
		flag       string
		configured string
		inside     bool
	}{
		{name: "flag herdr-core outside", flag: "herdr-core"},
		{name: "flag herdr-core inside", flag: "herdr-core", inside: true},
		{name: "auto with HC_TERMINAL_ID", flag: "auto", inside: true},
		{name: "no flag, auto config, HC_TERMINAL_ID", inside: true},
		{name: "configured herdr-core", configured: "herdr-core"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fake := installHerdrCore(t)
			_, env := homeTerminal(fake)
			if !tc.inside {
				delete(env, herdrcore.EnvTerminalID)
			}
			cfg := herdrCoreCfg(t)
			if tc.configured != "" {
				cfg.Multiplexer.Backend = tc.configured
			}
			mux, err := buildMultiplexer(cfg, tc.flag, "", env)
			if err != nil {
				t.Fatalf("buildMultiplexer(%q): %v", tc.flag, err)
			}
			requireHerdrCoreClient(t, fake, mux)
		})
	}

	// The conductor's seams resolve the flag against the process env too.
	t.Run("seams", func(t *testing.T) {
		fake := installHerdrCore(t)
		home, _ := homeTerminal(fake)
		t.Setenv(herdrcore.EnvTerminalID, home)
		cfg := herdrCoreCfg(t)
		seams := buildSeams(cfg, store.New(cfg, nil), options{multiplexer: "auto"}, "", false, nil)
		built := seamsScheduler(t, cfg, seams)
		requireHerdrCoreClient(t, fake, built.Mux)
	})
}

func seamsScheduler(t *testing.T, cfg config.Config, seams conductor.Seams) *scheduler.Scheduler {
	t.Helper()
	fleet, err := seams.MakeScheduler(cfg, nil, nil)
	if err != nil {
		t.Fatalf("MakeScheduler: %v", err)
	}
	sf, ok := fleet.(conductor.SchedulerFleet)
	if !ok {
		t.Fatalf("MakeScheduler = %T, want conductor.SchedulerFleet", fleet)
	}
	return sf.Scheduler
}

func TestHerdrCoreMuxEndpointIsTheCoreIdentity(t *testing.T) {
	withSocket := map[string]string{
		herdrcore.EnvTerminalSocket: "/run/hc/a.sock",
		herdr.EnvSession:            "herdrsess",
		herdr.EnvSocketPath:         "/run/herdr.sock",
	}
	bare := map[string]string{herdr.EnvSocketPath: "/run/herdr.sock"}
	for _, tc := range []struct {
		name    string
		backend multiplexer.Backend
		session string
		env     map[string]string
		want    string
	}{
		{"herdr-core socket", multiplexer.BackendHerdrCore, "foo", withSocket, herdrcore.Endpoint(withSocket)},
		{"herdr-core default", multiplexer.BackendHerdrCore, "", bare, herdrcore.Endpoint(bare)},
		{"herdr session", multiplexer.BackendHerdr, "foo", withSocket, herdr.Endpoint("foo", withSocket)},
		{"herdr env", multiplexer.BackendHerdr, "", withSocket, herdr.Endpoint("", withSocket)},
		{"zellij", multiplexer.BackendZellij, "foo", bare, herdr.Endpoint("foo", bare)},
		{"zellij no session", multiplexer.BackendZellij, "", bare, herdr.Endpoint("", bare)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := muxEndpoint(tc.backend, tc.session, tc.env); got != tc.want {
				t.Errorf("muxEndpoint(%s, %q) = %q, want %q", tc.backend, tc.session, got, tc.want)
			}
		})
	}

	t.Run("seams", func(t *testing.T) {
		fake := installHerdrCore(t)
		home, _ := homeTerminal(fake)
		t.Setenv(herdrcore.EnvTerminalID, home)
		t.Setenv(herdrcore.EnvTerminalSocket, "/run/hc/seams.sock")
		cfg := herdrCoreCfg(t)
		seams := buildSeams(cfg, store.New(cfg, nil), options{multiplexer: "herdr-core"}, "foo", false, nil)
		want := herdrcore.Endpoint(zellij.EnvironMap())
		if got := seamsScheduler(t, cfg, seams).MuxEndpoint; got != want {
			t.Errorf("seams MuxEndpoint = %q, want %q", got, want)
		}
	})

	t.Run("one-shot tick", func(t *testing.T) {
		fake := installHerdrCore(t)
		_, env := homeTerminal(fake)
		cfg := herdrCoreCfg(t)
		built := tickFor(t, cfg, "herdr-core", "foo").directSchedulerOrFail(t, env)
		if want := herdrcore.Endpoint(env); built.MuxEndpoint != want {
			t.Errorf("one-shot tick MuxEndpoint = %q, want %q", built.MuxEndpoint, want)
		}
	})
}

type testTick struct{ tickExecution }

func tickFor(t *testing.T, cfg config.Config, flag, session string) testTick {
	t.Helper()
	return testTick{tickExecution{
		cfg:            cfg,
		commandOptions: options{multiplexer: flag},
		session:        session,
		store:          store.New(cfg, nil),
		stderr:         &bytes.Buffer{},
	}}
}

func (e testTick) directSchedulerOrFail(t *testing.T, env map[string]string) *scheduler.Scheduler {
	t.Helper()
	built, err := e.directScheduler(env)
	if err != nil {
		t.Fatalf("directScheduler: %v", err)
	}
	return built
}

func TestHerdrCoreSessionIsAcceptedAndNeverReachesHC(t *testing.T) {
	const zellijSession = "zellij-sess"
	for _, tc := range []struct {
		name string
		flag string
	}{
		{name: "--session foo", flag: "foo"},
		{name: "[zellij] session", flag: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := installHerdrCore(t)
			_, env := homeTerminal(fake)
			// A herdr env session the herdr check would refuse: herdr-core
			// must never consult it.
			env[herdr.EnvSession] = "not a session!"
			cfg := herdrCoreCfg(t)
			cfg.Zellij.Session = zellijSession
			session, err := sessionName(tc.flag, cfg)
			if err != nil {
				t.Fatalf("sessionName(%q): %v", tc.flag, err)
			}
			mux, err := buildMultiplexer(cfg, "herdr-core", session, env)
			if err != nil {
				t.Fatalf("buildMultiplexer(herdr-core, %q): %v", session, err)
			}
			requireHerdrCoreClient(t, fake, mux)
			driveEveryVerb(t, mux)
			if _, err := buildMultiplexer(cfg, "herdr-core", "", env); err != nil {
				t.Errorf("buildMultiplexer(herdr-core, env session %q) refused: %v", env[herdr.EnvSession], err)
			}
			tickFor(t, cfg, "herdr-core", session).directSchedulerOrFail(t, env)
			requireNoSessionReachedHC(t, fake, session, zellijSession, env[herdr.EnvSession])
		})
	}

	t.Run("seams", func(t *testing.T) {
		fake := installHerdrCore(t)
		home, _ := homeTerminal(fake)
		t.Setenv(herdrcore.EnvTerminalID, home)
		t.Setenv(herdr.EnvSession, "not a session!")
		cfg := herdrCoreCfg(t)
		cfg.Zellij.Session = zellijSession
		seams := buildSeams(cfg, store.New(cfg, nil), options{multiplexer: "herdr-core"}, "foo", false, nil)
		built := seamsScheduler(t, cfg, seams)
		driveEveryVerb(t, built.Mux)
		if _, err := seams.MakeCompactor(cfg, nil, "", ""); err != nil {
			t.Fatalf("MakeCompactor: %v", err)
		}
		requireNoSessionReachedHC(t, fake, "foo", zellijSession, "not a session!")
	})
}

// driveEveryVerb runs the client's hc-reaching verbs so a session could show
// up in any argv they produce.
func driveEveryVerb(t *testing.T, mux multiplexer.Client) {
	t.Helper()
	if _, err := mux.ServerInstance(false); err != nil {
		t.Fatalf("ServerInstance: %v", err)
	}
	group, err := mux.NewGroup("infra", "/repo")
	if err != nil {
		t.Fatalf("NewGroup: %v", err)
	}
	tab, err := mux.NewTab(group, "infra-slaves-1", "/repo")
	if err != nil {
		t.Fatalf("NewTab: %v", err)
	}
	pane, err := mux.NewPane(tab, "tevel-a1: work", []string{"pi"}, "/repo", true)
	if err != nil {
		t.Fatalf("NewPane: %v", err)
	}
	if err := mux.RenamePane(pane, "tevel-a1: renamed"); err != nil {
		t.Fatalf("RenamePane: %v", err)
	}
	if _, err := mux.DumpScreen(pane); err != nil {
		t.Fatalf("DumpScreen: %v", err)
	}
	if _, err := mux.Snapshot(); err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	if err := mux.ClosePane(pane, ""); err != nil {
		t.Fatalf("ClosePane: %v", err)
	}
}

func requireNoSessionReachedHC(t *testing.T, fake *herdrcore.FakeHC, sessions ...string) {
	t.Helper()
	calls := fake.Calls()
	if len(calls) == 0 {
		t.Fatal("no hc command ran")
	}
	for _, argv := range calls {
		for _, arg := range argv {
			if strings.Contains(arg, "--session") {
				t.Errorf("hc argv carries --session: %q", argv)
			}
			for _, s := range sessions {
				if s != "" && strings.Contains(arg, s) {
					t.Errorf("hc argv carries session %q: %q", s, argv)
				}
			}
		}
	}
}

func TestHerdrCoreSchedulerOptionsNameTheBackend(t *testing.T) {
	t.Run("buildScheduler", func(t *testing.T) {
		fake := installHerdrCore(t)
		_, env := homeTerminal(fake)
		cfg := herdrCoreCfg(t)
		st := store.New(cfg, nil)
		for _, tc := range []struct {
			name             string
			mux              multiplexer.Client
			wantName, wantNo string
		}{
			{"herdr-core", constructMultiplexer(cfg, multiplexer.BackendHerdrCore, "", env), "herdr-core", "fleet group"},
			{"herdr", herdr.NewCLI(refusingBackendRunner{t: t, backend: "herdr"}, "s", nil, 2), "", ""},
			{"zellij", zellij.Adapt(zellij.NewFake()), "", ""},
		} {
			built, err := buildScheduler(cfg, tc.mux, "", st, true, "", nil, nil)
			if err != nil {
				t.Fatalf("%s: buildScheduler: %v", tc.name, err)
			}
			if built.MuxName != tc.wantName || built.MuxGroupNoun != tc.wantNo {
				t.Errorf("%s: MuxName, MuxGroupNoun = %q, %q; want %q, %q",
					tc.name, built.MuxName, built.MuxGroupNoun, tc.wantName, tc.wantNo)
			}
		}
	})

	t.Run("seams", func(t *testing.T) {
		fake := installHerdrCore(t)
		home, _ := homeTerminal(fake)
		t.Setenv(herdrcore.EnvTerminalID, home)
		cfg := herdrCoreCfg(t)
		seams := buildSeams(cfg, store.New(cfg, nil), options{multiplexer: "herdr-core"}, "", false, nil)
		if built := seamsScheduler(t, cfg, seams); built.MuxName != "herdr-core" || built.MuxGroupNoun != "fleet group" {
			t.Errorf("seams MuxName, MuxGroupNoun = %q, %q; want herdr-core, fleet group", built.MuxName, built.MuxGroupNoun)
		}
	})

	t.Run("one-shot tick", func(t *testing.T) {
		fake := installHerdrCore(t)
		_, env := homeTerminal(fake)
		built := tickFor(t, herdrCoreCfg(t), "herdr-core", "").directSchedulerOrFail(t, env)
		if built.MuxName != "herdr-core" || built.MuxGroupNoun != "fleet group" {
			t.Errorf("tick MuxName, MuxGroupNoun = %q, %q; want herdr-core, fleet group", built.MuxName, built.MuxGroupNoun)
		}
	})
}

func TestHerdrCoreConfiguredSpaceFlowsToWorkersAndSupervisors(t *testing.T) {
	t.Run("constructMultiplexer forwards configured space", func(t *testing.T) {
		fake := installHerdrCore(t)
		cfg := herdrCoreCfg(t)
		cfg.Multiplexer.Space = "sp-configured"
		mux := constructMultiplexer(cfg, multiplexer.BackendHerdrCore, "", map[string]string{})
		group, err := mux.NewGroup("alpha", "/repo")
		if err != nil {
			t.Fatalf("NewGroup: %v", err)
		}
		tab, err := mux.NewTab(group, "alpha-slaves-1", "/repo")
		if err != nil {
			t.Fatalf("NewTab: %v", err)
		}
		pane, err := mux.NewPane(tab, "lotan-1: task", []string{"pi"}, "/repo", false)
		if err != nil {
			t.Fatalf("NewPane: %v", err)
		}
		var got string
		for _, term := range fake.Terminals() {
			if term.Address == pane {
				got = term.Labels[herdrcore.LabelSpace]
			}
		}
		if got != "sp-configured" {
			t.Errorf("worker %s = %q, want sp-configured", herdrcore.LabelSpace, got)
		}
	})

	t.Run("supervisorLifecycleOptions loads user-global multiplexer space outside a repo", func(t *testing.T) {
		fake := installHerdrCore(t)
		home := fitHome(t)
		t.Setenv("HOME", home)
		outside := t.TempDir()
		t.Chdir(outside)
		cfgDir := filepath.Join(home, ".lotan")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatal(err)
		}
		userCfg := "[multiplexer]\nbackend = \"herdr-core\"\nspace = \"sp-sup\"\n"
		if err := os.WriteFile(filepath.Join(cfgDir, "config.toml"), []byte(userCfg), 0o600); err != nil {
			t.Fatal(err)
		}
		opts, err := supervisorLifecycleOptions(options{})
		if err != nil {
			t.Fatalf("supervisorLifecycleOptions: %v", err)
		}
		if opts.MuxConfigured != "herdr-core" {
			t.Fatalf("MuxConfigured = %q, want herdr-core", opts.MuxConfigured)
		}
		client, err := opts.Client(multiplexer.BackendHerdrCore, "")
		if err != nil {
			t.Fatalf("Client: %v", err)
		}
		hc, ok := client.(*herdrcore.CLI)
		if !ok {
			t.Fatalf("Client returned %T, want *herdrcore.CLI", client)
		}
		addr, err := hc.LaunchSupervisor("sup-1", "lotan-supervisor", []string{"pi"}, outside)
		if err != nil {
			t.Fatalf("LaunchSupervisor: %v", err)
		}
		var gotSpace, gotTab string
		for _, term := range fake.Terminals() {
			if term.Address == addr {
				gotSpace = term.Labels[herdrcore.LabelSpace]
				gotTab = term.Labels[herdrcore.LabelTab]
			}
		}
		if gotSpace != "sp-sup" || !strings.HasPrefix(gotTab, "tab-") {
			t.Errorf("supervisor labels space=%q tab=%q, want sp-sup and tab-<hex>", gotSpace, gotTab)
		}
	})
}
