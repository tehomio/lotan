package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/refreshhold"
	"github.com/tehomio/lotan/internal/worker"
)

func TestRefreshHoldTransitions(t *testing.T) {
	isolateEnvironment(t)
	opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
	path := filepath.Join(opts.stateDir, "runs", "tevel-a1", "journal.jsonl")
	if _, err := journal.Append(path, journal.Entry{Run: "tevel-a1", Actor: events.ActorScheduler, Event: events.WorkerPhase}, nil); err != nil {
		t.Fatal(err)
	}
	call := func(args ...string) int {
		var out, err bytes.Buffer
		code := runRefreshHoldSubcommand(args, opts, &out, &err)
		if code != 0 {
			t.Logf("stderr: %s", err.String())
		}
		return code
	}
	t.Setenv(worker.EnvRun, "tevel-a1")
	first, second := call(), call()
	if first != 0 || second != 0 {
		t.Fatal("set failed")
	}
	t.Setenv(worker.EnvRun, "")
	if call("--clear", "--run", "tevel-a1", "--reason", " reviewed ") != 0 {
		t.Fatal("clear failed")
	}
	if call("--clear", "--run", "tevel-a1", "--reason", "again") != 0 {
		t.Fatal("repeated clear failed")
	}
	t.Setenv(worker.EnvRun, "tevel-a1")
	if call() != 0 {
		t.Fatal("rehold failed")
	}
	records, err := journal.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 4 || records[1].Event != events.RunRefreshHeld || records[1].Actor != events.ActorWorker || records[2].Actor != events.ActorHuman || records[2].Event != events.RunRefreshHoldReleased || records[2].Data["reason"] != "reviewed" || records[3].Event != events.RunRefreshHeld {
		t.Fatalf("records: %#v", records)
	}
}

func TestRefreshHoldRefusals(t *testing.T) {
	isolateEnvironment(t)
	opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
	path := filepath.Join(opts.stateDir, "runs", "tevel-a1", "journal.jsonl")
	if _, err := journal.Append(path, journal.Entry{Run: "tevel-a1", Actor: events.ActorScheduler, Event: events.WorkerPhase}, nil); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		pane string
		args []string
		ok   bool
	}{
		{"", nil, true}, {"", []string{"--run", "tevel-a1"}, false},
		{"tevel-a1", []string{"--run", "other"}, false}, {"../bad", nil, false}, {"_scheduler", nil, false}, {"missing", nil, false},
		{"", []string{"--clear", "--run", "_scheduler", "--reason", "x"}, false},
		{"", []string{"--clear", "--run", "missing", "--reason", "x"}, false},
		{"", []string{"--clear", "--reason", "x"}, false}, {"", []string{"--clear", "--run", "tevel-a1"}, false},
		{"", []string{"--clear", "--run", "tevel-a1", "--reason", " "}, false}, {"tevel-a1", []string{"--reason", "x"}, false},
		{"tevel-a1", []string{"extra"}, false},
		{"tevel-a1", []string{"--unknown"}, false},
	}
	for _, tc := range cases {
		t.Setenv(worker.EnvRun, tc.pane)
		var out, err bytes.Buffer
		got := runRefreshHoldSubcommand(tc.args, opts, &out, &err)
		if (got == 0) != tc.ok {
			t.Errorf("pane %q args %v exit %d stderr %s", tc.pane, tc.args, got, err.String())
		}
		if !tc.ok && strings.Count(err.String(), "\n") != 1 {
			t.Errorf("expected one stderr line, got %q", err.String())
		}
	}
	records, err := journal.Read(path)
	if err != nil || len(records) != 1 {
		t.Fatalf("records %v err %v", records, err)
	}
	if _, err := os.Stat(filepath.Join(opts.stateDir, "runs", "missing")); !os.IsNotExist(err) {
		t.Fatalf("missing run recreated: %v", err)
	}
}

func TestRefreshHoldInvalidClearUsagePreservesJournal(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv(worker.EnvRun, "")
	opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
	path := filepath.Join(opts.stateDir, "runs", "tevel-a1", "journal.jsonl")
	if _, err := journal.Append(path, journal.Entry{Run: "tevel-a1", Actor: events.ActorWorker, Event: events.RunRefreshHeld}, nil); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"--clear", "--reason", "x"},
		{"--clear", "--run", "tevel-a1"},
		{"--clear", "--run", "tevel-a1", "--reason", "  "},
		{"--reason", "x"},
	} {
		var stdout, stderr bytes.Buffer
		if got := runRefreshHoldSubcommand(args, opts, &stdout, &stderr); got != exitUsage {
			t.Errorf("args %v: exit=%d want exitUsage=%d", args, got, exitUsage)
		}
		after, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, before) {
			t.Fatalf("args %v changed journal: %s", args, after)
		}
	}
}

