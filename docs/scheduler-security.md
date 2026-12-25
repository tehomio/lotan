# Security hygiene

Lotan carries two small security loops sized for a one-to-five-user homelab. Both
are opt-in, and both keep the untrusted-repository isolation the rest of Lotan
relies on.

- **Static AppSec review.** A read-only `review-appsec` persona reviews a pull
  request only when its diff matches `lifecycle.security_trigger`, and reviews
  the codebase periodically over the same paths on `main`.
- **A deterministic control plane.** The built-in `security` supervisor plugin
  (`SecurityFlow`) triages CVEs and secret leaks from two sources, contains
  leaks without ever echoing the secret, and rotates credentials from
  `lotan-server` only.

This page is the operator reference. The scheduler overview is
[`scheduler.md`](./scheduler.md); the Hub and server-side supervisor are in
[`scheduler-enterprise.md`](./scheduler-enterprise.md).

## PR-time review: `review-appsec`

`review-appsec` is a read-only reviewer. It never edits files, files beads,
rotates credentials, runs repository code or mutates git state, and it never
quotes a secret: a finding cites `file:line`, the rule or variable name and
redacted context.

It runs inside the existing Build review step (`review-gate` in
`lotan-build`, `review-verify` in `lotan-build-direct`, and the
`lotan-hygiene-review` skill). The step checks the run branch's changed paths
against `lifecycle.security_trigger.value`:

- empty or no path matches: `appsec_triggered=false` is recorded and the
  persona is not spawned (a fast no-op, no extra formula step);
- a path matches: `appsec_triggered=true` is recorded with the matched paths and
  `review-appsec` reviews the diff.

Only a concrete, exploitable flaw blocks (authorization gaps, injection, a
hardcoded real credential, raw secret echo, unauthenticated webhook acceptance,
unsafe CI workflow execution). Hardening advice is advisory and never blocks.

`[security_trigger]` is committable, in `.agents/lifecycle.toml`:

```toml
[security_trigger]
prefixes  = ["internal/hubserver/", ".github/workflows/"]
tokens    = ["auth", "token", "secret", "vault", "webhook", "rotate"]
basenames = ["Dockerfile", "mise.toml"]
```

A path matches on a prefix, a suffix, an exact basename, or a token appearing
in it. The core adapter default is empty, so a repository that sets nothing never
triggers a review.

### Periodic audit

With `[supervisor.security] audit_enabled = true` (or `[security.audit]` on the
server), the flow reads `[security_trigger]` from the bare mirror with
`git show` (nothing is checked out, no hook runs). Once `audit_interval_days`
have passed with no open `security-audit` bead it files one deduplicated P2
`security-audit` bead directing the `lotan-appsec-audit` skill and
`review-appsec` over the matched `main` paths, and records the audit in the
Hub. `lotan security audit` triggers the same thing on demand.

## Dual-source CVE and secret triage

Findings arrive two ways and land in one store:

| Source | How | Notes |
| --- | --- | --- |
| GitHub alerts | `SecurityFlow` polls Dependabot and Secret Scanning (`hubforge` on the server, `gh api` in a standalone supervisor) | a `403` or `404` (no GitHub Advanced Security) is skipped silently; alerts that disappear are marked `fixed` |
| Pushed reports | `POST /api/v1/security/ingest/{source}` or `lotan security record` | `generic`, `govulncheck`, `trivy`, `gitleaks` and `sarif` |

The source names `dependabot` and `github-secret-scanning` belong to the poller;
a non-admin push cannot use or impersonate them.

A finding is fingerprinted from non-secret coordinates (repository, kind,
advisory or rule, package or path, line, commit), so a repeat bumps
`occurrence_count` instead of creating a row. Kinds are `cve`, `secret_leak`,
`sast` and `appsec_audit`; severities are `critical`, `high`, `medium`, `low`
and `info`; statuses are `open`, `triaged`, `pr_linked`, `fixed`, `dismissed`
and `contained`.

### CVE triage

Open CVEs at or above `min_severity` (default `high`) are correlated with open
Renovate and Dependabot pull requests by advisory id (CVE, GHSA, `GO-`) or by
`(package, fixed version)`:

