// Serving ONE domain: what serve does with a report, and what it does with a
// tick that threw. Driven at serve
// rather than through a whole rotation — the rotation is a different arm's,
// and every property below is about one service.
//
// A NOTE ON WHAT THESE ROWS HAVE TO PROVE. This file's subject is a function
// whose job is to SWALLOW failures: a tick that throws must not stop the
// process, and neither must a compactor that will not build nor a stream that
// will not take an append. A row that only asserts "serve returned no error"
// therefore passes just as happily when the failure was silently lost as when
// it was correctly handled — the two are indistinguishable from the return
// value alone. So every failure row here asserts the SWALLOW and the RECORD
// together: the journal event, the fan-out document, the printed document, and
// the exit-code bit, whichever of them the failure is supposed to leave behind.
//
// No row here may call t.Parallel: see harness_test.go's header.
package conductor

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/compact"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/health"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
)

// serveFixture is a world plus a Conductor already holding that world's fleet
// — the state conduct-start would have left, assembled here because
// conduct-start belongs to another arm.
type serveFixture struct {
	*world
	c *Conductor
}

func newServeFixture(t *testing.T, opts ...worldOption) *serveFixture {
	t.Helper()
	return newServeFixtureWith(t, newTestConfig(t, filepath.Join(t.TempDir(), "repo")), opts...)
}

func newServeFixtureWith(t *testing.T, cfg config.Config, opts ...worldOption) *serveFixture {
	t.Helper()
	w := buildWorld(t, cfg, opts...)
	c := New(cfg, w.store, w.seams, false, false)
	fleet, err := w.seams.MakeScheduler(cfg, nil, nil)
	if err != nil {
		t.Fatalf("MakeScheduler: %v", err)
	}
	c.fleet = fleet
	return &serveFixture{world: w, c: c}
}

// dictate replaces the stub's delegation with a fixed answer. Every row here
// is about what serve DOES with a report rather than about producing one, so
// the report is stated instead of reconciled — except where a row names
// w.failing, which fleetStub checks first.
func (f *serveFixture) dictate(fn func(ctx *scheduler.FleetContext, budget *int) (scheduler.TickReport, error)) {
	f.fleets[0].canned = fn
}

// dictateReport is the common case of dictate: the same report every tick.
func (f *serveFixture) dictateReport(report scheduler.TickReport) {
	f.dictate(func(ctx *scheduler.FleetContext, _ *int) (scheduler.TickReport, error) {
		out := report
		out.HomeTab = ctx.TabBase
		return out, nil
	})
}

// serveReg is the registration serve reads: it uses exactly two of its fields.
func serveReg(domain, tabBase string) fleets.Registration {
	return fleets.Registration{Domain: domain, TabBase: tabBase}
}

// serveStream reads one domain's fan-out stream from the top, the way a
// follower that was not subscribed while these were written has to.
//
// json.Unmarshal per line rather than a streaming decoder: Decode silently
// accepts trailing content after the first value on a line, so a torn or
// double-encoded line would read as a valid report here and the problem
// would never surface.
func serveStream(t *testing.T, stateDir, domain string) []map[string]any {
	t.Helper()
	raw, err := os.ReadFile(ReportsStreamPath(stateDir, domain))
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		t.Fatalf("read %s stream: %v", domain, err)
	}
	var out []map[string]any
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record map[string]any
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("parse %s stream line %q: %v", domain, line, err)
		}
		out = append(out, record)
	}
	return out
}

// serveNoted reports whether any note contains want.
func serveNoted(f *serveFixture, want string) bool {
	for _, note := range f.rec.notes {
		if strings.Contains(note, want) {
			return true
		}
	}
	return false
}

// -- the successful service --------------------------------------------------

// TestServeBuildsTheFleetContextTheTickIsGiven: the context the tick is given
// is the registration's own name and tab, the pane the rotation confirmed and
// the rotation's throttle orders — and reserves no extra core, there being one
// fleet.
func TestServeBuildsTheFleetContextTheTickIsGiven(t *testing.T) {
	f := newServeFixture(t)
	var seen []scheduler.FleetContext
	f.dictate(func(ctx *scheduler.FleetContext, _ *int) (scheduler.TickReport, error) {
		seen = append(seen, *ctx)
		return scheduler.TickReport{Domain: ctx.Domain}, nil
	})
	pane := "terminal_7"
	f.c.orders = &scheduler.ThrottleOrders{Level: "80%"}

	if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
		t.Fatalf("serve: %v", err)
	}

	if len(seen) != 1 {
		t.Fatalf("the fleet saw %d contexts, want 1", len(seen))
	}
	ctx := seen[0]
	if ctx.ReserveExtra != 0 {
		t.Fatalf("context.ReserveExtra = %d, want 0", ctx.ReserveExtra)
	}
	if ctx.Domain != testFleet || ctx.TabBase != testTab {
		t.Fatalf("context = %+v, want the registration's name and tab base", ctx)
	}
	if ctx.HomePaneID == nil || *ctx.HomePaneID != pane {
		t.Fatalf("context.HomePaneID = %v, want %q", ctx.HomePaneID, pane)
	}
	if ctx.Throttle != f.c.orders {
		t.Fatalf("context.Throttle = %+v, want the rotation's orders", ctx.Throttle)
	}
}

