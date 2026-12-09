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
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/worker"
)

type ownRunCase struct {
	name string
	run  func([]string, options, io.Writer, io.Writer) int
	argv []string
	want string // journal event type expected
}

func ownRunJournal(opts options, run string) string {
	return filepath.Join(opts.stateDir, "runs", run, "journal.jsonl")
}

func ownRunSetup(t *testing.T, env string) options {
	t.Helper()
	isolateEnvironment(t)
	stubReportClock(t)
	t.Setenv(worker.EnvRun, env)
	previous := reportBeadsFor
	t.Cleanup(func() { reportBeadsFor = previous })
	reportBeadsFor = func(config.Config) reportBlockers { return reportBlockersStub{} }
	return options{repo: t.TempDir(), stateDir: t.TempDir()}
}

func ownRunParking(run string) []ownRunCase {
	r := func(extra ...string) []string {
		if run == "" {
			return extra
		}
		return append([]string{"--run", run}, extra...)
	}
	return []ownRunCase{
		{"blocked reason", runBlockedSubcommand, r("--reason", "x"), "run.blocked"},
		{"blocked by", runBlockedSubcommand, r("--by", "tevel-b"), "run.blocked"},
		{"exhausted", runExhaustedSubcommand, r("--reason", "x"), "run.exhausted"},
		{"done blocked", runDoneSubcommand, r("--bead-status", "blocked"), "run.blocked"},
		{"done open", runDoneSubcommand, r("--bead-status", "open"), "run.exhausted"},
	}
}

func TestOwnRunRefusesForeignParking(t *testing.T) {
	const want = "shachar: --run \"tevel-other\" is not this pane's run ($TEVEL_SCHEDULER_RUN is \"tevel-own\"): a pane may report only its own run blocked or exhausted\n"
	for _, tc := range ownRunParking("tevel-other") {
		t.Run(tc.name, func(t *testing.T) {
			opts := ownRunSetup(t, "tevel-own")
			var stdout, stderr bytes.Buffer
			if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitError {
				t.Fatalf("exit=%d, want %d", got, exitError)
			}
			if stdout.Len() != 0 || stderr.String() != want {
				t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
			}
			if _, err := os.Stat(ownRunJournal(opts, "tevel-other")); !os.IsNotExist(err) {
				t.Fatalf("journal written: %v", err)
			}
		})
	}
}

func TestOwnRunAllowsOwnRun(t *testing.T) {
	for _, run := range []string{"tevel-own", ""} {
		for _, tc := range ownRunParking(run) {
			t.Run(fmt.Sprintf("%s run=%q", tc.name, run), func(t *testing.T) {
				opts := ownRunSetup(t, "tevel-own")
				var stdout, stderr bytes.Buffer
				if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitOK {
					t.Fatalf("exit=%d stderr=%q", got, stderr.String())
				}
				raw, err := os.ReadFile(ownRunJournal(opts, "tevel-own"))
				if err != nil || !strings.Contains(string(raw), tc.want) {
					t.Fatalf("journal=%q err=%v, want %s", raw, err, tc.want)
				}
			})
		}
	}
}

func TestOwnRunAllowsUnguardedPathsOnForeignRun(t *testing.T) {
	for _, tc := range []ownRunCase{
		{"blocked clear", runBlockedSubcommand, []string{"--run", "tevel-other", "--clear"}, "run.unblocked"},
		{"exhausted clear", runExhaustedSubcommand, []string{"--run", "tevel-other", "--clear"}, "run.resumed"},
		{"done closed", runDoneSubcommand, []string{"--run", "tevel-other"}, "worker.completed"},
		{"report", runReportSubcommand, []string{"--run", "tevel-other", "--phase", "p"}, "worker.phase"},
		{"pr", runPRSubcommand, []string{"--run", "tevel-other", "--number", "1"}, "worker.pr"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := ownRunSetup(t, "tevel-own")
			var stdout, stderr bytes.Buffer
			if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitOK {
				t.Fatalf("exit=%d stderr=%q", got, stderr.String())
			}
			raw, err := os.ReadFile(ownRunJournal(opts, "tevel-other"))
			if err != nil || !strings.Contains(string(raw), tc.want) {
				t.Fatalf("journal=%q err=%v, want %s", raw, err, tc.want)
			}
		})
	}
}

