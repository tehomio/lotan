// A hub repository's shared drains: the row (progress, closeout stage, the
// admin's closeout hold with its reason and confirmed Hold/Unhold, no-auto
// Allow, Remove), the Add drain and manual Allow forms, and the GET
// /api/v1/repos/{id}/drains load that re-fetches on drains/leases events and
// on a reconnect. The Overview's shared-repository panels and a worker-mode
// repository's Closed & drains tab both render them.
import { Check, ChevronRight, ExternalLink, Hourglass, Lock, LockOpen, Plus, ShieldCheck, TriangleAlert } from "lucide-react";
import { useCallback, useEffect, useId, useState, type FormEvent, type ReactNode } from "react";
import { api } from "../api";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { useHub } from "../hub";
import { Button, cx, ErrorText, useAction, useLoad } from "../ui";
import type { DrainBlocker, DrainCloseout, DrainView, HubDrainEntry } from "../types";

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

const INPUT =
  "h-8 min-w-0 flex-1 rounded-md border border-line-strong bg-inset px-2.5 text-sm text-fg placeholder:text-subtle disabled:opacity-60";

/** An admin holds the drain's closeout; the hub's stored hold is the source, the measured view mirrors it. */
export const isHubDrainHeld = (d: HubDrainEntry) => Boolean(d.holdCloseout ?? d.progress?.holdCloseout);

/**
 * A shared drain still in play: unfinished, closing out, held, or unknown
 * (tracker unreadable). A held drain whose children all closed still reads
 * done from the tracker, yet its acceptance, merge and closeout wait.
 */
export const isHubDrainActive = (d: HubDrainEntry) =>
  !d.progress ? true : !d.progress.done || Boolean(d.closeout || d.progress.closeout) || isHubDrainHeld(d);

/** The active shared drains of one hub repository, as a count. */
export const activeHubDrains = (drains: readonly HubDrainEntry[]) => drains.filter(isHubDrainActive).length;

/** An unfinished drain with no workable and no in-progress work left. */
export const isWedged = (d: Pick<DrainView, "wedged" | "done"> | null | undefined) => Boolean(d?.wedged && !d.done);

/**
 * An unfinished drain whose own epic is blocked: nothing in it is workable until
 * its blockers close, and it resumes by itself. Not a needs-person state.
 */
export const isWaiting = (d: Pick<DrainView, "waitingOn" | "done"> | null | undefined) =>
  Boolean(d && !d.done && (d.waitingOn?.length ?? 0) > 0);

/** A drain that waits on a person: wedged (never while waiting), or its release failed. */
export const drainNeedsPerson = (d: Pick<DrainView, "wedged" | "waitingOn" | "done" | "closeout">) =>
  (!isWaiting(d) && isWedged(d)) || d.closeout?.stage === "release-failed";

/** A shared drain that waits on a person, reading the hub's closeout before the tracker's. */
export const hubDrainNeedsPerson = (d: HubDrainEntry) =>
  (!isWaiting(d.progress) && isWedged(d.progress)) || (d.closeout ?? d.progress?.closeout)?.stage === "release-failed";

// release-failed needs a person; awaiting-release-pr waits on a human merge
// of the release PR; the other stages (post-merge included) are the closeout
// moving on its own.
export function closeoutTone(stage: string): Tone {
  if (stage === "release-failed") return "danger";
  if (stage === "awaiting-release-pr") return "warn";
  return "accent";
}

/** A closeout's PR, release PR and release run links, and its release tag. */
export function CloseoutLinks({ c }: { c: DrainCloseout }) {
  const links: [string, string | undefined][] = [
    [`PR #${c.prNumber}`, c.prUrl],
    [`release PR #${c.releasePrNumber}`, c.releasePrUrl],
    ["release run", c.releaseRunUrl],
  ];
  return (
    <>
      {links.map(
        ([label, url]) =>
          url && (
            <a key={label} href={url} target="_blank" rel="noreferrer" className="inline-flex items-center gap-1">
              {label}
              <ExternalLink aria-hidden="true" className="size-3" />
              <span className="sr-only"> (opens in a new tab)</span>
            </a>
          ),
      )}
      {c.releaseTag && <span className="font-mono text-xs">{c.releaseTag}</span>}
    </>
  );
}

