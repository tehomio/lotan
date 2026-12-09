package main

import (
	"bytes"
	"encoding/json"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/worker"
)

func TestBlockedAndExhaustedRefusalMessagesAreExact(t *testing.T) {
	isolateEnvironment(t)
	for _, tc := range []struct {
		name, want string
		run        func([]string, options, io.Writer, io.Writer) int
	}{
		{"blocked", "say what is blocking the run: pass --by <bead-id> and/or --reason\n", runBlockedSubcommand},
		{"exhausted", "say what ran out: pass --reason (and --at <node> if you know it)\n", runExhaustedSubcommand},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := tc.run(nil, options{repo: t.TempDir(), stateDir: t.TempDir()}, &stdout, &stderr); got != exitUsage || stdout.Len() != 0 || stderr.String() != tc.want {
				t.Fatalf("exit=%d stdout=%q stderr=%q, want stderr=%q", got, stdout.String(), stderr.String(), tc.want)
			}
		})
	}
}

func TestDirectReportHandlersNeedNoMetricsOrPATH(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv("PATH", t.TempDir())
	opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
	for _, tc := range []struct {
		name string
		run  func([]string, options, io.Writer, io.Writer) int
		argv []string
	}{
		{"report", runReportSubcommand, []string{"--run", "tevel-a1", "--phase", "build"}},
		{"pr", runPRSubcommand, []string{"--run", "tevel-a1", "--number", "1"}},
		{"done", runDoneSubcommand, []string{"--run", "tevel-a1"}},
		{"blocked", runBlockedSubcommand, []string{"--run", "tevel-a1", "--reason", "waiting"}},
		{"exhausted", runExhaustedSubcommand, []string{"--run", "tevel-a1", "--reason", "rounds"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitOK || stderr.Len() != 0 {
				t.Fatalf("exit=%d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
			}
		})
	}
	err := filepath.WalkDir(opts.stateDir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.Name() == "metrics.jsonl" {
			t.Errorf("direct handlers wrote a metrics sink at %q", path)
		}
		return nil
	})
	if err != nil {
		t.Fatalf("walk state dir: %v", err)
	}
}

