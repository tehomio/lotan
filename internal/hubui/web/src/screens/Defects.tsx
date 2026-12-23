// The read-only Defects tab of a hub-managed repository: the defect circuit
// breakers and the newest deploy's rollback as banners, the active post-deploy
// soak windows and recent deploys, and the deduplicated escaped defects with
// their caused-by epic and commit, each with an expandable drawer of its
// escape retro (sibling findings, guardrail proposals) and recent events.
// Every call is a GET, re-fetched on `defects` events and on a reconnect;
// nothing here resumes, retros or rolls back (those are `lotan defect` and
// `lotan rollback` on the CLI). A hub without the defects flow answers 501,
// shown as its own inline state.
import {
  Activity,
  ChevronRight,
  GitCommitHorizontal,
  Info,
  Layers,
  OctagonAlert,
  Repeat,
  ShieldAlert,
  Timer,
  Undo2,
  Zap,
  type LucideIcon,
} from "lucide-react";
import { useCallback, useEffect, useId, useState, type ReactNode } from "react";
import { api, ApiError } from "../api";
import { useHub } from "../hub";
import { Ago, Button, cx, LoadError, Skeleton, useLoad, useNow } from "../ui";
import type {
  DefectDetail,
  DefectList,
  DefectRetroView,
  DefectView,
  DeploySoakView,
  RetroGuardrailProposal,
  RetroSiblingFinding,
} from "../types";

/** How many defects and soaks the tab lists. */
const DEFECT_LIMIT = 100;
const SOAK_LIMIT = 20;
/** How many finished deploys and recent events the tab shows. */
const RECENT_SOAKS = 5;
const RECENT_EVENTS = 5;

type Tone = "ok" | "warn" | "danger" | "neutral" | "accent";

const PILL_TONES: Record<Tone, string> = {
  ok: "border-ok/35 bg-ok-tint text-ok",
  warn: "border-warn/35 bg-warn-tint text-warn",
  danger: "border-danger/40 bg-danger-tint text-danger",
  neutral: "border-line bg-neutral-tint text-muted",
  accent: "border-accent/35 bg-accent-tint text-accent",
};

function Pill({ tone, icon: Icon, title, children }: { tone: Tone; icon?: LucideIcon; title?: string; children: ReactNode }) {
  return (
    <span
      title={title}
      className={cx(
        "inline-flex max-w-full min-w-0 items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold",
        PILL_TONES[tone],
      )}
    >
      {Icon && <Icon aria-hidden="true" className="size-3 shrink-0" />}
      <span className="min-w-0 break-all">{children}</span>
    </span>
  );
}

const SEVERITY_TONES: Record<string, Tone> = { p0: "danger", p1: "danger", p2: "warn", p3: "neutral", p4: "neutral" };

const DEFECT_TONES: Record<string, Tone> = {
  open: "danger",
  remediating: "accent",
  fixed: "accent",
  soaking: "accent",
  resolved: "ok",
  unreproducible: "neutral",
  oscillating: "warn",
  suppressed: "neutral",
};

const SOAK_TONES: Record<string, Tone> = {
  verifying: "accent",
  soaking: "accent",
  healthy: "ok",
  rolled_back: "warn",
  rollback_failed: "danger",
};

/** Defects no longer needing anything: listed after the active ones. */
const SETTLED = new Set(["resolved", "unreproducible", "suppressed"]);

const ACTIVE_SOAK = new Set(["verifying", "soaking"]);

const label = (status: string) => status.replaceAll("_", " ");

const shortSha = (sha: string) => sha.slice(0, 7);

/** text ending in a full stop, for free text followed by more prose. */
const sentence = (text: string) => (/[.!?]$/.test(text.trim()) ? text.trim() : `${text.trim()}.`);

function Sha({ sha }: { sha: string }) {
  if (!sha) return <span className="text-muted">unknown</span>;
  return (
    <code title={sha} className="font-mono text-fg">
      {shortSha(sha)}
    </code>
  );
}

