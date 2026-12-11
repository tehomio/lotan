# shachar/throttling Specification

## Purpose
How shachar sizes the fleet under subscription usage and host pressure: discovering and polling every subscription account the agent harness fails over between, pooling their samples into one throttle observation, and the throttle and limit configuration and state operators read.

## Requirements

### Requirement: Account discovery follows login and logout

On each usage pass Shachar SHALL resolve effective stock membership without a restart and use only verified members. New verified members become eligible, removed members cease to count, and an unreadable credential is not itself a membership removal. With `usage.discover_accounts = false`, only the configured base scope of verified membership SHALL count toward throttling.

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
- **THEN** Shachar ignores it, without reading credentials from it or logging its contents

#### Scenario: An exposed state file is warned without its contents
- **WHEN** the shared usage snapshot is group- or other-readable or belongs to another user
- **THEN** Shachar does not accept observations from it and diagnoses only the unsafe-file category, without exposing contents

#### Scenario: Unusable access material
- **WHEN** selected OAuth material is missing, expired, ambiguous or supplied by an unsafe credential source
- **THEN** Shachar does not refresh or send a request for that member, nor fabricate a fresh sample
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

Usage SHALL be undetected only when no account has a usable fresh or stale reading. Before the first snapshot read attempt, persisted throttle state SHALL be kept. While undetected, a halt holds until its recorded reset, a throttled level holds until a reading or its recorded reset, and level none runs at full width. Shachar SHALL journal `usage.undetected` once per episode.

#### Scenario: Every account fails
- **WHEN** the level is 80% and a snapshot pass yields no usable fresh or retained matching stale observation
- **THEN** `usage.undetected` is journaled once and the 80% level holds until a reading or the recorded reset

#### Scenario: A carried account keeps usage detected
- **WHEN** every usable observation is stale
- **THEN** usage stays detected and no `usage.undetected` is journaled

### Requirement: A single account behaves as before

With only one effective account a provider's level and reset SHALL be those derived by the F/A rule from that account's reading. A fresh reading sets the level as in single-account Shachar and a stale reading is a lower bound.

#### Scenario: Only the base account exists
- **WHEN** the effective rotation contains only the base account and its reading is fresh
- **THEN** the observation equals the one single-account Shachar derives from the same sample

### Requirement: Account discovery configuration

`[usage] discover_accounts` (boolean, default `true`) SHALL be accepted in any layer and printed by `shachar config` in `usage` directly after `auth_key`. `usage.auth_keys` (ordered throttle provider keys) and `usage.provider_weights` (positive integer weights by key) SHALL likewise be accepted in any layer and printed. An unlisted key's weight SHALL be ignored and a listed key without a weight SHALL weigh 1. `usage.auth_file` and legacy `usage.auth_key` SHALL remain local-only. These keys SHALL NOT move the home snapshot or replace verified stock membership with auth-key enumeration.

#### Scenario: Reserved key refused
- **WHEN** `usage.auth_key` or an entry in `usage.auth_keys` is `pool`, `auth_keys` is empty or has duplicates, or a weight is not a positive integer
- **THEN** loading fails naming the offending key

#### Scenario: Committed layer may turn discovery off
- **WHEN** the committed layer sets `usage.discover_accounts = false`
- **THEN** loading succeeds and `shachar config` prints `"discover_accounts": false`

#### Scenario: Committed layer may name the providers and weights
- **WHEN** the committed layer sets `auth_keys = ["anthropic", "openai-codex"]` and `provider_weights = { anthropic = 2, "openai-codex" = 1 }`
- **THEN** loading succeeds and `shachar config` prints both keys

#### Scenario: Legacy and list keys together are refused
- **WHEN** a local layer sets the legacy `auth_key` and any layer sets `auth_keys`
- **THEN** loading fails with a message naming both keys

#### Scenario: Runtime and credentials use a different local path
- **WHEN** an enabled loop uses a `state_dir` override or a supported local auth path
- **THEN** the snapshot stays at `~/.shachar/usage.json`

### Requirement: Account readability episodes are journaled to the usage ledger

