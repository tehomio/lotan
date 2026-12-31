# Lotan Specification Realm

`openspec/specs/lotan/` is the canonical specification realm for `tehomio/lotan`.
Capabilities use a leaf-only bounded-context taxonomy: focused capabilities live at
`lotan/<domain>/spec.md`, and larger domains are split into leaf-only subdomains at
`lotan/<domain>/<subdomain>/spec.md` (no directory holding a `spec.md` may also have
nested descendant `spec.md` files). OpenSpec validates and archives nested `spec.md`
paths directly and ignores this `README.md`.

A domain's **public surfaces** are the contracts consumed outside `lotan`'s own code
(harness adapters, dashboards, operators, CI pipelines, or other processes). Only a
capability-level change to a registered domain's public surface requires an OpenSpec
change; editing this index is a no-spec documentation change. For historical change
deltas and rationale, see `openspec/changes/archive/`.

## Domain & Subdomain Index

### `lotan/admission`
- **Specs:** `admission/drains-and-priority/spec.md`, `admission/research-and-hub/spec.md`, `admission/closeout-and-acceptance/spec.md`
- **Owns:** bead dispatch eligibility, drains and priority ceilings, pauses, parking labels, Research admission, hub bead dispatch and lease fencing, and epic closeout/acceptance gates.
- **Public surfaces:** bead label vocabulary, `[selection]` configuration, drain/closeout states, and hub lease dispatch semantics.
- **Code paths:** `internal/selection/`, `internal/drains/`, `internal/hubdispatch/`, `.agents/lotan.toml`, `docs/scheduler-lifecycle-selection.md`, `docs/scheduler-drains.md`

### `lotan/bench`
- **Spec:** `bench/spec.md`
- **Owns:** portable N-arm agentic benchmark datasets, offline validation, counterbalanced planning, `--approve-model-run` trial execution, deterministic grading, Pareto verdicts, and committed snapshots.
- **Public surfaces:** dataset layout (`bench.toml`, `tasks/*.toml`, `snapshots/`), `lotan.bench.*/v1` JSON schemas, and verdict vocabulary (`keep`, `revise`, `reject`, `run-more`).
- **Code paths:** `internal/bench/`, `internal/releasegolden/`, `internal/evalcore/`, `internal/pricing/`, `internal/cli/bench_cmd.go`, `.agents/benchmarks/`, `docs/scheduler-bench.md`

### `lotan/cli`
- **Specs:** `cli/core/spec.md`, `cli/drains/spec.md`, `cli/supervisor/spec.md`, `cli/release/spec.md`, `cli/suites/spec.md`
- **Owns:** the `lotan` command-line surface across core lifecycle (`init`, `verify`, `activate`, `config`, `status`), drains/daemons/services (`drain`, `pause`, `service`, `up`/`down`, `loop`, `import`), supervisor/hub commands, release/update/rollback/defects/devops/disk commands, and authoring/standards/spec/bench/tiers/fallback suites.
- **Public surfaces:** subcommands, flags, exit codes (`0`/`1`/`2`), text output, and `lotan.*/v1` JSON schemas.
- **Code paths:** `cmd/lotan/`, `internal/cli/`, `internal/subagent/`, `internal/worktreesweep/`, `internal/drainstatus/`, `internal/drainctl/`, `internal/repos/`, `internal/service/`, `internal/supervisor/`, `.agents/docs/reference/scheduler-cli.md`

### `lotan/configuration`
- **Specs:** `configuration/core-and-layers/spec.md`, `configuration/lifecycle/spec.md`, `configuration/supervisor-and-server/spec.md`, `configuration/tiers-and-usage/spec.md`
- **Owns:** configuration layering and trust boundaries across `~/.lotan/`, `.agents/lotan.toml`, `.agents/lifecycle.toml`, `.agents/spec-standards.toml`, local-only `[supervisor.*]`/`[server]` tables, and tier/usage/worker/telemetry settings.
- **Public surfaces:** configuration schemas, layer precedence (`Core -> Global -> Repo -> HomeLocal -> Label`), defaults, and fail-closed validation rules.
- **Code paths:** `internal/config/`, `internal/lifecycleconfig/`, `internal/specstd/`, `.agents/lotan.toml`, `.agents/lifecycle.toml`, `.agents/spec-standards.toml`