func ptr[T any](v T) *T { return &v }

// TestServeHandsTheRegistrationsCutoffToTheTick pins serve's hop of a fleet's
// own priority cutoff into the FleetContext.
func TestServeHandsTheRegistrationsCutoffToTheTick(t *testing.T) {
	f := newServeFixture(t)
	var seen []scheduler.FleetContext
	f.dictate(func(ctx *scheduler.FleetContext, _ *int) (scheduler.TickReport, error) {
		seen = append(seen, *ctx)
		return scheduler.TickReport{Domain: ctx.Domain}, nil
	})
	reg1 := serveReg(testFleet, testTab)
	reg1.MaxPriority = ptr(1)
	if err := f.c.serve(reg1, nil, nil); err != nil {
		t.Fatalf("serve with a cutoff: %v", err)
	}
	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("serve without a cutoff: %v", err)
	}
	if len(seen) != 2 {
		t.Fatalf("saw %d contexts, want 2", len(seen))
	}
	if seen[0].MaxPriority == nil || *seen[0].MaxPriority != 1 {
		t.Fatalf("context[0].MaxPriority = %v, want 1", seen[0].MaxPriority)
	}
	if seen[1].MaxPriority != nil {
		t.Fatalf("context[1].MaxPriority = %v, want nil", *seen[1].MaxPriority)
	}
}

// TestRotationAppliesAnAttachWrittenCutoff drives the on-disk registration ->
// registry scan -> serve thread: the cutoff attach wrote reaches the tick.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#The conductor reads the cutoff from the registration
func TestRotationAppliesAnAttachWrittenCutoff(t *testing.T) {
	f := newServeFixture(t)
	var seen []scheduler.FleetContext
	f.dictate(func(ctx *scheduler.FleetContext, _ *int) (scheduler.TickReport, error) {
		seen = append(seen, *ctx)
		return scheduler.TickReport{Domain: ctx.Domain}, nil
	})
	latest := func() scheduler.FleetContext {
		t.Helper()
		for i := len(seen) - 1; i >= 0; i-- {
			if seen[i].Domain == testFleet {
				return seen[i]
			}
		}
		t.Fatalf("no %s context among %d captured", testFleet, len(seen))
		return scheduler.FleetContext{}
	}
	register := func(level *int) {
		t.Helper()
		now := events.FormatTS(events.Utcnow())
		if _, _, err := fleets.RegisterSelf(f.config.StateDir, fleets.Registration{
			Domain: testFleet, TabBase: testTab, Source: fleets.SourceAttach,
			RegisteredAt: now, UpdatedAt: now, MaxPriority: level,
		}); err != nil {
			t.Fatalf("RegisterSelf: %v", err)
		}
	}

	register(ptr(0))
	cycleRotate(t, f.c)
	if got := latest().MaxPriority; got == nil || *got != 0 {
		t.Fatalf("MaxPriority after attach with a cutoff = %v, want 0", got)
	}

	register(nil)
	cycleRotate(t, f.c)
	if got := latest().MaxPriority; got != nil {
		t.Fatalf("MaxPriority after re-attach without one = %d, want nil", *got)
	}
}

// TestServePublishesTheReportItSelfSameToStreamAndStdout is the successful
// half of the fan-out: one document per service, on the stream AND here.
//
// Mutants killed: appending without printing (a single-fleet loop's stdout
// would go silent), printing without appending (every follower would freeze),
// and rendering one report while fanning another out.
func TestServePublishesTheReportItSelfSameToStreamAndStdout(t *testing.T) {
	f := newServeFixture(t)
	f.c.AsJSON = true
	f.dictateReport(scheduler.TickReport{FreeSlots: 1, ReadyCandidates: 2})

	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("serve: %v", err)
	}

	stream := serveStream(t, f.c.StateDir, testFleet)
	if len(stream) != 1 {
		t.Fatalf("the fleet's stream holds %d records, want exactly one per service", len(stream))
	}
	record := stream[0]
	if record["domain"] != testFleet || record["text"] != "report:"+testFleet {
		t.Fatalf("record = %#v, want the render of the fleet's own report", record)
	}
	ts, _ := record["ts"].(string)
	if _, readable := events.ParseTS(ts); !readable {
		t.Fatalf("record ts = %q, want an isoformat stamp the vocabulary can read back", record["ts"])
	}
	report, _ := record["report"].(map[string]any)
	if report["domain"] != "" || report["free_slots"] != 1.0 || report["ready_candidates"] != 2.0 {
		t.Fatalf("record report = %#v, want the tick's own to_dict", report)
	}
	if _, present := report["tick_failed"]; present {
		t.Fatalf("a successful service published a failure payload: %#v", report)
	}

	if len(f.rec.printed) != 1 {
		t.Fatalf("printed %d documents, want exactly one per service", len(f.rec.printed))
	}
	doc := f.rec.printed[0]
	if doc.text != "report:"+testFleet || !doc.asJSON {
		t.Fatalf("printed = %+v, want the rendered text and the conductor's own AsJSON", doc)
	}
	if _, ok := doc.payload.(scheduler.TickReportDocument); !ok {
		t.Fatalf("printed payload is %T, want scheduler.TickReportDocument", doc.payload)
	}
	payload := doc.payload
	// The printed payload and the appended one are the same document: compare
	// through JSON so the appended copy's number decoding does not decide it.
	printedJSON, err := json.Marshal(payload)
	if err != nil {
		t.Fatalf("marshal printed payload: %v", err)
	}
	appendedJSON, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("marshal appended payload: %v", err)
	}
	var printedBack, appendedBack map[string]any
	if err := json.Unmarshal(printedJSON, &printedBack); err != nil {
		t.Fatalf("re-read printed payload: %v", err)
	}
	if err := json.Unmarshal(appendedJSON, &appendedBack); err != nil {
		t.Fatalf("re-read appended payload: %v", err)
	}
	if !reflect.DeepEqual(printedBack, appendedBack) {
		t.Fatalf("printed and appended documents differ:\n printed  %#v\n appended %#v",
			printedBack, appendedBack)
	}
	assertStreamNestsThePrintedDocument(t, f, testFleet, []any{payload})
}

