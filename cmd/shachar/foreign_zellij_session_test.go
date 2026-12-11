package main

import (
	"bytes"
	"io"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/zellij"
)

func foreignEnv(session string) map[string]string {
	env := map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42"}
	if session != "" {
		env[zellij.EnvSession] = session
	}
	return env
}

func TestConductLoopRegistrationRefusesAForeignZellijSessionBeforeAnyCall(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, foreignEnv("A"))
	script := useZellijScript(t, "B", 42)
	reg, err := conductLoopRegistration(fleetCfg(t), "zellij", "B")
	if reg != nil || err == nil || err.Error() != foreignZellijSessionRefusalText {
		t.Fatalf("reg=%+v err=%v; want refusal %q", reg, err, foreignZellijSessionRefusalText)
	}
	if len(script.calls) != 0 {
		t.Fatalf("zellij called before refusal: %q", script.calls)
	}
}

func TestRunLoopSubcommandRefusesAForeignZellijSession(t *testing.T) {
	isolateEnvironment(t)
	rec := attachMaxPriorityStub(t)
	conductSetZellijEnv(t, foreignEnv("A"))
	useZellijScript(t, "B", 42)
	state := t.TempDir()
	var stderr bytes.Buffer
	got := runLoopSubcommand([]string{"--no-reload"}, options{repo: t.TempDir(), stateDir: state, multiplexer: "zellij"}, "B", io.Discard, &stderr)
	want := config.Program + ": " + foreignZellijSessionRefusalText + "\n"
	if got != exitError || stderr.String() != want || rec.calls != 0 {
		t.Fatalf("exit=%d calls=%d stderr=%q; want %q", got, rec.calls, stderr.String(), want)
	}
	if regs, _ := fleets.Scan(state); len(regs) != 0 {
		t.Fatalf("registrations created: %+v", regs)
	}
}

func TestConductLoopRegistrationStampsTheZellijSession(t *testing.T) {
	cases := []struct{ name, session, ambient, want string }{
		{"matching", "A", "A", "A"},
		{"unbound takes ambient", "", "A", "A"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnvironment(t)
			conductSetZellijEnv(t, foreignEnv(tc.ambient))
			useZellijScript(t, tc.want, 42)
			reg, err := conductLoopRegistration(fleetCfg(t), "zellij", tc.session)
			if err != nil || reg == nil || reg.HomePaneID == nil || *reg.HomePaneID != "terminal_42" ||
				reg.HomePaneSession == nil || *reg.HomePaneSession != tc.want {
				t.Fatalf("reg=%+v err=%v; want terminal_42 in session %q", reg, err, tc.want)
			}
		})
	}
}

// An unset $ZELLIJ_SESSION_NAME stamps no session even when one is bound: the
// pane is then only known to be in the bound session by pane-id membership.
func TestConductLoopRegistrationStampsNoSessionWhenTheAmbientOneIsUnset(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, foreignEnv(""))
	useZellijScript(t, "B", 42)
	reg, err := conductLoopRegistration(fleetCfg(t), "zellij", "B")
	if err != nil || reg == nil || reg.HomePaneID == nil || *reg.HomePaneID != "terminal_42" ||
		reg.HomePaneSession != nil {
		t.Fatalf("reg=%+v err=%v; want terminal_42 with no session", reg, err)
	}
}

func TestRunAttachSubcommandStampsNoSessionWhenTheAmbientOneIsUnset(t *testing.T) {
	isolateEnvironment(t)
	rec := attachMaxPriorityStub(t)
	conductSetZellijEnv(t, foreignEnv(""))
	useZellijScript(t, "B", 42)
	var stderr bytes.Buffer
	got := runAttachSubcommand([]string{"--no-reload"},
		options{repo: t.TempDir(), stateDir: t.TempDir(), multiplexer: "zellij"}, "B", io.Discard, &stderr)
	if got != exitOK || rec.reg == nil || rec.reg.HomePaneID == nil || rec.reg.HomePaneSession != nil {
		t.Fatalf("exit=%d reg=%+v stderr=%q; want a pane with no session", got, rec.reg, stderr.String())
	}
}

func TestRunAttachSubcommandStampsTheZellijSessionAndNotHerdr(t *testing.T) {
	t.Run("zellij", func(t *testing.T) {
		isolateEnvironment(t)
		rec := attachMaxPriorityStub(t)
		conductSetZellijEnv(t, foreignEnv("B"))
		useZellijScript(t, "B", 42)
		var stderr bytes.Buffer
		got := runAttachSubcommand([]string{"--no-reload"},
			options{repo: t.TempDir(), stateDir: t.TempDir(), multiplexer: "zellij"}, "B", io.Discard, &stderr)
		if got != exitOK || rec.reg == nil || rec.reg.HomePaneSession == nil || *rec.reg.HomePaneSession != "B" {
			t.Fatalf("exit=%d reg=%+v stderr=%q; want session B", got, rec.reg, stderr.String())
		}
	})
	t.Run("herdr", func(t *testing.T) {
		rec, opts := entryPointStub(t)
		useHerdrScript(t, "Infra")
		var stderr bytes.Buffer
		got := runAttachSubcommand([]string{"--no-reload"}, opts, "", io.Discard, &stderr)
		if got != exitOK || rec.reg == nil || rec.reg.HomePaneSession != nil {
			t.Fatalf("exit=%d reg=%+v stderr=%q; want nil session", got, rec.reg, stderr.String())
		}
	})
}

