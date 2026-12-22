// One repository (client): a compact header with its metadata, the stale
// banner (with Forget), the release-train panel, and the route-backed section
// tabs with count badges. A hub-managed repository's one GET /release-train
// feeds the panel, the Dependencies tab and its badge; a worker-mode client's
// one GET /drains (the hub's shared drains) feeds the Closed & drains tab and
// its badge.
import { Network, TriangleAlert } from "lucide-react";
import { useCallback, useEffect, useId, useRef, useState } from "react";
import { api } from "../api";
import { isLive, repoLabel, useHub } from "../hub";
import { Link, navigate, pathOf } from "../router";
import { Ago, Button, cx, ErrorText, LoadError, useAction, useLoad } from "../ui";
import { ForgetClient, hubRepoAnchor } from "./Overview";
import { activeHubDrains, drainNeedsPerson, hubDrainNeedsPerson, useHubDrains } from "./SharedDrains";
import { ActiveWork } from "./ActiveWork";
import { Backlog } from "./Backlog";
import { Benchmarks } from "./Benchmarks";
import { ClosedDrains } from "./ClosedDrains";
import { Dependencies, PRRow } from "./Dependencies";
import { Questions } from "./Questions";
import type { ClientInfo, ReleaseTrainHoldsRequest, ReleaseTrainView, RepoState } from "../types";

export const REPO_TABS = [
  ["", "Active work"],
  ["drains", "Closed & drains"],
  ["backlog", "Backlog"],
  ["questions", "Questions & research"],
  ["benchmarks", "Benchmarks"],
  ["dependencies", "Dependencies"],
] as const;

export type RepoTab = (typeof REPO_TABS)[number][0];

/** The one GET /release-train a repository page shares, re-fetched on events. */
export function useReleaseTrain(hubRepoId: string) {
  const { releaseTrainVersion, reconnectVersion } = useHub();
  const [train, setTrain] = useState<ReleaseTrainView | null>(null);
  // A newer load (event, Retry, action) or unmounting aborts the one in flight.
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        setTrain(await api.releaseTrain(hubRepoId, signal));
      },
      [hubRepoId],
    ),
  );
  useEffect(() => {
    if (hubRepoId) void reload();
  }, [hubRepoId, reload, releaseTrainVersion, reconnectVersion]);
  return { train, setTrain, error, loading, reload };
}

/**
 * The release train of a hub-managed repository: patch-only by default (only
 * patch-safe changes and patch/minor releases merge) or capability mode, the
 * separate emergency deploy and release holds, and the held pull requests a
 * person decides on (Update branch, or a confirmed one-off Merge). State lives
 * on lotan-server, so controls stay enabled whenever connected to the hub even
 * if a worker loop is stale; open and holds are human-only on the server, and
 * a refusal is shown as the action's error.
 */
