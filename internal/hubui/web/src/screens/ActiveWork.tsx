// A repo's runs: those needing attention first (with a severity pill and,
// on a live standalone client, Clear exhausted), then those in progress.
// A run with a worker pane can be attached or, after confirmation, killed.
import { CircleAlert, Clock, ExternalLink, GitBranch, OctagonX, RotateCcw, SquareTerminal, TriangleAlert, type LucideIcon } from "lucide-react";
import { useId, type ReactNode } from "react";
import { api, ApiError } from "../api";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { Link, pathOf } from "../router";
import { Ago, Button, buttonClass, cx } from "../ui";
import type { RepoState, RunView } from "../types";

type Tone = "warn" | "danger" | "neutral" | "accent";

const PILL_TONES: Record<Tone, string> = {
  warn: "border-warn/35 bg-warn-tint text-warn",
  danger: "border-danger/40 bg-danger-tint text-danger",
  neutral: "border-line bg-neutral-tint text-muted",
  accent: "border-accent/35 bg-accent-tint text-accent",
};

function Pill({ tone, icon: Icon, children }: { tone: Tone; icon?: LucideIcon; children: ReactNode }) {
  return (
    <span
      className={cx(
        "inline-flex shrink-0 items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap",
        PILL_TONES[tone],
      )}
    >
      {Icon && <Icon aria-hidden="true" className="size-3" />}
      {children}
    </span>
  );
}

// How urgent each attention kind is (internal/webview: blocked, exhausted,
// stalled, handoff-stuck); blocked and exhausted runs wait on a person.
const SEVERITY: Record<string, { tone: Tone; icon: LucideIcon; label: string }> = {
  blocked: { tone: "danger", icon: OctagonX, label: "blocked" },
  exhausted: { tone: "danger", icon: CircleAlert, label: "exhausted" },
  stalled: { tone: "warn", icon: Clock, label: "stalled" },
  "handoff-stuck": { tone: "warn", icon: TriangleAlert, label: "handoff stuck" },
};

function Severity({ kind }: { kind: string }) {
  const s = SEVERITY[kind] ?? { tone: "warn" as const, icon: TriangleAlert, label: kind || "attention" };
  return (
    <Pill tone={s.tone} icon={s.icon}>
      {s.label}
    </Pill>
  );
}

/** Rewrites the hub's "this client can't" replies as a sentence for the operator. */
export function controlError(err: unknown, action: string): Error {
  if (err instanceof ApiError && err.code === "unsupported") {
    return new Error(`This client's lotan version cannot ${action}; upgrade it to use this control.`);
  }
  if (err instanceof ApiError && (err.code === "unavailable" || err.code === "client-offline")) {
    return new Error(`The client could not ${action} right now: ${err.message}`);
  }
  return err instanceof Error ? err : new Error(String(err));
}

/** Runs a standalone-client control, translating its refusal through controlError. */
export async function control(action: string, fn: () => Promise<unknown>) {
  try {
    await fn();
  } catch (err) {
    throw controlError(err, action);
  }
}

function RunActions({ r, clientId, live, standalone }: {
  r: RunView;
  clientId: string;
  live: boolean;
  standalone: boolean;
}) {
  const controls = live && standalone;
  return (
    <div className="flex flex-wrap items-center gap-2 md:justify-end">
      {r.terminal &&
        (live ? (
          <Link
            className={buttonClass("secondary", "sm", "no-underline hover:no-underline")}
            to={pathOf("terminals", clientId, r.terminal.machine, r.terminal.terminal)}
          >
            <SquareTerminal aria-hidden="true" className="size-3.5" />
            Attach
          </Link>
        ) : (
          <Button size="sm" disabled>
            <SquareTerminal aria-hidden="true" className="size-3.5" />
            Attach
          </Button>
        ))}
      {controls && r.kind === "exhausted" && (
        <ConfirmDialog
          tone="primary"
          trigger={
            <Button size="sm" variant="secondary" aria-label={`Clear exhausted on ${r.bead}`}>
              <RotateCcw aria-hidden="true" className="size-3.5" />
              Clear exhausted
            </Button>
          }
          title={`Clear exhausted on ${r.bead}?`}
          description={
            <>
              The scheduler forgets that run <span className="font-mono">{r.run}</span> ran out of attempts and may
              pick it up again on its next tick.
            </>
          }
          confirmLabel="Clear exhausted"
          reasonLabel="Reason"
          onConfirm={(reason) => control("clear an exhausted run", () => api.clearExhausted(clientId, r.run, reason))}
        />
      )}
      {controls && r.pane && (
        <ConfirmDialog
          trigger={
            <Button size="sm" variant="ghost" aria-label={`Kill pane of ${r.bead}`} className="hover:text-danger max-md:first:-ml-2.5">
              <OctagonX aria-hidden="true" className="size-3.5" />
              Kill pane
            </Button>
          }
          title={`Kill the worker pane of ${r.bead}?`}
          description={
            <>
              Pane <span className="font-mono">{r.pane}</span> running <span className="font-mono">{r.run}</span> is
              killed now. Unsaved work in it is lost; the scheduler decides what happens to the run next.
            </>
          }
          confirmLabel="Kill pane"
          reasonLabel="Reason"
          onConfirm={(reason) => control("kill a worker pane", () => api.killPane(clientId, r.run, r.pane, reason))}
        />
      )}
    </div>
  );
}

