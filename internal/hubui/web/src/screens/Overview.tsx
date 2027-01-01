// The fleet at a glance: a KPI strip (Needs you counts sev1 alerts and
// owner-only decisions), the escalations that need you (from each flagged
// supervisor's runtime), the supervisors, the hub-dispatched
// shared repositories (drains with their no-auto allowances, leases and
// workers by hubRepoId) and every registered loop, one card each.
import {
  Activity,
  Bot,
  Check,
  CircleAlert,
  MessageCircleQuestion,
  Radar,
  Server,
  ShieldAlert,
  Siren,
  SquareTerminal,
  Trash2,
  TriangleAlert,
  type LucideIcon,
} from "lucide-react";
import { useCallback, useEffect, useId, useRef, useState, type ReactNode } from "react";
import { api, ApiError } from "../api";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { DeployAuthPanel } from "../components/DeployAuthPanel";
import { DecisionNeededBadge, isEscalationSev1, NeedsYouFacts, Sev1Badge } from "../components/EscalationFacts";
import {
  clientRepoScope,
  isBuildClient,
  isEscalationNeedsYou,
  isLive,
  isSupervisorAdminToken,
  isSupervisorDegraded,
  isSupervisorLive,
  isWatcherRunner,
  partitionClients,
  repoLabel,
  supervisorAttentionCount,
  useHub,
} from "../hub";
import { Link, pathOf } from "../router";
import { Ago, Button, buttonClass, cx, LoadError, useLoad } from "../ui";
import { activeHubDrains, Pill, SharedDrainForms, SharedDrainList, type Tone } from "./SharedDrains";
import type {
  ClientInfo,
  HubDrainEntry,
  HubRepoInfo,
  LeaseInfo,
  RepoState,
  SupervisorEscalation,
  SupervisorInfo,
  WatcherRunnerView,
  WorkerCapabilities,
} from "../types";

/** A live/stale pill with a non-color cue (filled vs hollow dot). */
function LivePill({ live }: { live: boolean }) {
  return (
    <Pill tone={live ? "ok" : "neutral"}>
      <span aria-hidden="true" className={cx("size-1.5 rounded-full", live ? "bg-ok" : "border border-current")} />
      {live ? "live" : "stale"}
    </Pill>
  );
}

/** A 3-state supervisor status pill (live/degraded/stale) with non-color cues. */
export function SupervisorStatusPill({ supervisor }: { supervisor: SupervisorInfo }) {
  if (isSupervisorLive(supervisor)) {
    return (
      <Pill tone="ok">
        <span aria-hidden="true" className="size-1.5 rounded-full bg-ok" />
        live
      </Pill>
    );
  }
  if (isSupervisorDegraded(supervisor)) {
    return (
      <Pill tone="warn" title={supervisor.degradedReason || undefined}>
        <TriangleAlert aria-hidden="true" className="size-3" />
        degraded
      </Pill>
    );
  }
  return (
    <Pill tone="neutral">
      <span aria-hidden="true" className="size-1.5 rounded-full border border-current" />
      stale
    </Pill>
  );
}

const SUBHEAD = "m-0 mb-2 text-xs font-semibold tracking-wide text-muted uppercase";
const ROW_LIST = "m-0 list-none divide-y divide-line rounded-lg border border-line bg-inset p-0";

/** A screen section: an h2 with an optional count and trailing actions. */
function Block({
  id: sectionId,
  title,
  count,
  hot,
  description,
  actions,
  children,
}: {
  id?: string;
  title: string;
  count?: number;
  /** Paints a non-zero count as waiting on the operator. */
  hot?: boolean;
  description?: ReactNode;
  actions?: ReactNode;
  children: ReactNode;
}) {
  const headingId = useId();
  return (
    <section id={sectionId} aria-labelledby={headingId} className="mt-8 scroll-mt-4 first:mt-0">
      <div className="mb-3 flex flex-wrap items-end justify-between gap-x-4 gap-y-2">
        <div className="min-w-0">
          <h2 id={headingId} className="m-0 flex items-center gap-2 text-base font-semibold">
            {title}
            {count !== undefined && (
              <span
                className={cx(
                  "rounded-full px-2 text-xs font-semibold tabular-nums",
                  hot && count > 0 ? "bg-danger-solid text-on-accent" : "bg-neutral-tint text-fg",
                )}
              >
                {count}
              </span>
            )}
          </h2>
          {description && <p className="m-0 mt-0.5 text-[0.8125rem] text-muted">{description}</p>}
        </div>
        {actions}
      </div>
      {children}
    </section>
  );
}

/** Totals over live repository build clients' latest state (never watcher runners). */
function fleetTotals(clients: ClientInfo[], states: Record<string, RepoState>) {
  let running = 0;
  let attention = 0;
  let questions = 0;
  let approvals = 0;
  let busyRepos = 0;
  for (const c of clients) {
    if (!isBuildClient(c) || !isLive(c)) continue;
    const fleet = states[c.clientId]?.board?.fleet;
    if (!fleet) continue;
    running += fleet.inProgress.length;
    attention += fleet.attention.length;
    questions += fleet.questions.length;
    approvals += fleet.researchApprovals.length;
    if (fleet.inProgress.length > 0) busyRepos++;
  }
  return { running, attention, questions, approvals, busyRepos };
}