An account's unreadable episode SHALL open on the first read at which the account is no longer `fresh`, and SHALL close on the next read at which it is `fresh` again. When it opens, shachar SHALL journal `usage.account_unreadable` with data `{account, kind, since}` once and print one stderr notice; when it closes, shachar SHALL journal `usage.account_readable` with data `{account}` once. A repeated read within an open episode SHALL write nothing.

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

Shachar SHALL positively identify five-hour and seven-day windows by verified provider semantics, never by assuming slot order. Only present windows carry bounded utilization and reset data, with the nominal-reset distinction preserved. At least one usable window is required. A missing window is not zero.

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
- **THEN** every level, reset and halt equals the one a single-provider shachar derives from the same readings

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

Soft caps, hardening and the 95 % forced handoff SHALL act only on the panes of the provider whose level crossed a threshold, counted against that provider's cap; panes of the other provider SHALL be neither counted nor retired by it. A bead handed back by a forced handoff SHALL be eligible to resume on any provider that can take work. A throttle ledger record written before this change SHALL be read as belonging to the first key in `auth_keys`.

#### Scenario: Codex reaching 95 % leaves Claude panes alone

- **WHEN** four anthropic panes and two openai-codex panes are running and openai-codex reaches 95 %
- **THEN** the two openai-codex panes are asked to hand off and no anthropic pane is

#### Scenario: A handed-back bead resumes on the other provider

- **WHEN** a bead handed back by an openai-codex forced handoff is spawned again while openai-codex is halted
- **THEN** its pane starts on the anthropic provider

#### Scenario: Legacy ledger records

- **WHEN** the ledger holds a `throttle.level` record with no `provider`
- **THEN** it is read as the level of the first key in `auth_keys`

### Requirement: Subscription accounts come from effective stock rotations

Shachar SHALL use the effective ordered stock Claude and Codex rotations, honoring the selected pool, project overrides and allowlists. A family that no enabled pool names after the project override and allowlist SHALL have its base login alone as its effective rotation (anthropic for Claude, openai-codex for Codex), never an empty rotation. Membership and public Pi selectors SHALL be established without credential material, so the resolver SHALL NOT know whether that base login exists: the writer samples it, and a base login with no usable credential SHALL be published as a member whose status is unavailable unless a still-valid prior sample of that member is carried as stale. Unresolved, ambiguous or unsupported membership SHALL NOT count as a successful match, a base-login rotation or permission to enumerate all credentials.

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

In subscription billing mode, only the Shachar conductor holding the user-wide usage-writer lease (`~/.shachar/usage.lock`) SHALL sample and atomically publish the fixed user-wide `~/.shachar/usage.json` (same-user 0600 file, 0700 directory). Every subscription-mode conductor of a Git repository that wins its local election SHALL try the lease once, without blocking, before it starts conducting: the holder is the writer and every other conductor is a follower. A held or failed lease SHALL NOT stop a conductor from conducting; a failure other than contention SHALL be reported once by category (a missing or non-private `~/.shachar`, or unavailable), and the conductor SHALL NOT create the home or change its mode. A follower SHALL retry the lease once at the start of every usage poll and, when it gets it, SHALL become the writer and sample in that same poll. At the moment it acquires the lease, before its first sample, a conductor SHALL atomically write its repository key to `~/.shachar/usage-writer`; that record is diagnostic only, is never used to choose a role and is never removed, so after the writer exits it names the last lease holder. The conductor SHALL print one line when it becomes the writer and one when it stops being the writer. Version 1 SHALL contain both ordered rotations, non-secret member IDs, publication time, freshness bound and each member's sample time, status and present windows. It SHALL NOT contain credentials or a global active account.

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
- **WHEN** `~/.shachar` is absent or is not a private directory owned by the user
- **THEN** the conductor conducts as a follower, reports that category once naming only the fixed literal `~/.shachar`, never the resolved path, and neither creates the home nor changes its mode

#### Scenario: The record cannot be written
- **WHEN** a new writer cannot write the usage-writer record
- **THEN** it reports that once and keeps sampling and publishing

