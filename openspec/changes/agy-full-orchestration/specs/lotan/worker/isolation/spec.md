## ADDED Requirements

### Requirement: First-class Agy OS sandbox confinement on bwrap and Seatbelt
Under `[worker.sandbox]` with an `"agy"` worker, `bwrap` and `sandbox-exec` SHALL deny host `~/.gemini` by default, mount an isolated RW `app-data-dir` under `<StateRunDir>`, stage only allowlisted credentials, runtime files, and `plugins/lotan` read-only without copying secrets, expose `~/.pi/agent/auth.json` RO only when `"pi"` is in `[antigravity] claude_review_order`, and preserve `isolated` and `proxy-only` networking. Non-`agy` harnesses SHALL mask all of `~/.gemini`.

#### Scenario: Sandboxed Agy worker accesses staged credentials and isolated state while host `~/.gemini` secrets stay hidden
- **WHEN** a worker with `[worker] harness = "agy"` runs under `bwrap` or `sandbox-exec`
- **THEN** host `~/.gemini/antigravity-cli/{conversations,mcp_oauth_tokens.json,daemon}` and `~/.gemini/config/mcp_config.json` are unreadable, staged `antigravity-oauth-token-unified` and `plugins/lotan` are readable and reject writes (`EROFS`/`EPERM`), per-run `app-data-dir` writes succeed inside `<StateRunDir>`, and zero OAuth token bytes are copied into `StateRunDir`

#### Scenario: Non-Agy harness keeps `~/.gemini` completely masked
- **WHEN** a worker with `[worker] harness = "pi"` or `"claude"` runs under `bwrap` or `sandbox-exec`
- **THEN** every path under `~/.gemini` remains unreadable and unwritable
