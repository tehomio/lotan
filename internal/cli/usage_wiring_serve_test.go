package cli

import (
	"bytes"
	"fmt"
	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/throttle"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestServeThrottlesFleetWhileFileReadsHigh(t *testing.T) {
	fleet, path, stdout, stderr := runServeThrottled(t, 96, 8)
	ticks := fleet.seen()
	if len(ticks) == 0 {
		t.Fatal("fixture: no tick reached the fleet")
	}
	for i, tk := range ticks {
		if !tk.halted || tk.budget == nil || *tk.budget != 0 {
			t.Fatalf("tick %d = %+v, want halted with a zero spawn budget", i, tk)
		}
	}
	led := string(ledgerBytes(t, path))
	if n := strings.Count(led, `"event":"`+throttle.EvResumed+`"`); n != 0 {
		t.Fatalf("ledger has %d %s records while the file reads 96%%:\n%s", n, throttle.EvResumed, led)
	}
	if n := strings.Count(led, `"event":"`+throttle.EvUndetected+`"`); n != 0 {
		t.Fatalf("ledger has %d %s records:\n%s", n, throttle.EvUndetected, led)
	}
	for _, out := range []string{led, stdout, stderr} {
		if strings.Contains(out, wiringToken) {
			t.Fatal("the OAuth token leaked into an output")
		}
	}
}

func TestServeResumesFleetWhenFileReadsLow(t *testing.T) {
	fleet, path, _, _ := runServeThrottled(t, 10, 8)
	ticks := fleet.seen()
	if len(ticks) == 0 {
		t.Fatal("fixture: no tick reached the fleet")
	}
	last := ticks[len(ticks)-1]
	if last.halted || last.budget != nil {
		t.Fatalf("last tick = %+v, want unthrottled (not halted, no budget cap)", last)
	}
	if !strings.Contains(string(ledgerBytes(t, path)), throttle.EvResumed) {
		t.Fatalf("ledger lacks %s:\n%s", throttle.EvResumed, ledgerBytes(t, path))
	}
}

// The serving conductor follows the file between ticks: high halts, low resumes.
func TestServeFollowsTheFileBetweenTicks(t *testing.T) {
	reads := useCountingUsageWiring(t)
	auth := wiringAuthFile(t)
	home := usageHome(t)
	publishSnapshot(t, home, rotationsOf(acctBase), map[string]stateEntry{
		acctBase: {fetchedAt: time.Now(), five: win(97, time.Now().Add(3*time.Hour))},
	}, 15*time.Minute, time.Now())
	var mu sync.Mutex
	tick := 0
	fleet := &tickHookFleet{hook: func() {
		mu.Lock()
		defer mu.Unlock()
		tick++
		if tick == 1 {
			// Hold the first tick until the reader's first read has completed
			// (the reader is sequential, so a second read has begun only
			// after it), so the second tick's Advance sees the 97% reading
			// whatever the scheduling delay of the reader's first read.
			waitFor(t, "the reader's first completed read", func() bool { return reads.count() >= 2 })
		}
		if tick == 3 {
			publishSnapshot(t, home, rotationsOf(acctBase), map[string]stateEntry{
				acctBase: {fetchedAt: time.Now(), five: win(20, time.Now().Add(3*time.Hour))},
			}, 15*time.Minute, time.Now())
		}
	}}
	stubConductSeams(t, fleet)
	cfgPath := writeUsageConfig(t, fmt.Sprintf("[usage]\nauth_file = %q\npoll_seconds = 0.01\n", auth))
	oldSeams := seamsFor
	seamsFor = func(cfg config.Config, st *store.Store, opts options, session string, revive bool, watch reload.Poller) conductor.Seams {
		s := oldSeams(cfg, st, opts, session, revive, watch)
		s.Sleep = func(float64) { time.Sleep(60 * time.Millisecond) }
		return s
	}
	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", t.TempDir(), "--state-dir", filepath.Join(t.TempDir(), "state"), "--config", cfgPath,
		"--session", "probe-not-real", "serve", "--max-ticks", "6", "--no-reload", "--interval", "0.05"}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("loop exit %d stderr=%s", code, stderr.String())
	}
	ticks := fleet.seen()
	if len(ticks) < 5 {
		t.Fatalf("fixture: %d ticks", len(ticks))
	}
	// The reader's first read may race the first tick's Advance; the first
	// tick is held until that read completed, so the second tick sees 97%.
	if !ticks[1].halted || !ticks[2].halted {
		t.Fatalf("ticks before the rewrite = %+v, want halted while the file reads 97%%", ticks[:3])
	}
	if last := ticks[len(ticks)-1]; last.halted || last.budget != nil {
		t.Fatalf("last tick = %+v, want resumed once the file reads 20%%", last)
	}
}

