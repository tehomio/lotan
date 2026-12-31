package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/pressure"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
	"github.com/tehomio/lotan/internal/throttle"
	usageclient "github.com/tehomio/lotan/internal/usage"
	"github.com/tehomio/lotan/internal/zellij"
)

// unitT0 is the pinned instant of the reader unit tests.
var unitT0 = time.Date(2026, 11, 5, 12, 0, 0, 0, time.UTC)

// @spec-ref: openspec/specs/lotan/throttling/usage-and-fallback/spec.md#API billing mode builds no subscription usage machinery
func TestAPIModeBuildsNoWiringAndLeavesSeamsAlone(t *testing.T) {
	cfg := wiringConfig(t, 900)
	cfg.Usage.Mode = config.UsageModeAPI
	w := buildUsageWiring(cfg, nil, func(string) {})
	if w != nil {
		t.Fatalf("API-mode config built wiring %#v", w)
	}
	w.start() // nil-safe
	if err := w.prepare(); err != nil {
		t.Fatalf("nil prepare = %v", err)
	}
	w.stop()
	seams := conductor.Seams{MakeScheduler: func(config.Config, func() *pressure.Snapshot, scheduler.ScopeMemoryFunc) (conductor.Fleet, error) {
		return nil, nil
	}}
	applyUsageWiring(&seams, cfg, w)
	if seams.Throttle != nil || seams.BeadPriority != nil || seams.HandoffGraceSeconds != 0 {
		t.Fatalf("API-mode wiring touched seams: %#v", seams)
	}
}

func TestSubscriptionWiringObservesTheSnapshot(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0)
	if got := f.w.observe(); got.Known {
		t.Fatalf("before any read: %+v, want Known=false", got)
	}
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(42, unitT0.Add(3*time.Hour))}})
	f.w.read()
	got := f.w.observe()
	if !got.Known || !got.Detected || !got.Fresh || got.FreshPct != 42 || got.AnyPct != 42 {
		t.Fatalf("observation = %+v, want Known Detected fresh 42%%", got)
	}
}

// fakeTicker is an injected poll cadence: the test sends each tick.
type fakeTicker struct {
	ch      chan time.Time
	mu      sync.Mutex
	every   []time.Duration
	stopped int
}

func newFakeTicker() *fakeTicker { return &fakeTicker{ch: make(chan time.Time)} }

func (f *fakeTicker) ticker(d time.Duration) (<-chan time.Time, func()) {
	f.mu.Lock()
	f.every = append(f.every, d)
	f.mu.Unlock()
	return f.ch, func() {
		f.mu.Lock()
		f.stopped++
		f.mu.Unlock()
	}
}

// passCounter counts completed worker passes and lets a test wait for the
// next one without sleeping.
type passCounter struct{ ch chan struct{} }

func newPassCounter(w *usageWiring) *passCounter {
	c := &passCounter{ch: make(chan struct{}, 64)}
	w.src.passed = func() { c.ch <- struct{}{} }
	return c
}

// wait blocks until a pass completes (bounded so a broken worker fails the
// test rather than hanging it).
func (c *passCounter) wait(t *testing.T) {
	t.Helper()
	select {
	case <-c.ch:
	case <-time.After(10 * time.Second):
		t.Fatal("no worker pass completed")
	}
}

// none reports that no pass completed since the last wait.
func (c *passCounter) none() bool { return len(c.ch) == 0 }

