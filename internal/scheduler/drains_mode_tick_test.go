// Whole-tick suite for drains mode ([selection] mode = "drains"): the drain
// list is the only source of work apart from a pending console Research
// request, entries rank by their own bd priority, there is one fleet (no
// domain pause scope, no domain Research eligibility, no ownership domain),
// and a spawned run is attributed to the drain entry it was admitted under.
package scheduler

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/telemetry/telemetrytest"
)

// dmWorld is a world in drains mode with the room and spawn ramp for panes
// concurrent runs. It mirrors what config normalisation leaves behind: no
// domain, no ownership domain, no include labels.
func dmWorld(t *testing.T, panes int, opts ...worldOption) *world {
	t.Helper()
	drains := worldConfig(func(c *config.Config) {
		c.Selection.Mode = config.SelectionModeDrains
		c.Selection.Domain = ""
		c.Selection.RequireDomain = false
		c.Selection.IncludeLabels = nil
		c.Zellij.MaxPanes = panes
		c.Guardrails.MaxSpawnsPerTick = panes
	})
	return newWorld(t, append([]worldOption{drains}, opts...)...)
}

// dmEpic registers an open epic of the given bd priority with n unlabelled
// children <epic>.1..n and returns the children.
func dmEpic(w *world, epic string, priority, n int) []beads.Record {
	w.Beads.Records[epic] = beads.Bead(epic, "Epic "+epic, beads.WithLabels(nil),
		beads.WithPriority(priority), beads.WithField("issue_type", selection.EpicIssueType))
	var kids []beads.Record
	for i := 1; i <= n; i++ {
		kids = append(kids, beads.Bead(fmt.Sprintf("%s.%d", epic, i), "Child", beads.WithLabels(nil)))
	}
	w.Beads.ChildrenByParent[epic] = kids
	return kids
}

// dmDrain journals a drain entry the way `drain add` does: an epic, or with
// bead set a one-bead drain.
func dmDrain(w *world, id string, bead bool) {
	data := map[string]any{"epic": id, "set_by": "aaron", events.FocusSetModeKey: events.FocusSetModeAdd}
	if bead {
		data[events.FocusSetDrainKindKey] = events.FocusSetDrainKindBead
	}
	w.record(config.SchedulerRunID, events.FocusSet, data, events.ActorHuman)
}

