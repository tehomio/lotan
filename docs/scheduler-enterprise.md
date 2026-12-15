# Scheduler: enterprise and workstation setup

Shachar was built for one solo operator on a trusted LAN. This page covers the
settings that make it safe on a corporate workstation and in a company
repository: zero-commit stealth onboarding, hardened defaults, enterprise LLM
bindings, layered overlays, review policy, the forge review loop, API spend
caps, OS sandboxing and notifications. Every key named here is read by the Go
code under `internal/` and `cmd/`; the detailed reference for each table stays
in the linked page.

## Where settings may live

Layers, lowest precedence first (`internal/config/load.go`):

1. built-in defaults;
2. `~/.shachar/config.toml`, the user-global file (private `0600`, a regular
   file, never a symlink; refused otherwise without decoding);
3. `.agents/scheduler.toml`, the committed policy;
4. `~/.shachar/repos/<key>/config.toml`, the per-repository home-local layer
   (`shachar config --paths` prints the exact path);
5. `$TEVEL_SCHEDULER_CONFIG`;
6. `--config PATH`.

`$TEVEL_SCHEDULER_WORKER_CMD` overrides `[worker] command` only. Tier, lifecycle,
overlay and price files have their own layers, described in their sections below.

A committed `.agents/scheduler.toml` is refused, before it is decoded, if it
defines any of these. Each is a per-workstation decision that a merged line must
not make for every operator who pulls it:

- `[server]`, `[update]`, `[worker.env_policy]`, `[worker.sandbox]`,
  `[usage.api_budget]`, `[notifications]`, `[tracker.external]`;
- `[worker] harness`, `command`, `research_command`;
- `[forge] token_env`.

Committed `.agents/tiers.toml` likewise refuses `base_url`, `api_key_env`,
`auth_env` and `headers`. Lifecycle hooks are the exception: a committed
`[hooks]` table is allowed and runs only inside the sandboxed worktree, so review
it like code.

## Hardened defaults and homelab opt-in

The second column is the value that opts back into the pre-enterprise behaviour
of a trusted-LAN homelab. Set it only in a local layer; the `[server]` rows go in
`~/.shachar/config.toml` specifically, because that is the only layer the hub
connection reads.

| Setting | Default | Homelab opt-in |
|---|---|---|
| `[server] enabled` | `false`: the loop dials no hub | `true` |
| `[server] auto_start` | `false` | `true`, to start a missing hub |
| `[server] address` / `token_file` | `127.0.0.1:7420` / `~/.shachar/server.token` | unchanged |
| `shachar-server serve` listen and auth | loopback, bearer token (`0600`, created when absent) | `--listen :7420 --insecure-no-auth` (the server logs a startup warning) |
| `[update] auto_update` | `false`: no hourly GitHub swap | `true` |
| `[worker.env_policy] mode` | `scrub` | `inherit` (or name the variables in `allow`) |
| `[worker.sandbox] backend` | `none` | left at `none` unless you opt in |
| `[usage.api_budget]` caps | `0` (off) | the caps you want |
| `[notifications]` channels | none (the event list defaults to all five; nothing is sent until a channel is set) | your channels |

Telemetry stays on by default. To silence one repository, set
`[telemetry] enabled = false` in its home-local layer; a committed `true` cannot
override a user-global `false`.

