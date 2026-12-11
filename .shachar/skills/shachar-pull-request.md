# Pull Request

<when-to-use>

Open a clean, reviewable pull request after local checks and
[`shachar-hygiene-review`](./shachar-hygiene-review.md) have passed.

</when-to-use>

<workflow>

## Preflight

1. Confirm a clean working tree (`git status --short` empty) and commits
   ahead of `origin/${SHACHAR_PR_BASE_BRANCH:-main}` (`git log "origin/${SHACHAR_PR_BASE_BRANCH:-main}..HEAD" --oneline`).
2. Check for an existing open PR on the branch:
   `gh pr list --head "$(git branch --show-current)" --state open`.
3. Scan open issues (`gh issue list --state open --limit 50 --json
   number,title`) to link `Closes #N` (only when fully resolved) or
   `Relates to #N` (partial progress).

## Title and body

- **Title:** Conventional Commit type (`feat`, `fix`, `hotfix`, `chore`, `docs`,
  `ci`, `refactor`, `test`, `build`, `perf`) + scope, under 72 characters, no
  trailing period.
- **Body:** follow `.github/pull_request_template.md` concisely (write the body
  to a file and pass `--body-file`; never interpolate markdown through shell
  quoting):
  - **Summary:** a short what-and-why paragraph, plus `Closes #N` /
    `Relates to #N` links.
  - **Testing:** exact commands verified passing (lifecycle `quality_gates`
    `test`, `format`, `lint`) and results. Never check
    a box you did not watch pass.
  - **Advisory notes:** non-blocking hygiene/edge-case notes from
    `shachar-hygiene-review` (or `None.`). Never auto-file beads for them.
  - **Simplification Check (required when touching `.shachar/` or
    `.beads/formulas/`):** include a 2-line check:
    1. *What was removed or simplified:* net lines/steps/scripts reduced (or
       why none could be removed).
    2. *Why the remaining machinery is the minimum needed:* one concrete
       sentence.

## Push and create

```sh
git push -u origin HEAD
gh pr create --base "${SHACHAR_PR_BASE_BRANCH:-main}" --title "<type>(<scope>): <summary>" --body-file <body-file>
```

Print the created PR URL and head SHA.

## Ready-pr and policy

- Ready-pr (`ready-pr` gate): apply `ready_for_review` `reviewers`, `teams`, and
  `labels` from `shachar --json status | jq .lifecycle.terminal_gate.ready_for_review`
  (empty or absent means none) with `gh pr edit --add-reviewer/--add-label`
  (teams as `--add-reviewer org/team`).
- Commit policy: `SHACHAR_GIT_COMMIT_SIGNING` (`auto`|`off`|`human-handoff`, default
  `auto`), `SHACHAR_GIT_SIGNOFF` (default off; adds `-s`), and
  `SHACHAR_GIT_CO_AUTHORED_BY` (`omit`|`include`|custom trailer, default `omit`) apply
  to commits. Include `SHACHAR_EXTERNAL_REF` in the PR body when set.

</workflow>

<stop-conditions>

- Stop when preflight 1 fails (dirty tree, nothing ahead).
- Stop, printing its URL, if an open PR already exists on the branch.

</stop-conditions>
