# Importing external tickets

`shachar import` pulls tickets from an external issue tracker into the repository's
`bd` tracker as beads. Each bead keeps the ticket's reference as its `external_ref`,
and that reference follows the run to its worker. Importing is deduplicated by
`external_ref`, so you can run it as often as you like.

```sh
shachar import github --issue 42          # one GitHub issue -> bead with external_ref gh-42
shachar import github --label ready       # every open issue carrying a label
shachar import github --query 'is:open no:assignee'
shachar import external PROJ-123          # one ticket through your own fetch_command
shachar --json import external PROJ-123   # print a shachar.import/v1 document
```

## `shachar import github`

Reads issues with `gh` (GitHub and GitHub Enterprise Server) from the repository
`gh` resolves in the checkout, or from `--repo [HOST/]OWNER/REPO`. A `--repo`
without a host gets `[forge] host` when that is set. `--issue N` imports one
issue and excludes `--label` and `--query`; otherwise the open issues matching
them are imported, at most `--limit` (default 100). Issue 42 becomes
`external_ref = "gh-42"`, with the issue's title, body, URL and labels.

## `shachar import external REF`

Runs `[tracker.external] fetch_command` and imports the one ticket it prints.
The setting is local-only (a committed layer may not name it) and needs
`adapter = "command"`:

```toml
[tracker.external]
adapter = "command"
fetch_command = ["jira-cli", "show", "--json", "{ref}"]
```

The command runs as an argv, never through a shell, in the repository root.
`{ref}` is the only placeholder (write `{{` and `}}` for literal braces) and
cannot appear in the executable. `REF` must
start with a letter or digit and contain only letters, digits and `._:/#@-`. The
command prints one JSON object (or a one-element array):

```json
{"title": "Login broken", "description": "...", "labels": ["auto"], "priority": 1, "url": "https://..."}
```

`title` is required; `ref`, if printed, must equal `REF`, which is always the
bead's `external_ref`. `priority` is 0 (highest) to 4. The ticket's text is
untrusted: control characters are dropped, the title is one bounded line, and
the description is bounded.

## Deduplication and output

Before creating anything, the import lists every bead (closed ones too) and
skips a ticket whose `external_ref` a bead already carries; it reports that
bead as `exists` and changes nothing, including local edits to it. `--json`
prints:

```json
{"schema": "shachar.import/v1", "source": "github", "created": 1, "existing": 0,
 "results": [{"external_ref": "gh-42", "bead": "t-1", "title": "...", "action": "created"}]}
```

`--drain` then admits each imported bead as a one-bead drain (it needs
`[selection] mode = "drains"`; see [Drains](./scheduler-drains.md)) and adds
`"drain": "added"` or `"failed"` to the result. Exit status is 0 on success, 1
when the import or a drain admission fails, 2 for a usage error.

## What the reference does afterwards

A bead with an `external_ref` is claimed with `external_ref` on its
`run.claimed` event, which folds into `RunState.ExternalRef`. From there it:

- expands `{external_ref}` and `{external_slug}` in `[worktree] name_template`
  and `branch_template`. `{external_slug}` is the reference lower-cased with each
  run of other characters collapsed to `-`; `{external_ref}` is the reference
  itself when it is a safe path component and its slug otherwise. A bead without
  a reference gets `{slug}` for both. Keep `{slug}` or `{bead}` in a template
  alongside `{external_*}`: two beads can share an `external_ref`, and a
  template with only `{external_*}` would then name the same worktree for both
  (a retry still gets a `-gN` suffix);
- expands `{external_ref}` in the `[worker]` command, and starts `shachar worker`
  with `--external-ref`, which exports `SHACHAR_EXTERNAL_REF` to the agent. A bead
  without a reference gets neither the flag nor the variable;
- survives a revive: the flag and the worktree name come from the folded run.

`[worktree] epic_branch_template` (default `epic/{id}`) names an epic's
integration branch; `{id}` is the epic's bead id and `{slug}` its slug. A
template that renders an unsafe git branch name (a leading `-`, `..`, `@{`,
whitespace, a component ending `.lock`, and so on) is refused. See
[Epic integration branches](./scheduler-drains.md#epic-integration-branches).
Do not change `epic_branch_template` while epics are open: it is re-rendered on
every spawn, so open epics would be looked up under the new name.
