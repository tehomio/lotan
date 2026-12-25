// Deploy approval tiers and CI-brokered deploy job status, read from routes
// the hub already serves: the deploy.exec audit rows (GET /api/v1/audit) and
// one job at a time (GET /api/v1/repos/{id}/deploy-jobs/{jobId}).
//
// - The approval tier of a deploy card: a never_blanket adapter (or a
//   never_unattended deploy bead) needs a per-run admin approval that a
//   blanket deploy authorization never waives; every other card is routine
//   and blanket-eligible. A card's details may say so (neverBlanket);
//   otherwise the hub's refusal of that card's deploy, audited as deploy.exec
//   with the card's approvalId, cites "never_blanket: requires per-run
//   RoleAdmin approval" (or never_unattended). Nothing is claimed without
//   that evidence.
// - CI deploy jobs: a github_workflow adapter's deploy dispatches a workflow
//   and audits deploy.exec with the jobId; the panel resolves each recent job
//   and follows it (polling while one is dispatched or running).
import { Ban, CircleCheck, Clock, ExternalLink, Hourglass, Play, RotateCw, ShieldAlert, ShieldCheck, TriangleAlert, Workflow } from "lucide-react";
import { useCallback, useEffect, useId, useState, type ReactNode } from "react";
import { api, ApiError, errorText } from "../api";
import { useHub } from "../hub";
import { Ago, Button, cx, LoadError, useLoad, useNow } from "../ui";
import type { AuditEntry, DeployJobView } from "../types";

/** The audit action of every deploy (run, dispatch or refusal). */
export const DEPLOY_AUDIT_ACTION = "deploy.exec";

/** A deploy's approval tier: a per-run floor, or routine (blanket-eligible). */
export type DeployFloor = "never_blanket" | "never_unattended" | "routine";

const FLOOR_RE = /\b(never_blanket|never_unattended): requires per-run RoleAdmin approval/;
const APPROVAL_REQUIRED = "deploy requires an approved approval";

/** A JSON value as an object, or null. */
export function jsonObject(v: unknown): Record<string, unknown> | null {
  if (typeof v === "string") {
    try {
      v = JSON.parse(v);
    } catch {
      return null;
    }
  }
  return typeof v === "object" && v !== null && !Array.isArray(v) ? (v as Record<string, unknown>) : null;
}

const str = (v: unknown) => (typeof v === "string" ? v : "");

/** A hub approval id names its card before any "~" republish suffix. */
const cardOf = (approvalId: string) => approvalId.split("~", 1)[0];

/**
 * The approval tier of the deploy card approvalId: what its details say, else
 * what the hub's audited refusal of its deploy cites; null when unknown.
 */
export function deployFloor(approvalId: string, details: unknown, entries: readonly AuditEntry[] | null): DeployFloor | null {
  const d = jsonObject(details);
  if (d?.neverBlanket === true || d?.never_blanket === true) return "never_blanket";
  if (d?.neverUnattended === true || d?.never_unattended === true) return "never_unattended";
  if (!approvalId || !entries) return null;
  const card = cardOf(approvalId);
  let routine = false;
  for (const e of entries) {
    if (e.action !== DEPLOY_AUDIT_ACTION) continue;
    const id = str(jsonObject(e.detail)?.approvalId);
    if (!id || cardOf(id) !== card) continue;
    const m = FLOOR_RE.exec(e.reason);
    if (m) return m[1] as DeployFloor;
    if (e.reason.includes(APPROVAL_REQUIRED)) routine = true;
  }
  return routine ? "routine" : null;
}

/**
 * The deploy.exec audit rows (newest first) of one hub repository, or of every
 * repository the caller may read when hubRepoId is empty; loaded only while
 * enabled and re-fetched on approvals, deploy-auth and reconnect events. A
 * hub that refuses or lacks the audit log (403, 404, 501) reads as no rows.
 */
