# lotan/cli Specification

## Purpose
The `lotan` command line as agents, workflows and operators call it: its subcommands, flags, exit statuses and JSON output, including how `init` and `verify` install, judge and report the agent-asset suite, the harness assets and the user telemetry configuration.

## Requirements

### Requirement: init configures user telemetry

After its asset step, `lotan init` SHALL configure user telemetry, both when it installed assets and when the scope was already installed, never after a declined install prompt. It SHALL read the merged, validated `[telemetry]` table and SHALL be the only writer of the user telemetry configuration file, writing only the bytes `telemetry.RenderOTLPFile` returns. With `enabled` true and no endpoint configured it SHALL report telemetry not configured with reason `no-telemetry-source`, run no Vault command and contact no credential source. When attributes are configured it SHALL write a user file holding only the attribute keys, so an environment-supplied endpoint exports with them; otherwise it SHALL leave a file without `LOTAN_TELEMETRY_DISABLED` untouched and SHALL remove a file carrying it.

#### Scenario: A repository without a telemetry source

- **WHEN** the scheduler configuration has no `[telemetry]` source
- **THEN** no Vault command runs, no file is written, and `init` reports telemetry not configured with reason `no-telemetry-source`

#### Scenario: Attributes without a configured endpoint

- **WHEN** `enabled` is true, no endpoint is configured and `[telemetry.attributes]` sets `team`
- **THEN** `init` writes a user file holding only the attribute keys and no endpoint, header or token, replacing any existing file

#### Scenario: Re-enabling removes the disabled marker

- **WHEN** the operator removes `enabled = false`, neither an endpoint nor attributes are configured, and the user file carries `LOTAN_TELEMETRY_DISABLED`
- **THEN** `init` removes the user file and reports telemetry not configured with reason `no-telemetry-source`

#### Scenario: A declined prompt configures nothing

- **WHEN** the operator answers no to the install prompt
- **THEN** no Vault command runs and no file is written

#### Scenario: A repository's committed table cannot direct init

- **WHEN** the repository's committed configuration sets a local-only `[telemetry]` key naming a foreign Vault address
- **THEN** no Vault command runs, no file is written, and `init` reports telemetry not configured with reason `config-error` and exits with its normal status

### Requirement: init reads the token through the operator's Vault session

With `enabled` true and an endpoint configured, `lotan init` SHALL read the credential once from the inferred source: `vault` through the operator's existing Vault command-line session exactly as before (it SHALL NOT log in, prompt, or pass the token on any command line); `env` from the variable `credential_env` names in its own environment; `file` from `credential_file`, opened without following symlinks and accepted only when it is a regular file owned by the user with mode 0600 or stricter. Every source SHALL accept only one printable line of at most 4096 bytes. An unset or empty variable SHALL be reason `credential-env-unset`; a refused or unreadable file SHALL be reason `credential-file-refused`. With no credential source the file SHALL carry no credential header.

#### Scenario: A logged-in operator gets a configured machine

- **WHEN** an operator with a valid Vault session runs `lotan init --yes` in a repository whose configuration carries a `[telemetry]` source
- **THEN** `init` reports telemetry configured from Vault

#### Scenario: A group-readable credential file is refused

- **WHEN** `credential_file` names a file of mode 0640
- **THEN** no file is written and `init` reports reason `credential-file-refused`

### Requirement: init writes the user telemetry configuration file

`lotan init` SHALL write the user telemetry configuration file (lotan/observability R13) atomically, mode 0600 in a directory of mode 0700, from `telemetry.RenderOTLPFile`: the endpoints, protocol, `LOTAN_TELEMETRY_SIGNALS_OFF` from the `*_enabled` keys, `OTEL_EXPORTER_OTLP_HEADERS` with the credential header `credential_header` carrying `credential_prefix` plus the token followed by the static headers, and both attribute maps. It SHALL rewrite the file only when its content would change. A configuration holding only today's keys SHALL produce the same Vault invocation and a byte-identical user file.

#### Scenario: Today's table writes today's file

- **WHEN** `init` configures telemetry from Vault with only `otlp_endpoint`, `otlp_protocol` and the three Vault keys set
- **THEN** the file exists with mode 0600 and is byte-identical to the three lines written before this change

#### Scenario: The written file has exactly three keys

- **WHEN** `init` configures telemetry from Vault with only today's keys set
- **THEN** the file exists with mode 0600 and holds exactly the three keys

#### Scenario: Rotation is a re-run

- **WHEN** the ingest token changes in Vault and the operator re-runs `lotan init --yes`
- **THEN** the file is rewritten carrying the new token

### Requirement: init telemetry failures never fail init

When the Vault command is missing, a credential read fails, the value is rejected, rendering fails (reason `render-failed`) or the write fails, `lotan init` SHALL leave the existing file untouched, SHALL report telemetry configured or disabled from the existing file when a reader would accept it and not configured with the failure's reason otherwise, and SHALL exit with the status it would have had without the telemetry step.

#### Scenario: No Vault command still succeeds

- **WHEN** no Vault command is on PATH and no file exists
- **THEN** `init` exits with its normal status and reports telemetry not configured with reason `vault-cli-missing`

#### Scenario: A failed read keeps the existing file

- **WHEN** the Vault read fails and a valid file already exists
- **THEN** the file is unchanged and `init` reports telemetry configured from the existing file

### Requirement: init reports the telemetry outcome without the token

`lotan init` SHALL report the telemetry outcome as one text line and, with `--json`, as a `telemetry` object carrying whether telemetry is configured, `disabled`, the file path, the endpoint host, the source (`vault`, `env`, `file`, `config`, `existing` or `none`), `credential_source` (`vault`, `env`, `file` or `none`) and the reason. The credential, a header value and an attribute value SHALL appear in no output, error text or JSON.

#### Scenario: The token never reaches output

- **WHEN** `init --json` configures telemetry from Vault with a known token
- **THEN** the token occurs in neither stdout nor stderr, and the JSON `telemetry` object has source `vault` and `credential_source` `vault`

### Requirement: verify judges harness assets at their destination

User-scope `lotan verify` SHALL judge every harness payload asset at its user-level destination exactly as it judges any other asset, so a missing or modified harness asset makes user-scope `verify` fail. Source-scope `lotan verify` SHALL judge no harness asset: its report and `--json` `assets` SHALL carry no harness entry, its `harness` array SHALL be empty, its exit status SHALL NOT depend on any harness asset, and it SHALL print one note saying harness assets are judged at user scope.

#### Scenario: A deleted adapter fails verify

- **WHEN** the installed adapter bundle is deleted and every other asset matches
- **THEN** user-scope `lotan verify` reports the bundle missing and exits non-zero

#### Scenario: A deleted adapter does not fail source-scope verify

- **WHEN** the installed adapter bundle is deleted and every source-scope asset matches
- **THEN** source-scope `lotan verify` lists no harness asset, prints the note about user-scope verification, and exits 0

### Requirement: verify reports telemetry status informationally

`lotan verify` SHALL report the user telemetry configuration as one text line and, with `--json`, as a `telemetry` object carrying whether telemetry is configured, `disabled`, the file path, the endpoint host, `credential_source` from the configuration when it loads and, when not configured, the reason. A file carrying `LOTAN_TELEMETRY_DISABLED` SHALL be reported as `telemetry: disabled`. The status SHALL never change the exit status, and no file value other than the endpoint host SHALL be printed.

#### Scenario: Unconfigured telemetry is informational

- **WHEN** every asset matches and no user telemetry configuration file exists
- **THEN** `lotan verify` reports telemetry not configured and exits 0

#### Scenario: Verify shows the disabled marker

- **WHEN** the user file carries `LOTAN_TELEMETRY_DISABLED=true`
- **THEN** `verify` prints `telemetry: disabled` and its JSON has `disabled` true and `configured` false

### Requirement: attach accepts --max-priority

`lotan attach` SHALL accept `--max-priority N`, N an integer from 0 to 4, as the attached fleet's own priority cutoff. `serve` and `loop` SHALL NOT accept the flag. A value outside 0 to 4 SHALL exit 2 before any registration is written or any conductor runs.

#### Scenario: The flag is accepted on attach

- **WHEN** `lotan attach --domain infra --max-priority 0` runs
- **THEN** the infra registration it hands the conductor carries `max_priority` 0

#### Scenario: Out of range is refused at startup

- **WHEN** `lotan attach --domain infra --max-priority 5` runs
- **THEN** it exits 2 with stderr containing `--max-priority must be an integer 0-4, got 5`, and no registration is written

#### Scenario: A non-integer is refused at startup

- **WHEN** `lotan attach --domain infra --max-priority x` runs
- **THEN** it exits 2 with the flag parser's invalid-argument message naming `--max-priority`

#### Scenario: serve has no such flag

- **WHEN** `lotan serve --domain infra --max-priority 0` runs
- **THEN** it exits 2 with stderr containing `unrecognized arguments: --max-priority`

### Requirement: status lists fleets with their effective cutoff

After contract, status shows the one fleet of the repository with its effective cutoff, and `lotan --json status` SHALL carry a single `fleet` object and a `drains` list in place of the fleets list and focus keys. Fields this change adds to status, the tick report and the board say drain.

#### Scenario: A fleet with its own cutoff

- **WHEN** the fleet's registration stores `max_priority` 0 and `[selection] max_priority` is 4
- **THEN** `lotan status` shows the one fleet with cutoff `p0 (attach)` and no other fleet line
- **AND** `lotan --json status` carries one `fleet` object with `max_priority` 0 and `effective_max_priority` 0, a `drains` list, and no `fleets`, `focus` or `focuses` key

#### Scenario: An empty registry

- **WHEN** no registration exists
- **THEN** the text form shows no registered fleet, and the JSON form carries `"fleet": null` and a `drains` list (`[]` when no drain is active) and no `fleets` key

### Requirement: config lists registrations

`lotan config` SHALL list the one registration of the repository's fleet; it lists no `[[fleets]]` declarations.

#### Scenario: Registrations with and without a cutoff

- **WHEN** the fleet's registration stores `max_priority` 0
- **THEN** `lotan --json config` lists exactly that one registration with `max_priority` 0, `registry_errors` is empty, and no `[[fleets]]` declaration is listed

#### Scenario: A registration without a cutoff

- **WHEN** the fleet's registration stores no `max_priority`
- **THEN** `lotan --json config` lists that one registration with `max_priority` null

### Requirement: Tick report lists drains

The tick report SHALL list every drain entry as `<epic|bead> <id>: <unfinished> unfinished, <n> workable now, <active> active`, with the ceiling suffix and pulled-in beads of an epic drain, and SHALL state that only drained work is admitted and that `lotan drain remove <id>` ends one. Beads withheld by `no-auto` under an epic drain are listed with `lotan drain allow <id>` as the way to release one.

#### Scenario: Two drains in JSON

- **WHEN** A and B are active and `tick --json` runs
- **THEN** the document has `focuses` of length two and no `focus` key

#### Scenario: No drain

- **WHEN** no drain is active and `tick --json` runs
- **THEN** `focuses` is `[]`

#### Scenario: A withheld bead names drain allow

- **WHEN** epic E is an active drain, bead B under it is labelled `no-auto`, and `tick` runs
- **THEN** the report lists E as `epic E: ...`, says only drained work is admitted, and lists B with `lotan drain allow B`, never `focus --allow` or a label edit

### Requirement: `pause` pauses every fleet

`lotan pause [--note TEXT]` SHALL pause the repository's one fleet: no new run is admitted until the pause is lifted. Pause is fleet-wide only; `pause --domain` no longer exists.

#### Scenario: Pause everything

- **WHEN** nothing is paused and `lotan pause` is run
- **THEN** it journals `pause.set` with no `domain` key and prints `paused every fleet: no new work will be admitted; runs in flight keep draining and lost runs are still revived`

#### Scenario: Idempotent

- **WHEN** every fleet is already paused and `lotan pause` is run
- **THEN** it writes nothing, prints `already paused every fleet` with who set it and when, and exits 0

#### Scenario: A domain-scoped pause is refused

- **WHEN** `lotan pause --domain infra` is run
- **THEN** it exits with the usage code naming the unknown flag and writes nothing

### Requirement: Bare `pause --clear` lifts every pause

`pause --clear` lifts every pause, the fleet-wide pause and any domain-scoped pause recorded by an earlier binary, recording one clear event per scope. `pause --status` SHALL list such a leftover scoped pause as `legacy scoped pause <scope> (cleared by pause --clear)`.

#### Scenario: Clear everything

- **WHEN** the fleet-wide pause is set and a domain-scoped pause for `infra` recorded by an earlier binary is also present, and `lotan pause --clear` is run
- **THEN** it journals one `pause.cleared` per scope (one with no `domain` key and one for `infra`) and no pause remains

#### Scenario: A leftover scoped pause is listed

- **WHEN** a domain-scoped pause for `infra` recorded by an earlier binary is present and `lotan pause --status` is run
- **THEN** it lists `legacy scoped pause infra (cleared by pause --clear)`

### Requirement: `pause --status` shows pauses read-only

`lotan pause --status [--domain D]` SHALL write nothing and list every active pause, or with `--domain` the pauses in effect for D, each with scope, actor, time, note and how many runs in its scope hold a pane; with none it SHALL print `no pause is set — every fleet admits new work`. Under `--json` it SHALL print a list of `{scope, domain, set_by, set_at, note, active}`, `[]` when none. `--status` with `--clear` or `--note` SHALL exit 2.

#### Scenario: Status lists a domain pause

- **WHEN** infra is paused and `lotan --json pause --status` is run
- **THEN** it prints a one-element list whose entry has `scope` `domain` and `domain` `infra`, and writes nothing

#### Scenario: Status with nothing paused

- **WHEN** nothing is paused and `lotan --json pause --status` is run
- **THEN** it prints `[]`

### Requirement: The tick report carries the fleet's pauses

The tick report document SHALL carry `pauses` directly after `focuses`: a list, empty when the fleet is not paused, of one object per pause in effect for that fleet, in journal order, with `scope` (`global` or `domain`), `domain`, `set_by`, `set_at` and `note`. The text report SHALL print one PAUSED line per such pause before the FOCUS lines and one trailer saying how many runs are in flight or that the fleet is drained.

#### Scenario: Paused tick JSON

- **WHEN** a pause on every fleet is active and `tick --json` runs
- **THEN** `pauses` has one entry with `scope` `global`, and `focuses` is still present

#### Scenario: Not paused

- **WHEN** no pause is active
- **THEN** `tick --json` carries `"pauses": []`

### Requirement: `status` shows every pause

`status` SHALL print one PAUSED block per active pause before the FOCUS blocks, reading `PAUSED, DRAINED` when no run in that pause's scope holds a pane. `status --json` SHALL always carry a `pauses` list.

#### Scenario: Drained

- **WHEN** every fleet is paused and no run holds a pane
- **THEN** `status` shows `PAUSED, DRAINED — every fleet: no new work is admitted; no run holds a pane`

#### Scenario: Status JSON when nothing is paused

- **WHEN** no pause is active
- **THEN** `status --json` carries `"pauses": []`

### Requirement: The tick report shows each drain's ceiling

Each object of the tick report document's `focuses` list SHALL carry `max_priority` (integer, or null with no ceiling), `above_ceiling` (integer, 0 with no ceiling) and `pulled_in` (a list of `{id, title, priority, rank}` for the drain's blockers pulled in from outside its epic, `[]` when none). For a ceiling drain, `unfinished` SHALL count within-ceiling plus pulled-in beads.

#### Scenario: A ceiling drain in tick JSON

- **WHEN** drain E has ceiling 2, three beads above the ceiling, and one outside P4 blocker X pulled in at rank 2
- **THEN** its `focuses` object carries `max_priority: 2`, `above_ceiling: 3` and `pulled_in: [{id: X, title, priority: 4, rank: 2}]`

#### Scenario: A ceiling-less drain in tick JSON

- **WHEN** drain E has no ceiling
- **THEN** its `focuses` object carries `max_priority: null`, `above_ceiling: 0` and `pulled_in: []`

### Requirement: The text reports show each drain's ceiling

The tick text FOCUS line of a ceiling drain SHALL add `ceiling P<N>, <k> above it left untouched` and one `pulled in from outside` line per outside blocker; a drain without a ceiling SHALL print exactly today's line. The `status` FOCUS block of a ceiling drain SHALL add a ceiling line read from the folded board, with no tracker read and no new `status --json` field. Bare `focus --json` SHALL carry `max_priority` per drain.

#### Scenario: Status shows the ceiling

- **WHEN** drain E has ceiling 2 and `status` is run
- **THEN** E's FOCUS block carries a ceiling line naming P2, and `status --json` carries no new field

#### Scenario: A ceiling-less drain prints today's line

- **WHEN** drain E has no ceiling and a tick runs
- **THEN** its FOCUS line is byte-identical to the line printed before this change

### Requirement: Tick report lists human-gated parks

The tick report SHALL list every currently parked human-gated run whose park episode has not been alerted in the home pane, with its run, bead, blockers and action in the rendered text, and additionally its gate kind and `parked_at` under key `human_gated` in `status --json` and `tick --json` (an empty array when there are none). On the tick a run newly parks human-gated, the fleet SHALL emit one batched notice line naming the new runs and their actions, also logged at WARN, whether or not the fleet has a home pane and whether or not `[compact]` is enabled.

#### Scenario: A deferred alert stays listed

- **WHEN** a run parks human-gated and its home-pane alert is deferred because the pane is busy
- **THEN** `human_gated` lists it on that tick and on every later tick until `run.human_alerted` is journaled for that episode

#### Scenario: The WARN line on a headless fleet

- **WHEN** a headless fleet parks a run on a `needs-spec` blocker
- **THEN** that tick emits one WARN-logged notice line naming the run and "request Research", and later ticks emit none for it

#### Scenario: No human-gated parks

- **WHEN** no parked run is human-gated
- **THEN** `human_gated` is an empty array and no notice line is emitted

### Requirement: init disables telemetry from the enabled key

When the resolved `enabled` is false, `lotan init` SHALL contact no credential source: no Vault command, no read of the `credential_env` variable and no open of `credential_file`. It SHALL report the line `telemetry: disabled` and, with `--json`, `disabled` true.

#### Scenario: A local false beats a committed true

- **WHEN** the committed layer sets `enabled = true`, the local layer sets `enabled = false`, and a user file holds a bearer token
- **THEN** no credential source is contacted and `init` reports `telemetry: disabled`

### Requirement: init writes the disabled marker

When the resolved `enabled` is false, `lotan init` SHALL rewrite the user file to `LOTAN_TELEMETRY_DISABLED=true` plus only `LOTAN_TELEMETRY_LOCAL_LOG_MAX_BYTES`, when `local_log_max_bytes` is not the default, and the configured attribute keys. No endpoint, protocol, header or stored token SHALL survive.

#### Scenario: Turning telemetry off drops the stored token

- **WHEN** a user file holds an endpoint and a bearer token and the operator sets `enabled = false` and re-runs `init`
- **THEN** the file holds `LOTAN_TELEMETRY_DISABLED=true` and no endpoint, header or token

### Requirement: config reports the telemetry table without values

`lotan config` SHALL report the `[telemetry]` table's `otlp_endpoint`, `otlp_protocol`, `vault_address`, `vault_secret` and `vault_field` as before, followed by `enabled`, the per-signal endpoints and `*_enabled` keys, `credential_source`, `credential_env`, `credential_file`, `credential_header`, `header_names`, `attribute_keys` and `local_log_max_bytes`.

#### Scenario: The new keys are listed

- **WHEN** the local layer sets `enabled = false` and `credential_env`
- **THEN** `config` shows `enabled` false and `credential_source` env

### Requirement: config never prints header or attribute values

`lotan config` SHALL NOT print a static header value, `credential_prefix` or an attribute value; it SHALL print header names and attribute keys only.

#### Scenario: Header and attribute values stay out of config

- **WHEN** the local layer sets a static header, a `credential_prefix` and an attribute
- **THEN** `config` shows the header name and attribute key and none of their values

### Requirement: Status, verify and tick state the billing mode

The read-only commands SHALL state the resolved billing mode, the value of `[usage] mode` after configuration loading, with exactly the literals `api` and `subscription`. `lotan status` SHALL print `billing: api` or `billing: subscription` as the first line of its text output, and `status --json` SHALL carry the key `billing_mode` with the same value. The tick report document that `tick --json` prints SHALL carry the key `billing_mode` with the same value, placed directly after `owns`; because the conductor nests that document under `report` in a domain's `reports.jsonl` stream, every stream entry for a successful tick SHALL carry it too. The tick text report SHALL be unchanged. `lotan verify` SHALL print the same `billing:` line as the last line of its text output when the repository configuration loads, and no billing line when it does not; the line SHALL be informational and SHALL never change the exit status, and the `verify --json` document SHALL gain no key.

#### Scenario: Status in API mode

- **WHEN** the local configuration layer sets `[usage] mode = "api"` and the operator runs `lotan status`
- **THEN** the first line of the output is `billing: api`, and `lotan --json status` carries `"billing_mode": "api"`

#### Scenario: Status with the key omitted

- **WHEN** no configuration layer sets `[usage] mode`
- **THEN** `lotan status` prints `billing: subscription` and `status --json` carries `"billing_mode": "subscription"`

#### Scenario: Tick report carries the billing mode

- **WHEN** a tick runs with `[usage] mode = "api"` and its report is printed with `tick --json`
- **THEN** the document carries `"billing_mode": "api"` directly after `owns`, and the same key appears under `report` in the conductor's `reports.jsonl` entry for that tick

#### Scenario: Verify states the mode without affecting its exit

- **WHEN** the configuration sets `[usage] mode = "api"` and an installed asset differs from the payload
- **THEN** `lotan verify` prints `billing: api` as its last text line and exits with the same drift status it would without the line, and `verify --json` carries no `billing_mode` key

#### Scenario: Verify without a loadable configuration

- **WHEN** `lotan verify` runs where no repository configuration can be loaded
- **THEN** it prints no billing line and exits as it would have before this change

