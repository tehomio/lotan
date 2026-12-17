---
name: lotan-supervisor-host-hygiene
description: Prune dead temp directories and alert on a full tmpfs on behalf of lotan-supervisor, as the single owner per host. Not for direct model invocation, deleting live or bind-mounted container directories, or repo cleanup; load only when lotan supervisor host-hygiene --json reports active true.
disable-model-invocation: true
---

# Supervisor host hygiene — tmpfs cleanup owner

*Plugin skill of [`lotan-supervisor`](./lotan-supervisor.md). Exactly one
supervisor per host owns this cleanup.*

<when-to-use>

[`lotan-supervisor`](./lotan-supervisor.md) ran `lotan supervisor plugins
--json` (or `lotan supervisor host-hygiene --json`) and the `host_hygiene`
entry reported `enabled: true` and `active: true`. Run it each 10-minute
cycle. Never load it or delete anything when `active` is false or the command
fails.

</when-to-use>

<inputs>

The `lotan.supervisor.host-hygiene/v1` document (`lotan supervisor
host-hygiene --json`), re-read each cycle: `scope`, `repo_root`, `enabled`,
`active`, `skill`, `tmp_dir` (expanded), `prune_percent`, `alert_percent`,
`min_age_minutes`.

- It is the only config source; never read `[supervisor.host_hygiene]` from the
  repo or `.agents/lotan.toml`.
- Each fleet keeps a unique herdr-core `shachar.fleet` label; one supervisor
  per host owns `tmp_dir`.

</inputs>

<workflow>

1. **Measure:** `df --output=pcent <tmp_dir>`.
2. **Prune** only when usage is above `prune_percent`. Candidates are only
   top-level directories of `tmp_dir` with known names:
   `find <tmp_dir> -mindepth 1 -maxdepth 1 -type d \( -name 'tmp*' -o -name
   'pytest-of-*' -o -name 'lotan-*' \) -mmin +<min_age_minutes>`. Never touch
   `tmux-*`, `ssh-*`, `.X11-unix` or anything else. Per candidate `$d`, require
   that `find "$d" -mmin -<min_age_minutes> -print -quit` prints nothing (no
   recent file inside) and `lsof +D "$d"` shows no holders; otherwise skip it.
   Skip every bind-mounted container directory (check `findmnt`). Remove with
   `rm -rf --one-file-system "$d"`.
3. **Alert** the human when usage stays above `alert_percent` after pruning,
   naming the host, usage and the largest remaining entries.
4. Re-measure after pruning and include before and after usage in the report.

</workflow>

<outputs>

Only when pruning or alerting occurred: host, usage before and after, entries
removed (count and total size), and any alert. Omit when usage is below
`prune_percent`.

</outputs>

<stop-conditions>

- Never delete anything below `prune_percent`, younger than `min_age_minutes`,
  held open by a live process, or on a bind-mounted container directory.
- Never touch paths outside `tmp_dir`, and never follow symlinks out of it.
- Never prune on a host another supervisor owns; one owner per host.
- Escalate rather than delete when an entry's ownership or purpose is unclear.

</stop-conditions>