func TestReportHandlersUseWorkerRunFallback(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv(worker.EnvRun, "tevel-env")
	for _, tc := range []struct {
		name string
		run  func([]string, options, io.Writer, io.Writer) int
		argv []string
	}{
		{"report", runReportSubcommand, []string{"--phase", "ok"}},
		{"pr", runPRSubcommand, []string{"--number", "7"}},
		{"done", runDoneSubcommand, nil},
		{"blocked", runBlockedSubcommand, []string{"--reason", "waiting"}},
		{"exhausted", runExhaustedSubcommand, []string{"--reason", "rounds"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
			if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitOK || stderr.Len() != 0 {
				t.Fatalf("exit=%d stderr=%q", got, stderr.String())
			}
			if _, err := os.Stat(filepath.Join(opts.stateDir, "runs", "tevel-env", "journal.jsonl")); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestReportValidationPrecedesJournalAndRunFallback(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv(worker.EnvRun, "tevel-env")
	for _, tc := range []struct {
		name string
		run  func([]string, options, io.Writer, io.Writer) int
		argv []string
	}{
		{"report phase", runReportSubcommand, []string{}},
		{"pr number", runPRSubcommand, []string{}},
		{"blocked details", runBlockedSubcommand, []string{}},
		{"exhausted reason", runExhaustedSubcommand, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &recordingReportStore{path: filepath.Join(t.TempDir(), "journal.jsonl")}
			previous := reportStoreFor
			reportStoreFor = func(config.Config) reportStore { return stub }
			t.Cleanup(func() { reportStoreFor = previous })
			var stdout, stderr bytes.Buffer
			if got := tc.run(tc.argv, options{repo: t.TempDir(), stateDir: t.TempDir()}, &stdout, &stderr); got != exitUsage || stub.calls != 0 {
				t.Fatalf("exit=%d journal calls=%d stderr=%q", got, stub.calls, stderr.String())
			}
		})
	}
	var stdout, stderr bytes.Buffer
	if got := runReportSubcommand([]string{"--phase", "ok"}, options{repo: t.TempDir(), stateDir: t.TempDir()}, &stdout, &stderr); got != exitOK {
		t.Fatalf("environment fallback exit=%d stderr=%q", got, stderr.String())
	}
}

func stubReportClock(t *testing.T) {
	t.Helper()
	previous := reportClock
	reportClock = func() time.Time { return time.Date(2025, time.January, 2, 3, 4, 5, 123456789, time.UTC) }
	t.Cleanup(func() { reportClock = previous })
}

// TestReportFamilyPflagGrid pins the pflag argv behaviour of the five
// reporting commands over an otherwise-valid argv V.
//
// An undeclared option is named before any missing-required diagnostic, and a
// value option swallows an option-looking token, so `report --phase ok --run
// --` journals to a run named "--" and exits 0.
func TestReportFamilyPflagGrid(t *testing.T) {
	isolateEnvironment(t)
	type cmd struct {
		name string
		run  func([]string, options, io.Writer, io.Writer) int
		v    []string
	}
	cmds := []cmd{
		{"report", runReportSubcommand, []string{"--run", "tevel-a1", "--phase", "ok"}},
		{"pr", runPRSubcommand, []string{"--run", "tevel-a1", "--number", "1"}},
		{"done", runDoneSubcommand, []string{"--run", "tevel-a1"}},
		{"blocked", runBlockedSubcommand, []string{"--run", "tevel-a1", "--reason", "r"}},
		{"exhausted", runExhaustedSubcommand, []string{"--run", "tevel-a1", "--reason", "r"}},
	}
	cat := func(parts ...[]string) []string {
		var out []string
		for _, p := range parts {
			out = append(out, p...)
		}
		return out
	}
	for _, c := range cmds {
		for _, row := range []reportFamilyRow{
			{"trailing marker", cat(c.v, []string{"--"}), exitUsage, "unrecognized arguments: --\n"},
			{"marker and extra", cat(c.v, []string{"--", "extra"}), exitUsage, "unrecognized arguments: -- extra"},
			{"leading positional", cat([]string{"extra"}, c.v), exitUsage, "unrecognized arguments: extra"},
			{"undeclared option", cat(c.v, []string{"--nope"}), exitUsage, "unrecognized arguments: --nope"},
			// (tevel-1zon4): an undeclared option after a positional is named
			// alone, not deferred into the extras ("extra -x").
			{"undeclared option after positional", cat([]string{"extra", "-x"}, c.v), exitUsage, "unrecognized arguments: -x\n"},
			{"help last", cat(c.v, []string{"-h"}), exitOK, ""},
			{"help first", cat([]string{"-h"}, c.v), exitOK, ""},
		} {
			t.Run(c.name+"/"+row.label, func(t *testing.T) {
				checkReportFamilyRow(t, c.name, c.run, row)
			})
		}
	}
}

// reportFamilyRow is one argv case: the expected exit code and err, a
// substring of stderr (exitUsage) or "" for help.
type reportFamilyRow struct {
	label string
	argv  []string
	code  int
	err   string
}

// checkReportFamilyRow runs one argv against one reporting command and asserts
// its exit code, that nothing was journalled, and the streams. wantErr is a
// substring of stderr for exitUsage rows and "" for help rows.
func checkReportFamilyRow(t *testing.T, name string, run func([]string, options, io.Writer, io.Writer) int, row reportFamilyRow) {
	t.Helper()
	argv, wantCode, wantErr := row.argv, row.code, row.err
	stub := &recordingReportStore{path: filepath.Join(t.TempDir(), "journal.jsonl")}
	previous := reportStoreFor
	reportStoreFor = func(config.Config) reportStore { return stub }
	t.Cleanup(func() { reportStoreFor = previous })
	var stdout, stderr bytes.Buffer
	got := run(argv, options{repo: t.TempDir(), stateDir: t.TempDir()}, &stdout, &stderr)
	if got != wantCode || stub.calls != 0 {
		t.Fatalf("exit=%d journal calls=%d stdout=%q stderr=%q", got, stub.calls, stdout.String(), stderr.String())
	}
	if wantCode == exitOK {
		if stdout.String() != reportFamilyWantUsage[name] || stderr.Len() != 0 {
			t.Fatalf("help streams stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		return
	}
	if stdout.Len() != 0 || !strings.Contains(stderr.String(), wantErr) || !strings.Contains(stderr.String(), "usage: ") {
		t.Fatalf("stdout=%q stderr=%q, want %q plus usage", stdout.String(), stderr.String(), wantErr)
	}
}

// TestReportRequiredCheckPrecedesResidueAndComplaint pins the order:
// a missing required flag beats residue, and residue beats the hand-written
// "say what..." complaints.
func TestReportRequiredCheckPrecedesResidueAndComplaint(t *testing.T) {
	isolateEnvironment(t)
	for _, row := range []struct {
		name string
		run  func([]string, options, io.Writer, io.Writer) int
		argv []string
		want string
	}{
		{"report extra", runReportSubcommand, []string{"extra"}, "--phase is required"},
		{"report marker", runReportSubcommand, []string{"--"}, "--phase is required"},
		{"pr extra", runPRSubcommand, []string{"extra"}, "--number is required"},
		{"pr marker", runPRSubcommand, []string{"--"}, "--number is required"},
		{"blocked marker", runBlockedSubcommand, []string{"--"}, "unrecognized arguments: --"},
		{"exhausted marker", runExhaustedSubcommand, []string{"--"}, "unrecognized arguments: --"},
	} {
		t.Run(row.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			got := row.run(row.argv, options{repo: t.TempDir(), stateDir: t.TempDir()}, &stdout, &stderr)
			if got != exitUsage || stdout.Len() != 0 || !strings.Contains(stderr.String(), row.want) {
				t.Fatalf("exit=%d stdout=%q stderr=%q, want %q", got, stdout.String(), stderr.String(), row.want)
			}
			if strings.Contains(row.want, "required") && strings.Contains(stderr.String(), "unrecognized") {
				t.Fatalf("residue beat required check: %q", stderr.String())
			}
			if strings.Contains(stderr.String(), "say what") {
				t.Fatalf("complaint beat residue: %q", stderr.String())
			}
		})
	}
}

func TestPRExplicitZeroNumberIsAccepted(t *testing.T) {
	isolateEnvironment(t)
	state := t.TempDir()
	var stdout, stderr bytes.Buffer
	if got := runPRSubcommand([]string{"--run", "tevel-a1", "--number", "0"}, options{repo: t.TempDir(), stateDir: state}, &stdout, &stderr); got != exitOK {
		t.Fatalf("exit=%d stderr=%q", got, stderr.String())
	}
	records, err := journal.Read(filepath.Join(state, "runs", "tevel-a1", "journal.jsonl"))
	if err != nil || len(records) != 1 {
		t.Fatalf("records=%#v err=%v", records, err)
	}
	raw, _ := json.Marshal(records[0])
	if !strings.Contains(string(raw), `"number":0`) {
		t.Fatalf("journal record lacks number:0: %s", raw)
	}
}

// reportFamilyWantUsage holds the literal help bytes per command, so the help
// rows compare against bytes rather than against the code under test.
var reportFamilyWantUsage = map[string]string{
	"report":    "usage: shachar report [-h] [--run RUN] --phase PHASE [--detail DETAIL]\n\noptions:\n  -h, --help       show this help message and exit\n  --run RUN\n  --phase PHASE\n  --detail DETAIL\n",
	"pr":        "usage: shachar pr [-h] [--run RUN] --number NUMBER [--url URL]\n\noptions:\n  -h, --help       show this help message and exit\n  --run RUN\n  --number NUMBER\n  --url URL\n",
	"done":      "usage: shachar done [-h] [--run RUN] [--bead-status BEAD_STATUS]\n                 [--number NUMBER] [--human]\n\noptions:\n  -h, --help            show this help message and exit\n  --run RUN\n  --bead-status BEAD_STATUS\n  --number NUMBER       the merged pull request number\n  --human               a person at their own terminal, not a pane\n",
	"blocked":   "usage: shachar blocked [-h] [--run RUN] [--by BY] [--reason REASON]\n                    [--clear] [--human]\n\noptions:\n  -h, --help       show this help message and exit\n  --run RUN\n  --by BY          repeatable: a bead id holding this run up\n  --reason REASON  one line on what the block is\n  --clear          the block is gone — drop the marker and revive again\n  --human          a person at their own terminal, not a pane\n",
	"exhausted": "usage: shachar exhausted [-h] [--run RUN] [--reason REASON] [--at AT]\n                      [--clear] [--human]\n\noptions:\n  -h, --help       show this help message and exit\n  --run RUN\n  --reason REASON  one line on what ran out, and where\n  --at AT          the node, phase, or bound that ran out, if you know it\n  --clear          it was dealt with — drop the marker and let the run be\n                   revived again\n  --human          a person at their own terminal, not a pane\n",
}
