// Read-only benchmark results: golden snapshots and local runs side by side,
// per-arm metrics with an interactive cost/pass-rate Pareto chart, and a
// candidate-vs-baseline diff. Nothing here starts or changes a run; every
// call is a GET relayed to the client.
import {
  ArrowLeftRight,
  Check,
  CircleHelp,
  FlaskConical,
  History,
  Medal,
  RefreshCw,
  TriangleAlert,
  X,
  type LucideIcon,
} from "lucide-react";
import {
  useEffect,
  useId,
  useLayoutEffect,
  useRef,
  useState,
  type KeyboardEvent,
  type ReactNode,
  type RefObject,
} from "react";
import { api, ApiError, errorText } from "../api";
import { Ago, Button, cx, ErrorText, Skeleton } from "../ui";
import type {
  BenchArmDelta,
  BenchArmSummary,
  BenchCompareResult,
  BenchList,
  BenchRunDetail,
  BenchRunSummary,
  BenchSnapshotSummary,
} from "../types";

type Kind = "run" | "snapshot";
interface Ref {
  kind: Kind;
  id: string;
}

const refKey = (r: Ref) => `${r.kind}:${r.id}`;
const parseRef = (key: string): Ref | null => {
  const i = key.indexOf(":");
  if (i < 0) return null;
  return { kind: key.slice(0, i) === "snapshot" ? "snapshot" : "run", id: key.slice(i + 1) };
};

const pct = (v: number, digits = 1) => `${(v * 100).toFixed(digits)}%`;
const usd = (v: number, known: boolean) => (known ? `$${v.toFixed(4)}` : "—");
const tokens = (v: number) => Math.round(v).toLocaleString("en-US");
const wall = (ms: number) => (ms >= 1000 ? `${(ms / 1000).toFixed(1)}s` : `${Math.round(ms)}ms`);
const signed = (v: number, f: (n: number) => string) => (v > 0 ? "+" : v < 0 ? "−" : "") + f(Math.abs(v));

// Median, cost-per-pass and efficiency fields are additive: legacy runs and
// older clients omit them, so each reads as unknown unless its flag is set.
const medianKnown = (a: { medianKnown?: boolean }) => a.medianKnown === true;
/** Per-trial USD: the median when known, else the mean (legacy runs). */
const trialUsd = (a: BenchArmSummary) => (medianKnown(a) ? (a.medianUsd ?? 0) : a.meanUsd);
const medianCost = (a: BenchArmSummary) =>
  !medianKnown(a) ? "—" : a.usdKnown ? usd(a.medianUsd ?? 0, true) : `${tokens(a.medianTokens ?? 0)} tokens`;
const meanCost = (a: BenchArmSummary) => (a.usdKnown ? usd(a.meanUsd, true) : `${tokens(a.meanTokens)} tokens`);
const costPerPass = (a: BenchArmSummary) => usd(a.costPerPassUsd ?? 0, a.costPerPassKnown === true);
const efficiency = (a: BenchArmSummary) => (a.efficiencyKnown ? pct(a.efficiencyPassRate ?? 0) : "—");

type Tone = "ok" | "warn" | "danger" | "neutral" | "accent";