func TestOwnRunAllowsHumanTerminal(t *testing.T) {
	for _, tc := range ownRunParking("tevel-other") {
		t.Run(tc.name, func(t *testing.T) {
			opts := ownRunSetup(t, "")
			var stdout, stderr bytes.Buffer
			if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitOK {
				t.Fatalf("exit=%d stderr=%q", got, stderr.String())
			}
			raw, err := os.ReadFile(ownRunJournal(opts, "tevel-other"))
			if err != nil || !strings.Contains(string(raw), tc.want) {
				t.Fatalf("journal=%q err=%v, want %s", raw, err, tc.want)
			}
		})
	}
}

// ownRunSpawned appends a run.spawned event for run, carrying the per-spawn token and
// whether it was exported to the pane, and sets $TEVEL_SCHEDULER_SPAWN to pane's token.
func ownRunSpawned(t *testing.T, opts options, run, pane, token string, spawnEnv bool) {
	t.Helper()
	data := map[string]any{"pane_id": pane, "spawn": token, "spawn_env": spawnEnv}
	if _, err := journal.Append(ownRunJournal(opts, run),
		journal.Entry{Run: run, Actor: events.ActorScheduler, Event: events.RunSpawned, Data: data}, reportClock); err != nil {
		t.Fatal(err)
	}
}

