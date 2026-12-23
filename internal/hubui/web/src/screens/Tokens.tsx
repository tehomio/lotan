// Worker, supervisor and admin bearer tokens: list, mint (the secret is shown
// once) and revoke (after a confirmation dialog). Admin-only, like every /api/
// call; the list never carries a secret.
import { Ban, Bot, Check, CircleCheck, Copy, KeyRound, Plus, ShieldAlert, User } from "lucide-react";
import { useCallback, useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from "react";
import { api, errorText } from "../api";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { useHub } from "../hub";
import { Ago, Button, cx, ErrorText, modKey, Skeleton, useAction } from "../ui";
import type { HubTokenInfo, MintTokenResponse, TokenRole } from "../types";

/** Splits "a/b, c/d" (or "*") into trimmed repository names. */
export const parseRepos = (text: string): string[] =>
  text
    .split(/[\s,]+/)
    .map((r) => r.trim())
    .filter(Boolean);

/** Field problems the hub would refuse a mint for (internal/hubserver/tokens.go). */
export function validateMint(name: string, reposText: string, role: TokenRole): { name?: string; repos?: string } {
  const out: { name?: string; repos?: string } = {};
  if (!name.trim()) out.name = "Enter a name for the token.";
  const repos = parseRepos(reposText);
  const bad = repos.find((r) => r !== "*" && !/^[^/\s*]+\/[^/\s*]+$/.test(r));
  if (bad) out.repos = `"${bad}" is not owner/repo or *.`;
  else if (repos.includes("*") && repos.length > 1) out.repos = `"*" cannot be combined with other repositories.`;
  else if (role !== "admin" && repos.length === 0) out.repos = `A ${role} token needs at least one repository, or * for all.`;
  return out;
}

const MUTED = "m-0 text-[0.8125rem] text-muted";
const PILL =
  "inline-flex shrink-0 items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap";
const TONES = {
  ok: "border-ok/35 bg-ok-tint text-ok",
  warn: "border-warn/35 bg-warn-tint text-warn",
  accent: "border-accent/35 bg-accent-tint text-accent",
  neutral: "border-line bg-neutral-tint text-muted",
};

function Pill({ tone, icon: Icon, children }: { tone: keyof typeof TONES; icon: typeof Ban; children: ReactNode }) {
  return (
    <span className={cx(PILL, TONES[tone])}>
      <Icon aria-hidden="true" className="size-3" />
      {children}
    </span>
  );
}

const FIELD =
  "block h-9 w-full min-w-0 rounded-md border bg-inset px-2.5 text-sm text-fg placeholder:text-subtle focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-focus";
const LABEL = "mb-1 block text-[0.8125rem] font-medium";

function Secret({ minted, onDismiss }: { minted: MintTokenResponse; onDismiss: () => void }) {
  const [copy, setCopy] = useState<"idle" | "copied" | "failed">("idle");
  const input = useRef<HTMLInputElement>(null);
  const copyButton = useRef<HTMLButtonElement>(null);
  const titleId = useId();
  const secretId = useId();
  const hintId = useId();

  // A keyboard user lands on Copy instead of wherever the busy form left focus.
  useEffect(() => copyButton.current?.focus(), []);

  const doCopy = async () => {
    try {
      if (!navigator.clipboard) throw new Error("no clipboard");
      await navigator.clipboard.writeText(minted.token);
      setCopy("copied");
    } catch {
      // Plain-http hubs have no Clipboard API: select it for a manual copy.
      setCopy("failed");
      input.current?.focus();
      input.current?.select();
    }
  };

  return (
    <section aria-labelledby={titleId} className="mb-4 rounded-xl border border-warn/50 bg-warn-tint px-4 py-4 text-fg">
      <h2 id={titleId} className="m-0 flex items-center gap-2 text-[0.9375rem] font-semibold">
        <KeyRound aria-hidden="true" className="size-4 text-warn" />
        Copy the secret for {minted.name} now
      </h2>
      <p className="m-0 mt-1 text-[0.8125rem]">
        This is the only time the hub shows it: only a hash is stored. Give it to the {minted.role} as its bearer token.
      </p>
      <label htmlFor={secretId} className="sr-only">
        Token secret
      </label>
      <div className="mt-3 flex flex-col gap-2 sm:flex-row">
        <input
          ref={input}
          id={secretId}
          data-testid="minted-token"
          readOnly
          value={minted.token}
          spellCheck={false}
          autoComplete="off"
          aria-describedby={hintId}
          onFocus={(e) => e.currentTarget.select()}
          className={cx(FIELD, "flex-1 border-line-strong font-mono text-[0.8125rem]")}
        />
        <Button ref={copyButton} variant="primary" className="h-9" onClick={() => void doCopy()}>
          {copy === "copied" ? <Check aria-hidden="true" className="size-4" /> : <Copy aria-hidden="true" className="size-4" />}
          {copy === "copied" ? "Copied" : "Copy"}
        </Button>
      </div>
      <p id={hintId} className="m-0 mt-2 min-h-[1.25rem] text-xs">
        {copy === "copied"
          ? "Copied to the clipboard."
          : copy === "failed"
            ? `This browser blocked the clipboard: the secret is selected, press ${modKey()}+C to copy it.`
            : ""}
      </p>
      <div className="mt-2 flex justify-end">
        <Button onClick={onDismiss}>
          <CircleCheck aria-hidden="true" className="size-4" />I have saved it
        </Button>
      </div>
    </section>
  );
}

function MintForm({ onMinted }: { onMinted: (t: MintTokenResponse) => void }) {
  const [name, setName] = useState("");
  const [repos, setRepos] = useState("");
  const [role, setRole] = useState<TokenRole>("worker");
  const [tried, setTried] = useState(false);
  const { busy, error, run } = useAction();
  const ids = { name: useId(), repos: useId(), role: useId(), nameErr: useId(), reposHint: useId(), reposErr: useId() };
  const problems = tried ? validateMint(name, repos, role) : {};

  const submit = (e: FormEvent) => {
    e.preventDefault();
    setTried(true);
    const found = validateMint(name, repos, role);
    if (found.name || found.repos) {
      document.getElementById(found.name ? ids.name : ids.repos)?.focus();
      return;
    }
    void run(async () => {
      const minted = await api.mintToken(name.trim(), parseRepos(repos), role);
      setName("");
      setRepos("");
      setTried(false);
      onMinted(minted);
    });
  };
  return (
    <form onSubmit={submit} noValidate className="px-4 py-4">
      <div className="[display:grid] grid-cols-1 gap-3 md:grid-cols-[minmax(0,14rem)_minmax(0,1fr)_minmax(0,9rem)_auto] md:items-start">
        <div className="min-w-0">
          <label htmlFor={ids.name} className={LABEL}>
            Name
          </label>
          <input
            id={ids.name}
            value={name}
            onChange={(e) => setName(e.target.value)}
            placeholder="ci-mac"
            autoComplete="off"
            aria-invalid={problems.name ? true : undefined}
            aria-describedby={problems.name ? ids.nameErr : undefined}
            className={cx(FIELD, problems.name ? "border-danger" : "border-line-strong")}
          />
          {problems.name && (
            <p id={ids.nameErr} className="m-0 mt-1 text-xs text-danger">
              {problems.name}
            </p>
          )}
        </div>
        <div className="min-w-0">
          <label htmlFor={ids.repos} className={LABEL}>
            Repositories
            {role === "admin" && <span className="font-normal text-muted"> (optional)</span>}
          </label>
          <input
            id={ids.repos}
            value={repos}
            onChange={(e) => setRepos(e.target.value)}
            placeholder="owner/repo, owner/other or *"
            autoComplete="off"
            spellCheck={false}
            aria-invalid={problems.repos ? true : undefined}
            aria-describedby={cx(ids.reposHint, problems.repos && ids.reposErr)}
            className={cx(FIELD, "font-mono", problems.repos ? "border-danger" : "border-line-strong")}
          />
          {problems.repos && (
            <p id={ids.reposErr} className="m-0 mt-1 text-xs text-danger">
              {problems.repos}
            </p>
          )}
          <p id={ids.reposHint} className="m-0 mt-1 text-xs text-muted">
            {role === "admin"
              ? "An admin token can call this API; with no repositories it covers all (*)."
              : role === "supervisor"
                ? "A supervisor token covers its listed repositories (or *) and cannot call human-only routes."
                : "Comma- or space-separated; * allows every repository."}
          </p>
        </div>
        <div className="min-w-0">
          <label htmlFor={ids.role} className={LABEL}>
            Role
          </label>
          <select
            id={ids.role}
            value={role}
            onChange={(e) => setRole(e.target.value as TokenRole)}
            className={cx(FIELD, "border-line-strong")}
          >
            <option value="worker">worker</option>
            <option value="supervisor">supervisor</option>
            <option value="admin">admin</option>
          </select>
        </div>
        <Button type="submit" variant="primary" disabled={busy} aria-busy={busy || undefined} className="h-9 md:mt-[1.375rem]">
          <Plus aria-hidden="true" className="size-4" />
          Mint token
        </Button>
      </div>
      <div className="mt-2 text-sm">
        <ErrorText error={error} />
      </div>
    </form>
  );
}

const TD = "align-middle max-md:flex max-md:items-baseline max-md:justify-between max-md:gap-3 max-md:border-0 max-md:px-0 max-md:py-0.5";
const LABELLED = "max-md:before:shrink-0 max-md:before:text-xs max-md:before:text-muted max-md:before:content-[attr(data-label)]";

function TokenRow({ token, onRevoke }: { token: HubTokenInfo; onRevoke: () => Promise<void> }) {
  const revoked = Boolean(token.revokedAt);
  const fromConfig = token.source === "config";
  return (
    <tr
      className={cx(
        "max-md:block max-md:border-b max-md:border-line max-md:px-0 max-md:py-3 max-md:last:border-b-0",
        revoked && "text-muted",
      )}
    >
      <th scope="row" className={cx(TD, "text-left text-sm font-semibold normal-case tracking-normal", revoked ? "text-muted" : "text-fg", "max-md:mb-1")}>
        <span className="min-w-0 break-all">{token.name}</span>
        <span className="md:hidden">
          <Status revoked={revoked} />
        </span>
      </th>
      <td className={cx(TD, LABELLED)} data-label="Role">
        {token.role === "admin" ? (
          <Pill tone="warn" icon={ShieldAlert}>
            admin
          </Pill>
        ) : token.role === "supervisor" ? (
          <Pill tone="accent" icon={Bot}>
            supervisor
          </Pill>
        ) : (
          <Pill tone="neutral" icon={User}>
            worker
          </Pill>
        )}
      </td>
      <td className={cx(TD, LABELLED)} data-label="Repositories">
        <span className="flex min-w-0 flex-wrap gap-1 max-md:justify-end">
          {token.repos.map((r) => (
            <span key={r} className="rounded border border-line bg-elevated px-1.5 font-mono text-xs leading-5 break-all">
              {r}
            </span>
          ))}
        </span>
      </td>
      <td className={cx(TD, LABELLED, "text-xs")} data-label="Source">
        {fromConfig ? "auth config" : "minted"}
      </td>
      <td className={cx(TD, LABELLED, "text-xs whitespace-nowrap")} data-label="Created">
        <Ago iso={token.createdAt} />
      </td>
      <td className={cx(TD, LABELLED, "text-xs whitespace-nowrap")} data-label="Last used">
        {token.lastUsedAt ? <Ago iso={token.lastUsedAt} /> : <span className="text-muted">never</span>}
      </td>
      <td className={cx(TD, "max-md:hidden")}>
        <Status revoked={revoked} />
      </td>
      <td className={cx(TD, "md:text-right max-md:mt-2 max-md:justify-end")}>
        {!revoked && (
          <ConfirmDialog
            trigger={
              <Button size="sm" variant="ghost" aria-label={`Revoke ${token.name}`} className="hover:text-danger">
                <Ban aria-hidden="true" className="size-3.5" />
                Revoke
              </Button>
            }
            title={`Revoke token ${token.name}?`}
            description={
              <>
                <p className="m-0">Anything using it is refused from its next request. This cannot be undone.</p>
                {fromConfig && (
                  <p className="m-0 mt-2">
                    It is declared in <span className="font-mono">--auth-config</span>, so it returns on the next hub
                    restart unless you remove it there.
                  </p>
                )}
              </>
            }
            confirmLabel="Revoke token"
            onConfirm={onRevoke}
          />
        )}
      </td>
    </tr>
  );
}

function Status({ revoked }: { revoked: boolean }) {
  return revoked ? (
    <Pill tone="neutral" icon={Ban}>
      revoked
    </Pill>
  ) : (
    <Pill tone="ok" icon={CircleCheck}>
      active
    </Pill>
  );
}

function Panel({ title, count, children }: { title: string; count?: number; children: ReactNode }) {
  const id = useId();
  return (
    <section aria-labelledby={id} className="mb-4 min-w-0 rounded-xl border border-line bg-panel">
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

export function Tokens() {
  const [tokens, setTokens] = useState<HubTokenInfo[] | null>(null);
  const [loadError, setLoadError] = useState("");
  const [minted, setMinted] = useState<MintTokenResponse | null>(null);
  const { connected } = useHub();
  const heading = useRef<HTMLHeadingElement>(null);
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

  // Active tokens first; the hub's order is kept within each group.
  const ordered = tokens && [...tokens].sort((a, b) => Number(Boolean(a.revokedAt)) - Number(Boolean(b.revokedAt)));
  return (
    <>
      <header className="mb-4">
        <h1 ref={heading} tabIndex={-1} className="m-0 outline-none">
          Tokens
        </h1>
        <p className={cx(MUTED, "mt-1")}>
          Bearer tokens for worker loops, managed supervisors and admins. Worker and supervisor tokens are limited to
          their repositories and cannot call human-only routes.
        </p>
      </header>
      <div aria-live="polite">{minted && (
          <Secret
            key={minted.tokenId}
            minted={minted}
            onDismiss={() => {
              setMinted(null);
              heading.current?.focus();
            }}
          />
        )}</div>
      <Panel title="Mint a token">
        <MintForm
          onMinted={(t) => {
            setMinted(t);
            void load();
          }}
        />
      </Panel>
      <Panel title="Tokens" count={tokens?.length}>
        {loadError && (
          <div className="px-4 pt-3 text-sm">
            <ErrorText error={loadError} />
          </div>
        )}
        {ordered === null ? (
          !loadError && (
            <div role="status" aria-label="Loading tokens…" className="flex flex-col gap-2 px-4 py-4">
              <Skeleton className="h-8" />
              <Skeleton className="h-8" />
            </div>
          )
        ) : ordered.length === 0 ? (
          <p className={cx(MUTED, "px-4 py-4")}>No tokens have been minted.</p>
        ) : (
          <div className="px-4 py-1 md:px-2">
            <table className="w-full text-sm max-md:block">
              <thead className="max-md:sr-only">
                <tr>
                  <th scope="col">Name</th>
                  <th scope="col">Role</th>
                  <th scope="col">Repositories</th>
                  <th scope="col">Source</th>
                  <th scope="col">Created</th>
                  <th scope="col">Last used</th>
                  <th scope="col">Status</th>
                  <th scope="col">
                    <span className="sr-only">Actions</span>
                  </th>
                </tr>
              </thead>
              <tbody className="max-md:block">
                {ordered.map((t) => (
                  <TokenRow
                    key={t.tokenId}
                    token={t}
                    onRevoke={async () => {
                      await api.revokeToken(t.tokenId);
                      await load();
                    }}
                  />
                ))}
              </tbody>
            </table>
          </div>
        )}
      </Panel>
    </>
  );
}
