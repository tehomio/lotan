package sessiontrace

import (
	"sort"

	"go.opentelemetry.io/otel/codes"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/telemetry"
)

// envWaitKind pairs a wait kind with its opening and closing event.
type envWaitKind struct{ kind, open, close string }

// envWaitKinds lists every wait kind.
var envWaitKinds = []envWaitKind{
	{"input", events.InputRequested, events.InputAnswered},
	{"blocked", events.RunBlocked, events.RunUnblocked},
	{"stalled", events.RunStalled, events.RunUnstalled},
	{"memory_wedged", events.RunMemoryWedged, events.RunMemoryRecovered},
}

// envMaxWaitSpans caps the wait spans of one session, all kinds together.
const envMaxWaitSpans = 256

// envWaitBudget keeps wait spans up to envMaxWaitSpans and notes a drop.
type envWaitBudget struct {
	kept      int
	truncated bool
}

// keep reports whether one more wait fits, recording a drop when it does not.
func (b *envWaitBudget) keep() bool {
	if b.kept < envMaxWaitSpans {
		b.kept++
		return true
	}
	b.truncated = true
	return false
}

// envWaitSpans returns the wait spans of the session, ordered by open seq, and
// whether the cap dropped one. Within a kind each close pairs with the oldest
// unpaired open (a close with none is ignored), and on a Final fold every open
// left unpaired closes at the session end. The first envMaxWaitSpans pairings
// in closing-record order are kept, then (Final) unpaired opens in kind order
// while room remains; the bool reports a dropped wait. Records are
// append-only, so the kept set is stable across incremental folds.
func envWaitSpans(sv sessionView) ([]envWait, bool) {
	queues := make([][]int, len(envWaitKinds))
	perKind := make([][]envWait, len(envWaitKinds))
	var budget envWaitBudget
	for i := range sv.Records {
		envPairWaits(sv, i, queues, perKind, &budget)
	}
	if sv.Final {
		envKeepUnpaired(sv, queues, perKind, &budget)
	}
	var out []envWait
	for _, ws := range perKind {
		out = append(out, ws...)
	}
	sort.SliceStable(out, func(a, b int) bool { return out[a].OpenSeq < out[b].OpenSeq })
	return out, budget.truncated
}

// envKeepUnpaired closes every still-unpaired open at the session end, in kind
// order, while budget allows.
func envKeepUnpaired(sv sessionView, queues [][]int, perKind [][]envWait, budget *envWaitBudget) {
	for k, wk := range envWaitKinds {
		for _, o := range queues[k] {
			if budget.keep() {
				perKind[k] = append(perKind[k], envWaitSpan(sv, wk, o, -1))
			}
		}
	}
}

// envPairWaits applies record i to every wait kind: an open joins the kind's
// queue, and a close pairs with the oldest unpaired open while budget allows.
func envPairWaits(sv sessionView, i int, queues [][]int, perKind [][]envWait, budget *envWaitBudget) {
	r := sv.Records[i]
	for k, wk := range envWaitKinds {
		switch {
		case r.Event == wk.open:
			queues[k] = append(queues[k], i)
		case r.Event == wk.close && len(queues[k]) > 0:
			o := queues[k][0]
			queues[k] = queues[k][1:]
			if budget.keep() {
				perKind[k] = append(perKind[k], envWaitSpan(sv, wk, o, i))
			}
		}
	}
}

// envWaitSpan builds the wait opened by Records[openIdx] and closed by
// Records[closeIdx] (-1: the session end). A parked session's open wait is
// OK, not incomplete.
func envWaitSpan(sv sessionView, wk envWaitKind, openIdx, closeIdx int) envWait {
	sp := Span{
		Name:           "wait " + wk.kind,
		Identity:       telemetry.IdentityWait(wk.kind, sv.Records[openIdx].Seq),
		ParentIdentity: telemetry.IdentityRun,
		Start:          sv.Times[openIdx],
		Attrs:          append(envNewAttrs(sv, 1), telemetry.AttrWaitKind.String(wk.kind)),
	}
	w := envWait{Kind: wk.kind, OpenSeq: sv.Records[openIdx].Seq}
	if closeIdx < 0 && sv.EndKind == OutcomeParked {
		sp.End = sv.End
		sp.Status = codes.Ok
		w.envSpan = envSpan{Span: sp, CloseSeq: sv.EndSeq, OpenAtEnd: true}
		return w
	}
	seq, open := envFinish(sv, &sp, closeIdx)
	w.envSpan = envSpan{Span: sp, CloseSeq: seq, OpenAtEnd: open}
	return w
}
