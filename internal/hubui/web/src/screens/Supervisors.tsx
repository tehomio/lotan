// Managed supervisors: a card list at /supervisors (Delete on stale ones),
// server-held approvals (a release-pr-merge card names the pull request,
// version and head it merges; a release-plan-approve card the plan's risk
// class, score and reasons, and under release control its release contents;
// a release-control-approve card the contents it binds, every operator target
// named with the apply-including-deletions warning before Approve; a
// release-promote card the plan and the exact head it promotes; an
// incident-remediate card the service, severity, Tier 1 playbook, attempt,
// allowlisted parameters and runbook it runs), the fleet's
// active Release Please pull
// requests and the audit log, and, per supervisor, a two-column
// workstation at /supervisors/:id following the hub's per-supervisor
// server-sent events. The primary column defaults to live active drains
// grouped by supervised repository (epic + completion %) with the periodic
// status snapshot below, and switches via tabs to the kept-alive Chat & wakes
// stream (/supervisors/:id/chat; follows the end only while the reader is
// there, else offers "Jump to latest"; replies render as safe Markdown;
// Cmd/Ctrl+Enter sends). Above both columns, Needs you lists the sev1
// escalations the hub flags as needing a person (what happened, what is at
// risk, the one thing to do, what changed), each answerable through the
// answer route, parkable from a dialog, or dismissable. The sticky right rail
// holds the context meter and controls (Recycle and Self-Release confirm in a
// dialog), approvals (a solid danger badge on dangerous deploys), worker
// questions, a collapsed Digest (not-urgent decisions, overdue chores, items
// in hand, answered ones and recently closed ones), a quiet Parked panel
// (Unpark or Dismiss), a collapsed read-only Triaging panel (escalations the
// supervisor's LLM is still judging, with their fail-open deadline),
// subagents and skills. Only needs-you escalations count as waiting.
import * as Dialog from "@radix-ui/react-dialog";
import * as Tabs from "@radix-ui/react-tabs";
import {
  AlarmClock,
  ArrowDown,
  Bot,
  Check,
  ChevronDown,
  ChevronLeft,
  CircleCheck,
  CirclePause,
  ClipboardList,
  Gauge,
  Hourglass,
  Inbox,
  Info,
  ListChecks,
  LoaderCircle,
  MessageCircleQuestion,
  MessageSquare,
  MessageSquareReply,
  Pause,
  Power,
  Puzzle,
  RefreshCw,
  Rocket,
  Scissors,
  Send,
  ShieldAlert,
  ShieldCheck,
  Siren,
  Sparkles,
  Trash2,
  TriangleAlert,
  Undo2,
  Unplug,
  User,
  Workflow,
  Wrench,
  X,
  Zap,
  type LucideIcon,
} from "lucide-react";
import {
  useCallback,
  useEffect,
  useId,
  useLayoutEffect,
  useMemo,
  useReducer,
  useRef,
  useState,
  type FormEvent,
  type KeyboardEvent,
  type ReactNode,
} from "react";
import { api, ApiError, errorText, supervisorEventsURL } from "../api";
import { ConfirmDialog } from "../components/ConfirmDialog";
import {
  DecisionNeededBadge,
  doThis,
  escalationAnswerLead,
  InformationOnlyPill,
  isEscalationSev1,
  NeedsYouFacts,
  SeverityPill,
  Sev1Badge,
} from "../components/EscalationFacts";
import { INCIDENT_REMEDIATE_KIND, IncidentRemediateFacts, incidentRemediateDetails } from "../components/IncidentFacts";
import { MarkdownMessage } from "../components/MarkdownMessage";
import { releaseControl, ReleaseContents } from "../components/ReleaseContents";
import { QuestionCard } from "../components/QuestionCard";
import {
  activeQuestions,
  bucketEscalations,
  digestSize,
  exhaustedRunTarget,
  isBuildClient,
  isLive,
  isSupervisorAdminToken,
  isSupervisorDegraded,
  isSupervisorLive,
  isSupervisorStale,
  repoLabel,
  scopedClients,
  useHub,
  type DigestGroup,
} from "../hub";
import { Link, navigate, pathOf } from "../router";
import { Ago, Button, cx, ErrorText, Kbd, LoadError, modKey, Skeleton, useAction, useLoad, useNow } from "../ui";
import { hubRepoAnchor, SupervisorStatusPill } from "./Overview";
import { ReleaseBumpBadge, ReleasePRRow, SafeLink, useReleasePRs } from "./RepoPage";
import { isHubDrainActive, isWedged } from "./SharedDrains";
import type {
  AuditEntry,
  DrainCloseout,
  DrainView,
  HubDrainEntry,
  HubRepoInfo,
  ReleaseControl,
  ServerApproval,
  SupervisorApproval,
  SupervisorContextMeter,
  SupervisorControlAction,
  SupervisorEscalation,
  SupervisorEvent,
  SupervisorInfo,
  SupervisorRuntimeState,
  TrackerView,
} from "../types";

/** One line of the live conversation. */
export interface LogEntry {
  key: number;
  type: "operator" | "assistant" | "wake" | "tool" | "approval" | "notice";
  text: string;
  at: string;
  /** An assistant message still receiving chat deltas. */
  streaming?: boolean;
}

export interface SupervisorView {
  connected: boolean;
  /** Latest runtime state; null until the stream's first snapshot. */
  state: SupervisorRuntimeState | null;
  log: LogEntry[];
  nextKey: number;
}

export type SupervisorStreamEvent =
  | { type: "reset" }
  | { type: "connected" }
  | { type: "disconnected" }
  | { type: "snapshot"; data: SupervisorRuntimeState }
  | { type: "event"; data: SupervisorEvent };

export const initialSupervisorView: SupervisorView = { connected: false, state: null, log: [], nextKey: 0 };

const MAX_LOG = 300;

function push(v: SupervisorView, e: Omit<LogEntry, "key">): SupervisorView {
  const log = [...v.log, { ...e, key: v.nextKey }];
  return { ...v, log: log.slice(-MAX_LOG), nextKey: v.nextKey + 1 };
}

const patch = (v: SupervisorView, p: Partial<SupervisorRuntimeState>): SupervisorView =>
  v.state ? { ...v, state: { ...v.state, ...p } } : v;

function applyEvent(v: SupervisorView, ev: SupervisorEvent): SupervisorView {
  const last = v.log[v.log.length - 1];
  switch (ev.kind) {
    case "SUPERVISOR_EVENT_KIND_CHAT_DELTA":
      if (last?.type === "assistant" && last.streaming) {
        const log = [...v.log.slice(0, -1), { ...last, text: last.text + ev.text }];
        return { ...v, log };
      }
      return push(v, { type: "assistant", text: ev.text, at: ev.at, streaming: true });
    case "SUPERVISOR_EVENT_KIND_MESSAGE_END":
      if (last?.type === "assistant" && last.streaming) {
        const log = [...v.log.slice(0, -1), { ...last, text: ev.text || last.text, streaming: false }];
        return { ...v, log };
      }
      return push(v, { type: "assistant", text: ev.text, at: ev.at });
    case "SUPERVISOR_EVENT_KIND_OPERATOR_MESSAGE":
      return push(v, { type: "operator", text: ev.text, at: ev.at });
    case "SUPERVISOR_EVENT_KIND_WAKE":
      return push(v, { type: "wake", text: ev.wakeReason, at: ev.at });
    case "SUPERVISOR_EVENT_KIND_TOOL_START":
      return push(v, { type: "tool", text: `${ev.toolName} started`, at: ev.at });
    case "SUPERVISOR_EVENT_KIND_TOOL_END":
      return push(v, { type: "tool", text: `${ev.toolName} finished`, at: ev.at });
    case "SUPERVISOR_EVENT_KIND_APPROVAL_CREATED": {
      const a = ev.approval;
      if (!a) return v;
      const pending = v.state?.pendingApprovals ?? [];
      const next = push(v, { type: "approval", text: `approval requested: ${a.summary}`, at: ev.at });
      return pending.some((p) => p.id === a.id) ? next : patch(next, { pendingApprovals: [...pending, a] });
    }
    case "SUPERVISOR_EVENT_KIND_APPROVAL_RESOLVED": {
      const a = ev.approval;
      if (!a) return v;
      const pending = (v.state?.pendingApprovals ?? []).filter((p) => p.id !== a.id);
      return patch(push(v, { type: "approval", text: `approval resolved: ${a.summary}`, at: ev.at }), {
        pendingApprovals: pending,
      });
    }
    case "SUPERVISOR_EVENT_KIND_CONTEXT_METER":
      return patch(v, { context: ev.context });
    case "SUPERVISOR_EVENT_KIND_STATUS_SNAPSHOT":
      return patch(v, { lastStatusSnapshot: ev.statusSnapshot });
    case "SUPERVISOR_EVENT_KIND_RECYCLE_STATE":
      return patch(v, { recyclePending: ev.recyclePending, recycleReason: ev.recycleReason });
    default:
      return v;
  }
}

export function supervisorReducer(v: SupervisorView, ev: SupervisorStreamEvent): SupervisorView {
  switch (ev.type) {
    case "reset":
      return initialSupervisorView;
    case "connected":
      return { ...v, connected: true };
    case "disconnected":
      return { ...v, connected: false };
    case "snapshot":
      return { ...v, state: ev.data };
    case "event":
      return applyEvent(v, ev.data);
  }
}

/** Follows one supervisor's event stream for the component's lifetime. */
export function useSupervisorStream(id: string, url = supervisorEventsURL(id)): SupervisorView {
  const [view, dispatch] = useReducer(supervisorReducer, initialSupervisorView);
  useEffect(() => {
    // A new stream belongs to a different supervisor (or a fresh session):
    // never carry the previous one's log, approvals or meter across.
    dispatch({ type: "reset" });
    const es = new EventSource(url);
    es.onopen = () => dispatch({ type: "connected" });
    // EventSource reconnects by itself; the next snapshot resyncs the state.
    es.onerror = () => dispatch({ type: "disconnected" });
    for (const name of ["snapshot", "event"] as const) {
      es.addEventListener(name, (msg) => {
        try {
          dispatch({ type: name, data: JSON.parse((msg as MessageEvent<string>).data) } as SupervisorStreamEvent);
        } catch {
          // A malformed event is dropped; the next snapshot corrects state.
        }
      });
    }
    return () => es.close();
  }, [url]);
  return view;
}

const pct = (n: number, d: number) => (d > 0 ? Math.min(100, Math.round((n / d) * 100)) : 0);
const num = (n: number) => n.toLocaleString("en-US");
const plural = (n: number, one: string, many = `${one}s`) => `${n} ${n === 1 ? one : many}`;

type Tone = "ok" | "warn" | "danger" | "neutral" | "accent";

const PILL_TONES: Record<Tone, string> = {
  ok: "border-ok/35 bg-ok-tint text-ok",
  warn: "border-warn/35 bg-warn-tint text-warn",
  danger: "border-danger/40 bg-danger-tint text-danger",
  neutral: "border-line bg-neutral-tint text-muted",
  accent: "border-accent/35 bg-accent-tint text-accent",
};

const PILL =
  "inline-flex shrink-0 items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap";

