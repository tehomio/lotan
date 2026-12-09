package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/store"
)

func setFocusLockedHook(t *testing.T, hook func()) {
	t.Helper()
	previous := focusLockedHook
	focusLockedHook = hook
	t.Cleanup(func() { focusLockedHook = previous })
}

func focusSets(t *testing.T, opts options) []events.Event {
	t.Helper()
	var sets []events.Event
	for _, e := range admissionJournal(t, opts) {
		if e.Event == events.FocusSet {
			sets = append(sets, e)
		}
	}
	return sets
}

func focusLockStoreFor(t *testing.T, opts options) *store.Store {
	t.Helper()
	cfg, err := buildConfig(opts)
	if err != nil {
		t.Fatalf("buildConfig: %v", err)
	}
	return store.New(cfg, nil)
}

func TestFocusAdmissionLockHeldInsideTheCriticalSection(t *testing.T) {
	opts := admissionOptions(t)
	focusDrainFake(t)
	st := focusLockStoreFor(t, opts)
	var fired int
	setFocusLockedHook(t, func() {
		fired++
		f, err := os.OpenFile(st.FocusLockPath(), os.O_RDWR, 0)
		if err != nil {
			t.Errorf("open lock: %v", err)
			return
		}
		defer func() {
			if err := f.Close(); err != nil {
				t.Errorf("I/O: %v", err)
			}
		}()
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); !errors.Is(err, syscall.EWOULDBLOCK) {
			t.Errorf("flock during critical section = %v, want EWOULDBLOCK", err)
		}
		if n := len(focusSets(t, opts)); n != 0 {
			t.Errorf("focus.set already journaled inside the lock: %d", n)
		}
	})
	code, out, errOut := drainCmd(opts, "add", "A")
	if code != exitOK || errOut != "" || !strings.HasPrefix(out, "added drain A: Epic A\n") {
		t.Fatalf("focus A = %d out=%q err=%q", code, out, errOut)
	}
	if fired != 1 {
		t.Fatalf("hook fired %d times", fired)
	}
	sets := focusSets(t, opts)
	if len(sets) != 1 || sets[0].Data["epic"] != "A" || sets[0].Data[events.FocusSetModeKey] != events.FocusSetModeAdd {
		t.Fatalf("focus.set events = %+v", sets)
	}
}

func TestConcurrentFocusSerializesOnTheAdmissionLock(t *testing.T) {
	for _, tc := range []struct {
		name, first, second, want string
		prefix                    bool
	}{
		{"same epic", "C", "C", "C is already a drain (set by ", true},
		{"overlap", "P", "C", "C is beneath drain P" + overlapTail, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := admissionOptions(t)
			fakes := []*beads.Fake{focusDrainFake(t), nil}
			fakes[1] = focusDrainFake(t) // second call re-points newAdmissionBeads; restored by cleanup
			var mu sync.Mutex
			handed := 0
			newAdmissionBeads = func(config.Config) beads.Client {
				mu.Lock()
				defer mu.Unlock()
				f := fakes[handed%2]
				handed++
				return f
			}
			type result struct {
				code        int
				out, errOut string
			}
			done := make(chan result, 1)
			var finishedInLock atomic.Bool
			var once sync.Once
			var fired atomic.Int32
			setFocusLockedHook(t, func() {
				fired.Add(1)
				once.Do(func() {
					second := make(chan result, 1)
					go func() {
						code, out, errOut := drainCmd(opts, "add", tc.second)
						second <- result{code, out, errOut}
					}()
					select {
					case r := <-second:
						finishedInLock.Store(true)
						done <- r
					case <-time.After(300 * time.Millisecond):
						go func() { done <- <-second }()
					}
				})
			})
			code, _, errOut := drainCmd(opts, "add", tc.first)
			if code != exitOK {
				t.Fatalf("first focus = %d: %q", code, errOut)
			}
			var r result
			select {
			case r = <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("second focus never finished")
			}
			if n := fired.Load(); n != 1 {
				t.Fatalf("hook fired %d times, want 1", n)
			}
			if finishedInLock.Load() {
				t.Fatal("second focus finished while the first held the lock")
			}
			if r.code != exitError || r.out != "" {
				t.Fatalf("second focus = %d out=%q err=%q", r.code, r.out, r.errOut)
			}
			if tc.prefix && !strings.HasPrefix(r.errOut, tc.want) || !tc.prefix && r.errOut != tc.want {
				t.Fatalf("second stderr = %q, want %q", r.errOut, tc.want)
			}
			sets := focusSets(t, opts)
			if len(sets) != 1 || sets[0].Data["epic"] != tc.first {
				t.Fatalf("focus.set events = %+v", sets)
			}
		})
	}
}

