// One repository (client): a compact header with its metadata, the stale
// banner (with Forget), the release-train panel, the blanket deploy
// authorization (grant, countdown, revoke), the Release Please pull
// requests the hub tracks, and the route-backed section tabs with count
// badges, Releases among them (the release pipeline's plan, RC qualification
// and promotion rings). A hub-managed repository's one GET /release-train feeds the panel,
// the Dependencies tab and its badge; a worker-mode client's one GET /drains
// (the hub's shared drains) feeds the Closed & drains tab and its badge. The
// read-only Defects tab and the Incidents tab (patrol checks, incidents and
// their operator actions) load their own data only while open.
import { Bot, ExternalLink, Network, Radar, TriangleAlert, User } from "lucide-react";
import { useCallback, useEffect, useId, useRef, useState, type ReactNode } from "react";
import { api, ApiError } from "../api";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { clientRepoScope, isBuildClient, isLive, isWatcherRunner, repoLabel, useHub } from "../hub";
import { Link, navigate, pathOf } from "../router";
import { Ago, Button, cx, ErrorText, LoadError, useAction, useLoad } from "../ui";
import { DeployAuthPanel } from "../components/DeployAuthPanel";
import { ForgetClient, hubRepoAnchor } from "./Overview";
import { activeHubDrains, drainNeedsPerson, hubDrainNeedsPerson, useHubDrains } from "./SharedDrains";
import { ActiveWork } from "./ActiveWork";
import { Backlog } from "./Backlog";
import { Benchmarks } from "./Benchmarks";
import { ClosedDrains } from "./ClosedDrains";
import { Defects } from "./Defects";
import { Dependencies, Pill, PRRow, safePRUrl, type Tone } from "./Dependencies";
import { Incidents } from "./Incidents";
import { Questions } from "./Questions";
import { Releases } from "./Releases";
import { Security } from "./Security";
import { Velocity } from "./Velocity";
import type {
  ClientInfo,
  HubDeployAuthStatus,
  ReleaseOwnerView,
  ReleasePRState,
  ReleasePRView,
  ReleaseTrainHoldsRequest,
  ReleaseTrainView,
  RepoState,
} from "../types";

export const REPO_TABS = [
  ["", "Active work"],
  ["drains", "Closed & drains"],
  ["backlog", "Backlog"],
  ["questions", "Questions & research"],
  ["benchmarks", "Benchmarks"],
  ["dependencies", "Dependencies"],
  ["defects", "Defects"],
  ["incidents", "Incidents"],
  ["releases", "Releases"],
  ["velocity", "Velocity"],
  ["security", "Security"],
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
 * The blanket deploy authorization of a hub-managed repository, re-fetched on
 * deploy-auth and release-train events (deployAuthVersion), on reconnecting,
 * and whenever deployHold (the release train's, as this page last read it)
 * flips, so the blocked-by-hold callout follows a hold toggled right here. A
 * hub that predates the endpoint answers 404, which hides the panel.
 */
export function useDeployAuth(hubRepoId: string, deployHold?: boolean) {
  const { deployAuthVersion, reconnectVersion } = useHub();
  const [status, setStatus] = useState<HubDeployAuthStatus | null>(null);
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          setStatus(await api.deployAuth(hubRepoId, signal));
        } catch (err) {
          if (err instanceof ApiError && err.status === 404) {
            setStatus(null);
            return;
          }
          throw err;
        }
      },
      [hubRepoId],
    ),
  );
  useEffect(() => {
    if (hubRepoId) void reload();
  }, [hubRepoId, reload, deployAuthVersion, reconnectVersion]);
  // Only a flip of a known hold re-fetches: the release train's first load is not a change.
  const holdRef = useRef(deployHold);
  useEffect(() => {
    const prev = holdRef.current;
    holdRef.current = deployHold;
    if (hubRepoId && prev !== undefined && deployHold !== undefined && prev !== deployHold) void reload();
  }, [hubRepoId, reload, deployHold]);
  return { status, setStatus, error, loading, reload };
}

/**
 * The repository's current release owner (GET /release-owner), re-fetched on
 * release-train events and reconnects. A hub that predates the endpoint
 * answers 404, which leaves the owner row hidden.
 */