function Kpi({
  label,
  value,
  hint,
  icon: Icon,
  tone,
}: {
  label: string;
  value: ReactNode;
  hint: ReactNode;
  icon: LucideIcon;
  tone?: "warn" | "danger";
}) {
  return (
    <div
      className={cx(
        "relative min-w-0 rounded-lg border bg-panel px-4 py-3",
        tone === "warn" ? "border-warn/50" : tone === "danger" ? "border-danger/60 bg-danger-tint" : "border-line",
      )}
    >
      <dt className="flex items-center gap-1.5 text-xs font-medium text-muted">
        <Icon
          aria-hidden="true"
          className={cx("size-3.5 shrink-0", tone === "warn" && "text-warn", tone === "danger" && "text-danger")}
        />
        {label}
      </dt>
      <dd
        className={cx(
          "m-0 mt-1 text-2xl leading-tight font-semibold tabular-nums",
          tone === "warn" && "text-warn",
          tone === "danger" && "text-danger",
        )}
      >
        {value}
      </dd>
      <dd className="m-0 text-xs text-muted">{hint}</dd>
    </div>
  );
}

function KpiStrip() {
  const { clients, supervisors, states } = useHub();
  const { buildClients } = partitionClients(clients);
  const live = buildClients.filter((c) => isLive(c)).length;
  const t = fleetTotals(buildClients, states);
  const liveSups = supervisors.filter((s) => isSupervisorLive(s)).length;
  const degradedSups = supervisors.filter((s) => isSupervisorDegraded(s)).length;
  const supApprovals = supervisors.reduce((n, s) => n + (s.pendingApprovals ?? 0), 0);
  // Only escalations the hub flags as needs-you (sev1 alerts and owner-only
  // decisions) wait on a person; the digest (everything else, parked and
  // triaging included) never does.
  const needsYou = supervisorAttentionCount({ supervisors });
  const digest = supervisors.reduce((n, s) => n + (s.digestEscalations ?? 0), 0);
  const supNotes = [
    degradedSups > 0 && `${degradedSups} degraded`,
    supApprovals > 0 && `${supApprovals} ${supApprovals === 1 ? "approval" : "approvals"}`,
    digest > 0 && `${digest} in digest`,
  ].filter(Boolean);
  const pending = t.questions + t.approvals;
  return (
    <section aria-label="Fleet summary">
    <dl className="m-0 [display:grid] grid-cols-2 gap-3 sm:grid-cols-3 xl:grid-cols-6">
      <Kpi
        label="Needs you"
        icon={Siren}
        value={needsYou}
        hint={needsYou > 0 ? `${needsYou === 1 ? "incident or decision" : "incidents or decisions"}, act now` : "nothing urgent"}
        tone={needsYou > 0 ? "danger" : undefined}
      />
      <Kpi
        label="Live loops"
        icon={Server}
        value={
          <>
            {live}
            <span className="text-base font-medium text-muted">/{buildClients.length}</span>
          </>
        }
        hint={buildClients.length - live > 0 ? `${buildClients.length - live} stale` : "all connected"}
      />
      <Kpi
        label="Active runs"
        icon={Activity}
        value={t.running}
        hint={`in ${t.busyRepos} ${t.busyRepos === 1 ? "repository" : "repositories"}`}
      />
      <Kpi
        label="Needs attention"
        icon={CircleAlert}
        value={t.attention}
        hint={t.attention > 0 ? "blocked, exhausted or stalled" : "nothing stuck"}
        tone={t.attention > 0 ? "warn" : undefined}
      />
      <Kpi
        label="Pending input"
        icon={MessageCircleQuestion}
        value={pending}
        hint={`${t.questions} ${t.questions === 1 ? "question" : "questions"} · ${t.approvals} research`}
        tone={pending > 0 ? "warn" : undefined}
      />
      <Kpi
        label="Live supervisors"
        icon={Bot}
        value={
          <>
            {liveSups}
            <span className="text-base font-medium text-muted">/{supervisors.length}</span>
          </>
        }
        hint={supNotes.length > 0 ? supNotes.join(" · ") : "all quiet"}
        tone={degradedSups > 0 ? "warn" : undefined}
      />
    </dl>
    </section>
  );
}

