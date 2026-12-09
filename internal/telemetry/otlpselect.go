package telemetry

import (
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
)

// The export protocols an ExportPlan selects between.
const (
	// ProtocolHTTPProtobuf is OTLP over HTTP with protobuf bodies, the
	// default when no protocol is set.
	ProtocolHTTPProtobuf = "http/protobuf"
	// ProtocolGRPC is OTLP over gRPC.
	ProtocolGRPC = "grpc"
)

// ErrCleartextEndpoint is wrapped by the PlanExport error refusing a
// file-sourced endpoint that would carry the file's headers in plain text.
var ErrCleartextEndpoint = errors.New(RuleCleartextEndpoint)

// SignalExport is one signal's part of an ExportPlan.
type SignalExport struct {
	// On reports whether the signal exports.
	On bool
	// URL is the endpoint the signal exports to when On: under
	// http/protobuf its own endpoint verbatim, or else the general endpoint
	// joined with v1/<signal>; under grpc its own or the general endpoint
	// verbatim.
	URL string
	// ExplicitURL reports whether URL must be given to the exporter as an
	// option: always under grpc, and under http/protobuf when the endpoint
	// URL derives from is file-sourced (the SDK reads only the
	// environment). When false the exporter's own environment reading
	// arrives at URL.
	ExplicitURL bool
	// Headers are the decoded user-file headers to give the exporter as
	// HTTP headers or gRPC metadata; nil when the headers do not come from
	// the file or the signal's own OTEL_EXPORTER_OTLP_<SIGNAL>_HEADERS
	// environment variable is set, in which case the exporter reads the
	// environment itself.
	Headers map[string]string
}

// ExportPlan is the per-signal export selection PlanExport makes.
type ExportPlan struct {
	// Protocol is ProtocolHTTPProtobuf or ProtocolGRPC; empty when no
	// signal exports.
	Protocol string
	// Traces, Metrics and Logs are the three signals' plans.
	Traces, Metrics, Logs SignalExport
}

// Exporting reports whether at least one signal exports.
func (p ExportPlan) Exporting() bool { return p.Traces.On || p.Metrics.On || p.Logs.On }

// planSignal is one signal as PlanExport sees it: its lower-case name (the
// OTLP/HTTP path element), the upper-case name in its environment variables,
// its endpoint key and resolved endpoint.
type planSignal struct {
	name, upper, key string
	endpoint         OTLPValue
}

// planEndpoint is one endpoint key and its resolved value.
type planEndpoint struct {
	key string
	v   OTLPValue
}

