// Pending run questions (answerable), research approvals with their
// findings inline, the research queue, and research requests.
import { CircleCheck, FlaskConical, Send } from "lucide-react";
import { useId, useState, type ReactNode } from "react";
import { api } from "../api";
import { QuestionCard } from "../components/QuestionCard";
import { Ago, Button, cx, ErrorText, useAction } from "../ui";
import type { ApprovalView, FindingView, RepoState } from "../types";

function Panel({ title, count, hot, children }: { title: string; count?: number; hot?: boolean; children: ReactNode }) {
  const id = useId();
  const active = Boolean(hot && count);
  return (
    <section aria-labelledby={id} className={cx("mb-4 rounded-xl border bg-panel", active ? "border-warn/50" : "border-line")}>
      <h2 id={id} className="m-0 flex items-center gap-2 border-b border-line px-4 py-3 text-[0.9375rem] font-semibold">
        {title}
        {count !== undefined && (
          <span
            className={cx(
              "rounded-full px-2 text-xs font-semibold tabular-nums",
              active ? "bg-warn-tint text-warn" : "bg-neutral-tint text-fg",
            )}
          >
            {count}
          </span>
        )}
      </h2>
      <div className="px-4 py-3">{children}</div>
    </section>
  );
}

const PILL =
  "inline-flex shrink-0 items-center rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap";

// Finding severities as the research reviewers write them; anything else is neutral.
function severityTone(severity: string): string {
  switch (severity.toLowerCase()) {
    case "critical":
    case "blocker":
    case "high":
      return "border-danger/40 bg-danger-tint text-danger";
    case "medium":
    case "major":
    case "moderate":
      return "border-warn/35 bg-warn-tint text-warn";
    default:
      return "border-line bg-neutral-tint text-muted";
  }
}

function statusTone(status: string): string {
  switch (status.toLowerCase()) {
    case "open":
      return "border-accent/35 bg-accent-tint text-accent";
    case "resolved":
    case "fixed":
    case "closed":
      return "border-ok/35 bg-ok-tint text-ok";
    default:
      return "border-line bg-neutral-tint text-muted";
  }
}

function Finding({ f }: { f: FindingView }) {
  return (
    <li className="flex flex-wrap items-center gap-x-2 gap-y-1 px-3 py-2">
      <span className="font-mono text-xs text-muted">{f.id}</span>
      {f.severity && (
        <span className={cx(PILL, severityTone(f.severity))}>
          <span className="sr-only">Severity </span>
          {f.severity}
        </span>
      )}
      <span className="min-w-0 flex-1 text-[0.8125rem] break-words max-sm:order-last max-sm:basis-full">{f.title}</span>
      {f.status && (
        <span className={cx(PILL, statusTone(f.status))}>
          <span className="sr-only">Status </span>
          {f.status}
        </span>
      )}
    </li>
  );
}

function Approval({ a }: { a: ApprovalView }) {
  const findings = a.findings ?? [];
  return (
    <article className="rounded-lg border border-line bg-inset">
      <header className="flex flex-wrap items-center gap-x-2 gap-y-1 px-3 py-2.5">
        <FlaskConical aria-hidden="true" className="size-4 shrink-0 text-accent" />
        <span className="font-mono text-[0.8125rem]">{a.root}</span>
        <span className="min-w-0 font-medium break-words">{a.title}</span>
        <span className="text-xs text-muted">
          waiting <Ago iso={a.waitingSince} /> · {findings.length} {findings.length === 1 ? "finding" : "findings"}
        </span>
      </header>
      {findings.length > 0 && (
        <ul aria-label={`Findings for ${a.root}`} className="m-0 list-none divide-y divide-line border-t border-line p-0">
          {findings.map((f) => (
            <Finding key={f.id} f={f} />
          ))}
        </ul>
      )}
    </article>
  );
}

