package sessiontrace

import (
	"slices"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/telemetry"
)

// envSpan is a synthesized span with the seq of the record that closed it.
// CloseSeq is sv.EndSeq for a span closed by the session end, and OpenAtEnd
// is true for exactly those spans.
type envSpan struct {
	Span      Span
	CloseSeq  int64
	OpenAtEnd bool
}

// envWait is a wait span with its kind and the seq of the record that opened it.
type envWait struct {
	envSpan
	Kind    string
	OpenSeq int64
}

// envWorker is a worker span with its spawn and the seq of its worker.started.
type envWorker struct {
	envSpan
	Spawn    string
	StartSeq int64
}

// envMaxBlockedBy caps the tevel.run.blocked_by slice.
const envMaxBlockedBy = 16

// envNewAttrs returns a fresh copy of sv.Common with room for more.
func envNewAttrs(sv sessionView, extra int) []attribute.KeyValue {
	out := make([]attribute.KeyValue, 0, len(sv.Common)+extra+1)
	out = append(out, sv.Common...)
	if kv, ok := sessionDrainEpic(sv.Records); ok {
		out = append(out, kv)
	}
	return out
}

// envFinish applies the general closing rule: a span closed by a record is Ok,
// and one still open at the end is incomplete and Error.
func envFinish(sv sessionView, sp *Span, closeIdx int) (closeSeq int64, openAtEnd bool) {
	if closeIdx >= 0 {
		sp.End = sv.Times[closeIdx]
		sp.Status = codes.Ok
		return sv.Records[closeIdx].Seq, false
	}
	sp.End = sv.End
	sp.Attrs = append(sp.Attrs, telemetry.AttrSpanIncomplete.Bool(true))
	sp.Status = codes.Error
	sp.StatusDescription = statusIncomplete
	return sv.EndSeq, true
}

// envStageRows is the milestone ladder, in order.
var envStageRows = []struct {
	name, open string
	close      []string
}{
	{"claim_to_worktree", events.RunClaimed, []string{events.RunWorktreeReady}},
	{"worktree_to_spawn", events.RunWorktreeReady, []string{events.RunSpawned}},
	{"spawn_to_agent", events.RunSpawned, []string{events.WorkerStarted}},
	{"agent_to_pr", events.WorkerStarted, []string{events.WorkerPR}},
	{"pr_to_bead_closed", events.WorkerPR, []string{events.RunBeadClosed}},
	{"bead_closed_to_reap", events.RunBeadClosed, []string{events.RunReaped, events.RunReleased}},
}

// envStageSpans returns the stage spans of the session.
func envStageSpans(sv sessionView) []envSpan {
	var out []envSpan
	for _, row := range envStageRows {
		openIdx := envFindEvent(sv, 0, row.open)
		if openIdx < 0 {
			continue
		}
		closeIdx := envFindEvent(sv, openIdx+1, row.close...)
		if closeIdx < 0 && !sv.Final {
			continue
		}
		sp := Span{
			Name:           "stage " + row.name,
			Identity:       telemetry.IdentityStage(row.name),
			ParentIdentity: telemetry.IdentityRun,
			Start:          sv.Times[openIdx],
			Attrs:          envNewAttrs(sv, 1),
		}
		seq, open := envFinish(sv, &sp, closeIdx)
		out = append(out, envSpan{Span: sp, CloseSeq: seq, OpenAtEnd: open})
	}
	return out
}

// envFindEvent is the index of the first record at or after from whose event
// is one of evs, else -1.
func envFindEvent(sv sessionView, from int, evs ...string) int {
	for i := from; i < len(sv.Records); i++ {
		if slices.Contains(evs, sv.Records[i].Event) {
			return i
		}
	}
	return -1
}

// envRunStatus derives the run span status from the records after the opener:
// a failed worker wins over a non-zero exit, which wins over a lost ending.
func envRunStatus(sv sessionView) (codes.Code, string) {
	failed, exitErr := false, false
	for _, r := range sv.Records[1:] {
		switch r.Event {
		case events.WorkerFailed:
			failed = true
		case events.WorkerFinished:
			if envExitNonZero(r) {
				exitErr = true
			}
		}
	}
	switch {
	case failed:
		return codes.Error, statusWorkerFailed
	case exitErr:
		return codes.Error, statusWorkerExit
	case sv.Lost:
		return codes.Error, statusRunLost
	}
	return codes.Ok, ""
}

// envExitNonZero reports whether r carries a non-zero exit_code.
func envExitNonZero(r events.Event) bool {
	v, ok := dataInt(r.Data, "exit_code")
	return ok && v != 0
}

// envBlockedBy returns the blocked_by tokens of the last run.blocked.
func envBlockedBy(sv sessionView) []string {
	var last *events.Event
	for i := range sv.Records {
		if sv.Records[i].Event == events.RunBlocked {
			last = &sv.Records[i]
		}
	}
	if last == nil {
		return nil
	}
	list, _ := last.Data["blocked_by"].([]any)
	var out []string
	for _, el := range list {
		s, ok := el.(string)
		if !ok {
			continue
		}
		tok, ok := telemetry.SafeToken(s)
		if !ok {
			continue
		}
		out = append(out, tok)
		if len(out) == envMaxBlockedBy {
			break
		}
	}
	return out
}

// envRunResult classifies how the run ended; the first matching rule wins.
func envRunResult(sv sessionView, top telemetry.WorkflowOutcome, topSupersedes bool) telemetry.RunResult {
	if code, desc := envRunStatus(sv); code == codes.Error && desc != statusRunLost {
		return telemetry.RunFailed
	}
	if sv.Lost {
		return telemetry.RunLost
	}
	if sv.Released {
		return telemetry.RunReleased
	}
	if sv.ParkedOn == parkedOnBlocked || top == telemetry.WorkflowBlocked {
		return telemetry.RunBlocked
	}
	if sv.ParkedOn == parkedOnExhausted || top == telemetry.WorkflowExhausted {
		return telemetry.RunExhausted
	}
	if top == telemetry.WorkflowSuperseded && topSupersedes {
		return telemetry.RunSuperseded
	}
	return envLandedResult(sv)
}

