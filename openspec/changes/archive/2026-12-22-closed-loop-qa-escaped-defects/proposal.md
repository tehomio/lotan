# Proposal: Closed-Loop QA Breaker & Automated Escaped-Defect Remediation (`closed-loop-qa-escaped-defects`)

## Problem

Autonomous agent factories currently stop at PR merge and green unit tests. Three systemic failure modes allow regressions into production and leave them unclosed until a human notices breakage and manually opens a chat:

1. **Builder confirmation bias & over-mocked tests:** Engineers write tests that mock the exact seam they modified, while static code review (`review-senior-engineer`, `sdet`, `test-verifier`) misses runtime boundary failures across real compiled binaries, HTTP/CLI interfaces, and state migrations. Even `sdet`'s seam check in `.beads/formulas/lotan-build*.formula.toml` is hardcoded to `internal/itest` + `internal/itaudit`, making it a no-op on managed target repositories.
2. **Blind post-deploy rollout & manual recovery:** Neither `lotan` host self-updates nor managed target repo deploys perform automated post-deploy smoke verification, soak correlation, or instant runtime rollback with release holds, nor do runtime errors (Grafana/Alertmanager, Sentry/GlitchTip, OTel/Loki/k8s, inbound `git revert`) feed a bounded autonomous repro-first remediation loop.
3. **Unattributed escapes & repeat defect classes:** When a defect escapes to production, nothing links it back (`caused-by`) to the originating epic, sweeps sibling code for latent defects of the same vein, or promotes deterministic factory guardrails so the escape class cannot recur.

## Scope

### In scope
- **Pre-merge adversarial QA (`qa-breaker`) & context isolation:**
  - Dedicated `qa-breaker` review persona (`.lotan/personas/qa-breaker.md`, `role = "review"`, read-only to repo source, shell-enabled in worker sandbox via audited `review_shell = ["qa-breaker"]` on Agy and existing bash-enabled review masking on Pi/Claude/Codex; minimum `capable` tier floor).
  - Strict context isolation: receives only specs/invariants, public interfaces, and `git diff` — never builder conversation history or author reasoning.
  - Repo-portable data-only `[qa]` lifecycle contract in `.agents/lifecycle.toml` (executed strictly inside worker OS sandboxes, never on `lotan-server`), dogfooded by `tehomio/lotan`.
  - Bundled `lotan-qa-verify` skill and path-triggered `qa-verify` step in `lotan-build` / `lotan-build-direct` (fast no-op `qa_changed=false` when `[qa]` is inactive or paths untouched) AND mandatory on epic acceptance (composing cleanly with in-flight `lotan-64ns`).
- **Anti-over-mocking & test-cap enforcement:**
  - Explicit anti-over-mocking / real-seam rule in `docs/testing.md`, `sdet`, and `test-verifier` rejecting tests that stub the exact seam they claim to prove when a hermetic real boundary exists.
  - Ephemeral QA Breaker exploratory probes under `$TMPDIR` (zero committed test bloat unless a real defect is found); graduated regression tests capped at **1–3 minimal behavioral tests per broken invariant** (hard ceiling **5 per change**, gated by `test-verifier`).
- **Runtime defect sensors, ingest-time PII/secret redaction & taint framing:**
  - Canonical `lotan.defect.event/v1` ingest webhook (`POST /api/v1/defects/ingest/{source}`) with route-scoped constant-time per-source Bearer auth (or `RoleAdmin`/`RoleSupervisor`) and `defect.ingest` audit logging.
  - Native mappers for Grafana/Alertmanager (unified with `AlertsFlow` via `Host.IngestAlertWebhook` bridge without duplicate beads), Sentry/GlitchTip, OTel/Loki/k8s JSON, inbound `git revert` forge signals (never outbound revert), `qa-probe`, and `generic`.
  - Ingest-time secret + PII redaction (`internal/redact.SecretsAndPII`) and `<untrusted-flow-data>` prompt-injection taint framing executed before persistence, bead creation, evidence file emission, or LLM wake.