- a green, mergeable, non-major PR with no `never_unattended` hit is
  fast-tracked and merged pinned to its head SHA, unless an admin owns the
  release and lists that PR (or the owner record cannot be read), as for
  Renovate; the next tick retries once ownership returns;
- a major bump, or one a guardrail blocks, raises a dedicated
  `security-cve-merge` approval card (the existing `renovate-merge` card stays
  owned by `RenovateFlow`); the flow withdraws the card when the PR closes,
  merges or moves its head;
- with no healthy fix PR it files one deduplicated P1 `security-cve` bead
  (`drain_mode = "auto"`, capped at `max_open_beads`, default 3). A
  `never_unattended` hit marks the bead `needs-human` and keeps it out of the
  auto-drain.

Findings below the floor are stored and shown but never file a bead.

### Secret-leak containment

An open `secret_leak` files a P0 `security-secret-leak` bead marked
`needs-human`, never auto-drained. Lotan itself never rewrites git history or
sets `deploy_hold`. The bead lists the human steps in order: (1) rotate or
revoke the credential at its issuer and verify nothing still uses the old
value; (2) if needed, purge it from git history (`git filter-repo` or BFG) with
a coordinated force-push and resolve the scanner alert; (3) audit the issuer's
access logs for the exposure window, from the leaking commit until revocation.
An open `secret_leak` also triggers the matching rotation rule (or a
`security-rotate` approval card).

## Zero-echo containment

A raw secret value is never stored, printed, logged, filed in a bead or sent in
a wake. The guarantees stack:

