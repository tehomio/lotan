# Proposal: Deterministic Supervisor Flows (`deterministic-supervisor-flows`)

## Problem

`supervisor-runtime` moves always-on housekeeping (heartbeats, Vault renew, `/tmp` cleanup, 10-minute status snapshots) into Go, and `supervisor-plugins` modularizes supervisor workflows into opt-in plugins. However, the six highest-frequency operational workflows — **epic closeout**, **Renovate PR triage/merge**, **mechanical unblocking**, **self-release**, **alert watch**, and **deploy plumbing** — still execute their entire happy paths through LLM turns and ad-hoc shell/SSH commands. Running deterministic state machines through an LLM burns tokens on routine polling and GitHub checks, introduces drift on safety caps (rebase rounds, auto-clear counts, branch resets, `never_unattended` guardrails), and requires SSH to act on remote hosts.

## Scope

### In scope
- **Supervisor forge write boundary (`internal/supervisorforge`):** Dedicated `gh` wrapper strictly for supervisor merge/write operations (`merge --match-head-commit`, `pr edit` title/body, `pr view --json files`, `pr close/reopen`, `release view`/`download`), preserving `NO MERGE BY DESIGN` on `internal/forge.Forge` for `internal/scheduler`.
- **Deterministic Go flow engine (`internal/supervisorflows`) integrated with `internal/supervisorrun`:** Six file-disjoint Go flow state machines registered into `supervisorrun.Runner`, executing every happy path with zero LLM tokens and waking the supervisor LLM with a structured exception payload only on bounded failure/judgment edges.
- **Hub gRPC remote-action relay (`proto/lotan/hub/v1/hub.proto`, `internal/hubclient`, `internal/hubserver`):** Additive `ClearExhausted`, `DrainAdd`, and `KillPane` commands on `HubService.Connect` (plus authenticated Hub HTTP relay routes) so one `lotan supervisor run` can deterministically unblock and run post-deploy actions across remote hosts without SSH.
- **Generic HTTP/JSON alerts feed contract (`lotan.supervisor.alerts.feed/v1`):** Backend-agnostic HTTP/JSON feed polling (and `command` transport parsing) in Go for Alert Watch, with cursor/since watermarks, glob filters, open-bead dedup, occurrence/resolution comments, guardrails, and `drain_mode` admission; legacy `transport = "mcp"` remains supported via scheduled LLM fallback.
- **Local-only `[supervisor.unblock]` plugin (`internal/config`, `internal/cli`, `.lotan/skills/`):** Opt-in local-only configuration (default `enabled = false`), `lotan supervisor unblock [--json]`, and `lotan supervisor self-release run [--json]` explicit trigger.
- **Deploy plumbing & Hub/TUI approval cards:** Deterministic detection of unblocked deploy beads and `lotan ask` deploy approvals, `pending_approvals` cards carrying `blast_radius.py` summaries, approval relay honoring `require_approval = false` while strictly enforcing `never_unattended`, and post-deploy bead closure + dependent unblock.
- **Exception-handler plugin skills (`.lotan/skills/lotan-supervisor*.md`):** Slim built-in supervisor plugin skills to handle only the structured LLM exception edges when `lotan supervisor run` is active, while retaining standalone fallback clarity.