export function useReleaseOwner(hubRepoId: string) {
  const { releaseTrainVersion, reconnectVersion } = useHub();
  const [owner, setOwner] = useState<ReleaseOwnerView | null>(null);
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          setOwner(await api.releaseOwner(hubRepoId, signal));
        } catch (err) {
          if (err instanceof ApiError && err.status === 404) {
            setOwner(null);
            return;
          }
          throw err;
        }
      },
      [hubRepoId],
    ),
  );
  useEffect(() => {
    if (hubRepoId) void reload();
  }, [hubRepoId, reload, releaseTrainVersion, reconnectVersion]);
  return { owner, setOwner, error, loading, reload };
}

/**
 * Release ownership line inside ReleaseTrainPanel: names the current owner
 * (supervisor by default, or the admin who took over and since when) and
 * offers Take over and Return to supervisor behind confirmation dialogs.
 */
function ReleaseOwnerRow({
  hubRepoId,
  owner,
  loadError,
  loading,
  connected,
  onRetry,
  onRefresh,
  onChange,
}: {
  hubRepoId: string;
  owner: ReleaseOwnerView | null;
  loadError: string;
  loading: boolean;
  connected: boolean;
  onRetry?: () => void;
  onRefresh?: () => Promise<void> | void;
  onChange?: (next: ReleaseOwnerView) => void;
}) {
  if (!owner && !loadError) return null;
  const adminOwned = owner?.ownerRole === "admin";
  const showTakeOver = Boolean(owner && (!adminOwned || owner.ownerName !== "dashboard"));
  return (
    <div
      className={cx(
        "mt-3 rounded-md border bg-inset px-3 py-2.5",
        adminOwned ? "border-warn/45" : "border-line",
      )}
    >
      {owner && (
        <div className="flex flex-col gap-2.5 sm:flex-row sm:items-center sm:justify-between">
          <div className="min-w-0 flex-1">
            <p className="m-0 flex flex-wrap items-center gap-x-2 gap-y-1 text-xs text-muted">
              <span className="font-medium text-fg">Release owner</span>
              {adminOwned ? (
                <>
                  <Pill tone="warn">
                    <User aria-hidden="true" className="size-3" />
                    {owner.ownerName}
                  </Pill>
                  {owner.takenAt && (
                    <span>
                      since <Ago iso={owner.takenAt} />
                    </span>
                  )}
                  {owner.note && <span className="min-w-0 break-words text-fg">· {owner.note}</span>}
                </>
              ) : (
                <>
                  <Pill tone="neutral">
                    <Bot aria-hidden="true" className="size-3" />
                    Supervisor
                  </Pill>
                  <span>Automated release merges and deploys are active.</span>
                </>
              )}
            </p>
            {adminOwned && (owner.prs.length > 0 || owner.epics.length > 0) && (
              <p className="m-0 mt-1 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-muted">
                {owner.prs.length > 0 && (
                  <span>
                    PRs <span className="font-mono text-fg">{owner.prs.map((n) => `#${n}`).join(", ")}</span>
                  </span>
                )}
                {owner.epics.length > 0 && (
                  <span>
                    Epics <span className="font-mono text-fg">{owner.epics.join(", ")}</span>
                  </span>
                )}
              </p>
            )}
          </div>
          <div className="flex shrink-0 flex-wrap items-center gap-2">
            {showTakeOver && (
              <ConfirmDialog
                tone="primary"
                trigger={
                  <Button size="sm" variant="secondary" disabled={!connected}>
                    Take over
                  </Button>
                }
                title={`Take over release ownership for ${hubRepoId}?`}
                description={
                  adminOwned ? (
                    <>
                      Transfer release ownership for <span className="font-mono text-fg">{hubRepoId}</span> from{" "}
                      <strong className="text-fg">{owner.ownerName}</strong> to{" "}
                      <span className="font-mono text-fg">dashboard</span>. While an admin owns the release, the
                      supervisor is refused Release Please merges, deploys and covered PR or epic actions until
                      ownership is returned.
                    </>
                  ) : (
                    <>
                      The dashboard session (<span className="font-mono text-fg">dashboard</span>) will own releases for{" "}
                      <span className="font-mono text-fg">{hubRepoId}</span>. While an admin owns the release, the
                      supervisor is refused Release Please merges, deploys and covered PR or epic actions until
                      ownership is returned.
                    </>
                  )
                }
                reasonLabel="Note"
                confirmLabel="Take over"
                onConfirm={async (note) => {
                  try {
                    const next = await api.takeReleaseOwner(hubRepoId, {
                      ...(note ? { note } : {}),
                      expectedGeneration: owner.generation,
                    });
                    onChange?.(next);
                    await onRefresh?.();
                  } catch (err) {
                    if (err instanceof ApiError && err.status === 409 && err.code === "owner-changed") {
                      void onRefresh?.();
                    }
                    throw err;
                  }
                }}
              />
            )}
            {adminOwned && (
              <ConfirmDialog
                tone="primary"
                trigger={
                  <Button size="sm" variant="secondary" disabled={!connected}>
                    Return to supervisor
                  </Button>
                }
                title={`Return release ownership for ${hubRepoId} to supervisor?`}
                description={
                  <>
                    The supervisor will own releases for <span className="font-mono text-fg">{hubRepoId}</span> again
                    and resume automated Release Please merges, deploys and closeout work.
                    {owner.ownerName !== "dashboard" && (
                      <>
                        {" "}
                        Currently owned by <strong className="text-fg">{owner.ownerName}</strong>.
                      </>
                    )}
                  </>
                }
                confirmLabel="Return to supervisor"
                onConfirm={async () => {
                  const next = await api.returnReleaseOwner(hubRepoId);
                  onChange?.(next);
                  await onRefresh?.();
                }}
              />
            )}
          </div>
        </div>
      )}
      {loadError && onRetry && (
        <LoadError
          error={`Release owner: ${loadError}`}
          what="release owner"
          onRetry={onRetry}
          busy={loading}
          className={owner ? "mt-2" : undefined}
        />
      )}
    </div>
  );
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
  owner = null,
  ownerError = "",
  ownerLoading = false,
  onOwnerRetry,
  onOwnerRefresh,
  onOwnerChange,
}: {
  hubRepoId: string;
  train: ReleaseTrainView | null;
  loadError: string;
  loading: boolean;
  onRetry: () => void;
  onRefresh: () => Promise<void> | void;
  /** Applies a mutation's reply (mode and holds) before the refresh lands. */
  onChange: (next: ReleaseTrainView) => void;
  owner?: ReleaseOwnerView | null;
  ownerError?: string;
  ownerLoading?: boolean;
  onOwnerRetry?: () => void;
  onOwnerRefresh?: () => Promise<void> | void;
  onOwnerChange?: (next: ReleaseOwnerView) => void;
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
      <ReleaseOwnerRow
        hubRepoId={hubRepoId}
        owner={owner}
        loadError={ownerError}
        loading={ownerLoading}
        connected={connected}
        onRetry={onOwnerRetry}
        onRefresh={onOwnerRefresh}
        onChange={onOwnerChange}
      />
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

const RELEASE_PR_STATES: Record<ReleasePRState, { label: string; tone: Tone }> = {
  discovered: { label: "Discovered", tone: "neutral" },
  syncing: { label: "Syncing branch", tone: "accent" },
  nudged: { label: "CI nudged", tone: "accent" },
  awaiting_ci: { label: "Awaiting CI", tone: "accent" },
  awaiting_approval: { label: "Awaiting approval", tone: "warn" },
  merging: { label: "Merging", tone: "accent" },
  verifying_release: { label: "Verifying release", tone: "accent" },
  released: { label: "Released", tone: "ok" },
  failed: { label: "Failed", tone: "danger" },
  held: { label: "Release hold", tone: "warn" },
};

/** Every lifecycle state but released: what is still in flight, or failed. */
export const ACTIVE_RELEASE_PR_STATES = (Object.keys(RELEASE_PR_STATES) as ReleasePRState[]).filter(
  (s) => s !== "released",
);

/** States after the hub merged the pull request: its CI and mergeability no longer apply. */
const MERGED_STATES = new Set<string>(["merging", "verifying_release", "released"]);

/** At most this many released pull requests are listed on a repository page, newest first. */
const RELEASED_SHOWN = 5;

/**
 * The tracked Release Please pull requests of one hub repository, or with
 * fleet every repository's active (not yet released) ones; re-fetched on
 * release-prs events and on reconnecting. A hub that predates the endpoint
 * answers 404, which reads as nothing tracked, so its panels stay hidden.
 */
export function useReleasePRs(hubRepoId: string, { fleet = false }: { fleet?: boolean } = {}) {
  const { releasePRsVersion, reconnectVersion } = useHub();
  const [prs, setPrs] = useState<ReleasePRView[] | null>(null);
  const enabled = fleet || hubRepoId !== "";
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!enabled) return;
        try {
          const list = await api.releasePRs(fleet ? { states: ACTIVE_RELEASE_PR_STATES } : { hubRepoId }, signal);
          setPrs(list.releasePrs ?? []);
        } catch (err) {
          if (err instanceof ApiError && err.status === 404) {
            setPrs([]);
            return;
          }
          throw err;
        }
      },
      [enabled, fleet, hubRepoId],
    ),
  );
  useEffect(() => {
    if (enabled) void reload();
  }, [enabled, reload, releasePRsVersion, reconnectVersion]);
  return { prs, error, loading, reload };
}