export function ReleaseTrainPanel({
  hubRepoId,
  train,
  loadError,
  loading,
  onRetry,
  onRefresh,
  onChange,
}: {
  hubRepoId: string;
  train: ReleaseTrainView | null;
  loadError: string;
  loading: boolean;
  onRetry: () => void;
  onRefresh: () => Promise<void> | void;
  /** Applies a mutation's reply (mode and holds) before the refresh lands. */
  onChange: (next: ReleaseTrainView) => void;
}) {
  const { connected } = useHub();
  const [reason, setReason] = useState("");
  const { busy, error, run } = useAction();
  const headingId = useId();
  const heldId = useId();

  if (!train) {
    return loadError ? (
      <section aria-label="Release train" className="mb-4 rounded-lg border border-line bg-panel p-4 text-sm">
        <LoadError error={`Release train: ${loadError}`} what="release train" onRetry={onRetry} busy={loading} />
      </section>
    ) : null;
  }
  const patchOnly = train.mode === "patch-only";
  // The mutations answer mode and holds only: keep the listed pull requests until the refresh.
  const apply = (next: ReleaseTrainView) =>
    onChange({ ...next, heldPrs: train.heldPrs, dependencyPrs: train.dependencyPrs, prsError: train.prsError });
  const setHolds = (req: ReleaseTrainHoldsRequest) =>
    void run(async () => {
      apply(await api.setReleaseTrainHolds(hubRepoId, { ...req, ...(reason.trim() ? { reason: reason.trim() } : {}) }));
      await onRefresh();
    });
  const enterCapabilityMode = () =>
    void run(async () => {
      apply(await api.openReleaseTrain(hubRepoId, reason.trim()));
      await onRefresh();
    });
  const held = train.heldPrs ?? [];
  return (
    <section aria-labelledby={headingId} className="mb-4 rounded-lg border border-line bg-panel p-4">
      <div className="mb-2 flex flex-wrap items-center justify-between gap-2">
        <h2 id={headingId} className="m-0 flex flex-wrap items-center gap-2 text-sm font-semibold">
          Release train
          <span
            title={train.mode}
            className={cx(
              "inline-flex items-center rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold",
              patchOnly ? "border-line bg-neutral-tint text-muted" : "border-accent/35 bg-accent-tint text-accent",
            )}
          >
            {patchOnly ? "Patch-only (default)" : "Capability mode"}
          </span>
        </h2>
        <p className="m-0 text-xs text-muted">
          {train.lastMajorTag && (
            <>
              last major <span className="font-mono text-fg">{train.lastMajorTag}</span>
            </>
          )}
          {train.updatedBy && (
            <>
              {train.lastMajorTag ? " · " : ""}updated by {train.updatedBy} <Ago iso={train.updatedAt} />
            </>
          )}
        </p>
      </div>
      <p className="m-0 mb-3 text-xs text-muted">
        {patchOnly
          ? "Only patch-safe changes and patch or minor releases merge on their own; capability changes and major releases wait for a person."
          : "Capability changes merge on their own until the next .0 release returns the repository to patch-only."}
      </p>
      <div className="flex flex-wrap items-center gap-3">
        <label className="inline-flex min-h-6 cursor-pointer items-center gap-1.5 text-sm">
          <input
            type="checkbox"
            className="size-4 cursor-pointer accent-[var(--accent)]"
            checked={train.deployHold}
            disabled={!connected || busy}
            onChange={(e) => setHolds({ deployHold: e.target.checked })}
          />
          Deploy hold
        </label>
        <label className="inline-flex min-h-6 cursor-pointer items-center gap-1.5 text-sm">
          <input
            type="checkbox"
            className="size-4 cursor-pointer accent-[var(--accent)]"
            checked={train.releaseHold}
            disabled={!connected || busy}
            onChange={(e) => setHolds({ releaseHold: e.target.checked })}
          />
          Release hold
        </label>
        <input
          aria-label="Reason for the next change"
          placeholder="reason (optional)"
          value={reason}
          onChange={(e) => setReason(e.target.value)}
          disabled={!connected}
          className="h-8 min-w-[12rem] flex-1 rounded-md border border-line-strong bg-inset px-2.5 text-sm text-fg placeholder:text-subtle disabled:opacity-60"
        />
        {patchOnly ? (
          <Button size="sm" disabled={!connected || busy} onClick={enterCapabilityMode}>
            Enter capability mode
          </Button>
        ) : (
          <Button size="sm" disabled={!connected || busy} onClick={() => setHolds({ patchOnly: true })}>
            Return to patch-only
          </Button>
        )}
      </div>
      {train.holdReason && (
        <p className="m-0 mt-2 text-xs text-muted">
          Hold reason: <span className="text-fg">{train.holdReason}</span>
        </p>
      )}
      <ErrorText error={error} />
      {train.prsError && (
        <p className="m-0 mt-2 text-xs break-words text-muted">Pull requests unavailable: {train.prsError}</p>
      )}
      <LoadError error={loadError} what="release train" onRetry={onRetry} busy={loading} className="mt-2" />
      {held.length > 0 && (
        <div className="-mx-4 mt-3 -mb-4 border-t border-warn/45">
          <h3 id={heldId} className="m-0 flex items-center gap-2 px-4 pt-3 text-[0.8125rem] font-semibold">
            Held for a person
            <span className="rounded-full bg-warn-tint px-1.5 text-[0.6875rem] font-semibold text-warn tabular-nums">
              {held.length}
            </span>
          </h3>
          <ul aria-labelledby={heldId} className="m-0 list-none divide-y divide-line p-0">
            {held.map((pr) => (
              <PRRow key={pr.number} hubRepoId={hubRepoId} pr={pr} train={train} onRefresh={onRefresh} variant="held" />
            ))}
          </ul>
        </div>
      )}
    </section>
  );
}

/** Active drains, and whether one of them waits on a person (wedged or release-failed). */
interface DrainTally {
  n: number;
  hot: boolean;
}

const drainsBadge = ({ n, hot }: DrainTally) => ({
  n,
  hot,
  label: hot ? "active drains, attention needed" : "active drains",
});

/**
 * The count a tab carries, and whether it wants a person. sharedDrains is a
 * worker-mode client's active shared drains (null until loaded), counted
 * instead of its local journal's stale drain list.
 */