### Out of scope
- Adding merge or PR-edit methods to `internal/forge.Forge` or `internal/github.Client` (scheduler remains strictly `NO MERGE BY DESIGN`).
- Implementing the `zaphon` alerts HTTP feed server itself (tracked as a separate cross-repo follow-up in `tehomio/zaphon`).
- Automatic/untriggered self-releases on every `main` push (Flow #4 is strictly explicit-trigger).
- Replacing `lotan-deploy` preparation/execution logic itself (LLM/subagent still owns deploy plan & execution).

## Settled decisions

1. **Forge merge/write boundary:** Separate `internal/supervisorforge` package wrapping `gh` strictly for supervisor flows (`merge --match-head-commit`, `pr edit`, `pr view --json files`, `pr close/reopen`, `release view`), preserving `NO MERGE BY DESIGN` on `internal/forge.Forge` for `internal/scheduler`.
2. **Go vs LLM escalation boundary:** Go owns every flow state machine and happy path inside `internal/supervisorflows` (registered into `internal/supervisorrun.Runner`) and wakes the supervisor LLM with a structured exception payload only on bounded failure/judgment edges (rebase conflicts, red CI, `delta-spec-unsynced`, `release-failed`, brand-new alerts, deploy plan/exec, non-transient exhaustions).
3. **Remote-host action execution (Flows #3 & #6):** Add authenticated Hub gRPC relay commands (`ClearExhausted`, `DrainAdd`, `KillPane`) on `HubService.Connect` so one `lotan supervisor run` can deterministically unblock and run post-deploy actions on remote hosts without SSH.
4. **Alert Watch transport & generic HTTP API (Flow #5):** Define a generic, backend-agnostic HTTP/JSON alerts feed contract (`transport = "http"`, `lotan.supervisor.alerts.feed/v1`, cursor/since watermark, channel list + messages, optional auth via `credential_env`) so `zaphon` (separate cross-repo follow-up) or any backend can expose alerts natively to Go. Go polls `http` and `command` transports deterministically (watermark, glob filter, open-bead dedup, occurrence/resolution comments, guardrails, `drain_mode` admission) and wakes the LLM only for one-shot diagnosis of brand-new unrecognized alerts; legacy `transport = "mcp"` remains supported via scheduled LLM fallback.
5. **Mechanical Unblocking (Flow #3):** Opt-in local-only `[supervisor.unblock]` (default `enabled = false`, matching `supervisor-plugins` posture) with bounded safety predicates: auto-clear transient exhaustions matching an allowlist (429/rate-limit, DNS/network timeout, GitHub 5xx, already-merged PR/fix; max 2 auto-clears/run), auto-admit non-`needs-spec`/non-`needs-human`/non-`never_unattended` upstream blockers via `drain add`, reap panes stalled >=15m with unchanged screen digest, and cap clean branch resets at 1 before escalating.
6. **Self-Release (Flow #4):** Explicit trigger only — `lotan supervisor self-release run`, Hub control action, or supervisor LLM invoking the deterministic Go runner when a merged `main` fix unblocks a drain; default `tag_prefix = "v"`. Go owns `RELEASE_HOLD` check, tag+push, `release.yml` wait, checksum-verified install + `lotan init --user --yes` + `lotan verify`, `/proc/<pid>/exe --version` conductor re-exec check, and clearing waiting runs.
7. **Deploy Plumbing (Flow #6):** Go owns detecting unblocked deploy beads / `lotan ask` deploy approvals, surfacing structured `pending_approvals` cards in Hub/TUI (with `blast_radius.py` summary), relaying approval, and running post-deploy bead closure check + clearing dependent exhausted/blocked runs. Honors `[supervisor.deploy] require_approval = false` for auto-approve while strictly enforcing `never_unattended` guardrails.

## Blast-radius & rollback summary

- **Expand-then-contract:** Every protobuf message, Hub HTTP route, CLI subcommand, config table (`[supervisor.unblock]`), and flow state machine is strictly additive. All built-in supervisor flows remain opt-in (`enabled = false` by default).
- **Mixed-version compatibility:** Older `lotan loop` clients receiving `ClearExhausted`, `DrainAdd`, or `KillPane` return `ERROR_CODE_UNSUPPORTED`; `supervisorflows` logs the unsupported host and escalates cleanly instead of crashing. Older `lotan-server` instances without the new HTTP relay routes return `404`; local-host flows continue operating directly.
- **Rollback:** Disable any flow via `[supervisor.<flow>] enabled = false` in `~/.lotan/config.toml` (or stop `lotan supervisor run` and fall back to LLM-driven plugin skills). No database migrations or irreversible state mutations occur.

## Sequencing with `supervisor-plugins` and `supervisor-runtime`

- **Immediate (no blockers):** `T1` (`[supervisor.unblock]` config in `supervisor.go`), `T2` (`internal/supervisorforge`), `T3` (Hub gRPC relay commands + HTTP routes), and `T4` (HTTP/JSON alerts feed client) have zero dependencies on `supervisor-plugins` or `supervisor-runtime` and can run in parallel immediately.
- **After `supervisor-runtime`:** `T5` (flow registry + `supervisorrun.Runner` integration), `T7` (Renovate), `T8` (Mechanical Unblocking), `T10` (Alert Watch), and `T13` (Hub UI self-release/deploy triggers) land once `internal/supervisorrun` exists on `main`.
- **After both `supervisor-runtime` and `supervisor-plugins`:** `T6` (Epic Closeout), `T9` (Self-Release), `T11` (Deploy Plumbing), `T12` (registering `unblock` in `internal/config/supervisor_plugins.go` + CLI `unblock` / `self-release run` / runner wiring), and `T14` (updating the plugin skills to exception-handler posture) finalize once `supervisor-plugins` adds `SupervisorCloseout`, `SupervisorSelfRelease`, `SupervisorDeploy`, and `BuiltinSupervisorPlugins()`.
