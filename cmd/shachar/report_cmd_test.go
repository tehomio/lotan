package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/journal"
)

type reportBlockersStub struct{ blockers []string }

func (s reportBlockersStub) Blockers(string) ([]string, error) { return s.blockers, nil }

type recordingReportStore struct {
	path  string
	calls int
}

func (s *recordingReportStore) JournalPath(string) string {
	s.calls++
	return s.path
}

func TestReportCommandsWriteExactJSONLBytesAndStreams(t *testing.T) {
	isolateEnvironment(t)
	stubReportClock(t)
	opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
	cases := []struct {
		name, stdout, line string
		run                func([]string, options, io.Writer, io.Writer) int
		argv               []string
	}{
		{"report", "", `{"actor":"worker","data":{"detail":"detail","phase":"build"},"event":"worker.phase","run":"tevel-a1","seq":1,"ts":"2025-01-02T03:04:05.123456+00:00"}` + "\n", runReportSubcommand, []string{"--run", "tevel-a1", "--phase", "build", "--detail", "detail"}},
		{"pr", "", `{"actor":"worker","data":{"number":7,"url":"https://example.test/7"},"event":"worker.pr","run":"tevel-a1","seq":2,"ts":"2025-01-02T03:04:05.123456+00:00"}` + "\n", runPRSubcommand, []string{"--run=tevel-a1", "--number=7", "--url=https://example.test/7"}},
		{"done closed", "tevel-a1: reported closed; the scheduler will cull this pane\n", `{"actor":"worker","data":{"bead_status":"closed","number":8},"event":"worker.completed","run":"tevel-a1","seq":3,"ts":"2025-01-02T03:04:05.123456+00:00"}` + "\n", runDoneSubcommand, []string{"--run", "tevel-a1", "--number", "8"}},
		{"done exhausted", "tevel-a1: recorded as exhausted, not done — the bead is open\n", `{"actor":"worker","data":{"node":"","reason":"reported via ` + "`done --bead-status open`" + ` — the bead was never closed"},"event":"run.exhausted","run":"tevel-a1","seq":4,"ts":"2025-01-02T03:04:05.123456+00:00"}` + "\n", runDoneSubcommand, []string{"--run", "tevel-a1", "--bead-status", "open"}},
		{"blocked repeatable by", "tevel-a1: reported blocked by tevel-b2, tevel-c3; the scheduler will flag it for investigation\n", `{"actor":"worker","data":{"blocked_by":["tevel-b2","tevel-c3"],"reason":"waiting"},"event":"run.blocked","run":"tevel-a1","seq":5,"ts":"2025-01-02T03:04:05.123456+00:00"}` + "\n", runBlockedSubcommand, []string{"--run", "tevel-a1", "--by", "tevel-b2", "--by=tevel-c3", "--reason", "waiting"}},
		{"blocked by default reason", "tevel-a1: reported blocked by tevel-b2; the scheduler will flag it for investigation\n", `{"actor":"worker","data":{"blocked_by":["tevel-b2"],"reason":""},"event":"run.blocked","run":"tevel-a1","seq":6,"ts":"2025-01-02T03:04:05.123456+00:00"}` + "\n", runBlockedSubcommand, []string{"--run", "tevel-a1", "--by", "tevel-b2"}},
		{"unblocked", "tevel-a1: cleared the block; the scheduler will revive this run again\n", `{"actor":"worker","data":{"reason":"landed"},"event":"run.unblocked","run":"tevel-a1","seq":7,"ts":"2025-01-02T03:04:05.123456+00:00"}` + "\n", runBlockedSubcommand, []string{"--run", "tevel-a1", "--clear", "--reason", "landed"}},
		{"pr default url", "", `{"actor":"worker","data":{"number":9,"url":""},"event":"worker.pr","run":"tevel-a1","seq":8,"ts":"2025-01-02T03:04:05.123456+00:00"}` + "\n", runPRSubcommand, []string{"--run", "tevel-a1", "--number", "9"}},
		{"exhausted default at", "tevel-a1: reported exhausted; the scheduler will flag it for a human\n", `{"actor":"worker","data":{"node":"","reason":"rounds"},"event":"run.exhausted","run":"tevel-a1","seq":9,"ts":"2025-01-02T03:04:05.123456+00:00"}` + "\n", runExhaustedSubcommand, []string{"--run", "tevel-a1", "--reason", "rounds"}},
		{"exhausted", "tevel-a1: reported exhausted at retry; the scheduler will flag it for a human\n", `{"actor":"worker","data":{"node":"retry","reason":"rounds"},"event":"run.exhausted","run":"tevel-a1","seq":10,"ts":"2025-01-02T03:04:05.123456+00:00"}` + "\n", runExhaustedSubcommand, []string{"--run", "tevel-a1", "--reason", "rounds", "--at", "retry"}},
		{"resumed", "tevel-a1: cleared the exhaustion; the scheduler will revive this run again\n", `{"actor":"human","data":{"reason":"retried"},"event":"run.resumed","run":"tevel-a1","seq":11,"ts":"2025-01-02T03:04:05.123456+00:00"}` + "\n", runExhaustedSubcommand, []string{"--run", "tevel-a1", "--clear", "--reason", "retried"}},
	}
	wantJournal := ""
	for _, tc := range cases {
		wantJournal += tc.line
		t.Run(tc.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitOK || stderr.Len() != 0 {
				t.Fatalf("exit=%d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
			}
			if stdout.String() != tc.stdout {
				t.Fatalf("stdout=%q, want %q", stdout.String(), tc.stdout)
			}
			raw, err := os.ReadFile(filepath.Join(opts.stateDir, "runs", "tevel-a1", "journal.jsonl"))
			if err != nil || string(raw) != wantJournal {
				t.Fatalf("journal bytes=%q, want %q, err=%v", raw, wantJournal, err)
			}
		})
	}
}

