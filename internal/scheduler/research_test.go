// The research pass of phase 11 (research.go): a pending research request is
// admitted as a workflow=research run ahead of selection, sharing the tick's
// spawn budget, re-checked against a fresh tracker read, and withdrawn or
// held with a reason otherwise. Every row drives real ticks against
// beads.Fake and the multiplexer fake — never a bare zellij action.
package scheduler

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/pressure"
)

// researchBead is the needs-spec bead every row requests Research for.
const researchBead = "tevel-r1"

// researchCommand is the [worker] research_command the research worlds bind:
// every placeholder WorkerArgv expands, so the argv shows each one landed.
var researchCommand = []string{"pi", "/research {bead}", "{grants}"}

// withResearchCommand binds [worker] research_command.
func withResearchCommand() worldOption {
	return worldConfig(func(c *config.Config) { c.Worker.ResearchCommand = researchCommand })
}

// needsSpecBead is the record `bd show` returns for a bead Research may be
// requested for: needs-spec plus this fleet's domain label, and whatever
// extra labels a row adds. Deliberately no `auto` — Research is a person's
// explicit ask, not the backlog's opt-in.
func needsSpecBead(id, title, domain string, extra ...any) beads.Record {
	labels := append([]any{"needs-spec", "domain:" + domain}, extra...)
	return beads.Bead(id, title, beads.WithLabels(labels))
}

// researchNeedsSpecBead is the record `bd show` returns for a bead Research
// may be requested for in drains mode: needs-spec and whatever extra labels a
// row adds. One fleet serves every request, so no domain label is needed to be
// eligible, and no admission label either — Research is a person's explicit
// ask, exempt from drain membership.
func researchNeedsSpecBead(id, title string, extra ...any) beads.Record {
	return beads.Bead(id, title, beads.WithLabels(append([]any{"needs-spec"}, extra...)))
}

// requestResearch journals a console research request on the scheduler's own
// run, as the console does.
func (w *world) requestResearch(bead, title, domain string) {
	w.t.Helper()
	w.record(config.SchedulerRunID, events.ResearchRequested, map[string]any{
		events.ResearchBeadKey:        bead,
		events.ResearchTitleKey:       title,
		events.ResearchDomainKey:      domain,
		events.ResearchRequestedByKey: "aaron",
	}, events.ActorHuman)
}

// pendingResearch is the beads with a pending request, in journal order.
func (w *world) pendingResearch() []string {
	w.t.Helper()
	board, err := w.Store.LoadBoard()
	if err != nil {
		w.t.Fatalf("LoadBoard: %v", err)
	}
	out := []string{}
	for _, request := range board.ResearchRequests {
		out = append(out, request.Bead)
	}
	return out
}

// schedulerEvents is the scheduler journal's records of kind.
func (w *world) schedulerEvents(kind string) []events.Event {
	w.t.Helper()
	var out []events.Event
	for _, record := range w.journal(config.SchedulerRunID) {
		if record.Event == kind {
			out = append(out, record)
		}
	}
	return out
}

// researchDrainsWorld is the anchored drains-mode world with research_command
// bound and one pending request for researchBead, which carries no domain label.
func researchDrainsWorld(t *testing.T, opts ...worldOption) *world {
	t.Helper()
	w := newDrainsWorld(t, append([]worldOption{withResearchCommand()}, opts...)...)
	w.Beads.Records[researchBead] = researchNeedsSpecBead(researchBead, "Plan the thing")
	w.requestResearch(researchBead, "Plan the thing", worldDomain)
	return w
}

// researchWorld is the anchored world with research_command bound and one
// pending request for researchBead in the fleet's own domain. LEGACY (selection
// by label): kept for the suites outside this file; the rows here use
// researchDrainsWorld.
func researchWorld(t *testing.T, opts ...worldOption) *world {
	t.Helper()
	w := newWorld(t, append([]worldOption{withResearchCommand(), worldDrains()}, opts...)...)
	w.Beads.Records[researchBead] = needsSpecBead(researchBead, "Plan the thing", worldDomain)
	w.requestResearch(researchBead, "Plan the thing", worldDomain)
	return w
}

// assertHeldPending pins that the request survived the tick untouched: still
// pending, the bead never claimed, nothing dispatched or withdrawn.
func assertHeldPending(t *testing.T, w *world) {
	t.Helper()
	if got := w.pendingResearch(); !reflect.DeepEqual(got, []string{researchBead}) {
		t.Errorf("pending = %v, want [%s] still pending", got, researchBead)
	}
	if slices.Contains(w.Beads.Claimed, researchBead) {
		t.Errorf("claimed = %v, want %s unclaimed", w.Beads.Claimed, researchBead)
	}
	if got := w.schedulerEvents(events.ResearchDispatched); len(got) != 0 {
		t.Errorf("research.dispatched = %v, want none", got)
	}
	if got := w.schedulerEvents(events.ResearchWithdrawn); len(got) != 0 {
		t.Errorf("research.withdrawn = %v, want none", got)
	}
}

