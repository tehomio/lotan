# Handoff packet template

Schema and copy-paste templates for the `lotan-session-handoff` skill. Fill
every placeholder from live probes, never from memory. Omit a conditional
section when it is empty. Never write a raw secret into any template below.

## File frontmatter

The frontmatter is machine-read (by agents and by `bead_tracker.py close`), so
keep it flat, top-level, and exactly spelled.

```yaml
---
schema_version: 1
created_at: "YYYY-MM-DDTHH:MM:SSZ"   # UTC
project: "<project-slug>"
repo_root: "<abs-path>"               # working directory outside git
cwd: "<abs-path>"
branch: "<branch-or-detached>"
head_sha: "<git-sha>"                 # omit outside git
bead: "<bead-id>"                     # optional: only when working under a bead
pr: "<pr-number-or-url>"              # optional: omit when absent
topic: "<kebab-topic>"
---
```

`bead:` must be the exact bead ID. It is what lets the bead-close cleanup and
the prune flow match a handoff to its bead, so omit it rather than guess.

## Required sections

```markdown
# Handoff: <topic>

## Metadata
- Written: <UTC timestamp>
- Repo / cwd: <repo_root> / <cwd>
- Branch @ HEAD: <branch> @ <head_sha>
- Bead / PR: <bead-id or none> / <pr or none>

## Initial task & scope
<What was asked and where the boundary is. Quote the acceptance criteria.>

## Decisions & hard constraints
- <Decision or constraint, with the reason in one clause.>

## Accomplished work
### Verified
- <Done, with the command or check that proved it.>
### Unverified
- <Done or believed, but not proven in this session.>

## Next steps (priority order)
1. <Priority 1: concrete, startable action.>
2. <Priority 2.>

## Memory reconciliation (proposals only)
<Use the memory proposal template below. Write "none" when there is nothing.>
```

## Conditional sections

Include each only when it has content.

```markdown
## Live workspace snapshot
<`git status --short`, dirty or untracked files, stashes, unpushed commits.>

## Ruled-out approaches
- <Approach tried or considered, and the evidence that killed it.>

## File anchors
- `path/to/file.go:123` — <why it matters>
- `pkg.Symbol` — <why it matters>

## Verification state & re-run commands
- `<exact command>` — <last result and when>

## Open questions, blockers & assumptions
- <Question, blocker, or assumption the next agent must confirm.>
```

Anchors replace pasted code: cite `path:line` or a symbol and let the next
agent read the live file.

## Memory reconciliation proposal template

Propose only. Apply nothing until the user confirms that exact entry.

```markdown
### Stale memories
- Store: <bd memories | AGENTS.md | docs path | harness memory>
  Identifier: <memory key or file:line>
  Evidence: <live command or file:line that contradicts it>
  Action: `bd forget <key>` or edit <path> to say <new text>

### Durable new memories
- Entry: <one-sentence finding worth keeping>
  Evidence: <how it was verified>
  Target store: <bd remember | AGENTS.md | docs path>
```

## Bootstrap prompt template

Print this after writing the file, with the real path filled in. When the write
failed, replace the first line with "The handoff is inline below" and paste the
packet.

```text
Resume the session handoff at <absolute-handoff-path>. Use the
lotan-session-handoff skill: read the file completely, check live git and bead
state for drift before editing anything, show me any proposed memory updates
for confirmation, archive the file once picked up, then confirm Priority 1.
```

## Bead comment template

Append with `bd comment <bead-id>` only when a bead is active and `bd` is
writable. Keep it to a few lines and name the path, never the contents.

```text
Session handoff written: <absolute-handoff-path>
State: <branch> @ <short-sha>; <one-line summary of what is done and what is next>.
Priority 1: <the first next step>.
```