### Requirement: Status states the usage role

In subscription billing mode `lotan status` SHALL print exactly one usage-role line directly after the `billing:` line, and `status --json` SHALL carry the same facts under the key `usage_role`. Status SHALL read the role only from the user-wide usage-writer record (`~/.lotan/usage-writer`, read through `usagewriter.ReadRecord`): it SHALL never take or probe the usage lease, never open `usage.lock` and never write the record, so a status probe cannot block a writer takeover. When the record holds this repository's key the line SHALL be `usage: writer`; when it holds another repository's key the line SHALL be `usage: follower (writer repo <key>)` with the record's 64-hex key; when the record is absent or invalid the line SHALL be `usage: follower (no writer record)`, status SHALL still exit 0, and it SHALL print no path and nothing on stderr for it. The JSON value SHALL be an object with `role` (`writer` or `follower`) and `writer_repo` (the record's key, omitted when there is no valid record). The line reports the record, which names the last lease holder and can be stale after that writer exits. In API billing mode status SHALL read no record and SHALL print no usage-role line and no `usage_role` key.

#### Scenario: This repository holds the record

- **WHEN** the billing mode is subscription and the usage-writer record holds this repository's key
- **THEN** the second line of `lotan status` is `usage: writer`, and `status --json` carries `"usage_role": {"role": "writer", "writer_repo": "<this repository's key>"}`

#### Scenario: Another repository holds the record

- **WHEN** the billing mode is subscription and the record holds another repository's key
- **THEN** the second line is `usage: follower (writer repo <that key>)`, and `status --json` carries `role` `follower` with that `writer_repo`

#### Scenario: No usable record

- **WHEN** the billing mode is subscription and the record is absent, or is not a private regular file holding one 64-lowercase-hex key
- **THEN** the second line is `usage: follower (no writer record)`, `status --json` carries `role` `follower` with no `writer_repo`, status exits 0 and writes nothing to stderr

#### Scenario: Status never takes the lease

- **WHEN** `lotan status` runs in subscription mode under a home with no `usage.lock`
- **THEN** it creates no `usage.lock` and leaves the record unchanged

#### Scenario: API mode shows no usage role

- **WHEN** the configuration sets `[usage] mode = "api"` and a record exists
- **THEN** `lotan status` prints no `usage:` line and `status --json` carries no `usage_role` key

### Requirement: Worktree sweep scope and mapping

The worktree sweep SHALL inventory scheduler sibling trees (under [worktree] root, named by name_template), workflow trees under `.worktrees/<goal>/`, empty and leftover dirs, shared scratch such as `.worktrees/_briefs`, and hidden refs under `refs/lotan/reaped/`. A sibling tree SHALL map to its bead through live and archived run records that name it, a workflow tree through its `<goal>` dir name; a tree with no mapping is unmapped. An unmapped empty dir SHALL be removed. An unmapped non-empty dir is only reported.

#### Scenario: Unmapped non-empty dir

- **WHEN** a dir under the sibling root matches name_template, has entries and no run record names it
- **THEN** the sweep reports it with reason `unmapped` and changes nothing

### Requirement: Worktree sweep never touches owned or open work

A tree SHALL never be touched while a live run owns it, its bead is open or unreadable, or a running process sits inside it. Linux cwd probing SHALL skip exited, zombie, other-user, and same-UID `EACCES` non-dumpable PIDs with valid `status` once self-cwd succeeds, failing closed otherwise; macOS SHALL probe same-UID cwds via bounded `lsof` and fail closed on error. Before removal, the sweep SHALL re-check state via quarantine, never force-remove, and never touch remotes.

#### Scenario: Change between classification and removal

- **WHEN** a closed bead's tree gains a commit or an uncommitted change after the sweep classified it
- **THEN** the sweep keeps the tree this pass

#### Scenario: Process inside the tree

- **WHEN** a closed bead's merged tree is the working directory of a running process
- **THEN** the sweep keeps it with reason `in-use`

#### Scenario: Same-UID non-dumpable process does not paralyze Linux worktree sweep

- **WHEN** a Linux host runs a same-UID non-dumpable process (such as `kscreenlocker_greet` or `ssh-agent`) whose `/proc/<pid>/cwd` returns `EACCES` while `/proc/<pid>/status` parses validly and the sweep's own `/proc/<self>/cwd` is readable
- **THEN** the sweep skips that PID and classifies eligible closed-bead worktrees normally rather than keeping all trees as `in-use`

#### Scenario: Broken `/proc` or unreadable self-cwd still fails closed

- **WHEN** `/proc` is unavailable or the sweep cannot read its own `/proc/<self>/cwd`
- **THEN** the sweep keeps every tree with reason `in-use`

#### Scenario: macOS process inside tree is detected natively

- **WHEN** the sweep runs on macOS and a running same-UID process has its working directory inside a closed bead's worktree
- **THEN** the native macOS `lsof` cwd probe detects it and keeps that tree with reason `in-use`

### Requirement: Worktree sweep removes merged trees

When a closed bead's clean tree is merged—tip is an ancestor of `refs/remotes/origin/main`, or `gh` reports its PR into `main` or `epic/*` as `MERGED` with `headRefOid` equal to the tip—the sweep SHALL remove the tree and delete the local branch (detached trees judged by tip alone). A merged PR for another tip SHALL NOT count, and a failed `gh` read SHALL keep both branch and tree.

#### Scenario: Branch advanced after its merge

- **WHEN** a closed bead's clean tree is on a branch whose merged PR's head commit is not the tree's tip, and the tip is not in origin/main
- **THEN** the sweep treats the work as unmerged and, past the grace, saves it under `refs/lotan/reaped/<branch>` before removing the tree

#### Scenario: Squash-merged branch

- **WHEN** a closed bead's clean tree is on a branch whose PR gh reports MERGED with that PR's head commit equal to the tree's tip
- **THEN** the sweep removes the tree and deletes the local branch

#### Scenario: Squash-merged child branch into `epic/*`

- **WHEN** a closed child bead's clean tree is on a branch whose PR targeting `epic/lotan-ziz` gh reports MERGED with `headRefOid` equal to the tree's tip
- **THEN** the sweep removes the tree and deletes the local branch

### Requirement: Worktree sweep saves unmerged or dirty work

Clean unmerged closed-bead trees SHALL be saved under `refs/lotan/reaped/<branch>`, commented on the bead, and removed immediately without waiting `sweep_grace_days`. Dirty closed-bead trees and retired molecule roots (after `sweep_grace_days`, default `1`, from `closed_at` or `retired_at`; kept if no timestamp is readable) SHALL commit non-ignored changes, save to `refs/lotan/reaped/<branch>`, comment the bead, and delete branch and tree; failures keep the tree.

#### Scenario: Dirty tree past its grace

- **WHEN** a closed bead's tree has an untracked file and `sweep_grace_days` (default `1`) has passed
- **THEN** the file is committed, the commit is saved under `refs/lotan/reaped/<branch>`, the bead gets a comment naming the hash and ref, and the branch and tree are deleted

#### Scenario: Clean unmerged closed-bead tree is saved and removed immediately

- **WHEN** a closed bead's worktree has unmerged commits and a clean working tree within `sweep_grace_days`
- **THEN** the sweep saves the commit under `refs/lotan/reaped/<branch>`, comments the hash and ref on the bead, and removes the branch and tree immediately

#### Scenario: Retired molecule root is reaped after grace

- **WHEN** a retired molecule generation worktree is no longer owned by a live run or in-use process and `sweep_grace_days` has passed since its `retired_at` timestamp
- **THEN** the sweep saves its state under `refs/lotan/reaped/*` and removes the retired worktree

### Requirement: Worktree sweep ages hidden refs and scratch

The sweep SHALL remove aged leftovers as follows. Hidden refs older than 30 days are deleted, where 30 is the default of `sweep_ref_retention_days`, which sets the age. The age SHALL restart whenever the sweep saves to the ref again, and a ref whose commit is still a tree's HEAD or a local branch tip SHALL NOT be deleted. A closed goal's scratch goes with its dir. Scratch that holds a checkout of any repository at any depth SHALL be kept, and so SHALL its goal dir. A goal dir SHALL be removed only after every worktree under it is gone; a child worktree that was kept or failed keeps the dir. Non-goal scratch older than the grace period (`sweep_grace_days`) is removed by mtime.

#### Scenario: Expired hidden ref

- **WHEN** a ref under refs/lotan/reaped/ was written longer ago than sweep_ref_retention_days
- **THEN** the sweep deletes it

### Requirement: Worktree sweep plan and apply share one classification

The sweep SHALL expose a plan that classifies every entry as reap, keep or report with a reason and has no side effect, and an apply that runs the same classification and acts on every reap verdict, recording each entry's outcome as removed, kept or failed. One entry's failure SHALL NOT stop the others. Concurrent apply passes SHALL be serialized so that work is never saved twice and a tree already removed is not a failure.

#### Scenario: Two passes at once

- **WHEN** the loop and `lotan worktrees --apply` apply the sweep at the same time
- **THEN** each saved work appears under one hidden ref with one bead comment and no entry fails

### Requirement: Loop worktree sweep reports every removal and keep

The scheduler loop SHALL run the worktree sweep (the same sweep `lotan worktrees --apply` runs) inside the tick, after reap, only while `[worktree] sweep_enabled` is true, and at most once per fixed interval per scheduler process. A sweep pass that cannot run SHALL add an error to the tick report and SHALL NOT fail the tick. Each pass SHALL add one tick-report action per tree, directory, scratch path or hidden ref it handles: `worktree-removed` for every removal, and `worktree-kept` for every keep, naming the path and the keep reason; an entry the sweep only reports SHALL appear as `worktree-kept` marked reported only, and an entry whose removal failed SHALL appear as a tick-report error. The sweep adds no action kind and no journal event kind. A tree left in place when a run was archived without reap (a dead worker or a throttle handoff) SHALL be removed by a later pass once its bead is closed, under the sweep rule.

#### Scenario: Merged tree of an archived run is removed by the loop

- **WHEN** `sweep_enabled` is true and a run archived by the dead-worker path left a clean tree whose branch is merged and whose bead is now closed
- **THEN** the next sweep pass removes the tree and the tick report carries a `worktree-removed` action naming its path

#### Scenario: Sweep disabled

- **WHEN** `sweep_enabled` is false
- **THEN** no tick runs the sweep and no tick report carries a sweep action, while `lotan worktrees --apply` still runs it

#### Scenario: Sweep cannot run

- **WHEN** a sweep pass cannot run at all
- **THEN** the tick report carries one error for it and the tick still completes

### Requirement: lotan worktrees lists and applies the worktree sweep

The `lotan worktrees` subcommand SHALL list every worktree the sweep inventories with its verdict, and `lotan worktrees --apply` SHALL run the same sweep the scheduler loop runs, now. Without `--apply` the command SHALL change nothing: it prints each entry with its verdict (reap, or keep plus its reason; an entry that is only reported is shown as reported). With `--apply` it SHALL act on every reap verdict and print each entry with its outcome (removed, kept or failed, naming any hidden ref and commit that saved work). The command SHALL take no flag beyond `--apply` and the global options, SHALL run whether or not `[worktree] sweep_enabled` is true, and SHALL need no multiplexer session. With the global `--json` option it SHALL print the entries as one JSON document. It exits 0 when the sweep ran and no entry failed, and exits non-zero when the sweep could not run or any entry failed.

#### Scenario: listing changes nothing

- **WHEN** an operator runs `lotan worktrees`
- **THEN** every tree is printed with its verdict and no tree, branch, ref or bead is changed

#### Scenario: apply runs the sweep now

- **WHEN** an operator runs `lotan worktrees --apply`
- **THEN** the same sweep the loop runs acts on every reap verdict and every entry is printed with its outcome

#### Scenario: sweep disabled in config

- **WHEN** `[worktree] sweep_enabled` is false and an operator runs `lotan worktrees --apply`
- **THEN** the sweep still runs

#### Scenario: a failed entry

- **WHEN** any entry's outcome is failed, or the sweep cannot run at all
- **THEN** the command exits non-zero

### Requirement: verify and status print the tier binding table

`lotan verify` inside a repository and `lotan status` SHALL print the same tier binding table, built by one function: one row per persona of the ladder, giving its tier and, per provider, `model / effort`. The row of a persona whose tier is the top tier SHALL mark it `(top)`. Every persona of the ladder has a tier, so the tier binding table has no legacy row. `lotan verify` outside a repository SHALL print no table.

#### Scenario: The top tier is marked

- **WHEN** the ladder assigns `principal-architect` the tier `frontier` and `[top_tier] tier` resolves to `frontier`
- **THEN** `lotan status` prints a `tiers: top tier frontier` line and the `principal-architect` row reads `frontier (top)` followed by each provider's `model / effort`

#### Scenario: A persona without a tier is legacy

- **WHEN** one persona of the persona set has no `[personas.<persona>]` entry in any layer
- **THEN** no row reads `legacy`: the ladder fails to load, so `lotan verify` reports a `tiers: error:` line naming the persona and exits 1, and `lotan status` fails with that configuration error

### Requirement: The tier binding table in JSON and on load failure

With `--json` both SHALL carry the table as a `tiers` object holding `top_tier` and one `personas` entry per persona with its `tier`, `top` flag and `bindings`. A checkout whose ladder holds no persona SHALL print no table and carry no `tiers` key. A ladder or top tier that fails to load SHALL make `lotan verify` report one `tiers: error:` line and a `tiers.error` string and exit 1, and SHALL make `lotan status` fail with that configuration error.

#### Scenario: A broken ladder fails verify and status

- **WHEN** the repo override names a tier that no layer defines
- **THEN** `lotan verify` prints one `tiers: error:` line and exits 1, and `lotan status` exits non-zero with the configuration error naming the file

### Requirement: verify consults the harness catalog only for providers in use

`lotan verify` in the repository scope SHALL run `pi --list-models` at most once, and only when some persona with a tier is bound on a provider in use. A provider is in use when the ladder binds it and `[usage] auth_keys` names it; a provider is logged in when the catalog lists at least one model for it.

#### Scenario: No tiered persona on a provider in use

- **WHEN** no persona with a tier is bound on a provider that `[usage] auth_keys` names
- **THEN** `lotan verify` does not run `pi --list-models`

### Requirement: verify refuses tier model ids absent from the harness catalog

For a logged-in provider in use, a binding of a persona with a tier whose model id the catalog does not list SHALL be refused: verify prints one `refused:` line naming persona, tier, provider and model, and exits 1.

#### Scenario: An unknown model id is refused

- **WHEN** the repo override binds tier `capable` on `anthropic` to a model id the catalog does not list, and `anthropic` is logged in and named in `[usage] auth_keys`
- **THEN** `lotan verify` prints `refused: persona <persona> tier capable provider anthropic: model <id> is not in the harness catalog` for each persona of that tier and exits 1

### Requirement: verify reports providers it cannot check as unverified

A provider in use that is not logged in SHALL be reported `unverified` and never refused; a missing or failing `pi` SHALL report every provider in use `unverified`. No other command and no CI job SHALL run `pi --list-models` except through `lotan verify`. CI adds no direct catalog call or setup. Tests that install the embedded payload and run repository verify can reach verify's bounded probe when `pi` is on PATH; there, `unverified` is non-gating and a refusal fails the test.

#### Scenario: A provider without a login is unverified

- **WHEN** `openai-codex` is named in `[usage] auth_keys` and bound by the ladder but the catalog lists no model for it
- **THEN** `lotan verify` prints `unverified: provider openai-codex is in use but not logged in to pi`, refuses nothing for it, and its exit status does not depend on it

#### Scenario: No pi on PATH

- **WHEN** no `pi` executable is on PATH
- **THEN** `lotan verify` reports every provider in use `unverified` and its exit status does not depend on the tier check

### Requirement: verify reports effort clamped by pi

When the harness catalog shows that a bound model does not support thinking and the binding's effort is not `off`, `lotan verify` SHALL report the binding `clamped` with one `clamped:` line naming persona, tier, provider, model and effort, and SHALL NOT refuse it or change its exit status. Because the catalog shows only whether a model supports thinking, a reduction from one supported effort level to a lower one on a thinking-capable model SHALL NOT be reported.

#### Scenario: Effort on a model without thinking is clamped

- **WHEN** a logged-in provider in use binds a model whose catalog row shows thinking `no`, with effort `high`
- **THEN** `lotan verify` prints a `clamped:` line for that binding and exits 0 when nothing else fails

### Requirement: `activate` writes the Pi persona settings from the tier ladder
`lotan activate <profile>` SHALL write `.pi/settings.json` in the checkout from the tier ladder (`tiers.Load`), the `[roles]` table of `.lotan/adapters/adapter.toml`, and the `defaultProvider` and `defaultModel` of `.pi/persona-profiles/<profile>.json`; it SHALL ignore every other profile key. It SHALL emit `subagents.agentOverridesByProvider`, a structured per-provider reviewer bindings map consumed by the Lotan Pi extension, and strict `subagents.modelScope.agents` allowlists for every native Pi cross-family reviewer runtime agent (`shachar-review-<provider>-<persona>`, including `anthropic-account-2..10` mirrors for `anthropic`). The command SHALL be offline and SHALL preserve unowned keys of `.pi/settings.json`. `.pi/settings.same-family.json` is no longer required.

#### Scenario: Activating a profile
- **WHEN** `lotan activate claude` runs in a checkout with a valid ladder and profile
- **THEN** `.pi/settings.json` is written, `defaultProvider` and `defaultModel` equal the profile's, and each persona override is its ladder binding on that provider

#### Scenario: An unknown profile
- **WHEN** `lotan activate nope` runs and `.pi/persona-profiles/nope.json` does not exist
- **THEN** the command exits non-zero naming the profile and writes no settings file

#### Scenario: An untiered persona
- **WHEN** a persona of the persona set has no tier assignment in the ladder
- **THEN** the command exits non-zero naming the file and the persona and writes no settings file

#### Scenario: Activate emits native reviewer bindings and strict modelScope entries for google-ai-ultra
- **WHEN** `lotan activate` runs against a tier ladder binding `anthropic` and `google-ai-ultra`
- **THEN** `.pi/settings.json` contains reviewer bindings and `modelScope.agents["shachar-review-google-ai-ultra-review-senior-engineer"]` allowing `google-ai-ultra/gemini-4-neon`

### Requirement: `drain` manages the drain list
The CLI SHALL provide the `lotan drain` family for both drain-list management (`add`, `remove`, `list`, `status`, `allow`) and detached drain-daemon control (`start`, `stop`, `restart`, `logs`). Existing drain-list admission and inspection semantics for `add`, `remove`, `list`, `status`, and `allow` remain unchanged.

#### Scenario: a loose bead joins a working loop
- **GIVEN** mode is drains and bead B has no active drain ancestor
- **WHEN** the operator runs `lotan drain add B`
- **THEN** B becomes a one-bead drain ranked by its own priority

#### Scenario: a bead under an active drain is refused
- **GIVEN** epic E is an active drain and bead B is its descendant
- **WHEN** the operator runs `lotan drain add B`
- **THEN** the command exits non-zero naming E and the drain list is unchanged

#### Scenario: Existing drain admission verbs continue unchanged alongside daemon verbs
- **WHEN** the operator runs `lotan drain add <id>`, `lotan drain list`, or `lotan drain status --json`
- **THEN** admission, listing, and `lotan.drain.status/v1` measurement behave identically to prior releases

### Requirement: `drain allow` releases a `no-auto` bead inside an epic drain

`lotan drain allow <bead> [<bead>...] [--note TEXT]` SHALL release each named `no-auto` bead for unattended work under the active epic drain that contains it, in both `[selection] mode` values from the expand release on; it replaces `focus --allow` and its arguments, refusals and journal effect are those of today's `focus --allow`. Arguments: one or more bead ids and an optional note; no other flag is accepted (`--max-priority` and `--clear` are usage errors) and no bead id is a usage error. Each bead resolves to exactly one drain: the active epic drain whose subtree contains it, or else the one drain whose ceiling pulls it in. Refusals, each exiting non-zero and journalling nothing: no epic drain is active; a bead is inside no active drain; a bead is pulled in by more than one drain; the tracker listing fails. Journal effect: one `focus.bead_allowed` event per bead naming the bead, the owning drain epic, the actor and the note, written in argument order after every bead resolved; the allowance ends when that drain ends. A journal write that fails partway reports the beads already journalled and those not journalled, and exits non-zero. It is the only release of a `no-auto` hold inside a drain; every report and hint that names such a release names `lotan drain allow <id>`, never a label edit by hand.

#### Scenario: a held bead is released
- GIVEN epic E is an active drain and bead B under it is labelled no-auto
- WHEN the operator runs `lotan drain allow B`
- THEN one focus.bead_allowed event names B and E and B becomes admissible under E

#### Scenario: a bead outside every drain is refused
- GIVEN epic E is an active drain and bead C is not in its subtree nor pulled in
- WHEN the operator runs `lotan drain allow C`
- THEN the command exits non-zero naming E and writes no journal event

### Requirement: `drain status` is the CLI-owned drain measurement

`lotan drain status [<id>]` SHALL measure active drains in rank order and emit fixed-format text plus `--json` under schema `lotan.drain.status/v1`, including optional `closeout` (omitted when absent) alongside all existing fields. When an entry has an active `closeout`, `done` SHALL be `false`, text output SHALL omit `, done`, and text output SHALL print a `closeout:` line naming stage and PR/release URLs. No skill, formula, or script recomputes these fields.

#### Scenario: JSON is stable

- **WHEN** `lotan drain status --json` runs twice with two active drains and no tracker or journal change
- **THEN** both outputs are byte-identical and carry schema `lotan.drain.status/v1`

#### Scenario: Epic in closeout is not marked done

- **WHEN** epic drain E has 10/10 child beads closed and `Board.EpicCloseouts["E"]` is in stage `awaiting-release` with PR `#45` and release run URL
- **THEN** `lotan drain status --json` emits `done: false` and `closeout.stage: "awaiting-release"` with PR and release run URLs, and text output omits `, done` and prints a `closeout:` line naming stage and URLs