function ResearchRequest({ clientId, live, bead, label, name }: {
  clientId: string;
  live: boolean;
  bead: string;
  label?: string;
  /** Accessible name when several buttons share a visible label. */
  name?: string;
}) {
  const [done, setDone] = useState(false);
  const { busy, error, run } = useAction();
  return (
    <div className="flex flex-col items-start gap-1">
      <Button
        type="button"
        size="sm"
        variant={label ? "secondary" : "primary"}
        aria-label={name && !done ? name : undefined}
        disabled={!live || busy || done || bead.trim() === ""}
        onClick={async () => {
          if (await run(() => api.research(clientId, bead.trim()))) setDone(true);
        }}
      >
        {done ? <CircleCheck aria-hidden="true" className="size-3.5 text-ok" /> : !label && <Send aria-hidden="true" className="size-3.5" />}
        {done ? "Requested" : (label ?? "Request research")}
      </Button>
      <ErrorText error={error} />
    </div>
  );
}

export function Questions({ clientId, state, live }: {
  clientId: string;
  state: RepoState | undefined;
  live: boolean;
}) {
  const [bead, setBead] = useState("");
  const beadInputId = useId();
  if (!state) return <p className="m-0 text-muted">This client has pushed no state yet.</p>;
  const fleet = state.board?.fleet;
  const questions = fleet?.questions ?? [];
  const approvals = fleet?.researchApprovals ?? [];
  const pending = fleet?.researchPending ?? [];
  const eligible = fleet?.researchEligible ?? [];
  return (
    <>
      <Panel title="Questions" count={questions.length} hot>
        {questions.length === 0 ? (
          <p className="m-0 text-[0.8125rem] text-muted">No runs are waiting on an answer.</p>
        ) : (
          questions.map((q) => <QuestionCard key={`${q.run}/${q.questionId}`} q={q} clientId={clientId} live={live} />)
        )}
      </Panel>
      <Panel title="Research approvals" count={approvals.length} hot>
        {approvals.length === 0 ? (
          <p className="m-0 text-[0.8125rem] text-muted">No research awaits approval.</p>
        ) : (
          <div className="flex flex-col gap-3">
            {approvals.map((a) => (
              <Approval key={a.runId} a={a} />
            ))}
          </div>
        )}
      </Panel>
      <Panel title="Research pending" count={pending.length}>
        {pending.length === 0 ? (
          <p className="m-0 text-[0.8125rem] text-muted">No research requests are pending.</p>
        ) : (
          <ul className="m-0 list-none divide-y divide-line p-0">
            {pending.map((r) => (
              <li key={r.bead} className="flex flex-wrap items-center gap-x-2 gap-y-0.5 py-2 first:pt-0 last:pb-0">
                <span className="font-mono text-[0.8125rem]">{r.bead}</span>
                <span className="min-w-0 break-words">{r.title}</span>
                <span className="text-xs text-muted">
                  requested <Ago iso={r.requestedAt} />
                </span>
              </li>
            ))}
          </ul>
        )}
      </Panel>
      <Panel title="Request research">
        <div className="flex flex-col gap-2 sm:flex-row sm:items-start">
          <label htmlFor={beadInputId} className="sr-only">
            Bead id
          </label>
          <input
            id={beadInputId}
            placeholder="Bead id"
            value={bead}
            onChange={(e) => setBead(e.target.value)}
            disabled={!live}
            className="h-8 min-w-0 rounded-md border border-line-strong bg-inset px-2.5 text-sm text-fg placeholder:text-subtle disabled:opacity-60 sm:w-64"
          />
          <ResearchRequest key={bead} clientId={clientId} live={live} bead={bead} />
        </div>
        {eligible.length > 0 && (
          <>
            <h3 className="m-0 mt-4 mb-1 text-xs font-semibold tracking-wide text-muted uppercase">Eligible beads</h3>
            <ul className="m-0 list-none divide-y divide-line p-0">
              {eligible.map((b) => (
                <li key={b.bead} className="flex flex-wrap items-center gap-x-2 gap-y-1 py-2">
                  <span className="font-mono text-[0.8125rem]">{b.bead}</span>
                  <span className="min-w-0 flex-1 basis-40 break-words">{b.title}</span>
                  <span className="text-xs font-semibold tabular-nums">P{b.priority}</span>
                  <ResearchRequest
                    clientId={clientId}
                    live={live}
                    bead={b.bead}
                    label="Request"
                    name={`Request research on ${b.bead}`}
                  />
                </li>
              ))}
            </ul>
          </>
        )}
      </Panel>
    </>
  );
}