const RELEASE_BUMP_TONES: Record<string, Tone> = { major: "danger", minor: "warn", patch: "ok" };

/** A release's semver bump (patch, minor or major) as a toned pill. */
export function ReleaseBumpBadge({ kind }: { kind: string }) {
  const k = kind || "unknown";
  return (
    <Pill tone={RELEASE_BUMP_TONES[k] ?? "neutral"}>
      <span className="sr-only">Release bump: </span>
      {k}
    </Pill>
  );
}

const norm = (s: string | undefined) => (s ?? "").trim().toUpperCase();

function releaseCIBadge(ciState: string): { tone: Tone; text: string } {
  switch (norm(ciState)) {
    case "SUCCESS":
      return { tone: "ok", text: "CI passing" };
    case "FAILURE":
      return { tone: "danger", text: "CI failing" };
    case "PENDING":
      return { tone: "warn", text: "CI pending" };
    default:
      return { tone: "neutral", text: "CI unknown" };
  }
}

function releaseMergeBadge(pr: ReleasePRView): { tone: Tone; text: string } {
  const mergeable = norm(pr.mergeable);
  const status = norm(pr.mergeStateStatus);
  if (mergeable === "CONFLICTING" || status === "DIRTY") return { tone: "danger", text: "Merge conflict" };
  if (status === "BEHIND") return { tone: "neutral", text: `Behind ${pr.baseRef || "base"}` };
  if (status === "BLOCKED") return { tone: "warn", text: "Blocked by branch protection" };
  if (mergeable !== "MERGEABLE") return { tone: "neutral", text: "Mergeability unknown" };
  return { tone: "ok", text: "Mergeable" };
}