/** "in 12m"-style text for a future RFC 3339 time, re-rendering with the shared clock. */
function Until({ iso }: { iso: string }) {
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

const H2 = "m-0 flex flex-wrap items-center gap-2 text-[0.9375rem] font-semibold";
const MUTED = "m-0 text-[0.8125rem] text-muted";

function Count({ n, label: what }: { n: number; label: string }) {
  return (
    <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">
      {n}
      <span className="sr-only"> {what}</span>
    </span>
  );
}

function Panel({
  title,
  icon: Icon,
  count,
  description,
  headingId,
  children,
}: {
  title: string;
  icon: LucideIcon;
  count?: { n: number; label: string };
  description?: ReactNode;
  headingId: string;
  children: ReactNode;
}) {
  return (
    <section aria-labelledby={headingId} className="min-w-0 rounded-xl border border-line bg-panel">
      <header className="border-b border-line px-4 py-3">
        <h2 id={headingId} className={H2}>
          <Icon aria-hidden="true" className="size-4 text-muted" />
          {title}
          {count && <Count n={count.n} label={count.label} />}
        </h2>
        {description && <p className={cx(MUTED, "mt-1")}>{description}</p>}
      </header>
      {children}
    </section>
  );
}

/** An inline state that is neither data nor a failure: standalone, disabled, empty. */
function Notice({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div role="status" className="rounded-xl border border-dashed border-line-strong bg-panel px-4 py-8 text-center">
      <ShieldAlert aria-hidden="true" className="mx-auto size-6 text-subtle" />
      <p className="m-0 mt-2 font-medium">{title}</p>
      <p className={cx(MUTED, "mx-auto mt-1 max-w-prose")}>{children}</p>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Banners

function Banner({ tone, icon: Icon, title, children }: { tone: "warn" | "danger"; icon: LucideIcon; title: ReactNode; children?: ReactNode }) {
  return (
    <div
      role="status"
      className={cx(
        "flex items-start gap-3 rounded-lg border px-3 py-2.5 text-[0.8125rem]",
        tone === "danger" ? "border-danger/45 bg-danger-tint" : "border-warn/45 bg-warn-tint",
      )}
    >
      <Icon aria-hidden="true" className={cx("mt-0.5 size-4 shrink-0", tone === "danger" ? "text-danger" : "text-warn")} />
      <div className="min-w-0 flex-1">
        <p className={cx("m-0 font-semibold", tone === "danger" ? "text-danger" : "text-warn")}>{title}</p>
        {children && <div className="m-0 mt-0.5 break-words text-fg">{children}</div>}
      </div>
    </div>
  );
}

/** The breaker and rollback banners: storm_paused, the failed-rollback halt, oscillation, the newest deploy's rollback. */
function Banners({ list, soaks }: { list: DefectList; soaks: DeploySoakView[] }) {
  const { status } = list;
  const oscillating = list.defects.filter((d) => d.status === "oscillating");
  const newest = soaks[0];
  const banners: ReactNode[] = [];
  if (newest?.status === "rollback_failed") {
    banners.push(
      <Banner key="rollback_failed" tone="danger" icon={OctagonAlert} title="Rollback failed: the runtime is not verified">
        Deploy <Sha sha={newest.deploySha} /> ({newest.adapter}) could not be rolled back to <Sha sha={newest.previousSha} />
        {newest.rollbackReason && <>: {newest.rollbackReason}</>}. Deploy and release holds stay set.
      </Banner>,
    );
  } else if (newest?.status === "rolled_back") {
    banners.push(
      <Banner key="rolled_back" tone="warn" icon={Undo2} title="The newest deploy was rolled back">
        Deploy <Sha sha={newest.deploySha} /> ({newest.adapter}) was rolled back to <Sha sha={newest.previousSha} />{" "}
        {newest.completedAt && <Ago iso={newest.completedAt} />}
        {newest.rollbackReason && <>: {newest.rollbackReason}</>}. Deploy and release holds are set until a forward fix
        ships.
      </Banner>,
    );
  }
  if (status.halted) {
    banners.push(
      <Banner key="halted" tone="danger" icon={OctagonAlert} title="Autonomous defect actions are halted">
        {sentence(status.haltReason || "No reason recorded")} No defect drains or rollbacks run until an admin resumes them with{" "}
        <code className="font-mono">lotan defect resume</code>.
      </Banner>,
    );
  }
  if (status.stormPaused) {
    banners.push(
      <Banner
        key="storm_paused"
        tone="warn"
        icon={Zap}
        title={
          <>
            Defect storm: autonomous drains paused {status.stormPausedAt && <Ago iso={status.stormPausedAt} />}
          </>
        }
      >
        Too many distinct defects arrived at once. New defects are still recorded; an admin resumes drains with{" "}
        <code className="font-mono">lotan defect resume</code>.
      </Banner>,
    );
  }
  if (oscillating.length > 0) {
    banners.push(
      <Banner
        key="oscillating"
        tone="warn"
        icon={Repeat}
        title={`${oscillating.length} ${oscillating.length === 1 ? "defect is" : "defects are"} oscillating`}
      >
        Fixed, then recurred: no further automatic fix is attempted; a person decides. See{" "}
        {oscillating
          .slice(0, 3)
          .map((d) => d.title || d.defectId)
          .join(", ")}
        {oscillating.length > 3 && ` and ${oscillating.length - 3} more`}.
      </Banner>,
    );
  }
  if (banners.length === 0) return null;
  return <div className="flex flex-col gap-2">{banners}</div>;
}

// ---------------------------------------------------------------------------
// Soaks

function ErrorBudget({ soak }: { soak: DeploySoakView }) {
  const max = soak.errorThreshold;
  if (max <= 0) return <span className="text-muted tabular-nums">{soak.errorCount} errors</span>;
  const pct = Math.min(100, Math.round((soak.errorCount / max) * 100));
  return (
    <span className="inline-flex min-w-0 items-center gap-2">
      <span
        role="meter"
        aria-label={`Soak errors for deploy ${shortSha(soak.deploySha)}`}
        aria-valuemin={0}
        aria-valuemax={max}
        aria-valuenow={Math.min(soak.errorCount, max)}
        aria-valuetext={`${soak.errorCount} of ${max} errors before rollback`}
        className="relative h-1.5 w-20 shrink-0 overflow-hidden rounded-full bg-neutral-tint"
      >
        <span
          className={cx("absolute inset-y-0 left-0 rounded-full", pct >= 80 ? "bg-danger" : pct > 0 ? "bg-warn" : "bg-ok")}
          style={{ width: `${pct}%` }}
        />
      </span>
      <span className="tabular-nums">
        {soak.errorCount} / {max} errors
      </span>
    </span>
  );
}

function ActiveSoak({ soak }: { soak: DeploySoakView }) {
  return (
    <li className="flex flex-col gap-1.5 px-4 py-3">
      <p className="m-0 flex flex-wrap items-center gap-2 text-sm">
        <Pill tone={SOAK_TONES[soak.status] ?? "neutral"} icon={Timer}>
          {label(soak.status)}
        </Pill>
        <span className="font-semibold break-all">{soak.adapter || "deploy"}</span>
        <span className="text-muted">
          <Sha sha={soak.deploySha} /> from <Sha sha={soak.previousSha} />
        </span>
      </p>
      <p className="m-0 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted">
        <ErrorBudget soak={soak} />
        <span>
          started <Ago iso={soak.startedAt} />
        </span>
        <span>
          ends <Until iso={soak.soakEndsAt} />
        </span>
        {soak.deployBeadId && <span className="font-mono break-all">{soak.deployBeadId}</span>}
      </p>
    </li>
  );
}

function RecentSoak({ soak }: { soak: DeploySoakView }) {
  return (
    <li className="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2 text-xs">
      <Pill tone={SOAK_TONES[soak.status] ?? "neutral"}>{label(soak.status)}</Pill>
      <span className="font-medium break-all text-fg">{soak.adapter || "deploy"}</span>
      <span className="text-muted">
        <Sha sha={soak.deploySha} />
      </span>
      <span className="text-muted">
        <Ago iso={soak.completedAt || soak.startedAt} />
      </span>
      {soak.rollbackReason && <span className="min-w-0 basis-full break-words text-muted">{soak.rollbackReason}</span>}
    </li>
  );
}

function Soaks({ soaks }: { soaks: DeploySoakView[] }) {
  const headingId = useId();
  const recentId = useId();
  const active = soaks.filter((s) => ACTIVE_SOAK.has(s.status));
  const recent = soaks.filter((s) => !ACTIVE_SOAK.has(s.status)).slice(0, RECENT_SOAKS);
  return (
    <Panel
      title="Deploy soak windows"
      icon={Timer}
      headingId={headingId}
      count={{ n: active.length, label: "active" }}
      description="Each deploy is verified, then watched: errors past the threshold roll the runtime back."
    >
      {active.length > 0 ? (
        <ul aria-labelledby={headingId} className="m-0 list-none divide-y divide-line p-0">
          {active.map((s) => (
            <ActiveSoak key={s.soakId} soak={s} />
          ))}
        </ul>
      ) : (
        <p className={cx(MUTED, "px-4 py-3")}>
          {soaks.length === 0 ? "No post-deploy soak windows recorded yet." : "No deploy is soaking now."}
        </p>
      )}
      {recent.length > 0 && (
        <div className="border-t border-line">
          <h3 id={recentId} className="m-0 px-4 pt-3 text-[0.8125rem] font-semibold">
            Recent deploys
          </h3>
          <ul aria-labelledby={recentId} className="m-0 list-none p-0 pb-1">
            {recent.map((s) => (
              <RecentSoak key={s.soakId} soak={s} />
            ))}
          </ul>
        </div>
      )}
    </Panel>
  );
}

// ---------------------------------------------------------------------------
// Defects

/** The caused-by provenance: the origin epic and commit, with how sure the attribution is. */
function Provenance({ d }: { d: DefectView }) {
  const { epic, bead, commit, confidence } = d.origin ?? { epic: "", bead: "", commit: "", confidence: "" };
  if (!epic && !commit) {
    return (
      <Pill tone="neutral" title="No origin epic or commit is attributed">
        unattributed
      </Pill>
    );
  }
  return (
    <>
      {epic && (
        <Pill tone="accent" icon={Layers} title={bead ? `caused by epic ${epic} (bead ${bead})` : `caused by epic ${epic}`}>
          caused by {epic}
        </Pill>
      )}
      {commit && (
        <Pill tone="accent" icon={GitCommitHorizontal} title={`caused by commit ${commit}`}>
          commit {shortSha(commit)}
        </Pill>
      )}
      {confidence && (
        <Pill tone="neutral" title={`attribution confidence: ${confidence}`}>
          {confidence}
        </Pill>
      )}
    </>
  );
}

function Fact({ term, children }: { term: string; children: ReactNode }) {
  return (
    <div className="flex min-w-0 gap-1">
      <dt className="text-muted">{term}</dt>
      <dd className="m-0 min-w-0 break-all text-fg">{children}</dd>
    </div>
  );
}

function Siblings({ findings, found, filed }: { findings: RetroSiblingFinding[]; found: number; filed: number }) {
  const id = useId();
  return (
    <div>
      <h4 id={id} className="m-0 text-xs font-semibold">
        Sibling findings
        <span className="ml-1.5 font-normal text-muted">
          {found} found · {filed} filed
        </span>
      </h4>
      {findings.length === 0 ? (
        <p className={cx(MUTED, "mt-1 text-xs")}>No latent siblings found.</p>
      ) : (
        <ul aria-labelledby={id} className="m-0 mt-1 flex list-none flex-col gap-1.5 p-0">
          {findings.map((f, i) => (
            <li key={`${f.file}:${f.line ?? 0}:${i}`} className="min-w-0 text-xs">
              <code className="font-mono break-all">
                {f.file}
                {f.line ? `:${f.line}` : ""}
                {f.symbol ? ` (${f.symbol})` : ""}
              </code>{" "}
              {f.bead_id ? (
                <Pill tone="accent">filed {f.bead_id}</Pill>
              ) : (
                <Pill tone="neutral">not filed</Pill>
              )}
              <p className="m-0 mt-0.5 break-words text-muted">{f.summary}</p>
            </li>
          ))}
        </ul>
      )}
    </div>
  );
}

function Guardrails({ proposals, retro }: { proposals: RetroGuardrailProposal[]; retro: DefectRetroView }) {
  const id = useId();
  const reason = retro.report?.tier2_trigger_reason;
  return (
    <div>
      <h4 id={id} className="m-0 text-xs font-semibold">
        Guardrail proposals
      </h4>
      {proposals.length === 0 ? (
        <p className={cx(MUTED, "mt-1 text-xs")}>No guardrail proposed.</p>
      ) : (
        <ul aria-labelledby={id} className="m-0 mt-1 flex list-none flex-col gap-1.5 p-0">
          {proposals.map((p, i) => (
            <li key={`${p.kind}:${p.target_path}:${i}`} className="min-w-0 text-xs">
              <span className="flex flex-wrap items-center gap-1.5">
                <Pill tone={p.tier >= 2 ? "warn" : "neutral"}>tier {p.tier}</Pill>
                <span className="font-medium">{p.kind}</span>
                <code className="font-mono break-all text-muted">{p.target_path}</code>
              </span>
              <p className="m-0 mt-0.5 break-words text-muted">{p.rationale}</p>
            </li>
          ))}
        </ul>
      )}
      {(retro.tier2Eligible || retro.tier2BeadId) && (
        <p className="m-0 mt-1.5 text-xs break-words text-warn">
          Tier-2 eligible{reason ? ` (${reason})` : ""}
          {retro.tier2BeadId ? (
            <>
              : human-gated guardrail bead <code className="font-mono">{retro.tier2BeadId}</code>, never merged automatically.
            </>
          ) : (
            "."
          )}
        </p>
      )}
    </div>
  );
}

function Retro({ retro }: { retro: DefectRetroView }) {
  const report = retro.report ?? {};
  return (
    <article className="flex flex-col gap-3 rounded-lg border border-line bg-inset p-3">
      <header>
        <h3 className="m-0 flex flex-wrap items-center gap-2 text-[0.8125rem] font-semibold">
          Escape retro
          {retro.escapeStage && <Pill tone="warn">{retro.escapeStage}</Pill>}
          {retro.escapeClass && <Pill tone="neutral">{retro.escapeClass}</Pill>}
        </h3>
        <p className="m-0 mt-0.5 text-xs text-muted">
          {retro.originEpic && (
            <>
              origin epic <code className="font-mono">{retro.originEpic}</code> ·{" "}
            </>
          )}
          <Ago iso={retro.createdAt} />
        </p>
      </header>
      {(retro.summary || report.root_cause_summary) && (
        <p className="m-0 text-[0.8125rem] break-words">{retro.summary || report.root_cause_summary}</p>
      )}
      {report.why_missed && (
        <p className="m-0 text-xs break-words text-muted">
          <span className="font-semibold text-fg">Why it escaped: </span>
          {report.why_missed}
        </p>
      )}
      <div className="[display:grid] grid-cols-1 gap-3 md:grid-cols-2">
        <Siblings findings={report.sibling_findings ?? []} found={retro.siblingsFound} filed={retro.siblingsFiled} />
        <Guardrails proposals={report.guardrail_proposals ?? []} retro={retro} />
      </div>
    </article>
  );
}

/** The expanded drawer: one GET of the defect, its events and retros, re-fetched live. */
function DefectDrawer({ hubRepoId, defect, id }: { hubRepoId: string; defect: DefectView; id: string }) {
  const { defectsVersion, reconnectVersion } = useHub();
  const version = defectsVersion[hubRepoId] ?? 0;
  const [detail, setDetail] = useState<DefectDetail | null>(null);
  const eventsId = useId();
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        const d = await api.defect(hubRepoId, defect.defectId, signal);
        if (!signal.aborted) setDetail(d);
      },
      [hubRepoId, defect.defectId],
    ),
  );
  useEffect(() => {
    void reload();
  }, [reload, version, reconnectVersion]);

  const d = detail?.defect ?? defect;
  const events = (detail?.events ?? []).slice(0, RECENT_EVENTS);
  return (
    <div id={id} className="mt-2 flex flex-col gap-3 border-t border-line pt-3">
      <dl className="m-0 flex flex-wrap gap-x-4 gap-y-1 text-xs">
        <Fact term="Defect">
          <code className="font-mono">{d.defectId}</code>
        </Fact>
        <Fact term="Fingerprint">
          <code className="font-mono">{d.fingerprint}</code>
        </Fact>
        {d.deploySha && (
          <Fact term="Deploy">
            <Sha sha={d.deploySha} />
          </Fact>
        )}
        {d.origin?.bead && (
          <Fact term="Origin bead">
            <code className="font-mono">{d.origin.bead}</code>
          </Fact>
        )}
        {d.fixAttempts > 0 && <Fact term="Fix attempts">{d.fixAttempts}</Fact>}
        <Fact term="First seen">
          <Ago iso={d.firstSeenAt} />
        </Fact>
        {d.resolvedAt && (
          <Fact term="Resolved">
            <Ago iso={d.resolvedAt} />
          </Fact>
        )}
      </dl>
      <LoadError error={error && `Defect details: ${error}`} what={`details of ${d.title || d.defectId}`} onRetry={() => void reload()} busy={loading} />
      {!detail && !error && (
        <div role="status" aria-label="Loading defect details…" className="flex flex-col gap-2">
          <Skeleton className="h-4 w-48" />
          <Skeleton className="h-16" />
        </div>
      )}
      {detail &&
        (detail.retros.length === 0 ? (
          <p className={cx(MUTED, "text-xs")}>No escape retro yet: one runs after the fix is verified.</p>
        ) : (
          detail.retros.map((r) => <Retro key={r.retroId} retro={r} />)
        ))}
      {events.length > 0 && (
        <div>
          <h3 id={eventsId} className="m-0 text-[0.8125rem] font-semibold">
            Recent events
          </h3>
          <ul aria-labelledby={eventsId} className="m-0 mt-1 flex list-none flex-col gap-1 p-0 text-xs">
            {events.map((e) => (
              <li key={e.eventId} className="flex flex-wrap items-center gap-x-2 gap-y-0.5 text-muted">
                <span className="font-medium text-fg">{e.source || e.sourceKind}</span>
                {e.severity && <span className="uppercase">{e.severity}</span>}
                {e.deploySha && (
                  <span>
                    deploy <Sha sha={e.deploySha} />
                  </span>
                )}
                <Ago iso={e.occurredAt || e.ingestedAt} />
              </li>
            ))}
          </ul>
        </div>
      )}
    </div>
  );
}