// rejectionFor is the reason of the report's rejection row for bead, or "".
func rejectionFor(report TickReport, bead string) string {
	for _, row := range report.Rejections {
		if row["bead"] == bead {
			return row["reason"]
		}
	}
	return ""
}

// argvTail is the last n elements of argv.
func argvTail(argv []string, n int) []string { return argv[max(0, len(argv)-n):] }

// -- dispatch order ----------------------------------------------------------

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Research requests are admitted first
func TestTickDispatchesAPendingResearchRequestFirst(t *testing.T) {
	w := researchDrainsWorld(t)
	w.ready(drainBead("tevel-a1", "one"), drainBead("tevel-b2", "two"))

	report := w.tick()

	if want := []string{researchBead, "tevel-a1"}; !reflect.DeepEqual(w.Beads.Claimed, want) {
		t.Fatalf("claimed = %v, want %v — the research pane first, then selection with the one slot left",
			w.Beads.Claimed, want)
	}
	if len(w.Zellij.Spawns) != 2 {
		t.Fatalf("spawns = %d, want 2", len(w.Zellij.Spawns))
	}
	research := w.Zellij.Spawns[0].Argv
	if !argvContainsWord(research, "worker") {
		t.Errorf("research argv %v does not run the worker subcommand", research)
	}
	if want := []string{"pi", "/research " + researchBead, config.ResearchGrantsSentence}; !reflect.DeepEqual(argvTail(research, 3), want) {
		t.Errorf("research argv tail = %q, want %q", argvTail(research, 3), want)
	}
	if want := []string{"pi", "/build tevel-a1"}; !reflect.DeepEqual(argvTail(w.Zellij.Spawns[1].Argv, 2), want) {
		t.Errorf("build argv tail = %q, want %q (build keeps today's argv)", argvTail(w.Zellij.Spawns[1].Argv, 2), want)
	}

	run := w.run(researchBead)
	if !run.IsResearch() || run.Title != "research: Plan the thing" {
		t.Errorf("run workflow=%q title=%q, want research and the research-prefixed title", run.Workflow, run.Title)
	}
	claimed := findEvent(w.journal(researchBead), events.RunClaimed)
	if claimed == nil || claimed.Data[events.RunClaimedWorkflowKey] != events.WorkflowResearch ||
		claimed.Data["title"] != "research: Plan the thing" {
		t.Errorf("run.claimed = %+v, want workflow research and the prefixed title", claimed)
	}
	if build := findEvent(w.journal("tevel-a1"), events.RunClaimed); build == nil {
		t.Errorf("tevel-a1 has no run.claimed")
	} else if _, has := build.Data[events.RunClaimedWorkflowKey]; has {
		t.Errorf("a build claim carries %q: %v — build claims are unchanged", events.RunClaimedWorkflowKey, build.Data)
	}

	dispatched := w.schedulerEvents(events.ResearchDispatched)
	want := map[string]any{"bead": researchBead, "run": researchBead, "domain": worldDomain}
	if len(dispatched) != 1 || !reflect.DeepEqual(dispatched[0].Data, want) {
		t.Errorf("research.dispatched = %v, want one with %v", dispatched, want)
	}
	if got := w.pendingResearch(); len(got) != 0 {
		t.Errorf("pending = %v, want the dispatched request removed", got)
	}
	var detail string
	for _, action := range report.Actions {
		if action.Kind == ResearchDispatchedKind && action.RunID == researchBead {
			detail = action.Detail
		}
	}
	if paneID := paneOrEmpty(run.PaneID); detail != "pane "+paneID+" (research)" {
		t.Errorf("research-dispatched detail = %q, want %q", detail, "pane "+paneID+" (research)")
	}
	if countActions(report, SpawnedKind) != 2 {
		t.Errorf("spawned actions = %d, want 2 — a research pane counts as a spawn", countActions(report, SpawnedKind))
	}
	panes := w.paneTitles(worldSlavesTab)
	if !strings.Contains(panes, "research: Plan the thing") {
		t.Errorf("pane titles = %q, want the research pane named for its prefixed title", panes)
	}
}

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Research requests are admitted first
func TestTickResearchDispatchIgnoresNeedsSpecAndDrain(t *testing.T) {
	w := researchDrainsWorld(t)
	// An active drain on an epic the research bead is not under: selection
	// is confined to the drain, the research pass is not.
	w.drain("tevel-e9", false)
	w.Beads.ChildrenByParent["tevel-e9"] = []beads.Record{drainBead("tevel-c3", "in the drain")}
	// Controls offered to selection: the same needs-spec bead, which
	// selection refuses, an ordinary bead outside the drain, which the drain
	// refuses, and the drain's own member, which takes the slot left over.
	w.Beads.ReadyBeads = []beads.Record{
		researchNeedsSpecBead(researchBead, "Plan the thing"),
		drainBead("tevel-o5", "outside the drain"),
		drainBead("tevel-c3", "in the drain"),
	}
	w.Beads.ChildrenByParent["tevel-e9"] = append(w.Beads.ChildrenByParent["tevel-e9"],
		researchNeedsSpecBead("tevel-n2", "needs spec in the drain"))

	report := w.tick()

	if len(report.Focuses) != 1 {
		t.Fatalf("report.Focuses = %v, want the drain active", report.Focuses)
	}
	if want := []string{researchBead, "tevel-c3"}; !reflect.DeepEqual(w.Beads.Claimed, want) {
		t.Errorf("claimed = %v, want %v: the research bead dispatched under the drain with needs-spec on "+
			"it, then the drain admitting only its own member", w.Beads.Claimed, want)
	}
	if !w.run(researchBead).IsResearch() {
		t.Errorf("the run is not a research run")
	}
}

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Research requests stay bounded
func TestTickResearchDispatchConsumesTheSpawnBudget(t *testing.T) {
	ready := func(w *world) {
		w.ready(drainBead("tevel-a1", "one"), drainBead("tevel-b2", "two"))
	}

	t.Run("positive control: no pending request spawns what it spawns today", func(t *testing.T) {
		w := newDrainsWorld(t, withResearchCommand())
		ready(w)
		report := w.tick()
		if want := []string{"tevel-a1", "tevel-b2"}; !reflect.DeepEqual(w.Beads.Claimed, want) {
			t.Errorf("claimed = %v, want %v", w.Beads.Claimed, want)
		}
		if hasAction(report, ResearchDispatchedKind) || hasAction(report, ResearchWithdrawnKind) {
			t.Errorf("a research action with nothing pending: %v", report.Actions)
		}
		if len(w.schedulerEvents(events.ResearchDispatched)) != 0 {
			t.Errorf("research.dispatched journaled with nothing pending")
		}
	})

	t.Run("one unit of max_spawns_per_tick", func(t *testing.T) {
		w := researchDrainsWorld(t, worldConfig(func(c *config.Config) { c.Guardrails.MaxSpawnsPerTick = 1 }))
		ready(w)
		w.tick()
		if !reflect.DeepEqual(w.Beads.Claimed, []string{researchBead}) {
			t.Errorf("claimed = %v, want only %s — the ramp is shared", w.Beads.Claimed, researchBead)
		}
	})

	t.Run("one free slot", func(t *testing.T) {
		w := researchDrainsWorld(t, worldConfig(func(c *config.Config) { c.Zellij.MaxPanes = 1 }))
		ready(w)
		w.tick()
		if !reflect.DeepEqual(w.Beads.Claimed, []string{researchBead}) {
			t.Errorf("claimed = %v, want only %s — the free slots are shared", w.Beads.Claimed, researchBead)
		}
	})
}