// AT1: a follower reads once on start (before the first rotation), then once
// per poll tick, never early, and none after stop.
func TestWiringReadsSnapshotEveryPollTick(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0)
	f.cfg.Usage.PollSeconds = 0.2
	f.w.poll = usageSeconds(0.2)
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(30, unitT0.Add(time.Hour))}})
	ticks := newFakeTicker()
	f.w.src.ticker = ticks.ticker
	passes := newPassCounter(f.w)
	reads := countReads(f.w)

	f.w.start()
	if n := reads.count(); n != 1 {
		t.Fatalf("reads after start = %d, want the one activation read before start returns", n)
	}
	if obs := f.w.observe(); !obs.Detected || obs.FreshPct != 30 {
		t.Fatalf("observation = %+v, want the snapshot's 30%%", obs)
	}
	// A newer matching generation is not read before the scheduled pass.
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(45, unitT0.Add(time.Hour))}})
	if n := reads.count(); n != 1 || !passes.none() {
		t.Fatalf("reads before the first tick = %d, want 1 (no early re-read)", n)
	}
	for i := 2; i <= 4; i++ {
		ticks.ch <- unitT0
		passes.wait(t)
		if n := reads.count(); n != i {
			t.Fatalf("reads after tick %d = %d, want %d", i-1, n, i)
		}
	}
	if obs := f.w.observe(); obs.FreshPct != 45 {
		t.Fatalf("after the scheduled pass: %+v, want the new generation's 45%%", obs)
	}
	ticks.mu.Lock()
	every := slices.Clone(ticks.every)
	ticks.mu.Unlock()
	if !reflect.DeepEqual(every, []time.Duration{200 * time.Millisecond}) {
		t.Fatalf("ticker intervals = %v, want one poll_seconds ticker", every)
	}
	f.w.stop()
	select {
	case ticks.ch <- unitT0:
		t.Fatal("a tick was received after stop")
	default:
	}
	if n := reads.count(); n != 4 || ticks.stopped != 1 {
		t.Fatalf("after stop: reads %d ticker stops %d, want 4 and 1", n, ticks.stopped)
	}
}

// AT3: after a good read, an unparseable or unsupported snapshot keeps the
// accepted readings for the identical rotations, immediately as stale lower
// bounds (never undetected, never fresh headroom), and the notified error is
// a fixed category carrying none of the file's bytes.
func TestWiringReadErrorKeepsLastReadingsStaleOnly(t *testing.T) {
	const sentinel = "SENTINEL_FILE_BYTES_51c9"
	for _, c := range []struct {
		name, body, category string
	}{
		{"unparseable", `{"version":1,"rotations":[{"` + sentinel + `"`, "it is invalid"},
		{"version 2", `{"version":2,"` + sentinel + `":{}}`, "its version is unsupported"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
			f.write(t, map[string]stateEntry{acct2: {fetchedAt: unitT0, five: win(84, unitT0.Add(3*time.Hour))}})
			f.w.read()
			if obs := f.w.observe(); !obs.Fresh || obs.AnyPct != 84 {
				t.Fatalf("fixture: good read %+v", obs)
			}
			f.writeRaw(t, c.body)
			f.readAt(unitT0.Add(time.Minute))
			if got := f.states(); got[acct2] != stateStale || got[acctBase] != stateAbsent {
				t.Fatalf("within stale_after: states %v, want account 2 carried stale at once", got)
			}
			obs := f.w.observe()
			if !obs.Known || !obs.Detected || obs.Fresh || obs.AnyPct != 84 {
				t.Fatalf("observation = %+v, want detected with AnyPct 84 and no fresh account", obs)
			}
			f.readAt(unitT0.Add(20 * time.Minute))
			want := []string{usageReadPrefix + c.category}
			if got := filterPrefix(f.notes.all(), usageReadPrefix); !reflect.DeepEqual(got, want) {
				t.Fatalf("error notices = %q, want exactly %q for the repeated error", got, want)
			}
			for _, n := range f.notes.all() {
				if strings.Contains(n, sentinel) || strings.Contains(n, f.home) {
					t.Fatalf("a notice carries the file's contents or path: %q", n)
				}
			}
			// A later good generation replaces the carried readings and re-arms the notice.
			f.write(t, map[string]stateEntry{acct2: {fetchedAt: unitT0.Add(21 * time.Minute), five: win(50, unitT0.Add(3*time.Hour))}})
			f.readAt(unitT0.Add(21 * time.Minute))
			if obs := f.w.observe(); !obs.Fresh || obs.FreshPct != 50 {
				t.Fatalf("after recovery: %+v, want fresh 50%%", obs)
			}
			f.writeRaw(t, c.body)
			f.readAt(unitT0.Add(22 * time.Minute))
			if n := len(filterPrefix(f.notes.all(), usageReadPrefix)); n != 2 {
				t.Fatalf("error notices after a recovery = %d, want 2", n)
			}
		})
	}
}