### Requirement: `lotan focus` is removed

Through the migrate phase `lotan focus` SHALL behave as before and, in drains mode, SHALL print a deprecation notice naming `lotan drain`. After contract `lotan focus` is removed: `lotan focus` with any arguments SHALL exit with the usage code and a message naming `lotan drain`, and it SHALL change nothing.

#### Scenario: focus after contract
- WHEN the operator runs `lotan focus E` on a contract-phase binary
- THEN it exits 2, names `lotan drain` and writes no journal event

### Requirement: No command accepts `--domain`

After contract, No command accepts `--domain`: serve, attach, loop, tick, pause, adopt, worker, release and config SHALL refuse it as an unknown flag, and every command SHALL act on the one fleet of the repository, whose identity comes from the configuration's single-fleet resolution. Registration state written by an earlier binary is honoured when its name matches the resolved fleet and is otherwise cleared as stale with one warning line, so the conductor serves exactly one fleet.

#### Scenario: a leftover second registration
- GIVEN an earlier binary registered fleets `lotan` and `rust`
- WHEN a contract-phase loop starts with resolved fleet `lotan`
- THEN `rust` is cleared as stale with a warning and only `lotan` is served

### Requirement: Tick report lists epic closes

The tick report SHALL carry `epic-closed` actions in close order, `epic-integration` when an integration PR is open or awaiting merge, and `epic-closeout` when held in release confirmation or `release-failed`. Each `focuses` entry in `tick --json` (and `reports.jsonl`) SHALL carry `closeout` when active. Failed closes SHALL appear in `errors` with their consecutive-failure count.

#### Scenario: A tick closes two epics

- **WHEN** a tick closes sub-epic S and then epic E
- **THEN** its actions include `epic-closed` for S followed by `epic-closed` for E

#### Scenario: A tick holding an epic in release confirmation reports closeout state

- **WHEN** drain E is in `awaiting-release` on a tick
- **THEN** the tick report includes an `epic-closeout` action for E and E's `focuses` entry carries its `closeout` object

#### Scenario: A failed close is an error

- **WHEN** closing epic E fails for the first time
- **THEN** the report's errors name E with `(1/3 consecutive)` and no `epic-closed` action names E

### Requirement: `lotan context` lifecycle subcommand family

`lotan` SHALL provide an offline, cwd-relative `context` subcommand family (`lint`, `standards`, `audit`, `test`, and `eval {prepare,run,score,calibrate}`) with `--json` output tagged `lotan.context.<action>/v1` and exit codes `0` (clean or warnings only), `1` (error finding or failed test), and `2` (usage error, invalid overlay, or refusal).

#### Scenario: Standalone repository audit succeeds without `.agents/docs/`

- **WHEN** `lotan context audit <repo> --json` runs on a repository containing `AGENTS.md` and no `.agents/docs/`
- **THEN** it audits `AGENTS.md` and any sibling harness entrypoints, emits a `lotan.context.audit/v1` document, and exits `0` when no error findings exist

#### Scenario: Cross-suite always-loaded budget roll-up excludes hidden skills

- **WHEN** `lotan context audit <repo> --json` runs on a repository containing `AGENTS.md`, passively advertised skills/personas, and skills with `disable-model-invocation: true`
- **THEN** the `budget_rollup` reports per-surface bytes (`entrypoints`, `skills`, `personas`, `total`) counting only passively advertised skills and personas and excluding hidden skills

#### Scenario: Overlay cannot relax locked context invariants

- **WHEN** `.agents/context-standards.toml` attempts to suppress or relax a `locked = true` rule or limit
- **THEN** `lotan context audit` refuses the overlay and exits `2`

#### Scenario: Broken progressive-disclosure link fails audit

- **WHEN** `AGENTS.md` or a file under `.agents/docs/` links to a missing relative target under `docs/` or `openspec/`
- **THEN** `lotan context audit` reports an error finding naming the file and target and exits `1`

### Requirement: `lotan standards` cross-suite integrity and staleness subcommand family

`lotan` SHALL provide an offline `standards` subcommand family (`status` and `check`) backed by the shared compiled research registry (`internal/researchstd`), emitting `lotan.standards.<action>/v1` JSON when `--json` is passed.

#### Scenario: `lotan standards check` verifies cross-suite citation integrity

- **WHEN** `lotan standards check --json` runs
- **THEN** it verifies that every rule across `skill`, `persona`, and `context` standards cites an active source in the shared registry and that no active source is orphaned, exiting `0` when valid and `1` on any integrity violation

#### Scenario: `lotan standards status` reports review freshness and domain coverage

- **WHEN** `lotan standards status --stale-days 180 --json` runs
- **THEN** it reports each source's `id`, `reviewed_at`, `status`, citing rule counts per domain, and staleness flag, and exits `0`

### Requirement: status surfaces active epic closeouts and lifecycle release policy

`lotan status` (text and `--json`) SHALL include active `closeout` state on each matching `drains[]` entry (omitted when absent) and resolved `release` under `lifecycle`. When an epic newly enters `release-failed` or human-gated `awaiting-release-pr`, the conductor SHALL emit one scrubbed WARN notice and, when `[compact].enabled` is true with a live home pane, type one scrubbed fixed-wording alert line once per episode without interpolating tracker or workflow text.

#### Scenario: Status JSON exposes lifecycle release policy and drain closeout

- **WHEN** `.agents/lifecycle.toml` configures `[release] mode = "release-please"` and active drain E has a folded `release-failed` closeout
- **THEN** `lotan --json status` includes `lifecycle.release.value == "release-please"` and `drains[0].closeout.stage == "release-failed"`, and text output renders both

### Requirement: External issue tracker import (`lotan import`) and `external_ref` propagation
`lotan` SHALL provide `lotan import github` (built-in GitHub/GHES issue import via `gh`) and `lotan import external <REF>` (pluggable local-only `[tracker.external] fetch_command`), creating or updating deduplicated beads carrying `external_ref` and emitting `lotan.import/v1` JSON when `--json` is passed. Claimed runs SHALL propagate `external_ref` into `run.claimed`, `worktree` `{external_ref}`/`{external_slug}` templates, `LOTAN_EXTERNAL_REF`, and PR title templates.

#### Scenario: Repeated GitHub issue import is idempotent by `external_ref`
- **WHEN** `lotan import github --issue 42 --json` runs twice against the same repository
- **THEN** the first run creates one bead with `external_ref = "gh-42"` and the second run updates or reports it as existing without creating a duplicate bead

#### Scenario: External CLI adapter imports a Jira ticket
- **WHEN** `[tracker.external]` configures `adapter = "command"` and `fetch_command` returning valid ticket JSON for `PROJ-123`, and an operator runs `lotan import external PROJ-123`
- **THEN** `lotan` creates a bead with `external_ref = "PROJ-123"` and spawns worktrees/branches using `{external_ref}` when configured

### Requirement: Non-fatal async notification hooks
`lotan` SHALL dispatch bounded-timeout (5s), strictly non-fatal notifications configured under local-only `[notifications]` (`desktop` via argv-safe `osascript`/`notify-send`, HTTPS/loopback `webhook` in `slack`/`teams`/`json` formats via `internal/netutil`, or custom `command` stdin JSON) for subscribed events (`ask`, `pr_ready`, `parked`, `budget_warn`, `budget_exceeded`).

#### Scenario: Unreachable notification webhook never fails `lotan ask`
- **WHEN** `[notifications]` configures a webhook URL that times out or returns HTTP `500` and a worker calls `lotan ask --no-wait --question "Proceed?"`
- **THEN** `lotan ask` still records `input.requested`, emits at most one sanitized warning without printing the webhook URL, and exits `0`

### Requirement: status surfaces resolved lifecycle architecture policy

`lotan status` (text and `--json`) SHALL include the resolved `architecture` policy under `lifecycle` (carrying `path`, optional `guidance`, and `miro` settings with per-field source attribution) whenever lifecycle configuration is present. `lotan verify` SHALL report any invalid `[architecture]` or `[architecture.miro]` declaration as a `lifecycle` finding.

#### Scenario: Status JSON and text expose lifecycle architecture policy

- **WHEN** `.agents/lifecycle.toml` configures `[architecture]` with `path = "ARCHITECTURE.md"` and `[architecture.miro]` in `shared-board` mode with `section = "lotan"`
- **THEN** `lotan --json status` includes `lifecycle.architecture.path.value == "ARCHITECTURE.md"`, `lifecycle.architecture.miro.enabled.value == true`, and `lifecycle.architecture.miro.section.value == "lotan"`, and `lotan status` text renders the `architecture` line under `lifecycle:`

### Requirement: Worker CLI confinement resilience
Worker-invoked CLI subcommands (`report`, `pr`, `done`, `blocked`, `exhausted`, `ask`, `molecule`) SHALL succeed when `~/.lotan/config.toml`, `~/.lotan/overlay/config.toml`, `~/.lotan/overlay/repos/<key>/config.toml`, and `~/.lotan/repos/<key>/config.toml` are absent or unreadable and `$LOTAN_SCHEDULER_REPO` + `$LOTAN_SCHEDULER_STATE_DIR` are supplied. `lotan molecule` SHALL read ignored beads from the `_scheduler` journal directly without enumerating sibling run directories under `<StateDir>/runs/`.

#### Scenario: Worker CLI subcommands succeed inside a confined sandbox
- **WHEN** `lotan report`, `lotan pr`, `lotan done`, `lotan ask`, or `lotan molecule` runs with `$LOTAN_SCHEDULER_REPO`, `$LOTAN_SCHEDULER_STATE_DIR`, and `$LOTAN_RUN` set while `~/.lotan/config.toml` and sibling run directories under `<StateDir>/runs/` are unreadable
- **THEN** each command records its journal event cleanly and exits `0`

### Requirement: Canonical `lotan` binary and `vX.Y.Z` self-updater
The CLI executable SHALL be named `lotan` (with companion hub server `lotan-server`) and release tags SHALL use `vX.Y.Z`. The self-updater SHALL consider only `v*` tags and `lotan-*` / `lotan-server-*` assets; no `shachar` binary and no `shachar/*` tag or asset fallback SHALL exist.

#### Scenario: Updater ignores legacy `shachar/*` tags
- **WHEN** `lotan update` checks published releases containing both `shachar/0.9.9` and `v0.9.0`
- **THEN** the updater considers only `v*` tags and selects `v0.9.0`

### Requirement: Versioned JSON document schemas and CLI environment variables
Every CLI JSON document schema SHALL use the `lotan.*/v1` prefix (`lotan.drain.status/v1`, `lotan.notify/v1`, `lotan.import/v1`, `lotan.standards.*/v1`, `lotan.{skill,persona,context}.*/v1`, `lotan.bench.*/v1`). CLI inbound environment variables SHALL use `LOTAN_*` only, and legacy `SHACHAR_*` and `TEVEL_*` names SHALL NOT be read.

#### Scenario: `lotan drain status --json` emits `lotan.drain.status/v1`
- **WHEN** an operator runs `lotan drain status --json`
- **THEN** the JSON output carries `"schema": "lotan.drain.status/v1"`

### Requirement: `drain add --if-absent` enrolls safely and idempotently

`lotan drain add` SHALL accept `--if-absent` without changing non-`--if-absent` behavior. On an epic, `--if-absent` SHALL exit 0 as a no-op if already drained (preserving ceilings, notes, and allowances) or beneath an active parent drain, and SHALL exit 0 with a stderr warning without writing on contained-drain overlap or zero unfinished non-epic descendants. `--json` with `--if-absent` SHALL include `skipped: true` and `skip_reason` on skips and omit both otherwise.

#### Scenario: `--if-absent` preserves an active epic drain and its ceiling
- **WHEN** epic E is already an active drain with ceiling P2 and allowances, and `lotan drain add --if-absent E --note "research:demo"` runs
- **THEN** the command exits 0, journals no `focus.set` event, and E keeps ceiling P2, its original note, and its allowances

#### Scenario: `--if-absent` skips an epic beneath an active parent drain
- **WHEN** epic P is an active drain and `lotan drain add --if-absent C` runs for descendant epic C
- **THEN** the command exits 0, journals nothing, and reports C is already covered by P

#### Scenario: `--if-absent` warns and skips on contained drain or zero unfinished children
- **WHEN** `lotan drain add --if-absent E` runs for an epic E that contains an active sub-epic drain or has zero unfinished non-epic descendants
- **THEN** the command exits 0, journals nothing, and prints a warning to stderr naming the reason

#### Scenario: `--if-absent` skips an already-covered one-bead drain
- **WHEN** bead B is already a one-bead drain or sits beneath an active epic drain and `lotan drain add --if-absent B` runs
- **THEN** the command exits 0, journals nothing, and preserves other refusals such as closed status or `--max-priority`

#### Scenario: `--if-absent --json` reports skip metadata without altering plain `--json`
- **WHEN** `lotan --json drain add --if-absent E` skips an already-drained epic E
- **THEN** stdout is JSON with `"skipped": true` and `"skip_reason": "already-drained"`
- **AND** `lotan --json drain add F` without `--if-absent` omits `skipped` and `skip_reason`

### Requirement: Read-only `lotan supervisor renovate [--json]` command
`lotan supervisor` SHALL accept the `renovate` subcommand (`lotan supervisor renovate [--json]` and `lotan --json supervisor renovate`). It SHALL be strictly read-only (creating no files or directories), resolve layered repo config when inside a git repo or given `--repo`/`--config` (else fall back to `config.LoadSupervisorRenovate(home)` with `scope: "user"`), and emit schema `"lotan.supervisor.renovate/v1"` in JSON mode or a concise summary in text mode.

#### Scenario: Repo-scoped JSON resolution reflects per-repo overrides
- **WHEN** `lotan --repo <root> supervisor renovate --json` runs with `~/.lotan/config.toml` enabling `[supervisor.renovate]` and `~/.lotan/repos/<key>/config.toml` overriding `auto_merge_majors = true`
- **THEN** stdout is valid JSON with `schema: "lotan.supervisor.renovate/v1"`, `scope: "repo"`, `repo_root: <root>`, `enabled: true`, `active: true`, `auto_merge_majors: true`, `state_file` under `~/.lotan/supervisor/renovate-state.json`, and exit code `0`

#### Scenario: Outside-git invocation falls back to user-global scope
- **WHEN** `lotan supervisor renovate --json` runs outside any git repository without `--repo` or `--config`
- **THEN** stdout reports `scope: "user"`, `repo_root: ""`, and the user-global `[supervisor.renovate]` settings (or defaults with `enabled: false`, `active: false`), exiting `0`

#### Scenario: Invalid or committed-layer Renovate config exits non-zero
- **WHEN** `lotan --repo <root> supervisor renovate --json` runs against a repo whose committed `.agents/lotan.toml` defines `[supervisor.renovate]` or whose local config has an invalid `merge_method`
- **THEN** the command prints the config error to stderr and exits with code `2`

### Requirement: Unified read-only `lotan supervisor plugins [--json]` command
`lotan supervisor` SHALL accept `plugins [--json]` (and `lotan --json supervisor plugins`). It SHALL be read-only, resolve layered repo config inside a git repo or with `--repo`/`--config` (else `config.LoadSupervisor(home)` with `scope: "user"`), and emit `"lotan.supervisor.plugins/v1"` JSON or scrubbed text listing all nine built-in plugins alphabetically followed by custom plugins alphabetically.

#### Scenario: Unified JSON output surfaces built-in and custom plugins with effective state
- **WHEN** `lotan --repo <root> supervisor plugins --json` runs with `[supervisor.closeout] enabled = true` and an enabled custom plugin `[supervisor.plugins.backups]` with `skill = "~/skills/backups.md"`
- **THEN** stdout is valid JSON with `schema: "lotan.supervisor.plugins/v1"`, `scope: "repo"`, `repo_root: <root>`, all nine built-in plugins sorted by `name` (with `closeout` having `enabled: true, active: true, kind: "builtin", cli_verb: "closeout"` and the other eight having `enabled: false, active: false`), followed by `backups` (`kind: "custom", enabled: true, active: true`, expanded `skill` path, and `config`), and exit code `0`

#### Scenario: Outside-git invocation falls back to user-global scope
- **WHEN** `lotan supervisor plugins --json` runs outside any git repository without `--repo` or `--config`
- **THEN** stdout reports `scope: "user"`, `repo_root: ""`, and the user-global built-in and custom plugins from `~/.lotan/config.toml` (or built-in defaults when absent), exiting `0`

#### Scenario: Invalid or committed-layer supervisor config exits 2
- **WHEN** `lotan --repo <root> supervisor plugins --json` runs against a repo whose committed `.agents/lotan.toml` defines any `[supervisor.*]` key or whose local config fails validation
- **THEN** the command prints the config error to stderr and exits with code `2`

### Requirement: Dedicated read-only `lotan supervisor <verb> [--json]` subcommands for every built-in plugin
`lotan supervisor` SHALL provide read-only subcommands for all nine built-in plugins (`alerts`, `renovate`, `closeout`, `deploy`, `self-release`, `vault`, `host-hygiene`, `unblock`, `defects`), each emitting `"lotan.supervisor.<verb>/v1"` JSON or compact text, resolving repo vs user scope without creating files, and exiting `2` on invalid or committed-layer config.

#### Scenario: Each new built-in plugin subcommand emits its versioned JSON schema
- **WHEN** `lotan --repo <root> supervisor <verb> --json` runs for each of `closeout`, `deploy`, `self-release`, `vault`, and `host-hygiene`
- **THEN** stdout is valid JSON carrying `schema: "lotan.supervisor.<verb>/v1"`, `scope: "repo"`, `repo_root: <root>`, `enabled`, `active`, `skill`, and the plugin's effective settings (with expanded paths for `source_repo` and `tmp_dir`), exiting `0`

#### Scenario: Existing `alerts` and `renovate` subcommands remain backwards-compatible
- **WHEN** `lotan supervisor alerts --json` or `lotan supervisor renovate --json` runs
- **THEN** stdout preserves the `lotan.supervisor.alerts/v1` and `lotan.supervisor.renovate/v1` schemas and field sets unchanged

### Requirement: Repository registry (`~/.lotan/repos.json`) and target resolution
Lotan SHALL maintain a private repository index at `~/.lotan/repos.json` (`0600`, atomic `flock`-guarded writes), auto-populated on runtime Git repository access and manageable via `lotan repo list|register|unregister|alias|autostart`. Target resolution SHALL follow `path -> exact repo_key -> alias -> owner/repo -> unique basename` and fail closed (exit `2`) listing every conflicting path on ambiguity.

#### Scenario: Global `--repo` resolves a registered alias, `owner/repo`, or unique basename
- **WHEN** `/work/acme/lotan` is registered with `owner_repo: "acme/lotan"`, `basename: "lotan"`, and alias `"lot"`, and the operator runs `lotan --repo lot status`, `lotan --repo acme/lotan status`, or `lotan --repo lotan status` from outside the repository
- **THEN** each invocation resolves `/work/acme/lotan` and runs `status` against that repository

#### Scenario: Ambiguous basename fails closed
- **WHEN** both `/work/a/app` and `/work/b/app` are registered in `~/.lotan/repos.json` and the operator runs `lotan --repo app status`
- **THEN** the command exits `2` without modifying state and prints both `/work/a/app` and `/work/b/app`

### Requirement: Detached drain daemon control (`lotan drain start|stop|restart|logs`)
`lotan drain` SHALL provide `start`, `stop`, `restart`, and `logs` accepting an optional positional `<target>` (or `--all`; simultaneous `--repo` and positional `<target>`, or `--all` with a target, SHALL exit `2`). By default `start` SHALL launch a detached `setsid` `lotan --repo <root> serve` daemon logging to `<stateDir>/drain.log` (`0600`), verifying `loop.lock` acquisition idempotently, and `stop` SHALL terminate it via `SIGTERM` until `loop.lock` releases.

#### Scenario: Positional target starts and stops a detached drain daemon
- **WHEN** the operator runs `lotan drain start lot` from outside the repository without an installed OS service
- **THEN** a detached `setsid` `lotan --repo /work/acme/lotan serve` process acquires `<stateDir>/loop.lock`, logs to `~/.lotan/repos/<key>/state/drain.log`, and `lotan drain start lot` exits `0`
- **AND** a subsequent `lotan drain start lot` exits `0` reporting `already_running` without spawning a second process
- **AND** `lotan drain stop lot` stops the process, waits for `loop.lock` release, and exits `0`

#### Scenario: `drain start --all` selects boot-eligible repositories
- **WHEN** repo A has an active drain entry, repo B has no active drains and `autostart: true`, and repo C has no active drains and `autostart: false`
- **THEN** `lotan drain start --all` starts drain daemons for A and B and does not start C

### Requirement: Native OS service management (`lotan service install|uninstall|status`)
`lotan service` SHALL provide `install`, `uninstall`, and `status`, managing Linux `systemd --user` template `lotan-drain@.service` (`KillMode=process`, `Restart=on-failure`) and macOS LaunchAgents (`AbandonProcessGroup=true`, `KeepAlive.SuccessfulExit=false`). When a repo's unit is installed and reachable, `drain start|stop|restart` SHALL delegate to the OS service manager; otherwise they SHALL fall back to direct `setsid` daemons.

#### Scenario: Installing a Linux systemd user service enables the repo instance
- **WHEN** `lotan service install lot` runs on Linux with `systemd --user` available
- **THEN** `~/.config/systemd/user/lotan-drain@.service` (carrying `KillMode=process`) and `~/.lotan/repos/<key>/service.env` (`0600`) are written, `systemctl --user daemon-reload` and `systemctl --user enable --now lotan-drain@<key>.service` run, and the command exits `0`

