// A repo's drain list in drain order (progress, blockers and the closeout of
// each finished epic), what closed in the last 24 hours and, on a live
// standalone client, the form that admits another bead or epic to the drains.
// A worker-mode client keeps no drain list of its own: its tab shows the hub's
// shared drains for its repository, with their Add, Remove and Allow controls.
import { CircleCheck, ExternalLink, Plus, TriangleAlert } from "lucide-react";
import { useId, useState, type FormEvent, type ReactNode } from "react";
import { api } from "../api";
import { Button, cx, ErrorText, LoadError, useAction } from "../ui";
import { control } from "./ActiveWork";
import { SharedDrainForms, SharedDrainRow } from "./SharedDrains";
import type { DrainCloseout, DrainView, HubDrainEntry, RepoState } from "../types";

type Tone = "ok" | "warn" | "danger" | "neutral" | "accent";

const PILL_TONES: Record<Tone, string> = {
  ok: "border-ok/35 bg-ok-tint text-ok",
  warn: "border-warn/35 bg-warn-tint text-warn",
  danger: "border-danger/40 bg-danger-tint text-danger",
  neutral: "border-line bg-neutral-tint text-muted",
  accent: "border-accent/35 bg-accent-tint text-accent",
};

function Pill({ tone, children }: { tone: Tone; children: ReactNode }) {
  return (
    <span
      className={cx(
        "inline-flex shrink-0 items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap",
        PILL_TONES[tone],
      )}
    >
      {children}
    </span>
  );
}

function Panel({ title, count, children }: { title: string; count?: number; children: ReactNode }) {
  const id = useId();
  return (
    <section aria-labelledby={id} className="mb-4 rounded-xl border border-line bg-panel">
      <h2 id={id} className="m-0 flex items-center gap-2 border-b border-line px-4 py-3 text-[0.9375rem] font-semibold">
        {title}
        {count !== undefined && (
          <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">{count}</span>
        )}
      </h2>
      {children}
    </section>
  );
}

function Progress({ d }: { d: DrainView }) {
  const pct = d.total > 0 ? Math.round((d.closed / d.total) * 100) : 0;
  return (
    <div className="flex w-full max-w-xl items-center gap-3">
      <div
        role="progressbar"
        aria-label={`${d.id} progress`}
        aria-valuemin={0}
        aria-valuemax={d.total}
        aria-valuenow={d.closed}
        aria-valuetext={`${d.closed} of ${d.total} closed`}
        className="h-2 min-w-0 flex-1 overflow-hidden rounded-full bg-line"
      >
        <div className="h-full rounded-full bg-ok" style={{ width: `${pct}%` }} />
      </div>
      <span className="shrink-0 text-xs text-muted tabular-nums">
        {d.closed}/{d.total} closed · {pct}%
      </span>
    </div>
  );
}

// release-failed needs a person; awaiting-release-pr waits on a human merge
// of the release PR; the other stages are the closeout moving on its own.
function closeoutTone(stage: string): Tone {
  if (stage === "release-failed") return "danger";
  if (stage === "awaiting-release-pr") return "warn";
  return "accent";
}

function Closeout({ c }: { c: DrainCloseout }) {
  const tone = closeoutTone(c.stage);
  const links: [string, string | undefined][] = [
    [`PR #${c.prNumber}`, c.prUrl],
    [`release PR #${c.releasePrNumber}`, c.releasePrUrl],
    ["release run", c.releaseRunUrl],
  ];
  return (
    <div
      className={cx(
        "mt-2 flex flex-col gap-1.5 rounded-lg border px-3 py-2",
        tone === "danger" ? "border-danger/40 bg-danger-tint" : "border-line bg-inset",
      )}
    >
      <div className="flex flex-wrap items-center gap-x-3 gap-y-1 text-[0.8125rem]">
        <Pill tone={tone}>
          {tone === "danger" && <TriangleAlert aria-hidden="true" className="size-3" />}
          closeout: {c.stage}
        </Pill>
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
      </div>
      {c.detail && <p className={cx("m-0 text-xs", tone === "danger" ? "text-danger" : "text-muted")}>{c.detail}</p>}
    </div>
  );
}

function Ids({ label, ids, tone }: { label: string; ids: string[]; tone?: "warn" }) {
  if (ids.length === 0) return null;
  return (
    <div className="flex min-w-0 flex-wrap items-baseline gap-x-1.5">
      <dt className={cx("text-xs font-medium", tone === "warn" ? "text-warn" : "text-muted")}>{label}</dt>
      <dd className="m-0 min-w-0 font-mono text-xs break-all">{ids.join(", ")}</dd>
    </div>
  );
}