### `lotan/dashboard`
- **Spec:** `dashboard/spec.md`
- **Owns:** operator-facing Grafana dashboards (`lotan-fleet`, `lotan-devops-slo`), rows, panels, and trace/log links consuming `lotan/observability` names.
- **Public surfaces:** dashboard UIDs, folder `"Lotan"`, and panel queries (committed in the external Grafana Terraform stack outside this repository).
- **Code paths:** external repository (`tehomio/tevel` Grafana Terraform stack)

### `lotan/forge`
- **Spec:** `forge/spec.md`
- **Owns:** code-forge integration for pull-request reads, CI verdicts, epic PRs, ready-for-review transitions, review metadata, and the bounded review-comment feedback loop.
- **Public surfaces:** `internal/forge.Forge`, `[forge]` and `[forge.review_loop]` keys, `terminal_gate.ready_for_review.required_checks`, and `<runDir>/review-feedback-<round>.json`.
- **Code paths:** `internal/forge/`, `internal/scheduler/reviewloop.go`, `internal/scheduler/epicclose.go`

### `lotan/harness`
- **Spec:** `harness/spec.md`
- **Owns:** runtime interoperation with unmodified stock Pi extensions, user-scope Lotan extension installation, disk-only usage footer, telemetry delivery, and background `lotan-telemetry/1` binding.
- **Public surfaces:** disk-only `~/.lotan/usage.json` status rendering and `PI_SUBAGENT_EXTENSION_BINDINGS` delivery to background children.
- **Code paths:** `.lotan/harness/lotan/`, `.lotan/harness/pi/extensions/lotan/`

### `lotan/journal`
- **Spec:** `journal/spec.md`
- **Owns:** per-run journal persistence and its event vocabulary.
- **Public surfaces:** journal event names and payload fields read by `lotan`, `lotan-server`, and operators.
- **Code paths:** `internal/events/`, `internal/journal/`

### `lotan/observability`
- **Specs:** `observability/tracing/spec.md`, `observability/metrics-and-logs/spec.md`, `observability/telemetry-config/spec.md`, `observability/harness-extension/spec.md`
- **Owns:** OpenTelemetry spans, metrics, correlated logs, redaction, user telemetry configuration (`otlp.env`, disabled-mode local JSONL log), workflow position reporting, and the Lotan harness telemetry extension.
- **Public surfaces:** `lotan.*` span/metric/attribute names, `lotan report --phase`, `$XDG_CONFIG_HOME/lotan/otlp.env`, `LOTAN_TELEMETRY_*` keys, and OTLP export contracts.
- **Code paths:** `internal/telemetry/`, `internal/sessiontrace/`, `internal/journalotel/`, `internal/audit/`, `internal/events/vocabulary.go`, `.lotan/harness/`

### `lotan/payload`
- **Specs:** `payload/install-and-rendering/spec.md`, `payload/bundled-suites/spec.md`
- **Owns:** embedded `payload.tar.gz` build reproducibility, install/write rules, user-level overlays, harness adapter rendering (Pi, Claude, Codex, Agy), and bundled skills, workflows, formulas, personas, and helper scripts.
- **Public surfaces:** installed asset layout under `~/.lotan/user-assets/` and `.agents/`, rendered adapter wrappers, and bundled scripts (including `.lotan/scripts/spec_check.py`).
- **Code paths:** `internal/payload/`, `internal/install/`, `internal/adapters/`, `.lotan/`, `.beads/formulas/`, `docs/scheduler-payload.md`

### `lotan/supervisor-server-actions`
- **Specs:** `supervisor-server-actions/auth-and-relay/spec.md`, `supervisor-server-actions/release-control/spec.md`, `supervisor-server-actions/defects-and-ops/spec.md`, `supervisor-server-actions/security-and-vault/spec.md`
- **Owns:** server-hosted deterministic supervisor action plane in `lotan-server`, `RoleSupervisor` auth and `hub_action_audit`, approvals and holds, release plans/runs/qualifications/promotions, defect/soak/rollback/DevOps flows, security/CVE/rotation flows, and Vault token brokering and preflight seeding.
- **Public surfaces:** `/api/v1/repos/{repoId}/*`, `/api/v1/approvals*`, `/api/v1/audit`, `/api/v1/defects*`, `/api/v1/security*`, `HubService.Connect` relays, `--supervisor-config` TOML, and `lotan supervisor` action subcommands.
- **Code paths:** `internal/hubserver/`, `internal/hubstore/`, `internal/hubsupervisor/`, `internal/supervisorflows/`, `internal/releaseplan/`, `internal/releasetrain/`, `internal/defects/`, `internal/security/`, `internal/hubrotate/`, `internal/hubdeploy/`, `internal/hubcloseout/`, `internal/hubvault/`, `internal/openspecarchive/`, `internal/blastradius/`

