# lotan/payload Specification Delta

## ADDED Requirements

### Requirement: Hidden `lotan-supervisor-unblock` plugin skill and exception-handler posture
The embedded payload SHALL include `.lotan/skills/lotan-supervisor-unblock.md` with `disable-model-invocation: true` (0 passive context bytes), and the built-in supervisor plugin skills SHALL document handling structured `lotan.supervisor.wake/v1` exceptions emitted by `internal/supervisorflows` when running under `lotan supervisor run`.

#### Scenario: `lotan-supervisor-unblock` adds zero passive context bytes
- **WHEN** `mise run go:adapters:render` and `mise run go:context:lint` run on the payload skills
- **THEN** `lotan-supervisor-unblock` renders with `disable-model-invocation: true` and contributes `0` passive context bytes
