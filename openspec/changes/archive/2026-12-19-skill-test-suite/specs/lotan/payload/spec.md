# lotan/payload Specification Delta

## ADDED Requirements

### Requirement: Skill `evals/` and `tests/` directories are excluded from the bundled payload and install verification

`archive.Collect` SHALL exclude `evals/` and `tests/` subtrees under `.lotan/skills/<name>/` and `.lotan/workflows/<name>/` from `payload.tar.gz`, while continuing to bundle neutral `.md` sources and companion `references/`, `scripts/`, and `assets/` files and refuse symlinks. `archive.Build` and `archive.Read` SHALL refuse paths beneath `.lotan/{skills,workflows}/<name>/{evals,tests}/`. `install.Verify` SHALL skip those subtrees when scanning for unexpected files.

#### Scenario: Skill test suites and eval fixtures do not enter `payload.tar.gz`
- **WHEN** `.lotan/skills/lotan-drain/evals/evals.json`, `.lotan/skills/lotan-drain/tests/test_graders.py`, and `.lotan/workflows/lotan-build/evals/evals.json` exist in the source tree and `archive.Collect` runs
- **THEN** none of those paths appear in the collected entries or built `payload.tar.gz`, while `.lotan/skills/lotan-scheduler/references/admission.md` remains bundled

#### Scenario: `Build` and `Read` refuse excluded skill test/eval paths
- **WHEN** `archive.Build` or `archive.Read` encounters an entry at `.lotan/skills/lotan-drain/evals/evals.json` or `.lotan/workflows/lotan-build/tests/test_x.py`
- **THEN** it returns an error naming the excluded skill test/eval path

#### Scenario: `lotan verify` does not flag local skill `evals/` or `tests/` as unexpected
- **WHEN** a repository checkout carries `.lotan/skills/lotan-drain/evals/evals.json` and `.lotan/skills/lotan-drain/tests/test_graders.py` beside matching payload assets
- **THEN** `lotan verify` reports neither directory as unexpected and exits `0`

### Requirement: Workflow adapter rendering forwards source frontmatter

The adapter renderer (`internal/adapters`) and `.lotan/adapters/templates/workflow.md.tmpl` SHALL forward YAML frontmatter `description` and `disable-model-invocation: true` from `.lotan/workflows/<name>.md` into `.agents/skills/<name>/SKILL.md`, matching `.lotan/skills/<name>.md`. A workflow source without frontmatter SHALL retain the fallback description `"Adapter for the canonical <name> workflow."`.

#### Scenario: Workflow source with frontmatter renders its description into `SKILL.md`
- **WHEN** `.lotan/workflows/lotan-build.md` carries valid YAML frontmatter with `name: lotan-build` and a third-person description containing an exclusion clause
- **THEN** `adapters.Render` emits `.agents/skills/lotan-build/SKILL.md` carrying that exact YAML-quoted description instead of the generic fallback
