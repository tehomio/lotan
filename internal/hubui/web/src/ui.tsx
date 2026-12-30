// Small shared presentation pieces and design-system primitives.
import { RotateCw } from "lucide-react";
import {
  forwardRef,
  useCallback,
  useEffect,
  useRef,
  useState,
  useSyncExternalStore,
  type ButtonHTMLAttributes,
  type ReactNode,
} from "react";
import { errorText, isStepUpText, oidcLoginURL } from "./api";
import type { ClientInfo } from "./types";
import { isLive } from "./hub";

/** Joins truthy class names. */
export function cx(...parts: (string | false | null | undefined)[]): string {
  return parts.filter(Boolean).join(" ");
}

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

// One shared clock for every relative timestamp: a single interval runs while
// anything subscribes, instead of a timer per <Ago>.
const TICK_MS = 15_000;
const clockListeners = new Set<() => void>();
let clockNow = Date.now();
let clockTimer: ReturnType<typeof setInterval> | undefined;

function subscribeClock(cb: () => void) {
  clockListeners.add(cb);
  if (clockTimer === undefined) {
    clockNow = Date.now();
    clockTimer = setInterval(() => {
      clockNow = Date.now();
      clockListeners.forEach((l) => l());
    }, TICK_MS);
  }
  return () => {
    clockListeners.delete(cb);
    if (clockListeners.size === 0 && clockTimer !== undefined) {
      clearInterval(clockTimer);
      clockTimer = undefined;
    }
  };
}

/** The current time, re-rendering every 15 seconds. */
export function useNow(): number {
  return useSyncExternalStore(subscribeClock, () => clockNow);
}

/** A live-ticking relative time; the absolute time is in the tooltip and datetime. */
export function Ago({ iso }: { iso: string }) {
  // Subscribing re-renders on each tick; ago() reads the wall clock itself so
  // a first render between ticks is never stale.
  useNow();
  if (!iso) return null;
  return (
    <time dateTime={iso} title={iso}>
      {ago(iso)}
    </time>
  );
}

/** "in 12m"-style text for a future RFC 3339 time, re-rendering with the shared clock; the absolute time is in the tooltip and datetime. */
export function Until({ iso }: { iso: string }) {
  // Subscribing re-renders on each tick; the wall clock is read here, like ago().
  useNow();
  const t = Date.parse(iso);
  if (!iso || Number.isNaN(t)) return null;
  const s = Math.round((t - Date.now()) / 1000);
  const text =
    s <= 0 ? "ending now" : s < 60 ? `in ${s}s` : s < 3600 ? `in ${Math.floor(s / 60)}m` : `in ${Math.floor(s / 3600)}h ${Math.floor((s % 3600) / 60)}m`;
  return (
    <time dateTime={iso} title={iso}>
      {text}
    </time>
  );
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
  return { busy, error, run, clearError: () => setError("") };
}

/**
 * An action's error text. A step-up-required refusal also links to signing in
 * again (a full-page navigation through the identity provider) that returns
 * to this page, where the action can be retried.
 */
export function ErrorText({ error }: { error: string }) {
  if (!error) return null;
  return (
    <p className="error" role="alert">
      {error}
      {isStepUpText(error) && (
        <>
          {" "}
          <a
            href={oidcLoginURL(window.location.pathname + window.location.search, { reauth: true })}
            className="rounded-sm font-medium whitespace-nowrap text-accent underline underline-offset-2 hover:decoration-2 focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-focus"
          >
            Sign in again
          </a>
        </>
      )}
    </p>
  );
}

/**
 * A superseding, abortable load. reload() aborts the previous run's signal and
 * starts load(signal) afresh, tracking whether it is in flight and its error
 * text; unmounting aborts the last run. load must be stable (useCallback) and
 * may set state after awaiting an api call made with signal: an aborted call
 * never resolves, so a superseded or unmounted load cannot land.
 */
export function useLoad(load: (signal: AbortSignal) => Promise<void>) {
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(false);
  const current = useRef<AbortController | null>(null);
  const reload = useCallback(async () => {
    current.current?.abort();
    const ctrl = new AbortController();
    current.current = ctrl;
    setLoading(true);
    try {
      await load(ctrl.signal);
      if (!ctrl.signal.aborted) setError("");
    } catch (err) {
      if (!ctrl.signal.aborted) setError(errorText(err));
    } finally {
      if (current.current === ctrl) setLoading(false);
    }
  }, [load]);
  useEffect(() => () => current.current?.abort(), []);
  return { error, loading, reload };
}

