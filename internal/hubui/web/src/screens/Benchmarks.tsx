// Read-only benchmark results: golden snapshots, local runs, per-arm metrics, a
// cost/pass-rate Pareto chart and a candidate-vs-baseline diff. Nothing here
// starts or changes a run; every call is a GET relayed to the client.
import { useEffect, useState } from "react";
import { api, errorText } from "../api";
import { Ago, Empty, ErrorText, Section } from "../ui";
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
const wall = (ms: number) => (ms >= 1000 ? `${(ms / 1000).toFixed(1)}s` : `${Math.round(ms)}ms`);
const signed = (v: number, f: (n: number) => string) => (v > 0 ? "+" : v < 0 ? "−" : "") + f(Math.abs(v));

function Delta({ v, f, goodWhenPositive = true }: { v: number; f: (n: number) => string; goodWhenPositive?: boolean }) {
  const good = goodWhenPositive ? v > 0 : v < 0;
  const bad = goodWhenPositive ? v < 0 : v > 0;
  return <span className={good ? "delta-pos" : bad ? "delta-neg" : ""}>{signed(v, f)}</span>;
}

export function VerdictBadge({ verdict }: { verdict: string }) {
  if (!verdict) return null;
  return <span className={`badge verdict-${verdict}`}>{verdict}</span>;
}

function Meta({ e }: { e: BenchSnapshotSummary | BenchRunSummary }) {
  return (
    <span className="muted small">
      {e.model || "?"} · matrix {e.matrix || "?"} · {e.datasetId}
      {e.datasetVersion && `@${e.datasetVersion}`} · <Ago iso={e.createdAt} />
    </span>
  );
}

function EntryList({
  title,
  entries,
  selected,
  onSelect,
  empty,
}: {
  title: string;
  entries: { ref: Ref; item: BenchSnapshotSummary | BenchRunSummary }[];
  selected: Ref | null;
  onSelect: (r: Ref) => void;
  empty: string;
}) {
  return (
    <Section title={title} count={entries.length}>
      {entries.length === 0 ? (
        <Empty>{empty}</Empty>
      ) : (
        <ul>
          {entries.map(({ ref, item }) => (
            <li key={refKey(ref)} className={selected && refKey(selected) === refKey(ref) ? "selected" : ""}>
              <button type="button" aria-label={`View ${ref.id}`} onClick={() => onSelect(ref)}>
                <span className="mono">{ref.id}</span>
              </button>
              <VerdictBadge verdict={item.verdict} />
              {"status" in item && item.status && <span className="badge stale">{item.status}</span>}
              <Meta e={item} />
            </li>
          ))}
        </ul>
      )}
    </Section>
  );
}

function ArmTable({ arms }: { arms: BenchArmSummary[] }) {
  return (
    <table>
      <thead>
        <tr>
          <th>Arm</th>
          <th>Pass rate (95% Wilson CI)</th>
          <th>pass^k</th>
          <th>Mean tokens</th>
          <th>Mean USD</th>
          <th>Cache hit</th>
          <th>Mean wall</th>
          <th>Pareto</th>
        </tr>
      </thead>
      <tbody>
        {arms.map((a) => (
          <tr key={a.arm}>
            <td className="mono">{a.arm}</td>
            <td>
              {pct(a.passRate)}{" "}
              <span className="muted small">
                [{pct(a.wilsonLo)}–{pct(a.wilsonHi)}] · {a.passed}/{a.valid}
              </span>
            </td>
            <td>{pct(a.passPowK)}</td>
            <td>{Math.round(a.meanTokens).toLocaleString("en-US")}</td>
            <td>{usd(a.meanUsd, a.usdKnown)}</td>
            <td>{pct(a.meanCacheHitRatio)}</td>
            <td>{wall(a.meanWallMs)}</td>
            <td>{a.paretoOptimal && <span className="badge pareto">Pareto</span>}</td>
          </tr>
        ))}
      </tbody>
    </table>
  );
}

const W = 640;
const H = 340;
const PAD = { l: 56, r: 24, t: 16, b: 48 };

