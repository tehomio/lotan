// The Incidents tab (/repos/:client/incidents) of a hub-managed repository:
// the patrol check health strip (status, failure streak, maintenance
// suppression, last result, Run check), a runner-offline alert banner fed by
// the hub's self-monitor incidents, the filterable incident list grouped by
// blast radius (a root incident with its linked children), and a timeline
// drawer (summary, diagnosis, correlated recent changes, Tier 2 and
// postmortem beads, runbook, children, and the merged event and action
// timeline). Resolve, Suppress and Run check are operator actions on the hub;
// a role refusal disables them here and says why. Every view re-fetches on
// the repository's `incidents` SSE events and on a reconnect. Tier 1
// remediation cards are decided under Pending approvals on the Supervisors
// page, never here.
import * as Dialog from "@radix-ui/react-dialog";
import {
  Activity,
  AlertOctagon,
  CheckCircle2,
  CircleSlash,
  Clock,
  Eye,
  GitCommitHorizontal,
  Network,
  Play,
  Radar,
  ServerOff,
  Siren,
  Wrench,
  X,
  type LucideIcon,
} from "lucide-react";
import { useCallback, useEffect, useId, useMemo, useRef, useState, type ReactNode, type RefObject } from "react";
import { api, ApiError, isAbortError } from "../api";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { IncidentSeverityPill, RunbookRef } from "../components/IncidentFacts";
import { useHub } from "../hub";
import { Link } from "../router";
import { Ago, Button, cx, ErrorText, LoadError, Skeleton, Until, useAction, useLoad, useNow } from "../ui";
import { Pill, type Tone } from "./Dependencies";
import type {
  IncidentActionView,
  IncidentCheckView,
  IncidentDetail,
  IncidentEventView,
  IncidentRecentChange,
  IncidentStatus,
  IncidentView,
  WatcherRunnerView,
} from "../types";

const FIELD =
  "h-8 rounded-md border border-line-strong bg-inset px-2.5 text-sm text-fg placeholder:text-subtle focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-focus";

/** The fingerprint prefixes of the hub's self-monitor incidents (hubsupervisor selfMonitor). */
const RUNNER_OFFLINE_PREFIX = "self:runner-offline:";
const CHECK_STALE_PREFIX = "self:check-stale:";

const INCIDENT_STATUSES: Record<string, { tone: Tone; label: string }> = {
  open: { tone: "danger", label: "Open" },
  triaging: { tone: "warn", label: "Triaging" },
  awaiting_approval: { tone: "warn", label: "Awaiting approval" },
  remediating: { tone: "accent", label: "Remediating" },
  resolved: { tone: "ok", label: "Resolved" },
  suppressed: { tone: "neutral", label: "Suppressed" },
  escalated: { tone: "danger", label: "Escalated" },
};

const STATUS_ORDER: IncidentStatus[] = ["open", "triaging", "awaiting_approval", "remediating", "escalated", "suppressed", "resolved"];

const SOURCE_KINDS: Record<string, string> = {
  probe: "Patrol probe",
  webhook: "Alert webhook",
  poll: "Poll",
  manual: "Manual",
  self: "Self-monitor",
};

const CHECK_STATUSES: Record<string, { tone: Tone; label: string; icon: LucideIcon }> = {
  ok: { tone: "ok", label: "OK", icon: CheckCircle2 },
  degraded: { tone: "warn", label: "Degraded", icon: Activity },
  failing: { tone: "danger", label: "Failing", icon: AlertOctagon },
  suppressed: { tone: "neutral", label: "Suppressed", icon: CircleSlash },
  error: { tone: "danger", label: "Error", icon: AlertOctagon },
  timeout: { tone: "warn", label: "Timed out", icon: Clock },
};

const EVENT_KINDS: Record<string, { tone: Tone; label: string }> = {
  detected: { tone: "danger", label: "Detected" },
  recurred: { tone: "warn", label: "Recurred" },
  suppressed: { tone: "neutral", label: "Suppressed" },
  correlated: { tone: "accent", label: "Linked to a root incident" },
  change_correlated: { tone: "accent", label: "Recent changes correlated" },
  triaged: { tone: "accent", label: "Triaged" },
  approval_requested: { tone: "warn", label: "Approval requested" },
  approval_decided: { tone: "accent", label: "Approval decided" },
  remediation_dispatched: { tone: "accent", label: "Remediation dispatched" },
  remediation_succeeded: { tone: "ok", label: "Remediation succeeded" },
  remediation_failed: { tone: "danger", label: "Remediation failed" },
  circuit_tripped: { tone: "danger", label: "Circuit breaker tripped" },
  escalated: { tone: "danger", label: "Escalated to Tier 2" },
  bead_linked: { tone: "accent", label: "Bead linked" },
  postmortem_requested: { tone: "accent", label: "Postmortem requested" },
  resolved: { tone: "ok", label: "Resolved" },
  reopened: { tone: "warn", label: "Reopened" },
  comment: { tone: "neutral", label: "Note" },
};

const ACTION_STATUSES: Record<string, { tone: Tone; label: string }> = {
  pending_approval: { tone: "warn", label: "Awaiting approval" },
  approved: { tone: "accent", label: "Approved" },
  rejected: { tone: "neutral", label: "Rejected" },
  dispatched: { tone: "accent", label: "Running" },
  succeeded: { tone: "ok", label: "Succeeded" },
  failed: { tone: "danger", label: "Failed" },
  suppressed: { tone: "neutral", label: "Suppressed" },
  cooldown_blocked: { tone: "warn", label: "Cooldown" },
  circuit_open: { tone: "danger", label: "Circuit open" },
  aborted: { tone: "neutral", label: "Aborted" },
};

const meta = (table: Record<string, { tone: Tone; label: string }>, key: string) =>
  table[key] ?? { tone: "neutral" as Tone, label: key || "Unknown" };

/**
 * Whether a Tier 1 circuit is open at now (the wall clock by default): the hub
 * opens it until circuit_open_until and never clears the field, so a past
 * value means the circuit has closed again.
 */
export const circuitOpen = (until: string | undefined, now = Date.now()) => {
  const t = until ? Date.parse(until) : NaN;
  return !Number.isNaN(t) && t > now;
};

/** Whether an incident is still in play: neither resolved nor suppressed. */
export const isIncidentActive = (i: Pick<IncidentView, "status">) => i.status !== "resolved" && i.status !== "suppressed";

/** A root incident and every blast-radius descendant listed with it. */
export interface IncidentGroup {
  root: IncidentView;
  children: IncidentView[];
}

