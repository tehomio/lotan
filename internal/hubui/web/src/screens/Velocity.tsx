// Read-only DevOps velocity of one hub repository: SLO and CI KPIs over a
// window, per-run execution and queue-wait trends with change-point markers
// (an accessible SVG chart with a table fallback), confirmed regressions and
// the top flaky tests. Every call is a GET; a devops event re-fetches. A hub
// without a DevOps store answers 501 unsupported, shown as an informational
// state, never as an error.
import {
  Activity,
  ChartLine,
  Info,
  OctagonAlert,
  RotateCw,
  Table2,
  TestTubeDiagonal,
  TriangleAlert,
  type LucideIcon,
} from "lucide-react";
import { useCallback, useEffect, useId, useRef, useState, type ReactNode } from "react";
import { api, ApiError } from "../api";
import { useHub } from "../hub";
import { Ago, Button, cx, Empty, LoadError, Skeleton, useLoad } from "../ui";
import { niceTicks, useWidth } from "./Benchmarks";
import type {
  DevOpsChangePoint,
  DevOpsFlake,
  DevOpsRegression,
  DevOpsSeries,
  DevOpsSLO,
  DevOpsSummary,
  DevOpsWindow,
} from "../types";

const WINDOWS: readonly [DevOpsWindow, string][] = [
  ["7d", "7 days"],
  ["14d", "14 days"],
  ["30d", "30 days"],
];

const windowText = (w: DevOpsWindow) => WINDOWS.find(([k]) => k === w)?.[1] ?? w;

/** A compact duration: 850ms, 4.2s, 42s, 4m 10s, 1h 5m. */
export function duration(ms: number): string {
  if (!(ms > 0)) return "0s";
  if (ms < 1000) return `${Math.round(ms)}ms`;
  if (ms < 10_000) return `${(ms / 1000).toFixed(1)}s`;
  const t = Math.round(ms / 1000);
  if (t < 60) return `${t}s`;
  const m = Math.floor(t / 60);
  const s = t % 60;
  if (m < 60) return s ? `${m}m ${s}s` : `${m}m`;
  const h = Math.floor(m / 60);
  return m % 60 ? `${h}h ${m % 60}m` : `${h}h`;
}

const pct = (v: number, digits = 0) => `${(v * 100).toFixed(digits)}%`;
const signedPct = (v: number) => `${v > 0 ? "+" : v < 0 ? "−" : ""}${Math.abs(v).toFixed(1)}%`;
const shortSha = (sha: string) => sha.slice(0, 7);
const day = (iso: string) => {
  const t = Date.parse(iso);
  return Number.isNaN(t) ? iso : new Date(t).toLocaleDateString("en-US", { month: "short", day: "numeric", timeZone: "UTC" });
};
const minutes = (v: number) => `${v.toFixed(v >= 10 ? 0 : 1)} min`;

const KIND_LABELS: Record<string, string> = {
  ci_latency: "CI execution time",
  ci_queue: "Queue wait",
  job_latency: "Job time",
  suite_latency: "Suite time",
  test_latency: "Test time",
  cache_hit: "Cache hit rate",
  factory_velocity: "Factory velocity",
};
const LATENCY_KINDS = new Set(["ci_latency", "ci_queue", "job_latency", "suite_latency", "test_latency"]);

/** A regression's before/after value in its kind's unit. */
function kindValue(kind: string, v: number): string {
  if (LATENCY_KINDS.has(kind)) return duration(v);
  if (kind === "cache_hit") return pct(v, 1);
  return Number(v.toPrecision(3)).toLocaleString("en-US");
}

type Tone = "ok" | "warn" | "danger" | "neutral";

const PILL_TONES: Record<Tone, string> = {
  ok: "border-ok/35 bg-ok-tint text-ok",
  warn: "border-warn/35 bg-warn-tint text-warn",
  danger: "border-danger/40 bg-danger-tint text-danger",
  neutral: "border-line bg-neutral-tint text-muted",
};