// assertStreamNestsThePrintedDocument pins that each stream record's "report"
// is, byte for byte, the typed document Emit printed for that service — the
// same value in the same key order, not a sorted plain-map twin of it.
func assertStreamNestsThePrintedDocument(t *testing.T, f *serveFixture, domain string, printed []any) {
	t.Helper()
	raw, err := os.ReadFile(ReportsStreamPath(f.c.StateDir, domain))
	if err != nil {
		t.Fatalf("read %s stream: %v", domain, err)
	}
	var reports []json.RawMessage
	for _, line := range strings.Split(string(raw), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var record struct {
			Report json.RawMessage `json:"report"`
		}
		if err := json.Unmarshal([]byte(line), &record); err != nil {
			t.Fatalf("parse %s stream line %q: %v", domain, line, err)
		}
		reports = append(reports, record.Report)
	}
	if len(reports) != len(printed) {
		t.Fatalf("%s stream holds %d reports, want one per printed document (%d)", domain, len(reports), len(printed))
	}
	for i, report := range reports {
		var want bytes.Buffer
		enc := json.NewEncoder(&want)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(printed[i]); err != nil {
			t.Fatalf("encode printed document: %v", err)
		}
		if got := string(report); got != strings.TrimSuffix(want.String(), "\n") {
			t.Fatalf("%s stream report %d =\n%s\nwant the printed document\n%s", domain, i, got, want.String())
		}
	}
}

// TestServeRendersWithTheConductorsOwnVerbosity pins the one Conductor field
// serve reads that nothing else here observes: publish hands c.Verbose — not
// c.AsJSON, and not a constant — to the Render seam.
//
// The seam is rebound locally rather than through the harness: harness_test.go's
// recorder.render discards the flag on purpose (it is the text a row reads,
// not the verbosity), and this is the same local-rebind pattern
// TestServeActsOnACompactorsOutcomeThroughStderr uses for MakeCompactor.
//
// Both polarities, with AsJSON set opposite to Verbose in each, so all three
// mutants die: Render(report, c.AsJSON) is wrong in both rows, Render(report,
// false) in the verbose row, and Render(report, true) in the terse one. The
// product bug they stand for is a --verbose conductor silently printing terse
// reports.
func TestServeRendersWithTheConductorsOwnVerbosity(t *testing.T) {
	for _, row := range []struct {
		name    string
		verbose bool
	}{{"verbose", true}, {"terse", false}} {
		t.Run(row.name, func(t *testing.T) {
			f := newServeFixture(t)
			f.c.Verbose = row.verbose
			// The opposite value, so a seam handed AsJSON is caught here and
			// not only by the other polarity.
			f.c.AsJSON = !row.verbose
			f.dictateReport(scheduler.TickReport{FreeSlots: 1})

			var seen []bool
			f.c.Seams.Render = func(report scheduler.TickReport, verbose bool) string {
				seen = append(seen, verbose)
				return "report:" + fleetLabel(report)
			}

			if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
				t.Fatalf("serve: %v", err)
			}

			if !reflect.DeepEqual(seen, []bool{row.verbose}) {
				t.Fatalf("Render saw verbose=%#v, want exactly one render at the conductor's own %v",
					seen, row.verbose)
			}
			// The rendered text is still the document that goes out, so a
			// seam called with the right flag but ignored would not pass.
			if len(f.rec.printed) != 1 || f.rec.printed[0].text != "report:"+testFleet {
				t.Fatalf("printed = %#v, want the one document this render produced", f.rec.printed)
			}
		})
	}
}

