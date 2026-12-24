# lotan/cli Specification Delta

## ADDED Requirements

### Requirement: Server-backed PR override merge, branch sync, and dependency filters in `lotan supervisor pr`

`lotan supervisor pr` SHALL support `pr list --hub-repo R [--held | --deps] [--json]` (mutually exclusive filters), `pr merge --hub-repo R --head-sha SHA [--override] [--json] NUMBER` (sending `"override": true` for direct human admin merge while preserving `patch-only`), and `pr update-branch --hub-repo R [--head-sha SHA] [--json] NUMBER` calling `POST /api/v1/repos/{repoId}/prs/{number}/update-branch`.

#### Scenario: Admin merges a held PR directly with `--override` and updates a behind branch

- **WHEN** an operator runs `lotan supervisor pr merge --hub-repo org/app --head-sha <sha> --override 42` or `lotan supervisor pr update-branch --hub-repo org/app --head-sha <sha> 42`
- **THEN** the CLI sends `"override": true` to `POST .../prs/42/merge` or posts to `POST .../prs/42/update-branch` and prints a concise summary (or raw JSON under `--json`)

#### Scenario: Conflicting `pr list` filter flags exit `2`

- **WHEN** an operator runs `lotan supervisor pr list --hub-repo org/app --held --deps`
- **THEN** the command refuses the mutually exclusive flags and exits `2` without contacting the hub