func TestRunTickSubcommandRefusesAForeignZellijSession(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, foreignEnv("A"))
	script := useZellijScript(t, "B", 42)
	var stdout, stderr bytes.Buffer
	oldErr := emitErr
	emitErr = &stderr
	t.Cleanup(func() { emitErr = oldErr })
	got := runTickSubcommand(nil, options{repo: t.TempDir(), stateDir: t.TempDir(), multiplexer: "zellij"}, "B", &stdout, &stderr)
	want := foreignZellijSessionRefusalText + "\n"
	if got != exitError || stderr.String() != want {
		t.Fatalf("exit=%d stderr=%q; want %q", got, stderr.String(), want)
	}
	if len(script.calls) == 0 {
		t.Fatal("zellij snapshot was never read before the refusal")
	}
	for _, argv := range script.calls {
		joined := strings.Join(argv, " ")
		if !strings.HasSuffix(joined, "action list-panes -a -j") && !strings.HasSuffix(joined, "action list-tabs -a -j") {
			t.Fatalf("non-snapshot zellij call before refusal: %q", argv)
		}
	}
}

func TestReleaseRefocusPaneCollapsesOnAForeignZellijSession(t *testing.T) {
	env := map[string]string{zellij.EnvSession: "A", zellij.EnvPaneID: "42"}
	for _, tc := range []struct{ bound, want string }{{"B", ""}, {"A", "terminal_42"}} {
		t.Run(tc.bound, func(t *testing.T) {
			isolateEnvironment(t)
			useZellijScript(t, tc.bound, 42)
			client := constructMultiplexer(fleetCfg(t), multiplexer.BackendZellij, tc.bound, env)
			snapshot, err := client.Snapshot()
			if err != nil {
				t.Fatal(err)
			}
			if got := releaseRefocusPane(client, snapshot); got != tc.want {
				t.Fatalf("releaseRefocusPane = %q; want %q", got, tc.want)
			}
		})
	}
}

func TestSeamsForBindsTheConductorSession(t *testing.T) {
	cases := []struct{ name, mux, session, ambient, want string }{
		{"bound zellij", "zellij", "B", "", "B"},
		{"ambient zellij", "zellij", "", "A", "A"},
		{"herdr", "herdr", "B", "A", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnvironment(t)
			conductSetZellijEnv(t, foreignEnv(tc.ambient))
			t.Setenv("HERDR_ENV", "1")
			t.Setenv("HERDR_PANE_ID", "w1:p1")
			cfg := fleetCfg(t)
			seams := buildSeams(cfg, nil, options{multiplexer: tc.mux}, tc.session, false, nil)
			if seams.Session != tc.want {
				t.Fatalf("Seams.Session = %q; want %q", seams.Session, tc.want)
			}
		})
	}
}

func TestZellijBoundSessionIsTheBuiltClientsSession(t *testing.T) {
	isolateEnvironment(t)
	cfg := fleetCfg(t)
	env := map[string]string{zellij.EnvSession: "A"}
	for _, tc := range []struct {
		session string
		want    string
	}{{"B", "B"}, {"", "A"}} {
		client := constructMultiplexer(cfg, multiplexer.BackendZellij, tc.session, env)
		got := zellijBoundSession(client)
		if got == nil || *got != tc.want {
			t.Fatalf("zellijBoundSession(session %q) = %v; want %q", tc.session, got, tc.want)
		}
	}
	if got := zellijBoundSession(constructMultiplexer(cfg, multiplexer.BackendZellij, "", map[string]string{})); got != nil {
		t.Fatalf("zellijBoundSession with no session known = %q; want nil", *got)
	}
	if got := zellijBoundSession(constructMultiplexer(cfg, multiplexer.BackendHerdr, "B", env)); got != nil {
		t.Fatalf("zellijBoundSession on herdr = %q; want nil", *got)
	}
}

func TestZellijHomeSessionTakesTheBackendFromTheBuiltClient(t *testing.T) {
	isolateEnvironment(t)
	cfg := fleetCfg(t)
	env := map[string]string{zellij.EnvSession: "B"}
	if got := zellijHomeSession(constructMultiplexer(cfg, multiplexer.BackendZellij, "B", env), env); got == nil || *got != "B" {
		t.Fatalf("zellijHomeSession on zellij = %v; want B", got)
	}
	unset := map[string]string{}
	if got := zellijHomeSession(constructMultiplexer(cfg, multiplexer.BackendZellij, "B", unset), unset); got != nil {
		t.Fatalf("zellijHomeSession with $ZELLIJ_SESSION_NAME unset = %q; want nil", *got)
	}
	if got := zellijHomeSession(constructMultiplexer(cfg, multiplexer.BackendHerdr, "B", env), env); got != nil {
		t.Fatalf("zellijHomeSession on herdr = %q; want nil", *got)
	}
}

func TestSeamsForAnUnbuildableMultiplexerSurfacesTheErrorNotAnEmptySession(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, foreignEnv("A"))
	seams := buildSeams(fleetCfg(t), nil, options{multiplexer: "screen"}, "B", false, nil)
	if seams.Session != "" {
		t.Fatalf("Seams.Session = %q; want empty when the clients could not be built", seams.Session)
	}
	_, want := multiplexer.Detect("screen", "", nil)
	if want == nil {
		t.Fatal("multiplexer.Detect accepted screen; the test needs an unbuildable backend")
	}
	if _, err := seams.MakeScheduler(config.Config{}, nil, nil); err == nil || err.Error() != want.Error() {
		t.Fatalf("MakeScheduler error = %v; want the multiplexer resolution error %q", err, want)
	}
}