// TestServeScrubsTheTextItFansOutOnBothHalves pins the leader's scrub, the
// counterpart of TestCycleAFollowerScrubsTheTextItPrintsAndSurvivesAMissingOne.
//
// Two rows, one per fanOut caller: a Render binder that returns an escape
// sequence (the seam does not trust its binder to scrub), and a failure whose
// LastError carries one (RenderFailure interpolates it verbatim; today's
// producer, health.Describe, scrubs, but the seam does not lean on that). Each
// asserts BOTH halves — the stdout emit and the stream record — so the
// mutants killed are the scrub dropped entirely, and a scrub applied to only
// one half (the emit but not the append, or the reverse).
func TestServeScrubsTheTextItFansOutOnBothHalves(t *testing.T) {
	const hostile = "before\x1b]0;owned\x07\x1b[31mafter"
	for _, row := range []struct {
		name    string
		publish func(f *serveFixture)
	}{
		{"render", func(f *serveFixture) {
			f.dictateReport(scheduler.TickReport{FreeSlots: 1})
			f.c.Seams.Render = func(scheduler.TickReport, bool) string { return hostile }
			if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
				t.Fatalf("serve: %v", err)
			}
		}},
		{"failure", func(f *serveFixture) {
			f.c.publishFailure(testFleet, health.TickHealth{Failures: 1, LastError: hostile})
		}},
	} {
		t.Run(row.name, func(t *testing.T) {
			f := newServeFixture(t)
			row.publish(f)

			if len(f.rec.printed) != 1 {
				t.Fatalf("printed %d documents, want one", len(f.rec.printed))
			}
			printed := f.rec.printed[0].text
			if strings.ContainsAny(printed, "\x1b\x07") {
				t.Errorf("printed %q un-scrubbed", printed)
			}
			if !strings.Contains(printed, term.ScrubTerminalText(hostile)) {
				t.Errorf("printed %q, want the scrubbed text kept, not dropped", printed)
			}
			stream := serveStream(t, f.c.StateDir, testFleet)
			if len(stream) != 1 {
				t.Fatalf("the fleet's stream holds %d records, want one", len(stream))
			}
			if text, _ := stream[0]["text"].(string); text != printed {
				t.Errorf("stream text %q, want the same scrubbed text printed (%q)", text, printed)
			}
		})
	}
}

// -- a tick that throws ------------------------------------------------------

// TestServeJournalsTheFleetsFailureEpisode.
//
// The swallow and the record together: the failure returns no error to the
// caller (it is swallowed), AND it is journalled, AND the board's health opens,
// AND the exit-code bit flips. A row that asserted only the first would pass
// with the failure lost entirely; a row that asserted only the journal would
// pass with the rotation aborted.
//
// The mutant this most directly kills is the one an earlier build of this
// package shipped: a service whose tick threw being reported healthy anyway
// (fleet memory build-verifier-gates-are-seam-blind). HealthyOwners is that
// bit, and the fleet must not be in it.
func TestServeJournalsTheFleetsFailureEpisode(t *testing.T) {
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{FreeSlots: 1})
	// One success first, so the process-level fail-fast (a conductor whose
	// fleet never worked) is not what the third failure trips.
	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("the clean service: %v", err)
	}
	f.failing[testFleet] = true

	for round := range 3 {
		if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
			t.Fatalf("round %d: the failure stopped the rotation: %v", round, err)
		}
	}

	failures := schedulerEvents(t, f.store, events.SchedulerTickFailed)
	if len(failures) != 1 || failures[0]["domain"] != "" {
		t.Fatalf("scheduler.tick_failed records = %#v, want exactly one, for the single fleet (no domain)", failures)
	}
	board, err := f.store.LoadBoard()
	if err != nil {
		t.Fatalf("load board: %v", err)
	}
	if !board.HealthFor("").Failing() {
		t.Fatal("the failure never opened an episode on the board")
	}
	if got := f.c.healths[testFleet]; got.Failures != 3 || got.Consecutive != 3 || !got.EverSucceeded {
		t.Fatalf("TickHealth = %+v, want three failures after one success", got)
	}
	if f.c.ExitCode() != 1 {
		t.Fatal("ExitCode = 0 with the last service failed")
	}
	if got := f.c.HealthyOwners(); len(got) != 0 {
		t.Fatalf("HealthyOwners = %v, want none — a service whose tick threw is not healthy", got)
	}
}

// TestServeFansAFailureOutToTheFleetsFollowers.
//
// This is the row that tells "correctly swallowed and journalled" from
// "silently lost" on the STREAM: a headless conductor's stdout goes nowhere,
// so a failure rendered only there leaves every watching pane frozen for the
// whole outage. The mutant killed is publishFailure not being called at all —
// invisible from serve's return value, invisible from stdout in the
// deployment this module exists for, and visible here.
func TestServeFansAFailureOutToTheFleetsFollowers(t *testing.T) {
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{FreeSlots: 1})
	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("the clean service: %v", err)
	}
	f.failing[testFleet] = true

	for range 2 {
		if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
			t.Fatalf("the failure stopped the rotation: %v", err)
		}
	}

	// The clean document first, then one failure document per failing service.
	stream := serveStream(t, f.c.StateDir, testFleet)
	if len(stream) != 3 {
		t.Fatalf("the fleet's followers were sent %d documents, want one per service", len(stream))
	}
	failed := stream[1:]
	wantText := RenderFailure(*f.c.healths[testFleet])
	for i, record := range failed {
		if record["domain"] != testFleet {
			t.Fatalf("record %d = %#v, want it keyed on the fleet", i, record)
		}
		if !strings.Contains(record["text"].(string), "TICK FAILED") {
			t.Fatalf("record %d text = %q, want the failure render", i, record["text"])
		}
		report, _ := record["report"].(map[string]any)
		if report["tick_failed"] != true {
			t.Fatalf("record %d report = %#v, want tick_failed true", i, report)
		}
	}
	if strings.Contains(stream[0]["text"].(string), "TICK FAILED") {
		t.Fatalf("the clean service's record carries a failure: %#v", stream[0])
	}
	var printed []any
	for _, doc := range f.rec.printed {
		printed = append(printed, doc.payload)
	}
	assertStreamNestsThePrintedDocument(t, f, testFleet, printed)
	// The last one is RenderFailure's output verbatim, not merely something
	// with "TICK FAILED" in it — the render is core's and must be used as-is.
	if last := failed[len(failed)-1]["text"]; last != wantText {
		t.Fatalf("the last text =\n%q\nwant RenderFailure's own\n%q", last, wantText)
	}
}