func TestReportCommandOmittedDefaultsWriteFrozenPayloads(t *testing.T) {
	isolateEnvironment(t)
	stubReportClock(t)
	cases := []struct {
		name, line string
		run        func([]string, options, io.Writer, io.Writer) int
		argv       []string
		payload    map[string]any
	}{
		{
			name:    "report detail",
			line:    "{\"actor\":\"worker\",\"data\":{\"detail\":\"\",\"phase\":\"build\"},\"event\":\"worker.phase\",\"run\":\"tevel-a1\",\"seq\":1,\"ts\":\"2025-01-02T03:04:05.123456+00:00\"}\n",
			run:     runReportSubcommand,
			argv:    []string{"--run", "tevel-a1", "--phase", "build"},
			payload: map[string]any{"detail": "", "phase": "build"},
		},
		{
			name:    "done number",
			line:    "{\"actor\":\"worker\",\"data\":{\"bead_status\":\"closed\",\"number\":0},\"event\":\"worker.completed\",\"run\":\"tevel-a1\",\"seq\":1,\"ts\":\"2025-01-02T03:04:05.123456+00:00\"}\n",
			run:     runDoneSubcommand,
			argv:    []string{"--run", "tevel-a1"},
			payload: map[string]any{"bead_status": "closed", "number": json.Number("0")},
		},
		{
			name:    "blocked clear reason",
			line:    "{\"actor\":\"worker\",\"data\":{\"reason\":\"\"},\"event\":\"run.unblocked\",\"run\":\"tevel-a1\",\"seq\":1,\"ts\":\"2025-01-02T03:04:05.123456+00:00\"}\n",
			run:     runBlockedSubcommand,
			argv:    []string{"--run", "tevel-a1", "--clear"},
			payload: map[string]any{"reason": ""},
		},
		{
			name:    "exhausted clear reason",
			line:    "{\"actor\":\"human\",\"data\":{\"reason\":\"\"},\"event\":\"run.resumed\",\"run\":\"tevel-a1\",\"seq\":1,\"ts\":\"2025-01-02T03:04:05.123456+00:00\"}\n",
			run:     runExhaustedSubcommand,
			argv:    []string{"--run", "tevel-a1", "--clear"},
			payload: map[string]any{"reason": ""},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
			var stdout, stderr bytes.Buffer
			if got := tc.run(tc.argv, opts, &stdout, &stderr); got != exitOK || stderr.Len() != 0 {
				t.Fatalf("exit=%d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
			}
			path := filepath.Join(opts.stateDir, "runs", "tevel-a1", "journal.jsonl")
			raw, err := os.ReadFile(path)
			if err != nil || string(raw) != tc.line {
				t.Fatalf("journal bytes=%q, want %q, err=%v", raw, tc.line, err)
			}
			records, err := journal.Read(path)
			if err != nil || len(records) != 1 || !reflect.DeepEqual(records[0].Data, tc.payload) {
				t.Fatalf("journal payload=%#v, want %#v, err=%v", records, tc.payload, err)
			}
		})
	}
}

func TestDoneBlockedWritesBlockerEvent(t *testing.T) {
	isolateEnvironment(t)
	stubReportClock(t)
	previous := reportBeadsFor
	reportBeadsFor = func(config.Config) reportBlockers { return reportBlockersStub{blockers: []string{"tevel-b2"}} }
	t.Cleanup(func() { reportBeadsFor = previous })
	opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
	var stdout, stderr bytes.Buffer
	if got := runDoneSubcommand([]string{"--run", "tevel-a1", "--bead-status", "blocked"}, opts, &stdout, &stderr); got != exitOK || stderr.Len() != 0 {
		t.Fatalf("exit=%d stderr=%q", got, stderr.String())
	}
	if want := "tevel-a1: recorded as blocked, not done — blocked by tevel-b2\n"; stdout.String() != want {
		t.Fatalf("stdout=%q, want %q", stdout.String(), want)
	}
	raw, err := os.ReadFile(filepath.Join(opts.stateDir, "runs", "tevel-a1", "journal.jsonl"))
	want := "{\"actor\":\"worker\",\"data\":{\"blocked_by\":[\"tevel-b2\"],\"reason\":\"reported via `done --bead-status blocked`\"},\"event\":\"run.blocked\",\"run\":\"tevel-a1\",\"seq\":1,\"ts\":\"2025-01-02T03:04:05.123456+00:00\"}\n"
	if err != nil || string(raw) != want {
		t.Fatalf("journal bytes=%q, want %q, err=%v", raw, want, err)
	}
}

