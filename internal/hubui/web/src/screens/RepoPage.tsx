// One repository (client): a compact header with its metadata, the stale
// banner (with Forget), and the route-backed section tabs with count badges.
import { Network, TriangleAlert } from "lucide-react";
import { useEffect, useRef } from "react";
import { isLive, repoLabel, useHub } from "../hub";
import { Link, navigate, pathOf } from "../router";
import { Ago, cx } from "../ui";
import { ForgetClient, hubRepoAnchor } from "./Overview";
import { ActiveWork } from "./ActiveWork";
import { Backlog } from "./Backlog";
import { Benchmarks } from "./Benchmarks";
import { ClosedDrains } from "./ClosedDrains";
import { Questions } from "./Questions";
import type { ClientInfo, RepoState } from "../types";

export const REPO_TABS = [
  ["", "Active work"],
  ["drains", "Closed & drains"],
  ["backlog", "Backlog"],
  ["questions", "Questions & research"],
  ["benchmarks", "Benchmarks"],
] as const;

export type RepoTab = (typeof REPO_TABS)[number][0];

/** The count a tab carries, and whether it wants a person. */
function tabCount(key: RepoTab, state: RepoState | undefined): { n: number; hot: boolean; label: string } | null {
  const fleet = state?.board?.fleet;
  switch (key) {
    case "":
      return { n: fleet?.attention.length ?? 0, hot: true, label: "need attention" };
    case "drains":
      return { n: (state?.board?.drains ?? []).filter((d) => !d.done || d.closeout).length, hot: false, label: "active drains" };
    case "questions":
      return { n: (fleet?.questions.length ?? 0) + (fleet?.researchApprovals.length ?? 0), hot: true, label: "waiting" };
    default:
      return null;
  }
}

function Meta({ client }: { client: ClientInfo }) {
  const caps = client.capabilities;
  return (
    <dl className="m-0 mt-1.5 flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted">
      {[
        ["Host", client.host],
        ["Root", client.repoRoot],
        ["Version", client.clientVersion],
      ].map(([k, v]) =>
        v ? (
          <div key={k} className="flex min-w-0 gap-1">
            <dt>{k}</dt>
            <dd className="m-0 min-w-0 break-all text-fg">{v}</dd>
          </div>
        ) : null,
      )}
      <div className="flex gap-1">
        <dt>Seen</dt>
        <dd className="m-0 text-fg">
          <Ago iso={client.lastSeen} />
        </dd>
      </div>
      {client.repoKey && (
        <div className="flex min-w-0 gap-1">
          <dt>Key</dt>
          <dd className="m-0 min-w-0 font-mono break-all text-fg">{client.repoKey}</dd>
        </div>
      )}
      {client.mode === "worker" && (
        <div className="flex min-w-0 gap-1">
          <dt>Slots</dt>
          <dd className="m-0 text-fg tabular-nums">
            {client.freeSlots ?? 0} free{caps?.maxSlots ? ` of ${caps.maxSlots}` : ""} · {client.activeLeases ?? 0} leased
          </dd>
        </div>
      )}
      {client.mode === "worker" && caps && (
        <div className="flex min-w-0 gap-1">
          <dt>Runs</dt>
          <dd className="m-0 min-w-0 text-fg">
            {[...(caps.harnesses ?? []), [caps.os, caps.arch].filter(Boolean).join("/"), ...(caps.tags ?? [])]
              .filter(Boolean)
              .join(", ")}
          </dd>
        </div>
      )}
    </dl>
  );
}