function SupervisorCard({
  supervisor,
  clientsById,
}: {
  supervisor: SupervisorInfo;
  clientsById: Map<string, ClientInfo>;
}) {
  const degraded = isSupervisorDegraded(supervisor);
  const attachClient = supervisor.terminalClientId ? clientsById.get(supervisor.terminalClientId) : undefined;
  const canAttach = Boolean(supervisor.terminalClientId && supervisor.terminalId && isLive(attachClient));
  const approvals = supervisor.pendingApprovals ?? 0;
  const needsYou = supervisor.needsYouEscalations ?? 0;
  const digest = supervisor.digestEscalations ?? 0;
  return (
    <article
      className={cx(
        "flex min-w-0 flex-col gap-1.5 rounded-lg border bg-panel p-4",
        degraded ? "border-warn/50" : "border-line",
      )}
    >
      <header className="flex items-start justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <Link
            to={pathOf("supervisors", supervisor.supervisorId)}
            className="truncate text-[0.9375rem] font-semibold"
            title={supervisor.supervisorId}
          >
            {supervisor.host || supervisor.supervisorId}
          </Link>
          <SupervisorStatusPill supervisor={supervisor} />
          {isSupervisorAdminToken(supervisor) && (
            <Pill tone="warn" title="Connected with an admin token instead of a scoped supervisor token">
              <ShieldAlert aria-hidden="true" className="size-3" />
              Admin token
            </Pill>
          )}
          {needsYou > 0 && (
            <Pill tone="danger">
              <Siren aria-hidden="true" className="size-3" />
              {needsYou} needs you
            </Pill>
          )}
          {approvals > 0 && <Pill tone="neutral">{approvals} pending</Pill>}
          {digest > 0 && <Pill tone="neutral">{digest} in digest</Pill>}
        </div>
        {canAttach && (
          <Link
            className={buttonClass("secondary", "sm", "no-underline hover:no-underline")}
            to={pathOf(
              "terminals",
              supervisor.terminalClientId,
              supervisor.terminalMachine || "local",
              supervisor.terminalId,
            )}
          >
            <SquareTerminal aria-hidden="true" className="size-3.5" />
            Attach
          </Link>
        )}
      </header>
      {degraded && supervisor.degradedReason && (
        <p className="m-0 flex items-start gap-1.5 text-[0.8125rem] text-warn">
          <TriangleAlert aria-hidden="true" className="mt-0.5 size-3.5 shrink-0" />
          <span className="min-w-0 break-words">{supervisor.degradedReason}</span>
        </p>
      )}
      {supervisor.statusText && <p className="m-0 text-sm">{supervisor.statusText}</p>}
      <p className="m-0 text-xs text-muted">
        <span className="font-mono">{supervisor.supervisorId}</span>
        {supervisor.lastSeen && (
          <>
            {" · seen "}
            <Ago iso={supervisor.lastSeen} />
          </>
        )}
      </p>
    </article>
  );
}

/**
 * The needs-you escalations of each supervisor the hub flags, from its
 * runtime state; refetched when a flagged supervisor's counts change or the
 * stream reconnects. A supervisor maps to null when its runtime has no state
 * to show (404 before its first push, 409 while offline). Nothing is fetched
 * while no supervisor has a needs-you escalation.
 */
function useNeedsYou(flagged: SupervisorInfo[]) {
  const { reconnectVersion } = useHub();
  const [rows, setRows] = useState<Record<string, SupervisorEscalation[] | null>>({});
  const key = JSON.stringify(
    flagged.map((s) => [s.supervisorId, s.needsYouEscalations ?? 0, s.openEscalations ?? 0, s.digestEscalations ?? 0]),
  );
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        const ids = (JSON.parse(key) as [string][]).map(([id]) => id);
        const states = await Promise.all(ids.map((id) => api.supervisorRuntime(id, signal)));
        const next: Record<string, SupervisorEscalation[] | null> = {};
        ids.forEach((id, i) => {
          const st = states[i];
          next[id] = st ? (st.escalations ?? []).filter(isEscalationNeedsYou) : null;
        });
        setRows(next);
      },
      [key],
    ),
  );
  useEffect(() => {
    void reload();
  }, [reload, reconnectVersion]);
  return { rows, error, loading, reload };
}

/** One needs-you escalation on the Overview: its facts and a link to the supervisor that can act on it. */
function NeedsYouCard({ escalation: e, supervisor, label }: {
  escalation: SupervisorEscalation;
  supervisor: SupervisorInfo;
  label: string;
}) {
  const summaryId = useId();
  const badge = e.flow ? `${e.flow}/${e.kind}` : e.kind;
  const sev1 = isEscalationSev1(e);
  return (
    <article
      aria-labelledby={summaryId}
      className={cx(
        "min-w-0 rounded-lg border border-l-4 bg-panel p-4",
        sev1 ? "border-danger/60 border-l-danger-solid" : "border-warn/50 border-l-warn",
      )}
    >
      <p className="m-0 flex flex-wrap items-center gap-1.5 text-xs text-muted">
        {sev1 ? <Sev1Badge /> : <DecisionNeededBadge />}
        <span className="font-medium text-fg">{badge}</span>
        {e.repo && (
          <>
            <span aria-hidden="true">·</span>
            <span className="font-mono break-all">{e.repo}</span>
          </>
        )}
        {e.target && (
          <>
            <span aria-hidden="true">·</span>
            <span className="font-mono break-all">{e.target}</span>
          </>
        )}
        <span aria-hidden="true">·</span>
        <Ago iso={e.createdAt} />
      </p>
      <NeedsYouFacts escalation={e} summaryId={summaryId} />
      <p className="m-0 mt-3">
        <Link
          to={pathOf("supervisors", supervisor.supervisorId)}
          className={buttonClass("primary", "sm", "no-underline hover:no-underline")}
        >
          Respond on {label}
        </Link>
      </p>
    </article>
  );
}

/**
 * Escalations that need you first (sev1 incidents and owner-only decisions):
 * what happened, what is at risk, the one thing to do and what changed, for
 * every supervisor the hub flags. Hidden while nothing needs the operator;
 * the digest never shows here.
 */
