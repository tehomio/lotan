// One repository (client): a header and its tabs.
import { isLive, repoLabel, useHub } from "../hub";
import { Link, pathOf } from "../router";
import { hubRepoAnchor } from "./Overview";
import { Ago, Empty, StatusBadge } from "../ui";
import { ActiveWork } from "./ActiveWork";
import { Backlog } from "./Backlog";
import { Benchmarks } from "./Benchmarks";
import { ClosedDrains } from "./ClosedDrains";
import { Questions } from "./Questions";

export const REPO_TABS = [
  ["", "Active work"],
  ["drains", "Closed & drains"],
  ["backlog", "Backlog"],
  ["questions", "Questions & research"],
  ["benchmarks", "Benchmarks"],
] as const;

export type RepoTab = (typeof REPO_TABS)[number][0];

export function RepoPage({ clientId, tab }: { clientId: string; tab: RepoTab }) {
  const { clients, states, hub } = useHub();
  const client = clients.find((c) => c.clientId === clientId);
  if (!client) {
    return <Empty>{hub ? "This client is not registered with the hub." : "Connecting…"}</Empty>;
  }
  const live = isLive(client);
  const state = states[clientId];
  const questions = state?.board?.fleet?.questions.length ?? 0;
  return (
    <>
      <header className="repo-head">
        <h1 title={client.repoKey || clientId}>
          {repoLabel(client, clients)} <StatusBadge client={client} />
        </h1>
        <p className="muted small">
          {client.host} · {client.repoRoot} · {client.clientVersion} · seen <Ago iso={client.lastSeen} />
          {client.repoKey && (
            <>
              {" · "}
              <span className="mono">{client.repoKey}</span>
            </>
          )}
        </p>
      </header>
      {client.mode === "worker" && (
        <p className="small">
          Worker mode · {client.freeSlots ?? 0} free slot(s)
          {client.capabilities?.maxSlots ? ` of ${client.capabilities.maxSlots}` : ""} · {client.activeLeases ?? 0}{" "}
          active lease(s)
          {client.capabilities && (
            <span className="muted">
              {" · "}
              {[
                ...(client.capabilities.harnesses ?? []),
                [client.capabilities.os, client.capabilities.arch].filter(Boolean).join("/"),
                ...(client.capabilities.tags ?? []),
              ]
                .filter(Boolean)
                .join(", ")}
            </span>
          )}
          {client.hubRepoId && (
            <>
              {" · "}
              <Link to={`/#${hubRepoAnchor(client.hubRepoId)}`}>Shared drains &amp; leases for {client.hubRepoId}</Link>
            </>
          )}
        </p>
      )}
      {!live && (
        <p className="banner">This client is stale: showing its last state read-only; actions are disabled.</p>
      )}
      <nav className="tabs">
        {REPO_TABS.map(([key, label]) => (
          <Link
            key={key}
            to={key ? pathOf("repos", clientId, key) : pathOf("repos", clientId)}
            className={tab === key ? "active" : ""}
          >
            {label}
            {key === "questions" && questions > 0 && <span className="count">{questions}</span>}
          </Link>
        ))}
      </nav>
      {tab === "" && <ActiveWork clientId={clientId} state={state} live={live} />}
      {tab === "drains" && <ClosedDrains state={state} />}
      {tab === "backlog" && <Backlog clientId={clientId} live={live} />}
      {tab === "questions" && <Questions clientId={clientId} state={state} live={live} />}
      {tab === "benchmarks" && <Benchmarks clientId={clientId} live={live} />}
    </>
  );
}