#### Scenario: Subscription usage is off
- **WHEN** `[usage] mode` is set to `api`
- **THEN** it does not acquire a usage lease, read or write the usage-writer record, look up subscription credentials, send usage requests or read or write the usage snapshot
- **AND** it does not require a stock extension version to run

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
In API billing mode (`[usage] mode = "api"`), Shachar SHALL NOT build subscription usage throttling, account discovery, `<stateDir>/usage/`, usage lease, usage-writer record, usage snapshot, or subscription handoffs, leaving any existing usage ledger untouched. Host-pressure fleet sizing and optional local-only `[usage.api_budget]` spend caps and HTTP 429 backoff (persisted under `<stateDir>/budget/api-backoff.json`) SHALL remain active.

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

In subscription billing mode, the conductor that holds the user-wide usage-writer lease SHALL record its repository key in `~/.shachar/usage-writer` as exactly 64 lowercase hex characters followed by one LF, in a same-user 0600 regular file, replaced atomically so a reader sees either the previous or the new record and never a partial one. Only the lease holder SHALL write the record, and writing it SHALL NOT create the private Shachar home. A reader SHALL accept the record only from a regular file owned by this user, reached without a symbolic link, with a single link and no group or other permission bits, that holds exactly one such key, the final LF being optional; an absent record or home SHALL read as no record, and anything else SHALL read as an invalid record without exposing a path or the file's contents. Reading the record SHALL NOT open, create or lock the usage lease file. The record is diagnostic only: it names the last lease holder, can be stale after that writer exits, and SHALL NOT decide which conductor samples or publishes.

#### Scenario: A new writer records its repository
- **WHEN** a conductor acquires the usage-writer lease
- **THEN** it atomically replaces `~/.shachar/usage-writer` with its own repository key and a final LF, mode 0600

#### Scenario: A record cannot be trusted
- **WHEN** the record is a symbolic link, a non-regular or hard-linked file, readable or writable by group or others, owned by another user, or holds anything other than one lowercase hex repository key
- **THEN** a reader reports an invalid record without its path or contents, and the record decides no conductor's role

#### Scenario: Reading the record never contends for the lease
- **WHEN** a reader reads the record while the writer holds the usage lease
- **THEN** the read neither opens nor locks `~/.shachar/usage.lock`, so it cannot delay a takeover

### Requirement: Active API spend guardrails and user-overridable pricing
When `[usage] mode = "api"` and any local-only `[usage.api_budget]` cap (`max_usd_per_run`, `max_usd_per_day`, `max_tokens_per_run`, `max_tokens_per_day`) is positive, the scheduler SHALL price usage from embedded `prices.toml` overlaid with `~/.shachar/prices.toml` and `~/.shachar/repos/<key>/prices.toml`. Daily caps SHALL hold spawns, `warn_ratio` SHALL emit `budget.warn`, and breaches SHALL terminate and park runs (`api-budget-exceeded`) with `budget.exceeded`.

#### Scenario: Daily USD cap holds admission and per-run cap parks runaway worker
- **WHEN** `usage.mode = "api"`, `max_usd_per_run = 5.0`, `max_usd_per_day = 20.0`, and an active run's journaled token usage prices to `$5.40`
- **THEN** the scheduler emits `budget.exceeded`, terminates the pane, and parks the run with `needs-human`

#### Scenario: User-overridable pricing table prices enterprise Bedrock/proxy model IDs
- **WHEN** `~/.shachar/prices.toml` defines rates for `provider = "corp-bedrock"` and an enterprise model ID
- **THEN** `pricing.LoadPricesWithOverrides` computes USD cost for that model using the user-supplied rates

### Requirement: HTTP 429 exponential backoff in API billing mode
When a worker in `usage.mode = "api"` exits with a `rate_limited` (HTTP 429) signal, the scheduler SHALL record per-provider exponential backoff in `<stateDir>/budget/api-backoff.json` bounded by `backoff_base_seconds` and `backoff_max_seconds`, holding subsequent spawns and revives on that provider until the window expires and resetting upon clean completion.

#### Scenario: Repeated 429 exits double backoff up to configured ceiling
- **WHEN** a provider records consecutive `rate_limited` exits with `backoff_base_seconds = 30` and `backoff_max_seconds = 120`
- **THEN** the scheduler holds spawns on that provider with exponentially increasing windows capped at `120s` and journals `usage.api_backoff`
