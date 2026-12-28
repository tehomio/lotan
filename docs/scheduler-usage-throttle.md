# Scheduler: Usage Throttle

> Detailed reference split from [`scheduler.md`](./scheduler.md), the canonical overview.

[← Previous](./scheduler-input-failures-3.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)

## Usage throttle

`lotan` (the Go scheduler) sizes the pane fleet against the **subscription
usage rate** of the agent harness. As the rate climbs it lowers the number of
panes the fleet may run; at 95% it asks every worker to write a handoff, closes
the panes and stops admitting work until the usage window resets. Then it
resumes the handed-off beads first, at the level determined by the usage windows
(full width when both windows are low, a lower level if the binding window is
still high).

lotan takes usage **only** from the user-wide usage snapshot,
`~/.lotan/usage.json`. One conductor, the holder of the user-wide lease
`~/.lotan/usage.lock`, is the usage writer: it samples both fixed Pi
subscription rotation slots in the v1 wire format (`anthropic`, then
`openai-codex`, retained for wire compatibility even though Tevel's active
fleet config sets `[usage] auth_keys = ["anthropic", "google-ai-ultra"]` and
has retired `openai-codex` from the fleet and tier ladder) and replaces the snapshot
atomically; every other conductor is a **follower** that only reads it. Both
roles throttle from the same validated file, matched against the rotations they
resolve themselves from the stock policy (see
[Reading the usage snapshot](#reading-the-usage-snapshot)). In subscription
mode with `[antigravity] publish_mixed_cache = true` (the default; local opt-out
`false`) or `"agy"` in `[worker] harnesses` (unpolled in API mode), the elected
conductor also polls Antigravity quota (publishing it into the optional
`antigravity` section of `~/.lotan/usage.json` when `publish_mixed_cache` is
true or `"agy"` is in `[worker] harnesses`) and feeds the Gemini windows (both `gemini-5h` and `gemini-weekly` present, fresh,
and `> 5%` remaining, `Allowance("gemini", 1, 0) > 0`) to the `google-ai-ultra`
throttle provider, which is the way Antigravity quota gates Pi pane admission
(see [The google-ai-ultra provider](#the-google-ai-ultra-provider)). Native
quota observation is not documented on a separate page; the Claude (`3p-*`)
windows feed the `agy-claude` provider (see
[The agy-gemini and agy-claude providers](#the-agy-gemini-and-agy-claude-providers)).
When a rotation holds several subscription accounts, lotan reads every one of
them and sizes the fleet from the **fresh** readings, with the last reading of
an older account as a lower bound (see
[Several subscription accounts](#several-subscription-accounts)).

The usage throttle runs only in **subscription** billing mode, the default
(`[usage] mode` omitted, or `mode = "subscription"`). With `[usage] mode = "api"`
lotan builds none of the usage throttle or `FleetController`: no usage-ledger
reads or writes, no account discovery, no usage-writer lease, no sampler
or `~/.lotan/usage.json` I/O, no subscription gauges or readability episodes,
and no headroom-based pane routing or handoff-on-usage. Host-pressure fleet
sizing (CPU and memory limits) stays active. The `[usage]` table is still
VALIDATED in full at load, and `lotan config` still prints it, `mode` included.
See also
[Package behaviour notes](./scheduler-package-notes.md#internalusage-and-internalthrottle).
In subscription mode, when no rate has ever been detected (no account has a reading yet and
nothing recorded, or the recorded level is none), the fleet runs unthrottled at
full width. Once a level has been reached, a snapshot that stops yielding
readings (missing, unparsable, mismatched or otherwise unusable) does
**not** widen the fleet at once: the last detected level and its cap hold until
a reading arrives that the level rule lets replace it, or until the reset recorded with the level passes (see
[When no rate is detected](#when-no-rate-is-detected)). A recorded halt still holds until a fresh account reads below 95%, or, with no fresh account, its recorded reset passes and every reading is below 95%; a stale lower reading with an unpassed reset does not end it. Pending
handoffs and resume-first still apply, with orders still sent and the ledger
file still written.

### What it throttles on

The harness records, per subscription account, a **5-hour** window and a
**7-day** window, each as a utilization percentage with a reset time. An
account's effective rate is the **MAX** of the two (a window the file omits
does not count; a 7-day-only account is a complete reading). The fleet's level is
set from the accounts' readings by the level rule under
[Several subscription accounts](#several-subscription-accounts), and with one
account it follows that account's reading. The fleet's reset time is the *binding* reset (of
the one account; with several, see the pooled binding reset under
[Several subscription accounts](#several-subscription-accounts)): when one or both windows
are at or above 95%, the **latest** reset among those windows (5-hour at 97%
resetting first and 7-day at 95% resetting later bind until the 7-day reset,
so a halt is not lifted early by a detection lapse or a restart); below 95%,
the **latest** reset among the windows at or above 75% (at a throttled level at
least one is). It bounds a held level while usage is undetected, so the hold
does not end at one window's reset while another window still binds the level.
An unparsable reset time is
read as the observation time plus its nominal length (5 hours / 7 days).

The thresholds (75 / 80 / 90 / 95) and the curve below are **normative and not
configurable**: a knob would invite a config that contradicts the tables. Only
the read interval, staleness, grace, the auth store and the billing mode
are configurable ([`[usage]` keys](./scheduler-configuration-zellij-1.md#usage)).

#### Several subscription accounts

**Membership.** A provider's subscription accounts are the members of its
effective stock rotation, in stock order, at most 16: `anthropic` pools the
Claude rotation (the `auth_keys` entry names the family; Tevel's active fleet
commits `auth_keys = ["anthropic", "google-ai-ultra"]`, while the v1
snapshot wire format keeps both fixed rotation slots `anthropic` and
`openai-codex` for compatibility). `google-ai-ultra` pools no rotation
member: its quota is Antigravity's (see
[The google-ai-ultra provider](#the-google-ai-ultra-provider)).
Every pass resolves both wire-format rotations again from the
stock policy files alone — `multi-pass.json` in the directory of
`usage.auth_file`, overridden by the repository's `.pi/multi-pass.json` — and
never from the auth store, so a member that logs in joins on the next pass and
one that logs out stops counting and its usage series end, without a restart. A family that no enabled pool names has its base login as its only member (see [Reading the usage snapshot](#reading-the-usage-snapshot)), and whether a later listed provider is discovered is stated under [Several providers](#several-providers).
A policy that cannot be read, is ambiguous or names an unproved member leaves
the membership **unknown**: nothing is pooled for that pass and no provider is
discovered. `[usage] discover_accounts = false` pools only the member whose
label is the provider key itself (`anthropic`); the writer
still samples and publishes the full rotations
([`[usage]` keys](./scheduler-configuration-zellij-1.md#usage)). Each member's
reading is its row in the snapshot; see
[Reading the usage snapshot](#reading-the-usage-snapshot).

**The three states.** Each account is classified on every read:

- **fresh**: a row published `fresh` whose sample is no older than the smaller
  of the snapshot's own bound and `stale_after_seconds`, counted from the time
  the writer sampled it.
- **stale**: a row published `stale`, an older fresh row, or any row carried
  after a failed read. It is counted as a **lower bound**, with no age limit:
  the account may have used more since, never less, except that any window
  whose reset has passed reads 0%.
- **absent**: no usable reading (the row is `unavailable`, or there is no
  accepted row). It does not count.

**The level rule.** Let **F** be the level of the **fresh** minimum (the least
effective usage over the fresh accounts) and **A** the level of the minimum over
**every** reading, fresh or stale. The level the throttle takes is:

- with a fresh account: F if F is at or below the current level, otherwise
  max(current, A);
- with no fresh account: max(current, A).

Whenever the result is max(current, A), a current level whose recorded reset has
passed counts as none. So fresh readings can lower the level, but a rise needs
every reading to agree: a stale reading that could be the account the harness
fails over to caps a rise. The thresholds and the cap curve are unchanged. For
example:

- `anthropic` at 96% and `anthropic-2` at 40%, both fresh: F is none,
  so the level stays none and the cap is the configured width.
- `anthropic` at 96% and `anthropic-2` at 97%, both fresh: halted. A
  provider halts only when every fresh account it pools is at the halt, and the
  fleet halts only when every discovered provider is halted (see [Several
  providers](#several-providers)).
- Level none, `anthropic` fresh at 100% and `anthropic-2` stale at 35%:
  F is halted, A is none, so the level stays none (the reserve's last reading
  is low and it may be the failover target).
- Level 80% with a recorded reset that has passed, `anthropic` fresh at 90% and
  `anthropic-2` stale at 30%: the result is max(current, A), the passed
  reset makes the current level none, and the level drops to none.

**The 2026-11-05 incident.** The base account `anthropic` was spent on its 7-day
window (100%, reset 2026-11-09) and `anthropic-2` was the account in
use, but the old throttle discarded the reading of any account it could not
poll itself, so it ignored the real readings and ran at full width. At 18:53
`anthropic-2` read 84% (fresh) while `anthropic` was stale at 100%, on a
7-day window whose reset had not passed: F is the 80% level, the current level
is none, so the level is max(none, A), and A is the level of the lowest reading,
84%, so the level **rises to 80%**. At 11:53 `anthropic` was fresh at 100% with
`anthropic-2` stale at 35%: F is halted but A is none, so the level
**stays none**. An outage that leaves both accounts stale at 84% and 100% keeps
level 80% (and usage detected) until its recorded reset passes.

**The pooled binding reset.** The pooled observation's binding reset is the
**earliest**, over the accounts whose readings set the level (a stale account's
windows read after the reset rule above), of each account's binding reset at the
level's threshold (95% when the level is halted, otherwise 75%), where an
account's binding reset is the latest reset among its present windows at or
above that threshold: the pool falls below the threshold as soon as any one
account does. A 7-day-only account's binding reset is its 7-day reset. Between
equal instants a provider reset is preferred over a nominal one. Two worked
examples:

- Both accounts are at or above 95%; `anthropic` releases at T1 and
  `anthropic-2` at T2, earlier than T1. The halt is recorded until T2.
- `anthropic` has five_hour 97% resetting at T1 and seven_day 80% resetting at
  T2, later than T1; `anthropic-2` is at 82% resetting at T3. The level
  is 80% (the minimum of 97% and 82%), and its reset is the earlier of T2 and
  T3, never T1: at the 75% threshold `anthropic` binds until its later window
  at or above 75% resets.

On the `shachar-fleet` dashboard, the "Tokens & cache" row's "Subscription
account state" panel plots each account's state (`fresh`, `stale` or `absent`)
over time, and its "Subscription usage by account" panel labels a stale
account's series "(stale)". Its "Subscription usage by provider" panel plots
each provider's pooled windows, and the per-account series carry the
`tevel_usage_provider` label, so an account's provider is read from the series
rather than from its key.

**Metric labels.** The `account` label (attribute `lotan.usage.account`) is the
verified member label of the stock rotation (`anthropic`, `anthropic-2`, or
`openai-codex-2` if a repository enables the second wire slot, ...), never an e-mail, a token or a name derived from the
auth store; members and series are keyed by provider plus label, so an equal
label in the two families is two series told apart by `tevel_usage_provider`.
The metric names, units, windows and the dashboard queries are unchanged, and
nothing is backfilled. A series that earlier releases labelled with another
account name (for example an `-account-N` spelling) ends and a new one starts
under the verified label the first time the writer publishes it, so a panel
that groups by account can show one account under two labels across that
change; the pooled `pool` series continues unbroken.

With only the base account, every level and reset is the one the level rule
derives from that account's reading: a fresh reading sets the level as a
single-account lotan did, and a stale reading is a lower bound. The
`usage.account_unreadable` and `usage.account_readable` episodes and their
stderr notice are recorded for a lone account too.

### Several providers

Headroom routing across the `auth_keys` entries is subscription-mode behaviour;
it is not built in API mode (see [API billing mode](#api-billing-mode)).

`[usage] auth_keys` lists the providers the fleet may run on, in order
(Tevel commits `["anthropic", "google-ai-ultra"]` weighted 1:1, with
`openai-codex` retired from the fleet and ladder. Any number of keys is
allowed; see
[`[usage]` keys](./scheduler-configuration-zellij-1.md#usage)). Everything under
[Several subscription accounts](#several-subscription-accounts) applies to each
listed key on its own:

- **Each key is levelled on its own.** A provider's rotation members pool
  under that key by the F/A rule above, and its level, halt and reset follow
  only its own members. Members are identified by provider and label together,
  so the same label in the Claude and the Codex rotation is two accounts with
  separate readings, series and episodes.
- **The first key is the base provider and is always discovered.** The
  base-account rule and today's fail-safe when its usage cannot be read (see
  [When no rate is detected](#when-no-rate-is-detected)) are unchanged. A later
  listed key is **undiscovered** in two cases: while its effective rotation is
  empty, and while that rotation is its family's
  [base login alone](#reading-the-usage-snapshot) and the accepted usage
  generation reads that login `unavailable`. It is discovered once the accepted
  generation holds a reading for that login that is not `unavailable`. That is
  benign: it is never journalled, its share moves to the other providers, it
  never counts toward "every provider halted" and it never causes a fail-safe
  hold. With no accepted generation such a provider keeps its previous
  eligibility. A provider keeps its last proven eligibility while the membership
  is unknown. The rule reads only the resolved rotations and the accepted
  generation, so the writer and every follower apply it identically.
- **The width is split by weight.** The width is
  W = min(ceiling, `max_panes`). With weights w_i from
  `provider_weights` (a listed key without one weighs 1), each eligible
  provider's share is Share_i = floor(W × w_i / sum of eligible weights); the
  remainder, and any tie, goes to the earliest key in `auth_keys`. An
  **ineligible** provider (halted or undiscovered) has share 0 and its weight
  drops out of the sum, so its share moves over to the others. At W = 6 and
  weights 2:1 the shares are 4 and 2; at W = 5 they are 4 and 1 (floors 3 and 1,
  the remainder of 1 to the earlier key).
- **Each provider's cap is the cap table on its share.** Cap_i is
  [the cap table](#the-cap-table) applied to Share_i at provider i's level, 0
  when it is halted. The cap the throttle hands the conductor is the sum of the
  Cap_i (see the derived ceiling in
  [the conductor](./scheduler-conductor.md)).
- **Handoffs are per provider.** The force cap, hardening and the 95% forced
  handoff (see [Soft caps and hardening](#soft-caps-and-hardening) and
  [95%: forced handoff](#95-forced-handoff)) act only on panes whose run
  provider is the provider that crossed the threshold. A run with no recorded
  provider counts as the first key's. The beads handed back resume through the
  normal spawn path, on whichever provider has room.
- **The fleet halts only when every discovered provider is halted** (the base
  provider is always one of them; this is `ThrottleOrders.Halted`). One halted
  provider alone leaves the others running at their own caps. A halted
  `anthropic` does not pause `google-ai-ultra`: each provider's halt is its own.
- **Unroutable providers take no pane.** A discovered provider the pane persona
  has no route for is skipped by the pane choice, so a routable provider never
  runs past its cap to cover its spare cap; the spawn defers instead (see
  [Provider choice](./scheduler.md#pane-model) and its drift note).
- **Older ledgers fold in.** Ledger records written before providers existed
  count as provider `auth_keys[0]`.

#### The agy-gemini and agy-claude providers

`agy-gemini` and `agy-claude` are the throttle providers of the `agy` harness's
two model families. Like `google-ai-ultra` they pool no `~/.lotan/usage.json`
rotation member; each is observed from its family's native windows of the
conductor's `agy usage --json` poll (`conductor.AgyUsage.ObservationForFamily`):
`agy-gemini` (and `google-ai-ultra`) from `gemini-5h` and `gemini-weekly`,
`agy-claude` from `3p-5h` and `3p-weekly`. The poll runs in subscription mode
when `"agy"` is in `[worker] harnesses` or `publish_mixed_cache = true`, and
the whole sample, both families, is published to the `antigravity` section of
`~/.lotan/usage.json` whenever the poll runs, so a sandboxed `lotan subagent
run` reads fresh `gemini-*` and `3p-*` buckets.

Each family follows the [google-ai-ultra](#the-google-ai-ultra-provider) rules
(fresh reading at the larger used percentage, fail-closed when a window is
stale or absent, discovered once one of its windows was read) and is throttled
**independently**: its own weighted share, soft caps, halt and 95% forced
handoffs. When `3p-5h` reaches 96% used while `gemini-*` sits at 30%,
`agy-claude` halts and only `agy-claude` panes are asked for a handoff, while
`agy-gemini` absorbs the redistributed share and keeps admitting. When both
families are halted the fleet halts admission until the first provider's reset
resumes it.

#### The google-ai-ultra provider

`google-ai-ultra` is the native Pi Google AI Ultra provider. Its throttle quota
is Antigravity's native Gemini pool (`gemini-5h` and `gemini-weekly`) rather than
a Pi auth-store rotation. Its panes run on their own provider: a Build or
Research pane routed to it takes its persona's `google-ai-ultra/<model>` route
and effort from the `google-ai-ultra` entries of `.pi/settings.json`
(`subagents.agentOverridesByProvider`), and the scheduler reads the native
Gemini windows, not a `~/.lotan/usage.json` rotation. The retired
`antigravity-gemini` label is refused as an `auth_keys` entry.

- **Observation.** In subscription mode with `[antigravity]
  publish_mixed_cache = true` or `"agy"` in `[worker] harnesses`, its pooled observation comes from the
  conductor's `agy usage --json` poll: when `gemini-5h` and `gemini-weekly`
  are both fresh, it is a fresh reading at the larger used percentage, its
  reset the latest reset among the windows at or above the binding
  threshold. When either window is stale or absent the reading is known but
  undetected, so the provider holds or halts fail-closed like any provider
  with no rate (see [When no rate is detected](#when-no-rate-is-detected)).
  `~/.lotan/usage.json` rotations are untouched.
- **Discovery.** It is discovered once `agy` has reported a `gemini-5h` or
  `gemini-weekly` window. A machine without `agy`, with
  `publish_mixed_cache = false` and no `agy` harness, or before the conductor's first probe leaves
  it undiscovered, so the other providers receive its share and the fleet is
  never halted on its account.
- **Independent halt.** Its halt is its own. A halted `anthropic` does not
  pause it, and a halted `google-ai-ultra` does not pause `anthropic`. A
  halted provider gets `Cap = 0` and `Halted`, and the fleet halts only when
  every discovered provider is halted.
- **Cross-family.** Its panes count toward its own cap, and they journal
  `cross_family` by the N-provider rule in [Several providers](#several-providers):
  `true` iff another listed provider is discovered, not halted and routable for
  review in this tick's orders (see `cross_family` in [Pane model](./scheduler.md#pane-model)).
  Nil orders and API billing mode fail closed to `false`.
- **Monthly third-party allowance.** Google AI Ultra also enforces a monthly
  allowance for third-party apps that no quota API publishes, so the Gemini
  windows can read full headroom while every pane gets `Error: 429 You've
  reached your monthly Google AI Ultra allowance in third-party apps`. That is
  caught reactively by a [provider hold](#provider-holds-from-a-frozen-429).

#### Provider holds from a frozen 429

A Pi pane that hits an HTTP 429 it will not retry prints the error and waits
at its prompt: its wrapper never exits, so no worker exit reports it. The
[stall check](./scheduler-input-failures-2.md) reads it instead. When a
candidate pane's screen is confirmed static (the same two samples) and shows
an `Error: 429` line (case and line wrapping ignored) in its **last 10
non-empty lines**, the run's provider is **held**, in either billing mode.
Only the last such error there is read, as the pane's own harness error; a
429 higher up the screen is earlier output (a tool result, a quoted doc, a
subagent's report) and holds nothing.

- **Spent allowance.** A 429 whose text says `monthly` or `allowance` holds
  the provider for 6 hours, doubling on each later detection up to 48 hours
  (less up to 20% jitter). No reset time is published, so each expired window
  lets one pane probe the provider again. State:
  `<stateDir>/budget/provider-allowance-hold.json`. The first vendor the
  error names (`google`/`gemini`/`antigravity`, `openai`/`chatgpt`/`codex`,
  `anthropic`/`claude`) must be the run provider's family (`google-ai-ultra`
  and `agy-*` are Google's); an error naming another vendor is a
  cross-family subagent's and holds nothing, not even the short hold, because
  holding the pane's own provider would shift the fleet onto the exhausted
  one. An error naming no vendor, or a provider of no known family, holds.
- **Any other 429.** Holds 5 minutes, doubling up to 1 hour. State:
  `<stateDir>/budget/provider-429-hold.json`.

A detection while the provider is already held, and a second look at the same
pane, extends nothing, so the panes a burst stranded before the first
detection count once. The tick report carries a `provider-hold` action naming
the provider, the window and its end.

While held, the provider counts as halted for [pane provider
choice](./scheduler.md#pane-model) and `cross_family`, and the `auth_keys`
fallback (and API mode's first-key choice) skips it, so new Build and Research
panes and revived runs start on the remaining providers; with a healthy
provider at its cap the pane goes there anyway rather than into the 429. The
throttle's own levels, caps and handoffs are unchanged. Only when every
provider a pane could start on is held are spawns and revives held, with the
reason `provider hold: every provider is held (...)`. The frozen pane itself
is marked stalled and, quiet for a whole spawn budget, re-dispatched by
[the spawn-budget backstop](./scheduler-input-failures-2.md#the-spawn-budget-backstop)
onto an open provider. Detection needs the stall check on
(`stall.enabled`, `grace_seconds > 0`) and happens after
`stall.first_report_grace_seconds` for a pane that failed on its first request.

#### The agy fallback

When the `google-ai-ultra` monthly quota is exhausted, its Build panes can move
to Claude with `agy` (Antigravity) doing the delegated work. The fallback is
a user-wide latch, `~/.lotan/agy-fallback.json` (0600, in the 0700 private
home, the same file the Lotan Pi extension writes), and it is controlled by
`[usage] agy_fallback` (`auto` by default, `off`, or `force`; see
[`[usage]` keys](./scheduler-configuration-zellij-1.md#usage)).

- **Latch.** The latch sets on a `google-ai-ultra` HTTP 429 in one of two
  ways: a monthly or quota exhaustion latches at once (reason
  `quota-exhausted`), otherwise two 429s within five minutes latch it (reason
  `consecutive-429`). The Pi extension records both kinds on `message_end`;
  the scheduler records only the consecutive kind, from a `google-ai-ultra`
  run's journaled rate-limit exit. A manual latch (`lotan fallback on`) has source `manual` and no expiry.
- **Expiry.** An auto latch expires at 00:00 UTC on the 1st of the next month.
  The conductor clears the expired latch on its next rotation (journaled as
  `usage.agy_fallback_cleared`, reason `month-reset`).
- **Effective.** The fallback is effective for a rotation only when billing is
  subscription, `google-ai-ultra` is in `[usage] auth_keys`, `agy_fallback` is
  not `off`, `agy` is on `PATH`, and either `agy_fallback = "force"` or the
  latch is active now. An unreadable latch reads as inactive. Activation is
  journaled as `usage.agy_fallback_activated`.
- **Effects while effective.**
  - Native `google-ai-ultra` Build panes are recycled: each is asked for a
    handoff (the `PROVIDER FALLBACK` notice, closed after
    `handoff_grace_seconds`) and its bead resumes first on a fallback pane. The
    handoff reason is `agy-fallback`, and a run already recycled is not asked
    again.
  - A `google-ai-ultra` Build pane then starts on a Claude orchestrator that
    delegates to `agy`. It is journaled with `provider: "google-ai-ultra"` and
    `agy_fallback: true` and is reviewed cross-family only while `anthropic` is
    available, but because its main session runs Claude it counts toward
    `anthropic`'s throttle cap and hardening force cap rather than bypassing
    `anthropic`'s brake.
  - While the fallback is effective and `anthropic` is throttled (75%, 80%,
    90%), `google-ai-ultra` contributes no extra slots above `anthropic`'s cap:
    its per-provider cap is bounded by `anthropic`'s and the combined Claude
    panes (native plus fallback) cannot exceed `anthropic`'s cap. The lowered
    cap and admission hold also reach `lotan-server` through
    `WorkerCapacity.free_slots` and `hold_reason` so the hub does not dispatch
    past it.
  - Research panes are pinned to `anthropic`; they defer while it is halted or
    undiscovered.
  - A halted `anthropic` (95%) also halts `google-ai-ultra` (its share and cap
    go to zero), since a fallback pane needs a Claude orchestrator. The fleet
    still halts only when every discovered provider is halted.
- **Status.** `lotan status` prints `agy fallback: ...` (`active (auto, <reason>,
  resets <time>)`, `active (manual)` or `forced`, with `[agy not on PATH]` when
  `agy` is missing), and `status --json` carries the same facts under
  `agy_fallback` (non-nil only while active or forced). The commands are in the
  [CLI reference](../.agents/docs/reference/scheduler-cli.md).

### The cap table

With several providers the table applies **per provider**: to the provider's
share of the width (see [Several providers](#several-providers)), at that
provider's level. With one provider the share is the whole width.

The curve applies to the CONFIGURED fleet width (`zellij.max_panes`)
even when a memory-derived ceiling (from `worker.limits.cgroup`) is higher
(see `conductor/throttle.go` `throttleCeiling`): the cap table never exceeds
the configured width.

| Effective usage | Cap formula | `max_panes = 6` | `max_panes = 4` |
|---|---|---|---|
| below 75% | full ceiling | 6 | 4 |
| 75% up to 80% | `ceil(2/3 · max)` | 4 | 3 |
| 80% up to 90% | `ceil(1/2 · max)` | 3 | 2 |
| 90% up to 95% | `ceil(1/4 · max)` | 2 | 1 |
| 95% and above | halted | 0 | 0 |

Below 95% the cap never drops under **1** (floor 1). At 95% it is 0.

### Soft caps and hardening

Crossing a point **soft-lowers** the cap: the fleet stops admitting new work
while it is at or above the new cap, and the excess panes drain as their beads
finish. Nothing is interrupted. With several providers this is the crossing
provider's own cap: the provider stops admitting new work while its panes are at
or above its cap, and the other providers are unaffected (see
[Several providers](#several-providers)).

Crossing the **next** point **hardens** the previous one: panes still above the
*previous* point's cap are force-retired (see below), then the cap is lowered.
Walk-through for `max_panes = 6`:

1. Usage reaches 75%: cap 4. Six panes are running; none are retired, no new
   work starts until the count drains to 3 or fewer.
2. Usage reaches 80%: the fleet is hardened to the 75% cap, so panes above 4
   are retired; the cap becomes 3.
3. Usage reaches 90%: hardened to the 80% cap (3); the cap becomes 2.
4. Usage reaches 95%: every pane is retired; the cap is 0.

A jump over several points applies **one force cap**: the cap of the point just
below the level reached, which is tighter than every earlier skipped point's
cap. Hardening is persisted as a *pending* flag (`hardening` on the
`throttle.level` record), never as a count: every rotation computes the force
cap from the level and the width that rotation throttles, so a width that
changes before the hardening is met (an edited `zellij.max_panes`, say) hardens
to the new width's cap instead of over-retiring to the old one's. The
`force_cap` the record also carries is informational — the count at the width
that was current when it was written (a ledger written before the flag existed
has only that count, and its presence still reads as pending). Hardening stays
outstanding until the live pane count (for a provider, that provider's panes;
minus panes already asked to hand off)
is at or under the force cap **and no handoff is still pending**, or the level
drops, so a loop that dies between recording a level change and acting on it
finishes the job on restart.

### 95%: forced handoff

With several providers, the 95% handoff acts only on the panes whose run
provider crossed 95%; the panes of a provider that is not halted keep running.
The handed-back beads resume through the normal spawn path, so they may start
on the other provider (see [Several providers](#several-providers)).

A forced handoff is a two-stage, journaled act per pane:

1. **Ask.** A one-line instruction is typed into the pane (recorded as a
   `run.briefed` event, the same way `brief` does it). The text is:

   > USAGE THROTTLE: the subscription window is at 95% (level halted). Write a
   > handoff NOW: put what is done, what is in flight, the worktree/branch
   > state and the exact next step into bead `<bead>`'s notes (`bd update
   > <bead> --append-notes ...` or `bd comments add <bead>`), commit and push work in
   > progress, then exit this session. This pane is closed in 120s regardless.

   (the percentage, level name, bead and seconds are filled in per pane — the
   last is `handoff_grace_seconds`.) The tick reports it as a
   `handoff-requested` action. A handoff target whose pane reconcile keeps that
   tick (see the bullets under Close below) is skipped: nothing is typed or
   recorded for it, and the tick reports a `handoff-skipped` action instead (not
   an error). One whose pane reconcile marks lost that tick (outside this
   fleet's worker tabs, its worker reported exiting) is not typed into either,
   since its wrapper exited and the pane may be a shell: it is treated as a run
   with no pane to ask, so the request is recorded and the close is left to the
   next tick, which finds the run lost and does not touch the pane.
2. **Close.** The scheduler reads the bead's status.
   - **Closed** bead: the pane is closed (best effort), unless it is a pane
     the scheduler never closes (see below). For such a pane the close is
     attempted and refused: a pane that is not one of this fleet's worker
     panes is left open and reported as `pane-kept`, and the supervisor's
     home pane is left open with no action reported. Either way the run is
     marked bead-closed and left for reap to cull (the handoff does not
     archive it), and the handoff is dropped — reported as
     `handoff-dropped`.
   - **Workable** bead (e.g. `in_progress`): the bead is **handed back to
     `open`** with a note saying its pane is being closed, then the pane is
     closed. The hand-back happens once: a retry that finds the bead already
     `open` does not hand it back or note it again. The bead is queued to
     resume first. A pane the scheduler never closes (see below) is checked
     **before** the hand-back: while the handoff is stuck on such a pane the
     bead keeps the status it has (normally `in_progress`, since its agent
     may still be working it, or `open` if an earlier attempt already handed
     it back), and it is handed back on the tick that finishes the handoff.
   - **Any other status** (e.g. `in_review`): the bead's status is left as it
     is; after the close is confirmed it gets one note saying its pane was
     closed, and it is **not** queued for resumption.

   In both of the last two cases the run is finished only once the close is
   **confirmed** (the wrapper was signalled, or the pane is already gone):
   `run.released` is journaled (carrying the `pane_id`), then
   `handoff.forced` (before the archive, so a failed archive cannot lose
   resume-first), then the run is archived; the tick reports
   `handoff-forced`. **The worktree is kept**: the next worker for that bead
   adopts it, so uncommitted work and the branch survive. No dead-worker
   attempt is counted against the bead.

   A failed status read, a failed hand-back, or an unconfirmed close stops the
   sequence where it stands: nothing is released or archived, the tick reports
   an error, and the handoff stays pending and is retried next tick. While a
   close is unconfirmed a workable bead already reads `open` even though its
   agent may still be running; its run is still active, so this fleet does not
   admit it twice. A run with no pane to ask is forced at once, but its
   request is journaled first, so a failed force stays pending the same way.
   A pane that is not one of this fleet's worker panes (a worker candidate in
   one of this fleet's own worker tabs; see
   [Reaping](scheduler-safety-resources-4.md#reaping)) is never closed. The
   rule is by tab, and the supervisor's home pane follows it too:

   - A present pane outside this fleet's worker tabs while the fleet has some,
     the home pane included, is not marked lost while
     its agent may still be running (its worker has not reported exiting):
     reconcile reports a tick error naming the run, pane and tab. On the
     open-bead path the handoff stays pending, and the run is listed in
     `stuck_handoffs` each tick. Once its worker reports exiting, reconcile
     marks it lost in that same tick, so nobody has to act: the run is
     **not** listed in `stuck_handoffs` that tick and the bead is not handed
     back yet (the tick's report carries reconcile's `lost` action instead);
     the next tick, or the first one after the pane is gone, finishes the
     handoff without touching the pane. Losing it earlier would let the run be
     archived, or revived, under a live agent — two agents on one bead. A
     handoff target in such a pane is not asked and nothing is recorded as
     pending for it: the tick reports a `handoff-skipped` action. From the next
     rotation the conductor passes the run over and asks the next candidate; it
     can be asked once its pane is back in a worker tab, if the throttle still
     selects it then. On the closed-bead path the handoff is instead dropped
     (reported as `handoff-dropped`), whether or not the pane closes; see step 2
     under Close above.
   - A non-candidate pane or the home pane inside a worker tab, or (while the
     fleet has no worker tabs) a pane outside every worker-named tab whose
     worker has not exited, is never closed and never marked lost. The
     handoff stays pending and the run is listed once per tick in
     `stuck_handoffs` (rendered as a "HANDOFF STUCK" block naming the run,
     pane, tab and reason), with no `pane-kept` action and no error, so the
     tick does not fail. A live pane in a worker-named tab while the fleet
     has no worker tabs is listed the same way and never marked lost, but
     reconcile also reports a tick error for it, and nothing is typed into it. A
     handoff target in that state is not asked or made pending, so it is listed as
     stuck only if it was asked before its pane moved. Once the worker of either
     pane reports exiting, reconcile marks the run lost, as for a pane outside
     the worker tabs of a fleet that has some.

   Because a stuck handoff is not a tick error, `lotan tick` still exits 0
   for it and `is_exhausted` / `is_stalled` stay false. What an exit-code or
   WARN-log monitor sees instead is one WARN log per `stuck_handoffs` entry,
   each tick, beside the tick-error WARNs: body
   `forced handoff stuck: run <run> pane <pane> (<kind>): <reason>`. Alert on
   that body prefix, or read `stuck_handoffs` from
   `--json`, rather than on the exit code.

   Each `stuck_handoffs` entry carries a machine `kind` beside the prose
   `reason`, and the "HANDOFF STUCK" remedy is chosen by it:

   - `not-worker-pane`: once the agent has exited, close the pane; the next
     tick finishes the handoff.
   - `home-pane` (and any unknown kind): the scheduler will not close the
     supervisor's home pane, so a person must end the run's agent and resolve
     the run by hand. Do not use `lotan release` for it: it would signal or
     close a home pane that sits in any fleet's worker tab.

   The stuck state is also journaled, once per episode, as `run.handoff_stuck`
   (data `kind`, `reason`, `pane_id`, `tab`), written only where a
   `stuck_handoffs` entry is listed (so not for a pane that tick's reconcile
   marks lost) and re-written only when the `kind` changes. It is retracted by
   `run.handoff_unstuck` (data `reason`) when the kept-check passes (the pane
   is gone, or is this fleet's worker pane) or the bead closed; a failed
   status read leaves it latched; a refused hand-back does not. `run.lost` and a
   re-attached pane clear it too. `lotan status` shows it from the journal
   (section "handoff stuck:", JSON `stuck_handoffs`, per-run `handoff_stuck`,
   `handoff_stuck_kind`, `handoff_stuck_reason`) with the same remedy by
   `kind`, so it persists between ticks. The tick report's `stuck_handoffs` is
   unchanged (listed every tick).

A pending handoff whose run is no longer active or has already been archived is
dropped by the fleet.

A blocked or exhausted run is never retired: a forced handoff would hand its bead
back to `open` and archive a run whose claim and worktree are kept for a person
(see [Blocked runs](scheduler-input-failures-1.md#blocked-runs)). The conductor neither counts
it toward the force cap nor asks it, from the moment it is blocked or exhausted —
not only once its culled pane is gone. A fleet given one as a target anyway
reports `handoff-skipped` and records nothing; a handoff already pending for it
is dropped (`handoff.dropped`, reported as `handoff-dropped`) rather than forced,
and is not asked again unless the run resumes in a pane and is selected again.

The handoff phase runs **after attribute, before reconciliation**, so a run
whose agent exited after writing its handoff is archived before it can be
marked lost, revived, or counted as a dead worker. A retired pane that outlives
its wrapper (the signal reaches it but it has not yet exited) is never
re-adopted by reconcile in that tick or any later one — the archived
`run.released` records the `pane_id` it retired, and reconcile's adoptable guard
refuses it.

### Which panes go first

Panes to retire are chosen lowest-priority first:

1. bead priority, **descending numerically** (P4 before P0; read live from the
   tracker; unknown priority counts as 2, the tracker's default);
2. then the **most recently started** run first (least sunk work);
3. then run id, ascending.

A run whose fleet's last successful tick reported its pane kept still counts
toward the force cap but is passed over for the next candidate. A failed tick
keeps the set from the last successful one. While it stays kept the fleet can
remain above the force cap (including through a halt), and the force cap is not
marked met. The conductor holds these sets in memory, per loop process, so a
one-shot tick or the first rotation after a loop starts can still pick such a
pane (the fleet then skips it).

The targets are chosen once per rotation from the full board, and the one fleet
acts on every run on it.

### Reading the usage snapshot

The snapshot is `~/.lotan/usage.json`, a private (0600, in a 0700
directory) versioned document holding both rotations and one row per member:
its label, its Pi selector, a status (`fresh`, `stale` or `unavailable`), the
sample time and the windows present. Its location is fixed under the home
layout (`lotan config --paths` prints it) and is not configured.

**Who writes it.** Every subscription-mode conductor of a Git repository that wins its local election tries the user-wide lease `~/.lotan/usage.lock` once, without blocking, before it starts conducting (an exclusive lock held for the conductor's lifetime). The holder is the writer and every other conductor is a follower. No conductor refuses to conduct over the lease: a held lease prints one line at prepare, and any other lease failure (a missing or non-private `~/.lotan`, or unavailable) is reported once by category, naming only the literal `~/.lotan`; the conductor never creates the home or changes its mode. A follower retries the lease once at the start of every `poll_seconds` pass and, when it gets it, becomes the writer and samples in that same pass, so a follower takes over from a writer that has exited at its next poll. The two transition lines are:

- `usage: this conductor now holds the usage writer lease and samples subscription usage`, printed when it takes the lease;

- `usage: this conductor released the usage writer lease and no longer samples subscription usage`, printed once when a stop releases it (a reload whose exec succeeds prints nothing).

The writer samples once at start and then every `poll_seconds`, publishes each complete generation by atomic replacement and throttles only from the generation it then reads back; a failed publication keeps the previous file and counts as a failed read. Election spectators, `tick` and a conductor in API billing mode neither sample nor read, and API mode takes no lease.

**The private home.** The prerequisite is that `~/.lotan` is a 0700 directory owned by the user. A 0755 installer root leaves every conductor a follower, each printing `usage: ~/.lotan is not private (it must be a 0700 directory owned by you; run chmod 700 ~/.lotan); following`.

**The usage-writer record.** At the moment it takes the lease, before its first sample, the holder atomically replaces `~/.lotan/usage-writer` with its repository key (the Git common-directory hash `lotan config --paths` prints as `repo_key`) as 64 lowercase hex characters and one LF, mode 0600. The record is diagnostic only: it is never removed, it names the last lease holder, it can be stale after that writer exits, and it never decides a role. A failed write is reported once as `usage: could not write the usage writer record: <error>; sampling continues`. Nobody writes the file by hand any more; an old hand-written file is overwritten by the next holder.

**The usage role in status.** In subscription mode `lotan status` prints the usage-role line directly after the `billing:` line, one of `usage: writer`, `usage: follower (writer repo <key>)` or `usage: follower (no writer record)`; `status --json` carries the same facts as `usage_role` (`role` and `writer_repo`, the latter omitted with no valid record). Status reads only the record and never takes or probes the lease, so the line names the last holder and can be stale. In API billing mode it shows no usage role.

**The base-login rotation.** A family that no enabled pool names (after the project override and allowlist) is sampled as its base login alone (`anthropic` for the first v1 wire slot, `openai-codex` for the second), never published as an empty member list, and the resolver stays credential-free. A base login with no usable credential is published as an `unavailable` member with no request, unless a still-valid prior sample of that member is carried `stale`. Conductors built before and after this change resolve different rotations for the same no-pool policy, so their snapshots do not match each other's (the reason `its rotations do not match the effective subscription rotations`) until every conductor on the home has reloaded.

**How it is read.** Each conductor reads it once when it starts conducting,
before its first rotation, and then every `poll_seconds` on a background
goroutine, so the loop never blocks on it:

- A generation is accepted only when its rotations are exactly the ones this
  conductor resolved: the same providers, the same members in the same order
  with the same label and Pi selector. A mismatch drops every reading.
- Statuses and times are used as published: a recent file never promotes a
  `stale` or `unavailable` row, and a window the row omits does not count.
- An unusable file (missing, unsafe, invalid, of another version) or a failed
  publication keeps the previously accepted readings only while the rotations
  are identical, and then only as **stale** lower bounds; otherwise there are no
  readings. Nothing is repaired or rewritten by a reader.
- `usage throttle: cannot read the usage snapshot: <reason>` names a fixed
  reason (`it is missing`, `its location is unsafe`, `it is invalid`, `its
  version is unsupported`, `its rotations do not match the effective
  subscription rotations`, `the effective subscription rotations are
  unresolved`, `the designated writer could not publish it`), never a path or
  contents, and is not repeated while the reason stays the same.
- `usage throttle: polling <n> subscription account(s): <labels>` (the labels
  comma-separated) is printed when the pooled member set changes and either the
  old or the new set has more than one member. It is never printed for a single
  member.
- `usage throttle: subscription account <label> unreadable since <ts> (<kind>); <effect>`
  is printed once when an account's unreadable episode opens (the account is no
  longer `fresh`). `<kind>` is `stale` or `absent`, and `<effect>` is
  `its last reading counts as a lower bound` or `it has no reading`. The notice
  is not repeated while the episode stays open, and an episode the ledger
  already holds open is not re-announced after a restart.
- `usage throttle: cannot journal account <label> state: <err>` is printed when
  the ledger write recording an episode open or close fails.

A restarted loop whose first read has not returned keeps the persisted state
rather than reading "nothing yet" as "undetected". On a reload the writer
finishes any in-flight publication and keeps the lease until the exec; if the
exec fails it carries on under the same lease, and the new process must win
its election and contend for the lease afresh before it samples.

**What an interactive Pi session shows.** The user-scope Lotan extension (see
[the Pi harness asset](./scheduler.md#installing-and-checking-the-asset-suite))
renders the same snapshot in Pi's status line, so you can read the rotations
without a conductor. It is read-only and independent of any repository: it
reads only `~/.lotan/usage.json` (never the auth store, the stock policy,
the scheduler environment or the network), and it exists only in an
interactive session. When space permits, one segment per member appears, active
member first, the rest in snapshot order (Claude, then Codex):

```
*O:88.25%@3h/9%@5d A/anthropic-2:-/63%@6d~ A/anthropic-3:!
```

- `A` is `anthropic`, `O` is `openai-codex` (the second fixed slot of the v1
  wire format), `G` is `agy-gemini`, and `C` is `agy-claude`. Non-default Pi
  account IDs follow the family after `/`.
  `*` marks the uniquely matching Pi selector and moves its row first;
  unknown or ambiguous selectors do not mark any row.
- Each row shows 5h/7d used percentages in that order. `-` means a missing
  window, while `!` means the whole account is unavailable. `~` marks stale
  data: on a Pi row it applies to the whole row; on a native row it follows
  the affected window. Fresh rows have no marker.
- `@` gives time until reset, in minutes, hours and minutes, or days and
  hours. Future times under a minute round up to `1m`; due or passed resets
  show `0m`. An absent `@` on a native window means its reset is unscheduled.
  Valid native windows follow Pi rows, and never affect Pi selection; absent
  or unusable native readings leave the Pi display intact. Native age or a
  passed reset marks the affected window stale.
- If the full line exceeds 80 columns, it reserves one row per Pi family
  (choosing the active account for its family) and both native families before
  adding any other accounts that fit. Compact rows omit account IDs and `%`
  signs, round percentages to whole numbers, and round reset times up to one
  unit (`>9d` for longer durations). The order and markers remain the same;
  omitted accounts can be inspected with `/subs limits`.
- When `~/.lotan`, or `usage.json` in it, does not exist (ENOENT), Lotan hides
  its footer: it clears its status entry and shows no usage text. This is decided
  again at every refresh, so a snapshot that appears later is shown, and one that
  disappears hides it again.
- Every other failure keeps `usage unavailable`, with no active member and
  nothing from an earlier snapshot: an unsupported platform; an unsafe owner,
  mode or link count; a symlink; a non-directory `~/.lotan`; an oversize file;
  a file changed during the read; undecodable, unsupported or expired content;
  or no rows. The status re-reads on session start and switch, on a model
  selection, before each prompt and every 60 seconds. Lotan reads no lotan
  configuration, so in API mode nothing writes the snapshot, and one left by
  earlier subscription use shows `usage unavailable` once it expires.

**Manual quota diagnostics.** Nothing in Pi asks a provider for usage on its
own once the stock settings are the supported ones: the rotation uses the
stock `round-robin` strategy (a `quota-first` strategy makes the order
non-static and the writer refuses it), `statusBar` stays off (its quota probe
would refresh every five minutes) and the stock token keeper, which is opt-in
and only refreshes tokens, is independent of usage. Lotan makes no provider
request. The stock `/subs limits` command is the manual diagnostic: it asks
each provider for the usage of the signed-in members once, when you run it,
and shows the result in its own overlay. It never writes the snapshot and does
not change what the conductors throttle on.

### Reset and resumption

With several providers, the configured fleet width is first split into weighted
baseline shares among discovered, non-halted providers, using the existing
`auth_keys` order for remainder slots. Each provider's usage level caps its
baseline share. Slots withheld by those caps are redistributed only among
providers at full speed (level none), using the same weights and `auth_keys`
remainder order; throttled providers retain their baseline cap, and halted or
undiscovered providers receive no redistributed slots. Thus a full-speed
provider can use capacity another provider cannot, without weakening that
provider's cap. A provider's baseline share returns when it resumes (see
[Several providers](#several-providers)).

Hardening and halt behavior are unchanged: a provider crossing 95% still
hands off and retires only its own panes, its force cap is based on its
weighted baseline share, and pending hardening remains binding until the pane
count is at or below the force cap and handoffs are complete. Redistribution
changes admission capacity only; it does not raise a throttled provider's
hardening or force cap.

When a usage cap is the reason a slot cannot be admitted despite room below the
unthrottled width, the tick reports `workable not evaluated (throttle cap N of
W: provider level, ...)`. The diagnostic lists discovered non-full providers
in `auth_keys` order and identifies the binding cap; it is omitted when the
fleet is already full, the spawn allowance is exhausted for another reason, or
the cap does not bind.

A recorded halt ends at a fresh sample whose fresh minimum F is below 95%. The
level then becomes F's level: full width when F is below 75%, a lower level
otherwise, since each account's rate is the higher of its two windows (the MAX
rule governs), and a throttled level records F's binding reset. With no fresh
account the halt ends only once its recorded reset has passed and every reading
is below 95%; the level then becomes A's level, A being the least reading (a
stale one counts as a lower bound). A stale lower reading with an unpassed reset
does not end it. While halted, a sample still ≥95% whose
binding reset is more than a minute later than the recorded reset extends the
halt (a new `throttle.halted` is journaled), so "holds until its recorded
reset" means the latest binding window's reset, including across a lapse in
detection. At an unchanged throttled level (75%, 80% or 90%) the same rule
applies to the level's reset: a sample whose binding reset is more than a
minute later than the recorded one re-journals `throttle.level` (reason
`reset_extended`, with the new `reset_at`), as does a sample at a level
recorded without a reset. An equal, earlier or merely jittered reset writes
nothing. A window whose `resets_at` is missing or unparsable gets a nominal
reset (the sample time plus the window's length: 5 hours or 7 days), which
lands one read later on every sample; a nominal reset therefore extends a
recorded halt or level reset only once that recorded reset has passed, never
on every read (a level recorded without a reset still takes it as its bound).
The re-journal carries over the record's pending-hardening flag and
never re-arms a hardening that was already met.

Beads the fleet handed back are admitted **ahead of fresh `bd ready` work** —
whenever admission happens, not only after a reset — and are removed
from the resume-first set as lotan spawns them (`handoff.resumed`). A
handed-back bead that is not in `bd ready` and is found **closed**, or
`in_progress` with no active run on the board (claimed by a person, another
tool or another machine), is dropped from the set instead: the spawn phase
journals a `handoff.dropped` naming the bead with `resume_first: true` and
reports `handoff-dropped`. A bead that is blocked, deferred or waiting on a
dependency stays owed. Resumption is automatic; there is nothing to run.

### When no rate is detected

Usage is undetected only when **no account has a reading**: the snapshot is
unusable, mismatched or has no usable row for any account, and no earlier
reading is kept. A
stale reading still counts, as a lower bound, so one account with a reading is
enough to keep usage detected (see
[Several subscription accounts](#several-subscription-accounts)). Once a read has
completed and no account has a reading, usage is undetected and the loop
journals `usage.undetected` once per episode; before the first read completes
the persisted throttle state is kept. The throttle **fails safe**, because a
missing snapshot says nothing about the usage rate:

- A fleet at a throttled level (75%, 80% or 90%) **holds** that level and its
  cap until a reading arrives that the level rule lets replace it **or** the reset
  recorded with the level passes; the
  `usage.undetected` record carries `level_holds` naming the level and
  `hold_until` with that reset, and the hold survives a restart (the ledger is
  replayed). Once the reset passes (at the reset itself) the fleet runs
  **UNTHROTTLED** at full width, journaled as `throttle.level` none with
  reason `undetected` and a `hold_released` marker. A level recorded by an
  older lotan (no `reset_at`), or by a sample that carried no reset, has no
    bound, so the passing of a reset cannot end it. Readings then decide it by
  the level rule, not by arriving: a fresh account at or below the level, or
  every reading at or above it (A, the minimum over all of them), replaces it,
  and the level records a reset only when that reading carries one. While no
  fresh account reads at or below the level and some reading is below it (a
  stale lower bound, or a fresh account above the level while a stale one reads
  below), the level holds, still without a reset.
- Only a fleet that was never throttled (level none) runs **UNTHROTTLED** from
  the start — level none, full width. That includes a fleet that has never
  had a reading at all (the snapshot is missing or never has a usable row):
  it runs at full width for as long as that lasts, and a
  restart does not change that. This is a recorded decision, not a gap
  (tevel-m9zu6.219). A missing reading says nothing about the
  usage rate. A never-detected fleet also has no level or reset to bound a
  reduced width by, so one would hold until a reading arrived, and a fleet whose
  snapshot never appears (a machine whose `~/.lotan` is missing or not private, so every conductor follows, say)
  would stay narrowed indefinitely.
  Full width also keeps a never-answering subscription throttle identical to
  the width an API-mode fleet runs at. Running a
  never-detected fleet at a reduced width would change this contract and
  needs a spec under the lotan realm rule.
- A **recorded halt** holds until a fresh account reads below 95%, or, with no fresh account,
  its recorded reset passes and every reading is below 95% (a stale lower reading with an
  unpassed reset does not end it), as before. A halt whose reset passes while undetected
  still resumes at full width. This is a recorded decision, not a gap: bounding
  the halt by the windows at or above 75% instead would stretch a halt with an
  absent snapshot to a 7-day reset.

When detection returns the level follows the level rule: an unchanged level writes
only `usage.detected`, plus a re-journal when its binding reset moved later
(see [Reset and resumption](#reset-and-resumption)), a lower one relaxes, and a
higher one is a real crossing and hardens as described above.

### State and restart

The throttle's state lives in a ledger beside the other lotan state:
`<state_dir>/usage/journal.jsonl`, written with the same journal primitives
(append, lock, fsync) and replayed on **every rotation** — there is no cache
of it. The conductor's kept set (see
[Which panes go first](#which-panes-go-first)) is not in the ledger either: it
lives in memory per loop process, and a restarted loop starts without it.
The ledger's events are `usage.detected`, `usage.undetected`, `throttle.level`,
`throttle.halted`, `throttle.resumed`,
`throttle.hardened`, `handoff.requested`, `handoff.forced`, `handoff.dropped`, `handoff.resumed`, `usage.account_unreadable` and `usage.account_readable`. A `throttle.level` record for 75%, 80% or 90% carries an
optional `reset_at` (the binding reset), which the replay restores; a record
without it replays as a hold with no bound. `usage.account_unreadable` carries `account`, `kind` (`stale` or `absent`) and `since`, and `usage.account_readable` carries `account` (a verified member label, never a token) and the scoped ledger's `provider`. Legacy `usage.probe_deferred`, `usage.rise_held` and `usage.rise_released` records, and any halted reserve cadence state, written by an older lotan are ignored when the ledger is folded on replay. An older lotan's replay ignores the two account events (unknown events fall through), so a rolled-back conductor does not remember an open episode.

`usage.undetected` may carry
`hold_until` and a `throttle.level` none may carry `hold_released` (see
[When no rate is detected](#when-no-rate-is-detected)). These events are a
throttle-local vocabulary; they are not in the run event set and no run state
carries them. The `usage/` directory is never mistaken for a run.

To **forget a halt or a held level by hand** (still needed
for a level recorded without `reset_at` for as long as it is not replaced: while the snapshot stays absent, and also while readings arrive but no fresh account
reads at or below the level and some reading is below it): stop the
loop, delete `<state_dir>/usage/journal.jsonl`, start the loop. It starts at full
width and re-detects from the next snapshot read. (Handoff notes already
written to beads stay.)

### API billing mode

A change of `[usage] mode`, in either direction, leaves the usage ledger
(`<state_dir>/usage/journal.jsonl`) byte-identical. In API mode a recorded halt,
a hardened cap or a pending handoff is ignored and closes no pane. Back in
subscription mode the ledger is read as it stands.

- The subscription panels of the `shachar-fleet` dashboard show **No data** in
  API mode; the dashboard itself is unchanged.
- In API mode a Build pane whose `[worker] command` carries the `{model}`
  placeholder starts on the first `[usage] auth_keys` entry when that provider
  can route the orchestrator persona, and otherwise on `auth_keys[0]` (`anthropic`
  only when `auth_keys` is empty). No usage
  level is consulted, Antigravity quota polling is disabled, and `cross_family`
  fails closed to `false` (for Build and Research panes alike). The full rule is
  in [the `worker` reference](../.agents/docs/reference/scheduler-cli.md#worker--internal).
- `lotan status` and `lotan verify` print `billing: api` or
  `billing: subscription` as their billing line.

### What is not throttled

- `tick` against a registered fleet applies the **persisted** state but never
  reads the snapshot (its one Antigravity probe still observes
  `google-ai-ultra`); a `tick` with no registration bypasses the
  conductor and is **not throttled** — it is a diagnostic path.
- Reviving a lost run (re-spawning a pane whose process died) is not counted
  against the cap: it restores a run that already holds its claim. **While
  halted, revive is skipped** — a respawned pane would be admission by another
  door — and each lost run is reported as `revive-skipped` with `usage halted`;
  it is revived by the first tick after the halt lifts.
- Re-attaching an orphan pane (adoption) is not throttled either: it starts
  nothing, it records which run an already-running pane belongs to.

### Safety

Only the lease holder, the usage writer, reads the auth store
(read-only, for the selected members) and calls the providers' usage
endpoints; every other process reads only the snapshot and the stock policy
files. Neither the auth store nor any older failover cache is read to
throttle:

- lotan never writes the auth store and never refreshes a token (the harness
  does; the provider rotates and revokes the refresh token on every refresh, so
  a second refresher would destroy the agent harness's credential).
- The snapshot and its directory must be private and owned by the user running
  lotan, reached without a symlink; anything else is refused and never
  repaired, and a refused file yields no readings (see
  [Reading the usage snapshot](#reading-the-usage-snapshot)).
- **Its location is fixed by the home layout** (`~/.lotan/usage.json`,
  printed as `usage_snapshot` by `lotan config --paths`) and has no
  configuration key; no layer, `--state-dir` or telemetry variable can point
  lotan at another file, and a repository's `state_dir` override never moves
  it. The credential keys `auth_file` and `auth_key` are refused when the
  committed, shared policy layer sets them; only an uncommitted layer (the
  home-local layer, the environment-named file or an explicit `--config` file)
  may, and only the lease holder ever opens the store they name.
- **The name `pool` is reserved.** It labels the pooled usage series
  (`lotan.subscription.usage_ratio` with account `pool`), so
  `usage.auth_key = "pool"` is refused at load. Only key names, never a token,
  appear in notices and metric labels.

`poll_seconds` has a 30-second floor. `[usage] mode = "api"` turns the
subscription usage machinery off; `lotan config` prints the resolved `usage`
section. The retired `usage.enabled` key is warned about at load and has no
effect (see [`[usage]` keys](./scheduler-configuration-zellij-1.md#usage)).
The retired `usage.endpoint` key and two other retired cadence keys are warned
and ignored (see [`[usage]` keys](./scheduler-configuration-zellij-1.md#usage)).

[← Previous](./scheduler-input-failures-3.md) · [Overview](./scheduler.md) · [Next →](./scheduler.md)