/**
 * A load failure with an inline Retry. what names the thing that failed to
 * load ("release train"), giving each Retry a distinct accessible name. While
 * busy the button is aria-disabled, not disabled, so a keyboard user who
 * pressed it keeps focus on it when the retry fails again.
 */
export function LoadError({
  error,
  what,
  onRetry,
  busy = false,
  className,
}: {
  error: string;
  what: string;
  onRetry: () => void;
  busy?: boolean;
  className?: string;
}) {
  if (!error) return null;
  return (
    <div className={cx("flex flex-wrap items-center gap-x-3 gap-y-1.5", className)}>
      <p className="error m-0 min-w-0 break-words" role="alert">
        {error}
      </p>
      <Button
        size="sm"
        onClick={() => {
          if (!busy) onRetry();
        }}
        aria-disabled={busy || undefined}
        aria-busy={busy || undefined}
        aria-label={`Retry loading ${what}`}
        className="aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
      >
        <RotateCw aria-hidden="true" className={cx("size-3.5", busy && "motion-safe:animate-spin")} />
        Retry
      </Button>
    </div>
  );
}

export type ButtonVariant = "primary" | "secondary" | "ghost" | "danger";
export type ButtonSize = "sm" | "md" | "icon";

const BUTTON_BASE =
  "inline-flex shrink-0 items-center justify-center gap-1.5 rounded-md border font-medium leading-none " +
  "transition-colors duration-100 select-none cursor-pointer " +
  "disabled:cursor-not-allowed disabled:opacity-50 focus-visible:outline-2 focus-visible:outline-offset-2 " +
  "focus-visible:outline-focus";

const BUTTON_VARIANTS: Record<ButtonVariant, string> = {
  primary: "border-accent-solid bg-accent-solid text-on-accent enabled:hover:bg-accent-solid-hover",
  secondary: "border-line-strong bg-elevated text-fg enabled:hover:bg-hover",
  ghost: "border-transparent bg-transparent text-muted enabled:hover:bg-hover enabled:hover:text-fg",
  danger: "border-danger-solid bg-danger-solid text-on-accent enabled:hover:bg-danger-solid-hover",
};

const BUTTON_SIZES: Record<ButtonSize, string> = {
  sm: "h-7 min-w-7 px-2.5 text-[0.8125rem]",
  md: "h-8 min-w-8 px-3 text-sm",
  icon: "size-8 p-0",
};

/** Class names for a design-system button (for links styled as buttons). */
export function buttonClass(variant: ButtonVariant = "secondary", size: ButtonSize = "md", extra = ""): string {
  return cx(BUTTON_BASE, BUTTON_VARIANTS[variant], BUTTON_SIZES[size], extra);
}

type ButtonProps = ButtonHTMLAttributes<HTMLButtonElement> & { variant?: ButtonVariant; size?: ButtonSize };

export const Button = forwardRef<HTMLButtonElement, ButtonProps>(function Button(
  { variant = "secondary", size = "md", className, type = "button", ...rest },
  ref,
) {
  return <button ref={ref} type={type} className={buttonClass(variant, size, className)} {...rest} />;
});

/** A keyboard shortcut hint. */
export function Kbd({ children, className }: { children: ReactNode; className?: string }) {
  return (
    <kbd
      className={cx(
        "inline-flex h-5 min-w-5 items-center justify-center rounded border border-line bg-inset px-1 font-mono text-[0.6875rem] text-muted",
        className,
      )}
    >
      {children}
    </kbd>
  );
}

/** "⌘" on Apple platforms, "Ctrl" elsewhere, for shortcut hints. */
export function modKey(): string {
  const platform =
    (navigator as Navigator & { userAgentData?: { platform?: string } }).userAgentData?.platform ??
    navigator.platform ??
    "";
  return /mac|iphone|ipad/i.test(platform) ? "⌘" : "Ctrl";
}

/** A pulsing placeholder block for loading states. */
export function Skeleton({ className }: { className?: string }) {
  return <div aria-hidden="true" className={cx("rounded-md bg-hover motion-safe:animate-pulse", className)} />;
}
