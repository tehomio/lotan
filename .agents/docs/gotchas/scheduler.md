# Scheduler Gotchas

## The repo-local install scope of this repository is the committed source tree

`tehomio/lotan` is the source repository from which `lotan`'s embedded
`payload.tar.gz` archive is built (`config.IsLotanSource` detects it via
a regular `internal/payload/gen/main.go` plus a `github.com` `tehomio/lotan`
`origin` or `upstream` remote). Do not run
`lotan init` to overwrite tracked `.lotan/` or `.beads/formulas/` assets in
this repository; edit the canonical sources directly and regenerate adapters
with `mise run go:adapters:render`.

## The committed `.agents/lotan.toml` is default-deny

`internal/config` admits only the keys listed in `committableKeys`
(`internal/config/enterprise.go`) in a committed layer; every other known key,
including any field you add to `Config`, is local-only and refused at load.
Add a new key to the allowlist only when a merged line setting it cannot run
host commands, redirect a credential or endpoint, or weaken a local cap. Test
fixtures that set a local-only key write it to the home-local layer
(`writeHomeLayer` / `loadLocal` in `internal/config`, `writeTempRepoLocal` in
`internal/cli`). Committed `.agents/lotan.toml` is an optional allowlisted
override; `[repo] mode` is retired (warned and ignored), and committed
`.agents/overlay/` is never read.

## The tracker identity is user-level: isolate HOME in every commit test

