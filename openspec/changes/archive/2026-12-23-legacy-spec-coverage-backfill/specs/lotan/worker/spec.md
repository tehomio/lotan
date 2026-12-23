## REMOVED Requirements

### Requirement: A scheduler pane can mirror its swap into another worktree

**Reason:** Both the `lotan mirror-settings` CLI subcommand and `.pi/settings.same-family.json` file swapping were retired in favor of dynamic runtime reviewer routing in the Lotan Pi extension (`internal/activation/activate_test.go:19,40`; absent from `internal/cli/dispatch.go`).
**Migration:** Cross-family reviewer routing is resolved dynamically at runtime by the Lotan Pi harness extension without worktree settings swapping.

### Requirement: The settings swap is undone around refresh and at pane end

**Reason:** Worktree `.pi/settings.same-family.json` swapping was retired (68a65c97, multi-provider model flipping) in favor of dynamic runtime reviewer routing in the Lotan Pi extension; no production code restores or re-applies a swap (no `skip-worktree` or `settings.same-family.json` handling outside tests, which assert the file is never written), and the sibling requirement `Same-family fallback is applied per pane worktree` records the retirement.
**Migration:** None; reviewer family is resolved at runtime by the Lotan Pi harness extension.

### Requirement: The throttle off applies no swap

**Reason:** Stale and contradictory: it requires `cross_family` true with the usage throttle off, but `crossFamily` in `internal/scheduler/paneprovider.go` yields false with no throttle orders, as `Same-family fallback is applied per pane worktree` specifies (true only while throttle orders are active); the swap it guards no longer exists. Throttle-off pane providers are specified by the Build pane provider requirements.
**Migration:** None; `Same-family fallback is applied per pane worktree` governs `cross_family`.