function Pill({ tone, icon: Icon, children }: { tone: Tone; icon?: LucideIcon; children: ReactNode }) {
  return (
    <span
      className={cx(
        "inline-flex shrink-0 items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap",
        PILL_TONES[tone],
      )}
    >
      {Icon && <Icon aria-hidden="true" className="size-3" />}
      {children}
    </span>
  );
}

function SeverityPill({ severity }: { severity: string }) {
  if (severity === "critical") {
    return (
      <Pill tone="danger" icon={OctagonAlert}>
        critical
      </Pill>
    );
  }
  return (
    <Pill tone={severity === "warn" ? "warn" : "neutral"} icon={TriangleAlert}>
      {severity || "unknown"}
    </Pill>
  );
}

const H2 = "m-0 flex items-center gap-2 text-[0.9375rem] font-semibold";
const MUTED = "m-0 text-[0.8125rem] text-muted";

function Panel({
  title,
  icon: Icon,
  count,
  description,
  actions,
  children,
}: {
  title: string;
  icon: LucideIcon;
  count?: number;
  description?: ReactNode;
  actions?: ReactNode;
  children: ReactNode;
}) {
  const id = useId();
  return (
    <section aria-labelledby={id} className="min-w-0 rounded-xl border border-line bg-panel">
      <header className="flex flex-wrap items-start justify-between gap-x-4 gap-y-2 border-b border-line px-4 py-3">
        <div className="min-w-0">
          <h2 id={id} className={H2}>
            <Icon aria-hidden="true" className="size-4 text-muted" />
            {title}
            {count !== undefined && (
              <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">{count}</span>
            )}
          </h2>
          {description && <p className={cx(MUTED, "mt-1")}>{description}</p>}
        </div>
        {actions}
      </header>
      {children}
    </section>
  );
}

// ---------------------------------------------------------------------------
// KPI strip

/** The SLOs with enough samples to judge. */
const judged = (slos: DevOpsSLO[]) => slos.filter((s) => !s.insufficient);

function Kpi({ label, value, detail, tone = "neutral" }: { label: string; value: string; detail: ReactNode; tone?: Tone }) {
  return (
    <div className="flex min-w-0 flex-col gap-0.5 rounded-lg border border-line bg-panel px-3 py-2.5">
      <dt className="text-xs text-muted">{label}</dt>
      <dd
        className={cx(
          "m-0 text-xl font-semibold tabular-nums",
          tone === "danger" ? "text-danger" : tone === "warn" ? "text-warn" : tone === "ok" ? "text-ok" : "text-fg",
        )}
      >
        {value}
      </dd>
      <dd className="m-0 text-xs break-words text-muted">{detail}</dd>
    </div>
  );
}

function KpiStrip({ summary }: { summary: DevOpsSummary }) {
  const slos = judged(summary.slos);
  const breached = slos.filter((s) => s.breached).length;
  const worst = slos.reduce<DevOpsSLO | null>((w, s) => (!w || s.complianceRatio < w.complianceRatio ? s : w), null);
  const budget = slos.reduce<number | null>((b, s) => (b === null ? s.errorBudgetRemaining : Math.min(b, s.errorBudgetRemaining)), null);
  const noSlo = summary.slos.length === 0 ? "No SLOs configured" : "Too few runs to judge";
  return (
    <section aria-label="Velocity indicators">
    <dl className="m-0 [display:grid] grid-cols-2 gap-3 md:grid-cols-3 xl:grid-cols-6">
      <Kpi
        label="SLO compliance"
        value={worst ? pct(worst.complianceRatio, 1) : "—"}
        tone={!worst ? "neutral" : breached > 0 ? "danger" : "ok"}
        detail={
          worst
            ? `${slos.length - breached} of ${slos.length} met${breached ? ` · ${breached} breached` : ""} · target ${pct(worst.targetCompliance)}`
            : noSlo
        }
      />
      <Kpi
        label="Error budget left"
        value={budget === null ? "—" : pct(budget)}
        tone={budget === null ? "neutral" : budget <= 0 ? "danger" : budget < 0.25 ? "warn" : "ok"}
        detail={budget === null ? noSlo : budget <= 0 ? "Exhausted (lowest SLO)" : "Lowest across SLOs"}
      />
      <Kpi label="CI execution p90" value={duration(summary.run.p90Ms)} detail={`p50 ${duration(summary.run.p50Ms)} · queue excluded`} />
      <Kpi label="Queue wait p90" value={duration(summary.queue.p90Ms)} detail={`p50 ${duration(summary.queue.p50Ms)}`} />
      <Kpi
        label="Cache hit"
        value={summary.cacheHitRatio === null ? "—" : pct(summary.cacheHitRatio)}
        detail={summary.cacheHitRatio === null ? "No run reported a cache result" : "Mean across runs"}
      />
      <Kpi
        label="Flake waste"
        value={minutes(summary.flakeWasteMinutes)}
        tone={summary.flakeWasteMinutes > 0 ? "warn" : "neutral"}
        detail={`${summary.flakyExecutions} flaky of ${summary.testExecutions} executions · rerun ${pct(summary.rerunRate)}`}
      />
    </dl>
    </section>
  );
}