/** A run's PR: a link (labelled "PR #n" for a GitHub pull URL) or its raw text. */
function PullRequest({ pr }: { pr: string }) {
  if (!/^https?:\/\//.test(pr)) {
    return (
      <span className="min-w-0 font-mono break-all">
        <span className="sr-only">Pull request </span>
        {pr}
      </span>
    );
  }
  const n = /\/pull\/(\d+)/.exec(pr)?.[1];
  return (
    <a href={pr} target="_blank" rel="noreferrer" className="inline-flex items-center gap-1">
      {n ? `PR #${n}` : "Pull request"}
      <ExternalLink aria-hidden="true" className="size-3" />
      <span className="sr-only"> (opens in a new tab)</span>
    </a>
  );
}

function RunRow({ r, clientId, live, standalone, attention }: {
  r: RunView;
  clientId: string;
  live: boolean;
  standalone: boolean;
  attention?: boolean;
}) {
  return (
    <li className="flex flex-col gap-2 px-4 py-3 md:flex-row md:items-start md:gap-4">
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          {attention && <Severity kind={r.kind} />}
          {r.needsInput && <Pill tone="warn">needs input</Pill>}
          <span className="font-mono text-[0.8125rem] text-muted">{r.bead}</span>
          <span className="min-w-0 font-medium break-words">{r.title}</span>
        </div>
        {attention && r.reason && <p className="m-0 mt-1 text-[0.8125rem] break-words">{r.reason}</p>}
        <p className="m-0 mt-1 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-muted">
          <span>
            <span className="sr-only">Stage </span>
            {r.stage}
            {r.lifecycle && <> · {r.lifecycle}</>}
          </span>
          {r.branch && (
            <span className="inline-flex min-w-0 items-center gap-1 font-mono break-all">
              <GitBranch aria-hidden="true" className="size-3 shrink-0" />
              <span className="sr-only">Branch </span>
              {r.branch}
            </span>
          )}
          {r.pr && <PullRequest pr={r.pr} />}
          {r.since && (
            <span>
              {attention ? "since " : "started "}
              <Ago iso={r.since} />
            </span>
          )}
        </p>
      </div>
      <RunActions r={r} clientId={clientId} live={live} standalone={standalone} />
    </li>
  );
}

function RunPanel({ title, runs, empty, attention, ...rest }: {
  title: string;
  runs: RunView[];
  empty: string;
  attention?: boolean;
  clientId: string;
  live: boolean;
  standalone: boolean;
}) {
  const id = useId();
  const hot = attention && runs.length > 0;
  return (
    <section aria-labelledby={id} className={cx("mb-4 rounded-xl border bg-panel", hot ? "border-warn/50" : "border-line")}>
      <h2 id={id} className="m-0 flex items-center gap-2 border-b border-line px-4 py-3 text-[0.9375rem] font-semibold">
        {title}
        <span
          className={cx(
            "rounded-full px-2 text-xs font-semibold tabular-nums",
            hot ? "bg-warn-tint text-warn" : "bg-neutral-tint text-fg",
          )}
        >
          {runs.length}
        </span>
      </h2>
      {runs.length === 0 ? (
        <p className="m-0 px-4 py-4 text-[0.8125rem] text-muted">{empty}</p>
      ) : (
        <ul className="m-0 list-none divide-y divide-line p-0">
          {runs.map((r) => (
            <RunRow key={r.run} r={r} attention={attention} {...rest} />
          ))}
        </ul>
      )}
    </section>
  );
}

export function ActiveWork({ clientId, state, live, standalone = true }: {
  clientId: string;
  state: RepoState | undefined;
  live: boolean;
  /** A standalone (not worker-mode) client takes the clear-exhausted and kill-pane controls. */
  standalone?: boolean;
}) {
  if (!state) return <p className="m-0 text-muted">This client has pushed no state yet.</p>;
  const board = state.board;
  const fleet = board?.fleet;
  const ctx = { clientId, live, standalone };
  return (
    <>
      {board?.scheduler?.failing && (
        <p
          role="alert"
          className="m-0 mb-4 flex items-start gap-2 rounded-lg border border-danger/40 bg-danger-tint px-3 py-2 text-[0.8125rem] text-danger"
        >
          <TriangleAlert aria-hidden="true" className="mt-0.5 size-4 shrink-0" />
          <span className="min-w-0 break-words">
            Scheduler failing since <Ago iso={board.scheduler.failingSince} />: {board.scheduler.error}
          </span>
        </p>
      )}
      {board?.tracker && !board.tracker.ok && (
        <p
          role="alert"
          className="m-0 mb-4 flex items-start gap-2 rounded-lg border border-danger/40 bg-danger-tint px-3 py-2 text-[0.8125rem] text-danger"
        >
          <TriangleAlert aria-hidden="true" className="mt-0.5 size-4 shrink-0" />
          <span className="min-w-0 break-words">Tracker unreadable: {board.tracker.error}</span>
        </p>
      )}
      <RunPanel title="Needs attention" runs={fleet?.attention ?? []} empty="Nothing needs attention." attention {...ctx} />
      <RunPanel title="In progress" runs={fleet?.inProgress ?? []} empty="No runs in progress." {...ctx} />
      <p className="m-0 text-xs text-muted">
        Mode {board?.mode || "?"} · composed <Ago iso={state.composedAt} />
      </p>
    </>
  );
}