function NeedsYou() {
  const { supervisors } = useHub();
  const flagged = supervisors.filter((s) => (s.needsYouEscalations ?? 0) > 0);
  const { rows, error, loading, reload } = useNeedsYou(flagged);
  const total = supervisorAttentionCount({ supervisors });
  if (total === 0) return null;
  return (
    <Block
      title="Needs you"
      count={total}
      hot
      description="Sev1 incidents and owner decisions only. Everything else is in each supervisor's digest and is not waiting on you."
    >
      <LoadError
        error={error && `Needs you: ${error}`}
        what="needs-you escalations"
        onRetry={() => void reload()}
        busy={loading}
        className="mb-3"
      />
      <div className="[display:grid] grid-cols-[repeat(auto-fill,minmax(min(30rem,100%),1fr))] gap-3">
        {flagged.flatMap((s) => {
          const label = s.host || s.supervisorId;
          const list = rows[s.supervisorId];
          if (list && list.length > 0) {
            return list.map((e) => <NeedsYouCard key={`${s.supervisorId}/${e.id}`} escalation={e} supervisor={s} label={label} />);
          }
          const n = s.needsYouEscalations ?? 0;
          return [
            <article
              key={s.supervisorId}
              aria-label={`Needs you on ${label}`}
              className="flex min-w-0 flex-wrap items-center justify-between gap-3 rounded-lg border border-l-4 border-danger/60 border-l-danger-solid bg-panel p-4"
            >
              <p className="m-0 flex flex-wrap items-center gap-2 text-sm">
                <Pill tone="danger">
                  <Siren aria-hidden="true" className="size-3" />
                  {n} needs you
                </Pill>
                {list === undefined && !error
                  ? `Loading ${n === 1 ? "the escalation" : `${n} escalations`} on ${label}…`
                  : `${n} ${n === 1 ? "escalation" : "escalations"} on ${label}; details are on the supervisor.`}
              </p>
              <Link
                to={pathOf("supervisors", s.supervisorId)}
                className={buttonClass("primary", "sm", "no-underline hover:no-underline")}
              >
                Respond on {label}
              </Link>
            </article>,
          ];
        })}
      </div>
    </Block>
  );
}

/** One count on a client card; null is a count not known yet. */
function Stat({ label, n, warn }: { label: string; n: number | null; warn?: boolean }) {
  const hot = Boolean(warn && n !== null && n > 0);
  return (
    <div className="flex min-w-0 flex-col justify-end">
      <dt className="text-[0.6875rem] leading-tight break-words text-muted">{label}</dt>
      <dd className={cx("m-0 text-lg leading-tight font-semibold tabular-nums", hot && "text-warn")}>
        {n ?? (
          <>
            <span aria-hidden="true" className="text-muted">
              –
            </span>
            <span className="sr-only">not loaded</span>
          </>
        )}
      </dd>
    </div>
  );
}

/**
 * A client card's counts. A worker-mode loop's drains are the hub's shared
 * drains (sharedDrains: their active count, null until loaded), never the
 * stale drain list of its local journal.
 */
function Counts({ state, sharedDrains }: { state: RepoState | undefined; sharedDrains?: number | null }) {
  if (!state) return <p className="m-0 mt-3 text-[0.8125rem] text-muted">No state pushed yet.</p>;
  const fleet = state.board?.fleet;
  const drains =
    sharedDrains !== undefined ? sharedDrains : (state.board?.drains ?? []).filter((d) => !d.done || d.closeout).length;
  return (
    <dl className="m-0 mt-3 [display:grid] grid-cols-5 gap-x-1 gap-y-2 border-t border-line pt-3">
      <Stat label="Running" n={fleet?.inProgress.length ?? 0} />
      <Stat label="Attention" n={fleet?.attention.length ?? 0} warn />
      <Stat label="Questions" n={fleet?.questions.length ?? 0} warn />
      <Stat label="Drains" n={drains} />
      <Stat label="Closed 24h" n={state.closedThisSession.length} />
    </dl>
  );
}

/** Surfaces the hub's 409 client-live as a sentence. */
async function forgetClient(clientId: string) {
  try {
    await api.forget(clientId);
  } catch (err) {
    if (err instanceof ApiError && err.code === "client-live") {
      throw new Error("The client reconnected and is live again, so the hub keeps it.");
    }
    throw err;
  }
}

/** The Forget control for a stale client: an accessible confirmation, then DELETE. */
export function ForgetClient({
  client,
  label,
  onForgotten,
  size = "sm",
}: {
  client: ClientInfo;
  label: string;
  onForgotten?: () => void;
  size?: "sm" | "md";
}) {
  return (
    <ConfirmDialog
      trigger={
        <Button variant="ghost" size={size} aria-label={`Forget ${label}`} className="hover:text-danger">
          <Trash2 aria-hidden="true" className="size-3.5" />
          Forget
        </Button>
      }
      title={`Forget ${label}?`}
      description={
        <>
          The hub drops this {isWatcherRunner(client) ? "stale watcher runner" : "stale loop"} on{" "}
          <strong className="text-fg">{client.host || "its host"}</strong> (
          <span className="font-mono">{client.clientId}</span>)
          {isWatcherRunner(client) ? "." : " and its last pushed state."} If it reconnects later, it registers again.
        </>
      }
      confirmLabel="Forget client"
      onConfirm={async () => {
        await forgetClient(client.clientId);
        onForgotten?.();
      }}
    />
  );
}

