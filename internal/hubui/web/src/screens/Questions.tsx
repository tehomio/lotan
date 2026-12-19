// Pending run questions (answerable) and the research queue.
import { useState } from "react";
import { api } from "../api";
import { QuestionCard } from "../components/QuestionCard";
import { Ago, Empty, ErrorText, Section, useAction } from "../ui";
import type { RepoState } from "../types";

function ResearchRequest({ clientId, live, bead, label }: {
  clientId: string;
  live: boolean;
  bead: string;
  label?: string;
}) {
  const [done, setDone] = useState(false);
  const { busy, error, run } = useAction();
  return (
    <>
      <button
        type="button"
        disabled={!live || busy || done || bead.trim() === ""}
        onClick={async () => {
          if (await run(() => api.research(clientId, bead.trim()))) setDone(true);
        }}
      >
        {done ? "Requested" : (label ?? "Request research")}
      </button>
      <ErrorText error={error} />
    </>
  );
}

export function Questions({ clientId, state, live }: {
  clientId: string;
  state: RepoState | undefined;
  live: boolean;
}) {
  const [bead, setBead] = useState("");
  if (!state) return <Empty>This client has pushed no state yet.</Empty>;
  const fleet = state.board?.fleet;
  const questions = fleet?.questions ?? [];
  return (
    <>
      <Section title="Questions" count={questions.length}>
        {questions.length === 0 ? (
          <Empty>No runs are waiting on an answer.</Empty>
        ) : (
          questions.map((q) => (
            <QuestionCard key={`${q.run}/${q.questionId}`} q={q} clientId={clientId} live={live} />
          ))
        )}
      </Section>
      <Section title="Research approvals" count={fleet?.researchApprovals.length ?? 0}>
        {fleet?.researchApprovals.length ? (
          <ul className="list">
            {fleet.researchApprovals.map((a) => (
              <li key={a.runId}>
                <span className="mono">{a.root}</span> {a.title}{" "}
                <span className="muted small">
                  waiting <Ago iso={a.waitingSince} /> · {a.findings.length} findings
                </span>
              </li>
            ))}
          </ul>
        ) : (
          <Empty>No research awaits approval.</Empty>
        )}
      </Section>
      <Section title="Research pending" count={fleet?.researchPending.length ?? 0}>
        {fleet?.researchPending.length ? (
          <ul className="list">
            {fleet.researchPending.map((r) => (
              <li key={r.bead}>
                <span className="mono">{r.bead}</span> {r.title}{" "}
                <span className="muted small">
                  requested <Ago iso={r.requestedAt} />
                </span>
              </li>
            ))}
          </ul>
        ) : (
          <Empty>No research requests are pending.</Empty>
        )}
      </Section>
      <Section title="Request research">
        <div className="row">
          <input
            aria-label="Bead id"
            placeholder="bead id"
            value={bead}
            onChange={(e) => setBead(e.target.value)}
            disabled={!live}
          />
          <ResearchRequest key={bead} clientId={clientId} live={live} bead={bead} />
        </div>
        {fleet?.researchEligible.length ? (
          <table>
            <tbody>
              {fleet.researchEligible.map((b) => (
                <tr key={b.bead}>
                  <td className="mono">{b.bead}</td>
                  <td>{b.title}</td>
                  <td>P{b.priority}</td>
                  <td>
                    <ResearchRequest clientId={clientId} live={live} bead={b.bead} label="Request" />
                  </td>
                </tr>
              ))}
            </tbody>
          </table>
        ) : null}
      </Section>
    </>
  );
}
