# `lotan/testing` Delta Specification

## ADDED Requirements

### Requirement: OpenSpec storage taxonomy and structural quality standard

Canonical behavioral specs SHALL live at kebab-case paths `openspec/specs/<domain>/<subdomain>/[.../<capability>/]spec.md` with `## Purpose`, `## Requirements`, unique `### Requirement:` titles, at least one `#### Scenario:` per requirement, valid relative links, and no path or secret leaks. Advisory rules SHALL check uppercase RFC 2119 keywords, bold scenario markers, length and monolith caps, depth (2–4), leaf-only directories, concise domain `README.md` files, and waiver-category prefixes.

#### Scenario: `lotan spec audit` flags structural defects and advisory standard violations

- **WHEN** `lotan spec audit --json` runs on a tree containing a spec missing `## Purpose` and a non-leaf parent directory holding both `spec.md` and a child `sub/spec.md`
- **THEN** `sections-required` is reported as an `error` (exit `1`) and `taxonomy-leaf-only` is reported as a `warning` (or `error` when promoted in `.agents/spec-standards.toml`)

### Requirement: Zero-dependency Python standalone checker parity

`.lotan/scripts/spec_check.py` SHALL run on Python 3.11+ using only the standard library, enforcing both comment-annotation bidirectional traceability (`@spec-ref:`, `@spec-waiver:`, `@spec-drift-reviewed:`, TOML waivers, `--diff-base` git diffs, `lotan.spec.check/v1` JSON) and core structural spec lint while reading CLI flags, `openspec/spec-check.toml`, or `.agents/lifecycle.toml` `[spec_tests]`.

#### Scenario: Standalone Python checker matches Go `spectrace` on shared traceability fixtures

- **WHEN** both Go `spectrace.Check` and `python3 .lotan/scripts/spec_check.py --no-lint --json` evaluate shared fixture repositories covering clean refs, dangling refs, uncovered requirements, duplicates, waivers, planning deltas, and `MODIFIED`/`REMOVED` drift
- **THEN** both produce identical exit codes and finding rule sets for every fixture

### Requirement: Dual-mode spec-check workflow dispatch

When `lotan` is present on `PATH`, Lotan workflows SHALL execute resolved `[spec_tests].check_command` if configured and otherwise `lotan spec check`. When no `lotan` binary is found on `PATH`, workflows and standalone CI guidance SHALL fall back to executing the repository's checked-in standalone Python checker (`scripts/spec_check.py`).

#### Scenario: Workflow selects direct `lotan`, `check_command`, or standalone Python fallback

- **WHEN** a repository runs spec enforcement with `lotan` installed and `check_command` unset, with `check_command` set, or without `lotan` on `PATH`
- **THEN** it runs `lotan spec check`, `[spec_tests].check_command`, or `python3 scripts/spec_check.py` respectively

### Requirement: Arbitrary-depth nested spec support in `internal/itaudit` and `tehomio/lotan`

`internal/itaudit` SHALL index, validate `SpecRefs` against, and track `spec-drift` for canonical specs at arbitrary kebab-case depth under `openspec/specs/lotan/**/spec.md`. `tehomio/lotan`'s canonical specs SHALL reside in leaf-only nested subdomains for split capabilities with a concise `openspec/specs/lotan/README.md` index and 100% bound or waived requirements.

#### Scenario: Nested 3-level `SpecRefs` resolve and detect drift in `internal/itaudit`

- **WHEN** an `itest.Register` scenario binds `openspec/specs/lotan/cli/suites/spec.md#<Title>` and a branch modifies that requirement without updating or acknowledging the scenario
- **THEN** `internal/itaudit` resolves the nested `SpecRef` and reports a `spec-drift` error finding