/** A link opening a safe http(s) URL in a new tab, or plain text when the URL is not safe. */
export function SafeLink({ url, className, children }: { url: string; className?: string; children: ReactNode }) {
  const href = safePRUrl(url);
  if (!href) return <span className={className}>{children}</span>;
  return (
    <a href={href} target="_blank" rel="noopener noreferrer" className={className}>
      {children}
      <ExternalLink aria-hidden="true" className="ml-1 inline size-3 align-baseline" />
      <span className="sr-only"> (opens in a new tab)</span>
    </a>
  );
}

/**
 * One tracked Release Please pull request: its link, lifecycle state, bump,
 * component and version, CI and mergeability while it is still open, the
 * release workflow run once merged, and the last error. showRepo names the
 * repository (the fleet-wide list).
 */
export function ReleasePRRow({ pr, showRepo = false }: { pr: ReleasePRView; showRepo?: boolean }) {
  const state = RELEASE_PR_STATES[pr.state as ReleasePRState] ?? { label: pr.state || "unknown", tone: "neutral" };
  const open = !MERGED_STATES.has(pr.state) && !pr.mergeSha;
  const ci = releaseCIBadge(pr.ciState);
  const merge = releaseMergeBadge(pr);
  return (
    <li className="flex min-w-0 flex-col gap-1.5 px-4 py-3">
      <SafeLink url={pr.url} className="min-w-0 text-sm font-medium break-words">
        <span className="font-mono text-muted">#{pr.prNumber}</span> {pr.title || `Release ${pr.version}`}
      </SafeLink>
      <div className="flex flex-wrap items-center gap-1.5">
        <Pill tone={state.tone}>
          <span className="sr-only">State: </span>
          {state.label}
        </Pill>
        <ReleaseBumpBadge kind={pr.bumpKind} />
        {open && <Pill tone={ci.tone}>{ci.text}</Pill>}
        {open && (
          <Pill tone={merge.tone}>
            <span className="sr-only">Branch: </span>
            {merge.text}
          </Pill>
        )}
      </div>
      <p className="m-0 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-muted">
        {showRepo && pr.hubRepoId && <span className="min-w-0 font-mono break-all text-fg">{pr.hubRepoId}</span>}
        {pr.component && (
          <span className="min-w-0 break-all">
            component <span className="font-mono text-fg">{pr.component}</span>
          </span>
        )}
        {pr.version && (
          <span>
            version <span className="font-mono text-fg">{pr.version}</span>
          </span>
        )}
        {pr.mergeSha && (
          <span>
            merged as <span className="font-mono text-fg">{pr.mergeSha.slice(0, 7)}</span>
          </span>
        )}
        {pr.releaseRunUrl && (
          <SafeLink url={pr.releaseRunUrl}>
            Release workflow{pr.releaseTag ? ` ${pr.releaseTag}` : ""}
            <span className="sr-only"> of #{pr.prNumber}</span>
          </SafeLink>
        )}
        {pr.updatedAt && (
          <span>
            updated <Ago iso={pr.updatedAt} />
          </span>
        )}
      </p>
      {pr.state === "awaiting_approval" &&
        (showRepo ? (
          <p className="m-0 text-xs text-muted">A person decides the merge under Pending approvals.</p>
        ) : (
          <p className="m-0 text-xs text-muted">
            A person decides the merge under{" "}
            <Link to="/supervisors" className="underline">
              Pending approvals
            </Link>
            .
          </p>
        ))}
      {pr.lastError && (
        <p className="m-0 rounded-md border border-danger/40 bg-danger-tint px-2.5 py-1.5 text-xs break-words text-danger">
          <span className="font-semibold">Error: </span>
          {pr.lastError}
        </p>
      )}
    </li>
  );
}

