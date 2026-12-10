# shachar/cli Specification Delta

## ADDED Requirements

### Requirement: `shachar context` lifecycle subcommand family

`shachar` SHALL provide an offline, cwd-relative `context` subcommand family (`lint`, `standards`, `audit`, `test`, and `eval {prepare,run,score,calibrate}`) with `--json` output tagged `shachar.context.<action>/v1` and exit codes `0` (clean or warnings only), `1` (error finding or failed test), and `2` (usage error, invalid overlay, or refusal).

#### Scenario: Standalone repository audit succeeds without `.agents/docs/`

- **WHEN** `shachar context audit <repo> --json` runs on a repository containing `AGENTS.md` and no `.agents/docs/`
- **THEN** it audits `AGENTS.md` and any sibling harness entrypoints, emits a `shachar.context.audit/v1` document, and exits `0` when no error findings exist

#### Scenario: Cross-suite always-loaded budget roll-up excludes hidden skills

- **WHEN** `shachar context audit <repo> --json` runs on a repository containing `AGENTS.md`, passively advertised skills/personas, and skills with `disable-model-invocation: true`
- **THEN** the `budget_rollup` reports per-surface bytes (`entrypoints`, `skills`, `personas`, `total`) counting only passively advertised skills and personas and excluding hidden skills

#### Scenario: Overlay cannot relax locked context invariants

- **WHEN** `.agents/context-standards.toml` attempts to suppress or relax a `locked = true` rule or limit
- **THEN** `shachar context audit` refuses the overlay and exits `2`

#### Scenario: Broken progressive-disclosure link fails audit

- **WHEN** `AGENTS.md` or a file under `.agents/docs/` links to a missing relative target under `docs/` or `openspec/`
- **THEN** `shachar context audit` reports an error finding naming the file and target and exits `1`

### Requirement: `shachar standards` cross-suite integrity and staleness subcommand family

`shachar` SHALL provide an offline `standards` subcommand family (`status` and `check`) backed by the shared compiled research registry (`internal/researchstd`), emitting `shachar.standards.<action>/v1` JSON when `--json` is passed.

#### Scenario: `shachar standards check` verifies cross-suite citation integrity

- **WHEN** `shachar standards check --json` runs
- **THEN** it verifies that every rule across `skill`, `persona`, and `context` standards cites an active source in the shared registry and that no active source is orphaned, exiting `0` when valid and `1` on any integrity violation

#### Scenario: `shachar standards status` reports review freshness and domain coverage

- **WHEN** `shachar standards status --stale-days 180 --json` runs
- **THEN** it reports each source's `id`, `reviewed_at`, `status`, citing rule counts per domain, and staleness flag, and exits `0`