1. **Dropped at decode.** The parsers never decode the secret-bearing fields:
   `gitleaks` `Secret` and `Match`, GitHub Secret Scanning's secret, and Trivy
   `Secrets[].Match`. A SARIF, generic or webhook result is a `secret_leak`
   when any of these hold:
   - its tool driver, its ingest source (the `{source}` path segment as well as
     the report's own) or a tool detail key (`tool`, `scanner`, `driver`,
     `source`, `detected_by`, `product`, ...) names a secret scanner
     (gitleaks, trufflehog, detect-secrets, GitGuardian, GitHub secret
     scanning). Under `source`, `detected_by` and `product`, which often hold
     a path or code, only a scanner's own name (or a prefix of the value)
     counts, never a word such as "secret" inside the value;
   - its rule id, name or tag names a token, key, pat, secret, password,
     credential or jwt. For a tool known to be a static analyser (CodeQL,
     Semgrep, gosec, ...) a credential word counts only with an exposure
     qualifier (hard-coded, embedded, leaked, exposed, plaintext), a secrets
     ruleset path (`generic.secrets...`, `detected-...-key`) or CWE-798/259,
     so `js/missing-token-validation` or `js/insufficient-password-hash` stay
     `sast`;
   - its rule description or producer title states an exposed credential: an
     exposure qualifier within two words of a credential noun ("Potential
     hardcoded credentials", "Password stored in plaintext"). A qualifier that
     describes something else ("Exposed endpoint lacks CSRF token") does not
     count.

   A secret leak keeps only coordinates: repo, kind, source, severity,
   status, file path, line, commit, rule id, secret type, an `external_id`
   token and a synthesized title. No snippet, no message, no detail; its
   advisory id, aliases, package, ecosystem and versions are cleared, and a
   rule id holding a token-like run or a structural secret (below) is
   cleared too. The title is `Secret detected: ` plus the kept rule id or
   secret type (just `Secret detected` when neither is usable), built from
   the scrubbed values, so a raw rule id or secret type never reaches it. A
   secret scanner's leak is always `critical` (gitleaks SARIF sets no
   level). A leak is never refused: containment must still file its bead.

   A leak's `external_id` is kept verbatim only when it is a provider alert
   id (`secret-scanning:12`, `dependabot:3`: a lower-case name, a colon and
   up to 20 digits) or lotan's own `leak-<16 hex>` token. Any other value
   becomes `leak-` plus the first 16 hex characters of its SHA-256, so it
   keeps one identity per producer id without storing the id. A leak with
   no file, line or commit adds this token to its fingerprint, so two
   location-less alerts of the same type (GitHub secret-scanning alerts,
   `generic` leaks) stay two findings.

   **Secret types** come from a closed vocabulary of lower-kebab names
   (`github-pat`, `vault-token`, `aws-secret-access-key`, `slack-webhook-url`,
   `private-key`, ...) plus `generic`. A producer's type is matched with case
   ignored and `_` or whitespace read as `-`; known aliases (GitHub
   secret-scanning types such as `github_personal_access_token`, and the
   gitleaks, Trivy and SARIF rule and category names) map to their canonical
   name, and any other value becomes `generic`. This applies to every kind,
   and a stored finding whose secret type is outside the vocabulary is
   refused.

   **Structural fields of other kinds.** A `cve`, `sast` or `appsec_audit`
   finding whose external id, advisory id, alias, package, ecosystem,
   installed or fixed version, or rule id still looks like a credential after
   scrubbing is refused, naming only the field: `lotan security record` exits
   `2` and the Hub answers `400 secret-echo-blocked`, and nothing in the
   report is stored. A value looks like a credential when it holds a run of
   32 or more base64 characters (no `-`, `.`, `:`, `@` or `~`) mixing upper
   case, lower case and digits; a run of 20 or more letters and digits mixing
   all three; a run of 32 or more letters and digits mixing letters and
   digits; a run of 16 or more digits; or a word of 12 or more bytes holding a
   letter, a digit and one of `! $ % & * # ?`. No credential word is checked
   in these fields, so `jwt-go`, `GHSA-8r8j-xvfj-36f9`,
   `github.com/Masterminds/semver/v3`, `1:2.36.1-8+deb11u1` and
   `js/insufficient-password-hash` are kept as they are.

   Everything else keeps free text only when it is safe to:
   - **Titles.** A producer title or SARIF message is kept only when the tool
     is known not to be a secret scanner, the rule is identified, the rule
     names no credential word, and the text itself names no credential and
     holds no run of 16 or more token characters mixing letters and digits
     (or of 24 or more, across dots, mixing upper case, lower case and
     digits). Any other title becomes the rule id, or `Security finding` when
     there is none or the rule id itself holds a token-like run. An advisory
     (`cve`) keeps its summary.
   - **Detail.** Detail is allowlisted, not denylisted. A tool not known to be
     a non-secret tool, an unresolved rule, or a rule naming a credential word
     keeps only structural keys (tool identity, version, rule, CWE/CVE,
     package, path and line coordinates); every other key is dropped whatever
     its name. A tool identity value (`tool`, `source`, `product`, ...) always
     classifies the finding but is kept only when it names a known non-secret
     tool: ESLint's per-message `source` is code, not a tool. Every other
     structural value (category, confidence, versions, CVSS, ...) is dropped
     when it holds a token-like run, and a non-structural key whose name
     itself looks secret-bearing is dropped with its value. A known tool's other keys (`snippet`, `lines`, ...) are kept
     only when their value passes the same credential-word and token check.
   - **Known tools** match on the whole lowercased name with separators
     removed, or a prefix of it (`Semgrep OSS`, `SonarQube`), never on a
     substring: `mykicsfork` is unknown.

   The detail filter runs again when findings are listed or shown, so rows
   stored earlier never print a snippet.

2. **Scrubbed.** `security.ScrubFinding` redacts every text field and strips
   terminal control sequences before anything is persisted or shown. Every
   ingest path (the parsers, the Hub, the supervisor host and the CLI) runs
   it, and running it again changes nothing.
3. **Asserted.** `AssertNoRawSecret` then blocks any remaining credential
   signature, and `AssertFindingClean` adds the secret-type and structural
   checks above. The store fails closed with `ErrSecretEchoBlocked`, and an ingest
   reply is `400 secret-echo-blocked` that never quotes the input.
4. **Local first.** `lotan security record` parses and redacts on your machine,
   re-checks every finding, and only then posts to the Hub or writes the
   standalone store. A scanner report holding real secrets never leaves the
   host unredacted. Run the scanner with its own redaction on as well (for
   example `gitleaks detect --redact`).

Error text built from a rejected document never quotes it.

