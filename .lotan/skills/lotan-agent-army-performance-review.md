---
name: lotan-agent-army-performance-review
description: Evaluates Lotan monitoring personas, supervisor flows, alerting hygiene, and operator response load against declared intent over a review window, read-only. Not for live incident triage, draining beads, changing config, or editing code.
disable-model-invocation: true
---

# Agent Army Performance Review — read-only monitoring & operator-load audit

<when-to-use>

Use on an opt-in **weekly (every 7 days)** or **post-minor-release** cadence
(or whenever an operator requests a periodic or post-rollout self-evaluation)
of Lotan's monitoring personas (`devops`, `qa` / `defects`, `sre` / `watcher`,
`alerts`, `security`, and core supervisor flows `closeout`, `unblock`,
`renovate`, `deploy`, `vault`, `host_hygiene`), their effectiveness against
declared intent, operator action load and response latency, or alerting
hygiene. Operators opt in to automated reminders via the local
`[supervisor.plugins.performance_review]` custom plugin or host timer; the
review itself is always read-only and recommendations-only.

Do not use for live alert triage (`lotan-supervisor-alerts`), draining or
unblocking beads (`lotan-drain`), pre-PR code review (`lotan-hygiene-review`),
or modifying configuration, beads, or code.

</when-to-use>

<inputs>

- Review window (default: last 7 days, or the window requested by the operator).
- Target hub repositories (from `lotan supervisor repos --json`, or those named
  by the operator).
- Read-only CLI and state surfaces when present:
  - `lotan --version`, `lotan supervisor plugins --json`, `lotan supervisor
    repos --json`, and `git log` (for recent feature merges vs. deployed
    version).
  - Hub flow status: `lotan devops status --hub-repo <R> --window 14d --json`,
    `lotan defect list --hub-repo <R> --json`, `lotan security status --hub-repo
    <R> --json`, and (when deployed) `lotan watcher incidents --hub-repo <R>
    --json`.
  - Monitoring beads (both `--status open` and `--status closed`):
    `lotan supervisor bead list --hub-repo <R> --status <open|closed> --label
    <L> --limit 200 --json`.
  - Operator load & escalations: `lotan supervisor audit --since <RFC3339>
    --limit 1000 --json` (unpaginated newest-first, `1..1000` ceiling),
    `lotan supervisor escalation list --disposition all --json` (open
    escalations only: `needs_decision`, `triaging`, `parked`, `answered`), and
    `~/.lotan/supervisor/runtime-state.json` (`recently_closed`, pruned to 24h
    and at most 32 entries) when readable.
  - Optional read-only alert-source samples (e.g., Discord `#alerts-*` via MCP
    or Grafana) to verify recall and noise.

</inputs>

<workflow>

Strictly read-only: query live state, compute metrics, and report findings.
Never mutate beads, drains, escalations, approvals, configs, or repository
files.

1. **Verify deployment-vs-code parity before scoring any persona.**
   Compare the running `lotan --version` (and deployed hub image/config when
   available) plus `lotan supervisor plugins --json` against recent merges in
   `git log` for each monitoring persona in scope. Classify every persona into
   one of three buckets before grading:
   - **Not yet released / deployed:** recently merged or awaiting release/rollout
     on the running version. Report its merge/release status explicitly, mark
     its grade `n/a`, and **do not evaluate** it.
   - **Shipped but un-enabled (`ship-to-enablement gap`):** code has shipped,
     but the flow is disabled on the hub or host (`enabled: false`,
     `hasData: false` / `runs: 0`, or `HTTP 501` flow-not-enabled). Grade it
     clearly as un-enabled and note any open enablement epic/bead — never report
     an inactive flow as healthy or quiet.
   - **Active in production:** evaluate performance against declared intent
     using the evidence gathered below.

2. **Gather per-persona operational evidence across target repositories.**
   - Query hub status for each monitoring flow (`devops`, `defect`, `security`,
     and `watcher` if deployed). When a CLI command exits non-zero (such as
     `HTTP 501` for a disabled flow), record the exact error rather than
     skipping silently.
   - For QA, evaluate both halves separately: **pre-merge QA** (`qa-breaker` /
     `lotan-qa-verify` and epic acceptance gates, including remediation cap
     exhaustions and waiver rates) and **post-deploy escaped-defect QA**
     (`DefectsFlow` / `lotan defect list`).
   - Query **both open and closed** monitoring beads (`--status open` and
     `--status closed`) for exact-match labels `alert`, `devops-velocity`,
     `defect`, `security-cve`, `security-secret-leak`, `security-audit`,
     `qa-verify`, `incident`, `postmortem`, and `needs-human` (and manual
     `security` if used in the repo). Compute the autonomy ratio (autonomously
     handled vs. `needs-human`) and flag duplicate filings across source labels
     or resolved faults whose beads remain open.
   - When read-only access to raw alert channels is available, sample recent
     firing/resolved alerts to compare against filed beads and surface missed
     resolutions or self-inflicted alert storms.