// TestServeKillsAProcessNoFleetOfWhichEverWorked: the process-level fail-fast
// keeps its meaning: a conductor that never got a single fleet through is
// unstartable, and spinning loudly forever reconciling nothing is the outcome
// it exists to prevent.
//
// The fatal service still owes its watchers a document: recordFailure returns
// the error, and the third stream record is still written. serve.go's
// fatal-path note carries the reasoning; asserting the third record here is
// what pins it.
//
// Mutants killed: dropping the `!c.anySuccess` half (which would take a
// three-times-flapping fleet down in a supervisor that is reconciling others),
// dropping the fail-fast entirely, and returning the fatal error BEFORE the
// fan-out.
func TestServeKillsAProcessNoFleetOfWhichEverWorked(t *testing.T) {
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{FreeSlots: 1})
	f.failing[testFleet] = true

	for i := range 2 {
		if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
			t.Fatalf("failure %d died early: %v", i+1, err)
		}
	}
	err := f.c.serve(serveReg(testFleet, testTab), nil, nil)
	if err == nil {
		t.Fatal("a conductor no fleet of which ever worked survived its third failure")
	}
	if err.Error() != testFleet+" tick exploded" {
		t.Fatalf("serve returned %q, want the tick's own error re-raised", err)
	}
	// The dying service still published: a follower cannot observe a failure
	// that was never written down, least of all the last one.
	if got := len(serveStream(t, f.c.StateDir, testFleet)); got != 3 {
		t.Fatalf("the fleet's stream holds %d records, want the third — the fatal one — too", got)
	}

	// The same three failures AFTER one success are survivable, every time.
	g := newServeFixture(t)
	g.dictateReport(scheduler.TickReport{FreeSlots: 1})
	if err := g.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("the clean service: %v", err)
	}
	g.failing[testFleet] = true
	for i := range 3 {
		if err := g.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
			t.Fatalf("failure %d after a success was fatal: %v", i+1, err)
		}
	}
	if !g.c.healths[testFleet].EverSucceeded {
		t.Fatal("EverSucceeded did not latch through the failures")
	}
}

// TestServeNotesTheFailureDetailOnceAnEpisodeOpens pins the stderr half of a
// failing service: the traceback goes out once per EPISODE, never once per
// failing tick, and never onto stdout.
//
// Mutant killed: notifying on every failure, which is the shape health's
// once-per-episode rule exists to prevent and which no stream or journal
// assertion above would catch.
func TestServeNotesTheFailureDetailOnceAnEpisodeOpens(t *testing.T) {
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{FreeSlots: 1})
	// One success first: the fail-fast returns before the notify, so a
	// conductor that never worked would never reach the line under test.
	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("the clean service: %v", err)
	}
	f.failing[testFleet] = true
	for range 3 {
		if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
			t.Fatalf("serve: %v", err)
		}
	}

	var detail []string
	for _, note := range f.rec.notes {
		if strings.Contains(note, testFleet+" tick exploded") {
			detail = append(detail, note)
		}
	}
	if len(detail) != 1 {
		t.Fatalf("notes carrying the failure detail = %#v, want exactly one for the episode", detail)
	}
	for _, doc := range f.rec.printed {
		if strings.Contains(doc.text, testFleet+" tick exploded") && !strings.Contains(doc.text, "TICK FAILED") {
			t.Fatalf("the failure detail reached stdout: %q", doc.text)
		}
	}
}

// TestServeNotesARecoveryOnStderrAndNotOnStdout pins the recovery line: a
// recovering tick is a SUCCESSFUL tick and must look exactly like any other on
// the stream that carries one document per service.
//
// Mutant killed: emitting the recovery through Seams.Emit — which would put a
// second document on stdout for one service and break the invariant every
// follower's reader depends on — and the message's own wording, which is
// operator-facing.
func TestServeNotesARecoveryOnStderrAndNotOnStdout(t *testing.T) {
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{FreeSlots: 1})
	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("the clean service: %v", err)
	}
	f.failing[testFleet] = true
	for range 2 {
		if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
			t.Fatalf("a failing service: %v", err)
		}
	}
	delete(f.failing, testFleet)
	// An episode closes after RecoveryTickLimit clean ticks in a row, not at
	// the first one.
	for i := range 3 {
		if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
			t.Fatalf("recovery service %d: %v", i+1, err)
		}
	}

	want := "ticks recovered after 2 failed tick(s)"
	found := 0
	for _, note := range f.rec.notes {
		if note == want {
			found++
		}
	}
	if found != 1 {
		t.Fatalf("notes = %#v, want exactly one %q", f.rec.notes, want)
	}
	if len(f.rec.printed) != 6 {
		t.Fatalf("printed %d documents for 6 services, want one each — a recovery adds none",
			len(f.rec.printed))
	}
	for _, doc := range f.rec.printed {
		if strings.Contains(doc.text, "recovered") {
			t.Fatalf("the recovery line reached stdout: %q", doc.text)
		}
	}
	if f.c.ExitCode() != 0 {
		t.Fatal("ExitCode stayed 1 after the domain's last service returned")
	}
}

