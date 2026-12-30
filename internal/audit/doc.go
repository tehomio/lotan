// Package audit emits structured, secret-redacted, bounded audit log records
// for dynamic fleet operations (harness selection and failover, fleet scaling
// and throttle admission, worker retries, ACP lifecycle, and spawn/reap).
//
// Audit events flow to OpenTelemetry log records by default (via
// telemetry.Current) and may also be mirrored to a private rolling NDJSON
// FileSink. Every string and nested field is scrubbed through internal/redact
// and stripped of control characters before emission; recording is best-effort
// and never panics or aborts a fleet operation.
package audit