3. **Measure operator action load and response latency.**
   - Query `lotan supervisor audit --since <RFC3339> --limit 1000 --json`. If
     exactly 1000 entries return, the window is truncated: narrow with
     `--hub-repo` / `--action` or state the effective covered time span as a
     lower bound.
   - Read open escalations from `lotan supervisor escalation list --disposition
     all --json` (open dispositions only) and closed escalations from
     `~/.lotan/supervisor/runtime-state.json` (`recently_closed`, bounded to
     the last 24 hours and at most 32 entries). Label closed-escalation counts
     and latencies with that 24h / 32-entry window; never present them as a
     full 7-day total.
   - Compute:
     - **Total operator (`admin`) actions** and actions/day, broken down by
       action type (`drain.add`, `approval.decide`, `question.answer`,
       `pr.merge`, waivers, unblocks).
     - **Approval rubber-stamp rate:** `approved / total` and breakdown by card
       prefix (e.g., release plumbing vs. deploy) to expose approval fatigue.
     - **Question autonomy ratio:** `supervisor` vs. `admin` answers.
     - **Escalation latency by flow:** closed count, median and min–max
       time-to-close (or time-to-answer), open count, oldest open age, and any
       `answered` escalation still sitting open unclosed.

4. **Audit alerting hygiene and severity calibration.**
   - Check `sev1` precision: flag transient self-resolving false-positive
     `sev1` escalations (such as short CI-in-progress timeouts) as well as
     critical storage, backup, or data-redundancy faults misclassified below
     `sev1` or parked indefinitely.
   - Identify concrete improvements: collapsing multi-step approval cards,
     splitting urgent live blockers from a batched maintenance digest,
     auto-reconciling resolved alerts and answered escalations, normalizing
     source fingerprints, and silencing self-inflicted worker noise.

5. **Evaluate the three mechanical tuning thresholds (recommendations only).**
   Apply these deterministic checks to the gathered evidence and mark each
   `triggered`, `clear`, or `n/a` (never apply any change during the review):
   - **Rubber-stamp card consolidation (`>= 10` approvals, `0%` rejections over
     14d):** check `approval.decide` audit entries (overall and per card
     prefix/flow). When a card class or flow records at least 10 approvals with
     0% rejections over the 14-day window (or the effective observed window if
     shorter or capped at 1000 entries — label the window honestly), flag it as
     a **rubber-stamp consolidation candidate** (e.g., collapse multi-step cards
     into a single gate or raise autonomy).
   - **Noisy `sev1` demotion (`> 50%` false-positive / self-resolving rate):**
     for each flow/kind that emitted `sev1` escalations (combining open
     escalations and `recently_closed`, labeled with the 24h / 32-entry bound),
     compute the share that were false positives or self-resolved without
     operator intervention. When that rate exceeds 50%, recommend **demoting
     that alert/wake class out of `sev1`** (e.g., to `sev2` or a batched
     digest).
   - **Dead-monitor detection (`> 7d` shipped with `0` data points):** for each
     monitoring persona/flow that is shipped in the running version (excluding
     `not yet released` personas, which stay `n/a`), compare its merge/ship
     date against observed telemetry (`hasData: false`, `runs: 0`, `HTTP 501`
     un-enabled, or 0 findings/beads). When shipped for more than 7 days with
     0 data points, flag it as a **dead monitor** and recommend either enabling
     it (citing any open enablement bead) or retiring it.

6. **Redact secrets and emit the report.**
   - Verify zero raw tokens, keys, passwords, or credential strings appear
     anywhere in the report; cite bead/escalation IDs and redacted summaries
     only.
   - Present prioritized, actionable follow-ups for the operator to approve
     separately — never execute them during the review.

</workflow>

<outputs>

Emit one structured, evidence-backed review report containing:

1. **Persona Scorecard** table: Persona | Status (`active`, `un-enabled`, or
   `not yet released`) | Grade (`A`–`F` or `n/a`) | Evidence vs. Intent.
2. **Per-Persona Findings:** concise factual breakdown per evaluated persona
   (explicitly skipping unreleased personas with their rollout status).
3. **Operator Action Load & Response Latency:** admin actions total and per day,
   approval decision breakdown and approval rate, question autonomy ratio, and
   a per-flow latency table (closed count, median, min–max, open count, oldest
   open).
4. **Alerting Hygiene, Mechanical Tuning Thresholds & Prioritized
   Recommendations:** concrete `sev1` calibration issues, noise/duplication
   findings, explicit status (`triggered` / `clear` / `n/a`) for all three
   mechanical tuning thresholds (rubber-stamp consolidation `>=10` approvals /
   `0%` rejections over 14d, noisy `sev1` demotion `>50%` false-positive /
   self-resolving, dead-monitor detection `>7d` shipped with `0` data points)
   with observed values and windows, and 3–5 prioritized next steps
   (recommendations only).

</outputs>

<stop-conditions>

- Strictly read-only: never edit or write repository files, cadence/reminder
  state files, or configs; never drain or remove beads, create/update/close
  beads, approve/reject cards, resolve/park escalations, or apply tuning
  threshold recommendations.
- Never evaluate a persona that has not yet been released or deployed; state
  its merge/version status and mark it `n/a`.
- Never swallow CLI or hub errors or fabricate missing metrics: relay exact
  errors (e.g., `HTTP 501`, unreachable hub, missing state file) and mark
  unavailable figures `n/a`.
- Never echo raw secret values, API tokens, or credentials found in audit logs,
  beads, or alert payloads.

</stop-conditions>
