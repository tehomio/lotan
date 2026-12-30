# Documentation

Canonical documentation for `tehomio/lotan` (`shachar`):

- [Scheduler Reference](./scheduler.md) — configuration, drains, lifecycle selection, conductor, multiplexers, payload, and web hub (`docs/scheduler*.md`).
- [Multi-Harness & Antigravity (`agy`) Fleet Operations](./scheduler-agy-fleet.md) — multi-harness `[worker] harnesses` and profiles, ACP worker IPC/heartbeat/retry, dual-family `agy-gemini`/`agy-claude` throttling, watchdog, `lotan attach --run`, fleet telemetry/audit, and troubleshooting.
- [Release Pipeline & Golden Qualification](./scheduler-release-pipeline.md) — risk-aware release planning, `migrations.go` collision gating, two-layer RC qualification, Golden Bug-Bead regression replays, and ringed promotion with soak-failure train freeze.
- [Escaped Defects, QA and Rollback](./scheduler-defects-qa.md) — the `qa-breaker` QA gate, runtime defect ingest and circuit breakers, deploy soaks, and the `lotan defect` / `lotan rollback` commands.
- [Security Hygiene](./scheduler-security.md) — PR-time `review-appsec` review, dual-source CVE and secret-leak triage, zero-echo containment, hybrid server-only credential rotation, and the `lotan security` commands.
- [Agent Tooling](./agent-tooling.md) — core persona roster, capability tiers, skills, workflows, and harness adapters.
- [Testing Policy](./testing.md) — behavior-driven testing policy for all suites.
- [Lotan overview video](./videos/lotan-overview/README.md) — a narrated 3–7 minute tour of Lotan, rendered from a reproducible slide deck (`docs/videos/lotan-overview/`; the MP4 is tracked through Git LFS).
