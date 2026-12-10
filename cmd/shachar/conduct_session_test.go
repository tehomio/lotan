package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/zellij"
)

// herdrScript is a fake herdr CLI: it answers the three list verbs for one
// workspace (w1) holding one tab (w1:t1) and one pane (w1:p1), and fails the
// test on any other command. No real herdr is ever spawned.
type herdrScript struct {
	t     *testing.T
	label string
	calls [][]string
}

func (h *herdrScript) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	h.t.Helper()
	h.calls = append(h.calls, argv)
	joined := strings.Join(argv, " ")
	var body string
	switch {
	case strings.HasSuffix(joined, "workspace list"):
		body = fmt.Sprintf(`{"workspaces":[{"workspace_id":"w1","label":%q,"number":1}]}`, h.label)
	case strings.HasSuffix(joined, "tab list --workspace w1"):
		body = `{"tabs":[{"tab_id":"w1:t1","workspace_id":"w1","label":"main","number":1}]}`
	case strings.HasSuffix(joined, "pane list --workspace w1"):
		body = `{"panes":[{"pane_id":"w1:p1","tab_id":"w1:t1","workspace_id":"w1"}]}`
	default:
		h.t.Fatalf("unexpected herdr command: %q", argv)
	}
	return process.CommandResult{Argv: argv, Stdout: `{"id":"x","result":` + body + `}`}, nil
}

func useHerdrScript(t *testing.T, label string) *herdrScript {
	t.Helper()
	script := &herdrScript{t: t, label: label}
	herdrRunner = script
	t.Cleanup(func() { herdrRunner = nil })
	return script
}

// zellijScript is a fake zellij CLI: it answers list-panes and list-tabs for
// one tab holding the given pane ids, and fails the test on any other command
// or on any call that does not address expectSession.
type zellijScript struct {
	t     *testing.T
	panes []int64
	calls [][]string
	// expectSession is the session every call must name with --session; empty
	// means the call must carry no --session flag at all.
	expectSession string
	// listPanesErr, when set, makes every list-panes call fail.
	listPanesErr error
}

func (z *zellijScript) Run(argv []string, _ process.Options) (process.CommandResult, error) {
	z.t.Helper()
	z.calls = append(z.calls, argv)
	want := []string{"zellij"}
	if z.expectSession != "" {
		want = append(want, "--session", z.expectSession)
	}
	if len(argv) <= len(want) || strings.Join(argv[:len(want)], "\x00") != strings.Join(want, "\x00") || argv[len(want)] != "action" {
		z.t.Fatalf("zellij call %q does not address session %q", argv, z.expectSession)
	}
	joined := strings.Join(argv, " ")
	var body string
	switch {
	case strings.HasSuffix(joined, "action list-panes -a -j") && z.listPanesErr != nil:
		return process.CommandResult{Argv: argv}, z.listPanesErr
	case strings.HasSuffix(joined, "action list-panes -a -j"):
		records := make([]string, 0, len(z.panes))
		for _, n := range z.panes {
			records = append(records, fmt.Sprintf(`{"id":%d,"is_plugin":false,"tab_id":0,"tab_name":"Infra","title":"t"}`, n))
		}
		body = "[" + strings.Join(records, ",") + "]"
	case strings.HasSuffix(joined, "action list-tabs -a -j"):
		body = `[{"tab_id":0,"name":"Infra","position":0,"active":true}]`
	default:
		z.t.Fatalf("unexpected zellij command: %q", argv)
	}
	return process.CommandResult{Argv: argv, Stdout: body}, nil
}

// useZellijScript installs a scripted zellij for the test and restores the
// PREVIOUS runner (the fail-closed TestMain one), never nil. session is the
// session every call must address ("" for none), so each test pins the
// session its snapshot is read from.
func useZellijScript(t *testing.T, session string, panes ...int64) *zellijScript {
	t.Helper()
	script := &zellijScript{t: t, panes: panes, expectSession: session}
	previous := zellijRunner
	zellijRunner = script
	t.Cleanup(func() { zellijRunner = previous })
	return script
}

const foreignZellijPaneRefusal = `home pane "terminal_9" is not in this multiplexer session — run the scheduler from the pane it should live in`

