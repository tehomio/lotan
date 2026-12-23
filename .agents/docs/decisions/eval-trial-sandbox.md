# Eval trials use a dedicated allowlist OS sandbox in `internal/evalcore`

## Decision

`evalcore.PiRunner` enforces a self-contained, fail-closed allowlist OS sandbox
(`internal/evalcore/sandbox*.go`) around both the `pi` agent process and every
code grader subprocess, for all trial tiers (`micro` and `repo-worktree`):

- **Linux (`bwrap`):** Builds a mount namespace from scratch (no `--ro-bind / /`)
  with `--die-with-parent --unshare-pid --unshare-ipc --unshare-uts --new-session`,
  read-only OS trees (`/usr`, `/bin`, `/sbin`, `/lib*`, `/etc` plus resolved
  symlink targets for `/etc/resolv.conf`, `/etc/hosts`, and CA bundles on
  `systemd-resolved` hosts), `--dev /dev --proc /proc --tmpfs /tmp`, read-only
  mounts for resolved toolchain install roots and `GOMODCACHE`, and a single
  writable `--bind <scratch> <scratch>` placed after `--tmpfs /tmp`. Code
  graders also pass `--unshare-net`.
- **macOS (`sandbox-exec`):** Passes an inline Seatbelt profile (`-p`, never a
  file inside the agent-writable scratch) that denies writes outside `<scratch>`
  and terminal devices, denies reads/writes under real `$HOME` and
  `TrialSpec.BlockedReadPaths` (including `Worktree.RepoRoot`), re-allows
  `file-read-metadata` on ancestors of exposed tool/cache/scratch paths, allows
  read-only access to tool install roots and `GOMODCACHE`, and appends
  `(deny network*)` for code graders.
- **Unsupported OS or unavailable sandbox:** Refuses fail-closed with
  `evalcore.ErrRefused` (CLI exit `2`) during preflight before spending any
  model calls unless `--unsafe-no-sandbox` (`PiRunner.UnsafeNoSandbox`) is set.

## Rejected routes

- **Reuse `internal/sandbox.New` (the worker sandbox).** `internal/sandbox`
  starts Linux `bwrap` with `--ro-bind / /` and denylists specific credential
  directories (`.ssh`, `.aws`, `.lotan`). That leaves the host repository
  checkout and non-credential `$HOME` files readable, which contaminates
  ablation trials (`bare` could read host `AGENTS.md`, skills, or future
  commits). It would also invert the package graph by pulling `internal/sandbox`
  and `internal/errs` into leaf package `internal/evalcore`. Reusing
  `internal/sandbox` only becomes preferable if eval trials later need
  `pasta`/`proxy-only` UDS network relays.
- **OCI / Docker container per trial.** Strongest kernel isolation, but
  requires a container daemon unavailable on many developer workstations and CI
  runners, adds per-trial startup overhead, and does not run natively on macOS
  without VM overhead.

## Invariants

- Real `$HOME`, `Worktree.RepoRoot`, and every `TrialSpec.BlockedReadPaths`
  entry are never readable inside a sandboxed trial; read-only entries equal to
  or enclosing a denied path are dropped before constructing mounts or Seatbelt
  rules.
- Only `<scratch>` is writable; `AppendSystemPromptFile` is copied into
  `<scratch>/prompt/system.md` so no host repository path enters the mount table.
- Code graders run with network denied and after any borrowed host Pi login file
  has been removed from `<scratch>/agent/auth.json`.
- `mise` shims are resolved once at startup to concrete executables (and their
  shebang interpreters) so sandboxed trials never execute shims under a private
  `HOME`.

## Limits

- Agent trials keep host network access to reach LLM APIs; only code graders
  run without network.
- Unprivileged user namespaces are required on Linux; containerized CI jobs
  without user namespaces must pass `--unsafe-no-sandbox` (or run in unit tests
  that set `PiRunner.UnsafeNoSandbox: true`).
