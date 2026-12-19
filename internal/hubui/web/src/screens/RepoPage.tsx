// One repository (client): a header and its tabs.
import { useCallback, useEffect, useRef, useState } from "react";
import { api, errorText } from "../api";
import { isLive, repoLabel, useHub } from "../hub";
import { Link, pathOf } from "../router";
import { hubRepoAnchor } from "./Overview";
import { Ago, Empty, ErrorText, Section, StatusBadge, useAction } from "../ui";
import type { ReleaseTrainHoldsRequest, ReleaseTrainView, ServerApproval } from "../types";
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

/**
 * The release train of a hub-managed repository: patch-only vs
 * accepting-capabilities, the deploy/release holds and, while a .0 release
 * waits on a person, the one-click capability-window prompt. Refreshed on the
 * hub's release-train and approvals events. Open and holds are human-only on
 * the server; a refusal is shown as the action's error.
 */
export function ReleaseTrainPanel({ hubRepoId, live }: { hubRepoId: string; live: boolean }) {
  const { releaseTrainVersion, approvalsVersion } = useHub();
  const [train, setTrain] = useState<ReleaseTrainView | null>(null);
  const [pending, setPending] = useState<ServerApproval[]>([]);
  const [loadError, setLoadError] = useState("");
  const [reason, setReason] = useState("");
  const { busy, error, run } = useAction();
  const latest = useRef(0);
  const load = useCallback(async () => {
    const id = ++latest.current;
    try {
      const [rt, approvals] = await Promise.all([
        api.releaseTrain(hubRepoId),
        api.approvals({ hubRepoId, status: "pending", kind: "release-train" }),
      ]);
      if (id !== latest.current) return;
      setTrain(rt);
      setPending(approvals.approvals ?? []);
      setLoadError("");
    } catch (err) {
      if (id === latest.current) setLoadError(errorText(err));
    }
  }, [hubRepoId]);
  useEffect(() => {
    void load();
    return () => {
      latest.current++; // ignore responses that land after a refresh, a repo change or unmount
    };
  }, [load, releaseTrainVersion, approvalsVersion]);

  if (!train) return loadError ? <ErrorText error={`Release train: ${loadError}`} /> : null;
  const patchOnly = train.mode === "patch-only";
  const prompt = patchOnly && (pending.length > 0 || train.promptApprovalId !== "");
  const setHolds = (req: ReleaseTrainHoldsRequest) =>
    void run(async () => {
      setTrain(await api.setReleaseTrainHolds(hubRepoId, { ...req, ...(reason.trim() ? { reason: reason.trim() } : {}) }));
    });
  const openWindow = () =>
    void run(async () => {
      setTrain(await api.openReleaseTrain(hubRepoId, reason.trim()));
      await load();
    });
  return (
    <Section title="Release train">
      <p className="small">
        <span className={`badge ${patchOnly ? "stale" : "live"}`} title={train.mode}>
          {patchOnly ? "patch-only" : "accepting capabilities"}
        </span>
        {train.lastMajorTag && (
          <>
            {" last major "}
            <span className="mono">{train.lastMajorTag}</span>
          </>
        )}
        {train.updatedBy && (
          <span className="muted">
            {" · updated by "}
            {train.updatedBy} <Ago iso={train.updatedAt} />
          </span>
        )}
      </p>
      {prompt && (
        <div className="banner release-prompt" role="alert">
          <p>
            {pending[0]?.summary || "A .0 release is waiting for the capability window."} Opening the window starts
            accepting capability pull requests.
          </p>
          <button type="button" disabled={!live || busy} onClick={openWindow}>
            Open capability window
          </button>
        </div>
      )}
      <div className="row">
        <label className="check">
          <input
            type="checkbox"
            checked={train.deployHold}
            disabled={!live || busy}
            onChange={(e) => setHolds({ deployHold: e.target.checked })}
          />{" "}
          Deploy hold
        </label>
        <label className="check">
          <input
            type="checkbox"
            checked={train.releaseHold}
            disabled={!live || busy}
            onChange={(e) => setHolds({ releaseHold: e.target.checked })}
          />{" "}
          Release hold
        </label>
        <input
          aria-label="Reason for the next change"
          placeholder="reason (optional)"
          value={reason}
          onChange={(e) => setReason(e.target.value)}
          disabled={!live}
        />
        {!patchOnly && (
          <button type="button" disabled={!live || busy} onClick={() => setHolds({ patchOnly: true })}>
            Enter patch-only
          </button>
        )}
        {patchOnly && !prompt && (
          <button type="button" disabled={!live || busy} onClick={openWindow}>
            Open capability window
          </button>
        )}
      </div>
      {train.holdReason && (
        <p className="muted small">
          Hold reason: <span>{train.holdReason}</span>
        </p>
      )}
      {(train.heldPrs ?? []).length > 0 && (
        <p className="muted small">
          Held pull requests:{" "}
          {(train.heldPrs ?? []).map((pr) => `#${pr.number} ${pr.title}${pr.blockedReason ? ` (${pr.blockedReason})` : ""}`).join(", ")}
        </p>
      )}
      {train.prsError && <p className="muted small">Pull requests unavailable: {train.prsError}</p>}
      <ErrorText error={error || loadError} />
    </Section>
  );
}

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
      {client.hubRepoId && <ReleaseTrainPanel key={client.hubRepoId} hubRepoId={client.hubRepoId} live={live} />}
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
