// Every client the hub knows, one card each, plus active supervisors and the
// hub-dispatched shared repositories (drains, leases and workers by hubRepoId).
import { useCallback, useEffect, useState, type FormEvent } from "react";
import { api, errorText } from "../api";
import { isLive, isSupervisorLive, repoLabel, useHub } from "../hub";
import { Link, pathOf } from "../router";
import { Ago, Empty, ErrorText, StatusBadge, useAction } from "../ui";
import type {
  ClientInfo,
  HubDrainEntry,
  HubRepoInfo,
  LeaseInfo,
  RepoState,
  SupervisorInfo,
  WorkerCapabilities,
} from "../types";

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

/** The anchor id of one hub repository's panel; RepoPage links to it. */
export const hubRepoAnchor = (hubRepoId: string) => `hub-${hubRepoId}`;

function Capabilities({ caps }: { caps: WorkerCapabilities | null | undefined }) {
  if (!caps) return <span className="muted small">capabilities unknown</span>;
  const groups: [string, string[]][] = [
    ["harness", caps.harnesses ?? []],
    ["provider", caps.providers ?? []],
    ["model", caps.models ?? []],
    ["platform", [caps.os, caps.arch].filter(Boolean).join("/") ? [[caps.os, caps.arch].filter(Boolean).join("/")] : []],
    ["tag", caps.tags ?? []],
  ];
  return (
    <ul className="chips">
      {groups.flatMap(([kind, values]) => values.map((v) => <li key={`${kind}:${v}`} title={kind}>{v}</li>))}
    </ul>
  );
}

