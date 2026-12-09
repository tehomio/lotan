// Top-level epics on load and free-text search over a client's tracker backlog.
import { useCallback, useEffect, useRef, useState, type ChangeEvent, type FormEvent } from "react";
import { api, errorText } from "../api";
import { Empty, ErrorText, Section } from "../ui";
import type { BacklogSearchResult } from "../types";

export function Backlog({ clientId, live }: { clientId: string; live: boolean }) {
  const [q, setQ] = useState("");
  const [mode, setMode] = useState<"epics" | "search">("epics");
  const [result, setResult] = useState<BacklogSearchResult | null>(null);
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const reqIdRef = useRef(0);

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

  return (
    <Section title="Backlog">
      <form className="row" onSubmit={submit}>
        <input
          type="search"
          placeholder="Search beads (id, title, label)…"
          value={q}
          onChange={onQueryChange}
          disabled={!live}
        />
        <button type="submit" disabled={!live || busy}>
          {busy ? "Searching…" : "Search"}
        </button>
      </form>
      {!live && <Empty>The client is stale: backlog search needs a live client.</Empty>}
      <ErrorText error={error} />
      {live && <p className="muted small">{mode === "epics" ? "Top-level epics" : "Search results"}</p>}
      {live && busy && !result && <Empty>Loading…</Empty>}
      {result &&
        (result.beads.length === 0 ? (
          <Empty>{mode === "epics" ? "No open top-level epics." : "No beads matched."}</Empty>
        ) : (
          <table>
            <thead>
              <tr>
                <th>Bead</th>
                <th>Title</th>
                <th>Type</th>
                <th>Priority</th>
                <th>Status</th>
                <th>Labels</th>
              </tr>
            </thead>
            <tbody>
              {result.beads.map((b) => (
                <tr key={b.id}>
                  <td className="mono">{b.id}</td>
                  <td>{b.title}</td>
                  <td>{b.type}</td>
                  <td>P{b.priority}</td>
                  <td>{b.status}</td>
                  <td className="small">{b.labels.join(", ")}</td>
                </tr>
              ))}
            </tbody>
          </table>
        ))}
      {result?.truncated && <p className="muted small">More beads matched; refine the query.</p>}
    </Section>
  );
}