// ---------------------------------------------------------------------------
// Trend chart

/** Axis unit for a maximum in ms, so ticks land on round minutes, seconds or ms. */
function axisUnit(maxMs: number): { div: number; suffix: string } {
  if (maxMs >= 120_000) return { div: 60_000, suffix: "m" };
  if (maxMs >= 2_000) return { div: 1_000, suffix: "s" };
  return { div: 1, suffix: "ms" };
}

/** The SLO line of a chart: the SLO-evaluated window p90 and its verdict. */
interface Overlay {
  value: number;
  label: string;
  tone: Tone;
}

function overlayOf(slo: DevOpsSLO | undefined, p90: number): Overlay {
  if (!slo || slo.insufficient) {
    return { value: p90, label: `p90 ${duration(p90)}${slo ? " · SLO needs more runs" : " · no SLO"}`, tone: "neutral" };
  }
  return slo.breached
    ? { value: slo.p90Ms, label: `SLO breached · p90 ${duration(slo.p90Ms)} · ${pct(slo.complianceRatio)} < ${pct(slo.targetCompliance)}`, tone: "danger" }
    : { value: slo.p90Ms, label: `SLO met · p90 ${duration(slo.p90Ms)} · ${pct(slo.complianceRatio)} ≥ ${pct(slo.targetCompliance)}`, tone: "ok" };
}

const OVERLAY_STROKE: Record<Tone, string> = {
  ok: "stroke-ok",
  warn: "stroke-warn",
  danger: "stroke-danger",
  neutral: "stroke-line-strong",
};

const changeText = (cp: DevOpsChangePoint) =>
  `${cp.regression ? "Regression" : "Improvement"} ${signedPct(cp.deltaPct)} (${duration(cp.beforeMean)} → ${duration(cp.afterMean)}) at ${shortSha(cp.firstBadSha)}`;

