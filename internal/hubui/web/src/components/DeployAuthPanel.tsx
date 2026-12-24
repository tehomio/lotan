// Repo-level blanket deploy authorization: a compact badge (icon + label, so
// state never rests on color alone) with a live countdown or "No expiry", and
// the panel an operator grants and revokes it from. The hub evaluates the
// grant live against the release train's deploy hold: a held repository shows
// an explicit "Blocked by deploy hold" callout whatever its grant. Grant and
// revoke are human-only on the hub; a refusal is shown as the action's error.
import {
  ChevronRight,
  Infinity as InfinityIcon,
  OctagonPause,
  ShieldCheck,
  ShieldOff,
  ShieldPlus,
  ShieldX,
  Timer,
  TimerOff,
  TriangleAlert,
  type LucideIcon,
} from "lucide-react";
import { useEffect, useId, useRef, useState, type FormEvent } from "react";
import { api } from "../api";
import { useHub } from "../hub";
import { Ago, Button, cx, ErrorText, LoadError, useAction } from "../ui";
import { Pill, type Tone } from "../screens/SharedDrains";
import { ConfirmDialog, MAX_REASON_BYTES } from "./ConfirmDialog";
import type { HubDeployAuthGrantRequest, HubDeployAuthStatus } from "../types";

/** What the badge shows: the grant's state as of now, or the deploy hold over it. */
export type DeployAuthKind = "authorized" | "held" | "none" | "expired" | "revoked";

const KINDS: Record<DeployAuthKind, { label: string; tone: Tone; icon: LucideIcon }> = {
  authorized: { label: "Deploys authorized", tone: "ok", icon: ShieldCheck },
  held: { label: "Blocked by deploy hold", tone: "warn", icon: OctagonPause },
  none: { label: "Not authorized", tone: "neutral", icon: ShieldOff },
  expired: { label: "Authorization expired", tone: "neutral", icon: TimerOff },
  revoked: { label: "Authorization revoked", tone: "neutral", icon: ShieldX },
};

/** Whether the grant is active at now: the hub said so and, unless it never expires, its expiry is still ahead. */
export function grantActive(s: HubDeployAuthStatus, now: number): boolean {
  if (!s.active || !s.grant) return false;
  if (s.grant.noExpiry || !s.grant.expiresAt) return true;
  const t = Date.parse(s.grant.expiresAt);
  return Number.isNaN(t) || t > now;
}

/** The grant's own state at now, ignoring the deploy hold. */
export function grantKind(s: HubDeployAuthStatus, now: number): Exclude<DeployAuthKind, "held"> {
  if (grantActive(s, now)) return "authorized";
  if (s.status === "revoked") return "revoked";
  if (s.status === "expired" || (s.active && s.grant)) return "expired";
  return "none";
}

/** The badge's state at now: the deploy hold wins over any grant. */
export function deployAuthKind(s: HubDeployAuthStatus, now: number): DeployAuthKind {
  return s.deployHold ? "held" : grantKind(s, now);
}

/** "3h 59m", "12m 05s" or "45s": the time left until expiry, never negative. */
export function formatRemaining(ms: number): string {
  const total = Math.max(0, Math.floor(ms / 1000));
  const d = Math.floor(total / 86_400);
  const h = Math.floor((total % 86_400) / 3600);
  const m = Math.floor((total % 3600) / 60);
  const s = total % 60;
  if (d > 0) return `${d}d ${h}h`;
  if (h > 0) return `${h}h ${String(m).padStart(2, "0")}m`;
  if (m > 0) return `${m}m ${String(s).padStart(2, "0")}s`;
  return `${s}s`;
}

/** The wall clock, re-rendering every second while enabled (a countdown is on screen). */
function useSecondClock(enabled: boolean): number {
  const [now, setNow] = useState(() => Date.now());
  useEffect(() => {
    if (!enabled) return;
    setNow(Date.now());
    const t = setInterval(() => setNow(Date.now()), 1000);
    return () => clearInterval(t);
  }, [enabled]);
  return enabled ? now : Date.now();
}

/** Whether s carries an active, expiring grant whose countdown must tick. */
const ticking = (s: HubDeployAuthStatus | null | undefined) =>
  Boolean(s?.active && s.grant && !s.grant.noExpiry && s.grant.expiresAt);

