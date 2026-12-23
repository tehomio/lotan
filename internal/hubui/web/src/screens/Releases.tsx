// The Releases tab of a hub-managed repository (/repos/:client/releases): the
// agentic release pipeline's state for one repository. A release plan card
// (risk class and score with its reasons, the migration collision that blocks
// it, approval and staging gates, the admitted items) with confirmed Promote
// and Freeze; the RC qualification and ReleaseReadiness attestation panel
// (Layer 1 and Layer 2 elapsed against their 20m and 15m caps, Ring 0b
// staging, Golden Tier A/B and cost, the RC cycle count, filed beads, any
// waiver) with a confirmed admin Waive; and the Ring 0 -> 1 -> 2 promotion
// tracker, where a soaking Ring 1 can be reported healthy or failed (failing
// it freezes the train). Data comes from GET release-plans,
// release-qualifications and release-promotions, re-fetched on the
// repository's release-pipeline events and on a reconnect. Promote and Waive
// are admin-only on the hub; a refusal (403, or a 409 gate code) stays in the
// dialog as its error.
import {
  ClipboardList,
  GitCommitHorizontal,
  Info,
  OctagonAlert,
  Rocket,
  ShieldAlert,
  ShieldCheck,
  Snowflake,
  TriangleAlert,
  type LucideIcon,
} from "lucide-react";
import { useCallback, useEffect, useId, useState, type ReactNode } from "react";
import { api, ApiError } from "../api";
import { ConfirmDialog } from "../components/ConfirmDialog";
import { useHub } from "../hub";
import { Link } from "../router";
import { Ago, Button, cx, LoadError, Skeleton, useLoad } from "../ui";
import { Pill, type Tone } from "./Dependencies";
import type {
  ReleasePlanView,
  ReleasePromotionView,
  ReleaseQualificationView,
  ReleaseTrainView,
} from "../types";

/** How many plans, qualifications and promotion rows the tab reads. */
const PLAN_LIMIT = 50;
const QUAL_LIMIT = 100;
const PROMO_LIMIT = 100;

/** The hub's caps: Layer 1 (deterministic) and Layer 2 (agentic) wall clock, and reason bytes. */
export const LAYER1_CAP_MS = 20 * 60 * 1000;
export const LAYER2_CAP_MS = 15 * 60 * 1000;
const MAX_RELEASE_REASON_BYTES = 1024;

/** Risk scores at or above this make a plan solo; the meter's scale tops out at 100. */
const SOLO_SCORE = 50;
const RISK_SCALE = 100;

const PLAN_STATES: Record<string, { label: string; tone: Tone }> = {
  draft: { label: "Draft", tone: "neutral" },
  awaiting_plan_approval: { label: "Awaiting plan approval", tone: "warn" },
  active: { label: "Active", tone: "accent" },
  qualifying: { label: "Qualifying RC", tone: "accent" },
  awaiting_promotion_approval: { label: "Awaiting promotion approval", tone: "warn" },
  promoting: { label: "Promoting", tone: "accent" },
  soaking: { label: "Soaking", tone: "accent" },
  released: { label: "Released", tone: "ok" },
  frozen: { label: "Frozen", tone: "danger" },
  needs_human: { label: "Needs a person", tone: "danger" },
  cancelled: { label: "Cancelled", tone: "neutral" },
};

const TRAIN_KINDS: Record<string, { label: string; tone: Tone; hint: string }> = {
  patch: { label: "patch", tone: "ok", hint: "Auto-admitted; batches with other patch-safe changes." },
  batchable: { label: "batchable", tone: "warn", hint: "Batches with others once an admin approves the plan." },
  solo: { label: "solo", tone: "danger", hint: "Ships alone: plan and promotion approval, Ring 0b staging." },
};

const QUAL_TONES: Record<string, Tone> = {
  queued: "neutral",
  running: "accent",
  passed: "ok",
  failed: "danger",
  waived: "warn",
  superseded: "neutral",
};

const PROMO_TONES: Record<string, Tone> = {
  pending: "neutral",
  deploying: "accent",
  soaking: "accent",
  healthy: "ok",
  rolled_back: "warn",
  rollback_failed: "danger",
  frozen: "danger",
};

/** Plans that no longer gate anything: the tab prefers a plan still in flight. */
const TERMINAL_PLAN = new Set(["released", "cancelled"]);
/** States the hub promotes from, once the RC head is attested. */
const PROMOTABLE = new Set(["active", "qualifying", "awaiting_promotion_approval", "needs_human"]);
/** Qualifications an admin may still waive (passed needs none; superseded is refused). */
const WAIVABLE = new Set(["queued", "running", "failed"]);

const RINGS = [
  { ring: "ring0_rc", name: "Ring 0", detail: "RC sandbox" },
  { ring: "ring0_staging", name: "Ring 0b", detail: "Staging" },
  { ring: "ring1_prod_soak", name: "Ring 1", detail: "Production soak" },
  { ring: "ring2_fleet", name: "Ring 2", detail: "Fleet rollout" },
] as const;

const words = (s: string) => s.replaceAll("_", " ");

