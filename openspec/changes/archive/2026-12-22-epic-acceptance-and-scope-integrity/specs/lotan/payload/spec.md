## ADDED Requirements

### Requirement: Payload bundles `lotan-epic-acceptance` workflow, formula, and per-bead scope-integrity rules

The embedded payload SHALL bundle `.lotan/workflows/lotan-epic-acceptance.md` (rendered with `disable-model-invocation: true`, adding zero passive context bytes) and `.beads/formulas/lotan-epic-acceptance.formula.toml` orchestrating read-only `plan-architect` and `sdet` audits, excluding `.lotan/workflows/lotan-epic-acceptance/{evals,tests}/` from `payload.tar.gz`. Core implementer personas (`junior-engineer`, `mid-engineer`, `senior-engineer`), review assets (`review-senior-engineer`, `lotan-hygiene-review`, `lotan-build`, Build formulas), and PR assets (`lotan-pull-request`, `release-mechanic`) SHALL enforce three-stage per-bead scope integrity: forbidding silent scope narrowing, classifying omitted criteria or unapproved deferrals as blocking `must-fix`, requiring a `Scope check` section in PR bodies, and forbidding unresolved scope deferrals in `Advisory notes`.

#### Scenario: Payload bundles acceptance workflow and formula while excluding its eval subtree

- **WHEN** `payload.tar.gz` is generated from the source tree
- **THEN** it contains `.lotan/workflows/lotan-epic-acceptance.md` and `.beads/formulas/lotan-epic-acceptance.formula.toml`
- **AND** `.lotan/workflows/lotan-epic-acceptance/evals/` and `tests/` are excluded from the archive and ignored by `lotan verify`