/** The time left on an active grant, or "No expiry". Not a live region: it would announce every second. */
function Remaining({ status, now }: { status: HubDeployAuthStatus; now: number }) {
  const g = status.grant;
  if (!g) return null;
  if (g.noExpiry || !g.expiresAt) {
    return (
      <span className="inline-flex items-center gap-1 text-xs font-medium text-fg">
        <InfinityIcon aria-hidden="true" className="size-3.5 shrink-0 text-muted" />
        No expiry
      </span>
    );
  }
  return (
    <span className="inline-flex items-center gap-1 text-xs font-medium text-fg tabular-nums">
      <Timer aria-hidden="true" className="size-3.5 shrink-0 text-muted" />
      <time dateTime={g.expiresAt} title={`Expires ${g.expiresAt}`}>
        {formatRemaining(Date.parse(g.expiresAt) - now)} left
      </time>
    </span>
  );
}

/**
 * The compact deploy authorization badge: state as icon + label, plus the
 * time left (or "No expiry") on an active grant. grantOnly shows the grant's
 * own state where a separate callout reports the deploy hold.
 */
export function DeployAuthBadge({ status, grantOnly = false }: { status: HubDeployAuthStatus; grantOnly?: boolean }) {
  const now = useSecondClock(ticking(status));
  const kind = grantOnly ? grantKind(status, now) : deployAuthKind(status, now);
  const { label, tone, icon: Icon } = KINDS[kind];
  const showRemaining = grantActive(status, now);
  return (
    <span className="inline-flex flex-wrap items-center gap-x-2 gap-y-1">
      <Pill tone={tone}>
        <Icon aria-hidden="true" className="size-3 shrink-0" />
        <span className="sr-only">Deploy authorization: </span>
        {label}
      </Pill>
      {showRemaining && <Remaining status={status} now={now} />}
    </span>
  );
}

// The grant form's lifetime choices.
const PRESETS = ["1h", "4h", "8h", "24h"] as const;
type Lifetime = (typeof PRESETS)[number] | "custom" | "no-expiry";

const GO_DURATION = /^(?:\d+(?:\.\d+)?(?:ns|us|µs|ms|s|m|h))+$/;
const RFC3339 = /^\d{4}-\d{2}-\d{2}[Tt ]\d{2}:\d{2}:\d{2}(?:\.\d+)?(?:[Zz]|[+-]\d{2}:\d{2})$/;
const UNIT_MS: Record<string, number> = { ns: 1e-6, us: 1e-3, µs: 1e-3, ms: 1, s: 1e3, m: 6e4, h: 3.6e6 };

/**
 * Reads the custom lifetime field: a positive Go duration ("90m", "2h30m") or
 * a future RFC 3339 time. The hub validates again; this only catches typos
 * before a round trip.
 */
export function parseCustomLifetime(
  text: string,
  now = Date.now(),
): { duration: string } | { expiresAt: string } | { error: string } {
  const v = text.trim();
  if (!v) return { error: "Enter a duration such as 90m or an RFC 3339 time." };
  if (GO_DURATION.test(v)) {
    let ms = 0;
    for (const [, n, unit] of v.matchAll(/(\d+(?:\.\d+)?)(ns|us|µs|ms|s|m|h)/g)) ms += Number(n) * UNIT_MS[unit];
    return ms > 0 ? { duration: v } : { error: "The duration must be longer than zero." };
  }
  if (RFC3339.test(v)) {
    const t = Date.parse(v);
    if (Number.isNaN(t)) return { error: `${v} is not a valid time.` };
    return t > now ? { expiresAt: v } : { error: "The expiry must be in the future." };
  }
  return { error: "Use a duration such as 90m or 2h30m, or an RFC 3339 time such as 2026-05-02T09:00:00Z." };
}

const utf8Length = (s: string) => new TextEncoder().encode(s).length;

const INPUT =
  "h-8 w-full min-w-0 rounded-md border border-line-strong bg-inset px-2.5 text-sm text-fg placeholder:text-subtle disabled:opacity-60 aria-invalid:border-danger";

