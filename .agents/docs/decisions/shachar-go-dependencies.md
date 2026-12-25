# Go dependency register

Policy (from the `go.mod` header): every direct `require` carries an entry
here, added in the same PR as the `require`. Each entry records what the
dependency replaces, why its transitive tree is worth it, and supply-chain
notes. A dependency is added or removed in its own small PR (go.mod/go.sum,
the register entry, and the first consumer). `go mod tidy` runs only inside
such a PR.

Pre-registered dependencies with no consumer yet are kept alive through the
`tool (...)` block in `go.mod`, because `go mod tidy` otherwise drops
unimported requires. Remove the `tool` line when the first consumer lands.

## github.com/jackc/pgx/v5 v5.13.0

- **Replaces:** nothing in-tree. Postgres driver for the hub store
  (`internal/hubstore`, T1) via `pgx/v5/stdlib` on `database/sql`.
- **Why the tree:** pure Go, no cgo. Transitive modules are
  `github.com/jackc/pgpassfile`, `github.com/jackc/pgservicefile`,
  `github.com/jackc/puddle/v2`, and `golang.org/x/*` (already present).
- **Supply chain:** MIT. Maintained by Jack Christensen. Hashes pinned in
  `go.sum`.

## github.com/go-sql-driver/mysql v1.11.0

- **Replaces:** nothing in-tree. MySQL-protocol driver for direct remote
  Dolt SQL access (`internal/doltbeads`, T2) on `database/sql`.
- **Why the tree:** pure Go, no transitive requires beyond
  `filippo.io/edwards25519` (BSD-3-Clause, used for the caching_sha2 / ed25519
  auth path).
- **Supply chain:** MPL-2.0 (file-level copyleft; no source changes are
  vendored, so no obligations beyond keeping the upstream license intact).
  Hashes pinned in `go.sum`.

## golang.org/x/text v0.45.0

- **Replaces:** nothing in-tree. `unicode/norm` (NFKC) normalises actor names
  in `hubserver.IsReservedActorName` so full-width and other compatibility
  look-alikes of reserved names are caught; the standard library has no
  normalisation.
- **Why the tree:** already in the module graph as an indirect require of
  `golang.org/x/net`/grpc; promoting it to direct adds no new modules. Only
  the `unicode/norm` package is imported.
- **Supply chain:** BSD-3-Clause, Go project (`golang.org/x`). Hashes pinned in
  `go.sum`.

## github.com/coreos/go-oidc/v3 v3.22.0

- **Replaces:** a hand-rolled OpenID Connect relying party. Used by
  `internal/oidcrp` for provider discovery, the remote JSON Web Key Set and
  ID-token verification (signature, issuer, audience, expiry) for optional hub
  sign-in (`--oidc-config`). Hand-rolling JWS verification and JWKS rotation
  is security-critical code with no upside.
- **Why the tree:** pure Go. Its only transitive additions are
  `github.com/go-jose/go-jose/v4` (JOSE/JWS) and `golang.org/x/oauth2`.
- **Supply chain:** Apache-2.0, maintained under the CoreOS/Red Hat
  organisation and widely deployed. Hashes pinned in `go.sum`.

## golang.org/x/oauth2 v0.38.0

- **Replaces:** a hand-rolled authorization-code exchange. `internal/oidcrp`
  uses it for the authorization URL, PKCE (S256) and the code exchange.
- **Why the tree:** required by go-oidc anyway; the root package imports only
  the standard library and `golang.org/x/oauth2/internal` (the Google metadata
  module in its `go.mod` is needed only by the unused `google` subpackage).
- **Supply chain:** BSD-3-Clause, Go project (`golang.org/x`). Hashes pinned in
  `go.sum`.

## golang.org/x/crypto v0.62.0

- **Replaces:** nothing in-tree. Provides OpenSSH Ed25519 private/public key
  marshalling and SHA-256 fingerprints (`golang.org/x/crypto/ssh`) and bcrypt
  password hashing (`golang.org/x/crypto/bcrypt`) for server-side mechanical
  secret generation in `internal/hubvault/generate.go`.
- **Why the tree:** pure Go, no cgo; adds zero new transitive modules beyond
  the already-present `golang.org/x/sys`.
- **Supply chain:** BSD-3-Clause, maintained by the Go team (`golang.org/x`).
  Hashes pinned in `go.sum`.

## Transitive additions (registered with their parent)

| Module | Version | License | Pulled in by |
| --- | --- | --- | --- |
| `filippo.io/edwards25519` | v1.2.0 | BSD-3-Clause | mysql |
| `github.com/go-jose/go-jose/v4` | v4.1.8 | Apache-2.0 | go-oidc |
| `github.com/jackc/pgpassfile` | v1.0.0 | MIT | pgx |
| `github.com/jackc/pgservicefile` | v0.0.0-20240606120523-5a60cdf6a761 | MIT | pgx |
| `github.com/jackc/puddle/v2` | v2.2.3 | MIT | pgx |