const PILL_TONES: Record<Tone, string> = {
  ok: "border-ok/35 bg-ok-tint text-ok",
  warn: "border-warn/35 bg-warn-tint text-warn",
  danger: "border-danger/40 bg-danger-tint text-danger",
  neutral: "border-line bg-neutral-tint text-muted",
  accent: "border-accent/35 bg-accent-tint text-accent",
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

const VERDICTS: Record<string, { tone: Tone; icon: LucideIcon }> = {
  keep: { tone: "ok", icon: Check },
  revise: { tone: "warn", icon: TriangleAlert },
  "run-more": { tone: "warn", icon: RefreshCw },
  reject: { tone: "danger", icon: X },
};

/** A verdict as an icon + text pill; an empty verdict renders nothing. */
export function VerdictBadge({ verdict }: { verdict: string }) {
  if (!verdict) return null;
  const v = VERDICTS[verdict] ?? { tone: "neutral" as const, icon: CircleHelp };
  return (
    <Pill tone={v.tone} icon={v.icon}>
      {verdict}
    </Pill>
  );
}

function ParetoPill() {
  return (
    <Pill tone="ok" icon={Medal}>
      Pareto
    </Pill>
  );
}

const H2 = "m-0 flex items-center gap-2 text-[0.9375rem] font-semibold";
const MUTED = "m-0 text-[0.8125rem] text-muted";

function Count({ n }: { n: number }) {
  return <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">{n}</span>;
}

function Panel({
  title,
  count,
  icon: Icon,
  description,
  children,
  className,
}: {
  title: ReactNode;
  count?: number;
  icon?: LucideIcon;
  description?: ReactNode;
  children: ReactNode;
  className?: string;
}) {
  const id = useId();
  return (
    <section aria-labelledby={id} className={cx("min-w-0 rounded-xl border border-line bg-panel", className)}>
      <header className="border-b border-line px-4 py-3">
        <h2 id={id} className={H2}>
          {Icon && <Icon aria-hidden="true" className="size-4 text-muted" />}
          {title}
          {count !== undefined && <Count n={count} />}
        </h2>
        {description && <div className={cx(MUTED, "mt-1")}>{description}</div>}
      </header>
      {children}
    </section>
  );
}

function Meta({ e, id }: { e: BenchSnapshotSummary | BenchRunSummary; id?: string }) {
  return (
    <span id={id} className="block text-xs text-muted">
      {e.model || "?"} · matrix {e.matrix || "?"} · {e.datasetId}
      {e.datasetVersion && `@${e.datasetVersion}`} · <Ago iso={e.createdAt} />
    </span>
  );
}

function EntryButton({
  entry: { ref, item },
  selected,
  onSelect,
}: {
  entry: { ref: Ref; item: BenchSnapshotSummary | BenchRunSummary };
  selected: boolean;
  onSelect: (r: Ref) => void;
}) {
  const metaId = useId();
  // The button's ::after stretches over the whole row, so the meta line is
  // clickable too while staying out of the button's accessible name.
  return (
    <li
      className={cx(
        "relative flex flex-col gap-1 border-l-2 px-4 py-2.5",
        selected ? "border-l-accent bg-accent-tint" : "border-l-transparent hover:bg-hover",
      )}
    >
      <button
        type="button"
        aria-describedby={metaId}
        aria-current={selected || undefined}
        onClick={() => onSelect(ref)}
        className={cx(
          "flex w-full min-w-0 cursor-pointer flex-wrap items-center justify-start gap-2 border-0 bg-transparent p-0 pr-6 text-left text-fg",
          "after:absolute after:inset-0 focus-visible:outline-none focus-visible:after:outline-2 focus-visible:after:-outline-offset-2 focus-visible:after:outline-focus",
        )}
      >
        <span className="min-w-0 font-mono text-[0.8125rem] font-semibold break-all">{ref.id}</span>
        <VerdictBadge verdict={item.verdict} />
        {"status" in item && item.status && <Pill tone="neutral">{item.status}</Pill>}
      </button>
      {selected && <Check aria-hidden="true" className="absolute top-3 right-3 size-4 text-accent" />}
      <Meta e={item} id={metaId} />
    </li>
  );
}

function EntryList({
  title,
  icon,
  entries,
  selected,
  onSelect,
  empty,
}: {
  title: string;
  icon: LucideIcon;
  entries: { ref: Ref; item: BenchSnapshotSummary | BenchRunSummary }[];
  selected: Ref | null;
  onSelect: (r: Ref) => void;
  empty: string;
}) {
  return (
    <Panel title={title} icon={icon} count={entries.length}>
      {entries.length === 0 ? (
        <p className={cx(MUTED, "px-4 py-4")}>{empty}</p>
      ) : (
        <ul className="scrollbar-thin m-0 max-h-80 list-none divide-y divide-line overflow-y-auto rounded-b-[11px] p-0">
          {entries.map((entry) => (
            <EntryButton
              key={refKey(entry.ref)}
              entry={entry}
              selected={selected !== null && refKey(selected) === refKey(entry.ref)}
              onSelect={onSelect}
            />
          ))}
        </ul>
      )}
    </Panel>
  );
}

// ---------------------------------------------------------------------------
// Arm table

const TD = "align-top max-md:flex max-md:items-baseline max-md:justify-between max-md:gap-3 max-md:border-0 max-md:px-0 max-md:py-0.5";
/** On phones each cell names its column (the header row is visually hidden). */
const LABELLED =
  "max-md:before:shrink-0 max-md:before:whitespace-nowrap max-md:before:text-xs max-md:before:text-muted max-md:before:content-[attr(data-label)]";
const NUM = "md:text-right tabular-nums";

/**
 * The arm table has many columns, so it switches to cards by its own width
 * (a container query on its wrapper), not the viewport: a desktop beside the
 * sidebar is too narrow for all of them.
 */
const ARM_TD =
  "align-top @max-5xl:flex @max-5xl:items-baseline @max-5xl:justify-between @max-5xl:gap-3 @max-5xl:border-0 @max-5xl:px-0 @max-5xl:py-0.5";
const ARM_LABELLED =
  "@max-5xl:before:shrink-0 @max-5xl:before:whitespace-nowrap @max-5xl:before:text-xs @max-5xl:before:text-muted @max-5xl:before:content-[attr(data-label)]";
const ARM_NUM = "@5xl:text-right tabular-nums";

function ArmTable({
  arms,
  active,
  onActiveChange,
}: {
  arms: BenchArmSummary[];
  active: string | null;
  onActiveChange: (arm: string | null) => void;
}) {
  // Legacy runs carry no medians: keep their column "Mean USD"; a mix marks
  // each fallback cell as a mean.
  const anyMedian = arms.some(medianKnown);
  const usdLabel = anyMedian ? "Median USD" : "Mean USD";
  return (
    <table className="w-full text-sm @max-5xl:block">
      <thead className="@max-5xl:sr-only">
        <tr>
          <th scope="col">Arm</th>
          <th scope="col" className="@5xl:text-right">
            Pass rate (95% Wilson CI)
          </th>
          <th scope="col" className="@5xl:text-right">
            pass^k
          </th>
          <th scope="col" className="@5xl:text-right">
            Mean tokens
          </th>
          <th scope="col" className="@5xl:text-right">
            {usdLabel}
          </th>
          <th scope="col" className="@5xl:text-right">
            Cost / pass
          </th>
          <th scope="col" className="@5xl:text-right">
            Efficiency
          </th>
          <th scope="col" className="@5xl:text-right">
            Cache hit
          </th>
          <th scope="col" className="@5xl:text-right">
            Mean wall
          </th>
          <th scope="col">Pareto</th>
        </tr>
      </thead>
      <tbody className="@max-5xl:block">
        {arms.map((a) => {
          const on = active === a.arm;
          return (
            <tr
              key={a.arm}
              aria-current={on || undefined}
              onMouseEnter={() => onActiveChange(a.arm)}
              onMouseLeave={() => onActiveChange(null)}
              className={cx(
                "transition-colors @max-5xl:[display:grid] @max-5xl:grid-cols-2 @max-5xl:gap-x-4 @max-5xl:gap-y-0.5 @max-5xl:border-b @max-5xl:border-line @max-5xl:px-3 @max-5xl:py-2.5 @max-5xl:last:border-b-0",
                on ? "bg-accent-tint shadow-[inset_3px_0_0_var(--accent)]" : "hover:bg-hover/60",
              )}
            >
              <th
                scope="row"
                className={cx(ARM_TD, "text-left font-mono text-[0.8125rem] font-semibold text-fg normal-case tracking-normal @max-5xl:col-span-2 @max-5xl:mb-1")}
              >
                <span className="break-all">{a.arm}</span>
                {a.paretoOptimal && (
                  <span className="@5xl:hidden">
                    <ParetoPill />
                  </span>
                )}
              </th>
              <td className={cx(ARM_TD, ARM_LABELLED, ARM_NUM, "@max-5xl:col-span-2")} data-label="Pass rate (95% CI)">
                <span>
                  <span className="font-semibold">{pct(a.passRate)}</span>{" "}
                  {/* The interval and the counts may wrap apart on narrow desktops. */}
                  <span className="text-xs text-muted">
                    <span className="whitespace-nowrap">
                      [{pct(a.wilsonLo)}–{pct(a.wilsonHi)}]
                    </span>{" "}
                    <span className="whitespace-nowrap">
                      · {a.passed}/{a.valid}
                    </span>
                  </span>
                </span>
              </td>
              <td className={cx(ARM_TD, ARM_LABELLED, ARM_NUM)} data-label="pass^k">
                {pct(a.passPowK)}
              </td>
              <td className={cx(ARM_TD, ARM_LABELLED, ARM_NUM)} data-label="Mean tokens">
                {tokens(a.meanTokens)}
              </td>
              <td className={cx(ARM_TD, ARM_LABELLED, ARM_NUM)} data-label={usdLabel}>
                <span>
                  {usd(trialUsd(a), a.usdKnown)}
                  {anyMedian && !medianKnown(a) && a.usdKnown && <span className="text-xs text-muted"> mean</span>}
                </span>
              </td>
              <td className={cx(ARM_TD, ARM_LABELLED, ARM_NUM)} data-label="Cost / pass">
                {costPerPass(a)}
              </td>
              <td className={cx(ARM_TD, ARM_LABELLED, ARM_NUM)} data-label="Efficiency">
                {efficiency(a)}
              </td>
              <td className={cx(ARM_TD, ARM_LABELLED, ARM_NUM)} data-label="Cache hit">
                {pct(a.meanCacheHitRatio)}
              </td>
              <td className={cx(ARM_TD, ARM_LABELLED, ARM_NUM)} data-label="Mean wall">
                {wall(a.meanWallMs)}
              </td>
              <td className={cx(ARM_TD, "@max-5xl:hidden")}>{a.paretoOptimal && <ParetoPill />}</td>
            </tr>
          );
        })}
      </tbody>
    </table>
  );
}

// ---------------------------------------------------------------------------
// Pareto chart

/** An axis-aligned box in chart pixels (x, y is the top-left corner). */
export interface Box {
  x: number;
  y: number;
  w: number;
  h: number;
}

/** A point to label: its center and the size of its label. */
export interface LabelRequest {
  id: string;
  x: number;
  y: number;
  w: number;
  h: number;
}

export interface PlacedLabel {
  id: string;
  box: Box;
  /** True when the label sits away from its point and needs a leader line. */
  leader: boolean;
}

const overlap = (a: Box, b: Box) =>
  Math.max(0, Math.min(a.x + a.w, b.x + b.w) - Math.max(a.x, b.x)) *
  Math.max(0, Math.min(a.y + a.h, b.y + b.h) - Math.max(a.y, b.y));

const outside = (b: Box, bounds: Box) =>
  Math.max(0, bounds.x - b.x) * b.h +
  Math.max(0, b.x + b.w - (bounds.x + bounds.w)) * b.h +
  Math.max(0, bounds.y - b.y) * b.w +
  Math.max(0, b.y + b.h - (bounds.y + bounds.h)) * b.w;

/**
 * Greedy label de-collision: each label tries eight spots around its point,
 * then the same spots further out (drawn with a leader line), and takes the
 * first that overlaps no point, no obstacle (such as the frontier line), no
 * placed label and stays inside bounds, or else the least-overlapping one.
 * Labels are placed left to right.
 */
export function placeLabels(points: LabelRequest[], bounds: Box, radius = 6, obstacles: Box[] = []): PlacedLabel[] {
  const pointMarks: Box[] = points.map((p) => ({ x: p.x - radius, y: p.y - radius, w: radius * 2, h: radius * 2 }));
  const marks: Box[] = [...pointMarks, ...obstacles];
  const placed: PlacedLabel[] = [];
  const order = [...points].sort((a, b) => a.x - b.x || a.y - b.y);
  for (const p of order) {
    let best: { box: Box; leader: boolean; score: number } | null = null;
    for (let ring = 0; ring < 4 && !(best && best.score === 0); ring++) {
      const g = radius + 4 + ring * 14;
      const spots: [number, number][] = [
        [p.x + g, p.y - p.h / 2], // right
        [p.x - g - p.w, p.y - p.h / 2], // left
        [p.x - p.w / 2, p.y - g - p.h], // above
        [p.x - p.w / 2, p.y + g], // below
        [p.x + g * 0.7, p.y - g * 0.7 - p.h], // above right
        [p.x + g * 0.7, p.y + g * 0.7], // below right
        [p.x - g * 0.7 - p.w, p.y - g * 0.7 - p.h], // above left
        [p.x - g * 0.7 - p.w, p.y + g * 0.7], // below left
      ];
      for (const [x, y] of spots) {
        const box = { x, y, w: p.w, h: p.h };
        let score = outside(box, bounds) * 4;
        for (const m of marks) score += overlap(box, m);
        for (const l of placed) score += overlap(box, l.box) * 2;
        if (ring > 0) {
          // The leader line must not cross another label or point either.
          const leader = segmentBoxes([[p.x, p.y], leaderEnd(p.x, p.y, box)]);
          for (const seg of leader) {
            for (const l of placed) score += overlap(seg, l.box);
            for (const [j, m] of pointMarks.entries()) if (points[j] !== p) score += overlap(seg, m);
          }
        }
        if (!best || score < best.score) best = { box, leader: ring > 0, score };
        if (score === 0) break;
      }
    }
    placed.push({ id: p.id, box: best!.box, leader: best!.leader });
  }
  return points.map((p) => placed.find((l) => l.id === p.id)!);
}

/** The point of box nearest to (px, py): where a leader line ends. */
export const leaderEnd = (px: number, py: number, b: Box): [number, number] => [
  Math.max(b.x, Math.min(px, b.x + b.w)),
  Math.max(b.y, Math.min(py, b.y + b.h)),
];

/** Small boxes along a polyline, so labels keep off the line. */
export function segmentBoxes(pts: readonly (readonly [number, number])[]): Box[] {
  const out: Box[] = [];
  for (let i = 1; i < pts.length; i++) {
    const [x0, y0] = pts[i - 1];
    const [x1, y1] = pts[i];
    // At least one step: a zero-length segment would divide 0 by 0 into NaN boxes.
    const n = Math.max(1, Math.ceil(Math.hypot(x1 - x0, y1 - y0) / 4));
    for (let k = 0; k <= n; k++) {
      out.push({ x: x0 + ((x1 - x0) * k) / n - 1, y: y0 + ((y1 - y0) * k) / n - 1, w: 2, h: 2 });
    }
  }
  return out;
}

/** Decimal places that print every multiple of step exactly (0.025 -> 3). */
const decimals = (step: number) => Math.min(6, (String(Number(step.toPrecision(3))).split(".")[1] ?? "").length);

/** "Nice" ticks from 0 covering max (steps of 1, 2, 2.5 or 5 x 10^k). */
export function niceTicks(max: number, count: number): number[] {
  if (!(max > 0)) return [0, 1];
  const raw = max / count;
  const mag = 10 ** Math.floor(Math.log10(raw));
  const step = [1, 2, 2.5, 5, 10].map((m) => m * mag).find((s) => s >= raw) ?? raw;
  const ticks: number[] = [];
  for (let v = 0; v < max + step * 0.999; v += step) ticks.push(Number(v.toPrecision(12)));
  return ticks;
}

/** The element's content width, following resizes; fallback until laid out. */
export function useWidth(ref: RefObject<HTMLElement | null>, fallback: number): number {
  const [width, setWidth] = useState(fallback);
  useLayoutEffect(() => {
    const el = ref.current;
    if (!el) return;
    const read = () => {
      if (el.clientWidth > 0) setWidth(el.clientWidth);
    };
    read();
    if (typeof ResizeObserver === "undefined") return;
    const ro = new ResizeObserver(read);
    ro.observe(el);
    return () => ro.disconnect();
  }, [ref]);
  return width;
}

const LABEL_FONT = 11;
/** Monospace advance at 11px, so label boxes are known before drawing. */
const CHAR_W = LABEL_FONT * 0.62;
const LABEL_H = 15;
const POINT_R = 6;

export interface ParetoChartProps {
  arms: BenchArmSummary[];
  /** The inspected arm, shared with the arm table; omit to keep it internal. */
  active?: string | null;
  onActiveChange?: (arm: string | null) => void;
}

/**
 * Cost per trial against pass rate, on the same basis as the client's Pareto
 * marking: USD when every arm knows it, else tokens; the median when every arm
 * knows it, else the mean (legacy runs).
 * Pareto-optimal arms are filled and joined by the dashed frontier; the rest
 * are hollow. Points are focusable (arrow keys move between them); hovering or
 * focusing one shows its tooltip and highlights its row in the arm table.
 */
export function ParetoChart({ arms, active: activeProp, onActiveChange }: ParetoChartProps) {
  const [ownActive, setOwnActive] = useState<string | null>(null);
  const active = activeProp !== undefined ? activeProp : ownActive;
  const setActive = (arm: string | null) => {
    if (activeProp === undefined) setOwnActive(arm);
    onActiveChange?.(arm);
  };
  const [focused, setFocused] = useState<string | null>(null);
  const wrap = useRef<HTMLDivElement>(null);
  const pointRefs = useRef(new Map<string, SVGGElement>());
  const titleId = useId();
  const hintId = useId();
  const tipId = useId();

  const W = Math.max(280, useWidth(wrap, 640));
  const H = Math.round(Math.min(380, Math.max(240, W * 0.5)));
  const compact = W < 480;
  const PAD = { l: 48, r: 16, t: 14, b: 44 };

  const useUsd = arms.length > 0 && arms.every((a) => a.usdKnown);
  const useMedian = arms.length > 0 && arms.every(medianKnown);
  const basis = useMedian ? "median" : "mean";
  const cost = (a: BenchArmSummary) =>
    useUsd ? (useMedian ? (a.medianUsd ?? 0) : a.meanUsd) : useMedian ? (a.medianTokens ?? 0) : a.meanTokens;
  const fmtCost = (a: BenchArmSummary) => (useUsd ? usd(cost(a), true) : `${tokens(cost(a))} tokens`);
  const xTicks = niceTicks(Math.max(...arms.map(cost), 0), compact ? 3 : 5);
  const maxX = xTicks[xTicks.length - 1] || 1;
  const step = xTicks[1] ?? 1;
  const fmtX = (v: number) =>
    useUsd ? `$${v.toFixed(decimals(step))}` : step >= 1000 ? `${(v / 1000).toFixed(decimals(step / 1000))}k` : tokens(v);
  const x = (v: number) => PAD.l + (v / maxX) * (W - PAD.l - PAD.r);
  const y = (rate: number) => PAD.t + (1 - rate) * (H - PAD.t - PAD.b);

  const byCost = [...arms].sort((a, b) => cost(a) - cost(b) || b.passRate - a.passRate);
  const frontierPts = byCost.filter((a) => a.paretoOptimal).map((a) => [x(cost(a)), y(a.passRate)] as const);
  const frontier = frontierPts.map(([fx, fy]) => `${fx},${fy}`).join(" ");
  const labels = placeLabels(
    arms.map((a) => ({ id: a.arm, x: x(cost(a)), y: y(a.passRate), w: a.arm.length * CHAR_W + 4, h: LABEL_H })),
    { x: PAD.l + 2, y: 2, w: W - PAD.l - 4, h: y(0) - 4 },
    POINT_R,
    segmentBoxes(frontierPts),
  );
  const labelOf = new Map(labels.map((l) => [l.id, l]));
  const describe = (a: BenchArmSummary) =>
    `${a.arm}: pass rate ${pct(a.passRate)}, ${useMedian ? "median " : ""}${fmtCost(a)} per trial${a.paretoOptimal ? ", Pareto-optimal" : ""}`;

  const tabStop = active && arms.some((a) => a.arm === active) ? active : byCost[0]?.arm;
  const focusArm = (arm: string | undefined) => {
    if (arm) pointRefs.current.get(arm)?.focus();
  };
  const onKey = (e: KeyboardEvent<SVGGElement>, arm: string) => {
    const i = byCost.findIndex((a) => a.arm === arm);
    const next: Record<string, number> = {
      ArrowRight: i + 1,
      ArrowUp: i + 1,
      ArrowLeft: i - 1,
      ArrowDown: i - 1,
      Home: 0,
      End: byCost.length - 1,
    };
    if (e.key in next) {
      e.preventDefault();
      focusArm(byCost[Math.max(0, Math.min(byCost.length - 1, next[e.key]))]?.arm);
    } else if (e.key === "Escape" && active) {
      e.preventDefault();
      setActive(null);
    }
  };

  const shown = arms.find((a) => a.arm === active);
  const tip = shown && { px: x(cost(shown)), py: y(shown.passRate) };
  const tipRef = useRef<HTMLDivElement>(null);
  // Place the tooltip beside its point (right, else left, else centered),
  // above it unless that leaves the chart, and always inside the chart width.
  useLayoutEffect(() => {
    const el = tipRef.current;
    if (!el || !tip) return;
    const w = el.offsetWidth;
    const h = el.offsetHeight;
    const gap = 14;
    let left = tip.px + gap;
    if (left + w > W) left = tip.px - gap - w;
    if (left < 0) left = Math.max(0, Math.min(W - w, tip.px - w / 2));
    const besideX = left >= tip.px + gap || left + w <= tip.px - gap;
    let top = besideX ? tip.py - h / 2 : tip.py - gap - h;
    if (!besideX && top < 0) top = tip.py + gap;
    top = Math.max(0, Math.min(H - h, top));
    el.style.left = `${left}px`;
    el.style.top = `${top}px`;
  });

  return (
    <figure className="m-0 min-w-0">
      <figcaption className="mb-2 flex flex-wrap items-baseline justify-between gap-x-4 gap-y-1">
        <span id={titleId} className="text-sm font-semibold">
          Cost vs. pass rate
        </span>
        <span aria-hidden="true" className="flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted">
          <span className="inline-flex items-center gap-1.5">
            <svg width="12" height="12" viewBox="0 0 12 12">
              <circle cx="6" cy="6" r="5" className="fill-ok stroke-panel" strokeWidth="1.5" />
            </svg>
            Pareto-optimal
          </span>
          <span className="inline-flex items-center gap-1.5">
            <svg width="12" height="12" viewBox="0 0 12 12">
              <circle cx="6" cy="6" r="4.5" className="fill-panel stroke-accent" strokeWidth="2" />
            </svg>
            Dominated
          </span>
          <span className="inline-flex items-center gap-1.5">
            <svg width="18" height="12" viewBox="0 0 18 12">
              <line x1="1" x2="17" y1="6" y2="6" className="stroke-ok" strokeWidth="1.5" strokeDasharray="4 3" />
            </svg>
            Frontier
          </span>
        </span>
      </figcaption>
      <p id={hintId} className="m-0 mb-2 text-xs text-muted">
        Hover or focus a point to inspect its arm; arrow keys move between points and the arm table highlights the same
        arm.
      </p>
      <div
        ref={wrap}
        className="relative w-full"
        onMouseLeave={() => {
          if (!focused) setActive(null);
        }}
      >
        <svg
          className="block max-w-full overflow-visible"
          width={W}
          height={H}
          viewBox={`0 0 ${W} ${H}`}
          role="group"
          aria-label={`Pareto chart of pass rate against ${basis} ${useUsd ? "USD" : "tokens"} per trial`}
          aria-describedby={hintId}
        >
          <g aria-hidden="true">
            {[0, 0.25, 0.5, 0.75, 1].map((r) => (
              <g key={r}>
                <line className="stroke-line" x1={PAD.l} x2={W - PAD.r} y1={y(r)} y2={y(r)} />
                <text className="fill-muted text-[11px] tabular-nums" x={PAD.l - 8} y={y(r) + 4} textAnchor="end">
                  {pct(r, 0)}
                </text>
              </g>
            ))}
            {xTicks.map((v, i) => (
              <g key={v}>
                {i > 0 && <line className="stroke-line" x1={x(v)} x2={x(v)} y1={y(0)} y2={y(0) + 4} />}
                <text
                  className="fill-muted text-[11px] tabular-nums"
                  x={x(v)}
                  y={y(0) + 17}
                  textAnchor={i === xTicks.length - 1 ? "end" : i === 0 ? "start" : "middle"}
                >
                  {fmtX(v)}
                </text>
              </g>
            ))}
            <line className="stroke-line-strong" x1={PAD.l} x2={W - PAD.r} y1={y(0)} y2={y(0)} />
            <line className="stroke-line-strong" x1={PAD.l} x2={PAD.l} y1={y(1)} y2={y(0)} />
            <text className="fill-muted text-[11px]" x={(PAD.l + W - PAD.r) / 2} y={H - 6} textAnchor="middle">
              {useMedian ? "Median" : "Mean"} {useUsd ? "USD" : "tokens"} per trial
            </text>
            <text
              className="fill-muted text-[11px]"
              transform={`translate(12 ${(PAD.t + y(0)) / 2}) rotate(-90)`}
              textAnchor="middle"
            >
              Pass rate
            </text>
            {frontier.includes(" ") && (
              <polyline className="fill-none stroke-ok" strokeWidth={1.5} strokeDasharray="5 4" points={frontier} />
            )}
            {arms.map((a) => {
              const l = labelOf.get(a.arm)!;
              const px = x(cost(a));
              const py = y(a.passRate);
              const [cx2, cy2] = leaderEnd(px, py, l.box);
              return (
                <g key={a.arm}>
                  {l.leader && <line className="stroke-line-strong" x1={px} y1={py} x2={cx2} y2={cy2} strokeWidth={1} />}
                  <text
                    data-arm-label={a.arm}
                    className={cx("font-mono text-[11px]", active === a.arm ? "fill-fg font-semibold" : "fill-muted")}
                    x={l.box.x + 2}
                    y={l.box.y + l.box.h - 4}
                  >
                    {a.arm}
                  </text>
                </g>
              );
            })}
          </g>
          {byCost.map((a) => {
            const on = active === a.arm;
            const px = x(cost(a));
            const py = y(a.passRate);
            return (
              <g
                key={a.arm}
                ref={(el) => {
                  if (el) pointRefs.current.set(a.arm, el);
                  else pointRefs.current.delete(a.arm);
                }}
                role="img"
                aria-label={describe(a)}
                aria-describedby={on ? tipId : undefined}
                tabIndex={a.arm === tabStop ? 0 : -1}
                className="cursor-pointer outline-none"
                onFocus={() => {
                  setFocused(a.arm);
                  setActive(a.arm);
                }}
                onBlur={() => {
                  setFocused(null);
                  setActive(null);
                }}
                onMouseEnter={() => setActive(a.arm)}
                onKeyDown={(e) => onKey(e, a.arm)}
              >
                <circle cx={px} cy={py} r={12} className="fill-transparent" />
                {focused === a.arm && (
                  <circle cx={px} cy={py} r={POINT_R + 5} className="fill-none stroke-focus" strokeWidth={2} />
                )}
                {on && focused !== a.arm && (
                  <circle cx={px} cy={py} r={POINT_R + 4} className="fill-none stroke-accent" strokeWidth={1.5} />
                )}
                <circle
                  className={a.paretoOptimal ? "fill-ok stroke-panel" : "fill-panel stroke-accent"}
                  cx={px}
                  cy={py}
                  r={a.paretoOptimal ? POINT_R : POINT_R - 1}
                  strokeWidth={a.paretoOptimal ? 1.5 : 2.5}
                />
              </g>
            );
          })}
        </svg>
        {shown && tip && (
          <div
            ref={tipRef}
            id={tipId}
            role="tooltip"
            className="pointer-events-none absolute top-0 left-0 z-10 w-max max-w-[min(16rem,100%)] rounded-lg border border-line bg-elevated px-3 py-2 text-xs text-fg shadow-overlay"
          >
            <p className="m-0 flex items-center gap-2 font-mono text-[0.8125rem] font-semibold">
              {shown.arm}
              {shown.paretoOptimal && <ParetoPill />}
            </p>
            <dl className="m-0 mt-1 [display:grid] grid-cols-[auto_auto] gap-x-3 gap-y-0.5 tabular-nums">
              <dt className="text-muted">Pass rate</dt>
              <dd className="m-0 text-right">
                {pct(shown.passRate)}{" "}
                <span className="text-muted">
                  [{pct(shown.wilsonLo)}–{pct(shown.wilsonHi)}]
                </span>
              </dd>
              <dt className="text-muted">Median cost</dt>
              <dd className="m-0 text-right">{medianCost(shown)}</dd>
              <dt className="text-muted">Mean cost</dt>
              <dd className="m-0 text-right">{meanCost(shown)}</dd>
              {shown.usdKnown && (
                <>
                  <dt className="text-muted">Mean tokens</dt>
                  <dd className="m-0 text-right">{tokens(shown.meanTokens)}</dd>
                </>
              )}
              <dt className="text-muted">Cost / pass</dt>
              <dd className="m-0 text-right">{costPerPass(shown)}</dd>
              <dt className="text-muted">Efficiency</dt>
              <dd className="m-0 text-right">{efficiency(shown)}</dd>
              <dt className="text-muted">pass^k</dt>
              <dd className="m-0 text-right">{pct(shown.passPowK)}</dd>
              <dt className="text-muted">Mean wall</dt>
              <dd className="m-0 text-right">{wall(shown.meanWallMs)}</dd>
            </dl>
          </div>
        )}
      </div>
    </figure>
  );
}

function DetailPanel({ detail }: { detail: BenchRunDetail }) {
  const s = detail.summary;
  const [active, setActive] = useState<string | null>(null);
  return (
    <Panel
      title={s ? `Arm comparison — ${s.id}` : "Arm comparison"}
      count={detail.arms.length}
      description={
        s && (
          <span className="flex flex-wrap items-center gap-x-3 gap-y-1">
            <VerdictBadge verdict={s.verdict} />
            <span>
              {s.harness}
              {s.harnessVersion && ` ${s.harnessVersion}`} · tier {s.tier} · {s.repeats} repeats ·{" "}
              <span className="font-mono">{s.gitSha.slice(0, 12)}</span>
            </span>
            {s.verdictReason && <span className="text-fg">{s.verdictReason}</span>}
          </span>
        )
      }
    >
      {detail.arms.length === 0 ? (
        <p className={cx(MUTED, "px-4 py-4")}>This run has no arm results.</p>
      ) : (
        <>
          <div className="border-b border-line px-4 py-4">
            <ParetoChart arms={detail.arms} active={active} onActiveChange={setActive} />
          </div>
          <div className="@container">
            <div className="px-4 py-2 @5xl:px-2">
              <ArmTable arms={detail.arms} active={active} onActiveChange={setActive} />
            </div>
          </div>
        </>
      )}
    </Panel>
  );
}

// ---------------------------------------------------------------------------
// Candidate vs. baseline

function Delta({ v, f, goodWhenPositive = true }: { v: number; f: (n: number) => string; goodWhenPositive?: boolean }) {
  const good = goodWhenPositive ? v > 0 : v < 0;
  const bad = goodWhenPositive ? v < 0 : v > 0;
  return (
    <span className={cx("tabular-nums", good ? "text-ok" : bad ? "text-danger" : "text-muted")}>
      {signed(v, f)}
      {(good || bad) && <span className="sr-only">{good ? " (better)" : " (worse)"}</span>}
    </span>
  );
}

const yesNo = (b: boolean) => (b ? "yes" : "no");

function DeltaRow({ d, useMedian }: { d: BenchArmDelta; useMedian: boolean }) {
  const tokensDelta = useMedian ? (d.medianTokensDelta ?? 0) : d.meanTokensDelta;
  const usdDelta = useMedian ? (d.medianUsdDelta ?? 0) : d.meanUsdDelta;
  return (
    <tr className="max-md:[display:grid] max-md:grid-cols-2 max-md:gap-x-4 max-md:gap-y-0.5 max-md:border-b max-md:border-line max-md:py-2.5 max-md:last:border-b-0">
      <th
        scope="row"
        className={cx(TD, "text-left font-mono text-[0.8125rem] font-semibold text-fg normal-case tracking-normal max-md:col-span-2")}
      >
        {d.arm}
      </th>
      <td className={cx(TD, LABELLED, NUM, "max-md:col-span-2")} data-label="Pass rate">
        <span>
          {pct(d.basePassRate)} → {pct(d.headPassRate)} (<Delta v={d.passRateDelta} f={(n) => pct(n)} />)
        </span>
      </td>
      <td className={cx(TD, LABELLED, NUM)} data-label="Δ pass^k">
        <Delta v={d.passPowKDelta} f={(n) => pct(n)} />
      </td>
      <td className={cx(TD, LABELLED, NUM)} data-label={useMedian ? "Δ median tokens" : "Δ tokens"}>
        <Delta v={tokensDelta} f={tokens} goodWhenPositive={false} />
      </td>
      <td className={cx(TD, LABELLED, NUM)} data-label={useMedian ? "Δ median USD" : "Δ USD"}>
        {d.usdKnown ? <Delta v={usdDelta} f={(n) => `$${n.toFixed(4)}`} goodWhenPositive={false} /> : "—"}
      </td>
      <td className={cx(TD, LABELLED)} data-label="Pareto">
        {yesNo(d.basePareto)} → {yesNo(d.headPareto)}
      </td>
    </tr>
  );
}

const BANNER_TONES: Record<string, string> = {
  keep: "border-ok/45 bg-ok-tint",
  reject: "border-danger/45 bg-danger-tint",
};

function CompareView({ cmp }: { cmp: BenchCompareResult }) {
  // Deltas are of medians only when both sides know them for every arm.
  const useMedian = cmp.armDeltas.length > 0 && cmp.armDeltas.every(medianKnown);
  const versions =
    cmp.baseDatasetVersion && cmp.headDatasetVersion && cmp.baseDatasetVersion !== cmp.headDatasetVersion
      ? ` · dataset version ${cmp.baseDatasetVersion} → ${cmp.headDatasetVersion}`
      : "";
  const regressions = cmp.taskDeltas.filter((t) => t.delta < 0);
  const improvements = cmp.taskDeltas.filter((t) => t.delta > 0);
  const taskList = (title: string, items: typeof regressions, tone: "ok" | "danger") => (
    <div className="min-w-0 rounded-lg border border-line bg-inset/40 px-3 py-2.5">
      <h3 className="m-0 flex items-center gap-2 text-sm font-semibold">
        {title}
        <span
          className={cx(
            "rounded-full px-2 text-xs font-semibold tabular-nums",
            items.length > 0 ? (tone === "danger" ? "bg-danger-tint text-danger" : "bg-ok-tint text-ok") : "bg-neutral-tint text-fg",
          )}
        >
          {items.length}
        </span>
      </h3>
      {items.length === 0 ? (
        <p className={cx(MUTED, "mt-1")}>None.</p>
      ) : (
        <ul className="m-0 mt-1.5 list-none space-y-1 p-0 text-[0.8125rem]">
          {items.map((t) => (
            <li key={`${t.taskId}/${t.arm}`} className="flex flex-wrap items-baseline gap-x-2 break-words">
              <span className="font-mono break-all">{t.taskId}</span>
              <span className="text-muted">
                {t.arm}: {pct(t.basePassRate)} → {pct(t.headPassRate)}
              </span>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
  return (
    <div className="flex flex-col gap-4">
      <div role="status" className="flex flex-col gap-2">
        {cmp.warning && (
          <div className="flex items-start gap-2 rounded-lg border border-warn/45 bg-warn-tint px-3 py-2.5 text-sm text-fg">
            <TriangleAlert aria-hidden="true" className="mt-0.5 size-4 shrink-0 text-warn" />
            <p className="m-0 min-w-0 break-words">
              <strong>Warning:</strong> {cmp.warning}
            </p>
          </div>
        )}
        <div
          className={cx("rounded-lg border px-3 py-2.5 text-sm text-fg", BANNER_TONES[cmp.verdict] ?? "border-warn/45 bg-warn-tint")}
        >
          <p className="m-0 flex flex-wrap items-center gap-2">
            <strong>Verdict</strong>
            <VerdictBadge verdict={cmp.verdict} />
            <span className="min-w-0 break-words">{cmp.verdictReason}</span>
          </p>
          <p className="m-0 mt-1 text-xs text-muted tabular-nums">
            sign-test p = {cmp.signTestP.toPrecision(3)} on {cmp.arm || "—"} · {cmp.wins} wins / {cmp.losses} losses /{" "}
            {cmp.ties} ties
            {cmp.onlyBase.length > 0 && ` · only in base: ${cmp.onlyBase.join(", ")}`}
            {cmp.onlyHead.length > 0 && ` · only in head: ${cmp.onlyHead.join(", ")}`}
            {versions}
          </p>
        </div>
      </div>
      {cmp.armDeltas.length > 0 && (
        <table className="w-full text-sm max-md:block">
          <thead className="max-md:sr-only">
            <tr>
              <th scope="col">Arm</th>
              <th scope="col" className="md:text-right">
                Pass rate (base → head)
              </th>
              <th scope="col" className="md:text-right">
                Δ pass^k
              </th>
              <th scope="col" className="md:text-right">
                {useMedian ? "Δ median tokens" : "Δ tokens"}
              </th>
              <th scope="col" className="md:text-right">
                {useMedian ? "Δ median USD" : "Δ USD"}
              </th>
              <th scope="col">Pareto (base → head)</th>
            </tr>
          </thead>
          <tbody className="max-md:block">
            {cmp.armDeltas.map((d) => (
              <DeltaRow key={d.arm} d={d} useMedian={useMedian} />
            ))}
          </tbody>
        </table>
      )}
      <div className="[display:grid] grid-cols-1 gap-3 md:grid-cols-2">
        {taskList("Regressions", regressions, "danger")}
        {taskList("Improvements", improvements, "ok")}
      </div>
    </div>
  );
}

const SELECT =
  "block h-9 w-full min-w-0 rounded-md border border-line-strong bg-inset px-2.5 text-sm text-fg focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-focus";

/** A compare option: an entry plus the dataset it was measured on. */
interface CompareRef {
  ref: Ref;
  label: string;
  datasetId: string;
  datasetVersion: string;
}

/** errorText, but a client too old for the benchmark requests gets an upgrade hint. */
function benchErrorText(err: unknown): string {
  if (err instanceof ApiError && err.code === "unsupported") {
    return "This client's lotan version cannot show benchmarks; upgrade it to see them here.";
  }
  return errorText(err);
}

/**
 * Whether a failed compare is the client refusing entries of different dataset
 * versions, which the user may opt to compare anyway: a bad-request naming the
 * dataset version, or any bad-request for one dataset at two versions.
 */
function versionMismatch(err: unknown, b?: CompareRef, h?: CompareRef): boolean {
  if (!(err instanceof ApiError) || err.status !== 400) return false;
  if (/dataset version|allow-version-mismatch/i.test(err.message)) return true;
  return !!b && !!h && b.datasetId === h.datasetId && b.datasetVersion !== h.datasetVersion;
}

function DiffPanel({ clientId, refs }: { clientId: string; refs: CompareRef[] }) {
  const [base, setBase] = useState("");
  const [head, setHead] = useState("");
  // Opt-in, per pair: picking another pair asks again.
  const [allowMismatch, setAllowMismatch] = useState(false);
  const [cmp, setCmp] = useState<BenchCompareResult | null>(null);
  const [error, setError] = useState("");
  const [mismatch, setMismatch] = useState(false);
  const [loading, setLoading] = useState(false);
  const baseId = useId();
  const headId = useId();
  const results = useRef<HTMLDivElement>(null);

  const pick = (b: string, h: string) => {
    setBase(b);
    setHead(h);
    setAllowMismatch(false);
  };

  useEffect(() => {
    setCmp(null);
    setError("");
    setMismatch(false);
    setLoading(false);
    const b = parseRef(base);
    const h = parseRef(head);
    if (!b || !h || refKey(b) === refKey(h)) return;
    let stale = false;
    setLoading(true);
    api
      .benchmarkCompare(clientId, b.id, h.id, allowMismatch)
      .then((res) => !stale && setCmp(res))
      .catch((err) => {
        if (stale) return;
        setError(benchErrorText(err));
        const find = (key: string) => refs.find((r) => refKey(r.ref) === key);
        setMismatch(versionMismatch(err, find(base), find(head)));
      })
      .finally(() => !stale && setLoading(false));
    return () => {
      stale = true;
    };
    // refs only informs the mismatch guess; a refreshed list must not re-compare.
  }, [clientId, base, head, allowMismatch]);

  const options = (
    <>
      <option value="">Select…</option>
      {refs.map(({ ref, label }) => (
        <option key={refKey(ref)} value={refKey(ref)}>
          {label}
        </option>
      ))}
    </>
  );
  const same = base !== "" && base === head;
  return (
    <Panel
      title="Candidate vs. baseline"
      icon={ArrowLeftRight}
      description="Pick a baseline and a candidate; the client compares them per task and arm."
    >
      <div className="flex flex-col gap-4 px-4 py-4">
        <div className="flex flex-col gap-3 sm:flex-row sm:items-end">
          <div className="min-w-0 flex-1">
            <label htmlFor={baseId} className="mb-1 block text-[0.8125rem] font-medium">
              Baseline
            </label>
            <select id={baseId} className={SELECT} value={base} onChange={(e) => pick(e.target.value, head)}>
              {options}
            </select>
          </div>
          <Button
            variant="ghost"
            size="icon"
            aria-label="Swap baseline and candidate"
            title="Swap baseline and candidate"
            disabled={!base && !head}
            className="max-sm:self-center"
            onClick={() => pick(head, base)}
          >
            <ArrowLeftRight aria-hidden="true" className="size-4 max-sm:rotate-90" />
          </Button>
          <div className="min-w-0 flex-1">
            <label htmlFor={headId} className="mb-1 block text-[0.8125rem] font-medium">
              Candidate
            </label>
            <select id={headId} className={SELECT} value={head} onChange={(e) => pick(base, e.target.value)}>
              {options}
            </select>
          </div>
        </div>
        <ErrorText error={error} />
        {mismatch && !allowMismatch && (
          <div className="flex flex-col items-start gap-3 rounded-lg border border-line bg-inset/40 px-3 py-2.5 sm:flex-row sm:items-center sm:justify-between">
            <p className={MUTED}>
              These entries were measured on different dataset versions, so some tasks may have changed between them.
            </p>
            <Button
              variant="secondary"
              size="sm"
              className="shrink-0"
              onClick={() => {
                setAllowMismatch(true);
                // The control goes away: keep focus on the results that replace it.
                results.current?.focus();
              }}
            >
              Compare across dataset versions
            </Button>
          </div>
        )}
        <div ref={results} tabIndex={-1} className="outline-none">
          {same ? (
            <p className={MUTED}>Pick two different entries to compare.</p>
          ) : cmp ? (
            <CompareView cmp={cmp} />
          ) : loading ? (
            <div className="flex flex-col gap-2" role="status" aria-label="Comparing…">
              <Skeleton className="h-14" />
              <Skeleton className="h-24" />
            </div>
          ) : (
            !error && <p className={MUTED}>Pick a baseline and a candidate to compare.</p>
          )}
        </div>
      </div>
    </Panel>
  );
}

function LoadingLists() {
  return (
    <div role="status" aria-label="Loading benchmarks…" className="[display:grid] grid-cols-1 gap-4 md:grid-cols-2">
      {[0, 1].map((i) => (
        <div key={i} className="flex flex-col gap-2 rounded-xl border border-line bg-panel p-4">
          <Skeleton className="h-5 w-40" />
          <Skeleton className="h-10" />
          <Skeleton className="h-10" />
        </div>
      ))}
    </div>
  );
}

export function Benchmarks({ clientId, live }: { clientId: string; live: boolean }) {
  const [list, setList] = useState<BenchList | null>(null);
  const [error, setError] = useState("");
  const [selected, setSelected] = useState<Ref | null>(null);
  const [detail, setDetail] = useState<BenchRunDetail | null>(null);
  const [detailError, setDetailError] = useState("");

  useEffect(() => {
    setList(null);
    setError("");
    setSelected(null);
    if (!live) return;
    let stale = false;
    api
      .benchmarks(clientId)
      .then((res) => {
        if (stale) return;
        setList(res);
        const first = res.snapshots[0]
          ? ({ kind: "snapshot", id: res.snapshots[0].id } as Ref)
          : res.runs[0]
            ? ({ kind: "run", id: res.runs[0].id } as Ref)
            : null;
        setSelected(first);
      })
      .catch((err) => !stale && setError(benchErrorText(err)));
    return () => {
      stale = true;
    };
  }, [clientId, live]);

  useEffect(() => {
    setDetail(null);
    setDetailError("");
    if (!selected) return;
    let stale = false;
    api
      .benchmarkRun(clientId, selected.id, selected.kind)
      .then((res) => !stale && setDetail(res))
      .catch((err) => !stale && setDetailError(benchErrorText(err)));
    return () => {
      stale = true;
    };
  }, [clientId, selected]);

  if (!live) {
    return (
      <div className="rounded-xl border border-dashed border-line-strong bg-panel px-4 py-8 text-center">
        <p className="m-0 font-medium">The client is stale: benchmarks need a live client.</p>
        <p className={cx(MUTED, "mt-1")}>Results reappear once the loop reconnects to the hub.</p>
      </div>
    );
  }
  if (error) return <ErrorText error={error} />;
  if (!list) return <LoadingLists />;

  const snapshots = list.snapshots.map((item) => ({ ref: { kind: "snapshot", id: item.id } as Ref, item }));
  const runs = list.runs.map((item) => ({ ref: { kind: "run", id: item.id } as Ref, item }));
  const all: CompareRef[] = [...snapshots, ...runs].map(({ ref, item }) => ({
    ref,
    label: `${ref.kind === "snapshot" ? "golden" : "run"} ${ref.id}`,
    datasetId: item.datasetId,
    datasetVersion: item.datasetVersion,
  }));
  return (
    <div className="flex flex-col gap-4">
      <div className="[display:grid] grid-cols-1 gap-4 md:grid-cols-2">
        <EntryList
          title="Golden baselines"
          icon={Medal}
          entries={snapshots}
          selected={selected}
          onSelect={setSelected}
          empty="No golden snapshots are committed."
        />
        <EntryList
          title="Local run history"
          icon={History}
          entries={runs}
          selected={selected}
          onSelect={setSelected}
          empty="No local benchmark runs."
        />
      </div>
      {selected === null && (
        <div className="rounded-xl border border-dashed border-line-strong bg-panel px-4 py-8 text-center">
          <FlaskConical aria-hidden="true" className="mx-auto size-6 text-subtle" />
          <p className="m-0 mt-2 font-medium">No benchmark results yet.</p>
          <p className={cx(MUTED, "mt-1")}>Run a benchmark on this repository and its results appear here.</p>
        </div>
      )}
      <ErrorText error={detailError} />
      {selected && !detail && !detailError && (
        <div role="status" aria-label="Loading results…" className="flex flex-col gap-2 rounded-xl border border-line bg-panel p-4">
          <Skeleton className="h-5 w-56" />
          <Skeleton className="h-60" />
        </div>
      )}
      {detail && <DetailPanel key={selected ? refKey(selected) : ""} detail={detail} />}
      {all.length >= 2 && <DiffPanel clientId={clientId} refs={all} />}
    </div>
  );
}