func TestRefreshHoldBusyAndMissingDuringAppend(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv(worker.EnvRun, "tevel-a1")
	opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
	path := filepath.Join(opts.stateDir, "runs", "tevel-a1", "journal.jsonl")
	if _, err := journal.Append(path, journal.Entry{Run: "tevel-a1", Actor: events.ActorScheduler, Event: events.WorkerPhase}, nil); err != nil {
		t.Fatal(err)
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		t.Fatal(err)
	}
	release, err := refreshhold.Lock(cfg, "tevel-a1", 0)
	if err != nil {
		t.Fatal(err)
	}
	old := refreshHoldWait
	refreshHoldWait = time.Millisecond
	defer func() { refreshHoldWait = old }()
	var out, stderr bytes.Buffer
	if runRefreshHoldSubcommand(nil, opts, &out, &stderr) == 0 {
		t.Error("busy lock succeeded")
	}
	release()
	records, err := journal.Read(path)
	if err != nil || len(records) != 1 {
		t.Fatalf("records %v %v", records, err)
	}
	oldHook := refreshHoldBeforeAppend
	refreshHoldBeforeAppend = func() {
		if err := os.Remove(path); err != nil {
			t.Error(err)
		}
	}
	defer func() { refreshHoldBeforeAppend = oldHook }()
	if runRefreshHoldSubcommand(nil, opts, &out, &stderr) == 0 {
		t.Error("missing journal succeeded")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("journal recreated: %v", err)
	}
}

func TestRefreshHoldStatusHelpers(t *testing.T) {
	for _, held := range []bool{false, true} {
		state := model.RunState{RunID: "run", RefreshHeld: held}
		data, err := json.Marshal(runPayloadFor(state))
		if err != nil {
			t.Fatal(err)
		}
		var payload map[string]any
		if err = json.Unmarshal(data, &payload); err != nil {
			t.Fatal(err)
		}
		if payload["refresh_held"] != held {
			t.Fatalf("payload %s", data)
		}
		if strings.Contains(renderRunLine(state), "[REFRESH HOLD]") != held {
			t.Fatalf("line %s", renderRunLine(state))
		}
	}
}

