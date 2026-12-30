// Package builtin provides the compiled-in, zero-external-dependency watcher
// plugins: HTTP/JSON probes and *arr remediations, PromQL instant queries and
// threshold/capacity-runway probes, Loki range log queries, Alertmanager
// maintenance silences, pure-Go Kubernetes REST probes/logs/Flux+VSO change
// correlation, and SSRF-guarded Discord, Slack, and HMAC-signed Webhook
// notifiers.
package builtin
