package main

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/compact"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/zellij"
)

type compactCapturingResetter struct {
	outcome compact.Outcome
	reason  string
	prompts string
}

func (c *compactCapturingResetter) ResetNow(reason string, _ *scheduler.TickReport, prompts string) compact.Outcome {
	c.reason, c.prompts = reason, prompts
	return c.outcome
}

func TestCompactDisabledRefusesBeforeReadingPane(t *testing.T) {
	isolateEnvironment(t)
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = false\n")
	var stdout, stderr bytes.Buffer
	if got := runCompactSubcommand(nil, "", options{repo: repo}, &stdout, &stderr); got != exitError {
		t.Fatalf("runCompactSubcommand disabled exit = %d, want %d", got, exitError)
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), "[compact] enabled is false") {
		t.Fatalf("disabled output stdout=%q stderr=%q", stdout.String(), stderr.String())
	}
}

func TestCompactOutcomeBranchesReasonAndJSON(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "7"})
	useZellijScript(t, "", 7)
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = true\n")

	for _, tc := range []struct {
		name     string
		argv     []string
		json     bool
		outcome  compact.Outcome
		wantCode int
	}{
		{"sent description", []string{"--reason", "runbook edited"}, false, compact.Outcome{Reason: "runbook edited", Sent: true, Settled: true}, exitOK},
		{"outcome errors are an operational failure", nil, false, compact.Outcome{Reason: "asked for by hand", Errors: []string{"write failed"}}, exitTickFailed},
		{"JSON forwards option", nil, true, compact.Outcome{Reason: "asked for by hand", Sent: true}, exitOK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resetter := &compactCapturingResetter{outcome: tc.outcome}
			compactUseResetter(t, resetter)
			previousOut, previousErr := emitOut, emitErr
			t.Cleanup(func() { emitOut, emitErr = previousOut, previousErr })
			var emitted, diagnostics bytes.Buffer
			emitOut, emitErr = &emitted, &diagnostics
			if got := runCompactSubcommand(tc.argv, "", options{repo: repo, json: tc.json}, &bytes.Buffer{}, &bytes.Buffer{}); got != tc.wantCode {
				t.Fatalf("exit = %d, want %d; diagnostics=%q", got, tc.wantCode, diagnostics.String())
			}
			if resetter.reason != tc.outcome.Reason {
				t.Fatalf("ResetNow reason = %q, want %q", resetter.reason, tc.outcome.Reason)
			}
			if !tc.json && emitted.String() != tc.outcome.Describe()+"\n" {
				t.Fatalf("emitted text = %q, want exact outcome description %q", emitted.String(), tc.outcome.Describe()+"\n")
			}
			if tc.json && !strings.Contains(emitted.String(), "\"errors\": []") {
				t.Fatalf("JSON normalized empty errors = %q", emitted.String())
			}
			if !tc.json && strings.Contains(emitted.String(), "\"reason\"") {
				t.Fatalf("asJSON=false emitted JSON: %q", emitted.String())
			}
		})
	}
}

