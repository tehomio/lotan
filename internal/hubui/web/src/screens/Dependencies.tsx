// Open pull requests the hub tracks for a hub-managed repository: the shared
// row (safe GitHub link, CI and branch-state badges, manual Update branch and
// a confirmed direct Merge) that ReleaseTrainPanel's held list reuses, and the
// Dependencies tab listing pending dependency-update pull requests. Both read
// the one GET /release-train view RepoPage loads; every action refreshes it.
import { ExternalLink, GitBranch, GitMerge, RefreshCw } from "lucide-react";
import { useId, useState, type ReactNode } from "react";
import { api } from "../api";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { useHub } from "../hub";
import { Ago, Button, cx, ErrorText, LoadError, useAction } from "../ui";
import type { ReleaseTrainPR, ReleaseTrainView } from "../types";

export type Tone = "ok" | "warn" | "danger" | "neutral" | "accent";

const PILL_TONES: Record<Tone, string> = {
  ok: "border-ok/35 bg-ok-tint text-ok",
  warn: "border-warn/35 bg-warn-tint text-warn",
  danger: "border-danger/40 bg-danger-tint text-danger",
  neutral: "border-line bg-neutral-tint text-muted",
  accent: "border-accent/35 bg-accent-tint text-accent",
};

export function Pill({ tone, children, title }: { tone: Tone; children: ReactNode; title?: string }) {
  return (
    <span
      title={title}
      className={cx(
        "inline-flex shrink-0 items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap",
        PILL_TONES[tone],
      )}
    >
      {children}
    </span>
  );
}

/** url when it is an absolute http(s) URL with no whitespace or control characters, else null. */
export function safePRUrl(url: string): string | null {
  return /^https?:\/\/[^\u0000-\u0020\u007f]+$/i.test(url) ? url : null;
}

const upper = (s: string | undefined) => (s ?? "").trim().toUpperCase();

