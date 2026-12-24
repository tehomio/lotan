## ADDED Requirements

### Requirement: Tier-2 Ephemeral Real-Stack RC Sandbox qualification journey

`internal/itest/live` SHALL include a Tier-2 live journey (`IT-LIVE-05`) verifying the real-stack RC qualification seam: forward Postgres migration from `v(N-1)` to the RC schema, real Dolt with checksum-pinned `bd` (`v1.3.4`), CLI upgrade self-check, and structured `ReleaseReadiness` output, skipping cleanly when local dependencies are absent and failing closed under `LOTAN_ITEST_LIVE_STRICT=1`.

#### Scenario: Tier-2 RC Sandbox journey runs strictly in CI and skips gracefully when local services are absent

- **WHEN** `mise run go:test:it:live` runs locally without `LOTAN_TEST_POSTGRES_DSN` or `dolt`/`bd`
- **THEN** `IT-LIVE-05` skips cleanly with a diagnostic message
- **AND** when `LOTAN_ITEST_LIVE_STRICT=1` is set with Postgres, Dolt, and `bd v1.3.4` present, `IT-LIVE-05` verifies `v(N-1)->RC` schema upgrade, tracker operations, and valid `lotan.release.readiness/v1` output