/** Pure-SVG scatter: cost per trial (USD, else tokens) against pass rate. */
export function ParetoChart({ arms }: { arms: BenchArmSummary[] }) {
  const useUsd = arms.length > 0 && arms.every((a) => a.usdKnown);
  const cost = (a: BenchArmSummary) => (useUsd ? a.meanUsd : a.meanTokens);
  const fmtX = (v: number) => (useUsd ? `$${v.toFixed(v < 0.1 ? 4 : 2)}` : Math.round(v).toLocaleString("en-US"));
  const maxX = Math.max(...arms.map(cost), 0) || 1;
  const x = (v: number) => PAD.l + (v / maxX) * (W - PAD.l - PAD.r);
  const y = (rate: number) => PAD.t + (1 - rate) * (H - PAD.t - PAD.b);
  const frontier = arms
    .filter((a) => a.paretoOptimal)
    .sort((a, b) => cost(a) - cost(b))
    .map((a) => `${x(cost(a))},${y(a.passRate)}`)
    .join(" ");
  const xTicks = [0, 0.25, 0.5, 0.75, 1].map((f) => f * maxX);
  return (
    <svg
      className="pareto-chart"
      viewBox={`0 0 ${W} ${H}`}
      role="img"
      aria-label={`Pareto chart of pass rate against mean ${useUsd ? "USD" : "tokens"} per trial`}
    >
      {[0, 0.25, 0.5, 0.75, 1].map((r) => (
        <g key={r}>
          <line className="grid-line" x1={PAD.l} x2={W - PAD.r} y1={y(r)} y2={y(r)} />
          <text className="tick" x={PAD.l - 6} y={y(r) + 4} textAnchor="end">
            {pct(r, 0)}
          </text>
        </g>
      ))}
      {xTicks.map((v) => (
        <text key={v} className="tick" x={x(v)} y={H - PAD.b + 16} textAnchor="middle">
          {fmtX(v)}
        </text>
      ))}
      <line className="axis" x1={PAD.l} x2={W - PAD.r} y1={y(0)} y2={y(0)} />
      <line className="axis" x1={PAD.l} x2={PAD.l} y1={y(1)} y2={y(0)} />
      <text className="axis-label" x={(PAD.l + W - PAD.r) / 2} y={H - 8} textAnchor="middle">
        {useUsd ? "Mean USD per trial" : "Mean tokens per trial"}
      </text>
      <text className="axis-label" transform={`translate(14 ${(PAD.t + H - PAD.b) / 2}) rotate(-90)`} textAnchor="middle">
        Pass rate
      </text>
      {frontier.includes(" ") && <polyline className="frontier" strokeDasharray="5 4" points={frontier} />}
      {arms.map((a) => (
        <g key={a.arm}>
          <circle className={`point${a.paretoOptimal ? " optimal" : ""}`} cx={x(cost(a))} cy={y(a.passRate)} r={6}>
            <title>
              {`${a.arm}: pass rate ${pct(a.passRate)}, ${useUsd ? usd(a.meanUsd, true) : `${Math.round(a.meanTokens)} tokens`} per trial${
                a.paretoOptimal ? " (Pareto-optimal)" : ""
              }`}
            </title>
          </circle>
          <text className="point-label" x={x(cost(a)) + 9} y={y(a.passRate) + 4}>
            {a.arm}
          </text>
        </g>
      ))}
    </svg>
  );
}

function DetailPanel({ detail }: { detail: BenchRunDetail }) {
  const s = detail.summary;
  return (
    <>
      <Section title={s ? `Arm comparison — ${s.id}` : "Arm comparison"} count={detail.arms.length}>
        {s && (
          <p className="muted small">
            {s.harness} · tier {s.tier} · {s.repeats} repeats · {s.gitSha.slice(0, 12)} {s.verdictReason}
          </p>
        )}
        {detail.arms.length === 0 ? <Empty>This run has no arm results.</Empty> : <ArmTable arms={detail.arms} />}
      </Section>
      {detail.arms.length > 0 && (
        <Section title="Cost vs. pass rate">
          <ParetoChart arms={detail.arms} />
        </Section>
      )}
    </>
  );
}

function DeltaRow({ d }: { d: BenchArmDelta }) {
  return (
    <tr>
      <td className="mono">{d.arm}</td>
      <td>
        {pct(d.basePassRate)} → {pct(d.headPassRate)} (<Delta v={d.passRateDelta} f={(n) => pct(n)} />)
      </td>
      <td>
        <Delta v={d.passPowKDelta} f={(n) => pct(n)} />
      </td>
      <td>
        <Delta v={d.meanTokensDelta} f={(n) => Math.round(n).toLocaleString("en-US")} goodWhenPositive={false} />
      </td>
      <td>{d.usdKnown ? <Delta v={d.meanUsdDelta} f={(n) => `$${n.toFixed(4)}`} goodWhenPositive={false} /> : "—"}</td>
      <td>
        {d.basePareto ? "yes" : "no"} → {d.headPareto ? "yes" : "no"}
      </td>
    </tr>
  );
}