func TestCompactFlagAndHelpDiscipline(t *testing.T) {
	isolateEnvironment(t)
	var stdout, stderr bytes.Buffer
	if got := runCompactSubcommand([]string{"--help"}, "", options{}, &stdout, &stderr); got != exitOK || stdout.Len() == 0 || stderr.Len() != 0 {
		t.Fatalf("help exit=%d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if got := runCompactSubcommand([]string{"--unknown"}, "", options{}, &stdout, &stderr); got != exitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage:") {
		t.Fatalf("unknown flag exit=%d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if got := runCompactSubcommand([]string{"extra"}, "", options{}, &stdout, &stderr); got != exitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), "unrecognized arguments: extra") {
		t.Fatalf("trailing argument exit=%d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
	}
	for argv, want := range map[string]string{"a b": "unrecognized arguments: a b", "--": "unrecognized arguments: --", "--nope": "unrecognized arguments: --nope", "--reason": "argument --reason: expected one argument"} {
		stdout.Reset()
		stderr.Reset()
		if got := runCompactSubcommand(strings.Fields(argv), "", options{}, &stdout, &stderr); got != exitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), want) {
			t.Fatalf("%q exit=%d stdout=%q stderr=%q, want %q", argv, got, stdout.String(), stderr.String(), want)
		}
	}
}

func TestCompactSessionSteersAndRefusesBeforeClient(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "7"})
	useZellijScript(t, "flag", 7)
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = true\n[zellij]\nsession = \"configured\"\n")
	var compactorCalls int
	compactUseResetter(t, &compactCapturingResetter{outcome: compact.Outcome{Reason: "asked for by hand", Sent: true}})
	previous := compactorFor
	compactorFor = func(config.Config, multiplexer.Client, *store.Store, string, string, map[string]string) (compactResetter, error) {
		compactorCalls++
		return &compactCapturingResetter{outcome: compact.Outcome{Reason: "asked for by hand", Sent: true}}, nil
	}
	t.Cleanup(func() { compactorFor = previous })
	compactUseEmitBuffers(t)
	if got := runCompactSubcommand(nil, "flag", options{repo: repo}, &bytes.Buffer{}, &bytes.Buffer{}); got != exitOK || compactorCalls != 1 {
		t.Fatalf("session steering exit=%d compactor calls=%d", got, compactorCalls)
	}
	var stdout, stderr bytes.Buffer
	if got := runCompactSubcommand(nil, "-steal", options{repo: repo}, &stdout, &stderr); got != exitError || compactorCalls != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "--session") {
		t.Fatalf("bad session exit=%d stdout=%q stderr=%q compactor calls=%d", got, stdout.String(), stderr.String(), compactorCalls)
	}
}

func compactUseResetter(t *testing.T, resetter compactResetter) {
	t.Helper()
	previous := compactorFor
	t.Cleanup(func() { compactorFor = previous })
	compactorFor = func(config.Config, multiplexer.Client, *store.Store, string, string, map[string]string) (compactResetter, error) {
		return resetter, nil
	}
}

// On herdr, compact checks the ambient HERDR_PANE_ID against the bound
// session's snapshot before a compactor exists to type into it: --session may
// name another session, and herdr pane ids coincide across sessions.
func TestCompactOnHerdrRefusesAHomePaneOutsideTheBoundSession(t *testing.T) {
	isolateEnvironment(t)
	useHerdrScript(t, "Infra")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w9:p9")
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = true\n")
	var compactorCalls int
	previous := compactorFor
	t.Cleanup(func() { compactorFor = previous })
	compactorFor = func(config.Config, multiplexer.Client, *store.Store, string, string, map[string]string) (compactResetter, error) {
		compactorCalls++
		return &compactCapturingResetter{}, nil
	}
	var stdout, stderr bytes.Buffer
	got := runCompactSubcommand(nil, "B", options{repo: repo, multiplexer: "herdr"}, &stdout, &stderr)
	if got != exitError || compactorCalls != 0 || stdout.Len() != 0 ||
		!strings.Contains(stderr.String(), `home pane "w9:p9" is not in this multiplexer session`) {
		t.Fatalf("exit=%d compactor calls=%d stdout=%q stderr=%q", got, compactorCalls, stdout.String(), stderr.String())
	}
}

// A herdr home pane that IS in the bound session reaches the compactor as its
// explicit pane, read from that session (every call carries --session B).
func TestCompactOnHerdrPassesTheCheckedHomePane(t *testing.T) {
	isolateEnvironment(t)
	script := useHerdrScript(t, "Infra")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = true\n")
	var gotPane string
	previous := compactorFor
	t.Cleanup(func() { compactorFor = previous })
	compactorFor = func(_ config.Config, _ multiplexer.Client, _ *store.Store, homePaneID, _ string, _ map[string]string) (compactResetter, error) {
		gotPane = homePaneID
		return &compactCapturingResetter{outcome: compact.Outcome{Reason: "asked for by hand", Sent: true}}, nil
	}
	compactUseEmitBuffers(t)
	var stderr bytes.Buffer
	if got := runCompactSubcommand(nil, "B", options{repo: repo, multiplexer: "herdr"}, &bytes.Buffer{}, &stderr); got != exitOK || gotPane != "w1:p1" {
		t.Fatalf("exit=%d pane=%q stderr=%q; want exitOK with w1:p1", got, gotPane, stderr.String())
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

func compactUseEmitBuffers(t *testing.T) {
	t.Helper()
	previousOut, previousErr := emitOut, emitErr
	t.Cleanup(func() { emitOut, emitErr = previousOut, previousErr })
	emitOut, emitErr = &bytes.Buffer{}, &bytes.Buffer{}
}

// On zellij, compact checks the ambient ZELLIJ_PANE_ID against the bound
// session's snapshot before a compactor exists to type into it.
func TestCompactOnZellijRefusesAHomePaneOutsideTheBoundSession(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "9"})
	useZellijScript(t, "B", 42)
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = true\n")
	var compactorCalls int
	previous := compactorFor
	t.Cleanup(func() { compactorFor = previous })
	compactorFor = func(config.Config, multiplexer.Client, *store.Store, string, string, map[string]string) (compactResetter, error) {
		compactorCalls++
		return &compactCapturingResetter{}, nil
	}
	var stdout, stderr bytes.Buffer
	got := runCompactSubcommand(nil, "B", options{repo: repo}, &stdout, &stderr)
	want := config.Program + ": " + foreignZellijPaneRefusal + "\n"
	if got != exitError || compactorCalls != 0 || stdout.Len() != 0 || stderr.String() != want {
		t.Fatalf("exit=%d compactor calls=%d stdout=%q stderr=%q; want stderr %q", got, compactorCalls, stdout.String(), stderr.String(), want)
	}
}

