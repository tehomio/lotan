# Scheduler: Configuration Zellij (part 1)

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler.md) · [Overview](./scheduler.md) · [Next →](./scheduler-configuration-zellij-2.md)


Reaping is covered canonically under [Safety resources: Reaping](scheduler-safety-resources-4.md#reaping).

## Configuration

Layered, lowest precedence first (only `config.toml` has machine-local layers,
because only it carries machine paths such as worker commands and token files):

1. built-in defaults;
2. `~/.lotan/overlay/config.toml` — portable user-global layer (private `0600`,
   regular file, never a symlink; backed up in dotfiles);
3. `~/.lotan/config.toml` — machine-local user-global layer (private `0600`,
   regular file, never a symlink);
4. `.agents/lotan.toml` (legacy [`.agents/scheduler.toml`](../.agents/scheduler.toml)) — optional committed policy. The legacy name
   `.agents/scheduler.toml` is still read (with a one-time stderr warning)
   while `.agents/lotan.toml` is absent; a checkout holding both is refused
   as ambiguous (`config.ResolvePolicyPath`). It is judged by a default-deny allowlist (`committableKeys` in
   `internal/config/enterprise.go`): a key not on it, including every key a future
   release adds, is refused before decode with exit `2`. The migration path for
   operators is in [Migrating a committed configuration](scheduler-enterprise.md#migrating-a-committed-configuration);
5. `~/.lotan/overlay/repos/<key>/config.toml` — portable per-repository user
   layer, keyed by `<owner>/<repo>` (from `origin` on `github.com`, or
   `<host>/<owner>/<repo>` with port stripped on other hosts; lowercased; falls
   back to the 64-hex `repo_key` when `origin` is absent, local, unparseable or
   unsafe). Same private-file rule (`0600`, regular, non-symlink);
6. `~/.lotan/repos/<hash>/config.toml` (the `local_config` path `lotan config
   --paths` prints) — machine-local per-repository layer. `<hash>` is `repo_key`,
   the SHA-256 of the canonical Git common directory, so every linked
   worktree and subdirectory of one clone shares one layer while an independent
   clone of the same remote gets another; a directory that is not a Git work
   tree uses `~/.lotan/dirs/<hash>/` instead. The file must be a private
   regular file owned by you. It is the automatic machine-local layer: lotan
   never reads `<repo>/.scheduler/config.toml` any more, and refuses to start
   while legacy per-checkout state (`.scheduler/` or its config) exists, until
   `lotan init --migrate-state` moves it (see
   [Installing and checking the asset suite](scheduler.md#installing-and-checking-the-asset-suite));
7. `$LOTAN_CONFIG` (legacy `$TEVEL_SCHEDULER_CONFIG`);
8. a `--config PATH` file, which must exist;
9. `$LOTAN_WORKER_CMD` (legacy `$TEVEL_SCHEDULER_WORKER_CMD`), which overrides
   `[worker] command` only.

Each `LOTAN_*` variable wins over its legacy `TEVEL_SCHEDULER_*` spelling when
both are set; the legacy name alone still works.

`lifecycle.toml`, `tiers.toml`, `agy-tiers.toml` and `blast-radius.toml` have
no machine-local layer; they resolve in four layers: core
(`~/.lotan/user-assets/.lotan/adapters/` in consumer/user scope, or the
checkout in `tehomio/lotan`), `~/.lotan/overlay/<file>`, optional committed
`.agents/<file>`, and `~/.lotan/overlay/repos/<key>/<file>`. Overlays resolve
in two user layers only: `~/.lotan/overlay/` then
`~/.lotan/overlay/repos/<key>/` (committed `.agents/overlay/` is never read).

**Private root.** Every `~/.lotan/...` path on this page lives under
`~/.lotan`, which is refused if it is a symlink (`fspath.ActivePrivateRoot`).
The core asset directory of `tehomio/lotan` (source scope) or of the user core
root (`~/.lotan/user-assets/`) is `.lotan/`.

The tracked policy (`.agents/lotan.toml` or `.agents/scheduler.toml`) is
optional and unchanged by the home layout.
The state directory follows its own precedence, highest first: `--state-dir`,
`$LOTAN_STATE_DIR`, the `state_dir` key
of the layers, then
`default_state_dir` (`~/.lotan/repos/<repo key>/state`). `lotan config
--paths` prints `repo_root`, `repo_key`, `owner_repo_key`, `scope`,
`core_root`, `formulas_dir`, `rendered_root`, `user_layer_dir`,
`repo_layer_dir`, `local_config`, `default_state_dir`,
`effective_state_dir`, `usage_snapshot`, `usage_writer` and `pending_migration`
(paths only, never configuration values). The usage snapshot, its lease and
the usage-writer record `~/.lotan/usage-writer` (written by the lease holder,
diagnostic only) are user-wide files under `~/.lotan` and **never move
with `state_dir`**: a runtime-state override isolates a repository's ledger and
journals, not the shared snapshot.

`[zellij] session` configures the
[conductor](scheduler-conductor.md#one-conductor-one-fleet) and is documented at
the point of use in [`.agents/scheduler.toml`](../.agents/scheduler.toml);
`[multiplexer]` picks the backend those panes live in. In brief:

- **`[zellij] session`** names the session a headless conductor acts on
  instead of the environment's ambient one. Empty (the default) means
  "wherever this process finds itself," today's behaviour; `--session` on the
  command line overrides it for one invocation. Despite the table name it is
  not zellij-only: on herdr the same value is passed as `--session` and
  outranks `HERDR_SESSION` — see
  [Multiplexer backends: herdr](scheduler-multiplexer-herdr.md#session-selection).
  herdr-core has no sessions: the value is accepted there and never reaches
  `hc` — see
  [Multiplexer backends: herdr-core](scheduler-multiplexer-herdr-core.md#no-sessions).
- **`[multiplexer]`** (`backend`, default `"auto"`; `panes_per_tab`, default
  `2`) chooses the terminal multiplexer and the herdr worker-tab width.
  `backend` is `auto`, `zellij`, `herdr`, `herdr-core`, `tmux` or `headless`; `auto` picks
  herdr-core when `HC_TERMINAL_ID` is set, else herdr when `HERDR_ENV` is set,
  else zellij when `ZELLIJ` is set, else tmux when `TMUX` is set, else zellij,
  and `--multiplexer` on the command line overrides it.
  `panes_per_tab` (1 to 16) is how many workers share one herdr, herdr-core or
  tmux `<base>-slaves-N` tab and is ignored on zellij and headless — see
  [Multiplexer backends: herdr](scheduler-multiplexer-herdr.md),
  [Multiplexer backends: herdr-core](scheduler-multiplexer-herdr-core.md) and
  [Multiplexer backends: tmux and headless](scheduler-multiplexer-tmux-headless.md).

### Scheduler worker command binding

Build and Research only launch Pi. Set `[worker] command` and
`research_command` in the home-local config (`lotan config --paths`);
replace any old `agy` command or `TEVEL_SCHEDULER_WORKER_CMD` override and
keep `[worker] harness` at `pi` (other harnesses are covered in
[Multi-harness workers](scheduler-enterprise.md#multi-harness-workers)). Both
arrays start with `pi` on a trusted `PATH` or a literal absolute path ending in `/pi`, followed
by Pi flags and the workflow prompt. New claims require a valid Build command;
Research claims also require a valid Research command. Revives check the run's
own command. Existing panes are not replaced.

```toml
[worker]
command = ["pi", "--model", "{model}", "--thinking", "{effort}", "Run the lotan-build skill for {bead}. {grants}"]
research_command = ["pi", "Run the lotan-research skill for {bead}. {grants}"]
# Optional local-only override for read-only epic acceptance panes; falls back to
# `command` with AcceptanceGrantsSentence expanded into {grants} when unset.
# acceptance_command = ["pi", "--model", "{model}", "--thinking", "{effort}", "Run the lotan-epic-acceptance workflow for {bead}. {grants}"]
```

Worker argv, `usage.auth_file`/`usage.auth_key`, and
`antigravity.publish_mixed_cache` cannot be committed;
`[worker.env]`, `worktree.setup_commands`, `usage.auth_keys` and
`usage.provider_weights` may be. `[antigravity] default_family` does not
route scheduler panes. native quota observation
is on by default in subscription mode (`[antigravity] publish_mixed_cache = true`,
local opt-out `false`, unpolled in API mode) and feeds the `google-ai-ultra`
throttle provider, which gates Pi pane admission like any listed provider.

#### Worker environment (`[worker.env_policy]`, local-only)

A worker's agent no longer inherits the scheduler's whole environment.
`[worker.env_policy] mode = "scrub"` (default) keeps only a safe baseline
(`PATH`, `HOME`, `USER`, `SHELL`, `TERM`, `TMPDIR`, `LANG`/`LC_*`, `TZ`,
`XDG_*`, `EDITOR`, proxy and CA variables, Go/Rust/Node/Python toolchain
locations, `MISE_*`, `GIT_CONFIG_GLOBAL`, `GIT_AUTHOR_*`, `GIT_COMMITTER_*`)
plus names or `PREFIX*` patterns in `allow`; `AWS_*`, `VAULT_*`,
`SSH_AUTH_SOCK`, `KUBECONFIG` and other credentials therefore reach a worker only
through `allow` or `[worker.env]`. `deny` always wins over `allow`.
`mode = "inherit"` restores the full ambient environment minus `deny`. A local
`[worker.env]` key that `deny` matches is refused at `config.Load`, naming
`worker.env.<key>`.

The child's environment is layered, later winning: scrubbed ambient,
`TEVEL_SCHEDULER_*`, `LOTAN_GIT_{MERGE_STRATEGY,COMMIT_SIGNING,SIGNOFF,CO_AUTHORED_BY}`
(from `[git]`) and `LOTAN_EXTERNAL_REF`, `[worker.env]`, the provider binding's
harness variables (`harnessEnv`, which therefore wins over a colliding `[worker.env]`
key), the consumer asset-root variables (`LOTAN_ASSETS_ROOT`,
`LOTAN_RENDERED_ROOT`, `LOTAN_TRACKER_DIR`, `LOTAN_OPENSPEC_ROOT`, and
`BEADS_DIR` when the tracker is externalized) in consumer scope,
`LOTAN_TRACKER_IDENTITY` (the launcher's tracker shape, host and port; see
[Tracker identity](#tracker)), telemetry,
then the
immutable `TEVEL_SCHEDULER_SPAWN`, `TEVEL_SCHEDULER_USAGE_FILE`,
`LOTAN_SPAWN_BUDGET_SECONDS` and `LOTAN_PR_BASE_BRANCH`. When
`[git] commit_signing` is `off` or `human-handoff` the worker also gets
`GIT_CONFIG_PARAMETERS='commit.gpgsign=false'` so an unattended commit never
waits on a hardware-key prompt. When the repository's effective `[telemetry]
enabled` is `false` the worker gets `OTEL_SDK_DISABLED=true` and no
`TRACEPARENT`, `LOTAN_OTLP_CONFIG_FILE` or
`OTEL_EXPORTER_OTLP_*`, whatever their source; when it is enabled and the
repository has a private `otlp.env`, the worker gets `LOTAN_OTLP_CONFIG_FILE`
naming it. An ambient
`OTEL_SDK_DISABLED=true` is the operator's kill switch and is honored the same
way, even under `scrub`. Under `scrub`, an env-only OTLP setup (`OTEL_*` in the
scheduler's environment) reaches the worker only with `allow = ["OTEL_*"]` or a
repository `otlp.env`. A `GIT_CONFIG_PARAMETERS` set in `[worker.env]` replaces
the injected `commit.gpgsign=false`, so include it yourself if you need it.

`[telemetry]` (Go-only) is stricter still: every key except `enabled`,
`namespace` and `[telemetry.attributes]` decides which credential is read and where it is
sent, so it may only come from a layer git does not share. See
[The `[telemetry]` table](#the-telemetry-table) below.

Placeholders `{bead}`, `{title}`, `{worktree}`, `{run_dir}`, `{journal}`, `{repo}`
and `{grants}` expand in arguments, not the executable. The scheduler wraps Pi in
`lotan worker`, which brackets the agent with `worker.started` /
`worker.finished` events and exports `TEVEL_SCHEDULER_RUN`,
`TEVEL_SCHEDULER_JOURNAL`, `TEVEL_SCHEDULER_STATE_DIR` and
`TEVEL_SCHEDULER_REPO` so an agent that knows about the scheduler can report in
with no arguments. Scheduler-launched wrappers also export
`TEVEL_SCHEDULER_SPAWN`, the per-spawn token the scheduler minted for that
wrapper (the same value journalled as `run.spawned`/`run.revived` data
`spawn`); the own-run guard on `blocked`, `exhausted` and `done --bead-status`
other than `closed` compares it (`done` for a closed bead is unguarded). It is
not a secret or credential: same-user code can read it from the journal, `ps`
argv and `/proc` environ. It is a guardrail against a careless
`env -u TEVEL_SCHEDULER_RUN`, not authentication.

Every worker variable is exported under its canonical `LOTAN_*` name and,
while legacy readers remain, its legacy name with the same value:
`LOTAN_RUN`/`TEVEL_SCHEDULER_RUN`, `LOTAN_JOURNAL`, `LOTAN_STATE_DIR`,
`LOTAN_REPO`, `LOTAN_SPAWN`, `LOTAN_USAGE_FILE` beside their
`TEVEL_SCHEDULER_*` names, and `LOTAN_SPAWN_BUDGET_SECONDS`,
`LOTAN_PR_BASE_BRANCH`, `LOTAN_EXTERNAL_REF`, `LOTAN_GIT_*`,
`LOTAN_*_ROOT` and the rest beside their `LOTAN_*` names. A layer that sets
both spellings exports its `LOTAN_*` value. The scrubbed baseline keeps both
`LOTAN_CA_BUNDLE` and `LOTAN_CA_BUNDLE`.

`{model}` and `{effort}` expand to the pane persona's provider-qualified route
and thinking value from the active Pi profile, not its interactive defaults:
the orchestrator persona in `[worker] command` (Build), and `[worker]
research_persona` in `research_command` (Research). `{model}` and `{effort}` in
`research_command` resolve, and are refused, under the same conditions as a Build command's (at spawn time). Without either placeholder, there is
no persona resolution or journal attachment. Missing effort only refuses a
command that uses `{effort}`; there is no default.

`[worker] research_persona` (default `architect`) names the persona every
scheduler-dispatched Research pane starts on, and whose binding `{model}` and
`{effort}` in `[worker] research_command` read. It has the same shape and layer
rules as `orchestrator_persona` (a persona name matching
`^[a-z0-9][a-z0-9-]*$`, refused at load naming its layer otherwise). The
orchestrator floor does not apply to a Research pane. A Research spawn or revive
whose `research_command` uses `{model}` or `{effort}` is refused under the same
conditions as a Build spawn below, naming `[worker] research_persona`; a
`research_command` with neither placeholder runs on `anthropic` with no persona.

`[worker] orchestrator_persona` (default `build-orchestrator`) names the persona
every Build pane starts on, and whose binding `{model}` and `{effort}` read. It
names a persona, never a model: a value not matching `^[a-z0-9][a-z0-9-]*$` (a
model route such as `vendor/model`, uppercase, an empty string, whitespace) is
refused at load, naming the layer that set it (the last layer to set it). Any
layer may set it; the committed `.agents/scheduler.toml` documents the key in a
comment only, so an older binary still loads it, and the local layer overrides
it. The bead's `persona:<name>` label is never read for the pane, and there is no
fallback persona.

`[worker] fallback_persona` is retired: any value is ignored with one warning
per file that sets it.

A spawn or revive of a Build pane whose command uses `{model}` or `{effort}` is
refused as a configuration error, and the claim is released, when:

- the active harness binding (`.pi/settings.json`) cannot be read or is not valid
  JSON;
- the orchestrator persona has no model in it (or no model for the provider the
  pane is routed to);
- the command uses `{effort}` and the persona has no effort for that provider;
- the persona's binding for that provider fails the orchestrator floor
  (`adapters.OrchestratorFloor`): its model equals the model of a mechanical
  persona, `workflow-mechanic` or `release-mechanic`, or either side has no model
  to compare.

Every refusal names `[worker] orchestrator_persona`, the persona and the settings
path. No other persona is tried and no default model or effort is substituted. A
scheduler that runs before `.pi/settings.json` carries the persona therefore
refuses every such spawn (see the rollout window in
[Pane model](./scheduler.md#pane-model)). The journalled fields are in
[Pane model journal fields](./scheduler-configuration-zellij-2.md#pane-model-journal-fields).

`[worker.limits]` configures the [three resource-limit layers](scheduler-safety-resources-2.md#resource-limits)
the wrapper applies to a pane before it hands off to the agent:

| Key | Default | Refused at load when |
|---|---|---|
| `cpu` | `true` | — |
| `reserve_cores` | `2` | negative |
| `nice` | `5` | outside `0..19`, or negative — see below |
| `cgroup` | `false` | — |
| `memory_high` | `""` (not requested) | not a systemd size (`8G`, `512M`, `max`, `infinity`) — see below; also refused if it resolves to zero |
| `memory_max` | `""` (not requested) | same as `memory_high`, including the zero refusal |
| `memory_swap_max` | `"0"` | not a systemd size (`8G`, `512M`, `0`, `max`, `infinity`) — see below; zero **is** valid here — it is the default, and means "no swap" |

`nice` is a niceness **increment** handed to `os.nice()` on the wrapper, not
an absolute niceness — `os.nice` adds to the process's current value rather
than setting it, so the kernel's `-20..19` scale describes the *result*, never
this field. The loader constrains it to `0..19`: `0` means "do not renice",
and `19` is the largest increment that can still change anything, since
niceness saturates there. A negative increment would *raise* a worker pane's
priority, the opposite of what this layer exists to do — it used to merely
fail unprivileged (a `PermissionError`, journalled `dropped`), but that safety
was a property of who the scheduler happens to run as, not of the value
itself, so it is refused at load instead.

The three `memory_*` keys are handed straight to `systemd-run`'s
`-p MemoryHigh=…` / `-p MemoryMax=…` / `-p MemorySwapMax=…`, so the loader
accepts exactly what those properties accept: a bare byte count, an optional
`K`/`M`/`G`/`T` suffix, or the literal `max`/`infinity` — and it **rejects a
percentage**. That is deliberate, not an oversight: `systemd` itself would
accept a percentage and read it as a fraction of *physical* memory rather than
of any per-pane budget, which is a scope decision this change did not take
(tracked as a follow-up). A typo here is refused at load rather than reaching
`systemd-run`, because a rejected property still lets the spawn through — the
command exits fine and the pane runs with no memory limit and no error, which
is exactly the silently-unlimited failure the whole layer exists to catch.
`memory_high` and `memory_max` additionally refuse a literal zero (`"0"`,
`"0G"`, …): `MemoryMax=0` OOM-kills a pane the instant it starts and
`MemoryHigh=0` reclaims it to a standstill, so zero would disable the whole
fleet rather than uncap it — use `max` for "no limit," or leave the key empty
for "not requested." `memory_swap_max` is the one exception: `"0"` is its
documented default and means "keep this pane out of swap entirely," which is
a real, intended value there.

Committed policy (`.agents/scheduler.toml`) fills in real numbers
(`memory_high = "8G"`, `memory_swap_max = "0"`) but leaves `cgroup = false` —
the values sit ready and inert until a host that has actually verified
delegation flips the switch locally, in the home-local layer (the `local_config` path `lotan config --paths` prints). See [Why L2
ships off by default](scheduler-safety-resources-3.md#why-l2-ships-off-by-default). `lotan config`
prints the fully resolved `[worker.limits]` table, and what a given spawn
actually got is reported truthfully afterward in the `worker.limits` journal
event (`applied` / `dropped` / `unknown` — see
[Resource limits](scheduler-safety-resources-2.md#resource-limits)).

#### OS sandbox (`[worker.sandbox]`, local-only)

`[worker.sandbox] backend` wraps the worker's agent in an OS sandbox. `"none"`
(default) runs it unwrapped. `"sandbox-exec"` (macOS Seatbelt), `"bwrap"`
(Linux bubblewrap) and `"command"` (an operator argv prefix) are explicit;
`"auto"` picks `sandbox-exec` on macOS and `bwrap` on Linux.

Writes are confined to the run's worktree, the Git common dir, the run's state
directory, the temp dir (`/tmp` and `TMPDIR`) and `extra_rw_paths`; everything
else is read-only. The private app roots `~/.shachar` and `~/.lotan` are denied
by default: the agent sees only an empty `0700` tree holding its own run
directory, the usage snapshot and, read-only and each only when it exists, the
user core (`~/.lotan/user-assets`), the repository's rendered root, its own user
layer (`~/.lotan/overlay/repos/<key>`) and the user layer's `skills/`,
`workflows/`, `personas/` and `scripts/`. The user layer's config files, other
repositories' layers and every server token stay hidden. Credential and
history locations are masked on both backends (hidden by `--tmpfs` under
`bwrap`, denied by the Seatbelt profile), including `~/.ssh`, `~/.aws`,
`~/.gnupg`, `~/.kube`, `~/.config/gcloud`, `~/.azure`, `~/.vault-token`,
`~/.netrc`, forge and package tokens (`~/.config/gh`, `~/.git-credentials`,
`~/.npmrc`, ...), shell and REPL histories, the `otlp.env` files under `$HOME`
and `$XDG_CONFIG_HOME`, and the auth of other agent harnesses. Only the active
harness keeps its own auth. Symlinks are resolved before masking.
`extra_ro_paths` and `extra_rw_paths` accept a leading `~/`; tracker or asset
directories outside the worktree that the agent must write belong in
`extra_rw_paths`. A consumer repository's externalized tracker and OpenSpec roots
are writable automatically, so they do not need an entry. Paths inside a private
app root are ignored there; the private-root allowlist is fixed.

`allow_credential_paths` re-exposes an operator-chosen credential read-only,
after the masks. It refuses `~`, `~/.shachar`, `~/.lotan`, `server.token`, a
custom `[server] token_file`, the hub admin token file (`[server]
admin_token_file` or `$LOTAN_HUB_ADMIN_TOKEN_FILE`), and any symlink resolving
to them. Those token files are also unreadable inside the sandbox.

The Git metadata an agent must not write is read-only inside the sandbox:
`<git-common-dir>/{hooks,config,info,modules}`, each
`worktrees/<name>/config.worktree`, the `commondir` file, and a linked
worktree's `.git` file. Objects, refs, logs and the index stay writable so
commit and push still work. A path that does not exist yet is not created on
the host. Under `bwrap` it is therefore not protected, so an agent can create
it (for example a `hooks/` directory in a fresh gitdir). Seatbelt denies it.

`network` has four postures.
`"full"` (default) allows all traffic. `"none"` unshares the network (`bwrap`)
or denies it (`sandbox-exec`). `"isolated"` (Linux `pasta` + `bwrap`) runs the
agent in a private network namespace with no default host-port forwarding and
automatic loopback DNS forwarding whenever host `/etc/resolv.conf` names a
loopback nameserver (IPv4 or IPv6, e.g. `systemd-resolved` at `127.0.0.53`,
`127.0.0.1`, `::1`); on macOS, `sandbox-exec` cannot provide `"isolated"` and
fails closed.
`"proxy-only"` lets the agent reach only an
in-process relay to an upstream HTTP(S) proxy, which the sandbox starts for the
run. Under `sandbox-exec` the relay listens on `127.0.0.1:<ephemeral>` and the
profile allows only the relay's loopback port. Under `bwrap` the network is unshared and the
relay runs over a `0700` Unix socket bind-mounted into the sandbox, with the
hidden `_sandbox-proxy-bridge` helper in front of the agent. The upstream is
`[worker.sandbox] proxy` if set, else `HTTPS_PROXY`, `https_proxy`, `HTTP_PROXY`
or `http_proxy`. `proxy-only` without an upstream fails closed, and so does an
upstream that targets the local `shachar-server`. The `command` backend
substitutes `{worktree}`, `{run_dir}` and `{repo}` in each element of `command`,
puts the result before the agent argv, and leaves confinement (including
`network`) to the template, which must exec its trailing argv.

On Linux, `bwrap` always runs the agent in fresh PID, IPC and UTS namespaces
and a new session (`--new-session`, so it has no controlling terminal). The
`command` and `sandbox-exec` backends do not add these.

`proxy`, `allow_credential_paths` and `allow_host_ports` are local-only and validated at load: `proxy` (default `""`) is an
`http://` or `https://` URL with a host, an optional port `1..65535` and no
path, query or fragment; `allow_credential_paths` (default `[]`) lists
absolute or `~/` paths, never bare `~`, relative or empty; `allow_host_ports`
(default `[]`) lists host-loopback TCP ports (`1..65535`) explicitly forwarded
into an `"isolated"` namespace and is refused if any entry targets the local
`lotan-server` port. A loopback `[tracker] server_port` (`shape = "server"` with
a loopback `server_host`) is forwarded automatically under `"isolated"` unless
it matches the local `lotan-server` port. A committed
`.agents/lotan.toml` that sets `allow_host_ports`, `network`, `proxy` or
`allow_credential_paths` is refused, and an invalid value is
refused naming the key and never echoing the value (a proxy URL may carry
`user:password@`). `shachar config` prints `proxy` with any userinfo replaced by
`redacted@`. Consumer onboarding and the sandbox checks are described in
[scheduler-enterprise.md](./scheduler-enterprise.md#os-sandboxing).

The sandbox never degrades silently: a missing `sandbox-exec`/`bwrap`/template
program, `auto` on an unsupported OS, or an unknown home directory makes the
wrapper journal `worker.failed` and exit `127` without starting the agent.
Otherwise it journals `worker.sandbox` (`backend`, `network`, `active`,
`spawn`) before the agent starts. Like `worker.limits`, that event is the
wrapper's, so it does not count as the agent's first report. The limits prefix
(`systemd-run`) wraps the sandbox, which wraps the agent.

**Prime inside the pane, not in `worktree.setup_commands`.** The Build
workflow opens with `bd prime`; Pi starts cold and cannot read setup stdout.
Subagents get context briefs rather than priming again.

Pi must load project skills, extensions and settings in a fresh worktree
without waiting at a trust prompt. If the local Pi setup requires trust,
configure it for these worktrees before unattended dispatch; setup stdout
cannot answer Pi's prompts. A pane stuck at a prompt may report
`worker.started` but remain `starting` until
[`stall.first_report_grace_seconds`](./scheduler-configuration-zellij-2.md)
(default 180s) marks it stalled.

`worktree.copy_paths` and `worktree.setup_commands` exist because a fresh
worktree inherits neither gitignored credentials (`infra/ansible/.vault_pass`)
nor per-directory tool trust (`mise trust`) — and a missing trust in particular
fails in ways that can read as a passing build.

A `copy_paths` entry is refused as a configuration error if it does not stay inside the worktree. The value being filed is the Ansible vault password, and `copy_paths` is read from a tracked file, so an escaping entry is reachable by pull request rather than only by an operator. That buys a deliberately scoped guarantee: the same tracked `[worktree]` table carries `setup_commands`, unvalidated argv run inside the worktree *after* the copy, so a config change already carries code execution in the pane (`tevel-40yik`). These checks close **config-reachable escapes of the copy target** — where the bytes go — not the config surface as a whole.

The *source* is confined too: it is read through a kernel-confined handle on the resolved repository root, so a leaf or intermediate symlink that resolves outside the repository (for example `.env -> /etc/hosts`), or a dangling source symlink, is refused as a configuration error and the fresh worktree is torn down with nothing copied. Symlinks that stay inside the repository still work (relative or absolute targets, including ones that leave the repository and re-enter it), and a non-regular source (a FIFO, a directory) is skipped. Separately, the remote derived from `base_ref` must be a bare remote name (not a URL, a local path such as `.` or `..`, or `user@host:path`), and the rendered branch name must be a safe ref, before any `git` command runs.

Two checks, both before the copy writes anything: first, `filepath.IsLocal` (`copyEntry` in `worktrees.go`) refuses an entry lexically if it is empty, absolute, or contains a `".."` that still escapes after cleaning — entries like `"gate/../../inner/x"` and `"/etc/secret"` are refused with "must be a relative path inside the worktree", while entries like `"a/../b"` (which cleans to `"b"`) or `"a/.."` (which cleans to `"."`) pass `IsLocal`. Second, `checkContainment` in `worktrees.go` resolves both the target and its parent directory through the kernel's symlink resolution (`fspath.ResolvePrefix`) and checks whether both stay inside the worktree root. If resolution fails — for example, on `EACCES` from an unreadable directory — the error propagates rather than degrading to a lexical comparison. A path component that is a regular file (`ENOTDIR`, e.g. a tracked file `infra` under entry `infra/ansible/.vault_pass`) is not a resolve failure: such a path cannot exist, so resolution walks past it like a missing component and the entry goes on to the source check, which skips it when its source is absent too. A dangling symlink on the path is explicitly refused as a config error with a message naming the entry. An entry that cleans to the worktree root itself (a spelling like `"."` or `"a/.."`), which has a parent outside the worktree, is refused with its own wording rather than the general escape message. Where all checks pass, the file is written to the entry's cleaned path under the worktree.

Separately from containment, a target that **already exists** — whatever it
is — is refused with one wording (`copy target …
already exists (mode …)`). In `lotan` the refusal is the target's open
itself — an exclusive create (`O_CREAT|O_EXCL|O_NOFOLLOW` in `copyFile2`) —
so nothing can be planted between an existence check and the write, and a
leaf symlink is never followed. Why one rule: the copy runs only from
`ensure`/`Ensure` into a worktree `git worktree add` just created (both return
before the copy when `.git` exists), so anything at the target is what the
repo tracks there — never a state the config intends, because `copy_paths`
exists for gitignored files a worktree does not inherit. That `.git` shortcut
is also why a refused copy takes its worktree down with it: `ensure`/`Ensure`
remove the tree they just created before letting the refusal out, so the next
tick re-creates it and refuses again rather than adopting a tree whose
credential never landed — and nothing an earlier entry in the same call
already copied is left orphaned on disk. The branch survives the teardown, so
that next tick's `add … -b` falls back to checking it out, exactly as it does
after any earlier run of the same bead. The one exception: the teardown
itself can fail — `git worktree remove` reports rather than raises, and both
implementations' liveness probe is deliberately fail-closed, so a tree the
probe cannot confirm gone is never reported as removed — and when it does
fail, the tree stays on disk and the error names it, because an operator has
to remove it by hand before the next tick runs; left alone, that tick's
`.git` check finds the surviving tree and silently *adopts* it instead of
refusing again.

The shapes it closes, severity-ordered: a tracked regular file (a PR can `git
add -f` one; the copy overwrote it and `git add -A` swept it to the remote —
`tevel-13jdt`), an inside-pointing leaf symlink (the copy wrote *through* it onto
the tracked page it points at), a hard link (`tevel-2bly8`, closed: it is a
pre-existing regular file), a directory (copied *into*, where the unanchored
`.vault_pass` ignore entry kept it out of any commit — the mildest shape), a
FIFO/socket/device.

A duplicated `copy_paths` entry is refused at its second occurrence by the
same rule (it is not deduplicated). A target whose source is missing is skipped
before the refusal runs (skip → mkdir → refusal → copy), so nothing is written.

**Every copied file must be gitignored, and `lotan` checks it.**
`copy_paths` exists for files the repository ignores, and the repository's
`.gitignore` (here, the unanchored `.vault_pass` entry) is the repository's own
(tracked) ignore source keeping a copied credential out of `git add -A`; any
other source that does so (below) is machine-local. So after the copy,
`Ensure` asks `git -C <worktree> check-ignore -q -- ./<path>` about every file
it actually copied, using the path the bytes **landed** at once symlinks are resolved (not
the entry's spelling). Exit 1 (not ignored) is a configuration refusal. Any
other exit means git could not answer and is a plain error. Either way the
copied files are deleted and the worktree is torn down exactly as for a refused
copy. So a pull request that drops or anchors the `.gitignore` entry makes
spawns refuse, unless another ignore source still covers the path (a user-level
`core.excludesFile`, or the repository's shared `info/exclude`, that also lists
`.vault_pass`): the check asks git, and git honours all of them. An entry whose
source is missing copies nothing and is not checked. Counting those other
sources is deliberate, because `git add -A` on the same machine honours them
too. Why a check rather than writing the entry into `.git/info/exclude`: a
linked worktree reads `info/exclude` from the repository's *common* git
directory, so that write would be permanent state in the primary checkout and
every other worktree, and it would hide a broken `.gitignore` instead of
reporting it.

The already-exists rule checks only the leaf, and containment passes a tracked
inside-pointing *directory* symlink on the path (say `infra/ansible -> docs`):
when nothing exists at the landing leaf, the copy lands inside the worktree at
`docs/.vault_pass`, and only the ignore check on that landing path stands
between it and a commit.

The containment refusals are **fail-closed** in a sense worth stating:
containment runs ahead of the source lookup and ahead of the `mkdir`, so an
escaping entry is refused with no source file present and leaves nothing
behind — not an empty directory, and not a file created at the far end of a
dangling link. The ignore guard is different: it runs after the write, so it
removes the copy it refuses (and, on any copy failure, the copies already
landed) before the worktree is torn down.

### The `[worktree]` sweep keys

Three keys under `[worktree]` govern the worktree sweep, which removes the trees
reap and the dead-worker and throttle-handoff archives leave behind once their
bead is closed:

- `sweep_enabled` (bool, default `true`) gates the scheduler's sweep: tick phase
  10.5, after reap and before spawn, at most once per 15 minutes per scheduler
  process. A hand-run `lotan tick` that no conductor serves is a fresh process
  each time, so it sweeps on every run. `lotan worktrees --apply` runs
  regardless.
- `sweep_grace_days` (whole days, default `1`) is the grace from the bead's close
  before unmerged or dirty work is saved under `refs/lotan/reaped/` and its
  tree removed, and the modification age at which scratch goes. `0` means no
  wait.
- `sweep_ref_retention_days` (whole days, default `30`) is the age at which a
  saved hidden ref is deleted.

A negative day value fails the config load, naming `worktree.sweep_grace_days`
or `worktree.sweep_ref_retention_days`. `remove_on_archive` keeps its meaning
and default and does not gate the sweep. The committed `.agents/scheduler.toml`
sets none of the three; an operator holds the loop (and a hand-run `tick`) off with `sweep_enabled =
false` in the home-local layer, which only a binary that carries the sweep
accepts. `lotan config` prints all three in its
`worktree` object after `remove_on_archive`. `lotan release --remove-worktree`
stays the existing manual removal, distinct from the sweep. The rule the sweep
applies is in [Worktree lifecycle](./scheduler.md#worktree-lifecycle).

### The `[telemetry]` table

`[telemetry]` is Go-only and holds no credential: it says whether telemetry is
on, where `lotan init` reads the export credential from, where signals are
sent and which resource attributes they carry. `credential_env` names a
variable and `credential_file` names a path; neither holds the token. A table
that sets no endpoint means no telemetry destination, and with no table at all
telemetry is enabled with no destination, so `init` configures nothing. Its
keys, with their defaults:

- **`enabled`** (bool, default `true`) — the kill switch. `false` means `init`
  contacts no credential source and writes the disabled marker to the user
  telemetry file.
- There is no `namespace` key: every signal reports `service.name="lotan"`,
  `service.namespace="lotan"`, `lotan.version` and `lotan.*` metrics and
  attributes (`gen_ai.*` and `outcome` unchanged), and `init` writes the user
  telemetry file's file-only keys as `LOTAN_TELEMETRY_*`. A config that sets
  `telemetry.namespace` is refused.
- **`otlp_endpoint`** (default unset) — the general OTLP endpoint, and
  **`traces_endpoint`**, **`metrics_endpoint`**, **`logs_endpoint`** (default
  unset) — one per signal. Each must be an absolute URL with a host, no user
  info and no control, Unicode bidi control, other format (Cf) or U+2028/U+2029
  character (raw or percent-encoded in the host), with scheme `https`, or
  `http` only to a loopback host: `localhost`, a canonical `127.x.x.x` literal
  or `[::1]`. Any one endpoint is a destination; an endpoint alone, with no
  credential source, is valid (a loopback collector needs none).
- **`traces_enabled`**, **`metrics_enabled`**, **`logs_enabled`** (bool,
  default `true`) — switch one signal off.
- **`otlp_protocol`** (default `http/protobuf`) — `http/protobuf` or `grpc`;
  anything else is refused. Under `grpc` every static header, and the
  credential header and prefix while a credential source is set, must also be
  valid gRPC metadata.
- **The credential source**, inferred from which keys are set, at most one, or
  none:
  - vault — `vault_address` (an absolute `https` URL with a host, under the
    endpoint rule's character limits), `vault_secret` and `vault_field`, all
    three or none; neither of the last two may begin with `-`. `init` reads
    the token with the operator's own Vault session.
  - env — `credential_env`, the name of an environment variable `init` reads.
  - file — `credential_file`, an absolute path `init` reads.
- **`credential_header`** (default `Authorization`, an HTTP header name) and
  **`credential_prefix`** (default `Bearer `) — the header the credential is
  sent in and what precedes it.
- **`[telemetry.headers]`** (string to string, default none) — static headers
  sent with every export. Names are HTTP header names; values carry no
  leading or trailing space and no control, format or line/paragraph
  separator character. Layers merge it key by key.
- **`[telemetry.attributes]`** (string to string, default none) — OpenTelemetry
  resource attributes added to the traces, metrics and logs of every lotan
  process, whether exported or written to the local log. Bounds and classes
  are below.
- **`local_log_max_bytes`** (integer >= 0, default `104857600`) — the disk
  cap of the local log written while telemetry is disabled; `0` writes
  nothing.

A credential source, a non-default `credential_header` or `credential_prefix`,
or a static header with no endpoint is refused, and while a credential source
is set no static header may be named like `credential_header` ignoring ASCII
case. Every refusal names the key and never echoes the value.

**Layer classes.** `enabled` and `[telemetry.attributes]` are committable;
every other key is local-only. Those keys decide which credential is read and
where every harness session on the machine sends it, so a committed
`.agents/scheduler.toml` that sets any of them, in any TOML spelling (table,
dotted key or inline table), fails the load naming the key and the local
layer. Only a layer git does not share may carry them: the home-local layer
(the `local_config` path `lotan config --paths` prints), the
environment-named layer (`$TEVEL_SCHEDULER_CONFIG`) and the explicit
`--config` file. An environment-named or explicit file that is the committed
policy under another name (a symlink or hard link) is held to the committed
rules. `enabled` resolves by ordinary layer order, so a local `false` always
beats a committed `true`. In this repository `mise run init` seeds tevel's table into the
home-local layer once, when no telemetry is configured.

**Resource attributes.** Attributes from the committed layer, and from an
environment-named or explicit file that is the committed policy under another
name, are *committed-class*: they are added only where the process's own
resource has no such key. Attributes from the home-local layer, the
environment-named layer and the explicit file are *local-class*: they are set,
replacing the process's own value, so an operator may override lotan's
attributes locally while a committed change may only add. Within a class the layers merge
key by key in layer order; a key set in both classes is reported only as
local-class, with the local value. Bounds, checked on the merged table and
again by the readers of the user telemetry file:

- at most 16 distinct keys across both classes (a key set in both counts once);
- each key matches `^[A-Za-z][A-Za-z0-9._-]{0,127}$`;
- each value is a string (an integer, boolean, array or table is refused) of
  1 to 128 bytes on one line, with no control, format, line-separator or
  paragraph-separator character.

A violation fails the load naming the key (or `telemetry.attributes` for the
key count), never the value. See
[Telemetry](./scheduler-package-notes.md#telemetry).

### `[selection] mode`

`[selection] mode` is `drains` or `legacy` (trimmed, case-insensitive; any other
value is refused at load, naming the key). Unset resolves to `drains`: the
[drain list](scheduler-drains.md) is the only source of work. `legacy` is
accepted, ignored and warned (`drains` applies) with one warning naming the last
layer that set it: `<layer path>: warning: [selection] mode = "legacy" is retired
and ignored; drains mode applies`. Any layer may set it, under the ordinary layer
precedence: the committed `.agents/scheduler.toml` (where tevel sets it), the
home-local layer, `$TEVEL_SCHEDULER_CONFIG` and a `--config` file.

### Retired keys

`[selection] include_labels`, `domain`, `domain_dimension` and `require_domain`,
every `[[fleets]]` table and `[fleet]` are accepted, ignored and warned in every
configuration, whichever layer sets them or `mode`; one is never a load error,
nor because two disagree, and the one fleet owns every run. Each key present
costs one stderr warning naming the first layer that sets it, never the value:
`<layer path>: warning: <key> is retired by [selection] mode = "drains" and
ignored`, where `<key>` is `selection.include_labels`, `selection.domain`,
`selection.domain_dimension`, `selection.require_domain`, `fleets` or `fleet`.

### `[tracker]`

Go-only (`lotan`). Holds the repository's tracker shape, host and port and the scheduler loop's interval tracker commit.

| Key | Default | Notes |
|---|---|---|
| `commit_interval_seconds` | `300` | seconds between interval commits; `0` (or negative) turns the phase off; `NaN`/`Inf` refused at load |
| `shape` | `"local"` | `"local"` or `"server"`; user layers only |
| `server_host` | none | non-empty string; needed by the server shape; user layers only |
| `server_port` | none | integer 1-65535; needed by the server shape; user layers only |

**Tracker identity.** One shared reader (`config.ReadTrackerIdentity`) resolves it:

- **Shape, host and port** come from the four user layers, in precedence order
  `~/.lotan/overlay/config.toml`, `~/.lotan/config.toml`,
  `~/.lotan/overlay/repos/<owner>/<repo>/config.toml` and the machine-local
  `~/.lotan/repos/<hash>/config.toml` (the `local_config` path
  `lotan config --paths` prints); the last layer that sets a key wins. An unset
  shape is the built-in `local`, so an identity always resolves. A per-repository
  `shape = "local"` opts one repository out of a user-wide server default (the
  server keys then do nothing). The server shape needs `server_host` and
  `server_port`; a missing, empty or out-of-range one, or an unknown shape, is
  refused at load, naming the key.
- **Inside a worker pane** the shape, host and port come from
  `LOTAN_TRACKER_IDENTITY`, which `lotan worker` sets from the user layers it read
  (`{"shape":"local"}` or `{"shape":"server","server_host":"...","server_port":N}`),
  and no user layer is opened: a sandbox masks `~/.lotan` (bwrap) or denies its reads
  (seatbelt), and `config.toml` is never exposed because `[worker.env]` may hold
  secrets. It is honoured only when `LOTAN_RUN` is set and `LOTAN_REPO` is the same
  repository (elsewhere it is ignored); a honoured value that is not exactly that
  object is refused, naming the variable, never applied in part.
- **The database** is `dolt_database` in bd's `<tracker dir>/.beads/metadata.json`,
  else in the primary checkout's (the parent of the Git common directory), so a
  linked worktree without its own copy still resolves it. A server shape with
  neither file, or without the key, is `identity-invalid`, naming the file. Lotan
  only reads that file; it never writes mode, host or port to it.
- **A tracker kept under `~/.lotan`** (the externalized `~/.lotan/repos/<hash>/tracker`
  `lotan init` creates for a checkout without `.beads/`; the same tracker-dir rule as
  the scheduler's asset roots) is always `local`.

The committed `.agents/lotan.toml` `shape`, `server_host` and `server_port`, and
`server_database` in any layer, are **retired**: the configuration still loads, one
warning per layer names the keys (never their values), and they are ignored.
`$LOTAN_CONFIG` and `--config` are not user layers either: an identity key there
draws the same warning and is ignored, so the loaded view (`Tracker.Identity`, which
the worker sandbox uses to forward a loopback Dolt port and which needs no
database) and the commit read the same layers.

In the server shape a write is durable only when `bd dolt status --json` reports
mode `external`, running, and the configured host (`localhost`, `127.0.0.1` and
`::1` are one host), port and the metadata database; anything else is
`server-mismatch`, so a `BEADS_DOLT_*` environment or `--database` pointing at
another repository on a shared server commits nothing. In the local shape the
probe must report `embedded`; writes are durable once written locally, the local
commit is best-effort, and nothing is pushed or pulled. A probe whose mode
contradicts the shape is `shape-mismatch` (a server-mode bd under the default
local shape included: set the server shape in `~/.lotan/overlay/config.toml`).
When `lotan` is missing or too old, `bead_tracker.py` resolves no identity: it
reports `identity-unavailable`, runs no probe and the claim halts.

A workflow commits the tracker at its claim and at its hand-off. The interval
commit is the third point: it bounds the window between those two, so a long
run's tracker writes are not left uncommitted for its whole length. The clock
is in memory and starts when the loop starts, so a one-shot `tick` never
commits. Caveat: in the server shape on bd v1.2.2 every write is already committed
by bd itself, so the interval probe skips the commit when its dirty-gate query
shows a clean working set (a failed gate query still commits).

The commit runs inside the tick. Each `bd` command it issues is capped at 15
seconds by a fixed package value; this cap is not a `[tracker]` key and cannot
be configured. Claim and hand-off commits keep their own longer limits. The
interval commit issues at most four commands in the server shape and two in
the local shape, so one due interval holds the tick for at most about a minute.
After a commit that is not durable, the next attempt is due a doubled interval
after the previous attempt began (so a slow attempt uses up part of its wait).
Consecutive failures double the interval again, up to eight intervals. A
durable commit resets the wait to `commit_interval_seconds`. A failure is
reported in the tick's errors as `tracker interval commit: <reason>`.

### `[usage]`

Go-only (`lotan`). Configures the
[usage throttle](scheduler-usage-throttle.md). The section is validated in full in both billing modes. Run `lotan config` to see the resolved values.

| Key | Default | Refused at load when |
|---|---|---|
| `mode` | `subscription` (omitted means subscription) | any value other than `subscription` or `api`; the error names usage.mode. Local-only: a committed `.agents/scheduler.toml` that sets it is refused before decode, naming `usage.mode` (it is not on the committable allowlist). `api` builds no subscription usage machinery (see [Usage throttle](scheduler-usage-throttle.md)) |
| `auth_file` | built-in: the agent harness's auth store under the home directory | set in the committed layer; empty, or a `~user` form (other than `~` or `~/...`); `~` expands, `~/...` expands, a relative path is joined to the repo root |
| `auth_key` | unset (the legacy one-element form of `auth_keys`: `auth_key = "k"` reads as `auth_keys = ["k"]`) | set in the committed layer; empty after stripping; `pool` (it labels the pooled usage series); set in a layer while `auth_keys` is set in another (see below) |
| `auth_keys` | `["anthropic"]` (ordered provider auth keys; the provider name is the auth key) | empty list or entry; `pool` (the reserved pool label); a duplicate; an entry that is `<other listed key>-account-<N>`; set together with the legacy `auth_key` in any layers (refused, naming both keys and both layer paths). May be set in any layer, including the committed one; a later layer's list replaces an earlier one. The first entry is the base provider; `auth_key` is the legacy single-key spelling, read as `auth_keys = [auth_key]`. `.agents/scheduler.toml` commits `auth_keys = ["anthropic", "google-ai-ultra"]`; `google-ai-ultra` is observed from Antigravity Gemini quota, not the auth store (see [The google-ai-ultra provider](scheduler-usage-throttle.md#the-google-ai-ultra-provider)) |
| `provider_weights` | each listed key weighs 1 (a table key -> positive integer; a listed key without a weight weighs 1) | a weight that is not a positive integer for a listed key. May be set in any layer, including the committed one; layers merge key by key; a weight for an unlisted key is dropped. `.agents/scheduler.toml` commits `provider_weights = { anthropic = 1, google-ai-ultra = 1 }` |
| `discover_accounts` | `true` | — (may be set in any layer, including the committed one: `false` throttles each provider on the rotation member labelled with its key only, `true` on every member of its stock rotation, at most 16; it only narrows the throttled accounts, the usage writer (the lease holder) still publishes both full rotations, and it cannot redirect a credential) |
| `poll_seconds` | `300` | less than 30, or not a valid sleep value (the interval at which the lease-holding writer samples, a follower retries the lease, and every conductor re-reads the usage snapshot) |
| `stale_after_seconds` | `900` | not a valid number (negative reads as 0) |
| `handoff_grace_seconds` | `120` | not a valid number (a negative value loads as 0) |
| `agy_fallback` | `auto` | any value other than `auto`, `off` or `force`; the error names `usage.agy_fallback` and the layer that set it. May be set in any layer, including the committed one; a later layer replaces an earlier one |

`endpoint`, `timeout_seconds` and `halted_poll_seconds` are retired. A layer that
sets one (in any layer, committed included) loads with one warning naming it, and
the value is ignored.

`enabled` is retired outright and is not an alias for `mode`. A layer that sets it,
with any value, loads with one warning naming `usage.enabled` and pointing at
`usage.mode`; the warning never shows the value, and the key has no effect. Use
`[usage] mode = "api"` to turn the subscription usage machinery off. `lotan config`
shows `mode` under `[usage]` (`usage.mode` in its JSON) and no longer shows `enabled`.

`auth_file` and `auth_key` decide which credential store the usage writer (the lease holder)
samples with and where the stock policy is found, so they may only be set
in an uncommitted layer (the local override, the environment-named file or an
explicit `--config` file); a committed layer that sets either is refused at
load, with the key named (`usage.<key> may only be set in the local layer
(~/.lotan/repos/<repo key>/config.toml, the local_config path `lotan config
--paths` prints), not in the committed .agents/scheduler.toml`, raised
where the committed layer is read in `internal/config/load.go`). The legacy
`auth_key` stays local-only for the same reason. `auth_keys` and
`provider_weights` choose among entries of the store the local layer names and
weigh them; they cannot redirect a credential, so the committed layer
(`.agents/scheduler.toml`) may set them, and the other `[usage]` keys may be set
in any layer.

A local layer that still sets the legacy `auth_key` while the committed layer
sets `auth_keys` is refused at load, with a message naming both keys and both
layers: `usage.auth_key (set in <layer>) and usage.auth_keys (set in <layer>) are
mutually exclusive: remove usage.auth_key, or replace it with usage.auth_keys in
the local layer, which replaces the committed list`. See
[Several providers](scheduler-usage-throttle.md#several-providers).

The stock rotation policy `multi-pass.json` is read from the same directory as
`auth_file` (and the repository's `.pi/multi-pass.json`); the user-wide usage
snapshot `~/.lotan/usage.json`, its lease `~/.lotan/usage.lock` and the
usage-writer record `~/.lotan/usage-writer` are fixed by the home layout. None
is a key; see [Reading the usage snapshot](scheduler-usage-throttle.md#reading-the-usage-snapshot).

The thresholds and the cap curve are deliberately not keys.

### `[antigravity]`

Go-only (`lotan`). Configures [native Antigravity quota observation](./antigravity.md#native-quota-observation) (never worker routing):

| Key | Default | Refused at load when |
|---|---|---|
| `publish_mixed_cache` | `true` | set in the committed layer (`.agents/scheduler.toml`); local-only. In subscription mode, `true` enables Antigravity quota polling by the elected conductor (and a bounded `probeAgyOnce` on one-shot `lotan tick`), publishes native windows into `~/.lotan/usage.json`, drives `cross_family` / Lotan cross-family review routing, and observes the `google-ai-ultra` throttle provider (its only effect on Pi pane admission). Set `false` in the home-local config to opt out locally, which leaves `google-ai-ultra` undiscovered so `anthropic` takes the whole width; API billing mode (`[usage] mode = "api"`) disables polling regardless and fails closed to `cross_family = false` |
| `default_family` | `""` | — (accepted for existing configs; does not route scheduler panes) |

### [spawn_budget] and [top_tier]

Go-only (`lotan`). `[spawn_budget]` sets how many seconds a spawned persona
may run. The budget of a persona resolves in this order, and the first entry
that exists wins:

1. its `[spawn_budget.personas]` entry (name → seconds);
2. the `[spawn_budget.tiers]` entry of the persona's resolved tier (tier name →
   seconds);
3. `frontier_seconds` (5400) when the persona is in the top tier;
4. `default_seconds` (3600) otherwise.

`[spawn_budget.personas]` and `[spawn_budget.tiers]` each merge key by key
across layers. A persona with no tier skips step 2. Every value must be finite
and above 0, and a persona or tier name must match `^[a-z0-9][a-z0-9-]*$`.

`[top_tier] tier` (default `frontier`) names the top tier: the tier whose
personas are frontier. A persona is frontier exactly when its resolved tier
equals that name. The tier names and their bindings come from the
[agent tier ladder](agent-tooling.md); this page
does not restate its schema. `tier` is the only top-tier key.

`[top_tier] frontier_persona` is a retired key. Any layer may still set it,
with any value: it is parsed, never validated and never decoded into a setting,
and its value is ignored. Each layer that sets it costs one stderr warning that
names that layer's file. It has no default and no effect on which tier is the
top tier. A tier name the tier ladder does not define still fails config load,
as before.

Frontier membership is the resolved tier alone: a persona is frontier exactly
when its tier on the ladder equals the top tier. There is no model-equality
fallback. When the ladder cannot be read at spawn, or the persona resolves to
no tier, the persona is not frontier, so its budget comes from steps 1 and 4
above, and the scheduler journals a note recording the cause. Every persona in
the persona set must have a tier, and a non-empty persona set needs the
shipped `.lotan/adapters/tiers.toml`; a checkout with no adapter manifest has
an empty ladder, which defines no tier and so checks nothing against it.

Each pane is handed the budget of its persona. A Build pane that resolved the
orchestrator persona (`[worker] orchestrator_persona`) is handed that persona's
budget under the order above. A Research pane uses `frontier_seconds` and
resolves no persona; a Build pane whose command uses neither `{model}` nor
`{effort}` also resolves no persona and uses `default_seconds`. The resolved value,
in whole seconds (floored), reaches the agent as the pane env
`LOTAN_SPAWN_BUDGET_SECONDS` (via `lotan worker --spawn-budget`, overriding
any `[worker] env` value). It is journalled on `run.spawned` / `run.revived` as
`spawn_budget_seconds` with `spawn_budget_persona`. `run.spawned` also carries
`tier`, the persona's resolved tier, and omits it when the persona has no tier;
`run.revived` does not carry `tier`. The scheduler backstop that enforces the
budget is in [Stalled panes](./scheduler-input-failures-2.md#the-spawn-budget-backstop).

Refusals, at load, name the key and never the value:

| Key | Default | Refused when |
| --- | --- | --- |
| `spawn_budget.default_seconds` | `3600` | not finite, or not above 0 |
| `spawn_budget.frontier_seconds` | `5400` | not finite, or not above 0 |
| `spawn_budget.personas.<name>` | none | the name does not match `^[a-z0-9][a-z0-9-]*$`, or the value is not finite and above 0 |
| `spawn_budget.tiers.<name>` | none | the name does not match `^[a-z0-9][a-z0-9-]*$`, or the value is not finite and above 0; or, when the tier ladder defines tiers, the name is a tier the ladder does not define |
| `top_tier.tier` | `frontier` | the name does not match `^[a-z0-9][a-z0-9-]*$`; or, when the tier ladder defines tiers, the name is a tier the ladder does not define |
| `top_tier.frontier_persona` | none (retired) | never refused: any value is ignored; a layer that sets it draws one warning |
| `usage.auth_keys` (see [`[usage]`](#usage)) | `["anthropic"]` | an entry is a provider that no tier in the tier ladder binds (`google-ai-ultra` is bound by the product ladder; the retired `antigravity-gemini` label is refused) |

An unknown key in either table is refused.

Every refusal that names a tier is raised only when a tier ladder defines
tiers; with no ladder nothing is checked against it.