function CompareView({ cmp }: { cmp: BenchCompareResult }) {
  const regressions = cmp.taskDeltas.filter((t) => t.delta < 0);
  const improvements = cmp.taskDeltas.filter((t) => t.delta > 0);
  const taskList = (title: string, items: typeof regressions) => (
    <div>
      <h3>
        {title} <span className="count">{items.length}</span>
      </h3>
      {items.length === 0 ? (
        <Empty>None.</Empty>
      ) : (
        <ul className="list">
          {items.map((t) => (
            <li key={`${t.taskId}/${t.arm}`}>
              <span className="mono">{t.taskId}</span> · {t.arm}: {pct(t.basePassRate)} → {pct(t.headPassRate)}
            </li>
          ))}
        </ul>
      )}
    </div>
  );
  return (
    <>
      <p className={`banner verdict-${cmp.verdict}`} role="status">
        <strong>Verdict: </strong>
        <VerdictBadge verdict={cmp.verdict} /> {cmp.verdictReason}
        <br />
        <span className="small">
          sign-test p = {cmp.signTestP.toPrecision(3)} on {cmp.arm || "—"} · {cmp.wins} wins / {cmp.losses} losses /{" "}
          {cmp.ties} ties
          {cmp.onlyBase.length > 0 && ` · only in base: ${cmp.onlyBase.join(", ")}`}
          {cmp.onlyHead.length > 0 && ` · only in head: ${cmp.onlyHead.join(", ")}`}
        </span>
      </p>
      <table>
        <thead>
          <tr>
            <th>Arm</th>
            <th>Pass rate (base → head)</th>
            <th>Δ pass^k</th>
            <th>Δ tokens</th>
            <th>Δ USD</th>
            <th>Pareto (base → head)</th>
          </tr>
        </thead>
        <tbody>
          {cmp.armDeltas.map((d) => (
            <DeltaRow key={d.arm} d={d} />
          ))}
        </tbody>
      </table>
      <div className="grid">
        {taskList("Regressions", regressions)}
        {taskList("Improvements", improvements)}
      </div>
    </>
  );
}

function DiffPanel({ clientId, refs }: { clientId: string; refs: { ref: Ref; label: string }[] }) {
  const [base, setBase] = useState("");
  const [head, setHead] = useState("");
  const [cmp, setCmp] = useState<BenchCompareResult | null>(null);
  const [error, setError] = useState("");

  useEffect(() => {
    setCmp(null);
    setError("");
    const b = parseRef(base);
    const h = parseRef(head);
    if (!b || !h || refKey(b) === refKey(h)) return;
    let stale = false;
    api
      .benchmarkCompare(clientId, b.id, h.id)
      .then((res) => !stale && setCmp(res))
      .catch((err) => !stale && setError(errorText(err)));
    return () => {
      stale = true;
    };
  }, [clientId, base, head]);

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
  return (
    <Section title="Candidate vs. baseline">
      <div className="diff-pick">
        <label>
          Baseline{" "}
          <select value={base} onChange={(e) => setBase(e.target.value)}>
            {options}
          </select>
        </label>
        <label>
          Candidate{" "}
          <select value={head} onChange={(e) => setHead(e.target.value)}>
            {options}
          </select>
        </label>
      </div>
      <ErrorText error={error} />
      {cmp ? <CompareView cmp={cmp} /> : !error && <Empty>Pick a baseline and a candidate to compare.</Empty>}
    </Section>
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
      .catch((err) => !stale && setError(errorText(err)));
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
      .catch((err) => !stale && setDetailError(errorText(err)));
    return () => {
      stale = true;
    };
  }, [clientId, selected]);

  if (!live) return <Empty>The client is stale: benchmarks need a live client.</Empty>;
  if (error) return <ErrorText error={error} />;
  if (!list) return <Empty>Loading…</Empty>;

  const snapshots = list.snapshots.map((item) => ({ ref: { kind: "snapshot", id: item.id } as Ref, item }));
  const runs = list.runs.map((item) => ({ ref: { kind: "run", id: item.id } as Ref, item }));
  const all = [...snapshots, ...runs].map(({ ref }) => ({
    ref,
    label: `${ref.kind === "snapshot" ? "golden" : "run"} ${ref.id}`,
  }));
  return (
    <>
      <div className="bench-lists">
        <EntryList
          title="Golden baselines"
          entries={snapshots}
          selected={selected}
          onSelect={setSelected}
          empty="No golden snapshots are committed."
        />
        <EntryList
          title="Local run history"
          entries={runs}
          selected={selected}
          onSelect={setSelected}
          empty="No local benchmark runs."
        />
      </div>
      <ErrorText error={detailError} />
      {detail && <DetailPanel detail={detail} />}
      {all.length >= 2 && <DiffPanel clientId={clientId} refs={all} />}
    </>
  );
}