export function RepoCard({
  client,
  label,
  state,
  sharedDrains,
}: {
  client: ClientInfo;
  label: string;
  state: RepoState | undefined;
  /** A worker-mode loop's active shared drains (null until loaded); unset for a standalone loop. */
  sharedDrains?: number | null;
}) {
  const live = isLive(client);
  const sched = state?.board?.scheduler;
  return (
    <article
      className={cx(
        "flex min-w-0 flex-col rounded-lg border bg-panel p-4",
        sched?.failing ? "border-danger/50" : "border-line",
      )}
    >
      <header className="flex items-start justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <Link
            to={pathOf("repos", client.clientId)}
            className="min-w-0 truncate text-[0.9375rem] font-semibold"
            title={client.repoKey || client.clientId}
          >
            {label}
          </Link>
          <LivePill live={live} />
          {client.mode === "worker" && <Pill tone="accent">worker</Pill>}
        </div>
        {!live && <ForgetClient client={client} label={label} />}
      </header>
      <p className="m-0 mt-1 truncate text-xs text-muted">
        {client.host} · {client.clientVersion} · seen <Ago iso={client.lastSeen} />
      </p>
      {sched?.failing && (
        <p className="m-0 mt-2 flex items-start gap-1.5 text-[0.8125rem] text-danger">
          <TriangleAlert aria-hidden="true" className="mt-0.5 size-3.5 shrink-0" />
          <span className="min-w-0 break-words">Scheduler failing: {sched.error}</span>
        </p>
      )}
      <Counts state={state} sharedDrains={sharedDrains} />
    </article>
  );
}

/** The anchor id of one hub repository's panel; RepoPage links to it. */
export const hubRepoAnchor = (hubRepoId: string) => `hub-${hubRepoId}`;

function Capabilities({ caps }: { caps: WorkerCapabilities | null | undefined }) {
  if (!caps) return <span className="text-xs text-muted">capabilities unknown</span>;
  const platform = [caps.os, caps.arch].filter(Boolean).join("/");
  const groups: [string, string[]][] = [
    ["harness", caps.harnesses ?? []],
    ["provider", caps.providers ?? []],
    ["model", caps.models ?? []],
    ["platform", platform ? [platform] : []],
    ["tag", caps.tags ?? []],
  ];
  return (
    <ul aria-label="Capabilities" className="m-0 flex list-none flex-wrap gap-1 p-0">
      {groups.flatMap(([kind, values]) =>
        values.map((v) => (
          <li
            key={`${kind}:${v}`}
            title={kind}
            className="rounded-full border border-line bg-elevated px-2 text-[0.75rem] leading-5 text-fg"
          >
            {v}
          </li>
        )),
      )}
    </ul>
  );
}

/** Worker-mode loops attached for one hub repository, with free slots (never watcher runners). */
export function WorkerList({ workers }: { workers: ClientInfo[] }) {
  const buildWorkers = workers.filter(isBuildClient);
  if (buildWorkers.length === 0) return <p className="m-0 text-[0.8125rem] text-muted">No worker is attached.</p>;
  return (
    <ul className={ROW_LIST}>
      {buildWorkers.map((w) => (
        <li key={w.clientId} className="flex flex-col gap-1.5 px-3 py-2.5">
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            <Link to={pathOf("repos", w.clientId)} className="font-medium">
              {w.host || w.clientId}
            </Link>
            <LivePill live={isLive(w)} />
            <span className="text-xs text-muted tabular-nums">
              {w.freeSlots ?? 0} free
              {w.capabilities?.maxSlots ? ` / ${w.capabilities.maxSlots}` : ""} · {w.activeLeases ?? 0} leased
            </span>
          </div>
          <Capabilities caps={w.capabilities} />
        </li>
      ))}
    </ul>
  );
}

const LEASE_TONE: Record<string, Tone> = { active: "ok", pending_ack: "accent", completing: "accent" };

function LeaseRow({ lease, worker, onAborted }: { lease: LeaseInfo; worker: string; onAborted: () => void }) {
  return (
    <li className="flex flex-wrap items-center gap-x-3 gap-y-1.5 px-3 py-2.5">
      <div className="flex min-w-0 flex-1 flex-wrap items-center gap-x-2 gap-y-1">
        <span className="font-mono text-[0.8125rem]">{lease.beadId}</span>
        <Pill tone={LEASE_TONE[lease.state] ?? "neutral"}>{lease.state.replace("_", " ")}</Pill>
        <span className="text-xs text-muted">
          {worker} · token #{lease.fencingToken} · claimed <Ago iso={lease.claimedAt} />
        </span>
      </div>
      <ConfirmDialog
        trigger={
          <Button variant="secondary" size="sm" aria-label={`Abort lease on ${lease.beadId}`}>
            Abort
          </Button>
        }
        title={`Abort the lease on ${lease.beadId}?`}
        description={
          <>
            The hub releases <span className="font-mono">{lease.beadId}</span> for re-dispatch and orders{" "}
            <strong className="text-fg">{worker}</strong> to kill its run. Work in its worktree that is not pushed is
            lost.
          </>
        }
        confirmLabel="Abort lease"
        reasonLabel="Reason"
        onConfirm={async (reason) => {
          await api.abortLease(lease.leaseId, reason);
          onAborted();
        }}
      />
    </li>
  );
}


