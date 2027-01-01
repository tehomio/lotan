// Global Terminals: every client's machines and terminals, with start,
// attach, kill and remove. Kill and Remove confirm in a dialog first. A stale
// client is listed read-only.
import { Folder, Plus, Server, SquareTerminal, Tag, Trash2, OctagonX, PlugZap, ChevronRight } from "lucide-react";
import { useCallback, useEffect, useId, useState, type FormEvent, type ReactNode } from "react";
import { api } from "../api";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { isBuildClient, isLive, repoLabel, useHub } from "../hub";
import { Link, pathOf } from "../router";
import { Button, buttonClass, cx, ErrorText, LoadError, Skeleton, useAction, useLoad } from "../ui";
import { TerminalView } from "../TerminalView";
import type { ClientInfo, Terminal, TerminalList } from "../types";

const MUTED = "m-0 text-[0.8125rem] text-muted";

const PILL =
  "inline-flex shrink-0 items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap";

function Pill({ tone, children }: { tone: "ok" | "neutral"; children: ReactNode }) {
  return (
    <span className={cx(PILL, tone === "ok" ? "border-ok/35 bg-ok-tint text-ok" : "border-line bg-neutral-tint text-muted")}>
      <span aria-hidden="true" className={cx("size-1.5 rounded-full", tone === "ok" ? "bg-ok" : "bg-muted")} />
      {children}
    </span>
  );
}

/** hc reports "live" while the program runs and "finished" after it exits. */
const isRunning = (t: Terminal) => t.state === "live";
const isFinished = (t: Terminal) => t.state === "finished";
const nameOf = (t: Terminal) => t.name || t.id;

const FIELD =
  "block h-9 w-full min-w-0 rounded-md border border-line-strong bg-inset px-2.5 text-sm text-fg placeholder:text-subtle focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-focus";
const LABEL = "mb-1 block text-[0.8125rem] font-medium";

function StartForm({ client, list, onStarted }: { client: ClientInfo; list: TerminalList; onStarted: () => void }) {
  const reachable = list.machines.filter((m) => m.reachable);
  const [machine, setMachine] = useState("");
  const [cwd, setCwd] = useState("");
  const [name, setName] = useState("");
  const { busy, error, run } = useAction();
  const ids = { machine: useId(), cwd: useId(), name: useId(), title: useId() };
  const chosen = reachable.find((m) => m.id === machine)?.id || reachable.find((m) => m.local)?.id || reachable[0]?.id || "";

  const submit = async (e: FormEvent) => {
    e.preventDefault();
    if (await run(() => api.startTerminal(client.clientId, chosen, cwd.trim(), name.trim()))) {
      setName("");
      onStarted();
    }
  };
  return (
    <form aria-labelledby={ids.title} onSubmit={submit} className="border-t border-line px-4 py-4">
      <h3 id={ids.title} className="m-0 mb-3 text-sm font-semibold">
        Start a terminal
      </h3>
      {reachable.length === 0 ? (
        <p className={MUTED}>No machine of this client is reachable right now.</p>
      ) : (
        <div className="flex flex-col gap-3 md:flex-row md:items-end">
          <div className="min-w-0 md:w-48">
            <label htmlFor={ids.machine} className={LABEL}>
              Machine
            </label>
            <select id={ids.machine} className={FIELD} value={chosen} onChange={(e) => setMachine(e.target.value)}>
              {reachable.map((m) => (
                <option key={m.id} value={m.id}>
                  {m.name || m.id}
                  {m.local ? " (local)" : ""}
                </option>
              ))}
            </select>
          </div>
          <div className="min-w-0 flex-1">
            <label htmlFor={ids.cwd} className={LABEL}>
              Working directory <span className="font-normal text-muted">(optional)</span>
            </label>
            <input id={ids.cwd} className={cx(FIELD, "font-mono")} placeholder="/src/repo" value={cwd} onChange={(e) => setCwd(e.target.value)} />
          </div>
          <div className="min-w-0 md:w-48">
            <label htmlFor={ids.name} className={LABEL}>
              Name <span className="font-normal text-muted">(optional)</span>
            </label>
            <input id={ids.name} className={FIELD} placeholder="scratch" value={name} onChange={(e) => setName(e.target.value)} />
          </div>
          <Button type="submit" variant="primary" disabled={busy || chosen === ""} aria-busy={busy || undefined} className="h-9">
            <Plus aria-hidden="true" className="size-4" />
            Start terminal
          </Button>
        </div>
      )}
      <div className="mt-2 text-sm">
        <ErrorText error={error} />
      </div>
    </form>
  );
}