function DefectRow({ hubRepoId, d }: { hubRepoId: string; d: DefectView }) {
  const [open, setOpen] = useState(false);
  const drawerId = useId();
  const title = d.title || d.defectId;
  return (
    <li className="px-4 py-3">
      <div className="flex flex-wrap items-start justify-between gap-x-3 gap-y-2">
        <div className="min-w-0 flex-1">
          <p className="m-0 flex flex-wrap items-center gap-2 text-sm">
            <Pill tone={SEVERITY_TONES[d.severity] ?? "neutral"}>{(d.severity || "p?").toUpperCase()}</Pill>
            <span className="min-w-0 font-semibold break-words">{title}</span>
            <Pill tone={DEFECT_TONES[d.status] ?? "neutral"}>{label(d.status)}</Pill>
          </p>
          <p className="m-0 mt-1.5 flex flex-wrap items-center gap-1.5">
            <Provenance d={d} />
            {d.escapeClass && <Pill tone="neutral">{d.escapeClass}</Pill>}
          </p>
          <p className="m-0 mt-1.5 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted">
            <span className="tabular-nums" title="Occurrences folded into this defect by fingerprint">
              ×{d.occurrenceCount} {d.occurrenceCount === 1 ? "occurrence" : "occurrences"}
            </span>
            {d.recurrenceCount > 0 && (
              <span className="text-warn tabular-nums">
                recurred {d.recurrenceCount}×
              </span>
            )}
            {d.service && <span className="break-all">{d.service}</span>}
            {d.sourceKind && <span>{d.sourceKind}</span>}
            {d.beadId && <code className="font-mono break-all">{d.beadId}</code>}
            {d.fixPrNumber > 0 && <span>fix PR #{d.fixPrNumber}</span>}
            <span>
              last seen <Ago iso={d.lastSeenAt} />
            </span>
          </p>
        </div>
        <Button
          size="sm"
          aria-label={`Details for ${title}`}
          aria-expanded={open}
          aria-controls={open ? drawerId : undefined}
          onClick={() => setOpen((v) => !v)}
        >
          <ChevronRight aria-hidden="true" className={cx("size-3.5 motion-safe:transition-transform", open && "rotate-90")} />
          Details
        </Button>
      </div>
      {open && <DefectDrawer hubRepoId={hubRepoId} defect={d} id={drawerId} />}
    </li>
  );
}

function DefectsPanel({ hubRepoId, list }: { hubRepoId: string; list: DefectList }) {
  const headingId = useId();
  const defects = [...list.defects].sort((a, b) => Number(SETTLED.has(a.status)) - Number(SETTLED.has(b.status)));
  const active = defects.filter((d) => !SETTLED.has(d.status)).length;
  return (
    <Panel
      title="Escaped defects"
      icon={Activity}
      headingId={headingId}
      count={{ n: active, label: "unresolved" }}
      description="Deduplicated by fingerprint, attributed to the epic and commit that caused them."
    >
      {defects.length === 0 ? (
        <p className={cx(MUTED, "px-4 py-3")}>No escaped defects recorded for {hubRepoId}.</p>
      ) : (
        <ul aria-labelledby={headingId} className="m-0 list-none divide-y divide-line p-0">
          {defects.map((d) => (
            <DefectRow key={d.defectId} hubRepoId={hubRepoId} d={d} />
          ))}
        </ul>
      )}
    </Panel>
  );
}

// ---------------------------------------------------------------------------
// The tab

type Data = { list: DefectList; soaks: DeploySoakView[] } | "disabled";

/** The tab's two GETs, re-fetched on the repository's defects events and on a reconnect. */
function useDefects(hubRepoId: string) {
  const { defectsVersion, reconnectVersion } = useHub();
  const version = defectsVersion[hubRepoId] ?? 0;
  const [data, setData] = useState<Data | null>(null);
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          const [list, soaks] = await Promise.all([
            api.defects(hubRepoId, DEFECT_LIMIT, signal),
            api.soaks(hubRepoId, SOAK_LIMIT, signal),
          ]);
          if (!signal.aborted) setData({ list, soaks: soaks.soaks ?? [] });
        } catch (err) {
          // No defects flow on this hub: a state of its own, not a failure to retry.
          if (err instanceof ApiError && err.status === 501) {
            if (!signal.aborted) setData("disabled");
            return;
          }
          throw err;
        }
      },
      [hubRepoId],
    ),
  );
  useEffect(() => {
    if (hubRepoId) void reload();
  }, [hubRepoId, reload, version, reconnectVersion]);
  return { data, error, loading, reload };
}