func TestFocusAdmissionLockFailureIsARefusal(t *testing.T) {
	opts := admissionOptions(t)
	focusDrainFake(t)
	if err := os.MkdirAll(focusLockStoreFor(t, opts).FocusLockPath(), 0o755); err != nil {
		t.Fatal(err)
	}
	code, out, errOut := drainCmd(opts, "add", "A")
	if code != exitError || out != "" || !strings.HasPrefix(errOut, "shachar: store: focus lock ") {
		t.Fatalf("focus A = %d out=%q err=%q", code, out, errOut)
	}
	if n := len(focusSets(t, opts)); n != 0 {
		t.Fatalf("focus.set journaled despite lock failure: %d", n)
	}
}

func TestFocusAdmissionLockNotTakenByClearOrAllow(t *testing.T) {
	opts := allowFixture(t)
	release, err := focusLockStoreFor(t, opts).LockFocusAdmission()
	if err != nil {
		t.Fatal(err)
	}
	released := false
	releaseOnce := func() {
		if !released {
			released = true
			release()
		}
	}
	t.Cleanup(releaseOnce)
	type result struct {
		code        int
		out, errOut string
	}
	for _, tc := range []struct {
		name  string
		argv  []string
		event string
	}{
		{"allow", []string{"allow", "inA"}, events.FocusBeadAllowed},
		{"clear", []string{"remove", "A"}, events.FocusCleared},
	} {
		ch := make(chan result, 1)
		go func() {
			code, out, errOut := drainCmd(opts, tc.argv...)
			ch <- result{code, out, errOut}
		}()
		select {
		case r := <-ch:
			if r.code != exitOK {
				t.Fatalf("%s = %d out=%q err=%q", tc.name, r.code, r.out, r.errOut)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("%s blocked on the focus admission lock", tc.name)
		}
		found := false
		for _, e := range admissionJournal(t, opts) {
			found = found || e.Event == tc.event
		}
		if !found {
			t.Fatalf("%s did not journal %s", tc.name, tc.event)
		}
	}
	releaseOnce()
}

// showHookClient is a beads.Client whose Show runs onShow(id) first.
type showHookClient struct {
	*beads.Fake
	onShow func(id string)
}

func (c showHookClient) Show(id string) (beads.Record, error) {
	c.onShow(id)
	return c.Fake.Show(id)
}

func lockHeld(t *testing.T, st *store.Store) bool {
	t.Helper()
	f, err := os.OpenFile(st.FocusLockPath(), os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		t.Fatalf("open lock: %v", err)
	}
	defer func() {
		if err := f.Close(); err != nil {
			t.Errorf("I/O: %v", err)
		}
	}()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return true
	}
	if err != nil {
		t.Fatalf("flock: %v", err)
	}
	_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
	return false
}

func injectFocus(t *testing.T, st *store.Store, epic string) {
	t.Helper()
	if _, err := st.Record(config.SchedulerRunID, events.FocusSet, map[string]any{"epic": epic, "set_by": "concurrent", "note": "", events.FocusSetModeKey: events.FocusSetModeAdd}, events.ActorScheduler); err != nil {
		t.Fatalf("inject focus %s: %v", epic, err)
	}
}

func focusSetEpics(t *testing.T, opts options) []string {
	t.Helper()
	var epics []string
	for _, e := range focusSets(t, opts) {
		epics = append(epics, e.Data["epic"].(string))
	}
	return epics
}

// hookedShow installs a showHookClient over fake whose per-id handlers run on
// each Show; ids without a handler are no-ops. Each handler gets the call
// number (1-based) for its id.
func hookedShow(fake *beads.Fake, handlers map[string]func(call int)) {
	calls := map[string]int{}
	client := showHookClient{Fake: fake, onShow: func(id string) {
		calls[id]++
		if h, ok := handlers[id]; ok {
			h(calls[id])
		}
	}}
	newAdmissionBeads = func(config.Config) beads.Client { return client }
}

func TestFocusAdmissionChecksAddedDrainsOutsideTheLock(t *testing.T) {
	opts := admissionOptions(t)
	fake := focusDrainFake(t)
	st := focusLockStoreFor(t, opts)
	var showC int
	var heldC []bool
	hookedShow(fake, map[string]func(int){
		"P": func(call int) {
			if call == 1 {
				injectFocus(t, st, "C")
			}
		},
		"C": func(int) { showC++; heldC = append(heldC, lockHeld(t, st)) },
	})
	code, out, errOut := drainCmd(opts, "add", "P")
	if code != exitError || out != "" || errOut != "P contains drain C"+overlapTail {
		t.Fatalf("focus P = %d out=%q err=%q", code, out, errOut)
	}
	if showC == 0 {
		t.Fatal("Show(C) never called")
	}
	for _, h := range heldC {
		if h {
			t.Fatal("lock held during Show(C)")
		}
	}
	if got := focusSetEpics(t, opts); len(got) != 1 || got[0] != "C" {
		t.Fatalf("focus.set epics = %v", got)
	}
}