// envLandedResult classifies a run no earlier rule matched by whether it
// opened a PR and closed its bead.
func envLandedResult(sv sessionView) telemetry.RunResult {
	hasPR, closed := false, false
	for _, r := range sv.Records {
		switch r.Event {
		case events.WorkerPR:
			hasPR = true
		case events.RunBeadClosed:
			closed = true
		}
	}
	switch {
	case hasPR && closed:
		return telemetry.RunLanded
	case closed:
		return telemetry.RunClosedWithoutPR
	}
	return telemetry.RunAbandoned
}

// envIncidents maps each incident event to its run-span count attribute, in
// the order the attributes are written.
var envIncidents = []struct {
	event string
	key   attribute.Key
}{
	{events.RunLost, telemetry.AttrRunIncidentsLost},
	{events.RunRevived, telemetry.AttrRunIncidentsRevives},
	{events.RunStalled, telemetry.AttrRunIncidentsStalls},
	{events.RunBlocked, telemetry.AttrRunIncidentsBlocks},
	{events.RunExhausted, telemetry.AttrRunIncidentsExhaustions},
	{events.RunBriefed, telemetry.AttrRunIncidentsBriefs},
	{events.WorkerPhase, telemetry.AttrRunIncidentsPhases},
	{events.InputRequested, telemetry.AttrRunIncidentsQuestions},
	{events.RunPRState, telemetry.AttrRunIncidentsPRUpdates},
}

// envRunSpan builds the root run span.
func envRunSpan(sv sessionView, run model.RunState, result telemetry.RunResult) Span {
	attrs := envNewAttrs(sv, 24)
	if sv.SessionOutcome != "" {
		attrs = append(attrs, telemetry.AttrSessionOutcome.String(sv.SessionOutcome))
	}
	if sv.ReleaseKind != "" {
		attrs = append(attrs, telemetry.AttrSessionReleaseReason.String(string(sv.ReleaseKind)))
	}
	attrs = append(attrs, telemetry.AttrRunResult.String(string(result)))
	if by := envBlockedBy(sv); len(by) > 0 {
		attrs = append(attrs, telemetry.AttrRunBlockedBy.StringSlice(by))
	}
	attrs = envRunStateAttrs(attrs, run)
	counts, evs, capped := envIncidentCounts(sv)
	for _, inc := range envIncidents {
		attrs = append(attrs, inc.key.Int64(counts[inc.event]))
	}
	if sv.Truncated || capped {
		attrs = append(attrs, telemetry.AttrRunTruncated.Bool(true))
	}
	if sv.FocusEpic != "" {
		attrs = append(attrs, telemetry.AttrFocusEpic.String(sv.FocusEpic))
	}
	code, desc := envRunStatus(sv)
	return Span{
		Name: "run", Identity: telemetry.IdentityRun,
		Start: sv.Start, End: sv.End,
		Attrs: attrs, Events: evs, Links: envRunLinks(sv),
		Status: code, StatusDescription: desc,
	}
}

// envRunStateAttrs appends the replayed run's exit code and PR attributes, when
// present, to attrs.
func envRunStateAttrs(attrs []attribute.KeyValue, run model.RunState) []attribute.KeyValue {
	if run.ExitCode != nil {
		attrs = append(attrs, telemetry.AttrRunExitCode.Int64(*run.ExitCode))
	}
	if run.PR != nil {
		attrs = append(attrs,
			telemetry.AttrRunPRNumber.Int64(run.PR.Number),
			telemetry.AttrRunPRState.String(string(run.PR.State)),
			telemetry.AttrRunPRCI.String(string(run.PR.CI)))
	}
	return attrs
}

// envMaxIncidentEvents caps the run span's incident span events; the counts
// stay exact.
const envMaxIncidentEvents = 128

// envIncidentCounts counts the incident records after the opener per event and
// returns one span event for each of the last envMaxIncidentEvents incidents,
// in record order. capped is true when older incidents were left without a
// span event.
func envIncidentCounts(sv sessionView) (counts map[string]int64, evs []SpanEvent, capped bool) {
	counts = map[string]int64{}
	var idx []int
	for i := 1; i < len(sv.Records); i++ {
		if r := sv.Records[i]; envIsIncident(r.Event) {
			counts[r.Event]++
			idx = append(idx, i)
		}
	}
	if len(idx) > envMaxIncidentEvents {
		idx, capped = idx[len(idx)-envMaxIncidentEvents:], true
	}
	for _, i := range idx {
		r := sv.Records[i]
		evs = append(evs, SpanEvent{
			Name: r.Event, Time: sv.Times[i],
			Attrs: telemetry.JournalDataAttrs(r.Data),
		})
	}
	return counts, evs, capped
}

// envIsIncident reports whether event is one of envIncidents.
func envIsIncident(event string) bool {
	for _, inc := range envIncidents {
		if inc.event == event {
			return true
		}
	}
	return false
}

// envRunLinks links the run span to the previous session's run span and to
// the focus span it ran under, when present.
func envRunLinks(sv sessionView) []trace.SpanContext {
	var links []trace.SpanContext
	if sv.Session.Previous != nil {
		links = append(links, *sv.Session.Previous)
	}
	if sv.FocusLink != nil {
		links = append(links, *sv.FocusLink)
	}
	return links
}
