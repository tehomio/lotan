// The fleet at a glance: a KPI strip, the supervisors, the hub-dispatched
// shared repositories (drains with their no-auto allowances, leases and
// workers by hubRepoId) and every registered loop, one card each.
import {
  Activity,
  Bot,
  Check,
  CircleAlert,
  MessageCircleQuestion,
  Plus,
  Server,
  ShieldCheck,
  SquareTerminal,
  Trash2,
  TriangleAlert,
  type LucideIcon,
} from "lucide-react";
import { useCallback, useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from "react";
import { api, ApiError, errorText } from "../api";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { isLive, isSupervisorLive, repoLabel, useHub } from "../hub";
import { Link, pathOf } from "../router";
import { Ago, Button, buttonClass, cx, ErrorText, useAction } from "../ui";
import type {
  ClientInfo,
  HubDrainEntry,
  HubRepoInfo,
  LeaseInfo,
  RepoState,
  SupervisorInfo,
  WorkerCapabilities,
} from "../types";

type Tone = "ok" | "warn" | "danger" | "neutral" | "accent";

const PILL_TONES: Record<Tone, string> = {
  ok: "border-ok/35 bg-ok-tint text-ok",
  warn: "border-warn/35 bg-warn-tint text-warn",
  danger: "border-danger/40 bg-danger-tint text-danger",
  neutral: "border-line bg-neutral-tint text-muted",
  accent: "border-accent/35 bg-accent-tint text-accent",
};

function Pill({ tone, children, title }: { tone: Tone; children: ReactNode; title?: string }) {
  return (
    <span
      title={title}
      className={cx(
        "inline-flex shrink-0 items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap",
        PILL_TONES[tone],
      )}
    >
      {children}
    </span>
  );
}

/** A live/stale pill with a non-color cue (filled vs hollow dot). */
function LivePill({ live }: { live: boolean }) {
  return (
    <Pill tone={live ? "ok" : "neutral"}>
      <span aria-hidden="true" className={cx("size-1.5 rounded-full", live ? "bg-ok" : "border border-current")} />
      {live ? "live" : "stale"}
    </Pill>
  );
}

const SUBHEAD = "m-0 mb-2 text-xs font-semibold tracking-wide text-muted uppercase";
const ROW_LIST = "m-0 list-none divide-y divide-line rounded-lg border border-line bg-inset p-0";
const INPUT =
  "h-8 min-w-0 flex-1 rounded-md border border-line-strong bg-inset px-2.5 text-sm text-fg placeholder:text-subtle disabled:opacity-60";

/** A screen section: an h2 with an optional count and trailing actions. */
function Block({
  title,
  count,
  description,
  actions,
  children,
}: {
  title: string;
  count?: number;
  description?: ReactNode;
  actions?: ReactNode;
  children: ReactNode;
}) {
  const id = useId();
  return (
    <section aria-labelledby={id} className="mt-8 first:mt-0">
      <div className="mb-3 flex flex-wrap items-end justify-between gap-x-4 gap-y-2">
        <div className="min-w-0">
          <h2 id={id} className="m-0 flex items-center gap-2 text-base font-semibold">
            {title}
            {count !== undefined && (
              <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">{count}</span>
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

/** Totals over live clients' latest state. */
function fleetTotals(clients: ClientInfo[], states: Record<string, RepoState>) {
  let running = 0;
  let attention = 0;
  let questions = 0;
  let approvals = 0;
  let busyRepos = 0;
  for (const c of clients) {
    if (!isLive(c)) continue;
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
  tone?: "warn";
}) {
  return (
    <div
      className={cx(
        "relative min-w-0 rounded-lg border bg-panel px-4 py-3",
        tone === "warn" ? "border-warn/50" : "border-line",
      )}
    >
      <dt className="flex items-center gap-1.5 text-xs font-medium text-muted">
        <Icon aria-hidden="true" className={cx("size-3.5 shrink-0", tone === "warn" && "text-warn")} />
        {label}
      </dt>
      <dd className={cx("m-0 mt-1 text-2xl leading-tight font-semibold tabular-nums", tone === "warn" && "text-warn")}>
        {value}
      </dd>
      <dd className="m-0 text-xs text-muted">{hint}</dd>
    </div>
  );
}

function KpiStrip() {
  const { clients, supervisors, states } = useHub();
  const live = clients.filter((c) => isLive(c)).length;
  const t = fleetTotals(clients, states);
  const liveSups = supervisors.filter((s) => isSupervisorLive(s)).length;
  const supApprovals = supervisors.reduce((n, s) => n + (s.pendingApprovals ?? 0), 0);
  const pending = t.questions + t.approvals;
  return (
    <section aria-label="Fleet summary">
    <dl className="m-0 [display:grid] grid-cols-2 gap-3 sm:grid-cols-3 xl:grid-cols-5">
      <Kpi
        label="Live loops"
        icon={Server}
        value={
          <>
            {live}
            <span className="text-base font-medium text-muted">/{clients.length}</span>
          </>
        }
        hint={clients.length - live > 0 ? `${clients.length - live} stale` : "all connected"}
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
        hint={supApprovals > 0 ? `${supApprovals} ${supApprovals === 1 ? "approval" : "approvals"} pending` : "no approvals pending"}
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
  const live = isSupervisorLive(supervisor);
  const attachClient = supervisor.terminalClientId ? clientsById.get(supervisor.terminalClientId) : undefined;
  const canAttach = Boolean(supervisor.terminalClientId && supervisor.terminalId && isLive(attachClient));
  const approvals = supervisor.pendingApprovals ?? 0;
  return (
    <article className="flex min-w-0 flex-col gap-1.5 rounded-lg border border-line bg-panel p-4">
      <header className="flex items-start justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <Link
            to={pathOf("supervisors", supervisor.supervisorId)}
            className="truncate text-[0.9375rem] font-semibold"
            title={supervisor.supervisorId}
          >
            {supervisor.host || supervisor.supervisorId}
          </Link>
          <LivePill live={live} />
          {approvals > 0 && <Pill tone="warn">{approvals} pending</Pill>}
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

function Stat({ label, n, warn }: { label: string; n: number; warn?: boolean }) {
  const hot = Boolean(warn && n > 0);
  return (
    <div className="flex min-w-0 flex-col justify-end">
      <dt className="text-[0.6875rem] leading-tight break-words text-muted">{label}</dt>
      <dd className={cx("m-0 text-lg leading-tight font-semibold tabular-nums", hot && "text-warn")}>{n}</dd>
    </div>
  );
}

function Counts({ state }: { state: RepoState | undefined }) {
  if (!state) return <p className="m-0 mt-3 text-[0.8125rem] text-muted">No state pushed yet.</p>;
  const fleet = state.board?.fleet;
  const drains = state.board?.drains ?? [];
  return (
    <dl className="m-0 mt-3 [display:grid] grid-cols-5 gap-x-1 gap-y-2 border-t border-line pt-3">
      <Stat label="Running" n={fleet?.inProgress.length ?? 0} />
      <Stat label="Attention" n={fleet?.attention.length ?? 0} warn />
      <Stat label="Questions" n={fleet?.questions.length ?? 0} warn />
      <Stat label="Drains" n={drains.filter((d) => !d.done || d.closeout).length} />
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
          The hub drops this stale loop on <strong className="text-fg">{client.host || "its host"}</strong> (
          <span className="font-mono">{client.clientId}</span>) and its last pushed state. If the loop reconnects
          later, it registers again.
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
}: {
  client: ClientInfo;
  label: string;
  state: RepoState | undefined;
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
      <Counts state={state} />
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

/** Worker-mode loops attached for one hub repository, with free slots. */
export function WorkerList({ workers }: { workers: ClientInfo[] }) {
  if (workers.length === 0) return <p className="m-0 text-[0.8125rem] text-muted">No worker is attached.</p>;
  return (
    <ul className={ROW_LIST}>
      {workers.map((w) => (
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

function Progress({ closed, total, label }: { closed: number; total: number; label: string }) {
  const pct = total > 0 ? Math.min(100, Math.round((closed / total) * 100)) : 0;
  return (
    <div className="flex min-w-0 items-center gap-2">
      <div
        role="progressbar"
        aria-label={label}
        aria-valuemin={0}
        aria-valuemax={total}
        aria-valuenow={closed}
        aria-valuetext={`${closed} of ${total} closed (${pct}%)`}
        className="h-1.5 min-w-16 flex-1 overflow-hidden rounded-full border border-line-strong bg-inset"
      >
        <div className="h-full rounded-full bg-ok" style={{ width: `${pct}%` }} />
      </div>
      <span className="shrink-0 text-xs font-medium text-fg tabular-nums">{pct}%</span>
      <span className="shrink-0 text-xs text-muted tabular-nums">
        {closed}/{total}
      </span>
    </div>
  );
}

/** One no-auto bead on a shared drain, with its one-click Allow. */
function NoAutoChip({ repoId, bead, onAllowed }: { repoId: string; bead: string; onAllowed: () => void }) {
  const { busy, error, run } = useAction();
  return (
    <li className="flex flex-col gap-1">
      <span className="inline-flex items-center gap-1.5 rounded-full border border-warn/40 bg-warn-tint py-0.5 pr-0.5 pl-2.5 text-[0.8125rem]">
        <span className="font-mono text-fg">{bead}</span>
        <Button
          size="sm"
          variant="secondary"
          className="h-6 rounded-full px-2"
          disabled={busy}
          aria-busy={busy || undefined}
          aria-label={`Allow ${bead}`}
          onClick={() =>
            void run(async () => {
              await api.allowHubDrain(repoId, bead);
              onAllowed();
            })
          }
        >
          <ShieldCheck aria-hidden="true" className="size-3.5" />
          Allow
        </Button>
      </span>
      <ErrorText error={error} />
    </li>
  );
}

function DrainRow({ drain, onChanged }: { drain: HubDrainEntry; onChanged: () => void }) {
  const p = drain.progress;
  const allowed = drain.allowed ?? [];
  const noAuto = (p?.noAuto ?? []).filter((b) => !allowed.includes(b));
  const failed = drain.closeout?.stage === "release-failed";
  return (
    <li className="flex flex-col gap-2 px-3 py-3">
      <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <span className="font-mono text-[0.8125rem] font-medium">{drain.beadId}</span>
          <Pill tone="neutral">{drain.kind}</Pill>
          {p?.title && <span className="min-w-0 truncate text-sm">{p.title}</span>}
          {drain.closeout && (
            <Pill tone={failed ? "danger" : "accent"}>
              {failed && <TriangleAlert aria-hidden="true" className="size-3" />}
              closeout: {drain.closeout.stage}
            </Pill>
          )}
        </div>
        <div className="ml-auto flex items-center gap-3 max-sm:w-full">
          {p ? (
            <div className="flex min-w-0 flex-1 items-center gap-3 sm:w-56 sm:flex-none">
              <div className="min-w-0 flex-1">
                <Progress closed={p.closed} total={p.total} label={`${drain.beadId} progress`} />
              </div>
              <span className="shrink-0 text-xs text-muted tabular-nums">{p.workable} workable</span>
            </div>
          ) : (
            <span className="flex-1 text-xs text-muted">no tracker read</span>
          )}
          <ConfirmDialog
            trigger={
              <Button variant="ghost" size="sm" aria-label={`Remove drain ${drain.beadId}`} className="hover:text-danger">
                Remove
              </Button>
            }
            title={`Remove the drain on ${drain.beadId}?`}
            description="The hub stops dispatching its beads; leases already running finish. Its no-auto allowances end with it."
            confirmLabel="Remove drain"
            onConfirm={async () => {
              await api.removeHubDrain(drain.hubRepoId, drain.beadId);
              onChanged();
            }}
          />
        </div>
      </div>
      {(noAuto.length > 0 || allowed.length > 0) && (
        <div className="flex flex-wrap items-start gap-x-4 gap-y-2">
          {noAuto.length > 0 && (
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-xs font-medium text-warn">No-auto, waiting for you:</span>
              <ul aria-label={`No-auto beads in ${drain.beadId}`} className="m-0 flex list-none flex-wrap gap-1.5 p-0">
                {noAuto.map((b) => (
                  <NoAutoChip key={b} repoId={drain.hubRepoId} bead={b} onAllowed={onChanged} />
                ))}
              </ul>
            </div>
          )}
          {allowed.length > 0 && (
            <div className="flex flex-wrap items-center gap-1.5 text-xs text-muted">
              <span>Allowed:</span>
              {allowed.map((b) => (
                <Pill key={b} tone="ok">
                  <Check aria-hidden="true" className="size-3" />
                  <span className="font-mono">{b}</span>
                </Pill>
              ))}
            </div>
          )}
        </div>
      )}
      {drain.closeout?.detail && (
        <p className={cx("m-0 text-xs", failed ? "text-danger" : "text-muted")}>{drain.closeout.detail}</p>
      )}
    </li>
  );
}

function AddDrain({ hubRepoId, onAdded }: { hubRepoId: string; onAdded: () => void }) {
  const [bead, setBead] = useState("");
  const { busy, error, run } = useAction();
  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (!bead.trim()) return;
    void run(async () => {
      await api.addHubDrain(hubRepoId, bead.trim());
      setBead("");
      onAdded();
    });
  };
  return (
    <form onSubmit={submit} className="flex min-w-0 flex-1 flex-col gap-1">
      <div className="flex gap-2">
        <input
          value={bead}
          onChange={(e) => setBead(e.target.value)}
          placeholder="Epic or bead id"
          aria-label={`Drain bead for ${hubRepoId}`}
          className={INPUT}
        />
        <Button type="submit" variant="primary" disabled={busy || !bead.trim()}>
          <Plus aria-hidden="true" className="size-3.5" />
          Add drain
        </Button>
      </div>
      <ErrorText error={error} />
    </form>
  );
}

/** Allows a no-auto bead by id when the tracker is unreadable and the list is unknown. */
function ManualAllow({ hubRepoId, onAllowed }: { hubRepoId: string; onAllowed: () => void }) {
  const [bead, setBead] = useState("");
  const { busy, error, run } = useAction();
  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (!bead.trim()) return;
    void run(async () => {
      await api.allowHubDrain(hubRepoId, bead.trim());
      setBead("");
      onAllowed();
    });
  };
  return (
    <form onSubmit={submit} className="flex min-w-0 flex-1 flex-col gap-1">
      <div className="flex gap-2">
        <input
          value={bead}
          onChange={(e) => setBead(e.target.value)}
          placeholder="No-auto bead id"
          aria-label={`No-auto bead to allow in ${hubRepoId}`}
          className={INPUT}
        />
        <Button type="submit" variant="secondary" disabled={busy || !bead.trim()}>
          <ShieldCheck aria-hidden="true" className="size-3.5" />
          Allow bead
        </Button>
      </div>
      <ErrorText error={error} />
    </form>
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
  const blind = drains.some((d) => !d.progress);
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
        <div>
          <h4 className={SUBHEAD}>Shared drains</h4>
          {drains.length === 0 ? (
            <p className="m-0 mb-3 text-[0.8125rem] text-muted">
              No shared drain: nothing is dispatched for this repository.
            </p>
          ) : (
            <ul className={cx(ROW_LIST, "mb-3")}>
              {drains.map((d) => (
                <DrainRow key={d.beadId} drain={d} onChanged={reload} />
              ))}
            </ul>
          )}
          <div className="flex flex-col gap-2 lg:flex-row">
            <AddDrain hubRepoId={repo.hubRepoId} onAdded={reload} />
            {blind && <ManualAllow hubRepoId={repo.hubRepoId} onAllowed={reload} />}
          </div>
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
            <h4 className={SUBHEAD}>Workers ({workers.length})</h4>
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

/** Hub-managed repositories, grouped by hubRepoId; refreshed on drains and leases events. */
export function SharedRepos() {
  const { clients, sharedVersion } = useHub();
  const [shared, setShared] = useState<Shared | null>(null);
  const [error, setError] = useState("");
  // Overlapping loads (a burst of drains/leases events): only the latest may land.
  const reqIdRef = useRef(0);
  const load = useCallback(async () => {
    const id = ++reqIdRef.current;
    try {
      const [{ repos }, { leases }] = await Promise.all([api.hubRepos(), api.leases()]);
      const lists = await Promise.all((repos ?? []).map((r) => api.hubDrains(r.hubRepoId)));
      if (reqIdRef.current !== id) return;
      const drains: Record<string, HubDrainEntry[]> = {};
      (repos ?? []).forEach((r, i) => (drains[r.hubRepoId] = lists[i].drains ?? []));
      setShared({ repos: repos ?? [], drains, leases: leases ?? [] });
      setError("");
    } catch (err) {
      if (reqIdRef.current === id) setError(errorText(err));
    }
  }, []);
  useEffect(() => {
    void load();
  }, [load, sharedVersion]);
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
        <ErrorText error={`Shared repositories: ${error}`} />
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
            workers={clients.filter((c) => c.mode === "worker" && c.hubRepoId === r.hubRepoId)}
            clientsById={clientsById}
            reload={() => void load()}
          />
        ))}
      </div>
    </Block>
  );
}

const CARD_GRID = "[display:grid] grid-cols-[repeat(auto-fill,minmax(min(20rem,100%),1fr))] gap-3";

export function Overview() {
  const { clients, supervisors, states } = useHub();
  const clientsById = new Map(clients.map((c) => [c.clientId, c]));
  const stale = clients.filter((c) => !isLive(c)).length;
  return (
    <>
      <header className="mb-5">
        <h1 className="m-0">Overview</h1>
        <p className="m-0 mt-1 text-[0.8125rem] text-muted">
          {clients.length} registered {clients.length === 1 ? "loop" : "loops"} · {supervisors.length}{" "}
          {supervisors.length === 1 ? "supervisor" : "supervisors"}
        </p>
      </header>
      <KpiStrip />
      <div className="mt-8">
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
        <SharedRepos />
        <Block
          title="Registered loops"
          count={clients.length}
          description={
            stale > 0
              ? `${stale} stale ${stale === 1 ? "loop shows" : "loops show"} its last state read-only; forget the ones that are gone.`
              : undefined
          }
        >
          {clients.length === 0 ? (
            <div className="rounded-lg border border-dashed border-line-strong px-4 py-8 text-center">
              <p className="m-0 font-medium">No lotan loops are registered with this hub.</p>
              <p className="m-0 mt-1 text-[0.8125rem] text-muted">
                Point a loop at this hub and it appears here once it registers.
              </p>
            </div>
          ) : (
            <div className={CARD_GRID}>
              {clients.map((c) => (
                <RepoCard key={c.clientId} client={c} label={repoLabel(c, clients)} state={states[c.clientId]} />
              ))}
            </div>
          )}
        </Block>
      </div>
    </>
  );
}
