# lotan/throttling Specification

## Purpose
How lotan sizes the fleet under subscription usage and host pressure: discovering and polling every subscription account the agent harness fails over between, pooling their samples into one throttle observation, and the throttle and limit configuration and state operators read.

## Requirements

### Requirement: Account discovery follows login and logout

On each usage pass Lotan SHALL resolve effective stock membership without a restart and use only verified members. New verified members become eligible, removed members cease to count, and an unreadable credential is not itself a membership removal. With `usage.discover_accounts = false`, only the configured base scope of verified membership SHALL count toward throttling.

#### Scenario: A second account logs in
- **WHEN** a newly logged-in subscription becomes a verified member of the effective rotation
- **THEN** the writer considers it for sampling on the next pass, subject to its provider's request bounds and cooldown

#### Scenario: An account logs out
- **WHEN** a member is removed from the effective rotation
- **THEN** it is no longer queried or counted and its per-account usage series ends
- **AND** if the membership instead stays unchanged but the credential becomes unusable, any still-matching prior sample counts only as stale; without one the member is unavailable

#### Scenario: Discovery off
- **WHEN** `usage.discover_accounts = false` and the verified rotation contains a base and reserve account
- **THEN** only the configured base scope counts toward throttle observations; the complete resolved rotations remain in the interchange

### Requirement: Credentials stay read-only

Only the writer (the conductor holding the usage-writer lease) SHALL read necessary OAuth access material for selected members, read-only, and send it only to the corresponding verified usage service. Refresh remains with the stock keeper. No usage consumer or diagnostic SHALL expose credentials, credential-derived identity, auth paths, account emails or raw responses. Followers and disabled loops SHALL NOT look up usage credentials.

#### Scenario: An exposed sidecar is warned without its contents
- **WHEN** the legacy multi-account credential sidecar is readable by others
- **THEN** Lotan ignores it, without reading credentials from it or logging its contents

#### Scenario: An exposed state file is warned without its contents
- **WHEN** the shared usage snapshot is group- or other-readable or belongs to another user
- **THEN** Lotan does not accept observations from it and diagnoses only the unsafe-file category, without exposing contents

#### Scenario: Unusable access material
- **WHEN** selected OAuth material is missing, expired, ambiguous or supplied by an unsafe credential source
- **THEN** Lotan does not refresh or send a request for that member, nor fabricate a fresh sample
- **AND** it reports only sanitized failure information

### Requirement: The throttle acts on the least-used readable account

An account SHALL count toward the pooled usage when it has a reading, `fresh` or `stale`. The level SHALL be set by the F/A rule of "Stale readings are lower bounds", so that the fleet keeps working on the least-used account the harness can fail over to while never raising the level on a stale reading that could be the failover target. An `absent` account SHALL NOT count. The thresholds and the cap curve SHALL be unchanged.

#### Scenario: A reserve account keeps the fleet at full width

- **WHEN** `anthropic` is at 96 % and `anthropic-account-2` at 40 %, both `fresh`
- **THEN** the level is none and the cap is the configured width

#### Scenario: Halt only when every account is at the halt

- **WHEN** `anthropic` is at 96 % and `anthropic-account-2` at 97 %, both `fresh`
- **THEN** the fleet is halted

### Requirement: Each polled account is in exactly one state each poll

A member SHALL be `fresh` (validated success within the freshness bound), `stale` (retained after failure or aged past the bound) or `unavailable` (no usable observation) in the snapshot. Throttle state SHALL represent `unavailable` as the existing `absent` state. Consumers SHALL recheck age at use and never promote stale or unavailable data; retention never changes sample time.

#### Scenario: An unreadable account is excluded
- **WHEN** one member has a fresh reading at 80% and another has neither a current nor a retained usable sample
- **THEN** the latter is `unavailable` on disk, `absent` to the throttle and does not count; the fresh reading sets the 80% level

#### Scenario: An old reading is stale, not dropped
- **WHEN** a matching, valid reading has aged past the freshness bound or is retained after a failed request
- **THEN** it remains stale with the original sample time and counts only as a lower bound

### Requirement: The pooled binding reset is the earliest account release

The pooled observation's binding reset SHALL be the earliest, over the accounts whose readings set the level (a `stale` account's windows read after the reset rule of "Stale readings are lower bounds"), of each account's binding reset at the level's threshold (95 % when the level is halted, otherwise 75 %), where an account's binding reset is the latest reset among its present windows at or above that threshold. Between equal instants a provider reset SHALL be preferred over a nominal one. A 7-day-only account's binding reset SHALL be its 7-day reset.

#### Scenario: Halt resumes at the earliest account

- **WHEN** both accounts are at or above 95 %, `anthropic` releases at T1 and `anthropic-account-2` at T2 earlier than T1
- **THEN** the halt is recorded until T2

#### Scenario: A throttled level uses the level's threshold

- **WHEN** `anthropic` has a 5-hour window at 97 % resetting at T1 and a 7-day window at 80 % resetting at T2 later than T1, and `anthropic-account-2` is at 82 % resetting at T3
- **THEN** the level is 80 % and its reset is the earlier of T2 and T3, never T1

### Requirement: No readable account keeps the fail-safe contract

Usage SHALL be undetected only when no account has a usable fresh or stale reading. Before the first snapshot read attempt, persisted throttle state SHALL be kept. While undetected, a halt holds until its recorded reset, a throttled level holds until a reading or its recorded reset, and level none runs at full width. Lotan SHALL journal `usage.undetected` once per episode.