/** The grant form: a lifetime (preset, custom or a confirmed no-expiry) and an optional note. */
function GrantForm({
  hubRepoId,
  replacing,
  disabled,
  onGranted,
}: {
  hubRepoId: string;
  replacing: boolean;
  disabled: boolean;
  onGranted: (next: HubDeployAuthStatus) => void;
}) {
  const [lifetime, setLifetime] = useState<Lifetime>("4h");
  const [custom, setCustom] = useState("");
  const [customError, setCustomError] = useState("");
  const [note, setNote] = useState("");
  const { busy, error, run } = useAction();
  const confirmRef = useRef<HTMLButtonElement>(null);
  const customRef = useRef<HTMLInputElement>(null);
  const legendId = useId();
  const customId = useId();
  const customHintId = useId();
  const noteId = useId();
  const noteHintId = useId();
  const noteTooLong = utf8Length(note) > MAX_REASON_BYTES;
  const trimmedNote = note.trim();

  const grant = async (req: HubDeployAuthGrantRequest) => {
    const next = await api.grantDeployAuth(hubRepoId, trimmedNote ? { ...req, note: trimmedNote } : req);
    setNote("");
    setCustom("");
    onGranted(next);
  };

  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (busy || disabled || noteTooLong) return;
    if (lifetime === "no-expiry") {
      // Never granted from the form itself: the confirmation is the only path.
      confirmRef.current?.click();
      return;
    }
    let req: HubDeployAuthGrantRequest;
    if (lifetime === "custom") {
      const parsed = parseCustomLifetime(custom);
      if ("error" in parsed) {
        setCustomError(parsed.error);
        customRef.current?.focus();
        return;
      }
      req = parsed;
    } else {
      req = { duration: lifetime };
    }
    setCustomError("");
    void run(() => grant(req));
  };

  const submitLabel =
    lifetime === "custom" ? "Grant custom lifetime" : lifetime === "no-expiry" ? "Grant with no expiry…" : `Grant ${lifetime}`;
  const options: [Lifetime, string][] = [...PRESETS.map((p): [Lifetime, string] => [p, p]), ["custom", "Custom"], ["no-expiry", "No expiry"]];

  return (
    <form onSubmit={submit} aria-label={`Grant blanket deploy authorization for ${hubRepoId}`} className="flex flex-col gap-3">
      <fieldset className="m-0 min-w-0 border-0 p-0" aria-describedby={replacing ? `${legendId}-replace` : undefined}>
        <legend id={legendId} className="mb-1.5 p-0 text-[0.8125rem] font-medium">
          Lifetime
        </legend>
        <div className="flex flex-wrap gap-1.5">
          {options.map(([value, text]) => (
            <label
              key={value}
              className={cx(
                "relative inline-flex h-7 cursor-pointer items-center gap-1 rounded-md border px-2.5 text-[0.8125rem] font-medium select-none",
                "has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-2 has-[:focus-visible]:outline-focus",
                "has-[:disabled]:cursor-not-allowed has-[:disabled]:opacity-50",
                lifetime === value
                  ? "border-accent bg-accent-tint text-fg"
                  : "border-line-strong bg-elevated text-fg hover:bg-hover",
              )}
            >
              <input
                type="radio"
                name={`${legendId}-lifetime`}
                value={value}
                checked={lifetime === value}
                disabled={disabled || busy}
                onChange={() => {
                  setLifetime(value);
                  setCustomError("");
                }}
                className="sr-only"
              />
              {lifetime === value && <span aria-hidden="true" className="size-1.5 rounded-full bg-accent" />}
              {value === "no-expiry" && <InfinityIcon aria-hidden="true" className="size-3.5" />}
              {text}
            </label>
          ))}
        </div>
        {replacing && (
          <p id={`${legendId}-replace`} className="m-0 mt-1.5 text-xs text-muted">
            Granting replaces the active authorization.
          </p>
        )}
      </fieldset>
      {lifetime === "custom" && (
        <div className="min-w-0">
          <label htmlFor={customId} className="mb-1 block text-[0.8125rem] font-medium">
            Custom duration or expiry
          </label>
          <input
            ref={customRef}
            id={customId}
            value={custom}
            onChange={(e) => {
              setCustom(e.target.value);
              if (customError) setCustomError("");
            }}
            placeholder="90m, 2h30m or 2026-05-02T09:00:00Z"
            disabled={disabled || busy}
            aria-invalid={customError ? true : undefined}
            aria-describedby={customHintId}
            autoComplete="off"
            spellCheck={false}
            className={cx(INPUT, "font-mono sm:max-w-sm")}
          />
          <p id={customHintId} className={cx("m-0 mt-1 text-xs", customError ? "text-danger" : "text-muted")}>
            {customError || "A Go duration (90m, 2h30m) or an RFC 3339 time in the future."}
          </p>
        </div>
      )}
      {lifetime === "no-expiry" && (
        <p className="m-0 flex items-start gap-1.5 rounded-md border border-warn/45 bg-warn-tint px-2.5 py-1.5 text-xs text-warn">
          <TriangleAlert aria-hidden="true" className="mt-px size-3.5 shrink-0" />
          <span>A grant with no expiry authorizes every deploy until someone revokes it; you confirm it next.</span>
        </p>
      )}
      <div className="min-w-0">
        <label htmlFor={noteId} className="mb-1 block text-[0.8125rem] font-medium">
          Note <span className="font-normal text-muted">(optional)</span>
        </label>
        <input
          id={noteId}
          value={note}
          onChange={(e) => setNote(e.target.value)}
          placeholder="Why deploys may go out unattended"
          disabled={disabled || busy}
          aria-invalid={noteTooLong || undefined}
          aria-describedby={noteHintId}
          className={cx(INPUT, "sm:max-w-md")}
        />
        <p id={noteHintId} className={cx("m-0 mt-1 text-xs", noteTooLong ? "text-danger" : "text-muted")}>
          {noteTooLong ? `Too long: at most ${MAX_REASON_BYTES} bytes.` : "Recorded in the audit log with the grant."}
        </p>
      </div>
      <div className="flex flex-wrap items-center gap-2">
        {lifetime === "no-expiry" ? (
          <ConfirmDialog
            trigger={
              <Button ref={confirmRef} variant="primary" disabled={disabled || busy || noteTooLong}>
                <ShieldPlus aria-hidden="true" className="size-3.5" />
                {submitLabel}
              </Button>
            }
            title="Grant deploy authorization with no expiry?"
            description={
              <>
                Every deploy of <span className="font-mono text-fg break-all">{hubRepoId}</span> is authorized without a
                per-deploy approval until someone revokes it. A deploy hold still blocks deploys.
              </>
            }
            confirmLabel="Grant with no expiry"
            onConfirm={() => grant({ noExpiry: true })}
          />
        ) : (
          <Button type="submit" variant="primary" disabled={disabled || busy || noteTooLong} aria-busy={busy || undefined}>
            <ShieldPlus aria-hidden="true" className="size-3.5" />
            {submitLabel}
          </Button>
        )}
      </div>
      <ErrorText error={error} />
    </form>
  );
}