/**
 * Groups a list by blast radius, keeping its order. Each incident follows its
 * parentIncidentId chain (sonarr -> prowlarr -> postgres) to the top-most
 * ancestor in the list and sits under that group, so a grandchild is never
 * dropped; an incident whose parent the filter left out leads its own group.
 * A parent cycle is led by its member listed first.
 */
export function groupIncidents(list: readonly IncidentView[]): IncidentGroup[] {
  const byId = new Map<string, IncidentView>();
  const order = new Map<string, number>();
  list.forEach((i, n) => {
    if (!byId.has(i.incidentId)) {
      byId.set(i.incidentId, i);
      order.set(i.incidentId, n);
    }
  });
  const top = (i: IncidentView): IncidentView => {
    const path = [i];
    const seen = new Set([i.incidentId]);
    let cur = i;
    for (;;) {
      const parentId = cur.parentIncidentId;
      const parent = parentId ? byId.get(parentId) : undefined;
      if (!parent) return cur;
      if (seen.has(parent.incidentId)) {
        const cycle = path.slice(path.findIndex((p) => p.incidentId === parent.incidentId));
        return cycle.reduce((a, b) => (order.get(b.incidentId)! < order.get(a.incidentId)! ? b : a));
      }
      seen.add(parent.incidentId);
      path.push(parent);
      cur = parent;
    }
  };
  const groups = new Map<string, IncidentGroup>();
  const tops = list.map((i) => [i, top(i)] as const);
  for (const [i, t] of tops) {
    if (t.incidentId !== i.incidentId || groups.has(i.incidentId)) continue;
    groups.set(i.incidentId, { root: i, children: [] });
  }
  for (const [i, t] of tops) {
    const g = groups.get(t.incidentId)!;
    if (g.root !== i) g.children.push(i);
  }
  return [...groups.values()];
}

/** The correlated recent changes of an incident's evidence, newest first, well-formed entries only. */
export function recentChanges(evidence: unknown): IncidentRecentChange[] {
  if (typeof evidence !== "object" || evidence === null) return [];
  const raw = (evidence as Record<string, unknown>).recent_changes;
  if (!Array.isArray(raw)) return [];
  const out: IncidentRecentChange[] = [];
  for (const c of raw) {
    if (typeof c !== "object" || c === null) continue;
    const r = c as Record<string, unknown>;
    const s = (k: string) => (typeof r[k] === "string" ? (r[k] as string) : "");
    if (!s("kind") && !s("name") && !s("summary")) continue;
    out.push({
      source: s("source"),
      kind: s("kind"),
      name: s("name"),
      namespace: s("namespace"),
      revision: s("revision"),
      summary: s("summary"),
      timestamp: s("timestamp"),
    });
  }
  return out.sort((a, b) => (b.timestamp || "").localeCompare(a.timestamp || ""));
}

/** The evidence besides recent_changes, or null when there is none. */
function otherEvidence(evidence: unknown): Record<string, unknown> | null {
  if (typeof evidence !== "object" || evidence === null || Array.isArray(evidence)) return null;
  const { recent_changes: _rc, ...rest } = evidence as Record<string, unknown>;
  return Object.keys(rest).length > 0 ? rest : null;
}

/** Whether err is the hub's role or scope refusal of an action. */
const isRoleRefusal = (err: unknown) => err instanceof ApiError && err.status === 403;

function Panel({
  title,
  icon: Icon,
  count,
  badge,
  children,
}: {
  title: string;
  icon: LucideIcon;
  count?: number;
  badge?: ReactNode;
  children: ReactNode;
}) {
  const headingId = useId();
  return (
    <section aria-labelledby={headingId} className="mb-4 rounded-xl border border-line bg-panel">
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-3">
        <h2 id={headingId} className="m-0 flex items-center gap-2 text-[0.9375rem] font-semibold">
          <Icon aria-hidden="true" className="size-4 text-muted" />
          {title}
          {count !== undefined && (
            <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">{count}</span>
          )}
        </h2>
        {badge}
      </div>
      {children}
    </section>
  );
}

function StatusPill({ status }: { status: string }) {
  const m = meta(INCIDENT_STATUSES, status);
  return (
    <Pill tone={m.tone}>
      <span className="sr-only">Status: </span>
      {m.label}
    </Pill>
  );
}

function BeadChip({ label, id }: { label: string; id: string }) {
  return (
    <span className="inline-flex min-w-0 items-center gap-1 rounded border border-line bg-elevated px-1.5 text-xs leading-5">
      <span className="text-muted">{label}</span>
      <code className="font-mono break-all text-fg">{id}</code>
    </span>
  );
}

// ---------------------------------------------------------------------------
// Actions

interface ActionProps {
  hubRepoId: string;
  incident: IncidentView;
  disabled: boolean;
  onDone: () => void;
  onForbidden: () => void;
}

/** Resolve and Suppress for one incident, each behind a confirmation with an optional audited note. */
function IncidentActions({ hubRepoId, incident, disabled, onDone, onForbidden }: ActionProps) {
  const act = (fn: (note: string) => Promise<unknown>) => async (note: string) => {
    try {
      await fn(note);
    } catch (err) {
      if (isRoleRefusal(err)) onForbidden();
      throw err;
    }
    onDone();
  };
  const name = incident.title || incident.incidentId;
  const canResolve = incident.status !== "resolved";
  const canSuppress = isIncidentActive(incident);
  if (!canResolve && !canSuppress) return null;
  return (
    <div className="flex flex-wrap items-center gap-2">
      {canResolve && (
        <ConfirmDialog
          tone="primary"
          trigger={
            <Button size="sm" variant="secondary" disabled={disabled} aria-label={`Resolve ${name}`}>
              <CheckCircle2 aria-hidden="true" className="size-3.5" />
              Resolve
            </Button>
          }
          title="Resolve this incident?"
          description={
            <>
              <strong className="text-fg">{name}</strong> is marked resolved and any pending remediation card for it is
              withdrawn. If its check fails again, it reopens.
            </>
          }
          reasonLabel="Note"
          confirmLabel="Resolve incident"
          onConfirm={act((note) => api.resolveIncident(hubRepoId, incident.incidentId, note))}
        />
      )}
      {canSuppress && (
        <ConfirmDialog
          tone="primary"
          trigger={
            <Button size="sm" variant="ghost" disabled={disabled} aria-label={`Suppress ${name}`}>
              <CircleSlash aria-hidden="true" className="size-3.5" />
              Suppress
            </Button>
          }
          title="Suppress this incident?"
          description={
            <>
              <strong className="text-fg">{name}</strong> is marked suppressed (for example during maintenance) and any
              pending remediation card for it is withdrawn. You can still resolve it later.
            </>
          }
          reasonLabel="Note"
          confirmLabel="Suppress incident"
          onConfirm={act((note) => api.suppressIncident(hubRepoId, incident.incidentId, note))}
        />
      )}
    </div>
  );
}