// tickHookFleet is a recordingFleet that runs hook after recording each tick.
type tickHookFleet struct {
	recordingFleet
	hook func()
}

func (f *tickHookFleet) Tick(ctx *scheduler.FleetContext, budget *int) (scheduler.TickReport, error) {
	rep, err := f.recordingFleet.Tick(ctx, budget)
	f.hook()
	return rep, err
}

// A missing snapshot is every account absent: undetected at full width,
// journaled once.
func TestMissingSnapshotRunsUnthrottled(t *testing.T) {
	cfg := wiringConfig(t, 0)
	notes := &noteLog{}
	w := buildUsageWiring(cfg, nil, notes.add)
	asFollower(t, w, usageHome(t), newRotationBox(acctBase))
	w.read()
	dec, err := w.controller.Advance(4)
	if err != nil {
		t.Fatal(err)
	}
	if dec.Detected || dec.Level != throttle.LevelFull || dec.Cap != 4 {
		t.Fatalf("decision = %+v, want undetected, full width", dec)
	}
	// Never detected is still journaled: the ledger carries exactly one
	// usage.undetected record for the absence episode.
	data, err := os.ReadFile(cfg.UsageJournalPath())
	if err != nil {
		t.Fatalf("ledger must exist for a never-detected fleet: %v", err)
	}
	if n := strings.Count(string(data), `"event":"usage.undetected"`); n != 1 {
		t.Fatalf("usage.undetected records = %d, want 1; ledger:\n%s", n, data)
	}
	if n := notes.count(usageReadPrefix + "it is missing"); n != 1 {
		t.Fatalf("read-error notices = %d, want 1: %q", n, notes.all())
	}
}

func TestRegisteredTickAppliesPersistedStateWithoutPolling(t *testing.T) {
	reads := useCountingUsageWiring(t)
	repo, state := t.TempDir(), t.TempDir()
	cfg := wiringConfig(t, 900)
	publishSnapshot(t, usageHome(t), rotationsOf(acctBase), map[string]stateEntry{
		acctBase: {fetchedAt: time.Now(), five: win(99, time.Now().Add(time.Hour))},
	}, 15*time.Minute, time.Now())
	cfg.RepoRoot, cfg.StateDir = repo, state
	oldRotate, oldSeams := conductorRotateOnce, seamsFor
	t.Cleanup(func() { conductorRotateOnce, seamsFor = oldRotate, oldSeams })
	seamsFor = func(config.Config, *store.Store, options, string, bool, reload.Poller) conductor.Seams {
		return conductor.Seams{}
	}
	var got conductor.Seams
	called := false
	conductorRotateOnce = func(_ config.Config, _ *store.Store, s conductor.Seams, _, _ bool) (conductor.RotationOutcome, error) {
		got, called = s, true
		return conductor.RotationOutcome{}, nil
	}
	e := tickExecution{cfg: cfg, store: store.New(cfg, nil), stderr: &bytes.Buffer{}}
	e.runRegistered()
	if !called || got.Throttle == nil {
		t.Fatalf("registered tick: called=%v Throttle=%v, want a wired controller", called, got.Throttle)
	}
	time.Sleep(50 * time.Millisecond)
	if n := reads.count(); n != 0 {
		t.Fatalf("a one-shot tick read the usage snapshot %d times; the reader must not start", n)
	}
	// With no read (Known false) the controller applies the persisted state.
	dec, err := got.Throttle.Advance(4)
	if err != nil || dec.Level != throttle.LevelFull || dec.Cap != 4 {
		t.Fatalf("decision = %+v err=%v, want full width", dec, err)
	}
}

