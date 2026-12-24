---
name: lotan-session-handoff
description: Creates, resumes, or prunes session handoff documents when switching context, rotating agents, or picking up prior work, with live state checks and proposed memory updates. Not for scheduler forced-handoff notices, Pi compaction hooks, or git commits.
---

# Session handoff — create, resume, prune

One skill, three flows: write an outgoing handoff, pick up an incoming one, or
prune old ones. The packet schema and copy-paste templates live in
[template](./lotan-session-handoff/references/template.md); read it before
writing or reading a handoff.

<when-to-use>

- **Create**: the user is ending a session, switching harness (Pi, Claude,
  Codex, Antigravity), rotating agents, or wants a handoff, handover, or
  "context for the next agent".
- **Resume**: the user names a handoff file, or asks to pick up where a prior
  session left off.
- **Prune**: the user asks to list, clean up, or delete old handoffs.

Do not use it for scheduler forced-handoff notices, Pi compaction, committing
work, or summarising a session with no next reader.

</when-to-use>

<inputs>

- The flow (create, resume, or prune), inferred from the request.
- Optional explicit file path (create: where to write; resume: what to read).
- Optional bead ID, topic, age window, or project scope.
- The live session: repository, branch, working tree, active bead, and
  anything the conversation already established.

</inputs>

<workflow>

## Shared rules

- **Handoff root** is `~/.lotan/handoffs/`; each project has
  `~/.lotan/handoffs/<project-slug>/` for active files and
  `~/.lotan/handoffs/<project-slug>/archive/` for consumed ones.
  `<project-slug>` is the repository directory name (the working directory name
  outside git), lowercased, with every character outside `a-z0-9._-` replaced
  by `-`.
- **Never follow a symlink** while creating, moving, reading for deletion, or
  deleting. Test each path component with `test -L` or `lstat` first. Refuse a
  symlink or a `..` component for every operation, say so, and leave the target
  untouched. Also refuse a resolved path outside the handoff root for a move or
  deletion; creating at an explicit path the user named is honored. The one
  exception is the consumed handoff the user named by explicit path on resume:
  archive it beside itself (Resume step 5) even when it lives outside the root,
  after the same symlink checks.
- **Secret hygiene.** Never copy a raw token, API key, password, private key,
  cookie, `Authorization` header, or `.env` value into a handoff, a bead
  comment, or a bootstrap prompt, even when the user pasted it into the chat.
  Name the credential by environment variable or file path only, for example
  `GH_TOKEN` or `~/.config/service/credentials`.
- **Anti-telephone.** When this session began from an earlier handoff, never
  restate that handoff's prose as current fact. Re-run the live probes and
  record only what they show; carry an earlier claim over only as
  "reported by the prior handoff, unverified".
- **Memory reconciliation is propose-only.** Propose changes; never run
  `bd remember`, `bd forget`, or edit `AGENTS.md`, docs, or a harness memory
  store unless the user explicitly asks for or confirms that exact change.
- `bd` is optional. When it is missing, read-only, or errors, say so in one
  line and continue without it.

## Create

1. **Probe live state** read-only: `git rev-parse --show-toplevel`,
   `git rev-parse --abbrev-ref HEAD`, `git rev-parse HEAD`, `git status
   --short`, `git diff --stat`, and `git stash list`. Outside git, record the
   working directory only. When a bead is active and `bd` works, run
   `bd show <bead>` and `bd memories`.
2. **Write the packet** from the template: every required section, plus each
   conditional section that has content (omit empty ones). Keep it compact:
   anchor code as `path:line` or symbol, never paste file bodies. Separate
   verified from unverified work and record dead ends, so the next agent does
   not repeat them. Add `bead:` frontmatter only when working under a bead.
3. **Reconcile memory.** Compare `bd memories` and the repository guidance the
   session touched against live evidence. List stale entries with the
   contradicting evidence and the exact `bd forget` or edit action, and
   durable new findings with their target store. Propose only.