const shortSha = (sha: string) => sha.slice(0, 7);

/** text ending in a full stop, for free text followed by more prose. */
const sentence = (text: string) => (/[.!?]$/.test(text.trim()) ? text.trim() : `${text.trim()}.`);

/** A free-form stage status (passed, failed, running, skipped, ...) as a tone. */
function stageTone(status: string): Tone {
  const s = status.trim().toLowerCase();
  if (["passed", "pass", "ok", "success", "healthy", "green"].includes(s)) return "ok";
  if (["failed", "fail", "failure", "error", "red", "rollback_failed"].includes(s)) return "danger";
  if (["running", "queued", "pending", "deploying", "soaking", "in_progress"].includes(s)) return "accent";
  if (["waived", "flaky", "warn", "rolled_back"].includes(s)) return "warn";
  return "neutral";
}

/** "12m 30s"-style text for a duration in milliseconds. */
export function formatDuration(ms: number): string {
  const s = Math.max(0, Math.round(ms / 1000));
  if (s < 60) return `${s}s`;
  const m = Math.floor(s / 60);
  return s % 60 ? `${m}m ${s % 60}s` : `${m}m`;
}

/**
 * Whether q vouches for exactly headSha, as the hub decides it: matching heads
 * and passed, or waived by an admin with a reason.
 */
export function attestationSatisfied(q: ReleaseQualificationView | undefined, headSha: string): boolean {
  const want = headSha.trim().toLowerCase();
  if (!q || !want || q.headSha.trim().toLowerCase() !== want) return false;
  if (q.status === "passed") return true;
  return q.status === "waived" && q.waiverRole === "admin" && (q.waiverReason ?? "").trim() !== "";
}

/** The plan the tab opens on: the newest one still in flight, else the newest. */
export function currentPlan(plans: readonly ReleasePlanView[]): ReleasePlanView | undefined {
  return plans.find((p) => !TERMINAL_PLAN.has(p.state)) ?? plans[0];
}

/**
 * A plan's qualifications, newest first: linked by plan id, or unlinked but at
 * its RC head for its component (the hub looks attestations up by repository,
 * head and plan component, so another component's RC never vouches for it).
 */
function planQualifications(plan: ReleasePlanView, quals: readonly ReleaseQualificationView[]) {
  const head = (plan.rcHeadSha ?? "").toLowerCase();
  return quals.filter(
    (q) => q.planId === plan.planId || (!q.planId && head !== "" && q.headSha.toLowerCase() === head && q.component === plan.component),
  );
}

/** The qualification a plan is judged by: the live one at its RC head, else the newest. */
function currentQualification(plan: ReleasePlanView, quals: readonly ReleaseQualificationView[]) {
  const head = (plan.rcHeadSha ?? "").toLowerCase();
  return quals.find((q) => head !== "" && q.headSha.toLowerCase() === head && q.status !== "superseded") ?? quals[0];
}

/**
 * q's Ring 0b staging status for plan, as the hub reads it: on a plan that
 * requires staging, an unset or "skipped" status (the store's default) is still
 * pending unless an admin waived the RC; "skipped" means not required otherwise.
 */
function stagingStatus(plan: ReleasePlanView, q: ReleaseQualificationView | undefined): string {
  const s = q?.stagingStatus ?? "";
  if (!plan.requiresStaging) return s || "skipped";
  if (s !== "" && s !== "skipped") return s;
  return q?.status === "waived" ? "waived" : "pending";
}

const H2 = "m-0 flex flex-wrap items-center gap-2 text-[0.9375rem] font-semibold";
const MUTED = "m-0 text-[0.8125rem] text-muted";

function Sha({ sha }: { sha: string }) {
  if (!sha) return <span className="text-muted">none</span>;
  return (
    <code title={sha} className="font-mono text-fg">
      {shortSha(sha)}
    </code>
  );
}