The text and token checks are heuristics that fail closed. In free text (titles,
snippets, code lines) any word of 16 or more characters between whitespace or
quotes that mixes letters and digits counts, symbols included
(`Xk9!mQ2$vL7#pR4@zW`), as does any run of 16 or more digits; so a long
versioned identifier, a UUID or a path with digits in a title or snippet also
drops it. Structural values only get the narrower run checks. Not caught, when
not in a recognised shape and found in a known tool's free text for a rule
naming no credential: a credential shorter than 16 characters, one made only of
letters (or only of letters and symbols), one made only of digits and symbols
with no run of 16 digits, one with a quote inside it (the quote splits the
word), and an all-lowercase dot-separated token whose parts are each shorter
than 16 characters. Only classification by rule and tool keeps those out. The
checks run on the whole text before it is truncated to its stored length, so a
token cut at the limit is still caught.

The ingest audit record names the report format only when it is a known one
(`generic`, `govulncheck`, `trivy`, `gitleaks`, `sarif`), and `unknown`
otherwise, so a caller's `format` text never reaches the audit log.

### Audit rows and rotation rows

An audit row (repo, target, reason, detail) and a persisted rotation row carry
one of two things: the server's own value for anything it resolved or
configured, or the caller's text through `security.SafeIdentifier`. That
function fails closed: it returns `[REDACTED]` when scrubbing changes the text,
when it holds a control character, or when it looks like a credential (a
token-like run, a password-like word), so a legitimate but token-like caller
string such as a 32-hex ID is redacted too.

- **Ingest.** Until the repository resolves, `hub_repo_id` (or the repo named in
  a finding) and an invalid `{source}` are recorded through `SafeIdentifier`.
  Once it resolves, the row keeps the repository's own `hub_repo_id`. A refusal
  for a resolved repository records its own ID; the response still echoes only
  the caller's reference, so an unauthorized and an unknown repository stay
  indistinguishable.
- **Refused or failed requests (`api.request` rows).** The target is shown
  against the route the request matched: literal route words (`repos`,
  `security`, `rotate`) stay readable, the `{repoId}` segment and every other
  wildcard segment (finding, bead, drain, lease ids) are caller text. A clean
  repo ID (`qa/alpha`) or one the store resolves is recorded verbatim; any
  other segment goes through `SafeIdentifier` and is `[REDACTED]` unless clean
  (`auditRepoRef`, applied to every audit row's repo column). A path that
  matches no route (extra segments, an unescaped secret containing `/`, a
  method the route does not serve) keeps only the literal words of registered
  routes and records every other segment as `[REDACTED]`; its repo column
  keeps only an ID the store resolves. A `{clientId}` the registry holds stays
  verbatim. A security-ingest denial for an
  unconfigured `{source}` records it through `SafeIdentifier`, and the
  `no such hub repository` and `no such security finding` 404s echo the
  caller's ID the same way.
- **Manual rotation.** The rule is caller text until the executor resolves it,
  and the executor accepts an unknown rule so it can report it. The row's
  target and `detail.rule`, and every refusal message, carry
  `SafeIdentifier(rule)` until the executor answers with anything but
  `unknown rule`; only then does the row keep the configured name verbatim. An
  unknown rule answers `404 unknown-rule` with the fixed reason
  `unknown rotation rule <redacted-or-plain name>`, never the executor's quoted
  error.
- **Finding ID on a manual rotation.** The audit detail always records
  `findingId` through `SafeIdentifier`. The rotation row links the finding only
  when it exists in the repository's findings; an ID that does not exist leaves
  `finding_id` empty. A store failure answers `500` and an audited failure.

Findings stored before these rules existed are not migrated. The findings store
has shipped only on the unreleased security epic branch, never on `main` or in a
tagged release, so no deployment holds such rows outside test hubs. Their detail
is filtered on read; titles at rest are left as stored.

## Hybrid credential rotation

Rotation executes only on `lotan-server`. Rules and adapters are declared in the
server's trusted `--supervisor-config`, never in a repository, so a pull request
cannot choose what the server rotates or runs.

Two mechanisms, chosen per rule with `backend`:

- **Native Vault** (`vault_lease_revoke`, `vault_approle`, `vault_kv_v2`): the
  Hub calls Vault's HTTP API directly (no `vault` binary, TLS verified, no
  redirects). A KV v2 rule writes a fresh `crypto/rand` value and keeps sibling
  keys through a check-and-set write. An AppRole rule mints a new secret id and
  destroys the old accessor only after the rule's `verify_command` passes.