function SharedRepoPanel({
  repo,
  drains,
  leases,
  workers,
  clientsById,
  reload,
}: {
  repo: HubRepoInfo;
  drains: HubDrainEntry[];
  leases: LeaseInfo[];
  workers: ClientInfo[];
  clientsById: Map<string, ClientInfo>;
  reload: () => void;
}) {
  const headingId = useId();
  return (
    <article
      aria-labelledby={headingId}
      id={hubRepoAnchor(repo.hubRepoId)}
      className="min-w-0 scroll-mt-4 rounded-xl border border-line bg-panel"
    >
      <header className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-3">
        <div className="min-w-0">
          <h3 id={headingId} className="m-0 flex flex-wrap items-center gap-2 text-[0.9375rem] font-semibold">
            <span className="min-w-0 break-all">{repo.hubRepoId}</span>
            {repo.tracker &&
              (repo.tracker.ok ? (
                <Pill tone="ok">
                  <Check aria-hidden="true" className="size-3" />
                  tracker ok
                </Pill>
              ) : (
                <Pill tone="danger" title={repo.tracker.error}>
                  <TriangleAlert aria-hidden="true" className="size-3" />
                  tracker down
                </Pill>
              ))}
          </h3>

          <p className="m-0 mt-0.5 text-xs break-all text-muted">
            Dolt {repo.doltHost}:{repo.doltPort}/{repo.doltDatabase}
            {repo.configOverride ? " · pinned by repos config" : ""}
          </p>
        </div>
      </header>
      <div className="flex flex-col gap-5 p-4">
        {repo.deployAuth && (
          <DeployAuthPanel hubRepoId={repo.hubRepoId} status={repo.deployAuth} variant="card" onChanged={reload} />
        )}
        <div>
          <h4 className={SUBHEAD}>Shared drains</h4>
          <SharedDrainList hubRepoId={repo.hubRepoId} drains={drains} onChanged={reload} variant="card" />
          <SharedDrainForms hubRepoId={repo.hubRepoId} drains={drains} onChanged={reload} />
        </div>
        <div className="[display:grid] gap-5 xl:grid-cols-2">
          <div className="min-w-0">
            <h4 className={SUBHEAD}>Leases ({leases.length})</h4>
            {leases.length === 0 ? (
              <p className="m-0 text-[0.8125rem] text-muted">No bead is leased.</p>
            ) : (
              <ul className={ROW_LIST}>
                {leases.map((l) => {
                  const w = clientsById.get(l.workerClientId);
                  return (
                    <LeaseRow key={l.leaseId} lease={l} worker={w?.host || l.workerClientId} onAborted={reload} />
                  );
                })}
              </ul>
            )}
          </div>
          <div className="min-w-0">
            <h4 className={SUBHEAD}>Workers ({workers.filter(isBuildClient).length})</h4>
            <WorkerList workers={workers} />
          </div>
        </div>
      </div>
    </article>
  );
}

interface Shared {
  repos: HubRepoInfo[];
  drains: Record<string, HubDrainEntry[]>;
  leases: LeaseInfo[];
}

/**
 * Hub-managed repositories with their shared drains, leases and deploy
 * authorization; refreshed on drains, leases, deploy-auth and release-train
 * (its deploy hold) events and on a reconnect. The Overview loads it once for
 * the shared-repository panels and the worker cards' drain counts.
 */
function useSharedRepos() {
  const { sharedVersion, deployAuthVersion, reconnectVersion } = useHub();
  const [shared, setShared] = useState<Shared | null>(null);
  // Overlapping loads (a burst of drains/leases events): a newer one aborts the older.
  const { error, loading, reload } = useLoad(
    useCallback(async (signal: AbortSignal) => {
      const [{ repos }, { leases }] = await Promise.all([api.hubRepos(signal), api.leases("", signal)]);
      const lists = await Promise.all((repos ?? []).map((r) => api.hubDrains(r.hubRepoId, signal)));
      const drains: Record<string, HubDrainEntry[]> = {};
      (repos ?? []).forEach((r, i) => (drains[r.hubRepoId] = lists[i].drains ?? []));
      setShared({ repos: repos ?? [], drains, leases: leases ?? [] });
    }, []),
  );
  useEffect(() => {
    void reload();
  }, [reload, sharedVersion, deployAuthVersion, reconnectVersion]);
  return { shared, error, loading, reload };
}

type SharedLoad = ReturnType<typeof useSharedRepos>;