// dmSpawned is the run ids of the tick's spawned actions, in order.
func dmSpawned(report TickReport) []string {
	var out []string
	for _, a := range report.Actions {
		if a.Kind == SpawnedKind {
			out = append(out, a.RunID)
		}
	}
	return out
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Drains mode admits only drain entries
func TestDrainsModeEmptyDrainListAdmitsNothing(t *testing.T) {
	t.Run("ready auto beads are rejected, not claimed", func(t *testing.T) {
		w := dmWorld(t, 2)
		w.Beads.ReadyBeads = []beads.Record{agenticBead("tevel-a1", "one"), agenticBead("tevel-a2", "two")}

		report := w.tick()

		if len(w.Beads.Claimed) != 0 || len(dmSpawned(report)) != 0 {
			t.Errorf("claimed = %v, spawned = %v, want nothing", w.Beads.Claimed, dmSpawned(report))
		}
		if reason := rejectionFor(report, "tevel-a1"); !strings.Contains(reason, "drain list is empty") {
			t.Errorf("rejection for tevel-a1 = %q, want the empty drain list named", reason)
		}
	})
	t.Run("a pending Research request is still dispatched, alone", func(t *testing.T) {
		w := dmWorld(t, 2, withResearchCommand())
		// No domain label at all, and a request journaled for another
		// domain: one fleet serves every request.
		w.Beads.Records[researchBead] = beads.Bead(researchBead, "Plan the thing", beads.WithLabels([]any{"needs-spec"}))
		w.requestResearch(researchBead, "Plan the thing", "other")
		w.Beads.ReadyBeads = []beads.Record{agenticBead("tevel-a1", "one")}

		report := w.tick()

		if got := dmSpawned(report); !slices.Equal(got, []string{researchBead}) {
			t.Errorf("spawned = %v, want only the research dispatch", got)
		}
		if countKind(report, ResearchDispatchedKind) != 1 || !slices.Equal(w.Beads.Claimed, []string{researchBead}) {
			t.Errorf("claimed = %v, actions = %v, want only %s dispatched", w.Beads.Claimed, report.Actions, researchBead)
		}
		if got := w.pendingResearch(); len(got) != 0 {
			t.Errorf("pending = %v, want the dispatched request gone", got)
		}
	})
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Strict work-conserving drain priority
func TestDrainsModeStrictPriorityTiers(t *testing.T) {
	t.Run("P1 members take the slots before P2", func(t *testing.T) {
		w := dmWorld(t, 3)
		p2 := dmEpic(w, "tevel-eb", 2, 2)
		p1 := dmEpic(w, "tevel-ea", 1, 2)
		dmDrain(w, "tevel-eb", false) // journaled first: priority, not order, decides
		dmDrain(w, "tevel-ea", false)
		w.Beads.ReadyBeads = append(slices.Clone(p2), p1...)

		w.tick()

		if want := []string{"tevel-ea.1", "tevel-ea.2", "tevel-eb.1"}; !slices.Equal(w.Beads.Claimed, want) {
			t.Errorf("claimed = %v, want %v", w.Beads.Claimed, want)
		}
	})
	t.Run("P2 is served when P1 has no workable candidate", func(t *testing.T) {
		w := dmWorld(t, 3)
		p2 := dmEpic(w, "tevel-eb", 2, 2)
		dmEpic(w, "tevel-ea", 1, 1)
		dmDrain(w, "tevel-ea", false)
		dmDrain(w, "tevel-eb", false)
		w.Beads.ReadyBeads = p2 // P1's only child is not ready

		w.tick()

		if want := []string{"tevel-eb.1", "tevel-eb.2"}; !slices.Equal(w.Beads.Claimed, want) {
			t.Errorf("claimed = %v, want %v", w.Beads.Claimed, want)
		}
	})
	t.Run("equal priorities keep the fair split", func(t *testing.T) {
		w := dmWorld(t, 4)
		a := dmEpic(w, "tevel-ea", 1, 3)
		b := dmEpic(w, "tevel-eb", 1, 3)
		dmDrain(w, "tevel-ea", false)
		dmDrain(w, "tevel-eb", false)
		w.Beads.ReadyBeads = append(slices.Clone(a), b...)

		w.tick()

		want := []string{"tevel-ea.1", "tevel-eb.1", "tevel-ea.2", "tevel-eb.2"}
		if !slices.Equal(w.Beads.Claimed, want) {
			t.Errorf("claimed = %v, want %v", w.Beads.Claimed, want)
		}
	})
}

func TestDrainsModeResumeStaysInsideItsTier(t *testing.T) {
	for _, tc := range []struct {
		name         string
		resumablePri int
		want         string
	}{
		{"a resumable P2 does not pass a fresh P1", 2, "tevel-ea.1"},
		{"a resumable candidate of the same tier goes first", 1, "tevel-eb.1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := dmWorld(t, 1, worldHeadless())
			w.S.Handoffs = &fakeHandoffs{}
			fresh := dmEpic(w, "tevel-ea", 1, 1)
			owed := dmEpic(w, "tevel-eb", tc.resumablePri, 1)
			dmDrain(w, "tevel-ea", false)
			dmDrain(w, "tevel-eb", false)
			w.Beads.ReadyBeads = append(slices.Clone(fresh), owed...)

			report := w.tickAs(throttleCtx(ThrottleOrders{Level: "none", ResumeFirst: []string{"tevel-eb.1"}}), nil)

			if got := dmSpawned(report); !slices.Equal(got, []string{tc.want}) {
				t.Errorf("spawned = %v, want [%s] on the one free slot", got, tc.want)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Drains mode admits only drain entries
func TestDrainsModeConsentAndOneBeadDrains(t *testing.T) {
	t.Run("a no-auto bead under an epic drain waits for drain allow", func(t *testing.T) {
		w := dmWorld(t, 2)
		kids := dmEpic(w, "tevel-ea", 1, 1)
		held := beads.Bead("tevel-ea.9", "Held", beads.WithLabels([]any{"no-auto"}))
		w.Beads.ChildrenByParent["tevel-ea"] = append(kids, held)
		dmDrain(w, "tevel-ea", false)
		w.Beads.ReadyBeads = append(slices.Clone(kids), held)

		report := w.tick()

		if !slices.Equal(w.Beads.Claimed, []string{"tevel-ea.1"}) {
			t.Errorf("claimed = %v, want only the member without no-auto", w.Beads.Claimed)
		}
		if len(report.Focuses) != 1 {
			t.Fatalf("focuses = %v, want the one drain", report.Focuses)
		}
		consent, _ := report.Focuses[0]["awaiting_consent"].([]map[string]string)
		want := config.Program + " drain allow tevel-ea.9"
		if len(consent) != 1 || consent[0]["bead"] != "tevel-ea.9" || consent[0]["clear_with"] != want {
			t.Errorf("awaiting_consent = %v, want tevel-ea.9 cleared with %q", consent, want)
		}
	})
	t.Run("a one-bead drain on a no-auto bead spawns it", func(t *testing.T) {
		w := dmWorld(t, 2)
		bead := beads.Bead("tevel-b1", "Named", beads.WithLabels([]any{"no-auto"}))
		w.Beads.Records["tevel-b1"] = bead
		dmDrain(w, "tevel-b1", true)
		w.Beads.ReadyBeads = []beads.Record{bead}

		w.tick()

		if !slices.Equal(w.Beads.Claimed, []string{"tevel-b1"}) {
			t.Errorf("claimed = %v, want the named bead", w.Beads.Claimed)
		}
	})
	t.Run("a domain:other bead under a drain spawns", func(t *testing.T) {
		w := dmWorld(t, 2)
		dmEpic(w, "tevel-ea", 1, 0)
		other := beads.Bead("tevel-ea.1", "Other", beads.WithLabels([]any{"domain:other"}))
		w.Beads.ChildrenByParent["tevel-ea"] = []beads.Record{other}
		dmDrain(w, "tevel-ea", false)
		w.Beads.ReadyBeads = []beads.Record{other}

		w.tick()

		if !slices.Equal(w.Beads.Claimed, []string{"tevel-ea.1"}) {
			t.Errorf("claimed = %v, want the domain:other member", w.Beads.Claimed)
		}
	})
}

// @spec-ref: openspec/specs/lotan/admission/drains-and-priority/spec.md#Drains mode has a single fleet
func TestDrainsModeDomainPauseHoldsTheOneFleet(t *testing.T) {
	w := dmWorld(t, 2)
	kids := dmEpic(w, "tevel-ea", 1, 1)
	dmDrain(w, "tevel-ea", false)
	w.Beads.ReadyBeads = kids
	pauseSet(w, "other", "left by an earlier binary")

	report := w.tick()

	assertPausedScope(t, report, "domain")
	if len(w.Beads.Claimed) != 0 {
		t.Errorf("claimed = %v, want a paused fleet to admit nothing", w.Beads.Claimed)
	}

	pauseCleared(w, "")
	w.tick()
	if !slices.Equal(w.Beads.Claimed, []string{"tevel-ea.1"}) {
		t.Errorf("after the clear claimed = %v, want the drain served again", w.Beads.Claimed)
	}
}

func TestDrainsModeSpawnedRunCarriesItsDrainEntry(t *testing.T) {
	w := dmWorld(t, 2)
	kids := dmEpic(w, "tevel-ea", 1, 1)
	bead := beads.Bead("tevel-b1", "Named", beads.WithLabels(nil))
	w.Beads.Records["tevel-b1"] = bead
	dmDrain(w, "tevel-ea", false)
	dmDrain(w, "tevel-b1", true)
	w.Beads.ReadyBeads = append(slices.Clone(kids), bead)

	w.tick()

	for run, entry := range map[string]string{"tevel-ea.1": "tevel-ea", "tevel-b1": "tevel-b1"} {
		var claimed *events.Event
		for _, e := range w.journal(run) {
			if e.Event == events.RunClaimed {
				claimed = &e
			}
		}
		if claimed == nil {
			t.Fatalf("%s: no run.claimed", run)
		}
		if got := telemetry.DrainEpicFromData(claimed.Data); got != entry {
			t.Errorf("%s: drain attribute = %q, want the entry id %q", run, got, entry)
		}
	}
}

// A revive carries the drain entry of the record that opened the session, so
// the revived worker launches with lotan.drain.epic.
func TestDrainsModeRevivedRunCarriesItsDrainEntry(t *testing.T) {
	w := dmWorld(t, 2)
	kids := dmEpic(w, "tevel-ea", 1, 1)
	dmDrain(w, "tevel-ea", false)
	w.Beads.ReadyBeads = kids
	w.tick()
	w.Beads.ReadyBeads = nil
	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-ea.1").PaneID))

	if report := w.tick(); !hasAction(report, "revived") {
		t.Fatalf("want revived: actions=%v errors=%v", report.Actions, report.Errors)
	}

	var revived *events.Event
	for _, e := range w.journal("tevel-ea.1") {
		if e.Event == events.RunRevived {
			revived = &e
		}
	}
	if revived == nil {
		t.Fatal("no run.revived")
	}
	if got := telemetry.DrainEpicFromData(revived.Data); got != "tevel-ea" {
		t.Errorf("run.revived drain attribute = %q, want the entry id tevel-ea", got)
	}
}

func TestDrainsModeHumanGatedParkNamesDrainAllow(t *testing.T) {
	w := dmWorld(t, 2)
	kids := dmEpic(w, "tevel-ea", 1, 1)
	held := beads.Bead("tevel-ea.9", "Held", beads.WithLabels([]any{"no-auto"}))
	w.Beads.ChildrenByParent["tevel-ea"] = append(kids, held)
	w.Beads.Records["tevel-ea.9"] = held
	dmDrain(w, "tevel-ea", false)
	w.Beads.ReadyBeads = kids
	w.tick()
	w.Beads.ReadyBeads = nil
	w.Beads.BlockersByBead["tevel-ea.1"] = []string{"tevel-ea.9"}

	report := w.tick()

	want := ", or allow it (" + config.Program + " drain allow tevel-ea.9)"
	ev, ok := lastParked(t, w, "tevel-ea.1")
	if !ok {
		t.Fatal("tevel-ea.1 was not parked")
	}
	journaled, _ := gateData(t, ev)["action"].(string)
	if !strings.HasSuffix(journaled, want) || strings.Contains(journaled, "focus --allow") {
		t.Errorf("journaled action = %q, want the drain allow form", journaled)
	}
	if len(report.HumanGated) != 1 || report.HumanGated[0].Action != journaled {
		t.Errorf("HumanGated = %+v, want the journaled action %q", report.HumanGated, journaled)
	}
	if a, ok := actionOf(report, "parked"); !ok || !strings.Contains(a.Detail, "drain allow tevel-ea.9") {
		t.Errorf("parked action = %+v, want the drain allow action in its detail", a)
	}
}

func TestDrainsGateActionRewritesOnlyTheDrainSurface(t *testing.T) {
	p := config.Program
	for _, tc := range []struct{ name, in, want string }{
		{"one id",
			"remove the no-auto label from b, or allow it (" + p + " focus --allow b)",
			"remove the no-auto label from b, or allow it (" + p + " drain allow b)"},
		{"several ids share one command",
			"x, or allow it (" + p + " focus --allow a --allow b)",
			"x, or allow it (" + p + " drain allow a b)"},
		{"widen and end",
			"work c by hand, or widen the focus (" + p + " focus <epic-id>) or end it (" + p + " focus --clear) — it lies outside",
			"work c by hand, or widen the drain list (" + p + " drain add <epic-id>) or end a drain (" + p + " drain remove <id>) — it lies outside"},
		{"both clauses",
			"a (" + p + " focus --allow a); work c by hand, or widen the focus (" + p + " focus <epic-id>) or end it (" + p + " focus --clear)",
			"a (" + p + " drain allow a); work c by hand, or widen the drain list (" + p + " drain add <epic-id>) or end a drain (" + p + " drain remove <id>)"},
		{"untouched", "remove the needs-spec label from z", "remove the needs-spec label from z"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := drainsGateAction(tc.in); got != tc.want {
				t.Errorf("drainsGateAction(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

func TestDrainsModeLiveGaugesCarryNoDomain(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := dmWorld(t, 2)
	w.S.Live = SharedLive(rec.Providers)
	kids := dmEpic(w, "tevel-ea", 1, 1)
	dmDrain(w, "tevel-ea", false)
	w.Beads.ReadyBeads = kids
	w.tick()
	w.Beads.ReadyBeads = nil
	// The run was claimed by an earlier binary that journaled a domain.
	w.record("tevel-ea.1", events.RunClaimed,
		map[string]any{"bead": "tevel-ea.1", "domain": "shachar"}, events.ActorScheduler)
	if got := w.run("tevel-ea.1").Domain; got != "shachar" {
		t.Fatalf("fixture: run domain = %q, want the journaled shachar", got)
	}

	w.tick()

	points := 0
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricRunActive {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[int64])
			if !ok {
				t.Fatalf("%s data = %T, want Gauge[int64]", m.Name, m.Data)
			}
			for _, dp := range g.DataPoints {
				points++
				if v, has := dp.Attributes.Value("lotan.domain"); has {
					t.Errorf("run gauge carries lotan.domain=%q, want none", v.AsString())
				}
			}
		}
	}
	if points == 0 {
		t.Error("no lotan.run.active point: the run was not published, so the check proves nothing")
	}
}

// A claim a tracker transport error left unresolved is re-judged by the same
// admission as a fresh bead: in drains mode, by the drain list, not by the
// opt-in and domain labels.
func TestDrainsModeClaimRetryRejudgesByDrainMembership(t *testing.T) {
	for _, tc := range []struct {
		name    string
		member  bool
		started int
	}{
		{"a member of a drain is claimed again", true, 1},
		{"a bead no drain holds is dropped", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, fb, p, report := claimRetryRig(t)
			s.Config.Selection.Mode = config.SelectionModeDrains
			// No auto or domain label: neither is read in drains mode.
			fb.Statuses["tevel-a1"] = beads.StatusInProgress
			fb.Records["tevel-a1"] = beads.Bead("tevel-a1", "x", beads.WithLabels(nil))
			fb.Records["tevel-e9"] = beads.Bead("tevel-e9", "Epic", beads.WithLabels(nil),
				beads.WithField("issue_type", selection.EpicIssueType))
			if tc.member {
				fb.ChildrenByParent["tevel-e9"] = []beads.Record{fb.Records["tevel-a1"]}
			}
			s.rememberUnresolved(a1(), "rust")
			board := model.Board{Focuses: []model.Focus{{Epic: "tevel-e9"}}}

			started, _, _, err := s.retryUnresolvedClaims(board, p, 5, retryFleet, nil, &memoryGate{s: s}, report)

			if err != nil || started != tc.started {
				t.Fatalf("started = %d, err = %v, want %d started; errors = %q", started, err, tc.started, report.Errors)
			}
			if _, kept := s.unresolvedClaims["tevel-a1"]; kept {
				t.Error("the entry stayed pending")
			}
			if dropped := strings.Contains(strings.Join(report.Errors, "\n"), "no longer admissible"); dropped == tc.member {
				t.Errorf("errors = %q, dropped = %v, want dropped exactly when no drain holds the bead", report.Errors, dropped)
			}
		})
	}
}

func TestDrainsModeTickReportDrainEntryCarriesItsKind(t *testing.T) {
	w := dmWorld(t, 2)
	dmEpic(w, "tevel-ea", 1, 1)
	w.Beads.Records["tevel-b1"] = beads.Bead("tevel-b1", "Named", beads.WithLabels(nil), beads.WithPriority(2))
	dmDrain(w, "tevel-ea", false)
	dmDrain(w, "tevel-b1", true)

	report := w.tick()

	kinds := map[any]any{}
	for _, entry := range report.Focuses {
		kinds[entry["epic"]] = entry["kind"]
	}
	if len(kinds) != 2 || kinds["tevel-ea"] != "epic" || kinds["tevel-b1"] != "bead" {
		t.Errorf("drain entry kinds = %v, want tevel-ea epic and tevel-b1 bead", kinds)
	}
}

// Runs admitted before drain attribution was journaled still have a current
// drain owner, including after a traced revive and while parked without a pane.
func TestDrainsModeLiveGaugeAttributesExistingRuns(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := dmWorld(t, 2)
	w.S.Live = SharedLive(rec.Providers)
	kids := dmEpic(w, "tevel-ea", 1, 1)
	dmDrain(w, "tevel-ea", false)
	w.Beads.ReadyBeads = kids
	w.tick()
	w.Beads.ReadyBeads = nil
	w.record("tevel-ea.1", events.RunClaimed, map[string]any{
		"bead": "tevel-ea.1", "trace_id": telemetry.NewTraceID().String(),
	}, events.ActorScheduler)
	assertPoint := func(state string) {
		t.Helper()
		count := 0
		for _, sm := range rec.Collect(t).ScopeMetrics {
			for _, m := range sm.Metrics {
				if m.Name != telemetry.MetricRunActive {
					continue
				}
				g, ok := m.Data.(metricdata.Gauge[int64])
				if !ok {
					t.Fatalf("gauge type %T", m.Data)
				}
				for _, dp := range g.DataPoints {
					b, _ := dp.Attributes.Value(telemetry.AttrBeadID)
					if b.AsString() != "tevel-ea.1" {
						continue
					}
					count++
					s, _ := dp.Attributes.Value(telemetry.AttrRunState)
					epic, has := dp.Attributes.Value(telemetry.AttrDrainEpic)
					if s.AsString() != state || !has || epic.AsString() != "tevel-ea" {
						t.Errorf("point state=%q drain=%q present=%v, want %s tevel-ea", s.AsString(), epic.AsString(), has, state)
					}
				}
			}
		}
		if count != 1 {
			t.Errorf("found %d points, want 1", count)
		}
	}
	w.tick()
	assertPoint("working")
	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-ea.1").PaneID))
	report := w.tick()
	if !hasAction(report, "revived") {
		t.Fatalf("not revived: %v %v", report.Actions, report.Errors)
	}
	assertPoint("working")
	w.record("tevel-ea.1", events.RunBlocked, map[string]any{"reason": "needs a human"}, events.ActorWorker)
	w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-ea.1").PaneID))
	w.tick()
	if !w.run("tevel-ea.1").Parked() {
		t.Fatal("fixture: run is not parked")
	}
	assertPoint("blocked")
}

func TestLiveGaugeWithoutDrainHasNoDrainAttribute(t *testing.T) {
	rec := telemetrytest.Install(t)
	w := dmWorld(t, 2, withResearchCommand())
	w.S.Live = SharedLive(rec.Providers)
	w.Beads.Records[researchBead] = beads.Bead(researchBead, "Plan", beads.WithLabels([]any{"needs-spec"}))
	w.requestResearch(researchBead, "Plan", "other")
	report := w.tick()
	if !hasAction(report, SpawnedKind) {
		t.Fatalf("not spawned: %+v", report)
	}
	found := 0
	for _, sm := range rec.Collect(t).ScopeMetrics {
		for _, m := range sm.Metrics {
			if m.Name != telemetry.MetricRunActive {
				continue
			}
			g, ok := m.Data.(metricdata.Gauge[int64])
			if !ok {
				t.Fatalf("gauge type %T", m.Data)
			}
			for _, dp := range g.DataPoints {
				b, _ := dp.Attributes.Value(telemetry.AttrBeadID)
				if b.AsString() != researchBead {
					continue
				}
				found++
				if v, ok := dp.Attributes.Value(telemetry.AttrDrainEpic); ok {
					t.Errorf("unexpected drain %q", v.AsString())
				}
			}
		}
	}
	if found != 1 {
		t.Fatalf("found %d points, want 1", found)
	}
}