/** One labelled bead-id list inside a <dl>; renders nothing when empty. */
export function Ids({ label, ids, tone }: { label: string; ids: readonly string[]; tone?: "warn" }) {
  if (ids.length === 0) return null;
  return (
    <div className="flex min-w-0 flex-wrap items-baseline gap-x-1.5">
      <dt className={cx("text-xs font-medium", tone === "warn" ? "text-warn" : "text-muted")}>{label}</dt>
      <dd className="m-0 min-w-0 font-mono text-xs break-all">{ids.join(", ")}</dd>
    </div>
  );
}

/** The wedged pill a drain row carries in its header. */
export function WedgedPill() {
  return (
    <Pill tone="danger">
      <TriangleAlert aria-hidden="true" className="size-3" />
      wedged
    </Pill>
  );
}

/** The waiting pill a drain row carries in its header while its epic is blocked. */
export function WaitingPill() {
  return (
    <Pill tone="neutral" title="The drain's epic is blocked; it resumes when its blockers close">
      <Hourglass aria-hidden="true" className="size-3" />
      waiting
    </Pill>
  );
}

/** The unfinished blockers a waiting drain's epic waits on, by title and id. */
export function WaitingOn({ beadId, blockers }: { beadId: string; blockers: readonly DrainBlocker[] }) {
  return (
    <div className="flex min-w-0 flex-wrap items-baseline gap-x-1.5 text-xs text-muted">
      <span className="font-medium">Waiting on</span>
      <ul aria-label={`Blockers of ${beadId}`} className="m-0 flex min-w-0 list-none flex-wrap gap-x-1 p-0 text-fg">
        {blockers.map((b, i) => (
          <li key={b.id} className="min-w-0 break-words">
            {b.title ? (
              <>
                {b.title} (<span className="font-mono">{b.id}</span>)
              </>
            ) : (
              <span className="font-mono">{b.id}</span>
            )}
            {i < blockers.length - 1 && ","}
          </li>
        ))}
      </ul>
    </div>
  );
}

/** Why a wedged drain is held, as a visible danger callout. */
export function WedgedReason({ reason }: { reason: string }) {
  return (
    <p className="m-0 rounded-md border border-danger/40 bg-danger-tint px-2.5 py-1.5 text-xs break-words text-danger">
      <span className="font-semibold">Wedged:</span> {reason}
    </p>
  );
}

/**
 * The closeout-hold pill a held drain carries in its header: a lock icon and
 * the words, so it reads without color.
 */
export function HoldPill() {
  return (
    <Pill tone="warn" title="An admin holds this drain's closeout: its children still build">
      <Lock aria-hidden="true" className="size-3" />
      closeout held
    </Pill>
  );
}

/** Why a held drain's closeout waits, and who holds it. */
export function HoldReason({ reason, heldBy }: { reason?: string; heldBy?: string }) {
  return (
    <p className="m-0 rounded-md border border-warn/45 bg-warn-tint px-2.5 py-1.5 text-xs break-words text-fg">
      <span className="font-semibold text-warn">Closeout held{heldBy ? ` by ${heldBy}` : ""}:</span>{" "}
      {reason || <span className="text-muted">no reason given</span>}
      <span className="text-muted"> · Children keep building; acceptance, merge and closeout wait for Unhold.</span>
    </p>
  );
}

/**
 * The admin's confirmed Hold (with an optional reason) or Unhold of a shared
 * drain's closeout. The hub refuses anyone but an admin; the refusal shows in
 * the dialog.
 */
