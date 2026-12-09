package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/store"
)

// An env HERDR_SESSION only matters where it can become herdr's `--session`:
// with an explicit session it is overridden, so a bad value must not refuse
// the command; with none, it must be refused before any herdr verb runs.

// badHerdrSessionEnv isolates the process environment to a herdr pane whose
// HERDR_SESSION would be read as a flag, with herdr verbs forbidden.
func badHerdrSessionEnv(t *testing.T) {
	t.Helper()
	isolateEnvironment(t)
	for _, key := range []string{"HERDR_ENV", "HERDR_PANE_ID", "HERDR_SOCKET_PATH", "HERDR_SESSION"} {
		t.Setenv(key, "")
		_ = os.Unsetenv(key)
	}
	conductRemoveZellijEnv(t)
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv("HERDR_SESSION", "-bad")
	old := herdrRunner
	herdrRunner = refusingRunner{t}
	t.Cleanup(func() { herdrRunner = old })
}

func requireHerdrSessionRefusal(t *testing.T, err error) {
	t.Helper()
	if err == nil || !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "HERDR_SESSION") {
		t.Fatalf("err = %v; want ErrConfig naming HERDR_SESSION", err)
	}
}

// requireOnlySession fails unless every herdr call script saw carried
// --session session, so the bad env value never reached an argv.
func requireOnlySession(t *testing.T, script *herdrScript, session string) {
	t.Helper()
	if len(script.calls) == 0 {
		t.Fatal("herdr snapshot was never read")
	}
	for _, argv := range script.calls {
		if len(argv) < 3 || argv[1] != "--session" || argv[2] != session {
			t.Fatalf("herdr call %q does not carry --session %s", argv, session)
		}
	}
}

func TestRunAttachSubcommandExplicitSessionOverridesBadEnvHerdrSession(t *testing.T) {
	rec := attachMaxPriorityStub(t)
	badHerdrSessionEnv(t)
	// attach checks the home pane against the bound session's snapshot.
	script := useHerdrScript(t, "Infra")
	opts := options{repo: t.TempDir(), stateDir: t.TempDir(), multiplexer: "herdr"}
	var stderr bytes.Buffer
	got := runAttachSubcommand([]string{"--no-reload"}, opts, "named", io.Discard, &stderr)
	if got != exitOK || rec.calls != 1 || rec.reg == nil || rec.reg.HomePaneID == nil || *rec.reg.HomePaneID != "w1:p1" {
		t.Fatalf("exit=%d calls=%d reg=%+v stderr=%q; want an attach bound to the explicit session", got, rec.calls, rec.reg, stderr.String())
	}
	requireOnlySession(t, script, "named")
}

func TestRunAttachSubcommandRefusesBadEnvHerdrSessionWithoutExplicitSession(t *testing.T) {
	rec := attachMaxPriorityStub(t)
	badHerdrSessionEnv(t)
	opts := options{repo: t.TempDir(), stateDir: t.TempDir(), multiplexer: "herdr"}
	var stderr bytes.Buffer
	got := runAttachSubcommand([]string{"--no-reload"}, opts, "", io.Discard, &stderr)
	if got != exitError || rec.calls != 0 || !strings.Contains(stderr.String(), "HERDR_SESSION must match") {
		t.Fatalf("exit=%d calls=%d stderr=%q; want a refusal naming HERDR_SESSION before the conductor runs", got, rec.calls, stderr.String())
	}
}

func TestAttachHomePaneHerdrEnvSession(t *testing.T) {
	badHerdrSessionEnv(t)
	cfg := config.DefaultConfig(t.TempDir())
	env := map[string]string{"HERDR_ENV": "1", "HERDR_PANE_ID": "w1:p1", "HERDR_SESSION": "-bad"}
	script := useHerdrScript(t, "Infra")
	if pane, err := attachHomePane(cfg, "herdr", "named", env); err != nil || pane != "w1:p1" {
		t.Fatalf("explicit session: attachHomePane = %q, %v; want w1:p1", pane, err)
	}
	requireOnlySession(t, script, "named")
	herdrRunner = refusingRunner{t}
	_, err := attachHomePane(cfg, "herdr", "", env)
	requireHerdrSessionRefusal(t, err)
}

func TestConductLoopRegistrationHerdrEnvSession(t *testing.T) {
	badHerdrSessionEnv(t)
	// Outside herdr the ambient client decides alone; it must not refuse over
	// an env session it never passes to herdr.
	_ = os.Unsetenv("HERDR_ENV")
	cfg := fleetCfg(t)
	if reg, err := conductLoopRegistration(cfg, "herdr", "named"); err != nil || reg != nil {
		t.Fatalf("conductLoopRegistration = %+v, %v; want a detached loop with no error", reg, err)
	}
}

func TestBuildSeamsHerdrEnvSession(t *testing.T) {
	badHerdrSessionEnv(t)
	cfg := config.DefaultConfig(t.TempDir())
	cfg.StateDir = t.TempDir()
	opts := options{multiplexer: "herdr"}

	seams := buildSeams(cfg, store.New(cfg, nil), opts, "named", false, nil)
	if sched, err := seams.MakeScheduler(cfg, nil, nil); err != nil || sched == nil {
		t.Fatalf("explicit session: MakeScheduler = %v, %v; want a scheduler", sched, err)
	}
	if compactor, err := seams.MakeCompactor(cfg, nil, "", ""); err != nil || compactor == nil {
		t.Fatalf("explicit session: MakeCompactor = %v, %v; want a compactor", compactor, err)
	}

	seams = buildSeams(cfg, store.New(cfg, nil), opts, "", false, nil)
	_, err := seams.MakeScheduler(cfg, nil, nil)
	requireHerdrSessionRefusal(t, err)
	_, err = seams.MakeCompactor(cfg, nil, "", "")
	requireHerdrSessionRefusal(t, err)
}
