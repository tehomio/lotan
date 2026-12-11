// Every client the hub knows, one card each, plus active supervisors.
import { isLive, isSupervisorLive, repoLabel, useHub } from "../hub";
import { Link, pathOf } from "../router";
import { Ago, Empty, StatusBadge } from "../ui";
import type { ClientInfo, RepoState, SupervisorInfo } from "../types";

function Counts({ state }: { state: RepoState | undefined }) {
  if (!state) return <p className="muted">No state pushed yet.</p>;
  const fleet = state.board?.fleet;
  const drains = state.board?.drains ?? [];
  const items: [string, number, boolean][] = [
    ["in progress", fleet?.inProgress.length ?? 0, false],
    ["attention", fleet?.attention.length ?? 0, true],
    ["questions", fleet?.questions.length ?? 0, true],
    ["active drains", drains.filter((d) => !d.done || d.closeout).length, false],
    ["closed (24h)", state.closedThisSession.length, false],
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
  return (
    <article className="card supervisor-card">
      <header>
        <div>
          <span className="repo-name" title={supervisor.supervisorId}>
            {supervisor.host || supervisor.supervisorId}
          </span>
          <span className={`badge ${live ? "live" : "stale"}`}>{live ? "live" : "stale"}</span>
        </div>
        {canAttach && (
          <Link
            className="button"
            to={pathOf(
              "terminals",
              supervisor.terminalClientId,
              supervisor.terminalMachine || "local",
              supervisor.terminalId,
            )}
          >
            Attach
          </Link>
        )}
      </header>
      {supervisor.statusText && <p className="supervisor-status">{supervisor.statusText}</p>}
      <p className="muted small">
        {supervisor.supervisorId}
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

export function RepoCard({
  client,
  label,
  state,
}: {
  client: ClientInfo;
  label: string;
  state: RepoState | undefined;
}) {
  const sched = state?.board?.scheduler;
  return (
    <article className="card repo-card">
      <header>
        <Link to={pathOf("repos", client.clientId)} className="repo-name" title={client.repoKey || client.clientId}>
          {label}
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
  const { clients, supervisors, states } = useHub();
  const clientsById = new Map(clients.map((c) => [c.clientId, c]));
  return (
    <>
      <h1>Overview</h1>
      {supervisors.length > 0 && (
        <section className="supervisor-section">
          <h2>Supervisor</h2>
          <div className="grid">
            {supervisors.map((s) => (
              <SupervisorCard key={s.supervisorId} supervisor={s} clientsById={clientsById} />
            ))}
          </div>
        </section>
      )}
      {clients.length === 0 ? (
        <Empty>No shachar loops are registered with this hub.</Empty>
      ) : (
        <div className="grid">
          {clients.map((c) => (
            <RepoCard key={c.clientId} client={c} label={repoLabel(c, clients)} state={states[c.clientId]} />
          ))}
        </div>
      )}
    </>
  );
}