export function DrainHoldControl({ drain, held, onChanged }: { drain: HubDrainEntry; held: boolean; onChanged: () => void }) {
  return held ? (
    <ConfirmDialog
      tone="primary"
      trigger={
        <Button variant="secondary" size="sm" aria-label={`Unhold closeout of ${drain.beadId}`}>
          <LockOpen aria-hidden="true" className="size-3.5" />
          Unhold
        </Button>
      }
      title={`Release the closeout hold on ${drain.beadId}?`}
      description={
        <>
          The hub resumes acceptance, merge and closeout of <span className="font-mono text-fg">{drain.beadId}</span> once
          its work is done. Admin only.
        </>
      }
      confirmLabel="Unhold closeout"
      onConfirm={async () => {
        await api.setHubDrainHold(drain.hubRepoId, drain.beadId, false);
        onChanged();
      }}
    />
  ) : (
    <ConfirmDialog
      tone="primary"
      trigger={
        <Button variant="ghost" size="sm" aria-label={`Hold closeout of ${drain.beadId}`}>
          <Lock aria-hidden="true" className="size-3.5" />
          Hold
        </Button>
      }
      title={`Hold the closeout of ${drain.beadId}?`}
      description={
        <>
          Its children keep building, but the hub holds acceptance, merge and closeout of{" "}
          <span className="font-mono text-fg">{drain.beadId}</span> until an admin releases the hold. The supervisor cannot
          lift it. Admin only.
        </>
      }
      reasonLabel="Reason"
      confirmLabel="Hold closeout"
      onConfirm={async (reason) => {
        await api.setHubDrainHold(drain.hubRepoId, drain.beadId, true, reason);
        onChanged();
      }}
    />
  );
}

/**
 * One hub repository's shared drains (GET /api/v1/repos/{id}/drains), re-fetched
 * on every drains or leases event and on a reconnect. drains stays null until
 * the first load lands; an empty hubRepoId loads nothing.
 */
export function useHubDrains(hubRepoId: string) {
  const { sharedVersion, reconnectVersion } = useHub();
  const [drains, setDrains] = useState<HubDrainEntry[] | null>(null);
  // A newer load (event, Retry, action) or unmounting aborts the one in flight.
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        const list = await api.hubDrains(hubRepoId, signal);
        if (!signal.aborted) setDrains(list.drains ?? []);
      },
      [hubRepoId],
    ),
  );
  useEffect(() => {
    if (hubRepoId) void reload();
  }, [hubRepoId, reload, sharedVersion, reconnectVersion]);
  return { drains, error, loading, reload };
}

function Progress({ closed, total, label }: { closed: number; total: number; label: string }) {
  const pct = total > 0 ? Math.min(100, Math.round((closed / total) * 100)) : 0;
  return (
    <div className="flex min-w-0 items-center gap-2">
      <div
        role="progressbar"
        aria-label={label}
        aria-valuemin={0}
        aria-valuemax={total}
        aria-valuenow={closed}
        aria-valuetext={`${closed} of ${total} closed (${pct}%)`}
        className="h-1.5 min-w-16 flex-1 overflow-hidden rounded-full border border-line-strong bg-inset"
      >
        <div className="h-full rounded-full bg-ok" style={{ width: `${pct}%` }} />
      </div>
      <span className="shrink-0 text-xs font-medium text-fg tabular-nums">{pct}%</span>
      <span className="shrink-0 text-xs text-muted tabular-nums">
        {closed}/{total}
      </span>
    </div>
  );
}

/** One no-auto bead on a shared drain, with its one-click Allow. */
function NoAutoChip({ repoId, bead, onAllowed }: { repoId: string; bead: string; onAllowed: () => void }) {
  const { busy, error, run } = useAction();
  return (
    <li className="flex flex-col gap-1">
      <span className="inline-flex items-center gap-1.5 rounded-full border border-warn/40 bg-warn-tint py-0.5 pr-0.5 pl-2.5 text-[0.8125rem]">
        <span className="font-mono text-fg">{bead}</span>
        <Button
          size="sm"
          variant="secondary"
          className="h-6 rounded-full px-2"
          disabled={busy}
          aria-busy={busy || undefined}
          aria-label={`Allow ${bead}`}
          onClick={() =>
            void run(async () => {
              await api.allowHubDrain(repoId, bead);
              onAllowed();
            })
          }
        >
          <ShieldCheck aria-hidden="true" className="size-3.5" />
          Allow
        </Button>
      </span>
      <ErrorText error={error} />
    </li>
  );
}