func TestWiringAbsentKeyIsAbsent(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0, acctBase, acct2)
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(30, unitT0.Add(time.Hour))}})
	f.w.read()
	want := map[string]accountState{acctBase: stateFresh, acct2: stateAbsent}
	if got := f.states(); !reflect.DeepEqual(got, want) {
		t.Fatalf("states = %v, want %v", got, want)
	}
	if obs := f.w.observe(); !obs.Detected || obs.AnyPct != 30 || obs.FreshPct != 30 {
		t.Fatalf("observation = %+v, want the base's 30%% (absent never lowers the pool)", obs)
	}
}

// A key with only the 7-day window is a complete reading.
func TestWiringSevenDayOnlyAccount(t *testing.T) {
	rec := telemetrytest.Install(t)
	reset := unitT0.Add(50 * time.Hour)
	f := newReaderFixture(t, 900, unitT0)
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, seven: win(88, reset)}})
	f.w.read()
	obs := f.w.observe()
	if !obs.Detected || !obs.Fresh || obs.FreshPct != 88 || obs.AnyPct != 88 ||
		!obs.FreshReset.Equal(reset) || !obs.AnyReset.Equal(reset) || obs.FreshNominal {
		t.Fatalf("observation = %+v, want fresh 88%% binding the 7-day reset %v", obs, reset)
	}
	want := map[string]float64{"anthropic/seven_day": 0.88, "pool/seven_day": 0.88}
	if got := usageRatios(t, rec); !reflect.DeepEqual(got, want) {
		t.Fatalf("series = %v, want %v (no five_hour series)", got, want)
	}
	next, _, _ := throttle.AdvancePooled(throttle.State{}, obs, 4, unitT0)
	if next.Level != throttle.Level80 || !next.ResetAt.Equal(reset) {
		t.Fatalf("level %v reset %v, want 80%% until %v", next.Level, next.ResetAt, reset)
	}
}

// AT4: an exposed snapshot is refused as unsafe (never read, never
// repaired) and notified once; the accepted readings are carried stale-only.
func TestWiringRefusesAnExposedSnapshot(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0)
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(10, unitT0.Add(time.Hour))}})
	f.w.read()
	path := filepath.Join(f.home, usageclient.SnapshotFileName)
	if err := os.Chmod(path, 0o644); err != nil {
		t.Fatal(err)
	}
	f.w.read()
	f.w.read()
	want := []string{usageReadPrefix + "its location is unsafe"}
	if got := filterPrefix(f.notes.all(), usageReadPrefix); !reflect.DeepEqual(got, want) {
		t.Fatalf("notices = %q, want %q once", got, want)
	}
	if got := f.states()[acctBase]; got != stateStale {
		t.Fatalf("state = %v, want the accepted reading carried stale", got)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o644 {
		t.Fatalf("the snapshot was repaired: %v %v", info.Mode(), err)
	}
}

// A reading exactly stale_after old is still fresh; a nanosecond older is stale.
func TestWiringStaleBoundaryIsInclusive(t *testing.T) {
	const staleAfter = 900
	f := newReaderFixture(t, staleAfter, unitT0)
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(42, unitT0.Add(3*time.Hour))}})
	edge := unitT0.Add(staleAfter * time.Second)
	f.readAt(edge)
	if got := f.states()[acctBase]; got != stateFresh {
		t.Fatalf("at fetchedAt+stale_after: state %v, want fresh", got)
	}
	if obs := f.w.observe(); !obs.Fresh || obs.FreshPct != 42 {
		t.Fatalf("at fetchedAt+stale_after: observation %+v, want fresh 42%%", obs)
	}
	f.clock.set(edge.Add(time.Nanosecond))
	if got := f.states()[acctBase]; got != stateStale {
		t.Fatalf("at fetchedAt+stale_after+1ns: state %v, want stale", got)
	}
	if obs := f.w.observe(); obs.Fresh || !obs.Detected || obs.AnyPct != 42 {
		t.Fatalf("at fetchedAt+stale_after+1ns: observation %+v, want no fresh account and AnyPct 42", obs)
	}
}

