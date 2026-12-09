// Package runrecord is the one schema of the shachar run record (record.json,
// schema_version 1) and the canonical form of its configuration fingerprint.
//
// A run record is the comparable per-run summary of one Research, Build or
// Deploy run: time split into five classes that sum to wall seconds, counts,
// per-invocation workflow, step and phase rows, token rows, typed quality
// signals, pull-request facts and the configuration fingerprint. Every field
// that could not be derived is null (or absent from a list) and is named in
// the record's gaps; a gap is never a guessed value.
//
// The package reads no file, network, clock, tracker or scheduler state. The
// fingerprint components come only from the run's own spawn-time journal
// events, never from the binary that archives or backfills the run.
//
// The record holds no dollar amount and no prompt, message, tool, question,
// title or finding text.
//
// The requirements live in the shachar/observability spec, Run record
// requirements (R14).
package runrecord