/**
 * One shared drain: progress, closeout stage, its closeout hold (badge, reason
 * and Hold/Unhold), Remove and the no-auto beads waiting for an Allow.
 */
export function SharedDrainRow({
  drain,
  onChanged,
  inset = "px-3",
}: {
  drain: HubDrainEntry;
  onChanged: () => void;
  /** The row's horizontal padding, matching its container. */
  inset?: "px-3" | "px-4";
}) {
  const p = drain.progress;
  const allowed = drain.allowed ?? [];
  const noAuto = (p?.noAuto ?? []).filter((b) => !allowed.includes(b));
  // The hub's closeout outlives an unreadable tracker; the tracker's is the fallback.
  const closeout = drain.closeout ?? p?.closeout ?? null;
  const tone = closeout ? closeoutTone(closeout.stage) : "accent";
  const failed = tone === "danger";
  // The hub never marks a waiting drain wedged; should both arrive, waiting wins.
  const waiting = isWaiting(p);
  const wedged = !waiting && isWedged(p);
  const postMerge = p?.postMerge ?? [];
  const blocked = p?.blocked ?? [];
  const needsHuman = p?.needsHuman ?? [];
  const links = Boolean(closeout?.prUrl || closeout?.releasePrUrl || closeout?.releaseRunUrl || closeout?.releaseTag);
  const held = isHubDrainHeld(drain);
  const holdReason = drain.holdReason || p?.holdReason || "";
  return (
    <li className={cx("flex flex-col gap-2 py-3", inset)}>
      <div className="flex flex-wrap items-center gap-x-3 gap-y-2">
        <div className="flex min-w-0 flex-wrap items-center gap-2">
          <span className="font-mono text-[0.8125rem] font-medium">{drain.beadId}</span>
          <Pill tone="neutral">{drain.kind}</Pill>
          {p?.title && <span className="min-w-0 truncate text-sm">{p.title}</span>}
          {held && <HoldPill />}
          {waiting && <WaitingPill />}
          {wedged && <WedgedPill />}
          {closeout && (
            <Pill tone={tone}>
              {failed && <TriangleAlert aria-hidden="true" className="size-3" />}
              closeout: {closeout.stage}
            </Pill>
          )}
        </div>
        {/* On a phone the meter takes its own line so Hold/Unhold and Remove never squeeze its counts. */}
        <div className="ml-auto flex flex-wrap items-center justify-end gap-x-3 gap-y-1 max-sm:w-full">
          {p ? (
            <div className="flex min-w-0 flex-1 items-center gap-3 max-sm:basis-full sm:w-56 sm:flex-none">
              <div className="min-w-0 flex-1">
                <Progress closed={p.closed} total={p.total} label={`${drain.beadId} progress`} />
              </div>
              <span className="shrink-0 text-xs text-muted tabular-nums">{p.workable} workable</span>
            </div>
          ) : (
            <span className="flex-1 text-xs text-muted">no tracker read</span>
          )}
          {(held || isHubDrainActive(drain)) && <DrainHoldControl drain={drain} held={held} onChanged={onChanged} />}
          <ConfirmDialog
            trigger={
              <Button variant="ghost" size="sm" aria-label={`Remove drain ${drain.beadId}`} className="hover:text-danger">
                Remove
              </Button>
            }
            title={`Remove the drain on ${drain.beadId}?`}
            description={
              held
                ? "The hub stops dispatching its beads; leases already running finish. Its no-auto allowances end with it. Its closeout is held: only an admin may remove it."
                : "The hub stops dispatching its beads; leases already running finish. Its no-auto allowances end with it."
            }
            confirmLabel="Remove drain"
            onConfirm={async () => {
              await api.removeHubDrain(drain.hubRepoId, drain.beadId);
              onChanged();
            }}
          />
        </div>
      </div>
      {held && <HoldReason reason={holdReason} heldBy={drain.heldBy} />}
      {waiting && <WaitingOn beadId={drain.beadId} blockers={p?.waitingOn ?? []} />}
      {wedged && p?.wedgedReason && <WedgedReason reason={p.wedgedReason} />}
      {(postMerge.length > 0 || blocked.length > 0 || needsHuman.length > 0) && (
        <dl className="m-0 flex flex-wrap gap-x-4 gap-y-1">
          <Ids label="Post-merge" ids={postMerge} />
          <Ids label="Blocked" ids={blocked} />
          <Ids label="Needs human" ids={needsHuman} tone="warn" />
        </dl>
      )}
      {(noAuto.length > 0 || allowed.length > 0) && (
        <div className="flex flex-wrap items-start gap-x-4 gap-y-2">
          {noAuto.length > 0 && (
            <div className="flex flex-wrap items-center gap-2">
              <span className="text-xs font-medium text-warn">No-auto, waiting for you:</span>
              <ul aria-label={`No-auto beads in ${drain.beadId}`} className="m-0 flex list-none flex-wrap gap-1.5 p-0">
                {noAuto.map((b) => (
                  <NoAutoChip key={b} repoId={drain.hubRepoId} bead={b} onAllowed={onChanged} />
                ))}
              </ul>
            </div>
          )}
          {allowed.length > 0 && (
            <div className="flex flex-wrap items-center gap-1.5 text-xs text-muted">
              <span>Allowed:</span>
              {allowed.map((b) => (
                <Pill key={b} tone="ok">
                  <Check aria-hidden="true" className="size-3" />
                  <span className="font-mono">{b}</span>
                </Pill>
              ))}
            </div>
          )}
        </div>
      )}
      {closeout && links && (
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[0.8125rem]">
          <CloseoutLinks c={closeout} />
        </div>
      )}
      {closeout?.detail && <p className={cx("m-0 text-xs", failed ? "text-danger" : "text-muted")}>{closeout.detail}</p>}
    </li>
  );
}