// PlanExport turns the resolved settings s (ResolveOTLP) into the per-signal
// export plan, implementing contract export-selection so Install only
// executes it and the harness extension can mirror it case for case. getenv
// looks up the environment-only OTEL_EXPORTER_OTLP_<SIGNAL>_HEADERS
// variables; path is the user file's path, named in errors about its values.
// It is pure: it reads no file and dials nothing.
//
// With the disabled marker or OTEL_SDK_DISABLED=true nothing exports. A
// signal exports when the general endpoint or its own endpoint resolves
// non-blank (each key resolved env-before-file by ResolveOTLP) and it is not
// listed in SHACHAR_TELEMETRY_SIGNALS_OFF, even when the environment names
// an endpoint for it. When no signal exports the plan is empty and no check
// runs (today's silent no-op). Otherwise, in order:
//
//   - the protocol must be unset, http/protobuf or grpc (surrounding blanks
//     ignored); another environment value is named in the error, a
//     file-sourced one is reported by the file's path only;
//   - when the headers come from the file, every endpoint key the file sets
//     must pass today's cleartext rule (https, or http only to localhost, a
//     canonical 127.x.x.x literal or [::1]) under both protocols; the error
//     wraps ErrCleartextEndpoint. ReadOTLPFile already refuses such a file,
//     so this holds for settings built any other way;
//   - every set endpoint key, in general, traces, metrics, logs order, must
//     be a URL with a scheme and host and no surrounding whitespace (today's
//     checkURL), whether or not its signal exports;
//   - under grpc every set endpoint key must also be http:// or https://
//     host[:port] with an empty or "/" path and no user info, query or
//     fragment; https means TLS and http plaintext.
//
// Each error names the key and the rule, never an endpoint or header value.
// Under http/protobuf a signal's own endpoint is used verbatim and the
// general one gets /v1/<signal> appended; under grpc either is used
// verbatim. File headers go to every exporting signal whose own
// OTEL_EXPORTER_OTLP_<SIGNAL>_HEADERS variable is unset (planSignalExport
// applies the rule); headers from the environment are left to the exporters, which read
// them themselves. With today's environment and today's three-key file the
// plan selects today's signals, URLs and headers.
func PlanExport(s OTLPSettings, getenv func(string) string, path string) (ExportPlan, error) {
	if s.Disabled || s.SDKDisabled {
		return ExportPlan{}, nil
	}
	sigs := planSignals(s)
	on, some := signalsOn(s, sigs)
	if !some {
		return ExportPlan{}, nil
	}
	proto, err := planProtocol(s.Protocol, path)
	if err != nil {
		return ExportPlan{}, err
	}
	endpoints := planEndpoints(s, sigs)
	headers, err := planFileHeaders(s.Headers, endpoints, path)
	if err != nil {
		return ExportPlan{}, err
	}
	if err := checkPlanEndpoints(proto, endpoints); err != nil {
		return ExportPlan{}, err
	}
	return buildPlan(proto, s.Endpoint, sigs, on, headers, getenv), nil
}

// planSignals lists the three signals of s in traces, metrics, logs order.
func planSignals(s OTLPSettings) []planSignal {
	return []planSignal{
		{name: otlpSignalNames[0], upper: otlpSignalTraces, key: otlpTracesEndpointKey, endpoint: s.TracesEndpoint},
		{name: otlpSignalNames[1], upper: otlpSignalMetrics, key: otlpMetricsEndpointKey, endpoint: s.MetricsEndpoint},
		{name: otlpSignalNames[2], upper: otlpSignalLogs, key: otlpLogsEndpointKey, endpoint: s.LogsEndpoint},
	}
}

// signalsOn reports, per signal, whether it exports — the general or its own
// endpoint resolves non-blank and it is not in SignalsOff — and whether any
// signal does.
func signalsOn(s OTLPSettings, sigs []planSignal) ([]bool, bool) {
	general := strings.TrimSpace(s.Endpoint.Value) != ""
	on := make([]bool, len(sigs))
	some := false
	for i, sig := range sigs {
		on[i] = (general || strings.TrimSpace(sig.endpoint.Value) != "") && !slices.Contains(s.SignalsOff, sig.name)
		some = some || on[i]
	}
	return on, some
}

// planEndpoints lists every endpoint key in general, traces, metrics, logs
// order.
func planEndpoints(s OTLPSettings, sigs []planSignal) []planEndpoint {
	endpoints := []planEndpoint{{otlpEndpointKey, s.Endpoint}}
	for _, sig := range sigs {
		endpoints = append(endpoints, planEndpoint{sig.key, sig.endpoint})
	}
	return endpoints
}

// planFileHeaders returns the decoded headers when they come from the file,
// after refusing any file-sourced endpoint that fails the cleartext rule;
// nil otherwise.
func planFileHeaders(h OTLPValue, endpoints []planEndpoint, path string) (map[string]string, error) {
	if h.Source != SourceFile || h.Value == "" {
		return nil, nil
	}
	for _, e := range endpoints {
		if e.v.Source == SourceFile && e.v.Value != "" && !otlpEndpointProtected(e.v.Value) {
			return nil, fmt.Errorf("%s from %s: %w", e.key, path, ErrCleartextEndpoint)
		}
	}
	headers, err := ParseHeaders(h.Value)
	if err != nil {
		return nil, fmt.Errorf("%s from %s: %s", otlpHeadersKey, path, RuleHeaders)
	}
	return headers, nil
}