/** The grant's provenance: who granted it and when, its expiry, its note, or its revocation. */
function GrantDetails({ status, kind }: { status: HubDeployAuthStatus; kind: Exclude<DeployAuthKind, "held"> }) {
  const g = status.grant;
  if (!g || kind === "none") return null;
  return (
    <dl className="m-0 flex flex-wrap gap-x-4 gap-y-1 text-xs text-muted">
      <div className="flex min-w-0 gap-1">
        <dt>Granted by</dt>
        <dd className="m-0 min-w-0 break-all text-fg">
          {g.grantedBy || "unknown"} <Ago iso={g.grantedAt} />
        </dd>
      </div>
      {g.expiresAt && !g.noExpiry && (
        <div className="flex min-w-0 gap-1">
          <dt>{kind === "authorized" ? "Expires" : "Expired"}</dt>
          <dd className="m-0 min-w-0 font-mono break-all text-fg">{g.expiresAt}</dd>
        </div>
      )}
      {g.note && (
        <div className="flex min-w-0 gap-1">
          <dt>Note</dt>
          <dd className="m-0 min-w-0 break-words text-fg">{g.note}</dd>
        </div>
      )}
      {kind === "revoked" && (
        <div className="flex min-w-0 gap-1">
          <dt>Revoked by</dt>
          <dd className="m-0 min-w-0 break-words text-fg">
            {status.revokedBy || "unknown"} <Ago iso={status.revokedAt} />
            {status.revokeNote && <> · {status.revokeNote}</>}
          </dd>
        </div>
      )}
    </dl>
  );
}

/**
 * A repository's blanket deploy authorization with its controls: the grant's
 * state and countdown, a "Blocked by deploy hold" callout while the release
 * train holds deploys, a confirmed Revoke on an active grant, and the grant
 * form behind a disclosure. variant "page" is a standalone section (h2) on the
 * repository page; "card" is a subsection (h4) of an Overview repository card.
 * onChanged gets the hub's fresh status after a grant or revocation. Nothing
 * renders until a status is known.
 */