func TestAttachHomePaneOnZellijAcceptsAPaneInTheBoundSession(t *testing.T) {
	isolateEnvironment(t)
	script := useZellijScript(t, "B", 42)
	pane, err := attachHomePane(fleetCfg(t), "zellij", "B", map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42"})
	if err != nil || pane != "terminal_42" {
		t.Fatalf("attachHomePane = %q, %v; want terminal_42, nil", pane, err)
	}
	if len(script.calls) == 0 {
		t.Fatal("zellij snapshot was never read")
	}
	sawPanes := false
	for _, argv := range script.calls {
		sawPanes = sawPanes || strings.Contains(strings.Join(argv, " "), "list-panes")
	}
	if !sawPanes {
		t.Fatalf("no list-panes call in %q", script.calls)
	}
}

func TestAttachHomePaneOnZellijRefusesAPaneOutsideTheBoundSession(t *testing.T) {
	isolateEnvironment(t)
	useZellijScript(t, "B", 42)
	pane, err := attachHomePane(fleetCfg(t), "zellij", "B", map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "9"})
	if pane != "" || err == nil || err.Error() != foreignZellijPaneRefusal {
		t.Fatalf("attachHomePane = %q, %v; want refusal %q", pane, err, foreignZellijPaneRefusal)
	}
	if !errors.Is(err, errs.ErrScheduler) || errors.Is(err, errs.ErrZellij) {
		t.Fatalf("err kind wrong: %v", err)
	}
}

func TestAttachHomePaneOnZellijSurfacesASnapshotFailure(t *testing.T) {
	isolateEnvironment(t)
	script := useZellijScript(t, "B", 42)
	script.listPanesErr = errors.New("list-panes boom")
	pane, err := attachHomePane(fleetCfg(t), "zellij", "B", map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42"})
	if pane != "" || err == nil || !strings.Contains(err.Error(), "list-panes boom") {
		t.Fatalf("attachHomePane = %q, %v; want empty pane and the list-panes boom error", pane, err)
	}
}

func TestAttachRefusesAForeignZellijPaneBeforeStampingAnything(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "9"})
	useZellijScript(t, "B", 42)
	rec := attachMaxPriorityStub(t)
	state := t.TempDir()
	var stderr bytes.Buffer
	got := runAttachSubcommand([]string{"--no-reload"},
		options{repo: t.TempDir(), stateDir: state}, "B", io.Discard, &stderr)
	if got != exitError || !strings.Contains(stderr.String(), foreignZellijPaneRefusal) || rec.calls != 0 {
		t.Fatalf("exit=%d calls=%d stderr=%q", got, rec.calls, stderr.String())
	}
	if regs, _ := fleets.Scan(state); len(regs) != 0 {
		t.Fatalf("registrations created: %+v", regs)
	}
	if entries, err := os.ReadDir(state); err != nil || len(entries) != 0 {
		t.Fatalf("state dir written: %v %v", entries, err)
	}
}

func TestAttachAndAttachedLoopRefuseAForeignZellijPaneIdentically(t *testing.T) {
	isolateEnvironment(t)
	useZellijScript(t, "A", 42)
	cfg := fleetCfg(t)
	env := map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "9", zellij.EnvSession: "A"}
	_, attachErr := attachHomePane(cfg, "zellij", "", env)
	_, loopErr := conductAttachedLoopRegistration(cfg, "", env, multiplexer.BackendZellij)
	for name, err := range map[string]error{"attach": attachErr, "loop": loopErr} {
		if err == nil || err.Error() != foreignZellijPaneRefusal || !errors.Is(err, errs.ErrScheduler) {
			t.Fatalf("%s err = %v; want scheduler refusal %q", name, err, foreignZellijPaneRefusal)
		}
	}
}

func TestAttachHomePaneOnZellijRefusesOutsideZellijBeforeAnySnapshot(t *testing.T) {
	isolateEnvironment(t)
	script := useZellijScript(t, "B", 42)
	_, err := attachHomePane(fleetCfg(t), "zellij", "B", map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "not running inside a zellij session") {
		t.Fatalf("err = %v; want not-inside refusal", err)
	}
	if len(script.calls) != 0 {
		t.Fatalf("zellij was called before the inside check: %q", script.calls)
	}
}

var herdrInsideEnv = map[string]string{"HERDR_ENV": "1", "HERDR_PANE_ID": "w1:p1"}