#### Scenario: Every account fails
- **WHEN** the level is 80% and a snapshot pass yields no usable fresh or retained matching stale observation
- **THEN** `usage.undetected` is journaled once and the 80% level holds until a reading or the recorded reset

#### Scenario: A carried account keeps usage detected
- **WHEN** every usable observation is stale
- **THEN** usage stays detected and no `usage.undetected` is journaled

### Requirement: A single account behaves as before

With only one effective account a provider's level and reset SHALL be those derived by the F/A rule from that account's reading. A fresh reading sets the level as in single-account Lotan and a stale reading is a lower bound.

#### Scenario: Only the base account exists
- **WHEN** the effective rotation contains only the base account and its reading is fresh
- **THEN** the observation equals the one single-account Lotan derives from the same sample

### Requirement: Account discovery configuration

`[usage] discover_accounts` (boolean, default `true`) SHALL be accepted in any layer and printed by `lotan config` in `usage` directly after `auth_key`. `usage.auth_keys` (ordered throttle provider keys) and `usage.provider_weights` (positive integer weights by key) SHALL likewise be accepted in any layer and printed. An unlisted key's weight SHALL be ignored and a listed key without a weight SHALL weigh 1. `usage.auth_file` and legacy `usage.auth_key` SHALL remain local-only. These keys SHALL NOT move the home snapshot or replace verified stock membership with auth-key enumeration.

#### Scenario: Reserved key refused
- **WHEN** `usage.auth_key` or an entry in `usage.auth_keys` is `pool`, `auth_keys` is empty or has duplicates, or a weight is not a positive integer
- **THEN** loading fails naming the offending key

#### Scenario: Committed layer may turn discovery off
- **WHEN** the committed layer sets `usage.discover_accounts = false`
- **THEN** loading succeeds and `lotan config` prints `"discover_accounts": false`

#### Scenario: Committed layer may name the providers and weights
- **WHEN** the committed layer sets `auth_keys = ["anthropic", "openai-codex"]` and `provider_weights = { anthropic = 2, "openai-codex" = 1 }`
- **THEN** loading succeeds and `lotan config` prints both keys

#### Scenario: Legacy and list keys together are refused
- **WHEN** a local layer sets the legacy `auth_key` and any layer sets `auth_keys`
- **THEN** loading fails with a message naming both keys

#### Scenario: Runtime and credentials use a different local path
- **WHEN** an enabled loop uses a `state_dir` override or a supported local auth path
- **THEN** the snapshot stays at `~/.lotan/usage.json`

### Requirement: Account readability episodes are journaled to the usage ledger

An account's unreadable episode SHALL open on the first read at which the account is no longer `fresh`, and SHALL close on the next read at which it is `fresh` again. When it opens, lotan SHALL journal `usage.account_unreadable` with data `{account, kind, since}` once and print one stderr notice; when it closes, lotan SHALL journal `usage.account_readable` with data `{account}` once. A repeated read within an open episode SHALL write nothing.

#### Scenario: A long outage is journaled once

- **WHEN** `anthropic-account-2`'s reading stays older than `stale_after_seconds` for ten reads and then a fresh reading appears
- **THEN** exactly one `usage.account_unreadable` (kind `stale`) and one `usage.account_readable` are journaled, and exactly one stderr notice is printed

#### Scenario: A transient failure while fresh is not an episode

- **WHEN** `anthropic-account-2`'s reading is no older than `stale_after_seconds` at every read
- **THEN** no `usage.account_unreadable` or `usage.account_readable` is journaled and no notice is printed

### Requirement: Readability episode records are credential-free and restart-safe

`usage.account_unreadable` SHALL identify the verified non-secret member within its provider, with `kind` equal to the opening throttle state (`stale` or `absent`) and `since` equal to the time of the opening read. The notice SHALL carry that identity, kind, time and the existing effect clause, never a credential or a credential-derived identity.

#### Scenario: The notice carries no token
- **WHEN** an unreadable episode opens for a member whose label matches a member in the other provider
- **THEN** the ledger and notice identify the opening member within its own provider without revealing credential material or merging the episodes

### Requirement: Open readability episodes survive a restart

Open episodes SHALL survive a restart by folding the ledger. An account for which no snapshot observation pass has yet been made in this process SHALL open no episode before its first pass.

#### Scenario: A restart does not reopen an open episode
- **WHEN** the ledger holds an unresolved `usage.account_unreadable`, the conductor restarts, and the same member in the same provider is still not fresh
- **THEN** no second `usage.account_unreadable` is journaled for it

#### Scenario: A never-polled account opens no episode
- **WHEN** the conductor has just started and has not attempted a snapshot read
- **THEN** no `usage.account_unreadable` is journaled for any account

### Requirement: The readability notice names the account's effect

The notice SHALL carry one effect clause naming the account's state when the episode opens: `its last reading counts as a lower bound` for `stale`, and `it has no reading` for `absent`.

#### Scenario: The notice names the account's effect

- **WHEN** `anthropic-account-2` opens an unreadable episode while `stale`
- **THEN** the notice reads `usage throttle: subscription account anthropic-account-2 unreadable since <since> (stale); its last reading counts as a lower bound` and carries no token

### Requirement: Readings identify their windows by length

Lotan SHALL positively identify five-hour and seven-day windows by verified provider semantics, never by assuming slot order. Only present windows carry bounded utilization and reset data, with the nominal-reset distinction preserved. At least one usable window is required. A missing window is not zero.

#### Scenario: A 7-day-only account is a complete reading
- **WHEN** only the verified seven-day window is present at 60% resetting at T
- **THEN** the reading has no five-hour window, its effective usage is 60% and its binding reset is T

