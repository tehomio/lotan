# Scheduler: enterprise and workstation setup

Lotan was built for one solo operator on a trusted LAN. This page covers the
settings that make it safe on a corporate workstation and in a company
repository: consumer zero-commit onboarding, dotfiles backup of
`~/.lotan/overlay`, hardened defaults, enterprise LLM bindings, layered
overlays, review policy, the forge review loop, API spend caps, OS sandboxing
and notifications. Every key named here is read by the Go code under `internal/`
and `cmd/`; the detailed reference for each table stays in the linked page.

## Where settings may live

Only `config.toml` has machine-local layers, because only it carries machine
paths (worker commands, token files). Layers, lowest precedence first
(`internal/config/load.go`):

1. built-in defaults;
2. `~/.lotan/overlay/config.toml` — portable user-global layer (private `0600`,
   regular file, never a symlink; backed up in dotfiles);
3. `~/.lotan/config.toml` — machine-local user-global layer (private `0600`,
   regular file, never a symlink);
4. `.agents/lotan.toml` — optional committed policy (the legacy
   `.agents/scheduler.toml` is read while `lotan.toml` is absent; both present
   is refused);
5. `~/.lotan/overlay/repos/<key>/config.toml` — portable per-repository user
   layer, keyed by lowercase `owner/repo` from `origin` (`<owner>/<repo>` on
   `github.com`, `<host>/<owner>/<repo>` with port stripped on other hosts;
   falls back to the 64-hex `repo_key` path hash when `origin` is absent, local,
   unparseable or unsafe). Same `0600` private regular-file rule;
6. `~/.lotan/repos/<hash>/config.toml` — machine-local per-repository layer
   (`local_config` in `lotan config --paths`, keyed by the 64-hex SHA-256 of the
   Git common dir);
7. `$LOTAN_CONFIG` (legacy `$TEVEL_SCHEDULER_CONFIG`);
8. `--config PATH`.

`$LOTAN_WORKER_CMD` (legacy `$TEVEL_SCHEDULER_WORKER_CMD`) overrides
`[worker] command` only. A `LOTAN_*` variable wins over its legacy spelling.

`lifecycle.toml`, `tiers.toml`, `agy-tiers.toml` and `blast-radius.toml` have
no machine-local layer; they resolve in four layers, lowest precedence first:
core (`~/.lotan/user-assets/.lotan/adapters/` in consumer/user scope, or the
checkout in `tehomio/lotan`), `~/.lotan/overlay/<file>`, optional committed
`.agents/<file>`, and `~/.lotan/overlay/repos/<key>/<file>`. Overlays resolve in
two user layers only: `~/.lotan/overlay/` then `~/.lotan/overlay/repos/<key>/`
(there is no committed `.agents/overlay/` layer). Price files and other
per-feature layers are described in their sections below.

A committed `.agents/lotan.toml` is judged by an explicit **allowlist**, not a
denylist. Every key it may define is listed in `committableKeys`
(`internal/config/enterprise.go`); every other key the schema knows, and every key a
future release adds, is local-only. A committed layer that defines one is refused
before it is decoded (exit code `2`), naming the file, the dotted key and
`~/.lotan/repos/<hash>/config.toml`, never the value. Empty table headers and retired
keys keep their existing behaviour.