func TestFocusAdmissionRetriesAfterANonOverlappingAdd(t *testing.T) {
	opts := admissionOptions(t)
	fake := focusDrainFake(t)
	st := focusLockStoreFor(t, opts)
	var heldB []bool
	hookedShow(fake, map[string]func(int){
		"A": func(call int) {
			if call == 1 {
				injectFocus(t, st, "B")
			}
		},
		"B": func(int) { heldB = append(heldB, lockHeld(t, st)) },
	})
	code, out, errOut := drainCmd(opts, "add", "A")
	if code != exitOK || errOut != "" || !strings.HasPrefix(out, "added drain A: Epic A\n") || !strings.Contains(out, "2 epic drain(s) are now active (B, A)") {
		t.Fatalf("focus A = %d out=%q err=%q", code, out, errOut)
	}
	if len(heldB) == 0 {
		t.Fatal("Show(B) never called")
	}
	for _, h := range heldB {
		if h {
			t.Fatal("lock held during Show(B)")
		}
	}
	if got := focusSetEpics(t, opts); strings.Join(got, ",") != "B,A" {
		t.Fatalf("focus.set epics = %v", got)
	}
}

// lastRoundChain wires the B -> D -> E concurrent admissions: each is injected
// by the Show of its predecessor while the lock is free. It returns the lock
// state seen by Show(B), Show(D) and Show(E).
func lastRoundChain(t *testing.T, opts options, fake *beads.Fake) map[string][]bool {
	t.Helper()
	st := focusLockStoreFor(t, opts)
	held := map[string][]bool{}
	see := func(id string) { held[id] = append(held[id], lockHeld(t, st)) }
	hookedShow(fake, map[string]func(int){
		"A": func(call int) {
			if call == 1 {
				injectFocus(t, st, "B")
			}
		},
		"B": func(call int) {
			see("B")
			if call == 1 && !held["B"][0] {
				injectFocus(t, st, "D")
			}
		},
		"D": func(call int) {
			see("D")
			if call == 1 && !held["D"][0] {
				injectFocus(t, st, "E")
			}
		},
		"E": func(int) { see("E") },
	})
	return held
}

func TestFocusAdmissionLastRoundChecksUnderTheLock(t *testing.T) {
	opts := admissionOptions(t)
	fake := focusDrainFake(t)
	for _, id := range []string{"D", "E"} {
		fake.Records[id] = beads.Bead(id, "Epic "+id, beads.WithField("issue_type", "epic"))
	}
	var fired int
	setFocusLockedHook(t, func() { fired++ })
	held := lastRoundChain(t, opts, fake)
	code, out, errOut := drainCmd(opts, "add", "A")
	if code != exitOK || errOut != "" || !strings.Contains(out, "4 epic drain(s) are now active (B, D, E, A)") {
		t.Fatalf("focus A = %d out=%q err=%q", code, out, errOut)
	}
	if len(held["B"]) != 1 || held["B"][0] || len(held["D"]) != 1 || held["D"][0] {
		t.Fatalf("B/D lock states = %v / %v, want one free each", held["B"], held["D"])
	}
	if len(held["E"]) != 1 || !held["E"][0] {
		t.Fatalf("E lock states = %v, want one held", held["E"])
	}
	if fired != 1 {
		t.Fatalf("hook fired %d times, want 1", fired)
	}
	if got := focusSetEpics(t, opts); strings.Join(got, ",") != "B,D,E,A" {
		t.Fatalf("focus.set epics = %v", got)
	}
}

func TestFocusAdmissionLastRoundRefusalWritesNothing(t *testing.T) {
	opts := admissionOptions(t)
	fake := focusDrainFake(t)
	fake.Records["D"] = beads.Bead("D", "Epic D", beads.WithField("issue_type", "epic"))
	fake.Records["E"] = beads.Bead("E", "Epic E", beads.WithField("issue_type", "epic"), beads.WithField("parent", "A"))
	lastRoundChain(t, opts, fake)
	code, out, errOut := drainCmd(opts, "add", "A")
	if code != exitError || out != "" || errOut != "A contains drain E"+overlapTail {
		t.Fatalf("focus A = %d out=%q err=%q", code, out, errOut)
	}
	if got := focusSetEpics(t, opts); strings.Join(got, ",") != "B,D,E" {
		t.Fatalf("focus.set epics = %v", got)
	}
}

