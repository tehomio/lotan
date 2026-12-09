package telemetry

import (
	"net/url"
	"strings"

	"go.opentelemetry.io/otel/trace"
)

// WorkerEnv builds the environment a spawned worker inherits: TRACEPARENT
// (only when ok) naming the worker's derived span inside the session trace,
// and OTEL_RESOURCE_ATTRIBUTES merging existingResourceAttrs with the
// identity attributes. Non-empty identity values replace same-keyed existing
// entries; the retired domain is stripped and tevel.component is always agent.
// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
func WorkerEnv(session Session, ok bool, spawn, bead, run, _, epic, epicRoot, shacharVersion string, existingResourceAttrs string) map[string]string {
	out := map[string]string{}
	if ok {
		out["TRACEPARENT"] = Traceparent(trace.NewSpanContext(trace.SpanContextConfig{
			TraceID:    session.TraceID,
			SpanID:     DeriveSpanID(session.TraceID, IdentityWorker(spawn)),
			TraceFlags: trace.FlagsSampled,
		}))
	}

	type pair struct{ k, v string }
	var set []pair
	for _, p := range []pair{
		{string(AttrBeadID), bead},
		{string(AttrRunID), run},
		{string(AttrEpicID), epic},
		{string(AttrEpicRoot), epicRoot},
		{string(AttrShacharVersion), shacharVersion},
	} {
		if p.v != "" {
			set = append(set, p)
		}
	}
	set = append(set, pair{string(AttrComponent), ComponentAgent})

	replaced := map[string]bool{"tevel.domain": true}
	for _, p := range set {
		replaced[p.k] = true
	}
	var parts []string
	for _, entry := range strings.Split(existingResourceAttrs, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		key := entry
		if i := strings.Index(entry, "="); i >= 0 {
			key = strings.TrimSpace(entry[:i])
		}
		if replaced[key] {
			continue
		}
		parts = append(parts, entry)
	}
	for _, p := range set {
		parts = append(parts, p.k+"="+url.PathEscape(p.v))
	}
	out["OTEL_RESOURCE_ATTRIBUTES"] = strings.Join(parts, ",")
	return out
}
