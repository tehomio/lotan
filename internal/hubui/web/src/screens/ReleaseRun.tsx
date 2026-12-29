// The running release of a repository under release control, in its Releases
// tab: the run's state and attempt, what it waits for, the current attempt's
// steps (an operator step with its target and reported Terraform plan), the
// soak's signals against the pre-rollout baseline, the fleet's lagging and
// offline hosts, and the plan contents the approval covers. Data comes from
// GET release-runs (the newest live run, else the newest) and GET
// release-runs/{runId}, re-fetched on the repository's release-runs events
// (every step change and soak sample) and on a reconnect. Resume, retry,
// cancel and a waiting step's confirmation are admin-only on the hub and sit
// behind confirmation dialogs; a refusal stays in the dialog.
import { CircleCheck, CirclePause, Hourglass, Info, OctagonAlert, RotateCw, Server, TriangleAlert, Workflow } from "lucide-react";
import { useCallback, useEffect, useId, useState, type ReactNode } from "react";
import { api, ApiError } from "../api";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { releaseControl, ReleaseContents } from "../components/ReleaseContents";
import { useHub } from "../hub";
import { Ago, Button, cx, LoadError, useLoad, useNow } from "../ui";
import { Pill, type Tone } from "./Dependencies";
import { Banner, Meter, MUTED, Panel, shortSha, words } from "./releaseUi";
import type {
  FleetHost,
  FleetStatus,
  ReleaseRunRequest,
  ReleaseRunStepView,
  ReleaseRunView,
  ReleaseSoakBaseline,
  ReleaseSoakSignalState,
  ReleaseSoakState,
} from "../types";

/** How many runs the tab reads to find the running one. */
const RUN_LIMIT = 20;
/** The hub's cap on a resume, cancel or confirm note. */
const MAX_NOTE_BYTES = 1024;

const RUN_STATES: Record<string, { label: string; tone: Tone }> = {
  preparing: { label: "Preparing pull requests", tone: "accent" },
  merging: { label: "Merging", tone: "accent" },
  qualifying: { label: "Qualifying", tone: "accent" },
  awaiting_promotion: { label: "Awaiting promotion", tone: "warn" },
  releasing: { label: "Releasing", tone: "accent" },
  rolling_out: { label: "Rolling out", tone: "accent" },
  soaking: { label: "Soaking", tone: "accent" },
  updating_fleet: { label: "Updating the fleet", tone: "accent" },
  released: { label: "Released", tone: "ok" },
  rolling_back: { label: "Rolling back", tone: "danger" },
  fixing: { label: "Fixing", tone: "warn" },
  retrying: { label: "Retrying", tone: "warn" },
  needs_human: { label: "Needs a person", tone: "danger" },
  cancelled: { label: "Cancelled", tone: "neutral" },
};

/** Runs that no longer do anything. */
const DONE_RUN = new Set(["released", "cancelled"]);

const STEP_LABELS: Record<string, string> = {
  prepare: "Prepare pull requests",
  merge: "Merge planned pull requests",
  main_ci: "main CI green",
  qualification: "Qualification",
  promote: "Promotion approval",
  release: "Release PR, tag and assets",
  rollout: "Rollout",
  operator: "Operator step",
  soak: "Soak",
  fleet: "Fleet update",
  rollback: "Rollback",
  fix: "Fix the failed attempt",
  ci_rerun: "Rerun failed CI jobs",
};

const STEP_TONES: Record<string, Tone> = {
  pending: "neutral",
  dispatched: "accent",
  running: "accent",
  waiting: "warn",
  succeeded: "ok",
  failed: "danger",
  skipped: "neutral",
  cancelled: "neutral",
};

const SOAK_OUTCOMES: Record<string, { label: string; tone: Tone }> = {
  soaking: { label: "Soaking", tone: "accent" },
  healthy: { label: "Healthy", tone: "ok" },
  failed: { label: "Failed", tone: "danger" },
  escalate: { label: "Escalated", tone: "danger" },
};

