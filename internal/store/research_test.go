package store

import (
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
)

// TestStoreCarriesResearchRequests: the board carries the pending research
// requests folded from the scheduler journal, in journal order, with the
// settled ones gone, and ForDomain does not narrow them.
//
// @spec-ref: openspec/specs/lotan/journal/spec.md#Pending research requests fold
func TestStoreCarriesResearchRequests(t *testing.T) {
	s, _ := newStore(t)
	request := func(bead, domain string) events.Event {
		t.Helper()
		written, err := s.Record(config.SchedulerRunID, events.ResearchRequested, map[string]any{
			events.ResearchBeadKey: bead, events.ResearchTitleKey: "title " + bead,
			events.ResearchDomainKey: domain, events.ResearchRequestedByKey: "aaron",
		}, events.ActorHuman)
		if err != nil {
			t.Fatalf("Record: %v", err)
		}
		return written
	}
	first := request("tevel-a", "infra")
	request("tevel-b", "agentic")
	third := request("tevel-c", "infra")
	record(t, s, config.SchedulerRunID, events.ResearchDispatched, map[string]any{
		events.ResearchBeadKey: "tevel-b", events.ResearchRunKey: "tevel-b", events.ResearchDomainKey: "agentic",
	})
	// A research event on any other run's journal is not the scheduler's
	// queue and must not reach the board.
	record(t, s, "tevel-x", events.ResearchRequested, map[string]any{events.ResearchBeadKey: "tevel-x"})

	board, err := s.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	want := []model.ResearchRequest{
		{Bead: "tevel-a", Title: "title tevel-a", Domain: "infra", RequestedBy: "aaron", RequestedAt: first.TS},
		{Bead: "tevel-c", Title: "title tevel-c", Domain: "infra", RequestedBy: "aaron", RequestedAt: third.TS},
	}
	if len(board.ResearchRequests) != len(want) {
		t.Fatalf("ResearchRequests = %+v, want %+v", board.ResearchRequests, want)
	}
	for i := range want {
		if board.ResearchRequests[i] != want[i] {
			t.Errorf("ResearchRequests[%d] = %+v, want %+v", i, board.ResearchRequests[i], want[i])
		}
	}
	if !board.PendingResearch("tevel-a") || board.PendingResearch("tevel-b") || board.PendingResearch("tevel-x") {
		t.Errorf("PendingResearch: a=%v b=%v x=%v, want true false false",
			board.PendingResearch("tevel-a"), board.PendingResearch("tevel-b"), board.PendingResearch("tevel-x"))
	}
	if narrowed := board.ForDomain("agentic"); len(narrowed.ResearchRequests) != len(want) {
		t.Errorf("ForDomain(agentic) carried %+v, want every pending request", narrowed.ResearchRequests)
	}
}

// TestStoreResearchRequestsIsEmptyNotNilWithoutResearchEvents is the positive
// control: a scheduler journal with no research events, and no journal at all,
// both load a board whose ResearchRequests is empty and non-nil.
func TestStoreResearchRequestsIsEmptyNotNilWithoutResearchEvents(t *testing.T) {
	empty, _ := newStore(t)
	withOther, _ := newStore(t)
	record(t, withOther, config.SchedulerRunID, events.PauseSet, map[string]any{"set_by": "aaron"})
	// Every request settled leaves the fold's set nil; the board still reads empty.
	settled, _ := newStore(t)
	record(t, settled, config.SchedulerRunID, events.ResearchRequested, map[string]any{events.ResearchBeadKey: "tevel-a"})
	record(t, settled, config.SchedulerRunID, events.ResearchWithdrawn, map[string]any{events.ResearchBeadKey: "tevel-a"})

	for name, s := range map[string]*Store{"no journal": empty, "no research events": withOther, "all settled": settled} {
		board, err := s.LoadBoard()
		if err != nil {
			t.Fatalf("%s: LoadBoard: %v", name, err)
		}
		if board.ResearchRequests == nil || len(board.ResearchRequests) != 0 {
			t.Errorf("%s: ResearchRequests = %#v, want an empty non-nil slice", name, board.ResearchRequests)
		}
	}
}