function Pill({
  tone,
  icon: Icon,
  title,
  children,
}: {
  tone: Tone;
  icon?: LucideIcon;
  title?: string;
  children: ReactNode;
}) {
  return (
    <span title={title} className={cx(PILL, PILL_TONES[tone])}>
      {Icon && <Icon aria-hidden="true" className="size-3" />}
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

/**
 * The badge on a dangerous deploy approval: solid semantic danger with
 * on-accent text (>= 4.5:1 in both themes) and an icon, so it reads without
 * color too.
 */
function DangerBadge() {
  return (
    <span className={cx(PILL, "border-danger-solid bg-danger-solid tracking-wide text-on-accent uppercase")}>
      <ShieldAlert aria-hidden="true" className="size-3" />
      dangerous
    </span>
  );
}

const MUTED = "m-0 text-[0.8125rem] text-muted";
const INPUT =
  "h-8 min-w-0 flex-1 rounded-md border border-line-strong bg-inset px-2.5 text-sm text-fg placeholder:text-subtle disabled:opacity-60";

/** A workstation panel: an h2 with an icon and optional count, then its body. */
function Panel({
  title,
  icon: Icon,
  count,
  hot,
  id,
  actions,
  className,
  bodyClassName = "p-4",
  children,
}: {
  title: string;
  icon: LucideIcon;
  count?: number;
  /** Paints a non-zero count as waiting on the operator (danger for a sev1). */
  hot?: boolean | "danger";
  id?: string;
  actions?: ReactNode;
  className?: string;
  bodyClassName?: string;
  children: ReactNode;
}) {
  const headingId = useId();
  return (
    <section
      id={id}
      aria-labelledby={headingId}
      className={cx(
        "min-w-0 scroll-mt-20 rounded-lg border bg-panel",
        hot === "danger" && count ? "border-danger/60" : "border-line",
        className,
      )}
    >
      <div className="flex min-h-11 items-center justify-between gap-2 border-b border-line px-4 py-2">
        <h2 id={headingId} className="m-0 flex items-center gap-2 text-sm font-semibold">
          <Icon aria-hidden="true" className="size-4 shrink-0 text-muted" />
          {title}
          {count !== undefined && (
            <span
              className={cx(
                "rounded-full px-2 text-xs font-semibold tabular-nums",
                hot === "danger" && count > 0
                  ? "bg-danger-solid text-on-accent"
                  : hot && count > 0
                    ? "bg-warn-tint text-warn"
                    : "bg-neutral-tint text-fg",
              )}
            >
              {count}
            </span>
          )}
        </h2>
        {actions}
      </div>
      <div className={bodyClassName}>{children}</div>
    </section>
  );
}

/** The display name of a supervisor, with its id when another shares the host. */
export function supervisorLabel(s: SupervisorInfo, all: readonly SupervisorInfo[] = []): string {
  if (!s.host) return s.supervisorId;
  return all.some((o) => o.host === s.host && o.supervisorId !== s.supervisorId) ? `${s.host} (${s.supervisorId})` : s.host;
}

/** DELETE /api/v1/supervisors/{id}; one already gone counts as deleted. */
async function deleteSupervisor(id: string) {
  try {
    await api.deleteSupervisor(id);
  } catch (err) {
    if (err instanceof ApiError && err.status === 404) return;
    throw err;
  }
}

/** The Delete control for a stale supervisor: an accessible confirmation, then DELETE. */
function DeleteSupervisor({
  supervisor,
  label,
  onDeleted,
  size = "sm",
}: {
  supervisor: SupervisorInfo;
  label: string;
  onDeleted?: () => void;
  size?: "sm" | "md";
}) {
  return (
    <ConfirmDialog
      trigger={
        <Button variant="ghost" size={size} aria-label={`Delete supervisor ${label}`} className="hover:text-danger">
          <Trash2 aria-hidden="true" className="size-3.5" />
          Delete
        </Button>
      }
      title={`Delete supervisor ${label}?`}
      description={
        <>
          The hub drops the registration of this stale supervisor on{" "}
          <strong className="text-fg">{supervisor.host || "its host"}</strong> (
          <span className="font-mono">{supervisor.supervisorId}</span>) and its last runtime state. If it reconnects
          later, it registers again.
        </>
      }
      confirmLabel="Delete supervisor"
      onConfirm={async () => {
        await deleteSupervisor(supervisor.supervisorId);
        onDeleted?.();
      }}
    />
  );
}

/** A context-tokens bar: ok below 75%, warn below 90%, danger above. */
function TokenBar({ used, high, label, size = "md" }: { used: number; high: number; label: string; size?: "sm" | "md" }) {
  const p = pct(used, high);
  return (
    <div
      role="meter"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={high}
      aria-valuenow={used}
      aria-valuetext={`${num(used)} of ${num(high)} tokens (${p}%)`}
      className={cx("overflow-hidden rounded-full border border-line bg-inset", size === "sm" ? "h-1.5" : "h-2")}
    >
      <div
        className={cx("h-full rounded-full", p >= 90 ? "bg-danger" : p >= 75 ? "bg-warn" : "bg-ok")}
        style={{ width: `${p}%` }}
      />
    </div>
  );
}

function ContextMeter({ meter }: { meter: SupervisorContextMeter | null }) {
  if (!meter) return <p className={MUTED}>No context meter reported yet.</p>;
  return (
    <div>
      <p className="m-0 mb-1.5 flex items-baseline justify-between gap-2 text-[0.8125rem]">
        <span className="font-medium tabular-nums">
          {num(meter.estimatedTokens)} <span className="font-normal text-muted">/ {num(meter.trimHighTokens)} tokens</span>
        </span>
        <span className="text-muted tabular-nums">{pct(meter.estimatedTokens, meter.trimHighTokens)}%</span>
      </p>
      <TokenBar used={meter.estimatedTokens} high={meter.trimHighTokens} label="Context tokens" />
      <p className={cx(MUTED, "mt-1.5 text-xs")}>
        trims to {num(meter.trimTargetTokens)} · {plural(meter.trimCount, "trim")}
        {meter.lastTrimAt && (
          <>
            {" · last "}
            <Ago iso={meter.lastTrimAt} />
          </>
        )}
      </p>
    </div>
  );
}

type DeployDetails = {
  dangerous: boolean;
  matches: string[];
  callout: string;
  bead: string;
  title: string;
  epic: { id: string; title: string } | null;
  labels: string[];
  description: string;
  files: string[];
  externalRef: string;
};

const str = (v: unknown): string => (typeof v === "string" ? v : "");
const strs = (v: unknown): string[] => (Array.isArray(v) ? v.filter((m): m is string => typeof m === "string") : []);

// parseDeployDetails reads a deploy card's details JSON: the blast radius
// ({dangerous, matches, callout}) plus the deploy's context. Anything else is
// null so the raw text is shown instead.
function parseDeployDetails(details: string): DeployDetails | null {
  try {
    const v: unknown = JSON.parse(details);
    if (typeof v !== "object" || v === null || Array.isArray(v)) return null;
    const o = v as Record<string, unknown>;
    if (typeof o.dangerous !== "boolean" || !Array.isArray(o.matches)) return null;
    const e = typeof o.epic === "object" && o.epic !== null ? (o.epic as Record<string, unknown>) : null;
    return {
      dangerous: o.dangerous === true,
      matches: strs(o.matches),
      callout: str(o.callout),
      bead: str(o.bead),
      title: str(o.title),
      epic: e && str(e.id) ? { id: str(e.id), title: str(e.title) } : null,
      labels: strs(o.labels),
      description: str(o.description),
      files: strs(o.files),
      externalRef: str(o.external_ref),
    };
  } catch {
    return null;
  }
}

function DeployContext({ d }: { d: DeployDetails }) {
  return (
    <div className="mt-2 flex flex-col gap-2 text-[0.8125rem]">
      {(d.callout || d.matches.length > 0) && (
        <div
          className={cx(
            "rounded-md border px-3 py-2",
            d.dangerous ? "border-danger/45 bg-danger-tint" : "border-line bg-inset",
          )}
        >
          <p className={cx("m-0 flex items-center gap-1.5 font-semibold", d.dangerous ? "text-danger" : "text-fg")}>
            {d.dangerous && <TriangleAlert aria-hidden="true" className="size-3.5 shrink-0" />}
            Blast radius
          </p>
          {d.callout && <p className="m-0 mt-0.5 text-fg">{d.callout}</p>}
          {d.matches.length > 0 && (
            <ul className="m-0 mt-1 list-none p-0 text-xs" aria-label="Blast radius matches">
              {d.matches.map((m, i) => (
                <li key={`${i}:${m}`} className="font-mono break-all text-fg">
                  {m}
                </li>
              ))}
            </ul>
          )}
        </div>
      )}
      {(d.bead || d.title) && (
        <p className="m-0 text-fg">
          {d.bead && <span className="font-mono text-xs">{d.bead}</span>}
          {d.bead && d.title && " · "}
          {d.title}
        </p>
      )}
      {d.epic && (
        <p className={MUTED}>
          epic <span className="font-mono text-xs">{d.epic.id}</span>
          {d.epic.title && ` · ${d.epic.title}`}
        </p>
      )}
      {d.labels.length > 0 && (
        <ul className="m-0 flex list-none flex-wrap gap-1 p-0" aria-label="Labels">
          {d.labels.map((l, i) => (
            <li key={`${i}:${l}`} className="rounded-full border border-line bg-elevated px-2 text-xs leading-5 text-fg">
              {l}
            </li>
          ))}
        </ul>
      )}
      {d.externalRef && (
        <p className={MUTED}>
          ref <span className="font-mono text-xs">{d.externalRef}</span>
        </p>
      )}
      {d.files.length > 0 && (
        <ul className="m-0 list-none p-0 text-xs text-muted" aria-label="Touched files">
          {d.files.map((f, i) => (
            <li key={`${i}:${f}`} className="font-mono break-all">
              {f}
            </li>
          ))}
        </ul>
      )}
      {d.description && (
        <pre
          tabIndex={0}
          aria-label="Deploy description"
          className="m-0 max-h-48 overflow-auto rounded-md border border-line bg-inset px-2.5 py-2 font-mono text-xs whitespace-pre-wrap text-fg"
        >
          {d.description}
        </pre>
      )}
    </div>
  );
}

function ApprovalCard({ supervisorId, approval, enabled }: {
  supervisorId: string;
  approval: SupervisorApproval;
  enabled: boolean;
}) {
  const [note, setNote] = useState("");
  const { busy, error, run } = useAction();
  const summaryId = useId();
  const deploy = approval.kind === "deploy" ? parseDeployDetails(approval.details) : null;
  const decide = (verdict: "SUPERVISOR_APPROVAL_VERDICT_APPROVED" | "SUPERVISOR_APPROVAL_VERDICT_REJECTED") =>
    void run(() => api.supervisorApproval(supervisorId, approval.id, verdict, note.trim()));
  return (
    <article
      aria-labelledby={summaryId}
      className={cx("rounded-lg border p-3", deploy?.dangerous ? "border-danger/50 bg-panel" : "border-line bg-inset")}
    >
      <p className="m-0 flex flex-wrap items-center gap-1.5 text-xs text-muted">
        {deploy?.dangerous && <DangerBadge />}
        <Pill tone="warn">{approval.kind}</Pill>
        <span className="font-mono break-all">{approval.repo}</span>
        <span aria-hidden="true">·</span>
        <Ago iso={approval.createdAt} />
      </p>
      <p id={summaryId} className="m-0 mt-1.5 text-sm font-medium whitespace-pre-wrap text-fg">
        {approval.summary}
      </p>
      {deploy ? (
        <DeployContext d={deploy} />
      ) : (
        approval.details && <p className={cx(MUTED, "mt-1 whitespace-pre-wrap")}>{approval.details}</p>
      )}
      <div className="mt-3 flex flex-wrap items-center gap-2">
        <input
          aria-label={`Note for ${approval.id}`}
          placeholder="Note (optional)"
          value={note}
          onChange={(e) => setNote(e.target.value)}
          disabled={!enabled}
          className={cx(INPUT, "basis-full")}
        />
        <Button variant="primary" size="sm" disabled={!enabled || busy} onClick={() => decide("SUPERVISOR_APPROVAL_VERDICT_APPROVED")}>
          <Check aria-hidden="true" className="size-3.5" />
          Approve
        </Button>
        <Button variant="secondary" size="sm" disabled={!enabled || busy} onClick={() => decide("SUPERVISOR_APPROVAL_VERDICT_REJECTED")}>
          <X aria-hidden="true" className="size-3.5" />
          Reject
        </Button>
      </div>
      <div className="text-[0.8125rem]">
        <ErrorText error={error} />
      </div>
    </article>
  );
}

/**
 * An open escalation the operator can act on. The needs-you variant is either
 * a sev1 alert (danger-toned) or a non-sev1 owner decision (warn-toned, with
 * a Decision needed badge), showing what happened, what is at risk (when
 * stated or sev1), the one thing to do and what changed. The digest variant is
 * a quiet, not-urgent decision. Both answer through the answer route (the
 * runtime remembers the answer and stays quiet until the state gets worse),
 * and offer Clear exhaustion (when the run is exhausted), Park and Dismiss.
 */
function EscalationCard({ supervisorId, escalation: e, enabled, variant = "needsYou" }: {
  supervisorId: string;
  escalation: SupervisorEscalation;
  enabled: boolean;
  variant?: "needsYou" | "digest";
}) {
  const hubState = useHub();
  const [text, setText] = useState(e.suggestedAction === "close-bead" && e.beadId ? `Close bead ${e.beadId}.` : "");
  const [sent, setSent] = useState("");
  const send = useAction();
  const dismiss = useAction();
  const [parking, setParking] = useState(false);
  const summaryId = useId();
  const answerId = useId();
  const target = exhaustedRunTarget(hubState, e);
  const badge = e.flow ? `${e.flow}/${e.kind}` : e.kind;
  const busy = send.busy || dismiss.busy || parking;
  const needsYou = variant === "needsYou";
  const sev1 = isEscalationSev1(e);
  const suggestion = needsYou ? null : doThis(e);
  const answer = async (ev: FormEvent) => {
    ev.preventDefault();
    setSent("");
    if (await send.run(() => api.supervisorAnswerEscalation(supervisorId, e.id, text.trim()))) {
      setText("");
      setSent("Answer sent. It stays quiet until its state gets worse.");
    }
  };
  const clearExhaustion = async () => {
    if (!target) return;
    setSent("");
    const res = await api.clearExhausted(target.clientId, target.runId, `operator clear from hub (escalation ${e.id})`);
    if (!res?.cleared) throw new Error("nothing to clear: the run is no longer exhausted");
    setSent("Exhaustion cleared.");
    // Best effort: close the card now rather than at the next unblock poll. A
    // failure here (the supervisor went offline, the card already closed) is
    // not an error of the clear that succeeded.
    if (!enabled) return;
    try {
      await api.supervisorResolveEscalation(supervisorId, e.id);
    } catch {
      // The next snapshot or the unblock poll closes the card.
    }
  };
  return (
    <article
      aria-labelledby={summaryId}
      className={cx(
        "min-w-0 rounded-lg border bg-inset p-3",
        needsYou
          ? sev1
            ? "border-danger/60 border-l-4 border-l-danger-solid"
            : "border-warn/50 border-l-4 border-l-warn"
          : "border-line",
      )}
    >
      <p className="m-0 flex flex-wrap items-center gap-1.5 text-xs text-muted">
        {needsYou ? sev1 ? <Sev1Badge /> : <DecisionNeededBadge /> : <SeverityPill severity={e.severity} />}
        <Pill tone={needsYou ? (sev1 ? "danger" : "warn") : "neutral"}>{badge}</Pill>
        <EscalationSource e={e} />
        <span aria-hidden="true">·</span>
        <Ago iso={e.createdAt} />
      </p>
      {needsYou ? (
        <NeedsYouFacts escalation={e} summaryId={summaryId} />
      ) : (
        <>
          <p id={summaryId} className="m-0 mt-1.5 text-sm font-medium whitespace-pre-wrap text-fg">
            {e.summary}
          </p>
          <p className="m-0 mt-1 text-[0.8125rem] whitespace-pre-wrap text-fg">
            {e.diagnosis || <span className="text-muted">Awaiting the supervisor&apos;s diagnosis.</span>}
          </p>
          {suggestion && (
            <p className="m-0 mt-1 text-[0.8125rem] whitespace-pre-wrap text-fg">
              <span className="text-muted">Suggested: </span>
              {suggestion}
            </p>
          )}
        </>
      )}
      <form className="mt-3 flex flex-wrap items-center gap-2" onSubmit={answer}>
        <label htmlFor={answerId} className="sr-only">
          Answer for {e.id}
        </label>
        <input
          id={answerId}
          placeholder="Your answer, e.g. replacement is on the way"
          value={text}
          onChange={(ev) => setText(ev.target.value)}
          disabled={!enabled}
          className={cx(INPUT, "basis-full")}
        />
        <Button type="submit" variant="primary" size="sm" disabled={!enabled || busy || text.trim() === ""}>
          <Send aria-hidden="true" className="size-3.5" />
          Send answer
        </Button>
        {target && (
          <ConfirmDialog
            tone="primary"
            trigger={
              <Button type="button" variant="secondary" size="sm" disabled={busy}>
                Clear exhaustion
              </Button>
            }
            title={`Clear exhaustion for ${target.runId}?`}
            description={
              <>
                The scheduler forgets that run <span className="font-mono">{target.runId}</span> ran out of attempts
                and may pick it up again on its next tick.
              </>
            }
            confirmLabel="Clear exhaustion"
            onConfirm={clearExhaustion}
          />
        )}
        <ParkEscalationDialog
          escalation={e}
          onBusyChange={setParking}
          onPark={(reason, resumeCondition, opts) =>
            api.supervisorParkEscalation(supervisorId, e.id, reason, resumeCondition, opts)
          }
          trigger={
            <Button type="button" variant="secondary" size="sm" disabled={!enabled || busy}>
              <Pause aria-hidden="true" className="size-3.5" />
              Park
            </Button>
          }
        />
        <Button
          type="button"
          variant="secondary"
          size="sm"
          disabled={!enabled || busy}
          onClick={() => void dismiss.run(() => api.supervisorResolveEscalation(supervisorId, e.id))}
        >
          Dismiss
        </Button>
      </form>
      {sent && (
        <p role="status" className="m-0 mt-2 text-[0.8125rem] text-ok">
          {sent}
        </p>
      )}
      <div className="text-[0.8125rem]">
        <ErrorText error={send.error} />
        <ErrorText error={dismiss.error} />
      </div>
    </article>
  );
}

/** Where an escalation is from: repository (or its loop) and target, in mono. */
function EscalationSource({ e }: { e: SupervisorEscalation }) {
  const hubState = useHub();
  const owner = e.clientId ? hubState.clients.find((c) => c.clientId === e.clientId) : undefined;
  const repo = owner ? repoLabel(owner, hubState.clients) : e.repo;
  return (
    <>
      {repo && <span className="font-mono break-all">{repo}</span>}
      {e.target && (
        <>
          <span aria-hidden="true">·</span>
          <span className="font-mono break-all">{e.target}</span>
        </>
      )}
    </>
  );
}

/**
 * A quiet digest card with only Dismiss: an answered escalation (what the
 * operator said and when) or one the supervisor has in hand (FYI).
 */
function QuietEscalationCard({ supervisorId, escalation: e, enabled, kind }: {
  supervisorId: string;
  escalation: SupervisorEscalation;
  enabled: boolean;
  kind: "answered" | "inHand";
}) {
  const dismiss = useAction();
  const summaryId = useId();
  return (
    <article aria-labelledby={summaryId} className="min-w-0 rounded-lg border border-line bg-inset p-3">
      <p className="m-0 flex flex-wrap items-center gap-1.5 text-xs text-muted">
        {kind === "answered" ? (
          <Pill tone="neutral" icon={MessageSquareReply}>
            answered
          </Pill>
        ) : (
          <Pill tone="neutral" icon={Workflow}>
            in hand
          </Pill>
        )}
        <SeverityPill severity={e.severity} />
        <EscalationSource e={e} />
      </p>
      <p id={summaryId} className="m-0 mt-1.5 text-sm font-medium whitespace-pre-wrap text-fg">
        {e.summary}
      </p>
      {kind === "answered" ? (
        <>
          <p className="m-0 mt-1 flex flex-wrap items-center gap-x-1.5 gap-y-1 text-[0.8125rem] whitespace-pre-wrap text-fg">
            <span className="min-w-0 break-words">
              <span className="text-muted">{escalationAnswerLead(e)} </span>
              {e.answer ? <q>{e.answer}</q> : <span className="text-muted">(no text)</span>}
              {e.answeredAt && (
                <span className="text-muted">
                  {" · "}
                  <Ago iso={e.answeredAt} />
                </span>
              )}
            </span>
            {e.answerInformationOnly && <InformationOnlyPill />}
          </p>
          <p className={cx(MUTED, "mt-1 text-xs")}>Quiet until its state gets worse.</p>
        </>
      ) : (
        e.diagnosis && <p className="m-0 mt-1 text-[0.8125rem] whitespace-pre-wrap text-fg">{e.diagnosis}</p>
      )}
      <div className="mt-2 flex flex-wrap items-center gap-2">
        <Button
          type="button"
          variant="secondary"
          size="sm"
          disabled={!enabled || dismiss.busy}
          onClick={() => void dismiss.run(() => api.supervisorResolveEscalation(supervisorId, e.id))}
        >
          Dismiss
        </Button>
      </div>
      <div className="text-[0.8125rem]">
        <ErrorText error={dismiss.error} />
      </div>
    </article>
  );
}

/** A recently closed escalation: read-only, with why and when it closed. */
function ClosedEscalationRow({ escalation: e }: { escalation: SupervisorEscalation }) {
  return (
    <li className="flex min-w-0 flex-col gap-0.5 px-3 py-2">
      <p className="m-0 text-[0.8125rem] font-medium whitespace-pre-wrap text-fg">{e.summary}</p>
      <p className="m-0 flex flex-wrap items-center gap-x-1.5 text-xs text-muted">
        <CircleCheck aria-hidden="true" className="size-3 shrink-0 text-ok" />
        <span className="min-w-0 break-words text-fg">{e.closeReason || "closed"}</span>
        {e.closedAt && (
          <>
            <span aria-hidden="true">·</span>
            <Ago iso={e.closedAt} />
          </>
        )}
        {(e.repo || e.target) && <span aria-hidden="true">·</span>}
        <EscalationSource e={e} />
      </p>
    </li>
  );
}

const DIGEST_GROUPS: { key: DigestGroup; title: string; hint: string }[] = [
  { key: "decision", title: "Your decision, not urgent", hint: "Answer, park or dismiss when you have time." },
  { key: "chores", title: "Overdue chores", hint: "Chores only a person can do, past their due date." },
  { key: "inHand", title: "In hand", hint: "The supervisor is fixing these or following their bead." },
  { key: "answered", title: "Answered", hint: "Quiet until their state gets worse." },
  { key: "closed", title: "Recently closed", hint: "Closed in the last 24 hours, most closed by themselves." },
];

/**
 * Everything on the supervisor that is not needs-you: not-urgent decisions,
 * overdue chores, items in hand, answered ones and what closed recently.
 * Quiet and collapsed: nothing here counts as waiting on the operator.
 */
function DigestPanel({ supervisorId, digest, enabled }: {
  supervisorId: string;
  digest: Record<DigestGroup, SupervisorEscalation[]>;
  enabled: boolean;
}) {
  const [open, setOpen] = useState(false);
  const headingId = useId();
  const bodyId = useId();
  const total = digestSize(digest);
  return (
    <section aria-labelledby={headingId} className="min-w-0 rounded-lg border border-line bg-panel">
      <h2 id={headingId} className="m-0 text-sm font-semibold">
        <button
          type="button"
          aria-expanded={open}
          aria-controls={bodyId}
          onClick={() => setOpen((v) => !v)}
          className={cx(
            "flex min-h-11 w-full cursor-pointer items-center justify-start gap-2 rounded-lg border-0 bg-transparent px-4 py-2",
            "text-left font-semibold",
            "hover:bg-neutral-tint focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-focus",
            open && "rounded-b-none",
          )}
        >
          <Inbox aria-hidden="true" className="size-4 shrink-0 text-muted" />
          Digest
          <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">{total}</span>
          <ChevronDown
            aria-hidden="true"
            className={cx(
              "ml-auto size-4 shrink-0 text-muted transition-transform motion-reduce:transition-none",
              open && "rotate-180",
            )}
          />
        </button>
      </h2>
      <div id={bodyId} hidden={!open} className="border-t border-line p-4">
        <p className={cx(MUTED, "mb-3")}>
          Handled by the supervisor or not urgent. Nothing here counts as waiting on you.
        </p>
        {total === 0 ? (
          <p className={MUTED}>The digest is empty.</p>
        ) : (
          <div className="flex flex-col gap-4">
            {DIGEST_GROUPS.filter((g) => digest[g.key].length > 0).map((g) => (
              <DigestGroupSection key={g.key} title={g.title} hint={g.hint} count={digest[g.key].length}>
                {g.key === "closed" ? (
                  <ul className="m-0 list-none divide-y divide-line rounded-lg border border-line bg-inset p-0">
                    {digest.closed.map((e) => (
                      <ClosedEscalationRow key={`${e.id}-${e.closedAt ?? ""}`} escalation={e} />
                    ))}
                  </ul>
                ) : (
                  <div className="flex flex-col gap-3">
                    {digest[g.key].map((e) =>
                      g.key === "answered" || g.key === "inHand" ? (
                        <QuietEscalationCard
                          key={e.id}
                          supervisorId={supervisorId}
                          escalation={e}
                          enabled={enabled}
                          kind={g.key}
                        />
                      ) : (
                        <EscalationCard
                          key={e.id}
                          supervisorId={supervisorId}
                          escalation={e}
                          enabled={enabled}
                          variant="digest"
                        />
                      ),
                    )}
                  </div>
                )}
              </DigestGroupSection>
            ))}
          </div>
        )}
      </div>
    </section>
  );
}

function DigestGroupSection({ title, hint, count, children }: {
  title: string;
  hint: string;
  count: number;
  children: ReactNode;
}) {
  const headingId = useId();
  return (
    <section aria-labelledby={headingId} className="min-w-0">
      <h3 id={headingId} className="m-0 flex items-center gap-2 text-[0.8125rem] font-semibold text-fg">
        {title}
        <span className="rounded-full bg-neutral-tint px-1.5 text-[0.6875rem] font-semibold text-fg tabular-nums">
          {count}
        </span>
      </h3>
      <p className={cx(MUTED, "mb-2 text-xs")}>{hint}</p>
      {children}
    </section>
  );
}

/** How long until a future instant, coarsely ("in 3m"); "now" once it has passed. */
function dueIn(iso: string, now: number): string {
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return iso;
  const s = Math.round((t - now) / 1000);
  if (s <= 0) return "now";
  if (s < 60) return `in ${s}s`;
  if (s < 3600) return `in ${Math.floor(s / 60)}m`;
  return `in ${Math.floor(s / 3600)}h`;
}

/** A live-ticking countdown to a deadline; the absolute time is in the tooltip and datetime. */
function DueIn({ iso }: { iso: string }) {
  // Subscribing re-renders on each tick; reading the wall clock keeps a first
  // render between ticks fresh, as Ago does.
  useNow();
  return (
    <time dateTime={iso} title={iso}>
      {dueIn(iso, Date.now())}
    </time>
  );
}

/**
 * Escalations the supervisor's LLM is still judging: diagnostic only, so the
 * panel starts collapsed, stays neutral and offers no actions. Anything not
 * resolved by its deadline fails open to Needs decision on its own.
 */
function TriagingPanel({ escalations }: { escalations: SupervisorEscalation[] }) {
  const [open, setOpen] = useState(false);
  const headingId = useId();
  const bodyId = useId();
  return (
    <section aria-labelledby={headingId} className="min-w-0 rounded-lg border border-line bg-panel">
      <h2 id={headingId} className="m-0 text-sm font-semibold">
        <button
          type="button"
          aria-expanded={open}
          aria-controls={bodyId}
          onClick={() => setOpen((v) => !v)}
          className={cx(
            "flex min-h-11 w-full cursor-pointer items-center justify-start gap-2 rounded-lg border-0 bg-transparent px-4 py-2",
            "text-left font-semibold",
            "hover:bg-neutral-tint focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-focus",
            open && "rounded-b-none",
          )}
        >
          <Hourglass aria-hidden="true" className="size-4 shrink-0 text-muted" />
          Triaging
          <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">
            {escalations.length}
          </span>
          <ChevronDown
            aria-hidden="true"
            className={cx(
              "ml-auto size-4 shrink-0 text-muted transition-transform motion-reduce:transition-none",
              open && "rotate-180",
            )}
          />
        </button>
      </h2>
      <div id={bodyId} hidden={!open} className="border-t border-line p-4">
        <p className={cx(MUTED, "mb-3")}>
          The supervisor is still judging these. Not counted as waiting on you: any it cannot resolve by its deadline
          moves to Needs decision.
        </p>
        <div className="flex flex-col gap-3">
          {escalations.map((e) => (
            <TriagingEscalationCard key={e.id} escalation={e} />
          ))}
        </div>
      </div>
    </section>
  );
}

/** A triaging escalation: read-only, with when it reached the supervisor, its deadline and extension. */
function TriagingEscalationCard({ escalation: e }: { escalation: SupervisorEscalation }) {
  const hubState = useHub();
  const summaryId = useId();
  const owner = e.clientId ? hubState.clients.find((c) => c.clientId === e.clientId) : undefined;
  const repo = owner ? repoLabel(owner, hubState.clients) : e.repo;
  const badge = e.flow ? `${e.flow}/${e.kind}` : e.kind;
  return (
    <article aria-labelledby={summaryId} className="rounded-lg border border-line bg-inset p-3">
      <p className="m-0 flex flex-wrap items-center gap-1.5 text-xs text-muted">
        <Pill tone="neutral" icon={Hourglass}>
          triaging
        </Pill>
        <Pill tone="neutral">{badge}</Pill>
        {repo && <span className="font-mono break-all">{repo}</span>}
        {e.target && (
          <>
            <span aria-hidden="true">·</span>
            <span className="font-mono break-all">{e.target}</span>
          </>
        )}
      </p>
      <p id={summaryId} className="m-0 mt-1.5 text-sm font-medium whitespace-pre-wrap text-fg">
        {e.summary}
      </p>
      {e.diagnosis && <p className="m-0 mt-1 text-[0.8125rem] whitespace-pre-wrap text-fg">{e.diagnosis}</p>}
      <dl className="m-0 mt-2 [display:grid] grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1 text-[0.8125rem]">
        <dt className="text-muted">Delivered</dt>
        <dd className="m-0 text-fg">
          {e.triageDeliveredAt ? <Ago iso={e.triageDeliveredAt} /> : <span className="text-muted">Queued</span>}
        </dd>
        {e.triageDeadlineAt && (
          <>
            <dt className="text-muted">Deadline</dt>
            <dd className="m-0 text-fg">
              <DueIn iso={e.triageDeadlineAt} />
            </dd>
          </>
        )}
        <dt className="text-muted">Extension</dt>
        <dd className="m-0 text-fg">{e.triageExtended ? "Extended once" : "Not extended"}</dd>
      </dl>
    </article>
  );
}

/** The runner scrubs a parked escalation's reason and resume condition to this many bytes. */
const MAX_PARK_FIELD_BYTES = 512;

/**
 * Unacknowledged sev1 park upper bound in the browser: the runtime's 72h cap
 * minus a fixed 5-minute clock-skew margin. Shared by both the 72h preset and
 * Custom expiry validation.
 */
const SEV1_PARK_CLOCK_SKEW_MARGIN_MS = 5 * 60 * 1000;
const SEV1_UNACKED_PARK_MAX_MS = 72 * 60 * 60 * 1000 - SEV1_PARK_CLOCK_SKEW_MARGIN_MS;

type ParkExpiryMode = "4h" | "24h" | "72h" | "custom" | "no-expiry";

const PARK_EXPIRY_OPTIONS: readonly { value: ParkExpiryMode; label: string }[] = [
  { value: "4h", label: "4h" },
  { value: "24h", label: "24h" },
  { value: "72h", label: "72h" },
  { value: "custom", label: "Custom" },
  { value: "no-expiry", label: "No expiry" },
];

const PARK_EXPIRY_PRESET_MS: Record<"4h" | "24h" | "72h", number> = {
  "4h": 4 * 60 * 60 * 1000,
  "24h": 24 * 60 * 60 * 1000,
  "72h": SEV1_UNACKED_PARK_MAX_MS,
};

const RFC3339_RE = /^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:Z|[+-]\d{2}:\d{2})$/;

/** Whether the Park dialog applies sev1 guardrails (runtime treats unknown/empty severity as sev1). */
const isParkSev1 = (e: Pick<SupervisorEscalation, "severity">) => e.severity !== "sev2" && e.severity !== "sev3";

const formatRFC3339UTC = (ms: number) => new Date(Math.floor(ms / 1000) * 1000).toISOString().replace(".000Z", "Z");

function validateSev1Park(
  mode: ParkExpiryMode,
  custom: string,
  ack: boolean,
  now: number,
): { ok: true; expiresAt?: string } | { ok: false; error: string; customInvalid?: boolean } {
  if (mode === "no-expiry") {
    return ack
      ? { ok: true }
      : { ok: false, error: "Parking a SEV1 without an expiry requires acknowledging the SEV1 park." };
  }
  if (mode === "custom") {
    const v = custom.trim();
    if (!v) return { ok: false, error: "Enter a future RFC 3339 timestamp, e.g. 2026-12-31T12:00:00Z." };
    if (!RFC3339_RE.test(v)) {
      return { ok: false, error: "Use a valid RFC 3339 timestamp, e.g. 2026-12-31T12:00:00Z.", customInvalid: true };
    }
    const ts = Date.parse(v);
    if (Number.isNaN(ts)) {
      return { ok: false, error: "Use a valid RFC 3339 timestamp, e.g. 2026-12-31T12:00:00Z.", customInvalid: true };
    }
    if (ts <= now) {
      return { ok: false, error: "Expiry must be in the future.", customInvalid: true };
    }
    if (!ack && ts > now + SEV1_UNACKED_PARK_MAX_MS) {
      return {
        ok: false,
        error: "Parking a SEV1 beyond 72h requires acknowledging the SEV1 park.",
        customInvalid: true,
      };
    }
    return { ok: true, expiresAt: v };
  }
  return { ok: true, expiresAt: formatRFC3339UTC(now + PARK_EXPIRY_PRESET_MS[mode]) };
}

const utf8Length = (v: string) => new TextEncoder().encode(v).length;

/**
 * Parks an escalation from an accessible modal dialog: optional labeled reason
 * and resume condition, plus for sev1 (or unknown severity) an expiry radio
 * group (default 24h; 72h preset and Custom cap share the 72h minus 5m skew
 * margin) and explicit acknowledgement checkbox. Escape, Cancel and the
 * backdrop close it and reset form state; focus returns to the trigger.
 */
function ParkEscalationDialog({ escalation: e, trigger, onPark, onBusyChange }: {
  escalation: SupervisorEscalation;
  trigger: ReactNode;
  onPark: (
    reason: string,
    resumeCondition: string,
    opts?: { expiresAt?: string; acknowledge?: boolean },
  ) => Promise<unknown>;
  onBusyChange?: (busy: boolean) => void;
}) {
  useNow();
  const [open, setOpen] = useState(false);
  const [reason, setReason] = useState("");
  const [resume, setResume] = useState("");
  const [expiryMode, setExpiryMode] = useState<ParkExpiryMode>("24h");
  const [customExpiry, setCustomExpiry] = useState("");
  const [ack, setAck] = useState(false);
  const { busy, error, run, clearError } = useAction();
  const reasonId = useId();
  const resumeId = useId();
  const reasonHintId = useId();
  const resumeHintId = useId();
  const expiryName = useId();
  const customId = useId();
  const customHintId = useId();
  const guardMessageId = useId();
  const sev1 = isParkSev1(e);
  const reasonTooLong = utf8Length(reason.trim()) > MAX_PARK_FIELD_BYTES;
  const resumeTooLong = utf8Length(resume.trim()) > MAX_PARK_FIELD_BYTES;
  const sev1Check = sev1 ? validateSev1Park(expiryMode, customExpiry, ack, Date.now()) : { ok: true as const };

  useEffect(() => {
    onBusyChange?.(busy);
  }, [busy, onBusyChange]);

  const change = (next: boolean) => {
    if (busy && !next) return;
    if (!next) {
      setReason("");
      setResume("");
      setExpiryMode("24h");
      setCustomExpiry("");
      setAck(false);
      clearError();
    }
    setOpen(next);
  };
  const submit = async (ev: FormEvent) => {
    ev.preventDefault();
    // The dialog portals out of the DOM but React bubbles through the tree:
    // never let this submit reach the decision form the trigger sits in.
    ev.stopPropagation();
    if (reasonTooLong || resumeTooLong) return;
    if (!sev1) {
      if (await run(() => onPark(reason.trim(), resume.trim()))) change(false);
      return;
    }
    const fresh = validateSev1Park(expiryMode, customExpiry, ack, Date.now());
    if (!fresh.ok) return;
    const opts: { expiresAt?: string; acknowledge?: boolean } = {};
    if (fresh.expiresAt) opts.expiresAt = fresh.expiresAt;
    if (ack) opts.acknowledge = true;
    if (await run(() => onPark(reason.trim(), resume.trim(), opts))) change(false);
  };
  const hint = (tooLong: boolean, id: string, text: string) => (
    <p id={id} className={cx("m-0 mt-1 text-xs", tooLong ? "text-danger" : "text-muted")}>
      {tooLong ? `Too long: at most ${MAX_PARK_FIELD_BYTES} bytes.` : text}
    </p>
  );
  const FIELD =
    "block w-full rounded-md border border-line-strong bg-inset px-2.5 py-1.5 text-sm text-fg placeholder:text-subtle disabled:opacity-60";
  const customBlocked = !sev1Check.ok && expiryMode === "custom";
  const noExpiryBlocked = !sev1Check.ok && expiryMode === "no-expiry";
  return (
    <Dialog.Root open={open} onOpenChange={change}>
      <Dialog.Trigger asChild>{trigger}</Dialog.Trigger>
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-50 bg-scrim" />
        <Dialog.Content className="fixed top-1/2 left-1/2 z-50 max-h-[calc(100dvh-2rem)] w-[min(28rem,calc(100vw-2rem))] -translate-x-1/2 -translate-y-1/2 overflow-y-auto rounded-xl border border-line bg-elevated p-5 text-fg shadow-overlay">
          <form onSubmit={submit}>
            <Dialog.Title className="m-0 text-base font-semibold">Park escalation</Dialog.Title>
            <Dialog.Description asChild>
              <div className="mt-1 text-sm text-muted">
                <p className="m-0 font-medium whitespace-pre-wrap text-fg">{e.summary}</p>
                <p className="m-0 mt-1">
                  {sev1
                    ? "It leaves Needs you and stops counting as waiting on you. When an expiry is set, it reopens automatically once the park lapses."
                    : "It leaves Needs decision and stops counting as waiting on you. It stays open under Parked until you unpark or dismiss it."}
                </p>
              </div>
            </Dialog.Description>
            {sev1 && (
              <>
                <div
                  role="note"
                  className="mt-3 flex items-start gap-2 rounded-md border border-danger/45 bg-danger-tint px-3 py-2 text-[0.8125rem] text-fg"
                >
                  <TriangleAlert aria-hidden="true" className="mt-0.5 size-4 shrink-0 text-danger" />
                  <p className="m-0 min-w-0 break-words">
                    <strong className="font-semibold text-danger">SEV1 escalation.</strong> Parking hides an active
                    urgent alert, so choose an expiry up to 72h or acknowledge the SEV1 park.
                  </p>
                </div>
                <fieldset className="m-0 mt-4 min-w-0 border-0 p-0">
                  <legend className="mb-1.5 p-0 text-[0.8125rem] font-medium">Park expiry</legend>
                  <div className="flex flex-wrap gap-1.5">
                    {PARK_EXPIRY_OPTIONS.map((opt) => (
                      <label
                        key={opt.value}
                        className={cx(
                          "relative inline-flex min-h-8 cursor-pointer items-center gap-1.5 rounded-md border px-2.5 text-[0.8125rem] font-medium select-none",
                          "has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-2 has-[:focus-visible]:outline-focus",
                          "has-[:disabled]:cursor-not-allowed has-[:disabled]:opacity-50",
                          expiryMode === opt.value
                            ? "border-accent bg-accent-tint text-fg"
                            : "border-line-strong bg-elevated text-fg hover:bg-hover",
                        )}
                      >
                        <input
                          type="radio"
                          name={expiryName}
                          value={opt.value}
                          checked={expiryMode === opt.value}
                          disabled={busy}
                          onChange={() => setExpiryMode(opt.value)}
                          className="sr-only"
                        />
                        {expiryMode === opt.value && <span aria-hidden="true" className="size-1.5 rounded-full bg-accent" />}
                        {opt.label}
                      </label>
                    ))}
                  </div>
                </fieldset>
                {expiryMode === "custom" && (
                  <div className="mt-3">
                    <label htmlFor={customId} className="mb-1 block text-[0.8125rem] font-medium">
                      Custom expiry (RFC 3339)
                    </label>
                    <input
                      id={customId}
                      value={customExpiry}
                      onChange={(ev) => setCustomExpiry(ev.target.value)}
                      placeholder="2026-12-31T12:00:00Z"
                      disabled={busy}
                      aria-invalid={(!sev1Check.ok && sev1Check.customInvalid) || undefined}
                      aria-describedby={customHintId}
                      autoComplete="off"
                      spellCheck={false}
                      className={cx(FIELD, "h-8 py-0 font-mono aria-invalid:border-danger")}
                    />
                    <p id={customHintId} className={cx("m-0 mt-1 text-xs", customBlocked ? "text-danger" : "text-muted")}>
                      {customBlocked
                        ? sev1Check.error
                        : "Future RFC 3339 timestamp; over 72h requires acknowledging the SEV1 park."}
                    </p>
                  </div>
                )}
                {expiryMode === "no-expiry" && (
                  <p id={guardMessageId} className={cx("m-0 mt-2 text-xs", noExpiryBlocked ? "text-danger" : "text-muted")}>
                    {noExpiryBlocked
                      ? sev1Check.error
                      : "Stays parked until unparked or dismissed; does not reopen automatically."}
                  </p>
                )}
                <div className="mt-3">
                  <label className="inline-flex min-h-6 cursor-pointer items-center gap-2 text-sm text-fg">
                    <input
                      type="checkbox"
                      className="size-4 shrink-0 cursor-pointer accent-[var(--accent)]"
                      checked={ack}
                      disabled={busy}
                      aria-describedby={noExpiryBlocked ? guardMessageId : undefined}
                      onChange={(ev) => setAck(ev.target.checked)}
                    />
                    <span>Acknowledge SEV1 park</span>
                  </label>
                  <p className="m-0 mt-0.5 text-xs text-muted">
                    Records your signed-in operator name on the parked record. Required for No expiry or over 72h.
                  </p>
                </div>
              </>
            )}
            <div className="mt-4">
              <label htmlFor={reasonId} className="mb-1 block text-[0.8125rem] font-medium">
                Reason <span className="font-normal text-muted">(optional)</span>
              </label>
              <textarea
                id={reasonId}
                value={reason}
                onChange={(ev) => setReason(ev.target.value)}
                rows={2}
                disabled={busy}
                aria-invalid={reasonTooLong || undefined}
                aria-describedby={reasonHintId}
                className={cx(FIELD, "resize-y")}
              />
              {hint(reasonTooLong, reasonHintId, "Why it can wait.")}
            </div>
            <div className="mt-3">
              <label htmlFor={resumeId} className="mb-1 block text-[0.8125rem] font-medium">
                Resume condition <span className="font-normal text-muted">(optional)</span>
              </label>
              <input
                id={resumeId}
                value={resume}
                onChange={(ev) => setResume(ev.target.value)}
                disabled={busy}
                aria-invalid={resumeTooLong || undefined}
                aria-describedby={resumeHintId}
                className={cx(FIELD, "h-8 py-0")}
              />
              {hint(resumeTooLong, resumeHintId, "When to pick it back up, e.g. after the release ships.")}
            </div>
            <div className="mt-3 text-sm">
              <ErrorText error={error} />
            </div>
            <div className="mt-4 flex flex-wrap justify-end gap-2">
              <Dialog.Close asChild>
                <Button type="button" variant="secondary" disabled={busy}>
                  Cancel
                </Button>
              </Dialog.Close>
              <Button
                type="submit"
                variant="primary"
                disabled={busy || reasonTooLong || resumeTooLong || !sev1Check.ok}
                aria-busy={busy || undefined}
              >
                {busy && <LoaderCircle aria-hidden="true" className="size-3.5 motion-safe:animate-spin" />}
                Park
              </Button>
            </div>
          </form>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

/** A parked escalation: quiet, read-mostly, with Unpark and Dismiss. */
function ParkedEscalationCard({ supervisorId, escalation: e, enabled }: {
  supervisorId: string;
  escalation: SupervisorEscalation;
  enabled: boolean;
}) {
  const hubState = useHub();
  const unpark = useAction();
  const dismiss = useAction();
  const summaryId = useId();
  const owner = e.clientId ? hubState.clients.find((c) => c.clientId === e.clientId) : undefined;
  const repo = owner ? repoLabel(owner, hubState.clients) : e.repo;
  const badge = e.flow ? `${e.flow}/${e.kind}` : e.kind;
  const busy = unpark.busy || dismiss.busy;
  return (
    <article aria-labelledby={summaryId} className="rounded-lg border border-line bg-inset p-3">
      <p className="m-0 flex flex-wrap items-center gap-1.5 text-xs text-muted">
        <Pill tone="neutral" icon={CirclePause}>
          parked
        </Pill>
        <Pill tone="neutral">{badge}</Pill>
        {repo && <span className="font-mono break-all">{repo}</span>}
        {e.target && (
          <>
            <span aria-hidden="true">·</span>
            <span className="font-mono break-all">{e.target}</span>
          </>
        )}
      </p>
      <p id={summaryId} className="m-0 mt-1.5 text-sm font-medium whitespace-pre-wrap text-fg">
        {e.summary}
      </p>
      {e.diagnosis && <p className="m-0 mt-1 text-[0.8125rem] whitespace-pre-wrap text-fg">{e.diagnosis}</p>}
      <dl className="m-0 mt-2 [display:grid] grid-cols-[auto_minmax(0,1fr)] gap-x-3 gap-y-1 text-[0.8125rem]">
        <dt className="text-muted">Reason</dt>
        <dd className="m-0 whitespace-pre-wrap text-fg">{e.parkedReason || <span className="text-muted">None given</span>}</dd>
        <dt className="text-muted">Resume when</dt>
        <dd className="m-0 whitespace-pre-wrap text-fg">{e.resumeCondition || <span className="text-muted">None given</span>}</dd>
        {e.parkedAt && (
          <>
            <dt className="text-muted">Parked</dt>
            <dd className="m-0 text-fg">
              <Ago iso={e.parkedAt} />
            </dd>
          </>
        )}
        {e.parkedUntil && (
          <>
            <dt className="text-muted">Expires</dt>
            <dd className="m-0 text-fg">
              <DueIn iso={e.parkedUntil} />
            </dd>
          </>
        )}
        {e.parkedAckBy && (
          <>
            <dt className="text-muted">Acknowledged by</dt>
            <dd className="m-0 min-w-0 font-mono break-all text-fg">{e.parkedAckBy}</dd>
          </>
        )}
      </dl>
      <div className="mt-3 flex flex-wrap items-center gap-2">
        <Button
          type="button"
          variant="secondary"
          size="sm"
          disabled={!enabled || busy}
          onClick={() => void unpark.run(() => api.supervisorUnparkEscalation(supervisorId, e.id))}
        >
          <Undo2 aria-hidden="true" className="size-3.5" />
          Unpark
        </Button>
        <Button
          type="button"
          variant="secondary"
          size="sm"
          disabled={!enabled || busy}
          onClick={() => void dismiss.run(() => api.supervisorResolveEscalation(supervisorId, e.id))}
        >
          Dismiss
        </Button>
      </div>
      <div className="text-[0.8125rem]">
        <ErrorText error={unpark.error} />
        <ErrorText error={dismiss.error} />
      </div>
    </article>
  );
}

function Controls({ supervisorId, state, enabled }: {
  supervisorId: string;
  state: SupervisorRuntimeState | null;
  enabled: boolean;
}) {
  const { busy, error, run } = useAction();
  const [sent, setSent] = useState("");
  const send = async (action: SupervisorControlAction, label: string) => {
    setSent("");
    if (await run(() => api.supervisorControl(supervisorId, action))) setSent(`${label} requested.`);
  };
  // Recycle and self-release go through ConfirmDialog, which shows their errors.
  const confirmed = async (action: SupervisorControlAction, label: string) => {
    setSent("");
    await api.supervisorControl(supervisorId, action);
    setSent(`${label} requested.`);
  };
  const off = !enabled || busy;
  return (
    <>
      <div className="mt-4 [display:grid] grid-cols-2 gap-2">
        <Button title="Wake the supervisor for a judgment turn" disabled={off} onClick={() => void send("wake", "Wake")}>
          <Zap aria-hidden="true" className="size-3.5" />
          Wake
        </Button>
        <Button title="Trim the context to its target size" disabled={off} onClick={() => void send("trim", "Trim context")}>
          <Scissors aria-hidden="true" className="size-3.5" />
          Trim context
        </Button>
        <ConfirmDialog
          trigger={
            <Button title="Start a fresh session once subagents and approvals drain" disabled={off}>
              <RefreshCw aria-hidden="true" className="size-3.5" />
              Recycle session
            </Button>
          }
          title="Recycle the supervisor session?"
          description="The supervisor starts a fresh session once its subagents and approvals drain. Its conversation context is dropped."
          confirmLabel="Recycle session"
          tone="primary"
          onConfirm={() => confirmed("recycle", "Recycle session")}
        />
        <ConfirmDialog
          trigger={
            <Button title="Release the supervisor's own lease" disabled={off} className="enabled:hover:text-danger">
              <Power aria-hidden="true" className="size-3.5" />
              Self-release
            </Button>
          }
          title="Trigger self-release for this supervisor?"
          description="The supervisor releases its own lease and stops supervising until it is started again."
          confirmLabel="Trigger self-release"
          onConfirm={() => confirmed("self_release", "Self-release")}
        />
      </div>
      {state?.recyclePending && (
        <p className="m-0 mt-3 flex items-start gap-1.5 rounded-md border border-warn/45 bg-warn-tint px-2.5 py-1.5 text-[0.8125rem] text-warn">
          <RefreshCw aria-hidden="true" className="mt-0.5 size-3.5 shrink-0" />
          <span>Recycle pending{state.recycleReason ? `: ${state.recycleReason}` : ""}</span>
        </p>
      )}
      <p role="status" className="m-0 text-[0.8125rem] text-ok empty:hidden [&:not(:empty)]:mt-2">
        {sent}
      </p>
      <div className="text-[0.8125rem]">
        <ErrorText error={error} />
      </div>
    </>
  );
}

const EVENT_LINE: Record<string, { icon: LucideIcon; label: string; tone: string }> = {
  wake: { icon: AlarmClock, label: "Woken", tone: "text-warn" },
  tool: { icon: Wrench, label: "Tool", tone: "text-muted" },
  approval: { icon: ShieldCheck, label: "Approval", tone: "text-warn" },
  notice: { icon: Info, label: "Notice", tone: "text-muted" },
};

function LogLine({ e }: { e: LogEntry }) {
  if (e.type === "operator") {
    return (
      <li className="flex flex-col items-end gap-1 pl-8">
        <p className="m-0 flex items-center gap-1.5 text-xs text-muted">
          <User aria-hidden="true" className="size-3.5" />
          <span className="font-medium text-fg">You</span>
          {e.at && <Ago iso={e.at} />}
        </p>
        <p className="m-0 max-w-full rounded-lg rounded-tr-sm border border-accent/30 bg-accent-tint px-3 py-2 text-sm whitespace-pre-wrap text-fg [overflow-wrap:anywhere]">
          {e.text}
        </p>
      </li>
    );
  }
  if (e.type === "assistant") {
    return (
      <li className="flex flex-col gap-1 pr-4">
        <p className="m-0 flex items-center gap-1.5 text-xs text-muted">
          <Bot aria-hidden="true" className="size-3.5 text-accent" />
          <span className="font-medium text-fg">Supervisor</span>
          {e.at && <Ago iso={e.at} />}
          {e.streaming && (
            <span className="inline-flex items-center gap-1 text-accent">
              <span aria-hidden="true" className="size-1.5 rounded-full bg-accent motion-safe:animate-pulse" />
              typing
            </span>
          )}
        </p>
        <MarkdownMessage text={e.text} className="text-sm leading-relaxed text-fg" />
      </li>
    );
  }
  const line = EVENT_LINE[e.type] ?? EVENT_LINE.notice;
  const Icon = line.icon;
  return (
    <li className="flex items-start gap-2 text-xs text-muted">
      <Icon aria-hidden="true" className={cx("mt-px size-3.5 shrink-0", line.tone)} />
      <p className="m-0 min-w-0 flex-1 [overflow-wrap:anywhere]">
        <span className="font-medium text-fg">{line.label}</span> <span>{e.text}</span>
      </p>
      {e.at && <Ago iso={e.at} />}
    </li>
  );
}

/** How close to the end (px) still counts as following the conversation. */
const PIN_SLACK = 48;

function Chat({
  supervisorId,
  log,
  enabled,
  text,
  onTextChange,
}: {
  supervisorId: string;
  log: LogEntry[];
  enabled: boolean;
  text: string;
  onTextChange: (next: string) => void;
}) {
  const { busy, error, run } = useAction();
  const logRef = useRef<HTMLDivElement>(null);
  const formRef = useRef<HTMLFormElement>(null);
  const inputId = useId();
  const hintId = useId();
  // Follow the conversation only while the reader is at its end; scrolled up,
  // new activity raises "Jump to latest" instead of yanking the view.
  const pinned = useRef(true);
  const [away, setAway] = useState(false);
  const [unseen, setUnseen] = useState(false);
  const last = log[log.length - 1];

  useLayoutEffect(() => {
    const el = logRef.current;
    if (!el) return;
    if (pinned.current) el.scrollTop = el.scrollHeight;
    else if (last) setUnseen(true);
  }, [last]);

  const onScroll = () => {
    const el = logRef.current;
    if (!el) return;
    const near = el.scrollHeight - el.scrollTop - el.clientHeight <= PIN_SLACK;
    pinned.current = near;
    setAway(!near);
    if (near) setUnseen(false);
  };

  const jump = () => {
    const el = logRef.current;
    if (!el) return;
    el.scrollTop = el.scrollHeight;
    pinned.current = true;
    setAway(false);
    setUnseen(false);
    el.focus({ preventScroll: true });
  };

  const canSend = enabled && !busy && text.trim() !== "";
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (!canSend) return;
    if (await run(() => api.supervisorMessage(supervisorId, text.trim()))) {
      onTextChange("");
      // Sending means following the conversation again, even from scrolled up.
      pinned.current = true;
      setAway(false);
      setUnseen(false);
      const el = logRef.current;
      if (el) el.scrollTop = el.scrollHeight;
    }
  };
  const onKeyDown = (e: KeyboardEvent<HTMLTextAreaElement>) => {
    if (e.key === "Enter" && (e.metaKey || e.ctrlKey)) {
      e.preventDefault();
      formRef.current?.requestSubmit();
    }
  };

  return (
    <div className="flex flex-col">
      <div className="relative">
        <div
          ref={logRef}
          role="log"
          aria-label="Supervisor chat"
          tabIndex={0}
          onScroll={onScroll}
          className="scrollbar-thin flex h-[min(60dvh,32rem)] flex-col overflow-y-auto p-4 lg:h-[max(24rem,calc(100dvh-24rem))]"
        >
          {log.length === 0 ? (
            <p className="m-auto flex flex-col items-center gap-2 py-8 text-center text-[0.8125rem] text-muted">
              <MessageSquare aria-hidden="true" className="size-6 text-subtle" />
              No activity yet. Wakes, tool calls and replies appear here as they happen.
            </p>
          ) : (
            <ol className="m-0 flex list-none flex-col gap-4 p-0">
              {log.map((e) => (
                <LogLine key={e.key} e={e} />
              ))}
            </ol>
          )}
        </div>
        {away && (
          <Button
            variant="secondary"
            size="sm"
            onClick={jump}
            className="absolute bottom-3 left-1/2 -translate-x-1/2 rounded-full shadow-overlay"
          >
            {unseen && <span aria-hidden="true" className="size-1.5 rounded-full bg-accent" />}
            <ArrowDown aria-hidden="true" className="size-3.5" />
            Jump to latest
          </Button>
        )}
      </div>
      <form ref={formRef} onSubmit={submit} className="border-t border-line p-3">
        <label htmlFor={inputId} className="sr-only">
          Message to supervisor
        </label>
        <textarea
          id={inputId}
          aria-describedby={hintId}
          value={text}
          onChange={(e) => onTextChange(e.target.value)}
          onKeyDown={onKeyDown}
          disabled={!enabled}
          rows={2}
          placeholder={enabled ? "Message the supervisor…" : "The supervisor runtime is offline."}
          className="m-0 min-h-16 rounded-md border border-line-strong bg-inset px-2.5 py-1.5 text-sm text-fg placeholder:text-subtle disabled:opacity-60"
        />
        <div className="mt-2 flex flex-wrap items-center justify-between gap-2">
          <span id={hintId} className="flex items-center gap-1 text-xs text-muted">
            {enabled ? (
              <>
                <Kbd>{modKey()}</Kbd>
                <Kbd>Enter</Kbd> to send
              </>
            ) : (
              "Messages need a connected runtime."
            )}
          </span>
          <Button type="submit" variant="primary" size="sm" disabled={!canSend} aria-busy={busy || undefined}>
            {busy ? (
              <LoaderCircle aria-hidden="true" className="size-3.5 motion-safe:animate-spin" />
            ) : (
              <Send aria-hidden="true" className="size-3.5" />
            )}
            Send
          </Button>
        </div>
        <div className="text-[0.8125rem]">
          <ErrorText error={error} />
        </div>
      </form>
    </div>
  );
}

export type SupervisorTab = "drains" | "chat";

interface DrainRowData {
  id: string;
  kind: string;
  title: string;
  rank: number;
  progress: { closed: number; total: number } | null;
  closeout: DrainCloseout | null;
  wedged: boolean;
  wedgedReason: string;
  postMergeCount: number;
}

/** The wedged state and post-merge count of a drain's progress (none when unread). */
const drainFlags = (d: DrainView | null | undefined) => ({
  wedged: isWedged(d),
  wedgedReason: d?.wedgedReason ?? "",
  postMergeCount: d?.postMerge?.length ?? 0,
});

interface RepoDrainGroup {
  key: string;
  label: string;
  to: string | null;
  live: boolean;
  tracker: TrackerView | null;
  snapshotAt?: string;
  drains: DrainRowData[];
}

const isDrainActive = (d: Pick<DrainView, "done" | "closeout">) => !d.done || Boolean(d.closeout);

interface WorkerDrainState {
  loading: boolean;
  repos: Record<string, HubRepoInfo>;
  drains: Record<string, HubDrainEntry[]>;
  error: string;
}

const EMPTY_WORKER_DRAINS: WorkerDrainState = { loading: false, repos: {}, drains: {}, error: "" };

/**
 * Fetches live shared drains for hub-dispatched worker repos scoped to this
 * supervisor. Performs zero requests when all supervised repos are standalone.
 */
function useWorkerDrains(
  workerRepoIds: readonly string[],
  sharedVersion: number,
  reconnectVersion: number,
): WorkerDrainState & { retry: () => void } {
  const [data, setData] = useState<WorkerDrainState>(EMPTY_WORKER_DRAINS);
  const [attempt, setAttempt] = useState(0);
  const key = workerRepoIds.join("\0");

  useEffect(() => {
    const ids = key ? key.split("\0") : [];
    if (ids.length === 0) {
      setData(EMPTY_WORKER_DRAINS);
      return;
    }
    // A newer load (event, reconnect, Retry, scope change) or unmounting aborts this one.
    const ctrl = new AbortController();
    const { signal } = ctrl;
    setData((prev) => ({ ...prev, loading: true }));
    void Promise.allSettled([api.hubRepos(signal), ...ids.map((repoId) => api.hubDrains(repoId, signal))]).then((results) => {
      if (signal.aborted) return;
      const [reposRes, ...drainResults] = results;
      const errors: string[] = [];
      const repoMap: Record<string, HubRepoInfo> = {};
      if (reposRes.status === "fulfilled") {
        for (const r of (reposRes.value as { repos?: HubRepoInfo[] }).repos ?? []) repoMap[r.hubRepoId] = r;
      } else {
        errors.push(errorText(reposRes.reason));
      }
      const drainMap: Record<string, HubDrainEntry[]> = {};
      ids.forEach((repoId, i) => {
        const res = drainResults[i];
        if (res.status === "fulfilled") {
          drainMap[repoId] = (res.value as { drains?: HubDrainEntry[] }).drains ?? [];
        } else {
          errors.push(`${repoId}: ${errorText(res.reason)}`);
        }
      });
      setData((prev) => ({
        loading: false,
        repos: reposRes.status === "fulfilled" ? repoMap : prev.repos,
        drains: { ...prev.drains, ...drainMap },
        error: errors.join("; "),
      }));
    });
    return () => ctrl.abort();
  }, [key, sharedVersion, reconnectVersion, attempt]);

  const retry = useCallback(() => setAttempt((n) => n + 1), []);
  return { ...data, retry };
}

/**
 * Resolves active drains across this supervisor's managed repos from live Hub
 * state (standalone board drains + worker-mode shared drains), falling back to
 * `lastStatusSnapshot.instances` only for local-only drains absent from the Hub.
 */
function useSupervisorDrains(
  managedRepos: readonly string[] | null,
  state: SupervisorRuntimeState | null,
  online: boolean,
) {
  const hubState = useHub();
  const scoped = useMemo(
    () => (managedRepos === null ? [] : scopedClients(hubState, managedRepos, { includeStale: true })),
    [hubState.clients, managedRepos],
  );
  const workerRepoIds = useMemo(() => {
    const seen = new Set<string>();
    const ids: string[] = [];
    for (const c of scoped) {
      if (c.mode === "worker" && c.hubRepoId && !seen.has(c.hubRepoId)) {
        seen.add(c.hubRepoId);
        ids.push(c.hubRepoId);
      }
    }
    return ids;
  }, [scoped]);

  const workerData = useWorkerDrains(workerRepoIds, hubState.sharedVersion, hubState.reconnectVersion);

  const groups = useMemo<RepoDrainGroup[]>(() => {
    if (managedRepos === null) return [];
    const out: RepoDrainGroup[] = [];
    const seenIds = new Set<string>();
    const seenWorkerRepos = new Set<string>();
    for (const c of scoped) {
      if (c.mode === "worker" && c.hubRepoId) {
        if (seenWorkerRepos.has(c.hubRepoId)) continue;
        seenWorkerRepos.add(c.hubRepoId);
        const repoId = c.hubRepoId;
        const anyLive = scoped.some((w) => w.mode === "worker" && w.hubRepoId === repoId && isLive(w));
        const info = workerData.repos[repoId];
        const raw = workerData.drains[repoId] ?? [];
        for (const e of raw) seenIds.add(e.beadId);
        const active = raw
          .filter(isHubDrainActive)
          .sort((a, b) => a.rank - b.rank)
          .map<DrainRowData>((e) => ({
            id: e.beadId,
            kind: e.progress?.kind || e.kind,
            title: e.progress?.title || "",
            rank: e.rank,
            progress: e.progress ? { closed: e.progress.closed, total: e.progress.total } : null,
            closeout: e.closeout ?? e.progress?.closeout ?? null,
            ...drainFlags(e.progress),
          }));
        out.push({
          key: `hub:${repoId}`,
          label: info?.repoName || repoId,
          to: `/#${hubRepoAnchor(repoId)}`,
          live: anyLive,
          tracker: info?.tracker ?? null,
          drains: active,
        });
        continue;
      }
      const st = hubState.states[c.clientId];
      const raw = st?.board?.drains ?? [];
      for (const d of raw) seenIds.add(d.id);
      const active = raw
        .filter(isDrainActive)
        .sort((a, b) => a.rank - b.rank)
        .map<DrainRowData>((d) => ({
          id: d.id,
          kind: d.kind,
          title: d.title,
          rank: d.rank,
          progress: { closed: d.closed, total: d.total },
          closeout: d.closeout ?? null,
          ...drainFlags(d),
        }));
      out.push({
        key: `client:${c.clientId}`,
        label: repoLabel(c, hubState.clients),
        to: pathOf("repos", c.clientId, "drains"),
        live: isLive(c),
        tracker: st?.board?.tracker ?? null,
        drains: active,
      });
    }

    const snap = state?.lastStatusSnapshot;
    const fallback = (snap?.instances ?? [])
      .filter((d) => isDrainActive(d) && !seenIds.has(d.id))
      .sort((a, b) => a.rank - b.rank)
      .map<DrainRowData>((d) => ({
        id: d.id,
        kind: d.kind,
        title: d.title,
        rank: d.rank,
        progress: { closed: d.closed, total: d.total },
        closeout: d.closeout ?? null,
        ...drainFlags(d),
      }));
    if (fallback.length > 0) {
      out.push({
        key: "snapshot",
        label: "Snapshot",
        to: null,
        live: online,
        tracker: null,
        snapshotAt: snap?.generatedAt,
        drains: fallback,
      });
    }
    return out;
  }, [managedRepos, scoped, hubState.clients, hubState.states, workerData.repos, workerData.drains, state?.lastStatusSnapshot, online]);

  const totalActive = groups.reduce((n, g) => n + g.drains.length, 0);
  const loading =
    (!hubState.hub && groups.length === 0) ||
    (workerData.loading && workerRepoIds.length > 0 && Object.keys(workerData.drains).length === 0);

  return {
    groups,
    totalActive,
    loading,
    error: workerData.error,
    retrying: workerData.loading,
    retry: workerData.retry,
    connected: hubState.connected,
  };
}

function closeoutBadge(stage: string): { tone: Tone; icon?: LucideIcon; label: string } {
  if (stage === "release-failed") return { tone: "danger", icon: TriangleAlert, label: "release failed" };
  if (stage === "awaiting-release-pr") return { tone: "warn", label: "awaiting release PR" };
  return { tone: "accent", label: stage };
}

function CompactDrainRow({ d }: { d: DrainRowData }) {
  const p = d.progress ? pct(d.progress.closed, d.progress.total) : 0;
  const closeout = d.closeout?.stage ? closeoutBadge(d.closeout.stage) : null;
  return (
    <li className="flex flex-col gap-1 px-4 py-2">
      <div className="flex flex-col gap-1.5 sm:flex-row sm:items-center sm:justify-between sm:gap-3">
        <div className="flex min-w-0 flex-1 flex-wrap items-baseline gap-x-2 gap-y-1 sm:flex-nowrap">
          <span className={cx("shrink-0 font-mono text-xs", d.title ? "text-muted" : "font-medium text-fg")}>{d.id}</span>
          {d.title && (
            <span title={d.title} className="min-w-0 text-sm font-medium break-words text-fg sm:truncate">
              {d.title}
            </span>
          )}
          {d.kind && d.kind !== "epic" && <Pill tone="neutral">{d.kind}</Pill>}
          {d.wedged && (
            <Pill tone="danger" icon={TriangleAlert} title={d.wedgedReason || undefined}>
              wedged
            </Pill>
          )}
          {closeout && (
            <Pill tone={closeout.tone} icon={closeout.icon}>
              {closeout.label}
            </Pill>
          )}
          {d.postMergeCount > 0 && <Pill tone="accent">{d.postMergeCount} post-merge</Pill>}
        </div>
        <div className="flex shrink-0 items-center gap-2.5">
          {d.progress ? (
            <>
              <div
                role="progressbar"
                aria-label={`${d.id}${d.title ? ` ${d.title}` : ""} progress`}
                aria-valuemin={0}
                aria-valuemax={d.progress.total}
                aria-valuenow={d.progress.closed}
                aria-valuetext={`${d.progress.closed} of ${d.progress.total} closed (${p}%)`}
                className="h-1.5 min-w-0 flex-1 overflow-hidden rounded-full border border-line-strong bg-inset sm:w-28 sm:flex-none"
              >
                <div className="h-full rounded-full bg-ok" style={{ width: `${p}%` }} />
              </div>
              <span className="w-9 shrink-0 text-right text-xs font-semibold text-fg tabular-nums">{p}%</span>
              <span className="w-11 shrink-0 text-right text-xs text-muted tabular-nums">
                {d.progress.closed}/{d.progress.total}
              </span>
            </>
          ) : (
            <span className="text-xs text-muted">no tracker read</span>
          )}
        </div>
      </div>
      {/* The reason is text too, not only the pill's hover title, so touch and keyboard users can read it. */}
      {d.wedged && d.wedgedReason && (
        <p className="m-0 text-xs break-words text-danger">
          <span className="sr-only">{d.id} is wedged: </span>
          {d.wedgedReason}
        </p>
      )}
    </li>
  );
}

function ActiveDrainsPanel({
  groups,
  totalActive,
  loading,
  error,
  retrying,
  onRetry,
  connected,
}: {
  groups: RepoDrainGroup[];
  totalActive: number;
  loading: boolean;
  error: string;
  retrying: boolean;
  onRetry: () => void;
  connected: boolean;
}) {
  let sumClosed = 0;
  let sumTotal = 0;
  for (const g of groups) {
    for (const d of g.drains) {
      if (d.progress) {
        sumClosed += d.progress.closed;
        sumTotal += d.progress.total;
      }
    }
  }
  const actions = (
    <div className="flex items-center gap-2">
      {!connected && (
        <Pill tone="warn" title="Showing last known state while reconnecting">
          stale
        </Pill>
      )}
      {sumTotal > 0 && (
        <span className="text-xs font-medium text-muted tabular-nums">{pct(sumClosed, sumTotal)}% overall</span>
      )}
    </div>
  );
  return (
    <Panel title="Active drains" icon={ListChecks} count={totalActive} actions={actions} bodyClassName="">
      {error && (
        <div className="border-b border-line px-4 py-2 text-[0.8125rem]">
          <LoadError error={error} what="shared drains" onRetry={onRetry} busy={retrying} />
        </div>
      )}
      {loading ? (
        <div aria-busy="true" className="flex flex-col gap-2.5 p-4">
          <span className="sr-only">Loading active drains…</span>
          <Skeleton className="h-5 w-full" />
          <Skeleton className="h-5 w-4/5" />
          <Skeleton className="h-5 w-3/4" />
        </div>
      ) : groups.length === 0 ? (
        <p className={cx(MUTED, "px-4 py-4")}>No active drains across supervised repositories.</p>
      ) : (
        <div className="divide-y divide-line">
          {groups.map((g) => (
            <div key={g.key}>
              <div className="flex flex-wrap items-center justify-between gap-2 bg-inset px-4 py-1.5">
                <div className="flex min-w-0 flex-wrap items-center gap-2">
                  {g.to ? (
                    <Link
                      to={g.to}
                      aria-label={`Open drains for ${g.label}`}
                      className="inline-flex min-h-7 items-center text-xs font-semibold text-fg no-underline hover:text-accent hover:underline"
                    >
                      {g.label}
                    </Link>
                  ) : (
                    <span className="inline-flex min-h-7 items-center text-xs font-semibold text-fg">{g.label}</span>
                  )}
                  {!g.live && <LivePill live={false} />}
                  {g.tracker && !g.tracker.ok && (
                    <Pill tone="danger" icon={TriangleAlert} title={g.tracker.error}>
                      tracker down
                    </Pill>
                  )}
                  {g.snapshotAt && (
                    <span className="text-xs text-muted">
                      snapshot · <Ago iso={g.snapshotAt} />
                    </span>
                  )}
                </div>
                <span className="text-xs text-muted tabular-nums">
                  {g.drains.length > 0 ? `${g.drains.length} active` : "No active drains"}
                </span>
              </div>
              {g.drains.length > 0 && (
                <ol className="m-0 list-none divide-y divide-line border-t border-line p-0">
                  {g.drains.map((d) => (
                    <CompactDrainRow key={d.id} d={d} />
                  ))}
                </ol>
              )}
            </div>
          ))}
        </div>
      )}
    </Panel>
  );
}

function StatusSnapshot({
  state,
  online,
  connected,
}: {
  state: SupervisorRuntimeState | null;
  online: boolean;
  connected: boolean;
}) {
  const snap = state?.lastStatusSnapshot;
  if (!snap) {
    return <p className={MUTED}>{online && connected ? "Waiting for first status snapshot…" : "No status snapshot yet."}</p>;
  }
  const n = snap.instances?.length ?? 0;
  return (
    <>
      <p className={cx(MUTED, "mb-2 text-xs")}>
        generated <Ago iso={snap.generatedAt} /> · {plural(n, "drain")}
        {!online && " · stale"}
      </p>
      <pre
        aria-label="Periodic status summary"
        className="m-0 font-mono text-xs leading-relaxed break-words whitespace-pre-wrap text-fg"
      >
        {snap.summaryText}
      </pre>
    </>
  );
}

function Subagents({ state }: { state: SupervisorRuntimeState }) {
  if (state.inFlightSubagents.length === 0) return <p className={MUTED}>No subagents are running.</p>;
  return (
    <ul className="m-0 list-none divide-y divide-line p-0">
      {state.inFlightSubagents.map((a) => (
        <li key={a.id} className="py-2 first:pt-0 last:pb-0">
          <p className="m-0 flex flex-wrap items-center justify-between gap-2">
            <span className="font-mono text-xs break-all">{a.id}</span>
            <Pill tone={a.status === "running" ? "accent" : "neutral"}>{a.status || "unknown"}</Pill>
          </p>
          <p className={cx(MUTED, "mt-0.5 text-xs")}>
            {[a.kind, a.persona].filter(Boolean).join(" · ")}
            {a.startedAt && (
              <>
                {" · started "}
                <Ago iso={a.startedAt} />
              </>
            )}
          </p>
          {(a.target || a.repo) && (
            <p className="m-0 mt-0.5 text-xs break-all">
              {a.target && <span className="font-mono">{a.target}</span>}
              {a.target && a.repo && <span className="text-muted"> in </span>}
              {a.repo}
            </p>
          )}
        </li>
      ))}
    </ul>
  );
}

function SkillsAndPlugins({ state }: { state: SupervisorRuntimeState }) {
  if (state.activeSkills.length === 0 && state.activePlugins.length === 0) {
    return <p className={MUTED}>No skills or plugins are active.</p>;
  }
  return (
    <div className="flex flex-col gap-3">
      {state.activeSkills.length > 0 && (
        <ul className="m-0 flex list-none flex-wrap gap-1 p-0" aria-label="Active skills">
          {state.activeSkills.map((s) => (
            <li key={s} className="rounded-full border border-line bg-elevated px-2 font-mono text-xs leading-5 text-fg">
              {s}
            </li>
          ))}
        </ul>
      )}
      {state.activePlugins.length > 0 && (
        <ul className="m-0 flex list-none flex-col gap-1 p-0 text-[0.8125rem]" aria-label="Active plugins">
          {state.activePlugins.map((p) => (
            <li key={p.name} className="flex flex-wrap items-center gap-1.5">
              <Puzzle aria-hidden="true" className="size-3.5 text-muted" />
              <span>{p.name}</span>
              <span className="text-xs text-muted">{p.version}</span>
              {!p.enabled && <Pill tone="neutral">disabled</Pill>}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

const APPROVALS_ID = "supervisor-approvals";

function Banner({ tone, icon: Icon, children, live }: { tone: "warn" | "neutral"; icon: LucideIcon; children: ReactNode; live?: boolean }) {
  return (
    <p
      role={live ? "status" : undefined}
      className={cx(
        "m-0 mb-3 flex items-start gap-2 rounded-md border px-3 py-2 text-[0.8125rem]",
        tone === "warn" ? "border-warn/45 bg-warn-tint text-warn" : "border-line bg-panel text-muted",
      )}
    >
      <Icon aria-hidden="true" className="mt-0.5 size-3.5 shrink-0" />
      <span>{children}</span>
    </p>
  );
}

function BackLink() {
  return (
    <Link to="/supervisors" className="inline-flex items-center gap-1 text-[0.8125rem] text-muted hover:text-fg">
      <ChevronLeft aria-hidden="true" className="size-3.5" />
      Supervisors
    </Link>
  );
}

const TAB_TRIGGER =
  "relative -mb-px inline-flex h-10 cursor-pointer items-center gap-1.5 rounded-none border-0 border-b-2 " +
  "border-transparent bg-transparent px-3 text-sm font-medium whitespace-nowrap text-muted transition-colors " +
  "duration-100 hover:bg-transparent hover:text-fg focus-visible:outline-2 focus-visible:outline-offset-[-2px] " +
  "focus-visible:outline-focus data-[state=active]:border-accent data-[state=active]:text-fg";

export function SupervisorScreen({
  supervisorId,
  tab = "drains",
}: {
  supervisorId: string;
  tab?: SupervisorTab;
}) {
  // Keyed on the id so switching supervisors remounts the whole workstation:
  // the stream view, chat draft, scroll state and control banners all reset.
  // Switching tabs within one supervisor never remounts it.
  return <SupervisorWorkstation key={supervisorId} supervisorId={supervisorId} routeTab={tab} />;
}

function SupervisorWorkstation({ supervisorId, routeTab }: { supervisorId: string; routeTab: SupervisorTab }) {
  const hubState = useHub();
  const { supervisors, hub } = hubState;
  const info = supervisors.find((s) => s.supervisorId === supervisorId);
  const { connected, state, log } = useSupervisorStream(supervisorId);
  const online = Boolean(info?.managedRuntime);
  const drains = useSupervisorDrains(info ? info.managedRepos : null, state, online);
  const [tab, setTab] = useState<SupervisorTab>(routeTab);
  const [chatDraft, setChatDraft] = useState("");
  const [seenChatKey, setSeenChatKey] = useState(-1);

  useEffect(() => {
    setTab(routeTab);
  }, [routeTab]);

  useEffect(() => {
    if (tab !== "chat" || log.length === 0) return;
    const latest = log[log.length - 1].key;
    setSeenChatKey((prev) => (latest > prev ? latest : prev));
  }, [tab, log]);

  if (!info) {
    return (
      <>
        <nav aria-label="Breadcrumb" className="mb-2">
          <BackLink />
        </nav>
        <h1 className="m-0 mb-3 break-all">{supervisorId}</h1>
        <p className={MUTED}>{hub ? "This supervisor is not registered with the hub." : "Connecting…"}</p>
      </>
    );
  }
  // Commands need an open SupervisorConnect stream; the hub answers 409
  // otherwise, so gate them on what its supervisor list says.
  const degraded = isSupervisorDegraded(info);
  const stale = isSupervisorStale(info);
  const degradedReason = info.degradedReason || state?.degradedReason || "";
  const adminToken = isSupervisorAdminToken(info);
  const label = supervisorLabel(info, supervisors);
  const questions = activeQuestions(hubState, info.managedRepos);
  const approvals = state?.pendingApprovals ?? [];
  const { needsYou, digest, parked, triaging } = bucketEscalations(state?.escalations, state?.recentlyClosed);
  const unseenChat =
    tab === "chat"
      ? 0
      : log.filter((e) => e.key > seenChatKey && (e.type === "assistant" || e.type === "wake")).length;

  const onTabChange = (next: string) => {
    const v: SupervisorTab = next === "chat" ? "chat" : "drains";
    setTab(v);
    const base = pathOf("supervisors", supervisorId);
    const cur = window.location.pathname.replace(/\/+$/, "");
    if (cur === base || cur === `${base}/chat`) {
      navigate(v === "chat" ? `${base}/chat` : base);
    }
  };

  return (
    <>
      <header className="mb-4">
        <nav aria-label="Breadcrumb" className="mb-1">
          <BackLink />
        </nav>
        <div className="flex flex-wrap items-start justify-between gap-x-4 gap-y-2">
          <h1 title={info.supervisorId} className="m-0 flex min-w-0 flex-wrap items-center gap-2">
            <span className="min-w-0 break-all">{info.host || info.supervisorId}</span>
            <SupervisorStatusPill supervisor={info} />
            {adminToken && (
              <Pill
                tone="warn"
                icon={ShieldAlert}
                title="Connected with an admin token instead of a scoped supervisor token"
              >
                Admin token
              </Pill>
            )}
            {state?.activeTurn && (
              <Pill tone="accent" icon={LoaderCircle}>
                turn running
              </Pill>
            )}
            {needsYou.length > 0 && (
              <Pill tone="danger" icon={Siren}>
                {needsYou.length} needs you
              </Pill>
            )}
          </h1>
          <div className="flex flex-wrap items-center gap-2">
            {approvals.length > 0 && (
              <a
                href={`#${APPROVALS_ID}`}
                className={cx(PILL, PILL_TONES.warn, "h-7 px-3 text-xs no-underline hover:no-underline lg:hidden")}
              >
                <ShieldCheck aria-hidden="true" className="size-3.5" />
                {plural(approvals.length, "approval")} waiting
              </a>
            )}
            {stale && (
              <DeleteSupervisor
                supervisor={info}
                label={label}
                size="md"
                onDeleted={() => navigate("/supervisors")}
              />
            )}
          </div>
        </div>
        <p className={cx(MUTED, "mt-1 flex flex-wrap gap-x-1.5 text-xs")}>
          <span className="font-mono break-all">{info.supervisorId}</span>
          {info.statusText && <span>· {info.statusText}</span>}
          {state && <span>· session {state.sessionGeneration}</span>}
          {info.lastSeen && (
            <span>
              · seen <Ago iso={info.lastSeen} />
            </span>
          )}
        </p>
      </header>
      {adminToken && (
        <Banner tone="warn" icon={ShieldAlert}>
          Admin token: this supervisor is connected with an admin token instead of a scoped supervisor token, so release
          ownership and human-only restrictions are not enforced on it.
        </Banner>
      )}
      {degraded && (
        <Banner tone="warn" icon={TriangleAlert}>
          <strong className="font-semibold">Degraded:</strong>{" "}
          {degradedReason || "this supervisor is connected and heartbeating, but not working wakes."}
        </Banner>
      )}
      {!online && (
        <Banner tone="warn" icon={Unplug}>
          The supervisor runtime is not connected: its last state is read-only until it reconnects.
        </Banner>
      )}
      {online && !connected && (
        <Banner tone="neutral" icon={LoaderCircle} live>
          {state ? "Reconnecting to the supervisor stream…" : "Connecting to the supervisor stream…"}
        </Banner>
      )}
      <Panel
        title="Needs you"
        icon={Siren}
        count={needsYou.length}
        hot="danger"
        className="mb-4"
        bodyClassName={needsYou.length > 0 ? "p-4" : "px-4 py-3"}
      >
        {!state ? (
          <p className={MUTED}>
            No runtime state yet: sev1 incidents and owner decisions show here once the supervisor pushes its state.
          </p>
        ) : needsYou.length > 0 ? (
          <div className="[display:grid] grid-cols-[repeat(auto-fill,minmax(min(30rem,100%),1fr))] gap-3">
            {needsYou.map((e) => (
              <EscalationCard key={e.id} supervisorId={supervisorId} escalation={e} enabled={online} />
            ))}
          </div>
        ) : (
          <p className={MUTED}>
            Nothing needs you now.
            {digestSize(digest) > 0 && " The rest is in the digest and does not count as waiting."}
          </p>
        )}
      </Panel>
      <div className="[display:grid] grid-cols-1 items-start gap-4 lg:grid-cols-[minmax(0,1fr)_380px]">
        <Tabs.Root value={tab} onValueChange={onTabChange} className="flex min-w-0 flex-col">
          <Tabs.List aria-label="Supervisor views" className="mb-4 flex items-center gap-1 border-b border-line">
            <Tabs.Trigger value="drains" className={TAB_TRIGGER}>
              <ListChecks aria-hidden="true" className="size-4 shrink-0" />
              Drains
              <span className="rounded-full bg-neutral-tint px-1.5 text-[0.6875rem] font-semibold text-fg tabular-nums">
                {drains.totalActive}
                <span className="sr-only"> active</span>
              </span>
            </Tabs.Trigger>
            <Tabs.Trigger value="chat" className={TAB_TRIGGER}>
              <MessageSquare aria-hidden="true" className="size-4 shrink-0" />
              Chat &amp; wakes
              {unseenChat > 0 && (
                <span className="rounded-full bg-accent-tint px-1.5 text-[0.6875rem] font-semibold text-accent tabular-nums">
                  {unseenChat}
                  <span className="sr-only"> unread</span>
                </span>
              )}
            </Tabs.Trigger>
          </Tabs.List>
          <Tabs.Content value="drains" className="flex min-w-0 flex-col gap-4 outline-none">
            <ActiveDrainsPanel
              groups={drains.groups}
              totalActive={drains.totalActive}
              loading={drains.loading}
              error={drains.error}
              retrying={drains.retrying}
              onRetry={drains.retry}
              connected={drains.connected}
            />
            <Panel title="Status snapshot" icon={ClipboardList}>
              <StatusSnapshot state={state} online={online} connected={connected} />
            </Panel>
          </Tabs.Content>
          <Tabs.Content value="chat" className="flex min-w-0 flex-col gap-4 outline-none">
            <Panel title="Chat & wakes" icon={MessageSquare} bodyClassName="">
              <Chat
                supervisorId={supervisorId}
                log={log}
                enabled={online}
                text={chatDraft}
                onTextChange={setChatDraft}
              />
            </Panel>
          </Tabs.Content>
        </Tabs.Root>
        <aside
          aria-label="Supervisor controls"
          className="scrollbar-thin flex min-w-0 flex-col gap-4 lg:sticky lg:top-6 lg:max-h-[calc(100dvh-3rem)] lg:overflow-y-auto"
        >
          <Panel title="Context" icon={Gauge}>
            <ContextMeter meter={state?.context ?? null} />
            <Controls supervisorId={supervisorId} state={state} enabled={online} />
          </Panel>
          <Panel title="Approvals" icon={ShieldCheck} count={approvals.length} hot id={APPROVALS_ID}>
            {approvals.length > 0 ? (
              <div className="flex flex-col gap-3">
                {approvals.map((a) => (
                  <ApprovalCard key={a.id} supervisorId={supervisorId} approval={a} enabled={online} />
                ))}
              </div>
            ) : (
              <p className={MUTED}>No approvals are waiting on you.</p>
            )}
          </Panel>
          <Panel title="Active questions" icon={MessageCircleQuestion} count={questions.length} hot>
            {questions.length > 0 ? (
              questions.map((q) => (
                <QuestionCard
                  key={`${q.clientId}/${q.question.run}/${q.question.questionId}`}
                  q={q.question}
                  clientId={q.clientId}
                  repo={q.repo}
                  live
                />
              ))
            ) : (
              <p className={MUTED}>No worker questions are waiting on you.</p>
            )}
          </Panel>
          <DigestPanel supervisorId={supervisorId} digest={digest} enabled={online} />
          {parked.length > 0 && (
            <Panel title="Parked" icon={CirclePause} count={parked.length}>
              <p className={cx(MUTED, "mb-3")}>Deferred on purpose; not counted as waiting on you.</p>
              <div className="flex flex-col gap-3">
                {parked.map((e) => (
                  <ParkedEscalationCard key={e.id} supervisorId={supervisorId} escalation={e} enabled={online} />
                ))}
              </div>
            </Panel>
          )}
          {triaging.length > 0 && <TriagingPanel escalations={triaging} />}
          {state ? (
            <>
              <Panel title="In-flight subagents" icon={Workflow} count={state.inFlightSubagents.length}>
                <Subagents state={state} />
              </Panel>
              <Panel title="Active skills & plugins" icon={Sparkles}>
                <SkillsAndPlugins state={state} />
              </Panel>
            </>
          ) : (
            <p className={MUTED}>No runtime state pushed yet.</p>
          )}
        </aside>
      </div>
    </>
  );
}

function ActivityPills({ s, questions }: { s: SupervisorInfo; questions: number }) {
  const approvals = s.pendingApprovals ?? 0;
  const subagents = s.inFlightSubagents ?? 0;
  const digest = s.digestEscalations ?? 0;
  const parked = s.parkedEscalations ?? 0;
  const triaging = s.triagingEscalations ?? 0;
  return (
    <ul className="m-0 flex list-none flex-wrap gap-1.5 p-0" aria-label="Activity">
      <li>
        <Pill tone={questions > 0 ? "warn" : "neutral"} icon={MessageCircleQuestion}>
          {plural(questions, "active question")}
        </Pill>
      </li>
      {s.managedRuntime && (
        <>
          <li>
            <Pill tone={approvals > 0 ? "warn" : "neutral"} icon={ShieldCheck}>
              {plural(approvals, "pending approval")}
            </Pill>
          </li>
          {s.digestEscalations !== undefined && (
            <li>
              <Pill tone="neutral" icon={Inbox}>
                {digest} in digest
              </Pill>
            </li>
          )}
          {parked > 0 && (
            <li>
              <Pill tone="neutral" icon={CirclePause}>
                {parked} parked
              </Pill>
            </li>
          )}
          {triaging > 0 && (
            <li>
              <Pill tone="neutral" icon={Hourglass}>
                {triaging} triaging
              </Pill>
            </li>
          )}
          <li>
            <Pill tone={subagents > 0 ? "accent" : "neutral"} icon={Workflow}>
              {plural(subagents, "subagent")}
            </Pill>
          </li>
        </>
      )}
    </ul>
  );
}

function SupervisorCard({ s, label, questions }: { s: SupervisorInfo; label: string; questions: number }) {
  const degraded = isSupervisorDegraded(s);
  const stale = isSupervisorStale(s);
  const adminToken = isSupervisorAdminToken(s);
  const needsYou = s.needsYouEscalations ?? 0;
  const nameId = useId();
  const used = s.contextTokens ?? 0;
  const high = s.contextHighTokens ?? 0;
  return (
    <article
      aria-labelledby={nameId}
      className={cx(
        "flex min-w-0 flex-col gap-3 rounded-lg border bg-panel p-4",
        degraded ? "border-warn/50" : "border-line",
      )}
    >
      <header className="flex items-start justify-between gap-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <Link
            id={nameId}
            to={pathOf("supervisors", s.supervisorId)}
            className="min-w-0 truncate text-[0.9375rem] font-semibold"
            title={s.supervisorId}
          >
            {s.host || s.supervisorId}
          </Link>
          <SupervisorStatusPill supervisor={s} />
          {s.managedRuntime && (
            <Pill tone="accent" icon={Bot}>
              managed
            </Pill>
          )}
          {adminToken && (
            <Pill
              tone="warn"
              icon={ShieldAlert}
              title="Connected with an admin token instead of a scoped supervisor token"
            >
              Admin token
            </Pill>
          )}
          {needsYou > 0 && (
            <Pill tone="danger" icon={Siren}>
              {needsYou} needs you
            </Pill>
          )}
        </div>
        {stale && <DeleteSupervisor supervisor={s} label={label} />}
      </header>
      {degraded && s.degradedReason && (
        <p className="m-0 flex items-start gap-1.5 text-[0.8125rem] text-warn">
          <TriangleAlert aria-hidden="true" className="mt-0.5 size-3.5 shrink-0" />
          <span className="min-w-0 break-words">{s.degradedReason}</span>
        </p>
      )}
      {s.statusText && <p className="m-0 text-sm">{s.statusText}</p>}
      {s.managedRuntime && high > 0 && (
        <div>
          <p className="m-0 mb-1 flex justify-between gap-2 text-xs text-muted">
            <span>Context</span>
            <span className="tabular-nums">
              {num(used)} / {num(high)} tokens
            </span>
          </p>
          <TokenBar used={used} high={high} label={`Context tokens for ${label}`} size="sm" />
        </div>
      )}
      <ActivityPills s={s} questions={questions} />
      <p className="m-0 mt-auto text-xs text-muted">
        <span className="font-mono break-all">{s.supervisorId}</span>
        {s.lastSeen && (
          <>
            {" · seen "}
            <Ago iso={s.lastSeen} />
          </>
        )}
      </p>
    </article>
  );
}

/** The pinned payload of a release-pr-merge approval card (supervisorflows.ReleasePRApprovalDetails). */
interface ReleasePRApprovalDetails {
  repo: string;
  prNumber: number;
  headSha: string;
  mergeMethod: string;
  component: string;
  version: string;
  bumpKind: string;
  url: string;
  /** major-release for a major version, human-policy when the repository's policy wants a person. */
  gate: string;
}

/** A release-pr-merge card's details, or null when they are not a well-formed payload. */
function releasePRApprovalDetails(details: unknown): ReleasePRApprovalDetails | null {
  if (typeof details !== "object" || details === null || Array.isArray(details)) return null;
  const d = details as Record<string, unknown>;
  const str = (k: string) => (typeof d[k] === "string" ? (d[k] as string) : "");
  const prNumber = d.pr_number;
  if (typeof prNumber !== "number" || !Number.isInteger(prNumber) || prNumber <= 0) return null;
  return {
    repo: str("repo"),
    prNumber,
    headSha: str("head_sha"),
    mergeMethod: str("merge_method"),
    component: str("component"),
    version: str("version"),
    bumpKind: str("bump_kind"),
    url: str("url"),
    gate: str("gate"),
  };
}

/** What approving a release-pr-merge card merges: the pull request, component, version and pinned head. */
function ReleasePRApprovalFacts({ d }: { d: ReleasePRApprovalDetails }) {
  const row = "flex min-w-0 gap-1.5";
  return (
    <>
      <dl className="m-0 mb-2 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted">
        <div className={row}>
          <dt>Pull request</dt>
          <dd className="m-0 min-w-0">
            <SafeLink url={d.url} className="font-mono">
              #{d.prNumber}
            </SafeLink>
          </dd>
        </div>
        <div className={row}>
          <dt>Component</dt>
          <dd className="m-0 min-w-0 font-mono break-all text-fg">{d.component || "(single package)"}</dd>
        </div>
        {d.version && (
          <div className={row}>
            <dt>Version</dt>
            <dd className="m-0 font-mono text-fg">{d.version}</dd>
          </div>
        )}
        {d.bumpKind && (
          <div className={cx(row, "items-center")}>
            <dt>Bump</dt>
            <dd className="m-0">
              <ReleaseBumpBadge kind={d.bumpKind} />
            </dd>
          </div>
        )}
        {d.headSha && (
          <div className={row}>
            <dt>Head</dt>
            <dd className="m-0 font-mono text-fg" title={d.headSha}>
              {d.headSha.slice(0, 7)}
            </dd>
          </div>
        )}
        {d.mergeMethod && (
          <div className={row}>
            <dt>Merge</dt>
            <dd className="m-0 text-fg">{d.mergeMethod}</dd>
          </div>
        )}
      </dl>
      {d.gate === "major-release" && (
        <p className="m-0 mb-2 text-xs font-medium text-danger">
          A major release: approving merges it and publishes a new major version.
        </p>
      )}
    </>
  );
}

/** The pinned payload of a release-plan-approve card (releaseplan.PlanApprovalDetails). */
interface ReleasePlanApprovalDetails {
  repo: string;
  planId: string;
  trainKind: string;
  riskScore: number;
  riskReasons: string[];
  component: string;
  targetVersion: string;
  items: string[];
}

/** The pinned payload of a release-promote card (releaseplan.PromoteApprovalDetails). */
interface ReleasePromoteApprovalDetails {
  repo: string;
  planId: string;
  headSha: string;
  trainKind: string;
  rcTag: string;
  component: string;
  targetVersion: string;
}

const detailsObject = (details: unknown): Record<string, unknown> | null =>
  typeof details === "object" && details !== null && !Array.isArray(details) ? (details as Record<string, unknown>) : null;

const strField = (d: Record<string, unknown>, k: string) => (typeof d[k] === "string" ? (d[k] as string) : "");

const strList = (v: unknown) => (Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : []);

/** A release-plan-approve card's details, or null unless they name a plan. */
function releasePlanApprovalDetails(details: unknown): ReleasePlanApprovalDetails | null {
  const d = detailsObject(details);
  if (!d || !strField(d, "plan_id")) return null;
  return {
    repo: strField(d, "repo"),
    planId: strField(d, "plan_id"),
    trainKind: strField(d, "train_kind"),
    riskScore: typeof d.risk_score === "number" ? d.risk_score : 0,
    riskReasons: strList(d.risk_reasons),
    component: strField(d, "component"),
    targetVersion: strField(d, "target_version"),
    items: strList(d.items),
  };
}

/** A release-promote card's details, or null unless they name a plan and its pinned head. */
function releasePromoteApprovalDetails(details: unknown): ReleasePromoteApprovalDetails | null {
  const d = detailsObject(details);
  if (!d || !strField(d, "plan_id") || !strField(d, "head_sha")) return null;
  return {
    repo: strField(d, "repo"),
    planId: strField(d, "plan_id"),
    headSha: strField(d, "head_sha"),
    trainKind: strField(d, "train_kind"),
    rcTag: strField(d, "rc_tag"),
    component: strField(d, "component"),
    targetVersion: strField(d, "target_version"),
  };
}

const TRAIN_KIND_TONES: Record<string, Tone> = { patch: "ok", batchable: "warn", solo: "danger" };

function TrainKindPill({ kind }: { kind: string }) {
  return (
    <Pill tone={TRAIN_KIND_TONES[kind] ?? "neutral"}>
      <span className="sr-only">Train: </span>
      {kind || "unscored"}
    </Pill>
  );
}

/** A link to the Releases tab of a registered client on hubRepoId, when there is one. */
function ReleasesLink({ hubRepoId }: { hubRepoId: string }) {
  const { clients } = useHub();
  const c =
    clients.find((x) => isBuildClient(x) && x.hubRepoId === hubRepoId && isLive(x)) ??
    clients.find((x) => isBuildClient(x) && x.hubRepoId === hubRepoId);
  if (!c) return null;
  return (
    <Link to={pathOf("repos", c.clientId, "releases")} className="text-xs underline">
      Open in Releases <span className="sr-only">for {hubRepoId}</span>
    </Link>
  );
}

const FACTS = "m-0 mb-2 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted";
const FACT_ROW = "flex min-w-0 gap-1.5";

/** What approving a release-plan-approve card admits: the plan, its risk class, score and reasons. */
function ReleasePlanApprovalFacts({ d, hubRepoId }: { d: ReleasePlanApprovalDetails; hubRepoId: string }) {
  return (
    <>
      <dl className={FACTS}>
        <div className={FACT_ROW}>
          <dt>Plan</dt>
          <dd className="m-0 min-w-0 font-mono break-all text-fg">{d.planId}</dd>
        </div>
        <div className={cx(FACT_ROW, "items-center")}>
          <dt>Train</dt>
          <dd className="m-0">
            <TrainKindPill kind={d.trainKind} />
          </dd>
        </div>
        <div className={FACT_ROW}>
          <dt>Risk</dt>
          <dd className="m-0 font-semibold text-fg tabular-nums">{d.riskScore}</dd>
        </div>
        {d.component && (
          <div className={FACT_ROW}>
            <dt>Component</dt>
            <dd className="m-0 min-w-0 font-mono break-all text-fg">{d.component}</dd>
          </div>
        )}
        {d.targetVersion && (
          <div className={FACT_ROW}>
            <dt>Target</dt>
            <dd className="m-0 font-mono text-fg">{d.targetVersion}</dd>
          </div>
        )}
        {d.items.length > 0 && (
          <div className={FACT_ROW}>
            <dt>Items</dt>
            <dd className="m-0 min-w-0 font-mono break-all text-fg">{d.items.join(", ")}</dd>
          </div>
        )}
      </dl>
      {d.riskReasons.length > 0 && (
        <ul aria-label={`Risk reasons for ${d.planId}`} className="m-0 mb-2 flex list-disc flex-col gap-0.5 pl-5 text-xs break-words text-fg">
          {d.riskReasons.map((r, i) => (
            <li key={`${i}:${r}`}>{r}</li>
          ))}
        </ul>
      )}
      <p className={cx("m-0 mb-2 flex flex-wrap items-center gap-x-3 text-xs", d.trainKind === "solo" ? "font-medium text-danger" : "text-muted")}>
        <span>
          {d.trainKind === "solo"
            ? "A solo release: approving admits it alone, opens the capability window, and it still needs promotion approval."
            : "Approving admits the plan and opens the capability window; the hub refuses while a migration collides or the release hold is set."}
        </span>
        <ReleasesLink hubRepoId={hubRepoId} />
      </p>
    </>
  );
}

/** The pinned payload of a release-control-approve card (the release controller's releaseControlCard). */
interface ReleaseControlApprovalDetails {
  repo: string;
  runId: string;
  planId: string;
  controlDigest: string;
  /** What changed since the contents last approved, on a re-approval. */
  changes: string[];
  control: ReleaseControl | null;
}

/** A release-control-approve card's details, or null unless they name a run or plan. */
function releaseControlApprovalDetails(details: unknown): ReleaseControlApprovalDetails | null {
  const d = detailsObject(details);
  if (!d || !(strField(d, "run_id") || strField(d, "plan_id"))) return null;
  return {
    repo: strField(d, "repo"),
    runId: strField(d, "run_id"),
    planId: strField(d, "plan_id"),
    controlDigest: strField(d, "control_digest"),
    changes: strList(d.changes),
    control: releaseControl(d.control),
  };
}

/**
 * What approving a release-control-approve card binds: the run to exactly
 * these plan contents, each operator target named with its apply warning.
 */
function ReleaseControlApprovalFacts({ d, hubRepoId }: { d: ReleaseControlApprovalDetails; hubRepoId: string }) {
  return (
    <>
      <dl className={FACTS}>
        {d.planId && (
          <div className={FACT_ROW}>
            <dt>Plan</dt>
            <dd className="m-0 min-w-0 font-mono break-all text-fg">{d.planId}</dd>
          </div>
        )}
        {d.runId && (
          <div className={FACT_ROW}>
            <dt>Run</dt>
            <dd className="m-0 min-w-0 font-mono break-all text-fg">{d.runId}</dd>
          </div>
        )}
        {d.controlDigest && (
          <div className={FACT_ROW}>
            <dt>Digest</dt>
            <dd className="m-0 font-mono text-fg" title={d.controlDigest}>
              {d.controlDigest.slice(0, 12)}
            </dd>
          </div>
        )}
      </dl>
      {d.changes.length > 0 && (
        <ul aria-label={`Changes since the last approval of ${d.planId || d.runId}`} className="m-0 mb-2 flex list-disc flex-col gap-0.5 pl-5 text-xs break-words text-fg">
          {d.changes.map((c, i) => (
            <li key={`${i}:${c}`}>{c}</li>
          ))}
        </ul>
      )}
      {d.control ? (
        <ReleaseContents control={d.control} className="mb-2 text-xs" />
      ) : (
        <p className="m-0 mb-2 text-xs font-medium text-danger">
          This card carries no release contents to review. Reject it unless you know what the run will merge, apply and set.
        </p>
      )}
      <p className="m-0 mb-2 flex flex-wrap items-center gap-x-3 text-xs text-muted">
        <span>Approving binds the run to exactly these contents; any change opens a new card.</span>
        <ReleasesLink hubRepoId={hubRepoId} />
      </p>
    </>
  );
}

/** How many runs a release-plan-approve card reads to find its plan's run. */
const PLAN_RUN_LIMIT = 50;

/**
 * The release contents of a plan under release control, for its
 * release-plan-approve card: carried on the card, else read from the plan's
 * release run (GET release-runs, then the run). Renders nothing for a plan
 * without a run or a hub without release control.
 */
function PlanReleaseContents({ hubRepoId, planId, inline }: { hubRepoId: string; planId: string; inline: ReleaseControl | null }) {
  const { releaseRunsVersion, reconnectVersion } = useHub();
  const version = releaseRunsVersion[hubRepoId] ?? 0;
  const [control, setControl] = useState<ReleaseControl | "none" | null>(inline);
  const { error, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        try {
          const runs = (await api.releaseRuns(hubRepoId, { limit: PLAN_RUN_LIMIT }, signal)).runs ?? [];
          const run = runs.find((r) => r.planId === planId);
          const detail = run ? await api.releaseRun(hubRepoId, run.runId, signal) : null;
          if (!signal.aborted) setControl(releaseControl(detail?.control) ?? "none");
        } catch (err) {
          if (err instanceof ApiError && err.status === 404 && err.code !== "repo-not-found") {
            if (!signal.aborted) setControl("none");
            return;
          }
          throw err;
        }
      },
      [hubRepoId, planId],
    ),
  );
  const carried = inline !== null;
  useEffect(() => {
    if (!carried && hubRepoId && planId) void reload();
  }, [carried, hubRepoId, planId, reload, version, reconnectVersion]);
  const shown = inline ?? control;
  if (shown && shown !== "none") return <ReleaseContents control={shown} subject="Approving this release" className="mb-2 text-xs" />;
  if (error) return <p className="m-0 mb-2 text-xs text-muted">Release contents unavailable: {error}</p>;
  if (shown === null && hubRepoId) {
    return (
      <p role="status" className="m-0 mb-2 text-xs text-muted">
        Reading the plan's release contents…
      </p>
    );
  }
  return null;
}

/** What approving a release-promote card promotes: the plan at exactly one attested head. */
function ReleasePromoteApprovalFacts({ d, hubRepoId }: { d: ReleasePromoteApprovalDetails; hubRepoId: string }) {
  return (
    <>
      <dl className={FACTS}>
        <div className={FACT_ROW}>
          <dt>Plan</dt>
          <dd className="m-0 min-w-0 font-mono break-all text-fg">{d.planId}</dd>
        </div>
        {d.trainKind && (
          <div className={cx(FACT_ROW, "items-center")}>
            <dt>Train</dt>
            <dd className="m-0">
              <TrainKindPill kind={d.trainKind} />
            </dd>
          </div>
        )}
        <div className={FACT_ROW}>
          <dt>Head</dt>
          <dd className="m-0 font-mono text-fg" title={d.headSha}>
            {d.headSha.slice(0, 7)}
          </dd>
        </div>
        {d.rcTag && (
          <div className={FACT_ROW}>
            <dt>RC</dt>
            <dd className="m-0 font-mono break-all text-fg">{d.rcTag}</dd>
          </div>
        )}
        {d.component && (
          <div className={FACT_ROW}>
            <dt>Component</dt>
            <dd className="m-0 min-w-0 font-mono break-all text-fg">{d.component}</dd>
          </div>
        )}
        {d.targetVersion && (
          <div className={FACT_ROW}>
            <dt>Target</dt>
            <dd className="m-0 font-mono text-fg">{d.targetVersion}</dd>
          </div>
        )}
      </dl>
      <p className="m-0 mb-2 flex flex-wrap items-center gap-x-3 text-xs font-medium text-danger">
        <span>
          Approving promotes {d.headSha.slice(0, 7)} to a stable release. The hub first verifies a passing or admin-waived RC
          attestation for exactly this head.
        </span>
        <ReleasesLink hubRepoId={hubRepoId} />
      </p>
    </>
  );
}

function ServerApprovalCard({ approval, onDecided }: { approval: ServerApproval; onDecided: () => void }) {
  const releasePR = approval.kind === "release-pr-merge" ? releasePRApprovalDetails(approval.details) : null;
  const releasePlan = approval.kind === "release-plan-approve" ? releasePlanApprovalDetails(approval.details) : null;
  const releasePromote = approval.kind === "release-promote" ? releasePromoteApprovalDetails(approval.details) : null;
  const releaseContents = approval.kind === "release-control-approve" ? releaseControlApprovalDetails(approval.details) : null;
  const remediate = approval.kind === INCIDENT_REMEDIATE_KIND ? incidentRemediateDetails(approval.details) : null;
  const [note, setNote] = useState("");
  const { busy, error, run } = useAction();
  const decide = (decision: "approve" | "reject") =>
    void run(async () => {
      await api.decideApproval(approval.approvalId, decision, note.trim());
      onDecided();
    });
  return (
    <article className="rounded-lg border border-line bg-elevated p-3">
      <div className="mb-1.5 flex flex-wrap items-center gap-2">
        <span className="inline-flex items-center rounded-full border border-warn/35 bg-warn-tint px-2 text-[0.6875rem] leading-[1.125rem] font-semibold text-warn">
          {approval.kind}
        </span>
        {approval.hubRepoId && <span className="font-mono text-xs text-muted">{approval.hubRepoId}</span>}
        {approval.targetRef && <span className="font-mono text-xs text-fg">{approval.targetRef}</span>}
        {approval.createdAt && (
          <span className="text-xs text-muted">
            <Ago iso={approval.createdAt} />
          </span>
        )}
      </div>
      <p className="m-0 mb-2 text-sm text-fg">{approval.summary}</p>
      {releasePR && <ReleasePRApprovalFacts d={releasePR} />}
      {releasePlan && <ReleasePlanApprovalFacts d={releasePlan} hubRepoId={approval.hubRepoId} />}
      {releasePlan && (
        <PlanReleaseContents hubRepoId={approval.hubRepoId} planId={releasePlan.planId} inline={releaseControl(detailsObject(approval.details)?.control)} />
      )}
      {releaseContents && <ReleaseControlApprovalFacts d={releaseContents} hubRepoId={approval.hubRepoId} />}
      {releasePromote && <ReleasePromoteApprovalFacts d={releasePromote} hubRepoId={approval.hubRepoId} />}
      {remediate && <IncidentRemediateFacts d={remediate} hubRepoId={approval.hubRepoId} />}
      <div className="flex flex-wrap items-center gap-2">
        <input
          aria-label={`Note for ${approval.approvalId}`}
          placeholder="note (optional)"
          value={note}
          onChange={(e) => setNote(e.target.value)}
          className={INPUT}
        />
        <Button variant="primary" size="sm" disabled={busy} onClick={() => decide("approve")}>
          Approve
        </Button>
        <Button variant="secondary" size="sm" disabled={busy} onClick={() => decide("reject")}>
          Reject
        </Button>
      </div>
      <ErrorText error={error} />
    </article>
  );
}

/** Server-held pending approvals (GET /api/v1/approvals), refreshed on approvals events. */
export function ServerApprovals() {
  const { approvalsVersion, reconnectVersion } = useHub();
  const [approvals, setApprovals] = useState<ServerApproval[] | null>(null);
  const { error, loading, reload } = useLoad(
    useCallback(async (signal: AbortSignal) => {
      setApprovals((await api.approvals({ status: "pending" }, signal)).approvals ?? []);
    }, []),
  );
  useEffect(() => {
    void reload();
  }, [reload, approvalsVersion, reconnectVersion]);
  return (
    <Panel title="Pending approvals" icon={ShieldCheck} count={approvals?.length} hot className="mb-4">
      <LoadError error={error} what="pending approvals" onRetry={() => void reload()} busy={loading} className="mb-2" />
      {approvals === null ? null : approvals.length === 0 ? (
        <p className={MUTED}>No approvals are waiting on you.</p>
      ) : (
        <div className="flex flex-col gap-2">
          {approvals.map((a) => (
            <ServerApprovalCard key={a.approvalId} approval={a} onDecided={() => void reload()} />
          ))}
        </div>
      )}
    </Panel>
  );
}

/**
 * Release Please pull requests in flight (or failed) across every repository
 * (GET /api/v1/release-prs), refreshed on release-prs events. It is optional:
 * hidden while there are none, on a hub that predates the endpoint and after
 * a failed first load (the panels around it report an unreachable hub); a
 * refresh failure over listed rows offers Retry.
 */
export function ActiveReleasePRs() {
  const { prs, error, loading, reload } = useReleasePRs("", { fleet: true });
  const active = (prs ?? []).filter((p) => p.state !== "released");
  if (active.length === 0) return null;
  const hot = active.some((p) => p.state === "failed" || p.state === "awaiting_approval");
  return (
    <Panel title="Active release PRs" icon={Rocket} count={active.length} hot={hot} className="mb-4" bodyClassName="">
      <LoadError
        error={error}
        what="active release pull requests"
        onRetry={() => void reload()}
        busy={loading}
        className="px-4 py-3"
      />
      <ul aria-label="Active release PRs" className="m-0 list-none divide-y divide-line p-0">
        {active.map((pr) => (
          <ReleasePRRow key={`${pr.hubRepoId}#${pr.prNumber}`} pr={pr} showRepo />
        ))}
      </ul>
    </Panel>
  );
}

/** The actions the hub audits, as the action filter's choices. */
export const AUDIT_ACTIONS = [
  "bead.create",
  "bead.create_drain",
  "bead.update",
  "bead.close",
  "pr.merge",
  "pr.closeout",
  "branch.reset",
  "release_train.open",
  "release_train.hold",
  "release_owner.take",
  "release_owner.return",
  "deploy.exec",
  "approval.decide",
  "release_plan.create",
  "release_plan.promote",
  "release_plan.freeze",
  "release_qual.record",
  "release_qual.waive",
  "release_promo.soak",
  "release_promo.soak_failed",
  "release_run.transition",
  "release_run.step",
  "release_run.approved",
  "release_run.merge",
  "release_run.rollback",
  "release_run.hold",
  "release_run.review",
  "release_run.soak",
  "release_run.resume",
  "release_run.cancel",
  "release_run.unfreeze",
  "release_run.confirm",
  "release_run.rerun_failed_jobs",
  "incident.resolve",
  "incident.suppress",
  "incident.run_check",
  "incident.remediate",
  "incident.remediate.request",
] as const;

function auditOutcomeTone(outcome: string): string {
  if (outcome === "ok") return "border-ok/35 bg-ok-tint text-ok";
  if (outcome === "denied") return "border-warn/35 bg-warn-tint text-warn";
  return "border-danger/35 bg-danger-tint text-danger";
}

/** The action audit log (GET /api/v1/audit), newest first, filterable by repository and action. */
export function AuditLog() {
  const { approvalsVersion, releaseTrainVersion, releasePipelineVersion, releaseRunsVersion, sharedVersion, reconnectVersion } = useHub();
  // Any repository's release-pipeline or release-runs change may add audited release_* actions.
  const pipelineVersion = [...Object.values(releasePipelineVersion), ...Object.values(releaseRunsVersion)].reduce((a, b) => a + b, 0);
  const [repo, setRepo] = useState("");
  const [action, setAction] = useState("");
  const [entries, setEntries] = useState<AuditEntry[] | null>(null);
  const hubRepoId = repo.trim();
  // Typing a filter supersedes (aborts) the query still in flight.
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        setEntries((await api.audit({ hubRepoId, action }, signal)).entries ?? []);
      },
      [hubRepoId, action],
    ),
  );
  useEffect(() => {
    void reload();
  }, [reload, approvalsVersion, releaseTrainVersion, pipelineVersion, sharedVersion, reconnectVersion]);
  return (
    <Panel title="Action audit log" icon={ClipboardList} count={entries?.length} className="mt-4">
      <div className="mb-3 flex flex-wrap items-center gap-2">
        <input
          aria-label="Filter by repository"
          placeholder="repository (hub repo id)"
          value={repo}
          onChange={(e) => setRepo(e.target.value)}
          className={cx(INPUT, "min-w-[12rem]")}
        />
        <select
          aria-label="Filter by action"
          value={action}
          onChange={(e) => setAction(e.target.value)}
          className="h-8 w-full max-w-full rounded-md border border-line-strong bg-inset px-2.5 text-sm text-fg sm:w-auto"
        >
          <option value="">All actions</option>
          {AUDIT_ACTIONS.map((a) => (
            <option key={a} value={a}>
              {a}
            </option>
          ))}
        </select>
      </div>
      <LoadError error={error} what="the audit log" onRetry={() => void reload()} busy={loading} className="mb-3" />
      {entries === null ? null : entries.length === 0 ? (
        <p className={MUTED}>No audited actions match.</p>
      ) : (
        <div className="scrollbar-thin overflow-x-auto" role="region" aria-label="Audited actions" tabIndex={0}>
          <table className="w-full min-w-[48rem] border-collapse text-left text-xs tabular-nums">
            <thead>
              <tr className="border-b border-line text-muted uppercase">
                <th className="px-2 py-1.5 font-medium">When</th>
                <th className="px-2 py-1.5 font-medium">Actor</th>
                <th className="px-2 py-1.5 font-medium">Repository</th>
                <th className="px-2 py-1.5 font-medium">Action</th>
                <th className="px-2 py-1.5 font-medium">Target</th>
                <th className="px-2 py-1.5 font-medium">Outcome</th>
                <th className="px-2 py-1.5 font-medium">Reason</th>
              </tr>
            </thead>
            <tbody>
              {entries.map((e) => (
                <tr key={e.auditId} className="border-b border-line last:border-b-0">
                  <td className="px-2 py-2 whitespace-nowrap text-muted">
                    <Ago iso={e.at} />
                  </td>
                  <td className="px-2 py-2">
                    {e.actorName || e.actorRole}
                    {e.actorName && e.actorRole && <span className="text-muted"> ({e.actorRole})</span>}
                  </td>
                  <td className="px-2 py-2 font-mono">{e.hubRepoId}</td>
                  <td className="px-2 py-2 font-mono">{e.action}</td>
                  <td className="px-2 py-2 font-mono">{e.target}</td>
                  <td className="px-2 py-2">
                    <span
                      className={cx(
                        "inline-flex items-center rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold",
                        auditOutcomeTone(e.outcome),
                      )}
                    >
                      {e.outcome}
                    </span>
                  </td>
                  <td className="px-2 py-2 text-muted">{e.reason}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </Panel>
  );
}

export function Supervisors() {
  const hubState = useHub();
  const { supervisors, hub } = hubState;
  // Degraded and live supervisors before stale; the hub list is already sorted by host.
  const rank = (s: SupervisorInfo) => (isSupervisorDegraded(s) ? 2 : isSupervisorLive(s) ? 1 : 0);
  const ordered = [...supervisors].sort((a, b) => rank(b) - rank(a));
  const stale = supervisors.filter((s) => isSupervisorStale(s)).length;
  return (
    <>
      <header className="mb-4">
        <h1 className="m-0 flex items-center gap-2">
          Supervisors
          {supervisors.length > 0 && (
            <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">
              {supervisors.length}
            </span>
          )}
        </h1>
        <p className={cx(MUTED, "mt-1")}>
          Supervisors watching your repositories. Open one for its live chat, approvals and controls.
          {stale > 0 && ` ${plural(stale, "stale supervisor")} can be deleted.`}
        </p>
      </header>
      <ServerApprovals />
      <ActiveReleasePRs />
      {supervisors.length === 0 ? (
        <div className="flex flex-col items-center gap-2 rounded-lg border border-dashed border-line-strong bg-panel px-4 py-10 text-center">
          <Bot aria-hidden="true" className="size-6 text-subtle" />
          <p className="m-0 text-sm font-medium">{hub ? "No supervisors are registered with this hub." : "Connecting…"}</p>
          {hub && (
            <p className={MUTED}>A supervisor appears here once it connects to the hub with its token.</p>
          )}
        </div>
      ) : (
        <div className="[display:grid] grid-cols-1 gap-3 md:grid-cols-2 2xl:grid-cols-3">
          {ordered.map((s) => (
            <SupervisorCard
              key={s.supervisorId}
              s={s}
              label={supervisorLabel(s, supervisors)}
              questions={activeQuestions(hubState, s.managedRepos).length}
            />
          ))}
        </div>
      )}
      <AuditLog />
    </>
  );
}