// ---------------------------------------------------------------------------
// Check health strip

function CheckCard({
  hubRepoId,
  check,
  stale,
  disabled,
  onForbidden,
  onOpenIncident,
}: {
  hubRepoId: string;
  check: IncidentCheckView;
  stale: boolean;
  disabled: boolean;
  onForbidden: () => void;
  onOpenIncident: (incidentId: string, trigger: HTMLElement) => void;
}) {
  const { busy, error, run } = useAction();
  // The run this card last dispatched after: its notice stays until a newer result lands.
  const [dispatchedAfter, setDispatchedAfter] = useState<string | null>(null);
  const st = CHECK_STATUSES[check.status] ?? { tone: "neutral" as Tone, label: check.status || "Unknown", icon: Activity };
  const Icon = st.icon;
  const failing = check.status === "failing" || check.status === "error" || check.status === "degraded" || check.status === "timeout";
  const runCheck = () =>
    void run(async () => {
      try {
        await api.runWatcherCheck(hubRepoId, check.checkName);
        setDispatchedAfter(check.checkedAt);
      } catch (err) {
        if (isRoleRefusal(err)) onForbidden();
        throw err;
      }
    });
  return (
    <li
      className={cx(
        "flex min-w-0 flex-col gap-1.5 rounded-lg border bg-inset px-3 py-2.5 text-xs",
        check.status === "failing" || check.status === "error" ? "border-danger/50" : failing ? "border-warn/50" : "border-line",
      )}
    >
      <div className="flex flex-wrap items-center justify-between gap-1.5">
        <h3 className="m-0 min-w-0 font-mono text-[0.8125rem] font-semibold break-all text-fg">{check.checkName}</h3>
        <Pill tone={st.tone}>
          <Icon aria-hidden="true" className="size-3 shrink-0" />
          <span className="sr-only">Check status: </span>
          {st.label}
        </Pill>
      </div>
      <div className="flex flex-wrap items-center gap-1.5">
        {check.consecutiveFailures > 0 && (
          <Pill tone={check.consecutiveFailures >= 3 ? "danger" : "warn"}>
            {check.consecutiveFailures} {check.consecutiveFailures === 1 ? "failure" : "failures"} in a row
          </Pill>
        )}
        {check.suppressedBy && (
          <Pill tone="neutral" title={check.suppressedBy}>
            <CircleSlash aria-hidden="true" className="size-3 shrink-0" />
            Maintenance
          </Pill>
        )}
        {stale && <Pill tone="warn">No recent result</Pill>}
        {check.severity && check.severity !== "info" && failing && <IncidentSeverityPill severity={check.severity} />}
      </div>
      {check.summary && <p className="m-0 break-words text-fg">{check.summary}</p>}
      {check.suppressedBy && (
        <p className="m-0 break-words text-muted">
          Suppressed by <span className="font-mono text-fg">{check.suppressedBy}</span>
        </p>
      )}
      <p className="m-0 flex flex-wrap gap-x-2 gap-y-0.5 text-muted">
        <span>
          checked <Ago iso={check.checkedAt} />
        </span>
        {check.durationMs > 0 && <span className="tabular-nums">{check.durationMs} ms</span>}
        {check.plugin && <span className="font-mono">{check.plugin}</span>}
        {check.runnerClientId && <span className="font-mono break-all">on {check.runnerClientId}</span>}
      </p>
      <div className="mt-auto flex flex-wrap items-center gap-2 pt-1">
        <Button size="sm" variant="secondary" disabled={disabled || busy} aria-label={`Run check ${check.checkName}`} onClick={runCheck}>
          <Play aria-hidden="true" className="size-3.5" />
          Run check
        </Button>
        {check.incidentId && (
          <Button
            size="sm"
            variant="ghost"
            aria-label={`Incident of ${check.checkName}`}
            onClick={(e) => onOpenIncident(check.incidentId!, e.currentTarget)}
          >
            <Eye aria-hidden="true" className="size-3.5" />
            Incident
          </Button>
        )}
      </div>
      <p role="status" className="m-0 text-muted empty:hidden">
        {dispatchedAfter !== null && dispatchedAfter === check.checkedAt ? "Dispatched: the result arrives as a new check run." : ""}
      </p>
      <ErrorText error={error} />
    </li>
  );
}

function RunnersPill({ runners }: { runners: WatcherRunnerView[] | null }) {
  if (runners === null) return null;
  if (runners.length === 0) {
    return (
      <Pill tone="warn">
        <ServerOff aria-hidden="true" className="size-3 shrink-0" />
        No watcher runner connected
      </Pill>
    );
  }
  const hosts = runners.map((r) => r.host || r.clientId).join(", ");
  return (
    <Pill tone="ok" title={hosts}>
      <Radar aria-hidden="true" className="size-3 shrink-0" />
      {runners.length} {runners.length === 1 ? "runner" : "runners"} connected
    </Pill>
  );
}

function checkTally(checks: readonly IncidentCheckView[]): string {
  const n = (pred: (c: IncidentCheckView) => boolean) => checks.filter(pred).length;
  const parts = [
    [n((c) => c.status === "ok"), "ok"],
    [n((c) => c.status === "failing" || c.status === "error"), "failing"],
    [n((c) => c.status === "degraded" || c.status === "timeout"), "degraded"],
    [n((c) => c.status === "suppressed"), "suppressed"],
  ] as const;
  return parts
    .filter(([count]) => count > 0)
    .map(([count, label]) => `${count} ${label}`)
    .join(" · ");
}

// ---------------------------------------------------------------------------
// Runner-offline banner

