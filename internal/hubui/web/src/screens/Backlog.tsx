// Top-level epics on load and free-text search over a client's tracker
// backlog, as a table on wide screens and stacked rows on phones; on a live
// standalone client each open bead has a one-click Drain.
import { Check, ListPlus, LoaderCircle, Search } from "lucide-react";
import { useCallback, useEffect, useId, useRef, useState, type ChangeEvent, type FormEvent } from "react";
import { api, errorText } from "../api";
import { Button, cx, ErrorText, Skeleton, useAction } from "../ui";
import { control } from "./ActiveWork";
import type { BacklogBead, BacklogSearchResult } from "../types";

const TYPE_TONE: Record<string, string> = {
  epic: "border-accent/35 bg-accent-tint text-accent",
  bug: "border-danger/40 bg-danger-tint text-danger",
};

/** Admits one bead to the client's drain list. */
function QuickDrain({ clientId, bead }: { clientId: string; bead: BacklogBead }) {
  const [done, setDone] = useState(false);
  const { busy, error, run } = useAction();
  return (
    <div className="flex flex-col items-end gap-1">
      <Button
        size="sm"
        variant="secondary"
        disabled={busy || done}
        aria-busy={busy || undefined}
        aria-label={done ? `${bead.id} drained` : `Drain ${bead.id}`}
        onClick={async () => {
          if (await run(() => control("add a drain", () => api.drainAdd(clientId, bead.id)))) setDone(true);
        }}
      >
        {done ? (
          <Check aria-hidden="true" className="size-3.5 text-ok" />
        ) : busy ? (
          <LoaderCircle aria-hidden="true" className="size-3.5 motion-safe:animate-spin" />
        ) : (
          <ListPlus aria-hidden="true" className="size-3.5" />
        )}
        {done ? "Drained" : "Drain"}
      </Button>
      <ErrorText error={error} />
    </div>
  );
}

const TD = "max-md:border-0 max-md:p-0 align-middle";

function BacklogTable({ beads, clientId, canDrain }: { beads: BacklogBead[]; clientId: string; canDrain: boolean }) {
  return (
    <table className="w-full text-sm max-md:block">
      <thead className="max-md:sr-only">
        <tr>
          <th scope="col">Bead</th>
          <th scope="col">Title</th>
          <th scope="col">Type</th>
          <th scope="col">Priority</th>
          <th scope="col">Status</th>
          {canDrain && (
            <th scope="col">
              <span className="sr-only">Actions</span>
            </th>
          )}
        </tr>
      </thead>
      <tbody className="max-md:block">
        {beads.map((b) => (
          <tr
            key={b.id}
            className="hover:bg-hover/60 max-md:flex max-md:flex-wrap max-md:items-center max-md:gap-x-2 max-md:gap-y-1 max-md:border-b max-md:border-line max-md:py-3 max-md:last:border-b-0"
          >
            <td className={cx(TD, "font-mono text-[0.8125rem] whitespace-nowrap")}>{b.id}</td>
            <td className={cx(TD, "max-md:order-first max-md:basis-full")}>
              <span className="font-medium break-words">{b.title}</span>
              {b.labels.length > 0 && (
                <span className="mt-0.5 flex flex-wrap gap-1">
                  {b.labels.map((l) => (
                    <span key={l} className="rounded border border-line bg-elevated px-1.5 text-[0.6875rem] leading-4 text-muted">
                      {l}
                    </span>
                  ))}
                </span>
              )}
            </td>
            <td className={TD}>
              <span
                className={cx(
                  "inline-flex rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold",
                  TYPE_TONE[b.type] ?? "border-line bg-neutral-tint text-muted",
                )}
              >
                {b.type}
              </span>
            </td>
            <td className={cx(TD, "text-xs font-semibold tabular-nums")}>
              <span className="sr-only md:hidden">Priority </span>P{b.priority}
            </td>
            <td className={cx(TD, "text-xs text-muted")}>{b.status}</td>
            {canDrain && (
              <td className={cx(TD, "text-right max-md:ml-auto")}>
                {b.status !== "closed" && <QuickDrain clientId={clientId} bead={b} />}
              </td>
            )}
          </tr>
        ))}
      </tbody>
    </table>
  );
}