const SIGNALS: { key: string; label: string }[] = [
  { key: "service_health", label: "Service health" },
  { key: "restarts", label: "Restarts" },
  { key: "server_log", label: "Server log" },
  { key: "workers_supervisors", label: "Workers and supervisors" },
  { key: "drains", label: "Drains" },
  { key: "stuck_work", label: "Stuck work" },
  { key: "alerts", label: "Alerts" },
  { key: "probes", label: "Probes" },
];

const SIGNAL_STATUS: Record<string, { label: string; tone: Tone }> = {
  ok: { label: "ok", tone: "ok" },
  borderline: { label: "borderline", tone: "warn" },
  failed: { label: "failed", tone: "danger" },
  // Missing data is never a pass.
  missing: { label: "no data", tone: "warn" },
};

const H3 = "m-0 text-[0.8125rem] font-semibold";

const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

/** "45m" or "2h 5m" for a span in milliseconds. */
function span(ms: number): string {
  const m = Math.max(0, Math.round(ms / 60_000));
  if (m < 60) return `${m}m`;
  return m % 60 ? `${Math.floor(m / 60)}h ${m % 60}m` : `${Math.floor(m / 60)}h`;
}

const time = (iso: string | undefined) => {
  const t = iso ? Date.parse(iso) : NaN;
  return Number.isNaN(t) || t <= 0 ? null : t;
};

/** The run the tab shows: the newest one still in progress, else the newest. */
export function currentRun(runs: readonly ReleaseRunView[]): ReleaseRunView | undefined {
  return runs.find((r) => !DONE_RUN.has(r.state)) ?? runs[0];
}

/** The fixed rule of a soak signal judged without a baseline (design §8). */
const SIGNAL_RULES: Record<string, string> = {
  service_health: "Fails on 2 failed probes in a row.",
  restarts: "Fails if the hub starts again after the verified rollout.",
  drains: "Fails if a repository with workable beads closes none for the whole soak.",
  probes: "Fails when a configured URL or workflow probe fails.",
};

/** What a soak signal is judged against: its baseline in words, else its fixed rule. */
function judgedAgainst(signal: string, b: ReleaseSoakBaseline): string {
  if (SIGNAL_RULES[signal]) return SIGNAL_RULES[signal];
  const text = baselineText(signal, b);
  return text ? `Baseline: ${text}` : "Baseline: not recorded";
}

/** The baseline a soak signal is judged against, in words, or "" when the signal has none. */
function baselineText(signal: string, b: ReleaseSoakBaseline): string {
  if (!b.startedAt && !b.samples) return "";
  switch (signal) {
    case "server_log":
      return `${(b.logWarnErrorPerMin ?? 0).toFixed(1)} WARN/ERROR lines a minute`;
    case "workers_supervisors":
      return `${plural(b.liveClients?.length ?? 0, "live worker or supervisor", "live workers and supervisors")}`;
    case "stuck_work": {
      const w = b.stuckWork;
      return w
        ? `${w.stalled} stalled, ${w.exhausted} exhausted, ${w.overdue} overdue, ${w.overdueAcceptance} overdue acceptance`
        : "";
    }
    case "alerts":
      return plural(b.activeAlertIds?.length ?? 0, "active alert");
    default:
      return "";
  }
}

// ---------------------------------------------------------------------------
// Actions (admin only on the hub)