function tabCount(
  key: RepoTab,
  state: RepoState | undefined,
  train: ReleaseTrainView | null,
  sharedDrains: DrainTally | null | undefined,
): { n: number; hot: boolean; label: string } | null {
  const fleet = state?.board?.fleet;
  switch (key) {
    case "":
      return { n: fleet?.attention.length ?? 0, hot: true, label: "need attention" };
    case "drains": {
      if (sharedDrains !== undefined) return sharedDrains === null ? null : drainsBadge(sharedDrains);
      const active = (state?.board?.drains ?? []).filter((d) => !d.done || d.closeout);
      return drainsBadge({ n: active.length, hot: active.some(drainNeedsPerson) });
    }
    case "questions":
      return { n: (fleet?.questions.length ?? 0) + (fleet?.researchApprovals.length ?? 0), hot: true, label: "waiting" };
    case "dependencies":
      return { n: train?.dependencyPrs?.length ?? 0, hot: false, label: "pending dependency updates" };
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
  const { clients, hub } = useHub();
  const client = clients.find((c) => c.clientId === clientId);
  if (!client) {
    return (
      <p className="m-0 text-muted">{hub ? "This client is not registered with the hub." : "Connecting…"}</p>
    );
  }
  // Keyed by the hub repository so one repository's release train never shows on another's page.
  return <RepoView key={client.hubRepoId ?? ""} client={client} clientId={clientId} tab={tab} />;
}

function RepoView({ client, clientId, tab }: { client: ClientInfo; clientId: string; tab: RepoTab }) {
  const { clients, states } = useHub();
  const navRef = useRef<HTMLElement>(null);
  const hubRepoId = client.hubRepoId ?? "";
  const rt = useReleaseTrain(hubRepoId);
  const standalone = client.mode !== "worker";
  // A worker-mode client's drains are the hub's shared drains for its repository.
  const sharedRepoId = standalone ? "" : hubRepoId;
  const shared = useHubDrains(sharedRepoId);
  const sharedTally: DrainTally | null | undefined = sharedRepoId
    ? shared.drains
      ? { n: activeHubDrains(shared.drains), hot: shared.drains.some(hubDrainNeedsPerson) }
      : null
    : undefined;
  const sharedCount = sharedTally?.n;
  const depCount = rt.train?.dependencyPrs?.length ?? 0;
  useEffect(() => {
    // On a narrow screen the tab strip scrolls: keep the current tab (and its badge) in view.
    // Scroll only the strip; scrollIntoView would also scroll the page and hide the heading.
    const nav = navRef.current;
    const current = nav?.querySelector('[aria-current="page"]');
    if (!nav || !current) return;
    const strip = nav.getBoundingClientRect();
    const item = current.getBoundingClientRect();
    if (item.left < strip.left) nav.scrollLeft -= strip.left - item.left;
    else if (item.right > strip.right) nav.scrollLeft += item.right - strip.right;
  }, [clientId, tab, depCount, sharedCount]);
  const retryTrain = () => void rt.reload();
  const live = isLive(client);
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
      {hubRepoId && (
        <ReleaseTrainPanel
          hubRepoId={hubRepoId}
          train={rt.train}
          loadError={rt.error}
          loading={rt.loading}
          onRetry={retryTrain}
          onRefresh={rt.reload}
          onChange={rt.setTrain}
        />
      )}
      <nav ref={navRef} aria-label="Repository sections" className="scrollbar-thin relative mb-4 overflow-x-auto border-b border-line">
        <ul className="m-0 flex min-w-max list-none gap-1 p-0">
          {REPO_TABS.map(([key, text]) => {
            const active = tab === key;
            const count = tabCount(key, state, rt.train, sharedTally);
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
      {tab === "drains" && (
        <ClosedDrains
          key={clientId}
          clientId={clientId}
          state={state}
          live={live}
          standalone={standalone}
          shared={sharedRepoId ? { hubRepoId: sharedRepoId, ...shared } : undefined}
        />
      )}
      {tab === "backlog" && <Backlog clientId={clientId} live={live} standalone={standalone} />}
      {tab === "questions" && <Questions key={clientId} clientId={clientId} state={state} live={live} />}
      {tab === "benchmarks" && <Benchmarks clientId={clientId} live={live} />}
      {tab === "dependencies" && (
        <Dependencies
          hubRepoId={hubRepoId}
          train={rt.train}
          loadError={rt.error}
          loading={rt.loading}
          onRetry={retryTrain}
          onRefresh={rt.reload}
        />
      )}
    </>
  );
}