func TestReportHandlersRefuseUnsafeRunIDsBeforeJournal(t *testing.T) {
	isolateEnvironment(t)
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
		for _, bad := range []string{"/tmp/escape", ".", "_scheduler"} {
			t.Run(tc.name+"/"+bad, func(t *testing.T) {
				stub := &recordingReportStore{path: filepath.Join(t.TempDir(), "journal.jsonl")}
				previous := reportStoreFor
				reportStoreFor = func(config.Config) reportStore { return stub }
				t.Cleanup(func() { reportStoreFor = previous })
				argv := append([]string{"--run", bad}, tc.argv...)
				var stdout, stderr bytes.Buffer
				if got := tc.run(argv, options{repo: t.TempDir(), stateDir: t.TempDir()}, &stdout, &stderr); got != exitError || stub.calls != 0 {
					t.Fatalf("exit=%d journal calls=%d stderr=%q", got, stub.calls, stderr.String())
				}
			})
		}
	}
}

// TestReportHandlersRefuseBareEndOfOptionsMarker pins the reporting family's
// answer to a TRAILING BARE "--" — refuse, journal nothing — and pins the
// shape that must NOT be refused alongside it, because those are the two the
// residue rule has to tell apart.
//
// THIS TEST ASSERTED THE OPPOSITE, AND THAT IS WHY IT IS SPELLED OUT. Named
// "...AcceptBareEndOfOptionsMarker", it required exit 0 AND a journal write
// for five commands, so the suite held the wrong behaviour in place rather
// than catching it. The rows:
//
//	report --run r1 --phase x --      -> 2, "unrecognized arguments: --"
//	pr --run r1 --number 1 --         -> 2, "unrecognized arguments: --"
//	done --run r1 --                  -> 2, "unrecognized arguments: --"
//	blocked --run r1 --reason w --    -> 2, "unrecognized arguments: --"
//	exhausted --run r1 --reason w --  -> 2, "unrecognized arguments: --"
//
// The "consumed as a value" rows are the counterweight. pflag hands "--" to
// a string option as its value, so residue() must not report a
// marker the parser already spent — these rows fail if it does. They record
// that this binary accepts an option-looking token as a value, as recorded
// beside usage in argv.go.
func TestReportHandlersRefuseBareEndOfOptionsMarker(t *testing.T) {
	isolateEnvironment(t)
	for _, tc := range []struct {
		name     string
		run      func([]string, options, io.Writer, io.Writer) int
		argv     []string
		refuse   bool
		journals int
	}{
		{"report", runReportSubcommand, []string{"--run", "tevel-a1", "--phase", "ok", "--"}, true, 0},
		{"pr", runPRSubcommand, []string{"--run", "tevel-a1", "--number", "1", "--"}, true, 0},
		{"done", runDoneSubcommand, []string{"--run", "tevel-a1", "--"}, true, 0},
		{"blocked", runBlockedSubcommand, []string{"--run", "tevel-a1", "--reason", "waiting", "--"}, true, 0},
		{"exhausted", runExhaustedSubcommand, []string{"--run", "tevel-a1", "--reason", "rounds", "--"}, true, 0},
		{"report marker consumed as a value", runReportSubcommand, []string{"--phase", "ok", "--run", "--"}, false, 1},
		{"blocked marker consumed as a value", runBlockedSubcommand, []string{"--run", "tevel-a1", "--reason", "--"}, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stub := &recordingReportStore{path: filepath.Join(t.TempDir(), "journal.jsonl")}
			previous := reportStoreFor
			reportStoreFor = func(config.Config) reportStore { return stub }
			t.Cleanup(func() { reportStoreFor = previous })
			var stdout, stderr bytes.Buffer
			got := tc.run(tc.argv, options{repo: t.TempDir(), stateDir: t.TempDir()}, &stdout, &stderr)
			if !tc.refuse {
				if got != exitOK || stub.calls != tc.journals || stderr.Len() != 0 {
					t.Fatalf("exit=%d journal calls=%d stdout=%q stderr=%q", got, stub.calls, stdout.String(), stderr.String())
				}
				return
			}
			if got != exitUsage || stub.calls != tc.journals || stdout.Len() != 0 {
				t.Fatalf("exit=%d journal calls=%d stdout=%q stderr=%q", got, stub.calls, stdout.String(), stderr.String())
			}
			if !strings.Contains(stderr.String(), "unrecognized arguments: --") {
				t.Fatalf("refused for some other reason than the marker: %q", stderr.String())
			}
		})
	}
}