function RunActions({ hubRepoId, run, onDone }: { hubRepoId: string; run: ReleaseRunView; onDone: () => void }) {
  const { connected } = useHub();
  if (DONE_RUN.has(run.state)) return null;
  const needsHuman = run.state === "needs_human";
  return (
    <>
      {needsHuman && (
        <>
          <ConfirmDialog
            trigger={
              <Button variant="primary" size="sm" disabled={!connected}>
                Resume
              </Button>
            }
            title={`Resume ${run.runId}?`}
            tone="primary"
            confirmLabel="Resume run"
            reasonLabel="Note"
            maxReasonBytes={MAX_NOTE_BYTES}
            description="Admin only. The run continues at the step it stopped on; the hub looks up the outside state again first."
            onConfirm={async (note) => {
              await api.resumeReleaseRun(hubRepoId, run.runId, false, note);
              onDone();
            }}
          />
          <ConfirmDialog
            trigger={
              <Button size="sm" disabled={!connected}>
                Retry
              </Button>
            }
            title={`Start attempt ${run.attempt + 1} of ${run.runId}?`}
            tone="primary"
            confirmLabel="Start next attempt"
            reasonLabel="Note"
            maxReasonBytes={MAX_NOTE_BYTES}
            description="Admin only. A new attempt runs every gate, the qualification and the soak again from the merge step."
            onConfirm={async (note) => {
              await api.resumeReleaseRun(hubRepoId, run.runId, true, note);
              onDone();
            }}
          />
        </>
      )}
      <ConfirmDialog
        trigger={
          <Button size="sm" disabled={!connected}>
            Cancel run
          </Button>
        }
        title={`Cancel ${run.runId}?`}
        confirmLabel="Cancel release run"
        reasonLabel="Reason"
        maxReasonBytes={MAX_NOTE_BYTES}
        description="Admin only. The run ends where it is: nothing already merged, released or rolled out is undone."
        onConfirm={async (reason) => {
          await api.cancelReleaseRun(hubRepoId, run.runId, reason);
          onDone();
        }}
      />
    </>
  );
}

function ConfirmStep({ hubRepoId, run, step, onDone }: { hubRepoId: string; run: ReleaseRunView; step: ReleaseRunStepView; onDone: () => void }) {
  const { connected } = useHub();
  const what = step.detail.target || STEP_LABELS[step.kind] || words(step.kind);
  return (
    <ConfirmDialog
      trigger={
        <Button size="sm" variant="primary" disabled={!connected} aria-label={`Confirm ${what} ran`}>
          Confirm
        </Button>
      }
      title={`Confirm ${what} ran?`}
      tone="primary"
      confirmLabel="Confirm step"
      reasonLabel="Note"
      maxReasonBytes={MAX_NOTE_BYTES}
      description={
        <p className="m-0">
          Admin only. The target has no configured workflow, so a person runs it. Confirm only after it finished: the run then
          continues with the next step.
        </p>
      }
      onConfirm={async (note) => {
        await api.confirmReleaseStep(hubRepoId, run.runId, step.stepId, note);
        onDone();
      }}
    />
  );
}

// ---------------------------------------------------------------------------
// Pieces

function RunStatePill({ state }: { state: string }) {
  const s = RUN_STATES[state] ?? { label: words(state || "unknown"), tone: "neutral" as Tone };
  return (
    <Pill tone={s.tone}>
      <span className="sr-only">Run state: </span>
      {s.label}
    </Pill>
  );
}

const REQUEST_TITLES: Record<string, string> = {
  decision: "A person decides: resume, retry or cancel",
  confirm: "Waiting for a person to run an operator step",
  review: "Waiting for the supervisor's combined-change review",
  diagnosis: "Waiting for the supervisor's diagnosis",
};

function OpenRequest({ req }: { req: ReleaseRunRequest }) {
  const human = req.kind === "decision" || req.kind === "confirm";
  return (
    <Banner
      tone={req.kind === "decision" ? "danger" : human ? "warn" : "neutral"}
      icon={human ? TriangleAlert : Hourglass}
      title={
        <>
          {REQUEST_TITLES[req.kind] ?? words(req.kind)}
          {req.pr ? ` of #${req.pr}` : ""}
          {req.headSha ? ` at ${shortSha(req.headSha)}` : ""}
        </>
      }
    >
      {(req.summary || req.since) && (
        <span>
          {req.summary}
          {req.since && (
            <span className="text-muted">
              {req.summary ? " · " : ""}since <Ago iso={req.since} />
            </span>
          )}
        </span>
      )}
    </Banner>
  );
}