#### Scenario: Windows are identified by length, not slot
- **WHEN** the first response slot is positively identified as a seven-day window
- **THEN** it is not treated as the five-hour window

#### Scenario: An entry without a window is no reading
- **WHEN** neither window can be positively identified and validated
- **THEN** no fresh reading is made

### Requirement: Stale readings are lower bounds

A source-stale reading or one past its effective freshness bound SHALL be a lower bound with no additional age limit while membership still matches. Each present stale window whose reset has passed reads 0% for throttling; a missing window is not synthesized. A stale reading SHALL never lower the level.

#### Scenario: A stale window that has reset reads zero
- **WHEN** a stale account's five-hour window at 97% has reset but its seven-day window at 40% has not
- **THEN** its lower bound is 40%

#### Scenario: A stale reading never lowers the level
- **WHEN** the level is 90%, no account is fresh, the lowest lower bound is at the 75% level, and the recorded reset has not passed
- **THEN** the level stays 90% until its recorded reset passes

### Requirement: Fresh readings set the level and every reading caps a rise

F is the level of the lowest `fresh` usage; A the level of the lowest reading of any account (`stale` as lower bounds). With a `fresh` account the new level SHALL be F if F is at or below the current level, else max(current, A); with none, max(current, A). When the new level is max(current, A), a current level whose recorded reset has passed SHALL count as none.

#### Scenario: A passed reset releases the level

- **WHEN** the level is 80 % with a recorded reset that has passed, `anthropic` is `fresh` at 90 % and `anthropic-account-2` is `stale` at 30 %
- **THEN** the level drops to none

#### Scenario: A passed reset does not override a lower fresh level

- **WHEN** the level is 80 % with a recorded reset that has passed, `anthropic` is `fresh` at 78 % and `anthropic-account-2` is `stale` at 10 %
- **THEN** the level is the 75 % level

#### Scenario: A fresh spent account does not halt the fleet while a reserve's last reading is low

- **WHEN** the level is none, `anthropic` is `fresh` at 100 % and `anthropic-account-2` is `stale` at 35 %
- **THEN** the level stays none

#### Scenario: A stale spent account does not hold a rise back

- **WHEN** the level is none, `anthropic-account-2` is `fresh` at 84 % and `anthropic` is `stale` at 100 % on a 7-day window whose reset has not passed
- **THEN** the level rises to 80 %

#### Scenario: An outage keeps the fleet limited

- **WHEN** the level is 80 %, both accounts are `stale`, `anthropic-account-2` at 84 % and `anthropic` at 100 %, and the recorded reset has not passed
- **THEN** the level stays 80 % and usage is detected

### Requirement: Each provider has its own throttle level

The usage throttle SHALL compute one level per discovered provider, applying the existing rules (the least-used readable account, the F/A rule, stale lower bounds, the pooled binding reset, the fail-safe when no account has a reading) to that provider's accounts only. Accounts of different providers SHALL never pool together. The fleet SHALL be halted only when every discovered provider is halted; an undiscovered provider SHALL never count toward that test. The primary provider is always discovered. A listed provider other than the primary SHALL be undiscovered while its effective rotation is empty, and while its effective rotation is its family's base login alone and the accepted usage generation reads that login unavailable; it SHALL be discovered once the accepted generation holds a reading for that login that is not unavailable. With no accepted generation such a provider keeps its previous eligibility. The rule is computed from the resolved rotations and the accepted generation only, identically by the writer and every follower.

#### Scenario: One provider halted keeps the fleet running

- **WHEN** `anthropic` is `fresh` at 97 % and `openai-codex` is `fresh` at 40 %
- **THEN** the anthropic provider is halted, the openai-codex provider is at level none, and the fleet is not halted

#### Scenario: Both providers halted halts the fleet

- **WHEN** both the anthropic and the openai-codex providers are halted
- **THEN** the fleet is halted

#### Scenario: An undiscovered provider does not keep the fleet running

- **WHEN** the anthropic provider is halted and openai-codex is undiscovered
- **THEN** the fleet is halted

#### Scenario: A provider with no login stays undiscovered

- **WHEN** `openai-codex` is listed, its effective rotation is its base login alone and the accepted generation reads that login unavailable
- **THEN** openai-codex is undiscovered: it is never journalled, never named in the polling notice and never holds the fleet

#### Scenario: A provider is discovered once its login reads

- **WHEN** a later accepted generation holds a reading for that base login that is not unavailable
- **THEN** openai-codex is discovered and pools that login

#### Scenario: A single provider behaves as before

- **WHEN** `auth_keys` holds only `anthropic`
- **THEN** every level, reset and halt equals the one a single-provider lotan derives from the same readings

### Requirement: The fleet width is shared by provider weight

The scheduler SHALL split the fleet width (`max_panes`, or the width a rotation throttles) into one share per provider that can take work (discovered and not halted), in proportion to `provider_weights`: each share is the floor of its weighted part, the remainder and every tie go to the provider listed first in `auth_keys`. A halted or undiscovered provider SHALL get share 0 and its share SHALL move to the providers that can take work.

#### Scenario: Two to one at width six

- **WHEN** `max_panes` is 6, the weights are anthropic 2 and openai-codex 1, and both providers are at level none
- **THEN** anthropic's share is 4 and openai-codex's share is 2

#### Scenario: A halted provider's share moves over

- **WHEN** `max_panes` is 6 and openai-codex is halted while anthropic is at level none
- **THEN** anthropic's share is 6 and openai-codex's share is 0