function TrendChart({ title, series, overlay }: { title: string; series: DevOpsSeries; overlay: Overlay }) {
  const wrap = useRef<HTMLDivElement>(null);
  const titleId = useId();
  const descId = useId();
  const W = Math.max(260, useWidth(wrap, 640));
  const compact = W < 480;
  const H = compact ? 180 : 200;
  const PAD = { l: 44, r: 12, t: 22, b: 24 };
  const pts = series.points;
  const n = pts.length;
  const max = Math.max(overlay.value, ...pts.map((p) => p.value), 0);
  const unit = axisUnit(max);
  const ticks = niceTicks(max / unit.div, compact ? 3 : 4);
  const top = (ticks[ticks.length - 1] || 1) * unit.div;
  const plotW = W - PAD.l - PAD.r;
  const x = (i: number) => PAD.l + (n <= 1 ? plotW / 2 : (i / (n - 1)) * plotW);
  const y = (v: number) => PAD.t + (1 - v / top) * (H - PAD.t - PAD.b);
  const line = pts.map((p, i) => `${x(i).toFixed(1)},${y(p.value).toFixed(1)}`).join(" ");
  const latest = pts[n - 1];
  const desc =
    `${n} runs from ${day(pts[0]?.at ?? "")} to ${day(latest?.at ?? "")}` +
    (latest ? `; latest ${duration(latest.value)}` : "") +
    `; ${overlay.label}` +
    (series.changePoints.length
      ? `; ${series.changePoints.length} change point${series.changePoints.length === 1 ? "" : "s"}: ${series.changePoints.map(changeText).join("; ")}`
      : "; no change points") +
    ".";
  return (
    <figure className="m-0 min-w-0">
      <figcaption className="mb-1 flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
        <span id={titleId} className="text-sm font-semibold">
          {title}
        </span>
        <span aria-hidden="true" className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted">
          <span className="inline-flex items-center gap-1.5">
            <svg width="18" height="10" viewBox="0 0 18 10">
              <line x1="1" x2="17" y1="5" y2="5" className="stroke-accent" strokeWidth="2" />
            </svg>
            Per run
          </span>
          <span className="inline-flex items-center gap-1.5">
            <svg width="18" height="10" viewBox="0 0 18 10">
              <line x1="1" x2="17" y1="5" y2="5" className={OVERLAY_STROKE[overlay.tone]} strokeWidth="1.5" strokeDasharray="5 3" />
            </svg>
            {overlay.label}
          </span>
          {series.changePoints.length > 0 && (
            <span className="inline-flex items-center gap-1.5">
              <svg width="10" height="10" viewBox="0 0 10 10">
                <path d="M5 9 L1 1 L9 1 Z" className="fill-danger" />
              </svg>
              Change point
            </span>
          )}
        </span>
      </figcaption>
      <div ref={wrap} className="w-full">
        <svg
          className="block max-w-full"
          width={W}
          height={H}
          viewBox={`0 0 ${W} ${H}`}
          role="img"
          aria-labelledby={titleId}
          aria-describedby={descId}
        >
          <desc id={descId}>{desc}</desc>
          {ticks.map((t) => (
            <g key={t}>
              <line className="stroke-line" x1={PAD.l} x2={W - PAD.r} y1={y(t * unit.div)} y2={y(t * unit.div)} />
              <text className="fill-muted text-[11px] tabular-nums" x={PAD.l - 6} y={y(t * unit.div) + 4} textAnchor="end">
                {`${Number(t.toPrecision(6))}${unit.suffix}`}
              </text>
            </g>
          ))}
          <line className="stroke-line-strong" x1={PAD.l} x2={W - PAD.r} y1={y(0)} y2={y(0)} />
          {n > 0 && (
            <>
              <text className="fill-muted text-[11px]" x={PAD.l} y={H - 6} textAnchor="start">
                {day(pts[0].at)}
              </text>
              {n > 1 && (
                <text className="fill-muted text-[11px]" x={W - PAD.r} y={H - 6} textAnchor="end">
                  {day(latest.at)}
                </text>
              )}
            </>
          )}
          <line
            className={OVERLAY_STROKE[overlay.tone]}
            x1={PAD.l}
            x2={W - PAD.r}
            y1={y(overlay.value)}
            y2={y(overlay.value)}
            strokeWidth={1.5}
            strokeDasharray="6 4"
          />
          {series.changePoints.map((cp) => {
            const i = Math.max(0, Math.min(n - 1, cp.index));
            const cx2 = i > 0 ? (x(i - 1) + x(i)) / 2 : x(i);
            return (
              <g key={cp.fingerprint || cp.index}>
                <line
                  className={cp.regression ? "stroke-danger" : "stroke-ok"}
                  x1={cx2}
                  x2={cx2}
                  y1={PAD.t - 6}
                  y2={y(0)}
                  strokeWidth={1.5}
                  strokeDasharray="3 3"
                />
                <path
                  d={`M${cx2} ${PAD.t - 4} l-5 -9 h10 Z`}
                  className={cp.regression ? "fill-danger" : "fill-ok"}
                />
              </g>
            );
          })}
          {n > 1 && <polyline className="fill-none stroke-accent" strokeWidth={2} strokeLinejoin="round" points={line} />}
          {n <= 60 &&
            pts.map((p, i) => <circle key={`${p.runId}-${i}`} cx={x(i)} cy={y(p.value)} r={n === 1 ? 4 : 2.5} className="fill-accent" />)}
        </svg>
      </div>
      {series.changePoints.length > 0 && (
        <ul aria-label={`${title} change points`} className="m-0 mt-2 list-none space-y-1 p-0 text-xs">
          {series.changePoints.map((cp) => (
            <li key={cp.fingerprint || cp.index} className="flex flex-wrap items-center gap-x-2 gap-y-0.5">
              {cp.regression ? <SeverityPill severity={cp.severity} /> : <Pill tone="ok">improvement</Pill>}
              <span className="min-w-0 break-words text-fg">
                {cp.regression ? "Slower" : "Faster"} by {Math.abs(cp.deltaPct).toFixed(1)}%: {duration(cp.beforeMean)} →{" "}
                {duration(cp.afterMean)}
              </span>
              <span className="text-muted">
                from <span className="font-mono">{shortSha(cp.firstBadSha)}</span>
                {cp.lastGoodSha && (
                  <>
                    {" "}
                    (last good <span className="font-mono">{shortSha(cp.lastGoodSha)}</span>)
                  </>
                )}{" "}
                · p = {cp.pValue.toPrecision(2)}
              </span>
            </li>
          ))}
        </ul>
      )}
    </figure>
  );
}

