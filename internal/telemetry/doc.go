// Package telemetry is shachar's OpenTelemetry foundation.
//
// It builds the trace, metric and log providers the rest of shachar emits
// through. Export is OTLP, over HTTP or gRPC, and is configured by the standard
// OTEL_* environment, merged key by key with the user OTLP config file
// (SHACHAR_TELEMETRY_* keys included); Install describes the precedence and
// the kill switches. With no OTLP endpoint configured no signal exports and
// nothing touches the network.
//
// Telemetry is never fatal: a configuration or export failure is reported as
// at most one line on stderr, Install still returns usable (no-op) providers,
// and nothing in this package panics or exits the process.
package telemetry