/** In-flight pull requests by number, then the most recent releases. */
function orderReleasePRs(prs: readonly ReleasePRView[]): { shown: ReleasePRView[]; olderReleased: number } {
  const active = prs.filter((p) => p.state !== "released").sort((a, b) => a.prNumber - b.prNumber);
  const released = prs
    .filter((p) => p.state === "released")
    .sort((a, b) => (b.updatedAt || "").localeCompare(a.updatedAt || "") || b.prNumber - a.prNumber);
  return {
    shown: [...active, ...released.slice(0, RELEASED_SHOWN)],
    olderReleased: Math.max(0, released.length - RELEASED_SHOWN),
  };
}

/**
 * The Release Please pull requests the hub tracks for one repository, in-flight
 * ones first, then the latest releases. It is optional: shown only while there
 * is at least one, so a repository without Release Please, an older hub or a
 * failed first load (the release train above reports an unreachable hub)
 * leaves no trace; a refresh failure over listed rows offers Retry.
 */
export function ReleasePRsPanel({
  prs,
  loadError,
  loading,
  onRetry,
}: {
  prs: ReleasePRView[] | null;
  loadError: string;
  loading: boolean;
  onRetry: () => void;
}) {
  const headingId = useId();
  if (!prs?.length) return null;
  const { shown, olderReleased } = orderReleasePRs(prs);
  const active = prs.length - prs.filter((p) => p.state === "released").length;
  return (
    <section aria-labelledby={headingId} className="mb-4 rounded-lg border border-line bg-panel">
      <h2 id={headingId} className="m-0 flex flex-wrap items-center gap-2 border-b border-line px-4 py-3 text-sm font-semibold">
        Release PRs{" "}
        <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">
          {active}
          <span className="sr-only"> in flight</span>
        </span>
      </h2>
      <LoadError error={loadError} what="release pull requests" onRetry={onRetry} busy={loading} className="px-4 pt-3" />
      <ul aria-labelledby={headingId} className="m-0 list-none divide-y divide-line p-0">
        {shown.map((pr) => (
          <ReleasePRRow key={`${pr.hubRepoId}#${pr.prNumber}`} pr={pr} />
        ))}
      </ul>
      {olderReleased > 0 && (
        <p className="m-0 border-t border-line px-4 py-2 text-xs text-muted">
          {olderReleased} older {olderReleased === 1 ? "release is" : "releases are"} not shown.
        </p>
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

function WatcherRunnerClientView({ client }: { client: ClientInfo }) {
  const { clients } = useHub();
  const live = isLive(client);
  const title = client.host || client.clientId;
  const scope = clientRepoScope(client);
  const normScope = scope.trim().toLowerCase();
  const buildClients = clients.filter(isBuildClient);
  const repoClient =
    buildClients.find((c) => isLive(c) && clientRepoScope(c).trim().toLowerCase() === normScope) ??
    buildClients.find((c) => clientRepoScope(c).trim().toLowerCase() === normScope);
  return (
    <>
      <header className="mb-4">
        <h1 title={client.clientId} className="m-0 flex flex-wrap items-center gap-2">
          <span className="min-w-0 break-all">{title}</span>
          <span
            className={cx(
              "inline-flex items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold",
              live ? "border-ok/35 bg-ok-tint text-ok" : "border-line bg-neutral-tint text-muted",
            )}
          >
            <span aria-hidden="true" className={cx("size-1.5 rounded-full", live ? "bg-ok" : "border border-current")} />
            {live ? "live" : "stale"}
          </span>
          <span className="inline-flex items-center gap-1 rounded-full border border-line bg-neutral-tint px-2 text-[0.6875rem] leading-[1.125rem] font-semibold text-muted">
            <Radar aria-hidden="true" className="size-3" />
            watcher-runner
          </span>
        </h1>
        <Meta client={client} />
      </header>
      {!live && (
        <div
          role="status"
          className="mb-4 flex flex-wrap items-center gap-x-3 gap-y-2 rounded-lg border border-warn/45 bg-warn-tint px-3 py-2 text-[0.8125rem]"
        >
          <TriangleAlert aria-hidden="true" className="size-4 shrink-0 text-warn" />
          <p className="m-0 min-w-0 flex-1 text-warn">This watcher runner is stale.</p>
          <ForgetClient client={client} label={title} onForgotten={() => navigate("/")} />
        </div>
      )}
      <div className="rounded-xl border border-line bg-panel p-4">
        <p className="m-0 text-sm">
          This client is a dedicated watcher runner scoped to <span className="font-mono font-medium">{scope}</span>,
          not a repository build worker. It executes watch jobs only and never holds bead leases or pushes repository
          board state.
        </p>
        <div className="mt-3 flex flex-wrap items-center gap-4 text-[0.8125rem]">
          <Link to="/#watcher-runners">View all watcher runners on Overview</Link>
          {repoClient && <Link to={pathOf("repos", repoClient.clientId)}>Open {scope} build loop</Link>}
        </div>
      </div>
    </>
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
  if (isWatcherRunner(client)) {
    return <WatcherRunnerClientView client={client} />;
  }
  // Keyed by the hub repository so one repository's release train never shows on another's page.
  return <RepoView key={client.hubRepoId ?? ""} client={client} clientId={clientId} tab={tab} />;
}

function RepoView({ client, clientId, tab }: { client: ClientInfo; clientId: string; tab: RepoTab }) {
  const { clients, states } = useHub();
  const navRef = useRef<HTMLElement>(null);
  const hubRepoId = client.hubRepoId ?? "";
  const rt = useReleaseTrain(hubRepoId);
  const deployAuth = useDeployAuth(hubRepoId, rt.train?.deployHold);
  const ro = useReleaseOwner(hubRepoId);
  const releasePRs = useReleasePRs(hubRepoId);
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
  const retryTrain = () => {
    void rt.reload();
    void ro.reload();
  };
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
          owner={ro.owner}
          ownerError={ro.error}
          ownerLoading={ro.loading}
          onOwnerRetry={() => void ro.reload()}
          onOwnerRefresh={ro.reload}
          onOwnerChange={ro.setOwner}
        />
      )}
      {hubRepoId && (
        <DeployAuthPanel
          hubRepoId={hubRepoId}
          status={deployAuth.status}
          variant="page"
          loadError={deployAuth.error}
          loading={deployAuth.loading}
          onRetry={() => void deployAuth.reload()}
          onChanged={(next) => {
            deployAuth.setStatus(next);
            void deployAuth.reload();
          }}
        />
      )}
      {hubRepoId && (
        <ReleasePRsPanel
          prs={releasePRs.prs}
          loadError={releasePRs.error}
          loading={releasePRs.loading}
          onRetry={() => void releasePRs.reload()}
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
      {tab === "defects" && <Defects hubRepoId={hubRepoId} />}
      {tab === "incidents" && <Incidents hubRepoId={hubRepoId} repoName={client.repoName ?? ""} />}
      {tab === "releases" && <Releases key={hubRepoId} hubRepoId={hubRepoId} train={rt.train} />}
      {tab === "velocity" && <Velocity hubRepoId={hubRepoId} />}
      {tab === "security" && <Security hubRepoId={hubRepoId} />}
    </>
  );
}