function TerminalRow({ client, t, onChanged }: { client: ClientInfo; t: Terminal; onChanged: () => void }) {
  const running = isRunning(t);
  const finished = isFinished(t);
  const where = (
    <>
      <span className="font-mono">{nameOf(t)}</span> on machine <span className="font-mono">{t.machine}</span>
    </>
  );
  return (
    <li className="flex flex-col gap-2 px-4 py-3 md:flex-row md:items-center md:gap-4">
      <div className="min-w-0 flex-1">
        <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
          <span className="min-w-0 font-medium break-words">{nameOf(t)}</span>
          <Pill tone={running ? "ok" : "neutral"}>{t.state || "unknown"}</Pill>
          {t.name && <span className="font-mono text-xs break-all text-muted">{t.id}</span>}
        </div>
        <p className="m-0 mt-1 flex flex-wrap items-center gap-x-3 gap-y-0.5 text-xs text-muted">
          <span className="inline-flex items-center gap-1">
            <Server aria-hidden="true" className="size-3 shrink-0" />
            <span className="sr-only">Machine </span>
            {t.machine}
          </span>
          {(t.bead || t.fleet) && (
            <span className="inline-flex min-w-0 items-center gap-1 font-mono break-all">
              <Tag aria-hidden="true" className="size-3 shrink-0" />
              <span className="sr-only">Bead and fleet </span>
              {[t.bead, t.fleet].filter(Boolean).join(" · ")}
            </span>
          )}
          {t.cwd && (
            <span className="inline-flex min-w-0 items-center gap-1 font-mono break-all">
              <Folder aria-hidden="true" className="size-3 shrink-0" />
              <span className="sr-only">Working directory </span>
              {t.cwd}
            </span>
          )}
        </p>
      </div>
      <div className="flex flex-wrap items-center gap-2 md:justify-end">
        {!finished && (
          <Link
            className={buttonClass("secondary", "sm", "no-underline hover:no-underline")}
            to={pathOf("terminals", client.clientId, t.machine, t.id)}
            aria-label={`Attach ${nameOf(t)}`}
          >
            <SquareTerminal aria-hidden="true" className="size-3.5" />
            Attach
          </Link>
        )}
        {!finished && (
          <ConfirmDialog
            trigger={
              <Button size="sm" variant="ghost" aria-label={`Kill ${nameOf(t)}`} className="hover:text-danger">
                <OctagonX aria-hidden="true" className="size-3.5" />
                Kill
              </Button>
            }
            title={`Kill terminal ${nameOf(t)}?`}
            description={
              <>
                The program in {where} is ended now; anything unsaved in it is lost. The terminal stays listed until you
                remove it.
              </>
            }
            confirmLabel="Kill terminal"
            onConfirm={async () => {
              await api.killTerminal(client.clientId, t.machine, t.id);
              onChanged();
            }}
          />
        )}
        {!running && (
          <ConfirmDialog
            trigger={
              <Button size="sm" variant="ghost" aria-label={`Remove ${nameOf(t)}`} className="hover:text-danger">
                <Trash2 aria-hidden="true" className="size-3.5" />
                Remove
              </Button>
            }
            title={`Remove terminal ${nameOf(t)}?`}
            description={<>Removes {where} and discards its output. This cannot be undone.</>}
            confirmLabel="Remove terminal"
            onConfirm={async () => {
              await api.removeTerminal(client.clientId, t.machine, t.id);
              onChanged();
            }}
          />
        )}
      </div>
    </li>
  );
}

