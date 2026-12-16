# shachar/throttling Specification Delta

## MODIFIED Requirements

### Requirement: One designated writer samples subscriptions and publishes usage snapshot v1
In subscription billing mode, only the Shachar conductor holding the user-wide usage-writer lease (`~/.shachar/usage.lock`) SHALL sample and atomically publish the fixed user-wide `~/.shachar/usage.json` (same-user 0600 file, 0700 directory). Lease acquisition, follower failover, diagnostic `~/.shachar/usage-writer` recording, and non-private home handling remain unchanged. Version 1 SHALL support N ordered OAuth-polled rotations while keeping the exact v1 top-level keys (`version`, `publishedAtMs`, `freshForMs`, `rotations`, and optional `antigravity`). The `google-ai-ultra` provider SHALL be throttled from the `antigravity` Gemini quota buckets (`gemini-5h` and `gemini-weekly` from `agy usage --json`) and SHALL NOT be paused or halted merely because `anthropic` is halted.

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

#### Scenario: Anthropic halt does not pause google-ai-ultra
- **WHEN** `anthropic` enters a halted throttle state while `google-ai-ultra` has fresh Gemini quota below the halt threshold
- **THEN** `google-ai-ultra` remains open and eligible to absorb redistributed fleet share

#### Scenario: Usage snapshot v1 remains wire-compatible with existing extensions
- **WHEN** the designated writer publishes `~/.shachar/usage.json`
- **THEN** the JSON document contains only the v1 top-level keys (`version`, `publishedAtMs`, `freshForMs`, `rotations`, and optional `antigravity`)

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
