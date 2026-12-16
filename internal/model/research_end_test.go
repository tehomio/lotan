package model

import (
	"testing"

	"github.com/tehomio/lotan/internal/events"
)

func researchEndEvt(detail string) events.Event {
	return workerEvt(events.WorkerPhase, d{"phase": "research.end", "detail": detail})
}

func TestResearchEndFoldsPublishedSignal(t *testing.T) {
	got := Replay("tevel-a1", spawnedWithWrapper(
		researchEndEvt("bead=x outcome=published epic=lotan-25eq change=my-change drain=YES"),
	)).ResearchEnd
	want := ResearchEndSignal{Outcome: "published", Epic: "lotan-25eq", Change: "my-change", Drain: true}
	if got == nil || *got != want {
		t.Fatalf("ResearchEnd = %+v, want %+v", got, want)
	}
}

func TestResearchEndDrainOnlyForYesOrTrue(t *testing.T) {
	for detail, want := range map[string]bool{
		"drain=yes": true, "drain=true": true, "drain=True": true,
		"drain=no": false, "drain=": false, "drain=1": false, "drain": false,
	} {
		got := Replay("tevel-a1", spawnedWithWrapper(researchEndEvt("outcome=published epic=e "+detail))).ResearchEnd
		if got == nil || got.Drain != want {
			t.Errorf("detail %q: ResearchEnd = %+v, want Drain=%v", detail, got, want)
		}
	}
}

func TestResearchEndLegacyJournalIsNil(t *testing.T) {
	state := Replay("tevel-a1", spawnedWithWrapper(
		workerEvt(events.WorkerPhase, d{"phase": "build.implement", "detail": "outcome=published epic=e drain=yes"}),
	))
	if state.ResearchEnd != nil {
		t.Fatalf("a non-research.end phase folded ResearchEnd = %+v", state.ResearchEnd)
	}
	if Replay("tevel-a1", spawnedWithWrapper()).ResearchEnd != nil {
		t.Fatal("a journal with no phase report folded a ResearchEnd")
	}
}

func TestResearchEndAbandonedAndMalformedDetail(t *testing.T) {
	abandoned := Replay("tevel-a1", spawnedWithWrapper(researchEndEvt("bead=x outcome=abandoned"))).ResearchEnd
	if abandoned == nil || *abandoned != (ResearchEndSignal{Outcome: "abandoned"}) {
		t.Fatalf("abandoned ResearchEnd = %+v", abandoned)
	}
	garbage := Replay("tevel-a1", spawnedWithWrapper(researchEndEvt("  ===  junk epic=e  =x unknown=1 drain=yes\t"))).ResearchEnd
	if garbage == nil || *garbage != (ResearchEndSignal{Epic: "e", Drain: true}) {
		t.Fatalf("garbage ResearchEnd = %+v", garbage)
	}
	missing := Replay("tevel-a1", spawnedWithWrapper(workerEvt(events.WorkerPhase, d{"phase": "research.end"}))).ResearchEnd
	if missing == nil || *missing != (ResearchEndSignal{}) {
		t.Fatalf("detail-less ResearchEnd = %+v", missing)
	}
}

func TestResearchEndLatestWins(t *testing.T) {
	got := Replay("tevel-a1", spawnedWithWrapper(
		researchEndEvt("outcome=published epic=first drain=yes"),
		researchEndEvt("outcome=abandoned"),
	)).ResearchEnd
	if got == nil || *got != (ResearchEndSignal{Outcome: "abandoned"}) {
		t.Fatalf("ResearchEnd = %+v, want the later abandoned report", got)
	}
}
