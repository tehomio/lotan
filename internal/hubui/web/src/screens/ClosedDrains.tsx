// What closed in the last 24 hours, and the drain list in drain order.
import { Empty, Section } from "../ui";
import type { DrainView, RepoState } from "../types";

function Progress({ d }: { d: DrainView }) {
  const pct = d.total > 0 ? Math.round((d.closed / d.total) * 100) : 0;
  return (
    <div className="progress" title={`${d.closed}/${d.total} closed`}>
      <div className="bar" style={{ width: `${pct}%` }} />
      <span>
        {d.closed}/{d.total}
      </span>
    </div>
  );
}

const ids = (xs: string[]) => (xs.length ? xs.join(", ") : "");

export function ClosedDrains({ state }: { state: RepoState | undefined }) {
  if (!state) return <Empty>This client has pushed no state yet.</Empty>;
  const drains = [...(state.board?.drains ?? [])].sort((a, b) => a.rank - b.rank);
  return (
    <>
      <Section title="Drains" count={drains.length}>
        {drains.length === 0 ? (
          <Empty>No drains are set.</Empty>
        ) : (
          <table>
            <thead>
              <tr>
                <th>#</th>
                <th>Drain</th>
                <th>Priority</th>
                <th>Progress</th>
                <th>Workable</th>
                <th>Blocked</th>
                <th>Needs human</th>
                <th>Note</th>
              </tr>
            </thead>
            <tbody>
              {drains.map((d) => (
                <tr key={d.id} className={d.done ? "done" : ""}>
                  <td>{d.rank + 1}</td>
                  <td>
                    <span className="mono">{d.id}</span> {d.title}
                    <div className="muted small">
                      {d.kind} · {d.status}
                      {d.done && " · done"}
                    </div>
                  </td>
                  <td>
                    P{d.priority}
                    {d.maxPriority != null && <div className="muted small">admits ≤ P{d.maxPriority}</div>}
                  </td>
                  <td>
                    <Progress d={d} />
                  </td>
                  <td>{d.workable}</td>
                  <td className="mono small">{ids(d.blocked)}</td>
                  <td className="mono small">{ids(d.needsHuman)}</td>
                  <td className="small">{d.note}</td>
                </tr>
              ))}
            </tbody>
          </table>
        )}
      </Section>
      <Section title="Closed (24h)" count={state.closedThisSession.length}>
        {state.closedThisSession.length === 0 ? (
          <Empty>Nothing closed in the last 24 hours.</Empty>
        ) : (
          <ul className="chips">
            {state.closedThisSession.map((id) => (
              <li key={id} className="mono">
                {id}
              </li>
            ))}
          </ul>
        )}
      </Section>
    </>
  );
}
