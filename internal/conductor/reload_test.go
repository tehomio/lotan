// The between-services reload check: proof that the rotation actually polls
// Seams.Watch, and that it does so BETWEEN services rather than inside one.
//
// WHY THIS FILE EXISTS AT ALL. rotate.go's call to reload.ReloadIfChanged was
// the one thread in this package that nothing observed: deleting the call
// outright left internal/conductor green, and the doc comment sitting over it
// ("Between services, never during one") asserted an ordering no row read.
// Seams.Watch's only production reader in the whole module is that single
// line, so nothing else could have caught its loss either.
//
// It could not simply be tested, because a *reload.SourceWatch is unfakeable
// from here: its fields are unexported and internal/reload's own test seams
// (exePath, doRestart) are unexported too, so the only watch this package
// could hand over was a LIVE one — whose Poll runs the real preflight, execs
// the candidate binary (under `go test`, the test binary itself) and, on a
// passing preflight, really re-execs. Seams.Watch is therefore typed as the
// reload.Poller CAPABILITY, and the rows below inject the inert fake that
// makes the wiring observable.
//
// THE SAFETY RULE FOR EVERY FAKE IN THIS FILE, and for any added later:
// reload.ReloadIfChanged drives the genuine re-exec on Decision{Restart:true}.
// A Poller here must only ever answer a refusal or the zero Decision, which is
// why cycleRefusingWatch takes a REASON and has no way to express a restart.
// The restart path is internal/reload's own to prove, and it has doRestart for
// it.
//
// NO TEST IN THIS FILE MAY CALL t.Parallel(): see harness_test.go's header
// (process-global telemetry.Current, t.Chdir).
package conductor

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/scheduler"
)

// cycleRefusingWatch is a reload.Poller that refuses every poll: the one
// decision that is fully observable — a notify line AND a journalled
// scheduler.reload_refused — while leaving the process exactly where it was.
//
// It CANNOT express a restart, by construction rather than by convention: see
// this file's header.
type cycleRefusingWatch struct {
	reason string
	// polls counts every call, so "the rotation polled once per service" is
	// read from the watch itself rather than inferred from its side effects.
	polls int
	// trace, when non-nil, records the poll's position among the rotation's
	// other observable moments. Shared with the row that reads ordering.
	trace *[]string
}

func (w *cycleRefusingWatch) Poll() reload.Decision {
	w.polls++
	if w.trace != nil {
		*w.trace = append(*w.trace, "poll")
	}
	return reload.Decision{Refused: w.reason}
}

// cycleWatchedWorld is the fixture both rows share: the fleet's registration, a
// conductor past conduct-start, and the refusing watch wired into its seams.
//
// The watch is installed on w.seams BEFORE New copies them, which is the only
// point it can be: Conductor holds its Seams by value.
func cycleWatchedWorld(t *testing.T, watch *cycleRefusingWatch, opts ...worldOption) (*world, *Conductor) {
	t.Helper()
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg, opts...)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)
	w.seams.Watch = watch
	return w, cycleConductor(t, w)
}