function StepFacts({ step }: { step: ReleaseRunStepView }) {
  const d = step.detail;
  const facts: ReactNode[] = [];
  if (d.target) facts.push(<span key="target">target <code className="font-mono text-fg">{d.target}</code></span>);
  if (step.targetRepo && step.targetRepo !== d.rollout_repo) facts.push(<span key="repo" className="font-mono break-all">{step.targetRepo}</span>);
  if (d.tag || d.version) facts.push(<span key="tag" className="font-mono text-fg">{d.tag || d.version}</span>);
  if (d.release_pr) facts.push(<span key="rpr">release PR #{d.release_pr}</span>);
  if (d.rollout_pr) facts.push(<span key="ro">rollout {d.rollout_repo ? `${d.rollout_repo}#` : "#"}{d.rollout_pr}</span>);
  if (Array.isArray(d.fix_prs) && d.fix_prs.length > 0) facts.push(<span key="fix">fix PRs {d.fix_prs.map((n) => `#${n}`).join(", ")}</span>);
  if (step.externalRef) facts.push(<span key="ref" className="font-mono break-all">{step.externalRef}</span>);
  facts.push(
    <span key="at">
      updated <Ago iso={step.updatedAt} />
    </span>,
  );
  return <p className="m-0 flex flex-wrap gap-x-2 gap-y-0.5 text-xs text-muted">{facts}</p>;
}

function StepPlan({ step }: { step: ReleaseRunStepView }) {
  const p = step.detail.plan;
  if (!p || typeof p !== "object") return null;
  const destroy = Number(p.destroy) || 0;
  return (
    <p className={cx("m-0 text-xs", destroy > 0 ? "font-medium text-danger" : "text-muted")}>
      Terraform plan: {Number(p.add) || 0} to add, {Number(p.change) || 0} to change, {destroy} to destroy
      {Array.isArray(p.addresses) && p.addresses.length > 0 && (
        <span className="font-normal text-muted"> ({plural(p.addresses.length, "address", "addresses")})</span>
      )}
    </p>
  );
}

function Steps({ hubRepoId, run, onChanged }: { hubRepoId: string; run: ReleaseRunView; onChanged: () => void }) {
  const id = useId();
  const steps = [...(run.steps ?? [])].sort((a, b) => (a.seq <= 0 ? 1 : 0) - (b.seq <= 0 ? 1 : 0) || a.seq - b.seq);
  return (
    <div className="min-w-0">
      <h3 id={id} className={H3}>
        Steps of attempt {run.attempt}
      </h3>
      {steps.length === 0 ? (
        <p className={cx(MUTED, "mt-1")}>No step has started yet.</p>
      ) : (
        <ol aria-labelledby={id} className="m-0 mt-1.5 flex list-none flex-col gap-0 p-0">
          {steps.map((s, i) => {
            const tone = STEP_TONES[s.status] ?? "neutral";
            return (
              <li key={s.stepId} className={cx("flex min-w-0 flex-col gap-0.5 border-line py-2", i > 0 && "border-t")}>
                <p className="m-0 flex flex-wrap items-center gap-x-2 gap-y-1 text-[0.8125rem]">
                  <span
                    aria-hidden="true"
                    className={cx(
                      "flex size-5 shrink-0 items-center justify-center rounded-full border text-[0.6875rem] font-semibold tabular-nums",
                      tone === "ok"
                        ? "border-ok bg-ok-tint text-ok"
                        : tone === "danger"
                          ? "border-danger bg-danger-tint text-danger"
                          : tone === "accent"
                            ? "border-accent bg-accent-tint text-accent"
                            : tone === "warn"
                              ? "border-warn bg-warn-tint text-warn"
                              : "border-line-strong text-muted",
                    )}
                  >
                    {s.seq > 0 ? s.seq : s.kind === "ci_rerun" ? <RotateCw aria-hidden="true" className="size-3" /> : "·"}
                  </span>
                  <span className="font-medium">{STEP_LABELS[s.kind] ?? words(s.kind)}</span>
                  <Pill tone={tone}>
                    <span className="sr-only">Status: </span>
                    {words(s.status)}
                  </Pill>
                </p>
                <div className="flex min-w-0 flex-col gap-0.5 pl-7">
                  <StepFacts step={s} />
                  <StepPlan step={s} />
                  {s.detail.result?.summary && <p className="m-0 text-xs break-words text-fg">{s.detail.result.summary}</p>}
                  {s.detail.waiting && <p className="m-0 text-xs break-words text-fg">{s.detail.waiting}</p>}
                  {s.detail.failure && <p className="m-0 text-xs break-words text-danger">{s.detail.failure}</p>}
                  {s.status === "waiting" && (
                    <div className="mt-1">
                      <ConfirmStep hubRepoId={hubRepoId} run={run} step={s} onDone={onChanged} />
                    </div>
                  )}
                </div>
              </li>
            );
          })}
        </ol>
      )}
    </div>
  );
}

function SignalRow({ label, state, against }: { label: string; state: ReleaseSoakSignalState; against: string }) {
  const st = SIGNAL_STATUS[state.status] ?? { label: words(state.status || "unknown"), tone: "neutral" as Tone };
  return (
    <li className="[display:grid] grid-cols-[minmax(0,1fr)_auto] items-start gap-x-3 gap-y-0.5 py-1.5">
      <span className="text-[0.8125rem] font-medium">{label}</span>
      <Pill tone={st.tone}>{st.label}</Pill>
      <span className="col-span-2 text-xs break-words text-muted">
        {against}
        {state.detail && <span className="text-fg"> · {state.detail}</span>}
        {state.status === "missing" && state.unreadableSince && (
          <>
            {" "}
            · unreadable since <Ago iso={state.unreadableSince} />
          </>
        )}
      </span>
    </li>
  );
}

function Soak({ soak, baseline }: { soak: ReleaseSoakState; baseline: ReleaseSoakBaseline }) {
  const id = useId();
  const signalsId = useId();
  const now = useNow();
  const start = time(soak.startedAt);
  const end = time(soak.endAt);
  const hasBaseline = Boolean(time(baseline.startedAt) || baseline.samples);
  if (!start) {
    return (
      <div className="min-w-0">
        <h3 id={id} className={H3}>
          Soak
        </h3>
        <p className={cx(MUTED, "mt-1")}>
          {hasBaseline
            ? `Baseline recorded over ${baseline.windowMinutes ?? 0} minutes (${plural(baseline.samples ?? 0, "sample")}). The soak starts once the rollout is verified.`
            : "The hub records a 60-minute baseline before the rollout; the soak starts once the rollout is verified."}
        </p>
      </div>
    );
  }
  const outcome = SOAK_OUTCOMES[soak.outcome ?? "soaking"] ?? { label: words(soak.outcome ?? ""), tone: "neutral" as Tone };
  const total = end ? Math.max(0, end - start) : 0;
  const elapsed = Math.min(Math.max(0, now - start), total || Infinity);
  const active = (soak.outcome ?? "soaking") === "soaking";
  const signals = SIGNALS.flatMap(({ key, label }) => {
    const st = soak.signals?.[key];
    return st ? [{ key, label, st }] : [];
  });
  const extensions = soak.extensions ?? [];
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <h3 id={id} className={cx(H3, "flex flex-wrap items-center gap-2")}>
        Soak
        <Pill tone={outcome.tone}>
          <span className="sr-only">Soak: </span>
          {outcome.label}
        </Pill>
      </h3>
      <div className="flex items-center gap-2 text-xs text-muted">
        <Meter
          label="Soak elapsed"
          value={elapsed}
          max={total}
          valueText={`${span(elapsed)} of ${span(total)}${active && end ? `, ends in ${span(end - now)}` : ""}`}
          tone={outcome.tone === "neutral" ? "accent" : outcome.tone}
        />
        <span className="shrink-0 tabular-nums">
          {span(elapsed)} / {span(total)}
        </span>
      </div>
      <p className="m-0 flex flex-wrap gap-x-3 gap-y-0.5 text-xs text-muted">
        <span>planned {soak.plannedMinutes ?? 0} min</span>
        <span>{plural(soak.sampleCount ?? 0, "sample")}</span>
        {soak.lastSampleAt && (
          <span>
            last sample <Ago iso={soak.lastSampleAt} />
          </span>
        )}
        {soak.maxEndAt && end && time(soak.maxEndAt)! > end && <span>may extend to {span(time(soak.maxEndAt)! - start)}</span>}
      </p>
      {soak.reason && (
        <p className={cx("m-0 text-xs break-words", outcome.tone === "danger" ? "text-danger" : "text-fg")}>
          {soak.failedSignal && <span className="font-medium">{words(soak.failedSignal)}: </span>}
          {soak.reason}
        </p>
      )}
      <p id={signalsId} className="m-0 mt-1 text-xs font-semibold text-fg">
        Signals against the baseline
        {hasBaseline && (
          <span className="font-normal text-muted">
            {" "}
            ({baseline.windowMinutes ?? 0}-minute baseline, {plural(baseline.samples ?? 0, "sample")})
          </span>
        )}
      </p>
      {signals.length === 0 ? (
        <p className={MUTED}>No signal has been sampled yet.</p>
      ) : (
        <ul aria-labelledby={signalsId} className="m-0 list-none divide-y divide-line p-0">
          {signals.map((s) => (
            <SignalRow key={s.key} label={s.label} state={s.st} against={judgedAgainst(s.key, baseline)} />
          ))}
        </ul>
      )}
      {extensions.length > 0 && (
        <ul aria-label="Soak extensions" className="m-0 flex list-none flex-col gap-0.5 p-0 text-xs text-muted">
          {extensions.map((x, i) => (
            <li key={`${i}:${x.at}`} className="break-words">
              Extended by {span((Number(x.by) || 0) / 1e6)}
              {x.actor && ` by ${x.actor}`}
              {x.reason && `: ${x.reason}`}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

function HostList({ label, hosts }: { label: string; hosts: FleetHost[] }) {
  return (
    <ul aria-label={label} className="m-0 flex list-none flex-wrap gap-1.5 p-0">
      {hosts.map((h) => (
        <li key={h.host} className="rounded-md border border-line bg-inset px-1.5 text-xs">
          <span className="font-mono break-all text-fg">{h.host}</span>
          {h.versions.length > 0 && <span className="text-muted"> on {h.versions.join(", ")}</span>}
        </li>
      ))}
    </ul>
  );
}

function Fleet({ fleet }: { fleet: FleetStatus[] }) {
  const id = useId();
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <h3 id={id} className={H3}>
        Fleet
      </h3>
      <ul aria-labelledby={id} className="m-0 flex list-none flex-col gap-2 p-0">
        {fleet.map((g) => {
          const lagging = g.lagging ?? [];
          const offline = g.offline ?? [];
          return (
            <li key={g.group} className="flex min-w-0 flex-col gap-1 text-xs">
              <p className="m-0 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-[0.8125rem]">
                <Server aria-hidden="true" className="size-3.5 text-muted" />
                <span className="font-medium">
                  Host group <span className="font-mono">{g.group}</span>
                </span>
                {g.target ? (
                  <span className="text-muted">
                    target <span className="font-mono text-fg">{g.target.version}</span>
                    {g.target.direction === "rollback" ? " (rollback)" : ""}
                    {g.target.early ? " (early)" : ""}, generation {g.target.generation}
                  </span>
                ) : (
                  <span className="text-muted">no target published</span>
                )}
              </p>
              <p className="m-0 text-muted">
                {(g.onTarget ?? []).length} on target · {lagging.length} lagging · {offline.length} offline
              </p>
              {lagging.length > 0 ? (
                <>
                  <p className="m-0 font-medium text-warn">Lagging hosts (live, not yet on the target)</p>
                  <HostList label={`Lagging hosts in ${g.group}`} hosts={lagging} />
                </>
              ) : (
                g.target && (
                  <p className="m-0 flex items-center gap-1 text-ok">
                    <CircleCheck aria-hidden="true" className="size-3.5" />
                    Every live host runs the target.
                  </p>
                )
              )}
              {offline.length > 0 && (
                <>
                  <p className="m-0 text-muted">Offline hosts (they update when they return and never block)</p>
                  <HostList label={`Offline hosts in ${g.group}`} hosts={offline} />
                </>
              )}
            </li>
          );
        })}
      </ul>
    </div>
  );
}

// ---------------------------------------------------------------------------
// The panel

/** The running release: GET release-runs then the chosen run, re-fetched on release-runs events and on a reconnect. */
function useReleaseRun(hubRepoId: string) {
  const { releaseRunsVersion, reconnectVersion } = useHub();
  const version = releaseRunsVersion[hubRepoId] ?? 0;
  const [run, setRun] = useState<ReleaseRunView | "none" | null>(null);
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          const list = await api.releaseRuns(hubRepoId, { limit: RUN_LIMIT }, signal);
          const pick = currentRun(list.runs ?? []);
          if (!pick) {
            if (!signal.aborted) setRun("none");
            return;
          }
          const detail = await api.releaseRun(hubRepoId, pick.runId, signal);
          if (!signal.aborted) setRun(detail);
        } catch (err) {
          // A hub without release control has no such route; a run removed
          // between the two reads shows on the next event.
          if (err instanceof ApiError && err.status === 404 && err.code !== "repo-not-found") {
            if (!signal.aborted) setRun("none");
            return;
          }
          throw err;
        }
      },
      [hubRepoId],
    ),
  );
  useEffect(() => {
    if (hubRepoId) void reload();
  }, [hubRepoId, reload, version, reconnectVersion]);
  return { run, error, loading, reload };
}

export function ReleaseRunPanel({ hubRepoId }: { hubRepoId: string }) {
  const { run, error, loading, reload } = useReleaseRun(hubRepoId);
  const headingId = useId();
  const contentsId = useId();
  const refresh = () => void reload();
  const loadError = (
    <LoadError error={error && `Release run: ${error}`} what="the release run" onRetry={refresh} busy={loading} className="px-4 py-3" />
  );
  if (run === null) {
    return error ? <section aria-label="Release run" className="rounded-xl border border-line bg-panel">{loadError}</section> : null;
  }
  if (run === "none") return null;
  const control = releaseControl(run.control);
  const requests = run.openRequests ?? [];
  const soak = run.soak ?? {};
  const baseline = run.baseline ?? {};
  const fleet = run.fleet ?? [];
  return (
    <Panel
      title={`Release run ${run.runId}`}
      icon={Workflow}
      headingId={headingId}
      badges={
        <>
          <RunStatePill state={run.state} />
          <Pill tone={run.attempt > 1 ? "warn" : "neutral"}>Attempt {run.attempt}</Pill>
        </>
      }
      description={
        <span className="flex flex-wrap gap-x-3 gap-y-0.5">
          <span>
            plan <span className="font-mono text-fg">{run.planId}</span>
          </span>
          <span>
            {run.controlDigest ? (
              <>
                approved contents <code title={run.controlDigest} className="font-mono text-fg">{run.controlDigest.slice(0, 12)}</code>
              </>
            ) : (
              "contents not approved yet"
            )}
          </span>
          <span>
            started <Ago iso={run.createdAt} />
          </span>
          <span>
            updated <Ago iso={run.updatedAt} />
          </span>
        </span>
      }
      actions={<RunActions hubRepoId={hubRepoId} run={run} onDone={refresh} />}
    >
      {loadError}
      <div className="flex flex-col gap-3 px-4 py-3">
        {requests.map((r, i) => (
          <OpenRequest key={`${i}:${r.kind}:${r.stepId ?? ""}:${r.pr ?? ""}`} req={r} />
        ))}
        {run.state === "rolling_back" && requests.length === 0 && (
          <Banner tone="danger" icon={OctagonAlert} title="Rolling back">
            The rollout failed; the hub reverts it in one pull request.
          </Banner>
        )}
        {run.state === "cancelled" && (
          <Banner tone="neutral" icon={CirclePause} title="This run was cancelled" />
        )}
        <div className="[display:grid] grid-cols-1 gap-4 lg:grid-cols-2">
          <Steps hubRepoId={hubRepoId} run={run} onChanged={refresh} />
          <div className="flex min-w-0 flex-col gap-4">
            <Soak soak={soak} baseline={baseline} />
            {fleet.length > 0 && <Fleet fleet={fleet} />}
          </div>
        </div>
        <section aria-labelledby={contentsId} className="flex min-w-0 flex-col gap-1.5 border-t border-line pt-3">
          <h3 id={contentsId} className={H3}>
            Release contents
          </h3>
          {control ? (
            <ReleaseContents control={control} subject="The approval" className="text-[0.8125rem]" />
          ) : (
            <p className={cx(MUTED, "flex items-start gap-1.5")}>
              <Info aria-hidden="true" className="mt-0.5 size-3.5 shrink-0" />
              <span>The supervisor has not proposed the plan contents yet.</span>
            </p>
          )}
        </section>
      </div>
    </Panel>
  );
}