function RunnerOfflineBanner({
  incidents,
  onOpen,
}: {
  incidents: IncidentView[];
  onOpen: (i: IncidentView, trigger: HTMLElement) => void;
}) {
  const headingId = useId();
  if (incidents.length === 0) return null;
  return (
    <section role="alert" aria-labelledby={headingId} className="mb-4 rounded-xl border border-danger/50 bg-danger-tint px-4 py-3.5 text-fg">
      <div className="flex flex-wrap items-start gap-3">
        <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-full border border-danger/40 bg-panel text-danger">
          <ServerOff aria-hidden="true" className="size-4" />
        </span>
        <div className="min-w-0 flex-1">
          <h2 id={headingId} className="m-0 text-[0.9375rem] font-semibold text-fg">
            {incidents.length === 1 ? "Watcher runner offline" : `${incidents.length} watcher runner groups offline`}
          </h2>
          <p className="m-0 mt-1 text-[0.8125rem] text-fg">
            Patrol checks that need these runners cannot run, so new failures go undetected until a matching runner
            reconnects. The hub resolves this on its own once one does.
          </p>
          <ul className="m-0 mt-2 flex list-none flex-col gap-2 p-0">
            {incidents.map((i) => (
              <li key={i.incidentId} className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs">
                <span className="min-w-0 flex-1 break-words">
                  <span className="font-semibold">{i.title}</span>
                  {i.summary && <span className="ml-1.5 text-fg">({i.summary})</span>}
                  <span className="ml-1.5 text-fg">
                    since <Ago iso={i.firstSeenAt} />
                  </span>
                </span>
                <Button size="sm" variant="secondary" aria-label={`Timeline for ${i.title}`} onClick={(e) => onOpen(i, e.currentTarget)}>
                  Timeline
                </Button>
              </li>
            ))}
          </ul>
        </div>
      </div>
    </section>
  );
}

// ---------------------------------------------------------------------------
// Incident list

