# Project

- Never commit directly to `main`.
- Run `mise run go:test` before every commit.
- Lint with `mise run go:lint`.

## Repository layout

```
├── cmd/
│   └── server/
├── internal/
│   ├── api/
│   ├── store/
│   └── worker/
└── docs/
```

## Status

Last updated: 2026-01-04. Open bugs: 14. Open PRs: 6.

| Area | Owner | Status |
| --- | --- | --- |
| api | dana | green |
| worker | lee | red |

## Release procedure

1. Freeze main and announce the release window.
2. Bump the version in version.go.
3. Regenerate the changelog with `mise run changelog`.
4. Tag the commit and push the tag.
5. Wait for the release workflow, then verify the checksums.
6. Publish the release notes and unfreeze main.