export function Defects({ hubRepoId }: { hubRepoId: string }) {
  const { data, error, loading, reload } = useDefects(hubRepoId);
  const retry = () => void reload();

  if (!hubRepoId) {
    return (
      <Notice title="Defects are tracked for hub-managed repositories.">
        This loop is standalone, so the hub keeps no escaped defects, deploy soaks or retros for it.
      </Notice>
    );
  }
  if (data === "disabled") {
    return (
      <Notice title="The defects flow is not enabled on this hub.">
        Enable <code className="font-mono">[flows.defects]</code> in lotan-server's{" "}
        <code className="font-mono whitespace-nowrap">--supervisor-config</code> to track escaped defects, deploy soak windows and escape
        retros for {hubRepoId}.
      </Notice>
    );
  }
  const loadError = (
    <LoadError error={error && `Defects: ${error}`} what="defects" onRetry={retry} busy={loading} className="rounded-xl border border-line bg-panel px-4 py-3" />
  );
  if (!data) {
    return error ? (
      loadError
    ) : (
      <div role="status" aria-label="Loading defects…" className="flex flex-col gap-4">
        <Skeleton className="h-28 rounded-xl" />
        <Skeleton className="h-48 rounded-xl" />
      </div>
    );
  }
  return (
    <div className="flex flex-col gap-4">
      {loadError}
      <p className={cx(MUTED, "flex items-start gap-1.5")}>
        <Info aria-hidden="true" className="mt-0.5 size-3.5 shrink-0" />
        <span>
        Read-only: resume, retro and rollback run from <code className="font-mono">lotan defect</code> and{" "}
        <code className="font-mono">lotan rollback</code>.
        </span>
      </p>
      <Banners list={data.list} soaks={data.soaks} />
      <Soaks soaks={data.soaks} />
      <DefectsPanel hubRepoId={hubRepoId} list={data.list} />
    </div>
  );
}