func TestBeadPriorityReadsBdShow(t *testing.T) {
	runner := &process.RecordingRunner{}
	runner.Register([]string{"bd", "show", "--json", "--", "tevel-1"}, `[{"id":"tevel-1","priority":3}]`, 0)
	runner.Register([]string{"bd", "show", "--json", "--", "tevel-p0"}, `[{"id":"tevel-p0","priority":0}]`, 0)
	runner.Register([]string{"bd", "show", "--json", "--", "tevel-nokey"}, `[{"id":"tevel-nokey"}]`, 0)
	runner.Register([]string{"bd", "show", "--json", "--", "tevel-bad"}, ``, 1)
	// A JSON-null priority is the same as an absent one; a fractional one
	// fails the typed decode, so bd's answer is unreadable and unknown.
	runner.Register([]string{"bd", "show", "--json", "--", "tevel-null"}, `[{"id":"tevel-null","priority":null}]`, 0)
	runner.Register([]string{"bd", "show", "--json", "--", "tevel-frac"}, `[{"id":"tevel-frac","priority":1.5}]`, 0)
	prio := beadPriorityWith(runner, t.TempDir())
	for id, want := range map[string]struct {
		v  int
		ok bool
	}{
		"tevel-1": {3, true}, "tevel-p0": {0, true}, "tevel-nokey": {0, false}, "tevel-bad": {0, false},
		"tevel-null": {0, false}, "tevel-frac": {0, false},
	} {
		if v, ok := prio(id); v != want.v || ok != want.ok {
			t.Errorf("priority(%s) = %d,%v want %d,%v", id, v, ok, want.v, want.ok)
		}
	}
	if len(runner.CallsMatching("bd", "show")) != 6 {
		t.Fatalf("calls = %v", runner.CallsMatching("bd", "show"))
	}
}

func TestApplyUsageWiringAttachesLedgerToBuiltScheduler(t *testing.T) {
	cfg := wiringConfig(t, 900)
	cfg.Usage.HandoffGraceSeconds = 77
	w := buildUsageWiring(cfg, nil, func(string) {})
	sched := scheduler.New(scheduler.Options{Config: cfg, Mux: zellij.Adapt(zellij.NewFake())})
	seams := conductor.Seams{MakeScheduler: func(config.Config, func() *pressure.Snapshot, scheduler.ScopeMemoryFunc) (conductor.Fleet, error) {
		return conductor.SchedulerFleet{Scheduler: sched}, nil
	}}
	applyUsageWiring(&seams, cfg, w)
	pc, ok := seams.Throttle.(*throttle.FleetController)
	if !ok || pc == nil || pc != w.controller || seams.BeadPriority == nil || seams.HandoffGraceSeconds != 77 {
		t.Fatalf("seams not wired (Throttle %T, want the wiring's *throttle.FleetController): %#v", seams.Throttle, seams)
	}
	if sched.Handoffs != nil {
		t.Fatal("fixture: Handoffs set before MakeScheduler ran")
	}
	if _, err := seams.MakeScheduler(cfg, nil, nil); err != nil {
		t.Fatal(err)
	}
	if sched.Handoffs != scheduler.HandoffLedger(w.ledger) {
		t.Fatalf("Handoffs = %#v, want the wiring ledger", sched.Handoffs)
	}
}

// A wiring with no controller never boxes a typed nil into Seams.Throttle.
func TestApplyUsageWiringNeverBoxesANilController(t *testing.T) {
	cfg := wiringConfig(t, 900)
	w := buildUsageWiring(cfg, nil, func(string) {})
	w.controller = nil
	var seams conductor.Seams
	applyUsageWiring(&seams, cfg, w)
	if seams.Throttle != nil {
		t.Fatalf("Throttle = %#v, want a nil interface", seams.Throttle)
	}
}