// TestServeNotesAnAppendFailureAndStillPrints is the fan-out's own failure
// mode: losing the stream must never cost the fleet a reconcile, and must not
// cost this process's stdout either.
//
// The stream is made unwritable by putting a FILE where the domain's registry
// directory belongs, so AppendReport's MkdirAll fails.
//
// Mutant killed: returning from fanOut on an append error, which would take
// stdout down with the stream — and swallowing the append error silently,
// which would leave an operator with no evidence the followers went blind.
func TestServeNotesAnAppendFailureAndStillPrints(t *testing.T) {
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{FreeSlots: 1})

	registry := fleets.RegistryDir(f.c.StateDir)
	if err := os.MkdirAll(registry, 0o755); err != nil {
		t.Fatalf("make registry dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(registry, testFleet), []byte("not a directory"), 0o600); err != nil {
		t.Fatalf("block the fleet's stream: %v", err)
	}

	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("an unwritable stream cost the fleet its reconcile: %v", err)
	}
	if !serveNoted(f, "could not append "+testFleet+" report:") {
		t.Fatalf("notes = %#v, want the append failure named", f.rec.notes)
	}
	if len(f.rec.printed) != 1 || f.rec.printed[0].text != "report:"+testFleet {
		t.Fatalf("printed = %#v, want the document stdout is still owed", f.rec.printed)
	}
}

// -- the compactor -----------------------------------------------------------

// TestServeKeepsOneCompactorAcrossServicesOnTheSamePane: built once and REUSED,
// not rebuilt per service.
//
// A Compactor carries state between ticks — its accumulated closed-bead set,
// its token estimate, its cooldown clock — so a conductor that built a fresh
// one every service would reset all of it every rotation and the supervisor
// pane would never be reset at all. Asserting `ticks == 1` after a single
// service is true of a rebuilt compactor as well as a reused one, which is why
// this drives three and reads w.compactorAttempts as well as w.compactors.
func TestServeKeepsOneCompactorAcrossServicesOnTheSamePane(t *testing.T) {
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{FreeSlots: 1})
	pane := "terminal_1"

	for i := range 3 {
		if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
			t.Fatalf("service %d: %v", i+1, err)
		}
	}

	built := f.compactors[testFleet]
	if len(built) != 1 {
		t.Fatalf("MakeCompactor built %d compactors for one pane, want 1", len(built))
	}
	if built[0].homePaneID != pane || built[0].ticks != 3 {
		t.Fatalf("compactor = %+v, want the home pane's, acted on three times", built[0])
	}
	if got := f.compactorAttempts; !reflect.DeepEqual(got, []string{testFleet}) {
		t.Fatalf("MakeCompactor was asked %v times, want exactly once", got)
	}
}

// TestServeRebuildsAndEvictsTheCompactorWhenTheFleetMovesPane, through the
// route that is publicly visible: a re-attach lands on a NEW pane id (zellij
// never reissues one), and the entry must be REPLACED rather than left beside
// the new one.
//
// Mutant killed: keeping the first compactor and ignoring the pane change —
// which silently carries a closed terminal's accumulated state, and its nonce,
// into whatever comes next. The old compactor's ticks freezing is what says
// "evicted" rather than merely "not preferred".
func TestServeRebuildsAndEvictsTheCompactorWhenTheFleetMovesPane(t *testing.T) {
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{FreeSlots: 1})
	first, second := "terminal_1", "terminal_2"

	for range 2 {
		if err := f.c.serve(serveReg(testFleet, testTab), &first, nil); err != nil {
			t.Fatalf("serving on the first pane: %v", err)
		}
	}
	for range 2 {
		if err := f.c.serve(serveReg(testFleet, testTab), &second, nil); err != nil {
			t.Fatalf("serving on the second pane: %v", err)
		}
	}

	built := f.compactors[testFleet]
	if len(built) != 2 {
		t.Fatalf("MakeCompactor built %d compactors across two panes, want 2", len(built))
	}
	if built[0].homePaneID != first || built[1].homePaneID != second {
		t.Fatalf("compactors were built for %q and %q, want %q then %q",
			built[0].homePaneID, built[1].homePaneID, first, second)
	}
	if built[0].ticks != 2 {
		t.Fatalf("the evicted compactor acted %d times, want the 2 from before the move", built[0].ticks)
	}
	if built[1].ticks != 2 {
		t.Fatalf("the new compactor acted %d times, want 2", built[1].ticks)
	}
	if held := f.c.compactors[testFleet]; held.paneID != second || held.compactor != built[1] {
		t.Fatalf("the conductor holds %+v, want the second pane's compactor and nothing else", held)
	}
}