func TestCompactOnZellijPassesTheCheckedHomePane(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42"})
	script := useZellijScript(t, "B", 42)
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = true\n")
	var gotPane string
	previous := compactorFor
	t.Cleanup(func() { compactorFor = previous })
	compactorFor = func(_ config.Config, _ multiplexer.Client, _ *store.Store, homePaneID, _ string, _ map[string]string) (compactResetter, error) {
		gotPane = homePaneID
		return &compactCapturingResetter{outcome: compact.Outcome{Reason: "asked for by hand", Sent: true}}, nil
	}
	compactUseEmitBuffers(t)
	var stderr bytes.Buffer
	if got := runCompactSubcommand(nil, "B", options{repo: repo}, &bytes.Buffer{}, &stderr); got != exitOK || gotPane != "terminal_42" {
		t.Fatalf("exit=%d pane=%q stderr=%q; want exitOK with terminal_42", got, gotPane, stderr.String())
	}
	if len(script.calls) == 0 {
		t.Fatal("zellij snapshot was never read")
	}
}

func TestCompactOnZellijSurfacesASnapshotFailureBeforeAnyCompactor(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42"})
	useZellijScript(t, "B", 42).listPanesErr = errors.New("list-panes boom")
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = true\n")
	var compactorCalls int
	previous := compactorFor
	t.Cleanup(func() { compactorFor = previous })
	compactorFor = func(config.Config, multiplexer.Client, *store.Store, string, string, map[string]string) (compactResetter, error) {
		compactorCalls++
		return &compactCapturingResetter{}, nil
	}
	var stdout, stderr bytes.Buffer
	got := runCompactSubcommand(nil, "B", options{repo: repo}, &stdout, &stderr)
	if got != exitError || compactorCalls != 0 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "list-panes boom") {
		t.Fatalf("exit=%d compactor calls=%d stdout=%q stderr=%q", got, compactorCalls, stdout.String(), stderr.String())
	}
}

func TestCompactOnZellijRefusesAForeignSessionBeforeAnySnapshot(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42", zellij.EnvSession: "A"})
	script := useZellijScript(t, "B", 42)
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = true\n")
	var compactorCalls int
	previous := compactorFor
	t.Cleanup(func() { compactorFor = previous })
	compactorFor = func(config.Config, multiplexer.Client, *store.Store, string, string, map[string]string) (compactResetter, error) {
		compactorCalls++
		return &compactCapturingResetter{}, nil
	}
	var stdout, stderr bytes.Buffer
	got := runCompactSubcommand(nil, "B", options{repo: repo}, &stdout, &stderr)
	want := config.Program + ": " + foreignZellijSessionRefusalText + "\n"
	if got != exitError || compactorCalls != 0 || stdout.Len() != 0 || stderr.String() != want || len(script.calls) != 0 {
		t.Fatalf("exit=%d compactor calls=%d stdout=%q stderr=%q zellij calls=%q; want stderr %q", got, compactorCalls, stdout.String(), stderr.String(), script.calls, want)
	}
}