func TestStopEndsReaderGoroutine(t *testing.T) {
	f := newReaderFixture(t, 900, unitT0)
	ticks := newFakeTicker()
	f.w.src.ticker = ticks.ticker
	passes := newPassCounter(f.w)
	reads := countReads(f.w)
	f.w.start()
	for range 2 {
		ticks.ch <- unitT0
		passes.wait(t)
	}
	f.w.stop()
	after := reads.count()
	select {
	case ticks.ch <- unitT0:
		t.Fatal("the worker outlived stop")
	default:
	}
	f.w.stop()  // idempotent
	f.w.start() // no-op after stop
	if got := reads.count(); got != after || after != 3 {
		t.Fatalf("reads %d -> %d, want 3 and none after stop", after, got)
	}
}

// buildUsageWiring must hand the caller's notify to the controller.
func TestNotifyReachesController(t *testing.T) {
	var mu sync.Mutex
	var lines []string
	cfg := wiringConfig(t, 900)
	home := usageHome(t)
	publishSnapshot(t, home, rotationsOf(acctBase), map[string]stateEntry{
		acctBase: {fetchedAt: time.Now(), five: win(99, time.Now().Add(time.Hour))},
	}, 15*time.Minute, time.Now())
	w := buildUsageWiring(cfg, nil, func(s string) { mu.Lock(); lines = append(lines, s); mu.Unlock() })
	asFollower(t, w, home, newRotationBox(acctBase))
	w.read()
	if _, err := w.controller.Advance(4); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(lines) == 0 {
		t.Fatal("a halt transition produced no notification: notify was not plumbed")
	}
}

// cwdRunner records the working directory of every command.
type cwdRunner struct {
	mu   sync.Mutex
	cwds []string
}

func (r *cwdRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	r.mu.Lock()
	r.cwds = append(r.cwds, opts.Cwd)
	r.mu.Unlock()
	return process.CommandResult{Argv: argv, Stdout: `[{"id":"x","priority":2}]`}, nil
}

func TestBeadPriorityRunsBdInRepoRoot(t *testing.T) {
	runner := &cwdRunner{}
	root := t.TempDir()
	prio := beadPriorityWith(runner, root)
	if v, ok := prio("x"); !ok || v != 2 {
		t.Fatalf("priority = %d,%v want 2,true", v, ok)
	}
	if len(runner.cwds) != 1 || runner.cwds[0] != root {
		t.Fatalf("bd ran in %q, want repo root %q", runner.cwds, root)
	}
}

// Owner decision 2: a halt ends at the reset of the BINDING window(s). With
// 5h at 97% (reset T1) and 7d at 95% (reset T2 > T1) the observation the
// wiring builds carries T2, so a detection lapse after T1 — and a restart's
// fold of the ledger — still hold the halt until T2.
func TestHaltEndsAtLatestBindingReset(t *testing.T) {
	t1 := unitT0.Add(time.Hour)
	t2 := t1.Add(48 * time.Hour)
	f := newReaderFixture(t, 900, unitT0)
	f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(97, t1), seven: win(95, t2)}})
	f.w.read()
	obs := f.w.observe()
	if !obs.Detected || obs.FreshPct != 97 {
		t.Fatalf("fixture: observation %+v, want detected at 97%%", obs)
	}
	if !obs.FreshReset.Equal(t2) || !obs.AnyReset.Equal(t2) {
		t.Fatalf("resets = %v / %v, want the later binding reset %v (5h reset is %v)", obs.FreshReset, obs.AnyReset, t2, t1)
	}

	halted, _, recs := throttle.AdvancePooled(throttle.State{}, obs, 6, unitT0)
	if !halted.Halted {
		t.Fatalf("fixture: 97%% did not halt: %+v", halted)
	}
	lapse := throttle.PooledObservation{Known: true, Detected: false, At: t1.Add(time.Minute)}
	if after, dec, _ := throttle.AdvancePooled(halted, lapse, 6, t1.Add(time.Minute)); !after.Halted || dec.Cap != 0 {
		t.Fatalf("detection lapse after the 5h reset lifted the halt: %+v cap=%d", after, dec.Cap)
	}

	ledger := throttle.NewLedger(filepath.Join(t.TempDir(), "journal.jsonl"), nil)
	if err := ledger.Append(recs...); err != nil {
		t.Fatal(err)
	}
	folded, err := ledger.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !folded.Halted || !folded.ResetAt.Equal(t2) {
		t.Fatalf("fold: Halted=%v ResetAt=%v, want halted until %v", folded.Halted, folded.ResetAt, t2)
	}
	if after, _, _ := throttle.AdvancePooled(folded, lapse, 6, t1.Add(time.Minute)); !after.Halted {
		t.Fatalf("restarted loop lifted the halt after the 5h reset: %+v", after)
	}
	// Past T2 the same lapse does end it — the hold is bounded by the binding reset.
	if after, _, _ := throttle.AdvancePooled(folded, lapse, 6, t2.Add(time.Minute)); after.Halted {
		t.Fatalf("halt outlived its binding reset: %+v", after)
	}
}

