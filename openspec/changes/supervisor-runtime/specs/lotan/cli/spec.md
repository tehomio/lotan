# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: `lotan supervisor run` runs the managed supervisor runtime
`lotan supervisor run [--id ID]` SHALL start the Lotan-managed supervisor runner using local `[supervisor.runtime]` configuration, maintain `~/.lotan/supervisor/runtime-state.json` and the local supervisor registry, execute deterministic maintenance loops (heartbeat, opt-in Vault renew, `/tmp` cleanup, periodic status snapshot) without invoking the LLM on quiet cycles, drive the configured harness subprocess for actionable wakes and human input, connect outbound to `lotan-server` when `[server] enabled` is `true`, and deregister cleanly on `SIGINT`/`SIGTERM`. Invalid or committed-layer-refused `[supervisor.runtime]` config SHALL exit `2`.

#### Scenario: Clean shutdown deregisters supervisor and removes attach socket
- **WHEN** `lotan supervisor run --id sup-1` receives `SIGTERM`
- **THEN** it stops the harness subprocess, removes `sup-1` from the local supervisor registry, closes its local attach socket, and exits `0`

#### Scenario: Unreachable or older hub does not prevent local operation
- **WHEN** `[server] enabled = true` and the hub is unreachable or returns gRPC `Unimplemented` for `SupervisorConnect`
- **THEN** `lotan supervisor run` remains running, continues deterministic loops, and accepts local `lotan supervisor attach` connections

### Requirement: `lotan supervisor attach` attaches a local TUI to a running supervisor
`lotan supervisor attach [--id ID]` SHALL connect to the running supervisor's private Unix domain socket, display the current context meter, active skills/plugins, in-flight subagents, pending approvals, and live chat/wake stream, and allow the operator to send chat messages, approve or reject pending prompts, and trigger manual context trim or session recycle. Missing or inaccessible sockets SHALL exit non-zero with a clear diagnostic.

#### Scenario: Operator sends a message and approves a pending prompt via attach
- **WHEN** a running supervisor has a pending deploy approval and an operator connects with `lotan supervisor attach` and submits an approval decision
- **THEN** the decision is delivered over the Unix socket, persisted in `runtime-state.json`, and wakes the supervisor runtime