/** Worker-mode loops attached for one hub repository, with free slots. */
export function WorkerList({ workers }: { workers: ClientInfo[] }) {
  if (workers.length === 0) return <Empty>No worker is attached.</Empty>;
  return (
    <table>
      <thead>
        <tr>
          <th>Worker</th>
          <th>Slots</th>
          <th>Capabilities</th>
        </tr>
      </thead>
      <tbody>
        {workers.map((w) => (
          <tr key={w.clientId}>
            <td>
              <Link to={pathOf("repos", w.clientId)}>{w.host || w.clientId}</Link>
              <StatusBadge client={w} />
            </td>
            <td>
              {w.freeSlots ?? 0} free
              {w.capabilities?.maxSlots ? ` / ${w.capabilities.maxSlots}` : ""} · {w.activeLeases ?? 0} leased
            </td>
            <td>
              <Capabilities caps={w.capabilities} />
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

function LeaseRow({ lease, onAborted }: { lease: LeaseInfo; onAborted: () => void }) {
  const [confirming, setConfirming] = useState(false);
  const { busy, error, run } = useAction();
  return (
    <tr>
      <td className="mono">{lease.beadId}</td>
      <td>
        {lease.state} <span className="muted small">#{lease.fencingToken}</span>
      </td>
      <td>{lease.workerClientId}</td>
      <td>
        <Ago iso={lease.claimedAt} />
      </td>
      <td className="actions">
        {confirming ? (
          <>
            <button
              type="button"
              disabled={busy}
              onClick={() =>
                void run(async () => {
                  await api.abortLease(lease.leaseId);
                  onAborted();
                })
              }
            >
              Confirm abort
            </button>
            <button type="button" onClick={() => setConfirming(false)}>
              Cancel
            </button>
          </>
        ) : (
          <button type="button" onClick={() => setConfirming(true)}>
            Abort
          </button>
        )}
        <ErrorText error={error} />
      </td>
    </tr>
  );
}

function DrainRow({ drain, onRemoved }: { drain: HubDrainEntry; onRemoved: () => void }) {
  const { busy, error, run } = useAction();
  const p = drain.progress;
  return (
    <tr>
      <td className="mono">{drain.beadId}</td>
      <td>{drain.kind}</td>
      <td>{p ? `${p.closed}/${p.total} closed · ${p.workable} workable` : <span className="muted">no tracker read</span>}</td>
      <td>{drain.closeout ? drain.closeout.stage : ""}</td>
      <td className="actions">
        <button
          type="button"
          disabled={busy}
          onClick={() =>
            void run(async () => {
              await api.removeHubDrain(drain.hubRepoId, drain.beadId);
              onRemoved();
            })
          }
        >
          Remove
        </button>
        <ErrorText error={error} />
      </td>
    </tr>
  );
}

function AddDrain({ hubRepoId, onAdded }: { hubRepoId: string; onAdded: () => void }) {
  const [bead, setBead] = useState("");
  const { busy, error, run } = useAction();
  const submit = (e: FormEvent) => {
    e.preventDefault();
    void run(async () => {
      await api.addHubDrain(hubRepoId, bead.trim());
      setBead("");
      onAdded();
    });
  };
  return (
    <form onSubmit={submit}>
      <div className="row">
        <input value={bead} onChange={(e) => setBead(e.target.value)} placeholder="epic or bead id" aria-label={`Drain bead for ${hubRepoId}`} />
        <button type="submit" disabled={busy || !bead.trim()}>
          Add drain
        </button>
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
  reload,
}: {
  repo: HubRepoInfo;
  drains: HubDrainEntry[];
  leases: LeaseInfo[];
  workers: ClientInfo[];
  reload: () => void;
}) {
  return (
    <article className="card hub-repo" id={hubRepoAnchor(repo.hubRepoId)}>
      <header>
        <span className="repo-name">{repo.hubRepoId}</span>
        {repo.tracker &&
          (repo.tracker.ok ? (
            <span className="badge live">tracker ok</span>
          ) : (
            <span className="badge failed" title={repo.tracker.error}>
              tracker down
            </span>
          ))}
      </header>
      <p className="muted small">
        Dolt {repo.doltHost}:{repo.doltPort}/{repo.doltDatabase}
        {repo.configOverride ? " · pinned by repos config" : ""}
      </p>
      <h3>Shared drains</h3>
      {drains.length === 0 ? (
        <Empty>No shared drain: nothing is dispatched for this repository.</Empty>
      ) : (
        <table>
          <thead>
            <tr>
              <th>Bead</th>
              <th>Kind</th>
              <th>Progress</th>
              <th>Closeout</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {drains.map((d) => (
              <DrainRow key={d.beadId} drain={d} onRemoved={reload} />
            ))}
          </tbody>
        </table>
      )}
      <AddDrain hubRepoId={repo.hubRepoId} onAdded={reload} />
      <h3>Leases</h3>
      {leases.length === 0 ? (
        <Empty>No bead is leased.</Empty>
      ) : (
        <table>
          <thead>
            <tr>
              <th>Bead</th>
              <th>State</th>
              <th>Worker</th>
              <th>Claimed</th>
              <th />
            </tr>
          </thead>
          <tbody>
            {leases.map((l) => (
              <LeaseRow key={l.leaseId} lease={l} onAborted={reload} />
            ))}
          </tbody>
        </table>
      )}
      <h3>Workers</h3>
      <WorkerList workers={workers} />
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
  const load = useCallback(async () => {
    try {
      const [{ repos }, { leases }] = await Promise.all([api.hubRepos(), api.leases()]);
      const lists = await Promise.all((repos ?? []).map((r) => api.hubDrains(r.hubRepoId)));
      const drains: Record<string, HubDrainEntry[]> = {};
      (repos ?? []).forEach((r, i) => (drains[r.hubRepoId] = lists[i].drains ?? []));
      setShared({ repos: repos ?? [], drains, leases: leases ?? [] });
      setError("");
    } catch (err) {
      setError(errorText(err));
    }
  }, []);
  useEffect(() => {
    void load();
  }, [load, sharedVersion]);
  useEffect(() => {
    // RepoPage links to /#hub-<id>: scroll to the panel once it exists.
    if (shared && window.location.hash) document.getElementById(decodeURIComponent(window.location.hash.slice(1)))?.scrollIntoView?.();
  }, [shared]);
  if (error) return <ErrorText error={`Shared repositories: ${error}`} />;
  if (!shared || shared.repos.length === 0) return null;
  return (
    <section className="shared-section">
      <h2>Shared repositories</h2>
      {shared.repos.map((r) => (
        <SharedRepoPanel
          key={r.hubRepoId}
          repo={r}
          drains={shared.drains[r.hubRepoId] ?? []}
          leases={shared.leases.filter((l) => l.hubRepoId === r.hubRepoId)}
          workers={clients.filter((c) => c.mode === "worker" && c.hubRepoId === r.hubRepoId)}
          reload={() => void load()}
        />
      ))}
    </section>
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
      <SharedRepos />
      {clients.length === 0 ? (
        <Empty>No lotan loops are registered with this hub.</Empty>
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