export function RepoPage({ clientId, tab }: { clientId: string; tab: RepoTab }) {
  const { clients, states, hub } = useHub();
  const navRef = useRef<HTMLElement>(null);
  useEffect(() => {
    // On a narrow screen the tab strip scrolls: keep the current tab in view.
    navRef.current?.querySelector('[aria-current="page"]')?.scrollIntoView?.({ block: "nearest", inline: "nearest" });
  }, [clientId, tab]);
  const client = clients.find((c) => c.clientId === clientId);
  if (!client) {
    return (
      <p className="m-0 text-muted">{hub ? "This client is not registered with the hub." : "Connecting…"}</p>
    );
  }
  const live = isLive(client);
  const standalone = client.mode !== "worker";
  const state = states[clientId];
  const label = repoLabel(client, clients);
  return (
    <>
      <header className="mb-4">
        <h1 title={client.repoKey || clientId} className="m-0 flex flex-wrap items-center gap-2">
          <span className="min-w-0 break-all">{label}</span>
          <span
            className={cx(
              "inline-flex items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold",
              live ? "border-ok/35 bg-ok-tint text-ok" : "border-line bg-neutral-tint text-muted",
            )}
          >
            <span aria-hidden="true" className={cx("size-1.5 rounded-full", live ? "bg-ok" : "border border-current")} />
            {live ? "live" : "stale"}
          </span>
          {!standalone && (
            <span className="inline-flex items-center rounded-full border border-accent/35 bg-accent-tint px-2 text-[0.6875rem] leading-[1.125rem] font-semibold text-accent">
              worker
            </span>
          )}
        </h1>
        <Meta client={client} />
        {!standalone && client.hubRepoId && (
          <p className="m-0 mt-2 text-[0.8125rem]">
            <Link to={`/#${hubRepoAnchor(client.hubRepoId)}`} className="inline-flex items-center gap-1.5">
              <Network aria-hidden="true" className="size-3.5" />
              Shared drains &amp; leases for {client.hubRepoId}
            </Link>
          </p>
        )}
      </header>
      {!live && (
        <div
          role="status"
          className="mb-4 flex flex-wrap items-center gap-x-3 gap-y-2 rounded-lg border border-warn/45 bg-warn-tint px-3 py-2 text-[0.8125rem]"
        >
          <TriangleAlert aria-hidden="true" className="size-4 shrink-0 text-warn" />
          <p className="m-0 min-w-0 flex-1 text-warn">
            This client is stale: showing its last state read-only; actions are disabled.
          </p>
          <ForgetClient client={client} label={label} onForgotten={() => navigate("/")} />
        </div>
      )}
      <nav ref={navRef} aria-label="Repository sections" className="scrollbar-thin relative mb-4 overflow-x-auto border-b border-line">
        <ul className="m-0 flex min-w-max list-none gap-1 p-0">
          {REPO_TABS.map(([key, text]) => {
            const active = tab === key;
            const count = tabCount(key, state);
            return (
              <li key={key}>
                <Link
                  to={key ? pathOf("repos", clientId, key) : pathOf("repos", clientId)}
                  aria-current={active ? "page" : undefined}
                  className={cx(
                    "relative -mb-px flex h-10 items-center gap-1.5 border-b-2 px-3 text-sm font-medium whitespace-nowrap no-underline hover:no-underline",
                    active ? "border-accent text-fg" : "border-transparent text-muted hover:text-fg",
                  )}
                >
                  {text}
                  {count && count.n > 0 && (
                    <span
                      className={cx(
                        "rounded-full px-1.5 text-[0.6875rem] font-semibold tabular-nums",
                        count.hot ? "bg-warn-tint text-warn" : "bg-neutral-tint text-fg",
                      )}
                    >
                      {count.n}
                      <span className="sr-only"> {count.label}</span>
                    </span>
                  )}
                </Link>
              </li>
            );
          })}
        </ul>
      </nav>
      {tab === "" && <ActiveWork clientId={clientId} state={state} live={live} standalone={standalone} />}
      {tab === "drains" && <ClosedDrains key={clientId} clientId={clientId} state={state} live={live} standalone={standalone} />}
      {tab === "backlog" && <Backlog clientId={clientId} live={live} standalone={standalone} />}
      {tab === "questions" && <Questions key={clientId} clientId={clientId} state={state} live={live} />}
      {tab === "benchmarks" && <Benchmarks clientId={clientId} live={live} />}
    </>
  );
}