- **Trusted adapter** (`adapter`): a `command` and `verify_command` run as an
  absolute argv (never through a shell) under a scrubbed environment, with a
  short-lived Vault token minted per run and revoked afterwards. Output is
  capped at 16 KiB and scrubbed of the rotated value.

Gates, all on the server:

- **`auto_rotate`** (default `false`). Off, a rotation creates a pinned
  `security-rotate` approval card; an admin approval runs it. On, the rule runs
  at once, and a rotation or verification failure raises a
  `security-rotation-failed` wake and `needs-human`. It is urgent (a sev1) when
  a leak triggered the rotation, or when the credential changed but was not
  verified; otherwise the old credential still works and the failure waits in
  the supervisor's digest.
- **`rotation_cooldown`** (`5m` to `168h`, default `1h`). A repeat inside the
  window is recorded as `cooldown_blocked` unless an admin passes `--force`. A
  force never replaces an approval.
- **`rotate_interval`**. Optional preventive rotation; the flow rotates a rule
  whose last success is older than the interval. For gated rules
  (`auto_rotate = false`), a rejected scheduled card stays suppressed until a
  rotation succeeds and re-anchors the schedule, while a failed or
  `cooldown_blocked` approved attempt retries with a fresh card (waiting out
  `rotation_cooldown` from the last executed run; recovered `pending_approval`
  rows that never executed do not start the cooldown).

**Stale recovery and history retention.** On each tick `SecurityFlow` reconciles
non-terminal rotation rows: `running` rows older than 30 minutes are marked
`failed`, `pending_approval` rows whose card was `rejected` become `rejected`,
rows whose card was `withdrawn` become `failed` immediately, and rows whose card
was `approved` without completing or is missing are marked `failed` after 30
minutes so the schedule can resume (withdrawn and missing-card recoveries never
executed and do not count toward `rotation_cooldown`). On startup and daily
thereafter, `lotan-server` prunes terminal security history (fixed or dismissed
findings, terminal rotations, and completed audits) older than 90 days, always
keeping the latest succeeded rotation per rule, the latest audit per repository,
and all non-terminal rows.

A supervisor token cannot rotate or decide a `security-rotate` card: both are
refused with `403`. The audit log records `security.rotate`, `security.ingest`,
`security.audit` and `approval.decide`.

A sketch of the server configuration (see `lotan-server --help` for the
`--supervisor-config` flag). A `[security.ingest.webhooks.*]` table without
`[flows.security] enabled = true` is refused with exit `2`:

```toml
[flows.security]
enabled = true

[security]
min_severity = "high"
max_open_beads = 3

[security.ingest.webhooks.gitleaks]
format = "gitleaks"
secret_file = "/run/secrets/lotan-ingest-gitleaks"

[security.rotation.rules.kv-app]
backend = "vault_kv_v2"
mount = "secret"
path = "apps/web"
key = "api_token"
auto_rotate = false
rotation_cooldown = "1h"
secret_types = ["github-pat"]

[security.audit]
enabled = true
interval_days = 7
```

The local `[supervisor.security]` table holds only policy (`enabled`,
`poll_interval_minutes`, `poll_github`, `min_severity`, `max_open_beads`,
`merge_method`, `audit_enabled`, `audit_interval_days`). It is local-only: a
committed `.agents/lotan.toml` that declares it is refused with exit `2`.
`lotan supervisor security [--json]` prints the effective policy
(`lotan.supervisor.security/v1`) with no secret value.

A rule's `secret_types` entry matches an open leak when it equals the leak's
rule id (case ignored), or when it and the leak's secret type normalise to the
same vocabulary name: `github_personal_access_token` and `github-pat` both
match a `github-pat` leak. An entry outside the vocabulary normalises to
`generic`, which never matches by type, so it matches only a leak whose rule id
is that entry. Leak beads and wakes name the leak by its vocabulary secret type
only.

## Worker Vault token guard

Every worker started by `lotan worker` (`worker.Run`) gets a per-run Vault
token-helper guard so `vault` CLI commands inside a worker pane (including
`vault server -dev` without `-dev-no-store-token` and `vault login`) cannot
read or overwrite the operator's `~/.vault-token`.

