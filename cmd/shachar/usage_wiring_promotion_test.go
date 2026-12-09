package main

import (
	"bytes"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/election"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/store"
)

// TestPromotedConductorReadsSnapshotOnFirstTick runs the real `serve` →
// conductor.Run path while an in-process incumbent holds the election lock.
// The election spectator neither conducts nor reads the usage snapshot; once
// the incumbent releases, the promoted conductor reads it at once (its
// activation read), well before the 30s poll would.
func TestPromotedConductorReadsSnapshotOnFirstTick(t *testing.T) {
	reads := useCountingUsageWiring(t)
	stateDir := filepath.Join(t.TempDir(), "state")

	incumbent, err := election.New(stateDir)
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := incumbent.TryAcquire(); err != nil || !ok {
		t.Fatalf("fixture: incumbent TryAcquire = %v, %v", ok, err)
	}
	t.Cleanup(func() { _ = incumbent.Release() })

	auth := wiringAuthFile(t)
	publishSnapshot(t, usageHome(t), rotationsOf(acctBase), map[string]stateEntry{
		acctBase: {fetchedAt: time.Now(), five: win(10, time.Now().Add(time.Hour))},
	}, 15*time.Minute, time.Now())
	stubConductSeams(t, &hitWaitingFleet{t: t, ready: func() bool { return reads.count() > 0 }})
	cfgPath := writeUsageConfig(t, fmt.Sprintf("[usage]\nauth_file = %q\npoll_seconds = 30\n", auth))

	var diag lockedBuffer
	old := emitErr
	t.Cleanup(func() { emitErr = old })
	emitErr = &diag

	done := make(chan struct{})
	go func() {
		defer close(done)
		// Startup writes SchedulerStarted just before the election loop, so
		// its presence means run() finished startup and is about to follow
		// (the incumbent holds the lock); the window below covers the gap.
		schedJournal := store.New(config.Config{StateDir: stateDir}, nil).JournalPath(config.SchedulerRunID)
		startedSeen := func() bool {
			recs, err := journal.Read(schedJournal)
			if err != nil {
				return false
			}
			for _, r := range recs {
				if r.Event == events.SchedulerStarted {
					return true
				}
			}
			return false
		}
		for wait := time.Now(); !startedSeen(); time.Sleep(5 * time.Millisecond) {
			if time.Since(wait) > 5*time.Second {
				t.Errorf("no SchedulerStarted record within 5s; releasing so the test ends")
				break
			}
		}
		time.Sleep(200 * time.Millisecond) // follower phase
		if n := reads.count(); n != 0 {
			t.Errorf("election spectator read the usage snapshot %d times", n)
		}
		// A failed Release leaves the follower unpromoted and run() never
		// returns, so retry a bounded number of times; if every attempt fails
		// the test relies on go test's -timeout, after this error is logged.
		var relErr error
		for i := 0; i < 5; i++ {
			if relErr = incumbent.Release(); relErr == nil {
				break
			}
			time.Sleep(50 * time.Millisecond)
		}
		if relErr != nil {
			t.Errorf("incumbent release: %v", relErr)
			return
		}
		released := time.Now()
		for reads.count() == 0 {
			if time.Since(released) > 3*time.Second {
				t.Errorf("no usage read within 3s of the release (the poll is 30s)")
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", t.TempDir(), "--state-dir", stateDir, "--config", cfgPath,
		"--session", "probe-not-real", "serve", "--max-ticks", "1", "--no-reload"}, &stdout, &stderr)
	<-done // always wait for the observer before any Fatal on this goroutine
	if code != exitOK {
		t.Fatalf("serve exit %d stderr=%s", code, stderr.String())
	}
	if reads.count() == 0 {
		t.Fatal("the promoted conductor never read the usage snapshot")
	}

	// Startup announces SchedulerStarted once and beginConducting announces
	// again only when promoted: two records prove a real promotion.
	st := store.New(config.Config{StateDir: stateDir}, nil)
	records, err := journal.Read(st.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("read scheduler journal: %v", err)
	}
	started := 0
	for _, r := range records {
		if r.Event == events.SchedulerStarted {
			started++
		}
	}
	if started != 2 {
		t.Fatalf("SchedulerStarted records = %d, want 2 (startup + promotion)", started)
	}
}