export function DeployAuthPanel({
  hubRepoId,
  status,
  variant,
  onChanged,
  loadError = "",
  loading = false,
  onRetry,
}: {
  hubRepoId: string;
  status: HubDeployAuthStatus | null;
  variant: "page" | "card";
  onChanged: (next: HubDeployAuthStatus) => void;
  loadError?: string;
  loading?: boolean;
  onRetry?: () => void;
}) {
  const { connected } = useHub();
  const [formOpen, setFormOpen] = useState(false);
  const toggleRef = useRef<HTMLButtonElement>(null);
  const headingId = useId();
  const formId = useId();
  const now = useSecondClock(ticking(status));
  const page = variant === "page";
  const retry = onRetry && <LoadError error={loadError} what="deploy authorization" onRetry={onRetry} busy={loading} />;
  const active = status ? grantKind(status, now) === "authorized" : false;
  // A revocation removes the Revoke button (and its dialog) once the fresh
  // status lands: focus moves to the Grant toggle instead of <body>. Deferred
  // past Radix's own (setTimeout) focus return to the vanished trigger.
  const revokedRef = useRef(false);
  const focusToggle = () => setTimeout(() => toggleRef.current?.focus(), 0);
  useEffect(() => {
    if (active || !revokedRef.current) return;
    revokedRef.current = false;
    focusToggle();
  }, [active]);

  // A failed first load leaves no trace (the release train above reports an
  // unreachable hub); a failed refresh over a shown status offers Retry.
  if (!status) return null;
  const kind = grantKind(status, now);
  const Heading = page ? "h2" : "h4";
  return (
    <section
      aria-labelledby={headingId}
      className={cx(page && "mb-4 rounded-lg border bg-panel p-4", page && (status.deployHold ? "border-warn/50" : "border-line"))}
    >
      <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-2">
        <div className="flex min-w-0 flex-wrap items-center gap-x-3 gap-y-1.5">
          <Heading
            id={headingId}
            className={
              page ? "m-0 text-sm font-semibold" : "m-0 text-xs font-semibold tracking-wide text-muted uppercase"
            }
          >
            Deploy authorization
          </Heading>
          <DeployAuthBadge status={status} grantOnly />
        </div>
        <div className="flex flex-wrap items-center gap-2">
          {active && (
            <ConfirmDialog
              trigger={
                <Button size="sm" variant="secondary" disabled={!connected} aria-label={`Revoke deploy authorization for ${hubRepoId}`}>
                  <ShieldX aria-hidden="true" className="size-3.5" />
                  Revoke
                </Button>
              }
              title="Revoke the blanket deploy authorization?"
              description={
                <>
                  Deploys of <span className="font-mono text-fg break-all">{hubRepoId}</span> need a per-deploy approval
                  again, starting with the next deploy.
                </>
              }
              confirmLabel="Revoke authorization"
              reasonLabel="Note"
              onConfirm={async (note) => {
                const next = await api.revokeDeployAuth(hubRepoId, note);
                revokedRef.current = true;
                onChanged(next);
              }}
            />
          )}
          <Button
            ref={toggleRef}
            size="sm"
            variant={active ? "ghost" : "secondary"}
            aria-expanded={formOpen}
            aria-controls={formId}
            aria-label={active ? `Replace grant of deploy authorization for ${hubRepoId}` : `Grant deploy authorization for ${hubRepoId}`}
            onClick={() => setFormOpen((v) => !v)}
          >
            <ChevronRight
              aria-hidden="true"
              className={cx("size-3.5 transition-transform motion-reduce:transition-none", formOpen && "rotate-90")}
            />
            {active ? "Replace grant" : "Grant"}
          </Button>
        </div>
      </div>
      {status.deployHold && (
        <div
          role="note"
          aria-label="Blocked by deploy hold"
          className="mt-2 flex items-start gap-2 rounded-md border border-warn/45 bg-warn-tint px-2.5 py-1.5 text-[0.8125rem] text-warn"
        >
          <OctagonPause aria-hidden="true" className="mt-0.5 size-4 shrink-0" />
          <p className="m-0 min-w-0 break-words">
            <strong className="font-semibold">Blocked by deploy hold.</strong>{" "}
            {active
              ? "The authorization stays granted, but no deploy goes out until the release train's deploy hold is cleared."
              : "No deploy goes out until the release train's deploy hold is cleared."}
            {status.holdReason && <> Reason: {status.holdReason}</>}
          </p>
        </div>
      )}
      <div className="mt-2">
        <GrantDetails status={status} kind={kind} />
        {kind === "none" && (
          <p className="m-0 text-xs text-muted">Each deploy waits for its own approval. A grant authorizes deploys for a while.</p>
        )}
      </div>
      {retry && <div className="mt-2">{retry}</div>}
      <div id={formId} hidden={!formOpen} className={cx(formOpen && "mt-3 border-t border-line pt-3")}>
        {formOpen && (
          <GrantForm
            hubRepoId={hubRepoId}
            replacing={active}
            disabled={!connected}
            onGranted={(next) => {
              setFormOpen(false);
              focusToggle();
              onChanged(next);
            }}
          />
        )}
      </div>
    </section>
  );
}