/** Hub-managed repositories, grouped by hubRepoId. */
function SharedRepos({ shared, error, loading, reload }: SharedLoad) {
  const { clients } = useHub();
  // RepoPage links to /#hub-<id>: scroll to the panel once it exists, once per
  // hash, so later refreshes do not yank the page back while the operator reads.
  const scrolledHashRef = useRef("");
  useEffect(() => {
    const hash = window.location.hash;
    if (!shared || !hash || hash === scrolledHashRef.current) return;
    let target: string;
    try {
      target = decodeURIComponent(hash.slice(1));
    } catch {
      return;
    }
    const el = document.getElementById(target);
    if (!el) return;
    scrolledHashRef.current = hash;
    el.scrollIntoView?.();
  }, [shared]);
  if (error) {
    return (
      <Block title="Shared hub repositories">
        <LoadError
          error={`Shared repositories: ${error}`}
          what="shared repositories"
          onRetry={() => void reload()}
          busy={loading}
        />
      </Block>
    );
  }
  if (!shared || shared.repos.length === 0) return null;
  const clientsById = new Map(clients.map((c) => [c.clientId, c]));
  return (
    <Block
      title="Shared hub repositories"
      count={shared.repos.length}
      description="Drains the hub dispatches to worker loops, with their leases and workers."
    >
      <div className="flex flex-col gap-4">
        {shared.repos.map((r) => (
          <SharedRepoPanel
            key={r.hubRepoId}
            repo={r}
            drains={shared.drains[r.hubRepoId] ?? []}
            leases={shared.leases.filter((l) => l.hubRepoId === r.hubRepoId)}
            workers={clients.filter((c) => isBuildClient(c) && c.mode === "worker" && c.hubRepoId === r.hubRepoId)}
            clientsById={clientsById}
            reload={() => void reload()}
          />
        ))}
      </div>
    </Block>
  );
}

/** Best-effort runtime metadata from GET /api/v1/watcher/runners (plugins, tags, active jobs). */
function useWatcherRunnersRuntime(runnerKey: string) {
  const { reconnectVersion } = useHub();
  const [byId, setById] = useState<Record<string, WatcherRunnerView>>({});
  useEffect(() => {
    if (!runnerKey) {
      setById({});
      return;
    }
    const ac = new AbortController();
    void api
      .watcherRunners(ac.signal)
      .then((res) => {
        const next: Record<string, WatcherRunnerView> = {};
        for (const r of res.runners ?? []) next[r.clientId] = r;
        setById(next);
      })
      .catch(() => {
        // Enrichment is optional: ClientInfo already supplies host, status, repo scope and any capabilities.
      });
    return () => ac.abort();
  }, [runnerKey, reconnectVersion]);
  return byId;
}

/** Collects display badges for a watcher runner from ClientInfo capabilities and live runner metadata. */
function runnerCapabilityBadges(runner: ClientInfo, runtime?: WatcherRunnerView): [string, string][] {
  const caps = runner.capabilities;
  const platform = caps ? [caps.os, caps.arch].filter(Boolean).join("/") : "";
  const seenTags = new Set<string>();
  const tags: string[] = [];
  for (const t of [...(caps?.tags ?? []), ...(runtime?.tags ?? [])]) {
    if (t && !seenTags.has(t)) {
      seenTags.add(t);
      tags.push(t);
    }
  }
  const groups: [string, string[]][] = [
    ["plugin", runtime?.plugins ?? []],
    ["harness", caps?.harnesses ?? []],
    ["provider", caps?.providers ?? []],
    ["model", caps?.models ?? []],
    ["platform", platform ? [platform] : []],
    ["tag", tags],
  ];
  return groups.flatMap(([kind, values]) => values.map((v): [string, string] => [kind, v]));
}

export function WatcherRunnerCard({
  runner,
  runtime,
}: {
  runner: ClientInfo;
  runtime?: WatcherRunnerView;
}) {
  const live = isLive(runner);
  const title = runner.host || runner.clientId;
  const scope = clientRepoScope(runner);
  const badges = runnerCapabilityBadges(runner, runtime);
  return (
    <article
      aria-label={`Watcher runner ${title}`}
      className="flex min-w-0 flex-col gap-2 rounded-lg border border-line bg-panel p-4"
    >
      <header className="flex items-start justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <span className="min-w-0 truncate text-[0.9375rem] font-semibold" title={runner.clientId}>
            {title}
          </span>
          <LivePill live={live} />
          <Pill tone="neutral">
            <Radar aria-hidden="true" className="size-3" />
            watcher-runner
          </Pill>
        </div>
        {!live && <ForgetClient client={runner} label={title} />}
      </header>
      <dl className="m-0 flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted">
        <div className="flex min-w-0 gap-1">
          <dt>Repo</dt>
          <dd className="m-0 min-w-0 font-mono break-all text-fg">{scope}</dd>
        </div>
        {runner.clientVersion && (
          <div className="flex min-w-0 gap-1">
            <dt>Version</dt>
            <dd className="m-0 text-fg">{runner.clientVersion}</dd>
          </div>
        )}
        {runtime && (
          <div className="flex min-w-0 gap-1">
            <dt>Jobs</dt>
            <dd className="m-0 text-fg tabular-nums">
              {runtime.activeJobs} active{runtime.maxConcurrent ? ` / ${runtime.maxConcurrent} max` : ""}
            </dd>
          </div>
        )}
        {runner.lastSeen && (
          <div className="flex gap-1">
            <dt>Seen</dt>
            <dd className="m-0 text-fg">
              <Ago iso={runner.lastSeen} />
            </dd>
          </div>
        )}
      </dl>
      {runtime?.holdReason && (
        <p className="m-0 flex items-start gap-1.5 text-xs text-warn">
          <TriangleAlert aria-hidden="true" className="mt-0.5 size-3.5 shrink-0" />
          <span className="min-w-0 break-words">Hold: {runtime.holdReason}</span>
        </p>
      )}
      {badges.length > 0 && (
        <ul aria-label="Runner capabilities" className="m-0 flex list-none flex-wrap gap-1 p-0">
          {badges.map(([kind, v]) => (
            <li
              key={`${kind}:${v}`}
              title={kind}
              className="rounded-full border border-line bg-elevated px-2 text-[0.75rem] leading-5 text-fg"
            >
              {v}
            </li>
          ))}
        </ul>
      )}
    </article>
  );
}