### Requirement: Managed interactive supervisor lifecycle (`lotan supervisor start|stop|status|attach`)
`lotan supervisor` SHALL provide `start`, `stop`, `status`, and `attach`. `start` SHALL launch `[supervisor] command` in an interactive multiplexer pane (refusing `headless` or unset command with exit `2`), enforcing a single live supervisor per host by default after pruning dead registry panes. `stop` SHALL close the target pane(s) and clear their registry entries; `status` SHALL report live supervisors (`lotan.supervisor.status/v1`); `attach` SHALL focus the live pane.

#### Scenario: Singleton supervisor start is idempotent and prunes dead panes
- **WHEN** `[supervisor] command = ["pi", "/skill:lotan-supervisor"]` is configured and `lotan supervisor start` runs
- **THEN** it launches one interactive multiplexer pane, records it in `~/.lotan/supervisor/registry.json`, and a second `lotan supervisor start` exits `0` reporting `already_running` without launching a second pane
- **AND** if that pane is closed externally, a subsequent `lotan supervisor start` prunes the dead registry entry and launches a replacement pane

### Requirement: Combined startup and shutdown (`lotan up` / `lotan down`)
`lotan up [<targets...> | --all] [--no-supervisor] [--json]` SHALL ensure the singleton interactive supervisor pane is running (unless `--no-supervisor`) and start drain daemons for the specified targets, cwd repository, or `--all` boot-eligible repositories (`lotan.up/v1`). `lotan down [<targets...> | --all] [--supervisor] [--force] [--json]` SHALL stop targeted drain daemons and stop the supervisor pane(s) when `--supervisor` or `--all` is passed (`lotan.down/v1`).

#### Scenario: `lotan up` and `lotan down` orchestrate supervisor and drains together
- **WHEN** the operator runs `lotan up --all`
- **THEN** the supervisor pane is ensured live and every boot-eligible repository's drain daemon is started
- **AND** running `lotan down` stops the targeted drain daemon(s) while leaving the supervisor running
- **AND** running `lotan down --all` stops all running drain daemons and the supervisor pane

### Requirement: `lotan supervisor alerts` inspects resolved alert-watch configuration
`lotan supervisor alerts [--json]` (accepting global or subcommand `--json`) SHALL inspect effective `[supervisor.alerts]` config read-only without creating files or directories. In a repository (`--repo`, `$LOTAN_REPO`, `--config`, `$LOTAN_CONFIG`, or inside Git) it SHALL load full repo-layered config (`scope: "repo"`, inheriting `repo_root` when `target_repo` is unset); outside Git it SHALL load `~/.lotan/config.toml` (`scope: "user"`). Invalid or committed-layer-refused config SHALL exit `2`.

#### Scenario: Active repo-scoped alert source inherits `--repo` as target repository
- **WHEN** `~/.lotan/config.toml` configures `[supervisor.alerts]` `enabled = true` with one enabled `discord`/`mcp` source omitting `target_repo`, and `lotan --repo /path/to/repo supervisor alerts --json` runs
- **THEN** it exits `0` and emits `lotan.supervisor.alerts/v1` with `scope: "repo"`, `enabled: true`, `active: true`, `state_file` ending in `/.lotan/supervisor/alerts-state.json`, and that source's `target_repo` equal to the resolved `/path/to/repo`

#### Scenario: Disabled or source-less configuration reports `active: false`
- **WHEN** no `[supervisor.alerts]` table is configured (or all configured sources have `enabled = false`) and `lotan supervisor alerts --json` runs outside any Git repository
- **THEN** it exits `0` with `scope: "user"`, `active: false`, and `sources` rendered as a JSON array (never `null`)

#### Scenario: Committed-layer alert config fails with exit 2
- **WHEN** `.agents/lotan.toml` defines `[supervisor.alerts] enabled = true` and `lotan supervisor alerts --json` runs in that repository
- **THEN** it exits `2` with an error naming `supervisor.alerts.enabled` and the local layer

### Requirement: `lotan supervisor alerts --json` emits `lotan.supervisor.alerts/v1`
With `--json`, `lotan supervisor alerts` SHALL emit a deterministic `lotan.supervisor.alerts/v1` object containing `schema`, `scope`, `repo_root`, `enabled`, `active`, `state_file`, `poll_interval_seconds`, `lookback_hours`, `drain_mode`, `max_drain_priority`, and `sources` (sorted by `name`, `[]` when empty, with effective `target_repo`, `channel_repos`, `drain_mode`, and `max_drain_priority`).

#### Scenario: Sources are sorted deterministically with effective drain overrides
- **WHEN** two sources `zeta` and `alpha` are configured and `alpha` sets `drain_mode = "ask"` while top-level `drain_mode = "auto"`
- **THEN** `sources` lists `alpha` before `zeta`, with `alpha.drain_mode == "ask"` and `zeta.drain_mode == "auto"`

### Requirement: `lotan supervisor heartbeat` maintains the local same-host supervisor registry
`lotan supervisor heartbeat` SHALL record the supervisor's identity, host, terminal ID, multiplexer backend, session, and timestamp in `~/.lotan/supervisor/registry.json` (`0600` inside `0700` `~/.lotan/supervisor/`) on every heartbeat, and `--offline` SHALL remove that entry, whether `[server] enabled` is `true` or `false`. On `herdr-core`, heartbeat SHALL best-effort stamp `lotan.supervisor=<id>` on the terminal (`--offline` clears it). Hub HTTP heartbeats SHALL continue only when `[server] enabled` is `true`.

#### Scenario: Hub-less heartbeat still registers the local supervisor pane
- **WHEN** `[server] enabled = false` and `HC_TERMINAL_ID=term-7 lotan supervisor heartbeat --id sup-1` runs
- **THEN** it exits `0` without making any HTTP request, `~/.lotan/supervisor/registry.json` (`0600`) records `sup-1` with `terminal_id: "term-7"` and `mux_backend: "herdr-core"`, and `lotan.supervisor=sup-1` is stamped on `term-7`
- **AND** a subsequent `lotan supervisor heartbeat --id sup-1 --offline` removes `sup-1` from `~/.lotan/supervisor/registry.json` and clears `lotan.supervisor` on `term-7`

### Requirement: Tick report carries the supervisor skill fingerprint
`TickReportDocument` (emitted by `lotan tick --json` and nested under `report` in `reports.jsonl`) SHALL carry `prompts_supervisor_skill` directly after `prompts_supervisor`, holding the current SHA-256 supervisor skill fingerprint (empty string when no supervisor skill files exist).

#### Scenario: Tick JSON includes `prompts_supervisor_skill`
- **WHEN** `lotan tick --json` runs in a repository whose core root contains `.lotan/skills/lotan-supervisor.md`
- **THEN** the JSON document carries `prompts_supervisor_skill` directly after `prompts_supervisor` with a 64-character lowercase hex digest

### Requirement: `lotan supervisor run` runs the managed supervisor runtime
`lotan supervisor run [--id ID]` SHALL start the Lotan-managed supervisor runner using local `[supervisor.runtime]` configuration, maintain `~/.lotan/supervisor/runtime-state.json` and the local supervisor registry, execute deterministic maintenance loops without invoking the LLM on quiet cycles, drive the configured harness subprocess (`agy acp` by default, or `pi --mode rpc` when `harness = "pi"`), connect outbound to `lotan-server` when `[server] enabled` is `true`, and deregister cleanly on `SIGINT`/`SIGTERM`. Invalid config SHALL exit `2`.

#### Scenario: Opt-in `harness = "pi"` continues driving `pi --mode rpc`
- **WHEN** `~/.lotan/config.toml` sets `[supervisor.runtime] harness = "pi"` and `lotan supervisor run --id sup-pi` runs
- **THEN** the runner launches `pi --mode rpc --model anthropic/claude-opus-5-5` with the Pi RPC driver

#### Scenario: Clean shutdown deregisters supervisor and removes attach socket
- **WHEN** `lotan supervisor run --id sup-1` receives `SIGTERM`
- **THEN** it stops the harness subprocess, removes `sup-1` from the local supervisor registry, closes its local attach socket, and exits `0`

#### Scenario: Unreachable or older hub does not prevent local operation
- **WHEN** `[server] enabled = true` and the hub is unreachable or returns gRPC `Unimplemented` for `SupervisorConnect`
- **THEN** `lotan supervisor run` remains running, continues deterministic loops, and accepts local `lotan supervisor attach` connections

### Requirement: `lotan supervisor attach` attaches a local TUI to a running supervisor
`lotan supervisor attach [--id ID]` SHALL connect to the running supervisor's private Unix domain socket, display the current context meter, active skills/plugins, in-flight subagents, pending approvals, and live chat/wake stream, and allow the operator to send chat messages, approve or reject pending prompts, and trigger manual context trim or session recycle. Missing or inaccessible sockets SHALL exit non-zero with a clear diagnostic.

#### Scenario: Operator sends a message and approves a pending prompt via attach
- **WHEN** a running supervisor has a pending deploy approval and an operator connects with `lotan supervisor attach` and submits an approval decision
- **THEN** the decision is delivered over the Unix socket, persisted in `runtime-state.json`, and wakes the supervisor runtime

### Requirement: Fallback management subcommand
The `lotan` CLI SHALL provide a `fallback` subcommand with verbs `status` (default when omitted), `on`, `off`, and `clear` (alias of `off`), supporting `--note TEXT` (on `on`) and global `--json`. `lotan fallback on` SHALL persist a manual latch in `~/.lotan/agy-fallback.json`; `lotan fallback off` and `lotan fallback clear` SHALL clear any active auto or manual latch; `lotan fallback status` SHALL report effective state, config mode, `agy` availability, latch source/reason/timestamps, and recent 429 count without mutating state.

#### Scenario: Manual toggle persists across invocations
- **WHEN** an operator runs `lotan fallback on --note "monthly limit"` followed by `lotan --json fallback status`
- **THEN** `status` exits `0` and reports `active: true`, `source: "manual"`, and `note: "monthly limit"`

#### Scenario: Clear removes an auto or manual latch
- **WHEN** `~/.lotan/agy-fallback.json` holds an active auto-latch and an operator runs `lotan fallback clear`
- **THEN** the command exits `0` and subsequent `lotan --json fallback status` reports `active: false`

### Requirement: Status reports active agy fallback
`lotan status` and `lotan --json status` SHALL include an `agy fallback:` line (text) and an `agy_fallback` object (JSON) in subscription billing mode whenever `google-ai-ultra` fallback is active or forced, and SHALL omit both when fallback is inactive or in API billing mode.

#### Scenario: Status shows active fallback
- **WHEN** `google-ai-ultra` fallback is active in subscription mode and an operator runs `lotan --json status`
- **THEN** the JSON output contains `agy_fallback` with `active: true`, `source`, and `reason`, and text output includes an `agy fallback:` line

#### Scenario: Status omits fallback when inactive
- **WHEN** `google-ai-ultra` fallback is inactive and `agy_fallback` is `"auto"`
- **THEN** `lotan status` text and JSON outputs omit `agy_fallback`

### Requirement: Non-secret OIDC projections in `lotan supervisor alerts --json` and `lotan config --json`
When an alert source configures `[supervisor.alerts.sources.<name>.oidc]`, `lotan supervisor alerts --json` (as well as `lotan supervisor plugins --json`) and `lotan config --json` SHALL project an `oidc` object on that source containing `issuer` (when set), `token_url` (when set), `client_id_env`, `client_secret_env`, `token_auth_method`, `scopes` (as a JSON array, never `null`), and `audience` (when set). Both `client_id_env` and `client_secret_env` SHALL be projected strictly as environment variable names — read-only CLI commands SHALL never resolve their values or emit access tokens. Sources without `[...oidc]` SHALL omit the `oidc` key.

#### Scenario: `lotan supervisor alerts --json` and `lotan config --json` project env var names only
- **WHEN** an operator configures `[supervisor.alerts.sources.zaphon.oidc]` with `client_id_env = "ZAPHON_OIDC_CLIENT_ID"` and `client_secret_env = "ZAPHON_OIDC_CLIENT_SECRET"` while those env vars are set in the process environment
- **THEN** both `lotan supervisor alerts --json` and `lotan config --json` exit `0`, emit `oidc.client_id_env` and `oidc.client_secret_env` as the variable names, and never include the environment variable values or any access token in stdout or stderr

#### Scenario: Sources without OIDC omit the `oidc` field
- **WHEN** an alert source uses `credential_env` or `transport = "mcp"` without `[...oidc]`
- **THEN** `lotan supervisor alerts --json` and `lotan config --json` omit the `oidc` field on that source

### Requirement: `lotan supervisor unblock` read-only inspection and `lotan supervisor self-release run` explicit trigger
The CLI SHALL provide a read-only `lotan supervisor unblock [--json]` subcommand (`schema: "lotan.supervisor.unblock/v1"`) following the unified supervisor plugin scope rules, and SHALL provide an explicit `lotan supervisor self-release run [--json]` subcommand that executes the deterministic Go self-release runner (`RELEASE_HOLD` check, tag+push, `release.yml` wait, checksum-verified install, `lotan init --yes`, `lotan verify`, conductor re-exec check, and clearing waiting runs).

#### Scenario: `lotan supervisor unblock --json` reports effective local config read-only
- **WHEN** an operator runs `lotan supervisor unblock --json`
- **THEN** the command writes no files, exits `0`, and prints valid JSON with `schema: "lotan.supervisor.unblock/v1"` and `enabled: false` by default

#### Scenario: `lotan supervisor self-release run` fails closed on `RELEASE_HOLD`
- **WHEN** an operator invokes `lotan supervisor self-release run` while `RELEASE_HOLD` exists at the target commit on `origin/main`
- **THEN** the command creates no git tag, makes no install changes, and exits non-zero reporting `release-hold-active`

### Requirement: `lotan-server token` administration subcommands and serve flags
`lotan-server` SHALL provide `lotan-server token mint --name <name> --repos <csv> [--role worker]`, `lotan-server token list`, and `lotan-server token revoke <name-or-id>` operating against the configured hub store (`--db-driver`, `--db-dsn`), printing a newly minted raw token once to stdout and never printing raw secrets on `list`. `lotan-server serve` SHALL accept `--db-driver`, `--db-dsn`, `--lease-ttl`, `--lease-ack-timeout`, `--dispatch-interval`, `--strict-worker-auth`, `--auth-config`, `--repos-config`, and `--workspace-dir` (with matching `LOTAN_SERVER_*` environment defaults).

#### Scenario: `lotan-server token mint` stores only a hash and prints the secret once
- **WHEN** an operator runs `lotan-server token mint --name ci-mac --repos org/app` followed by `lotan-server token list`
- **THEN** `mint` outputs the raw bearer token once and exits `0`, and `list` displays `ci-mac` and its repo scope without outputting the raw token

### Requirement: Worker-mode `lotan loop --hub-mode` and `lotan drain` hub proxy

`lotan loop` SHALL accept `--hub-mode standalone|worker`, failing fast if `worker` mode lacks `[server] enabled = true` or a `server`-shape tracker. Under `[server] mode = "worker"`, `lotan drain` SHALL proxy to the hub drain API: `drain status` text output SHALL keep its 1-line summary and append scrubbed indented detail lines (`closeout:`, `blocked:`, `needs-human:`, `no-auto:`, `post-merge:`, `wedged:`) when present; `--json` SHALL emit `HubDrainList` protojson.

#### Scenario: Worker-mode `lotan loop` refuses local-only tracker or disabled server

- **WHEN** an operator runs `lotan loop --hub-mode worker` in a repository with `[server] enabled = false` or `[tracker] shape = "local"`
- **THEN** `lotan loop` exits non-zero before starting any tick with a clear diagnostic message

#### Scenario: Worker-mode `lotan drain status` prints closeout, post-merge, and wedged detail lines under the summary line

- **WHEN** an operator runs `lotan drain status` in a worker-mode repository whose Hub epic drain carries `closeout.stage == "post-merge"` and `postMerge` beads, or is `wedged: true` with `wedgedReason` and `blocked`/`needsHuman`/`noAuto` beads
- **THEN** text output prints the 1-line progress summary (`<id> [<kind>] <closed>/<total> closed, <workable> workable, <blocked> blocked, <needs-human> need a person`) followed by two-space indented `closeout:` (via `drainstatus.Closeout.Line()`, even when `progress` is nil), `blocked:`, `needs-human:`, `no-auto:`, `post-merge:`, and `wedged:` lines as present, and `--json` emits `HubDrainList` protojson with `progress.postMerge`, `progress.wedged`, `progress.wedgedReason`, and `closeout`

### Requirement: Complete production backings in `lotan supervisor run`
`lotan supervisor run` SHALL wire production adapters for all nine built-in supervisor plugins (`closeout`, `unblock`, `deploy`, `self_release`, `alerts` with OIDC and beads, `renovate` with fix beads and multi-repo `ClientID`, `vault`, `host_hygiene`, and `defects` with its standalone defect store, defect beads and inbound revert poll), `StatusCollector`, durable approvals, `LivePluginRegistry` in repo and user scopes, and `CustomPluginFlow` for custom `command` hooks.

#### Scenario: Every enabled built-in plugin runs with wired production adapters
- **WHEN** all nine built-in supervisor plugins and `status_interval_sec` are enabled in `lotan supervisor run`
- **THEN** `ValidateRunnerWiring` passes in both repository and user scopes with non-nil production backings for every plugin, `StatusCollector`, and `LivePluginRegistry`

### Requirement: Fail-fast startup invariant for static defects with non-fatal transient outages
Before starting the harness, attach socket, or local registration, `lotan supervisor run` SHALL exit `2` on invalid config, any enabled built-in plugin missing production adapter wiring (including enabled Vault without a resolved address), or any enabled custom plugin whose `skill` file is missing, unreadable, or relative outside repo scope. Transient Vault, Hub, GitHub, or tracker outages SHALL warn and wake without crashing.

#### Scenario: Enabled custom plugin with missing skill file fails fast with exit `2`
- **WHEN** an operator enables `[supervisor.plugins.backups]` pointing to a nonexistent `skill` file and runs `lotan supervisor run`
- **THEN** `lotan supervisor run` exits `2` naming `supervisor.plugins.backups.skill` without starting the harness or creating the attach socket

#### Scenario: Enabled Vault plugin with no address fails fast with exit `2`
- **WHEN** `[supervisor.vault] enabled = true` with no `address`, no `VAULT_ADDR`, and no deprecated `vault_address`
- **THEN** `lotan supervisor run` exits `2` naming `supervisor.vault.address` without starting the harness

#### Scenario: Unreachable Hub or Vault is non-fatal at startup
- **WHEN** `[server] enabled = true` points to an unreachable Hub and `[supervisor.vault] enabled = true` points to an unreachable loopback Vault URL
- **THEN** `lotan supervisor run` starts normally, serves the attach socket, logs/wakes on transient failures, and continues running

### Requirement: Pure-Go Vault HTTP token renewal in `lotan supervisor run`
When `[supervisor.vault] enabled = true`, `lotan supervisor run` SHALL renew local Vault tokens via `lookup-self` and `renew-self` over `internal/netutil` (proxy/CA/`VAULT_NAMESPACE`-aware, redirects disabled, TLS verified, no `vault` binary). Address precedence SHALL be `[supervisor.vault] address` -> `VAULT_ADDR` -> deprecated `vault_address`; token precedence (symlink-free, read fresh per pass) SHALL be `token_file` -> `VAULT_TOKEN` -> `~/.vault-token`, never exposing token bytes.

#### Scenario: Renewable Vault token renews quietly without waking the LLM
- **WHEN** `[supervisor.vault] enabled = true` and Vault answers `200` (`renewable: true`) to `lookup-self` and `200` to `renew-self`
- **THEN** the pass completes with zero LLM wakes and never writes the token to logs, errors, state, or the harness environment

#### Scenario: Non-renewable, missing, or expired token respects `escalate_interactive_auth`
- **WHEN** the Vault token is missing, non-renewable, or Vault answers `403` to `lookup-self`
- **THEN** the renewer returns `ErrVaultReauth`, emitting a single `"vault:reauth"` wake if `escalate_interactive_auth = true`, or logging quietly with zero wakes if `escalate_interactive_auth = false`

### Requirement: Durable approval decisions across `supervisor run`, `attach`, and `self-release run`
Approval decisions submitted via `lotan supervisor attach` or the Hub API SHALL be persisted atomically in `runtime-state.json` under `resolved_approvals` (capped at 256 newest entries) while clearing `pending_approvals`. `DeployFlow` and `SelfReleaseFlow` SHALL read and publish cards through this store, and `lotan supervisor attach` SHALL accept `/self-release`.

#### Scenario: Approved deploy or self-release card survives restart and resumes flow
- **WHEN** `DeployFlow` or `SelfReleaseFlow` (`require_approval = true`) publishes a pending approval card and an operator approves it via `lotan supervisor attach` or the Hub UI
- **THEN** `runtime-state.json` records the `"approved"` decision in `resolved_approvals`, removes the card from `pending_approvals`, and the flow observes the approval even after a supervisor restart

### Requirement: Auto-scoped multi-repo `lotan supervisor run` and `self-release` conductor rollout
In standalone mode (`[server] enabled = false`), `lotan supervisor run` SHALL scope to the current repository when invoked inside one (or with `--repo`/`--config`), and outside a repository SHALL scope to all `~/.lotan/repos.json` repositories (with per-repo layered plugin configs). In thin server-backed mode (`[server] enabled = true`), `lotan supervisor run` SHALL scope solely to connected live Hub clients without reading local repositories on disk. `localReleaseHost.Conductors()` SHALL discover live local conductors via `election.Probe` and collect their exhausted runs.

#### Scenario: Out-of-repo `lotan supervisor run` operates across registered local repos in standalone mode and Hub clients in thin mode
- **WHEN** `lotan supervisor run` is invoked outside any git repository with two repositories registered in `~/.lotan/repos.json` and a remote client registered on the Hub
- **THEN** in standalone mode (`[server] enabled = false`), `StatusCollector` and the enabled deterministic flows inspect both local repositories using their per-repository layered configs, and `LivePluginRegistry` tracks user-scope skills and plugins
- **AND** in thin server-backed mode (`[server] enabled = true`), `StatusCollector` inspects live Hub clients alone without reading local repositories from disk