/** The tabular fallback of one series, newest first. */
function TrendTable({ title, series }: { title: string; series: DevOpsSeries }) {
  const marks = new Map(series.changePoints.map((cp) => [cp.index, cp]));
  const rows = series.points.map((p, i) => ({ p, i })).reverse();
  return (
    <div
      role="region"
      aria-label={`${title} by run`}
      tabIndex={0}
      className="scrollbar-thin max-h-80 overflow-auto rounded-lg border border-line"
    >
      <table className="w-full text-sm">
        <caption className="sr-only">{title} by run, newest first</caption>
        <thead className="sticky top-0 bg-panel">
          <tr>
            <th scope="col">Completed</th>
            <th scope="col">Commit</th>
            <th scope="col" className="text-right">
              {title}
            </th>
            <th scope="col">Change point</th>
          </tr>
        </thead>
        <tbody>
          {rows.map(({ p, i }) => {
            const cp = marks.get(i);
            return (
              <tr key={`${p.runId}-${i}`}>
                <td className="whitespace-nowrap">
                  <Ago iso={p.at} />
                </td>
                <td className="font-mono text-[0.8125rem]">{shortSha(p.headSha)}</td>
                <td className="text-right tabular-nums">{duration(p.value)}</td>
                <td>
                  {cp && (
                    <span className={cx("text-xs font-semibold", cp.regression ? "text-danger" : "text-ok")}>
                      {cp.regression ? "Regression" : "Improvement"} {signedPct(cp.deltaPct)}
                    </span>
                  )}
                </td>
              </tr>
            );
          })}
        </tbody>
      </table>
    </div>
  );
}

function Trends({ summary, latency, queue }: { summary: DevOpsSummary; latency: DevOpsSeries; queue: DevOpsSeries }) {
  const [table, setTable] = useState(false);
  const repoSlo = (indicator: string) => summary.slos.find((s) => s.indicator === indicator && !s.subject);
  const charts = [
    { title: "CI execution time", series: latency, overlay: overlayOf(repoSlo("ci_wall"), summary.run.p90Ms) },
    { title: "Queue wait", series: queue, overlay: overlayOf(repoSlo("ci_queue"), summary.queue.p90Ms) },
  ];
  return (
    <Panel
      title="Trends"
      icon={ChartLine}
      description="Per-run execution time (queue wait excluded) and queue wait, oldest to newest. Markers show confirmed change points."
      actions={
        <Button
          size="sm"
          aria-pressed={table}
          onClick={() => setTable((t) => !t)}
          className="aria-pressed:border-accent/45 aria-pressed:bg-accent-tint aria-pressed:text-accent"
        >
          <Table2 aria-hidden="true" className="size-3.5" />
          Table view
        </Button>
      }
    >
      <div className="[display:grid] grid-cols-1 gap-6 px-4 py-4 lg:grid-cols-2">
        {charts.map((c) =>
          c.series.points.length === 0 ? (
            <div key={c.title} className="min-w-0">
              <p className="m-0 text-sm font-semibold">{c.title}</p>
              <p className={cx(MUTED, "mt-1")}>No runs in this window.</p>
            </div>
          ) : table ? (
            <div key={c.title} className="min-w-0">
              <p className="m-0 mb-2 text-sm font-semibold">{c.title}</p>
              <TrendTable title={c.title} series={c.series} />
            </div>
          ) : (
            <TrendChart key={c.title} title={c.title} series={c.series} overlay={c.overlay} />
          ),
        )}
      </div>
    </Panel>
  );
}

