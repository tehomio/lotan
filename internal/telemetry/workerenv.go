package telemetry

import (
	"net/url"
	"strings"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

// WorkerEnv builds the environment a spawned worker inherits: TRACEPARENT
// (only when ok) naming the worker's derived span inside the session trace,
// and OTEL_RESOURCE_ATTRIBUTES merging existingResourceAttrs with the
// identity attributes. Non-empty identity values replace same-keyed existing
// entries; the retired domain is stripped and tevel.component is always agent.
// The identity keys are spelled under ActiveNamespace (tevel.bead.id, or
// lotan.bead.id under lotan, and so on), and an existing entry under either
// spelling of a set key is replaced, so a worker never carries both.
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

	schema := NewSchema(ActiveNamespace())
	type pair struct {
		k attribute.Key
		v string
	}
	var set []pair
	for _, p := range []pair{
		{AttrBeadID, bead},
		{AttrRunID, run},
		{AttrEpicID, epic},
		{AttrEpicRoot, epicRoot},
		{AttrShacharVersion, shacharVersion},
	} {
		if p.v != "" {
			set = append(set, p)
		}
	}
	set = append(set, pair{AttrComponent, ComponentAgent})

	replaced := map[string]bool{"tevel.domain": true, "lotan.domain": true}
	for _, p := range set {
		replaced[string(p.k)] = true
		replaced[string(lotanSchema.Key(p.k))] = true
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
		parts = append(parts, string(schema.Key(p.k))+"="+url.PathEscape(p.v))
	}
	out["OTEL_RESOURCE_ATTRIBUTES"] = strings.Join(parts, ",")
	return out
}

// LotanOTLPConfigFileEnv names the variable that points the Lotan harness (and
// any other reader of the user OTLP file) at a specific otlp.env instead of the
// user-global one. OTLPConfigFileEnv is its pre-Lotan spelling, exported beside
// it during the rename and read when it is unset.
const (
	LotanOTLPConfigFileEnv = "LOTAN_OTLP_CONFIG_FILE"
	OTLPConfigFileEnv      = "SHACHAR_OTLP_CONFIG_FILE"
)

// WorkerPolicyEnv applies the repository telemetry policy to a worker's
// environment and returns the result as a new map; base is not modified.
// LOTAN_TELEMETRY_NAMESPACE (NamespaceEnv) is always set to ActiveNamespace,
// so the worker and the Lotan extension name telemetry as this process does.
//
// When enabled is false the worker must emit nothing: OTEL_SDK_DISABLED=true is
// set (both the Go SDK and the Lotan extension honour it before reading any
// file) and TRACEPARENT, every OTEL_EXPORTER_OTLP_* variable,
// LOTAN_OTLP_CONFIG_FILE and SHACHAR_OTLP_CONFIG_FILE are removed. When
// enabled and repoOTLPPath is non-empty, LOTAN_OTLP_CONFIG_FILE and
// SHACHAR_OTLP_CONFIG_FILE are both set to it so the worker reads the
// repository's private otlp.env in place of the user-global one.
func WorkerPolicyEnv(enabled bool, repoOTLPPath string, base map[string]string) map[string]string {
	out := make(map[string]string, len(base)+3)
	for k, v := range base {
		out[k] = v
	}
	out[NamespaceEnv] = ActiveNamespace()
	if !enabled {
		for k := range out {
			if k == "TRACEPARENT" || k == LotanOTLPConfigFileEnv || k == OTLPConfigFileEnv || strings.HasPrefix(k, "OTEL_EXPORTER_OTLP_") {
				delete(out, k)
			}
		}
		out["OTEL_SDK_DISABLED"] = "true"
		return out
	}
	if repoOTLPPath != "" {
		out[LotanOTLPConfigFileEnv] = repoOTLPPath
		out[OTLPConfigFileEnv] = repoOTLPPath
	}
	return out
}
