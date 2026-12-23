## ADDED Requirements

### Requirement: Anti-over-mocking real-seam rule and bounded QA regression graduation

`docs/testing.md`, `sdet`, and `test-verifier` SHALL reject tests that stub or mock the exact seam they claim to prove when a hermetic real boundary exists. `qa-breaker` exploratory probes SHALL stay ephemeral with zero committed tests unless a real defect is found; graduated regression tests SHALL be capped at 1–3 minimal behavioral tests per broken invariant (hard ceiling 5 per change), all gated by `test-verifier`.

#### Scenario: Over-mocked test or regression test bloat is rejected at review
- **WHEN** a branch adds a test stubbing the exact seam under test despite a hermetic real boundary, or commits more than 5 graduated QA regression tests in one change
- **THEN** `test-verifier` emits a blocking `must-fix` finding citing the anti-over-mocking rule or graduated regression ceiling

### Requirement: Closed-loop QA, defect ingest, and rollback integration journeys

Tier-1 integration tests SHALL add `IT-HUB-15`, `IT-SUP-09`, and `IT-ISO-07` (44 total, within the 25–45 target, zero `time.Sleep`) covering defect ingest/PII redaction, soak/auto-rollback, all four breakers, host self-rollback, `caused-by` attribution, and `qa-breaker` harness isolation. Tier-2 `IT-LIVE-04` SHALL verify migration v5 defect tables and `DeleteRepo` cleanup on real Postgres.

#### Scenario: Tier-1 suite and audit stay within budget with full manifest coverage
- **WHEN** `mise run go:test:it` and `mise run go:it:audit` execute after adding `IT-HUB-15`, `IT-SUP-09`, and `IT-ISO-07`
- **THEN** all 44 Tier-1 scenarios pass with `-race` and zero `time.Sleep`, and `itaudit` verifies every new plugin, CLI command, and Hub route manifest binding