export function useDeployAudit(hubRepoId: string, enabled = true) {
  const { approvalsVersion, deployAuthVersion, reconnectVersion } = useHub();
  const [entries, setEntries] = useState<AuditEntry[] | null>(null);
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        try {
          const list = await api.audit({ hubRepoId, action: DEPLOY_AUDIT_ACTION, limit: 200 }, signal);
          setEntries(list.entries ?? []);
        } catch (err) {
          if (err instanceof ApiError && [403, 404, 501].includes(err.status)) {
            setEntries([]);
            return;
          }
          throw err;
        }
      },
      [hubRepoId],
    ),
  );
  useEffect(() => {
    if (enabled) void reload();
  }, [enabled, reload, approvalsVersion, deployAuthVersion, reconnectVersion]);
  return { entries, error, loading, reload };
}

const PILL =
  "inline-flex shrink-0 items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap";

/**
 * A deploy's approval tier as a badge: the never_blanket (or
 * never_unattended) floor is solid danger with a shield icon and its name, so
 * it reads without color; a routine deploy is a quiet blanket-eligible pill.
 */
export function DeployTierBadge({ floor }: { floor: DeployFloor | null }) {
  if (!floor) return null;
  if (floor === "routine") {
    return (
      <span
        className={cx(PILL, "border-line bg-neutral-tint text-muted")}
        title="A routine adapter: an active blanket deploy authorization may approve it"
      >
        <ShieldCheck aria-hidden="true" className="size-3" />
        <span className="sr-only">Approval tier: </span>
        blanket-eligible
      </span>
    );
  }
  return (
    <span
      className={cx(PILL, "border-danger-solid bg-danger-solid text-on-accent")}
      title="High blast radius: a blanket deploy authorization never approves it; an admin approves every run"
    >
      <ShieldAlert aria-hidden="true" className="size-3" />
      <span className="sr-only">Approval tier: </span>
      {floor} · per-run approval
    </span>
  );
}

/** One line under a floor badge saying what the floor means for the card. */
export function DeployFloorNote({ floor }: { floor: DeployFloor | null }) {
  if (floor !== "never_blanket" && floor !== "never_unattended") return null;
  return (
    <p className="m-0 mt-1.5 text-xs text-danger">
      {floor === "never_blanket"
        ? "This adapter is marked never_blanket: blanket deploy authorization does not apply, so an admin decides every run."
        : "The deploy bead is marked never_unattended: blanket deploy authorization does not apply, so an admin decides every run."}
    </p>
  );
}

const JOB_STATUS: Record<string, { label: string; cls: string; icon: typeof Play }> = {
  dispatched: { label: "Dispatched", cls: "border-accent/35 bg-accent-tint text-accent", icon: Hourglass },
  running: { label: "Running", cls: "border-accent/35 bg-accent-tint text-accent", icon: Play },
  succeeded: { label: "Succeeded", cls: "border-ok/35 bg-ok-tint text-ok", icon: CircleCheck },
  failed: { label: "Failed", cls: "border-danger/40 bg-danger-tint text-danger", icon: TriangleAlert },
  expired: { label: "Expired", cls: "border-warn/35 bg-warn-tint text-warn", icon: Clock },
  voided: { label: "Voided", cls: "border-line bg-neutral-tint text-muted", icon: Ban },
};

const ACTIVE_JOB = new Set(["dispatched", "running"]);

/** A CI deploy job's status as a pill with an icon and its name. */
export function DeployJobStatusPill({ status }: { status: string }) {
  const s = JOB_STATUS[status] ?? { label: status || "unknown", cls: "border-line bg-neutral-tint text-muted", icon: Clock };
  const Icon = s.icon;
  return (
    <span className={cx(PILL, s.cls)}>
      <Icon aria-hidden="true" className="size-3" />
      <span className="sr-only">Status: </span>
      {s.label}
    </span>
  );
}

/** "in 12m" or "passed" for a future deadline. */
function until(iso: string, now: number): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return "";
  const s = Math.round((t - now) / 1000);
  if (s <= 0) return "passed";
  if (s < 60) return `in ${s}s`;
  if (s < 3600) return `in ${Math.floor(s / 60)}m`;
  return `in ${Math.floor(s / 3600)}h`;
}

const REPO_RE = /^[A-Za-z0-9_.-]+\/[A-Za-z0-9_.-]+$/;

/** The GitHub Actions run page of a claimed job, when its parts are well-formed. */
export function runURL(job: DeployJobView): string {
  const run = job.claim?.runId ?? "";
  const repo = job.claim?.repository || job.workflowRepo;
  return /^\d+$/.test(run) && REPO_RE.test(repo) ? `https://github.com/${repo}/actions/runs/${run}` : "";
}