// A good reading then an unparseable file keeps the level (the reading is a
// stale lower bound, never undetected); usage.undetected is journaled once,
// only when a valid file has no entry for any account.
func TestLostDetectionAfterGoodSampleJournalsUndetected(t *testing.T) {
	f := newReaderFixture(t, 0, unitT0)
	path := f.cfg.UsageJournalPath()
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(85, unitT0.Add(3*time.Hour))}})
	if dec := advanceAt(t, f, unitT0); !dec.Detected || dec.Level != throttle.Level80 {
		t.Fatalf("fixture: first advance %+v, want detected at 80%%", dec)
	}
	f.writeRaw(t, "{not json")
	for i := 1; i <= 2; i++ {
		dec := advanceAt(t, f, unitT0.Add(time.Duration(i)*time.Minute))
		if !dec.Detected || dec.Level != throttle.Level80 {
			t.Fatalf("unparseable file, advance %d: %+v, want 80%% held, detected", i, dec)
		}
	}
	if n := ledgerEvents(t, path, throttle.EvUndetected); n != 0 {
		t.Fatalf("usage.undetected records = %d while a stale reading exists", n)
	}
	f.write(t, map[string]stateEntry{})
	for i := 3; i <= 4; i++ {
		dec := advanceAt(t, f, unitT0.Add(time.Duration(i)*time.Minute))
		if dec.Detected || dec.Level != throttle.Level80 {
			t.Fatalf("no entry for any account, advance %d: %+v, want undetected with 80%% held", i, dec)
		}
	}
	if n := ledgerEvents(t, path, throttle.EvUndetected); n != 1 {
		t.Fatalf("usage.undetected records = %d, want 1:\n%s", n, ledgerBytes(t, path))
	}
}

// ---- fix-round additions: guards that survived mutation ----

// hitWaitingFleet is a recordingFleet whose Tick waits (bounded) until the
// ready condition holds, failing t when it does not within 5s.
type hitWaitingFleet struct {
	recordingFleet
	t     testing.TB
	ready func() bool
}

func (f *hitWaitingFleet) Tick(ctx *scheduler.FleetContext, budget *int) (scheduler.TickReport, error) {
	deadline := time.Now().Add(5 * time.Second)
	for !f.ready() {
		if !time.Now().Before(deadline) {
			f.t.Errorf("hitWaitingFleet: ready condition not met within 5s")
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	return f.recordingFleet.Tick(ctx, budget)
}

// runConduct must stop its reader when the conductor returns.
func TestRunConductStopsReaderOnReturn(t *testing.T) {
	reads := useCountingUsageWiring(t)
	// The reader starts at beginConducting, so hold the first (only) tick
	// until the first read has landed.
	stubConductSeams(t, &hitWaitingFleet{t: t, ready: func() bool { return reads.count() > 0 }})
	cfgPath := writeUsageConfig(t, fmt.Sprintf("[usage]\nauth_file = %q\npoll_seconds = 0.01\n", wiringAuthFile(t)))
	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", t.TempDir(), "--state-dir", filepath.Join(t.TempDir(), "state"), "--config", cfgPath,
		"--session", "probe-not-real", "serve", "--max-ticks", "1", "--no-reload"}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("loop exit %d stderr=%s", code, stderr.String())
	}
	if reads.count() == 0 {
		t.Fatal("fixture: the reader never ran")
	}
	// stop() joins the reader goroutine, so no read may follow run()'s return.
	after := reads.count()
	time.Sleep(300 * time.Millisecond)
	if got := reads.count(); got != after {
		t.Fatalf("reader outlived run(): %d -> %d reads", after, got)
	}
}