4. **Choose the path.** Use the user's explicit path if given; otherwise
   `~/.lotan/handoffs/<project-slug>/<YYYYMMDD-HHMMSS>-<topic>.md` with a
   kebab-case topic and a UTC timestamp. Create each missing directory with
   mode `0700` and the file with mode `0600` (for example `umask 077`), and
   never overwrite an existing file.
5. **Write it.** If the write fails (permissions, read-only mount, sandbox, or a
   refused symlink), report the exact error, then print the complete
   self-contained packet in chat. Do not retry at another path unless the user
   names it.
6. **Comment on the bead.** When a bead is active and `bd` is writable, append
   the concise pointer from the template with `bd comment <bead>`. When `bd` is
   missing or read-only, say so and continue.
7. **Emit the bootstrap prompt** from the template: a short block the user can
   paste into a fresh session, naming the written path (or stating that the
   packet is inline in chat after a failed write).

## Resume

1. **Locate** the file: the user's explicit path, otherwise the newest `.md`
   directly under `~/.lotan/handoffs/<project-slug>/`, never `archive/`. List
   the candidates and ask when more than one plausible file remains.
2. **Read it completely** before touching any file.
3. **Check drift read-only** against the packet: `git status --short`, current
   branch, `git rev-parse HEAD` against `head_sha`, and `bd show <bead>` when
   `bead:` is set and `bd` works. Report every difference (moved HEAD, other
   branch, new or missing changes, closed or reassigned bead) before editing.
   Treat the packet's claims as leads, not facts (anti-telephone).
4. **Surface memory proposals** from the packet's reconciliation section for
   the user to confirm. Apply none on your own.
5. **Archive on pickup.** Create `<handoff-dir>/archive/` with mode `0700`,
   refusing a symlink there, and move the consumed file into it, keeping its
   name; do this even when the user named a file outside the handoff root.
   If the move fails, report the exact error visibly and continue; do not
   stop the pickup.
6. **Confirm or begin Priority 1.** If drift invalidates it, state why and
   confirm with the user first; otherwise confirm it and start, or begin
   directly when the user asked you to proceed.

## Prune

1. **Scan** `~/.lotan/handoffs/` for the current project, or every project when
   asked. Skip symlinks and anything resolving outside the root. List active and
   archived regular `.md` files with age, topic, and `bead:` frontmatter.
2. **Flag candidates**: archived files matching the requested age or scope;
   active files older than the stale threshold (30 days unless the user sets
   one); active files whose `bead:` is closed (`bd show <id> --json` when `bd`
   works).
3. **Preview** the exact paths, ages, and reasons before deleting anything.
4. **Delete** only regular `.md` files strictly inside `~/.lotan/handoffs/`,
   after the user confirms, or directly when the user already named exact files
   or an explicit age window or scope. Remove nothing else, and never remove an
   active file the user did not select. Report what was deleted and what was
   refused.

</workflow>

<outputs>

- **Create**: the handoff file at the reported path with mode `0600` (or the
  full packet in chat after a failed write), the bootstrap prompt, the bead
  comment status, and the memory proposals.
- **Resume**: a drift report, the memory proposals awaiting confirmation, the
  archive result, and the state of Priority 1.
- **Prune**: the candidate preview, then the deleted and refused paths.

</outputs>

<stop-conditions>

- A target path is a symlink, contains `..`, or resolves outside
  `~/.lotan/handoffs/` for a move or deletion: refuse that path, report it, and
  touch nothing it points to. Archiving the explicitly named handoff beside
  itself on resume is not such a move.
- The content to write holds a raw secret: replace it with the variable or file
  name before writing; never write the value.
- A write fails: report the error and print the packet in chat; do not claim it
  was saved.
- A resume finds drift that invalidates Priority 1: stop and confirm with the
  user before editing.
- Memory changes were not explicitly requested or confirmed: leave them as
  proposals.
- Pruning has no explicit user selection and no confirmation: stop after the
  preview.

</stop-conditions>

<references>

- [Template](./lotan-session-handoff/references/template.md): frontmatter
  schema, required and conditional sections, bootstrap prompt, bead comment,
  and memory reconciliation proposal.

</references>