// checkPlanEndpoints runs checkURL on every endpoint, then under grpc the
// grpc shape check on every set one.
func checkPlanEndpoints(proto string, endpoints []planEndpoint) error {
	for _, e := range endpoints {
		if err := checkURL(e.key, e.v.Value); err != nil {
			return err
		}
	}
	if proto != ProtocolGRPC {
		return nil
	}
	for _, e := range endpoints {
		if e.v.Value != "" && !grpcEndpointShape(e.v.Value) {
			return fmt.Errorf(`%s is not a valid grpc endpoint (http:// or https:// host[:port] with an empty or "/" path)`, e.key)
		}
	}
	return nil
}

// buildPlan assembles the plan from the exporting signals.
func buildPlan(proto string, general OTLPValue, sigs []planSignal, on []bool, headers map[string]string, getenv func(string) string) ExportPlan {
	plan := ExportPlan{Protocol: proto}
	out := []*SignalExport{&plan.Traces, &plan.Metrics, &plan.Logs}
	for i, sig := range sigs {
		if on[i] {
			*out[i] = planSignalExport(proto, general, sig, headers, getenv)
		}
	}
	return plan
}

// planProtocol returns the effective protocol, ProtocolHTTPProtobuf when
// unset. Another value is refused: an environment-sourced one is named in
// the error, a file-sourced one is reported by the file's path only.
func planProtocol(proto OTLPValue, path string) (string, error) {
	switch v := strings.TrimSpace(proto.Value); v {
	case "", ProtocolHTTPProtobuf:
		return ProtocolHTTPProtobuf, nil
	case ProtocolGRPC:
		return ProtocolGRPC, nil
	default:
		if proto.Source == SourceFile {
			return "", fmt.Errorf("%s from %s is not supported (only %s or %s)", otlpProtocolKey, path, ProtocolHTTPProtobuf, ProtocolGRPC)
		}
		return "", fmt.Errorf("%s=%s is not supported (only %s or %s)", otlpProtocolKey, v, ProtocolHTTPProtobuf, ProtocolGRPC)
	}
}

// grpcEndpointShape reports whether endpoint is http:// or https://
// host[:port] with an empty or "/" path and no user info, query or fragment,
// the shape otlpGRPCTransport accepts.
func grpcEndpointShape(endpoint string) bool {
	u, err := url.Parse(endpoint)
	if err != nil || u.Opaque != "" || u.User != nil || u.Host == "" {
		return false
	}
	if !grpcEmptyTail(u) {
		return false
	}
	return u.Scheme == "http" || u.Scheme == "https"
}

// grpcEmptyTail reports whether u has an empty or "/" path and no query or
// fragment.
func grpcEmptyTail(u *url.URL) bool {
	return (u.Path == "" || u.Path == "/") && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

// planSignalExport plans one exporting signal: its own endpoint when that
// resolves non-blank, else the general one, and the file headers unless its
// own headers variable is set. Every endpoint has passed checkURL, so
// joining the signal path onto the general one cannot fail.
func planSignalExport(proto string, general OTLPValue, sig planSignal, headers map[string]string, getenv func(string) string) SignalExport {
	var se SignalExport
	se.On = true
	switch {
	case strings.TrimSpace(sig.endpoint.Value) != "":
		se.URL = sig.endpoint.Value
		se.ExplicitURL = proto == ProtocolGRPC || sig.endpoint.Source == SourceFile
	case proto == ProtocolGRPC:
		se.URL = general.Value
		se.ExplicitURL = true
	default:
		se.URL, _ = otlpSignalURL(general.Value, sig.name)
		se.ExplicitURL = general.Source == SourceFile
	}
	if headers != nil && strings.TrimSpace(getenv("OTEL_EXPORTER_OTLP_"+sig.upper+"_HEADERS")) == "" {
		se.Headers = headers
	}
	return se
}
