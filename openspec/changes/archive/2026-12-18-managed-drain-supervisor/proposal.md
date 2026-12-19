# Proposal: Managed Drain & Supervisor Lifecycle (`managed-drain-supervisor`)

## Problem

Running Lotan across multiple repositories currently requires operators to manually open terminal panes, `cd` into each repository, run `lotan loop` or `lotan serve`, and manually open a separate interactive agent pane for `lotan-supervisor`. Because drain conductors live inside interactive terminal panes, closing a terminal window kills the conductor, rebooting the machine requires manual restart, and targeting a repository from outside its working tree requires typing its full filesystem path in `--repo /abs/path`.

Meanwhile, `lotan serve` already runs headless without a home pane (`HomePaneID == nil`) while spawning workers into the configured multiplexer, `internal/election` already provides an authoritative `flock`-backed `loop.lock` per repository state directory, and `internal/supervisor` already maintains a same-host live-supervisor registry at `~/.lotan/supervisor/registry.json`. What is missing is a first-class, multi-repo operator lifecycle over those primitives: detached drain daemons (with optional native OS service units), a managed singleton interactive supervisor pane, an auto-populated repository registry with short-name targeting, and single-command `lotan up` / `lotan down` orchestration.

## Scope

### In scope

- **Auto-populated repository registry & short-name resolution (`internal/repos`, `internal/cli`):** Private `~/.lotan/repos.json` (`0600`) index auto-populated on runtime repository access, `lotan repo list|register|unregister|alias|autostart` management verbs, deterministic `path -> alias -> owner/repo -> unique basename` target resolution (fail closed on ambiguity), and upgrading global `--repo <target>` across all `lotan` commands.
- **Detached drain daemon runtime (`internal/election`, `internal/drainctl`, `internal/cli`):** Read-only `election.Probe(stateDir)` liveness check over `loop.lock`, `setsid`-detached `lotan --repo <root> serve` background processes logging to `~/.lotan/repos/<key>/state/drain.log`, and `lotan drain start|stop|restart|logs [<target> | --all]` accepting positional `<target>` (defaulting to cwd repo).
- **Native per-repo OS service units (`internal/service`, `internal/cli`):** `lotan service install|uninstall|status` managing `systemd --user` template `lotan-drain@.service` on Linux (`KillMode=process`) and per-repo LaunchAgent plists on macOS (`AbandonProcessGroup=true`), with automatic delegation from `drain start|stop|restart` when installed and reachable, and seamless fallback to direct `setsid` processes otherwise.
- **Managed interactive supervisor pane (`internal/config`, `internal/herdrcore`, `internal/supervisor`, `internal/cli`):** Local-only `[supervisor]` launch keys (`command`, `cwd`, `multiplexer`, `session`, `pane_name`, `id`) in `~/.lotan/config.toml`, `herdr-core` `LaunchSupervisor`/`CloseSupervisor` primitives, singleton-by-default `lotan supervisor start|stop|status|attach` across interactive multiplexers (`herdr-core`, `herdr`, `tmux`, `zellij`; refusing `headless`).
- **Combined startup & boot selection (`internal/cli`):** `lotan up [targets...] [--all] [--no-supervisor]` and `lotan down [targets...] [--all] [--supervisor] [--force]`, with `--all` / boot selection matching registered repos that have at least one active drain entry OR `autostart = true`.

### Non-goals

- Running worker agents outside the configured multiplexer (workers continue to spawn in the configured multiplexer exactly as today).
- Running `lotan-supervisor` as a non-interactive background daemon (the supervisor remains an interactive multiplexer pane so operators can inspect and converse with it directly).
- Managing a systemd/launchd OS service for the interactive supervisor pane (OS services apply to detached per-repo drain daemons).
- Replacing or breaking existing `lotan loop`, `lotan serve`, `lotan attach`, or `lotan drain add|remove|list|status|allow` workflows.

## Settled decisions

1. **Drain process runtime:** Detached background daemon (`setsid`, logs under `~/.lotan/repos/<key>/state/drain.log`), no terminal pane required; workers still spawn in the configured multiplexer.
2. **Supervisor spawn model:** Interactive multiplexer pane running configurable `[supervisor] command` in `~/.lotan/config.toml` with the `lotan-supervisor` skill; singleton by default.
3. **Repo registry & target resolution:** Auto-populated `~/.lotan/repos.json` index; resolution order `path -> alias -> owner/repo -> unique basename`, fail closed on ambiguity.
4. **Global `--repo` & positional targeting:** Upgrade `--repo <target>` across all `lotan` commands to resolve registered names/aliases, and accept positional `<target>` on `lotan drain start|stop|restart|logs` (defaulting to cwd repo).
5. **OS service & auto-restart:** Native per-repo OS units (`systemd --user` template `lotan-drain@.service` on Linux, LaunchAgent plists on macOS) via `lotan service install`, with direct `setsid` detached processes as default/fallback when not installed or unavailable.
6. **Combined startup:** `lotan up [targets...]` ensures supervisor is up and starts drains (specified targets, cwd repo, or `--all`); `lotan down` stops drains (`--supervisor` / `--all` also stops supervisor).
7. **`--all` / boot selection:** Registered repos with at least one active drain entry OR explicitly marked `autostart = true`.