// -- withdrawal --------------------------------------------------------------

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Research requests are re-checked at dispatch
func TestTickWithdrawsAnIneligibleResearchRequest(t *testing.T) {
	cases := []struct {
		name   string
		setup  func(w *world)
		reason string
	}{
		{"closed", func(w *world) { w.Beads.Statuses[researchBead] = beads.StatusClosed },
			`is not open or blocked (status "closed")`},
		{"in_progress", func(w *world) { w.Beads.Statuses[researchBead] = beads.StatusInProgress },
			`is not open or blocked (status "in_progress")`},
		{"unlabelled", func(w *world) {
			w.Beads.Records[researchBead] = beads.Bead(researchBead, "Plan the thing",
				beads.WithLabels([]any{}))
		}, "does not carry needs-spec"},
		{"already running", func(w *world) {
			w.record(researchBead, events.RunClaimed,
				map[string]any{"bead": researchBead, "domain": "infra"}, events.ActorScheduler)
			w.record(researchBead, events.RunSpawned,
				map[string]any{"pane_id": "terminal_9"}, events.ActorScheduler)
		}, "already has a run"},
		{"already researched", func(w *world) { w.Beads.ResearchRoots[researchBead] = "tevel-mol-zz1" },
			"already has a Research root"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := researchDrainsWorld(t)
			tc.setup(w)
			w.ready(drainBead("tevel-a1", "one"))

			report := w.tick()

			withdrawn := w.schedulerEvents(events.ResearchWithdrawn)
			want := map[string]any{"bead": researchBead, "domain": worldDomain, "reason": tc.reason}
			if len(withdrawn) != 1 || !reflect.DeepEqual(withdrawn[0].Data, want) {
				t.Fatalf("research.withdrawn = %v, want one with %v", withdrawn, want)
			}
			var detail string
			for _, action := range report.Actions {
				if action.Kind == ResearchWithdrawnKind && action.RunID == researchBead {
					detail = action.Detail
				}
			}
			if detail != tc.reason {
				t.Errorf("research-withdrawn detail = %q, want %q", detail, tc.reason)
			}
			if got := w.pendingResearch(); len(got) != 0 {
				t.Errorf("pending = %v, want the withdrawn request removed", got)
			}
			if slices.Contains(w.Beads.Claimed, researchBead) {
				t.Errorf("claimed = %v, want %s never claimed", w.Beads.Claimed, researchBead)
			}
			if len(w.schedulerEvents(events.ResearchDispatched)) != 0 {
				t.Errorf("a withdrawn request was dispatched")
			}
			// A withdrawal costs the budget nothing.
			if !slices.Contains(w.Beads.Claimed, "tevel-a1") {
				t.Errorf("claimed = %v, want tevel-a1 still spawned", w.Beads.Claimed)
			}
		})
	}
}

