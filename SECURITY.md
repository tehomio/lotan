# Security Policy

## Reporting a Vulnerability

Please report security issues privately via GitHub Security Advisories on `tehomio/lotan`, or contact the repository maintainers directly. Do not open public issues for unpatched vulnerabilities.

## Release Integrity

Published releases (`shachar/<version>`) include:
- SHA-256 checksum sidecars (`.sha256`) for every binary asset.
- SLSA build provenance attestations verifiable via `gh attestation verify --repo tehomio/lotan`.
- Reproducible builds verified by `mise run go:repro` across two clean worktree builds of `HEAD`.

## Supported Versions

Only the latest `shachar/<version>` release on `main` receives security fixes.