- **Post-deploy smoke verification, soak windows & autonomous roll-forward `main` runtime rollback:**
  - **`main` strictly rolls forward** — Lotan NEVER reverts commits on `main`.
  - **Lotan host self-rollback:** before swapping binaries, `lotan update` and `SelfReleaseFlow` snapshot prior `lotan`/`lotan-server` binaries and `$XDG_STATE_HOME/lotan/reconciled/*.json` under `$XDG_STATE_HOME/lotan/rollback/` with SHA-256 manifests; on failed post-update health/soak check, auto-restore binaries, re-reconcile assets via `recordAlways`, write `hold.json` blocking the broken version from re-upgrade oscillation, and trigger forward-fix remediation.
  - **Managed target repos:** trusted server-only `verify_command`, `rollback_command`, `soak_window`, and `soak_error_threshold` on `[deploy.adapters.<name>]` in `--supervisor-config`; `hubdeploy` and `DefectsFlow` auto-run `rollback_command` + re-verify on failed smoke/soak, engage `deploy_hold` and `release_hold`, and drain a forward-fix defect bead.
- **Four mandatory hard circuit breakers & headless repro-first remediation:**
  - (a) Repro-or-stop hard gate (`defect:repro-required` + `lotan-defect-fix`, zero speculative patches), (b) per-repo open-defect & daily auto-PR caps, (c) deploy-soak alert collapse + sliding-window storm pause (`RoleAdmin`-only `/defects/resume`), (d) recurrence/oscillation after `fix_deploy_sha` and failed-rollback `needs-human` halts.
  - Durable additive `hubstore` migration v5 (`hub_defects`, `hub_defect_events`, `hub_deploy_soaks`, `hub_defect_retros`) on SQLite + Postgres plus standalone `OpenDefectsSQLite`.
  - Dedicated deterministic `DefectsFlow` (built-in supervisor plugin #9 `"defects"`, hidden `lotan-supervisor-defects` skill).
- **Mandatory `caused-by` originating-epic attribution, escape retro, sibling-defect sweep & Two-Tier guardrail updater:**
  - Native non-blocking `caused-by` dependency edge support in `internal/beads` and `internal/doltbeads` + `metadata.defect_origin` (`origin_epic`, `origin_bead`, `origin_commit`, `origin_confidence`, explicit `legacy-unattributed` fallback only when code predates any epic).
  - Post-fix bounded read-only escape retro (`lotan-defect-retro`, `lotan.defect.retro/v1`) diagnosing why the defect passed the originating epic's SDLC stages and sweeping sibling files/beads for latent defects of the same vein (filing deduplicated `caused-by` sibling beads within caps).
  - Two-tier guardrail hierarchy preferring deterministic checks over prompt edits: Tier 1 (minimal regression test + obvious repo-local lint/`[qa]` probe in the autonomous fix PR); Tier 2 (separate human-gated Draft/Ready PR labelled `gate:ready-pr`, `guardrail:tier2`, NEVER auto-merged, thresholded on P0/P1 or `>=2` escapes of the same class/epic, running mandatory `lotan skill eval` when skills/workflows change).
- **Operator surfaces:**
  - CLI (`lotan defect list|show|ingest|retro|resume`, `lotan rollback status|list|apply|clear-hold`, `lotan supervisor defects`, `--caused-by` / `--dep ID:caused-by`, `[qa]` in `lotan status`).
  - Hub HTTP/SSE APIs (`ChangeDefects` SSE, 7 defect/soak/retro/rollback/resume routes).
  - Read-only `Defects` tab (`/repos/:client/defects`) in Hub Web UI (WCAG 2.2 AA, verified by `mise run hubui:verify`).

### Out of scope
- Reverting commits on `main` (strictly forbidden — rollbacks are runtime/host-only; `main` strictly rolls forward).
- Executing repository-declared `[qa]` commands on `lotan-server` (untrusted-repo isolation remains absolute).
- Direct polling clients inside `lotan-server` for third-party APIs (Sentry API, k8s API, Loki LogQL) — push-first webhooks and existing HTTP feeds only.
- Modifying `proto/lotan/hub/v1/hub.proto` (existing `SupervisorConnect`/`SupervisorWake` and Hub HTTP/SSE suffice).
- Deploying Helm chart / Alertmanager webhook routing changes inside the external `tevel` repository (tracked as a post-merge companion follow-up in `tevel`).

## Settled decisions

1. **Scope & Composition:** Full closed-loop SDLC — Pre-merge Adversarial QA (`qa-breaker`) + Post-deploy Verification/Soak + Autonomous Runtime/Host Rollback + Escaped-Defect Remediation Pipeline + Caused-By Retro & Sibling-Defect Sweep + Two-Tier Guardrail Updater — composing cleanly with in-flight `epic-acceptance-and-scope-integrity` (`lotan-64ns`) and `devops-velocity-self-healing` (`lotan-6yid`) without hard-blocking on either. First-class across BOTH `tehomio/lotan` itself AND managed target repos across all harnesses (Pi, Claude, Codex, Agy).
2. **Pre-Merge Adversarial QA (`qa-breaker`) & Context Isolation:** Add a dedicated `qa-breaker` review persona (`.lotan/personas/qa-breaker.md`, `role = "review"`, read-only to repo source, shell-enabled in worker sandbox) + `lotan-qa-verify` skill + repo-portable `[qa]` contract in `.agents/lifecycle.toml` (data-only, executed strictly inside worker sandboxes, never on `lotan-server`). `qa-breaker` runs with strict context isolation (specs/invariants + public interfaces + git diff only — zero builder conversation/reasoning), path-triggered per-bead in `lotan-build` / `lotan-build-direct` (fast no-op like `ux-verify`) AND mandatory on epic acceptance. *(Deferral note, approved 2026-12-22: running `lotan-qa-verify` as a required step of `lotan-epic-acceptance` is deferred to follow-up bead `lotan-o8zh4`; per-bead `qa-verify` ships in `lotan-lgw5`.)*
3. **Anti-Mocking & Test-Cap Enforcement:** Add an explicit anti-over-mocking / real-seam rule to `docs/testing.md`, `sdet`, and `test-verifier` (rejecting tests that stub the exact seam they claim to prove when a hermetic real boundary exists). Keep `qa-breaker` exploratory probes ephemeral (zero committed test bloat unless a real defect is broken); cap graduated regression tests at 1–3 minimal behavioral tests per broken invariant (hard ceiling 5/change, all gated by `test-verifier`).
4. **Runtime Defect Sensors, PII Redaction & Post-Deploy Soak:** Add canonical `lotan.defect.event/v1` ingest webhook (`POST /api/v1/defects/ingest/{source}`) with native mappers for Grafana/Alertmanager (unified with `AlertsFlow`), Sentry/GlitchTip, OTel/Loki/k8s JSON, and inbound `git revert` forge signals (never outbound revert). Enforce ingest-time secret + PII redaction (`internal/redact`) and `<untrusted-flow-data>` prompt-injection taint framing before DB persistence or LLM wake. Add post-deploy smoke probe + soak window correlated by `deploy_sha`.
5. **Fully Autonomous E2E Remediation & Roll-Forward `main` Runtime Rollback:** Remediation and runtime rollback execute autonomously end-to-end. `main` strictly rolls forward (Lotan NEVER reverts commits on `main`). Rollback rolls only the deployed runtime/host back to the previous known-good version/configs, sets release/deploy hold, and drains a forward-fix defect bead — implemented first-class for BOTH:
   - **Lotan host self-rollback:** snapshot prior known-good `lotan`/`lotan-server` binary + reconciled payload/config manifest (XDG state dir) before upgrade; auto-restore + re-exec on failed post-update health/soak check.
   - **Managed target repos:** trusted server-only `verify_command`, `rollback_command`, and `soak_window` on `[deploy.adapters.<name>]` in `--supervisor-config`; `hubdeploy` auto-executes `rollback_command` on failed smoke/soak.
6. **4 Mandatory Hard Circuit Breakers (Day 1):** (a) Repro-or-stop hard gate (zero speculative patches — fail closed & escalate `needs-human` if worker cannot produce deterministic red-first repro from sanitized telemetry), (b) per-repo open-defect & daily auto-PR caps, (c) outage storm & deploy-soak correlation breaker (collapse soak-window alerts onto 1 deploy regression; pause auto-drain on storms), (d) oscillation/recurrence & failed-rollback breaker (halt and escalate `needs-human` if a fingerprint recurs after fix deploys or rollback fails healthcheck).
7. **Mandatory Originating-Epic Attribution (`caused-by`):** Every defect found (pre-merge QA or post-deploy runtime) MUST link via native `bd` non-blocking `caused-by` edge + structured metadata (`origin_epic`, `origin_bead`, `origin_commit`, `origin_confidence`) to the epic that created the broken code: immediate for pre-merge QA findings, correlated from `deploy_sha`/release/stack at runtime ingest, and confirmed/refined via `git blame`/PR provenance during repro-and-fix (falling back to explicit `origin_commit` + `legacy-unattributed` only if the code predates any epic).
8. **Caused-By Escape Retro & Sibling-Defect Sweep:** After every confirmed escaped-defect fix (and aggregated across `caused-by` links per epic/escape class), run a bounded read-only retro inspecting the originating epic's OpenSpec, diff, tests, and review/QA logs to diagnose why it got through, AND sweep the originating epic's sibling files/beads and matching repo patterns for latent defects of a similar vein. Confirmed latent siblings file deduplicated defect beads (linked `caused-by` to the originating epic, subject to circuit breakers), and retro findings feed the guardrail updater.
9. **Two-Tier Closed-Loop Guardrail Updater:** Prefer deterministic checks over prompt bloat. Tier 1 (in the autonomous fix PR): minimal behavioral regression test + obvious repo-local static lint/guard or `[qa]` probe. Tier 2 (separate human-gated Draft/Ready PR, NEVER auto-merged): factory-level guardrails (CI rules, specs, `.lotan/skills/`, `.lotan/personas/`), thresholded on P0/P1 or `>=2` escapes of the same class/epic, running mandatory `lotan skill eval` when skills/workflows change.
10. **Operator Surface:** CLI (`lotan defect ...`, `lotan rollback ...`), Hub HTTP/SSE APIs, AND a read-only Defects, Soak & Retro panel in the Hub Web UI (WCAG 2.2 AA).

## Sequencing, Blast Radius & Rollback

- **Sequencing:** Independent of unmerged `lotan-64ns` (`epic-acceptance-and-scope-integrity`) and `lotan-6yid` (`devops-velocity-self-healing`), using disjoint HTTP routes, CLI subcommands, Hub UI tab, and IT IDs (`IT-HUB-15`, `IT-SUP-09`, `IT-ISO-07`). Additive `hubstore` migration v5 (`hub_defects`, `hub_defect_events`, `hub_deploy_soaks`, `hub_defect_retros`) coordinates cleanly with `lotan-6yid` (whichever lands second bumps migration version cleanly with zero table overlap).
- **Blast radius:** Zero `hub.proto` changes; zero edits to `hubstore` v1–v4 tables; opt-in runtime flows (`[flows.defects] enabled = false`, `[supervisor.defects] enabled = false`, `[qa] enabled = false` default); existing `AlertsFlow`, `lotan update`, and worker builds stay backwards-compatible.
- **Safe rollout (expand-then-contract):** Land additive migration v5, `[qa]`, `qa-breaker`, and opt-in `DefectsFlow` -> dogfood `[qa]` in `tehomio/lotan/.agents/lifecycle.toml` and pre-upgrade host snapshots -> cut release -> opt into `[flows.defects]`, webhooks, and `[deploy.adapters.*]` verify/rollback/soak in `tevel`'s `--supervisor-config`.
- **Rollback:** Instant config disable (`[flows.defects] enabled = false`, `[qa] enabled = false`) leaves v5 tables dormant. Host binary rollback itself is reversible via `$XDG_STATE_HOME/lotan/rollback/snapshots/` and `lotan rollback apply`. No `post-merge` beads inside `tehomio/lotan`.

## Affected Public Surfaces

Per `openspec/specs/lotan/README.md`, this change updates 7 registered domains:
- `lotan/supervisor-server-actions`
- `lotan/configuration`
- `lotan/cli`
- `lotan/testing`
- `lotan/payload`
- `lotan/tiers`
- `lotan/web`