// TestCycleTheRotationPollsTheReloadWatchOncePerService is the row that fails
// if rotate.go's reload.ReloadIfChanged call is deleted.
//
// Three independent observations of the same call, so a partial regression is
// as loud as a total one: the watch was polled (the rotation reached the
// seam), the refusal reached Seams.Notify (the conductor's own notify channel
// was the one handed over, not nil), and scheduler.reload_refused is on the
// scheduler journal (c.Store was handed over too). Deleting the call zeroes
// all three; handing ReloadIfChanged a nil notify or a different store zeroes
// one each.
//
// Once per SERVICE, after it: a conductor that checked for a reload once at
// the top of Rotate would run one more service on stale code.
func TestCycleTheRotationPollsTheReloadWatchOncePerService(t *testing.T) {
	watch := &cycleRefusingWatch{reason: "the package does not start: boom"}
	w, c := cycleWatchedWorld(t, watch)

	cycleRotate(t, c)
	cycleRotate(t, c)

	if watch.polls != 2 {
		t.Errorf("polls = %d, want 2 — one per service of two rotations", watch.polls)
	}

	refusals := 0
	for _, note := range w.rec.notes {
		if strings.Contains(note, "staying put") && strings.Contains(note, watch.reason) {
			refusals++
		}
	}
	if refusals != 2 {
		t.Errorf("refusal notices = %d (notes = %v), want 2", refusals, w.rec.notes)
	}

	journalled := schedulerEvents(t, w.store, events.SchedulerReloadRefused)
	if len(journalled) != 2 {
		t.Fatalf("scheduler.reload_refused records = %d, want 2", len(journalled))
	}
	if got, _ := journalled[0]["reason"].(string); got != watch.reason {
		t.Errorf("reload_refused reason = %q, want %q", got, watch.reason)
	}
}

// TestCycleTheReloadCheckRunsBetweenServicesNeverDuringOne pins the ordering
// rotate.go's comment claims: a restart mid-reconcile would leave the world
// half-acted-on, so the check belongs after a service has entirely finished.
//
// "Finished" is read as the LAST observable act of a service, its document
// reaching Seams.Emit, rather than merely its Tick returning — a reload
// between the tick and the fan-out would still lose the report the tick just
// earned. The expected trace is therefore strictly alternating:
//
//	tick:<fleet>, emit:report:<fleet>, poll
//
// The mutants it kills: a poll moved above the serve call (poll would lead),
// and a poll moved inside serve between the tick and the fan-out (poll would
// land between the pair).
func TestCycleTheReloadCheckRunsBetweenServicesNeverDuringOne(t *testing.T) {
	var trace []string
	watch := &cycleRefusingWatch{reason: "the package does not start: boom", trace: &trace}

	// A canned tick rather than the delegating one: this row is about WHEN
	// the reload check happens, and a dictated report keeps the trace to the
	// moments being ordered.
	canned := worldFleetSetup(func(s *fleetStub) {
		s.canned = func(context *scheduler.FleetContext, _ *int) (scheduler.TickReport, error) {
			trace = append(trace, "tick:"+context.Domain)
			return scheduler.TickReport{HomeTab: context.TabBase}, nil
		}
	})

	w, c := cycleWatchedWorld(t, watch, canned)
	emit := w.seams.Emit
	c.Seams.Emit = func(payload any, text string, asJSON bool) {
		trace = append(trace, "emit:"+text)
		emit(payload, text, asJSON)
	}

	cycleRotate(t, c)

	want := []string{"tick:" + testFleet, "emit:report:" + testFleet, "poll"}
	if len(trace) != len(want) {
		t.Fatalf("trace = %v, want %v", trace, want)
	}
	for i, step := range want {
		if trace[i] != step {
			t.Fatalf("trace = %v, want %v", trace, want)
		}
	}
}

// TestCycleAConductorWithNoWatchNeverNotifiesAboutReloading is the other half
// of the seam's contract: nil Seams.Watch is reload's documented "switched
// off", and a rotation must then be silent about reloading rather than
// panicking on the nil the two rows above make reachable.
func TestCycleAConductorWithNoWatchNeverNotifiesAboutReloading(t *testing.T) {
	cfg := cycleRepo(t)
	w := buildWorld(t, cfg)
	registerTestFleet(t, cfg, nil, fleets.SourceServe)

	c := cycleConductor(t, w)
	if c.Seams.Watch != nil {
		t.Fatal("Seams.Watch is set; this row is the disabled-reloading one")
	}
	cycleRotate(t, c)

	if got := schedulerEvents(t, w.store, events.SchedulerReloadRefused); len(got) != 0 {
		t.Errorf("scheduler.reload_refused records = %d, want none with no watch", len(got))
	}
}