// TestServeSurvivesACompactorThatRefusesToBuild is Seams.MakeCompactor's
// specified error path: a pane can go between the
// snapshot and the build, and a supervisor terminal that will not clear is not
// a reason to stop reconciling.
//
// The swallow and the record together, again: the service still returns its
// spawn count and still published, AND the refusal is on stderr, AND nothing
// was cached for the refused domain, so the NEXT service asks again. A row
// asserting only the return value would pass with the refusal silently lost —
// and would also pass with a nil compactor cached, which the second service
// here would panic on.
//
// The note names the registration's domain.
func TestServeSurvivesACompactorThatRefusesToBuild(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	refusal := errors.New("that pane is gone")
	f := newServeFixtureWith(t, cfg, worldCompactorFails(testFleet, refusal))
	f.dictateReport(scheduler.TickReport{FreeSlots: 1, Actions: []scheduler.Action{
		{Kind: scheduler.SpawnedKind, RunID: "tevel-a1"},
	}})
	pane := "terminal_1"

	for i := range 2 {
		if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
			t.Fatalf("service %d: a refused compactor failed the rotation: %v", i+1, err)
		}
	}

	if len(f.rec.printed) != 2 {
		t.Fatalf("printed %d documents, want one per service — the fleet is still served", len(f.rec.printed))
	}
	want := fmt.Sprintf("%s: home-pane reset unavailable: %v", testFleet, refusal)
	notes := 0
	for _, note := range f.rec.notes {
		if note == want {
			notes++
		}
	}
	if notes != 2 {
		t.Fatalf("notes = %#v, want %q once per service", f.rec.notes, want)
	}
	if got := f.compactorAttempts; !reflect.DeepEqual(got, []string{testFleet, testFleet}) {
		t.Fatalf("MakeCompactor attempts = %v, want one per service", got)
	}
	if len(f.compactors[testFleet]) != 0 {
		t.Fatalf("a refused build was recorded as a compactor: %#v", f.compactors)
	}
	if len(f.c.compactors) != 0 {
		t.Fatalf("the conductor cached %#v for a refused build", f.c.compactors)
	}
}

// TestServeKeysTheFleetByItsRegistrationAndStampsNoOwnershipDomain pins which
// of the two names each of serve's destinations gets. The single fleet owns
// every run and stamps none, so its ownership domain is empty while the
// registration's own domain still names its stream and its health episode.
//
// Mutants killed: journalling the episode under the registration domain (which
// would make a hand-run tick close an episode it cannot see) and fanning out
// to the ownership domain's stream (which would send a follower's documents to
// a stream it is not tailing).
//
// TWO failing services, not one, and that is load-bearing: the health tracker
// is READ under one name and WRITTEN under another, and a single failure never
// accumulates, so a read keyed on the ownership domain would hand every
// service a fresh episode and stay invisible.
// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Drains mode has a single fleet
func TestServeKeysTheFleetByItsRegistrationAndStampsNoOwnershipDomain(t *testing.T) {
	cfg := newTestConfig(t, filepath.Join(t.TempDir(), "repo"))
	f := newServeFixtureWith(t, cfg)
	f.dictateReport(scheduler.TickReport{FreeSlots: 1})
	pane := "terminal_1"

	if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
		t.Fatalf("the clean service: %v", err)
	}
	f.failing[testFleet] = true
	for i := range 2 {
		if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
			t.Fatalf("failing service %d: %v", i+1, err)
		}
	}

	if got, ok := f.c.owners[testFleet]; !ok || got != "" {
		t.Fatalf("owners[fleet] = %q (present %v), want the empty ownership domain", got, ok)
	}
	if got := f.c.HealthyOwners(); len(got) != 0 {
		t.Fatalf("HealthyOwners = %v after the fleet's last service threw, want none", got)
	}
	failures := schedulerEvents(t, f.store, events.SchedulerTickFailed)
	if len(failures) != 1 || failures[0]["domain"] != "" {
		t.Fatalf("tick_failed records = %#v, want one journalled with no domain", failures)
	}
	if got := f.compactorAttempts; !reflect.DeepEqual(got, []string{testFleet}) {
		t.Fatalf("MakeCompactor attempts = %v, want one, for the fleet", got)
	}
	// The stream is the REGISTRATION's: that is the one a follower of this
	// registration tails.
	if got := len(serveStream(t, f.c.StateDir, testFleet)); got != 3 {
		t.Fatalf("the fleet's stream holds %d records, want one per service", got)
	}
	// And the health tracker is keyed on the registration, not the owner.
	tracker, tracked := f.c.healths[testFleet]
	if !tracked {
		t.Fatalf("healths = %#v, want the fleet's own tracker", f.c.healths)
	}
	// Read under the same name it is written under: the episode ACCUMULATES.
	if tracker.Failures != 2 {
		t.Fatalf("the fleet's TickHealth = %+v, want both failures on ONE episode", tracker)
	}
	if _, leaked := f.c.healths[""]; leaked {
		t.Fatal("a health tracker was created under the empty ownership domain")
	}
}

