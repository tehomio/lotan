# Lotan Dashboard Specification

## Purpose

Define the operator-facing Grafana dashboard surface for the lotan fleet: its
rows and panels, the question each panel answers, and its links to traces and
logs. The dashboard consumes the metric and span names that
`lotan/observability` defines; it never defines them.

## Requirements

### Requirement: Dashboard public surfaces change only through this specification

A change that adds, removes, or materially changes a dashboard row, a panel, the
question a panel answers, or a link to traces or logs SHALL land as a delta
against this specification.

#### Scenario: A new panel is spec-gated

- **WHEN** a lotan Bead adds a panel that answers a new operator question
- **THEN** it is classified `needs-spec` and lands a delta against `lotan/dashboard`

#### Scenario: A broken panel query fix is not spec-gated

- **WHEN** a lotan Bead fixes a panel query so the panel again answers its specified question
- **THEN** it is classified `no-spec` and changes no requirement here

### Requirement: Lotan fleet dashboard

There SHALL be one Grafana dashboard titled "Lotan fleet", with uid `lotan-fleet`, in folder "Lotan". Its rows SHALL appear in this order: "Stuck now", "Where beads get stuck", "Model usage", "Tokens & cache", "Fleet".

#### Scenario: The dashboard has the five rows

- **WHEN** an operator opens dashboard `lotan-fleet`
- **THEN** it is in folder "Lotan", and its rows are, in order, "Stuck now", "Where beads get stuck", "Model usage", "Tokens & cache" and "Fleet"

### Requirement: Dashboard applied from the repository

The dashboard SHALL be managed by its own Terraform resource in the Grafana stack. Applying the stack SHALL create the dashboard and SHALL apply every later merged change to its committed definition, without any manual step. Every other dashboard in the stack SHALL keep its existing create-only management.

#### Scenario: Applying the stack creates the dashboard

- **WHEN** the Grafana Terraform stack is applied on a tree containing this change
- **THEN** dashboard `lotan-fleet` exists, and no manual step was taken

#### Scenario: A merged edit reaches Grafana

- **WHEN** a panel title in the committed dashboard definition is changed and the change is merged
- **THEN** the next apply of the Grafana stack updates the live dashboard to the new title
- **AND** a plan immediately after that apply shows no changes

#### Scenario: Other dashboards keep their behaviour

- **WHEN** this change is applied
- **THEN** every other dashboard in the stack is still managed create-only, as before

### Requirement: Stuck-now table

The "Stuck now" row SHALL answer "which runs are active right now, and how long have they been in their current step?". It SHALL hold one table with one row for every active run. The columns SHALL be bead, drain, state, workflow, step, round, time in step and idle time. Rows SHALL be sorted by time in step, longest first.

#### Scenario: Every active run is listed

- **WHEN** three runs are active, one of them in `build.verify` round 3 for 40 minutes
- **THEN** the table has three rows, and the `build.verify` run shows round 3 and a time in step of about 40 minutes

#### Scenario: A blocked run shows as blocked

- **WHEN** an active run is both blocked and waiting for input
- **THEN** its state column shows `blocked`, following the observability state precedence

### Requirement: Stuck-now freshness and links

A run SHALL count as active in the stuck-now table only when it has a `lotan.run.active` sample from the last two minutes. Each bead SHALL link to its session traces in Tempo, found by TraceQL on `lotan.bead.id` and listing that bead's `run` roots, and to its logs in Loki.

#### Scenario: A reaped run leaves the table

- **WHEN** a run's live gauge series stop because the run was reaped
- **THEN** its row is gone from the table within two minutes

#### Scenario: The bead opens its session trace

- **WHEN** an operator follows a bead's trace link
- **THEN** Tempo shows the `run` root spans whose `lotan.bead.id` equals that bead

### Requirement: Step duration and rounds

The "Where beads get stuck" row SHALL answer "which steps are slow and which steps loop?". It SHALL show step duration p50 and p90 by workflow step, and mean rounds per step with the share of step runs over five rounds. It SHALL also show a loops table of re-entered steps (round two or higher), each entry linking to its trace.

#### Scenario: A verifier loop is visible

- **WHEN** a session entered `build.verify` three times in the selected range
- **THEN** the loops table lists that step at round 3 with its bead, and links to its trace

