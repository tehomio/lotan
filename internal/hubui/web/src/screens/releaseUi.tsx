// Presentation pieces shared by the Releases tab's panels: the release plan,
// RC qualification and promotion rings (Releases.tsx) and the running release
// (ReleaseRun.tsx).
import { Rocket, type LucideIcon } from "lucide-react";
import type { ReactNode } from "react";
import { cx } from "../ui";
import type { Tone } from "./Dependencies";

export const words = (s: string) => s.replaceAll("_", " ");

export const shortSha = (sha: string) => sha.slice(0, 7);

/** "12m 30s"-style text for a duration in milliseconds. */
export function formatDuration(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  return s % 60 ? `${m}m ${s % 60}s` : `${m}m`;
}

export const H2 = "m-0 flex flex-wrap items-center gap-2 text-[0.9375rem] font-semibold";
export const MUTED = "m-0 text-[0.8125rem] text-muted";

export function Sha({ sha }: { sha: string }) {
  if (!sha) return <span className="text-muted">none</span>;
  return (
    <code title={sha} className="font-mono text-fg">
      {shortSha(sha)}
    </code>
  );
}

export function Panel({
  title,
  icon: Icon,
  headingId,
  badges,
  actions,
  description,
  children,
}: {
  title: string;
  icon: LucideIcon;
  headingId: string;
  badges?: ReactNode;
  actions?: ReactNode;
  description?: ReactNode;
  children: ReactNode;
}) {
  return (
    <section aria-labelledby={headingId} className="min-w-0 rounded-xl border border-line bg-panel">
      <header className="flex flex-wrap items-start justify-between gap-x-3 gap-y-2 border-b border-line px-4 py-3">
        <div className="min-w-0 flex-1">
          <h2 id={headingId} className={H2}>
            <Icon aria-hidden="true" className="size-4 text-muted" />
            {title}
            {badges}
          </h2>
          {description && <div className={cx(MUTED, "mt-1")}>{description}</div>}
        </div>
        {actions && <div className="flex flex-wrap items-center gap-2">{actions}</div>}
      </header>
      {children}
    </section>
  );
}

export function Banner({ tone, icon: Icon, title, children }: { tone: "warn" | "danger" | "neutral"; icon: LucideIcon; title: ReactNode; children?: ReactNode }) {
  const colors = {
    danger: ["border-danger/45 bg-danger-tint", "text-danger"],
    warn: ["border-warn/45 bg-warn-tint", "text-warn"],
    neutral: ["border-line bg-neutral-tint", "text-fg"],
  }[tone];
  return (
    <div role="status" className={cx("flex items-start gap-3 rounded-lg border px-3 py-2.5 text-[0.8125rem]", colors[0])}>
      <Icon aria-hidden="true" className={cx("mt-0.5 size-4 shrink-0", colors[1])} />
      <div className="min-w-0 flex-1">
        <p className={cx("m-0 font-semibold", colors[1])}>{title}</p>
        {children && <div className="m-0 mt-0.5 break-words text-fg">{children}</div>}
      </div>
    </div>
  );
}

/** An inline state that is neither data nor a failure: standalone, unsupported, empty. */
export function Notice({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div role="status" className="rounded-xl border border-dashed border-line-strong bg-panel px-4 py-8 text-center">
      <Rocket aria-hidden="true" className="mx-auto size-6 text-subtle" />
      <p className="m-0 mt-2 font-medium">{title}</p>
      <p className={cx(MUTED, "mx-auto mt-1 max-w-prose")}>{children}</p>
    </div>
  );
}

/** A labelled bar: value against max, with the text screen readers hear. */
export function Meter({ label, value, max, valueText, tone }: { label: string; value: number; max: number; valueText: string; tone: Tone }) {
  const pct = max > 0 ? Math.min(100, Math.round((Math.min(value, max) / max) * 100)) : 0;
  const fill = { ok: "bg-ok", warn: "bg-warn", danger: "bg-danger", accent: "bg-accent", neutral: "bg-subtle" }[tone];
  return (
    <span
      role="meter"
      aria-label={label}
      aria-valuemin={0}
      aria-valuemax={max}
      aria-valuenow={Math.min(value, max)}
      aria-valuetext={valueText}
      className="relative block h-1.5 w-full min-w-16 overflow-hidden rounded-full bg-neutral-tint"
    >
      <span className={cx("absolute inset-y-0 left-0 rounded-full", fill)} style={{ width: `${pct}%` }} />
    </span>
  );
}

export function Fact({ term, children }: { term: string; children: ReactNode }) {
  return (
    <div className="flex min-w-0 flex-wrap items-center gap-x-1.5">
      <dt className="text-muted">{term}</dt>
      <dd className="m-0 min-w-0 break-words text-fg">{children}</dd>
    </div>
  );
}
