# lotan/web Specification Delta

## ADDED Requirements

### Requirement: Distroless `lotan-server` container image with `git`, CA roots, and read-only rootfs contract

`cmd/lotan-server/Dockerfile` SHALL build on a digest-pinned distroless `cgr.dev/chainguard/git` base running as non-root `65532:65532` with `git` and system CA certificates and without `gh` or a shell. `lotan-server serve` SHALL run cleanly under a read-only root filesystem with writable workspace and temp directories and with `HOME` unset or `/`. Renovate SHALL track the Dockerfile base digest, and PR CI SHALL build and smoke-test the container image.

#### Scenario: Container image serves healthz under read-only rootfs with empty `HOME`

- **WHEN** the built `lotan-server` container image runs with a read-only root filesystem, dropped capabilities, writable workspace and temp mounts, and empty `HOME`
- **THEN** it runs as UID/GID `65532:65532`, provides `git`, lacks `/bin/sh` and `gh`, and answers `GET /healthz` with `200 ok`