### `lotan/testing`
- **Spec:** `testing/spec.md`
- **Owns:** Tier-1 hermetic and Tier-2 live integration test suites, `itest.Register` bindings, `go:it:audit` spec-drift and budget enforcement, structural seam guards, bidirectional spec-to-test traceability, OpenSpec structural quality standards, standalone Python checker parity, and CI/nightly test gates.
- **Public surfaces:** `mise run go:test:it`, `go:test:it:live`, `go:it:audit`, `go:specs:lint`, `@spec-ref:`/`@spec-waiver:`/`@spec-drift-reviewed:` annotations, `.agents/spec-waivers.toml`, and `.lotan/scripts/spec_check.py`.
- **Code paths:** `internal/itest/`, `internal/itaudit/`, `internal/spectrace/`, `internal/speclint/`, `internal/specaudit/`, `internal/specstd/`, `.lotan/scripts/spec_check.py`, `docs/testing.md`

### `lotan/throttling`
- **Specs:** `throttling/usage-and-fallback/spec.md`, `throttling/disk-and-hygiene/spec.md`
- **Owns:** subscription account discovery and pooling, provider throttle levels and fleet shares, designated usage-writer snapshots, API billing spend/429 guardrails, `google-ai-ultra` fallback latch, and host disk/inode guardrails and cache/state hygiene.
- **Public surfaces:** `[usage]`, `[usage.api_budget]`, `[disk]` configuration keys, `~/.lotan/usage.json`, `~/.lotan/agy-fallback.json`, and throttle/disk hold states.
- **Code paths:** `internal/throttle/`, `internal/usage/`, `internal/pressure/`, `internal/limits/`, `internal/disk/`, `internal/scheduler/disk.go`, `docs/scheduler-usage-throttle.md`

### `lotan/tiers`
- **Spec:** `tiers/spec.md`
- **Owns:** agent tier ladder configuration mapping personas to tiers and tiers to provider model/effort bindings across product default, user-global, and repo layers.
- **Public surfaces:** `.lotan/adapters/tiers.toml`, `.agents/tiers.toml`, `~/.lotan/overlay/tiers.toml`, persona/tier names, and activated `.pi/persona-profiles/`.
- **Code paths:** `.lotan/adapters/tiers.toml`, `.agents/tiers.toml`, `internal/tiers/`, `internal/catalog/`

### `lotan/web`
- **Specs:** `web/hub-api-and-auth/spec.md`, `web/dashboard-ui/spec.md`
- **Owns:** `lotan-server` HTTP/gRPC/SSE APIs, loopback/bearer/OIDC authentication and RBAC, Origin guards, persistent hub store, and the embedded React Hub Web UI.
- **Public surfaces:** `lotan.hub.v1` RPCs, `/api/v1/*` HTTP/SSE endpoints, OIDC session routes, and Hub Web UI views.
- **Code paths:** `cmd/lotan-server/`, `internal/hubserver/`, `internal/hubstore/`, `internal/hubui/`, `proto/`, `docs/scheduler-web.md`

### `lotan/worker`
- **Specs:** `worker/multiplexer/spec.md`, `worker/execution/spec.md`, `worker/isolation/spec.md`
- **Owns:** backend-neutral multiplexer pane contract (`zellij`, `herdr`, `herdr-core`, `tmux`, `headless`), Research and Build worker launch, model/effort/provider selection, sync/parking lifecycles, environment scrubbing, OS sandbox confinement (`bwrap`/Seatbelt/`pasta`), and process-group/Git isolation.
- **Public surfaces:** worker wrapper invocation, prompt/brief and report protocol, `[multiplexer]`/`[worker]`/`[sandbox]` behavior, and sandbox confinement guarantees.
- **Code paths:** `internal/worker/`, `internal/watchdog/`, `internal/prompts/`, `internal/multiplexer/`, `internal/zellij/`, `internal/herdr/`, `internal/herdrcore/`, `internal/herdrapp/`, `internal/agyacp/`, `internal/sandbox/`

## Not in This Realm

- Research and Build process contracts (`research-build-execution-handoff`, `research-openspec-integration`, `research-plan-acceptance`).
- Harness adapter layout (`agentic/harness`).
- Infrastructure under `infra/` (tracked in its own realm outside `openspec/specs/lotan/`; human-labelled when a change also touches a registered Lotan public surface).