function IncidentRow({
  incident: i,
  childCount,
  nested,
  actionProps,
  onOpen,
}: {
  incident: IncidentView;
  childCount: number;
  nested: boolean;
  actionProps: Omit<ActionProps, "incident">;
  onOpen: (i: IncidentView, trigger: HTMLElement) => void;
}) {
  const source = SOURCE_KINDS[i.sourceKind] ?? i.sourceKind;
  // Subscribing re-renders on each tick, so the Circuit open pill leaves once the circuit closes.
  useNow();
  return (
    <div className={cx("flex min-w-0 flex-col gap-1.5", nested ? "py-2.5" : "py-3")}>
      <div className="flex flex-wrap items-center gap-1.5">
        <IncidentSeverityPill severity={i.severity} />
        <StatusPill status={i.status} />
        {childCount > 0 && (
          <Pill tone="accent">
            <Network aria-hidden="true" className="size-3 shrink-0" />
            Root of {childCount} linked
          </Pill>
        )}
        {i.parentIncidentId && !nested && (
          <Pill tone="neutral" title={i.parentIncidentId}>
            <Network aria-hidden="true" className="size-3 shrink-0" />
            Linked to a root incident
          </Pill>
        )}
        {i.suppressedBy && (
          <Pill tone="neutral" title={i.suppressedBy}>
            <CircleSlash aria-hidden="true" className="size-3 shrink-0" />
            Suppressed
          </Pill>
        )}
        {circuitOpen(i.circuitOpenUntil) && (
          <Pill tone="danger">
            Circuit open, closes <Until iso={i.circuitOpenUntil!} />
          </Pill>
        )}
      </div>
      <p className={cx("m-0 min-w-0 font-semibold break-words text-fg", nested ? "text-[0.8125rem]" : "text-sm")}>{i.title || i.incidentId}</p>
      {i.summary && <p className="m-0 text-xs break-words text-muted">{i.summary}</p>}
      <p className="m-0 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-muted">
        {i.service && (
          <span className="min-w-0 break-all">
            service <span className="font-mono text-fg">{i.service}</span>
          </span>
        )}
        {i.checkName && (
          <span className="min-w-0 break-all">
            check <span className="font-mono text-fg">{i.checkName}</span>
          </span>
        )}
        {source && <span>{source}</span>}
        <span>
          seen <Ago iso={i.lastSeenAt} />
          {i.occurrenceCount > 1 && <span className="ml-1 tabular-nums">(×{i.occurrenceCount})</span>}
        </span>
      </p>
      {(i.beadId || i.postmortemBeadId) && (
        <p className="m-0 flex flex-wrap gap-1.5">
          {i.beadId && <BeadChip label="Tier 2 bead" id={i.beadId} />}
          {i.postmortemBeadId && <BeadChip label="Postmortem bead" id={i.postmortemBeadId} />}
        </p>
      )}
      {i.status === "awaiting_approval" && (
        <p className="m-0 text-xs text-muted">
          A Tier 1 remediation waits on a person under{" "}
          <Link to="/supervisors" className="underline">
            Pending approvals
          </Link>
          .
        </p>
      )}
      <div className="flex flex-wrap items-center gap-2">
        <Button size="sm" variant="ghost" aria-label={`Timeline for ${i.title || i.incidentId}`} onClick={(e) => onOpen(i, e.currentTarget)}>
          <Eye aria-hidden="true" className="size-3.5" />
          Timeline
        </Button>
        <IncidentActions {...actionProps} incident={i} />
      </div>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Timeline drawer

type TimelineItem =
  | { key: string; at: string; type: "event"; event: IncidentEventView }
  | { key: string; at: string; type: "action"; action: IncidentActionView };

function timeline(detail: IncidentDetail): TimelineItem[] {
  const items: TimelineItem[] = [
    ...(detail.events ?? []).map((e): TimelineItem => ({ key: `e:${e.eventId}`, at: e.occurredAt, type: "event", event: e })),
    ...(detail.actions ?? []).map((a): TimelineItem => ({ key: `a:${a.actionId}`, at: a.startedAt, type: "action", action: a })),
  ];
  return items.sort((a, b) => (b.at || "").localeCompare(a.at || ""));
}

function VerifyPill({ label, ok }: { label: string; ok?: boolean }) {
  if (ok === undefined || ok === null) return null;
  return <Pill tone={ok ? "ok" : "danger"}>{`${label} ${ok ? "passed" : "failed"}`}</Pill>;
}

function TimelineEntry({ item }: { item: TimelineItem }) {
  if (item.type === "event") {
    const e = item.event;
    const m = meta(EVENT_KINDS, e.kind);
    return (
      <li className="relative border-l-2 border-line pb-3 pl-4 last:pb-0">
        <span aria-hidden="true" className="absolute top-1 -left-[5px] size-2 rounded-full bg-line-strong" />
        <div className="flex flex-wrap items-center gap-1.5 text-xs">
          <Pill tone={m.tone}>{m.label}</Pill>
          <span className="text-muted">
            <Ago iso={e.occurredAt} />
          </span>
          {e.actor && <span className="text-muted">by {e.actor}</span>}
        </div>
        {e.summary && <p className="m-0 mt-1 text-xs break-words text-fg">{e.summary}</p>}
      </li>
    );
  }
  const a = item.action;
  const m = meta(ACTION_STATUSES, a.status);
  return (
    <li className="relative border-l-2 border-line pb-3 pl-4 last:pb-0">
      <span aria-hidden="true" className="absolute top-1 -left-[5px] size-2 rounded-full bg-accent" />
      <div className="flex flex-wrap items-center gap-1.5 text-xs">
        <Pill tone="accent">
          <Wrench aria-hidden="true" className="size-3 shrink-0" />
          Tier {a.tier} {a.playbook}
        </Pill>
        <Pill tone={m.tone}>
          <span className="sr-only">Action status: </span>
          {m.label}
        </Pill>
        <VerifyPill label="Pre-check" ok={a.preCheckOk} />
        <VerifyPill label="Post-verify" ok={a.postVerifyOk} />
        <span className="text-muted">
          <Ago iso={a.startedAt} />
        </span>
        {a.actor && <span className="text-muted">by {a.actor}</span>}
      </div>
      <p className="m-0 mt-1 flex flex-wrap gap-x-3 text-xs text-muted">
        {a.plugin && <span className="font-mono">{a.plugin}</span>}
        {a.targetRef && <span className="font-mono break-all">{a.targetRef}</span>}
        {a.runnerClientId && <span className="font-mono break-all">on {a.runnerClientId}</span>}
        {a.completedAt && (
          <span>
            done <Ago iso={a.completedAt} />
          </span>
        )}
      </p>
      {a.error && <p className="m-0 mt-1 text-xs break-words text-danger">{a.error}</p>}
    </li>
  );
}

function DetailRow({ label, value, mono = false }: { label: string; value: ReactNode; mono?: boolean }) {
  if (value === undefined || value === null || value === "") return null;
  return (
    <div className="flex flex-col gap-0.5 border-b border-line py-2 last:border-b-0 sm:flex-row sm:items-baseline sm:justify-between sm:gap-4">
      <dt className="shrink-0 text-xs font-medium text-muted">{label}</dt>
      <dd className={cx("m-0 min-w-0 text-sm break-all text-fg sm:text-right", mono && "font-mono text-xs")}>{value}</dd>
    </div>
  );
}

function DrawerSection({ title, icon: Icon, children }: { title: string; icon: LucideIcon; children: ReactNode }) {
  const id = useId();
  return (
    <section aria-labelledby={id} className="mt-5">
      <h3 id={id} className="m-0 mb-2 flex items-center gap-1.5 text-xs font-semibold text-muted uppercase">
        <Icon aria-hidden="true" className="size-3.5" />
        {title}
      </h3>
      {children}
    </section>
  );
}

function IncidentDrawer({
  hubRepoId,
  incidentId,
  fallback,
  actionProps,
  onSelect,
  onClose,
  returnFocusTo,
}: {
  hubRepoId: string;
  incidentId: string | null;
  fallback: IncidentView | null;
  actionProps: Omit<ActionProps, "incident">;
  onSelect: (incidentId: string) => void;
  onClose: () => void;
  returnFocusTo: RefObject<HTMLElement | null>;
}) {
  const { incidentsVersion, reconnectVersion } = useHub();
  // Subscribing re-renders on each tick, so a closed circuit leaves the facts.
  useNow();
  const version = incidentsVersion[hubRepoId] ?? 0;
  const [detail, setDetail] = useState<IncidentDetail | null>(null);
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId || !incidentId) return;
        setDetail(await api.incident(hubRepoId, incidentId, signal));
      },
      [hubRepoId, incidentId],
    ),
  );
  useEffect(() => {
    if (hubRepoId && incidentId) void reload();
  }, [hubRepoId, incidentId, reload, version, reconnectVersion]);

  const current = detail && detail.incident.incidentId === incidentId ? detail : null;
  const incident = current?.incident ?? (fallback && fallback.incidentId === incidentId ? fallback : null);
  const changes = current ? recentChanges(current.incident.evidence) : [];
  const evidence = current ? otherEvidence(current.incident.evidence) : null;
  const items = current ? timeline(current) : [];
  const source = incident ? (SOURCE_KINDS[incident.sourceKind] ?? incident.sourceKind) : "";

  return (
    <Dialog.Root
      open={incidentId !== null}
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
    >
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-50 bg-scrim" />
        <Dialog.Content
          onCloseAutoFocus={(e) => {
            if (returnFocusTo.current?.isConnected) {
              e.preventDefault();
              returnFocusTo.current.focus();
            }
          }}
          className="fixed inset-y-0 right-0 z-50 flex w-[min(38rem,100vw)] max-w-full flex-col border-l border-line bg-elevated text-fg shadow-overlay focus:outline-none"
        >
          <div className="flex items-start justify-between gap-3 border-b border-line px-5 py-4">
            <div className="min-w-0 flex-1">
              {incident && (
                <div className="mb-1.5 flex flex-wrap items-center gap-1.5">
                  <IncidentSeverityPill severity={incident.severity} />
                  <StatusPill status={incident.status} />
                  {source && <Pill tone="neutral">{source}</Pill>}
                </div>
              )}
              <Dialog.Title className="m-0 text-base font-semibold break-words text-fg">
                {incident?.title || "Incident timeline"}
              </Dialog.Title>
              <Dialog.Description className="m-0 mt-1 text-xs break-all text-muted">
                Incident {incidentId} of {hubRepoId}
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <Button variant="ghost" size="icon" aria-label="Close incident timeline">
                <X aria-hidden="true" className="size-4" />
              </Button>
            </Dialog.Close>
          </div>

          <div
            tabIndex={0}
            role="region"
            aria-label="Incident details"
            className="flex-1 overflow-y-auto px-5 py-4 focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-focus"
          >
            <LoadError
              error={error ? `Incident: ${error}` : ""}
              what="incident timeline"
              onRetry={() => void reload()}
              busy={loading}
              className="mb-3"
            />
            {!incident && loading ? (
              <div role="status" aria-label="Loading the incident…" className="flex flex-col gap-2">
                <Skeleton className="h-6" />
                <Skeleton className="h-6" />
                <Skeleton className="h-6" />
              </div>
            ) : incident ? (
              <>
                <IncidentActions
                  {...actionProps}
                  onDone={() => {
                    actionProps.onDone();
                    void reload();
                  }}
                  incident={incident}
                />
                {incident.status === "awaiting_approval" && (
                  <p className="m-0 mt-3 rounded-md border border-warn/45 bg-warn-tint px-3 py-2 text-xs text-fg">
                    A Tier 1 remediation card waits on a person under{" "}
                    <Link to="/supervisors" className="underline">
                      Pending approvals
                    </Link>
                    {incident.approvalId && (
                      <>
                        {" "}
                        (<span className="font-mono break-all">{incident.approvalId}</span>)
                      </>
                    )}
                    .
                  </p>
                )}
                {incident.summary && <p className="m-0 mt-3 text-sm break-words text-fg">{incident.summary}</p>}
                {incident.diagnosis && (
                  <div className="mt-3 rounded-md border border-line bg-inset px-3 py-2">
                    <p className="m-0 mb-1 text-xs font-semibold text-muted">Diagnosis</p>
                    <p className="m-0 text-sm break-words whitespace-pre-wrap text-fg">{incident.diagnosis}</p>
                  </div>
                )}
                {incident.parentIncidentId && (
                  <p className="m-0 mt-3 flex flex-wrap items-center gap-2 text-xs text-muted">
                    <Network aria-hidden="true" className="size-3.5" />
                    <span>
                      Part of the blast radius of <span className="font-mono break-all text-fg">{incident.parentIncidentId}</span>:
                      its own remediation, bead and notifications wait while the root stays open.
                    </span>
                    <Button size="sm" variant="secondary" onClick={() => onSelect(incident.parentIncidentId!)}>
                      Open root incident
                    </Button>
                  </p>
                )}
                {(incident.beadId || incident.postmortemBeadId || incident.runbookRef) && (
                  <DrawerSection title="Linked work" icon={GitCommitHorizontal}>
                    <dl className="m-0">
                      <DetailRow label="Tier 2 bead" value={incident.beadId} mono />
                      <DetailRow label="Postmortem bead" value={incident.postmortemBeadId} mono />
                      <DetailRow label="Runbook" value={incident.runbookRef ? <RunbookRef value={incident.runbookRef} /> : ""} />
                    </dl>
                  </DrawerSection>
                )}
                <DrawerSection title="Recent changes" icon={GitCommitHorizontal}>
                  {!current ? (
                    <p className="m-0 text-xs text-muted">{error ? "Unavailable." : "Reading the correlated changes…"}</p>
                  ) : changes.length === 0 ? (
                    <p className="m-0 text-xs text-muted">No recent change was correlated with this incident.</p>
                  ) : (
                    <ul aria-label="Correlated recent changes" className="m-0 flex list-none flex-col gap-2 p-0">
                      {changes.map((c, n) => (
                        <li key={`${n}:${c.kind}:${c.name}:${c.timestamp}`} className="rounded-md border border-line bg-inset px-3 py-2 text-xs">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <Pill tone="accent">{c.kind || "change"}</Pill>
                            {c.source && <span className="text-muted">from {c.source}</span>}
                            {c.timestamp && (
                              <span className="text-muted">
                                <Ago iso={c.timestamp} />
                              </span>
                            )}
                          </div>
                          {c.name && (
                            <p className="m-0 mt-1 font-mono break-all text-fg">
                              {c.namespace ? `${c.namespace}/` : ""}
                              {c.name}
                              {c.revision && <span className="text-muted"> @ {c.revision}</span>}
                            </p>
                          )}
                          {c.summary && <p className="m-0 mt-0.5 break-words text-fg">{c.summary}</p>}
                        </li>
                      ))}
                    </ul>
                  )}
                </DrawerSection>
                {current && current.children.length > 0 && (
                  <DrawerSection title={`Blast radius (${current.children.length} linked)`} icon={Network}>
                    <ul aria-label="Linked incidents" className="m-0 flex list-none flex-col gap-1.5 p-0">
                      {current.children.map((c) => (
                        <li key={c.incidentId} className="flex flex-wrap items-center gap-2 rounded-md border border-line bg-inset px-3 py-2 text-xs">
                          <IncidentSeverityPill severity={c.severity} />
                          <StatusPill status={c.status} />
                          <span className="min-w-0 flex-1 break-words text-fg">{c.title || c.incidentId}</span>
                          <Button size="sm" variant="ghost" aria-label={`View ${c.title || c.incidentId}`} onClick={() => onSelect(c.incidentId)}>
                            View
                          </Button>
                        </li>
                      ))}
                    </ul>
                  </DrawerSection>
                )}
                <DrawerSection title="Timeline" icon={Clock}>
                  {!current ? (
                    <p className="m-0 text-xs text-muted">{error ? "Unavailable." : "Reading the timeline…"}</p>
                  ) : items.length === 0 ? (
                    <p className="m-0 text-xs text-muted">No events recorded yet.</p>
                  ) : (
                    <ol aria-label="Incident timeline" className="m-0 list-none p-0 pl-1">
                      {items.map((item) => (
                        <TimelineEntry key={item.key} item={item} />
                      ))}
                    </ol>
                  )}
                </DrawerSection>
                <DrawerSection title="Facts" icon={Activity}>
                  <dl className="m-0">
                    <DetailRow label="Incident ID" value={incident.incidentId} mono />
                    <DetailRow label="Service" value={incident.service} mono />
                    <DetailRow label="Check" value={incident.checkName} mono />
                    <DetailRow label="Source" value={incident.source} mono />
                    <DetailRow label="Fingerprint" value={incident.fingerprint} mono />
                    <DetailRow label="Occurrences" value={String(incident.occurrenceCount)} />
                    <DetailRow label="Times resolved" value={incident.resolvedCount > 0 ? String(incident.resolvedCount) : ""} />
                    <DetailRow
                      label="Remediation attempts"
                      value={incident.remediationAttempts > 0 ? String(incident.remediationAttempts) : ""}
                    />
                    <DetailRow
                      label="Circuit closes"
                      value={circuitOpen(incident.circuitOpenUntil) ? <Until iso={incident.circuitOpenUntil!} /> : ""}
                    />
                    <DetailRow label="Suppressed by" value={incident.suppressedBy} />
                    <DetailRow label="First seen" value={<Ago iso={incident.firstSeenAt} />} />
                    <DetailRow label="Last seen" value={<Ago iso={incident.lastSeenAt} />} />
                    <DetailRow label="Resolved" value={incident.resolvedAt ? <Ago iso={incident.resolvedAt} /> : ""} />
                  </dl>
                  {evidence && (
                    <details className="mt-3">
                      <summary className="cursor-pointer text-xs font-medium text-muted">Other evidence</summary>
                      <pre
                        tabIndex={0}
                        className="m-0 mt-1.5 overflow-x-auto rounded-lg border border-line bg-inset p-3 font-mono text-xs text-fg"
                      >
                        {JSON.stringify(evidence, null, 2)}
                      </pre>
                    </details>
                  )}
                </DrawerSection>
              </>
            ) : null}
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

// ---------------------------------------------------------------------------
// The tab

const ACTIVE = "active";

export function Incidents({ hubRepoId, repoName = "" }: { hubRepoId: string; repoName?: string }) {
  const { connected, incidentsVersion, reconnectVersion } = useHub();
  const version = incidentsVersion[hubRepoId] ?? 0;

  const [checks, setChecks] = useState<IncidentCheckView[] | null>(null);
  const [incidents, setIncidents] = useState<IncidentView[] | null>(null);
  const [selfIncidents, setSelfIncidents] = useState<IncidentView[] | null>(null);
  const [runners, setRunners] = useState<WatcherRunnerView[] | null>(null);
  const [unsupported, setUnsupported] = useState(false);
  const [forbidden, setForbidden] = useState(false);

  const [statusFilter, setStatusFilter] = useState<string>(ACTIVE);
  const [sourceFilter, setSourceFilter] = useState("");
  const [serviceFilter, setServiceFilter] = useState("");
  const service = serviceFilter.trim();

  const [selectedId, setSelectedId] = useState<string | null>(null);
  const [selectedFallback, setSelectedFallback] = useState<IncidentView | null>(null);
  const triggerRef = useRef<HTMLElement | null>(null);

  /** A 404 other than an unknown repository: a hub that predates the incident API. */
  const unsupportedHub = (err: unknown) => err instanceof ApiError && err.status === 404 && err.code !== "repo-not-found";

  const checksLoad = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          setChecks((await api.watcherChecks(hubRepoId, "", signal)).checks ?? []);
        } catch (err) {
          if (!isAbortError(err) && unsupportedHub(err)) {
            setUnsupported(true);
            return;
          }
          throw err;
        }
      },
      [hubRepoId],
    ),
  );

  const incidentsLoad = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          const data = await api.incidents(
            hubRepoId,
            {
              status: statusFilter === ACTIVE ? "" : (statusFilter as IncidentStatus | ""),
              active: statusFilter === ACTIVE,
              sourceKind: sourceFilter,
              service,
            },
            signal,
          );
          setUnsupported(false);
          setIncidents(data.incidents ?? []);
        } catch (err) {
          if (!isAbortError(err) && unsupportedHub(err)) {
            setUnsupported(true);
            return;
          }
          throw err;
        }
      },
      [hubRepoId, statusFilter, sourceFilter, service],
    ),
  );

  const selfLoad = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          setSelfIncidents((await api.incidents(hubRepoId, { active: true, sourceKind: "self" }, signal)).incidents ?? []);
        } catch (err) {
          if (!isAbortError(err) && unsupportedHub(err)) return;
          throw err;
        }
      },
      [hubRepoId],
    ),
  );

  const runnersLoad = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          const list = (await api.watcherRunners(signal)).runners ?? [];
          // A runner names its repository as configured; the hub repository id is its canonical lowercase owner/repo.
          const names = new Set([hubRepoId, repoName].map((n) => n.trim().toLowerCase()).filter(Boolean));
          setRunners(list.filter((r) => names.has(r.repoName.trim().toLowerCase())));
        } catch (err) {
          if (!isAbortError(err) && err instanceof ApiError && err.status === 404) {
            setRunners(null);
            return;
          }
          throw err;
        }
      },
      [hubRepoId, repoName],
    ),
  );

  useEffect(() => {
    setChecks(null);
    setIncidents(null);
    setSelfIncidents(null);
    setRunners(null);
    setUnsupported(false);
    setForbidden(false);
    setSelectedId(null);
    setSelectedFallback(null);
  }, [hubRepoId]);

  useEffect(() => {
    if (hubRepoId) void checksLoad.reload();
  }, [hubRepoId, checksLoad.reload, version, reconnectVersion]);
  useEffect(() => {
    if (hubRepoId) void incidentsLoad.reload();
  }, [hubRepoId, incidentsLoad.reload, version, reconnectVersion]);
  useEffect(() => {
    if (hubRepoId) void selfLoad.reload();
  }, [hubRepoId, selfLoad.reload, version, reconnectVersion]);
  useEffect(() => {
    if (hubRepoId) void runnersLoad.reload();
  }, [hubRepoId, runnersLoad.reload, version, reconnectVersion]);

  const offline = useMemo(
    () => (selfIncidents ?? []).filter((i) => i.fingerprint.startsWith(RUNNER_OFFLINE_PREFIX) && isIncidentActive(i)),
    [selfIncidents],
  );
  const staleChecks = useMemo(
    () =>
      new Set(
        (selfIncidents ?? [])
          .filter((i) => i.fingerprint.startsWith(CHECK_STALE_PREFIX) && isIncidentActive(i))
          .map((i) => i.checkName || i.fingerprint.slice(CHECK_STALE_PREFIX.length)),
      ),
    [selfIncidents],
  );
  const groups = useMemo(() => groupIncidents(incidents ?? []), [incidents]);

  if (!hubRepoId) {
    return (
      <Panel title="Incidents" icon={Siren}>
        <p className="m-0 px-4 py-4 text-sm text-muted">
          Patrol checks and incidents are tracked for hub-managed repositories. This loop is standalone, so the hub keeps no
          incident ledger for it.
        </p>
      </Panel>
    );
  }

  if (unsupported) {
    return (
      <Panel title="Incidents" icon={Siren}>
        <div role="status" className="px-4 py-4 text-sm text-muted">
          <p className="m-0 font-medium text-fg">This hub does not serve the incident API (HTTP 404).</p>
          <p className="m-0 mt-1">
            Upgrade <code className="font-mono text-xs">lotan-server</code> to see patrol checks, incidents and their
            timelines here.
          </p>
        </div>
      </Panel>
    );
  }

  const refresh = () => {
    void incidentsLoad.reload();
    void selfLoad.reload();
    void checksLoad.reload();
  };
  const disabled = !connected || forbidden;
  const actionProps = { hubRepoId, disabled, onDone: refresh, onForbidden: () => setForbidden(true) };
  const open = (i: IncidentView, trigger: HTMLElement) => {
    triggerRef.current = trigger;
    setSelectedFallback(i);
    setSelectedId(i.incidentId);
  };
  const openById = (incidentId: string, trigger: HTMLElement) => {
    triggerRef.current = trigger;
    const known = [...(incidents ?? []), ...(selfIncidents ?? [])].find((i) => i.incidentId === incidentId) ?? null;
    setSelectedFallback(known);
    setSelectedId(incidentId);
  };
  const select = (incidentId: string) => {
    const known = [...(incidents ?? []), ...(selfIncidents ?? [])].find((i) => i.incidentId === incidentId) ?? null;
    setSelectedFallback(known);
    setSelectedId(incidentId);
  };
  const hasFilter = statusFilter !== ACTIVE || sourceFilter !== "" || service !== "";
  const clearFilters = () => {
    setStatusFilter(ACTIVE);
    setSourceFilter("");
    setServiceFilter("");
  };
  const tally = checks ? checkTally(checks) : "";

  return (
    <div>
      <p className="m-0 mb-3 text-xs text-muted">
        Patrol checks and incidents of <span className="font-mono text-fg">{hubRepoId}</span>. Resolve, Suppress and Run check
        need the operator or admin role; Tier 1 remediation cards are decided under{" "}
        <Link to="/supervisors" className="underline">
          Pending approvals
        </Link>
        .
      </p>

      {forbidden && (
        <p role="status" className="m-0 mb-4 rounded-lg border border-warn/45 bg-warn-tint px-3 py-2 text-[0.8125rem] text-fg">
          The hub refused an incident action for this sign-in, so Resolve, Suppress and Run check are turned off here: they
          need the operator or admin role for this repository. Everything stays readable.
        </p>
      )}

      <RunnerOfflineBanner incidents={offline} onOpen={open} />

      <Panel
        title="Check health"
        icon={Activity}
        count={checks?.length}
        badge={
          <div className="flex flex-wrap items-center gap-2">
            {tally && <span className="text-xs text-muted">{tally}</span>}
            <RunnersPill runners={runners} />
          </div>
        }
      >
        <LoadError
          error={checksLoad.error ? `Checks: ${checksLoad.error}` : ""}
          what="patrol checks"
          onRetry={() => void checksLoad.reload()}
          busy={checksLoad.loading}
          className="px-4 pt-3"
        />
        <LoadError
          error={runnersLoad.error ? `Watcher runners: ${runnersLoad.error}` : ""}
          what="watcher runners"
          onRetry={() => void runnersLoad.reload()}
          busy={runnersLoad.loading}
          className="px-4 pt-3"
        />
        {checks === null ? (
          !checksLoad.error && (
            <div role="status" aria-label="Loading patrol checks…" className="[display:grid] grid-cols-1 gap-2 px-4 py-3 sm:grid-cols-2 lg:grid-cols-3">
              <Skeleton className="h-28" />
              <Skeleton className="h-28" />
              <Skeleton className="h-28" />
            </div>
          )
        ) : checks.length === 0 ? (
          <p className="m-0 px-4 py-4 text-sm text-muted">No patrol check has reported for this repository yet.</p>
        ) : (
          <ul aria-label="Patrol checks" className="m-0 [display:grid] list-none grid-cols-1 gap-2 p-0 px-4 py-3 sm:grid-cols-2 lg:grid-cols-3">
            {checks.map((c) => (
              <CheckCard
                key={c.checkName}
                hubRepoId={hubRepoId}
                check={c}
                stale={staleChecks.has(c.checkName)}
                disabled={disabled}
                onForbidden={actionProps.onForbidden}
                onOpenIncident={openById}
              />
            ))}
          </ul>
        )}
      </Panel>

      <Panel
        title="Incidents"
        icon={Siren}
        count={incidents?.length}
        badge={
          hasFilter ? (
            <Button size="sm" variant="ghost" onClick={clearFilters}>
              Clear filters
            </Button>
          ) : undefined
        }
      >
        <div className="flex flex-wrap items-center gap-2 border-b border-line px-4 py-3">
          <select aria-label="Filter by status" value={statusFilter} onChange={(e) => setStatusFilter(e.target.value)} className={FIELD}>
            <option value={ACTIVE}>Active</option>
            <option value="">All statuses</option>
            {STATUS_ORDER.map((s) => (
              <option key={s} value={s}>
                {INCIDENT_STATUSES[s].label}
              </option>
            ))}
          </select>
          <select aria-label="Filter by source" value={sourceFilter} onChange={(e) => setSourceFilter(e.target.value)} className={FIELD}>
            <option value="">All sources</option>
            {Object.entries(SOURCE_KINDS).map(([k, label]) => (
              <option key={k} value={k}>
                {label}
              </option>
            ))}
          </select>
          <input
            type="search"
            aria-label="Filter by service"
            placeholder="service (e.g. prowlarr)"
            value={serviceFilter}
            onChange={(e) => setServiceFilter(e.target.value)}
            className={cx(FIELD, "min-w-[min(14rem,100%)] flex-1")}
          />
        </div>
        <LoadError
          error={incidentsLoad.error ? `Incidents: ${incidentsLoad.error}` : ""}
          what="incidents"
          onRetry={() => void incidentsLoad.reload()}
          busy={incidentsLoad.loading}
          className="px-4 pt-3"
        />
        {incidents === null ? (
          !incidentsLoad.error && (
            <div role="status" aria-label="Loading incidents…" className="flex flex-col gap-2 px-4 py-4">
              <Skeleton className="h-16" />
              <Skeleton className="h-16" />
            </div>
          )
        ) : incidents.length === 0 ? (
          <p className="m-0 px-4 py-4 text-sm text-muted">
            {hasFilter
              ? "No incident matches the current filters."
              : "No active incident: every patrol check that reported is healthy or suppressed."}
          </p>
        ) : (
          <ul aria-label="Incidents" className="m-0 list-none divide-y divide-line p-0 px-4">
            {groups.map((g) => (
              <li key={g.root.incidentId}>
                <IncidentRow incident={g.root} childCount={g.children.length} nested={false} actionProps={actionProps} onOpen={open} />
                {g.children.length > 0 && (
                  <ul
                    aria-label={`Blast radius of ${g.root.title || g.root.incidentId}`}
                    className="m-0 mb-3 ml-1 list-none divide-y divide-line border-l-2 border-accent/40 p-0 pl-4"
                  >
                    {g.children.map((c) => (
                      <li key={c.incidentId}>
                        <IncidentRow incident={c} childCount={0} nested actionProps={actionProps} onOpen={open} />
                      </li>
                    ))}
                  </ul>
                )}
              </li>
            ))}
          </ul>
        )}
      </Panel>

      <IncidentDrawer
        hubRepoId={hubRepoId}
        incidentId={selectedId}
        fallback={selectedFallback}
        actionProps={actionProps}
        onSelect={select}
        onClose={() => setSelectedId(null)}
        returnFocusTo={triggerRef}
      />
    </div>
  );
}