#### Scenario: Remainder goes to the first key

- **WHEN** `max_panes` is 5 and the weights are anthropic 2 and openai-codex 1
- **THEN** anthropic's share is 4 and openai-codex's share is 1

### Requirement: Each provider is capped within its share

Each provider's cap SHALL be the existing cap table applied to its own level and its own share. The committed configuration SHALL weigh `anthropic` 2 and `openai-codex` 1.

#### Scenario: A throttled provider within its share

- **WHEN** the anthropic share is 4 and anthropic is at the 80 % level
- **THEN** anthropic's cap is the cap table's value for 80 % at width 4

### Requirement: Hardening and the forced handoff act per provider
Soft caps, hardening and the 95 % forced handoff SHALL act only on the panes (both Build panes and scheduler-dispatched Research panes) of the provider whose level crossed a threshold, counted against that provider's cap; panes of other providers SHALL be neither counted nor retired by it. A bead handed back by a forced handoff SHALL be eligible to resume on any provider that can take work. A throttle ledger record written before this change SHALL be read as belonging to the first key in `auth_keys`.

#### Scenario: Codex reaching 95 % leaves Claude panes alone
- **WHEN** four anthropic panes and two openai-codex panes are running and openai-codex reaches 95 %
- **THEN** the two openai-codex panes are asked to hand off and no anthropic pane is

#### Scenario: A handed-back bead resumes on the other provider
- **WHEN** a bead handed back by an openai-codex forced handoff is spawned again while openai-codex is halted
- **THEN** its pane starts on the anthropic provider

#### Scenario: Legacy ledger records
- **WHEN** the ledger holds a `throttle.level` record with no `provider`
- **THEN** it is read as the level of the first key in `auth_keys`

#### Scenario: Research pane participates in provider cap and forced handoff
- **WHEN** a provider crosses the 95% forced-handoff threshold while a scheduler-dispatched Research pane is running on that provider
- **THEN** the Research pane is counted in that provider's live panes and is eligible for forced handoff alongside Build panes on that provider

### Requirement: Subscription accounts come from effective stock rotations

Lotan SHALL use the effective ordered stock Claude and Codex rotations, honoring the selected pool, project overrides and allowlists. A family that no enabled pool names after the project override and allowlist SHALL have its base login alone as its effective rotation (anthropic for Claude, openai-codex for Codex), never an empty rotation. Membership and public Pi selectors SHALL be established without credential material, so the resolver SHALL NOT know whether that base login exists: the writer samples it, and a base login with no usable credential SHALL be published as a member whose status is unavailable unless a still-valid prior sample of that member is carried as stale. Unresolved, ambiguous or unsupported membership SHALL NOT count as a successful match, a base-login rotation or permission to enumerate all credentials.

#### Scenario: An override removes a stored account
- **WHEN** a project selects an allowlisted pool and the auth store has another subscription outside that pool
- **THEN** that subscription is neither included nor queried for usage

#### Scenario: Both families are configured
- **WHEN** both effective rotations are independently resolved
- **THEN** the snapshot represents both in stable order and their throttle pools remain separate

