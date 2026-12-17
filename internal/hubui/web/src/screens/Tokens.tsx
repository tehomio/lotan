// Worker and admin bearer tokens: list, mint (the secret is shown once) and
// revoke. Admin-only, like every /api/ call; the list never carries a secret.
import { useCallback, useEffect, useState, type FormEvent } from "react";
import { api, errorText } from "../api";
import { useHub } from "../hub";
import { Ago, Empty, ErrorText, Section, useAction } from "../ui";
import type { HubTokenInfo, MintTokenResponse } from "../types";

/** Splits "a/b, c/d" (or "*") into trimmed repository names. */
export const parseRepos = (text: string): string[] =>
  text
    .split(/[\s,]+/)
    .map((r) => r.trim())
    .filter(Boolean);

function Secret({ minted, onDismiss }: { minted: MintTokenResponse; onDismiss: () => void }) {
  const [copied, setCopied] = useState(false);
  const copy = () => {
    void navigator.clipboard?.writeText(minted.token).then(() => setCopied(true));
  };
  return (
    <div className="banner" role="alert">
      <p>
        Token <strong>{minted.name}</strong> minted. Copy it now: this is the only time the secret is shown.
      </p>
      <p>
        <code className="mono" data-testid="minted-token">
          {minted.token}
        </code>
      </p>
      <div className="row">
        <button type="button" onClick={copy}>
          {copied ? "Copied" : "Copy"}
        </button>
        <button type="button" onClick={onDismiss}>
          I have saved it
        </button>
      </div>
    </div>
  );
}

function MintForm({ onMinted }: { onMinted: (t: MintTokenResponse) => void }) {
  const [name, setName] = useState("");
  const [repos, setRepos] = useState("");
  const [role, setRole] = useState<"worker" | "admin">("worker");
  const { busy, error, run } = useAction();
  const submit = (e: FormEvent) => {
    e.preventDefault();
    void run(async () => {
      const minted = await api.mintToken(name.trim(), parseRepos(repos), role);
      setName("");
      setRepos("");
      onMinted(minted);
    });
  };
  return (
    <form onSubmit={submit}>
      <div className="row">
        <label>
          Name <input value={name} onChange={(e) => setName(e.target.value)} placeholder="ci-mac" required />
        </label>
        <label>
          Repositories{" "}
          <input
            value={repos}
            onChange={(e) => setRepos(e.target.value)}
            placeholder="owner/repo, owner/other or *"
            required={role === "worker"}
          />
        </label>
        <label>
          Role{" "}
          <select value={role} onChange={(e) => setRole(e.target.value as "worker" | "admin")}>
            <option value="worker">worker</option>
            <option value="admin">admin</option>
          </select>
        </label>
        <button type="submit" disabled={busy || !name.trim()}>
          Mint token
        </button>
      </div>
      <ErrorText error={error} />
    </form>
  );
}

function TokenRow({ token, onRevoke, busy }: { token: HubTokenInfo; onRevoke: () => void; busy: boolean }) {
  const revoked = Boolean(token.revokedAt);
  return (
    <tr className={revoked ? "done" : ""}>
      <td>{token.name}</td>
      <td>{token.role}</td>
      <td className="mono">{token.repos.join(", ")}</td>
      <td>{token.source}</td>
      <td>
        <Ago iso={token.createdAt} />
      </td>
      <td>{token.lastUsedAt ? <Ago iso={token.lastUsedAt} /> : <span className="muted">never</span>}</td>
      <td>{revoked ? <span className="badge stale">revoked</span> : <span className="badge live">active</span>}</td>
      <td className="actions">
        {!revoked && (
          <button
            type="button"
            disabled={busy}
            onClick={onRevoke}
            title={token.source === "config" ? "Declared in --auth-config: it returns on the next restart unless removed there" : ""}
          >
            Revoke
          </button>
        )}
      </td>
    </tr>
  );
}

export function Tokens() {
  const [tokens, setTokens] = useState<HubTokenInfo[] | null>(null);
  const [loadError, setLoadError] = useState("");
  const [minted, setMinted] = useState<MintTokenResponse | null>(null);
  const { busy, error, run } = useAction();
  const { connected } = useHub();
  const load = useCallback(async () => {
    try {
      setTokens((await api.tokens()).tokens ?? []);
      setLoadError("");
    } catch (err) {
      setLoadError(errorText(err));
    }
  }, []);
  useEffect(() => {
    void load();
  }, [load, connected]);

  return (
    <>
      <h1>Tokens</h1>
      <p className="muted small">
        Per-worker bearer tokens for <code className="mono">lotan loop</code> worker mode. A worker token is limited to
        its repositories and cannot call this API.
      </p>
      {minted && <Secret minted={minted} onDismiss={() => setMinted(null)} />}
      <Section title="Mint a token">
        <MintForm
          onMinted={(t) => {
            setMinted(t);
            void load();
          }}
        />
      </Section>
      <Section title="Tokens" count={tokens?.length}>
        <ErrorText error={loadError || error} />
        {tokens === null ? null : tokens.length === 0 ? (
          <Empty>No tokens have been minted.</Empty>
        ) : (
          <table>
            <thead>
              <tr>
                <th>Name</th>
                <th>Role</th>
                <th>Repositories</th>
                <th>Source</th>
                <th>Created</th>
                <th>Last used</th>
                <th>Status</th>
                <th />
              </tr>
            </thead>
            <tbody>
              {tokens.map((t) => (
                <TokenRow
                  key={t.tokenId}
                  token={t}
                  busy={busy}
                  onRevoke={() => void run(async () => {
                    await api.revokeToken(t.tokenId);
                    await load();
                  })}
                />
              ))}
            </tbody>
          </table>
        )}
      </Section>
    </>
  );
}