- **Injection and lifecycle.** Before spawning the child, `worker.Run` creates
  a `0700` per-run guard directory beside the run journal (falling back to
  `os.TempDir()`), writes a `0600` `vault.hcl` pointing `token_helper` at a
  `0700` POSIX `sh` script inside that directory, and exports
  `VAULT_CONFIG_PATH` to the child. The guard directory is removed on worker
  exit. Setup errors fail open with one diagnostic line on stderr.
- **Precedence and opt-out.** `VAULT_CONFIG_PATH` is injected after
  `[worker.env_policy]` `deny` rules, so a broad deny rule such as `VAULT_*`
  cannot disable the guard. Setting `VAULT_CONFIG_PATH` explicitly in
  `[worker.env]` (`Options.ExtraEnv`) opts out and skips creating the guard.
- **Token helper semantics.** `store` writes the token from stdin to a `0600`
  file inside the per-run guard directory (never `$HOME/.vault-token`) and
  prints a short notice on stderr. `get` prints that per-run file if present,
  else the contents of `$VAULT_TOKEN_FILE` when set and readable (preserving
  leased worker access), else nothing. `erase` removes only the per-run file.
  As a result, unleased workers no longer read `~/.vault-token` through the
  `vault` CLI.
- **Defense in depth and residual gaps.** The guard only intercepts `vault`
  CLI token-helper calls. It does not block direct filesystem reads or writes
  to `~/.vault-token`, and subagents that do not inherit the worker's
  environment (for example, a Claude Code adapter environment allowlist or
  separate `herdr` panes) do not receive `VAULT_CONFIG_PATH`; those gaps are
  tracked in follow-ups. Enabling `[worker.sandbox]` with `backend = "auto"`
  masks host credential files (including `~/.vault-token`) from the worker
  filesystem altogether.

## `lotan security`

`lotan security status|list|show|record|audit|rotate` prints the
`lotan.security.cli/v1` document with `--json`.

With `[server] enabled = true` each verb calls the Hub API, naming the
repository with `--hub-repo` (default: this repository's canonical Hub id) and
authenticating with the admin token (`--hub-token-file`,
`$LOTAN_HUB_ADMIN_TOKEN_FILE`, `[server] admin_token_file`, then
`[server] token_file`). Without a Hub the same verbs read and write the
repository's standalone store, `~/.lotan/repos/<key>/security.sqlite`, which
shares the Hub's schema and queries. A read of a repository that never recorded
anything is empty and creates no file.

| Verb | Does |
| --- | --- |
| `status` | open counts by severity and kind, open secret leaks, pending rotations, last audit |
| `list [--kind K] [--severity S] [--status S] [--source SRC]` | findings, most recently seen first |
| `show FINDING_ID` | one finding's non-secret coordinates and linkage (offline, a fingerprint also works) |
| `record --source SRC [--format F] [--commit-sha SHA] FILE\|-` | parse and redact a scanner report locally, then post it to the Hub or write the standalone store |
| `audit [--list]` | trigger an on-demand AppSec audit on the Hub; `--list` shows recorded audits (also offline) |
| `rotate --rule NAME [--force] [--finding ID]` | run a rotation rule on the Hub; `rotate --list [--rule NAME] [--rotation-status S]` lists attempts |

`record` reads at most 4 MiB, accepts at most 500 findings per post (larger
reports are split), and takes the format from `--format`, else from `--source`
when it names one of `generic`, `govulncheck`, `trivy`, `gitleaks` or `sarif`,
else `generic`.

```sh
govulncheck -json ./... > govulncheck.json
lotan security record --source govulncheck govulncheck.json

gitleaks detect --no-banner --redact --report-format json --report-path - \
  | lotan security record --source gitleaks -
```

`rotate` and an on-demand `audit` refuse without a Hub, exit non-zero and change
nothing:

```text
lotan: security rotate: [server] is not enabled: credential rotation executes only on lotan-server; nothing was rotated
```

A Hub refusal (cooldown, approval required, unknown rule, a forbidden token)
exits `1` with the Hub's reason on stderr, and with `--json` also as a document
whose `message` carries it. A malformed command exits `2`.

### CI usage

A scheduled workflow can post scanner output straight to the Hub, which parses
and scrubs it the same way:

```text
POST ${LOTAN_HUB_URL}/api/v1/security/ingest/{govulncheck|trivy|gitleaks}?hub_repo_id=<owner/repo>&format=<source>
```

authenticated with the per-source webhook secret.
