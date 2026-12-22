---
name: lotan-appsec-audit
description: Performs a read-only periodic application security audit of main-branch files matching lifecycle.security_trigger via review-appsec, reporting concrete exploitable flaws and hardening notes with zero secret echo. Not for PR diff reviews, fixing code, or rotating credentials.
---

# AppSec Audit — read-only periodic codebase security review

<when-to-use>

Invoke on a periodic `security-audit` bead filed by `SecurityFlow`, or when an
operator explicitly requests a read-only application security audit of
`main`-branch files matching `lifecycle.security_trigger`. Never use this skill
for PR branch diff reviews (use [`lotan-hygiene-review`](./lotan-hygiene-review.md)),
code fixes, or credential rotation.

</when-to-use>

<inputs>

- Clean repository checkout at `main` (or current `HEAD`).
- `lifecycle.security_trigger.value` from `lotan --json status | jq
  .lifecycle.security_trigger.value` (`prefixes`, `tokens`, `suffixes`,
  `basenames`, `live_apply_roots`).
- Optional `security-audit` bead ID or target path subset from the caller.

</inputs>

<workflow>

1. **Resolve matched scope (fast no-op when empty).** Read
   `lifecycle.security_trigger.value` via `lotan --json status`. List tracked
   files (`git ls-files`) and filter to paths matching any configured
   `prefixes`, `tokens`, `suffixes`, `basenames`, or `live_apply_roots`. If
   `security_trigger.value` is empty or matches zero files, report `status:
   skipped` (`matched_paths_count: 0`) and stop without spawning `review-appsec`.
2. **Run read-only AppSec review.** Spawn `review-appsec` (strictly read-only)
   over the matched paths (in bounded batches when large) to identify concrete
   exploitable flaws: authentication/authorization bypasses, privilege
   escalation, injection, SSRF, path traversal, cryptographic misuse, unsafe CI
   or untrusted-repo execution, and raw secret leaks or echo. Separate concrete
   exploitable flaws (`must-fix`) from defense-in-depth hardening (`advisory`).
3. **Verify zero-echo redaction.** Before emitting or recording any finding,
   verify zero raw secret values, tokens, private keys, or credential literals
   appear in summaries, evidence, or logs; cite `file:line`, variable or rule
   name, and redacted context only.
4. **Record or return results.** Emit the structured audit summary (and, when
   requested on a `security-audit` bead with `lotan security record` available,
   record concrete `appsec_audit` findings with zero raw secrets). Never edit
   repository files, commit, open PRs, or rotate credentials directly.

</workflow>

<outputs>

Emit a concise read-only audit report:

- `status`: `completed` | `skipped`
- `matched_paths_count` and `findings_count`
- `Concrete exploitable flaws (must-fix)`: `file:line`, category, exploit path,
  redacted evidence, and concrete remediation (or `None.`)
- `Hardening notes (advisory)`: brief informational bullets (never auto-filed as
  separate beads)

</outputs>

<stop-conditions>

- `lifecycle.security_trigger.value` is empty or matches zero files: report
  `status: skipped` (`matched_paths_count: 0`) and stop without spawning
  `review-appsec`.
- Never edit files, apply patches, commit, push, open PRs, rotate credentials,
  or execute untrusted repository code.
- Never echo raw secret bytes in findings, comments, or logs.
- If a live secret leak is found, flag it as urgent `P0` / `needs-human` for
  immediate operator containment without reproducing the secret value.

</stop-conditions>