function ClientTerminals({ client, label, version }: { client: ClientInfo; label: string; version: number }) {
  const live = isLive(client);
  const { reconnectVersion } = useHub();
  const [list, setList] = useState<TerminalList | null>(null);
  const headingId = useId();

  const { error: loadError, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        setList(await api.terminals(client.clientId, signal));
      },
      [client.clientId],
    ),
  );
  const load = useCallback(() => void reload(), [reload]);

  useEffect(() => {
    if (live) load();
  }, [live, load, version, reconnectVersion]);

  const count = live && list ? list.terminals.length : undefined;
  return (
    <section aria-labelledby={headingId} className="mb-4 min-w-0 rounded-xl border border-line bg-panel">
      <header className="flex flex-wrap items-center gap-x-3 gap-y-1 border-b border-line px-4 py-3">
        <h2 id={headingId} title={client.repoKey || client.clientId} className="m-0 flex min-w-0 items-center gap-2 text-[0.9375rem] font-semibold">
          <span className="min-w-0 break-all">{label}</span>
          {count !== undefined && (
            <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">
              {count}
              <span className="sr-only"> {count === 1 ? "terminal" : "terminals"}</span>
            </span>
          )}
        </h2>
        <span className="text-xs text-muted">
          <span className="sr-only">Host </span>
          {client.host}
        </span>
        <span className="ml-auto">
          <Pill tone={live ? "ok" : "neutral"}>{live ? "live" : "stale"}</Pill>
        </span>
      </header>
      {!live ? (
        <p className={cx(MUTED, "flex items-center gap-2 px-4 py-4")}>
          <PlugZap aria-hidden="true" className="size-4 shrink-0" />
          The client is stale: terminals are read-only until it reconnects.
        </p>
      ) : loadError ? (
        <div className="px-4 py-3 text-sm">
          <LoadError error={loadError} what={`terminals of ${label}`} onRetry={load} busy={loading} />
        </div>
      ) : !list ? (
        <div role="status" aria-label={`Loading terminals of ${label}…`} className="flex flex-col gap-2 px-4 py-4">
          <Skeleton className="h-10" />
          <Skeleton className="h-10" />
        </div>
      ) : (
        <>
          {list.terminals.length === 0 ? (
            <p className={cx(MUTED, "px-4 py-4")}>No terminals on this client yet.</p>
          ) : (
            <ul className="m-0 list-none divide-y divide-line p-0">
              {list.terminals.map((t) => (
                <TerminalRow key={`${t.machine}/${t.id}`} client={client} t={t} onChanged={load} />
              ))}
            </ul>
          )}
          <StartForm client={client} list={list} onStarted={load} />
        </>
      )}
    </section>
  );
}

export function Terminals() {
  const { clients, terminalsVersion, hub } = useHub();
  const buildClients = clients.filter(isBuildClient);
  // Live clients first: their terminals can be used.
  const ordered = [...buildClients].sort((a, b) => Number(isLive(b)) - Number(isLive(a)));
  return (
    <>
      <header className="mb-4">
        <h1 className="m-0">Terminals</h1>
        <p className={cx(MUTED, "mt-1")}>
          Every loop's terminals across its machines. Attach to work in one; killing or removing asks first.
        </p>
      </header>
      {buildClients.length === 0 ? (
        <div className="flex flex-col items-center gap-2 rounded-xl border border-dashed border-line-strong bg-panel px-4 py-10 text-center">
          <SquareTerminal aria-hidden="true" className="size-6 text-subtle" />
          <p className="m-0 font-medium">{hub ? "No lotan loops are registered with this hub." : "Connecting…"}</p>
        </div>
      ) : (
        ordered.map((c) => (
          <ClientTerminals
            key={c.clientId}
            client={c}
            label={repoLabel(c, buildClients)}
            version={terminalsVersion[c.clientId] ?? 0}
          />
        ))
      )}
    </>
  );
}

export function AttachScreen({ clientId, machine, terminal }: { clientId: string; machine: string; terminal: string }) {
  const { clients, hub } = useHub();
  const client = clients.find((c) => c.clientId === clientId);
  if (!client) {
    return (
      <div className="rounded-xl border border-dashed border-line-strong bg-panel px-4 py-8 text-center">
        <p className="m-0 font-medium">{hub ? "This client is not registered with the hub." : "Connecting…"}</p>
        {hub && (
          <Link to="/terminals" className="mt-2 inline-block text-[0.8125rem]">
            Back to terminals
          </Link>
        )}
      </div>
    );
  }
  return (
    <>
      <header className="mb-3">
        <nav aria-label="Breadcrumb" className="mb-1 text-[0.8125rem]">
          <ol className="m-0 flex list-none flex-wrap items-center gap-1 p-0 text-muted">
            <li>
              <Link to="/terminals">Terminals</Link>
            </li>
            <li aria-hidden="true">
              <ChevronRight className="size-3.5" />
            </li>
            <li className="min-w-0 break-all" title={client.repoKey || clientId}>
              {repoLabel(client, clients)}
            </li>
          </ol>
        </nav>
        <h1 className="m-0 min-w-0 font-mono text-lg break-all">
          {machine}/{terminal}
        </h1>
      </header>
      <TerminalView clientId={clientId} machine={machine} terminal={terminal} readOnly={!isLive(client)} />
    </>
  );
}