// Below the halt a throttled level's hold ends at the latest reset among the
// windows at or above 75%, not at the max window's reset alone.
func TestThrottledObservationResetIsLatestWindowAtOrAbove75(t *testing.T) {
	t1 := unitT0.Add(time.Hour)
	t2 := t1.Add(48 * time.Hour)
	for _, c := range []struct {
		name     string
		sevenPct float64
		want     time.Time
	}{{"both windows bind", 80, t2}, {"only the five-hour window binds", 40, t1}} {
		t.Run(c.name, func(t *testing.T) {
			f := newReaderFixture(t, 900, unitT0)
			f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(92, t1), seven: win(c.sevenPct, t2)}})
			f.w.read()
			obs := f.w.observe()
			if !obs.Detected || obs.FreshPct != 92 {
				t.Fatalf("fixture: %+v", obs)
			}
			if !obs.FreshReset.Equal(c.want) {
				t.Fatalf("FreshReset = %v, want %v", obs.FreshReset, c.want)
			}
		})
	}
}

// At or above the halt percentage the reset is the one of the window that
// reaches that percentage, not the later reset of a window merely above the
// throttle percentage; a window exactly at the halt percentage binds it.
func TestHaltedObservationResetIsWindowAtOrAboveHaltPct(t *testing.T) {
	t1 := unitT0.Add(time.Hour)
	t2 := t1.Add(48 * time.Hour)
	for _, five := range []float64{97, 95} {
		t.Run(fmt.Sprint(five), func(t *testing.T) {
			f := newReaderFixture(t, 900, unitT0)
			f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(five, t1), seven: win(80, t2)}})
			f.w.read()
			obs := f.w.observe()
			if !obs.Detected || obs.FreshPct != five {
				t.Fatalf("fixture: %+v", obs)
			}
			if !obs.FreshReset.Equal(t1) {
				t.Fatalf("FreshReset = %v, want the five-hour reset %v", obs.FreshReset, t1)
			}
		})
	}
}

// The observation carries the binding window's nominal-reset bit, so the
// throttle can tell a fallback reset from a stamped one: a published window
// whose reset is nominal stays nominal.
func TestSampleObservationCarriesNominalReset(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	for _, c := range []struct {
		name string
		win  usageclient.Window
		want bool
	}{
		{"missing resets_at", usageclient.Window{Utilization: 85, Present: true, ResetsAt: now.Add(usageclient.FiveHour), NominalReset: true}, true},
		{"stamped resets_at", usageclient.Window{Utilization: 85, Present: true, ResetsAt: now.Add(time.Hour)}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			s := usageclient.Sample{FiveHour: c.win, ObservedAt: now}
			obs, ok := sampleObservation(s)
			if !ok || obs.NominalReset != c.want {
				t.Fatalf("observation %+v,%v want NominalReset=%v", obs, ok, c.want)
			}
		})
	}
	for _, c := range []struct {
		name  string
		reset time.Time
		want  bool
	}{{"snapshot with a nominal reset", time.Time{}, true}, {"snapshot with a stamped reset", unitT0.Add(time.Hour), false}} {
		t.Run(c.name, func(t *testing.T) {
			f := newReaderFixture(t, 900, unitT0)
			f.write(t, map[string]stateEntry{acctBase: {fetchedAt: unitT0, five: win(85, c.reset)}})
			f.w.read()
			if obs := f.w.observe(); obs.FreshNominal != c.want || obs.AnyNominal != c.want {
				t.Fatalf("observation %+v, want nominal %v", obs, c.want)
			}
		})
	}
}
