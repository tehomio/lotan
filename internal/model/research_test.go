// The research request fold: research.requested, research.dispatched and
// research.withdrawn folded out of the `_scheduler` journal into
// RunState.ResearchRequests, and run.claimed's additive workflow key.
package model

import (
	"reflect"
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

// requested builds a research.requested record at ts, actored by a human as
// the console writes it.
func requested(ts, bead, domain string) events.Event {
	return tsEvt(events.ResearchRequested, events.ActorHuman, ts, d{
		events.ResearchBeadKey:        bead,
		events.ResearchTitleKey:       "title of " + bead,
		events.ResearchDomainKey:      domain,
		events.ResearchRequestedByKey: "aaron",
	})
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Pending research requests fold
func TestFoldResearchRequests(t *testing.T) {
	const t1, t2, t3 = "2026-07-28T12:00:00Z", "2026-07-28T12:01:00Z", "2026-07-28T12:02:00Z"

	t.Run("requested adds in journal order with the record's timestamp", func(t *testing.T) {
		state := Replay(schedulerRun, []events.Event{
			requested(t2, "tevel-b", "agentic"),
			requested(t1, "tevel-a", "infra"),
		})
		want := []ResearchRequest{
			{Bead: "tevel-b", Title: "title of tevel-b", Domain: "agentic", RequestedBy: "aaron", RequestedAt: t2},
			{Bead: "tevel-a", Title: "title of tevel-a", Domain: "infra", RequestedBy: "aaron", RequestedAt: t1},
		}
		if !reflect.DeepEqual(state.ResearchRequests, want) {
			t.Fatalf("ResearchRequests = %+v, want %+v (journal order, not timestamp order)", state.ResearchRequests, want)
		}
	})

	t.Run("a repeated request for a pending bead is a no-op", func(t *testing.T) {
		repeat := tsEvt(events.ResearchRequested, events.ActorHuman, t2, d{
			events.ResearchBeadKey: "tevel-a", events.ResearchTitleKey: "renamed",
			events.ResearchDomainKey: "rust", events.ResearchRequestedByKey: "someone-else",
		})
		state := Replay(schedulerRun, []events.Event{requested(t1, "tevel-a", "infra"), repeat})
		want := []ResearchRequest{
			{Bead: "tevel-a", Title: "title of tevel-a", Domain: "infra", RequestedBy: "aaron", RequestedAt: t1},
		}
		if !reflect.DeepEqual(state.ResearchRequests, want) {
			t.Fatalf("ResearchRequests = %+v, want %+v (held once; the first request stands)", state.ResearchRequests, want)
		}
	})

	t.Run("a request with an empty or absent bead is a no-op", func(t *testing.T) {
		state := Replay(schedulerRun, []events.Event{
			tsEvt(events.ResearchRequested, events.ActorHuman, t1, d{events.ResearchBeadKey: "", events.ResearchDomainKey: "infra"}),
			tsEvt(events.ResearchRequested, events.ActorHuman, t1, d{events.ResearchDomainKey: "infra"}),
		})
		if state.ResearchRequests != nil {
			t.Fatalf("ResearchRequests = %+v, want nil", state.ResearchRequests)
		}
	})

	t.Run("requested_by falls back to the record's actor", func(t *testing.T) {
		state := Replay(schedulerRun, []events.Event{
			tsEvt(events.ResearchRequested, events.ActorHuman, t1, d{events.ResearchBeadKey: "tevel-a"}),
		})
		if len(state.ResearchRequests) != 1 || state.ResearchRequests[0].RequestedBy != events.ActorHuman {
			t.Fatalf("ResearchRequests = %+v, want one request by %q", state.ResearchRequests, events.ActorHuman)
		}
	})

	for _, settle := range []string{events.ResearchDispatched, events.ResearchWithdrawn} {
		t.Run(settle+" removes the request for its bead and keeps the rest in order", func(t *testing.T) {
			state := Replay(schedulerRun, []events.Event{
				requested(t1, "tevel-a", "infra"),
				requested(t2, "tevel-b", "infra"),
				requested(t3, "tevel-c", "agentic"),
				evt(settle, d{events.ResearchBeadKey: "tevel-b", events.ResearchDomainKey: "infra",
					events.ResearchRunKey: "tevel-b", events.ResearchReasonKey: "does not carry needs-spec"}),
			})
			if got := beadsOf(state.ResearchRequests); !reflect.DeepEqual(got, []string{"tevel-a", "tevel-c"}) {
				t.Fatalf("pending beads = %v, want [tevel-a tevel-c]", got)
			}
		})

		t.Run(settle+" of the only request leaves the set empty", func(t *testing.T) {
			state := Replay(schedulerRun, []events.Event{
				requested(t1, "tevel-a", "infra"),
				evt(settle, d{events.ResearchBeadKey: "tevel-a", events.ResearchDomainKey: "infra"}),
			})
			if state.ResearchRequests != nil {
				t.Fatalf("ResearchRequests = %+v, want nil once the only request settled", state.ResearchRequests)
			}
		})

		t.Run(settle+" of a bead not pending is a no-op", func(t *testing.T) {
			before := Replay(schedulerRun, []events.Event{requested(t1, "tevel-a", "infra")})
			after := Replay(schedulerRun, []events.Event{
				requested(t1, "tevel-a", "infra"),
				evt(settle, d{events.ResearchBeadKey: "tevel-unknown", events.ResearchDomainKey: "infra"}),
				evt(settle, d{events.ResearchDomainKey: "infra"}),
			})
			if !reflect.DeepEqual(after.ResearchRequests, before.ResearchRequests) {
				t.Fatalf("ResearchRequests = %+v, want %+v unchanged", after.ResearchRequests, before.ResearchRequests)
			}
		})
	}

	t.Run("a settled bead can be requested again, at the back of the queue", func(t *testing.T) {
		state := Replay(schedulerRun, []events.Event{
			requested(t1, "tevel-a", "infra"),
			requested(t2, "tevel-b", "infra"),
			evt(events.ResearchWithdrawn, d{events.ResearchBeadKey: "tevel-a"}),
			requested(t3, "tevel-a", "infra"),
		})
		if got := beadsOf(state.ResearchRequests); !reflect.DeepEqual(got, []string{"tevel-b", "tevel-a"}) {
			t.Fatalf("pending beads = %v, want [tevel-b tevel-a]", got)
		}
		if state.ResearchRequests[1].RequestedAt != t3 {
			t.Fatalf("re-request RequestedAt = %q, want %q", state.ResearchRequests[1].RequestedAt, t3)
		}
	})

	t.Run("folding never writes into an earlier state's slice", func(t *testing.T) {
		journal := []events.Event{requested(t1, "tevel-a", "infra"), requested(t2, "tevel-b", "infra")}
		earlier := Replay(schedulerRun, journal)
		snapshot := append([]ResearchRequest(nil), earlier.ResearchRequests...)
		state := earlier
		for _, record := range []events.Event{
			evt(events.ResearchDispatched, d{events.ResearchBeadKey: "tevel-a"}),
			requested(t3, "tevel-c", "infra"),
		} {
			state = apply(state, record, &foldState{})
		}
		if !reflect.DeepEqual(earlier.ResearchRequests, snapshot) {
			t.Fatalf("an earlier state's ResearchRequests changed under a later fold: %+v, want %+v",
				earlier.ResearchRequests, snapshot)
		}
		if got := beadsOf(state.ResearchRequests); !reflect.DeepEqual(got, []string{"tevel-b", "tevel-c"}) {
			t.Fatalf("pending beads = %v, want [tevel-b tevel-c]", got)
		}
	})

	t.Run("a journal with no research events folds no requests", func(t *testing.T) {
		state := Replay(schedulerRun, []events.Event{evt(events.PauseSet, d{"set_by": "aaron"})})
		if state.ResearchRequests != nil {
			t.Fatalf("ResearchRequests = %+v, want nil", state.ResearchRequests)
		}
	})
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Additive run data keys
func TestFoldRunClaimedWorkflowDefaultsToBuild(t *testing.T) {
	claim := func(data d) RunState {
		data["bead"] = "tevel-a1"
		return Replay("tevel-a1", []events.Event{evt(events.RunClaimed, data)})
	}

	for _, tc := range []struct {
		name     string
		data     d
		want     string
		research bool
	}{
		{"absent", d{}, events.WorkflowBuild, false},
		{"empty", d{events.RunClaimedWorkflowKey: ""}, events.WorkflowBuild, false},
		{"build", d{events.RunClaimedWorkflowKey: "build"}, events.WorkflowBuild, false},
		{"research", d{events.RunClaimedWorkflowKey: "research"}, events.WorkflowResearch, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := claim(tc.data)
			if state.Workflow != tc.want || state.IsResearch() != tc.research {
				t.Fatalf("Workflow = %q, IsResearch() = %v; want %q, %v", state.Workflow, state.IsResearch(), tc.want, tc.research)
			}
		})
	}

	t.Run("a legacy claim folds exactly as an explicit build claim", func(t *testing.T) {
		legacy := Replay("tevel-a1", []events.Event{
			evt(events.RunClaimed, d{"bead": "tevel-a1", "title": "t", "domain": "rust"}),
		})
		explicit := Replay("tevel-a1", []events.Event{
			evt(events.RunClaimed, d{"bead": "tevel-a1", "title": "t", "domain": "rust",
				events.RunClaimedWorkflowKey: events.WorkflowBuild}),
		})
		if !reflect.DeepEqual(legacy, explicit) {
			t.Fatalf("legacy claim folded to %+v, want %+v", legacy, explicit)
		}
		if legacy.Lifecycle != LifecycleClaimed || legacy.Title != "t" || legacy.Domain != "rust" {
			t.Fatalf("legacy claim lost a field: %+v", legacy)
		}
	})

	t.Run("a later claim without the key folds back to build", func(t *testing.T) {
		state := Replay("tevel-a1", []events.Event{
			evt(events.RunClaimed, d{"bead": "tevel-a1", events.RunClaimedWorkflowKey: events.WorkflowResearch}),
			evt(events.RunClaimed, d{"bead": "tevel-a1"}),
		})
		if state.Workflow != events.WorkflowBuild {
			t.Fatalf("Workflow = %q, want %q", state.Workflow, events.WorkflowBuild)
		}
	})

	t.Run("a run no claim was folded into is not research", func(t *testing.T) {
		if state := NewRunState("tevel-a1"); state.IsResearch() {
			t.Fatalf("NewRunState().IsResearch() = true")
		}
	})
}

// @spec-ref: openspec/specs/lotan/journal/spec.md#Pending research requests fold
func TestBoardPendingResearch(t *testing.T) {
	board := Board{ResearchRequests: []ResearchRequest{{Bead: "tevel-a"}, {Bead: "tevel-b"}}}
	for bead, want := range map[string]bool{"tevel-a": true, "tevel-b": true, "tevel-c": false, "": false} {
		if got := board.PendingResearch(bead); got != want {
			t.Errorf("PendingResearch(%q) = %v, want %v", bead, got, want)
		}
	}
	if (Board{}).PendingResearch("tevel-a") {
		t.Errorf("the zero Board reports a pending request")
	}
	if narrowed := board.ForDomain("rust"); !reflect.DeepEqual(narrowed.ResearchRequests, board.ResearchRequests) {
		t.Errorf("ForDomain narrowed ResearchRequests to %+v, want the whole set %+v", narrowed.ResearchRequests, board.ResearchRequests)
	}
}

// beadsOf lists the beads of requests, in order.
func beadsOf(requests []ResearchRequest) []string {
	out := []string{}
	for _, r := range requests {
		out = append(out, r.Bead)
	}
	return out
}

// schedulerRun is config.SchedulerRunID, the run the console and the scheduler
// journal research events on.
const schedulerRun = "_scheduler"
