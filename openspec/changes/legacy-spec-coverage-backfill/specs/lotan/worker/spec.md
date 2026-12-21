## REMOVED Requirements

### Requirement: A scheduler pane can mirror its swap into another worktree

**Reason:** Both the `lotan mirror-settings` CLI subcommand and `.pi/settings.same-family.json` file swapping were retired in favor of dynamic runtime reviewer routing in the Lotan Pi extension (`internal/activation/activate_test.go:19,40`; absent from `internal/cli/dispatch.go`).
**Migration:** Cross-family reviewer routing is resolved dynamically at runtime by the Lotan Pi harness extension without worktree settings swapping.