// ---------------------------------------------------------------------------
// Tables

const TD = "align-top max-md:flex max-md:items-baseline max-md:justify-between max-md:gap-3 max-md:border-0 max-md:px-0 max-md:py-0.5";
/** On phones each cell names its column (the header row is visually hidden). */
const LABELLED =
  "max-md:before:shrink-0 max-md:before:whitespace-nowrap max-md:before:text-xs max-md:before:text-muted max-md:before:content-[attr(data-label)]";
const ROW =
  "max-md:[display:grid] max-md:grid-cols-1 max-md:gap-y-0.5 max-md:border-b max-md:border-line max-md:py-2.5 max-md:last:border-b-0";
const NUM = "md:text-right tabular-nums";

function RegressionsTable({ regressions }: { regressions: DevOpsRegression[] }) {
  return (
    <table className="w-full text-sm max-md:block">
      <caption className="sr-only">Confirmed regressions, newest first</caption>
      <thead className="max-md:sr-only">
        <tr>
          <th scope="col">Regression</th>
          <th scope="col">Severity</th>
          <th scope="col" className="md:text-right">
            Change
          </th>
          <th scope="col">Commits</th>
          <th scope="col">Detected</th>
          <th scope="col">Bead</th>
        </tr>
      </thead>
      <tbody className="max-md:block">
        {regressions.map((g) => (
          <tr key={g.regressionId} className={ROW}>
            <th scope="row" className={cx(TD, "text-left font-semibold text-fg normal-case tracking-normal")}>
              <span className="min-w-0">
                {KIND_LABELS[g.kind] ?? g.kind}
                {g.subject && <span className="block font-mono text-xs font-normal break-all text-muted">{g.subject}</span>}
              </span>
            </th>
            <td className={cx(TD, LABELLED)} data-label="Severity">
              <SeverityPill severity={g.severity} />
            </td>
            <td className={cx(TD, LABELLED, NUM)} data-label="Change">
              <span>
                {kindValue(g.kind, g.beforeValue)} → {kindValue(g.kind, g.afterValue)}{" "}
                <span className="font-semibold text-danger">({signedPct(g.deltaPct)})</span>
                {g.wastedMinutes > 0 && <span className="block text-xs text-muted">{minutes(g.wastedMinutes)} wasted</span>}
              </span>
            </td>
            <td className={cx(TD, LABELLED)} data-label="Commits">
              <span className="font-mono text-[0.8125rem]">
                {g.lastGoodSha ? shortSha(g.lastGoodSha) : "?"}
                <span className="sr-only"> to </span>
                <span aria-hidden="true">..</span>
                {shortSha(g.firstBadSha)}
              </span>
            </td>
            <td className={cx(TD, LABELLED, "whitespace-nowrap")} data-label="Detected">
              <Ago iso={g.detectedAt} />
            </td>
            <td className={cx(TD, LABELLED)} data-label="Bead">
              {g.beadId ? <span className="font-mono text-[0.8125rem]">{g.beadId}</span> : <span className="text-muted">none</span>}
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

function FlakesTable({ flakes }: { flakes: DevOpsFlake[] }) {
  return (
    <table className="w-full text-sm max-md:block">
      <caption className="sr-only">Top flaky tests by wasted time</caption>
      <thead className="max-md:sr-only">
        <tr>
          <th scope="col">Test</th>
          <th scope="col" className="md:text-right">
            Flaky runs
          </th>
          <th scope="col" className="md:text-right">
            Flake rate
          </th>
          <th scope="col" className="md:text-right">
            Wasted
          </th>
        </tr>
      </thead>
      <tbody className="max-md:block">
        {flakes.map((f) => (
          <tr key={`${f.suite}/${f.package}/${f.name}`} className={ROW}>
            <th scope="row" className={cx(TD, "text-left font-mono text-[0.8125rem] font-semibold text-fg normal-case tracking-normal")}>
              <span className="min-w-0 break-all">
                {f.name}
                {(f.package || f.suite) && (
                  <span className="block font-sans text-xs font-normal text-muted">{[f.package, f.suite].filter(Boolean).join(" · ")}</span>
                )}
              </span>
            </th>
            <td className={cx(TD, LABELLED, NUM)} data-label="Flaky runs">
              {f.flakyExecutions} of {f.executions}
            </td>
            <td className={cx(TD, LABELLED, NUM)} data-label="Flake rate">
              {pct(f.flakeRate, 1)}
            </td>
            <td className={cx(TD, LABELLED, NUM)} data-label="Wasted">
              {minutes(f.wastedMinutes)}
            </td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

// ---------------------------------------------------------------------------
// Screen

function WindowPicker({ value, onChange }: { value: DevOpsWindow; onChange: (w: DevOpsWindow) => void }) {
  const labelId = useId();
  const name = useId();
  return (
    <div className="flex items-center gap-2">
      <span id={labelId} className="text-[0.8125rem] text-muted">
        Window
      </span>
      <div role="radiogroup" aria-labelledby={labelId} className="inline-flex rounded-md border border-line-strong bg-inset p-0.5">
        {WINDOWS.map(([w, text]) => (
          <label
            key={w}
            className={cx(
              "inline-flex h-7 min-w-10 cursor-pointer items-center justify-center rounded px-2.5 text-[0.8125rem] font-medium tabular-nums",
              "has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-offset-1 has-[:focus-visible]:outline-focus",
              value === w ? "bg-accent-solid text-on-accent" : "text-muted hover:bg-hover hover:text-fg",
            )}
          >
            <input type="radio" name={name} value={w} checked={value === w} onChange={() => onChange(w)} className="sr-only" />
            <span aria-hidden="true">{w}</span>
            <span className="sr-only">{text}</span>
          </label>
        ))}
      </div>
    </div>
  );
}

interface VelocityData {
  summary: DevOpsSummary;
  latency: DevOpsSeries;
  queue: DevOpsSeries;
  regressions: DevOpsRegression[];
}

function Notice({ icon: Icon, title, children }: { icon: LucideIcon; title: string; children: ReactNode }) {
  return (
    <div className="rounded-xl border border-dashed border-line-strong bg-panel px-4 py-8 text-center">
      <Icon aria-hidden="true" className="mx-auto size-6 text-subtle" />
      <p className="m-0 mt-2 font-medium">{title}</p>
      <div className={cx(MUTED, "mx-auto mt-1 max-w-prose")}>{children}</div>
    </div>
  );
}

/** The Velocity tab of a hub repository; read-only, re-fetched on devops events. */
export function Velocity({ hubRepoId }: { hubRepoId: string }) {
  const { devopsVersion, reconnectVersion } = useHub();
  const version = devopsVersion[hubRepoId] ?? 0;
  const [win, setWin] = useState<DevOpsWindow>("7d");
  const [data, setData] = useState<VelocityData | null>(null);
  const [unsupported, setUnsupported] = useState(false);
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          const [summary, latency, queue, regs] = await Promise.all([
            api.devopsSummary(hubRepoId, win, signal),
            api.devopsSeries(hubRepoId, "ci_latency", win, "", signal),
            api.devopsSeries(hubRepoId, "ci_queue", win, "", signal),
            api.devopsRegressions(hubRepoId, { status: "open" }, signal),
          ]);
          setUnsupported(false);
          setData({ summary, latency, queue, regressions: regs.regressions ?? [] });
        } catch (err) {
          if (err instanceof ApiError && err.status === 501) {
            setUnsupported(true);
            setData(null);
            return;
          }
          throw err;
        }
      },
      [hubRepoId, win],
    ),
  );
  useEffect(() => {
    if (hubRepoId) void reload();
  }, [hubRepoId, reload, version, reconnectVersion]);

  if (!hubRepoId) {
    return (
      <Empty>
        Velocity is tracked for hub-managed repositories. This loop is standalone, so the hub keeps no CI telemetry for it.
      </Empty>
    );
  }
  if (unsupported) {
    return (
      <Notice icon={Info} title="DevOps velocity is not enabled on this hub.">
        <p className="m-0">
          The hub has no DevOps store (501 unsupported), so it records no CI telemetry. The other repository tabs keep
          working.
        </p>
        <Button size="sm" className="mt-3" aria-busy={loading || undefined} onClick={() => void reload()}>
          <RotateCw aria-hidden="true" className={cx("size-3.5", loading && "motion-safe:animate-spin")} />
          Check again
        </Button>
      </Notice>
    );
  }
  if (!data) {
    return error ? (
      <div className="rounded-xl border border-line bg-panel px-4 py-3">
        <LoadError error={`Velocity: ${error}`} what="velocity" onRetry={() => void reload()} busy={loading} />
      </div>
    ) : (
      <div role="status" aria-label="Loading velocity…" className="flex flex-col gap-3">
        <div className="[display:grid] grid-cols-2 gap-3 md:grid-cols-3 xl:grid-cols-6">
          {[0, 1, 2, 3, 4, 5].map((i) => (
            <Skeleton key={i} className="h-20" />
          ))}
        </div>
        <Skeleton className="h-64" />
      </div>
    );
  }

  const { summary, latency, queue, regressions } = data;
  const stale = summary.window !== win;
  return (
    <div className="flex flex-col gap-4">
      <div className="flex flex-wrap items-center justify-between gap-x-4 gap-y-2">
        <WindowPicker value={win} onChange={setWin} />
        <div className="flex flex-wrap items-center gap-x-3 gap-y-1">
          <p className="m-0 text-xs text-muted">
            {summary.runs} run{summary.runs === 1 ? "" : "s"} in the last {windowText(summary.window)} · updated{" "}
            <Ago iso={summary.generatedAt} />
          </p>
          <Button size="sm" aria-busy={loading || undefined} onClick={() => void reload()}>
            <RotateCw aria-hidden="true" className={cx("size-3.5", loading && "motion-safe:animate-spin")} />
            Refresh
          </Button>
        </div>
      </div>
      <LoadError error={error && `Velocity: ${error}`} what="velocity" onRetry={() => void reload()} busy={loading} />
      <div aria-busy={stale || undefined} className={cx("flex flex-col gap-4 transition-opacity", stale && "opacity-60")}>
        {summary.hasData ? (
          <>
            <KpiStrip summary={summary} />
            <Trends summary={summary} latency={latency} queue={queue} />
          </>
        ) : (
          <Notice icon={Activity} title={`No CI telemetry in the last ${windowText(summary.window)}.`}>
            <p className="m-0">
              Runs appear once CI reports reach the hub (polled from GitHub Actions or sent with{" "}
              <code>lotan devops record</code>). Try a longer window.
            </p>
          </Notice>
        )}
        <Panel
          title="Confirmed regressions"
          icon={OctagonAlert}
          count={regressions.length}
          description="Open change-point regressions, newest first."
        >
          {regressions.length === 0 ? (
            <p className={cx(MUTED, "px-4 py-4")}>No confirmed regressions.</p>
          ) : (
            <div className="px-4 py-2 md:px-2">
              <RegressionsTable regressions={regressions} />
            </div>
          )}
        </Panel>
        {summary.hasData && (
          <Panel
            title="Top flakes"
            icon={TestTubeDiagonal}
            count={summary.topFlakes.length}
            description="Tests that failed and then passed on retry, by wasted time."
          >
            {summary.topFlakes.length === 0 ? (
              <p className={cx(MUTED, "px-4 py-4")}>No flaky tests in this window.</p>
            ) : (
              <div className="px-4 py-2 md:px-2">
                <FlakesTable flakes={summary.topFlakes} />
              </div>
            )}
          </Panel>
        )}
      </div>
    </div>
  );
}