func ownRunLines(t *testing.T, path string) []string {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

func ownRunLastActor(t *testing.T, path string) string {
	t.Helper()
	lines := ownRunLines(t, path)
	records, err := journal.Read(path)
	if err != nil || len(records) != len(lines) {
		t.Fatalf("read: %v", err)
	}
	return records[len(records)-1].Actor
}

func TestOwnRunTokenRefusesUnsetEnvOnTokenRun(t *testing.T) {
	for _, env := range []string{"", "tevel-victim"} {
		for _, spawn := range []string{"", "other-token"} {
			for _, tc := range ownRunParking("tevel-victim") {
				t.Run(fmt.Sprintf("%s env=%q spawn=%q", tc.name, env, spawn), func(t *testing.T) {
					opts := ownRunSetup(t, env)
					t.Setenv(worker.EnvSpawn, spawn)
					ownRunSpawned(t, opts, "tevel-victim", "%1", "tok", true)
					path := ownRunJournal(opts, "tevel-victim")
					before := len(ownRunLines(t, path))
					var stdout, stderr bytes.Buffer
					if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitError {
						t.Fatalf("exit=%d, want %d", got, exitError)
					}
					if !strings.Contains(stderr.String(), "--human") || !strings.Contains(stderr.String(), "TEVEL_SCHEDULER_SPAWN") {
						t.Fatalf("stderr=%q", stderr.String())
					}
					if after := len(ownRunLines(t, path)); after != before {
						t.Fatalf("journal grew %d -> %d", before, after)
					}
				})
			}
		}
	}
}

func TestOwnRunTokenAcceptsMatchingToken(t *testing.T) {
	for _, env := range []string{"tevel-victim", ""} {
		for _, tc := range ownRunParking("tevel-victim") {
			t.Run(fmt.Sprintf("%s env=%q", tc.name, env), func(t *testing.T) {
				opts := ownRunSetup(t, env)
				t.Setenv(worker.EnvSpawn, "tok")
				ownRunSpawned(t, opts, "tevel-victim", "%1", "tok", true)
				var stdout, stderr bytes.Buffer
				if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitOK {
					t.Fatalf("exit=%d stderr=%q", got, stderr.String())
				}
				if a := ownRunLastActor(t, ownRunJournal(opts, "tevel-victim")); a != events.ActorWorker {
					t.Fatalf("actor=%q", a)
				}
			})
		}
	}
}

func TestOwnRunTokenLegacyRunKeepsEnvOnlyRule(t *testing.T) {
	for _, withEvent := range []bool{false, true} {
		for _, tc := range ownRunParking("tevel-victim") {
			t.Run(fmt.Sprintf("%s event=%v", tc.name, withEvent), func(t *testing.T) {
				opts := ownRunSetup(t, "")
				t.Setenv(worker.EnvSpawn, "")
				if withEvent {
					ownRunSpawned(t, opts, "tevel-victim", "%1", "tok", false)
				}
				var stdout, stderr bytes.Buffer
				if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitOK {
					t.Fatalf("exit=%d stderr=%q", got, stderr.String())
				}
			})
		}
	}
}

func TestOwnRunHumanOverride(t *testing.T) {
	for _, spawnEnv := range []bool{true, false} {
		for _, tc := range ownRunParking("tevel-victim") {
			t.Run(fmt.Sprintf("%s spawnEnv=%v", tc.name, spawnEnv), func(t *testing.T) {
				opts := ownRunSetup(t, "")
				ownRunSpawned(t, opts, "tevel-victim", "%1", "tok", spawnEnv)
				var stdout, stderr bytes.Buffer
				if got := tc.run(append(tc.argv, "--human"), opts, &stdout, &stderr); got != exitOK {
					t.Fatalf("exit=%d stderr=%q", got, stderr.String())
				}
				path := ownRunJournal(opts, "tevel-victim")
				records, err := journal.Read(path)
				if err != nil {
					t.Fatal(err)
				}
				last := records[len(records)-1]
				if last.Event != tc.want || last.Actor != events.ActorHuman {
					t.Fatalf("last=%s actor=%s", last.Event, last.Actor)
				}
			})
		}
	}
}

func TestOwnRunHumanRefusedInPane(t *testing.T) {
	for _, tc := range []ownRunCase{
		{"blocked", runBlockedSubcommand, []string{"--reason", "x"}, ""},
		{"exhausted", runExhaustedSubcommand, []string{"--reason", "x"}, ""},
		{"done closed", runDoneSubcommand, nil, ""},
		{"done open", runDoneSubcommand, []string{"--bead-status", "open"}, ""},
		{"blocked clear", runBlockedSubcommand, []string{"--clear"}, ""},
		{"exhausted clear", runExhaustedSubcommand, []string{"--clear"}, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := ownRunSetup(t, "tevel-own")
			argv := append([]string{"--run", "tevel-own", "--human"}, tc.argv...)
			var stdout, stderr bytes.Buffer
			if got := tc.run(argv, opts, &stdout, &stderr); got != exitError {
				t.Fatalf("exit=%d, want %d", got, exitError)
			}
			if !strings.Contains(stderr.String(), "--human") || !strings.Contains(stderr.String(), "TEVEL_SCHEDULER_RUN") {
				t.Fatalf("stderr=%q", stderr.String())
			}
			if _, err := os.Stat(ownRunJournal(opts, "tevel-own")); !os.IsNotExist(err) {
				t.Fatalf("journal written: %v", err)
			}
		})
	}
}

func TestOwnRunTokenSurvivesSameTokenAdoption(t *testing.T) {
	adopt := func(t *testing.T, opts options, pane string) {
		t.Helper()
		if _, err := journal.Append(ownRunJournal(opts, "tevel-victim"),
			journal.Entry{Run: "tevel-victim", Actor: events.ActorScheduler, Event: events.RunAdopted,
				Data: map[string]any{"pane_id": pane}}, reportClock); err != nil {
			t.Fatal(err)
		}
	}
	park := func(opts options) (int, string) {
		var stdout, stderr bytes.Buffer
		return runBlockedSubcommand([]string{"--run", "tevel-victim", "--reason", "x"}, opts, &stdout, &stderr), stderr.String()
	}
	t.Run("same pane", func(t *testing.T) {
		opts := ownRunSetup(t, "")
		ownRunSpawned(t, opts, "tevel-victim", "%1", "A", true)
		adopt(t, opts, "%1")
		t.Setenv(worker.EnvSpawn, "")
		if got, msg := park(opts); got != exitError {
			t.Fatalf("exit=%d %q", got, msg)
		}
		t.Setenv(worker.EnvSpawn, "A")
		if got, msg := park(opts); got != exitOK {
			t.Fatalf("exit=%d %q", got, msg)
		}
	})
	t.Run("different pane", func(t *testing.T) {
		opts := ownRunSetup(t, "")
		ownRunSpawned(t, opts, "tevel-victim", "%1", "A", true)
		adopt(t, opts, "%2")
		if got, msg := park(opts); got != exitOK {
			t.Fatalf("exit=%d %q", got, msg)
		}
	})
}

