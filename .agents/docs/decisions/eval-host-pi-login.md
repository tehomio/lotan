# Eval trials borrow the host Pi login as an access-only copy

## Decision

`evalcore.PiRunner` can seed each trial with the operator's Pi login, so
`skill|persona|context eval run` works without `--key-env`. The runner (opt-in
through `PiRunner.HostAgentDir`; empty keeps today's behaviour) writes
`<scratch>/agent/auth.json` (0600) from the host `<agent dir>/auth.json` as an
**access-only copy**:

- OAuth entries have `refresh` set to `""`; every built-in provider builds
  requests from `access` alone.
- `api_key` entries whose key is a `!command` are dropped: the command's output
  is a secret the masker cannot know.
- A model written `<provider>/<model>` with a matching store entry seeds only
  that provider; otherwise every object entry is seeded.
- When that narrowing lands on an OAuth entry, the runner first runs the host's
  own `pi auth print-bearer-token --provider <p> --min-expiry <timeout+10m>`
  (output discarded, exit status ignored, 30 s cap) so the access token
  outlives the trial, then re-reads the store.

Every string of 8 bytes or more under a key (or beneath an enclosing key)
containing `access`, `refresh`, `token`, `key`, `secret` or `password` in the
*raw* host store, before narrowing or blanking, is masked as `***` in raw,
JSON-escaped and decoded forms across events, final text, trajectory, errors
and grader output. `accountId`, `enterpriseUrl` and region values stay readable.

## Rejected routes

- **Verbatim copy.** Pi refreshes an OAuth login when under five minutes remain
  and may rotate the refresh token. In a private scratch copy the new token is
  deleted with the scratch directory, leaving the host store with a dead one: a
  multi-hour eval run can log the whole fleet out.
- **Symlink to the host store.** Pi would refresh correctly, but the trial gets
  a write path to host credentials (an agent rewriting
  `$PI_CODING_AGENT_DIR/auth.json` or running `pi auth logout` hits the fleet).

## Invariants

- No refresh token enters a trial.
- No `!command` key is seeded.
- Refresh happens only through the host `pi auth` under Pi's own lock.
- The seeded file is removed as soon as pi exits, before output is read or
  graders run (graders inherit `PI_CODING_AGENT_DIR`).
- Any `--key-env` disables seeding (a stored login overrides environment keys in
  Pi); the CLI enforces this.
- `Run` must not be called concurrently when `HostAgentDir` and
  `EnableSubreaper` are both set: another trial's orphan reaping can kill a
  refresh in flight.

## Limits

Masking is literal substring matching: encoded or split output is not caught,
and a future Pi field with a non-matching name would be seeded unmasked. A
sandboxed trial cannot read the host store (the real `$HOME` is hidden), but a
run with `UnsafeNoSandbox` can, by absolute path. This is the same threat model
as `Keys`.