function Panel({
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

function Banner({ tone, icon: Icon, title, children }: { tone: "warn" | "danger" | "neutral"; icon: LucideIcon; title: ReactNode; children?: ReactNode }) {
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
function Notice({ title, children }: { title: string; children: ReactNode }) {
  return (
    <div role="status" className="rounded-xl border border-dashed border-line-strong bg-panel px-4 py-8 text-center">
      <Rocket aria-hidden="true" className="mx-auto size-6 text-subtle" />
      <p className="m-0 mt-2 font-medium">{title}</p>
      <p className={cx(MUTED, "mx-auto mt-1 max-w-prose")}>{children}</p>
    </div>
  );
}

/** A labelled bar: value against max, with the text screen readers hear. */
function Meter({ label, value, max, valueText, tone }: { label: string; value: number; max: number; valueText: string; tone: Tone }) {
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

function Fact({ term, children }: { term: string; children: ReactNode }) {
  return (
    <div className="flex min-w-0 flex-wrap items-center gap-x-1.5">
      <dt className="text-muted">{term}</dt>
      <dd className="m-0 min-w-0 break-words text-fg">{children}</dd>
    </div>
  );
}

// ---------------------------------------------------------------------------
// Release plan

function PlanStatePill({ state }: { state: string }) {
  const s = PLAN_STATES[state] ?? { label: words(state || "unknown"), tone: "neutral" as Tone };
  return (
    <Pill tone={s.tone}>
      <span className="sr-only">State: </span>
      {s.label}
    </Pill>
  );
}

function TrainKindPill({ kind }: { kind: string }) {
  const k = TRAIN_KINDS[kind] ?? { label: kind || "unscored", tone: "neutral" as Tone, hint: "" };
  return (
    <Pill tone={k.tone} title={k.hint || undefined}>
      <span className="sr-only">Train: </span>
      {k.label}
    </Pill>
  );
}

function RiskMeter({ plan }: { plan: ReleasePlanView }) {
  const tone: Tone = plan.trainKind === "solo" || plan.riskScore >= SOLO_SCORE ? "danger" : plan.trainKind === "batchable" ? "warn" : "ok";
  return (
    <div className="flex min-w-0 flex-col gap-1.5">
      <p className="m-0 flex items-baseline justify-between gap-2 text-[0.8125rem]">
        <span className="font-medium">Risk score</span>
        <span className="font-semibold tabular-nums">
          {plan.riskScore}
          <span className="font-normal text-muted"> (solo at {SOLO_SCORE})</span>
        </span>
      </p>
      <Meter
        label={`Risk score of ${plan.planId}`}
        value={plan.riskScore}
        max={RISK_SCALE}
        valueText={`${plan.riskScore}, ${plan.trainKind || "unscored"} train`}
        tone={tone}
      />
    </div>
  );
}

function Gate({ on, children }: { on: boolean; children: ReactNode }) {
  return (
    <li className="flex items-center gap-1.5">
      <span aria-hidden="true" className={cx("size-1.5 shrink-0 rounded-full", on ? "bg-warn" : "border border-line-strong")} />
      <span className={on ? "text-fg" : "text-muted"}>{children}</span>
    </li>
  );
}

/** Why Promote is unavailable for plan, or "" when it is; visible says whether to show it in the card. */
function promoteBlocker(plan: ReleasePlanView, qual: ReleaseQualificationView | undefined): { why: string; visible: boolean } {
  if (!PROMOTABLE.has(plan.state)) {
    return { why: `A ${PLAN_STATES[plan.state]?.label.toLowerCase() ?? words(plan.state)} plan cannot be promoted.`, visible: false };
  }
  if (plan.collisionError) return { why: "A plan with a migration version collision cannot be promoted.", visible: false };
  if (!attestationSatisfied(qual, plan.rcHeadSha || qual?.headSha || "")) {
    return { why: "Promote needs a passing or admin-waived RC attestation for the plan's head.", visible: true };
  }
  return { why: "", visible: false };
}

function PromoteAction({
  hubRepoId,
  plan,
  qual,
  blocked,
  hintId,
  onDone,
}: {
  hubRepoId: string;
  plan: ReleasePlanView;
  qual: ReleaseQualificationView | undefined;
  blocked: boolean;
  hintId: string;
  onDone: () => void;
}) {
  const { connected } = useHub();
  const head = plan.rcHeadSha || qual?.headSha || "";
  return (
    <ConfirmDialog
      trigger={
        <Button variant="primary" size="sm" disabled={!connected || blocked} aria-describedby={blocked ? hintId : undefined}>
          <Rocket aria-hidden="true" className="size-3.5" />
          Promote
        </Button>
      }
      title={`Promote ${plan.planId}?`}
      tone="primary"
      confirmLabel="Promote release"
      reasonLabel="Note"
      maxReasonBytes={MAX_RELEASE_REASON_BYTES}
      description={
        <>
          <p className="m-0">
            Admin only. Promotes the {plan.trainKind} plan at head <Sha sha={head} />
            {plan.rcTag && (
              <>
                {" "}
                (<span className="font-mono text-fg">{plan.rcTag}</span>)
              </>
            )}{" "}
            to a stable release. The hub re-checks the attestation for exactly this head, the release hold and the
            collision state first.
          </p>
          {plan.promoteApprovalId && <p className="m-0 mt-1">This also approves its pending release-promote card.</p>}
        </>
      }
      onConfirm={async (note) => {
        await api.promoteReleasePlan(hubRepoId, plan.planId, head, note);
        onDone();
      }}
    />
  );
}

function FreezeAction({ hubRepoId, plan, onDone }: { hubRepoId: string; plan: ReleasePlanView; onDone: () => void }) {
  const { connected } = useHub();
  const can = !TERMINAL_PLAN.has(plan.state) && plan.state !== "frozen";
  return (
    <ConfirmDialog
      trigger={
        <Button size="sm" disabled={!connected || !can}>
          <Snowflake aria-hidden="true" className="size-3.5" />
          Freeze
        </Button>
      }
      title={`Freeze ${plan.planId}?`}
      confirmLabel="Freeze plan"
      reasonLabel="Reason"
      maxReasonBytes={MAX_RELEASE_REASON_BYTES}
      description="The plan stops: no RC is qualified or promoted from it until an admin resumes it. The hub audit-logs the freeze."
      onConfirm={async (reason) => {
        await api.freezeReleasePlan(hubRepoId, plan.planId, reason);
        onDone();
      }}
    />
  );
}

function PlanCard({ hubRepoId, plan, qual, onChanged }: { hubRepoId: string; plan: ReleasePlanView; qual: ReleaseQualificationView | undefined; onChanged: () => void }) {
  const headingId = useId();
  const reasonsId = useId();
  const itemsId = useId();
  const hintId = useId();
  const awaiting = plan.state === "awaiting_plan_approval" || plan.state === "awaiting_promotion_approval";
  const blocker = promoteBlocker(plan, qual);
  return (
    <Panel
      title={`Release plan ${plan.planId}`}
      icon={ClipboardList}
      headingId={headingId}
      badges={
        <>
          <TrainKindPill kind={plan.trainKind} />
          <PlanStatePill state={plan.state} />
        </>
      }
      description={
        <span className="flex flex-wrap gap-x-3 gap-y-0.5">
          {plan.component && (
            <span>
              component <span className="font-mono text-fg">{plan.component}</span>
            </span>
          )}
          {plan.targetVersion && (
            <span>
              target <span className="font-mono text-fg">{plan.targetVersion}</span>
            </span>
          )}
          {plan.archetype && <span>{plan.archetype}</span>}
          {plan.createdBy && <span>created by {plan.createdBy}</span>}
          <span>
            updated <Ago iso={plan.updatedAt} />
          </span>
        </span>
      }
      actions={
        <>
          <PromoteAction hubRepoId={hubRepoId} plan={plan} qual={qual} blocked={blocker.why !== ""} hintId={hintId} onDone={onChanged} />
          <FreezeAction hubRepoId={hubRepoId} plan={plan} onDone={onChanged} />
        </>
      }
    >
      <div className="flex flex-col gap-3 px-4 py-3">
        {blocker.why &&
          (blocker.visible ? (
            <p id={hintId} className={cx(MUTED, "flex items-start gap-1.5")}>
              <Info aria-hidden="true" className="mt-0.5 size-3.5 shrink-0" />
              <span>{blocker.why}</span>
            </p>
          ) : (
            <span id={hintId} className="sr-only">
              {blocker.why}
            </span>
          ))}
        {plan.collisionError && (
          <Banner tone="danger" icon={OctagonAlert} title="Migration version collision: the plan is blocked">
            {plan.collisionError}. Rebase the migration to the next free version; no capability merge, approval or
            promotion proceeds until it clears.
          </Banner>
        )}
        {plan.state === "frozen" && (
          <Banner tone="danger" icon={Snowflake} title="This plan is frozen">
            {plan.freezeReason || "No reason recorded."}
          </Banner>
        )}
        {plan.waitingReason && (
          <Banner tone="neutral" icon={Info} title="Automatic progression paused">
            {plan.waitingReason}
          </Banner>
        )}
        {plan.state === "needs_human" && (
          <Banner tone="danger" icon={TriangleAlert} title={`RC cycles exhausted (${plan.rcCyclesUsed}/${plan.maxRcCycles})`}>
            The last RC failed on its final cycle. A person decides: land a fix and re-qualify, or waive the qualification.
          </Banner>
        )}
        {awaiting && (
          <p className={cx(MUTED, "flex items-start gap-1.5")}>
            <Info aria-hidden="true" className="mt-0.5 size-3.5 shrink-0" />
            <span>
              An admin decides the {plan.state === "awaiting_plan_approval" ? "release-plan-approve" : "release-promote"} card under{" "}
              <Link to="/supervisors" className="underline">
                Pending approvals
              </Link>
              .
            </span>
          </p>
        )}
        <div className="[display:grid] grid-cols-1 gap-4 md:grid-cols-2">
          <div className="flex min-w-0 flex-col gap-2">
            <RiskMeter plan={plan} />
            {plan.riskReasons.length > 0 ? (
              <>
                <h3 id={reasonsId} className="m-0 text-[0.8125rem] font-semibold">
                  Risk reasons
                </h3>
                <ul aria-labelledby={reasonsId} className="m-0 flex list-disc flex-col gap-0.5 pl-5 text-[0.8125rem] break-words">
                  {plan.riskReasons.map((r, i) => (
                    <li key={`${i}:${r}`}>{r}</li>
                  ))}
                </ul>
              </>
            ) : (
              <p className={MUTED}>No risk signals matched.</p>
            )}
          </div>
          <div className="flex min-w-0 flex-col gap-2 text-[0.8125rem]">
            <h3 className="m-0 text-[0.8125rem] font-semibold">Gates</h3>
            <ul className="m-0 flex list-none flex-col gap-1 p-0">
              <Gate on={plan.requiresPlanApproval}>{plan.requiresPlanApproval ? "Plan approval required" : "Auto-admitted (no plan approval)"}</Gate>
              <Gate on={plan.requiresPromoteApproval}>
                {plan.requiresPromoteApproval ? "Promotion approval required" : "Promotes once attested"}
              </Gate>
              <Gate on={plan.requiresStaging}>{plan.requiresStaging ? "Ring 0b staging required" : "No staging ring"}</Gate>
            </ul>
            <dl className="m-0 flex flex-col gap-1">
              <Fact term="Migrations">
                {plan.migrationVersions.length > 0 ? (
                  <span className="font-mono">{plan.migrationVersions.map((v) => `v${v}`).join(", ")}</span>
                ) : (
                  "none"
                )}
              </Fact>
              <Fact term="RC cycles">
                <span className="tabular-nums">
                  {plan.rcCyclesUsed}/{plan.maxRcCycles}
                </span>
              </Fact>
            </dl>
            {plan.items.length > 0 && (
              <>
                <h3 id={itemsId} className="m-0 mt-1 text-[0.8125rem] font-semibold">
                  Admitted items
                </h3>
                <ul aria-labelledby={itemsId} className="m-0 flex list-none flex-wrap gap-1.5 p-0">
                  {plan.items.map((item, i) => (
                    <li key={`${i}:${item}`} className="rounded-md border border-line bg-inset px-1.5 font-mono text-xs break-all">
                      {item}
                    </li>
                  ))}
                </ul>
              </>
            )}
          </div>
        </div>
      </div>
    </Panel>
  );
}

// ---------------------------------------------------------------------------
// RC qualification & attestation

function LayerRow({ name, status, ms, capMs }: { name: string; status: string; ms: number; capMs: number }) {
  const over = ms >= capMs * 0.8;
  return (
    <li className="[display:grid] grid-cols-[minmax(0,1fr)_auto] items-center gap-x-3 gap-y-1">
      <span className="text-[0.8125rem] font-medium">{name}</span>
      <Pill tone={stageTone(status)}>{status ? words(status) : "not run"}</Pill>
      <span className="col-span-2 flex items-center gap-2 text-xs text-muted">
        <Meter
          label={`${name} elapsed`}
          value={ms}
          max={capMs}
          valueText={`${formatDuration(ms)} of the ${formatDuration(capMs)} cap`}
          tone={over ? "warn" : stageTone(status) === "danger" ? "danger" : "accent"}
        />
        <span className="shrink-0 tabular-nums">
          {formatDuration(ms)} / {formatDuration(capMs)}
        </span>
      </span>
    </li>
  );
}

function WaiveAction({ hubRepoId, qual, onDone }: { hubRepoId: string; qual: ReleaseQualificationView; onDone: () => void }) {
  const { connected } = useHub();
  return (
    <ConfirmDialog
      trigger={
        <Button size="sm" disabled={!connected || !WAIVABLE.has(qual.status)}>
          <ShieldAlert aria-hidden="true" className="size-3.5" />
          Waive
        </Button>
      }
      title={`Waive the RC qualification at ${shortSha(qual.headSha)}?`}
      confirmLabel="Waive qualification"
      reasonLabel="Reason"
      reasonRequired
      maxReasonBytes={MAX_RELEASE_REASON_BYTES}
      description={
        <p className="m-0">
          Admin only. Records an audited waiver pinned to head <Sha sha={qual.headSha} />: the hub then treats this RC as
          attested for exactly that head. A new push supersedes it.
        </p>
      }
      onConfirm={async (reason) => {
        await api.waiveReleaseQualification(hubRepoId, qual.qualId, qual.headSha, reason);
        onDone();
      }}
    />
  );
}

function QualificationPanel({
  hubRepoId,
  plan,
  quals,
  onChanged,
}: {
  hubRepoId: string;
  plan: ReleasePlanView;
  quals: ReleaseQualificationView[];
  onChanged: () => void;
}) {
  const headingId = useId();
  const beadsId = useId();
  const earlierId = useId();
  const current = currentQualification(plan, quals);
  if (!current) {
    return (
      <Panel title="RC qualification & attestation" icon={ShieldCheck} headingId={headingId}>
        <p className={cx(MUTED, "px-4 py-3")}>
          No RC has been qualified for this plan yet. <code className="font-mono">lotan release qualify</code> runs the
          Layer 1 sandbox and Layer 2 QA and posts the attestation here.
        </p>
      </Panel>
    );
  }
  const attested = attestationSatisfied(current, plan.rcHeadSha || current.headSha);
  const earlier = quals.filter((q) => q !== current);
  const staging = stagingStatus(plan, current);
  return (
    <Panel
      title="RC qualification & attestation"
      icon={ShieldCheck}
      headingId={headingId}
      badges={
        <>
          <Pill tone={QUAL_TONES[current.status] ?? "neutral"}>
            <span className="sr-only">Qualification: </span>
            {words(current.status)}
          </Pill>
          <Pill tone={attested ? "ok" : "warn"}>{attested ? "Attested" : "Not attested"}</Pill>
        </>
      }
      description={
        <span className="flex flex-wrap gap-x-3 gap-y-0.5">
          {current.rcTag && <span className="font-mono text-fg">{current.rcTag}</span>}
          <span>
            head <Sha sha={current.headSha} />
          </span>
          <span className="tabular-nums">
            cycle {current.cycle}/{plan.maxRcCycles}
          </span>
          <span>
            updated <Ago iso={current.updatedAt} />
          </span>
        </span>
      }
      actions={<WaiveAction hubRepoId={hubRepoId} qual={current} onDone={onChanged} />}
    >
      <div className="flex flex-col gap-3 px-4 py-3">
        {current.status === "waived" && (
          <Banner tone="warn" icon={ShieldAlert} title={`Waived by ${current.waivedBy || "an admin"}${current.waiverRole ? ` (${current.waiverRole})` : ""}`}>
            {current.waiverReason || "No reason recorded."}
          </Banner>
        )}
        <div className="[display:grid] grid-cols-1 gap-4 md:grid-cols-2">
          <ul aria-label="Qualification layers" className="m-0 flex list-none flex-col gap-3 p-0">
            <LayerRow name="Layer 1 deterministic" status={current.layer1Status} ms={current.layer1DurationMs} capMs={LAYER1_CAP_MS} />
            <LayerRow name="Layer 2 agentic QA" status={current.layer2Status} ms={current.layer2DurationMs} capMs={LAYER2_CAP_MS} />
          </ul>
          <dl className="m-0 flex flex-col gap-1.5 text-[0.8125rem]">
            <Fact term="Ring 0b staging">
              {staging === "skipped" ? <span className="text-muted">not required</span> : <Pill tone={stageTone(staging)}>{words(staging)}</Pill>}
            </Fact>
            <Fact term="Golden Tier A">
              <Pill tone={stageTone(current.goldenTierAStatus)}>{current.goldenTierAStatus ? words(current.goldenTierAStatus) : "not run"}</Pill>
            </Fact>
            <Fact term="Golden Tier B">
              <Pill tone={stageTone(current.goldenTierBStatus)}>{current.goldenTierBStatus ? words(current.goldenTierBStatus) : "not run"}</Pill>
            </Fact>
            <Fact term="Golden cost">
              <span className="tabular-nums">${current.goldenCostUsd.toFixed(2)}</span>
            </Fact>
          </dl>
        </div>
        {current.filedBeads.length > 0 && (
          <div>
            <h3 id={beadsId} className="m-0 text-[0.8125rem] font-semibold">
              Filed beads
            </h3>
            <ul aria-labelledby={beadsId} className="m-0 mt-1 flex list-none flex-wrap gap-1.5 p-0">
              {current.filedBeads.map((b, i) => (
                <li key={`${i}:${b}`} className="rounded-md border border-line bg-inset px-1.5 font-mono text-xs break-all">
                  {b}
                </li>
              ))}
            </ul>
          </div>
        )}
        {earlier.length > 0 && (
          <div>
            <h3 id={earlierId} className="m-0 text-[0.8125rem] font-semibold">
              Earlier qualifications
            </h3>
            <ul aria-labelledby={earlierId} className="m-0 mt-1 flex list-none flex-col gap-1 p-0 text-xs">
              {earlier.map((q) => (
                <li key={q.qualId} className="flex flex-wrap items-center gap-x-2 gap-y-0.5 text-muted">
                  <Pill tone={QUAL_TONES[q.status] ?? "neutral"}>{words(q.status)}</Pill>
                  <span className="tabular-nums">cycle {q.cycle}</span>
                  <Sha sha={q.headSha} />
                  {q.rcTag && <span className="font-mono">{q.rcTag}</span>}
                  <Ago iso={q.updatedAt} />
                </li>
              ))}
            </ul>
          </div>
        )}
      </div>
    </Panel>
  );
}

// ---------------------------------------------------------------------------
// Promotion rings

interface RingStep {
  ring: string;
  name: string;
  detail: string;
  status: string;
  promo?: ReleasePromotionView;
}

/**
 * Each ring's status: its newest promotion row, else what the plan and its live
 * RC at the plan's head say about it (a superseded or stale RC says nothing).
 */
function ringSteps(plan: ReleasePlanView, current: ReleaseQualificationView | undefined, promos: readonly ReleasePromotionView[]): RingStep[] {
  const head = (plan.rcHeadSha ?? "").toLowerCase();
  const qual = current && current.status !== "superseded" && (head === "" || current.headSha.toLowerCase() === head) ? current : undefined;
  return RINGS.map(({ ring, name, detail }) => {
    const promo = promos.find((p) => p.ring === ring);
    if (promo) return { ring, name, detail, status: promo.status, promo };
    if (ring === "ring0_rc") {
      const q = qual?.status;
      return { ring, name, detail, status: q === "queued" || q === "running" ? "deploying" : q === "passed" || q === "waived" ? "healthy" : q === "failed" ? "frozen" : "pending" };
    }
    if (ring === "ring0_staging") return { ring, name, detail, status: stagingStatus(plan, qual) };
    return { ring, name, detail, status: "pending" };
  });
}

const RING_LABELS: Record<string, string> = {
  pending: "pending",
  deploying: "in progress",
  soaking: "soaking",
  healthy: "healthy",
  rolled_back: "rolled back",
  rollback_failed: "rollback failed",
  frozen: "failed",
  skipped: "not required",
};

function SoakActions({ hubRepoId, promo, onDone }: { hubRepoId: string; promo: ReleasePromotionView; onDone: () => void }) {
  const { connected } = useHub();
  const tag = promo.releaseTag || promo.promoId;
  return (
    <div className="mt-2 flex flex-wrap gap-2">
      <ConfirmDialog
        trigger={
          <Button size="sm" disabled={!connected}>
            Mark healthy
          </Button>
        }
        title={`Mark the ${tag} soak healthy?`}
        tone="primary"
        confirmLabel="Mark healthy"
        description="Ring 1 ends healthy: the hub opens the Ring 2 fleet rollout and marks the plan released."
        onConfirm={async () => {
          await api.reportReleaseSoak(hubRepoId, promo.promoId, "healthy");
          onDone();
        }}
      />
      <ConfirmDialog
        trigger={
          <Button size="sm" variant="danger" disabled={!connected}>
            Report failure
          </Button>
        }
        title={`Report the ${tag} soak failed?`}
        confirmLabel="Fail soak and freeze"
        reasonLabel="Reason"
        maxReasonBytes={MAX_RELEASE_REASON_BYTES}
        description="Freezes the release train: the hub rolls back where an adapter is configured, sets the release hold and patch-only mode, and freezes every queued plan."
        onConfirm={async (reason) => {
          await api.reportReleaseSoak(hubRepoId, promo.promoId, "failed", reason);
          onDone();
        }}
      />
    </div>
  );
}

function RingTracker({
  hubRepoId,
  plan,
  qual,
  promos,
  onChanged,
}: {
  hubRepoId: string;
  plan: ReleasePlanView;
  qual: ReleaseQualificationView | undefined;
  promos: ReleasePromotionView[];
  onChanged: () => void;
}) {
  const headingId = useId();
  const steps = ringSteps(plan, qual, promos);
  return (
    <Panel
      title="Promotion rings"
      icon={Rocket}
      headingId={headingId}
      description="Ring 0 qualifies the RC (and Ring 0b stages it); the stable release then soaks in production (Ring 1) before the fleet rollout (Ring 2)."
    >
      <ol aria-labelledby={headingId} className="m-0 [display:grid] list-none grid-cols-1 gap-0 p-0 md:grid-cols-4">
        {steps.map((s, i) => {
          const tone = s.status === "skipped" ? "neutral" : (PROMO_TONES[s.status] ?? stageTone(s.status));
          const label = RING_LABELS[s.status] ?? words(s.status);
          const p = s.promo;
          return (
            <li
              key={s.ring}
              className={cx(
                "flex min-w-0 flex-col gap-1 border-line px-4 py-3",
                i > 0 && "border-t md:border-t-0 md:border-l",
              )}
            >
              <p className="m-0 flex flex-wrap items-center gap-2 text-sm">
                <span
                  aria-hidden="true"
                  className={cx(
                    "flex size-5 shrink-0 items-center justify-center rounded-full border text-[0.6875rem] font-semibold tabular-nums",
                    tone === "ok" ? "border-ok bg-ok-tint text-ok" : tone === "danger" ? "border-danger bg-danger-tint text-danger" : tone === "accent" ? "border-accent bg-accent-tint text-accent" : tone === "warn" ? "border-warn bg-warn-tint text-warn" : "border-line-strong text-muted",
                  )}
                >
                  {i + 1}
                </span>
                <span className="font-semibold">{s.name}</span>
                <span className="text-muted">{s.detail}</span>
              </p>
              <p className="m-0">
                <Pill tone={tone}>{label}</Pill>
              </p>
              {p && (
                <p className="m-0 flex flex-wrap items-center gap-x-2 gap-y-0.5 text-xs text-muted">
                  {p.releaseTag && <span className="font-mono text-fg">{p.releaseTag}</span>}
                  {p.commitSha && (
                    <span className="inline-flex items-center gap-1">
                      <GitCommitHorizontal aria-hidden="true" className="size-3" />
                      <Sha sha={p.commitSha} />
                    </span>
                  )}
                  <span>
                    {p.completedAt ? "ended " : "started "}
                    <Ago iso={p.completedAt || p.startedAt} />
                  </span>
                </p>
              )}
              {p?.failureReason && <p className="m-0 text-xs break-words text-danger">{p.failureReason}</p>}
              {p?.fixBeadId && (
                <p className="m-0 text-xs text-muted">
                  fix bead <code className="font-mono text-fg">{p.fixBeadId}</code>
                </p>
              )}
              {p && s.ring === "ring1_prod_soak" && p.status === "soaking" && <SoakActions hubRepoId={hubRepoId} promo={p} onDone={onChanged} />}
            </li>
          );
        })}
      </ol>
    </Panel>
  );
}

// ---------------------------------------------------------------------------
// Other plans

function OtherPlans({ plans, selected, onSelect }: { plans: ReleasePlanView[]; selected: string; onSelect: (planId: string) => void }) {
  const headingId = useId();
  if (plans.length < 2) return null;
  return (
    <Panel title="All release plans" icon={ClipboardList} headingId={headingId} badges={<span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">{plans.length}</span>}>
      <ul aria-labelledby={headingId} className="m-0 list-none divide-y divide-line p-0">
        {plans.map((p) => {
          const current = p.planId === selected;
          return (
            <li key={p.planId} aria-current={current || undefined} className="flex flex-wrap items-center justify-between gap-x-3 gap-y-1.5 px-4 py-2">
              <div className="flex min-w-0 flex-wrap items-center gap-2 text-[0.8125rem]">
                <span className="font-mono break-all">{p.planId}</span>
                <TrainKindPill kind={p.trainKind} />
                <PlanStatePill state={p.state} />
                {p.targetVersion && <span className="font-mono text-muted">{p.targetVersion}</span>}
                <span className="text-xs text-muted">
                  <Ago iso={p.updatedAt} />
                </span>
              </div>
              {current ? (
                <span className="text-xs font-medium text-muted">Shown above</span>
              ) : (
                <Button size="sm" onClick={() => onSelect(p.planId)}>
                  Show <span className="sr-only">plan {p.planId}</span>
                </Button>
              )}
            </li>
          );
        })}
      </ul>
    </Panel>
  );
}

// ---------------------------------------------------------------------------
// The tab

interface Data {
  plans: ReleasePlanView[];
  quals: ReleaseQualificationView[];
  promos: ReleasePromotionView[];
}

/** The tab's three GETs, re-fetched on the repository's release-pipeline events and on a reconnect. */
function useReleasePipeline(hubRepoId: string) {
  const { releasePipelineVersion, reconnectVersion } = useHub();
  const version = releasePipelineVersion[hubRepoId] ?? 0;
  const [data, setData] = useState<Data | "unsupported" | null>(null);
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          const [plans, quals, promos] = await Promise.all([
            api.releasePlans(hubRepoId, { limit: PLAN_LIMIT }, signal),
            api.releaseQualifications(hubRepoId, { limit: QUAL_LIMIT }, signal),
            api.releasePromotions(hubRepoId, { limit: PROMO_LIMIT }, signal),
          ]);
          if (!signal.aborted) {
            setData({ plans: plans.plans ?? [], quals: quals.qualifications ?? [], promos: promos.promotions ?? [] });
          }
        } catch (err) {
          // A hub that predates the release pipeline has no such route.
          if (err instanceof ApiError && err.status === 404 && err.code !== "repo-not-found") {
            if (!signal.aborted) setData("unsupported");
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

export function Releases({ hubRepoId, train }: { hubRepoId: string; train: ReleaseTrainView | null }) {
  const { data, error, loading, reload } = useReleasePipeline(hubRepoId);
  const [selected, setSelected] = useState("");
  const refresh = () => void reload();

  if (!hubRepoId) {
    return (
      <Notice title="Releases are planned for hub-managed repositories.">
        This loop is standalone, so the hub keeps no release plans, RC qualifications or promotion rings for it.
      </Notice>
    );
  }
  if (data === "unsupported") {
    return (
      <Notice title="This hub does not serve the release pipeline.">
        Upgrade lotan-server to plan releases, qualify RCs and track promotion rings for {hubRepoId}.
      </Notice>
    );
  }
  const loadError = (
    <LoadError error={error && `Releases: ${error}`} what="releases" onRetry={refresh} busy={loading} className="rounded-xl border border-line bg-panel px-4 py-3" />
  );
  if (!data) {
    return error ? (
      loadError
    ) : (
      <div role="status" aria-label="Loading releases…" className="flex flex-col gap-4">
        <Skeleton className="h-40 rounded-xl" />
        <Skeleton className="h-32 rounded-xl" />
        <Skeleton className="h-24 rounded-xl" />
      </div>
    );
  }
  const frozenTrain = train?.releaseHold ? (
    <Banner tone="danger" icon={Snowflake} title={`Release train frozen${train.mode === "patch-only" ? ": release hold, patch-only" : ": release hold"}`}>
      {sentence(train.holdReason || "No reason recorded")} Nothing is promoted until an admin clears the release hold.
    </Banner>
  ) : null;
  const plan = data.plans.find((p) => p.planId === selected) ?? currentPlan(data.plans);
  if (!plan) {
    return (
      <div className="flex flex-col gap-4">
        {loadError}
        {frozenTrain}
        <Notice title={`No release plans for ${hubRepoId} yet.`}>
          <code className="font-mono">lotan release plan --propose</code> scores the open work into a patch, batchable or solo
          plan; it appears here with its RC qualification and promotion rings.
        </Notice>
      </div>
    );
  }
  const quals = planQualifications(plan, data.quals);
  const qual = currentQualification(plan, quals);
  const promos = data.promos.filter((p) => p.planId === plan.planId);
  return (
    <div className="flex flex-col gap-4">
      {loadError}
      {frozenTrain}
      <PlanCard hubRepoId={hubRepoId} plan={plan} qual={qual} onChanged={refresh} />
      <QualificationPanel hubRepoId={hubRepoId} plan={plan} quals={quals} onChanged={refresh} />
      <RingTracker hubRepoId={hubRepoId} plan={plan} qual={qual} promos={promos} onChanged={refresh} />
      <OtherPlans plans={data.plans} selected={plan.planId} onSelect={setSelected} />
    </div>
  );
}