func TestCompactOnZellijPassesWhenTheSessionMatches(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42", zellij.EnvSession: "B"})
	useZellijScript(t, "B", 42)
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = true\n")
	var gotPane string
	previous := compactorFor
	t.Cleanup(func() { compactorFor = previous })
	compactorFor = func(_ config.Config, _ multiplexer.Client, _ *store.Store, homePaneID, _ string, _ map[string]string) (compactResetter, error) {
		gotPane = homePaneID
		return &compactCapturingResetter{outcome: compact.Outcome{Reason: "asked for by hand", Sent: true}}, nil
	}
	compactUseEmitBuffers(t)
	var stderr bytes.Buffer
	if got := runCompactSubcommand(nil, "B", options{repo: repo}, &bytes.Buffer{}, &stderr); got != exitOK || gotPane != "terminal_42" {
		t.Fatalf("exit=%d pane=%q stderr=%q; want exitOK with terminal_42", got, gotPane, stderr.String())
	}
}

func compactCountingCompactor(t *testing.T, gotPane *string, calls *int) {
	t.Helper()
	previous := compactorFor
	t.Cleanup(func() { compactorFor = previous })
	compactorFor = func(_ config.Config, _ multiplexer.Client, _ *store.Store, homePaneID, _ string, _ map[string]string) (compactResetter, error) {
		*calls++
		*gotPane = homePaneID
		return &compactCapturingResetter{outcome: compact.Outcome{Reason: "asked for by hand", Sent: true}}, nil
	}
}

// The session named by [zellij] session in the repo config is the bound
// session too: a foreign ambient ZELLIJ_SESSION_NAME is refused against it.
func TestCompactOnZellijRefusesAForeignSessionNamedByConfig(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42", zellij.EnvSession: "A"})
	script := useZellijScript(t, "B", 42)
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = true\n[zellij]\nsession = \"B\"\n")
	var gotPane string
	var calls int
	compactCountingCompactor(t, &gotPane, &calls)
	var stdout, stderr bytes.Buffer
	got := runCompactSubcommand(nil, "", options{repo: repo}, &stdout, &stderr)
	want := config.Program + ": " + foreignZellijSessionRefusalText + "\n"
	if got != exitError || calls != 0 || stdout.Len() != 0 || stderr.String() != want || len(script.calls) != 0 {
		t.Fatalf("exit=%d compactor calls=%d stdout=%q stderr=%q zellij calls=%q; want stderr %q", got, calls, stdout.String(), stderr.String(), script.calls, want)
	}
}

func TestCompactOnZellijPassesWhenTheAmbientSessionIsUnset(t *testing.T) {
	isolateEnvironment(t)
	conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "0", zellij.EnvPaneID: "42"})
	useZellijScript(t, "B", 42)
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = true\n")
	var gotPane string
	var calls int
	compactCountingCompactor(t, &gotPane, &calls)
	compactUseEmitBuffers(t)
	var stderr bytes.Buffer
	if got := runCompactSubcommand(nil, "B", options{repo: repo}, &bytes.Buffer{}, &stderr); got != exitOK || gotPane != "terminal_42" || calls != 1 {
		t.Fatalf("exit=%d pane=%q calls=%d stderr=%q; want exitOK with terminal_42", got, gotPane, calls, stderr.String())
	}
}

func TestCompactOnHerdrIgnoresAForeignAmbientZellijSession(t *testing.T) {
	isolateEnvironment(t)
	useHerdrScript(t, "Infra")
	t.Setenv("HERDR_ENV", "1")
	t.Setenv("HERDR_PANE_ID", "w1:p1")
	t.Setenv(zellij.EnvSession, "A")
	repo := writeTempRepoLocal(t, "", "[compact]\nenabled = true\n")
	var gotPane string
	var calls int
	compactCountingCompactor(t, &gotPane, &calls)
	compactUseEmitBuffers(t)
	var stderr bytes.Buffer
	if got := runCompactSubcommand(nil, "B", options{repo: repo, multiplexer: "herdr"}, &bytes.Buffer{}, &stderr); got != exitOK || gotPane != "w1:p1" || calls != 1 {
		t.Fatalf("exit=%d pane=%q calls=%d stderr=%q; want exitOK with w1:p1", got, gotPane, calls, stderr.String())
	}
}