function DrainItem({ d }: { d: DrainView }) {
  const done = d.done && !d.closeout;
  return (
    <li className="flex gap-3 px-4 py-3">
      <span
        aria-hidden="true"
        className="mt-0.5 flex size-6 shrink-0 items-center justify-center rounded-md bg-hover text-xs font-semibold tabular-nums"
      >
        {d.rank + 1}
      </span>
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <span className="font-mono text-[0.8125rem] font-medium">{d.id}</span>
          <span className={cx("min-w-0 font-medium break-words", done && "text-muted")}>{d.title}</span>
          <Pill tone="neutral">{d.kind}</Pill>
          <Pill tone="neutral">{d.status}</Pill>
          {done && (
            <Pill tone="ok">
              <CircleCheck aria-hidden="true" className="size-3" />
              done
            </Pill>
          )}
        </div>
        <div className="mt-2">
          <Progress d={d} />
        </div>
        <dl className="m-0 mt-2 flex flex-wrap gap-x-4 gap-y-1">
          <div className="flex items-baseline gap-x-1.5">
            <dt className="text-xs font-medium text-muted">Priority</dt>
            <dd className="m-0 text-xs tabular-nums">
              P{d.priority}
              {d.maxPriority != null && <span className="text-muted"> · admits ≤ P{d.maxPriority}</span>}
            </dd>
          </div>
          <div className="flex items-baseline gap-x-1.5">
            <dt className="text-xs font-medium text-muted">Workable</dt>
            <dd className="m-0 text-xs tabular-nums">{d.workable}</dd>
          </div>
          <Ids label="Blocked" ids={d.blocked} />
          <Ids label="Needs human" ids={d.needsHuman} tone="warn" />
          <Ids label="No-auto" ids={d.noAuto ?? []} />
        </dl>
        {d.note && <p className="m-0 mt-1.5 text-[0.8125rem] break-words text-muted">{d.note}</p>}
        {d.closeout && <Closeout c={d.closeout} />}
      </div>
    </li>
  );
}

const INPUT =
  "h-8 min-w-0 rounded-md border border-line-strong bg-inset px-2.5 text-sm text-fg placeholder:text-subtle disabled:opacity-60";

/** Admits a bead or epic to a live standalone client's drain list. */
function AddDrain({ clientId }: { clientId: string }) {
  const [bead, setBead] = useState("");
  const [reason, setReason] = useState("");
  const [result, setResult] = useState("");
  const { busy, error, run } = useAction();
  const beadId = useId();
  const reasonId = useId();
  const submit = async (e: FormEvent) => {
    e.preventDefault();
    const id = bead.trim();
    if (!id) return;
    setResult("");
    await run(() =>
      control("add a drain", async () => {
        const res = await api.drainAdd(clientId, id, reason.trim());
        setResult(
          res?.admitted
            ? `Admitted ${id}; the drain list updates on the client's next push.`
            : `The client did not admit ${id}.`,
        );
        setBead("");
        setReason("");
      }),
    );
  };
  return (
    <Panel title="Add a drain">
      <form onSubmit={submit} className="flex flex-col gap-2 px-4 py-3">
        <div className="flex flex-col gap-2 md:flex-row md:items-end">
          <div className="flex min-w-0 flex-col gap-1 md:w-56">
            <label htmlFor={beadId} className="text-xs font-medium">
              Bead or epic id
            </label>
            <input
              id={beadId}
              value={bead}
              onChange={(e) => setBead(e.target.value)}
              placeholder="e.g. tevel-epic4"
              className={INPUT}
            />
          </div>
          <div className="flex min-w-0 flex-1 flex-col gap-1">
            <label htmlFor={reasonId} className="text-xs font-medium">
              Reason <span className="font-normal text-muted">(optional)</span>
            </label>
            <input
              id={reasonId}
              value={reason}
              maxLength={256}
              onChange={(e) => setReason(e.target.value)}
              placeholder="Recorded with the drain"
              className={INPUT}
            />
          </div>
          <Button type="submit" variant="primary" disabled={busy || !bead.trim()} aria-busy={busy || undefined}>
            <Plus aria-hidden="true" className="size-3.5" />
            Add drain
          </Button>
        </div>
        <ErrorText error={error} />
        {result && (
          <p role="status" className="m-0 flex items-center gap-1.5 text-[0.8125rem] text-ok">
            <CircleCheck aria-hidden="true" className="size-4" />
            {result}
          </p>
        )}
      </form>
    </Panel>
  );
}

