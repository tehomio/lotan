// Global Terminals: every client's machines and terminals, with start, kill,
// remove and attach. A stale client is listed read-only.
import { useCallback, useEffect, useState, type FormEvent } from "react";
import { api, errorText } from "../api";
import { isLive, repoLabel, useHub } from "../hub";
import { Link, pathOf } from "../router";
import { Empty, ErrorText, StatusBadge, useAction } from "../ui";
import { TerminalView } from "../TerminalView";
import type { ClientInfo, TerminalList } from "../types";

function StartForm({ client, list, onStarted }: {
  client: ClientInfo;
  list: TerminalList;
  onStarted: () => void;
}) {
  const reachable = list.machines.filter((m) => m.reachable);
  const [machine, setMachine] = useState("");
  const [cwd, setCwd] = useState("");
  const [name, setName] = useState("");
  const { busy, error, run } = useAction();
  const chosen = machine || reachable.find((m) => m.local)?.id || reachable[0]?.id || "";

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (await run(() => api.startTerminal(client.clientId, chosen, cwd.trim(), name.trim()))) {
      setName("");
      onStarted();
    }
  };
  return (
    <form className="row" onSubmit={submit}>
      <select aria-label="Machine" value={chosen} onChange={(e) => setMachine(e.target.value)}>
        {reachable.map((m) => (
          <option key={m.id} value={m.id}>
            {m.name || m.id}
            {m.local ? " (local)" : ""}
          </option>
        ))}
      </select>
      <input placeholder="working directory" value={cwd} onChange={(e) => setCwd(e.target.value)} />
      <input placeholder="name" value={name} onChange={(e) => setName(e.target.value)} />
      <button type="submit" disabled={busy || chosen === ""}>
        Start terminal
      </button>
      <ErrorText error={error} />
    </form>
  );
}

function ClientTerminals({ client, label, version }: { client: ClientInfo; label: string; version: number }) {
  const live = isLive(client);
  const [list, setList] = useState<TerminalList | null>(null);
  const [loadError, setLoadError] = useState("");
  const { busy, error, run } = useAction();

  const load = useCallback(() => {
    api
      .terminals(client.clientId)
      .then((l) => {
        setList(l);
        setLoadError("");
      })
      .catch((err) => setLoadError(errorText(err)));
  }, [client.clientId]);

  useEffect(() => {
    if (live) load();
  }, [live, load, version]);

  return (
    <section className="card">
      <h2 title={client.repoKey || client.clientId}>
        {label} <span className="muted small">{client.host}</span> <StatusBadge client={client} />
      </h2>
      {!live ? (
        <Empty>The client is stale: terminals are read-only until it reconnects.</Empty>
      ) : loadError ? (
        <ErrorText error={loadError} />
      ) : !list ? (
        <Empty>Loading…</Empty>
      ) : (
        <>
          {list.terminals.length === 0 ? (
            <Empty>No terminals.</Empty>
          ) : (
            <table>
              <thead>
                <tr>
                  <th>Terminal</th>
                  <th>Machine</th>
                  <th>State</th>
                  <th>Bead / fleet</th>
                  <th>Cwd</th>
                  <th />
                </tr>
              </thead>
              <tbody>
                {list.terminals.map((t) => (
                  <tr key={`${t.machine}/${t.id}`}>
                    <td>
                      {t.name || t.id}
                      <div className="mono small muted">{t.id}</div>
                    </td>
                    <td>{t.machine}</td>
                    <td>{t.state}</td>
                    <td className="mono small">{[t.bead, t.fleet].filter(Boolean).join(" · ")}</td>
                    <td className="mono small">{t.cwd}</td>
                    <td className="actions">
                      <Link className="button" to={pathOf("terminals", client.clientId, t.machine, t.id)}>
                        Attach
                      </Link>
                      <button
                        type="button"
                        disabled={busy}
                        onClick={() => void run(() => api.killTerminal(client.clientId, t.machine, t.id)).then(load)}
                      >
                        Kill
                      </button>
                      <button
                        type="button"
                        disabled={busy}
                        onClick={() => {
                          if (window.confirm(`Remove terminal ${t.name || t.id}?`)) {
                            void run(() => api.removeTerminal(client.clientId, t.machine, t.id)).then(load);
                          }
                        }}
                      >
                        Remove
                      </button>
                    </td>
                  </tr>
                ))}
              </tbody>
            </table>
          )}
          <ErrorText error={error} />
          <StartForm client={client} list={list} onStarted={load} />
        </>
      )}
    </section>
  );
}

export function Terminals() {
  const { clients, terminalsVersion } = useHub();
  return (
    <>
      <h1>Terminals</h1>
      {clients.length === 0 ? (
        <Empty>No shachar loops are registered with this hub.</Empty>
      ) : (
        clients.map((c) => (
          <ClientTerminals
            key={c.clientId}
            client={c}
            label={repoLabel(c, clients)}
            version={terminalsVersion[c.clientId] ?? 0}
          />
        ))
      )}
    </>
  );
}

export function AttachScreen({ clientId, machine, terminal }: {
  clientId: string;
  machine: string;
  terminal: string;
}) {
  const { clients, hub } = useHub();
  const client = clients.find((c) => c.clientId === clientId);
  if (!client) return <Empty>{hub ? "This client is not registered with the hub." : "Connecting…"}</Empty>;
  return (
    <>
      <h1 title={client.repoKey || clientId}>
        <Link to="/terminals">Terminals</Link> / {repoLabel(client, clients)}
      </h1>
      <TerminalView clientId={clientId} machine={machine} terminal={terminal} readOnly={!isLive(client)} />
    </>
  );
}