### Requirement: Waits, subagents, exhaustions and run results

The "Where beads get stuck" row SHALL answer "what do runs wait on, and how do they end?". It SHALL show subagent calls per step by persona, wait time and wait count by wait kind, exhaustions by workflow step, and run count and run duration p50/p90 by run result.

#### Scenario: Waits are split by kind

- **WHEN** runs waited both on input and on blockers in the selected range
- **THEN** wait time and count are shown separately for each wait kind

### Requirement: Model usage

The "Model usage" row SHALL answer "who calls which model, how much, at which reasoning effort, and does the provider answer with the model that was requested?". It SHALL show model calls and tokens by model, by persona and by workflow step, and calls over time by model. It SHALL also show model calls and tokens broken down by model and reasoning effort together, grouped by `gen_ai_request_model` and `lotan_request_effort`; a call whose effort was not recorded SHALL appear with an empty effort and SHALL NOT be assigned a default effort, and the panels SHALL say so. It SHALL also show a table of request-model and response-model pairs over a bounded sample of the most recent chat spans. A pair whose two models differ is a mismatch, and the panel SHALL say so and state the sample bound.

#### Scenario: A provider substitution is visible

- **WHEN** chat spans requested model A and the provider answered with model B
- **THEN** the pair table has a row A → B with its count, and a reader can see that the two columns differ

#### Scenario: Calls and tokens split by model and effort

- **WHEN** the fleet calls model A at effort high and at effort low in the selected range
- **THEN** the model-and-effort panels show A at high and A at low as separate bars, each with its own call count and token total

#### Scenario: A call without a recorded effort is not defaulted

- **WHEN** a gen_ai metric series for model A carries no `lotan_request_effort` label
- **THEN** the model-and-effort panels show A with an empty effort, and no bar shows an effort value the harness did not record

### Requirement: Token types and cache hit ratio

The "Tokens & cache" row SHALL show input (non-cached), output, cache_read and cache_write tokens, over time and by model, persona and workflow step. It SHALL also show the cache hit ratio, cache_read ÷ (input + cache_read + cache_write), as a current value and over time.

#### Scenario: Token types are split

- **WHEN** a persona's calls during `build.implement` used input, output, cache-read and cache-write tokens
- **THEN** each of the four types shows separately by model, by persona and by step

### Requirement: Approximate cost

The "Tokens & cache" row SHALL show an approximate cost by model, computed from a static per-model price table that is embedded in the dashboard and edited in exactly one place. The cost panel's title SHALL contain "approximate", and its description SHALL state the date of the prices. A list SHALL show every model that used tokens but has no price.

#### Scenario: Cost is labelled approximate

- **WHEN** the operator reads the cost panel
- **THEN** its title says it is approximate, and its description gives the date of the prices

#### Scenario: A new model appears as unpriced

- **WHEN** the fleet uses a model that is not in the price table
- **THEN** that model appears in the unpriced-models list, and adds nothing to the cost panel

### Requirement: Subscription usage