// laterRoundFault is one way a later admission round can refuse: it is fired
// from a Show hook (lock free) and must stop the round that follows it.
// journalsEpic says whether firing it journals the admitted epic itself, as
// a concurrent `focus A` would.
type laterRoundFault struct {
	name, wantPrefix string
	journalsEpic     bool
	fire             func(t *testing.T, opts options, st *store.Store)
}

var laterRoundFaults = []laterRoundFault{
	{"already focused", "A is already a drain (set by concurrent at ", true, func(t *testing.T, _ options, st *store.Store) {
		injectFocus(t, st, "A")
	}},
	{"lock failure", "shachar: store: focus lock ", false, func(t *testing.T, _ options, st *store.Store) {
		// A directory where the lock file was makes LockFocusAdmission fail.
		path := st.FocusLockPath()
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove lock: %v", err)
		}
		if err := os.Mkdir(path, 0o755); err != nil {
			t.Fatalf("mkdir lock: %v", err)
		}
	}},
	{"load board failure", "shachar: store: load board:", false, func(t *testing.T, opts options, _ *store.Store) {
		cfg, err := buildConfig(opts)
		if err != nil {
			t.Fatalf("buildConfig: %v", err)
		}
		// A run directory whose name ScrubName would change makes LoadBoard fail.
		dir := cfg.RunDir("a\tb")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatalf("mkdir: %v", err)
		}
		if err := os.WriteFile(journal.Path(dir), nil, 0o644); err != nil {
			t.Fatalf("journal: %v", err)
		}
	}},
}

// injectOnFirstShow returns a Show handler that injects epic as a concurrent
// focus on its first call only.
func injectOnFirstShow(t *testing.T, st *store.Store, epic string) func(int) {
	return func(call int) {
		if call == 1 {
			injectFocus(t, st, epic)
		}
	}
}

// laterRoundChain drives `focus A` into round 2 (A's Show injects B) or round
// 3 (B's Show also injects D) and fires fault from the last injected drain's
// Show, so that round's locked re-read is the first to see it. It returns the
// concurrently injected epics, in order, and the fault's fire count.
func laterRoundChain(t *testing.T, opts options, fake *beads.Fake, round int, fault laterRoundFault) ([]string, *int) {
	t.Helper()
	st := focusLockStoreFor(t, opts)
	chain := []string{"A", "B", "D"}[:round]
	handlers := map[string]func(int){}
	for i := 0; i < round-1; i++ {
		handlers[chain[i]] = injectOnFirstShow(t, st, chain[i+1])
	}
	fired := new(int)
	handlers[chain[round-1]] = func(call int) {
		if call == 1 {
			*fired++
			fault.fire(t, opts, st)
		}
	}
	hookedShow(fake, handlers)
	return append([]string(nil), chain[1:]...), fired
}

// TestFocusAdmissionLaterRoundRefusals covers admitRound's refusals on rounds
// 2 and 3: an already-focused epic, a lock failure, and a LoadBoard failure
// are each exit 2 with the refusal on stderr, and admission journals no
// focus.set of its own.
func TestFocusAdmissionLaterRoundRefusals(t *testing.T) {
	for _, round := range []int{2, 3} {
		for _, fault := range laterRoundFaults {
			t.Run(fmt.Sprintf("round %d %s", round, fault.name), func(t *testing.T) {
				opts := admissionOptions(t)
				fake := focusDrainFake(t)
				fake.Records["D"] = beads.Bead("D", "Epic D", beads.WithField("issue_type", "epic"))
				var wrote int
				setFocusLockedHook(t, func() { wrote++ })
				want, fired := laterRoundChain(t, opts, fake, round, fault)
				code, out, errOut := drainCmd(opts, "add", "A")
				if *fired != 1 || wrote != 0 {
					t.Fatalf("fault fired %d times, write reached %d times; want 1, 0", *fired, wrote)
				}
				if code != exitError || out != "" || !strings.HasPrefix(errOut, fault.wantPrefix) {
					t.Fatalf("focus A = %d out=%q err=%q, want stderr prefix %q", code, out, errOut, fault.wantPrefix)
				}
				if fault.journalsEpic {
					want = append(want, "A")
				}
				assertOnlyConcurrentFocusSets(t, opts, want)
			})
		}
	}
}

// assertOnlyConcurrentFocusSets checks the journaled focus.set epics are
// exactly want and that every one came from injectFocus, not the admission.
func assertOnlyConcurrentFocusSets(t *testing.T, opts options, want []string) {
	t.Helper()
	if got := focusSetEpics(t, opts); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("focus.set epics = %v, want %v", got, want)
	}
	for _, e := range focusSets(t, opts) {
		if e.Data["set_by"] != "concurrent" {
			t.Fatalf("admission journaled its own focus.set: %+v", e)
		}
	}
}