func TestOwnRunFoldErrorFailsClosed(t *testing.T) {
	previous := reportRunFor
	t.Cleanup(func() { reportRunFor = previous })
	reportRunFor = func(string, string) (model.RunState, error) { return model.RunState{}, errors.New("boom") }
	for _, tc := range ownRunParking("tevel-victim") {
		t.Run(tc.name, func(t *testing.T) {
			opts := ownRunSetup(t, "")
			var stdout, stderr bytes.Buffer
			if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitError {
				t.Fatalf("exit=%d", got)
			}
			if _, err := os.Stat(ownRunJournal(opts, "tevel-victim")); !os.IsNotExist(err) {
				t.Fatalf("journal written: %v", err)
			}
		})
	}
}

func TestOwnRunHumanClearRecordsHumanActor(t *testing.T) {
	for _, tc := range []ownRunCase{
		{"blocked clear", runBlockedSubcommand, []string{"--run", "tevel-victim", "--clear", "--human"}, "run.unblocked"},
		{"exhausted clear", runExhaustedSubcommand, []string{"--run", "tevel-victim", "--clear", "--human"}, "run.resumed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := ownRunSetup(t, "")
			var stdout, stderr bytes.Buffer
			if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitOK {
				t.Fatalf("exit=%d stderr=%q", got, stderr.String())
			}
			path := ownRunJournal(opts, "tevel-victim")
			records, err := journal.Read(path)
			if err != nil || len(records) == 0 {
				t.Fatalf("read: %v", err)
			}
			last := records[len(records)-1]
			if last.Event != tc.want || last.Actor != events.ActorHuman {
				t.Fatalf("last=%s actor=%s", last.Event, last.Actor)
			}
		})
	}
}

// done --bead-status closed --human outside a pane is accepted with no effect: the
// closed path is unguarded and worker.completed carries no actor.
func TestOwnRunDoneClosedHumanHasNoEffect(t *testing.T) {
	opts := ownRunSetup(t, "")
	var stdout, stderr bytes.Buffer
	argv := []string{"--run", "tevel-victim", "--bead-status", "closed", "--human"}
	if got := runDoneSubcommand(argv, opts, &stdout, &stderr); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, stderr.String())
	}
	path := ownRunJournal(opts, "tevel-victim")
	records, err := journal.Read(path)
	if err != nil || len(records) == 0 {
		t.Fatalf("read: %v", err)
	}
	last := records[len(records)-1]
	if last.Event != "worker.completed" || last.Actor == events.ActorHuman {
		t.Fatalf("last=%s actor=%s", last.Event, last.Actor)
	}
}

func TestOwnRunTokenRevivedRotatesToken(t *testing.T) {
	opts := ownRunSetup(t, "")
	ownRunSpawned(t, opts, "tevel-victim", "%1", "A", true)
	if _, err := journal.Append(ownRunJournal(opts, "tevel-victim"),
		journal.Entry{Run: "tevel-victim", Actor: events.ActorScheduler, Event: events.RunRevived,
			Data: map[string]any{"pane_id": "%2", "spawn": "B", "spawn_env": true}}, reportClock); err != nil {
		t.Fatal(err)
	}
	park := func() int {
		var stdout, stderr bytes.Buffer
		return runBlockedSubcommand([]string{"--run", "tevel-victim", "--reason", "x"}, opts, &stdout, &stderr)
	}
	t.Setenv(worker.EnvSpawn, "A")
	if got := park(); got != exitError {
		t.Fatalf("token A exit=%d, want refusal", got)
	}
	t.Setenv(worker.EnvSpawn, "B")
	if got := park(); got != exitOK {
		t.Fatalf("token B exit=%d", got)
	}
}