The "Tokens & cache" row SHALL show, for each usage window, the pooled subscription usage ratio the usage throttle acts on (the `pool` series), and beside it the usage ratio of each subscription account that has a fresh or stale reading for each window, distinguishing a stale series (the account's last reading, older than `stale_after_seconds` and counted as a lower bound) from a fresh one by its `lotan_usage_state` label. The row SHALL also show a state timeline with one row per subscription account plotting its state over time as one of `fresh`, `stale` or `absent`.

#### Scenario: Both windows are shown

- **WHEN** the subscription usage readings have reported windows `five_hour` and `seven_day`
- **THEN** the pooled panel shows one ratio for each of the two windows

#### Scenario: Each account is broken down

- **WHEN** accounts `anthropic` and `anthropic-account-2` have readings
- **THEN** the breakdown panel shows one ratio per account and present window, and no `pool` entry

#### Scenario: A carried account is marked as carried

There is no `carried` state: an account whose reading is old is marked `stale`.

- **WHEN** `anthropic-account-2`'s last reading is older than `stale_after_seconds`
- **THEN** the breakdown panel still shows its ratios, styled and labelled as stale, while `anthropic` is shown as fresh

#### Scenario: Account states are plotted over time

- **WHEN** `anthropic-account-2` went from `fresh` to `stale` to `absent` in the selected range
- **THEN** the state timeline shows one row for `anthropic-account-2` passing through those three states, and one row for `anthropic`

### Requirement: Fleet health

The "Fleet" row SHALL answer "how many panes are live, are ticks failing, and is the host under memory pressure?". It SHALL show:

- active panes by drain and by state;
- tick failures, both as ERROR `tick` spans and as WARN/ERROR scheduler log records;
- host memory available against total, and memory pressure (some and full).

It SHALL NOT show a telemetry export-failure panel.

#### Scenario: A failing tick is listed

- **WHEN** a tick returned an error in the selected range
- **THEN** the tick-failure panel lists the ERROR tick span, and the log panel shows the correlated WARN or ERROR record

#### Scenario: A failing tick is listed with its domain

- **WHEN** a tick of the one fleet returned an error in the selected range
- **THEN** the tick-failure panel lists that ERROR tick span with no domain column, no tick-failure query reads `lotan_domain`, and the log panel shows the correlated WARN or ERROR record

### Requirement: Metric panels link to traces

Every time-series panel that queries metrics SHALL show exemplars. The platform SHALL store metric exemplars, and SHALL route each exemplar's `trace_id` to the Tempo datasource, so that selecting an exemplar opens its trace.

#### Scenario: A step-duration point opens its session trace

- **WHEN** an operator selects an exemplar on the step-duration time series
- **THEN** Tempo opens the trace that exemplar was recorded under

### Requirement: The dashboard consumes only observability names

Every metric, metric label, span name, span attribute and log attribute that the dashboard queries SHALL be one defined by `lotan/observability`, in the form its backend stores it. The dashboard SHALL define no telemetry name of its own, and SHALL query only the provisioned Mimir, Tempo and Loki datasources.

#### Scenario: A query naming an unknown metric is rejected

- **WHEN** a dashboard query names a metric that `lotan/observability` does not define
- **THEN** the repository's dashboard control fails

### Requirement: Stall counts by step

The fleet dashboard SHALL show step duration p50 and p90 per workflow step and a Stalls by step panel reading lotan_run_stalls by lotan_workflow and lotan_workflow_step.

#### Scenario: Stalls visible per step
- **WHEN** runs stall in a step
- **THEN** the Stalls by step panel shows the count for that step

### Requirement: Build wall-clock by lane

The lotan-fleet dashboard SHALL show Build run wall-clock at p50 and p90, split by lane (direct, single, multi), from the run wall-clock metric.

#### Scenario: Single-package builds are readable on their own
- **WHEN** an operator opens the lotan-fleet dashboard
- **THEN** one panel shows the p50 and p90 wall-clock of single-package Build runs separately from multi-package and direct runs

### Requirement: Subscription usage by provider

The "Tokens & cache" row SHALL show a panel of the pooled subscription usage ratio per provider and window, read from the `pool` series of `lotan_subscription_usage_ratio` by `lotan_usage_provider` and `lotan_usage_window`. The existing pooled panel, account breakdown and state timeline SHALL keep their queries.

#### Scenario: Both providers are shown

- **WHEN** the anthropic and openai-codex providers both have readings
- **THEN** the panel shows one ratio per provider and window

### Requirement: Same-family review fallbacks

The fleet dashboard SHALL show a panel counting `run.spawned` and `run.revived` journal log records whose `lotan.journal.data.cross_family` is false, per `lotan.journal.data.provider`, over the selected range, so an operator sees how often reviewers ran on their pane's own family because the other family was halted or not logged in.

#### Scenario: A fallback is counted

- **WHEN** a Build pane spawned on anthropic with `cross_family` false in the selected range
- **THEN** the panel shows a count of at least one for provider `anthropic`

### Requirement: Research fallbacks are labelled research

The fleet dashboard panel `Same-family review spawns (cross_family=false)` SHALL count `run.spawned` and `run.revived` records with `lotan.journal.data.cross_family` false from Build and Research panes, grouped by `lotan.journal.data.provider`, and SHALL show a record with no provider (a scheduler-dispatched Research record) under the series label `research`. Its description SHALL cover Build and Research and SHALL give both causes of a false.

#### Scenario: The description names both causes

- **WHEN** an operator reads the panel's description
- **THEN** it covers Build and Research spawns and revives and says a false means the same-family swap was applied to the pane's run worktree or the pane's binding has no override table for the other family

#### Scenario: A Research fallback is labelled research

- **WHEN** a scheduler-dispatched Research pane is spawned or revived with `cross_family` false and no provider in the selected range
- **THEN** the panel shows a count of at least one for the series `research`
- **AND** no series in the panel has a blank label

#### Scenario: A Build fallback keeps its provider

- **WHEN** a Build pane is spawned on anthropic with `cross_family` false in the selected range
- **THEN** the panel shows that spawn under the series `anthropic`, not under `research`

### Requirement: Spawns by tier

The "Fleet" row SHALL show a panel counting `run.spawned` journal log records per `lotan.journal.data.tier` over the selected range, so an operator sees how the fleet's spawns spread across tiers. A `run.spawned` record without `tier` SHALL not be counted under any tier. The existing Fleet row panels SHALL keep their queries.

#### Scenario: Spawns are counted per tier

- **WHEN** two panes spawned with `tier` `frontier` and one with `tier` `balanced` in the selected range
- **THEN** the panel shows 2 for `frontier` and 1 for `balanced`

#### Scenario: Untiered spawns are not attributed

- **WHEN** a pane spawned with no `tier` in the selected range
- **THEN** the panel attributes that spawn to no tier

### Requirement: Drain variable

The fleet dashboard SHALL offer a `$drain` template variable over the `lotan_drain_epic` label, multi-select, whose All value also matches runs that carry no drain label, and every panel that filtered or grouped by fleet domain SHALL filter by `$drain` and group by `lotan_drain_epic`. No dashboard panel, alert rule or notification template SHALL read `lotan_domain` or `lotan.domain`; alert and notification text names the run's drain epic when it has one.

#### Scenario: Filtering by a drain

- **WHEN** an operator selects drain `tevel-e1`
- **THEN** the stuck-now table and the run panels show only runs carrying `lotan_drain_epic="tevel-e1"`

#### Scenario: A run outside any drain under All

- **WHEN** `$drain` is All and an active run carries no drain label
- **THEN** that run is still listed

### Requirement: Lotan DevOps and Velocity SLOs Grafana dashboard

There SHALL be one authoritative, visualization-only Grafana dashboard titled `"Lotan DevOps & Velocity SLOs"` (`uid: lotan-devops-slo`, folder `"Lotan"`), managed as `grafana_dashboard.lotan_devops_slo` (`overwrite = true`, no `ignore_changes`) from `dashboards/lotan/devops-slo.json` in `tevel`'s Grafana Terraform stack. It SHALL query only `grafanacloud-prom` using `lotan/observability` names (`$repo`, `$workflow`), define zero alert rules, and show five ordered rows.

#### Scenario: Dashboard displays all five DevOps SLO rows from `lotan/observability` metrics

- **WHEN** an operator opens dashboard `lotan-devops-slo` in folder `"Lotan"` and selects a repository in `$repo`
- **THEN** `"SLO Compliance & Error Budgets"` shows compliance ratio and error budget remaining by `lotan_devops_slo_kind`
- **AND** `"CI Pipeline & Queue Latency"` separates CI execution p50/p90 from runner queue wait p90 alongside SLO target overlays and cache hit ratio
- **AND** `"Test Suite & Flake Waste"` shows suite p90, flake rate, rerun rate, and rolling 7-day wasted minutes
- **AND** `"Change-Point Regressions & Self-Healing"` shows open regressions, regression detections, self-healing wakes, and open `devops-velocity` beads
- **AND** `"Factory Delivery Velocity"` shows `ci_merge_wait` p90, build wall-clock p90, and retry/exhaustion waste ratio

#### Scenario: Dashboard defines no duplicate Grafana alert rules and stays authoritative in Terraform

- **WHEN** the Grafana Terraform stack in `tevel` is applied with `dashboards/lotan/devops-slo.json`
- **THEN** `grafana_dashboard.lotan_devops_slo` creates or updates `lotan-devops-slo` cleanly with a zero-diff follow-up plan, and no duplicate Grafana alert rules are provisioned for DevOps SLO breaches