// -- holds -------------------------------------------------------------------

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Research command unset
func TestTickResearchCommandUnsetKeepsTheRequest(t *testing.T) {
	w := researchDrainsWorld(t, worldConfig(func(c *config.Config) { c.Worker.ResearchCommand = nil }))
	w.requestResearch("tevel-r2", "second", worldDomain)
	w.Beads.Records["tevel-r2"] = researchNeedsSpecBead("tevel-r2", "second")
	w.ready(drainBead("tevel-a1", "one"))

	report := w.tick()

	n := 0
	for _, e := range report.Errors {
		if strings.Contains(e, "research_command is unset") {
			n++
		}
	}
	if n != 1 {
		t.Errorf("research_command errors = %d, want exactly one per tick: %v", n, report.Errors)
	}
	if got := w.pendingResearch(); !reflect.DeepEqual(got, []string{researchBead, "tevel-r2"}) {
		t.Errorf("pending = %v, want both requests kept", got)
	}
	if !reflect.DeepEqual(w.Beads.Claimed, []string{"tevel-a1"}) {
		t.Errorf("claimed = %v, want only the build bead", w.Beads.Claimed)
	}
}

func TestTickReportsUnsetResearchCommandEvenWhenAdmissionIsBlocked(t *testing.T) {
	for _, tc := range []struct {
		name       string
		setup      func(*world)
		zeroBudget bool
	}{
		{"worker command unset", func(w *world) { w.S.Config.Worker.Command = nil }, false},
		{"zero spawn budget", func(*world) {}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := researchDrainsWorld(t, worldConfig(func(c *config.Config) { c.Worker.ResearchCommand = nil }))
			tc.setup(w)
			var report TickReport
			if tc.zeroBudget {
				zero := 0
				report = w.tickAs(nil, &zero)
			} else {
				report = w.tick()
			}
			n := 0
			for _, e := range report.Errors {
				if strings.Contains(e, "research_command is unset") {
					n++
				}
			}
			if n != 1 {
				t.Errorf("research_command errors = %d, want one: %v", n, report.Errors)
			}
			assertHeldPending(t, w)
			if len(w.Zellij.Spawns) != 0 {
				t.Errorf("spawns = %v, want none", w.Zellij.Spawns)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Research requests stay bounded
func TestTickResearchRequestHeldByThrottleBudget(t *testing.T) {
	w := researchDrainsWorld(t)
	zero := 0

	report := w.tickAs(nil, &zero)

	assertHeldPending(t, w)
	if hasAction(report, SpawnedKind) {
		t.Errorf("spawned under a zero budget: %v", report.Actions)
	}
	// Control: the budget lifted, the same request dispatches.
	one := 1
	w.tickAs(nil, &one)
	if !reflect.DeepEqual(w.Beads.Claimed, []string{researchBead}) {
		t.Errorf("control: claimed = %v, want %s once the budget allows", w.Beads.Claimed, researchBead)
	}
}

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Research requests stay bounded
func TestTickResearchRequestHeldByNeverUnattendedAndGuardrails(t *testing.T) {
	cases := []struct {
		name   string
		opts   []worldOption
		setup  func(w *world)
		reason string
	}{
		{"never_unattended", nil, func(w *world) {
			w.Beads.Records[researchBead] = researchNeedsSpecBead(researchBead, "Plan the thing", "destructive")
		}, `guardrail: ["destructive"] may not run unattended`},
		{"control-character label", nil, func(w *world) {
			w.Beads.Records[researchBead] = researchNeedsSpecBead(researchBead, "Plan the thing", "odd\x07")
		}, "carry a control character"},
		{"memory pressure", []worldOption{admissionThresholds(1024, 0)}, func(w *world) {
			w.S.MemoryProbe = func() *pressure.Snapshot { return admissionSnapshot(512) }
		}, pressure.HoldReason(admissionSnapshot(512), 1024, 0)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w := researchDrainsWorld(t, tc.opts...)
			tc.setup(w)

			report := w.tick()

			if reason := rejectionFor(report, researchBead); !strings.Contains(reason, tc.reason) {
				t.Errorf("rejection for %s = %q, want it to contain %q (rows %v)",
					researchBead, reason, tc.reason, report.Rejections)
			}
			assertHeldPending(t, w)
		})
	}
}

// @spec-ref: openspec/specs/lotan/admission/research-and-hub/spec.md#Research requests stay bounded
func TestTickResearchRequestStaysPendingOnFailedStart(t *testing.T) {
	w := researchDrainsWorld(t)
	w.Beads.ClaimError = errs.Beadsf("bd is down")

	report := w.tick()

	if !hasError(report, researchBead+": claim failed") {
		t.Errorf("errors = %v, want start's claim failure reported", report.Errors)
	}
	if got := w.pendingResearch(); !reflect.DeepEqual(got, []string{researchBead}) {
		t.Errorf("pending = %v, want the request kept", got)
	}
	if len(w.schedulerEvents(events.ResearchDispatched)) != 0 || hasAction(report, ResearchDispatchedKind) {
		t.Errorf("a failed start journaled or reported research.dispatched")
	}
}

func TestTickResearchDispatchIgnoresParkingLabelsAndDrain(t *testing.T) {
	w := newDrainsWorld(t, worldHeadless(), withResearchCommand())
	priority := 4
	w.Beads.Records[researchBead] = beads.Bead(researchBead, "Plan the thing",
		beads.WithLabels([]any{"needs-spec", "waiting"}),
		beads.WithPriority(priority))
	w.requestResearch(researchBead, "Plan the thing", headlessDomain)
	// A drain on an epic the bead is outside of. Control: an ordinary bead in
	// the same position is not selected.
	w.drain("tevel-e9", false)
	w.Beads.ChildrenByParent["tevel-e9"] = []beads.Record{drainBead("tevel-c3", "Do a thing")}
	w.Beads.ReadyBeads = []beads.Record{drainBead("tevel-o4", "outside", beads.WithPriority(priority))}

	w.tickAs(headlessContext(), nil)

	if slices.Contains(w.Beads.Claimed, "tevel-o4") {
		t.Fatalf("fixture: the control bead outside the drain was selected")
	}
	if !slices.Contains(w.Beads.Claimed, researchBead) {
		t.Errorf("claimed = %v, want %s dispatched despite its parking label and the drain",
			w.Beads.Claimed, researchBead)
	}
}

// -- revive, handoff and argv --------------------------------------------------

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Research pane relaunch and questions
func TestReviveResearchRunKeepsResearchCommand(t *testing.T) {
	w := researchDrainsWorld(t)
	w.tick()
	lost := paneOrEmpty(w.run(researchBead).PaneID)
	spawnsBefore := len(w.Zellij.Spawns)

	w.Zellij.RemovePane(lost)
	report := w.tick()

	if !hasAction(report, "revived") {
		t.Fatalf("no revived action: %v", report.Actions)
	}
	if len(w.Zellij.Spawns) != spawnsBefore+1 {
		t.Fatalf("spawns = %d, want one more than %d", len(w.Zellij.Spawns), spawnsBefore)
	}
	argv := w.Zellij.Spawns[len(w.Zellij.Spawns)-1].Argv
	if want := []string{"pi", "/research " + researchBead, config.ResearchGrantsSentence}; !reflect.DeepEqual(argvTail(argv, 3), want) {
		t.Errorf("revived argv tail = %q, want %q", argvTail(argv, 3), want)
	}
	if run := w.run(researchBead); !run.IsResearch() {
		t.Errorf("revived run workflow = %q, want research", run.Workflow)
	}
	if len(w.schedulerEvents(events.ResearchDispatched)) != 1 {
		t.Errorf("research.dispatched journaled again on revive")
	}
}

// handOffAndOfferAgain retires runID through a forced usage-throttle handoff,
// then offers ready to `bd ready` with runID owed a resume, and returns the
// ledger.
func handOffAndOfferAgain(t *testing.T, w *world, runID string, ready beads.Record) *fakeHandoffs {
	t.Helper()
	led := w.S.Handoffs.(*fakeHandoffs)
	// Retired like any run: the pane is gone, so the lost run is forced at
	// once and its bead handed back. Removing the pane matters: one left
	// behind would be adopted as an orphan, and the bead would read as
	// already running whatever the handoff did.
	w.Zellij.RemovePane(paneOrEmpty(w.run(runID).PaneID))
	w.record(runID, events.RunLost, map[string]any{}, events.ActorScheduler)
	w.tickAs(throttleCtx(ThrottleOrders{Level: "halted", Pct: 97, GraceSeconds: 120, Halted: true,
		RequestHandoff: []HandoffTarget{{RunID: runID, BeadID: runID}}}), nil)
	if len(led.forced) != 1 || !slices.Contains(w.Beads.Released, runID) {
		t.Fatalf("forced = %v released = %v, want %s handed back like any run", led.forced, w.Beads.Released, runID)
	}
	if !hasEvent(archivedJournal(t, w, runID), events.RunArchived) {
		t.Errorf("%s was not archived", runID)
	}
	w.Beads.ReadyBeads = []beads.Record{ready}
	w.tickAs(throttleCtx(ThrottleOrders{Level: "none", ResumeFirst: []string{runID}}), nil)
	return led
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Research pane relaunch and questions
func TestThrottleHandoffOfResearchRunIsNotResumed(t *testing.T) {
	t.Run("research", func(t *testing.T) {
		w := newDrainsWorld(t, worldHeadless(), withResearchCommand())
		w.S.Handoffs = &fakeHandoffs{}
		w.Beads.Records[researchBead] = researchNeedsSpecBead(researchBead, "Plan the thing")
		w.requestResearch(researchBead, "Plan the thing", headlessDomain)
		w.tickAs(throttleCtx(ThrottleOrders{Level: "none"}), nil)
		if !w.run(researchBead).IsResearch() {
			t.Fatalf("fixture: no research run for %s", researchBead)
		}
		claimsBefore := len(w.Beads.Claimed)

		// Owed a resume, and offered by `bd ready` again under a one-bead drain:
		// selection refuses the needs-spec bead, and no request is pending, so
		// nothing resumes it.
		w.drain(researchBead, true)
		led := handOffAndOfferAgain(t, w, researchBead, researchNeedsSpecBead(researchBead, "Plan the thing"))

		if len(w.Beads.Claimed) != claimsBefore || len(led.resumed) != 0 {
			t.Errorf("claimed = %v resumed = %v, want the handed-back research bead left alone",
				w.Beads.Claimed, led.resumed)
		}
		if got := len(w.schedulerEvents(events.ResearchDispatched)); got != 1 {
			t.Errorf("research.dispatched = %d, want the original one only", got)
		}
	})

	t.Run("build (control): the same handoff is resumed", func(t *testing.T) {
		w := newDrainsWorld(t, worldHeadless(), withResearchCommand())
		w.S.Handoffs = &fakeHandoffs{}
		w.ready(drainBead("tevel-b7", "Do a thing"))
		w.tickAs(throttleCtx(ThrottleOrders{Level: "none"}), nil)
		w.Beads.ReadyBeads = nil

		led := handOffAndOfferAgain(t, w, "tevel-b7", drainBead("tevel-b7", "Do a thing"))

		if !reflect.DeepEqual(led.resumed, []string{"tevel-b7|tevel-b7"}) {
			t.Errorf("resumed = %v, want the build bead resumed — the fixture would otherwise prove nothing",
				led.resumed)
		}
	})
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Research pane launch
// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Build runs are unchanged
func TestResearchArgvExpandsPlaceholdersAndGrant(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi", "{grants}"}
	s.Config.Worker.ResearchCommand = []string{
		"pi", "{bead}", "{title}", "{worktree}", "{run_dir}", "{journal}", "{repo}", "{grants}",
	}

	argv, err := s.WorkerArgv("tevel-r1", "research: Plan", "/wt/r1", "tok", false, events.WorkflowResearch, "", "")
	if err != nil {
		t.Fatalf("WorkerArgv(research): %v", err)
	}
	want := []string{
		"pi", "tevel-r1", "research: Plan", "/wt/r1", s.Config.RunDir("tevel-r1"),
		s.Store.JournalPath("tevel-r1"), s.Config.RepoRoot, config.ResearchGrantsSentence,
	}
	if got := argvTail(argv, len(want)); !reflect.DeepEqual(got, want) {
		t.Errorf("research argv tail = %q, want %q", got, want)
	}

	// Build — the empty workflow and an explicit build alike — keeps today's
	// argv byte for byte.
	baseline, err := s.WorkerArgv("tevel-r1", "t", "/wt/r1", "tok", false, "", "", "")
	if err != nil {
		t.Fatalf("WorkerArgv(build): %v", err)
	}
	if got := argvTail(baseline, 2); !reflect.DeepEqual(got, []string{"pi", config.GrantsSentence}) {
		t.Errorf("build argv tail = %q", got)
	}
	explicit, err := s.WorkerArgv("tevel-r1", "t", "/wt/r1", "tok", false, events.WorkflowBuild, "", "")
	if err != nil || !reflect.DeepEqual(explicit, baseline) {
		t.Errorf("WorkerArgv(build) = %q, %v; want %q", explicit, err, baseline)
	}

	s.Config.Worker.ResearchCommand = nil
	if _, err := s.WorkerArgv("tevel-r1", "t", "/wt/r1", "tok", false, events.WorkflowResearch, "", ""); !errors.Is(err, errs.ErrScheduler) {
		t.Errorf("unset research_command: err = %v, want an errs-family config error", err)
	}
}

// -- several requests, the tracker failing, and the report's rows --------------

// scriptedBeads is beads.Fake with per-bead Show and Claim failures and a
// ResearchGoals failure, so one request in a pass can fail while the next
// does not. Everything else is the Fake's.
type scriptedBeads struct {
	*beads.Fake
	showErr  map[string]error
	claimErr map[string]error
	goalsErr error
}

func (b *scriptedBeads) Show(id string) (beads.Record, error) {
	if err := b.showErr[id]; err != nil {
		return beads.Record{}, err
	}
	return b.Fake.Show(id)
}

func (b *scriptedBeads) Claim(id string) error {
	if err := b.claimErr[id]; err != nil {
		return err
	}
	return b.Fake.Claim(id)
}

func (b *scriptedBeads) ResearchGoals() (map[string]string, error) {
	if b.goalsErr != nil {
		return nil, b.goalsErr
	}
	return b.Fake.ResearchGoals()
}

// scripted swaps w's tracker for a scriptedBeads over the same Fake.
func scripted(w *world) *scriptedBeads {
	b := &scriptedBeads{Fake: w.Beads, showErr: map[string]error{}, claimErr: map[string]error{}}
	w.S.Beads = b
	return b
}

// addRequest registers a needs-spec bead and requests it.
func (w *world) addRequest(id string) {
	w.t.Helper()
	w.Beads.Records[id] = researchNeedsSpecBead(id, "plan "+id)
	w.requestResearch(id, "plan "+id, worldDomain)
}

// schedulerEventBeads is the bead of each research.dispatched and
// research.withdrawn record, in journal order, tagged with its kind.
func (w *world) schedulerEventBeads() []string {
	w.t.Helper()
	var out []string
	for _, record := range w.journal(config.SchedulerRunID) {
		switch record.Event {
		case events.ResearchDispatched, events.ResearchWithdrawn:
			out = append(out, record.Event+":"+record.Data[events.ResearchBeadKey].(string))
		}
	}
	return out
}

func TestTickResearchRequestsDispatchInJournalOrderWithinTheBudget(t *testing.T) {
	w := newDrainsWorld(t, withResearchCommand(),
		worldConfig(func(c *config.Config) { c.Guardrails.MaxSpawnsPerTick = 1 }))
	for _, id := range []string{"tevel-r1", "tevel-r2", "tevel-r3"} {
		w.addRequest(id)
	}
	w.Beads.Statuses["tevel-r1"] = beads.StatusClosed // withdrawn, costing nothing

	w.tick()

	if !reflect.DeepEqual(w.Beads.Claimed, []string{"tevel-r2"}) {
		t.Errorf("claimed = %v, want [tevel-r2]: r1 withdrawn, r2 next in journal order, r3 over the ramp",
			w.Beads.Claimed)
	}
	if want := []string{"research.withdrawn:tevel-r1", "research.dispatched:tevel-r2"}; !reflect.DeepEqual(w.schedulerEventBeads(), want) {
		t.Errorf("scheduler research events = %v, want %v", w.schedulerEventBeads(), want)
	}
	if got := w.pendingResearch(); !reflect.DeepEqual(got, []string{"tevel-r3"}) {
		t.Errorf("pending = %v, want the request the ramp did not reach", got)
	}

	// The next tick's budget reaches it.
	w.tick()
	if !slices.Contains(w.Beads.Claimed, "tevel-r3") || len(w.pendingResearch()) != 0 {
		t.Errorf("claimed = %v pending = %v, want tevel-r3 dispatched on the next tick", w.Beads.Claimed, w.pendingResearch())
	}
}

func TestTickResearchFailedStartMovesOnToTheNextRequest(t *testing.T) {
	w := newDrainsWorld(t, withResearchCommand(),
		worldConfig(func(c *config.Config) { c.Guardrails.MaxSpawnsPerTick = 1 }))
	w.addRequest("tevel-r1")
	w.addRequest("tevel-r2")
	scripted(w).claimErr["tevel-r1"] = errs.Beadsf("claim refused")

	w.tick()

	if !reflect.DeepEqual(w.Beads.Claimed, []string{"tevel-r2"}) {
		t.Errorf("claimed = %v, want [tevel-r2]: a failed start consumes no budget", w.Beads.Claimed)
	}
	if got := w.pendingResearch(); !reflect.DeepEqual(got, []string{"tevel-r1"}) {
		t.Errorf("pending = %v, want the failed request kept", got)
	}
}

func TestTickResearchTrackerErrorsKeepRequests(t *testing.T) {
	t.Run("a tracker Show error keeps that request and moves on", func(t *testing.T) {
		w := newDrainsWorld(t, withResearchCommand())
		w.addRequest("tevel-r1")
		w.addRequest("tevel-r2")
		scripted(w).showErr["tevel-r1"] = errs.Beadsf("bd show timed out")

		report := w.tick()

		if !hasError(report, "tevel-r1: could not read the bead for its research request (kept)") {
			t.Errorf("errors = %v, want the Show failure reported", report.Errors)
		}
		if got := w.pendingResearch(); !reflect.DeepEqual(got, []string{"tevel-r1"}) {
			t.Errorf("pending = %v, want only tevel-r1 kept", got)
		}
		if !reflect.DeepEqual(w.Beads.Claimed, []string{"tevel-r2"}) {
			t.Errorf("claimed = %v, want tevel-r2 dispatched after the kept one", w.Beads.Claimed)
		}
	})

	t.Run("any other Show error fails the tick", func(t *testing.T) {
		w := newDrainsWorld(t, withResearchCommand())
		w.addRequest("tevel-r1")
		plain := errors.New("not a scheduler error")
		scripted(w).showErr["tevel-r1"] = plain

		if _, err := w.tickErr(nil, nil); !errors.Is(err, plain) {
			t.Errorf("tick error = %v, want %v", err, plain)
		}
	})

	t.Run("a Research roots failure keeps every request and selection still runs", func(t *testing.T) {
		w := newDrainsWorld(t, withResearchCommand())
		w.addRequest("tevel-r1")
		w.addRequest("tevel-r2")
		scripted(w).goalsErr = errs.Beadsf("bd list failed")
		w.ready(drainBead("tevel-a1", "one"))

		report := w.tick()

		n := 0
		for _, e := range report.Errors {
			if strings.Contains(e, "could not read the Research roots") {
				n++
			}
		}
		if n != 1 {
			t.Errorf("Research roots errors = %d, want one: %v", n, report.Errors)
		}
		if got := w.pendingResearch(); !reflect.DeepEqual(got, []string{"tevel-r1", "tevel-r2"}) {
			t.Errorf("pending = %v, want both kept", got)
		}
		if len(w.schedulerEventBeads()) != 0 {
			t.Errorf("research events = %v, want none", w.schedulerEventBeads())
		}
		if !reflect.DeepEqual(w.Beads.Claimed, []string{"tevel-a1"}) {
			t.Errorf("claimed = %v, want selection to run on", w.Beads.Claimed)
		}
	})
}

func TestTickResearchRejectionRowsComeBeforeSelections(t *testing.T) {
	w := researchDrainsWorld(t)
	w.Beads.Records[researchBead] = researchNeedsSpecBead(researchBead, "Plan the thing", "destructive")
	// Offered but admitted by no drain: selection's own row follows research's.
	w.Beads.ReadyBeads = []beads.Record{drainBead("tevel-a1", "one")}

	report := w.tick()

	if len(report.Rejections) != 2 || report.Rejections[0]["bead"] != researchBead ||
		report.Rejections[1]["bead"] != "tevel-a1" {
		t.Errorf("rejections = %v, want the held research request first, then selection's row", report.Rejections)
	}
}

func TestTickResearchAndSelectionShareOneMemoryReading(t *testing.T) {
	w := researchDrainsWorld(t, admissionThresholds(1024, 0))
	w.addRequest("tevel-r2")
	probe, calls := admissionCountingProbe(admissionSnapshot(512))
	w.S.MemoryProbe = probe
	w.ready(drainBead("tevel-a1", "one"))

	w.tick()

	if *calls != 1 {
		t.Errorf("memory probes = %d, want one per tick shared by both passes", *calls)
	}
	if len(w.Beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want everything held", w.Beads.Claimed)
	}

	// Control: pressure clears and the held request dispatches.
	w.S.MemoryProbe = func() *pressure.Snapshot { return admissionSnapshot(8192) }
	w.tick()
	if !slices.Contains(w.Beads.Claimed, researchBead) {
		t.Errorf("claimed = %v, want %s once pressure clears", w.Beads.Claimed, researchBead)
	}
}
