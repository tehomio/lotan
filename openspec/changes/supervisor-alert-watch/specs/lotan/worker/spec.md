# lotan/worker Specification Delta

## ADDED Requirements

### Requirement: Independent supervisor-skill fingerprinting
`prompts.Resolve` / `prompts.ResolveAt` SHALL compute `Prompts.SupervisorSkill` over `.lotan/skills/lotan-supervisor.md`, `.lotan/skills/lotan-supervisor-alerts.md`, immediate regular `.md` files under `.lotan/skills/lotan-supervisor-alerts/references/` (from the resolved core root, including stealth `~/.lotan/user-assets/`), and matching files across the applicable overlay layers (skipping `.agents/overlay/` in stealth mode). `SupervisorSkill` SHALL stay independent of `Prompts.Supervisor` so edits never trigger `[compact]` resets.

#### Scenario: Editing `lotan-supervisor.md` never triggers `[compact]` reset
- **WHEN** `.lotan/skills/lotan-supervisor.md` changes while `.lotan/skills/lotan-scheduler.md` is unchanged
- **THEN** `Prompts.SupervisorSkill` changes and `Prompts.Supervisor` is unchanged

### Requirement: Baseline-first conductor tracking of supervisor skill updates
The conductor SHALL persist the per-repo baseline in `<stateDir>/supervisor-skill-fingerprint` (adopting the first sighting without notifying and surviving reload re-execs). When `SupervisorSkillChangedFrom(baseline)` is true, it SHALL discover live same-host supervisors from `~/.lotan/supervisor/registry.json` and, when `[server] enabled = true`, Hub `GET /api/v1/supervisors`.

#### Scenario: First sighting records baseline without sending a pane brief
- **WHEN** a conductor runs its first tick with no `<stateDir>/supervisor-skill-fingerprint` file while a live same-host supervisor is registered
- **THEN** `<stateDir>/supervisor-skill-fingerprint` is written with the current digest and zero `WriteChars` calls occur

### Requirement: Deduped non-destructive soft-refresh pane brief
On a supervisor skill change, the conductor SHALL send at most one non-fatal `WriteChars` soft-refresh notice per `(supervisor_id, digest)` across all host conductors (flock-deduped in `~/.lotan/supervisor/skill-briefs.json`), carrying only fixed text and the 12-char digest prefix and never resetting the pane. `herdrcore.CLI.WriteChars` SHALL allow terminals carrying `lotan.supervisor` (or `lotan.fleet`) while still refusing terminals lacking both labels.

#### Scenario: Editing a supervisor skill notifies once across multiple conductors on the same host
- **WHEN** two conductors on the same host both observe `lotan-supervisor.md` change from baseline `D1` to `D2` while one live same-host supervisor `sup-1` is registered with `lotan.supervisor=sup-1`
- **THEN** `sup-1`'s terminal receives exactly one `WriteChars` soft-refresh notice naming `D2`'s 12-char prefix (never a reset), and a conductor reload re-exec at `D2` sends no repeat notice

#### Scenario: `herdr-core` continues refusing foreign unlabelled terminals
- **WHEN** `herdrcore.CLI.WriteChars` targets an `hc` terminal lacking both `lotan.fleet` and `lotan.supervisor`
- **THEN** it refuses to type into that terminal with an error
