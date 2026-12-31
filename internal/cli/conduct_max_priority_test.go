package cli

import (
	"bytes"
	"encoding/json"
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

type attachMaxPriorityRecorder struct {
	calls int
	reg   *fleets.Registration
}

// attachMaxPriorityStub swaps the conductor seams for recorders and returns
// the recorder; the originals are restored on cleanup.
func attachMaxPriorityStub(t *testing.T) *attachMaxPriorityRecorder {
	t.Helper()
	oldRun, oldWatch, oldSeams := conductorRun, watchFor, seamsFor
	t.Cleanup(func() { conductorRun, watchFor, seamsFor = oldRun, oldWatch, oldSeams })
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return nil, nil }
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		return conductor.Seams{}
	}
	rec := &attachMaxPriorityRecorder{}
	conductorRun = func(_ config.Config, _ *store.Store, _ conductor.Seams, _ float64, _ int, _ bool, _ bool, reg *fleets.Registration) (int, error) {
		rec.calls++
		rec.reg = reg
		return 0, nil
	}
	return rec
}

func attachMaxPriorityInside(t *testing.T) {
	t.Helper()
	conductSetZellijEnv(t, map[string]string{zellij.EnvInside: "1", zellij.EnvPaneID: "42"})
	useZellijScript(t, "attach-session", 42)
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#attach accepts --max-priority
func TestConductAttachAcceptsAMaxPriorityAndStoresItOnTheRegistration(t *testing.T) {
	for _, level := range []string{"0", "4"} {
		t.Run(level, func(t *testing.T) {
			rec := attachMaxPriorityStub(t)
			attachMaxPriorityInside(t)
			var stderr bytes.Buffer
			got := runAttachSubcommand([]string{"--max-priority", level, "--no-reload"},
				options{repo: t.TempDir(), stateDir: t.TempDir()}, "attach-session", io.Discard, &stderr)
			if got != exitOK || stderr.Len() != 0 || rec.calls != 1 {
				t.Fatalf("exit=%d calls=%d stderr=%q", got, rec.calls, stderr.String())
			}
			reg := rec.reg
			if reg == nil || reg.Domain != singleFleetRegistryName || reg.Source != fleets.SourceAttach ||
				reg.HomePaneID == nil || *reg.HomePaneID != "terminal_42" {
				t.Fatalf("registration = %+v", reg)
			}
			if reg.MaxPriority == nil || *reg.MaxPriority != int(level[0]-'0') {
				t.Fatalf("MaxPriority = %v, want %s", reg.MaxPriority, level)
			}
		})
	}
}

func TestConductAttachWithoutMaxPriorityPassesANilLevel(t *testing.T) {
	rec := attachMaxPriorityStub(t)
	attachMaxPriorityInside(t)
	got := runAttachSubcommand([]string{"--no-reload"},
		options{repo: t.TempDir(), stateDir: t.TempDir()}, "attach-session", io.Discard, io.Discard)
	if got != exitOK || rec.calls != 1 || rec.reg == nil {
		t.Fatalf("exit=%d calls=%d", got, rec.calls)
	}
	if rec.reg.Source != fleets.SourceAttach || rec.reg.MaxPriority != nil {
		t.Fatalf("registration = %+v", rec.reg)
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#attach accepts --max-priority
func TestConductAttachRefusesAnOutOfRangeMaxPriorityBeforeConducting(t *testing.T) {
	for _, tc := range []struct {
		value string
		code  int
		want  string
	}{
		{"5", exitError, "--max-priority must be an integer 0-4, got 5"},
		{"-1", exitError, "--max-priority must be an integer 0-4, got -1"},
		{"x", exitUsage, `invalid argument "x" for "--max-priority" flag`},
	} {
		t.Run(tc.value, func(t *testing.T) {
			rec := attachMaxPriorityStub(t)
			attachMaxPriorityInside(t)
			state := t.TempDir()
			var stderr bytes.Buffer
			got := runAttachSubcommand([]string{"--max-priority=" + tc.value, "--no-reload"},
				options{repo: t.TempDir(), stateDir: state}, "attach-session", io.Discard, &stderr)
			if got != tc.code || !strings.Contains(stderr.String(), tc.want) || rec.calls != 0 {
				t.Fatalf("exit=%d calls=%d stderr=%q", got, rec.calls, stderr.String())
			}
			entries, err := os.ReadDir(state)
			if err != nil || len(entries) != 0 {
				t.Fatalf("state dir written: %v %v", entries, err)
			}
		})
	}
}

// The range check runs before any zellij lookup: outside zellij an
// out-of-range level is still reported as the range error, never as the
// not-inside-zellij refusal.
func TestConductAttachRefusesAnOutOfRangeMaxPriorityBeforeTheZellijChecks(t *testing.T) {
	for _, value := range []string{"5", "-1"} {
		t.Run(value, func(t *testing.T) {
			rec := attachMaxPriorityStub(t)
			conductRemoveZellijEnv(t)
			state := t.TempDir()
			var stderr bytes.Buffer
			got := runAttachSubcommand([]string{"--max-priority=" + value, "--no-reload"},
				options{repo: t.TempDir(), stateDir: state}, "attach-session", io.Discard, &stderr)
			want := "--max-priority must be an integer 0-4, got " + value
			if got != exitError || !strings.Contains(stderr.String(), want) ||
				strings.Contains(stderr.String(), "not running inside a zellij session") || rec.calls != 0 {
				t.Fatalf("exit=%d calls=%d stderr=%q", got, rec.calls, stderr.String())
			}
			entries, err := os.ReadDir(state)
			if err != nil || len(entries) != 0 {
				t.Fatalf("state dir written: %v %v", entries, err)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/cli/drains/spec.md#attach accepts --max-priority
func TestConductServeHasNoMaxPriorityFlag(t *testing.T) {
	rec := attachMaxPriorityStub(t)
	opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
	var stderr bytes.Buffer
	got := runServeSubcommand([]string{"--max-priority", "0"}, opts, "session", io.Discard, &stderr)
	if got != exitUsage || !strings.Contains(stderr.String(), "unrecognized arguments: --max-priority") || rec.calls != 0 {
		t.Fatalf("serve exit=%d calls=%d stderr=%q", got, rec.calls, stderr.String())
	}
	conductRemoveZellijEnv(t)
	stderr.Reset()
	got = runLoopSubcommand([]string{"--max-priority", "0"}, opts, "session", io.Discard, &stderr)
	if got != exitUsage || !strings.Contains(stderr.String(), "unrecognized arguments: --max-priority") || rec.calls != 0 {
		t.Fatalf("loop exit=%d calls=%d stderr=%q", got, rec.calls, stderr.String())
	}
}

// The stub's conductorRun is replaced by one that performs the registration
// the real conductor does at startup, so the flag is followed all the way to
// the registry file.
func TestConductAttachMaxPriorityRoundTripsThroughTheRegistryFile(t *testing.T) {
	_ = attachMaxPriorityStub(t)
	attachMaxPriorityInside(t)
	// Stands in for the conductor's startup registration
	// (conductor.registerSelf -> fleets.RegisterSelf).
	conductorRun = func(cfg config.Config, _ *store.Store, _ conductor.Seams, _ float64, _ int, _ bool, _ bool, reg *fleets.Registration) (int, error) {
		_, refusal, err := fleets.RegisterSelf(cfg.StateDir, *reg)
		if err != nil || refusal != "" {
			t.Errorf("RegisterSelf: refusal=%q err=%v", refusal, err)
		}
		return 0, nil
	}
	state := t.TempDir()
	opts := options{repo: t.TempDir(), stateDir: state}
	raw := func() map[string]any {
		t.Helper()
		path, err := fleets.RegistrationPath(state, singleFleetRegistryName)
		if err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]any{}
		if err := json.Unmarshal(data, &m); err != nil {
			t.Fatal(err)
		}
		return m
	}
	scanOne := func() fleets.Registration {
		t.Helper()
		regs, _ := fleets.Scan(state)
		if len(regs) != 1 {
			t.Fatalf("Scan = %+v, want one registration", regs)
		}
		return regs[0]
	}

	var stderr bytes.Buffer
	got := runAttachSubcommand([]string{"--max-priority", "2", "--no-reload"},
		opts, "attach-session", io.Discard, &stderr)
	if got != exitOK || stderr.Len() != 0 {
		t.Fatalf("run 1 exit=%d stderr=%q", got, stderr.String())
	}
	if v, ok := raw()["max_priority"]; !ok || v != float64(2) {
		t.Fatalf("registry file max_priority = %v (present=%v), want 2", v, ok)
	}
	if mp := scanOne().MaxPriority; mp == nil || *mp != 2 {
		t.Fatalf("Scan MaxPriority = %v, want 2", mp)
	}

	stderr.Reset()
	got = runAttachSubcommand([]string{"--no-reload"},
		opts, "attach-session", io.Discard, &stderr)
	if got != exitOK || stderr.Len() != 0 {
		t.Fatalf("run 2 exit=%d stderr=%q", got, stderr.String())
	}
	if v, ok := raw()["max_priority"]; ok {
		t.Fatalf("registry file still carries max_priority = %v", v)
	}
	if mp := scanOne().MaxPriority; mp != nil {
		t.Fatalf("Scan MaxPriority = %v, want nil", *mp)
	}
}

// The range check runs before sessionName, so an out-of-range level beside an
// invalid --session is reported as the range error.
func TestConductAttachRefusesAnOutOfRangeMaxPriorityBeforeTheSessionName(t *testing.T) {
	rec := attachMaxPriorityStub(t)
	attachMaxPriorityInside(t)
	state := t.TempDir()
	opts := options{repo: t.TempDir(), stateDir: state}
	const badSession = "-bad" // a leading '-' fails config.RequireSessionName

	var control bytes.Buffer
	got := runAttachSubcommand([]string{"--max-priority=2", "--no-reload"},
		opts, badSession, io.Discard, &control)
	if got != exitError || !strings.Contains(control.String(), "--session must match") {
		t.Fatalf("control exit=%d stderr=%q", got, control.String())
	}

	var stderr bytes.Buffer
	got = runAttachSubcommand([]string{"--max-priority=5", "--no-reload"},
		opts, badSession, io.Discard, &stderr)
	if got != exitError || !strings.Contains(stderr.String(), "--max-priority must be an integer 0-4, got 5") ||
		strings.Contains(stderr.String(), "--session must match") || rec.calls != 0 {
		t.Fatalf("exit=%d calls=%d stderr=%q", got, rec.calls, stderr.String())
	}
	entries, err := os.ReadDir(state)
	if err != nil || len(entries) != 0 {
		t.Fatalf("state dir written: %v %v", entries, err)
	}
}
