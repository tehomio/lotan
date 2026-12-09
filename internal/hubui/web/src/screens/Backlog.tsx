// Free-text search over a client's tracker backlog (relayed to the client).
import { useState, type FormEvent } from "react";
import { api } from "../api";
import { Empty, ErrorText, Section, useAction } from "../ui";
import type { BacklogSearchResult } from "../types";

export function Backlog({ clientId, live }: { clientId: string; live: boolean }) {
  const [q, setQ] = useState("");
  const [result, setResult] = useState<BacklogSearchResult | null>(null);
  const { busy, error, run } = useAction();

  const submit = (e: FormEvent) => {
    e.preventDefault();
    void run(async () => setResult(await api.backlog(clientId, q.trim(), 100)));
  };

  return (
    <Section title="Backlog search">
      <form className="row" onSubmit={submit}>
        <input
          type="search"
          placeholder="Search beads (id, title, label)…"
          value={q}
          onChange={(e) => setQ(e.target.value)}
          disabled={!live}
        />
        <button type="submit" disabled={!live || busy}>
          {busy ? "Searching…" : "Search"}
        </button>
      </form>
      {!live && <Empty>The client is stale: backlog search needs a live client.</Empty>}
      <ErrorText error={error} />
      {result &&
        (result.beads.length === 0 ? (
          <Empty>No beads matched.</Empty>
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