function AddDrain({ hubRepoId, onAdded }: { hubRepoId: string; onAdded: () => void }) {
  const [bead, setBead] = useState("");
  const { busy, error, run } = useAction();
  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (!bead.trim()) return;
    void run(async () => {
      await api.addHubDrain(hubRepoId, bead.trim());
      setBead("");
      onAdded();
    });
  };
  return (
    <form onSubmit={submit} className="flex min-w-0 flex-1 flex-col gap-1">
      <div className="flex gap-2">
        <input
          value={bead}
          onChange={(e) => setBead(e.target.value)}
          placeholder="Epic or bead id"
          aria-label={`Drain bead for ${hubRepoId}`}
          className={INPUT}
        />
        <Button type="submit" variant="primary" disabled={busy || !bead.trim()}>
          <Plus aria-hidden="true" className="size-3.5" />
          Add drain
        </Button>
      </div>
      <ErrorText error={error} />
    </form>
  );
}

/** Allows a no-auto bead by id when the tracker is unreadable and the list is unknown. */
function ManualAllow({ hubRepoId, onAllowed }: { hubRepoId: string; onAllowed: () => void }) {
  const [bead, setBead] = useState("");
  const { busy, error, run } = useAction();
  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (!bead.trim()) return;
    void run(async () => {
      await api.allowHubDrain(hubRepoId, bead.trim());
      setBead("");
      onAllowed();
    });
  };
  return (
    <form onSubmit={submit} className="flex min-w-0 flex-1 flex-col gap-1">
      <div className="flex gap-2">
        <input
          value={bead}
          onChange={(e) => setBead(e.target.value)}
          placeholder="No-auto bead id"
          aria-label={`No-auto bead to allow in ${hubRepoId}`}
          className={INPUT}
        />
        <Button type="submit" variant="secondary" disabled={busy || !bead.trim()}>
          <ShieldCheck aria-hidden="true" className="size-3.5" />
          Allow bead
        </Button>
      </div>
      <ErrorText error={error} />
    </form>
  );
}

