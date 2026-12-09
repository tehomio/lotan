package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A required option is checked for PRESENCE: an option given an empty
// value (`--phase ""`) satisfies it, and only an option never given is refused.
// These rows pin that rule for every required option (report --phase,
// pr --number, ask --question, answer --answer, adopt --pane):
//
//	report --phase '' --run r1     -> exit 0, worker.phase {"phase":"","detail":""}
//	report --run r1                -> exit 2, the following arguments are required: --phase
//	pr --number '' --run r1        -> exit 2, a value error, not the required refusal
//	ask --question '' --run r1 ... -> exit 0
//	answer --answer '' --run r1    -> exit 0
//	adopt --pane ''                -> exit 2, past the required check (the multiplexer lookup fails)
//	adopt                          -> exit 2, the following arguments are required: --pane
//
// pr's --number is int-typed, so its empty value is a conversion error either
// way, and ask/answer already test presence; their rows keep that from drifting.

func TestRequiredReportPhaseEmptyIsPresent(t *testing.T) {
	isolateEnvironment(t)
	stubReportClock(t)
	opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
	var stdout, stderr bytes.Buffer
	if got := runReportSubcommand([]string{"--phase", "", "--run", "tevel-a1"}, opts, &stdout, &stderr); got != exitOK || stderr.Len() != 0 {
		t.Fatalf("report --phase '' exit=%d stderr=%q, want exit 0", got, stderr.String())
	}
	raw, err := os.ReadFile(filepath.Join(opts.stateDir, "runs", "tevel-a1", "journal.jsonl"))
	want := `{"actor":"worker","data":{"detail":"","phase":""},"event":"worker.phase","run":"tevel-a1","seq":1,"ts":"2025-01-02T03:04:05.123456+00:00"}` + "\n"
	if err != nil || string(raw) != want {
		t.Fatalf("journal=%q err=%v, want %q", raw, err, want)
	}
	for _, argv := range [][]string{{"--phase=", "--run", "tevel-a1"}, {"--run", "tevel-a1", "--phase", ""}} {
		stdout.Reset()
		stderr.Reset()
		if got := runReportSubcommand(argv, opts, &stdout, &stderr); got != exitOK || stderr.Len() != 0 {
			t.Errorf("report %q exit=%d stderr=%q, want exit 0", argv, got, stderr.String())
		}
	}
}

func TestRequiredFlagsRefuseAbsenceAcceptEmptiness(t *testing.T) {
	isolateEnvironment(t)
	for _, row := range []struct {
		name    string
		run     func([]string, options, io.Writer, io.Writer) int
		absent  []string
		missing string
		empty   []string
	}{
		{"report", runReportSubcommand, []string{"--run", "tevel-a1"}, "--phase is required", []string{"--run", "tevel-a1", "--phase", ""}},
		{"pr", runPRSubcommand, []string{"--run", "tevel-a1"}, "--number is required", nil},
		{"ask", func(argv []string, opts options, stdout, stderr io.Writer) int {
			return runAskSubcommand(argv, opts, stdout, stderr)
		}, []string{"--run", "tevel-a1", "--no-wait"}, "the required flag --question was not provided", []string{"--run", "tevel-a1", "--no-wait", "--question", ""}},
		{"answer", func(argv []string, opts options, stdout, stderr io.Writer) int {
			return runAnswerSubcommand(argv, opts, stdout, stderr)
		}, []string{"--run", "tevel-a1"}, "the required flag --answer was not provided", []string{"--run", "tevel-a1", "--answer", ""}},
	} {
		t.Run(row.name, func(t *testing.T) {
			opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
			var stdout, stderr bytes.Buffer
			if got := row.run(row.absent, opts, &stdout, &stderr); got != exitUsage || !strings.Contains(stderr.String(), row.missing) {
				t.Fatalf("absent: exit=%d stderr=%q, want exit 2 and %q", got, stderr.String(), row.missing)
			}
			if row.empty == nil {
				return
			}
			stdout.Reset()
			stderr.Reset()
			row.run(row.empty, opts, &stdout, &stderr)
			if strings.Contains(stderr.String(), row.missing) {
				t.Fatalf("empty value refused as absent: stderr=%q", stderr.String())
			}
		})
	}
}

func TestRequiredPRNumberEmptyIsAnIntError(t *testing.T) {
	isolateEnvironment(t)
	var stdout, stderr bytes.Buffer
	got := runPRSubcommand([]string{"--number", "", "--run", "tevel-a1"}, options{repo: t.TempDir(), stateDir: t.TempDir()}, &stdout, &stderr)
	if got != exitUsage || strings.Contains(stderr.String(), "--number is required") {
		t.Fatalf("pr --number '' exit=%d stderr=%q, want a value error, not the required refusal", got, stderr.String())
	}
}

func TestRequiredAdoptPaneEmptyIsPresent(t *testing.T) {
	isolateEnvironment(t)
	const missing = "the following arguments are required: --pane"
	for _, argv := range [][]string{{"--pane", ""}, {"--pane="}} {
		var stdout, stderr bytes.Buffer
		runAdoptSubcommand(argv, options{repo: t.TempDir(), stateDir: t.TempDir()}, &stdout, &stderr)
		if strings.Contains(stderr.String(), missing) {
			t.Errorf("adopt %q refused as absent: stderr=%q", argv, stderr.String())
		}
	}
	// An empty pane is still present, so the residue refusal runs after it.
	var stdout, stderr bytes.Buffer
	if got := runAdoptSubcommand([]string{"--pane", "", "extra"}, options{}, &stdout, &stderr); got == exitOK || !strings.Contains(stderr.String(), "adopt accepts no positional arguments") {
		t.Errorf("adopt --pane '' extra = %d stderr=%q, want the residue refusal", got, stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if got := runAdoptSubcommand(nil, options{}, &stdout, &stderr); got != exitError || !strings.Contains(stderr.String(), missing) {
		t.Errorf("adopt = %d stderr=%q, want %q", got, stderr.String(), missing)
	}
}
