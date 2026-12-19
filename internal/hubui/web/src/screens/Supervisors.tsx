// Managed supervisors: a list at /supervisors and, per supervisor, a live
// screen at /supervisors/:id that follows the hub's per-supervisor
// server-sent events (chat, wakes, approvals, context meter) and offers the
// message, approval and control actions.
import { useCallback, useEffect, useReducer, useState, type FormEvent } from "react";
import { api, errorText, supervisorEventsURL } from "../api";
import { QuestionCard } from "../components/QuestionCard";
import { activeQuestions, exhaustedRunTarget, isSupervisorLive, repoLabel, useHub } from "../hub";
import { Link, pathOf } from "../router";
import { Ago, Empty, ErrorText, Section, useAction } from "../ui";
import type {
  AuditEntry,
  SupervisorApproval,
  SupervisorContextMeter,
  SupervisorControlAction,
  SupervisorEscalation,
  SupervisorEvent,
  SupervisorInfo,
  ServerApproval,
  SupervisorRuntimeState,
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
      return push(v, { type: "tool", text: `tool ${ev.toolName} started`, at: ev.at });
    case "SUPERVISOR_EVENT_KIND_TOOL_END":
      return push(v, { type: "tool", text: `tool ${ev.toolName} finished`, at: ev.at });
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

function ContextMeter({ meter }: { meter: SupervisorContextMeter | null }) {
  if (!meter) return <Empty>No context meter reported yet.</Empty>;
  const used = pct(meter.estimatedTokens, meter.trimHighTokens);
  return (
    <>
      <div
        className="progress"
        role="meter"
        aria-label="Context tokens"
        aria-valuemin={0}
        aria-valuemax={meter.trimHighTokens}
        aria-valuenow={meter.estimatedTokens}
      >
        <div className="bar" style={{ width: `${used}%` }} />
        <span>
          {meter.estimatedTokens.toLocaleString("en-US")} / {meter.trimHighTokens.toLocaleString("en-US")} tokens
        </span>
      </div>
      <p className="muted small">
        trims to {meter.trimTargetTokens.toLocaleString("en-US")} · {meter.trimCount} trim
        {meter.trimCount === 1 ? "" : "s"}
        {meter.lastTrimAt && (
          <>
            {" · last "}
            <Ago iso={meter.lastTrimAt} />
          </>
        )}
      </p>
    </>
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
    <div className="question-text">
      {d.dangerous && <p><span className="badge err">dangerous</span></p>}
      {d.callout && <p className="muted small">{d.callout}</p>}
      {d.matches.length > 0 && (
        <ul className="muted small" aria-label="Blast radius matches">
          {d.matches.map((m, i) => (
            <li key={`${i}:${m}`} className="mono">{m}</li>
          ))}
        </ul>
      )}
      {(d.bead || d.title) && (
        <p>
          {d.bead && <span className="mono">{d.bead}</span>}
          {d.bead && d.title && " · "}
          {d.title}
        </p>
      )}
      {d.epic && (
        <p className="muted small">
          epic <span className="mono">{d.epic.id}</span>
          {d.epic.title && ` · ${d.epic.title}`}
        </p>
      )}
      {d.labels.length > 0 && (
        <p className="muted small deploy-labels">
          {d.labels.map((l, i) => (
            <span key={`${i}:${l}`} className="badge">
              {l}
            </span>
          ))}
        </p>
      )}
      {d.externalRef && <p className="muted small">ref <span className="mono">{d.externalRef}</span></p>}
      {d.files.length > 0 && (
        <ul className="muted small" aria-label="Touched files">
          {d.files.map((f, i) => (
            <li key={`${i}:${f}`} className="mono">{f}</li>
          ))}
        </ul>
      )}
      {d.description && (
        <pre className="small deploy-description" aria-label="Deploy description">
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
  const deploy = approval.kind === "deploy" ? parseDeployDetails(approval.details) : null;
  const decide = (verdict: "SUPERVISOR_APPROVAL_VERDICT_APPROVED" | "SUPERVISOR_APPROVAL_VERDICT_REJECTED") =>
    void run(() => api.supervisorApproval(supervisorId, approval.id, verdict, note.trim()));
  return (
    <article className="question">
      <p className="muted small">
        <span className="badge warn">{approval.kind}</span> <span className="mono">{approval.repo}</span> ·{" "}
        <Ago iso={approval.createdAt} />
      </p>
      <p className="question-text">{approval.summary}</p>
      {deploy ? (
        <DeployContext d={deploy} />
      ) : (
        approval.details && <p className="muted small question-text">{approval.details}</p>
      )}
      <div className="row">
        <input
          aria-label={`Note for ${approval.id}`}
          placeholder="note (optional)"
          value={note}
          onChange={(e) => setNote(e.target.value)}
          disabled={!enabled}
        />
        <button type="button" disabled={!enabled || busy} onClick={() => decide("SUPERVISOR_APPROVAL_VERDICT_APPROVED")}>
          Approve
        </button>
        <button type="button" disabled={!enabled || busy} onClick={() => decide("SUPERVISOR_APPROVAL_VERDICT_REJECTED")}>
          Reject
        </button>
      </div>
      <ErrorText error={error} />
    </article>
  );
}

const SUGGESTED: Record<string, string> = {
  "clear-exhausted": "clear the exhausted run",
  reply: "reply with a decision",
  "close-bead": "close the bead",
};

function EscalationCard({ supervisorId, escalation: e, enabled }: {
  supervisorId: string;
  escalation: SupervisorEscalation;
  enabled: boolean;
}) {
  const hubState = useHub();
  const [text, setText] = useState(e.suggestedAction === "close-bead" && e.beadId ? `Close bead ${e.beadId}.` : "");
  const [sent, setSent] = useState("");
  const send = useAction();
  const dismiss = useAction();
  const clear = useAction();
  const target = exhaustedRunTarget(hubState, e);
  const owner = e.clientId ? hubState.clients.find((c) => c.clientId === e.clientId) : undefined;
  const repo = owner ? repoLabel(owner, hubState.clients) : e.repo;
  const badge = e.flow ? `${e.flow}/${e.kind}` : e.kind;
  const busy = send.busy || dismiss.busy || clear.busy;
  const decide = async (ev: FormEvent) => {
    ev.preventDefault();
    setSent("");
    // The one trusted shape the supervisor recognises; the typed text is the operator's.
    if (await send.run(() => api.supervisorMessage(supervisorId, `Decision on escalation ${e.id}: ${text.trim()}`))) {
      setText("");
      setSent("Decision sent.");
    }
  };
  const clearExhaustion = async () => {
    if (!target || !window.confirm(`Clear the exhausted retry budget for run ${target.runId}?`)) return;
    setSent("");
    const ok = await clear.run(async () => {
      const res = await api.clearExhausted(target.clientId, target.runId, `operator clear from hub (escalation ${e.id})`);
      if (!res?.cleared) throw new Error("nothing to clear: the run is no longer exhausted");
    });
    if (!ok) return;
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
    <article className="question" aria-label={`Escalation ${e.id}`}>
      <p className="muted small">
        <span className="badge warn">{badge}</span> {repo && <span className="mono">{repo}</span>}
        {e.target && (
          <>
            {" · "}
            <span className="mono">{e.target}</span>
          </>
        )}
        {" · "}
        <Ago iso={e.createdAt} />
      </p>
      <p className="question-text">{e.summary}</p>
      <p className="question-text">{e.diagnosis || <span className="muted">Awaiting the supervisor&apos;s diagnosis.</span>}</p>
      {e.recommendation && <p className="question-text">{e.recommendation}</p>}
      {e.suggestedAction && (
        <p className="muted small">Suggested: {SUGGESTED[e.suggestedAction] ?? e.suggestedAction}</p>
      )}
      <form className="row" onSubmit={decide}>
        <input
          aria-label={`Decision for ${e.id}`}
          placeholder="decision for the supervisor"
          value={text}
          onChange={(ev) => setText(ev.target.value)}
          disabled={!enabled}
        />
        <button type="submit" disabled={!enabled || busy || text.trim() === ""}>
          Send decision
        </button>
        {target && (
          <button type="button" disabled={busy} onClick={() => void clearExhaustion()}>
            Clear exhaustion
          </button>
        )}
        <button
          type="button"
          disabled={!enabled || busy}
          onClick={() => void dismiss.run(() => api.supervisorResolveEscalation(supervisorId, e.id))}
        >
          Dismiss
        </button>
      </form>
      {sent && <p className="ok">{sent}</p>}
      <ErrorText error={send.error} />
      <ErrorText error={clear.error} />
      <ErrorText error={dismiss.error} />
    </article>
  );
}

const CONTROLS: [SupervisorControlAction, string, string][] = [
  ["wake", "Wake", "Wake the supervisor for a judgment turn"],
  ["trim", "Trim context", "Trim the context to its target size"],
  ["recycle", "Recycle session", "Start a fresh session once subagents and approvals drain"],
  ["self_release", "Trigger Self-Release", "Release the supervisor's own lease"],
];

function Controls({ supervisorId, state, enabled }: {
  supervisorId: string;
  state: SupervisorRuntimeState | null;
  enabled: boolean;
}) {
  const { busy, error, run } = useAction();
  const [sent, setSent] = useState("");
  const send = async (action: SupervisorControlAction, label: string) => {
    if (action === "recycle" && !window.confirm("Recycle the supervisor session?")) return;
    if (action === "self_release" && !window.confirm("Trigger self-release for this supervisor?")) return;
    setSent("");
    if (await run(() => api.supervisorControl(supervisorId, action))) setSent(`${label} requested.`);
  };
  return (
    <>
      <div className="row">
        {CONTROLS.map(([action, label, hint]) => (
          <button key={action} type="button" title={hint} disabled={!enabled || busy} onClick={() => void send(action, label)}>
            {label}
          </button>
        ))}
      </div>
      {state?.recyclePending && (
        <p className="banner">Recycle pending{state.recycleReason ? `: ${state.recycleReason}` : ""}</p>
      )}
      {sent && <p className="ok">{sent}</p>}
      <ErrorText error={error} />
    </>
  );
}

function Chat({ supervisorId, log, enabled }: { supervisorId: string; log: LogEntry[]; enabled: boolean }) {
  const [text, setText] = useState("");
  const { busy, error, run } = useAction();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (await run(() => api.supervisorMessage(supervisorId, text.trim()))) setText("");
  };
  return (
    <>
      <div className="chat-log" role="log" aria-label="Supervisor chat">
        {log.length === 0 ? (
          <Empty>No activity yet.</Empty>
        ) : (
          log.map((e) => (
            <p key={e.key} className={`chat-line ${e.type}`}>
              <span className="muted small">
                {e.type === "wake" ? "woken" : e.type}
                {e.at && (
                  <>
                    {" · "}
                    <Ago iso={e.at} />
                  </>
                )}
              </span>
              <span className="chat-text">{e.text}</span>
            </p>
          ))
        )}
      </div>
      <form onSubmit={submit}>
        <textarea
          aria-label="Message to supervisor"
          value={text}
          onChange={(e) => setText(e.target.value)}
          disabled={!enabled}
          rows={2}
        />
        <button type="submit" disabled={!enabled || busy || text.trim() === ""}>
          Send
        </button>
        <ErrorText error={error} />
      </form>
    </>
  );
}

function RuntimePanels({ state }: { state: SupervisorRuntimeState }) {
  return (
    <>
      <Section title="Active skills & plugins">
        {state.activeSkills.length === 0 && state.activePlugins.length === 0 ? (
          <Empty>No skills or plugins are active.</Empty>
        ) : (
          <>
            <ul className="chips" aria-label="Active skills">
              {state.activeSkills.map((s) => (
                <li key={s}>{s}</li>
              ))}
            </ul>
            <ul className="list" aria-label="Active plugins">
              {state.activePlugins.map((p) => (
                <li key={p.name}>
                  {p.name} <span className="muted small">{p.version}</span>{" "}
                  {!p.enabled && <span className="badge stale">disabled</span>}
                </li>
              ))}
            </ul>
          </>
        )}
      </Section>
      <Section title="In-flight subagents" count={state.inFlightSubagents.length}>
        {state.inFlightSubagents.length === 0 ? (
          <Empty>No subagents are running.</Empty>
        ) : (
          <table>
            <thead>
              <tr>
                <th>Subagent</th>
                <th>Kind</th>
                <th>Repo</th>
                <th>Target</th>
                <th>Persona</th>
                <th>Status</th>
                <th>Started</th>
              </tr>
            </thead>
            <tbody>
              {state.inFlightSubagents.map((a) => (
                <tr key={a.id}>
                  <td className="mono">{a.id}</td>
                  <td>{a.kind}</td>
                  <td>{a.repo}</td>
                  <td className="mono">{a.target}</td>
                  <td>{a.persona}</td>
                  <td>{a.status}</td>
                  <td>
                    <Ago iso={a.startedAt} />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Section>
    </>
  );
}

export function SupervisorScreen({ supervisorId }: { supervisorId: string }) {
  const hubState = useHub();
  const { supervisors, hub } = hubState;
  const info = supervisors.find((s) => s.supervisorId === supervisorId);
  const { connected, state, log } = useSupervisorStream(supervisorId);
  if (!info) {
    return (
      <>
        <h1>
          <Link to="/supervisors">Supervisors</Link> / {supervisorId}
        </h1>
        <Empty>{hub ? "This supervisor is not registered with the hub." : "Connecting…"}</Empty>
      </>
    );
  }
  // Commands need an open SupervisorConnect stream; the hub answers 409
  // otherwise, so gate them on what its supervisor list says.
  const online = Boolean(info.managedRuntime);
  const questions = activeQuestions(hubState, info.managedRepos);
  const snap = state?.lastStatusSnapshot;
  const escalations = state?.escalations ?? [];
  return (
    <>
      <h1 title={info.supervisorId}>
        <Link to="/supervisors">Supervisors</Link> / {info.host || info.supervisorId}
        <span className={`badge ${isSupervisorLive(info) ? "live" : "stale"}`}>
          {isSupervisorLive(info) ? "live" : "stale"}
        </span>
        {state?.activeTurn && <span className="badge warn">turn running</span>}
        {escalations.length > 0 && <span className="badge warn">{escalations.length} needs decision</span>}
      </h1>
      {!online && (
        <p className="banner">
          The supervisor runtime is not connected: its last state is read-only until it reconnects.
        </p>
      )}
      {!connected && <p className="muted small">Reconnecting to the supervisor stream…</p>}
      <p className="muted small">
        {info.supervisorId}
        {info.statusText && ` · ${info.statusText}`}
        {state && ` · session ${state.sessionGeneration}`}
      </p>
      <Section title="Context">
        <ContextMeter meter={state?.context ?? null} />
        <Controls supervisorId={supervisorId} state={state} enabled={online} />
      </Section>
      <Section title="Status snapshot">
        {snap ? (
          <>
            <p className="muted small">
              generated <Ago iso={snap.generatedAt} /> · {snap.instances?.length ?? 0} instance
              {snap.instances?.length === 1 ? "" : "s"}
            </p>
            <pre className="snapshot">{snap.summaryText}</pre>
          </>
        ) : (
          <Empty>No status snapshot yet.</Empty>
        )}
      </Section>
      <Section title="Needs decision" count={escalations.length}>
        {escalations.length > 0 ? (
          escalations.map((e) => (
            <EscalationCard key={e.id} supervisorId={supervisorId} escalation={e} enabled={online} />
          ))
        ) : (
          <Empty>Nothing is waiting on your decision.</Empty>
        )}
      </Section>
      <Section title="Approvals" count={state?.pendingApprovals.length ?? 0}>
        {state?.pendingApprovals.length ? (
          state.pendingApprovals.map((a) => (
            <ApprovalCard key={a.id} supervisorId={supervisorId} approval={a} enabled={online} />
          ))
        ) : (
          <Empty>No approvals are waiting on you.</Empty>
        )}
      </Section>
      <Section title="Active questions" count={questions.length}>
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
          <Empty>No worker questions are waiting on you.</Empty>
        )}
      </Section>
      <Section title="Chat & wakes">
        <Chat supervisorId={supervisorId} log={log} enabled={online} />
      </Section>
      {state ? <RuntimePanels state={state} /> : <Empty>No runtime state pushed yet.</Empty>}
    </>
  );
}

function SupervisorRow({ s, questions }: { s: SupervisorInfo; questions: number }) {
  const live = isSupervisorLive(s);
  const escalations = s.openEscalations ?? 0;
  return (
    <article className="card supervisor-card">
      <header>
        <div>
          <Link to={pathOf("supervisors", s.supervisorId)} className="repo-name" title={s.supervisorId}>
            {s.host || s.supervisorId}
          </Link>
          <span className={`badge ${live ? "live" : "stale"}`}>{live ? "live" : "stale"}</span>
          {s.managedRuntime && <span className="badge live">managed</span>}
          {escalations > 0 && <span className="badge warn">needs decision</span>}
        </div>
      </header>
      {s.statusText && <p className="supervisor-status">{s.statusText}</p>}
      <p className="small">
        {questions} active question{questions === 1 ? "" : "s"}
      </p>
      {s.managedRuntime && (
        <p className="small">
          {(s.contextTokens ?? 0).toLocaleString("en-US")} / {(s.contextHighTokens ?? 0).toLocaleString("en-US")}{" "}
          tokens · {s.pendingApprovals ?? 0} pending approval{s.pendingApprovals === 1 ? "" : "s"} ·{" "}
          {s.openEscalations !== undefined && (
            <>
              {escalations} escalation{escalations === 1 ? "" : "s"} ·{" "}
            </>
          )}
          {s.inFlightSubagents ?? 0} subagent{s.inFlightSubagents === 1 ? "" : "s"}
        </p>
      )}
      <p className="muted small">
        {s.supervisorId}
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

function ServerApprovalCard({ approval, onDecided }: { approval: ServerApproval; onDecided: () => void }) {
  const [note, setNote] = useState("");
  const { busy, error, run } = useAction();
  const decide = (decision: "approve" | "reject") =>
    void run(async () => {
      await api.decideApproval(approval.approvalId, decision, note.trim());
      onDecided();
    });
  return (
    <article className="question">
      <p className="muted small">
        <span className="badge warn">{approval.kind}</span> <span className="mono">{approval.hubRepoId}</span>
        {approval.targetRef && (
          <>
            {" · "}
            <span className="mono">{approval.targetRef}</span>
          </>
        )}
        {" · "}
        <Ago iso={approval.createdAt} />
      </p>
      <p className="question-text">{approval.summary}</p>
      <div className="row">
        <input
          aria-label={`Note for ${approval.approvalId}`}
          placeholder="note (optional)"
          value={note}
          onChange={(e) => setNote(e.target.value)}
        />
        <button type="button" disabled={busy} onClick={() => decide("approve")}>
          Approve
        </button>
        <button type="button" disabled={busy} onClick={() => decide("reject")}>
          Reject
        </button>
      </div>
      <ErrorText error={error} />
    </article>
  );
}

/** Server-held pending approvals (GET /api/v1/approvals), refreshed on approvals events. */
export function ServerApprovals() {
  const { approvalsVersion } = useHub();
  const [approvals, setApprovals] = useState<ServerApproval[] | null>(null);
  const [error, setError] = useState("");
  const load = useCallback(async () => {
    try {
      setApprovals((await api.approvals({ status: "pending" })).approvals ?? []);
      setError("");
    } catch (err) {
      setError(errorText(err));
    }
  }, []);
  useEffect(() => {
    void load();
  }, [load, approvalsVersion]);
  return (
    <Section title="Pending approvals" count={approvals?.length}>
      <ErrorText error={error} />
      {approvals === null ? null : approvals.length === 0 ? (
        <Empty>No approvals are waiting on you.</Empty>
      ) : (
        approvals.map((a) => <ServerApprovalCard key={a.approvalId} approval={a} onDecided={() => void load()} />)
      )}
    </Section>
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
  "deploy.exec",
  "approval.decide",
] as const;

/** The action audit log (GET /api/v1/audit), newest first, filterable by repository and action. */
export function AuditLog() {
  const { approvalsVersion, releaseTrainVersion, sharedVersion } = useHub();
  const [repo, setRepo] = useState("");
  const [action, setAction] = useState("");
  const [entries, setEntries] = useState<AuditEntry[] | null>(null);
  const [error, setError] = useState("");
  useEffect(() => {
    let live = true;
    api
      .audit({ hubRepoId: repo.trim(), action })
      .then((r) => {
        if (!live) return;
        setEntries(r.entries ?? []);
        setError("");
      })
      .catch((err) => live && setError(errorText(err)));
    return () => {
      live = false;
    };
  }, [repo, action, approvalsVersion, releaseTrainVersion, sharedVersion]);
  return (
    <Section title="Action audit log" count={entries?.length}>
      <div className="row">
        <input
          aria-label="Filter by repository"
          placeholder="repository (hub repo id)"
          value={repo}
          onChange={(e) => setRepo(e.target.value)}
        />
        <select aria-label="Filter by action" value={action} onChange={(e) => setAction(e.target.value)}>
          <option value="">All actions</option>
          {AUDIT_ACTIONS.map((a) => (
            <option key={a} value={a}>
              {a}
            </option>
          ))}
        </select>
      </div>
      <ErrorText error={error} />
      {entries === null ? null : entries.length === 0 ? (
        <Empty>No audited actions match.</Empty>
      ) : (
        <div className="table-scroll" role="region" aria-label="Audited actions" tabIndex={0}>
          <table>
            <thead>
              <tr>
                <th>When</th>
                <th>Actor</th>
                <th>Repository</th>
                <th>Action</th>
                <th>Target</th>
                <th>Outcome</th>
                <th>Reason</th>
              </tr>
            </thead>
            <tbody>
              {entries.map((e) => (
                <tr key={e.auditId}>
                  <td>
                    <Ago iso={e.at} />
                  </td>
                  <td>
                    {e.actorName || e.actorRole}
                    {e.actorName && e.actorRole && <span className="muted"> ({e.actorRole})</span>}
                  </td>
                  <td className="mono">{e.hubRepoId}</td>
                  <td className="mono">{e.action}</td>
                  <td className="mono">{e.target}</td>
                  <td>
                    <span className={`badge ${e.outcome === "ok" ? "live" : e.outcome === "denied" ? "warn" : "failed"}`}>
                      {e.outcome}
                    </span>
                  </td>
                  <td>{e.reason}</td>
                </tr>
              ))}
            </tbody>
          </table>
        </div>
      )}
    </Section>
  );
}

export function Supervisors() {
  const hubState = useHub();
  const { supervisors } = hubState;
  return (
    <>
      <h1>Supervisors</h1>
      <ServerApprovals />
      {supervisors.length === 0 ? (
        <Empty>No supervisors are registered with this hub.</Empty>
      ) : (
        <div className="grid">
          {supervisors.map((s) => (
            <SupervisorRow
              key={s.supervisorId}
              s={s}
              questions={activeQuestions(hubState, s.managedRepos).length}
            />
          ))}
        </div>
      )}
      <AuditLog />
    </>
  );
}
