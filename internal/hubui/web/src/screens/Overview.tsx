// Every client the hub knows, one card each.
import { useHub } from "../hub";
import { Link, pathOf } from "../router";
import { Ago, Empty, StatusBadge } from "../ui";
import type { ClientInfo, RepoState } from "../types";

function Counts({ state }: { state: RepoState | undefined }) {
  if (!state) return <p className="muted">No state pushed yet.</p>;
  const fleet = state.board?.fleet;
  const drains = state.board?.drains ?? [];
  const items: [string, number, boolean][] = [
    ["in progress", fleet?.inProgress.length ?? 0, false],
    ["attention", fleet?.attention.length ?? 0, true],
    ["questions", fleet?.questions.length ?? 0, true],
    ["active drains", drains.filter((d) => !d.done).length, false],
    ["closed this session", state.closedThisSession.length, false],
  ];
  return (
    <dl className="counts">
      {items.map(([label, n, warn]) => (
        <div key={label} className={warn && n > 0 ? "warn" : ""}>
          <dt>{label}</dt>
          <dd>{n}</dd>
        </div>
      ))}
    </dl>
  );
}

export function RepoCard({ client, state }: { client: ClientInfo; state: RepoState | undefined }) {
  const sched = state?.board?.scheduler;
  return (
    <article className="card repo-card">
      <header>
        <Link to={pathOf("repos", client.clientId)} className="repo-name">
          {client.repoKey || client.clientId}
        </Link>
        <StatusBadge client={client} />
      </header>
      <p className="muted small">
        {client.host} · {client.clientVersion} · seen <Ago iso={client.lastSeen} />
      </p>
      {sched?.failing && <p className="error small">scheduler failing: {sched.error}</p>}
      <Counts state={state} />
    </article>
  );
}

export function Overview() {
  const { clients, states } = useHub();
  return (
    <>
      <h1>Overview</h1>
      {clients.length === 0 ? (
        <Empty>No shachar loops are registered with this hub.</Empty>
      ) : (
        <div className="grid">
          {clients.map((c) => (
            <RepoCard key={c.clientId} client={c} state={states[c.clientId]} />
          ))}
        </div>
      )}
    </>
  );
}
