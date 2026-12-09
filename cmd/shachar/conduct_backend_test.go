package main

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

func TestDescribeMultiplexer(t *testing.T) {
	p := config.Program
	for _, tc := range []struct {
		name, flag, backend, session string
		env                          map[string]string
		want                         string
	}{
		{"auto herdr", "", "auto", "", map[string]string{"HERDR_ENV": "", "HERDR_SESSION": "s1", "HERDR_SOCKET_PATH": "/run/h.sock"},
			p + `: multiplexer herdr (auto: HERDR_ENV is set), session "s1", socket "/run/h.sock"`},
		{"session overrides env", "", "auto", "named", map[string]string{"HERDR_ENV": "", "HERDR_SESSION": "s1"},
			p + `: multiplexer herdr (auto: HERDR_ENV is set), session "named", socket (herdr default)`},
		{"auto herdr-core", "", "auto", "", map[string]string{"HC_TERMINAL_ID": "t7", "HERDR_ENV": "", "HERDR_SESSION": "s1"},
			p + `: multiplexer herdr-core (auto: HC_TERMINAL_ID is set), terminal "t7"`},
		{"flag herdr-core no terminal", "herdr-core", "", "", map[string]string{},
			p + `: multiplexer herdr-core (--multiplexer), terminal (none)`},
		{"config herdr-core ignores session", "", "herdr-core", "named", map[string]string{"HC_TERMINAL_ID": "t"},
			p + `: multiplexer herdr-core ([multiplexer] backend), terminal "t"`},
		{"herdr defaults", "", "auto", "", map[string]string{"HERDR_ENV": ""},
			p + `: multiplexer herdr (auto: HERDR_ENV is set), session (herdr default), socket (herdr default)`},
		{"flag zellij", "zellij", "auto", "", map[string]string{},
			p + `: multiplexer zellij (--multiplexer), session (none)`},
		{"config herdr", "", "herdr", "", map[string]string{},
			p + `: multiplexer herdr ([multiplexer] backend), session (herdr default), socket (herdr default)`},
		{"auto zellij", "", "auto", "", map[string]string{"ZELLIJ": "0", "ZELLIJ_SESSION_NAME": "z"},
			p + `: multiplexer zellij (auto: ZELLIJ is set), session "z"`},
		{"flag zellij over config herdr", "zellij", "herdr", "", map[string]string{},
			p + `: multiplexer zellij (--multiplexer), session (none)`},
		{"config zellij explicit", "", "zellij", "", map[string]string{"HERDR_ENV": ""},
			p + `: multiplexer zellij ([multiplexer] backend), session (none)`},
		{"flag zellij env session", "zellij", "auto", "", map[string]string{"ZELLIJ_SESSION_NAME": "zf"},
			p + `: multiplexer zellij (--multiplexer), session "zf"`},
		{"config zellij env session", "", "zellij", "", map[string]string{"ZELLIJ_SESSION_NAME": "zc"},
			p + `: multiplexer zellij ([multiplexer] backend), session "zc"`},
		{"zellij session arg overrides env", "zellij", "auto", "named", map[string]string{"ZELLIJ_SESSION_NAME": "zf"},
			p + `: multiplexer zellij (--multiplexer), session "named"`},
		{"auto default", "", "auto", "", map[string]string{},
			p + `: multiplexer zellij (auto: default), session (none)`},
		{"flag auto herdr env over config zellij", "auto", "zellij", "", map[string]string{"HERDR_ENV": ""},
			p + `: multiplexer herdr (auto: HERDR_ENV is set), session (herdr default), socket (herdr default)`},
		{"flag auto zellij env over config herdr", "auto", "herdr", "", map[string]string{"ZELLIJ": "0", "ZELLIJ_SESSION_NAME": "z"},
			p + `: multiplexer zellij (auto: ZELLIJ is set), session "z"`},
		{"flag auto default over config herdr", " AUTO ", "herdr", "", map[string]string{},
			p + `: multiplexer zellij (auto: default), session (none)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := config.DefaultConfig(t.TempDir())
			cfg.Multiplexer.Backend = tc.backend
			got, ok := describeMultiplexer(cfg, tc.flag, tc.session, tc.env)
			if !ok || got != tc.want {
				t.Fatalf("got %q, %v; want %q", got, ok, tc.want)
			}
		})
	}
	cfg := config.DefaultConfig(t.TempDir())
	got, ok := describeMultiplexer(cfg, "", "s\x1b[31mx", map[string]string{"HERDR_ENV": ""})
	// ScrubName drops the ESC byte only; the remaining session text must survive.
	wantScrub := p + `: multiplexer herdr (auto: HERDR_ENV is set), session "s[31mx", socket (herdr default)`
	if !ok || got != wantScrub {
		t.Fatalf("scrubbed session = %q, ok=%v; want %q", got, ok, wantScrub)
	}
	got, ok = describeMultiplexer(cfg, "", "", map[string]string{"HERDR_ENV": "", "HERDR_SOCKET_PATH": "/run/\x1b[31mh\x07.sock"})
	if want := p + `: multiplexer herdr (auto: HERDR_ENV is set), session (herdr default), socket "/run/[31mh.sock"`; !ok || got != want {
		t.Fatalf("socket scrub = %q, %v; want %q", got, ok, want)
	}
	got, ok = describeMultiplexer(cfg, "zellij", "", map[string]string{"ZELLIJ_SESSION_NAME": "z\x1b[31mx"})
	if want := p + `: multiplexer zellij (--multiplexer), session "z[31mx"`; !ok || got != want {
		t.Fatalf("zellij scrub = %q, %v; want %q", got, ok, want)
	}
	long := strings.Repeat("a", 250)
	got, ok = describeMultiplexer(cfg, "", "", map[string]string{"HERDR_ENV": "", "HERDR_SOCKET_PATH": long})
	if want := p + `: multiplexer herdr (auto: HERDR_ENV is set), session (herdr default), socket "` + strings.Repeat("a", 200) + `"`; !ok || got != want {
		t.Fatalf("cap = %q, %v; want 200 chars", got, ok)
	}
	if _, ok := describeMultiplexer(cfg, "bogus", "", map[string]string{}); ok {
		t.Fatal("bogus flag: ok = true")
	}
}

func TestRunConductPrintsOneMultiplexerLineViaEmitErr(t *testing.T) {
	for _, tc := range []struct {
		name, backend, session string
		env                    map[string]string
		want                   string
	}{
		{"zellij", "zellij", "s", nil, config.Program + `: multiplexer zellij (--multiplexer), session "s"`},
		{"herdr", "herdr", "", map[string]string{"HERDR_SESSION": "s1", "HERDR_SOCKET_PATH": "/run/h.sock"},
			config.Program + `: multiplexer herdr (--multiplexer), session "s1", socket "/run/h.sock"`},
		{"flag auto herdr env", "auto", "", map[string]string{"HERDR_ENV": "", "HERDR_SESSION": "s1"},
			config.Program + `: multiplexer herdr (auto: HERDR_ENV is set), session "s1", socket (herdr default)`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runConductLineCase(t, tc.backend, tc.session, tc.env, tc.want)
		})
	}
}

func runConductLineCase(t *testing.T, backend, session string, env map[string]string, want string) {
	oldRun, oldSeams, oldWatch := conductorRun, seamsFor, watchFor
	oldOut, oldErr, oldRunner := emitOut, emitErr, herdrRunner
	t.Cleanup(func() {
		conductorRun, seamsFor, watchFor, emitOut, emitErr, herdrRunner = oldRun, oldSeams, oldWatch, oldOut, oldErr, oldRunner
	})
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return nil, nil }
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		return conductor.Seams{}
	}
	conductorRun = func(config.Config, *store.Store, conductor.Seams, float64, int, bool, bool, *fleets.Registration) (int, error) {
		return 0, nil
	}
	herdrRunner = refusingRunner{t}
	for _, key := range []string{"HERDR_ENV", "HERDR_PANE_ID", "HERDR_SOCKET_PATH", "HERDR_SESSION"} {
		t.Setenv(key, "")
		_ = os.Unsetenv(key)
	}
	for key, value := range env {
		t.Setenv(key, value)
	}
	conductRemoveZellijEnv(t)
	var diagnostics bytes.Buffer
	emitOut, emitErr = io.Discard, &diagnostics
	var stderr bytes.Buffer
	opts := options{repo: t.TempDir(), stateDir: t.TempDir(), json: true, multiplexer: backend}
	if got := runServeSubcommand([]string{"--max-ticks", "1", "--no-reload"}, opts, session, io.Discard, &stderr); got != 0 {
		t.Fatalf("exit = %d, stderr=%q", got, stderr.String())
	}
	if stderr.Len() != 0 {
		t.Fatalf("stderr parameter = %q, want empty", stderr.String())
	}
	if got := diagnostics.String(); got != want+"\n" {
		t.Fatalf("diagnostics = %q, want exactly %q", got, want+"\n")
	}
}

func TestRunLoopAndAttachPrintTheMultiplexerLine(t *testing.T) {
	want := config.Program + ": multiplexer herdr (--multiplexer), session (herdr default), socket (herdr default)\n"
	for _, name := range []string{"loop", "attach"} {
		t.Run(name, func(t *testing.T) {
			rec, opts := entryPointStub(t)
			for _, key := range []string{"HERDR_SESSION", "HERDR_SOCKET_PATH"} {
				t.Setenv(key, "")
				_ = os.Unsetenv(key)
			}
			useHerdrScript(t, "Infra")
			oldOut, oldErr := emitOut, emitErr
			t.Cleanup(func() { emitOut, emitErr = oldOut, oldErr })
			var diagnostics, stderr bytes.Buffer
			emitOut, emitErr = io.Discard, &diagnostics
			var got int
			if name == "loop" {
				got = runLoopSubcommand([]string{"--no-reload"}, opts, "", io.Discard, &stderr)
			} else {
				got = runAttachSubcommand([]string{"--no-reload"}, opts, "", io.Discard, &stderr)
			}
			if got != exitOK || rec.calls != 1 || stderr.Len() != 0 {
				t.Fatalf("exit=%d calls=%d stderr=%q", got, rec.calls, stderr.String())
			}
			if diagnostics.String() != want {
				t.Fatalf("diagnostics = %q, want exactly %q", diagnostics.String(), want)
			}
		})
	}
}

// tick resolves no conductor start line by design (docs/scheduler-multiplexer-herdr.md
// "`tick` prints no such line").
func TestTickPrintsNoMultiplexerLine(t *testing.T) {
	repo, state := t.TempDir(), t.TempDir()
	if _, err := fleets.Register(state, conductRegistration("rust", "Rust", nil, fleets.SourceServe)); err != nil {
		t.Fatal(err)
	}
	oldRotate, oldSeams, oldErr := conductorRotateOnce, seamsFor, emitErr
	t.Cleanup(func() { conductorRotateOnce, seamsFor, emitErr = oldRotate, oldSeams, oldErr })
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		return conductor.Seams{}
	}
	conductorRotateOnce = func(config.Config, *store.Store, conductor.Seams, bool, bool) (conductor.RotationOutcome, error) {
		return conductor.RotationOutcome{}, nil
	}
	for _, key := range []string{"HERDR_ENV", "HERDR_PANE_ID", "HERDR_SOCKET_PATH", "HERDR_SESSION"} {
		t.Setenv(key, "")
		_ = os.Unsetenv(key)
	}
	conductRemoveZellijEnv(t)
	t.Setenv("HERDR_ENV", "")
	opts := options{repo: repo, stateDir: state, multiplexer: "herdr"}
	// The fixture must not exclude its own subject: a conductor would print a line here.
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = state
	if _, ok := describeMultiplexer(cfg, opts.multiplexer, "", zellij.EnvironMap()); !ok {
		t.Fatal("precondition: describeMultiplexer must resolve for this setup")
	}
	var diagnostics, stderr bytes.Buffer
	emitErr = &diagnostics
	if got := runTickSubcommand(nil, opts, "", io.Discard, &stderr); got != 0 {
		t.Fatalf("exit = %d, stderr=%q", got, stderr.String())
	}
	if strings.Contains(diagnostics.String(), config.Program+": multiplexer ") {
		t.Fatalf("tick printed a multiplexer line: %q", diagnostics.String())
	}
}