#### Scenario: A family without an enabled pool is its base login
- **WHEN** the policy files enable no pool for a family (no pools at all, an empty project pools override, only disabled pools, or an allowlist that removes every member of the family's pool)
- **THEN** the family's effective rotation is exactly its base login, and the writer and every follower resolve the same one-member rotation without reading any credential

#### Scenario: A missing base login reads unavailable
- **WHEN** a family's rotation is its base login alone, the auth store holds no usable credential for it and no valid prior sample of it is carried
- **THEN** the writer sends no usage request for it and publishes it as a member with status unavailable

### Requirement: One designated writer samples subscriptions and publishes usage snapshot v1
In subscription billing mode, only the Lotan conductor holding the user-wide usage-writer lease (`~/.lotan/usage.lock`) SHALL sample and atomically publish the fixed user-wide `~/.lotan/usage.json` (same-user 0600 file, 0700 directory). Lease acquisition, follower failover, diagnostic `~/.lotan/usage-writer` recording, and non-private home handling remain unchanged. Version 1 SHALL support N ordered OAuth-polled rotations while keeping the exact v1 top-level keys (`version`, `publishedAtMs`, `freshForMs`, `rotations`, and optional `antigravity`). The `google-ai-ultra` provider SHALL be throttled from the `antigravity` Gemini quota buckets (`gemini-5h` and `gemini-weekly` from `agy usage --json`) and SHALL NOT be paused or halted merely because `anthropic` is halted.

#### Scenario: One provider rate-limits the writer
- **WHEN** the writer gets a rate-limit response with Retry-After
- **THEN** it respects that provider's delay without blocking the other family, and no failed response becomes a fresh sample
- **AND** request attempts, concurrency, time and backoff are bounded, with provider-specific cooldowns

#### Scenario: Two conductors start on one home
- **WHEN** subscription-mode conductors of two repositories start on one home
- **THEN** exactly one holds the lease, writes its repository key to the usage-writer record and samples
- **AND** the other conducts as a follower that reads the published snapshot, and its run does not end over the lease

#### Scenario: A follower reads during publication
- **WHEN** the writer atomically replaces the snapshot
- **THEN** a follower can see either complete generation, never a partial write
- **AND** while the lease is held it neither polls, publishes nor repairs, including when the snapshot disappears

#### Scenario: A follower takes over
- **WHEN** the writer exits and a follower's next usage poll starts
- **THEN** that follower takes the lease, writes its repository key to the usage-writer record, prints one line that it became the writer and samples in that same poll

#### Scenario: The writer reloads or stops
- **WHEN** an elected writer shuts down or reloads
- **THEN** it cancels and drains polling and publication before releasing ownership; a new process must acquire ownership before sampling, and a reloaded image contends afresh and may come back as a follower
- **AND** no contender runs as a second writer while the lease is held
- **AND** a stop prints one line that it is no longer the writer, while a reload whose exec succeeds prints nothing

#### Scenario: The private home is not usable
- **WHEN** `~/.lotan` is absent or is not a private directory owned by the user
- **THEN** the conductor conducts as a follower, reports that category once naming only the fixed literal `~/.lotan`, never the resolved path, and neither creates the home nor changes its mode

#### Scenario: The record cannot be written
- **WHEN** a new writer cannot write the usage-writer record
- **THEN** it reports that once and keeps sampling and publishing

#### Scenario: Subscription usage is off
- **WHEN** `[usage] mode` is set to `api`
- **THEN** it does not acquire a usage lease, read or write the usage-writer record, look up subscription credentials, send usage requests or read or write the usage snapshot
- **AND** it does not require a stock extension version to run

#### Scenario: Anthropic halt does not pause google-ai-ultra
- **WHEN** `anthropic` enters a halted throttle state while `google-ai-ultra` has fresh Gemini quota below the halt threshold
- **THEN** `google-ai-ultra` remains open and eligible to absorb redistributed fleet share

#### Scenario: Usage snapshot v1 remains wire-compatible with existing extensions
- **WHEN** the designated writer publishes `~/.lotan/usage.json`
- **THEN** the JSON document contains only the v1 top-level keys (`version`, `publishedAtMs`, `freshForMs`, `rotations`, and optional `antigravity`)

### Requirement: An unusable or unmatched snapshot yields no fresh readings

Consumers SHALL validate the snapshot's privacy, supported version, shape, value bounds, identities and age. Missing, corrupt, unsupported, unsafe or mismatched data SHALL give no fresh headroom or guessed match. The throttle SHALL retain a previously accepted reading only as a stale lower bound with its original timestamp and only for independently re-proven identical ordered membership. Consumers SHALL NOT fall back to an extension cache.

#### Scenario: Different effective pools share a home
- **WHEN** the writer's complete ordered membership differs from a follower's independently resolved membership, or the follower cannot resolve its membership
- **THEN** the follower rejects the generation and drops carried readings; it opens no subscription credential or usage connection

#### Scenario: Usable data returns after an outage
- **WHEN** a corrupt, missing or unsafe file follows an accepted reading for an independently re-proven identical rotation
- **THEN** only the earlier stale lower bound can be used until a valid matching generation restores normal observation
- **AND** diagnostics do not expose contents

### Requirement: API billing mode builds no subscription usage machinery
In API billing mode (`[usage] mode = "api"`), Lotan SHALL NOT build subscription usage throttling, account discovery, `<stateDir>/usage/`, usage lease, usage-writer record, usage snapshot, or subscription handoffs, leaving any existing usage ledger untouched. Host-pressure fleet sizing and optional local-only `[usage.api_budget]` spend caps and HTTP 429 backoff (persisted under `<stateDir>/budget/api-backoff.json`) SHALL remain active.

#### Scenario: An API-mode loop builds no usage machinery
- **WHEN** a conductor loop or a registered tick runs with `[usage] mode = "api"`
- **THEN** it creates no usage directory under the state directory, reads no usage snapshot, takes no usage lease, writes no usage-writer record and requests no handoff
- **AND** the host-pressure probe still sizes the fleet

#### Scenario: Recorded usage state survives a mode change
- **WHEN** the usage ledger records a halt, a hardened cap and a pending handoff and a tick runs with `[usage] mode = "api"`
- **THEN** the ledger file is left byte-identical and no pane is closed
- **AND** a subscription-mode loop started afterwards reads that ledger as recorded

#### Scenario: API-mode loop writes no subscription usage directory while honoring spend caps
- **WHEN** a conductor loop runs with `[usage] mode = "api"` and `[usage.api_budget] max_usd_per_day = 20.0`
- **THEN** `<stateDir>/usage/` is not created, no subscription lease or snapshot is touched, and host-pressure sizing plus API spend caps remain enforced

### Requirement: The usage-writer record names the last lease holder

In subscription billing mode, the conductor that holds the user-wide usage-writer lease SHALL record its repository key in `~/.lotan/usage-writer` as exactly 64 lowercase hex characters followed by one LF, in a same-user 0600 regular file, replaced atomically so a reader sees either the previous or the new record and never a partial one. Only the lease holder SHALL write the record, and writing it SHALL NOT create the private Lotan home. A reader SHALL accept the record only from a regular file owned by this user, reached without a symbolic link, with a single link and no group or other permission bits, that holds exactly one such key, the final LF being optional; an absent record or home SHALL read as no record, and anything else SHALL read as an invalid record without exposing a path or the file's contents. Reading the record SHALL NOT open, create or lock the usage lease file. The record is diagnostic only: it names the last lease holder, can be stale after that writer exits, and SHALL NOT decide which conductor samples or publishes.

#### Scenario: A new writer records its repository
- **WHEN** a conductor acquires the usage-writer lease
- **THEN** it atomically replaces `~/.lotan/usage-writer` with its own repository key and a final LF, mode 0600

#### Scenario: A record cannot be trusted
- **WHEN** the record is a symbolic link, a non-regular or hard-linked file, readable or writable by group or others, owned by another user, or holds anything other than one lowercase hex repository key
- **THEN** a reader reports an invalid record without its path or contents, and the record decides no conductor's role

#### Scenario: Reading the record never contends for the lease
- **WHEN** a reader reads the record while the writer holds the usage lease
- **THEN** the read neither opens nor locks `~/.lotan/usage.lock`, so it cannot delay a takeover

### Requirement: Active API spend guardrails and user-overridable pricing
When `[usage] mode = "api"` and any local-only `[usage.api_budget]` cap (`max_usd_per_run`, `max_usd_per_day`, `max_tokens_per_run`, `max_tokens_per_day`) is positive, the scheduler SHALL price usage from embedded `prices.toml` overlaid with `~/.lotan/prices.toml` and `~/.lotan/repos/<key>/prices.toml`. Daily caps SHALL hold spawns, `warn_ratio` SHALL emit `budget.warn`, and breaches SHALL terminate and park runs (`api-budget-exceeded`) with `budget.exceeded`.

#### Scenario: Daily USD cap holds admission and per-run cap parks runaway worker
- **WHEN** `usage.mode = "api"`, `max_usd_per_run = 5.0`, `max_usd_per_day = 20.0`, and an active run's journaled token usage prices to `$5.40`
- **THEN** the scheduler emits `budget.exceeded`, terminates the pane, and parks the run with `needs-human`

#### Scenario: User-overridable pricing table prices enterprise Bedrock/proxy model IDs
- **WHEN** `~/.lotan/prices.toml` defines rates for `provider = "corp-bedrock"` and an enterprise model ID
- **THEN** `pricing.LoadPricesWithOverrides` computes USD cost for that model using the user-supplied rates

### Requirement: HTTP 429 exponential backoff in API billing mode
When a worker in `usage.mode = "api"` exits with a `rate_limited` (HTTP 429) signal, the scheduler SHALL record per-provider exponential backoff in `<stateDir>/budget/api-backoff.json` bounded by `backoff_base_seconds` and `backoff_max_seconds`, holding subsequent spawns and revives on that provider until the window expires and resetting upon clean completion.

#### Scenario: Repeated 429 exits double backoff up to configured ceiling
- **WHEN** a provider records consecutive `rate_limited` exits with `backoff_base_seconds = 30` and `backoff_max_seconds = 120`
- **THEN** the scheduler holds spawns on that provider with exponentially increasing windows capped at `120s` and journals `usage.api_backoff`

### Requirement: User-wide usage, lease, and pricing paths under `~/.lotan/`
User-wide subscription usage files (`usage.json`, `usage.lock`, `usage-writer`) and user/per-repo API pricing overrides (`prices.toml`, `repos/<key>/prices.toml`) SHALL resolve under `~/.lotan/` exclusively, and the usage file environment override SHALL be `LOTAN_USAGE_FILE`.

#### Scenario: Usage lease and snapshot live under `~/.lotan`
- **WHEN** a host runs subscription mode
- **THEN** the conductor takes `flock` on `~/.lotan/usage.lock` and writes `~/.lotan/usage.json` and `~/.lotan/usage-writer` without touching `~/.shachar`

### Requirement: Persisted google-ai-ultra fallback latch with monthly auto-clear
In subscription billing mode when `google-ai-ultra` is listed in `[usage] auth_keys`, `agy` is available on `PATH`, and `[usage] agy_fallback` is not `"off"`, Lotan SHALL maintain a user-wide fallback latch at `~/.lotan/agy-fallback.json` (same-user `0600` regular file inside `0700` `~/.lotan`, atomically replaced). The latch SHALL auto-activate (`source: "auto"`) immediately on a `google-ai-ultra` HTTP 429 matching monthly or quota exhaustion, or after 2 consecutive `google-ai-ultra` HTTP 429 responses within 5 minutes, with `expiresAtMs` set to `00:00:00 UTC` on the 1st of the next calendar month. When `now` reaches or passes `expiresAtMs`, the auto-latch SHALL auto-clear and the conductor SHALL atomically clear the file. A manual latch (`source: "manual"`) SHALL persist across restarts and calendar month boundaries until cleared via `lotan fallback off` or `lotan fallback clear`. When `[usage] agy_fallback` is `"force"` and `agy` is available, fallback SHALL be treated as active regardless of the latch file; when `"off"`, the latch file SHALL be ignored.

#### Scenario: Immediate latch on monthly quota exhaustion 429
- **WHEN** a `google-ai-ultra` request returns HTTP 429 with a monthly or quota exhaustion message on `2026-12-16T15:00:00Z`
- **THEN** `~/.lotan/agy-fallback.json` latches with `active: true`, `source: "auto"`, `reason: "quota-exhausted"`, and `expiresAtMs` equal to `2027-01-01T00:00:00Z`

#### Scenario: Latch after two consecutive 429s within 5 minutes
- **WHEN** `google-ai-ultra` returns two consecutive generic HTTP 429 responses 3 minutes apart with no intervening successful `google-ai-ultra` response
- **THEN** the second 429 latches fallback with `source: "auto"` and `reason: "consecutive-429"`

#### Scenario: Auto-latch clears at 00:00 UTC on the 1st of the next month
- **WHEN** an auto-latch expires at `2027-01-01T00:00:00Z` and the conductor advances at or after `2027-01-01T00:00:00Z`
- **THEN** fallback becomes inactive, `~/.lotan/agy-fallback.json` is cleared, and `usage.agy_fallback_cleared` is journaled on `_scheduler`

#### Scenario: Manual latch survives restart and month boundary
- **WHEN** an operator runs `lotan fallback on` on `2026-12-31T23:59:00Z` and the conductor restarts on `2027-01-01T00:05:00Z`
- **THEN** fallback remains active until the operator runs `lotan fallback off` or `lotan fallback clear`

### Requirement: Anthropic 95% halt pauses google-ai-ultra fallback admission
While `google-ai-ultra` fallback is active, if `anthropic` enters a halted throttle state, the conductor SHALL mark `google-ai-ultra` halted with `Share = 0` and `Cap = 0` in that rotation's `ThrottleOrders` (since fallback panes require a Claude orchestrator), and SHALL recompute fleet `Halted` across all discovered providers so any unaffected third provider (such as `openai-codex`) may continue running.

#### Scenario: Anthropic halt pauses fallback in a two-provider fleet
- **WHEN** `auth_keys = ["anthropic", "google-ai-ultra"]`, fallback is active, and `anthropic` hits 95% halt while `agy` Gemini quota is at 20%
- **THEN** `google-ai-ultra` is marked halted with `Cap = 0` and the fleet halts admission

#### Scenario: Third provider continues when Anthropic halts during fallback
- **WHEN** `auth_keys = ["anthropic", "google-ai-ultra", "openai-codex"]`, fallback is active, `anthropic` hits 95% halt, and `openai-codex` is healthy
- **THEN** `google-ai-ultra` is marked halted with `Cap = 0`, `openai-codex` remains open, and the fleet is not halted

### Requirement: Immediate recycling of running native google-ai-ultra Build panes on latch activation
When `google-ai-ultra` fallback is active, the conductor SHALL request a handoff (`RequestHandoff` with `Reason: "agy-fallback"`) for every owned, non-parked, non-pending Build run currently running natively on `google-ai-ultra` (`EffectiveProvider() == "google-ai-ultra"` and `AgyFallback == false`) so it is recycled onto a Claude orchestrator with `agy` fallback via the existing handoff/revive mechanism. Already-recycled fallback Build panes (`AgyFallback == true`), parked runs, and Research panes SHALL NOT be recycled by this rule.

#### Scenario: Native google-ai-ultra Build pane is recycled on latch activation
- **WHEN** a native `google-ai-ultra` Build pane (`AgyFallback == false`) and a fallback `google-ai-ultra` Build pane (`AgyFallback == true`) are running when fallback activates
- **THEN** the conductor requests a handoff for the native Build pane only and leaves the already-recycled fallback pane running

### Requirement: Two-tier disk space and inode guardrails with hysteresis

When `[disk] enabled` is true, the scheduler loop SHALL run disk hygiene natively via deduplicated `statfs` probes for free bytes and free inodes (`total_inodes == 0` unmeasurable). Soft pressure SHALL trigger immediate reclaim; hard pressure SHALL run emergency reclaim before engaging `pressureHold` (blocking new spawns and hub leases, persisting `<stateDir>/disk-state.json`, journaling `disk.hold_entered`, alerting supervisor) while never killing running workers, clearing only past hysteresis.

#### Scenario: Soft pressure triggers immediate local reclaim without holding spawns

- **WHEN** a monitored mount's free bytes fall below `min(soft_min_free_gib, soft_min_free_percent)` or free inodes fall below `soft_min_free_inode_percent` while staying above the hard floor
- **THEN** the scheduler executes a local reclaim pass and continues admitting new spawns

#### Scenario: Hard pressure reclaims first, holds spawns if still low, and preserves running workers

- **WHEN** a monitored mount falls below `min(hard_min_free_gib, hard_min_free_percent)` or `hard_min_free_inode_percent` and remains below the hard floor after emergency reclaim
- **THEN** the scheduler engages `pressureHold` (blocking new spawns and hub-worker leases), persists `hold_active: true` to `<stateDir>/disk-state.json`, journals `disk.hold_entered`, alerts the supervisor, and leaves all in-flight workers running

#### Scenario: Hard hold clears only after recovery past hysteresis

- **WHEN** a disk hold is active at a `15 GiB` hard floor with `2 GiB` recovery hysteresis and free space rises to `16 GiB`, then later rises to `17.5 GiB`
- **THEN** the hold remains active at `16 GiB` and clears with `disk.hold_cleared` at `17.5 GiB`

#### Scenario: Zero-inode filesystems do not falsely trigger inode holds

- **WHEN** a monitored filesystem reports `total_inodes == 0`
- **THEN** inode threshold evaluation is skipped for that mount and does not trigger a soft reclaim or hard hold

### Requirement: Proactive ambient toolchain cache bounding and emergency escalation

Lotan SHALL keep ambient toolchain caches shared under the user's cache locations and serialize trimming host-wide via flock at `~/.lotan/disk-gc.lock`. Scheduled and soft passes SHALL trim over-cap or over-age caches (`GOCACHE`, `golangci-lint`, `uv`, `npm`) to a `75%` low watermark while leaving `~/.cargo` to Cargo RFC 3452 GC. Hard-floor emergency passes SHALL escalate to full cache cleans and aged `~/.cargo/registry/{cache,src}` trimming without touching credentials, config, or binaries.

#### Scenario: Over-cap `GOCACHE` trims to 75% low watermark preserving Go bookkeeping files

- **WHEN** `GOCACHE` exceeds `gocache_max_gib` with shard files under `00/`–`ff/` and bookkeeping files `trim.txt` and `testexpire.txt`
- **THEN** a scheduled reclaim evicts oldest-`mtime` regular files strictly inside `00/`–`ff/` until total size is at or below `75%` of `gocache_max_gib` while leaving `trim.txt`, `testexpire.txt`, and lock files intact

#### Scenario: Hard-floor emergency reclaim cleans caches without touching Cargo credentials

- **WHEN** emergency reclaim executes at the hard disk floor
- **THEN** `go clean -cache` (and `uv`/`npm` cache cleans when installed) runs and aged `>1h` entries under `~/.cargo/registry/{cache,src}` are trimmed while `~/.cargo/credentials*`, `~/.cargo/config.toml`, and `~/.cargo/bin/` remain untouched

### Requirement: Secondary state hygiene for Git maintenance, archives, benchmark DB, temp dirs, and hub mirrors

Lotan SHALL bound secondary state safely across active multi-worktree hosts via serialized `git maintenance run --auto` (fallback `git gc --auto --cruft`, never `--prune=now`), worktree-safe archive pruning, active-run-safe `bench.sqlite` pruning with free-space-guarded `VACUUM`, unified `/tmp` dead-tree cleanup shared with `[supervisor.host_hygiene]`, and hourly `lotan-server` bare mirror GC and orphan eviction.

#### Scenario: Safe multi-worktree Git maintenance never prunes live objects

- **WHEN** the Git maintenance interval elapses on a repository with active linked worktrees
- **THEN** Lotan acquires the git common-dir lock and runs `git maintenance run --auto` (or `git gc --auto --cruft`), never `git gc --prune=now`

#### Scenario: Archive pruning preserves metadata for a worktree still on disk

- **WHEN** an archive directory under `~/.lotan/repos/<key>/archive/` is older than `archive_max_days` but its `summary.json` references a worktree path that still exists on disk
- **THEN** archive pruning skips that entry until the worktree is removed

#### Scenario: Benchmark DB pruning protects active runs and skips VACUUM under tight disk

- **WHEN** `bench.Store.Prune` runs with one `running` benchmark and completed runs exceeding `bench_max_runs`, while free disk is below `2*db_size + hard_floor`
- **THEN** the `running` benchmark is untouched, oldest completed runs are deleted and WAL-truncated, `SQLITE_BUSY` skips cleanly, and `VACUUM` is skipped

#### Scenario: `lotan-server` mirror GC preserves in-flight closeout worktrees

- **WHEN** `Mirrors.Maintain` runs while a closeout worker holds an active ephemeral `worktree-*` directory and an unrelated orphan `worktree-*` older than 1 hour exists
- **THEN** the active worktree is preserved, the aged orphan worktree is removed, and active bare mirrors run mutex-serialized `git worktree prune` and `git gc --auto --cruft`

### Requirement: Automatic TTL pruning of archived session handoffs

`internal/disk` SHALL wire `CategoryHandoffArchive` (`"handoff_archive"`) into `Inspect`, `GC`, and `CheckAndReclaim`. When `handoff_archive_max_days > 0`, `PruneHandoffArchive` SHALL delete only regular `.md` files inside `~/.lotan/handoffs/<project>/archive/` older than the TTL, never touching active unarchived handoffs, non-`.md` files, or symlinks. When `0`, it SHALL report bytes and delete nothing.

#### Scenario: Aged archived handoff is pruned while active handoffs and symlinks remain untouched

- **WHEN** `~/.lotan/handoffs/proj/archive/old.md` (45 days old), `~/.lotan/handoffs/proj/archive/fresh.md` (5 days old), `~/.lotan/handoffs/proj/active-old.md` (60 days old), and a symlink `~/.lotan/handoffs/proj/archive/link.md` exist and `PruneHandoffArchive` runs with `MaxDays = 30` and `DryRun = false`
- **THEN** only `archive/old.md` is removed, `ItemsRemoved == 1`, and `archive/fresh.md`, `active-old.md`, and the symlink target remain untouched

#### Scenario: Dry-run and `MaxDays = 0` leave archived handoffs untouched

- **WHEN** `PruneHandoffArchive` runs with `DryRun = true` (with `MaxDays = 30`), or with `DryRun = false` and `MaxDays = 0`
- **THEN** no files are deleted on disk, dry-run reports the reclaimable count and bytes, and `MaxDays = 0` reports `ItemsRemoved == 0` and `ReclaimedBytes == 0`

### Requirement: Dual-family Agy subscription quota throttling and forced handoff
In subscription mode, `conductor.AgyUsage` SHALL observe `gemini` (`gemini-5h`/`gemini-weekly`) and `claude` (`3p-5h`/`3p-weekly`) independently via `ObservedFamily`/`ObservationForFamily`, probing automatically when `"agy"` is in `[worker] harnesses` or `publish_mixed_cache = true`, and publishing both to `~/.lotan/usage.json`. `throttle.FleetController` SHALL apply independent shares, soft caps, halts, and 95% forced handoffs per `agy-gemini` and `agy-claude` provider.

#### Scenario: `3p-5h` hitting 95% halts and hands off `agy-claude` panes while `agy-gemini` continues running
- **WHEN** `auth_keys = ["agy-gemini", "agy-claude"]`, `gemini-5h`/`gemini-weekly` are at 30% used, and `3p-5h` reaches 96% used while panes run on both providers
- **THEN** `agy-claude` enters halt and requests forced handoffs only for `agy-claude` panes (delivered over `steer-*.json` for ACP panes), while `agy-gemini` absorbs the redistributed fleet share and continues admitting work

#### Scenario: Both Agy quota families halted halts the fleet
- **WHEN** `auth_keys = ["agy-gemini", "agy-claude"]` and both `gemini-5h` and `3p-5h` reach 96% used
- **THEN** both providers enter halt and the fleet halts new admission until the earliest binding reset