The committable keys are the policy a repository legitimately shares: the poll
interval, `[git]`, `[forge.review_loop]`, `[forge] type`, `[worktree]` branch and base
templates (`branch_template`, `base_ref`, `epic_branch_template`, `remove_on_archive`,
sweep settings), `[selection]`, `[stall]`, `[reap]`, `[reload] enabled`, `[refresh]`,
`[prompts]` (relative repo globs only), `[telemetry] enabled` and `attributes`,
`[spawn_budget]`, `[top_tier]`, the `[tracker]` commit interval, the `[zellij]` markers,
`[worker] orchestrator_persona` and `research_persona`, `antigravity.default_family`,
and the `[usage]` rotation keys (`auth_keys`, `provider_weights`, `discover_accounts`,
`poll_seconds`, `stale_after_seconds`, `handoff_grace_seconds`). This list is a
summary: `committableKeys` in `internal/config/enterprise.go` is authoritative.
The `[repo]` table (`mode`), committed `[tracker]` `shape`, `server_host` and
`server_port`, and `server_database` in any layer are retired (warned about once
per layer and ignored): the tracker identity comes from the user config layers
and `.beads/metadata.json` (see [`[tracker]`](./scheduler-configuration-zellij-1.md#tracker)).
Placing any lifecycle table (`quality_gates`, `prepare`, `terminal_gate`,
`handoff`, `deploy_adapter`, `security_trigger`, `package_owners`, `review`,
`hooks`, `release`, `acceptance`, `spec_tests`, `architecture`, `ux`) in a
`config.toml` or `.agents/lotan.toml` layer emits one warning per layer naming
the table and `lifecycle.toml`, and is reported by `lotan verify` (exit `1`),
without blocking config load.

These are local-only, and a committed layer that sets them is refused:

- `state_dir`, `[server]`, `[update]`, `[notifications]`,
  `[tracker.external]`, `[guardrails]`, `[compact]`, `[multiplexer]`, `[supervisor]`
  (including every `[supervisor.<plugin>]` table, `[supervisor.plugins.<name>]` and
  `[supervisor.runtime]`, see [Supervisor plugins](#supervisor-plugins) and
  [Supervisor runtime](#supervisor-runtime));
- `[worker] harness`, `harnesses`, `profiles`, `command`, `research_command`, `acceptance_command`, `wrapper`, `env`, and the
  `[worker.env_policy]`, `[worker.sandbox]` and `[worker.limits]` tables;
- `[worktree] enabled`, `root`, `name_template`, `copy_paths`, `setup_commands`;
- `[forge] host` and `token_env` (a committed host would redirect GitHub credentials);
- `[antigravity] claude_review_order`;
- `[usage] mode`, `auth_file`, `auth_key` and `api_budget`;
- `[zellij] session` and `max_panes`, and any `[telemetry]` key other than `enabled`
  and `attributes`.

Committed `.agents/tiers.toml` refuses the whole `[providers.*]` table (see
[Enterprise LLM bindings](#enterprise-llm-bindings)). A committed
`.agents/lifecycle.toml` refuses `release.command`, `release.mode = "command"`,
and `"command"` in `release.allowed`, and warns on and ignores `deploy_adapter`
(see [Review stances and lifecycle hooks](#review-stances-and-lifecycle-hooks)).
Lifecycle hooks are the exception: a committed `[hooks]` table is allowed and runs
only inside the sandboxed worktree, so review it like code.

A committed `[prompts]` pattern must be a relative path inside the repository. An
absolute path, a drive prefix, a backslash or a `..` component is refused naming
`prompts.<key>`. In every layer, `[worktree] base_ref` (`<remote>/<branch>`) must have a
bare remote name before its first `/`, so SCP-style `user@host:repo` and URLs in that
position are refused; the whole value must also be a valid git ref name. `branch_template`
must be a valid git ref, so a leading `-` is refused.

## Hardened defaults and homelab opt-in

The second column is the value that opts back into the pre-enterprise behaviour
of a trusted-LAN homelab. Set it only in a local layer; the `[server]` rows go in
`~/.lotan/config.toml` specifically, because that is the only layer the hub
connection reads.

| Setting | Default | Homelab opt-in |
|---|---|---|
| `[server] enabled` | `false`: the loop dials no hub | `true` |
| `[server] auto_start` | `false` | `true`, to start a missing hub |
| `[server] address` / `token_file` | `127.0.0.1:7420` / `~/.lotan/server.token` | unchanged |
| `[server] admin_token_file` | unset: supervisor and admin commands read `$LOTAN_HUB_ADMIN_TOKEN_FILE`, else this, else `token_file` | the hub's admin token file when `token_file` holds a per-worker token (strict worker auth); worker loops never read it (local-only) |
| `[server] supervisor_token_file` | unset: the supervisor's hub token is this file, overridden by `$LOTAN_HUB_SUPERVISOR_TOKEN_FILE` (a path, not a secret); same file rules as `admin_token_file` (non-empty path, no control characters) | a `0600` file holding the supervisor's named token; local-only (a committed `.agents/lotan.toml` setting it is refused with exit code 2); unreadable inside a worker sandbox, like the admin token files |
| `[server] mode` / `worker_tags` / `lease_renew_interval` | `standalone` / none / hub-announced | `worker` only on a loop that executes hub-dispatched leases (local-only; refused in the committed `.agents/lotan.toml`) |
| `lotan-server serve` listen and auth | loopback, bearer token (`0600`, created when absent) | `--listen :7420 --insecure-no-auth` (the server logs a startup warning) |
| `[update] auto_update` | `false`: no hourly GitHub swap | `true` |
| `[update] follow` | unset (empty): the host follows no hub target | `"hub"`, to run the version the hub approves for the host's group (local-only; refused with `auto_update = true`) |
| `[worker.env_policy] mode` | `scrub` | `inherit` (or name the variables in `allow`) |
| `[worker.sandbox] backend` | `none` | left at `none` unless you opt in |
| `[usage.api_budget]` caps | `0` (off) | the caps you want |
| `[notifications]` channels | none (the event list defaults to all five; nothing is sent until a channel is set) | your channels |

Telemetry stays on by default. To silence one repository, set
`[telemetry] enabled = false` in its home-local layer; a committed `true` cannot
override a user-global `false`.

- `[server]` is local-only and `enabled` is what makes a loop connect at all.
  It is read only from `~/.lotan/config.toml` (the user-global file). A
  `[server]` table in `.agents/scheduler.toml`, `~/.lotan/repos/<key>/config.toml`,
  `$TEVEL_SCHEDULER_CONFIG` or `--config` is decoded and shown by `lotan config`,
  but does not affect the hub connection.
  `[update] auto_update` gates the release watch, independent of `[reload]`; the
  watch also needs the reload watch (`[reload] enabled` and no `--no-reload`) to
  restart the loop onto the swapped binary. See
  [the release watch](./scheduler.md#installing-and-checking-the-asset-suite).
  `[update] follow = "hub"` makes the host follow the version number its hub
  sends in the fleet target (`RegisterResponse`, `ConnectResponse` and
  `SupervisorConnectResponse`); the host downloads and verifies that release
  itself. It is local-only like every other `[update]` key (a committed
  `.agents/lotan.toml` setting it exits `2`; a legacy `.agents/scheduler.toml`
  is not read, so its `[update]` is ignored and the value is not applied),
  accepts only `"hub"` (empty is off), and cannot be combined with
  `auto_update = true`: loading fails naming both keys, because a host has one
  update source.
  A following host needs the reload watch (`[reload] enabled`, no
  `--no-reload`) and a release build; `supervisor run` reads `follow` from
  the user-global `~/.lotan/config.toml`, and an invalid `[update]` table
  (such as `follow = "hub"` with `auto_update = true`) ends its start with
  exit `2`. Every following loop and the
  supervisor on a host share `~/.lotan/fleet-target.json` (the target and the
  generation the host finished), a lock beside it and one marker per process
  under `~/.lotan/fleet-loops/` (written and read under one lock). A host
  acts once per `generation`; an unreadable `fleet-target.json` is replaced by
  the next target the hub offers, and an offer whose generation is not newer
  than the stored one but names another version is ignored with a warning:
  - **Up:** every loop stops taking leases (a hub worker advertises no free
    slot, with the update as its hold reason) and marks itself drained once it
    holds none. When all are drained (a markers directory that cannot be
    listed, or an unreadable marker of a live process, counts as not
    drained), the one process holding the lock installs
    exactly the target version (`lotan update`'s download, checksum and
    `--version` checks, its snapshot, and `hold.json`) and updates the user
    assets. Each loop restarts onto the new binary at its next service
    boundary. When every loop runs it, the host settings are written to
    `~/.lotan/repos/<key>/lifecycle.toml` (mode `0600`, other keys kept,
    comments dropped) of the loops of that repository, and only then do the
    loops take leases again. The supervisor restarts itself last, after it
    sees every loop on the target; with no loop on the host it installs the
    target and updates the user assets itself. A following loop that starts
    or restarts advertises no free slot until it has read the host's state,
    and an update that fails is reported in the loop's and the supervisor's
    output.
  - **Down (rollback):** every loop drains, the settings the restored version
    does not accept are removed, and the host rolls back to its newest
    snapshot of the target version with the version it leaves as the blocked
    version in `hold.json`. A failed rollback stops the host: its loops stay
    drained and it reports an escalation. While `hold.json` keeps
    `failed_rollback`, no later target moves the host and its loops stay
    drained, until the operator recovers it and clears the hold.
  - **Refused:** a setting that is not on the client's list (today
    `acceptance.mode`), an older version that is not a rollback, or a
    rollback to a version the host has no snapshot of changes nothing and is
    reported in the loop's output.
- Legacy per-checkout state (`.scheduler/`) makes the scheduler refuse to start
  until `lotan init --migrate-state` moves it. It previews the paths and
  counts, and acts only after a typed confirmation on a terminal, with every loop
  and `lotan-server` stopped first. `--rollback-state` reverses it.

## Consumer zero-commit onboarding

Every repository except `tehomio/lotan` (detected by `config.IsLotanSource`: a
regular `internal/payload/gen/main.go` plus a `github.com` `tehomio/lotan`
`origin` or `upstream` remote) is a consumer and runs from user scope with
nothing committed. Run this inside the repository, once per checkout:

```sh
lotan init --yes
```

The `--stealth` flag was removed and exits `2` naming the plain command, as does
`--user` on `activate` and `tiers resolve`. On `init`, `update` and `verify` the hidden
`--user` is a deprecated alias for the user scope (older releases still send it): it works
anywhere, never reads the repository for scope, assets, registration, migration guards or configuration, and prints one deprecation line. Only the process-wide telemetry export policy still honours the repository's `[telemetry] enabled = false` opt-out, read-only; `init --user`'s `telemetry` report covers the user layers alone, not that policy. `[repo] mode` is retired (warned about once and ignored).

`lotan init --yes` writes nothing in the checkout (`HEAD`, `git ls-files`,
`git status --porcelain` and `.gitignore` stay untouched). Under `~/.lotan/` and
`~/.beads/`:

- one-time migration (`install.MigrateUserLayout`) snapshots `~/.lotan/overlay`
  and copies forward any legacy user layer files (and seeds committed overlay /
  deploy / blast-radius / `[tracker]` settings once when user layers set none);
- core assets go to `~/.lotan/user-assets/` with repo-relative `.lotan/`
  references rewritten to absolute paths, formulas go to `~/.beads/formulas/`,
  and harness assets (Pi extension, inlined Pi and agy persona agents, plus
  per-repository agy overlay agents `agy-ovl-<h8>-<name>.md`) go to the
  harness user directories;
- the user-wide suite renders to `~/.lotan/user-assets/rendered/` (and user Pi
  bindings merge into `$PI_CODING_AGENT_DIR/settings.json`);
- the repository's adapters (composing `~/.lotan/overlay/` and
  `~/.lotan/overlay/repos/<key>/`) and activated `.pi/settings.json` render to
  `~/.lotan/repos/<hash>/rendered/`;
- `bd init` runs at `~/.lotan/repos/<hash>/tracker/` **only** when the checkout
  has no `.beads/`; otherwise Lotan uses `<checkout>/.beads/`;
- `~/.lotan/repos.json` is touched, and untracked, ignored legacy checkout `.lotan/`,
  `.beads/formulas/{lotan,mol-lotan}-*` and marker-bearing `.agents/` wrappers
  are retired when no run is live.

Init writes no `[server]` table and no `[tracker]` shape: hub opt-ins stay in
`~/.lotan/config.toml` and tracker identity comes from the user config layers
(default `local`) plus `.beads/metadata.json`. Without `--yes` it asks on a
terminal and refuses when stdin is not one.

Setup also probes the host for a sandbox. When a backend is available, init
writes `[worker.sandbox] backend = "auto"` to `~/.lotan/repos/<hash>/config.toml`
if the key is unset (and on Linux, when both `bwrap` and `pasta` are detected,
also writes `network = "isolated"` if `network` is unset). When none is
available, it leaves `backend` unset and prints a warning that workers run
unconfined until you install one. Re-running init does not change an existing
value. The output and JSON carry `sandbox_backend` and `sandbox_warning`. See
[OS sandboxing](#os-sandboxing).

At runtime `lotan worker` in any consumer repository exports
`LOTAN_ASSETS_ROOT` (`~/.lotan/user-assets`), `LOTAN_RENDERED_ROOT`
(`~/.lotan/repos/<hash>/rendered`), `LOTAN_TRACKER_DIR`, `LOTAN_OPENSPEC_ROOT`
(`<checkout>/openspec`) and, only when the tracker is externalized, `BEADS_DIR`,
so the agent finds its assets and tracker outside the checkout (`LOTAN_STEALTH`
was removed). An externalized tracker is writable inside the sandbox
automatically (see [OS sandboxing](#os-sandboxing)).

**What a consumer repository may commit vs what is ignored.** Lotan ships sane
defaults so a consumer repository needs zero committed Lotan files. A repository
*may* optionally commit allowlisted settings in `.agents/lotan.toml`,
`.agents/lifecycle.toml` (for code-coupled settings such as `[ux]` or
`[architecture]`) and `.agents/tiers.toml` (no `[providers.*]`). A committed
`.agents/overlay/` and a committed `.pi/settings.json` are **never read** in a
consumer repository, and a forged `internal/payload/gen/main.go` without a
`tehomio/lotan` remote stays in consumer scope. `lotan verify` reports leftover
committed `.lotan/**`, marker-bearing `.agents/{agents,agy-agents,skills}`,
`.beads/formulas/lotan-*`, `.agents/overlay/`, Lotan keys in `.pi/settings.json`,
non-allowlisted committed keys, misplaced lifecycle tables, legacy user core
files, unmigrated legacy layer files and per-repo overlay formulas.

### Dotfiles backup of `~/.lotan/overlay`

`~/.lotan/overlay/` holds all portable user-level Lotan configuration and
overlays, keyed by `owner/repo` under `repos/<owner>/<repo>/` rather than
machine-specific checkout path hashes:

- `~/.lotan/overlay/config.toml` — portable global settings (for example
  `[usage] auth_keys` and `[tracker]` `shape`, `server_host`, `server_port`)
- `~/.lotan/overlay/{lifecycle,tiers,agy-tiers,blast-radius,overlay}.toml` and
  global `personas/`, `skills/`, `workflows/`, `scripts/`
- `~/.lotan/overlay/repos/<owner>/<repo>/` — per-repository portable settings
  (`config.toml`, `lifecycle.toml`, `tiers.toml`, `agy-tiers.toml`,
  `blast-radius.toml`, `overlay.toml`, `personas/`, `deploy/`, and so on)

Back up `~/.lotan/overlay/` in a private dotfiles repository and **copy** files
into place with directories `0700` and files `0600` (never symlink: Lotan
enforces the private regular-file rule on user layers). In the personal dotfiles
repository, `--personal` (replacing `--personal-pi`) copies `lotan/overlay/`
into `~/.lotan/overlay/` with `0700`/`0600` permissions. Never back up
machine-local files (`~/.lotan/config.toml`, `~/.lotan/repos/<hash>/config.toml`,
runtime state, tokens or rendered outputs) in dotfiles.

For the file-level detail of each step, see
[Installing and checking the asset suite](./scheduler.md#installing-and-checking-the-asset-suite)
and [the payload roots](./scheduler-payload.md#overlays-and-asset-roots).

## Multi-harness workers

`[worker] harnesses` is the ordered, local-only list of agent CLIs this
workstation may launch (non-empty, unique, each of `pi`, `claude`, `codex`,
`agy` or `generic`); the default is `["pi"]`. The scalar `[worker] harness`
stays as a one-element alias: set alone it reads as `harnesses = [harness]`,
set with `harnesses` it must equal `harnesses[0]` (else config load fails with
exit 2), and after load `harness == harnesses[0]`. The top-level `command`,
`research_command` and `acceptance_command` belong to the first harness; every
later harness needs a `[worker.profiles.<name>]` table with its own `command`
(and optionally `research_command` and `acceptance_command`). Profile keys must
be listed harnesses, and `harnesses` and `profiles` are refused in the committed
layer.

```toml
[worker]
harnesses = ["agy", "pi"]
[worker.profiles.agy]
command = ["agy", "acp", "--dangerously-skip-permissions", "--model", "{model}", "{grants}"]
[worker.profiles.pi]
command = ["pi", "--model", "{model}", "{grants}"]
```

Each `[usage] auth_keys` provider needs a harness that can serve it: `agy-gemini`
and `agy-claude` need `agy` listed, and every other provider (including an
enterprise-defined one) needs at least one non-agy harness. Unset `auth_keys`
default to `["anthropic"]`, to `["agy-gemini", "agy-claude"]` when `agy` is the
only harness, and to `["agy-gemini", "anthropic"]` when `agy` leads a longer
list. A positive `[usage.api_budget]` cap with `agy` listed is refused (exit 2):
agy usage cannot be metered, so a hard budget could not be enforced.
`[antigravity] claude_review_order` (local-only, default `["agy", "pi"]`) is the
non-empty, unique subset of `agy` and `pi` that Claude-family reviews try in
order.

| `harness` | Command must start with | Harness-specific flags and mounts |
|---|---|---|
| `pi` | `pi` or a literal absolute path to it | one `--skill <rendered>/.agents/skills/<name>` per rendered skill the worktree does not commit as `.agents/skills/<name>/SKILL.md`; model and effort come from `<rendered>/.pi/settings.json`, else the tier ladder (a consumer's committed `.pi/settings.json` is never read) |
| `claude` | `claude` or a literal absolute path | `--add-dir <rendered>/.claude` when it exists |
| `codex` | `codex` or a literal absolute path | `CODEX_HOME=<rendered>/.codex` when it exists; `-c model=…` and `-c model_reasoning_effort=…` when placeholders resolve |
| `agy` | `agy` or a literal absolute path to it, then `acp`; `--server` is refused | none at load (the agy adapter and sandbox are added separately) |
| `generic` | any literal executable with no `{`/`}` and no `..` element | none |

Command validation is `requireHarnessCommand` in `internal/config/types.go`.
Research panes go through the same check. Non-Pi harnesses resolve `{model}` and
`{effort}` from the layered tier ladder, not from `.pi/settings.json`, and still
enforce the orchestrator floor (`[worker] orchestrator_persona`).

### Enterprise LLM bindings

Tiers are four layers, merged key by key (`internal/tiers/load.go`): core
(`~/.lotan/user-assets/.lotan/adapters/tiers.toml` in consumer/user scope, or
the checkout's `.lotan/adapters/tiers.toml` in `tehomio/lotan`),
`~/.lotan/overlay/tiers.toml`, optional committed `.agents/tiers.toml`, and
`~/.lotan/overlay/repos/<key>/tiers.toml` (`agy-tiers.toml` follows the same
four layers). Each provider is a `[providers.<name>]` table, and a tier binding
refers to it by name. `[providers.*]` is local-only: it is refused in
`.agents/tiers.toml`, in `.lotan/adapters/tiers.toml` whenever the core root is
the repository itself, and by `Parse`. Define providers only in the two user
layers:

```toml
# ~/.lotan/overlay/tiers.toml (trusted, user-global)
[providers.corp-bedrock]
backend = "bedrock"
region = "us-east-1"
auth_env = ["AWS_PROFILE"]   # names copied from the launching environment
```

The two user files, `~/.lotan/overlay/tiers.toml` and
`~/.lotan/overlay/repos/<key>/tiers.toml`, are read only when they are private
regular files: mode `0600`, owned by you, not a symlink and not hard-linked. Any
other mode or ownership fails closed naming the file. Directories below
`~/.lotan` must be `0700` and owned by you; `~/.lotan` and your home directory
must be owned by you and not writable by group or others (`~/.lotan` itself may
be `0755`).

Accepted `backend` values: `anthropic`, `openai`, `google`, `bedrock`, `vertex`,
`azure-openai`, `openai-compat` and `anthropic-compat`. Each backend needs its
fields: `bedrock` needs `region`; `vertex` needs `project` and `region`;
`azure-openai` needs `base_url` and `deployment`; the `-compat` backends need
`base_url`. `base_url` must be `https://`, or `http://` to a loopback host.

What each harness receives from a binding (`internal/harness/adapter.go`):

- `pi`: `ANTHROPIC_BASE_URL`, `OPENAI_BASE_URL`, `AWS_REGION`, the Vertex and
  Azure variables, and `GEMINI_API_KEY` for `google`.
- `claude`: `CLAUDE_CODE_USE_BEDROCK=1` with `AWS_REGION` and `ANTHROPIC_MODEL`
  for `bedrock`; `CLAUDE_CODE_USE_VERTEX=1` with `CLOUD_ML_REGION` and
  `ANTHROPIC_VERTEX_PROJECT_ID` for `vertex`; `ANTHROPIC_BASE_URL` and
  `ANTHROPIC_AUTH_TOKEN` for `anthropic-compat`.
- `codex`: `OPENAI_BASE_URL` and `OPENAI_API_KEY` for `azure-openai` and
  `openai-compat`.

A pairing the harness cannot reach is refused at launch, for example `bedrock`
under `codex`. The `api_key_env` value is copied from the launching environment
into the child's environment and never written to a file.

The provider and tier names a binding uses are checked at config load.
`lotan verify` checks tier model IDs against the harness catalog for the
providers in use, and reports the providers it cannot check as unverified.

### Worker environment precedence

A worker's ambient environment is scrubbed by `[worker.env_policy]` (default `scrub`,
see [Worker environment](./scheduler-configuration-zellij-1.md#worker-environment-workerenv_policy-local-only)).
The environment a pane gets is then built in this order, later entries winning:

1. `[worker] env`, a local-only table;
2. the provider binding's harness variables for the pane's provider
   (`harnessEnv`, from `[providers.*]`), so a tier binding is never clobbered by a
   local `env` key;
3. the consumer asset-root variables (`LOTAN_ASSETS_ROOT`,
   `LOTAN_RENDERED_ROOT`, `LOTAN_TRACKER_DIR`, `LOTAN_OPENSPEC_ROOT`, and
   `BEADS_DIR` when the tracker is externalized), in consumer scope;
4. `LOTAN_TRACKER_IDENTITY`, in every scope: the tracker shape, host and port the
   launcher resolved from the user layers, as `{"shape":"local"}` or
   `{"shape":"server","server_host":"...","server_port":N}` (empty when the identity is
   invalid). A sandbox masks `~/.lotan`, so a pane's `lotan tracker commit` reads this
   instead of the user layers; `config.toml` itself, which may hold `[worker.env]`
   secrets, is never bound into a pane. It is honoured only with `LOTAN_RUN` set and
   `LOTAN_REPO` naming the same repository, and a malformed value is refused as
   `identity-invalid`.
5. `LOTAN_SUBAGENT_CONFIG`, in every scope: the host-resolved `[antigravity]
   claude_review_order` and `[usage] stale_after_seconds`, as
   `{"claude_review_order":[...],"stale_after_seconds":N}`. A sandbox masks `~/.lotan`
   and never re-exposes any `config.toml`, so `lotan subagent run` and
   `lotan subagent mcp` prefer this over local config layers when `LOTAN_RUN` is set,
   `LOTAN_REPO` names the same repository, and neither `--config` nor `LOTAN_CONFIG` is
   set; a malformed value exits `2`.

A `[worker] env` key that matches `[worker.env_policy] deny` is refused at load, naming
`worker.env.<key>` and not its value. Because that refusal happens at load, a local
`env` entry cannot re-introduce a variable the policy denies.

## Layered overlays

An overlay replaces or extends a core skill, workflow, persona, formula or
script without editing the core tree. Overlays are user-level only and compose
in two layers: `~/.lotan/overlay/` and `~/.lotan/overlay/repos/<key>/` (there is
no committed `.agents/overlay/` layer; a committed `.agents/overlay/` is never
read and is reported by `lotan verify`). The overlay walker ignores the reserved
root entries `repos/`, `config.toml`, `lifecycle.toml`, `tiers.toml`,
`agy-tiers.toml` and `blast-radius.toml`. `deploy/` is allowed only in the
per-repository user layer, and per-repository overlay formulas are refused
(global overlay formulas go to `~/.beads/formulas/`). Each layer has an
`overlay.toml` whose entries are keyed by kind (`[skills.<name>]`,
`[workflows.<name>]`, `[personas.<name>]`, `[formulas.<name>]`,
`[scripts.<name>]`) and whose bodies sit beside it (`skills/<name>.md`,
`personas/<name>.md`, and so on).

| `mode` | Kinds | Behaviour |
|---|---|---|
| `add` (default) | all | Declares a new asset. Refused as `shadowing` when core or an earlier layer already renders that destination. |
| `append` | skills, workflows, personas | Adds a body after the target's. The target must exist in core or an earlier layer, else `missing-target`. Several layers may append, in order. |
| `override` | skills, workflows, personas, formulas | Replaces the target's body from the winning layer. Also needs an existing target. |

`scripts` accept `add` only. An `append` or `override` entry may set `mode` and,
for a persona, `exclude_tools`, and nothing else. A composed persona keeps its
generated frontmatter and `## Context brief`, then inlines the composed body.

Core personas with `role = "review"` in `adapter.toml` are read-only seats. No
overlay in any layer, trusted or not, may drop `edit` or `write` from their
`exclude_tools`. The authoritative table and render rules are in
[Overlay layers and modes](./agent-tooling.md#overlay-layers-and-modes).

Example: append a team checklist to the core senior reviewer from the user-global
layer:

```toml
# ~/.lotan/overlay/overlay.toml
[personas.review-senior-engineer]
mode = "append"
```

```markdown
<!-- ~/.lotan/overlay/personas/review-senior-engineer.md -->
Team checklist: every migration has a rollback step; secrets never appear in logs.
```

## Review stances and lifecycle hooks

`lifecycle.toml` controls how a run is reviewed and which gates it passes
through. Its layers resolve in this order (`internal/lifecycleconfig`): core
(`.lotan/adapters/lifecycle.toml` under `~/.lotan/user-assets/` in consumer/user
scope, or the checkout in `tehomio/lotan`), then
`~/.lotan/overlay/lifecycle.toml`, then optional committed
`.agents/lifecycle.toml`, then `~/.lotan/overlay/repos/<key>/lifecycle.toml`,
then the bead's `gate:*` and `handoff:*` labels. A `renovate-fix` bead is never
claimed under a merge: with no `gate:*` label the scheduler claims it as
`gate:ready-pr`, and one labelled `gate:merged-pr` is refused at claim (local
and hub-lease runs alike). `deploy_adapter` is local-only
in user lifecycle layers (`"deploy"`, or the legacy alias
`".agents/overlay/deploy"` with a warning; resolves to `<RepoLayerDir>/deploy`,
which must be a directory; warned and ignored if committed). The two user files
must be `0600`, owned by you, and not symlinks or hard links; otherwise
resolution fails closed naming the file. The
directories above them follow the same rule as the tier files: every directory below
`~/.lotan` must be `0700` and owned by you, and `~/.lotan` and your home directory
must not be writable by group or others.

A committed `.agents/lifecycle.toml` is tighten-only against the user-global file
(`~/.lotan/overlay/lifecycle.toml`). It cannot weaken `terminal_gate.default`
(order: `commit` > `draft-pr` > `ready-pr` > `merged-pr`), re-admit a token that
`~/.lotan/overlay/lifecycle.toml`'s `terminal_gate.allowed` excludes, weaken
`review.stance` (`regulated` > `enterprise` > `pragmatic`), or lower
`review.rounds`. When it attempts one, the value stays at the user-global setting and
its source reads `global`. A stricter committed value still applies. The
per-repository user layer (`~/.lotan/overlay/repos/<key>/lifecycle.toml`) keeps full
override power.

Command-mode release is local-only. `release.command` and `release.mode = "command"`
are refused in `.agents/lifecycle.toml` and in a repo-backed
`.lotan/adapters/lifecycle.toml`, and `"command"` in `release.allowed` is refused in
`.agents/lifecycle.toml`. The command must come from
`~/.lotan/overlay/lifecycle.toml` or `~/.lotan/overlay/repos/<key>/lifecycle.toml`.
At closeout it runs as `sh -c` with the worker environment policy applied
(`[worker.env_policy]`, default `scrub`), plus the five `LOTAN_*` probe variables,
so ambient credentials such as `AWS_SECRET_ACCESS_KEY` are not inherited.

Server-side Release Please automation is also trusted-only: per-repository
release policy (`mode`, `workflow_name`, `release_pr_merge`, `allow_no_checks`,
`merge_method`, `timeout_minutes`, and `[repos."<id>".release.components]`
`allow`/`deny`/`release_pr_merge`) lives exclusively in `lotan-server`'s
`--supervisor-config` under `[repos."<id>".release]` (defaulting fail-closed to
`release_pr_merge = "human"` and `allow_no_checks = false`), never in committed
repository config. See
[Release Please PR lifecycle manager](./scheduler-web.md#release-please-pr-lifecycle-manager)
for `[release_prs]` cadence, `hub_release_prs` persistence, `GET /api/v1/release-prs`,
`release-prs` SSE, `release-pr-merge` approvals, and the Hub UI panels.

```toml
[review]
stance = "enterprise"      # pragmatic (default) | enterprise | regulated
rounds = 2                 # 1..5; default 1
extra_personas = ["sdet"]   # persona names, unioned across layers

[[hooks.pre_intake]]
kind = "ask"
prompt = "Create or link the external ticket (enter PROJ-123 or 'skip')"
options = ["skip"]

[[hooks.pre_pr]]
kind = "command"
command = "mise run lint:affected"   # a string, run in the sandboxed worktree
timeout_seconds = 600                # default 300
```

- **Stance.** `pragmatic` keeps the high-signal blocking rules. `enterprise`
  adds blocking on missing authorization or input validation, backward-incompatible
  public API or schema changes, swallowed errors and missing observability on
  critical paths. `regulated` adds PII or secrets in logs, missing audit trail on
  mutations, unpinned dependencies and missing rollback. The stance and rounds
  come from the highest-precedence layer that sets them, subject to the committed
  tighten-only rule above.
- **Hooks** run at `pre_intake`, `pre_review`, `pre_pr` and `pre_merge`, and
  append across layers in order. Kinds: `command` (runs inside the sandboxed
  worktree, never in the scheduler), `skill`, `persona` (spawned) and `ask` (a
  `lotan ask` question). `required` defaults to `true`, so a failed required
  hook blocks its stage. `ask` hooks are exempt from the single-fork-question cap
  by default; other kinds are not.
- **Terminal gate.** `terminal_gate.default` is one of `commit`, `draft-pr`,
  `ready-pr` or `merged-pr` (default `merged-pr`). The worker's `{grants}`
  sentence follows it: `merged-pr` keeps the historical sentence byte for byte under the default `squash`
  `[git] merge_strategy` (any other strategy appends the merge method to it);
  `ready-pr` authorizes marking the PR ready and forbids merging; `draft-pr`
  allows only a draft PR; `commit` allows only pushes to the branch. Both forbid
  merging. `reap.require_pr_merged` then checks the completion condition that
  matches the gate.
- **`ready_for_review`** under `terminal_gate` sets `required_checks` (`"all"` or
  a list of workflow names), `reviewers`, `teams` and `labels`, applied when the
  PR is marked ready.

## Forge review loop

The forge is GitHub or GitHub Enterprise Server behind `internal/forge.Forge`.
`[forge] type` accepts only `github`. The adapter runs `gh` with the repository
named as the host it was given, and:

- sets `GH_HOST` from the local-only `[forge] host` when it is set, so GHES is reached without
  changing the release updater, which stays on `github.com/tehomio/lotan`;
- reads the token named by the local-only `[forge] token_env` into `GH_TOKEN` and
  `GH_ENTERPRISE_TOKEN`, so the secret never sits in a committed file;
- judges CI only on `required_checks` when that is a named list.

```toml
# ~/.lotan/repos/<key>/config.toml (home-local)
[forge]
host = "github.corp.internal"
token_env = "CORP_GH_TOKEN"

[forge.review_loop]
mode = "ask"               # auto (default) | ask | manual
max_rounds = 2             # default 3
ignore_authors = ["dependabot[bot]"]
require_reviewer_allowlist = []   # when non-empty, only these logins are acted on
```

On each tick the scheduler checks open PRs of active, non-research runs. It acts
on comments that are unresolved, newer than the run's cursor, not from an
`ignore_authors` login, and (when the allowlist is set) from a listed login.

- **Untrusted input.** Comment text is never placed on a command line or in the
  journal. It is control-scrubbed, capped at 8 KiB, wrapped in
  `<untrusted-pr-review-feedback>` markers and written to
  `<runDir>/review-feedback-<round>.json` (`0600`). The pane is told only the
  path.
- `manual` journals `run.pr_feedback_seen` and dispatches nothing.
- `ask` asks through `lotan ask` with the options `address` and `ignore`, and
  dispatches only on `address`.
- `auto` briefs the live pane (or waits for revive) and journals
  `run.pr_feedback_dispatched`, which counts a round.
- When new feedback arrives after `max_rounds` rounds, `auto` and `ask` record it
  and exhaust the run with `review-loop-exhausted`, which parks it `needs-human`.

Epic pull requests use the same forge, and their branch follows
`[worktree] epic_branch_template` (default `epic/{id}`; `{id}` and `{slug}`
are the placeholders, validated as a git ref). Imports from GitHub Issues are
covered in [Importing tickets](./scheduler-import.md).

Corporate git policy is `[git]`: `merge_strategy` (`squash` | `merge` | `rebase`),
`commit_signing` (`auto` | `off` | `human-handoff`), `signoff` (`-s` on commits),
`co_authored_by` (`omit` | `include` | a custom trailer). These reach the worker as
`LOTAN_GIT_*`. With `off` or `human-handoff` the worker also sets
`GIT_CONFIG_PARAMETERS='commit.gpgsign=false'`, so an unattended commit never
waits on a hardware-key prompt. `[git] pr_title_template` is validated but no code
reads it yet.

## API spend caps and 429 backoff

Caps are active only when `[usage] mode = "api"` and at least one cap is above
zero. Subscription mode builds no spend machinery.

```toml
# ~/.lotan/config.toml (local only)
[usage]
mode = "api"

[usage.api_budget]
max_usd_per_run = 5.0
max_usd_per_day = 20.0
max_tokens_per_run = 0       # 0 turns a cap off
max_tokens_per_day = 0
warn_ratio = 0.80            # default
backoff_base_seconds = 30    # default
backoff_max_seconds = 600    # default
```

- **Daily caps hold admission.** When today's spend (active runs plus the UTC
  day's archived runs) reaches `max_usd_per_day` or `max_tokens_per_day`, no new
  pane is spawned.
- **Per-run caps park.** A run whose spend exceeds `max_usd_per_run` or
  `max_tokens_per_run` is exhausted with `api-budget-exceeded`, parked for a
  person, and `budget.exceeded` is journaled.
- **Warning.** At `warn_ratio` of a cap, `budget.warn` is journaled once per run
  (it survives restarts) and a `budget_warn` notification is sent.
- **Unpriced models.** A model with no price row makes its USD spend a lower
  bound: USD caps still compare against that bound, a one-time warning names the
  model, and the token caps remain the hard ceiling.
- **429 backoff.** A worker exit classified as rate-limited (HTTP 429) starts or
  extends a per-provider window of `min(base × 2^(n−1), max)`, less up to 20 %
  jitter. Spawns and revives on that provider wait until it clears, and a clean
  completion resets it. The state lives in `<stateDir>/budget/api-backoff.json`,
  and `usage.api_backoff` is journaled.

Prices come from the embedded table overlaid by `~/.lotan/prices.toml` and
`~/.lotan/repos/<key>/prices.toml`. A row replaces the embedded row with the
same `(provider, model)`; a new pair is added, which is how Bedrock, Vertex,
Azure or proxy model IDs are priced. An override file needs no version or
currency, and a non-USD currency is refused.

```toml
# ~/.lotan/prices.toml
[[price]]
provider = "corp-bedrock"
model = "anthropic.claude-sonnet-5-5-v1:0"
input = 3.0      # USD per million tokens
output = 15.0
cache_read = 0.30
cache_write = 3.75
```

An unreadable override is reported and the embedded table is used, so a typo
cannot stop the fleet.

## OS sandboxing

`[worker.sandbox]` (local-only) wraps the agent in an OS sandbox. The detailed
table is in [OS sandbox](./scheduler-configuration-zellij-1.md#os-sandbox-workersandbox-local-only).

```toml
# ~/.lotan/repos/<key>/config.toml
[worker.sandbox]
backend = "auto"          # none (default) | auto | sandbox-exec | bwrap | command
network = "none"          # full (default) | isolated | none | proxy-only
allow_host_ports = []     # local-only TCP ports (1..65535) forwarded into network = "isolated"
proxy = "http://proxy.corp.example:3128"   # upstream for network = "proxy-only"
extra_rw_paths = ["~/shared-assets"]    # a directory outside ~/.lotan the agent writes (consumer externalized tracker and OpenSpec roots are exposed automatically)
allow_credential_paths = []                # masked credentials to re-expose read-only
```

- `auto` selects `sandbox-exec` on macOS and `bwrap` on Linux. The sandbox
  confines writes to the worktree, the Git common dir, the run state directory,
  the temp dir and `extra_rw_paths`. It denies `~/.shachar` and `~/.lotan` by
  default, keeping only the run's own directories, and masks credentials,
  history and other harnesses' auth.
- `network = "isolated"` uses `pasta` + `bwrap` on Linux with automatic
  loopback DNS forwarding whenever host `/etc/resolv.conf` names a loopback
  nameserver (IPv4 or IPv6, e.g. `systemd-resolved` at `127.0.0.53`,
  `127.0.0.1`, `::1`); macOS `sandbox-exec` fails
  closed. `allow_host_ports` (local-only, TCP `1..65535`, default `[]`) forwards
  specific host-loopback ports into the isolated namespace, and is refused in a
  committed `.agents/lotan.toml` or if targeting the local `lotan-server` port.
  A loopback `[tracker] server_port` (`shape = "server"` with loopback
  `server_host`) is forwarded automatically unless it matches the local
  `lotan-server` port.
- `network = "proxy-only"` works on both backends. The agent reaches only a
  local relay to the upstream `proxy`, or `HTTPS_PROXY`/`HTTP_PROXY` when
  `proxy` is unset. It fails closed without an upstream, or when the upstream
  targets `shachar-server`.
- `proxy` and `allow_credential_paths` are local-only. A committed
  `.agents/scheduler.toml` that sets either is refused. `allow_credential_paths`
  re-exposes a masked credential read-only, and it refuses `~`, the Shachar or
  Lotan home directories, `server.token`, a custom `token_file` and the hub admin and
  supervisor token files (`[server] admin_token_file` and `supervisor_token_file`, or their
  `$LOTAN_HUB_ADMIN_TOKEN_FILE` and `$LOTAN_HUB_SUPERVISOR_TOKEN_FILE` values).
- `.git` metadata (hooks, config, info, modules, `config.worktree`, and a linked
  worktree's `.git` file) is read-only inside the sandbox. Under `bwrap`, a
  protected path that does not exist yet is not created on the host, so it is
  not protected there. Seatbelt denies it.
- On Linux, `bwrap` runs the agent in fresh PID, IPC and UTS namespaces, in a
  new session. See the configuration reference for details.
- It fails closed. A requested backend whose binary is missing, an `auto` on an
  unsupported OS, or a `proxy-only` network with no usable upstream stops the
  agent from starting. It never runs unsandboxed by accident.
- `worker.sandbox` is journaled before the agent starts and does not count as the
  agent's first report, so a sandboxed pane still gets the first-report grace.
- `lotan verify` (source and consumer scopes) checks the configured sandbox. A
  configured backend that fails host validation is a fatal finding (missing
  binary, unsupported OS, an unusable `proxy-only` upstream, or a forbidden
  `allow_credential_paths` entry), exit `1`. The source repository
  (`tehomio/lotan`) with `backend` unset or `none` is not checked. Any
  configured non-`none` backend is validated in every scope. A consumer
  repository with `backend` unset or `none` gets a non-fatal
  `warning [sandbox]`.
- `lotan loop`, `serve` and `attach` print one stderr warning when a consumer
  repository runs with no sandbox (`backend` unset or `none`). The source
  repository and sandboxed repositories stay silent.
- **Worker run-directory Vault probe IPC.** In hub-worker mode (`$LOTAN_HUB_LEASE`),
  sandboxed worker panes never gain network access to `lotan-server` and never
  see hub or Vault tokens. Instead, `lotan vault probe` writes an atomic `0600`
  request file (`vault-probe-req-<id>.json`, max 16 KiB) inside its own
  `StateRunDir`; the host `lotan loop` verifies `lease_id` matches the run
  directory's held lease (refusing mismatches locally without contacting the
  hub), stamps `fencing_token`, relays `VaultProbeRequest` over
  `HubService.Connect`, and writes `vault-probe-resp-<id>.json` atomically.
  Leftover files are removed after delivery and cleaned up on archival via
  `RemoveRunVaultFiles`. `lotan vault probe` requires `$LOTAN_HUB_LEASE` (exit
  `1` outside a hub-leased run), emits zero secret values, and refuses
  non-probe subcommands such as `lotan vault seed` with exit `2`.

## Notifications

`[notifications]` (local-only) tells the operator when a run needs them. Nothing
is sent until a channel is configured.

```toml
# ~/.lotan/config.toml
[notifications]
events = ["ask", "pr_ready", "parked", "budget_warn", "budget_exceeded"]   # the default
desktop = true                          # osascript on macOS, notify-send on Linux
webhook_url_env = "LOTAN_SLACK_WEBHOOK"   # preferred over webhook_url
webhook_format = "slack"                # slack | teams | json (lotan.notify/v1)
command = []                            # optional argv; gets the JSON on stdin
```

The events are emitted by `lotan ask` (`ask`), the PR-ready transition
(`pr_ready`), the park path (`parked`) and the budget brake (`budget_warn`,
`budget_exceeded`). A webhook URL must be `https://` (or loopback `http://`). It
is sent without redirects, through the shared proxy and CA settings. Each send is
bounded at 5 seconds and never fatal: a failure prints at most one sanitized line,
without the URL, and never fails `ask` or a tick.

## Supervisor plugins

The supervisor's optional workflows are plugins. Nine built-in plugins each own a
local-only `[supervisor.<name>]` table, and any number of custom plugins live under
`[supervisor.plugins.<name>]`. Every plugin defaults to `enabled = false`, so an
unconfigured repository runs none of them. Plugins are agent-executed: lotan runs no
plugin itself, and a supervisor loads a plugin's skill only when
`lotan supervisor plugins --json` reports `active: true`.

| Table | CLI verb | Skill | Reference |
| --- | --- | --- | --- |
| `[supervisor.alerts]` | `alerts` | `lotan-supervisor-alerts.md` | [Supervisor alert watch](#supervisor-alert-watch) |
| `[supervisor.renovate]` | `renovate` | `lotan-supervisor-renovate.md` | [Supervisor Renovate watch](#supervisor-renovate-watch) |
| `[supervisor.closeout]` | `closeout` | `lotan-supervisor-closeout.md` | below |
| `[supervisor.deploy]` | `deploy` | `lotan-supervisor-deploy.md` | below |
| `[supervisor.defects]` | `defects` | `lotan-supervisor-defects.md` | [Supervisor defects flow](#supervisor-defects-flow) |
| `[supervisor.self_release]` | `self-release` | `lotan-supervisor-self-release.md` | below |
| `[supervisor.unblock]` | `unblock` | `lotan-supervisor-unblock.md` | below |
| `[supervisor.vault]` | `vault` | `lotan-supervisor-vault.md` | below |
| `[supervisor.host_hygiene]` | `host-hygiene` | `lotan-supervisor-host-hygiene.md` | below |
| `[supervisor.security]` | `security` | `lotan-supervisor-security.md` | below |

```toml
# ~/.lotan/config.toml  (or ~/.lotan/repos/<key>/config.toml to override one repo)
[supervisor.closeout]
enabled = false
max_rebase_rounds = 3             # 1..10
max_fix_rounds = 3                # 0..10
auto_close_research_epics = true
release_please_wait_minutes = 5   # 1..30; counted from the first sight of the PR's current head (sev2 until 30m hang ceiling)

[supervisor.deploy]
enabled = false
require_approval = true
persona = "release-mechanic"      # ^[a-z0-9][a-z0-9-]{0,63}$

[supervisor.self_release]
enabled = false
source_repo = ""                  # "" = the repository when it contains cmd/lotan
tag_prefix = "v"
require_approval = false

[supervisor.unblock]
enabled = false
poll_interval_seconds = 300       # 60..3600
max_auto_clears_per_run = 2       # 1..5
stall_minutes = 15                # 5..120
max_branch_resets = 1             # 0..3
auto_admit_blockers = true         # never a no-auto blocker; see Blocker admission
transient_patterns = ["429", "rate limit", "rate-limit", "timeout", "temporary failure in name resolution", "no such host", "502", "503", "504", "already merged"]

[supervisor.vault]
enabled = false
address = ""                      # "" = VAULT_ADDR; https, or loopback http; never a token
token_file = ""                   # "" = VAULT_TOKEN, then ~/.vault-token; a path, "~/" expanded
renew_interval_minutes = 10       # 1..1440
escalate_interactive_auth = true

[supervisor.host_hygiene]
enabled = false
tmp_dir = "/tmp"
prune_percent = 70                # 1..99
alert_percent = 80                # 1..99, at least prune_percent
min_age_minutes = 120             # 1..10080

[supervisor.defects]
enabled = false
poll_interval = "1m"              # 15s..1h
retention_days = 90               # 7..365
drain_mode = "auto"               # auto | ask | bead-only
# max_drain_priority = 1          # 0..4; unset = every priority auto-drains
max_open_defects_per_repo = 5     # 1..20
max_daily_auto_prs_per_repo = 3   # 1..10
storm_window = "5m"               # 1m..1h
storm_threshold = 10              # 3..100 distinct fingerprints
storm_cooldown = "30m"            # 5m..24h
max_fix_attempts = 2              # 1..5
recurrence_window = "168h"        # 1h..720h
inbound_revert_poll = true

[supervisor.security]
enabled = false
poll_interval_minutes = 60        # 5..1440
poll_github = true                # Dependabot + Secret Scanning; 403/404 skipped silently
min_severity = "high"             # critical, high, medium or low
max_open_beads = 3                # 1..20 open security-cve beads per repository
merge_method = "squash"           # squash, merge or rebase for a fast-tracked fix PR
audit_enabled = false             # periodic review-appsec audit bead
audit_interval_days = 7           # 1..90
```

`[supervisor.security]` drives the `security` flow: it stores GitHub alerts as
zero-echo findings in `~/.lotan/repos/<key>/security.sqlite`, fast-tracks a green
non-major Renovate/Dependabot PR that fixes an open CVE at or above `min_severity`
(pinned to its head SHA), files a deduplicated P1 `security-cve` bead otherwise
(`needs-human` and never drained when the fix touches `never_unattended`), files a P0
`security-secret-leak` `needs-human` bead per leaked credential (never drained, no
deploy hold) with an urgent wake, and, with `audit_enabled`, one P2 `security-audit`
bead per interval over the default branch's `[security_trigger]` paths. Credential
rotation never runs standalone: rotation rules live only in `lotan-server`'s
`--supervisor-config`.

Validation refuses, naming the dotted key and never the value, any value outside the
ranges above; a `[supervisor.vault]` `address` that is not an `https://` (or loopback
`http://`) URL with a host and no user info; a `token_file` that is empty-after-trim,
carries control characters or uses `~user`; a `tmp_dir` that is neither absolute nor `~/...`; a `source_repo` or
skill path with `~user` or control characters; a `tag_prefix` that is not a valid git
ref prefix; and any unknown key under `[supervisor.<name>]`.

In hub mode, `lotan supervisor vault status|probe|seed` (`--hub-repo`, `--json`)
and `lotan supervisor deploy run --preflight-secret ... [--preflight-auto-seed]`
call `lotan-server`'s `/api/v1/repos/{repoId}/vault/*` and `/deploy` endpoints
without touching local `vault` binaries or token files and with zero secret
echo, while bare `lotan supervisor vault [--json]` keeps its local
`lotan.supervisor.vault/v1` plugin output. Hub-leased worker panes use
`lotan vault probe --json`, which reports a stable `reason` field on refusals
(`not-configured`, `path-not-allowed`, `unavailable`, `refused`, `invalid`,
`unsupported`). See
[Hub-mediated Vault pre-flight, mechanical seeding, and worker probes](./scheduler-web.md#hub-mediated-vault-pre-flight-mechanical-seeding-and-worker-probes)
for KV-v2/expiry/seeding semantics, emergency pre-flight bypass during a Vault
outage, and `0.27.2` rollback config compatibility.

**Deterministic flows.** `lotan supervisor run` also runs eight Go flows (`closeout`,
`renovate`, `unblock`, `self_release`, `alerts`, `deploy`, `defects`, `security`) for the plugins that are
enabled: periodic ones on their cadence, and only an exception that needs judgment
wakes the model with a `lotan.supervisor.wake/v1` envelope. Flow settings are read once
when `supervisor run` starts. `self_release` has no cadence: `lotan supervisor
self-release run [--json]` (or the Hub control action) runs it once, fails closed on a
`RELEASE_HOLD` at `origin/main` (exit `2`, `release-hold-active`, no tag cut), and exits
`0` when the release is installed. `lotan supervisor unblock [--json]` is read-only.
Actions on loops go through the Hub relay for a repository with a Hub client and
through the local loop otherwise. Every flow runs on a production adapter, and an
enabled custom plugin with a `command` also runs it as a flow; `require_approval = true`
on `self_release` and the `deploy` approvals share one durable approval store in
`runtime-state.json`. A Hub, GitHub or tracker outage fails only the affected tick.

**Trust boundary.** Plugin tables are local-only, like `[supervisor.alerts]`. A
committed `.agents/lotan.toml` that sets any `[supervisor.<name>]` or
`[supervisor.plugins.<name>]` key, including a table, a dotted key or a nested
`config` key, is refused before decode with exit code `2`, naming the key and the
local layer. A local file must be private: `~/.lotan/config.toml` must be a regular,
owner-owned, `0600` file and not a symlink, or it is refused without its bytes being
decoded.

**Layering.** `~/.lotan/config.toml` is overridden by the per-repository
`~/.lotan/repos/<key>/config.toml`, which sets only the keys it names; every other
field keeps its global value. Outside a repository, `lotan supervisor <verb>` reads
the user-global file alone.

### Supervisor defects flow

`[supervisor.defects]` (plugin `defects`, schema `lotan.supervisor.defects/v1`) runs
the deterministic escaped-defect flow. `lotan supervisor defects [--json]` prints its
effective settings and, inside a repository, the standalone store path
`~/.lotan/repos/<key>/defects.sqlite` (read-only: nothing is created). Under
`lotan supervisor run` the flow opens that store, with the same migration v11 tables
`lotan-server` uses, the first time an enabled repository ticks.

Every event is a sanitized `lotan.defect.event/v1` (secret and PII redaction and
control scrubbing happen at ingest). The flow records it, deduplicates it by
fingerprint and files one forward-fix bead per defect: type `bug`, priority from the
severity (`p0` → `0`), labels `defect`, `defect:repro-required` and
`defect-fp:<fp>`, the `lotan.defect.evidence/v1` bundle inside
`<untrusted-flow-data>` delimiters as its description, and `metadata.defect_id`.
When the defect's deploy maps to an epic (its soak's deploy bead, an approval
attestation naming the commit, or the merge commit's bead ids, each confirmed with
`bd`), the bead also carries a non-blocking `caused-by` edge to that epic and
`metadata.defect_origin`. A deploy that maps to none falls back to `origin_commit`
plus the `legacy-unattributed` label (see
[Originating-epic attribution](./scheduler-defects-qa.md#originating-epic-attribution)). `drain_mode = "auto"` admits the bead to a drain, `"ask"`
wakes the model to ask the operator, `"bead-only"` only files it; a defect less urgent
than `max_drain_priority` is filed bead-only.

Four breakers gate every drain:

- **Soak collapse and rollback.** An event inside an active `soaking` deploy window
  (matching its `deploy_sha` when it names one) collapses onto that deploy's single
  regression defect and counts against the soak's error threshold. At the threshold
  the flow rolls the runtime back to the soak's `previous_sha` through the trusted
  rollback capability (`lotan-server` wires it; standalone mode has none and wakes
  `defect-soak-breach` instead). A successful rollback wakes `defect-soak-rolled-back`;
  a failed one marks the soak `rollback_failed`, halts every autonomous action for the
  repository and wakes `defect-rollback-failed`. Lotan never reverts commits on `main`.
- **Storm pause.** `storm_threshold` distinct fingerprints within `storm_window`
  pause new drains, wake `defect-storm-paused` once, and resume after `storm_cooldown`
  or an operator resume. Held defects drain, most urgent first, once the pause lifts.
- **Caps.** At `max_open_defects_per_repo` remediating defects or
  `max_daily_auto_prs_per_repo` automatic drains today (UTC), new drains wait and the
  flow keeps reporting `defect-cap-reached` while one waits.
- **Oscillation.** A fingerprint that fires again within `recurrence_window` after its
  fix deployed, or that reached `max_fix_attempts`, is marked `oscillating`, wakes
  `defect-oscillation` (needs a human) and is never drained again autonomously. A
  recurrence outside the window reopens the defect.

Each tick also prunes events and resolved defects older than `retention_days`,
promotes a soak past its window to `healthy`, moves a defect whose bead closed to
`fixed`, onto the deploy that ships the fix (`soaking`), and to `resolved` once that
deploy is healthy (immediately when the repository has no deploy soaks), waking
`defect-retro-due` for the read-only escape retro. With `inbound_revert_poll` the tick
reads revert commits that reached the checkout's `HEAD` since the previous tick (the
first tick only records where to start) as `git-revert` defects whose origin commit is
the reverted one.

### Custom plugins

`[supervisor.plugins.<name>]` defines an operator plugin whose workflow lives in a
markdown skill file.

```toml
[supervisor.plugins.backups]
enabled = false                       # default false
skill = "~/skills/backups.md"         # required when enabled; must end in .md
when = "each 10m cycle"               # optional trigger summary
notes = "verify backup freshness"     # optional operator notes
command = ["/usr/local/bin/check-backups", "--quick"]  # optional hook argv, no shell
interval_seconds = 300                # 0 (default) or 60..86400
config = { bucket = "prod" }          # freeform table, read by the skill
```

- **Name:** `^[a-z0-9][a-z0-9._-]{0,63}$`. It may not collide with a built-in name or
  verb (`alerts`, `renovate`, `closeout`, `deploy`, `defects`, `security`,
  `self_release`, `self-release`, `vault`, `host_hygiene`, `host-hygiene`), nor
  with `plugins` or `heartbeat`.
- **Skill:** `~` expands to the home directory; a relative path resolves against the
  repository root. The path must not carry control characters or `~user`, and it must
  be a regular file. Enabled skills are fingerprinted, so editing one soft-refreshes
  running supervisors; disabled ones are ignored.
- **`when` and `notes`:** no control characters, at most 1024 bytes each. They appear
  in `lotan supervisor plugins --json` only. Briefs carry none of their text.
- **`command` and `interval_seconds`:** `command` is an argv whose words are non-empty
  and free of control characters; `interval_seconds` is `0` (the default cadence
  applies when `command` is set) or `60..86400`. Both appear in
  `lotan supervisor plugins --json` (omitted when unset) and in `lotan config --json`.
  Like every `[supervisor.plugins.<name>]` key they are local-only: a committed
  `.agents/lotan.toml` that sets either is refused before decode (exit `2`).
- **Layering:** a per-repository file merges by name. It can set `enabled = true`
  on a plugin defined globally and keep its `skill`; its `config` table merges key by
  key, so an untouched global key survives.
- A custom plugin is `active` when it is enabled and has a `skill`.

### Agent-army performance review cadence (opt-in)

Operators can opt in to a **weekly (every 7 days)** and **post-minor-release**
review using the existing `[supervisor.plugins.<name>]` custom-plugin surface —
no new configuration keys or hub services are required. Because `skill` points
at the strictly read-only `lotan-agent-army-performance-review` skill
(`.lotan/skills/lotan-agent-army-performance-review.md`, hidden from model
invocation), the supervisor itself runs the read-only review on each plugin wake
(and at startup) and emits recommendations without mutating state:

```toml
# ~/.lotan/config.toml (local-only; opt-in)
[supervisor.plugins.performance_review]
enabled = true
skill = "~/.lotan/user-assets/.lotan/skills/lotan-agent-army-performance-review.md"
when = "weekly (every 7d) and after each minor release"
notes = "read-only monitoring & operator-load audit; apply tuning thresholds as recommendations only"
command = ["python3", "/home/<user>/.lotan/user-assets/.lotan/scripts/perf_review_cadence.py"]
interval_seconds = 86400
```

- `command` is executed directly without a shell and does not expand `~` (only
  `skill` expands `~`); inside a `tehomio/lotan` checkout,
  `["python3", ".lotan/scripts/perf_review_cadence.py"]` also works because the
  hook runs in `RepoRoot`. Operators can alternatively run the same script from
  `cron` or a `systemd --user` timer.
- **Read-only check & acknowledgement.** In default mode,
  `perf_review_cadence.py` is strictly read-only: it checks `lotan --version`
  (comparing `major.minor`) and an optional local state file
  (`~/.lotan/supervisor/perf-review-last.json`, overridable via `--state-file`),
  exiting `0` quietly when up to date and exiting `1` when `>= 7` days have
  elapsed or a new minor release is running. Under
  `[supervisor.plugins.performance_review]`, that non-zero wake triggers the
  supervisor to run the read-only review skill (and standalone `cron` or
  `systemd --user` timers receive a reminder pointing to
  `/skill:lotan-agent-army-performance-review`). After reviewing the report, the
  operator acknowledges it separately with
  `python3 <path>/perf_review_cadence.py --record` (never invoked by the
  read-only skill itself).
- **Mechanical tuning thresholds (recommendations only).** Every review
  evaluates three deterministic thresholds against live telemetry and reports
  them as `triggered`, `clear`, or `n/a` without mutating beads, escalations,
  approvals, or configuration:
  1. **Rubber-stamp card consolidation:** `>= 10` approvals and `0%` rejections
     over 14 days for a card class or flow → recommend collapsing multi-step
     approval cards or raising autonomy.
  2. **Noisy `sev1` demotion:** `> 50%` false-positive or self-resolving rate
     on `sev1` escalations for a flow/kind → recommend demoting that alert/wake
     class out of `sev1`.
  3. **Dead-monitor detection:** `> 7` days shipped in the running version with
     `0` data points (`hasData: false`, `runs: 0`, `HTTP 501`, or 0 events) →
     recommend enabling/wiring (citing any open enablement bead) or retiring.

## Supervisor alert watch

`[supervisor.alerts]` (local-only) lets a `lotan-supervisor` session poll alert
sources (Discord, Datadog, Slack or a custom feed) and file what it finds. It is
off by default and nothing is polled until `enabled = true` and at least one
enabled source exists. `lotan supervisor alerts --json` prints the effective,
resolved configuration (`lotan.supervisor.alerts/v1`). A source with an `oidc`
table projects it as non-secret settings only: the env var **names** in
`client_id_env` and `client_secret_env` (values are never read or printed), and
`scopes` as an array (`[]` when unset). Sources without `oidc` omit the key.

Trust boundary: the table is **local-only**. A committed `.agents/lotan.toml`
(or legacy `.agents/scheduler.toml`) that defines any `[supervisor]` key, including
a source, is refused before decode (exit `2`), naming the key and the local layer
without echoing its value. A source names an MCP server, a command or an endpoint on
the operator's own machine, so it lives in `~/.lotan/config.toml` or
`~/.lotan/repos/<key>/config.toml`. An `http` endpoint must be `https://` (or
loopback `http://`) with a host and no user info. A source's credential is an
environment variable name in `credential_env`; the secret itself is never stored
in the config. Alternatively `credential_file` names a file; `credential_env`,
`credential_file` and `oidc` are mutually exclusive. A `*_file` secret is read through
symlinks (up to 4 KiB, surrounding whitespace trimmed) on every poll or token mint, so a
mounted Secret rotation applies without a restart; an unreadable, empty or oversized file
fails the poll closed and errors never echo the path or contents.
`noise_rewake_occurrences` and `noise_rewake_cooldown_minutes` set how many firings of an
alert with an open bead, and the minimum minutes since its last wake, precede an
`alert-recurring-noise` re-wake. `quiet_clear_minutes` (default 360, `1..10080`) is how long a
non-critical alert may stay quiet, with no new firing message, before `AlertsFlow` reports its
cause gone and its escalation closes by itself; a `resolved` message closes it at once. An alert
whose provider severity pages (`critical`, `emergency`, `alert`, `fatal`, `disaster`, `page`,
`p1`, `sev1`), or that carries no severity at all, never clears by being quiet: it closes only on a
`resolved` message or when its bead closes. A quiet clear is reported as
`quiet:alert:<source>|<key>` (`supervisorflows.QuietCleared`): it closes the alert's non-sev1
escalations only, never a sev1 (for example one the supervisor marked `at_risk` redundancy), since
silence is not a fix; the operator's answer to that open sev1 is kept, so it does not
return as a fresh card.
Every alert wake carries `facts.cause` (`alert:<source>|<key>`), `alert_severity` and
`alert_state`. An alert wake that names a storage or backup fault carries `at_risk` `redundancy` and
`data`, which makes it a sev1 whatever its severity word (`warning`, none or an unknown one),
judged on the alert's own name, title, body and `at_risk` tokens (`redundancy`, `data`), never its
source or channel name (and never applied to non-alert flows such as chores, deploys or worker
questions): a paging alert naming a pool or disk fault, or any alert naming storage or a backup
together with something wrong with it (errors, failed, degraded, faulted, stale, missing, ...), or any
named SMART/ZFS/PBS fault family (`ProxmoxSmart*`, `TrueNASPoolUnhealthy`,
`TrueNASScrubErrors`, `TrueNASCriticalAlerts`, `PbsBackupStale`, `PbsVerifyFailed`, including both
`Truenas*` and `TrueNAS*` casing; camel case with all-caps runs such as
`ProxmoxSMARTSelfTestFailed` or snake case such as `pbs_backup_stale` is split into words first).
Watcher probes (`internal/watcher`) apply the same deterministic sev1 promotion from structured
alert-name fields (evidence, labels, or breaches) and `at_risk` tokens, never from free-form check
or service names or probe error text. A named fault wins over capacity words in the same alert (`datastore 81%
full`); a capacity warning (space, usage, quota, a percentage) with no named fault is none. Its actionable `new-alert`
wake still opens a card, as every sev1 wake does. With the defects flow hosted, a webhook alert goes
to `DefectsFlow` instead of `AlertsFlow`; one that is a sev1 still wakes the supervisor with a sev1
`new-alert` wake (`supervisorflows.AlertSev1Wake`), and its `resolved` message closes that card.

```toml
# ~/.lotan/config.toml (or ~/.lotan/repos/<key>/config.toml)
[supervisor.alerts]
enabled = false                 # default false
poll_interval_seconds = 600     # default 600; 60..86400
lookback_hours = 24             # default 24; 1..168
drain_mode = "auto"             # default "auto"; "ask" | "bead-only"
# max_drain_priority = 2        # optional 0..4; unset by default
noise_rewake_occurrences = 5    # default 5; 0 disables, else 1..1000
noise_rewake_cooldown_minutes = 360   # default 360; 1..10080
quiet_clear_minutes = 360       # default 360; 1..10080

[supervisor.alerts.sources.homelab]
enabled = true                  # default true for a source a layer names
provider = "discord"            # discord | datadog | slack | custom
transport = "mcp"               # mcp | command | http
server = "my-mcp"               # mcp: required, no whitespace or control characters
# command = ["alert-feed", "--json"]   # command: required (argv words)
# endpoint = "https://alerts.example/hook"   # http: required
# credential_env = "HOMELAB_ALERTS_TOKEN"    # optional env var name
# credential_file = "/run/secrets/alerts-token"   # or a file path (exclusive with credential_env)
# [supervisor.alerts.sources.homelab.oidc]  # http only; exclusive with credential_env/credential_file
# issuer = "https://idp.example"           # or token_url (exactly one)
# token_url = "https://idp.example/token"
# client_id_env = "HOMELAB_CLIENT_ID"      # exactly one of client_id_env / client_id_file
# client_secret_env = "HOMELAB_CLIENT_SECRET"  # exactly one of client_secret_env / client_secret_file
# client_secret_file = "/run/secrets/client-secret"
# token_auth_method = "client_secret_basic"    # or "client_secret_post"
# scopes = ["alerts.read"]
# audience = "homelab"
channel_patterns = ["alerts", "alerts-*"]  # required for discord and slack
exclude_channels = []
# target_repo = "/repos/infra"    # default: the repository the supervisor runs for
# channel_repos = { "infra-*" = "/repos/infra" }
# drain_mode = "ask"              # overrides the top-level value for this source
# max_drain_priority = 1
# parent_epic = "lotan-d0b6"      # [A-Za-z0-9._:-]+
```

Source names match `^[a-z0-9][a-z0-9._-]{0,63}$`. Unknown keys under a source fail
load naming `supervisor.alerts.sources.<name>.<key>`. Refusals name the dotted key
and never echo an endpoint, path or pattern. Layers merge by source name and then
field by field, so a per-repository file can set only `target_repo` or
`enabled = false` on a source defined in `~/.lotan/config.toml` and keep its
`provider`, `transport`, `server` and `channel_patterns`. `channel_repos` merges key
by key.

An `http` source may add a local-only `[...oidc]` table for OIDC client credentials
instead of a static `credential_env`. It takes exactly one of `issuer` (discovered via
`/.well-known/openid-configuration`) or `token_url`, both `https://` (or loopback
`http://`) with no user info; `issuer` also forbids a query and fragment. The client
id and secret are each read from one named environment variable (`client_id_env`,
`client_secret_env`) or one file (`client_id_file`, `client_secret_file`), never both and
never stored. Its
fields merge field by field across local layers; `scopes` and `audience` are optional.
A committed layer that declares `[...oidc]` is refused before decode (exit `2`). The
token cache is `~/.lotan/supervisor/oidc-tokens.json` (`0600`).

**Unavailable and unroutable sources.** `AlertsFlow` raises one deduplicated
`alert-source-unavailable` (`LevelFlow`) escalation per source and reason when an
HTTP/command source fails three consecutive polls (`poll-failed`), an enabled
source has neither `target_repo` nor `channel_repos` (and no supervisor repo
fallback, `no-target-repo`), a polled or webhook message arrives in a wanted
channel that matches no `channel_repos` pattern with no `target_repo` or repo
fallback (`no-target-repo`; the message is marked processed so the poll cursor
advances normally and routable channels are never stalled, while the dropped
count, channel, and any overflow beyond 32 channels are persisted and reported
in the escalation until routing or channel exclusion clears them, even across
empty polls, transient poll errors, and hub ticks), or — in local
`alerts-state.json` mode,
where the supervisor shares the state file as an acknowledgement channel — an
`mcp` source's watermark (`last_acked_at` / `channels`) does not advance for
three consecutive poll intervals (`stale-watermark`), and auto-resolves the
escalation when the condition clears. When the alerts really cannot be read
(`poll-failed`, `stale-watermark`, or the supervisor's `mcp-server-missing`)
the escalation puts `production` at risk, so it is sev1: with the alerts blind
nothing else would report an incident. `lotan supervisor escalation record
--kind alert-source-unavailable --target "<source>|<reason>"` applies the same
default when no `--at-risk` is given. Configuration alone never raises it: at
`lotan supervisor run` startup an enabled `mcp` source whose `server` is absent
from `[[supervisor.runtime.mcp_servers]]` only logs a line, because a harness
(agy) may provide the server from its own configuration; a failed poll is what
reports the source. Startup resolves a pre-upgrade three-segment
`alerts|alert-source-unavailable|<source>` key, and an open
`<source>|mcp-server-missing` escalation when alerts or the source are disabled,
removed or no longer `mcp`, or under `agy` (older versions raised it there from
configuration; a real failure comes back as `stale-watermark`). Under another
harness such as `pi` only the LLM raises it, and startup leaves it open. When
the supervisor LLM detects a missing MCP server, auth failure, or unroutable
source during an `alerts-mcp-poll` wake, it records an `alerts` /
`alert-source-unavailable` escalation instead of skipping silently and resolves
it once the source polls cleanly again.

## Supervisor Renovate watch

`[supervisor.renovate]` (local-only) lets the interactive supervisor watch
Renovate dependency PRs for a repository. It is off by default and does nothing
until `enabled = true`. Only the user-global `~/.lotan/config.toml` and the
per-repository `~/.lotan/repos/<key>/config.toml` may set it; a committed
`.agents/lotan.toml` that sets any `[supervisor]` key is refused before decode
with exit code `2`, naming the key and never its value.

```toml
# ~/.lotan/config.toml  (or ~/.lotan/repos/<key>/config.toml to override one repo)
[supervisor.renovate]
enabled = false               # the default: the watch is off
poll_interval_minutes = 15    # 1..1440
auto_merge_majors = false     # a green major update waits for a human
merge_method = "squash"       # squash | merge | rebase
max_fix_attempts = 2          # 0..10; 0 escalates a failing PR at once
authors = ["renovate[bot]"]   # non-empty; no whitespace or control characters
labels = []                   # when non-empty, a PR must also carry one of these
```

A per-repository file overrides only the keys it sets; every other field keeps
its global value. Validation refuses, naming the dotted key: a
`poll_interval_minutes` outside `1..1440`, a `merge_method` other than the three
above, a `max_fix_attempts` outside `0..10`, an empty `authors` list or an entry
with whitespace or control characters, a `labels` entry that is empty or holds a
control character, and any unknown key under `[supervisor.renovate]`. A private
user-global file (`0600`, regular, not a symlink) is required, as for every
user-global layer.

Outside a repository, `lotan supervisor renovate --json` reads the user-global
file alone. The state file `~/.lotan/supervisor/renovate-state.json` belongs to
the supervisor's Renovate skill; the CLI reports its path and never creates it.
The CLI is described in [`.agents/docs/reference/scheduler-cli.md`](../.agents/docs/reference/scheduler-cli.md).

A green major PR, or one that hits a guardrail, whose hub approval card exists
raises no escalation wake: the card is the one place the operator sees it. Only
when no card could be ensured (no approvals surface, or the hub refused) does the
flow fall back to the `renovate-major-approval` or `renovate-guardrail` wake.
Failing Renovate PRs file `no-spec` + `renovate-fix` + `gate:ready-pr` beads so
workers stop at green checks and never merge; the Renovate flow handles merging
under its own rules, and supervisor bead creation automatically adds
`gate:ready-pr` (and refuses `gate:merged-pr`) on any `renovate-fix` bead. Major
updates only auto-merge under `auto_merge_majors = true` when the repository
does not deploy on merge, every changed file is a recognised library-dependency
manifest/lockfile (or toolchain version / `.github/workflows/*` file), and no
stateful/live component token matches; anything else (container images, compose,
Helm, Kubernetes/GitOps, Terraform, migrations, unknown or unreadable files)
always requires a human `renovate-merge` approval card. On both the hub and
local/hub-connected watches, Renovate merges (automatic and approved
`renovate-merge` cards) are also held whenever `release_hold`, `deploy_hold`, an
active deploy soak, or any non-terminal post-merge release run (`rolling_out`,
`soaking`, `updating_fleet`, `rolling_back`, `needs_human`, `fixing`,
`retrying`) affecting the repository is active, failing closed when that state
cannot be read.

### Supervisor chores

A chore only a person can do (reboot a host, renew a domain) is a bead, not an
escalation: `lotan supervisor bead create --type chore --due <date>` files it
with the `human-chore` label and `metadata.due_at`. `ChoresFlow` (always
registered, hourly) lists the open `human-chore` beads of the supervisor's
repositories and, the first time one is past its due date, raises one `chore-overdue` wake
(sev2, so the digest, never "needs you"; cause `bead:<id>`). The wake is counted
in `reset_counters` (`chore-overdue:<repo>:<bead>`) before it is emitted, so a chore
comes back at most once however long it stays open. The escalation closes when the bead closes.
`lotan-server` registers the same flow over its bead trackers (every hub
repository, `hubsupervisor.TrackerChoreBeads`) with `hub_reset_counters`.
A bare `YYYY-MM-DD` due date is overdue from the end of that UTC day.

## Supervisor DevOps watch

`[supervisor.devops]` (local-only) is the policy of the deterministic `devops`
flow, which watches CI velocity: it prunes the time series daily, scores CI runs,
test telemetry and delivery velocity for change-point regressions, SLO breaches
and flake waste, and wakes the supervisor only for a confirmed exception. A
healthy tick emits no wake and spends no LLM tokens. It is off by default. The
numeric SLO targets are committable in `lifecycle.toml` `[devops]`; everything
operational lives here. A committed `.agents/lotan.toml` that sets
`[supervisor.devops]` is refused before decode with exit code `2`, naming the key
and never its value.

```toml
# ~/.lotan/config.toml  (or ~/.lotan/repos/<key>/config.toml to override one repo)
[supervisor.devops]
enabled = false                # the default: the flow is off
poll_interval_minutes = 30     # 5..1440
retention_days = 90            # 7..365; the daily prune deletes older rows
max_open_beads_per_repo = 3    # 1..20; no auto-drain wake at the cap
cooldown_hours = 24            # 1..168; per regression fingerprint
drain_mode = "auto"            # auto | ask | bead-only
# max_drain_priority = 2       # 0..4; unset means no bound
# parent_epic = "proj-123"     # [A-Za-z0-9._:-]+
cpd_min_samples = 5            # 5..50 per side of a change point
cpd_window_size = 50           # 10..200, at least twice cpd_min_samples
cpd_max_p_value = 0.005        # 0.0001..0.05
cpd_min_relative_delta = 0.15  # 0.05..2.0
cpd_min_absolute_ms = 0        # 0 keeps the per-series defaults
# ingest_url = "https://hub.example/api/v1/repos/<id>/devops/ingest"
# ingest_token_file = "/run/secrets/devops-token"   # XOR ingest_token_env
```

A per-repository file overrides only the keys it sets. Validation refuses, naming
the dotted key: any value outside its range, a `cpd_window_size` below twice
`cpd_min_samples`, an unknown `drain_mode`, a `parent_epic` outside the pattern,
an `ingest_url` that is not `https://` (or loopback `http://`) or carries user
info, an `ingest_url` without exactly one token source (or a token source without
`ingest_url`), both `ingest_token_file` and `ingest_token_env`, and any unknown
key under `[supervisor.devops]`. The schema holds no secret: the token is read from
the named file (through symlinks, so a mounted rotation applies live) or
environment variable.

A regression wakes at most once per `cooldown_hours` per fingerprint, and never
beyond `max_open_beads_per_repo` open `devops-velocity` beads. A regression that
matches a `[guardrails]` `never_unattended` token, and any runner-queue
regression, is stamped `needs_human` and never drained. Change points the engine
attributes to the same commit share one wake.

## Supervisor launch settings

The scalar keys of `[supervisor]` (local-only, like its plugin and runtime
sub-tables) say how an interactive supervisor pane is launched. A committed
`.agents/lotan.toml` that sets any of them is refused before decode (exit `2`),
naming the key and the local layer; set them in `~/.lotan/config.toml` or
`~/.lotan/repos/<key>/config.toml`.

```toml
# ~/.lotan/config.toml
[supervisor]
command = ["pi", "/skill:lotan-supervisor"]  # default []: launching fails closed
cwd = "~"                      # default: the home directory at launch; only ~ and ~/... expand
multiplexer = "tmux"           # default: inherit [multiplexer] backend; never "headless"
session = ""                   # default: inherit [zellij] session / environment
pane_name = "lotan-supervisor" # default; non-empty, no control characters
id = ""                        # default: the hostname; [A-Za-z0-9._:@-], at most 128 characters
```

A per-repository file overrides only the keys it sets and keeps the global
plugin and runtime sub-tables. Validation refuses, naming the dotted key: an
empty or control-laden `command` entry, a `cwd` with a control character or a
`~user` form, a `multiplexer` that is unknown or `headless` (the supervisor needs
an interactive pane), a `session` that is not a safe argv word, an empty or
control-laden `pane_name`, and a malformed `id`. Outside a repository the whole
table loads from the user-global file alone (`config.LoadSupervisor`).

`lotan supervisor start` launches `command` in one interactive pane per host
(a second start reports `already_running`; a pane closed outside lotan is pruned
and replaced), `stop` closes it, `status` reports liveness, and `attach` focuses
it when no managed runtime socket is listening. `herdr-core` uses its own launch
primitive, attaching `herdr.space` (from local-only `[multiplexer] space` — read
from `~/.lotan/config.toml` even outside a repository — else the live
`$HC_TERMINAL_ID` terminal's `herdr.space` label, else `LOTAN_HERDR_SPACE`) and
a fresh `herdr.tab` (with best-effort `herdr-app` tab naming) so the supervisor
appears in the workspace that spawned or owns it without joining any fleet; the
other interactive multiplexers open a tab and pane. `lotan up` and `lotan down`
drive it together with the drains.

### Caller environment handoff

A multiplexer daemon (herdr-core above all) does not start a pane with the
environment of the shell that asked for it, so `lotan supervisor start` (and
`lotan up`) forwards the caller's environment itself. That covers operator
credentials such as `BWS_ACCESS_TOKEN` and `VAULT_ADDR`, and overrides such as
`LOTAN_HUB`, `LOTAN_CONFIG` and `LOTAN_CA_BUNDLE`. The pane runs:

```text
env LOTAN_SUPERVISOR_ID=<id> LOTAN_SUPERVISOR_MANAGED=1 \
    LOTAN_SUPERVISOR_ENV_FILE=<home>/.lotan/supervisor/launch-env-<32 hex>.json \
    <lotan> _supervisor-exec -- <command...>
```

Only the file's path is on argv, never a value.

- **The file.** It is created `0600` (whatever the umask) with `O_EXCL` in the
  `0700` canonical `<home>/.lotan/supervisor`. It holds the caller's
  environment minus a denylist:
  - multiplexer pane markers (`TMUX*`, `ZELLIJ*`, `HERDR_*`, `HC_*`), so the
    supervisor never adopts the caller's pane;
  - `TERM`, `TERM_PROGRAM*`, `TERM_SESSION_ID`, `COLUMNS`, `LINES`, `PWD`,
    `OLDPWD`, `SHLVL`, `_`;
  - trace context (`TRACEPARENT`, `TRACESTATE`);
  - the supervisor's own `LOTAN_SUPERVISOR_*`;
  - the worker-pane wire variables (`LOTAN_RUN`, `LOTAN_SPAWN`,
    `LOTAN_JOURNAL`, `LOTAN_USAGE_FILE`, `LOTAN_SPAWN_BUDGET_SECONDS`,
    `LOTAN_PR_BASE_BRANCH`, `LOTAN_EXTERNAL_REF`, `LOTAN_GIT_*`,
    `LOTAN_SANDBOX_PROXY_USERINFO`).
- **The wrapper.** The hidden `_supervisor-exec` runs first in the pane, before
  any config load, telemetry or logging. It accepts only a
  `launch-env-<hex>.json` directly in that directory. It opens the file without
  following links and refuses (exit `2`), without deleting it, a symlink, a
  special file, a hard-linked file, a foreign-owned file or one that is not
  `0600`. A verified file is unlinked as soon as it is read, before its content
  is checked. A corrupt, oversized (over 1 MiB) or other-supervisor file is
  therefore consumed and then refused (exit `2`). On success the wrapper
  `exec`s the command with the forwarded variables layered over its own
  environment and `LOTAN_SUPERVISOR_ENV_FILE` removed, keeping the pane's PID.
  An unknown command exits `127` and an unexecutable one `126`. Messages name
  the path and the failure, never a value.
- **A missing file** (a pane respawn re-running its argv) is a one-line warning;
  the command starts without the caller's environment.
- **Cleanup.** A failed launch removes its file. Every `start` also sweeps
  launch-env files older than 15 minutes, but only regular files of this user.
  A symlink or other object with a launch-env name is reported by name in the
  result's warnings and left in place.
- **What never sees the environment.** It is never written to the registry,
  `runtime-state.json`, transcripts or Hub heartbeats.
- **What is unchanged.** Worker panes stay isolated by `[worker.env_policy]`.
  `lotan supervisor run` still strips the `VAULT_*` and `LOTAN_*` variables whose
  names contain `TOKEN` or `SECRET` from the harness it drives (`agy` or `pi`).
- **Same home required.** The pane must resolve the same home as the caller
  (`HOME`, else the passwd entry, symlinks resolved). Otherwise the wrapper
  refuses with exit `2`, and the file waits for the next sweep.

## Supervisor runtime

`[supervisor.runtime]` (local-only) configures the managed supervisor runtime:
the harness it drives, context trimming, idle recycle, status cadence and
housekeeping. Like the other `[supervisor]` tables it may be set only in the
user-global or per-repository local file; a committed `.agents/lotan.toml` that
sets it is refused before decode, naming `supervisor.runtime`.

```toml
# ~/.lotan/config.toml
[supervisor.runtime]
harness = "agy"                      # "agy" (default) or "pi" (opt-in)
command = ["agy", "acp", "--dangerously-skip-permissions"]  # non-empty argv, no control characters
model = "gemini-4-neon-high"         # the harness's default; "" passes no model
interactive_prompt_enabled = true    # prompt panes for pending questions and approvals
interactive_prompt_model = "gemini-4-hydrogen-low"  # prompt-pane model; "" passes no --model
interactive_prompt_command = []      # agent argv; empty derives it from the harness
trim_high_tokens = 200000            # 20000..400000
trim_target_tokens = 140000          # must be below trim_high_tokens (derived as 70% when omitted)
idle_recycle_minutes = 45            # 0 disables idle recycle
status_interval_sec = 600            # 60..86400
tmp_cleanup_enabled = false          # DEPRECATED: use [supervisor.host_hygiene] enabled
vault_renew_enabled = false          # DEPRECATED: use [supervisor.vault] enabled
vault_address = ""                   # DEPRECATED: use [supervisor.vault] address
triage_timeout_seconds = 240         # 0 disables LLM triage of server wakes, else 1..3600
question_triage_timeout_seconds = 240  # -1 disables question triage; 0..3600
triage_max_queue_wait_seconds = 600  # 60..3600 backstop for a triage wake never delivered
triage_extend_seconds = 180          # 30..1800 added by one `triage extend`

[[supervisor.runtime.mcp_servers]]   # optional, repeatable; read-only MCP servers for the ACP session
name = "grafana"                     # ^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$, unique, at most 16 entries
type = "stdio"                       # "stdio", "http" or "sse"
command = "grafana-mcp"              # stdio: program; also args = [...], env = { K = "v" }
env_from = { GRAFANA_TOKEN = "HOST_GRAFANA_TOKEN" }  # stdio: child variable = host variable name
# type = "http" | "sse": url = "https://mcp.example.com/sse" (no user info),
# headers_from = { Authorization = "HOST_MCP_AUTH" }  # header = host variable name

[supervisor.runtime.digest]          # batch non-urgent sev2/sev3 maintenance alerts into a daily ops digest
enabled = true                       # false restores individual escalations
interval_minutes = 1440              # 1..10080 (default daily)
flows = ["renovate", "devops"]       # flows eligible for digest batching
kinds = ["renovate-*", "alert-recurring-noise", "terraform_drift", "terraform-drift",
  "ci-latency-regression", "test-latency-regression", "flaky-test-waste",
  "cache-hit-collapse", "factory-velocity-regression", "slo-budget-breach"]
alert_patterns = ["HostRebootRequired", "terraform_drift", "terraform-drift", "renovate hold"]
```

**Harnesses.** The default harness is `agy`: the runner starts `agy acp` and
speaks the Agent Client Protocol (JSON-RPC 2.0, one message per line over the
child's stdio), opening a session with `model` and the supervisor skill appended
to its system prompt. Set `harness = "pi"` to opt in to the previous `pi --mode
rpc` driver. `command`, `model` and `interactive_prompt_model` each default to
the chosen harness's value for every key no layer sets, so a layer that only
sets `harness = "pi"` gets `["pi", "--mode", "rpc"]`, `anthropic/claude-opus-5-5`
and no prompt-pane model override. An existing `[supervisor.runtime]` that names
a Pi-style `provider/model` (such as `anthropic/claude-opus-5-5`) must also set
`harness = "pi"`: under `agy` a model containing `/` is refused, naming the key,
and `agy models` lists the valid IDs.

`model` defaults to `gemini-4-neon-high` under `agy` and
`anthropic/claude-opus-5-5` under `pi`. Set it in the user-global or
per-repository local file to use another model, or set `model = ""` to pass none
so the harness picks its own default. `interactive_prompt_model` sets the model
of the interactive prompt panes without rewriting `interactive_prompt_command`:
under `agy` it defaults to `gemini-4-hydrogen-low` and `""` omits `--model`;
under `pi` an unset or empty value falls back to `model`. A non-empty
`interactive_prompt_command` is used verbatim (see
[Interactive prompt panes](#interactive-prompt-panes)).

**Context watermark, clean recycle, and recycle-loop guard.** Neither harness
has an on-demand context trim command, so `/trim` is a no-op; under `agy` the
watermark drives a recycle. The runner watches the context size the harness
reports (the ACP `usage_update`) and measures the session's start-up baseline
when the bootstrap turn ends (`context.baseline_tokens`). The effective high
watermark is `max(trim_high_tokens, baseline + min(trim_high_tokens/2, 60000))`
(recorded as `context.trim_high_tokens`), so start-up skill/state reading alone
never recycles a fresh session before it works waiting wakes. Soft watermark
recycles are suppressed during bootstrap and deferred when 0 wakes have been
worked while wakes are queued; once context exceeds the effective watermark on
a work turn, the runner schedules a clean recycle, which waits until the active
turn, every in-flight subagent and every pending approval have cleared, then
closes the session, opens a fresh one with the model applied and re-hydrates it
from `runtime-state.json`. Undelivered wakes (capped at 32, preferring release
wakes on eviction) are persisted in `runtime-state.json` (`pending_wakes`) so
they survive clean recycles, forced recycles, and runner restarts until
delivered. If an active turn (including bootstrap) reaches `2 ×` the effective
high watermark, or exceeds 15 minutes with pending wakes queued, the runner
forces an abort (`session/cancel`) — dropping any steers queued into the wedged
turn — and opens a fresh session so queued wakes flush instead of starving. If
3 consecutive unproductive recycles or restarts (forced/watermark recycles,
harness crashes or failed starts, or idle/plugin recycles with wakes waiting)
occur within 10 minutes without completing a wake, the runner marks itself
degraded (`degraded` /
`degraded_reason`), raises a sev1 `session-recycle-loop` escalation, and the
hub reports `SUPERVISOR_STATUS_DEGRADED` instead of `SUPERVISOR_STATUS_LIVE`
(clearing once a wake finishes). Under `pi` the Lotan extension windows the
context in place above `trim_high_tokens` instead (down to `trim_target_tokens`)
and the runner never recycles for size. Idle recycle and plugin-skill
fingerprint changes use the same deferred recycle path.

The last three keys are deprecated duplicates of `[supervisor.host_hygiene] enabled`,
`[supervisor.vault] enabled` and `[supervisor.vault] address`; `tmp_cleanup_enabled`
now defaults to `false`. A local layer that sets one prints a one-line deprecation
warning on stderr (naming the file, the key and its replacement, never a value). The
deprecated key still applies, but only when no local layer sets the authoritative key;
whenever one does, the authoritative key wins.

**Triage and MCP servers.** The four `*triage*` keys set the delivery-anchored
LLM-triage SLA for server wakes and worker questions, the queue-starvation
backstop and the single `triage extend` increment. `[[supervisor.runtime.mcp_servers]]`
lists read-only MCP servers for the ACP session. A `stdio` server takes `command`,
`args`, `env` and `env_from`; an `http` or `sse` server takes `url` and
`headers_from`; mixing the two is refused. `env_from` and `headers_from` hold only
the *names* of host environment variables (identifier names, and a header token for
a `headers_from` key), never secret values. A layer that sets any `mcp_servers`
entry replaces the list from earlier layers. Refusals name the key by entry index
(for example `supervisor.runtime.mcp_servers[0].url`) and never echo a value.
The `agy` driver passes the list as `session/new` `mcpServers` (ACP `stdio`
entries with `args` and `env`, `http`/`sse` entries with `headers`), resolving
`env_from` and `headers_from` from the supervisor's environment at each harness
start; an unset host variable is left out, and every resolved value is
redacted from the harness stderr the runner logs.

**Daily ops digest batching.** `[supervisor.runtime.digest]` (enabled by default,
daily 1440-minute cadence) routes matching non-urgent `sev2`/`sev3` maintenance
escalations (such as `HostRebootRequired`, non-destructive `terraform_drift`,
benign Renovate holds, and low-priority DevOps regressions) into
`runtime-state.json` (`digest_queue`) instead of opening individual
`needs_decision` escalations. Only wakes that would otherwise open operator
`needs_decision` escalations are batched; actionable/autonomous wakes (such as
alert diagnosis or bead filing) stay on their existing path, and
`alert_patterns` (3–256 bytes each) apply only to the `alerts` flow. Once
`interval_minutes` elapses from `max(last_digest_at, oldest queued item)`—or
early when `digest_queue` reaches its 64-item cap, or once on startup/reconcile
if digest batching is disabled with queued items remaining—the runner flushes
the queue into a timestamped `daily-ops-digest` summary escalation (`sev2` or
`sev3`, never `sev1`) and one framed LLM wake, and stamps `last_digest_at`. Any
items evicted if a single burst exceeds the 64-item cap are counted in
`digest_dropped`, logged, and surfaced in the digest summary. `sev1`
escalations, active worker questions (`question` flow), owner-only decisions
(`IsOwnerDecisionKind`), Renovate major merge approvals, guardrail hits
(`never_unattended_hit`), and any wake whose summary, target, or facts
(scanned to full `WakeException` depth, failing safe on deeper truncation,
excluding echoed guardrail config lists such as `never_unattended`) indicate
destructive changes/infra (`.tf`, `terraform/`, `destroy`/`replace`/`delete`
tokens or positive numeric counts), secrets, or production (environment/stage
fields or standalone `prod`/`production` words in summary/title) always
escalate immediately and are never batched. Wakes on a subject already covered
by an open escalation are skipped, and worsening a queued item to `sev1` or
clearing its cause removes it from `digest_queue`.

Validation refuses, naming the dotted key, any value out of these bounds and any
unknown key under `[supervisor.runtime]`. The runtime state file is
`~/.lotan/supervisor/runtime-state.json`; each supervisor's attach socket is
`~/.lotan/supervisor/attach-<id>.sock` (`attach.sock` for the default id).

Decided approvals persist in the same file as `resolved_approvals`, keyed by
approval id and bounded to the 256 most recently resolved, so a deploy or
self-release decision survives a supervisor restart.

The `deploy` flow cards only deploy beads in scope: a bead in an active drain
(a drained bead or any bead under a drained epic), an open bead that blocks one
of those or a live run (transitively), a bead approved through `lotan ask`, or
one whose deploy was dispatched and is not yet verified closed. An undrained
backlog deploy bead never gets a card. Each tick withdraws the pending `deploy`
cards whose bead has closed or left that scope, so their prompt panes close; a
repository the tick could not read keeps its cards. An operator decision on a
`deploy` card is recorded and resumes the flow at once, which sends the model the
one `deploy-exec` wake instead of the raw `Approval <id>: <decision>` prompt
other approval kinds, or a `deploy` card while the flow is disabled, still send.
A dispatched deploy raises `deploy-bead-unclosed` only while its subagent has
finished, its bead is still open, no live conductor run works the bead (a
deploy handed off to the conductor is still under way) and the bead is in an
active drain or blocks one or a live run; a historical dispatch outside every
drain never raises it.

A `deploy` card's `details` is a JSON object: the `blast_radius.py` summary
(`dangerous`, `matches`, `callout`; not dangerous and no matches when the repo has
no script) plus the bead's context — `bead`, `title`, parent `epic` (`id`,
`title`), `labels`, `files`, `external_ref`, a scrubbed `description` cut at
1800 bytes (ending in `…` when cut), and the repository HEAD `commit` at publish
time. Title, description, callout and external ref are redacted of credentials
(URL userinfo, Bearer tokens, `token=`/`password=`-style assignments, PEM private
keys, `ghp_`/`github_pat_`/`hvs.`/`sk-`/`AKIA` tokens) before they are stored. The
Hub UI and the prompt pane show all of it before Approve/Reject. When a person
approved the card (or the deploy through `lotan ask`), the flow records a
`lotan.supervisor.deploy-approval/v1` attestation on the deploy bead as the
`supervisor_deploy_approval` metadata key (`approval_id`, `verdict`,
`decided_by`, `approved_at`, `note`, and `scope`: `repo`, `bead`, and the card's
`files`, `commit`, `dangerous`, `blast_matches`), adds a one-line bead comment,
and hands a compact copy (no `note`, `files` or `blast_matches`) to the model in
the `deploy-exec` wake's `approval_attestation` fact. Nothing is attested when
the card has no commit, its details do not parse, the bead's files changed since
publish, or HEAD moved off the card's commit. The `lotan-deploy` worker treats a
valid attestation for its scope as its single approval gate and does not ask
again; an auto-approval is never attested, and a skipped or failed recording
only means the worker asks as before. When a repository has an active blanket
deploy authorization (`lotan drain deploy-auth` or the Hub UI) and the deploy
bead has no explicitly rejected approval card, the local and Hub supervisor
`DeployFlow` publishes the deploy card and approves it immediately under the
grant, with no human asked, recording `decided_by: "blanket"` (and `grant_id` /
`granted_by` provenance) in `lotan.supervisor.deploy-approval/v1`. The Hub deploy
executor (`POST .../deploy`, `DeployRunner`) needs no approved card at all: it
re-reads the grant live before running. A deploy naming no beadId never runs under
a grant on any path (`POST .../deploy`, `DeployRunner`, `hubdeploy.Executor`). `deploy_hold`
always takes precedence over blanket deploy authorization: while `deploy_hold`
is set, `hubdeploy` refuses execution (`ErrDeployHold` / HTTP `409`) and
blanket grants are not effective. An explicitly rejected approval card is also
never overridden by a blanket grant. A grant never stands in for a person on a
deploy bead labelled `needs-spec`, `needs-human` (including the `needs-spec:<x>` and
`needs-human:<x>` forms) or carrying a `never_unattended` token: its card stays
pending and `POST .../deploy` answers `409 approval-required`. Under a grant,
settlement checks labels only, so the file-path guardrails do not apply. A card
settled under a grant on an earlier tick is held, spending no exec key, while the
grant is not live or the labels do not clear; it dispatches once they do, or after
an ask approves it.
On `POST .../deploy` the grant binds to the named bead: it applies only to an
open (`open` or `in_progress`), `deploy`-labelled bead with no open blocker, at a
named commit, and not while another bead's deploy card for the same adapter and
commit was rejected or is for a guarded (or unreadable) bead; a card a person
approved does not count. Otherwise the deploy is decided as with no grant and the
`deploy.exec` audit's `blanketRefused` says why. The Hub-hosted `DeployFlow` and
`DeployRunner` run the same check on the card's bead and commit: the flow leaves
such a card pending for a person, and the runner refuses a card already settled
under the grant. The route and the runner skip the grant's tracker reads when a
person approved the deploy, and read `deploy_hold` and the grant last, right
before the command. A supervisor cannot strip a guardrail label or the
`deploy` label with `PATCH .../beads/{beadId}` (`409 guardrail-label`); a
parked bead is unparked through the governed `unblock`, which a card settled
under the grant never satisfies. A card settled under a grant that
has since ended (or whose bead no longer clears) is not a dead end: the refusal
opens one fresh pending card, retries citing the settled card name that same card,
and a person's approval of it lets the deploy run.
It authorizes deploys only, so it never satisfies a release pipeline
(`release-plan-approve`, `release-promote`) or `release-pr-merge` card, and the
hosted flow runs no blanket deploy while an admin owns the repository's
release (a supervisor's `POST .../deploy` is refused then anyway). Nor does
any deploy run under the grant while `release_hold` is set, whether a person
set it or a release run froze the train after a failed soak; a deploy a person
approved still runs. The hub's `effective` is accordingly false while an admin
owns the release (or the owner record cannot be read) or `release_hold` is set,
and taking or returning ownership or changing a hold pushes the new state to
connected workers.

The runner serves the attach socket as a `0600` Unix socket inside the `0700`
`~/.lotan/supervisor/` directory and refuses any client whose peer UID differs
from its own (`SO_PEERCRED` on Linux, `LOCAL_PEERCRED` on macOS; other systems
get no attach socket). It refuses to start over a live socket, a symlink or a
non-socket file, and replaces a stale socket left by a dead runner. The protocol
is NDJSON, one JSON object per line. The server sends a `snapshot` frame (state,
active-turn flag, the last 200 transcript entries), then `event` frames (chat
deltas, wakes, tool calls, approvals, context meter, status snapshots, recycle
state), and answers each client frame with `ack` or `error` (echoing the optional
`request_id`). Clients send `message` (`text`), `approval` (`id`, `decision`
`approve`/`reject`, `note`) and `control` (`action`
`trim`/`recycle`/`wake`/`self_release`).

Deterministic flows (`internal/supervisorflows`) run in Go inside the runner:
periodic flows on their own interval, explicit-only flows (`Interval() == 0`,
such as self-release) on a `control` action. A quiet tick records its metrics in
`runtime-state.json` (`flows.<name>`: `runs`, `wakes`, `last_run_at`,
`last_trigger`, `last_error`) and never wakes the LLM. Only an exception the flow
cannot decide wakes it, as a `lotan.supervisor.wake/v1` envelope: terminal
control sequences scrubbed, every string bounded, the JSON framed in
`<untrusted-flow-data>` delimiters, and a repeat of the same `dedup_key` on the
next tick suppressed until the flow stops emitting it. `self_release` when no
self-release flow is registered wakes the LLM with that fact rather than being
dropped.

Every wake whose severity is not `actionable` (`escalate` and `approval`) also
opens an escalation: a structured record in `runtime-state.json`
`escalations` (flow, kind, repo, target, summary, `diagnosis`,
`recommendation`, `suggested_action` of `clear-exhausted`, `reply`,
`close-bead` or `owner-decision` (a decision only the owner can take, keyed on
its own `<repo>|owner-decision|<kind>|<id>` subject), and the client, run and bead it concerns), keyed by an id
`esc-` plus 12 hex digits of the SHA-256 of the wake's `dedup_key`. The wake
summary ends with `[escalation <id>]`; the id is the only escalation datum
outside the untrusted envelope, and an approval wake's record suggests `reply`.
An existing record is left as it is, so a diagnosis the supervisor wrote
survives a runner restart that re-wakes the same key. The supervisor adds the
diagnosis, or raises an escalation of its own, with `lotan supervisor
escalation record|update|resolve`.

Every record has a `severity` derived from its facts, never from the flow
alone (`supervisorflows.Classify`): `sev3` (FYI) for a resolved alert and for
Renovate, `approval-decided` and recurring-noise kinds; `sev1` when
`at_risk` names production, data, redundancy or security, when it names
release and the condition is `blocking`, or when the alert severity is
critical (or emergency, fatal, page, p1, ...) while firing; `sev2`
otherwise. A server deploy that ran and failed, or failed its post-deploy
check, raises `deploy-failed` with production at risk (sev1); one refused
before it ran (deploy hold, no person's approval, an unknown adapter, a commit
off the default branch) names only the release (sev2). `security-secret-leak`
names security (sev1); `security-rotation-failed` names security when a leak
triggered the rotation and production when the credential changed but was not
verified (sev1), else nothing (sev2). A CVE or rotation approval names nothing
(sev2): its card asks the person. The hub's Vault token
needing a person (`reauth-required`) and a rollback that left no verified
runtime (`rollback-failed`) put production at risk (sev1); a closeout
`release-failed` for a failed release run, failed Release Please PR CI, or CI
hung past the 30-minute ceiling and a `release-soak-freeze` name the release as
`blocking` (sev1), while Release Please PR CI still in progress or unknown past
`release_please_wait_minutes` names only the release (sev2; `triaging` on the
hub/server path, or a non-paging sev2 `needs_decision` in a local supervisor). A record an older binary wrote without a severity carries no facts:
on load a `needs_decision` one that is not Renovate's stays sev1 until a write
gives it facts. A sev1 wake opens its record at once, even an `actionable` one,
and never as `triaging`. The record also carries `impact`, `at_risk`, a
`subject` (`<repo>|pr|#N`, `<repo>|bead|<id>`, `<repo>|alert|<key>`, ...) and
a `cause` (`alert:<source>|<key>`, `pr:#N`, `bead:<id>`, `workflow:<name>`,
`approval:<id>`). One subject is open once: a later wake or record on the
same subject (another Renovate head SHA, another run of the bead) merges into
the open record, which takes the new state only when it is worse; getting
worse never lowers anything else: the record keeps the higher severity, alert
severity and `condition_rank`, and the union of the `at_risk` classes. A flow
that reports a cause cleared (`Env.Clear`) closes the records with that
cause. An operator's answer (`escalation answer`, or the Hub's answer
command) marks the record `answered` and is remembered by subject for 30
days, through a dismissal. The answerer and role the Hub authenticated are
kept with the answer (`answered_by`, `answer_role`), pushed to the Hub on
`SupervisorEscalation` (`answered_by`, `answer_role`, `answer_information_only`),
and carried to any record
the memory reattaches to; an answer from any role but admin is marked
`answer_information_only` and authorizes no privileged action. Re-answering
that record locally with `lotan supervisor escalation answer` preserves an
existing `answered_by`, `answer_role` and `answer_information_only` mark rather
than clearing it; an admin overrides an operator's answer through the Hub. With the
memory, a later wake or record on that subject stays quiet
(logged, no LLM wake) unless its state is worse (higher severity, a new
`at_risk` class, a higher alert severity or `condition_rank`), which reopens
it `needs_decision` with `what_changed` and one wake tagged `[worsened]`. A
parked record whose state gets worse reopens the same way, its park cleared:
a park covers only the state it was parked in. A
`cause_gone` close forgets the answer. Closed records stay 24 hours in
`recently_closed` with `closed_at` and `close_reason`. Records are capped at
32 open: sev3 are evicted first, then answered, then parked, then sev2, oldest
first; a sev1 is never evicted. A record ends when the
supervisor or the operator resolves it, or automatically for a *tracked*
kind: one its flow re-emits on every tick while the condition holds
(`non-transient-exhaustion`, `branch-reset-exhausted`,
`unblock-relay-unsupported`, `park-resolved` and `blocker-held` from `unblock`; `release-failed`,
`merge-conflict`, `ci-red`, `research-epic-open`, `release-pr-approval` and
`epic-acceptance-escalated` from `closeout`; `deploy-bead-unclosed` from `deploy`). After a successful run
that no longer emits its key, the runner removes the tracked record; a failed
run changes nothing, nor does a run for a repository it could not read or a
run that observed nothing (a rate-limit backoff). Self-deduping kinds (`renovate`, `self_release`, alerts,
`deploy-relay-unsupported`) and records the supervisor raised stay until
resolved or capped. A tracked record the operator resolves while its flow
keeps emitting the same key stays closed; it opens again only once the key
stops and later returns, or the supervisor restarts. The bootstrap prompt names
the open ids only: sev1 ids apart from the digest (non-sev1 and answered) ids.

The runner also connects outbound to `lotan-server` over gRPC
(`SupervisorConnect`), authenticating with the same bearer token the loop
clients use. It pushes runtime state and events and answers messages, approval
decisions and control actions the Hub relays. A Hub that is unreachable, rejects
the token or predates `SupervisorConnect` never stops the runner: it keeps
serving the attach socket and retries with backoff (1s to 30s), logging each
distinct failure once.

The harness runs as `command` (under `pi`, plus `--model` when `model` is set;
`agy` receives its model over ACP `session/set_model`) and inherits
the runner's environment with `LOTAN_SUPERVISOR_RUNTIME=1`,
`LOTAN_SUPERVISOR_STATE_FILE`, `LOTAN_SUPERVISOR_TRIM_HIGH_TOKENS` and
`LOTAN_SUPERVISOR_TRIM_TARGET_TOKENS` set. Every `VAULT_*` or `LOTAN_*` variable
whose name contains `TOKEN` or `SECRET` (such as `VAULT_TOKEN` or
`LOTAN_SERVER_TOKEN_FILE`) is removed, so Hub and Vault credentials never reach
the harness; model-provider and forge credentials stay. Those removed values,
URL userinfo and bearer or `token=` values are redacted from the harness stderr
the runner reports when the harness exits.

### Running and attaching

`lotan supervisor run [--id ID]` is the runner. It drives the harness, runs the
deterministic loops (a local-registry heartbeat every 5 minutes, `/tmp` cleanup,
plugin-fingerprint polling), serves the attach socket, connects to the hub when
`[server] enabled = true`, and records itself in the same-host supervisor
registry. `--id` defaults to the host name, as for `supervisor heartbeat`. An
invalid `[supervisor.runtime]` (or `[server]`) exits `2` before anything starts;
so does a second runner for the same id. On `SIGINT` or `SIGTERM` it stops the
harness, closes and removes the attach socket, removes its registry entry and
exits `0`. Inside a repository (or with `--repo`/`--config`) the runner also
tracks the repository's supervisor skill and the alerts and renovate gates, and
schedules a deferred clean recycle when their fingerprint changes; outside a
repository it tracks the user-global `[supervisor]` table the same way. Inside a
repository the runner reads `[supervisor.runtime]`, `[supervisor.vault]`,
`[supervisor.host_hygiene]` and the plugin tables from the layered config, so a
per-repository override takes effect. It also runs the Vault renewer
(`[supervisor.vault] enabled`), the `/tmp` cleaner (`[supervisor.host_hygiene] enabled`)
and the periodic status snapshot collector.

Before the harness or the socket start, `supervisor run` checks that every enabled
built-in plugin has its production backing wired and that every enabled custom
plugin's skill file exists and is a readable regular file. A static defect (a missing
skill file, an enabled Vault with no `address` and no `VAULT_ADDR`, an unwired
plugin) exits `2` naming the plugin or key. It never dials Vault, the Hub or GitHub to
decide, so an outage of those never prevents a start: the runner stays up, records
the error and retries on the next cadence.

**Server-backed (thin) mode.** With `[server] enabled = true` the runner is the
LLM and its UI only: the deterministic flows, their approvals and the Vault
token live in `lotan-server`, so the runner starts no flow, holds no approval
store, runs no Vault renewer and never looks for a repository, `bd`, `gh` or
`git` on this host (it reads the user-global `[supervisor]` table alone). What
stays: the harness, the attach socket, the hub bridge, the status collector
(over the hub's client state only), the prompt panes and, when enabled, the
`[supervisor.host_hygiene]` `/tmp` cleaner. The hub's `SupervisorWake` commands
reach the LLM as the same untrusted-data-framed exception prompt a local flow
produced, and a non-actionable one also opens an escalation. A judgeable one
(`non-transient-exhaustion`, `epic-wedged`, `branch-reset-exhausted`,
closeout's in-progress Release Please CI wait `release-failed`, `deploy-failed`, `blocked-run`) opens it `triaging` instead, hidden from the
operator's `needs_decision` queue while the LLM verifies it (the wake line
reads `[triaging escalation <id>]`). Its deadline starts as
`triage_max_queue_wait_seconds` (600) after seeding and is re-anchored to
`triage_timeout_seconds` (240) after the wake is delivered; `lotan supervisor
triage extend <id>` (`EscalationStore.ExtendTriage`) adds
`triage_extend_seconds` (180) once and refuses a second call. A 15-second pass
promotes an overdue record to `needs_decision` with a timeout diagnosis, and a
wake that cannot be delivered or a harness that goes down promotes it at once:
triage always fails open. `triage_timeout_seconds = 0` seeds `needs_decision`
directly. A pushed `flow="question"`, `kind="worker-question"` wake runs the
question triage at once (keeping the pushed payload as a fallback when
`PendingQuestions` misses or fails for that client) instead of waiting for the
15-second pass. Owner-decision wakes (`parked-needs-human`, `blocker-held`)
open a `needs_decision` escalation directly without waking the supervisor LLM.
An `approval-decided` wake (the operator decided a hub card) never opens one: it
is sent `actionable`, the runner refuses to seed it whatever its severity, and
it closes the open escalations about the same card (target = approval id),
the card's target in the same repository (a leading `#` ignored) or its bead.
The hub keeps the rest honest itself. After each successful run of a server
flow with tracked kinds it resolves the escalations of those kinds whose key,
and every key the runner merged into it (`SupervisorEscalation.merged_keys`),
the run no longer emitted (one holding a key merged from another flow stays
open: only that flow's run can tell it is gone), as the runner does for local flows, skipping a
repository the run could not read and every one while the flow backs off
(an escalation with no repository closes only for the hub-wide `vault`). It prunes before it routes the run's wakes: the supervisor
merges a wake into an open card at once, but the hub sees `merged_keys` only on
the next state push, so the old card closes first and the wake opens a new one. Every minute a
stale reconciler, over hub repositories only, resolves an escalation whose
bead is closed or whose pull request (a numeric target of `closeout`,
`renovate`, `branch-sync` or a supervisor-raised record) is merged or closed,
and withdraws a pending card whose PR is merged, closed or no longer at the
card's pinned `head_sha`, or whose `bead` is closed. An escalation an open or
`in_progress` fix bead is draining (its title or description names `PR #<n>`,
or, for `closeout`, a non-epic child of the epic outside its post-merge phase
or a title naming it; never `research-epic-open`, and never a sev1) is parked with
reason `auto: superseded by active fix bead <id>` and returned to
`needs_decision` once no such bead is active; other parks are never touched.
The same pass closes an obsolete Renovate fix bead: an open, `in_progress` or
`blocked` bead labelled `renovate-fix` whose title names `Renovate PR #<n>` (or
whose `PR:` description line links `/pull/<n>`) while PR `<n>` is missing from
a complete open-PR list. It closes the bead (`obsolete: Renovate PR #<n> is no
longer open`), removes its hub drain, aborts its live lease, writes an ok
`bead.close` audit row (rule `obsolete-renovate-fix`) and wakes dispatch,
and the bead's escalations resolve in that same pass. An open-PR list at the
forge's 200-PR cap counts as incomplete, so no bead closes; a failed close
writes a failed audit row, keeps the drain and retries next minute.
An escalation's pull request may also come from its `pr:#N` cause or its
`<repo>|pr|#N` subject, and its bead from a `bead:<id>` cause. The pass also
resolves an escalation whose repository and pull request a pending hub approval
card already covers (reason `approval <id> pending`: the card is where the
operator sees it), and one whose `workflow:<name>` cause had its latest
completed default-branch run of that workflow succeed after the escalation's
`created_at` (`ListWorkflowRuns`; a `304` reuses the last runs; an older
success, a run with no workflow id, or runs of two workflows sharing the name, close nothing). A sev1
(or an escalation with no severity) is never resolved for a pending card nor
parked for a fix bead (one naming its pull request or its closeout epic, or a
child of that epic, which may be undrained or wait for a person); one parked that way before
is returned to `needs_decision`. Every escalation the pass leaves open is stamped checked. A cause
a hub flow run, or an alert webhook batch, reports gone (`FlowReport.Cleared`,
`AlertsIngestResult.Cleared`) resolves the escalations with that cause at once
(`StaleReconciler.PruneCleared`), except that a quiet clear closes no sev1. A close because the cause is gone (bead
closed, PR merged, workflow passed, cause cleared) is sent with `cause_gone`,
which also forgets the operator's answer for its subject; the duplicate-card
close is not.
A read that fails leaves the item for the next pass.

**Needs you.** The hub `Registry` counts an escalation as needs-you
(`SupervisorInfo.needs_you_escalations`, `SupervisorEscalation.needs_you`) only
when it is `needs_decision`, not answered, and either `sev1` (or carries no
severity, from an older runner) or an owner-only decision
(`supervisorflows.IsOwnerDecisionKind`: `worker-question`, `parked-needs-human`,
`blocker-held`, or `suggested_action` = `owner-decision`, such as person-only
release decisions), and the hub confirmed its cause still holds:
`checked_at` is at or after when it appeared or last worsened (a new
`what_changed`). Severity stays strictly for alerts, so an owner-only decision
appears under needs-you while keeping its non-sev1 severity. A new or worsened
candidate is handed at once to
`StaleReconciler.CheckOne` (the `SetOnNewSev1` hook), which runs the rules above
on it and stamps it; if no check lands within 15 seconds
(`hubserver.EscalationCheckGrace`) it counts anyway, so a slow or broken check
never hides a needs-you card. Every other open escalation that is not triaging,
plus the recently closed ones, is `digest_escalations`, which never counts as
waiting. `open_escalations` stays every `needs_decision` one. The operator's
answer is relayed with `POST /api/v1/supervisors/{id}/escalations/{eid}/answer`
(`SupervisorEscalationAnswer`).

**Blocker admission.** With `auto_admit_blockers = true` (the default) the
`unblock` flow, on the Hub (`[flows.unblock]`) and in a local `lotan supervisor
run` alike, admits an open upstream blocker of a drained bead to the drain.
Naming a bead on the drain counts as consent to work it, which an automatic flow
never gives, so the flow skips a blocker that carries `needs-spec`,
`needs-human` or a `[guardrails] never_unattended` label, and holds back:

- a blocker carrying a consent label (`no-auto`, matched as a label token,
  `held: consent-label`), even when it also carries a label the flow skips;
- a blocker whose labels it cannot read (`held: labels-unknown`): a standalone
  loop's board, read through the Hub, does not carry its blockers' labels, so
  such a blocker is never auto-admitted;
- a blocker the flow admitted, or saw in the drain, for a blocked bead that
  is no longer in the drain while still open (`held: removed-from-drain`): a
  person removed it (`lotan drain remove`), so the flow does not add it again
  for that bead, also when a person drained it in the first place. The flow
  remembers each drain entry it adds or sees in its supervisor counters
  (`admit:<repo>:<bead>:<blocker>`).

Each held blocker raises one actionable `blocker-held` wake per client
(`unblock|blocker-held|<client>|<blocker>`, facts `blocker`, `beads`, `held`,
`labels`), deduplicated while the condition holds and cleared once the blocker
is drained by a person, closed, or no longer holds a drained bead back; only a
person can drain it. The Hub's own drain admission for `hub:<hub_repo_id>`
refuses a `no-auto` bead as well. A person's `lotan drain add` and the hub UI's
drain-add are unchanged.

The server `unblock` flow also surfaces parked work that will not recover by
itself: a live client's `blocked` run, and a drained bead that is `blocked` or
carries `needs-human` or `claim-replication-halted` (a bead parked open with
`bead update --dep X:blocks --release` re-dispatches on its own and is not
surfaced). For each it splits the bead's `blocks` dependencies into open and
closed blockers and reads up to five pull requests its park reason and notes
name (`PR #<n>`, `<owner>/<repo>#<n>`, `<repo>#<n>` or a `/pull/<n>` link of
that repository), each open, merged-or-closed (missing from a complete open-PR
list) or unknown. When no blocker is open, at least one blocker closed or one
pull request is gone, and no pull request is open or unknown, it wakes the
supervisor once with an actionable `park-resolved` wake
(`unblock|park-resolved|<client>|<bead>`, facts `bead`, `run`, `reason`,
`closed_blockers`, `prs`, `labels`). The flow never unparks anything itself;
the supervisor follows up with `lotan supervisor bead unblock --hub-repo R
--reason TEXT BEAD`, which the hub still refuses while a blocker is open or a
gated bead lacks an approved decision. A bead a live client reports is
surfaced once, on that client, not again under `hub:<repo>`. The LLM acts
through `lotan supervisor bead create|update|close|unblock`, `pr list [--held|--deps]`,
`pr merge [--override]`, `pr closeout`, `pr update-branch`,
`pr ready --hub-repo R --head-sha SHA --reason TEXT [--bead ID] [--approval ID] NUMBER`
(marks a handed-over draft PR ready with a repo-scoped supervisor token or admin,
refusing moved heads, release PRs, `needs-human`, and `gate:draft-pr` without a
human-approved `pr-ready` card in `hub_approvals` pinned to `(repo, number, headSha)`
and decided on the dashboard or via `POST /api/v1/approvals/{id}/decide`),
`epic waive (--hub-repo R | --local) --head-sha SHA --reason TEXT`,
`deploy run`, `release-train status|open|hold`, `branch reset` and `audit`
(each with `--json`; `--hub-repo` names the hub repository, `branch reset`
takes `--client`). The diagnostic reads are `fleet [--client ID]` (the client
list, or one client's runs, attention items and questions), `repos`,
`drains --hub-repo R`, `leases [--hub-repo R] [--state S]`,
`bead list --hub-repo R [--status S] [--label L] [--type T] [--parent ID]
[--query Q] [--limit N]`, `bead show --hub-repo R BEAD_ID` (with comments),
`run pane --client C [--lines N] RUN_ID` (the run's pane tail) and
`run logs --client C [--limit N] RUN_ID` (its journal tail); `supervisor run
pane|logs` is dispatched ahead of the runtime, and `supervisor run [--id ID]`
is unchanged. The governed remediation verbs are `drain add (--hub-repo R
[--note N] [--max-priority N] [--if-absent] | --client C --reason TEXT) BEAD_ID`,
`clear-exhausted --client C --reason TEXT [--override] RUN_ID`,
`kill-pane --client C [--pane P] --reason TEXT [--override] RUN_ID`,
`lease abort --reason TEXT [--override] LEASE_ID`, and `bead create
[--dedup-key K] [--fixes-bead ID] [--override]`. `bead create --due DATE`
(`YYYY-MM-DD` or RFC 3339; anything else exits 2) files a chore only a person
can do: it sets `metadata.due_at` (RFC 3339 UTC; a bare date is due through that
UTC day, so it is stored as the next day's midnight) and the `human-chore` label. They call the hub routes
under "Server-backed supervisor actions" in `docs/scheduler-web.md` with the
hub admin token (a supervisor token cannot use `pr merge --override`; `bead
unblock --reason TEXT [--approval ID]` clears a parked bead only when its
blockers closed and, for a deploy or `never_unattended` bead, an approved
decision targets it), print a summary or the hub's reply (text is scrubbed of
terminal escapes), and exit `1` with the hub's code and message when it refuses (the hub's error document is
also on stdout with `--json`); a `409` `budget-exceeded`, `guardrail-blocked` or
`duplicate-fix-bead` and a `501` from a worker too old for the relay add a
`hint:` line saying what to do instead; a malformed command exits `2` before
any request. Repositories default to
`patch-only`, and `ReleaseTrainWatcher` returns a repository to `patch-only`
silently on a new `.0` tag (audit row and SSE event, no approval card); an
admin opens the capability window with `release-train open` or merges a green,
clean held PR directly with `pr merge --override` while keeping `patch-only`.
With `[server]` off the runner keeps the local flows described above.

`lotan supervisor attach [--id ID]` opens a terminal UI on the runner's attach
socket (falling back to focusing a live interactive supervisor pane when no
attach socket is listening). It first checks that the socket sits in the private supervisor directory,
then prints the header (session generation, context meter against the trim
watermark, active skills and plugins, in-flight subagents, pending approvals,
recycle state) followed by the recent transcript, and streams the assistant's
output, wakes, tool calls, approvals and a one-line status bar whenever it
changes. Everything the supervisor says is stripped of terminal control
sequences before it is printed. A missing socket (with no live supervisor pane) or a refused connection exits
`2` saying no supervisor is running; a runner that goes away mid-session exits
`2`. Input is line based:

| Input | Effect |
|---|---|
| `<text>` | send a message (steered into an active turn) |
| `/approve [id] [note]`, `/reject [id] [note]` | decide a pending approval; the id may be omitted only for a bare `/approve` or `/reject` with exactly one pending; a given id the supervisor does not know is refused |
| `/trim` | trim the harness context now (neither harness has an on-demand trim; `agy` recycles at the watermark instead) |
| `/recycle` | recycle the session once subagents and approvals have drained (`/recycle` while a recycle is already pending and a turn is active forces abort and recycle) |
| `/wake` | wake the supervisor |
| `/self-release` | run the self-release flow now (an approved self-release card also resumes it at once) |
| `/status`, `/help` | redraw the header, list the commands |
| `/quit` | detach; the runner keeps running (end of input detaches too, after pending commands are acknowledged) |

`lotan supervisor approve [--id ID] [--note TEXT] [--json] APPROVAL_ID` and
`lotan supervisor reject ...` decide a pending approval card on the running
supervisor's attach socket, exactly as `/approve` and `/reject` do, and exit `2`
when no supervisor with that id is running. `lotan supervisor answer --client
CLIENT_ID [--run RUN] --question-id QID --answer TEXT` answers a remote
repository's pending `lotan ask` question through the Hub (`[server] enabled =
true`); a scheduler question omits `--run`. A local repository's question is
answered with `lotan --repo ROOT answer` as usual. Inside the supervisor runtime
(`LOTAN_SUPERVISOR_RUNTIME=1`), `lotan answer` writes `role = "supervisor"` and
refuses `--admin-only` questions without touching the journal, and `lotan
supervisor answer` refuses `--admin-only` questions before relaying regardless
of the Hub credential in use (including admin-token fallback) and reopens any
matching `answered` question escalation to `needs_decision` with direct-answer
guidance when refused locally or by the Hub (HTTP `403` or `409` with error code
`refused`) only while the question is still pending in Hub state (re-reading Hub
state after the refusal and failing open to reopen if that read fails; not-pending
replies are HTTP `409` `refused` per the Hub answer spec and do not reopen once
the question is gone from state, nor do transient `409` `client-offline` replies). The
`supervisor` role is allowed on routine (non-`admin_only`) worker questions
without a tracker read, is refused on `admin_only` questions, and never approves
a deploy.

`lotan supervisor escalation` keeps the supervisor's open escalations in the
runtime state (`lotan.supervisor.escalations/v1` for `list`,
`lotan.supervisor.escalation/v1` for the others; exit `2` on a usage error, an
unknown id or a store failure). It writes the store directly, so no running
supervisor is needed:

- `list [--disposition all|needs_decision|triaging|parked|answered]
  [--severity all|sev1|sev2|sev3] [--json]` prints the open records, oldest
  first (default `all`; text output tags the severity and a parked, triaging
  or answered disposition, e.g. `[sev1]`, `[parked]`).
- `record --kind KIND --summary TEXT [--flow F] [--repo R] [--target T]
  [--diagnosis TEXT] [--recommendation TEXT] [--action clear-exhausted|reply|close-bead|owner-decision]
  [--client ID] [--run ID] [--bead ID]` upserts a record keyed by flow, kind, repo
  and target, or else by subject, or else by the same `alert:` cause in the same
  repository, so it updates a seeded card instead of duplicating it (an MCP
  alert's `alert-sev1` and its later `alert-needs-human` record are one card). The classification flags `--at-risk
  production|data|redundancy|security|release` (repeatable), `--impact TEXT`,
  `--blocking`, `--alert-severity WORD`, `--alert-state WORD`,
  `--condition-rank N` and `--cause CAUSE` derive its severity; on an answered
  subject the record stays `answered` unless the state got worse.
- `update [...fields] [--escalate] ESCALATION_ID` enriches an open record by id
  (the same fields and classification flags); it never changes its flow, kind,
  repo or target. `--escalate` promotes a `triaging` record to
  `needs_decision` (the LLM verified an operator-only gate).
- `answer --text TEXT [--chore-bead BEAD_ID] ESCALATION_ID` records an
  operator's answer: the record turns `answered` and its subject stays quiet
  until its state gets worse (`--chore-bead` is kept with the answer as
  metadata). Answered escalations close automatically once their referenced
  approval card, deploy/release run, or bead closes. When the record or its
  subject memory already carries a Hub
  answerer and role, local `escalation answer` preserves that attribution and
  its `information only` mark; clearing an operator's `information only` mark
  requires an admin answer through the Hub.
- `resolve [--reason TEXT] [--cause-gone] ESCALATION_ID` closes an open
  record into `recently_closed`; `--cause-gone` also forgets its subject's
  answer, so a recurrence is a new episode.
- `park [--reason TEXT] [--resume-condition TEXT] [--expires-at RFC3339] [--operator-ack TEXT] [--json] ESCALATION_ID` parks an
  open record without resolving it. Silently parking a `sev1` escalation is
  refused unless either a future `--expires-at` timestamp (which auto-reopens
  the escalation when it elapses, capped at 72 hours unless `--operator-ack` is
  also supplied) or `--operator-ack` is supplied.
- `unpark [--json] ESCALATION_ID` returns a parked record to `needs_decision`.

Every text field the store writes (record, update, park) is passed through
`redact.Secrets` before it is control-scrubbed and bounded.

The `lotan-supervisor` and `lotan-supervisor-unblock` skills enrich each
`[escalation <id>]` they escalate and resolve it once handled.

`lotan supervisor triage extend [--json] ID` gives a `triaging` escalation, or a
question in triage, one more `triage_extend_seconds` (default `180`) before it
fails open to the operator (`lotan.supervisor.triage/v1`: `id`, `target`
`escalation|question`, `deadline_at`, `triage_extended`). It extends once; a
second call, an id no longer in triage or an unknown id exits `1` and changes
nothing, and a usage or store failure exits `2`. It writes the store directly.

`lotan supervisor question escalate [--reason TEXT] [--json] QUESTION_ID` hands a
worker question the supervisor LLM is triaging to the operator (see [Interactive
prompt panes](#interactive-prompt-panes)): it marks the question's record in the
runtime state (recording the optional `--reason` for the prompt pane), and the
running supervisor opens its prompt pane on its next prompt pass. It writes the
store directly (`lotan.supervisor.question-escalation/v1`); exit `2` on a usage
error, a question the supervisor does not track, or a store failure.

### Interactive prompt panes

While `supervisor run` is up, every pending `lotan ask` question in its scope
(the repository inside one, else every registered repository and Hub client) and
every pending approval card gets its own interactive prompt pane: a short-lived
agent that puts the question or card to you with its question tool (`ask_question`
under `agy`, `ask_user_question` under `pi`) and records your answer with exactly one `lotan` command (`answer`, `supervisor
answer`, or `supervisor approve`/`reject`). The reconciler runs at startup, every
15 seconds and right after an approval changes. Under the default `agy` harness
the pane runs `agy --model <interactive_prompt_model> --mode auto -i
<instruction>` (no `--model` when that is `""`); under `pi` it runs `pi --model
<m>`, where `<m>` is `interactive_prompt_model`, else `model`, else
`anthropic/claude-opus-5-5`.

- **Questions are triaged first:** a new pending question does not open a pane
  at once. It first wakes the supervisor LLM with a structured
  `lotan.supervisor.question/v1` wake (repo, client id, run, bead, question id,
  question text, options and `admin_only`, inside `<untrusted-question-data>`). The LLM
  answers routine and safe reversible unblock questions itself, which closes the
  question with no pane ever opening, or runs `lotan supervisor question escalate
  --reason "<why operator is needed>" QUESTION_ID`, which opens the pane on the
  next pass with that reason attached. `admin_only` questions skip LLM triage
  and go straight to the owner immediately. Question triage wakes jump ahead of
  other pending wakes in the supervisor queue so they flush first at the next
  turn boundary. While prompt panes or question triage are
  active, the status collector suppresses duplicate `status:question:*` wakes so
  every question goes through this structured triage path once. The question is
  also handed to the owner when `question_triage_timeout_seconds` (240) pass
  after the wake was delivered (or at most 60 s — capped by
  `min(triage_max_queue_wait_seconds, 60)` — while it waits undelivered behind
  an active turn; `lotan supervisor triage extend QUESTION_ID` adds
  `triage_extend_seconds` once), when the harness is down, or when the wake
  cannot be delivered: triage always fails open to the operator. Approval
  cards are never triaged.
- **Hub escalation & headless hosts:** whenever a question is handed to the
  owner (on both desktop hosts with a prompt-pane launcher and headless hosts
  without one), the runner opens a `needs_decision` escalation (flow `question`,
  kind `worker-question`, target the question id, action `reply`) carrying the
  question's own text, resolved automatically once the question is answered. On
  headless hosts, question triage still runs (unless
  `question_triage_timeout_seconds = -1`) and the runner never creates the prompt
  directory. For an `admin_only` question, the escalation guides an admin to
  answer the question directly in the Hub Questions view (or locally with
  `lotan answer`), answering the escalation card itself is refused, and any
  still-pending `admin_only` question whose escalation was marked `answered` is
  reopened to `needs_decision`.

- **When panes open:** only when the backend is an explicit choice: `[supervisor]
  multiplexer` or `[multiplexer] backend` names one (outside a repository the
  user-global `[multiplexer]` table counts), or `supervisor run` itself runs
  inside herdr-core, herdr, zellij or tmux. Never on `headless`, and never on the
  bare zellij fallback of an unconfigured host; the runner logs
  `interactive prompt panes off: <reason>` once instead.
- **Where they open:** on herdr-core, a detached terminal labelled
  `lotan.prompt_supervisor` and `lotan.prompt_key` in the configured
  `herdr.space`, outside every fleet tab; it is not a fleet pane and never takes a
  `max_panes` slot. On tmux and zellij it is a pane in a tab of its own, on herdr
  in a workspace of its own.
- **What the agent sees:** the full prompt is written to a private `0600` file
  under `~/.lotan/supervisor/prompts/` (a `0700` directory). The agent's argv
  only names that file, so the command line stays one short line. Every value in
  the file is stripped of terminal controls and bounded; the file is removed when
  its item resolves.
- **Lifetime:** a pane closes when its item is answered or decided anywhere (the
  pane, the web console, the attach UI or the CLI). Pane records live in
  `runtime-state.json`, so a restarted runner neither loses nor duplicates them;
  on herdr-core it also adopts a labelled terminal it has no record of. A dead
  pane is relaunched, at most 3 launches per item, failed launches included;
  after that the item is given up (logged once) and must be answered with the
  CLI.
- **Credentials:** the pane starts as `env -u LOTAN_SERVER_TOKEN_FILE -u
  VAULT_TOKEN ...`, also unsetting every `VAULT_*` or `LOTAN_*` variable whose
  name contains `TOKEN` or `SECRET`, as for the harness, so Hub and Vault
  credentials in the runner's environment never reach the agent. A `supervisor
  answer` run from the pane reads the Hub token from `[server] token_file`.

The default agent is `agy --model <interactive_prompt_model> --mode auto -i`
(`--model` omitted when `interactive_prompt_model` is `""`); under `harness = "pi"`
it is `pi --model <m>` with `<m>` as above. `interactive_prompt_command`
replaces that argv; the instruction naming the prompt file is appended as its last
argument. `interactive_prompt_enabled = false` turns the panes off.

### Vault renewer

`[supervisor.vault] enabled = true` starts a pure-Go renewer inside `supervisor run`;
no `vault` binary is required, and it runs on the local host only. It renews the
current token once when the runner starts and then every `renew_interval_minutes`,
through two Vault API calls:
`GET /v1/auth/token/lookup-self` and then `POST /v1/auth/token/renew-self`.

- **Address:** `[supervisor.vault] address`, else the deprecated
  `[supervisor.runtime] vault_address` (copied into the Vault settings when no `[supervisor.vault]`
  address is set), else `VAULT_ADDR`. It must be `https://` (or a loopback `http://`)
  and is checked with the same rule as every other endpoint.
- **Token:** read fresh on every renewal, so a `vault login` takes effect at the next
  tick. When `[supervisor.vault] token_file` (a path, `~/` expanded) is set, it is the sole
  token source: a missing or unusable file is a reauthentication need. Only when it is unset
  does the order fall back to `VAULT_TOKEN`, then `~/.vault-token`. A token file that is a
  symlink or larger than 4 KiB is refused.
- **Transport:** the shared `internal/netutil` HTTP client, so the proxy settings and
  `LOTAN_CA_BUNDLE` apply, with `VAULT_CACERT` and `VAULT_CAPATH` added as extra trust
  roots, `VAULT_NAMESPACE` sent as `X-Vault-Namespace`, TLS verification always on and
  redirects never followed (the token is never sent to a redirect target).
- **Outcomes:** a missing token, a `403` or a non-renewable token is a reauthentication
  need (`escalate_interactive_auth = false` logs it without waking the supervisor). Other
  failures are not logged with their error text; they raise a deduplicated supervisor wake
  (`vault:renew`, summary "Vault token renewal failed") that carries no error text, token
  or response body. Neither kind ever stops the runner.

`lotan supervisor vault --json` reports the effective settings: only `token_file` is
`~/`-expanded there, while `address` is shown as configured; `lotan config --json` shows
the raw values. The token value is never printed.

### Host hygiene

`[supervisor.host_hygiene]` is the single source of truth for `/tmp` pruning. Its
`enabled`, `tmp_dir`, `prune_percent`, `alert_percent` and `min_age_minutes` drive the
cleaner directly. The deprecated `[supervisor.runtime] tmp_cleanup_enabled` is read
only when no local layer sets `[supervisor.host_hygiene] enabled`, and it defaults to
`false` now, so a repository with neither key never prunes `/tmp`.

### Deprecated `[supervisor.runtime]` keys

`tmp_cleanup_enabled`, `vault_renew_enabled` and `vault_address` still apply, as a
fallback, to the same setting in `[supervisor.host_hygiene]` and `[supervisor.vault]`.
Each local layer that sets one prints a one-line warning on stderr, naming the file,
the dotted key and its replacement, never a value. Authoritative keys always win over
the deprecated ones. Rewrite the keys to their replacements and the warnings stop.

### Status snapshots

`status_interval_sec` drives a periodic status snapshot. Each one is assembled by the
runtime's `StatusCollector` from every target in scope: a `DrainView` instance per
drain (protojson), a human summary, and
deduplicated anomalies for a failing scheduler, a human-gated park, an unanswered
question and a `release-failed` closeout. A healthy fleet produces no anomalies.

### Multi-repo auto-scope

`lotan supervisor run` chooses its targets itself:

- **Inside a repository** (or with `--repo`/`--config`): only that repository, read
  through its layered configuration.
- **Outside one:** every Hub client (`GET /api/v1/clients`, joined with the local
  client ids) and every repository in `~/.lotan/repos.json`, each read through its
  own layered config. A repository whose config will not load is skipped with a
  warning. A Hub that is down degrades to the local repositories only.

Outside a repository the supervisor skill fingerprint covers the user-scope files
(`~/.lotan/user-assets`, `~/.lotan/overlay`, and `~`-expanded custom plugin skills)
and never the current directory, so editing one of them soft-refreshes running
supervisors.

### Hub pane digests

The Hub `HubService.PaneDigest` gRPC RPC, and `GET /api/v1/clients/{clientId}/pane-digests`
over HTTP, ask a conductor for the screen state of its panes. The conductor reads each
pane's screen from its local multiplexer (`herdr-core`, `tmux` or `zellij`; `headless`
returns none), hashes it locally to a lowercase SHA-256 hex digest, and discards the
raw text. A run driven by an ACP worker whose `worker-heartbeat.json` matches the run's
spawn token is digested from the heartbeat's `state_digest` instead, with no screen read. A
lost run, or one holding no pane, has an empty digest. Each entry carries the pane id, the digest and a `pending_question` flag, so
raw screen text never crosses the Hub. Both routes require the bearer token. A conductor
that predates the RPC answers `unsupported`, which maps to gRPC `Unimplemented` and
HTTP `501`; the unblock flow then degrades for that client without failing the tick.

## Proxies and private CAs

Every outbound HTTP client, including the OTLP exporters, the usage poller, the
supervisor and webhooks, honors `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`. It
merges PEM bundles named by `LOTAN_CA_BUNDLE` (`SSL_CERT_FILE` and
`REQUESTS_CA_BUNDLE` with the system roots. Verification is never disabled. The
hub gRPC client bypasses the proxy for loopback addresses.

## Per-repository telemetry

When a repository's effective `[telemetry] enabled` is `false`, `lotan` sends
no OTLP traffic, even if `~/.config/lotan/otlp.env` is configured, and workers
get `OTEL_SDK_DISABLED=true` with no `TRACEPARENT`. A private, owner-owned `0600`
`~/.lotan/repos/<key>/otlp.env` overrides the global file for that repository (its
directories must be `0700` and owned by you, as for the tier files);
Lotan reads the same file through `LOTAN_OTLP_CONFIG_FILE`. Exporter setup is in
[the telemetry configuration](./scheduler-configuration-zellij-1.md#the-telemetry-table).

## Migrating a committed configuration

An upgrade can make `lotan` refuse a committed file that worked before. The refusal
names the file and key and exits `2`, and nothing is read from the refused layer. Run
this checklist on each repository whose `.agents/lotan.toml` (or `.agents/scheduler.toml`),
`.agents/tiers.toml` or `.agents/lifecycle.toml` set a key listed under
[Where settings may live](#where-settings-may-live) or
[Enterprise LLM bindings](#enterprise-llm-bindings).

1. **Find the user layer and machine-local directories.** Run `lotan config --paths`
   in the checkout. `user_layer_dir` is `~/.lotan/overlay`, `repo_layer_dir` is
   `~/.lotan/overlay/repos/<owner_repo_key or repo_key>`, and `local_config` is
   `~/.lotan/repos/<repo_key>/config.toml`. Nothing is written by the command.
2. **Move each refused key.** Copy machine-local keys from `.agents/lotan.toml` to
   `local_config` (or portable user keys such as `[usage] auth_keys` and `[tracker]`
   host/port to `~/.lotan/overlay/config.toml` or `<repo_layer_dir>/config.toml`).
   Put shared provider bindings in `~/.lotan/overlay/tiers.toml` (every repository)
   or `<repo_layer_dir>/tiers.toml` (this one only). Put `[release] command`,
   `mode = "command"`, or `deploy_adapter = "deploy"` in
   `<repo_layer_dir>/lifecycle.toml`. Each user file must be `0600`, owned by you,
   and not a symlink or hard link, and every directory below `~/.lotan` must be
   `0700` and owned by you. `-m` on `mkdir -p` applies only to the last directory,
   so create the path under a `077` umask instead:
   ```sh
   (umask 077 && mkdir -p ~/.lotan/overlay/repos/<owner>/<repo>)
   install -m 0600 /dev/null ~/.lotan/overlay/repos/<owner>/<repo>/tiers.toml   # then edit it
   ```
3. **Remove the key from the committed file** and commit that change through the
   repository's normal review. Until the key is gone, the committed layer is refused.
4. **Confirm the effective values.** Run `lotan config` and `lotan verify` and check
   that the moved keys read from the user files, and that `git status --porcelain` is
   empty.

The committed `[prompts]`, `[worktree] base_ref` and `branch_template` rules also apply
to old committed values, so a path or ref that now fails must be corrected in the
committed file, not moved home.

## Limits

- The `claude`, `codex` and `generic` harnesses are validated and launched but
  have had less exercise than `pi`. Try a new one on a disposable repository
  first.
- `[git] pr_title_template` is accepted and not yet applied.
- Per-repository overlay formulas are refused; global overlay formulas go to
  `~/.beads/formulas/`. Overlay personas have no agy agent outside a repository.
