---
name: lotan-ci-status
description: Reads GitHub CI for a pull request with the default token by polling commit statuses and Actions runs by head SHA, and rechecks before merge. Not for opening PRs, reviewing code, or fixing failing tests; never use gh pr checks.
---

# ci-status — read PR CI with the default GitHub token

<when-to-use>

Build `ci` and PR checks, and the pre-merge recheck. Resolve `<owner>/<repo>` with
`gh repo view --json nameWithOwner --jq .nameWithOwner` and the required checks with
`lotan --json status | jq .lifecycle.terminal_gate.ready_for_review.required_checks` (`"all"`
or a list of check names; unset means `all`). Base branch is `${LOTAN_PR_BASE_BRANCH:-main}`.

</when-to-use>

<workflow>

## Poll

`gh pr checks` reads `statusCheckRollup` and 403s: `checks:read` is GitHub App-only. Poll both sources for the full head SHA; branch and API `head_sha` filters go stale:

```sh
# Commit statuses: external reporters
gh api repos/{owner}/{repo}/commits/<sha>/status
# Actions runs, filtered locally (not check runs)
gh run list -L 400 --json databaseId,headSha,name,status,conclusion \
   --jq '.[]|select(.headSha=="<sha>")'
```

Poll every 20–30s until terminal. `pending` with `total_count: 0` has no reporter; judge by Actions instead. `gh run view <run-id> --log-failed` reads failures.

## Immediate pre-merge recheck

Both Build finish gates recheck just before merging; never use `gh pr checks` for a CI or merge decision. Read `headRefOid`, `baseRefName`, `mergeStateStatus`, `reviewDecision` with `gh pr view`. Require base `${LOTAN_PR_BASE_BRANCH:-main}`, merge state `CLEAN`, and a full 40-hex PR head equal to local run-worktree HEAD. Require approval when review is required; an empty review decision means none required, not an inspection failure. Re-read the head before merge; if changed, start over. Merge with `--match-head-commit` for that head.

Poll both sources above at that PR head. Require all matching runs (filtered to required checks unless `all`) completed with `success`. Inspect the statuses response's `sha`, `total_count`, `state`, and `statuses`: SHA must equal the PR head, all latest statuses and the combined state must be `success`, except `pending` with zero statuses is the no-reporter case, not green by itself.

Inspect `gh api -i repos/{owner}/{repo}/branches/${LOTAN_PR_BASE_BRANCH:-main}/protection`, capturing exit status and response. Enforce a successful response's requirements alongside review and merge state.

Record non-blocking CI observations in the PR body under `## Advisory notes`; never auto-file beads for CI nits.

</workflow>

<stop-conditions>

- Poll at most 45 minutes per fix round; timeout is wait exhaustion naming pending checks, not a failure.
- A failed command or `gh pr view` inspection, malformed response, no matching Actions runs, or pending or ambiguous evidence blocks merge.
- Only HTTP 403 from the protection endpoint or HTTP 404 with GitHub message `Branch not protected` is nonblocking; any other failure, including another 404, blocks.
- Never bypass CI, reviews or GitHub merge rules.

</stop-conditions>