/**
 * Renders a hub repository's shared drains: active drains by default, with any
 * done/closed drains collapsed behind an accessible "Completed (n)" toggle.
 */
export function SharedDrainList({
  hubRepoId,
  drains,
  onChanged,
  variant = "card",
}: {
  hubRepoId: string;
  drains: readonly HubDrainEntry[];
  onChanged: () => void;
  /** "card" for Overview's bordered list; "panel" for ClosedDrains' full-bleed Panel body. */
  variant?: "card" | "panel";
}) {
  const [showCompleted, setShowCompleted] = useState(false);
  const completedId = useId();
  const active = drains.filter(isHubDrainActive);
  const completed = drains.filter((d) => !isHubDrainActive(d));
  const inset = variant === "panel" ? "px-4" : "px-3";
  const listClass =
    variant === "panel"
      ? "m-0 list-none divide-y divide-line p-0"
      : "m-0 list-none divide-y divide-line rounded-lg border border-line bg-inset p-0";

  if (drains.length === 0) {
    return (
      <p className={cx("m-0 text-[0.8125rem] text-muted", variant === "panel" ? "px-4 py-4" : "mb-3")}>
        No shared drain: nothing is dispatched for this repository.
      </p>
    );
  }

  return (
    <div className={variant === "card" ? "mb-3 flex flex-col gap-2" : ""}>
      {active.length === 0 ? (
        <p className={cx("m-0 text-[0.8125rem] text-muted", variant === "panel" && "px-4 py-3")}>
          No active shared drain: nothing is dispatched for this repository.
        </p>
      ) : (
        <ol aria-label={`Shared drains of ${hubRepoId}`} className={listClass}>
          {active.map((d) => (
            <SharedDrainRow key={d.beadId} drain={d} onChanged={onChanged} inset={inset} />
          ))}
        </ol>
      )}
      {completed.length > 0 && (
        <div className={variant === "panel" ? "border-t border-line" : ""}>
          <div className={variant === "panel" ? "px-4 py-2" : ""}>
            <Button
              type="button"
              variant="ghost"
              size="sm"
              aria-expanded={showCompleted}
              aria-controls={completedId}
              onClick={() => setShowCompleted((v) => !v)}
              className="-ml-2"
            >
              <ChevronRight
                aria-hidden="true"
                className={cx("size-3.5 transition-transform motion-reduce:transition-none", showCompleted && "rotate-90")}
              />
              Completed ({completed.length})
            </Button>
          </div>
          {showCompleted && (
            <ol
              id={completedId}
              aria-label={`Completed shared drains of ${hubRepoId}`}
              className={cx(listClass, variant === "panel" ? "border-t border-line" : "mt-1.5")}
            >
              {completed.map((d) => (
                <SharedDrainRow key={d.beadId} drain={d} onChanged={onChanged} inset={inset} />
              ))}
            </ol>
          )}
        </div>
      )}
    </div>
  );
}

/** Add drain, plus a by-id Allow when some drain's tracker read failed and its no-auto beads are unknown. */
export function SharedDrainForms({
  hubRepoId,
  drains,
  onChanged,
}: {
  hubRepoId: string;
  drains: readonly HubDrainEntry[];
  onChanged: () => void;
}) {
  const blind = drains.some((d) => !d.progress);
  return (
    <div className="flex flex-col gap-2 lg:flex-row">
      <AddDrain hubRepoId={hubRepoId} onAdded={onChanged} />
      {blind && <ManualAllow hubRepoId={hubRepoId} onAllowed={onChanged} />}
    </div>
  );
}
