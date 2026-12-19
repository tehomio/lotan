# lotan/harness Specification Delta

## ADDED Requirements

### Requirement: Supervisor runtime context windowing in the Lotan Pi extension
When `LOTAN_SUPERVISOR_RUNTIME=1` is present in the harness process environment, the Lotan Pi extension SHALL cancel built-in lossy auto-compaction in `session_before_compact` and SHALL apply chunked turn-boundary context trimming in `context`: messages at or below the configured high watermark SHALL pass through unmodified, and messages above the high watermark SHALL drop the oldest contiguous completed turns down to the target watermark without splitting tool call/result pairs while pinning system instructions, active skills, and the compact operational state snapshot. When `LOTAN_SUPERVISOR_RUNTIME` is unset or not `"1"`, these handlers SHALL be no-ops.

#### Scenario: Interactive and worker sessions are unaffected
- **WHEN** Pi loads the Lotan extension without `LOTAN_SUPERVISOR_RUNTIME=1`
- **THEN** `session_before_compact` is not cancelled and `context` messages are not modified

#### Scenario: Over-watermark supervisor turn trims in a single chunk without splitting tool calls
- **WHEN** `LOTAN_SUPERVISOR_RUNTIME=1` is set and outgoing messages exceed the high watermark
- **THEN** the extension drops oldest completed turns until at or below the target watermark, preserves the pinned system/skills/state prefix and intact tool call/result pairs, and leaves subsequent turns below the high watermark unmodified