### Requirement: `lotan supervisor vault --json` projects non-secret Vault settings
`lotan supervisor vault [--json]` and `lotan supervisor plugins [--json]` SHALL include the non-secret `address` and expanded `token_file` fields of `[supervisor.vault]` without reading or echoing any token value.

#### Scenario: `lotan supervisor vault --json` shows `address` and `token_file` without reading tokens
- **WHEN** `[supervisor.vault]` sets `address = "https://vault.internal:8200"` and `token_file = "~/.config/vault/token"`
- **THEN** `lotan supervisor vault --json` prints `address` and the home-expanded `token_file` and never opens the token file

### Requirement: `lotan skill test --require-evals` enforces per-skill eval presence and mode coverage

`lotan skill test` SHALL accept `--require-evals` (default `false`). When false, existing behavior, JSON (`lotan.skill.test/v1`), and exit codes stay unchanged. When true, each skill SHALL have a valid `evals/evals.json` matching its name, non-empty assertions on `loaded` cases, `trigger` + `anti-trigger` + `loaded` for advertised skills, and `loaded` with zero `trigger` cases for hidden skills. Violations SHALL exit `1`.

#### Scenario: Missing evals fails only when `--require-evals` is set
- **WHEN** a skill package has no `evals/evals.json` and passes structural audit
- **THEN** `lotan skill test <path>` exits `0`
- **AND** `lotan skill test --require-evals <path>` reports `missing required evals/evals.json` and exits `1`

#### Scenario: Advertised skill missing required mode fails completeness
- **WHEN** an advertised skill's `evals/evals.json` declares `trigger` and `loaded` cases but no `anti-trigger` case
- **THEN** `lotan skill test --require-evals <path>` reports the missing `anti-trigger` mode and exits `1`

#### Scenario: Hidden skill declaring a trigger case fails completeness
- **WHEN** a hidden skill (`disable-model-invocation: true`) declares a `trigger` case in `evals/evals.json`
- **THEN** `lotan skill test --require-evals <path>` reports the forbidden `trigger` case and exits `1`

### Requirement: `lotan skill test --require-evals` enforces parent-router delegation in corpus mode

In `owned corpus` mode with `--require-evals`, `lotan skill test` SHALL require every hidden skill with a parent advertised router (matched by `<router>-` prefix or direct `./<hidden>.md` link) to be covered by at least one delegation case in that router's `evals/evals.json`. Standalone hidden skills with no parent router SHALL NOT require a router delegation case. Violations SHALL exit `1`.

#### Scenario: Missing router delegation fails corpus completeness
- **WHEN** a hidden skill with a parent advertised router has no delegation case referencing it in that router's `evals/evals.json`
- **THEN** `lotan skill test --require-evals <repo>` reports the missing delegation coverage and exits `1`

#### Scenario: Standalone hidden skill without parent router passes with loaded coverage
- **WHEN** a hidden skill with no parent router (such as `lotan-frontier-research-update`) declares valid `loaded` cases with behavioral assertions and zero `trigger` cases
- **THEN** `lotan skill test --require-evals <repo>` does not require a router-delegation case for it

### Requirement: `lotan skill eval prepare` supports corpus selection and blast-radius expansion

`lotan skill eval prepare` SHALL support `--all`, repeatable `--filter <glob>`, and `--affected <git-ref>` (with `--root`, default `.`), leaving `--skill` unchanged. Conflicting selectors or `--baseline`/`--cases` in corpus mode SHALL exit `2`. `--affected` SHALL expand to edited skills, parent routers of hidden sub-skills, and all advertised skills on frontmatter/template changes. When `origin/main` resolves to a commit other than the `--affected` ref, `--affected` SHALL keep only the skills that are also affected relative to `origin/main`: content identical to `origin/main` is never re-evaluated, whatever the PR's base branch; when `origin/main` does not resolve the selection SHALL stay unnarrowed. `suite.json` SHALL record `main_ref`, `main_commit` and `excluded_identical_to_main`, plus `commit` (the source root's `HEAD`) and `dirty`. An `--affected` selection whose every `--filter` matches a corpus skill but that resolves to no skill SHALL exit `0` with a suite holding `skills: []` and zero totals; every other empty selection (`--all`, `--filter` alone, or an `--affected` `--filter` matching no corpus skill) SHALL exit `2`. Corpus `prepare` SHALL write `0700` `suite.json` (`lotan.skill.eval.suite/v1`) with frozen `plan_sha256` and sibling catalogs. Corpus `prepare` SHALL stage, per skill, the newest earlier passing result with an identical reuse key, copied under `reused/<name>/` and recorded as the entry's `reuse_candidate` (digests, reuse key, source suite, source commit), from the evidence store plus repeatable `--reuse-from <suite-dir>` or, by default, every `.lotan/eval-runs/*/` suite; the fresh child plan SHALL always be staged too. Corpus `prepare` SHALL also publish every verifiable, known-identity result of those source suites to the evidence store, best effort. `--no-reuse` SHALL stage no candidate, skip the evidence store and force a full run.

#### Scenario: Corpus prepare refuses conflicting or unmatched selectors
- **WHEN** `lotan skill eval prepare --skill .lotan/skills/lotan-drain.md --all`, `lotan skill eval prepare --filter "no-such-skill-*"`, or `lotan skill eval prepare --affected HEAD --filter "no-such-skill-*"` runs
- **THEN** the command exits `2`, writes no plan directory, and explains the refusal on stderr

#### Scenario: `--affected` expands blast radius for hidden sub-skills and description edits
- **WHEN** a hidden skill `lotan-supervisor-vault` changes relative to `origin/main` and `lotan skill eval prepare --affected origin/main --json` runs
- **THEN** the prepared `lotan.skill.eval.suite/v1` plan includes both `lotan-supervisor-vault` and its parent router `lotan-supervisor`
- **AND** when an advertised skill's frontmatter description changes relative to `origin/main`, the prepared suite includes all advertised skills with their sibling catalogs

#### Scenario: `--affected` never re-evaluates content identical to `origin/main`
- **WHEN** a PR branch merges `main` into an epic branch and `lotan skill eval prepare --affected <epic>` runs
- **THEN** the skills that came unchanged from `origin/main` are left out and listed in `excluded_identical_to_main`, and a skill changed only on the PR branch is selected

#### Scenario: An `--affected` selection with no differing skill is a passing no-op
- **WHEN** `lotan skill eval prepare --affected HEAD` runs on a clean checkout
- **THEN** it exits `0` with a suite holding `skills: []`, `lotan skill eval run --plan <suite-dir> --approve-model-run` exits `0` with zero trials and no model call (exit `2` without `--approve-model-run`), and `lotan skill eval score --plan <suite-dir>` reports `passed: true` with `skills: 0` and exits `0`

### Requirement: `lotan skill eval run` supports parallel execution, fail-closed USD caps, and fixture `bin/` shims