`config.ReadTrackerIdentity` (and so `tracker.CommitConfigured`, `lotan
tracker commit` and the scheduler's interval commit) reads the shape, host and
port only from the user layers (`~/.lotan/overlay/config.toml` first) and the
database from `.beads/metadata.json`, falling back to the primary checkout's
untracked copy. A committed `[tracker]` identity is warned about and ignored.
A test that reaches a commit without its own private `HOME` therefore reads the
developer's real `~/.lotan/overlay/config.toml` (often a server shape) and
fails only on that machine; set `HOME` to a fresh 0755 temp dir and write the
fixture identity there (`userTrackerLayer` in `internal/config`, `cfgRepo` in
`internal/tracker`). Inside a worker pane the launcher's
`LOTAN_TRACKER_IDENTITY` replaces those layers (honoured only with `LOTAN_RUN`
set and `LOTAN_REPO` the same repository), so clear it in a test's env helper.

## Telemetry names are lotan-spelled constants

`internal/telemetry` (`attrs.go`, metric constants) and the Lotan extension
(`.lotan/harness/lotan/src/attrs.ts`) hold the only spelling of every custom
span, metric and attribute name: `lotan.*` (`lotan.version` for the version).
There is no namespace switch and no rename on export. Use the constants; never
hand-write `lotan.*` keys.

## The extension takes the agy fallback lock through flock(1)

Node has no `flock(2)`. The Lotan extension shares `~/.lotan/agy-fallback.lock`
with the Go writers by running util-linux `flock -w 2 3` on an inherited
descriptor (`.lotan/harness/lotan/src/agy-fallback.ts`): the lock belongs to the
open file description, so it outlives the helper until the extension closes its
fd. Without `flock` on PATH the extension writes nothing; the scheduler's
worker-exit 429 path still latches.

## `git diff-tree -m --first-parent` still lists a merge's second-parent paths

When asking "which paths did the worker's own commits change?" (Phase 13
targeted sync, `internal/refresh/sync.go`), `diff-tree -m --first-parent` on a
merge commit lists paths the merge merely carried over from the base ref, so a
worker that merged `main` would have every later upstream change to those
files skipped as "branch-modified". Use a combined diff (`diff-tree -c`),
which lists only paths that differ from every parent.

## Docker video renders leave root-owned scratch that breaks `go generate ./...`

The `lotan-video-render` container runs as root. A HyperFrames render writes
`docs/videos/<slug>/tmp/work-*` directories owned by root, and while one of them
exists `mise run go:generate` (and every gate that depends on it) fails with
`pattern ./...: open docs/videos/.../tmp/work-...: permission denied`. After
each container step, run `chown -R "$(id -u):$(id -g)"` on the deck directory,
or delete `tmp/`. A host whose `~/.docker/config.json` names a missing
`credsStore` cannot pull the base image: build it with
`DOCKER_CONFIG=<dir holding {}>`.

## `git check-ignore -z` needs `--stdin`

`git check-ignore -z -- <paths>` exits 128 with `-z only makes sense with
--stdin`. When it ran under `NoCheck`, the failure looked like "nothing is
ignored", so the repo-asset publish staged ignored paths. `process.Options`
has no stdin, so pass the paths as arguments without `-z`, and treat any exit
status other than 0 or 1 (including a runner's -1) as an error. It also exits
128 for a path beyond a symbolic link (`.lotan` symlinked elsewhere), and
asking about the symlink itself is no better: a directory-only rule (`.lotan/`)
never matches a symlink. git can never track such a path, so treat it as
ignored (local) without asking git.

## A temp-dir checkout in a test is a consumer

Only the Lotan source checkout (payload marker plus a `tehomio/lotan` remote)
keeps its asset roots in the checkout. Every other repository, including a
`t.TempDir()` checkout that commits `.lotan/`, resolves its core ladder,
lifecycle core and supervisor scripts under `$HOME/.lotan/user-assets`
(`assetroots.Resolve`, `config.LifecycleOptions`). A test that needs a core
file must set a private `HOME` and write it there (see
`mirrorCoreToUserCore` in `internal/cli/verify_cmd_test.go`), or the code reads
the suite home and the test silently finds no ladder.

## Pre-gate hub routes must enforce admin scope themselves

`requireAuth` sends push routes (`/alerts/webhook/`, `/defects/ingest/`,
`/security/ingest/`, and the DevOps ingest) to their own authenticator before
`scopedAdminAdmitted` runs, so the #740 default-deny gate never sees them. A
new pre-gate route must reuse `authenticateWebhookRoute` (or treat a
repository-scoped admin token like a supervisor token) and check the target
repository in its handler; admitting `RoleAdmin` wholesale lets a scoped admin
write into a foreign repository.

## Rendered reviewer tables cannot follow the Gemini fallback

`pi-subagents` resolves a `subagent` call that names a persona directly
through the rendered `subagents.agentOverridesByProvider` table, keyed on the
parent session's provider, and that table binds an `anthropic` session's
reviewers to `google-ai-ultra` whatever `~/.lotan/agy-fallback.json` says.
Never bake fallback state into a render: decide per launch in the Lotan
extension's `tool_call` hook (`reviewer-routing.ts`), which mutates the call to
a `shachar-review-<provider>-<persona>` agent, a `lotan-agy-<persona>` agent or
a pinned `model`. Every review-role persona in the adapter `[roles]` table
(`qa-breaker` included) must be in `REVIEW_PERSONAS` or it is never routed.

## A new hub route is admin-only for OIDC people until `tiers.go` lists it

`lotan-server` holds a person signed in through OpenID Connect to the route
table in `internal/hubserver/tiers.go`, keyed by the exact `http.ServeMux`
pattern registered in `routes()` (`"GET /api/v1/clients/{clientId}/state"`).
The table is default deny: a route added to `routes()` without an entry in
`viewerRoutes` or `operatorRoutes` answers `403 forbidden-role` to viewers and
operators, and a dangerous one must also be added to `stepUpRoutes` or an OIDC
admin reaches it without a recent sign-in. Renaming a pattern's `{wildcard}`
silently drops its classification. The admin token and bearer tokens never
consult this table.

## GitHub's `mergeable_state` is per viewer

The hub reads pull requests with its GitHub App token, and GitHub can answer
`blocked` to the App while a person's token reads `clean` for the same head
(`tehomio/lotan#753`, `tehomio/tevel#3624`). Before blaming the hub's ETag
cache (`internal/hubforge/cache.go`), compare the two views: GitHub changes a
pull request's `ETag` when `mergeable_state` changes (even with `updated_at`
unchanged), so a `304` does not serve stale mergeability. A `pr-blocked` refusal lists the requirements the
App can see are unmet (`MergeBlockers`); see "Merge refusals" in
`docs/scheduler-web.md`.

## The spawn-budget activity probe keys on the refresh reflog message

`internal/scheduler/paneactivity.go` skips HEAD reflog entries starting with
`lotan refresh:` so the scheduler's own targeted-refresh sync commit
(`refresh.commitSync`'s `update-ref -m`) never counts as pane work. Changing
that message without updating `refreshReflogPrefix` makes every refresh hold
a dead pane for one more spawn budget. The probe also never reads the index
mtime: the refresh's `git checkout <commit> -- paths` rewrites it.

## Release run writes compare `updated_at`, and train writes take the release-state lock

`hubstore.UpdateReleaseRunIfState` takes the `updated_at` the writer read and
refuses (`ErrReleaseRunConflict`) when the stored state or `updated_at`
differs, so a soak action that keeps the state is never overwritten. Every
writer moves `updated_at` past the one it read (`laterThan` in
`internal/hubsupervisor`), also under a test clock that does not move. A
release controller write of `hub_release_train` (a run's hold set or lifted)
reads and rewrites the whole row: it holds the server's per-repository
release-state lock (`ReleaseControllerOptions.LockReleaseState`, wired to
`hubserver.Server.LockReleaseState`), and never calls back into the server
while holding it.

## An unblock source must set BlockerLabelsKnown, or nothing is auto-admitted

`supervisorflows.UnblockBlocked.BlockerLabelsKnown` defaults to false, and the
`unblock` flow never auto-admits a blocker whose labels are unknown (it may
carry `no-auto`; draining is consent). A source that reads the tracker must set
it, and must set `BlockerAdmitted` for a blocker with any drain entry (done
or not; a finished epic is still in the drain): the flow
records each admission in `Counters` (`admit:<repo>:<bead>:<blocker>`) and
reads a recorded blocker that is open but not admitted as removed by a person,
so a source that never reports `BlockerAdmitted` turns every admission into a
`blocker-held` wake on the next tick. The hub board's `DrainBlocker` carries no
labels, so standalone/remote loops' blockers are held (`labels-unknown`).