// fleetCfg is a config whose state directory holds the repository's one fleet
// registration, the thing that lets a detached loop run.
func fleetCfg(t *testing.T) config.Config {
	t.Helper()
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = t.TempDir()
	ts := events.FormatTS(events.Utcnow())
	reg := fleets.Registration{Domain: singleFleetRegistryName, TabBase: "Shachar", Source: fleets.SourceServe, RegisteredAt: ts, UpdatedAt: ts}
	if _, err := fleets.Register(cfg.StateDir, reg); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// A detached loop on herdr has no session to name, and needs none: herdr
// discovers its own socket. On zellij the same call is refused.
func TestLoopRegistrationDetachedRefusesNoSessionOnlyOnZellij(t *testing.T) {
	isolateEnvironment(t)
	conductRemoveZellijEnv(t)
	cfg := fleetCfg(t)

	reg, err := conductLoopRegistration(cfg, "herdr", "")
	if err != nil || reg != nil {
		t.Fatalf("herdr detached loop = %+v, %v; want nil, nil", reg, err)
	}
	_, err = conductLoopRegistration(cfg, "zellij", "")
	if err == nil || err.Error() != noZellijSessionMessage {
		t.Fatalf("zellij detached loop err = %v, want %q", err, noZellijSessionMessage)
	}
	// A named session satisfies zellij.
	if reg, err = conductLoopRegistration(cfg, "zellij", "work"); err != nil || reg != nil {
		t.Fatalf("zellij detached loop with --session = %+v, %v; want nil, nil", reg, err)
	}
}

// The attached loop registers the one fleet under its resolved name; the herdr
// workspace label is only the registration's tab base, never the fleet's name.
func TestLoopRegistrationAttachedOnHerdrNamesFleetFromWorkspace(t *testing.T) {
	isolateEnvironment(t)
	script := useHerdrScript(t, "Infra [BLOCKED]")
	reg, err := conductAttachedLoopRegistration(config.DefaultConfig(t.TempDir()), "", herdrInsideEnv, multiplexer.BackendHerdr)
	if err != nil {
		t.Fatalf("attached herdr loop: %v", err)
	}
	if reg == nil || reg.Domain != singleFleetRegistryName || reg.TabBase != "Infra" || reg.HomePaneID == nil || *reg.HomePaneID != "w1:p1" || reg.Source != fleets.SourceLoop {
		t.Fatalf("registration = %+v, want domain %s, tab Infra, home pane w1:p1", reg, singleFleetRegistryName)
	}
	if len(script.calls) == 0 {
		t.Fatal("herdr snapshot was never read")
	}
}

// An unnamed workspace no longer refuses the loop: a workspace name does not
// name the fleet, so the registration takes the fleet's default tab base.
func TestLoopRegistrationAttachedOnHerdrUnnamedWorkspaceTakesRepoDefaultTabBase(t *testing.T) {
	isolateEnvironment(t)
	useHerdrScript(t, "")
	repo := filepath.Join(t.TempDir(), "lotan")
	reg, err := conductAttachedLoopRegistration(config.DefaultConfig(repo), "", herdrInsideEnv, multiplexer.BackendHerdr)
	if err != nil {
		t.Fatalf("attached herdr loop: %v", err)
	}
	if reg == nil || reg.Domain != singleFleetRegistryName || reg.TabBase != "lotan" || reg.TabExplicit {
		t.Fatalf("registration = %+v, want domain %s, defaulted tab lotan", reg, singleFleetRegistryName)
	}
}

// attachHomePane on herdr reads the home pane from HERDR_PANE_ID and checks it
// against the bound session's snapshot; outside herdr it refuses with herdr's
// message.
func TestAttachHomePaneOnHerdr(t *testing.T) {
	isolateEnvironment(t)
	script := useHerdrScript(t, "Infra")
	cfg := config.DefaultConfig(t.TempDir())

	pane, err := attachHomePane(cfg, "herdr", "", herdrInsideEnv)
	if err != nil || pane != "w1:p1" {
		t.Fatalf("attachHomePane inside herdr = %q, %v; want w1:p1", pane, err)
	}
	if len(script.calls) == 0 {
		t.Fatal("herdr snapshot was never read")
	}
	_, err = attachHomePane(cfg, "herdr", "", map[string]string{})
	if err == nil || !strings.Contains(err.Error(), "not running inside a herdr pane") {
		t.Fatalf("attachHomePane outside herdr err = %v, want the herdr refusal", err)
	}
}

// A pane id from another herdr session is refused: pane ids are not unique
// across sessions, so HERDR_PANE_ID is only meaningful in the session it
// came from.
func TestAttachHomePaneOnHerdrRefusesAPaneOutsideTheBoundSession(t *testing.T) {
	isolateEnvironment(t)
	useHerdrScript(t, "Infra")
	env := map[string]string{"HERDR_ENV": "1", "HERDR_PANE_ID": "w9:p9"}

	pane, err := attachHomePane(config.DefaultConfig(t.TempDir()), "herdr", "", env)
	if pane != "" || err == nil || err.Error() != foreignPaneRefusal ||
		!errors.Is(err, errs.ErrScheduler) || errors.Is(err, errs.ErrHerdr) {
		t.Fatalf("attachHomePane = %q, %v; want the scheduler not-in-session refusal", pane, err)
	}
}

// The snapshot is the BOUND session's: every herdr call names --session B.
func TestAttachHomePaneOnHerdrChecksTheNamedSession(t *testing.T) {
	isolateEnvironment(t)
	script := useHerdrScript(t, "Infra")

	pane, err := attachHomePane(config.DefaultConfig(t.TempDir()), "herdr", "B", herdrInsideEnv)
	if err != nil || pane != "w1:p1" {
		t.Fatalf("attachHomePane = %q, %v; want w1:p1", pane, err)
	}
	if len(script.calls) == 0 {
		t.Fatal("herdr snapshot was never read")
	}
	for _, argv := range script.calls {
		if len(argv) < 3 || argv[1] != "--session" || argv[2] != "B" {
			t.Fatalf("herdr call %q does not carry --session B", argv)
		}
	}
}

// The attached loop already refuses a home pane outside the snapshot.
func TestLoopRegistrationAttachedOnHerdrRefusesAPaneOutsideTheSession(t *testing.T) {
	isolateEnvironment(t)
	useHerdrScript(t, "Infra")
	env := map[string]string{"HERDR_ENV": "1", "HERDR_PANE_ID": "w9:p9"}

	reg, err := conductAttachedLoopRegistration(config.DefaultConfig(t.TempDir()), "", env, multiplexer.BackendHerdr)
	if reg != nil || err == nil || !strings.Contains(err.Error(), `home pane "w9:p9" is not in this multiplexer session`) {
		t.Fatalf("reg = %+v, err = %v; want the multiplexer-session refusal", reg, err)
	}
}

// foreignPaneRefusal is scheduler.HomePane's refusal for the w9:p9 home pane
// the herdr fake does not have.
const foreignPaneRefusal = `home pane "w9:p9" is not in this multiplexer session — run the scheduler from the pane it should live in`

// attach and the attached loop share one membership rule, so a foreign home
// pane is refused with the same bytes by both.
func TestAttachAndAttachedLoopRefuseAForeignPaneIdentically(t *testing.T) {
	isolateEnvironment(t)
	useHerdrScript(t, "Infra")
	env := map[string]string{"HERDR_ENV": "1", "HERDR_PANE_ID": "w9:p9"}
	cfg := config.DefaultConfig(t.TempDir())

	_, attachErr := attachHomePane(cfg, "herdr", "", env)
	_, loopErr := conductAttachedLoopRegistration(cfg, "", env, multiplexer.BackendHerdr)

	for name, err := range map[string]error{"attach": attachErr, "loop": loopErr} {
		if err == nil || err.Error() != foreignPaneRefusal || !errors.Is(err, errs.ErrScheduler) || errors.Is(err, errs.ErrHerdr) {
			t.Fatalf("%s err = %v; want the scheduler not-in-session refusal", name, err)
		}
	}
}

// entryPointStub stops the conductor after registration and records what the
// subcommand handed it. The configured backend is zellij, so --multiplexer
// herdr is the only thing that can select herdr: a subcommand that drops the
// flag falls back to zellij and the assertions below fail.
func entryPointStub(t *testing.T) (*attachMaxPriorityRecorder, options) {
	t.Helper()
	isolateEnvironment(t)
	rec := attachMaxPriorityStub(t)
	conductRemoveZellijEnv(t)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	cfgPath := filepath.Join(t.TempDir(), "shachar.toml")
	if err := os.WriteFile(cfgPath, []byte("[multiplexer]\nbackend = \"zellij\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return rec, options{repo: t.TempDir(), stateDir: t.TempDir(), config: cfgPath, multiplexer: "herdr"}
}

func TestRunLoopSubcommandThreadsTheMultiplexerFlagToTheRegistration(t *testing.T) {
	rec, opts := entryPointStub(t)
	script := useHerdrScript(t, "Infra")
	var stderr bytes.Buffer
	got := runLoopSubcommand([]string{"--no-reload"}, opts, "", io.Discard, &stderr)
	reg := rec.reg
	if got != exitOK || rec.calls != 1 || reg == nil || reg.Domain != singleFleetRegistryName || reg.TabBase != "Infra" ||
		reg.HomePaneID == nil || *reg.HomePaneID != "w1:p1" || reg.Source != fleets.SourceLoop {
		t.Fatalf("exit=%d calls=%d reg=%+v stderr=%q; want a herdr-derived loop registration", got, rec.calls, reg, stderr.String())
	}
	if len(script.calls) == 0 {
		t.Fatal("herdr snapshot was never read")
	}
}

func TestRunAttachSubcommandThreadsTheMultiplexerFlagToTheHomePane(t *testing.T) {
	rec, opts := entryPointStub(t)
	useHerdrScript(t, "Infra")
	var stderr bytes.Buffer
	got := runAttachSubcommand([]string{"--no-reload"}, opts, "", io.Discard, &stderr)
	reg := rec.reg
	if got != exitOK || rec.calls != 1 || reg == nil || reg.HomePaneID == nil || *reg.HomePaneID != "w1:p1" ||
		reg.Source != fleets.SourceAttach {
		t.Fatalf("exit=%d calls=%d reg=%+v stderr=%q; want home pane w1:p1 from HERDR_PANE_ID", got, rec.calls, reg, stderr.String())
	}
}

const foreignZellijSessionRefusalText = `home pane is in zellij session "A", not the bound session "B" — run this from a pane inside the session it should live in`

func TestAttachHomePaneOnZellijRefusesAForeignSessionBeforeAnySnapshot(t *testing.T) {
	isolateEnvironment(t)
	script := useZellijScript(t, "B", 42)
	pane, err := attachHomePane(fleetCfg(t), "zellij", "B", map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42", zellij.EnvSession: "A"})
	if pane != "" || err == nil || err.Error() != foreignZellijSessionRefusalText {
		t.Fatalf("attachHomePane = %q, %v; want refusal %q", pane, err, foreignZellijSessionRefusalText)
	}
	if len(script.calls) != 0 {
		t.Fatalf("zellij called before refusal: %q", script.calls)
	}
}

func TestAttachHomePaneOnZellijAcceptsTheMatchingSession(t *testing.T) {
	isolateEnvironment(t)
	useZellijScript(t, "B", 42)
	pane, err := attachHomePane(fleetCfg(t), "zellij", "B", map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42", zellij.EnvSession: "B"})
	if err != nil || pane != "terminal_42" {
		t.Fatalf("attachHomePane = %q, %v; want terminal_42, nil", pane, err)
	}
}

func TestAttachRefusesAForeignZellijSessionBeforeStampingAnything(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42", zellij.EnvSession: "A"})
	script := useZellijScript(t, "B", 42)
	rec := attachMaxPriorityStub(t)
	state := t.TempDir()
	var stderr bytes.Buffer
	got := runAttachSubcommand([]string{"--no-reload"},
		options{repo: t.TempDir(), stateDir: state}, "B", io.Discard, &stderr)
	want := config.Program + ": " + foreignZellijSessionRefusalText + "\n"
	if got != exitError || stderr.String() != want || rec.calls != 0 {
		t.Fatalf("exit=%d calls=%d stderr=%q; want %q", got, rec.calls, stderr.String(), want)
	}
	if len(script.calls) != 0 {
		t.Fatalf("zellij called: %q", script.calls)
	}
	if regs, _ := fleets.Scan(state); len(regs) != 0 {
		t.Fatalf("registrations created: %+v", regs)
	}
	if entries, err := os.ReadDir(state); err != nil || len(entries) != 0 {
		t.Fatalf("state dir written: %v %v", entries, err)
	}
}

func TestAttachHomePaneOnZellijAcceptsAnUnsetAmbientSession(t *testing.T) {
	isolateEnvironment(t)
	useZellijScript(t, "B", 42)
	pane, err := attachHomePane(fleetCfg(t), "zellij", "B", map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42"})
	if err != nil || pane != "terminal_42" {
		t.Fatalf("attachHomePane = %q, %v; want terminal_42, nil", pane, err)
	}
}

func TestAttachHomePaneOnHerdrIgnoresAForeignZellijSession(t *testing.T) {
	isolateEnvironment(t)
	useHerdrScript(t, "Infra")
	env := map[string]string{zellij.EnvSession: "A"}
	for k, v := range herdrInsideEnv {
		env[k] = v
	}
	pane, err := attachHomePane(config.DefaultConfig(t.TempDir()), "herdr", "B", env)
	if err != nil || pane != "w1:p1" {
		t.Fatalf("attachHomePane = %q, %v; want w1:p1, nil", pane, err)
	}
}