`lotan skill eval run` SHALL auto-detect `plan.json` vs. `suite.json`, require `--approve-model-run` first (exit `2`), and accept `--parallel N` (`1..8`, default `1`) and `--max-cost-usd F`. Before creating `records/` or calling any model, `run` SHALL estimate the dollar cost of the trials and rubric judgments it will execute (reused skills count `$0`; `--judge-only` counts `0` trials and prices judgments with the resolved judge model) from the evidence store along the cold-start ladder `skill-history` -> `model-history` -> `token-history` (repriced for the target model) -> `price-floor` (staged prompt, skill and catalog bytes/4 plus a minimal output floor, emitting a multi-turn warning) -> `unknown` (only when the model is unknown or unpriced, emitting a runtime-only cap warning), SHALL refuse with exit `2` without writing `records/` or calling a model when `--max-cost-usd > 0` and the known estimate exceeds `--max-cost-usd`, and SHALL report `estimated_cost_usd` (omitted when zero/unknown) and `estimate_basis` in the summary. Under `--max-cost-usd > 0`, `run` SHALL track USD spend via `internal/pricing` with Pi fallback, fail closed on unpriced calls, cancel unstarted work at cap (`budget_exceeded: true`), and exit `1`. Fixture `bin` dirs SHALL prepend to trial `PATH` only (refusing `bin/pi`). For a suite, `run` SHALL compute the run identity after preflight (`--model` or, when omitted, the harness's effective default model resolved offline at preflight; judge model; harness version; eval runner version; sandbox mode; timeout; Pi flags; credential source by name) and SHALL reuse a staged candidate only when its copy re-verifies and the identity that produced it equals this run's identity field by field with no unknown field (if the default model cannot be resolved unambiguously, `model` stays empty and nothing is reused); every other skill SHALL run all of its cases, and reused skills SHALL run no trial and spend nothing against the cap. `run` SHALL write `skills/<name>/run.json` (`lotan.skill.eval.run-manifest/v1`: identity and the SHA-256 of every record and judgment file) for every run skill and the suite `run.json` (`lotan.skill.eval.suite.run-manifest/v1`: identity and each skill's `run` or `reused` decision), including after a budget stop or invalid trials, and SHALL refuse (exit `2`) a suite that has already run. An empty `--affected` suite SHALL be a no-op: no preflight, price table or model call, exit `0`.

#### Scenario: `eval run` refuses before starting when the estimate exceeds `--max-cost-usd`
- **WHEN** `lotan skill eval run --plan <suite-dir> --approve-model-run --max-cost-usd 1` estimates a cost above `1` USD from evidence-store history or the staged-bytes price floor
- **THEN** it exits `2` naming the estimate and `--max-cost-usd` in stderr, creates no `records/` directory, and invokes no model

#### Scenario: `eval run` stops on `--max-cost-usd` and marks the run incomplete
- **WHEN** `lotan skill eval run --plan <suite-dir> --approve-model-run --parallel 4 --max-cost-usd 0.01` reaches cumulative spend `>= 0.01` USD after a completed trial
- **THEN** no further trials start, the summary reports `budget_exceeded: true`, `eval run` exits `1`, and `lotan skill eval score --plan <suite-dir>` reports unstarted trials as `missing` and exits `1`

#### Scenario: `eval run` refuses without `--approve-model-run` in corpus mode
- **WHEN** `lotan skill eval run --plan <suite-dir>` runs without `--approve-model-run`
- **THEN** it exits `2` and executes zero trials

#### Scenario: `eval run` reuses only under the same run identity
- **WHEN** a suite staged a reuse candidate for every skill and `lotan skill eval run --plan <suite-dir> --approve-model-run` runs with another `--model`, a changed or unresolvable default model, another runner or harness version, or an unstamped dev build
- **THEN** no skill is reused and every skill runs all of its cases; with the same identity (explicit `--model` or matching resolved default model) every staged skill is reused and no trial runs

### Requirement: `lotan skill eval run` enforces an epic eval budget

`lotan skill eval run` SHALL accept `--bead <id>` (defaulting to `$LOTAN_RUN`; validated as a bead/run ID, empty disables the gate). After `--max-cost-usd` pre-run checks pass and only when at least one trial or judgment will run, `run` SHALL resolve the bead's nearest epic (the bead itself when it is an epic) via `internal/evalbudget`. When no epic resolves, behavior SHALL be unchanged. When an epic resolves without `eval_budget_usd`, `run` SHALL record a hold before execution and settle actual spend after execution (including after a budget stop or error) without enforcing a cap. When the epic has a budget and the estimate is known and exceeds remaining budget (or remaining is `<= 0`), `run` SHALL ask one admin-only question (`approve`/`decline`) in the `$LOTAN_RUN` journal naming the epic, spent, held, budget, estimate and suite and wait with context cancellation; `"approve"` SHALL record an `approve` entry and raise remaining budget, while any other answer, cancellation, or an absent `$LOTAN_RUN` journal SHALL exit `2` before creating `records/` or calling any model, naming the numbers and `lotan skill eval budget --epic <id> --set <usd>` (with no self-approval flag). Within budget (or after approval), `run` SHALL record a `hold`, tighten the runtime cap to `min(--max-cost-usd, remaining)`, settle the hold with actual `CostUSD` on exit, and include `epic_budget` (`epic`, `budget_usd`, `spent_usd`, `remaining_usd`) in JSON and text output. `lotan skill eval budget --epic <id> [--set <usd>] [--json]` SHALL report the epic's budget status (`lotan.skill.eval.budget/v1`), optionally set `eval_budget_usd` (finite, `>= 0`), exit `2` on invalid values or non-epic IDs, and refuse `--set` under `$LOTAN_QA_PROBE`.

#### Scenario: Over-budget `eval run` asks an admin-only question and respects approve, decline, and missing journal
- **WHEN** epic `E` has budget `$10`, spent `$8`, and child bead `B` runs `lotan skill eval run` with an estimate of `$5`
- **THEN** with `$LOTAN_RUN=B`, `run` writes one admin-only question in `B`'s journal; an admin `"approve"` answer runs the suite, records `approve`, `hold`, and `settle` entries on `E`, and reports `epic_budget` in JSON and text output; a `"decline"` answer exits `2` with no trials run, no `records/` created, and no hold left open
- **AND** without `$LOTAN_RUN`, `run` exits `2` naming `lotan skill eval budget --epic E --set <usd>` without writing a question or running any trial

#### Scenario: Within-budget `eval run` tracks spend across beads and tightens the runtime cap
- **WHEN** child beads under epic `E` run `lotan skill eval run` within `E`'s remaining budget
- **THEN** no question is asked, each run records `hold` and `settle` with actual spend so later beads see the reduced remaining budget, and the runtime spend stop fires at `E`'s remaining budget even when `--max-cost-usd` is larger

#### Scenario: `lotan skill eval budget` sets and reports epic budget and refuses non-epics and QA probes
- **WHEN** `lotan skill eval budget --epic E --set 40 --json` and `lotan skill eval budget --epic E --json` run
- **THEN** both report budget `40` and the ledger sums, a non-epic ID exits `2`, and `--set` under `$LOTAN_QA_PROBE` is refused fail-closed

### Requirement: `lotan skill eval score` aggregates suite verdicts and enforces tamper checks

`lotan skill eval score` SHALL auto-detect suite plans (`suite.json`), verify every child `plan_sha256` (exiting `2` on tamper), score each child blind, and emit `lotan.skill.eval.suite.score/v1`. `provider_refused` and `waived` trial counts SHALL be reported apart from `invalid` and `missing`. On a single plan, `score` SHALL exit `1` when any trial is `invalid`, `missing`, or an unwaived `provider-refused` trial, and exit `0` when all `provider-refused` trials carry verified waivers with `0` invalid and `0` missing trials. A suite SHALL pass (exit `0`, `passed: true`) only when every child has `0` invalid trials, `0` missing trials, `0` unwaived `provider-refused` trials, non-waived `with_skill` pass rate `1.0` (or, when all `with_skill` trials are waived `provider-refused`, at least one waived trial with no failing case), and a non-`reject` verdict; otherwise `score` SHALL exit `1`. Any tampered waiver under a plan (invalid schema, case-digest or record-SHA-256 mismatch against the record or run manifest, wrong status, missing run manifest, or invalid metadata) or tampered `reused/<name>/waivers/` (altered, deleted, or planted relative to `waivers_sha256`) SHALL exit `2`. A skill the suite `run.json` marks `reused` SHALL be scored from `reused/<name>/` only after the same tamper checks as fresh trials plus its `reuse_candidate` digests (including `waivers_sha256`), every record and judgment digest in its run manifest (none extra), its arm and catalog snapshots, and its reuse key against both `suite.json` and the fresh child (which must hold no records); any failure SHALL exit `2`. A producing run identity that differs from the suite run's identity or has an unknown field (such as an empty `model`), or any fresh trial whose observed `provider/model` differs from the reused evidence's observed `provider/model`, SHALL fail that skill with reason `reuse-identity-mismatch`. Each result SHALL carry `evidence` (`source`: `run` or `reused`, `suite`, `commit`, `completed_at`), naming the source suite and commit for a reused skill, and the report SHALL list `run_skills` and `reused_skills`. An empty `--affected` suite SHALL pass with `skills: 0`.

#### Scenario: `eval score` fails on any failing behavioral trial or tampered suite
- **WHEN** any skill in a suite plan has `with_skill` pass rate `< 1.0`, any invalid/missing/unwaived provider-refused trial, or a `reject` verdict
- **THEN** `lotan skill eval score --plan <suite-dir> --json` emits `lotan.skill.eval.suite.score/v1` with `passed: false` and exits `1`
- **AND** if a child `plan.json`, a trial record, or a waiver's binding fields (`case_digest`, `record_sha256`, `status`) are altered after `prepare`/`run`/`waive`, `score` refuses the suite and exits `2`

#### Scenario: `eval score` marks reused skills and refuses tampered reused evidence
- **WHEN** a suite reused an earlier passing result for every unchanged skill and ran the changed one
- **THEN** `lotan skill eval score --plan <suite-dir> --json` passes, marks each result `evidence.source` `run` or `reused` with the source suite and commit, and lists `run_skills` and `reused_skills`
- **AND** if a record or waiver under `reused/<name>/` is edited after `run`, `score` refuses the suite and exits `2`

### Requirement: `lotan skill eval` reuses verified passing per-skill results

Corpus skill evals SHALL reuse a skill's earlier result only when everything that can change it is identical and only when that result passed. The reuse key (`lotan.skill.eval.reuse-key/v1`) SHALL hash the skill's name, kind and visibility; both arms' snapshots with exec bits (`SKILL.md` body and frontmatter, references, fixtures and graders); the `inputs/` the trial sandbox exposes, including fixture `bin/` shims; the frozen case and rubric digests; the repeats and trial counts; and the effective trial catalog as a sorted list of each member's name, description and visibility, so a sibling's description, visibility or catalog membership change invalidates the skill while a sibling's body change does not. Only a result that scored a pass with `0` invalid, `0` missing, and `0` unwaived `provider-refused` trials SHALL be reusable; a failed, invalid, unwaived provider-refused, partial or budget-stopped result never is, and a failed skill SHALL rerun all of its cases, never only the failing case. A human-waived passing result SHALL be reusable under identical reuse key and run identity: `waivers/` SHALL be copied alongside evidence, `waivers_sha256` SHALL be pinned on the reuse candidate and verified on `score` (exit `2` on tamper), and `score` SHALL keep `provider_refused`, `waived`, and each waived trial's waiver metadata visible in the reused report. Any doubt SHALL mean the skill runs again: a missing or unparsable record or manifest, a digest mismatch, an unknown harness or runner version (a dev build without a clean VCS revision), an unresolvable default model, mixed or unknown observed models, or any identity difference. A reused skill counts only through `score`. `--no-reuse` forces a full run, and the `--max-cost-usd` cap is unchanged and applies to the fresh work only.

Verified evidence SHALL outlive the suite and worktree that produced it in a durable evidence store at `<git-common-dir>/lotan/eval-evidence/` (resolved with `git rev-parse --path-format=absolute --git-common-dir` from `--root` at `prepare` and from `--plan`, else the working directory, at `run`), or `<private root>/eval-evidence/` outside git, created `0700` with `0600`/`0700` files. Each entry SHALL live at `skills/<name>/<reuse-key>/<identity-digest>/` and hold exactly the copied child plan evidence. A suite `run` (not `--judge-only`) SHALL publish every run skill whose run manifest verifies and whose identity is known, passing or not, by writing a sibling temporary copy and renaming it into place; a newer result SHALL replace an older one of the same kind, a pass SHALL replace a non-pass, a non-passing result SHALL never replace a passing entry, losing a concurrent publish SHALL be success, and a publish failure SHALL be a warning, never a run error. `prepare` SHALL consider store entries alongside its reuse sources with the same candidate checks and provenance; a tampered or unreadable entry SHALL silently not be a candidate, and `run` SHALL still require an identical run identity.

#### Scenario: One changed skill among several reruns alone
- **WHEN** one skill's body changes after a passing suite and `prepare --all` (or `--affected`), `run` and `score` follow
- **THEN** only that skill runs; every other skill is reused with the earlier suite and commit as its evidence, and the suite passes

#### Scenario: A changed advertised description reruns every advertised skill
- **WHEN** an advertised skill's frontmatter description changes after a passing suite
- **THEN** every advertised skill (each carries it in its catalog) runs again and none of them is reused

#### Scenario: Failed or tampered evidence is never reused
- **WHEN** an earlier suite's skill failed a case, had an invalid or unwaived provider-refused trial, was budget-stopped, or had its record or waiver edited after the run
- **THEN** a later `prepare` stages no candidate for it and the later run executes all of its cases

#### Scenario: Evidence survives the removal of the worktree that produced it
- **WHEN** a passing suite ran in one worktree of a repository, that worktree is removed, and `prepare --all` runs in another worktree with identical skill content and no `--reuse-from`
- **THEN** every skill is staged from the evidence store, a `run` with the same identity runs no trial, and `score` passes with each skill's evidence naming the removed worktree's suite and commit

#### Scenario: Human-waived passing skill is reused with pinned waivers digest
- **WHEN** an earlier suite's skill passed with a verified human waiver on a `provider-refused` trial and a later suite runs under the identical reuse key and run identity
- **THEN** the skill is reused with `0` fresh trials, `waivers_sha256` is verified by `score`, and the reused score report surfaces `provider_refused`, `waived`, and the trial's waiver metadata
- **AND** if `reused/<name>/waivers/` is edited, deleted, or planted after `run`, `score` refuses the suite and exits `2`

### Requirement: `lotan skill eval` records provider safety refusals and accepts tamper-checked human waivers

When a trial's final assistant message ends with a provider safety refusal (`rawStopReason: "refusal"` or `stopReason: "refusal"`), `lotan skill eval run` SHALL classify the trial as `provider-refused` (distinct from `invalid`) with masked, bounded `refusal_reason`, SHALL NOT retry or judge it, and SHALL report `provider_refused` separately from `invalid` in both JSON and text output. `lotan skill eval waive --plan <dir> (--trial <id> | --case <id> [--skill <name>]) --reason <text> [--by <name>] [--json]` SHALL auto-detect single plans vs. suites, default `--by` to the current OS user, write tamper-checked `waivers/<trial>.json` (`lotan.skill.eval.waiver/v1`) pinned to the frozen case digest and run-manifest record SHA-256, and emit `lotan.skill.eval.waive/v1` with `--json`. `waive` SHALL refuse (exit `2`) when `$LOTAN_RUN` is set (worker panes may not waive), when targeting a non-`provider-refused` trial, duplicate waiver, missing/invalid reason or actor (including control characters), reused suite skill, or missing/tampered plan, run manifest, record, or waiver.

#### Scenario: Provider safety refusal is recorded without retry and fails score until waived
- **WHEN** `lotan skill eval run --plan <dir> --approve-model-run` executes a trial whose final assistant message has `stopReason: "error"` and `rawStopReason: "refusal"`
- **THEN** `run` records the trial once as `provider-refused` (not `invalid`), prints the provider-refused count, and exits `1`
- **AND** `lotan skill eval score --plan <dir>` reports `provider_refused > 0`, `waived: 0`, and exits `1`

#### Scenario: Human operator waives a provider-refused trial on a single plan and suite
- **WHEN** a human operator outside a worker pane (`$LOTAN_RUN` unset) runs `lotan skill eval waive --plan <dir> --trial <id> --reason <text> --json` on a single plan or `lotan skill eval waive --plan <suite-dir> --skill <name> --case <id> --reason <text> --json` on a suite
- **THEN** `waive` exits `0`, emits `lotan.skill.eval.waive/v1` with `--by` defaulting to the current OS user, writes `waivers/<trial>.json`, and a subsequent `lotan skill eval score --plan <dir>` excludes the waived trial from pass-rate denominators and exits `0`

#### Scenario: Waive refuses worker panes, non-refused trials, and tampered waivers
- **WHEN** `lotan skill eval waive` runs with `$LOTAN_RUN` set, targets a non-`provider-refused` trial, repeats an existing waiver, or a recorded waiver or its underlying record is tampered with before `score`
- **THEN** `waive` (or `score` on tamper) exits `2` with an explanation on stderr and writes no invalid waiver

### Requirement: status surfaces resolved lifecycle UX policy and `ux-designer` ownership

`lotan status` (text and `--json`) SHALL include the resolved `ux` policy under `lifecycle` (carrying `surface`, `paths`, `guidance`, `preview_command`, `preview_url`, `verify_command`, and `screenshot_dir`, each with its source layer) whenever lifecycle configuration is present, and SHALL include `ux-designer` under `lifecycle.package_owners` whenever `ux.paths` is non-empty. `lotan verify` SHALL report any invalid `[ux]` declaration as a `lifecycle` finding.

#### Scenario: Status JSON and text expose lifecycle UX policy and package owner

- **WHEN** `.agents/lifecycle.toml` configures `[ux]` with `surface = "web"`, `paths = ["internal/hubui/"]`, and `verify_command = "mise run hubui:verify"`
- **THEN** `lotan --json status` includes `lifecycle.ux.surface.value == "web"`, `lifecycle.ux.paths.value == ["internal/hubui/"]`, `lifecycle.ux.verify_command.value == "mise run hubui:verify"`, and a `lifecycle.package_owners` entry for `ux-designer` with `paths == ["internal/hubui/"]`
- **AND** `lotan status` text renders the `ux [<source>]: ...` line under `lifecycle:` and lists `ux-designer` under `package_owners:`

#### Scenario: Invalid `[ux]` configuration surfaces in `lotan verify`

- **WHEN** `.agents/lifecycle.toml` sets `ux.surface = "native"` and `ux.paths = ["src/ui/"]` without `verify_command`
- **THEN** `lotan verify` exits non-zero and reports a `lifecycle` finding naming `ux.verify_command`

### Requirement: `lotan config --json` projects `refresh.main_sync_timeout_seconds`

`lotan config --json` SHALL include `main_sync_timeout_seconds` inside the `refresh` object matching the effective `[refresh] main_sync_timeout_seconds` setting.

#### Scenario: Default `main_sync_timeout_seconds` appears in `lotan config --json`
- **WHEN** `lotan config --json` runs with no override for `[refresh] main_sync_timeout_seconds`
- **THEN** `.refresh.main_sync_timeout_seconds` is `600`

### Requirement: `drain status` reports `post_merge` children, `post-merge` closeout stage, and `wedged` epic drains

`lotan drain status` (`lotan.drain.status/v1` JSON and text) SHALL surface `closeout.stage == "post-merge"` with `done: false`, additive `post_merge` (omitted when empty), and `wedged: true` plus `wedged_reason` (both omitted when false) on any non-done epic drain with zero non-withheld workable beads, zero `in_progress` scope beads, and no actively progressing closeout (`nil`, `release-failed`, or `post-merge`).

#### Scenario: Wedged epic drain reports `wedged: true` and `wedged_reason`

- **WHEN** an active epic drain `E` has `11/15` closed, `0` non-withheld workable beads, `0` `in_progress`, no active integration closeout in flight, and remaining beads held in `blocked` / `needs-human`
- **THEN** `lotan drain status --json` sets `wedged: true` and a concise `wedged_reason` naming the held beads, and text output prints a `wedged:` line

#### Scenario: Actively progressing or closed epic drain omits wedged fields

- **WHEN** an active epic drain has at least one non-withheld workable or `in_progress` bead, or an active `pr-open` / `awaiting-release` closeout
- **THEN** `lotan drain status --json` omits `wedged` and `wedged_reason`

### Requirement: Supervisor `unblock` flow emits `epic-wedged` escalation wakes

`supervisorflows.UnblockFlow` SHALL include `"epic-wedged"` in `LevelKinds()` and emit one deduplicated `escalate`-severity wake (`unblock|epic-wedged|<client_id>|<epic>`) per wedged epic drain reported by its `UnblockSource`, carrying `epic`, `reason`, `blocked`, and `needs_human` in `facts`. `prodUnblockSource` SHALL populate `WedgedEpics` from `drainstatus.Measure` locally and from `DrainView.wedged` remotely, and SHALL skip local journal drains when `[server] mode = "worker"`.

#### Scenario: Wedged epic drain produces a single deduplicated `epic-wedged` wake

- **WHEN** `UnblockFlow.Tick` receives a client reporting wedged epic `E`
- **THEN** it emits one `WakeException` with `flow: "unblock"`, `kind: "epic-wedged"`, `severity: "escalate"`, `target: "E"`, and `dedup_key: "unblock|epic-wedged|<client_id>|E"`

#### Scenario: Remote Hub client wedged drain surfaces via `prodUnblockSource.remote` and worker local journals are skipped

- **WHEN** `prodUnblockSource.remote` reads a Hub client `BoardView` whose drain `E` has `wedged: true` and zero `outside` blockers, and `prodUnblockSource.localDrains` inspects a checkout configured with `[server] mode = "worker"`
- **THEN** `remote` populates `WedgedEpics` for `E` and `localDrains` returns empty without reading stale local journal drains

### Requirement: Supervisor status collector surfaces wedged standalone drains as anomalies

`assembleStatus` (`internal/cli/supervisor_status.go`) SHALL emit one scrubbed, key-stable `status:wedged:<label>:<epic>` anomaly for each unfinished standalone board drain with `wedged == true`, alongside `UnblockFlow`'s `WakeEpicWedged`, and SHALL omit the anomaly once the drain finishes or is no longer wedged.

#### Scenario: Wedged standalone drain raises a stable `status:wedged:` anomaly

- **WHEN** `prodStatusCollector.Collect` observes an unfinished drain `d-1` with `wedged: true` and a `wedgedReason` containing terminal escapes
- **THEN** the returned `StatusReport` includes anomaly key `status:wedged:<label>:d-1` with a control-scrubbed summary, and omits the anomaly once `wedged` becomes `false` or `done` becomes `true`

### Requirement: Local supervisor deploy source withholds `post-merge` deploy beads until integration lands

`prodDeploySource` (`internal/cli/supervisor_deploy_adapter.go`) SHALL compute `selection.PostMergeSet` for every active local epic drain whose closeout is not in stage `CloseoutPostMerge` and SHALL mark those unfinished deploy beads `Unblocked: false` so `DeployFlow` neither publishes a pending approval card nor dispatches them before `epic/<id>` lands on `base_ref`.

#### Scenario: Unintegrated `post-merge` deploy bead stays withheld in `prodDeploySource`

- **WHEN** a local epic drain has not reached `CloseoutPostMerge` and contains an open `deploy` + `post-merge` child with zero open `blocks` dependencies
- **THEN** `prodDeploySource.Deploys` reports `Unblocked: false` for that bead until the epic drain transitions to `CloseoutPostMerge`

### Requirement: `lotan disk` reports disk breakdown and runs manual reclaim

`lotan disk [--json]` SHALL report monitored filesystems, hold state, and category byte breakdowns read-only (`schema: "lotan.disk/v1"`). `lotan disk gc [--apply] [--json]` SHALL plan reclaim read-only without `--apply` and execute serialized reclaim via `~/.lotan/disk-gc.lock` (escalating at the hard floor) with `--apply` (`schema: "lotan.disk.gc/v1"`), exiting non-zero if any reclaim action fails.

#### Scenario: `lotan disk --json` reports read-only usage breakdown

- **WHEN** an operator runs `lotan disk --json`
- **THEN** the command exits `0`, emits a `lotan.disk/v1` document containing filesystem stats, hold state, and category byte breakdowns (worktrees, caches, state, `/tmp`, hub workspaces), and deletes nothing

#### Scenario: `lotan disk gc` plans without `--apply` and reclaims with `--apply`

- **WHEN** an operator runs `lotan disk gc --json` and then `lotan disk gc --apply --json` with eligible idle artifacts and an over-cap `GOCACHE`
- **THEN** the first invocation reports planned reclaim items without mutating disk, and the second removes eligible artifacts, trims `GOCACHE` to the 75% watermark, and reports reclaimed bytes in `lotan.disk.gc/v1`

### Requirement: `lotan disk` and `lotan disk gc` include the `handoff_archive` category

`lotan disk [--json]` SHALL report the read-only `handoff_archive` category measuring archived session handoff `.md` files under `~/.lotan/handoffs/*/archive/`. `lotan disk gc [--apply] [--json]` SHALL plan (without `--apply`) and execute (with `--apply`, under `~/.lotan/disk-gc.lock`) TTL pruning of aged archived `.md` files per `[disk] handoff_archive_max_days` while never modifying active unarchived handoffs.

#### Scenario: `lotan disk` measures and `lotan disk gc --apply` prunes aged archived handoffs

- **WHEN** `~/.lotan/handoffs/proj/archive/old.md` exceeds `[disk] handoff_archive_max_days` and `~/.lotan/handoffs/proj/active.md` is unarchived
- **THEN** `lotan disk --json` reports `handoff_archive` bytes without deleting anything, `lotan disk gc --json` plans 1 item without deleting anything, and `lotan disk gc --apply --json` deletes `archive/old.md` while preserving `active.md`

### Requirement: User-scope `lotan init`, `update`, and `verify` publish `lotan-session-handoff` for `agy`

User-scope `lotan init`, `lotan update` and `lotan verify` SHALL manage `~/.gemini/config/plugins/lotan/skills/lotan-session-handoff/SKILL.md` beside the supervisor skill wrappers. The wrapper SHALL carry the skill's own description, no `disable-model-invocation: true`, no lint-first preamble, and an absolute pointer to `~/.lotan/user-assets/.lotan/skills/lotan-session-handoff.md`. `verify` SHALL flag it when missing or modified.

#### Scenario: User-scope install publishes `lotan-session-handoff` in the `agy` Lotan plugin

- **WHEN** `lotan init --yes` (or `lotan update`) runs at user scope
- **THEN** `~/.gemini/config/plugins/lotan/skills/lotan-session-handoff/SKILL.md` exists carrying `GeneratedMarker`, the skill's frontmatter description, and an absolute pointer to `~/.lotan/user-assets/.lotan/skills/lotan-session-handoff.md`, and `lotan verify` exits `0`

### Requirement: `status` surfaces disk pressure state and warnings

`lotan status` SHALL print a concise `disk:` summary line showing monitored free bytes/inodes and highlighting soft warnings or an active hard-floor hold, and `lotan status --json` SHALL include a `disk` object populated from fast `statfs` probes and persisted `<stateDir>/disk-state.json` without running recursive directory walks.

#### Scenario: `lotan status --json` reflects active disk hold

- **WHEN** `<stateDir>/disk-state.json` records `hold_active: true`
- **THEN** `lotan status` displays the hard-hold warning on its `disk:` line and `lotan status --json` reports `.disk.hold_active == true`

### Requirement: Server-backed PR override merge, branch sync, and dependency filters in `lotan supervisor pr`

`lotan supervisor pr` SHALL support `pr list --hub-repo R [--held | --deps] [--json]` (mutually exclusive filters), `pr merge --hub-repo R --head-sha SHA [--override] [--json] NUMBER` (sending `"override": true` for direct human admin merge while preserving `patch-only`), and `pr update-branch --hub-repo R [--head-sha SHA] [--json] NUMBER` calling `POST /api/v1/repos/{repoId}/prs/{number}/update-branch`.

#### Scenario: Admin merges a held PR directly with `--override` and updates a behind branch

- **WHEN** an operator runs `lotan supervisor pr merge --hub-repo org/app --head-sha <sha> --override 42` or `lotan supervisor pr update-branch --hub-repo org/app --head-sha <sha> 42`
- **THEN** the CLI sends `"override": true` to `POST .../prs/42/merge` or posts to `POST .../prs/42/update-branch` and prints a concise summary (or raw JSON under `--json`)

#### Scenario: Conflicting `pr list` filter flags exit `2`

- **WHEN** an operator runs `lotan supervisor pr list --hub-repo org/app --held --deps`
- **THEN** the command refuses the mutually exclusive flags and exits `2` without contacting the hub

### Requirement: `agy` ACP driver semantics in `lotan supervisor run`
Under `harness = "agy"`, `lotan supervisor run` SHALL drive `agy acp` over stdio JSON-RPC 2.0, inject supervisor skill guidance via `session/new` `_meta.antigravity.systemPrompt.append`, cancel unexpected `session/request_permission` callbacks fail-closed, queue mid-turn `Steer` as an immediate follow-up, map `usage_update` to `EventContextStats`, return `ErrTrimUnsupported` on `/trim`, and defer-recycle (`NewSession`) whenever `used > trim_high_tokens`.

#### Scenario: Default `lotan supervisor run` drives `agy acp` and recycles cleanly above `trim_high_tokens`
- **WHEN** `lotan supervisor run --id sup-1` starts with default `[supervisor.runtime]` config and `agy acp` emits `usage_update` with `used > trim_high_tokens`
- **THEN** the runner launches `agy acp --dangerously-skip-permissions`, initializes a session with `model = "gemini-4-neon-high"` and supervisor skill guidance in `_meta.antigravity.systemPrompt.append`, records the context meter, and performs a clean `session/close` + `session/new` recycle once no turn, subagent, or approval is active

#### Scenario: Mid-turn `Steer` queues as follow-up and unexpected permission callbacks fail closed
- **WHEN** an operator sends a chat message while an `agy acp` turn is active and the server emits a `session/request_permission` request
- **THEN** the driver immediately replies with a cancelled permission outcome and delivers the operator's message as the next `session/prompt` once the active turn settles

### Requirement: Harness-aware interactive prompt panes and legacy start hint
Interactive prompt panes spawned by `lotan supervisor run` SHALL launch `PromptCommand()` with the prompt-file instruction appended as the final argument and SHALL instruct the agent to call `ask_question` for `agy` or `ask_user_question` for `pi` (derived from `harness`, overridden when `interactive_prompt_command[0]` basename is explicitly `pi` or `agy`). When `[supervisor] command` is unset, `lotan supervisor start` SHALL exit `2` suggesting `["lotan", "supervisor", "run"]`.

#### Scenario: Default `agy` prompt pane invokes `agy -i` and instructs `ask_question`
- **WHEN** `lotan supervisor run` opens an interactive prompt pane under default `harness = "agy"` for a pending worker question or deploy approval card
- **THEN** the pane argv runs `agy --model gemini-4-hydrogen-low --mode auto -i "<instruction naming private prompt file>"` with Hub/Vault credentials unset, and the private prompt file instructs the agent to use `ask_question`

#### Scenario: Explicit `pi` override keeps `ask_user_question`
- **WHEN** `[supervisor.runtime] interactive_prompt_command = ["pi", "--model", "anthropic/claude-opus-5-5"]` is configured under `harness = "agy"`
- **THEN** the private prompt file instructs the agent to use `ask_user_question`

### Requirement: User-scope `lotan install` publishes supervisor skills for `agy`

User-scope `lotan init` and `lotan update` SHALL render generated `SKILL.md` wrappers for `lotan-supervisor` and every `lotan-supervisor-*` plugin skill into `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md`. Each wrapper SHALL carry an absolute pointer to `~/.lotan/user-assets/.lotan/skills/<name>.md`. User-scope `lotan verify` SHALL report stray or removed files under `~/.gemini/config/plugins/lotan/skills/` as `Unexpected`.

#### Scenario: User-scope install places supervisor skill wrappers in the `agy` Lotan plugin

- **WHEN** `lotan init --yes` installs the user scope
- **THEN** generated `SKILL.md` wrappers for `lotan-supervisor` and `lotan-supervisor-*` exist under `~/.gemini/config/plugins/lotan/skills/<name>/SKILL.md`, pointing to `~/.lotan/user-assets/.lotan/skills/<name>.md`

### Requirement: `lotan fallback status` reports `effective_reason` when an active latch is ineffective
Whenever fallback is active or forced (`active || forced`) and `effective` is `false`, `lotan fallback status` SHALL include `effective_reason` in JSON (and a parenthetical explanation on the `effective: false (...)` text line) using one of: `api-billing-mode`, `policy-off`, `outside-repo-unconfigured`, `provider-unconfigured`, or `agy-unavailable`. When `effective` is `true` or fallback is neither active nor forced, `effective_reason` SHALL be omitted.

#### Scenario: Fallback status outside a repository explains why active latch is not effective
- **WHEN** `~/.lotan/agy-fallback.json` holds an active latch and `lotan --json fallback status` runs in `~` (outside any git repository) where user-level config omits `google-ai-ultra` from `[usage] auth_keys`
- **THEN** the command exits `0`, emits `active: true`, `effective: false`, and `effective_reason: "outside-repo-unconfigured"`, and text output renders `effective: false` with a parenthetical advising `--repo <target>`

#### Scenario: Missing `agy` binary reports `agy-unavailable`
- **WHEN** fallback is active in a configured subscription-mode repository without `agy` on `PATH` and `lotan --json fallback status` runs
- **THEN** the command exits `0` and emits `effective: false` with `effective_reason: "agy-unavailable"`

### Requirement: Thin supervisor read-only inspection and governed remediation CLI verbs

`lotan supervisor` SHALL expose server-backed read-only verbs (`fleet`, `repos`, `drains`, `leases`, `bead list`, `bead show`, `run pane`, `run logs`) and governed mutating verbs (`drain add`, `clear-exhausted`, `kill-pane`, `lease abort`, plus `--dedup-key`, `--fixes-bead`, and `--override` on `bead create`). All verbs SHALL support `--json`, scrub terminal sequences in text output, preserve `lotan supervisor run [--id ID]`, and exit `0`/`1`/`2`.

#### Scenario: `lotan supervisor run pane` and `run logs` dispatch cleanly without breaking `lotan supervisor run`

- **WHEN** a caller runs `lotan supervisor run pane --client c1 --lines 80 run-1 --json` or `lotan supervisor run logs --client c1 run-1 --json`
- **THEN** the CLI queries the Hub's `/pane-tail` or `/events` endpoint and prints the JSON response
- **AND** `lotan supervisor run` with no sub-verb or with `--id` continues to launch the supervisor runtime

### Requirement: Local supervisor triage extension and escalation promotion CLI controls

`lotan supervisor` SHALL expose `triage extend <id>` (schema `lotan.supervisor.triage/v1`), `escalation list --disposition triaging`, and `escalation update --escalate <id>` to manage `"triaging"` records in `runtime-state.json` without duplicating server actions.

#### Scenario: `lotan supervisor triage extend` grants a single extension and refuses a second

- **WHEN** a supervisor runs `lotan supervisor triage extend <id> --json` on an active `"triaging"` escalation or question
- **THEN** the first invocation extends the deadline by `triage_extend_seconds`, sets `triage_extended: true`, and exits `0`
- **AND** a second invocation for the same ID exits `1` without extending the deadline further

### Requirement: `lotan spec check` enforces cross-language bidirectional spec-to-test traceability

`lotan` SHALL expose the offline `spec check [--diff-base <ref>] [--all] [--require-every-spec] [--json]` subcommand. It SHALL resolve lifecycle `[spec_tests]`, skip cleanly with exit `0` when `[spec_tests]` is disabled and no explicit strict flag is set, and otherwise run bidirectional Spec <-> Test verification (`lotan.spec.check/v1` JSON schema), exiting `0` when clean, `1` on coverage/dangling/drift findings, and `2` on invalid flags, configuration, or git errors.

#### Scenario: `lotan spec check` passes on covered requirements and fails on uncovered or dangling references

- **WHEN** a repository enables `[spec_tests]` and adds a new `### Requirement:` without a matching `@spec-ref:`, Go `itest.Register` `SpecRef`, or justified waiver
- **THEN** `lotan spec check --diff-base origin/main --json` emits `lotan.spec.check/v1` naming the `uncovered-requirement` finding and exits `1`
- **AND** once a matching `@spec-ref:` or `SpecRef` is added, `lotan spec check --diff-base origin/main --json` exits `0`

#### Scenario: Disabled `[spec_tests]` skips cleanly

- **WHEN** `lotan spec check --json` runs in a repository whose resolved `[spec_tests] enabled` is `false` without `--all` or `--require-every-spec`
- **THEN** it emits `lotan.spec.check/v1` with `enabled: false`, `skipped: true`, and exits `0`

### Requirement: `lotan supervisor epic waive` records `head_sha`-pinned acceptance waivers

`lotan supervisor` SHALL provide `epic waive --hub-repo R --head-sha SHA --reason TEXT [--json] EPIC_ID` (calling the hub's `RoleAdmin`-only waiver endpoint) and `epic waive --local --head-sha SHA --reason TEXT [--json] EPIC_ID` (updating local epic bead metadata `acceptance_json` and journalling `epic.acceptance_waived` in standalone mode). Empty reasons or non-40-hex SHAs SHALL exit `2`.

#### Scenario: Local standalone waiver unblocks an epic for the waived `head_sha`

- **WHEN** an operator runs `lotan supervisor epic waive --local --head-sha <40-hex> --reason "Emergency hotfix verified manually" --json lotan-abc`
- **THEN** `lotan-abc`'s metadata `acceptance_json` records `status = "waived"` with the exact `head_sha`, reason, and timestamp, `epic.acceptance_waived` is journalled on `_scheduler`, and the command exits `0`

### Requirement: `status` surfaces resolved lifecycle `[acceptance]` and `[spec_tests]` policy

`lotan status` (text and `--json`) SHALL include resolved `acceptance` and `spec_tests` objects under `lifecycle` (each field carrying its `value` and `source`) whenever lifecycle configuration is present.

#### Scenario: Status JSON and text expose lifecycle `[acceptance]` and `[spec_tests]`

- **WHEN** `.agents/lifecycle.toml` configures `[acceptance]` and `[spec_tests]`
- **THEN** `lotan --json status` includes `.lifecycle.acceptance` and `.lifecycle.spec_tests` with their resolved values and layer sources
- **AND** `lotan status` text renders `acceptance [<source>]: ...` and `spec_tests [<source>]: ...` lines under `lifecycle:`

### Requirement: Lotan resolves one install scope per invocation

`init`, `update`, `verify`, `activate` and `tiers resolve` SHALL resolve exactly one scope with no flag:
- `source` when the repository root holds a regular `internal/payload/gen/main.go` **and** its `origin` or `upstream` remote is `github.com` `tehomio/lotan`;
- `consumer` for any other Git repository;
- `user` outside a repository.

`init`, `update` and `verify` SHALL accept the hidden, deprecated `--user` anywhere (also inside a repository, with `--repo` or with `$LOTAN_REPO`) as the user scope. They SHALL NOT read the repository those selectors name for scope detection, asset install, verify or update targets, registration, the pending-migration guard or command configuration (configuration comes from the user-global layers only), and SHALL print exactly one deprecation line to stderr (a failing `verify --user` adds one `verify failed:` stderr line naming its refusals and drift counts, so a health probe that reports only stderr shows the cause). The one exemption is the process-wide telemetry export policy resolved at startup before the subcommand is known: it still honours the repository's `[telemetry] enabled = false` opt-out (and its repo-scoped OTLP settings) read-only, so a disabled repository never leaks telemetry to a personal collector; that read never writes, registers or migrates anything, and the `telemetry` report of `init --user` describes only the user-layer configuration it writes, not the effective export policy. `--user` is removed only once no supported release still sends it. `--stealth`, and `--user` on `activate` or `tiers resolve`, SHALL exit `2` before any read or write, naming the plain command; `--stealth` wins over `--user` and prints no deprecation line.

#### Scenario: A forged source marker stays a consumer

- **WHEN** a repository whose `origin` is not `tehomio/lotan` commits `internal/payload/gen/main.go` and a `.lotan/` tree, and `lotan init --yes` runs
- **THEN** the scope is `consumer`, and nothing under the checkout's `.lotan/` is installed, rendered or read as core

#### Scenario: A fork with an upstream remote is the source

- **WHEN** a checkout with the marker has `origin` `github.com/someone/lotan` and `upstream` `github.com/tehomio/lotan`
- **THEN** the scope is `source`

#### Scenario: Source-scope init refuses a refused config layer like consumer init

- **WHEN** `lotan init --yes` runs in the source checkout while a home config layer such as `~/.lotan/overlay/config.toml` is group-readable, or the configuration still does not load once the checkout's core is current
- **THEN** init exits `2` and its stderr names the refused layer or the load error, rather than exiting `0` with only the telemetry reason `config-error`; an unsafe layer is refused before anything is written

#### Scenario: Removed scope flags exit 2

- **WHEN** an operator runs `lotan init --stealth --yes`, `lotan verify --stealth` or `lotan activate --user`
- **THEN** the command exits `2`, writes nothing, and its message names `lotan init` (`lotan verify`, `lotan activate`)

#### Scenario: Deprecated --user selects the user scope anywhere

- **WHEN** `lotan verify --user` or `lotan init --user --yes` runs inside a consumer repository, including one with pending legacy state selected by `--repo` or `$LOTAN_REPO`
- **THEN** the command behaves as in the user scope and exits as it would outside a repository, with `scope` `user` in `--json`
- **AND** it prints one deprecation line to stderr, never refuses on the repository's pending legacy state, and leaves the checkout unchanged, apart from the read-only telemetry opt-out lookup of the process-wide export policy, which can only suppress export

### Requirement: Plain `lotan init` onboards a consumer repository without writing to it

In a consumer repository, `lotan init` SHALL run the one-time user-layout migration, install the user scope, render the repository into `~/.lotan/repos/<hash>/rendered/`, merge the user-ladder bindings into the Pi user settings, register the repository in `~/.lotan/repos.json`, and prepare its tracker. It SHALL write nothing in the checkout, except retiring an untracked legacy repo-scope install when no run is live.

#### Scenario: Consumer onboarding leaves the checkout untouched

- **WHEN** `lotan init --yes` runs in a clean consumer repository
- **THEN** it exits `0`, `HEAD`, `git ls-files` and `git status --porcelain --ignored` are unchanged, and `~/.lotan/repos/<hash>/rendered/.agents/skills/lotan-build/SKILL.md` exists

#### Scenario: The repository's tracker is used when present

- **WHEN** the checkout has `.beads/`
- **THEN** no `bd init` runs, and without `.beads/` one `bd init` runs in `~/.lotan/repos/<hash>/tracker/`

#### Scenario: Sandbox keys go to the machine-local layer

- **WHEN** the host provides `bwrap` and `pasta` and `~/.lotan/repos/<hash>/config.toml` sets no `[worker.sandbox]` keys
- **THEN** that file gains `backend = "auto"` and `network = "isolated"`, and no `[repo]` or `[tracker]` key is written

#### Scenario: A legacy repo-scope install is retired only when idle

- **WHEN** the checkout holds an untracked, ignored `.lotan/` from an older repo-scope install and a run of the repository is live
- **THEN** init leaves it in place and reports the retirement as deferred; once no run is live, a later init removes it

#### Scenario: Outside any repository init installs the user scope only

- **WHEN** `lotan init --yes` runs in a directory outside any Git repository
- **THEN** the core, formulas, harness assets, the user-wide render and the Pi user settings are written, and no repository render or tracker is created

### Requirement: `update` and the release watch reconcile the user core and every registered consumer render

`lotan update`, `update --assets-only` and the release watch SHALL migrate user layers, reconcile only the user scope (installing it fresh when empty on a host with a legacy core, record or registered repository), re-render every registered repository, and retire untracked checkout Lotan files when no run is live. They SHALL never reconcile any checkout, commit, push or call `gh`. A release-build loop SHALL do this before its first dispatch, warning on failure.

#### Scenario: An asset update writes no branch or pull request

- **WHEN** `lotan update --assets-only` runs in a consumer repository whose user core is behind the binary's payload
- **THEN** the user core and the repository's rendered root match the payload, the checkout is unchanged, and no `git push` or `gh` command runs

#### Scenario: The source checkout is never reconciled

- **WHEN** the release watch runs in `tehomio/lotan`
- **THEN** it reconciles only the user scope and leaves the checkout's `.lotan/` and `.beads/formulas/` untouched

#### Scenario: A host with only the legacy layout is upgraded

- **WHEN** `~/.lotan/skills/` holds an older `--user` install, `~/.lotan/user-assets/` does not exist, and `lotan update --assets-only` runs
- **THEN** `~/.lotan/user-assets/` is created and filled, the user layers are migrated, and the legacy files equal to a recorded payload are retired

#### Scenario: Stale checkout formulas stop shadowing the user formulas

- **WHEN** a consumer checkout holds an untracked `.beads/formulas/lotan-build.formula.toml`
- **THEN** update removes it when no run of the repository is live, and reports it as deferred while one is

#### Scenario: An old binary's scoped child calls succeed in the user scope

- **WHEN** an older release swaps in this binary, inside or outside a repository, and runs `--repo R update --assets-only --user`, then `verify --user` as its health probe
- **THEN** both exit `0` in the user scope, the swap stands, and no rollback or hold is recorded

### Requirement: `verify` reports leftover committed Lotan assets and misplaced settings

In a consumer repository, `lotan verify` SHALL check the user core (with its absolute references), the rendered root, the user layers and the sandbox posture. It SHALL report a finding (`ok: false`, exit `1`) for each of these:
- tracked generated Lotan assets;
- a committed `.agents/overlay/`;
- Lotan keys in a committed `.pi/settings.json`;
- a lifecycle table in a config layer;
- an unmigrated layer file;
- a per-repository overlay formula.

A legacy home-root user core file kept because the user edited it SHALL be reported as a `legacy-user-core` warning that never changes `ok` or the exit status, in every scope, so the post-update health probe (`verify` or `verify --user`) still passes. Drift of the user core under `~/.lotan/user-assets/` SHALL still exit `1`.

#### Scenario: Leftover generated assets are listed

- **WHEN** a consumer repository tracks `.agents/skills/lotan-build/SKILL.md` with the generated marker, `.agents/overlay/overlay.toml`, and a `[ux]` table in `.agents/lotan.toml`
- **THEN** `lotan --json verify` exits `1` and lists all three, naming `.agents/lifecycle.toml` for the `[ux]` table

#### Scenario: A legacy home-root core is reported

- **WHEN** `~/.lotan/skills/lotan-build.md` exists and differs from every recorded payload
- **THEN** `lotan verify` and `lotan verify --user` keep it, report it as a `legacy-user-core` warning, and exit `0` when nothing else is wrong

### Requirement: `activate` in a consumer repository and outside any repository

In a consumer repository, `lotan activate` SHALL re-render the repository's rendered `.pi/settings.json` from the layered tier ladder and merge the user-ladder `subagents` bindings into `$PI_CODING_AGENT_DIR/settings.json`. Outside a repository it SHALL do only the merge. A `<profile>` argument outside the source repository SHALL exit `2`. Symlinked or corrupt settings files SHALL be refused and left untouched.

#### Scenario: Out-of-repository activation merges user bindings

- **WHEN** `$PI_CODING_AGENT_DIR/settings.json` holds custom `defaultProvider` and `packages`, and `lotan --json activate` runs outside a repository
- **THEN** it exits `0` with `changed: true`, keeps both keys, merges `subagents.{agentOverrides,agentOverridesByProvider,reviewerBindings}`, and a second run reports `changed: false`

#### Scenario: A profile argument in a consumer repository is refused

- **WHEN** `lotan activate claude` runs in a consumer repository
- **THEN** it exits `2` and writes nothing

### Requirement: `lotan config --paths` reports the resolved asset roots

`lotan config --paths` SHALL also print `scope`, `core_root`, `formulas_dir`, `rendered_root`, `user_layer_dir`, `repo_layer_dir`, `owner_repo_key` (empty for the path-hash fallback) and `repo_key`. It SHALL print only paths and stay read-only.

#### Scenario: A consumer repository reports its roots

- **WHEN** `lotan --json config --paths` runs in a consumer repository whose `origin` is `git@github.com:Acme/Widget.git`
- **THEN** `scope` is `consumer`, `owner_repo_key` is `acme/widget`, `repo_layer_dir` ends in `.lotan/overlay/repos/acme/widget`, and `rendered_root` ends in `/rendered`

### Requirement: Sandbox posture verification and unsandboxed consumer warnings

In a consumer repository, `lotan verify` SHALL warn without failing (`ok: true`, exit `0`) when `[worker.sandbox] backend = "none"`. It SHALL fail with a `sandbox` finding (exit `1`) when a configured backend or network posture fails host validation. `lotan loop`, `serve` and `attach` SHALL warn once on stderr for a consumer repository with `backend = "none"`.

#### Scenario: An unsandboxed consumer warns without failing

- **WHEN** a consumer repository has `[worker.sandbox] backend = "none"` and clean assets
- **THEN** `lotan verify` prints `warning [sandbox]:`, sets `ok: true` with a `sandbox` warning, and exits `0`

#### Scenario: A broken configured sandbox fails

- **WHEN** a consumer repository sets `backend = "bwrap"` on a host without `bwrap`
- **THEN** `lotan verify` prints `refused [sandbox]:` and exits `1`

### Requirement: The tracker commit follows the user-level tracker identity and the bd metadata database

`lotan tracker commit` and the interval commit SHALL read the identity through the shared reader (lotan/configuration) and probe `bd dolt status --json`:
- **Server shape:** durable only when the probe reports `external`, running, and the identity's host, port and database. Loopback names are one host. Otherwise `server-mismatch`, with nothing committed and nothing pushed.
- **Local shape:** needs `embedded`; best-effort commit, no remote.

Flags, JSON fields and exit codes are unchanged.

#### Scenario: A database from another repository is a mismatch

- **WHEN** the user layer sets `shape = "server"`, host `localhost`, port `3307`, `.beads/metadata.json` names `dolt_database = "zaphon"`, and the probe reports `external`, running, `127.0.0.1:3307`, database `tevel`
- **THEN** the result is not durable with reason `server-mismatch`, and no `bd dolt commit` runs

#### Scenario: A matching server commits once

- **WHEN** the identity and the probe agree on host, port and database, and the `issues` table is dirty
- **THEN** one `bd dolt commit` runs, and the result is durable and committed with `pushed` false

#### Scenario: The default shape is local

- **WHEN** no user layer sets `[tracker] shape` and the probe reports `embedded`
- **THEN** a claim is durable without a remote, with `pushed` false, and no push, pull or remote command runs

### Requirement: A failed or contradicting tracker probe halts a claim under the resolved identity

A probe that fails, is not a JSON object, or reports another mode SHALL report `mode-probe-failed`. A probe whose mode contradicts the resolved shape SHALL report `shape-mismatch`. An unreadable or invalid identity SHALL report `identity-invalid` before any bd command. Each SHALL be not durable and commit nothing, so a claim halts with `claim-replication-halted`. A local-shape claim SHALL never halt for lack of a remote.

#### Scenario: Server shape on embedded bd

- **WHEN** the user layer sets the server shape and the probe reports mode `embedded`
- **THEN** the result is not durable with reason `shape-mismatch`, its `mode` is `embedded`, the note names `~/.lotan/overlay/config.toml`, and no `bd dolt commit` runs

#### Scenario: Server shape without bd metadata

- **WHEN** the user layer sets the server shape and the tracker's `.beads/metadata.json` is absent
- **THEN** the result is not durable with reason `identity-invalid`, naming `.beads/metadata.json`, and no bd command runs

### Requirement: Offline `lotan tiers resolve` resolves the detected scope's ladder

`lotan [--repo TARGET] [--json] tiers resolve [--agy] [--family F] [--provider P] [--json] <persona>` SHALL be offline and read-only, and SHALL resolve the scope's layered ladder (lotan/tiers) with the user overlay personas. It SHALL never read `.agents/overlay/`. It SHALL exit `2` on invalid usage (including `--user`) and `1` on lookup or validation errors, enforce tier floors, and emit `lotan.tiers.resolve/v1`.

#### Scenario: A consumer worktree resolves from the user core plus its committed override

- **WHEN** `lotan tiers resolve --agy mid-engineer --json` runs in a linked worktree of a consumer repository that has no `.lotan/` and has a branch-local `.agents/agy-tiers.toml`
- **THEN** it exits `0` with `target: "agy"` and the binding from `~/.lotan/user-assets` layered with the worktree override

#### Scenario: A committed overlay persona is not resolvable

- **WHEN** the checkout carries `.agents/overlay/overlay.toml` declaring persona `wt-specialist`, and no user overlay declares it
- **THEN** `lotan tiers resolve wt-specialist` exits `1`, naming an unknown persona

#### Scenario: Conflicting flags exit with usage code 2

- **WHEN** an operator invokes `lotan tiers resolve --agy --provider anthropic mid-engineer` or `lotan tiers resolve --family gemini mid-engineer`
- **THEN** the command exits `2` with a usage diagnostic on stderr

### Requirement: User-scope installs publish inlined `agy` and Pi persona agents with absolute references

User-scope `init`, `update` and `verify` SHALL install, refresh and verify inlined canonical persona agents at `~/.gemini/config/plugins/lotan/agents/agy-<name>.md` and `$PI_CODING_AGENT_DIR/agents/lotan/<name>.md`. Their core references SHALL be absolute under `~/.lotan/user-assets/.lotan/`. `verify` SHALL flag missing, modified or stray files there, and leave sibling `$PI_CODING_AGENT_DIR/agents/*.md` untouched.

#### Scenario: Init and verify manage both user-scope persona directories

- **WHEN** `lotan init --yes` runs outside a repository with `HOME` and `PI_CODING_AGENT_DIR` set
- **THEN** both directories hold every canonical persona with no repo-relative `.lotan/` file reference, and `lotan verify` exits `0`

#### Scenario: A stray file fails verify while a sibling agent passes

- **WHEN** `$PI_CODING_AGENT_DIR/agents/custom.md` and `$PI_CODING_AGENT_DIR/agents/lotan/stray.md` both exist
- **THEN** `lotan verify` reports `stray.md` as `Unexpected`, exits non-zero, and leaves `custom.md` untouched

### Requirement: The supervisor runtime uses its own hub token

`lotan supervisor run`, and `lotan supervisor` verbs inside its harness, SHALL use the configured supervisor token before any admin token, however it was configured. Without one they SHALL use the admin token, warn once per process and report `hub_credential: "admin-fallback"` in `lotan supervisor status --json`. A configured but unreadable supervisor token file SHALL be an error with no fallback.

#### Scenario: Fallback to an admin token warns

- **WHEN** no supervisor token is configured and `lotan supervisor run` connects with the admin token
- **THEN** it keeps working, prints the warning and reports `admin-fallback`

#### Scenario: An unreadable supervisor token stops the command

- **WHEN** `[server] supervisor_token_file` names a file with mode `0644`
- **THEN** the command fails naming the file and sends no request

#### Scenario: A token path from the environment reaches the harness

- **WHEN** the supervisor token file is set only through `$LOTAN_HUB_SUPERVISOR_TOKEN_FILE` and the harness runs a `lotan supervisor` verb
- **THEN** that verb uses the supervisor token, not the admin token

### Requirement: `lotan release owner` shows and changes release ownership

`lotan release owner` SHALL show the repository's release owner, and its `take` and `return` forms SHALL change it with an admin token, with `--json` output `lotan.release.owner/v1`. The existing `lotan release --run` form SHALL keep its behavior.

#### Scenario: Taking over a release

- **WHEN** a person runs `lotan release owner take --hub-repo tehomio/lotan --epic lotan-lgw5 --pr 510 --json`
- **THEN** the output names them as owner with that epic and pull request and a new `generation`

### Requirement: Operator defect inspection, ingest, retro, and breaker resume CLI

`lotan` SHALL expose `lotan defect list|show|ingest|retro|resume [--hub-repo R | --local] [--json]` (`lotan.defect.cli/v1`), `lotan supervisor defects [--json]` (`lotan.supervisor.defects/v1`), `defects` in `lotan supervisor plugins --json`, `--caused-by` on `lotan supervisor bead create`, `--dep ID:caused-by` on `lotan supervisor bead update`, and effective `[qa]` rendering in `lotan status`.

#### Scenario: Operator inspects defects and supervisor plugin status in JSON
- **WHEN** an operator runs `lotan defect list --local --json` and `lotan supervisor defects --json`
- **THEN** `lotan` emits valid `lotan.defect.cli/v1` and `lotan.supervisor.defects/v1` documents and exits `0`

#### Scenario: Status prints resolved [qa] lifecycle policy
- **WHEN** `lotan status` runs in a repository with `.agents/lifecycle.toml` declaring `[qa]`
- **THEN** both text and `--json` outputs include the resolved `qa` fields and their layer sources

### Requirement: Host pre-upgrade XDG rollback snapshot and autonomous self-rollback CLI

Before swapping binaries, `lotan update` and `SelfReleaseFlow` SHALL snapshot prior `lotan`/`lotan-server` binaries and reconcile records under `$XDG_STATE_HOME/lotan/rollback/` with SHA-256 manifests. On failed post-update health or soak checks, Lotan SHALL auto-restore, re-reconcile assets, and write a bad-version hold blocking re-upgrade loops. `lotan rollback status|list|apply|clear-hold [--hub-repo R --adapter A | --host] [--json]` SHALL control rollbacks.

#### Scenario: Failed post-update healthcheck auto-restores binary, assets, and pins bad version
- **WHEN** `lotan update` swaps a newer binary whose post-swap healthcheck fails
- **THEN** Lotan verifies and atomically restores the pre-upgrade XDG snapshot, re-reconciles user assets back to the prior version, and writes `hold.json` blocking that broken version from re-installing on subsequent `ReleaseWatch` checks

#### Scenario: Operator clears host rollback hold or triggers target repo rollback
- **WHEN** an operator runs `lotan rollback clear-hold --host --json` or `lotan rollback apply --hub-repo R --adapter prod --json`
- **THEN** host hold removal clears `hold.json` cleanly and repo rollback calls `POST /api/v1/repos/{repoId}/rollback` returning `lotan.rollback/v1`

### Requirement: Eval runner `--unsafe-no-sandbox` escape hatch
`lotan bench run`, `lotan skill eval run`, `lotan persona eval run`, and `lotan context eval run` SHALL enforce OS-level trial sandboxing (`bwrap` on Linux, `sandbox-exec` on macOS) fail-closed by default and SHALL accept `--unsafe-no-sandbox` to explicitly opt out when running in environments without OS sandbox support.

#### Scenario: Eval run refuses when OS sandbox is unavailable unless `--unsafe-no-sandbox` is passed
- **GIVEN** an environment where `bwrap` (Linux) or `sandbox-exec` (macOS) is absent or cannot create a sandbox
- **WHEN** an operator invokes `lotan bench run --approve-model-run` (or `skill|persona|context eval run --approve-model-run`) without `--unsafe-no-sandbox`
- **THEN** the command MUST refuse before spending any model calls, name the unavailable sandbox capability and `--unsafe-no-sandbox` in stderr, and exit `2`;
- **AND WHEN** `--unsafe-no-sandbox` is explicitly passed
- **THEN** the command MUST execute trials unsandboxed inside the `0700` scratch directory.

### Requirement: `lotan bench compare` accepts `--allow-version-mismatch`
`lotan bench compare <base> <head>` SHALL refuse with exit `2` when `base` and `head` differ in `dataset_version`, and SHALL accept `--allow-version-mismatch` to proceed with a visible warning on stderr and in the comparison output.

#### Scenario: Version-mismatched compare exits 2 by default and warns when overridden
- **GIVEN** two snapshots or runs for the same `dataset_id` whose `dataset_version` values differ
- **WHEN** `lotan bench compare <base> <head>` runs without `--allow-version-mismatch`
- **THEN** it MUST exit `2` with an error naming both versions and `--allow-version-mismatch`;
- **AND WHEN** `lotan bench compare --allow-version-mismatch <base> <head>` runs
- **THEN** it MUST emit a version-mismatch warning on stderr and include the warning in the comparison output and `lotan.bench.compare/v1` JSON.

### Requirement: Release pipeline CLI subcommands preserving legacy run teardown

`lotan release` SHALL dispatch the sub-verbs `plan`, `qualify`, `status`, `promote`, `waive`, and `golden` (`validate|scaffold|run|graduate`), emitting versioned `lotan.release.*/v1` JSON documents under `--json`, while preserving existing `lotan release [--run RUN] [--reason REASON] [--keep-bead] [--remove-worktree]` run-teardown behavior when invoked with flags or no arguments.

#### Scenario: Legacy run teardown coexists with release pipeline subcommands

- **WHEN** an operator invokes `lotan release --run bead-1` alongside `lotan release plan --local --json` and `lotan release golden validate --json`
- **THEN** `lotan release --run bead-1` executes existing run teardown cleanly with exit `0`
- **AND** `lotan release plan --local --json` emits `lotan.release.plan/v1` with deterministic risk score and migration collision diagnostics, while `lotan release golden validate --json` validates `.agents/benchmarks/release-regression/` offline

### Requirement: Two-tier Golden Bug-Bead Regression CLI execution and cost gating

`lotan release golden run --tier deterministic` SHALL execute all active Tier A deterministic bug replays with zero model calls under a `<=5m` wall-clock cap without requiring `--approve-model-run`. `lotan release golden run --tier agentic` SHALL refuse with exit code `2` without `--approve-model-run`, select at most `--max-tasks` (default `8` on RC) tasks deterministically by risk, component match, and recency, and enforce fail-closed `--max-cost-usd`.

#### Scenario: Tier A runs offline while Tier B enforces model-run approval and USD cap

- **WHEN** an operator runs `lotan release golden run --tier deterministic` against a compiled RC binary, and then runs `lotan release golden run --tier agentic` without `--approve-model-run`
- **THEN** Tier A executes all active deterministic replays with zero model calls and fails closed on any non-zero replay/grader exit
- **AND** Tier B exits with code `2` without starting any trial until `--approve-model-run` is passed and halts unstarted trials if `--max-cost-usd` is reached

### Requirement: `lotan release run` shows and steers release runs

`lotan release run` SHALL provide `status`, `attach`, `soak`, `review`, `resume`, `cancel` and `confirm`, with `--json` output `lotan.release.run/v1`. `attach --plan ID --control-file PATH|-` SHALL send a plan's `lotan.release.control/v1` document to the hub and print its run; a supervisor token may attach. `resume`, `cancel` and `confirm` SHALL need an admin token. `status --json` SHALL hold what a new supervisor session needs: step, attempt, open requests, soak signals and lagging hosts.

#### Scenario: A new supervisor session picks up a release

- **WHEN** the supervisor restarts during a soak and runs `lotan release run status --hub-repo tehomio/lotan --json`
- **THEN** the output names the run, attempt, soak end and any review or diagnosis still waiting

#### Scenario: The supervisor attaches a plan's contents

- **WHEN** the supervisor runs `lotan release run attach --plan plan-1 --control-file contents.json --hub-repo tehomio/lotan --json`
- **THEN** the hub receives the document for `plan-1` and the output is the plan's run; when a person already approved the run's contents, the command exits non-zero and says that a person cancels the run before the document is attached again

### Requirement: `lotan release run unfreeze` undoes a finished run's freeze

`lotan release run unfreeze [--reason TEXT]` SHALL need an admin token and SHALL ask the hub to undo the freeze of a cancelled or released run, printing the run like the other verbs.

#### Scenario: An admin unfreezes a cancelled run

- **WHEN** an admin runs `lotan release run unfreeze --run run-2 --reason "cancelled after the incident" --hub-repo tehomio/lotan --json`
- **THEN** the hub receives the unfreeze of `run-2` with the reason and the output is the run

### Requirement: Local self-release refuses hub-controlled repositories

`lotan supervisor self-release run` SHALL exit non-zero without creating a tag when the hub controls the repository's releases.

#### Scenario: No second release path

- **WHEN** release control is enabled for `tehomio/lotan` and an operator runs `lotan supervisor self-release run`
- **THEN** the command creates no tag and names the hub's release run as the way to release
### Requirement: DevOps velocity record, check, status, and report subcommands

`lotan` SHALL expose `devops record|check|status|report`, read-only `supervisor devops [--json]` (`lotan.supervisor.devops/v1`), and the built-in `devops` entry in `supervisor plugins --json`. `devops record` SHALL parse JUnit XML, `go test -json`, or `lotan.devops.report/v1` JSON with optional `--store` and `--push` (exit `0`/`1`/`2`). `devops check` SHALL evaluate resolved `[devops]` SLOs and regressions (exit `0` pass/disabled, `1` breach, `2` error).

#### Scenario: `lotan devops record` and `check` gate a suite from `go test -json`

- **WHEN** `lotan devops record --format go-test-json --suite tier1-integration` parses a test run exceeding `[devops.suites.tier1-integration] max_duration_seconds` and feeds it to `lotan devops check`
- **THEN** `lotan devops record` writes valid `lotan.devops.report/v1` JSON and exits `0`
- **AND** `lotan devops check` reports the suite SLO breach and exits `1`

#### Scenario: `lotan supervisor plugins --json` and `lotan status` surface DevOps plugin and lifecycle SLOs

- **WHEN** `[supervisor.devops]` is configured locally and `.agents/lifecycle.toml` defines `[devops]`
- **THEN** `lotan supervisor plugins --json` includes the `devops` built-in plugin, `lotan supervisor devops --json` emits `lotan.supervisor.devops/v1`, and `lotan status` renders the resolved lifecycle `[devops]` policy

### Requirement: Built-in supervisor security plugin verb
`lotan` SHALL register `"security"` as a built-in supervisor plugin and expose `lotan supervisor security [--json]` (`lotan.supervisor.security/v1`) projecting effective local config with zero secret values.

#### Scenario: Supervisor plugin inventory includes security
- **WHEN** an operator runs `lotan supervisor plugins --json` and `lotan supervisor security --json`
- **THEN** `"security"` appears in the built-in plugin list and `supervisor security` emits `lotan.supervisor.security/v1` with zero secret values

### Requirement: Top-level lotan security CLI subcommands
`lotan` SHALL expose `lotan security status|list|show|record|audit|rotate` (`lotan.security.cli/v1`). `record` SHALL parse and synchronously redact findings locally before posting to Hub (or writing standalone `security.sqlite`), and `rotate` SHALL require Hub admin access and refuse cleanly in standalone mode.

#### Scenario: Standalone rotate refuses without Hub
- **WHEN** an operator runs `lotan security rotate --rule kv-app` with `[server] enabled = false`
- **THEN** the command exits non-zero explaining that credential rotation executes only on `lotan-server`

### Requirement: lotan drain deploy-auth manages repo-level blanket deploy authorization

`lotan drain deploy-auth [repo]` SHALL target a repo via positional `[repo]` or `--repo` (mutually exclusive) and route to the hub in worker mode or `_scheduler` in standalone mode. Grants require one of `--for`, `--expires`, or `--no-expiry` (plus optional `--note` <= 256 bytes); revokes use `--revoke`; bare reads emit `lotan.drain.deploy-auth/v1` under `--json`. Mutations SHALL exit `2` on invalid TTL or when `$LOTAN_RUN` is set.

#### Scenario: Grant requires explicit TTL or `--no-expiry`

- **WHEN** an operator runs `lotan drain deploy-auth --for 0s`, `--for -1h`, or `--expires 2020-01-01T00:00:00Z`
- **THEN** the command exits `2` and writes nothing to the journal or hub

#### Scenario: Grant with `--for 4h` and live JSON inspection

- **WHEN** an operator runs `lotan drain deploy-auth --for 4h --note "maint window"` and then `lotan drain deploy-auth --json`
- **THEN** the JSON output has `schema: "lotan.drain.deploy-auth/v1"`, `active: true`, `effective: true`, `status: "active"`, non-empty `grant.grant_id`, UTC `grant.expires_at`, and `grant.note: "maint window"`

#### Scenario: Hub reports the grant not in effect

- **WHEN** a hub-dispatched worker pane reads a fresh, connected hub mirror (or a hub-worker repository reads the hub) whose grant is active and unheld but whose reported `effective` is false
- **THEN** `lotan drain deploy-auth --json` exits `0` with `active: true`, `effective: false`, and a reason stating that lotan-server reports the grant not in effect

#### Scenario: Worker pane cannot grant or revoke deploy auth but can inspect read-only

- **WHEN** `$LOTAN_RUN` is set inside a sandboxed worker pane
- **THEN** `--for` and `--revoke` exit `2` without mutating state, while read-only `lotan drain deploy-auth --json` succeeds against `_scheduler` (standalone) or `<StateDir>/hub-state/deploy-auth.json` (`$LOTAN_HUB_LEASE`)

### Requirement: status and drain status surface active deploy authorization

`lotan status` and `lotan drain status` (text and `--json`) SHALL include live deploy-authorization state (`deploy_auth` in standalone JSON, omitted when inactive and unheld; `deployAuth` in hub-mode `protojson`; and a summary line with expiry or `BLOCKED BY DEPLOY HOLD`, even with zero drains active) whenever a grant is active or held. In a hub-worker repository `lotan status` reads the host's hub deploy-auth mirror and `lotan drain status` reads the hub.

#### Scenario: Active grant appears in `lotan status` and `lotan drain status`

- **WHEN** a standalone repo has an active blanket deploy grant
- **THEN** `lotan status` and `lotan drain status` display a deploy-auth line with expiry/no-expiry and note, and their `--json` outputs include `deploy_auth` with `active: true` and `grant_id`

#### Scenario: Hub-worker repository grant appears in `lotan status` from the mirror

- **WHEN** a hub-worker repository's grant is active on the hub and the host's fresh hub deploy-auth mirror carries it
- **THEN** `lotan status` displays the deploy-auth line (or `BLOCKED BY DEPLOY HOLD` when held) and its `--json` output includes `deploy_auth` with `active: true` and `grant_id`, while a missing, disconnected, stale or future-dated mirror shows no active grant (read offline, with no hub request; `<StateDir>/hub-state/deploy-auth.json`)

### Requirement: Server-backed `lotan supervisor vault status|probe|seed` and deploy pre-flight flags

`lotan` SHALL expose `lotan supervisor vault status|probe|seed` (`--hub-repo`, `--json`) calling `/api/v1/repos/{repoId}/vault/*` without touching local `vault` binaries or token files, while bare `lotan supervisor vault [--json]` SHALL retain its `lotan.supervisor.vault/v1` plugin output. `lotan supervisor deploy run` SHALL accept `--preflight-secret` and `--preflight-auto-seed` to forward additive `preflightVault` checks.

#### Scenario: Supervisor vault subcommands call Hub while bare `supervisor vault` keeps plugin view

- **WHEN** an operator or supervisor runs `lotan supervisor vault status --hub-repo org/repo --json`, `lotan supervisor vault probe --hub-repo org/repo --secret-id app-ssh --json`, and `lotan supervisor vault seed --hub-repo org/repo --secret-id app-ssh --json`
- **THEN** each command calls the corresponding Hub `/api/v1/repos/{repoId}/vault/*` route and prints the non-secret JSON document (or compact summary without `--json`)
- **AND** running bare `lotan supervisor vault --json` continues to print `lotan.supervisor.vault/v1` without contacting the Hub

### Requirement: Worker-scoped read-only `lotan vault probe` CLI command

`lotan` SHALL expose a top-level `lotan vault probe` command (`--secret-id` or `--mount`/`--path`, `--check-keys`, `--require-key`, `--reader-policy`, `--reader-auth-role`, `--reader-auth-mount`, `--timeout`, `--require-present`, `--json`) routed strictly over the run-directory IPC bridge to the host `lotan loop` worker stream. It SHALL require `$LOTAN_HUB_LEASE` (exiting `1` outside a hub-leased run) and SHALL refuse non-probe subcommands such as `lotan vault seed` with exit `2`.

#### Scenario: Sandboxed worker probes Vault through IPC and cannot invoke seed

- **WHEN** an agent inside a hub-leased worker pane runs `lotan vault probe --secret-id app-ssh --json`
- **THEN** the command exchanges atomic IPC files in the run directory with the host loop, prints the `VaultProbeResponse` JSON with zero secret values, and exits `0` (or `1` if `--require-present` is set and `verdict != "present"`)
- **AND** running `lotan vault seed` exits `2` explaining seeding is supervisor/server-only
- **AND** running `lotan vault probe` without `$LOTAN_HUB_LEASE` exits `1`

### Requirement: Server-backed `lotan supervisor pr ready` CLI verb

`lotan` SHALL expose `lotan supervisor pr ready --hub-repo R --head-sha SHA --reason TEXT [--bead ID] [--approval ID] [--json] NUMBER`, calling `POST /api/v1/repos/{repoId}/prs/{number}/ready` with `{headSha, reason, beadId?, approvalId?}`. It SHALL require `--hub-repo`, `--head-sha`, `--reason`, and a positive integer `NUMBER` (exiting `2` before any HTTP request when missing or invalid), print `marked #N ready at <sha>` (or `#N was already ready at <sha>` when `alreadyReady` is true) in text mode or the hub JSON document with `--json`, and exit `1` on hub refusal with the hub's error code and an actionable hint (naming `approvalId` on `409 approval-required`).

#### Scenario: Supervisor marks a PR ready and receives an approval hint when gated

- **WHEN** an operator or supervisor runs `lotan supervisor pr ready --hub-repo r1 --head-sha abcdef1 --reason "green after fix" 12`
- **THEN** `lotan` sends `POST /api/v1/repos/r1/prs/12/ready` with `{"headSha":"abcdef1","reason":"green after fix"}` and prints `marked #12 ready at abcdef1` (or `#12 was already ready at abcdef1` when `alreadyReady` is true)
- **AND** when the hub refuses with HTTP `409 approval-required` carrying `approvalId`, `lotan` exits `1` and prints the refusal code and a hint naming `approvalId`

### Requirement: Standalone no-server watcher execution and hub-connected runner CLI

The `lotan` CLI SHALL provide a `watcher` command group supporting both no-server standalone execution and hub-connected runner/operator workflows: `lotan watcher run --config <path> [--db <path>] [--once] [--json]` executing built-in (`http`, `promql`, `loki`, `alertmanager`, `k8s`, `notifier`) and external (`external-http`, `external-exec`, `external-mcp`) plugins locally against SQLite without requiring `lotan-server`; `lotan watcher runner --hub <url> --token-file <path> --config <path>` connecting over `HubService.Connect` as `mode = "watcher-runner"`; and operator subcommands `status`, `incidents`, `show`, `checks`, `runners`, `trigger`, `approve`, and `reject` emitting versioned `lotan.watcher.*/v1` JSON documents with exit codes `0` (ok), `1` (runtime/operational failure), and `2` (usage/config error). External `external-exec` plugins SHALL invoke static executable paths directly with zero shell expansion, scrubbed environment variables, and bounded 64 KiB JSON responses.

#### Scenario: Standalone lotan watcher run executes built-in and external plugins over local SQLite without lotan-server

- **WHEN** an operator invokes `lotan watcher run --config <path> --db <sqlite-path> --once --json` with built-in and external (`external-http` and `external-exec`) plugins configured
- **THEN** `lotan` executes one full patrol cycle against the local SQLite v15 schema without contacting a hub or seeding `hub_repos`, enforces zero-shell env scrubbing and 64 KiB caps on `external-exec`, tracks pending Tier 1 approvals in `hub_incident_actions` (`status = "pending_approval"`), and emits a valid `lotan.watcher.run/v1` JSON report

#### Scenario: Dedicated lotan watcher runner connects to lotan-server over gRPC and executes dispatched WatchJobs

- **WHEN** `lotan watcher runner` starts with a `RoleWorker` token and local runner config
- **THEN** it registers `mode = "watcher-runner"` with its declared plugins and tags, automatically reconnects with heartbeats across hub restarts, executes dispatched `WatchJob`s with local `secret_ref` resolution, and reports scrubbed `WatchJobResult` frames

#### Scenario: Operator CLI inspects incidents, checks, runners, and decides local approvals with lotan.watcher.*/v1 JSON

- **WHEN** an operator runs `lotan watcher incidents|show|checks|status|approve|reject --json` against either a hub or `--local <db>`
- **THEN** the CLI outputs versioned `lotan.watcher.*/v1` JSON documents and exits `0` on success, `1` on operational failure, and `2` on invalid flags or config

### Requirement: In-pane subagent broker CLI and MCP server with cross-family failover
`lotan` SHALL expose `lotan subagent run` (`lotan.subagent.run/v1`, exit `0`/`1`/`2`) and stdio MCP `lotan subagent mcp` (`lotan_run_subagent`), resolving 4-layer `agy-tiers.toml`/`tiers.toml`, overlay agents, and read-only `~/.lotan/usage.json` with `Setpgid` timeouts. Cross-family Claude reviews SHALL iterate `[antigravity] claude_review_order` (default `["agy", "pi"]`) across `agy --no-server -p` and `pi -p` on halt/429, degrading to `agy` Gemini if all fail.

#### Scenario: Cross-family Claude review honors `[antigravity] claude_review_order` and fails over on 429
- **WHEN** `claude_review_order = ["pi", "agy"]` (Neon builder on `agy`, Claude reviewer on `pi`) and `lotan subagent run --persona review-senior-engineer --parent-family gemini --prompt "Review diff" --json` runs
- **THEN** the broker invokes `pi -p` with `review-senior-engineer`'s Anthropic binding and read-only tool exclusions first (`backend: "pi-anthropic"`, `cross_family: true`, `degraded: false`)
- **AND** if Pi Anthropic is halted or returns HTTP 429, the broker automatically fails over to `agy --no-server -p` on `3p-*` Claude (`backend: "agy-3p"`), recording both attempts

#### Scenario: Default `claude_review_order = ["agy", "pi"]` prefers `agy` `3p-*` and fails over to `pi -p`
- **WHEN** `claude_review_order` is unset (defaults to `["agy", "pi"]`) and `agy` `3p-*` is halted in `~/.lotan/usage.json` or returns HTTP 429 while Pi Anthropic is available
- **THEN** the broker fails over to `pi -p` with `review-senior-engineer`'s Anthropic binding and emits `lotan.subagent.run/v1` with `backend: "pi-anthropic"`, `resolved_family: "claude"`, `cross_family: true`, `degraded: false`, and both attempts recorded

#### Scenario: Dual Claude exhaustion degrades to same-family Gemini with explicit metadata
- **WHEN** both `agy` `3p-*` and Pi Anthropic fail with exhaustion/429 (or Pi failover is unavailable) during a cross-family review
- **THEN** the broker executes `agy --no-server -p` on `review-senior-engineer`'s Gemini binding and emits `lotan.subagent.run/v1` with `backend: "agy-gemini"`, `resolved_family: "gemini"`, `cross_family: false`, and `degraded: true`

#### Scenario: Unknown persona or invalid flags exit 2 without invoking any model
- **WHEN** `lotan subagent run --persona no-such-persona --prompt "hi"` runs
- **THEN** the command exits `2` naming the unknown persona and invokes neither `agy` nor `pi`

### Requirement: Operator worker inspection and interactive steering via lotan attach --run
`lotan attach` SHALL accept `--run <run-id> [--follow] [--steer TEXT]` to stream `<StateRunDir>/worker-stream.jsonl`, surface pending `lotan ask` prompts, and send steering via atomic `steer-*.json` IPC. Combining `--run` with conductor-only flags (such as `--max-priority`) SHALL exit `2`. Invoking `lotan attach` without `--run` SHALL preserve existing conductor attachment behavior unchanged.

#### Scenario: Operator steers a live Agy ACP worker via `lotan attach --run --steer`
- **WHEN** an operator runs `lotan attach --run lotan-abc --steer "Check edge case X"` for an active ACP worker run
- **THEN** `lotan` writes an atomic `0600` `steer-*.json` into `lotan-abc`'s run directory and exits `0`

#### Scenario: Combining `--run` with `--max-priority` exits 2
- **WHEN** an operator runs `lotan attach --run lotan-abc --max-priority 1`
- **THEN** `lotan` exits `2` naming the conflicting flags without writing any registration or steering file