// runConduct passes stderrQuietly (non-nil) as the notify callback.
func TestRunConductPassesNotifyToWiring(t *testing.T) {
	var gotNotify func(string)
	old := usageWiringFor
	usageWiringFor = func(_ config.Config, _ *conductor.AgyUsage, n func(string)) *usageWiring { gotNotify = n; return nil }
	t.Cleanup(func() { usageWiringFor = old })
	stubConductSeams(t, &recordingFleet{})
	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", t.TempDir(), "--state-dir", filepath.Join(t.TempDir(), "state"),
		"--session", "probe-not-real", "serve", "--max-ticks", "1", "--no-reload"}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("loop exit %d stderr=%s", code, stderr.String())
	}
	if gotNotify == nil {
		t.Fatal("runConduct built the wiring with a nil notify")
	}
	var buf bytes.Buffer
	oldErr := emitErr
	emitErr = &buf
	t.Cleanup(func() { emitErr = oldErr })
	gotNotify("hello-throttle")
	if !strings.Contains(buf.String(), "hello-throttle") {
		t.Fatalf("notify did not reach stderr: %q", buf.String())
	}
}

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#API billing mode builds no subscription usage machinery
func TestAPIModeLoopWritesNoUsageDirectory(t *testing.T) {
	reads := useCountingUsageWiring(t)
	stubConductSeams(t, &recordingFleet{})
	state := filepath.Join(t.TempDir(), "state")
	cfgPath := writeUsageConfig(t, fmt.Sprintf("[usage]\nmode = \"api\"\nauth_file = %q\n", wiringAuthFile(t)))
	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", t.TempDir(), "--state-dir", state, "--config", cfgPath,
		"--session", "probe-not-real", "serve", "--max-ticks", "1", "--no-reload"}, &stdout, &stderr)
	if code != exitOK {
		t.Fatalf("loop exit %d stderr=%s", code, stderr.String())
	}
	// Honesty: the loop really ran and created the state dir.
	if _, err := os.Stat(state); err != nil {
		t.Fatalf("fixture: loop left no state dir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(state, "usage")); !os.IsNotExist(err) {
		t.Fatalf("usage dir stat err = %v, want not-exist", err)
	}
	time.Sleep(50 * time.Millisecond)
	if n := reads.count(); n != 0 {
		t.Fatalf("API mode read the usage snapshot %d times", n)
	}
}

// The unregistered `tick` (runDirect) is the unthrottled diagnostic path: it
// must never build a usage wiring.
func TestUnregisteredTickNeverBuildsUsageWiring(t *testing.T) {
	isolateEnvironment(t)
	conductRemoveZellijEnv(t)
	calls := 0
	old := usageWiringFor
	usageWiringFor = func(config.Config, *conductor.AgyUsage, func(string)) *usageWiring { calls++; return nil }
	t.Cleanup(func() { usageWiringFor = old })
	var errBuf bytes.Buffer
	oldErr := emitErr
	emitErr = &errBuf
	t.Cleanup(func() { emitErr = oldErr })
	var stdout, stderr bytes.Buffer
	code := run([]string{"--repo", t.TempDir(), "--state-dir", filepath.Join(t.TempDir(), "state"), "tick"}, &stdout, &stderr)
	if code == exitOK {
		t.Fatalf("fixture: tick unexpectedly succeeded; stdout=%s", stdout.String())
	}
	// Honesty: the direct path ran far enough to complain, and it complained
	// through the writer run was handed, never the package-level emitErr.
	if stderr.Len() == 0 {
		t.Fatal("fixture: runDirect produced no diagnostic on the injected stderr; was it reached?")
	}
	if errBuf.Len() != 0 {
		t.Fatalf("runDirect wrote to emitErr instead of the injected stderr: %q", errBuf.String())
	}
	if calls != 0 {
		t.Fatalf("runDirect built usage wiring %d times", calls)
	}
}

// The real buildSeams, wrapped by the real applyUsageWiring, must attach the
// ledger to the scheduler it builds (the SchedulerFleet assertion).
func TestRealBuildSeamsReceivesLedgerThroughApplyUsageWiring(t *testing.T) {
	cfg := wiringConfig(t, 900)
	st := store.New(cfg, nil)
	seams := buildSeams(cfg, st, options{}, "probe-not-real", false, nil)
	w := buildUsageWiring(cfg, nil, func(string) {})
	applyUsageWiring(&seams, cfg, w)
	fleet, err := seams.MakeScheduler(cfg, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	sf, ok := fleet.(conductor.SchedulerFleet)
	if !ok || sf.Scheduler == nil {
		t.Fatalf("real MakeScheduler returned %T, want a SchedulerFleet", fleet)
	}
	if sf.Handoffs != scheduler.HandoffLedger(w.ledger) {
		t.Fatalf("Handoffs = %#v, want the wiring ledger", sf.Handoffs)
	}
}