// serveSpeakingCompactor is a Compactor that answers with a fixed outcome and
// records the reports it was handed.
//
// The harness's own fakeCompactor always answers nil — right for the lifecycle
// rows above, and unable to express the one thing this row is about. It is
// bound onto the CONDUCTOR's own Seams rather than the world's, so the harness
// stays untouched and every other row keeps the fake it was written against.
type serveSpeakingCompactor struct {
	outcome *compact.Outcome
	seen    []*scheduler.TickReport
}

func (s *serveSpeakingCompactor) AfterTick(report *scheduler.TickReport) *compact.Outcome {
	s.seen = append(s.seen, report)
	return s.outcome
}

// AlertHumanGated is the extended interface's second method; this row is
// about AfterTick only, so the alert does nothing.
func (s *serveSpeakingCompactor) AlertHumanGated(_ *scheduler.TickReport) *compact.AlertOutcome {
	return nil
}

// TestServeActsOnACompactorsOutcomeThroughStderr pins the last two lines of
// the compaction path: the compactor is handed THIS tick's report, and an
// outcome that says something says it on stderr, in the outcome's own words.
//
// Mutants killed: dropping the Describe call — the only way a supervisor
// pane's reset, or its refusal to reset, is ever reported — and notifying on a
// nil outcome, which would put a bare line on stderr every quiet tick.
func TestServeActsOnACompactorsOutcomeThroughStderr(t *testing.T) {
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{FreeSlots: 4})
	pane := "terminal_1"
	quiet := &serveSpeakingCompactor{}
	f.c.Seams.MakeCompactor = func(_ config.Config, _ *store.Store, _, _ string) (Compactor, error) {
		return quiet, nil
	}

	if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
		t.Fatalf("the first service: %v", err)
	}
	if len(f.rec.notes) != 0 {
		t.Fatalf("notes = %#v, want silence for an outcome of nil", f.rec.notes)
	}
	if len(quiet.seen) != 1 || quiet.seen[0] == nil || quiet.seen[0].FreeSlots != 4 {
		t.Fatalf("the compactor saw %#v, want this tick's own report", quiet.seen)
	}

	quiet.outcome = &compact.Outcome{Reason: "prompts changed", Sent: true, Closed: []string{"tevel-a1"}}
	if err := f.c.serve(serveReg(testFleet, testTab), &pane, nil); err != nil {
		t.Fatalf("the second service: %v", err)
	}
	if !reflect.DeepEqual(f.rec.notes, []string{quiet.outcome.Describe()}) {
		t.Fatalf("notes = %#v, want the outcome's own description %q",
			f.rec.notes, quiet.outcome.Describe())
	}
}

// TestServeTreatsAnUnreadableBoardAsAnEpisodeStillOpen pins the one word the
// spec argues for: "cannot read" is NOT evidence that the episode closed, so
// the episode-open flag handed to health.RecordFailure is nil rather than
// false when the board will not load.
//
// The two answers are indistinguishable while the board reads, which is why
// every other failure row here would pass with the wrong one. They part
// exactly here: with nil, the second failure is suppressed and the episode
// keeps counting; with false, RecordFailure reads "the episode closed", resets
// the episode's counters and writes a SECOND scheduler.tick_failed — one per
// failing tick for as long as the board stays unreadable, which is the
// per-tick journal growth health's once-per-episode rule exists to prevent.
//
// The board is broken by denying READ on the runs directory while leaving it
// traversable, so store.LoadBoard's DiscoverRunIDs fails while the journal
// this same service writes stays reachable by name.
func TestServeTreatsAnUnreadableBoardAsAnEpisodeStillOpen(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("running as root: an unreadable directory is still readable by root")
	}
	f := newServeFixture(t)
	f.dictateReport(scheduler.TickReport{FreeSlots: 1})
	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("the clean service: %v", err)
	}
	f.failing[testFleet] = true
	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("the first failing service: %v", err)
	}

	runs := f.config.RunsDir()
	if err := os.Chmod(runs, 0o111); err != nil {
		t.Fatalf("deny read on %s: %v", runs, err)
	}
	t.Cleanup(func() { _ = os.Chmod(runs, 0o755) })
	if _, err := f.store.LoadBoard(); err == nil {
		t.Fatal("the board still loads; this row needs it unreadable")
	}

	if err := f.c.serve(serveReg(testFleet, testTab), nil, nil); err != nil {
		t.Fatalf("an unreadable board cost the fleet its reconcile: %v", err)
	}

	if got := f.c.healths[testFleet]; got.Failures != 2 {
		t.Fatalf("the fleet's TickHealth = %+v, want the episode still counting both failures", got)
	}
	if err := os.Chmod(runs, 0o755); err != nil {
		t.Fatalf("restore %s: %v", runs, err)
	}
	failures := schedulerEvents(t, f.store, events.SchedulerTickFailed)
	if len(failures) != 1 {
		t.Fatalf("scheduler.tick_failed records = %#v, want the episode's single one", failures)
	}
}
