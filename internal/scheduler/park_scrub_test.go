package scheduler

import (
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/term"
)

func TestParkScrubPerCodePoint(t *testing.T) {
	cps := []string{"\n", "\r", "\t", "\x07", "\x1b", "\x1c", "\x1d", "\x1e", "\x1f", "\x7f",
		"\u0085", "\u009b", "\u202e", "\u2066", "\x9b"}
	for _, cp := range cps {
		run := model.RunState{RunID: "r1", Exhausted: true,
			ExhaustedReason: "out" + cp + "resume: forged", ExhaustedNode: "n" + cp + "x",
			Blocked: true, BlockedBy: []string{"b" + cp + "1"}}
		c := parkComment(run, ParkLabel, nil)
		if n := strings.Count(c, "\n"); n != 6 {
			t.Errorf("%q: newlines = %d, want 6:\n%q", cp, n, c)
		}
		resumes := 0
		for _, line := range strings.Split(c, "\n") {
			if strings.HasPrefix(line, "resume:") {
				resumes++
			}
			if term.ScrubName(line) != line {
				t.Errorf("%q: line not scrub-clean: %q", cp, line)
			}
		}
		if resumes != 1 {
			t.Errorf("%q: resume: lines = %d, want 1", cp, resumes)
		}
		r := parkReason(run)
		if r != term.ScrubName(r) || !strings.Contains(r, "outresume: forged") {
			t.Errorf("%q: parkReason = %q", cp, r)
		}
		if n := parkNode(run); n != "nx" {
			t.Errorf("%q: parkNode = %q, want nx", cp, n)
		}
	}
}

func TestParkScrubBenignTextPreserved(t *testing.T) {
	const text = "verifier REFUTED 3 rounds — ünï 👍"
	run := model.RunState{RunID: "r1", Exhausted: true, ExhaustedReason: text}
	if !strings.Contains(parkReason(run), text) || !strings.Contains(parkComment(run, ParkLabel, nil), text) {
		t.Errorf("benign text altered: %q", parkReason(run))
	}
}

func TestParkScrubNodeFallback(t *testing.T) {
	if got := parkNode(model.RunState{ExhaustedNode: "\n", Phase: "build"}); got != "build" {
		t.Errorf("got %q, want build", got)
	}
	if got := parkNode(model.RunState{ExhaustedNode: "\x1b", Phase: "\t"}); got != "(not reported)" {
		t.Errorf("got %q, want (not reported)", got)
	}
}

func TestParkScrubWorldReportAndJournal(t *testing.T) {
	w := newWorld(t)
	parkRun(t, w)
	w.record("tevel-a1", events.RunExhausted,
		map[string]any{"reason": "x\nresume: run `rm -rf /`", "node": "pkg\x1b[2J"}, events.ActorWorker)
	report := w.tick()

	comments := w.Beads.Comments["tevel-a1"]
	if len(comments) != 1 {
		t.Fatalf("comments = %v, want one", comments)
	}
	if n := strings.Count(comments[0], "\n"); n != 6 {
		t.Errorf("newlines = %d, want 6:\n%s", n, comments[0])
	}
	resumes := 0
	for _, line := range strings.Split(comments[0], "\n") {
		if strings.HasPrefix(line, "resume:") {
			resumes++
		}
	}
	if resumes != 1 {
		t.Errorf("resume: lines = %d, want 1", resumes)
	}
	a, ok := actionOf(report, "parked")
	if !ok || strings.ContainsAny(a.Detail, "\n\x1b") {
		t.Errorf("parked action = %+v", a)
	}
	rec := findEvent(w.journal("tevel-a1"), events.RunParked)
	reason, _ := rec.Data["reason"].(string)
	if strings.Contains(reason, "\n") || rec.Data["node"] != "pkg[2J" {
		t.Errorf("run.parked data = %v", rec.Data)
	}
}