- `[server]` is local-only and `enabled` is what makes a loop connect at all.
  It is read only from `~/.shachar/config.toml` (the user-global file). A
  `[server]` table in `.agents/scheduler.toml`, `~/.shachar/repos/<key>/config.toml`,
  `$TEVEL_SCHEDULER_CONFIG` or `--config` is decoded and shown by `shachar config`,
  but does not affect the hub connection.
  `[update] auto_update` gates the release watch, independent of `[reload]`; the
  watch also needs the reload watch (`[reload] enabled` and no `--no-reload`) to
  restart the loop onto the swapped binary. See
  [the release watch](./scheduler.md#installing-and-checking-the-asset-suite).
- Legacy per-checkout state (`.scheduler/`) makes the scheduler refuse to start
  until `shachar init --migrate-state` moves it. It previews the paths and
  counts, and acts only after a typed confirmation on a terminal, with every loop
  and `shachar-server` stopped first. `--rollback-state` reverses it.

## Stealth solo-IC setup

Use stealth when the company checkout must not contain Shachar files. Run this
inside the repository, once per checkout:

```sh
shachar init --stealth --yes
```

It writes nothing in the checkout (`git status --porcelain` stays empty and
`.gitignore` is untouched). Under `~/.shachar/`:

- core assets go to `user-assets/`, and harness assets to the harness's user
  directory, as `--user` places them;
- `bd` is initialized at `repos/<key>/tracker/` with the core and overlay
  formulas;
- adapters are rendered to `repos/<key>/rendered/`, with core pointers rewritten
  to absolute `user-assets/.shachar/...` paths, plus an activated
  `.pi/settings.json`;
- `[repo] mode = "stealth"` and `[tracker] shape = "local"` are added to
  `repos/<key>/config.toml` when unset.

`--stealth` does not combine with `--user`, `--migrate-state`, `--rollback-state`
or `--seed-local-telemetry`. Init writes no `[server]` table: the hub opt-ins stay
in `~/.shachar/config.toml`, not in `repos/<key>/config.toml`. Without `--yes` it asks on a terminal and refuses when stdin is not one.

Setup also probes the host for a sandbox. When a backend is available, init
writes `[worker.sandbox] backend = "auto"` to `repos/<key>/config.toml` if the
key is unset. When none is available, it leaves `backend` unset and prints a
warning that workers run unconfined until you install one. Re-running init
does not change an existing value. The output and JSON carry `sandbox_backend`
and `sandbox_warning`. See [OS sandboxing](#os-sandboxing).

At runtime `shachar worker` exports `SHACHAR_STEALTH=1`, `BEADS_DIR`,
`SHACHAR_TRACKER_DIR`, `SHACHAR_ASSETS_ROOT`, `SHACHAR_RENDERED_ROOT` and
`SHACHAR_OPENSPEC_ROOT`, so the agent finds its assets and tracker outside the
checkout. The sandbox must list the tracker in `extra_rw_paths` if an agent
writes there (see [OS sandboxing](#os-sandboxing)). `SHACHAR_OPENSPEC_ROOT` points at
`repos/<key>/openspec/`; init does not create it.

`[repo] mode` is `auto` (default), `stealth` or `committed`. Under `auto`, a
checkout with `.shachar/` is committed and resolves as before; one without it
reads its suite and tier ladder from `user-assets/`. Use `mode = "committed"` to
pin the repository-local layout.

For the file-level detail of each step, see
[Installing and checking the asset suite](./scheduler.md#installing-and-checking-the-asset-suite)
and [the payload roots](./scheduler-payload.md#overlays-and-stealth-asset-roots).

## Multi-harness workers

`[worker] harness` selects the agent CLI a pane runs. The default is `pi`; the
retired `agy` value reads as `pi` with a warning.

| `harness` | Command must start with | Harness-specific flags and mounts |
|---|---|---|
| `pi` | `pi` or a literal absolute path to it | `--skill <rendered>/.agents/skills`; model and effort come from `<rendered>/.pi/settings.json` |
| `claude` | `claude` or a literal absolute path | `--add-dir <rendered>/.claude` |
| `codex` | `codex` or a literal absolute path | `CODEX_HOME=<rendered>/.codex`; `-c model=…` and `-c model_reasoning_effort=…` when placeholders resolve |
| `generic` | any literal executable with no `{`/`}` and no `..` element | none |

Command validation is `requireHarnessCommand` in `internal/config/types.go`.
Research panes go through the same check. Non-Pi harnesses resolve `{model}` and
`{effort}` from the layered tier ladder, not from `.pi/settings.json`, and still
enforce the orchestrator floor (`[worker] orchestrator_persona`).

### Enterprise LLM bindings

Tiers are four layers, merged key by key (`internal/tiers/load.go`): the shipped
`.shachar/adapters/tiers.toml`, `~/.shachar/tiers.toml`, the committed
`.agents/tiers.toml`, and `~/.shachar/repos/<key>/tiers.toml`. Each provider is a
`[providers.<name>]` table, and a tier binding refers to it by name:

```toml
# ~/.shachar/tiers.toml (trusted, user-global)
[providers.corp-bedrock]
backend = "bedrock"
region = "us-east-1"
auth_env = ["AWS_PROFILE"]   # names copied from the launching environment
```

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
`shachar verify` checks tier model IDs against the harness catalog for the
providers in use, and reports the providers it cannot check as unverified.

## Layered overlays

An overlay replaces or extends a core skill, workflow, persona, formula or
script without editing the core tree. Three layers compose in order:
`~/.shachar/overlay/` (trusted), `.agents/overlay/` (committed, untrusted) and
`~/.shachar/repos/<key>/overlay/` (trusted). Each layer has an `overlay.toml`
whose entries are keyed by kind (`[skills.<name>]`, `[workflows.<name>]`,
`[personas.<name>]`, `[formulas.<name>]`, `[scripts.<name>]`) and whose bodies
sit beside it (`skills/<name>.md`, `personas/<name>.md`, and so on).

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
# ~/.shachar/overlay/overlay.toml
[personas.review-senior-engineer]
mode = "append"
```

```markdown
<!-- ~/.shachar/overlay/personas/review-senior-engineer.md -->
Team checklist: every migration has a rollback step; secrets never appear in logs.
```

## Review stances and lifecycle hooks

`lifecycle.toml` controls how a run is reviewed and which gates it passes
through. Its layers resolve in this order (`internal/lifecycleconfig`):
core `.shachar/adapters/lifecycle.toml`, then `~/.shachar/lifecycle.toml`, then
`.agents/lifecycle.toml`, then `~/.shachar/repos/<key>/lifecycle.toml`, then the
bead's `gate:*` and `handoff:*` labels.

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
  come from the highest-precedence layer that sets them.
- **Hooks** run at `pre_intake`, `pre_review`, `pre_pr` and `pre_merge`, and
  append across layers in order. Kinds: `command` (runs inside the sandboxed
  worktree, never in the scheduler), `skill`, `persona` (spawned) and `ask` (a
  `shachar ask` question). `required` defaults to `true`, so a failed required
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

- sets `GH_HOST` from `[forge] host` when it is set, so GHES is reached without
  changing the release updater, which stays on `github.com/tehomio/lotan`;
- reads the token named by the local-only `[forge] token_env` into `GH_TOKEN` and
  `GH_ENTERPRISE_TOKEN`, so the secret never sits in a committed file;
- judges CI only on `required_checks` when that is a named list.

```toml
# ~/.shachar/repos/<key>/config.toml (home-local)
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
- `ask` asks through `shachar ask` with the options `address` and `ignore`, and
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
`SHACHAR_GIT_*`. With `off` or `human-handoff` the worker also sets
`GIT_CONFIG_PARAMETERS='commit.gpgsign=false'`, so an unattended commit never
waits on a hardware-key prompt. `[git] pr_title_template` is validated but no code
reads it yet.

## API spend caps and 429 backoff

Caps are active only when `[usage] mode = "api"` and at least one cap is above
zero. Subscription mode builds no spend machinery.

```toml
# ~/.shachar/config.toml (local only)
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

Prices come from the embedded table overlaid by `~/.shachar/prices.toml` and
`~/.shachar/repos/<key>/prices.toml`. A row replaces the embedded row with the
same `(provider, model)`; a new pair is added, which is how Bedrock, Vertex,
Azure or proxy model IDs are priced. An override file needs no version or
currency, and a non-USD currency is refused.

```toml
# ~/.shachar/prices.toml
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
# ~/.shachar/repos/<key>/config.toml
[worker.sandbox]
backend = "auto"          # none (default) | auto | sandbox-exec | bwrap | command
network = "none"          # full (default) | none | proxy-only
proxy = "http://proxy.corp.example:3128"   # upstream for network = "proxy-only"
extra_rw_paths = ["~/shared-assets"]    # a directory outside ~/.shachar the agent writes (stealth tracker/OpenSpec roots are exposed automatically)
allow_credential_paths = []                # masked credentials to re-expose read-only
```

- `auto` selects `sandbox-exec` on macOS and `bwrap` on Linux. The sandbox
  confines writes to the worktree, the Git common dir, the run state directory,
  the temp dir and `extra_rw_paths`. It denies `~/.shachar` and `~/.lotan` by
  default, keeping only the run's own directories, and masks credentials,
  history and other harnesses' auth.
- `network = "proxy-only"` works on both backends. The agent reaches only a
  local relay to the upstream `proxy`, or `HTTPS_PROXY`/`HTTP_PROXY` when
  `proxy` is unset. It fails closed without an upstream, or when the upstream
  targets `shachar-server`.
- `proxy` and `allow_credential_paths` are local-only. A committed
  `.agents/scheduler.toml` that sets either is refused. `allow_credential_paths`
  re-exposes a masked credential read-only, and it refuses `~`, the Shachar or
  Lotan home directories, `server.token` and a custom `token_file`.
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
- `shachar verify` (repo and stealth scopes) checks the configured sandbox. A
  configured backend that fails host validation is a fatal finding (missing
  binary, unsupported OS, an unusable `proxy-only` upstream, or a forbidden
  `allow_credential_paths` entry), exit `1`. A non-stealth repository with
  `backend` unset or `none` is not checked. Any configured non-`none` backend
  is validated in every repo mode. A stealth repository with `backend` unset or
  `none` gets a non-fatal `warning [sandbox]`.
- `shachar loop`, `serve` and `attach` print one stderr warning when a stealth
  repository runs with no sandbox (`backend` unset or `none`). Committed and
  sandboxed repositories stay silent.

## Notifications

`[notifications]` (local-only) tells the operator when a run needs them. Nothing
is sent until a channel is configured.

```toml
# ~/.shachar/config.toml
[notifications]
events = ["ask", "pr_ready", "parked", "budget_warn", "budget_exceeded"]   # the default
desktop = true                          # osascript on macOS, notify-send on Linux
webhook_url_env = "SHACHAR_SLACK_WEBHOOK"   # preferred over webhook_url
webhook_format = "slack"                # slack | teams | json (shachar.notify/v1)
command = []                            # optional argv; gets the JSON on stdin
```

The events are emitted by `shachar ask` (`ask`), the PR-ready transition
(`pr_ready`), the park path (`parked`) and the budget brake (`budget_warn`,
`budget_exceeded`). A webhook URL must be `https://` (or loopback `http://`). It
is sent without redirects, through the shared proxy and CA settings. Each send is
bounded at 5 seconds and never fatal: a failure prints at most one sanitized line,
without the URL, and never fails `ask` or a tick.

## Proxies and private CAs

Every outbound HTTP client, including the OTLP exporters, the usage poller, the
supervisor and webhooks, honors `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY`. It
merges PEM bundles named by `SHACHAR_CA_BUNDLE`, `SSL_CERT_FILE` and
`REQUESTS_CA_BUNDLE` with the system roots. Verification is never disabled. The
hub gRPC client bypasses the proxy for loopback addresses.

## Per-repository telemetry

When a repository's effective `[telemetry] enabled` is `false`, `shachar` sends
no OTLP traffic, even if `~/.config/shachar/otlp.env` is configured, and workers
get `OTEL_SDK_DISABLED=true` with no `TRACEPARENT`. A private, owner-owned `0600`
`~/.shachar/repos/<key>/otlp.env` overrides the global file for that repository;
Lotan reads the same file through `SHACHAR_OTLP_CONFIG_FILE`. Exporter setup is in
[the telemetry configuration](./scheduler-configuration-zellij-1.md#the-telemetry-table).

## Limits

- The `claude`, `codex` and `generic` harnesses are validated and launched but
  have had less exercise than `pi`. Try a new one on a disposable repository
  first.
- `[git] pr_title_template` is accepted and not yet applied.
- Overlay `append` and `override` bodies render through the adapter path;
  `shachar init`, `update` and `verify` render the repository layer only (see
  [Overlay layers and modes](./agent-tooling.md#overlay-layers-and-modes)).