func TestRefreshHoldStatus(t *testing.T) {
	isolateEnvironment(t)
	opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
	for _, run := range []string{"held-run", "released-run"} {
		path := filepath.Join(opts.stateDir, "runs", run, "journal.jsonl")
		for _, event := range []string{events.RunClaimed, events.RunRefreshHeld} {
			if _, err := journal.Append(path, journal.Entry{Run: run, Actor: events.ActorWorker, Event: event}, nil); err != nil {
				t.Fatal(err)
			}
		}
		if run == "released-run" {
			if _, err := journal.AppendIfExists(path, journal.Entry{Run: run, Actor: events.ActorHuman, Event: events.RunRefreshHoldReleased, Data: map[string]any{"reason": "reviewed"}}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	var stdout, stderr bytes.Buffer
	opts.json = true
	if code := runStatusSubcommand(nil, opts, &stdout, &stderr); code != exitOK || stderr.Len() != 0 {
		t.Fatalf("status JSON: exit=%d stderr=%q", code, stderr.String())
	}
	var payload struct {
		Runs []struct {
			Run         string `json:"run"`
			RefreshHeld *bool  `json:"refresh_held"`
		} `json:"runs"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	want := map[string]bool{"held-run": true, "released-run": false}
	for _, run := range payload.Runs {
		expected, ok := want[run.Run]
		if !ok || run.RefreshHeld == nil || *run.RefreshHeld != expected {
			t.Fatalf("unexpected run payload: %+v", run)
		}
		delete(want, run.Run)
	}
	if len(want) != 0 {
		t.Fatalf("runs missing from JSON: %v", want)
	}
	stdout.Reset()
	stderr.Reset()
	opts.json = false
	if code := runStatusSubcommand(nil, opts, &stdout, &stderr); code != exitOK || stderr.Len() != 0 {
		t.Fatalf("status text: exit=%d stderr=%q", code, stderr.String())
	}
	found := map[string]bool{}
	for _, line := range strings.Split(stdout.String(), "\n") {
		for run, held := range map[string]bool{"held-run": true, "released-run": false} {
			if strings.Contains(line, run) {
				found[run] = true
				if strings.Contains(line, "[REFRESH HOLD]") != held {
					t.Fatalf("wrong marker for %s: %q", run, line)
				}
			}
		}
	}
	if len(found) != 2 {
		t.Fatalf("runs missing from text: %q", stdout.String())
	}
}

func TestRefreshHoldFinishedRun(t *testing.T) {
	isolateEnvironment(t)
	t.Setenv(worker.EnvRun, "tevel-a1")
	opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
	path := filepath.Join(opts.stateDir, "runs", "tevel-a1", "journal.jsonl")
	if _, err := journal.Append(path, journal.Entry{Run: "tevel-a1", Actor: events.ActorScheduler, Event: events.RunReleased}, nil); err != nil {
		t.Fatal(err)
	}
	var out, stderr bytes.Buffer
	if runRefreshHoldSubcommand(nil, opts, &out, &stderr) == 0 {
		t.Fatal("finished set succeeded")
	}
	if runRefreshHoldSubcommand([]string{"--clear", "--run", "tevel-a1", "--reason", "x"}, opts, &out, &stderr) == 0 {
		t.Fatal("finished clear succeeded")
	}
	records, err := journal.Read(path)
	if err != nil || len(records) != 1 {
		t.Fatalf("records %v %v", records, err)
	}
}

func TestRefreshHoldOrderedConcurrentMutations(t *testing.T) {
	for _, firstClear := range []bool{false, true} {
		t.Run(fmt.Sprint(firstClear), func(t *testing.T) {
			isolateEnvironment(t)
			t.Setenv(worker.EnvRun, "tevel-a1")
			opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
			path := filepath.Join(opts.stateDir, "runs", "tevel-a1", "journal.jsonl")
			if _, err := journal.Append(path, journal.Entry{Run: "tevel-a1", Actor: events.ActorScheduler, Event: events.WorkerPhase}, nil); err != nil {
				t.Fatal(err)
			}
			if firstClear {
				if _, err := journal.AppendIfExists(path, journal.Entry{Run: "tevel-a1", Actor: events.ActorWorker, Event: events.RunRefreshHeld}, nil); err != nil {
					t.Fatal(err)
				}
			}
			inside := make(chan struct{})
			proceed := make(chan struct{})
			waiting := make(chan error, 1)
			var once sync.Once
			oldHook, oldLock := refreshHoldBeforeAppend, refreshHoldLock
			refreshHoldBeforeAppend = func() { once.Do(func() { close(inside); <-proceed }) }
			var calls atomic.Int32
			refreshHoldLock = func(cfg config.Config, id string, wait time.Duration) (func(), error) {
				if calls.Add(1) == 2 {
					// A real nonblocking acquisition must encounter the first command's lock.
					probeRelease, err := refreshhold.Lock(cfg, id, 0)
					if err == nil {
						probeRelease()
					}
					waiting <- err
				}
				return refreshhold.Lock(cfg, id, wait)
			}
			defer func() { refreshHoldBeforeAppend = oldHook; refreshHoldLock = oldLock }()
			call := func(clear bool) int {
				var out, err bytes.Buffer
				args := []string{}
				if clear {
					args = []string{"--clear", "--run", "tevel-a1", "--reason", "done"}
				}
				return runRefreshHoldSubcommand(args, opts, &out, &err)
			}
			done := make(chan int, 2)
			go func() { done <- call(firstClear) }()
			<-inside
			go func() { done <- call(!firstClear) }()
			busyErr := <-waiting
			close(proceed)
			first, second := <-done, <-done
			if !errors.Is(busyErr, refreshhold.ErrBusy) {
				t.Fatalf("second lock did not encounter contention: %v", busyErr)
			}
			if first != 0 || second != 0 {
				t.Fatal("mutation failed")
			}
			records, err := journal.Read(path)
			if err != nil {
				t.Fatal(err)
			}
			state := model.Replay("tevel-a1", records)
			if state.RefreshHeld != firstClear {
				t.Fatalf("fold held=%v, records=%v", state.RefreshHeld, records)
			}
			firstEvent, secondEvent := events.RunRefreshHeld, events.RunRefreshHoldReleased
			if firstClear {
				firstEvent, secondEvent = secondEvent, firstEvent
			}
			if len(records) < 2 || records[len(records)-2].Event != firstEvent || records[len(records)-1].Event != secondEvent {
				t.Fatalf("events out of order: %v", records)
			}
		})
	}
}

func TestRefreshHoldMissingDuringNoopFold(t *testing.T) {
	isolateEnvironment(t)
	opts := options{repo: t.TempDir(), stateDir: t.TempDir()}
	path := filepath.Join(opts.stateDir, "runs", "tevel-a1", "journal.jsonl")
	if _, err := journal.Append(path, journal.Entry{Run: "tevel-a1", Actor: events.ActorScheduler, Event: events.WorkerPhase}, nil); err != nil {
		t.Fatal(err)
	}
	previous := reportRunFor
	defer func() { reportRunFor = previous }()
	reportRunFor = func(path, run string) (model.RunState, error) {
		if err := os.Remove(path); err != nil {
			return model.RunState{}, err
		}
		return model.RunState{}, nil
	}
	var out, stderr bytes.Buffer
	if runRefreshHoldSubcommand([]string{"--clear", "--run", "tevel-a1", "--reason", "x"}, opts, &out, &stderr) == 0 {
		t.Fatal("missing journal accepted")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("journal recreated: %v", err)
	}
}