export function Backlog({ clientId, live, standalone = true }: {
  clientId: string;
  live: boolean;
  /** Only a standalone (not worker-mode) client takes a quick Drain. */
  standalone?: boolean;
}) {
  const [q, setQ] = useState("");
  const [mode, setMode] = useState<"epics" | "search">("epics");
  const [result, setResult] = useState<BacklogSearchResult | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const reqIdRef = useRef(0);
  const headingId = useId();

  const load = useCallback(
    async (query: string, epicsOnly: boolean) => {
      const id = ++reqIdRef.current;
      setBusy(true);
      setError("");
      setMode(epicsOnly ? "epics" : "search");
      try {
        const res = await api.backlog(clientId, query, 100, epicsOnly);
        if (reqIdRef.current === id) setResult(res);
      } catch (err) {
        if (reqIdRef.current === id) setError(errorText(err));
      } finally {
        if (reqIdRef.current === id) setBusy(false);
      }
    },
    [clientId],
  );

  useEffect(() => {
    setQ("");
    setResult(null);
    setError("");
    if (live) void load("", true);
    return () => {
      reqIdRef.current++;
    };
  }, [clientId, live, load]);

  const onQueryChange = (e: ChangeEvent<HTMLInputElement>) => {
    const next = e.target.value;
    setQ(next);
    if (live && next.trim() === "" && mode === "search") {
      void load("", true);
    }
  };

  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (!live) return;
    const trimmed = q.trim();
    if (trimmed === "") void load("", true);
    else void load(trimmed, false);
  };

  const beads = result?.beads ?? [];
  return (
    <section aria-labelledby={headingId} className="rounded-xl border border-line bg-panel">
      <div className="flex flex-col gap-3 border-b border-line px-4 py-3">
        <h2 id={headingId} className="m-0 flex items-center gap-2 text-[0.9375rem] font-semibold">
          Backlog
          {result && (
            <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">
              {beads.length}
              {result.truncated ? "+" : ""}
            </span>
          )}
        </h2>
        <form role="search" className="flex gap-2" onSubmit={submit}>
          <div className="relative min-w-0 flex-1">
            <Search aria-hidden="true" className="pointer-events-none absolute top-1/2 left-2.5 size-4 -translate-y-1/2 text-muted" />
            <input
              type="search"
              aria-label="Search the backlog"
              placeholder="Search beads (id, title, label)…"
              value={q}
              onChange={onQueryChange}
              disabled={!live}
              className="h-8 w-full rounded-md border border-line-strong bg-inset pr-2.5 pl-8 text-sm text-fg placeholder:text-subtle disabled:opacity-60"
            />
          </div>
          <Button type="submit" variant="primary" disabled={!live || busy}>
            {busy ? "Searching…" : "Search"}
          </Button>
        </form>
      </div>
      <div className="px-4 py-3">
        {!live && <p className="m-0 text-[0.8125rem] text-muted">The client is stale: backlog search needs a live client.</p>}
        <ErrorText error={error} />
        {live && (
          <p className="m-0 mb-2 text-xs font-semibold tracking-wide text-muted uppercase" aria-live="polite">
            {mode === "epics" ? "Top-level epics" : "Search results"}
          </p>
        )}
        {live && busy && !result && (
          <div aria-label="Loading backlog" role="status" className="flex flex-col gap-2 py-1">
            <Skeleton className="h-5 w-3/4" />
            <Skeleton className="h-5 w-2/3" />
            <Skeleton className="h-5 w-1/2" />
          </div>
        )}
        {result &&
          (beads.length === 0 ? (
            <p className="m-0 text-[0.8125rem] text-muted">{mode === "epics" ? "No open top-level epics." : "No beads matched."}</p>
          ) : (
            <BacklogTable beads={beads} clientId={clientId} canDrain={live && standalone} />
          ))}
        {result?.truncated && <p className="m-0 mt-2 text-xs text-muted">More beads matched; refine the query.</p>}
      </div>
    </section>
  );
}