function Meta({ label, children }: { label: string; children: ReactNode }) {
  return (
    <div className="flex min-w-0 gap-1">
      <dt>{label}</dt>
      <dd className="m-0 min-w-0 break-all text-fg">{children}</dd>
    </div>
  );
}

/** A recent CI deploy job: its audited dispatch, and the job as the hub reads it (or why it could not). */
export interface DeployJobItem {
  jobId: string;
  floor: DeployFloor | null;
  job: DeployJobView | null;
  error: string;
}

/** One CI deploy job: status, tier, adapter and target, workflow, lock, claiming run and result. */
export function DeployJobRow({ item }: { item: DeployJobItem }) {
  const now = useNow();
  const { job, floor, jobId } = item;
  if (!job) {
    return (
      <li className="flex min-w-0 flex-col gap-1 px-4 py-3">
        <p className="m-0 flex flex-wrap items-center gap-2 text-sm">
          <span className="font-mono text-muted">{jobId}</span>
          <DeployTierBadge floor={floor} />
        </p>
        <p className="error m-0 text-xs break-words">Status unavailable: {item.error || "unknown job"}</p>
      </li>
    );
  }
  const url = runURL(job);
  const plan = job.result?.plan;
  const failed = job.status === "failed";
  return (
    <li className="flex min-w-0 flex-col gap-1.5 px-4 py-3">
      <div className="flex flex-wrap items-center gap-1.5">
        <DeployJobStatusPill status={job.status} />
        <DeployTierBadge floor={floor} />
        <span className="min-w-0 font-mono text-sm font-medium break-all">{job.adapter}</span>
        {job.target && (
          <span className="min-w-0 text-sm break-all text-muted">
            → <span className="font-mono text-fg">{job.target}</span>
          </span>
        )}
      </div>
      <dl className="m-0 flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted">
        <Meta label="Workflow">
          <span className="font-mono">
            {job.workflowRepo}/{job.workflowFile}
            {job.workflowRef && `@${job.workflowRef}`}
          </span>
        </Meta>
        {job.bead && (
          <Meta label="Bead">
            <span className="font-mono">{job.bead}</span>
          </Meta>
        )}
        {job.deploySha && (
          <Meta label="Commit">
            <span className="font-mono">{job.deploySha.slice(0, 7)}</span>
          </Meta>
        )}
        {job.lockKey && (
          <Meta label="Lock">
            <span className="font-mono">{job.lockKey}</span>
          </Meta>
        )}
        <Meta label="Dispatched">
          <Ago iso={job.dispatchedAt} />
        </Meta>
        {job.status === "dispatched" && job.claimDeadline && (
          <Meta label="Claim deadline">
            <time dateTime={job.claimDeadline} title={job.claimDeadline}>
              {until(job.claimDeadline, now)}
            </time>
          </Meta>
        )}
        {job.claim && (
          <Meta label="Run">
            {url ? (
              <a href={url} target="_blank" rel="noopener noreferrer" className="font-mono">
                #{job.claim.runId}
                <ExternalLink aria-hidden="true" className="ml-1 inline size-3 align-baseline" />
                <span className="sr-only"> (opens in a new tab)</span>
              </a>
            ) : (
              <span className="font-mono">#{job.claim.runId}</span>
            )}
          </Meta>
        )}
        {job.updatedAt && job.updatedAt !== job.dispatchedAt && (
          <Meta label="Updated">
            <Ago iso={job.updatedAt} />
          </Meta>
        )}
      </dl>
      {job.status === "dispatched" && (
        <p className="m-0 text-xs text-muted">Waiting for the workflow to claim the job.</p>
      )}
      {job.status === "expired" && (
        <p className="m-0 text-xs text-warn">No workflow claimed the job before its deadline; its lock was released.</p>
      )}
      {plan && (
        <p className="m-0 text-xs text-fg tabular-nums">
          Plan: {plan.add} to add, {plan.change} to change,{" "}
          <span className={plan.destroy > 0 ? "font-semibold text-danger" : undefined}>{plan.destroy} to destroy</span>
        </p>
      )}
      {job.result?.summary && (
        <p
          className={cx(
            "m-0 rounded-md border px-2.5 py-1.5 text-xs break-words whitespace-pre-wrap",
            failed ? "border-danger/40 bg-danger-tint text-danger" : "border-line bg-inset text-fg",
          )}
        >
          {job.result.summary}
        </p>
      )}
    </li>
  );
}