/** A worker-mode repository's shared hub drains, as loaded by useHubDrains. */
export interface SharedDrainsLoad {
  hubRepoId: string;
  /** null until the first load lands. */
  drains: HubDrainEntry[] | null;
  error: string;
  loading: boolean;
  reload: () => Promise<void> | void;
}

/**
 * The hub's shared drains in drain order. They live on lotan-server, so the
 * controls do not depend on this worker loop being live; a refused action
 * shows as its error.
 */
function SharedDrainsPanel({ shared }: { shared: SharedDrainsLoad }) {
  const { hubRepoId, drains, error, loading } = shared;
  const reload = () => void shared.reload();
  const loadError = (
    <LoadError error={error && `Shared drains: ${error}`} what="shared drains" onRetry={reload} busy={loading} />
  );
  return (
    <Panel title="Shared drains" count={drains?.length}>
      <p className="m-0 border-b border-line px-4 py-2 text-[0.8125rem] text-muted">
        The hub dispatches these drains for <span className="font-mono break-all text-fg">{hubRepoId}</span> to its
        worker loops.
      </p>
      {drains === null ? (
        error ? (
          <div className="px-4 py-3">{loadError}</div>
        ) : (
          <p role="status" className="m-0 px-4 py-4 text-[0.8125rem] text-muted">
            Loading shared drains…
          </p>
        )
      ) : (
        <>
          {error && <div className="border-b border-line px-4 py-3">{loadError}</div>}
          {drains.length === 0 ? (
            <p className="m-0 px-4 py-4 text-[0.8125rem] text-muted">
              No shared drain: nothing is dispatched for this repository.
            </p>
          ) : (
            <ol aria-label={`Shared drains of ${hubRepoId}`} className="m-0 list-none divide-y divide-line p-0">
              {drains.map((d) => (
                <SharedDrainRow key={d.beadId} drain={d} onChanged={reload} inset="px-4" />
              ))}
            </ol>
          )}
          <div className="border-t border-line px-4 py-3">
            <SharedDrainForms hubRepoId={hubRepoId} drains={drains} onChanged={reload} />
          </div>
        </>
      )}
    </Panel>
  );
}

export function ClosedDrains({ state, clientId, live = false, standalone = true, shared }: {
  state: RepoState | undefined;
  clientId: string;
  live?: boolean;
  /** Only a standalone (not worker-mode) client keeps its own drain list. */
  standalone?: boolean;
  /** A worker-mode client's shared hub drains, shown instead of its local journal's drains. */
  shared?: SharedDrainsLoad;
}) {
  const canAdd = live && standalone;
  if (!state) {
    return (
      <>
        {canAdd && <AddDrain clientId={clientId} />}
        {shared && <SharedDrainsPanel shared={shared} />}
        <p className="m-0 text-muted">This client has pushed no state yet.</p>
      </>
    );
  }
  const drains = [...(state.board?.drains ?? [])].sort((a, b) => a.rank - b.rank);
  const closed = state.closedThisSession;
  return (
    <>
      {canAdd && <AddDrain clientId={clientId} />}
      {shared ? (
        <SharedDrainsPanel shared={shared} />
      ) : (
        <Panel title="Drains" count={drains.length}>
          {drains.length === 0 ? (
            <p className="m-0 px-4 py-4 text-[0.8125rem] text-muted">No drains are set.</p>
          ) : (
            <ol className="m-0 list-none divide-y divide-line p-0">
              {drains.map((d) => (
                <DrainItem key={d.id} d={d} />
              ))}
            </ol>
          )}
        </Panel>
      )}
      <Panel title="Closed (24h)" count={closed.length}>
        {closed.length === 0 ? (
          <p className="m-0 px-4 py-4 text-[0.8125rem] text-muted">Nothing closed in the last 24 hours.</p>
        ) : (
          <ul aria-label="Closed in the last 24 hours" className="m-0 flex list-none flex-wrap gap-1.5 px-4 py-3">
            {closed.map((id) => (
              <li
                key={id}
                className="inline-flex items-center gap-1 rounded-full border border-ok/35 bg-ok-tint px-2.5 font-mono text-xs leading-5 text-ok"
              >
                <CircleCheck aria-hidden="true" className="size-3" />
                {id}
              </li>
            ))}
          </ul>
        )}
      </Panel>
    </>
  );
}