/** The CI badge: the rolled-up check state of the head commit. */
function ciBadge(pr: ReleaseTrainPR): { tone: Tone; text: string } {
  switch (upper(pr.checksState)) {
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

/** The branch badge: conflicts and sync failures first, then behind/blocked/clean. */
export function branchBadge(pr: ReleaseTrainPR): { tone: Tone; text: string } {
  const status = upper(pr.mergeStateStatus);
  if (pr.syncStatus === "conflict" || upper(pr.mergeable) === "CONFLICTING" || status === "DIRTY") {
    return { tone: "danger", text: "Merge conflict" };
  }
  if (pr.syncStatus === "failed") return { tone: "danger", text: "Sync failed" };
  if (status === "BEHIND") return { tone: "neutral", text: `Behind ${pr.baseRef || "base"}` };
  if (status === "BLOCKED") return { tone: "warn", text: "Blocked by branch protection" };
  if (upper(pr.mergeable) !== "MERGEABLE") return { tone: "neutral", text: "Mergeability unknown" };
  return { tone: "ok", text: "Up to date" };
}

const BUMP_TONES: Record<string, Tone> = { major: "danger", minor: "warn", patch: "ok", digest: "accent" };

function BumpBadge({ kind }: { kind: string | undefined }) {
  const k = kind || "unknown";
  return (
    <Pill tone={BUMP_TONES[k] ?? "neutral"}>
      <span className="sr-only">Version bump: </span>
      {k}
    </Pill>
  );
}

/** Why the release train holds a pull request, in words. */
export function holdText(pr: ReleaseTrainPR, releaseHold: boolean): string {
  switch (pr.blockedReason) {
    case "release_hold":
      return "Release hold";
    case "major_release_requires_human":
      return "Major release — human merge required";
    case "capability_not_allowed":
      return "Capability — held in patch-only";
    case "unknown_classification":
      return "Unclassified — held in patch-only";
  }
  if (releaseHold) return "Release hold";
  return pr.blockedReason || pr.classification || "Held";
}

/** Why Merge is unavailable for pr, or "" when it can be merged now. */
export function mergeBlocker(pr: ReleaseTrainPR, releaseHold: boolean): string {
  if (releaseHold) return "a release hold is on";
  if (!pr.readyToMerge) return pr.notReadyReason || "the pull request is not ready to merge";
  return "";
}

/** "#12 Title" as a link to GitHub when the URL is a safe http(s) URL. */
function PRTitle({ pr }: { pr: ReleaseTrainPR }) {
  const href = safePRUrl(pr.url);
  const text = (
    <>
      <span className="font-mono text-muted">#{pr.number}</span> <span className="break-words">{pr.title}</span>
    </>
  );
  if (!href) return <span className="min-w-0 font-medium">{text}</span>;
  return (
    <a href={href} target="_blank" rel="noopener noreferrer" className="min-w-0 font-medium">
      {text}
      <ExternalLink aria-hidden="true" className="ml-1 inline size-3 align-baseline" />
      <span className="sr-only"> (opens in a new tab)</span>
    </a>
  );
}

const shortSha = (sha: string) => sha.slice(0, 7);

/**
 * Update branch and Merge for one pull request. Merge is a one-off human
 * override (override: true) confirmed in a dialog naming the pinned head; it
 * is disabled with a visible reason while the PR is not ready or a release
 * hold is on. Both refresh the release-train view afterwards.
 */
function PRActions({
  hubRepoId,
  pr,
  train,
  onRefresh,
}: {
  hubRepoId: string;
  pr: ReleaseTrainPR;
  train: ReleaseTrainView;
  onRefresh: () => Promise<void> | void;
}) {
  const { connected } = useHub();
  const update = useAction();
  const [updated, setUpdated] = useState(false);
  const reasonId = useId();
  const blocker = mergeBlocker(pr, train.releaseHold);
  const major = pr.classification === "release-major";
  const held = !pr.mergeAllowed;
  const mode = train.mode === "patch-only" ? "patch-only" : "capability mode";

  const updateBranch = () => {
    setUpdated(false);
    void update.run(async () => {
      await api.updatePRBranch(hubRepoId, pr.number, pr.headSha);
      setUpdated(true);
      await onRefresh();
    });
  };

  return (
    <div className="flex flex-col gap-1.5 md:items-end">
      <div className="flex flex-wrap items-center gap-2">
        <Button
          size="sm"
          aria-label={`Update branch of #${pr.number}`}
          disabled={!connected || update.busy}
          aria-busy={update.busy || undefined}
          onClick={updateBranch}
        >
          <RefreshCw aria-hidden="true" className={cx("size-3.5", update.busy && "motion-safe:animate-spin")} />
          Update branch
        </Button>
        <ConfirmDialog
          tone={major || held ? "danger" : "primary"}
          trigger={
            <Button
              size="sm"
              variant="primary"
              aria-label={`Merge #${pr.number}`}
              aria-describedby={blocker ? reasonId : undefined}
              disabled={!connected || blocker !== ""}
            >
              <GitMerge aria-hidden="true" className="size-3.5" />
              Merge
            </Button>
          }
          title={`Merge #${pr.number}?`}
          description={
            <>
              <p className="m-0">
                Merges <span className="text-fg">{pr.title}</span> into{" "}
                <span className="font-mono text-fg">{pr.baseRef || "its base"}</span> at{" "}
                <span className="font-mono text-fg">{shortSha(pr.headSha)}</span>. The hub refuses if the branch moves
                first.
              </p>
              {held && (
                <p className="m-0 mt-2">
                  This is a one-off human override of the release train; the repository stays in {mode}.
                </p>
              )}
              {major && (
                <p className="m-0 mt-2 font-medium text-danger">
                  This is a major release pull request: merging it publishes a new major version.
                </p>
              )}
            </>
          }
          confirmLabel="Merge pull request"
          onConfirm={async () => {
            await api.mergePR(hubRepoId, pr.number, pr.headSha, { override: true });
            await onRefresh();
          }}
        />
      </div>
      {blocker && (
        <p id={reasonId} className="m-0 text-xs text-muted md:text-right">
          Merge unavailable: {blocker}.
        </p>
      )}
      {updated && !update.error && (
        <p role="status" className="m-0 text-xs text-ok md:text-right">
          Branch update requested.
        </p>
      )}
      <ErrorText error={update.error} />
    </div>
  );
}

/**
 * One open pull request: link, why it is held or its bump kind, author and
 * branches, CI and branch-state badges, the last sync, and its actions.
 */
export function PRRow({
  hubRepoId,
  pr,
  train,
  onRefresh,
  variant,
}: {
  hubRepoId: string;
  pr: ReleaseTrainPR;
  train: ReleaseTrainView;
  onRefresh: () => Promise<void> | void;
  variant: "held" | "dependency";
}) {
  const ci = ciBadge(pr);
  const branch = branchBadge(pr);
  const syncProblem = (pr.syncStatus === "conflict" || pr.syncStatus === "failed") && pr.syncError;
  return (
    <li className="flex flex-col gap-2 px-4 py-3 md:flex-row md:items-start md:gap-4">
      <div className="min-w-0 flex-1">
        <PRTitle pr={pr} />
        <div className="mt-1.5 flex flex-wrap items-center gap-1.5">
          {variant === "held" ? (
            <Pill tone={pr.blockedReason === "major_release_requires_human" || train.releaseHold ? "danger" : "warn"}>
              <span className="sr-only">Held: </span>
              {holdText(pr, train.releaseHold)}
            </Pill>
          ) : (
            <BumpBadge kind={pr.depBumpKind} />
          )}
          {pr.draft && <Pill tone="neutral">Draft</Pill>}
          <Pill tone={ci.tone}>{ci.text}</Pill>
          <Pill tone={branch.tone}>
            <span className="sr-only">Branch: </span>
            {branch.text}
          </Pill>
        </div>
        <p className="m-0 mt-1.5 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-muted">
          {pr.author && (
            <span className="min-w-0 break-all">
              by <span className="text-fg">{pr.author}</span>
            </span>
          )}
          {pr.headRef && (
            <span className="inline-flex min-w-0 items-center gap-1 font-mono break-all">
              <GitBranch aria-hidden="true" className="size-3 shrink-0" />
              <span className="sr-only">Branch </span>
              {pr.headRef}
              {pr.baseRef && <> → {pr.baseRef}</>}
            </span>
          )}
          {pr.lastSyncedAt && (
            <span>
              synced <Ago iso={pr.lastSyncedAt} />
            </span>
          )}
        </p>
        {syncProblem && <p className="m-0 mt-1 text-xs break-words text-danger">{pr.syncError}</p>}
      </div>
      <PRActions hubRepoId={hubRepoId} pr={pr} train={train} onRefresh={onRefresh} />
    </li>
  );
}

function Empty({ children }: { children: ReactNode }) {
  return <p className="m-0 px-4 py-3 text-sm text-muted">{children}</p>;
}

/**
 * The Dependencies tab: pending dependency-update pull requests (Renovate,
 * Dependabot or the hub's [dependencies] matchers) with their semver bump,
 * state and admin actions, or why there is nothing to list.
 */
export function Dependencies({
  hubRepoId,
  train,
  loadError,
  loading,
  onRetry,
  onRefresh,
}: {
  hubRepoId: string;
  train: ReleaseTrainView | null;
  loadError: string;
  loading: boolean;
  onRetry: () => void;
  onRefresh: () => Promise<void> | void;
}) {
  const headingId = useId();
  const prs = train?.dependencyPrs ?? [];
  let body: ReactNode;
  if (!hubRepoId) {
    body = (
      <Empty>
        Dependency pull requests are listed for hub-managed repositories. This loop is standalone, so the hub does not
        track its pull requests.
      </Empty>
    );
  } else if (!train) {
    body = loadError ? (
      <LoadError
        error={`Dependency pull requests: ${loadError}`}
        what="dependency pull requests"
        onRetry={onRetry}
        busy={loading}
        className="px-4 py-3"
      />
    ) : (
      <Empty>Loading dependency pull requests…</Empty>
    );
  } else if (!train.forgeConfigured) {
    body = (
      <Empty>No forge is configured on this hub, so it cannot list or act on pull requests for {hubRepoId}.</Empty>
    );
  } else if (train.prsError && prs.length === 0) {
    body = (
      <p className="m-0 px-4 py-3 text-sm break-words text-danger">
        Could not list pull requests from the forge: {train.prsError}
      </p>
    );
  } else if (prs.length === 0) {
    body = <Empty>No pending dependency updates.</Empty>;
  } else {
    body = (
      <ul aria-labelledby={headingId} className="m-0 list-none divide-y divide-line p-0">
        {prs.map((pr) => (
          <PRRow key={pr.number} hubRepoId={hubRepoId} pr={pr} train={train} onRefresh={onRefresh} variant="dependency" />
        ))}
      </ul>
    );
  }
  return (
    <section aria-labelledby={headingId} className="mb-4 rounded-xl border border-line bg-panel">
      <h2 id={headingId} className="m-0 flex items-center gap-2 border-b border-line px-4 py-3 text-[0.9375rem] font-semibold">
        Pending dependency updates
        {train?.forgeConfigured && (
          <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">{prs.length}</span>
        )}
      </h2>
      {train?.releaseHold && prs.length > 0 && (
        <p className="m-0 border-b border-line px-4 py-2 text-xs text-warn">
          A release hold is on: merges are paused until it is lifted.
        </p>
      )}
      {body}
    </section>
  );
}