/** At most this many recent CI deploy jobs are shown. */
const JOBS_SHOWN = 5;
/** How often the panel re-reads while a job is dispatched or running. */
const POLL_MS = 15_000;

/** The recent CI deploy jobs among deploy.exec rows (newest first), each with its approval tier. */
export function recentDeployJobs(entries: readonly AuditEntry[]): Omit<DeployJobItem, "job" | "error">[] {
  const out: Omit<DeployJobItem, "job" | "error">[] = [];
  const seen = new Set<string>();
  for (const e of entries) {
    if (e.action !== DEPLOY_AUDIT_ACTION) continue;
    const d = jsonObject(e.detail);
    const jobId = str(d?.jobId);
    if (!jobId || seen.has(jobId)) continue;
    seen.add(jobId);
    out.push({ jobId, floor: deployFloor(str(d?.approvalId), null, entries) });
    if (out.length === JOBS_SHOWN) break;
  }
  return out;
}

/**
 * The repository's recent CI-brokered (github_workflow) deploy jobs and their
 * live status. Optional: hidden while there are none, on a hub without the
 * audit log, and after a failed first load; a later failure offers Retry.
 */
export function DeployJobsPanel({ hubRepoId }: { hubRepoId: string }) {
  const { approvalsVersion, deployAuthVersion, releaseTrainVersion, reconnectVersion } = useHub();
  const headingId = useId();
  const [items, setItems] = useState<DeployJobItem[] | null>(null);
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        let entries: AuditEntry[];
        try {
          entries = (await api.audit({ hubRepoId, action: DEPLOY_AUDIT_ACTION, limit: 200 }, signal)).entries ?? [];
        } catch (err) {
          if (err instanceof ApiError && [403, 404, 501].includes(err.status)) {
            setItems([]);
            return;
          }
          throw err;
        }
        const recent = recentDeployJobs(entries);
        const jobs = await Promise.allSettled(recent.map((r) => api.deployJob(hubRepoId, r.jobId, signal)));
        if (signal.aborted) return;
        setItems(
          recent.map((r, i) => {
            const res = jobs[i];
            return res.status === "fulfilled"
              ? { ...r, job: res.value, error: "" }
              : { ...r, job: null, error: errorText(res.reason) };
          }),
        );
      },
      [hubRepoId],
    ),
  );
  useEffect(() => {
    void reload();
  }, [reload, approvalsVersion, deployAuthVersion, releaseTrainVersion, reconnectVersion]);
  const active = (items ?? []).some((i) => i.job && ACTIVE_JOB.has(i.job.status));
  useEffect(() => {
    if (!active) return;
    const t = setInterval(() => void reload(), POLL_MS);
    return () => clearInterval(t);
  }, [active, reload]);
  if (!items?.length) return null;
  return (
    <section aria-labelledby={headingId} className="mb-4 rounded-lg border border-line bg-panel">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-3">
        <h2 id={headingId} className="m-0 flex flex-wrap items-center gap-2 text-sm font-semibold">
          <Workflow aria-hidden="true" className="size-4 text-muted" />
          CI deploy jobs
          <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">
            {items.length}
            <span className="sr-only"> recent</span>
          </span>
        </h2>
        <Button
          size="sm"
          variant="ghost"
          onClick={() => {
            if (!loading) void reload();
          }}
          aria-disabled={loading || undefined}
          aria-busy={loading || undefined}
          aria-label="Refresh CI deploy jobs"
          className="aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
        >
          <RotateCw aria-hidden="true" className={cx("size-3.5", loading && "motion-safe:animate-spin")} />
          Refresh
        </Button>
      </div>
      <LoadError error={error} what="CI deploy jobs" onRetry={() => void reload()} busy={loading} className="px-4 pt-3" />
      <ul aria-labelledby={headingId} className="m-0 list-none divide-y divide-line p-0">
        {items.map((item) => (
          <DeployJobRow key={item.jobId} item={item} />
        ))}
      </ul>
    </section>
  );
}
