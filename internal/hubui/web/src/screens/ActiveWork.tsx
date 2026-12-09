// A repo's runs: those needing attention first, then those in progress.
import { Link, pathOf } from "../router";
import { Ago, Empty, Section } from "../ui";
import type { RepoState, RunView } from "../types";

function RunTable({ runs, clientId, live, attention }: {
  runs: RunView[];
  clientId: string;
  live: boolean;
  attention?: boolean;
}) {
  return (
    <table>
      <thead>
        <tr>
          <th>Bead</th>
          <th>Title</th>
          <th>Stage</th>
          {attention ? <th>Reason</th> : <th>Lifecycle</th>}
          <th>Branch / PR</th>
          <th>Since</th>
          <th />
        </tr>
      </thead>
      <tbody>
        {runs.map((r) => (
          <tr key={r.run}>
            <td className="mono">{r.bead}</td>
            <td>
              {r.title}
              {r.needsInput && <span className="badge warn">needs input</span>}
            </td>
            <td>{r.stage}</td>
            <td>{attention ? `${r.kind}${r.reason ? `: ${r.reason}` : ""}` : r.lifecycle}</td>
            <td className="mono small">
              {r.branch}
              {r.pr && <div>{r.pr}</div>}
            </td>
            <td>
              <Ago iso={r.since} />
            </td>
            <td>
              {r.terminal &&
                (live ? (
                  <Link
                    className="button"
                    to={pathOf("terminals", clientId, r.terminal.machine, r.terminal.terminal)}
                  >
                    Attach
                  </Link>
                ) : (
                  <button type="button" disabled>
                    Attach
                  </button>
                ))}
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

export function ActiveWork({ clientId, state, live }: {
  clientId: string;
  state: RepoState | undefined;
  live: boolean;
}) {
  if (!state) return <Empty>This client has pushed no state yet.</Empty>;
  const board = state.board;
  const fleet = board?.fleet;
  return (
    <>
      {board?.scheduler?.failing && (
        <p className="error">
          Scheduler failing since <Ago iso={board.scheduler.failingSince} />: {board.scheduler.error}
        </p>
      )}
      {board?.tracker && !board.tracker.ok && <p className="error">Tracker unreadable: {board.tracker.error}</p>}
      <Section title="Needs attention" count={fleet?.attention.length ?? 0}>
        {fleet?.attention.length ? (
          <RunTable runs={fleet.attention} clientId={clientId} live={live} attention />
        ) : (
          <Empty>Nothing needs attention.</Empty>
        )}
      </Section>
      <Section title="In progress" count={fleet?.inProgress.length ?? 0}>
        {fleet?.inProgress.length ? (
          <RunTable runs={fleet.inProgress} clientId={clientId} live={live} />
        ) : (
          <Empty>No runs in progress.</Empty>
        )}
      </Section>
      <p className="muted small">
        Mode {board?.mode || "?"} · composed <Ago iso={state.composedAt} />
      </p>
    </>
  );
}