/** Dedicated section for mode="watcher-runner" clients, kept separate from repository build workers. */
function WatcherRunners({ runners }: { runners: ClientInfo[] }) {
  const runnerKey = runners.map((r) => `${r.clientId}:${r.status}`).join(",");
  const runtimeById = useWatcherRunnersRuntime(runnerKey);
  const scrolledRef = useRef(false);
  useEffect(() => {
    if (runners.length === 0 || scrolledRef.current) return;
    if (window.location.hash !== "#watcher-runners") return;
    const el = document.getElementById("watcher-runners");
    if (!el) return;
    scrolledRef.current = true;
    el.scrollIntoView?.();
  }, [runners.length]);

  if (runners.length === 0) return null;
  const stale = runners.filter((r) => !isLive(r)).length;
  return (
    <Block
      id="watcher-runners"
      title="Watcher runners"
      count={runners.length}
      description={
        stale > 0
          ? `Dedicated watch-job runners (no bead leases). ${stale} stale ${stale === 1 ? "runner" : "runners"}; forget the ones that are gone.`
          : "Dedicated watch-job runners (no bead leases)."
      }
    >
      <div className={CARD_GRID}>
        {runners.map((r) => (
          <WatcherRunnerCard key={r.clientId} runner={r} runtime={runtimeById[r.clientId]} />
        ))}
      </div>
    </Block>
  );
}

const CARD_GRID = "[display:grid] grid-cols-[repeat(auto-fill,minmax(min(20rem,100%),1fr))] gap-3";

export function Overview() {
  const { clients, supervisors, states } = useHub();
  const sharedLoad = useSharedRepos();
  const sharedDrains = sharedLoad.shared?.drains;
  const { buildClients, watcherRunners } = partitionClients(clients);
  // A worker-mode card's drain count comes from its hub repository's shared drains.
  const sharedDrainCount = (c: ClientInfo) => {
    if (c.mode !== "worker" || !c.hubRepoId) return undefined;
    const list = sharedDrains?.[c.hubRepoId];
    return list ? activeHubDrains(list) : null;
  };
  const clientsById = new Map(clients.map((c) => [c.clientId, c]));
  const stale = buildClients.filter((c) => !isLive(c)).length;
  return (
    <>
      <header className="mb-5">
        <h1 className="m-0">Overview</h1>
        <p className="m-0 mt-1 text-[0.8125rem] text-muted">
          {buildClients.length} registered {buildClients.length === 1 ? "loop" : "loops"} · {supervisors.length}{" "}
          {supervisors.length === 1 ? "supervisor" : "supervisors"}
          {watcherRunners.length > 0 && (
            <>
              {" · "}
              {watcherRunners.length} watcher {watcherRunners.length === 1 ? "runner" : "runners"}
            </>
          )}
        </p>
      </header>
      <KpiStrip />
      <div className="mt-8">
        <NeedsYou />
        {supervisors.length > 0 && (
          <Block
            title="Supervisors"
            count={supervisors.length}
            actions={
              <Link to="/supervisors" className="text-[0.8125rem]">
                Open supervisors
              </Link>
            }
          >
            <div className={CARD_GRID}>
              {supervisors.map((s) => (
                <SupervisorCard key={s.supervisorId} supervisor={s} clientsById={clientsById} />
              ))}
            </div>
          </Block>
        )}
        <SharedRepos {...sharedLoad} />
        <Block
          title="Registered loops"
          count={buildClients.length}
          description={
            stale > 0
              ? `${stale} stale ${stale === 1 ? "loop shows" : "loops show"} its last state read-only; forget the ones that are gone.`
              : undefined
          }
        >
          {buildClients.length === 0 ? (
            <div className="rounded-lg border border-dashed border-line-strong px-4 py-8 text-center">
              <p className="m-0 font-medium">No lotan loops are registered with this hub.</p>
              <p className="m-0 mt-1 text-[0.8125rem] text-muted">
                Point a loop at this hub and it appears here once it registers.
              </p>
            </div>
          ) : (
            <div className={CARD_GRID}>
              {buildClients.map((c) => (
                <RepoCard
                  key={c.clientId}
                  client={c}
                  label={repoLabel(c, buildClients)}
                  state={states[c.clientId]}
                  sharedDrains={sharedDrainCount(c)}
                />
              ))}
            </div>
          )}
        </Block>
        <WatcherRunners runners={watcherRunners} />
      </div>
    </>
  );
}
