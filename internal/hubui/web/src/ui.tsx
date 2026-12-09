// Small shared presentation pieces.
import { useState, type ReactNode } from "react";
import { errorText } from "./api";
import type { ClientInfo } from "./types";
import { isLive } from "./hub";

export function StatusBadge({ client }: { client: ClientInfo | undefined }) {
  const live = isLive(client);
  return <span className={`badge ${live ? "live" : "stale"}`}>{live ? "live" : "stale"}</span>;
}

/** "3m ago"-style text for an RFC 3339 time; empty input renders nothing. */
export function ago(iso: string, now = Date.now()): string {
  if (!iso) return "";
  const t = Date.parse(iso);
  if (Number.isNaN(t)) return iso;
  const s = Math.max(0, Math.round((now - t) / 1000));
  if (s < 60) return `${s}s ago`;
  if (s < 3600) return `${Math.floor(s / 60)}m ago`;
  if (s < 86400) return `${Math.floor(s / 3600)}h ago`;
  return `${Math.floor(s / 86400)}d ago`;
}

export function Ago({ iso }: { iso: string }) {
  if (!iso) return null;
  return <time title={iso}>{ago(iso)}</time>;
}

export function Section({ title, children, count }: { title: string; children: ReactNode; count?: number }) {
  return (
    <section className="card">
      <h2>
        {title}
        {count !== undefined && <span className="count">{count}</span>}
      </h2>
      {children}
    </section>
  );
}

export function Empty({ children }: { children: ReactNode }) {
  return <p className="muted">{children}</p>;
}

/** Runs one async action at a time, tracking busy and error text. */
export function useAction() {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const run = async (fn: () => Promise<unknown>): Promise<boolean> => {
    setBusy(true);
    setError("");
    try {
      await fn();
      return true;
    } catch (err) {
      setError(errorText(err));
      return false;
    } finally {
      setBusy(false);
    }
  };
  return { busy, error, run };
}

export function ErrorText({ error }: { error: string }) {
  return error ? <p className="error">{error}</p> : null;
}
