// Strictly read-only Security tab (/repos/:client/security): KPI summary strip,
// urgent P0 secret-leak containment banner (zero raw secret bytes), filterable
// findings table with a redacted detail drawer, credential rotations & rule
// schedule table, and periodic AppSec audits table. Subscribed to ChangeSecurity
// SSE updates (securityVersion) and reconnect recovery (reconnectVersion).
// Zero mutation controls live here: rotations and approvals remain on the CLI
// and the Supervisors approvals surface.
import * as Dialog from "@radix-ui/react-dialog";
import {
  AlertOctagon,
  AlertTriangle,
  Ban,
  CheckCircle2,
  Clock,
  Eye,
  FileSearch,
  Info,
  KeyRound,
  Lock,
  RefreshCw,
  Shield,
  ShieldAlert,
  ShieldCheck,
  ShieldOff,
  X,
  type LucideIcon,
} from "lucide-react";
import { useCallback, useEffect, useId, useMemo, useRef, useState, type ReactNode } from "react";
import { api, ApiError, isAbortError } from "../api";
import { useHub } from "../hub";
import { Ago, Button, cx, LoadError, Skeleton, useLoad } from "../ui";
import type {
  SecurityAudit,
  SecurityFinding,
  SecurityRotation,
  SecuritySummaryResponse,
} from "../types";

type Tone = "ok" | "warn" | "danger" | "neutral" | "accent";

const PILL_TONES: Record<Tone, string> = {
  ok: "border-ok/35 bg-ok-tint text-ok",
  warn: "border-warn/35 bg-warn-tint text-warn",
  danger: "border-danger/40 bg-danger-tint text-danger",
  neutral: "border-line bg-neutral-tint text-muted",
  accent: "border-accent/35 bg-accent-tint text-accent",
};

const FIELD =
  "h-8 rounded-md border border-line-strong bg-inset px-2.5 text-sm text-fg placeholder:text-subtle focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-focus";

const TD =
  "align-top max-md:flex max-md:items-baseline max-md:justify-between max-md:gap-3 max-md:border-0 max-md:px-0 max-md:py-0.5";
const TH_ROW = "align-top max-md:block max-md:border-0 max-md:px-0 max-md:pt-0 max-md:pb-1";
const LABELLED =
  "max-md:before:shrink-0 max-md:before:text-xs max-md:before:text-muted max-md:before:content-[attr(data-label)]";

const FINDING_KINDS = [
  ["cve", "CVE"],
  ["secret_leak", "Secret leak"],
  ["sast", "SAST"],
  ["appsec_audit", "AppSec audit"],
] as const;

const FINDING_SEVERITIES = [
  ["critical", "Critical"],
  ["high", "High"],
  ["medium", "Medium"],
  ["low", "Low"],
  ["info", "Info"],
] as const;

const FINDING_STATUSES = [
  ["open", "Open"],
  ["triaged", "Triaged"],
  ["pr_linked", "PR linked"],
  ["contained", "Contained"],
  ["fixed", "Fixed"],
  ["dismissed", "Dismissed"],
] as const;

function Pill({
  tone,
  icon: Icon,
  children,
  title,
}: {
  tone: Tone;
  icon?: LucideIcon;
  children: ReactNode;
  title?: string;
}) {
  return (
    <span
      title={title}
      className={cx(
        "inline-flex shrink-0 items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap",
        PILL_TONES[tone],
      )}
    >
      {Icon && <Icon aria-hidden="true" className="size-3 shrink-0" />}
      {children}
    </span>
  );
}

function Panel({
  title,
  icon: Icon,
  count,
  badge,
  children,
  className,
}: {
  title: string;
  icon?: LucideIcon;
  count?: number;
  badge?: ReactNode;
  children: ReactNode;
  className?: string;
}) {
  const headingId = useId();
  return (
    <section aria-labelledby={headingId} className={cx("mb-4 rounded-xl border border-line bg-panel", className)}>
      <div className="flex flex-wrap items-center justify-between gap-2 border-b border-line px-4 py-3">
        <h2 id={headingId} className="m-0 flex items-center gap-2 text-[0.9375rem] font-semibold">
          {Icon && <Icon aria-hidden="true" className="size-4 text-muted" />}
          {title}
          {count !== undefined && (
            <span className="rounded-full bg-neutral-tint px-2 text-xs font-semibold text-fg tabular-nums">
              {count}
            </span>
          )}
        </h2>
        {badge}
      </div>
      {children}
    </section>
  );
}

function severityMeta(severity: string): { tone: Tone; label: string; icon: LucideIcon } {
  switch (severity) {
    case "critical":
      return { tone: "danger", label: "Critical", icon: AlertOctagon };
    case "high":
      return { tone: "danger", label: "High", icon: AlertTriangle };
    case "medium":
      return { tone: "warn", label: "Medium", icon: AlertTriangle };
    case "low":
      return { tone: "accent", label: "Low", icon: Info };
    case "info":
      return { tone: "neutral", label: "Info", icon: Info };
    default:
      return { tone: "neutral", label: severity || "Unknown", icon: Info };
  }
}

function kindMeta(kind: string): { tone: Tone; label: string; icon: LucideIcon } {
  switch (kind) {
    case "secret_leak":
      return { tone: "danger", label: "Secret leak", icon: KeyRound };
    case "cve":
      return { tone: "warn", label: "CVE", icon: ShieldAlert };
    case "sast":
      return { tone: "accent", label: "SAST", icon: FileSearch };
    case "appsec_audit":
      return { tone: "neutral", label: "AppSec audit", icon: Shield };
    default:
      return { tone: "neutral", label: kind || "Finding", icon: Shield };
  }
}

function findingStatusMeta(status: string): { tone: Tone; label: string; icon: LucideIcon } {
  switch (status) {
    case "open":
      return { tone: "danger", label: "Open", icon: ShieldAlert };
    case "triaged":
      return { tone: "warn", label: "Triaged", icon: Clock };
    case "pr_linked":
      return { tone: "accent", label: "PR linked", icon: RefreshCw };
    case "contained":
      return { tone: "warn", label: "Contained", icon: Lock };
    case "fixed":
      return { tone: "ok", label: "Fixed", icon: CheckCircle2 };
    case "dismissed":
      return { tone: "neutral", label: "Dismissed", icon: Ban };
    default:
      return { tone: "neutral", label: status || "Unknown", icon: Info };
  }
}

function rotationStatusMeta(status: string): { tone: Tone; label: string; icon: LucideIcon } {
  switch (status) {
    case "succeeded":
      return { tone: "ok", label: "Succeeded", icon: CheckCircle2 };
    case "pending_approval":
      return { tone: "warn", label: "Pending approval", icon: Clock };
    case "running":
      return { tone: "accent", label: "Running", icon: RefreshCw };
    case "cooldown_blocked":
      return { tone: "warn", label: "Cooldown blocked", icon: Lock };
    case "failed":
      return { tone: "danger", label: "Failed", icon: AlertOctagon };
    case "rejected":
      return { tone: "neutral", label: "Rejected", icon: Ban };
    default:
      return { tone: "neutral", label: status || "Unknown", icon: Info };
  }
}

function auditStatusMeta(status: string): { tone: Tone; label: string; icon: LucideIcon } {
  switch (status) {
    case "completed":
      return { tone: "ok", label: "Completed", icon: ShieldCheck };
    case "scheduled":
      return { tone: "accent", label: "Scheduled", icon: Clock };
    case "skipped":
      return { tone: "neutral", label: "Skipped", icon: Ban };
    case "failed":
      return { tone: "danger", label: "Failed", icon: AlertOctagon };
    default:
      return { tone: "neutral", label: status || "Unknown", icon: Info };
  }
}

function triggerLabel(trigger: string): string {
  switch (trigger) {
    case "secret_leak":
      return "Secret leak";
    case "scheduled":
      return "Scheduled";
    case "manual":
      return "Manual";
    default:
      return trigger || "—";
  }
}

function backendLabel(backend: string): string {
  switch (backend) {
    case "vault_kv_v2":
      return "Vault KV v2";
    case "vault_approle":
      return "Vault AppRole";
    case "vault_lease_revoke":
      return "Vault lease revoke";
    case "adapter":
      return "Trusted adapter";
    default:
      return backend || "—";
  }
}

const shortSha = (sha: string | undefined) => (sha ? sha.slice(0, 12) : "");

function findingLocation(f: SecurityFinding): string {
  if (f.packageName) {
    const ver = f.installedVersion ? `@${f.installedVersion}` : "";
    const fix = f.fixedVersion ? ` → ${f.fixedVersion}` : "";
    return `${f.packageName}${ver}${fix}`;
  }
  if (f.filePath) {
    return f.lineNumber ? `${f.filePath}:${f.lineNumber}` : f.filePath;
  }
  return "";
}

function KpiCard({
  label,
  value,
  hint,
  icon: Icon,
  tone,
}: {
  label: string;
  value: ReactNode;
  hint: ReactNode;
  icon: LucideIcon;
  tone?: "danger" | "warn" | "ok";
}) {
  return (
    <div
      className={cx(
        "relative min-w-0 rounded-lg border bg-panel px-4 py-3",
        tone === "danger"
          ? "border-danger/50"
          : tone === "warn"
            ? "border-warn/50"
            : tone === "ok"
              ? "border-ok/40"
              : "border-line",
      )}
    >
      <dt className="flex items-center gap-1.5 text-xs font-medium text-muted">
        <Icon
          aria-hidden="true"
          className={cx(
            "size-3.5 shrink-0",
            tone === "danger" && "text-danger",
            tone === "warn" && "text-warn",
            tone === "ok" && "text-ok",
          )}
        />
        {label}
      </dt>
      <dd
        className={cx(
          "m-0 mt-1 text-2xl leading-tight font-semibold tabular-nums",
          tone === "danger" && "text-danger",
          tone === "warn" && "text-warn",
        )}
      >
        {value}
      </dd>
      <dd className="m-0 mt-0.5 text-xs text-muted">{hint}</dd>
    </div>
  );
}

function KpiStrip({ summary }: { summary: SecuritySummaryResponse }) {
  const critical = summary.bySeverity?.critical ?? 0;
  const high = summary.bySeverity?.high ?? 0;
  const critHigh = critical + high;
  const lastAudit = summary.lastAudit;
  const lastAuditMeta = lastAudit ? auditStatusMeta(lastAudit.status) : null;

  return (
    <section aria-label="Security summary" className="mb-4">
      <dl className="m-0 [display:grid] grid-cols-2 gap-3 sm:grid-cols-3 xl:grid-cols-5">
        <KpiCard
          label="Open findings"
          icon={Shield}
          value={summary.openTotal}
          hint={
            summary.openTotal > 0
              ? `${summary.byKind?.cve ?? 0} CVE · ${summary.byKind?.sast ?? 0} SAST`
              : "no active findings"
          }
          tone={summary.openTotal > 0 ? "warn" : "ok"}
        />
        <KpiCard
          label="Critical & high"
          icon={AlertOctagon}
          value={critHigh}
          hint={critHigh > 0 ? `${critical} critical · ${high} high` : "none open"}
          tone={critical > 0 ? "danger" : high > 0 ? "warn" : undefined}
        />
        <KpiCard
          label="Open secret leaks"
          icon={KeyRound}
          value={summary.openSecretLeaks}
          hint={summary.openSecretLeaks > 0 ? "P0 containment active" : "zero exposed"}
          tone={summary.openSecretLeaks > 0 ? "danger" : "ok"}
        />
        <KpiCard
          label="Pending rotations"
          icon={RefreshCw}
          value={summary.pendingRotations}
          hint={summary.pendingRotations > 0 ? "approval or in-flight" : "all settled"}
          tone={summary.pendingRotations > 0 ? "warn" : undefined}
        />
        <KpiCard
          label="Last AppSec audit"
          icon={ShieldCheck}
          value={
            lastAudit && lastAuditMeta ? (
              <span className="inline-flex items-center gap-1.5 text-base font-semibold">
                <Pill tone={lastAuditMeta.tone} icon={lastAuditMeta.icon}>
                  {lastAuditMeta.label}
                </Pill>
              </span>
            ) : (
              <span className="text-base font-medium text-muted">None</span>
            )
          }
          hint={
            lastAudit ? (
              <>
                <Ago iso={lastAudit.startedAt} /> · {lastAudit.matchedPathsCount} paths
              </>
            ) : (
              "no audit recorded"
            )
          }
        />
      </dl>
    </section>
  );
}

/**
 * Urgent P0 secret-leak containment banner. Never renders raw secret bytes or
 * finding detail payloads—only redacted non-secret coordinates.
 */
function SecretLeakBanner({
  openSecretLeaks,
  leaks,
}: {
  openSecretLeaks: number;
  leaks: SecurityFinding[];
}) {
  const headingId = useId();
  if (openSecretLeaks <= 0) return null;
  return (
    <section
      role="alert"
      aria-labelledby={headingId}
      className="mb-4 rounded-xl border border-danger/50 bg-danger-tint px-4 py-3.5 text-fg"
    >
      <div className="flex flex-wrap items-start gap-3">
        <span className="mt-0.5 flex size-8 shrink-0 items-center justify-center rounded-full border border-danger/40 bg-panel text-danger">
          <ShieldAlert aria-hidden="true" className="size-4" />
        </span>
        <div className="min-w-0 flex-1">
          <div className="flex flex-wrap items-center gap-2">
            <Pill tone="danger" icon={AlertOctagon}>
              P0 Containment
            </Pill>
            <h2 id={headingId} className="m-0 text-[0.9375rem] font-semibold text-fg">
              {openSecretLeaks} active secret {openSecretLeaks === 1 ? "leak" : "leaks"} detected
            </h2>
          </div>
          <p className="m-0 mt-1.5 text-[0.8125rem] text-fg">
            Raw secret values are stripped at ingest and never displayed in the Hub UI. Rotate exposed credentials via{" "}
            <code className="rounded bg-panel px-1 py-0.5 font-mono text-xs">lotan security rotate</code> or decide
            pending rotation cards on the Supervisors page.
          </p>
          {leaks.length > 0 && (
            <ul className="m-0 mt-2.5 flex flex-col gap-1.5 pl-4 text-xs text-fg">
              {leaks.slice(0, 5).map((leak) => (
                <li key={leak.findingId} className="break-words">
                  <span className="font-semibold">{leak.secretType || leak.title}</span>
                  {leak.filePath && (
                    <span className="ml-1.5 font-mono text-muted">
                      {leak.filePath}
                      {leak.lineNumber ? `:${leak.lineNumber}` : ""}
                    </span>
                  )}
                  {leak.commitSha && (
                    <span className="ml-1.5 font-mono text-muted">commit {shortSha(leak.commitSha)}</span>
                  )}
                  {leak.beadId && <span className="ml-1.5 font-mono text-muted">bead {leak.beadId}</span>}
                  {leak.rotationId && <span className="ml-1.5 font-mono text-muted">rotation {leak.rotationId}</span>}
                </li>
              ))}
            </ul>
          )}
        </div>
      </div>
    </section>
  );
}

interface RuleScheduleRow {
  ruleName: string;
  backend: string;
  targetRef: string;
  latest: SecurityRotation;
  lastSucceededAt: string;
  runs: number;
}

function summarizeRuleSchedules(rotations: readonly SecurityRotation[]): RuleScheduleRow[] {
  const byRule = new Map<string, RuleScheduleRow>();
  for (const r of rotations) {
    const existing = byRule.get(r.ruleName);
    if (!existing) {
      byRule.set(r.ruleName, {
        ruleName: r.ruleName,
        backend: r.backend,
        targetRef: r.targetRef ?? "",
        latest: r,
        lastSucceededAt: r.status === "succeeded" ? r.completedAt || r.startedAt : "",
        runs: 1,
      });
    } else {
      existing.runs += 1;
      if (!existing.lastSucceededAt && r.status === "succeeded") {
        existing.lastSucceededAt = r.completedAt || r.startedAt;
      }
      if (!existing.targetRef && r.targetRef) {
        existing.targetRef = r.targetRef;
      }
    }
  }
  return [...byRule.values()].sort((a, b) => a.ruleName.localeCompare(b.ruleName));
}

function DetailRow({ label, value, mono = false }: { label: string; value: ReactNode; mono?: boolean }) {
  if (value === undefined || value === null || value === "") return null;
  return (
    <div className="flex flex-col gap-0.5 border-b border-line py-2 last:border-b-0 sm:flex-row sm:items-baseline sm:justify-between sm:gap-4">
      <dt className="shrink-0 text-xs font-medium text-muted">{label}</dt>
      <dd className={cx("m-0 min-w-0 text-sm break-all text-fg sm:text-right", mono && "font-mono text-xs")}>
        {value}
      </dd>
    </div>
  );
}

/**
 * Redacted read-only detail drawer for a single security finding.
 * Fetches GET /api/v1/repos/{id}/security/findings/{findingId} on open and
 * refreshes on SSE security events. Explicitly omits raw detail for secret_leak.
 */
function FindingDetailDrawer({
  hubRepoId,
  findingId,
  fallback,
  onClose,
  returnFocusTo,
}: {
  hubRepoId: string;
  findingId: string | null;
  fallback: SecurityFinding | null;
  onClose: () => void;
  returnFocusTo: React.RefObject<HTMLElement | null>;
}) {
  const { securityVersion, reconnectVersion } = useHub();
  const [loaded, setLoaded] = useState<SecurityFinding | null>(null);
  const { error, loading, reload } = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId || !findingId) return;
        setLoaded(await api.securityFinding(hubRepoId, findingId, signal));
      },
      [hubRepoId, findingId],
    ),
  );

  useEffect(() => {
    setLoaded(null);
    if (hubRepoId && findingId) void reload();
  }, [hubRepoId, findingId, reload, securityVersion, reconnectVersion]);

  const finding = loaded && loaded.findingId === findingId ? loaded : fallback;
  const sev = finding ? severityMeta(finding.severity) : null;
  const kind = finding ? kindMeta(finding.kind) : null;
  const status = finding ? findingStatusMeta(finding.status) : null;
  const isSecretLeak = finding?.kind === "secret_leak";
  const hasDetail =
    !isSecretLeak &&
    finding?.detail !== undefined &&
    finding.detail !== null &&
    !(typeof finding.detail === "object" && Object.keys(finding.detail as Record<string, unknown>).length === 0);

  return (
    <Dialog.Root
      open={findingId !== null}
      onOpenChange={(open) => {
        if (!open) onClose();
      }}
    >
      <Dialog.Portal>
        <Dialog.Overlay className="fixed inset-0 z-50 bg-scrim" />
        <Dialog.Content
          onCloseAutoFocus={(e) => {
            if (returnFocusTo.current) {
              e.preventDefault();
              returnFocusTo.current.focus();
            }
          }}
          className="fixed inset-y-0 right-0 z-50 flex w-[min(36rem,100vw)] max-w-full flex-col border-l border-line bg-elevated text-fg shadow-overlay focus:outline-none"
        >
          <div className="flex items-start justify-between gap-3 border-b border-line px-5 py-4">
            <div className="min-w-0 flex-1">
              <div className="mb-1.5 flex flex-wrap items-center gap-1.5">
                {sev && (
                  <Pill tone={sev.tone} icon={sev.icon}>
                    {sev.label}
                  </Pill>
                )}
                {kind && (
                  <Pill tone={kind.tone} icon={kind.icon}>
                    {kind.label}
                  </Pill>
                )}
                {status && (
                  <Pill tone={status.tone} icon={status.icon}>
                    {status.label}
                  </Pill>
                )}
              </div>
              <Dialog.Title className="m-0 text-base font-semibold break-words text-fg">
                {finding?.title ?? "Finding details"}
              </Dialog.Title>
              <Dialog.Description className="m-0 mt-1 text-xs text-muted">
                Read-only redacted security finding metadata for {hubRepoId}.
              </Dialog.Description>
            </div>
            <Dialog.Close asChild>
              <Button variant="ghost" size="icon" aria-label="Close finding details">
                <X aria-hidden="true" className="size-4" />
              </Button>
            </Dialog.Close>
          </div>

          <div
            tabIndex={0}
            role="region"
            aria-label="Finding metadata"
            className="flex-1 overflow-y-auto px-5 py-4 focus-visible:outline-2 focus-visible:outline-offset-[-2px] focus-visible:outline-focus"
          >
            <LoadError
              error={error ? `Finding detail: ${error}` : ""}
              what="finding detail"
              onRetry={() => void reload()}
              busy={loading}
              className="mb-3"
            />
            {isSecretLeak && (
              <div
                role="status"
                className="mb-4 flex items-start gap-2.5 rounded-lg border border-danger/40 bg-danger-tint px-3.5 py-2.5 text-xs text-fg"
              >
                <Lock aria-hidden="true" className="mt-0.5 size-4 shrink-0 text-danger" />
                <p className="m-0">
                  Zero-echo containment: raw secret material is stripped before storage and omitted from finding details.
                </p>
              </div>
            )}
            {!finding && loading ? (
              <div role="status" aria-label="Loading finding details…" className="flex flex-col gap-2">
                <Skeleton className="h-6" />
                <Skeleton className="h-6" />
                <Skeleton className="h-6" />
              </div>
            ) : finding ? (
              <>
                <dl className="m-0">
                  <DetailRow label="Finding ID" value={finding.findingId} mono />
                  <DetailRow label="Fingerprint" value={finding.fingerprint} mono />
                  <DetailRow label="Source" value={finding.source} mono />
                  <DetailRow label="External ID" value={finding.externalId} mono />
                  <DetailRow label="Advisory ID" value={finding.advisoryId} mono />
                  <DetailRow label="Package" value={finding.packageName} mono />
                  <DetailRow label="Ecosystem" value={finding.ecosystem} />
                  <DetailRow label="Installed version" value={finding.installedVersion} mono />
                  <DetailRow label="Fixed version" value={finding.fixedVersion} mono />
                  <DetailRow label="Secret type" value={finding.secretType} mono />
                  <DetailRow label="Rule ID" value={finding.ruleId} mono />
                  <DetailRow
                    label="Location"
                    value={
                      finding.filePath
                        ? `${finding.filePath}${finding.lineNumber ? `:${finding.lineNumber}` : ""}`
                        : undefined
                    }
                    mono
                  />
                  <DetailRow label="Commit SHA" value={finding.commitSha} mono />
                  <DetailRow label="Linked bead" value={finding.beadId} mono />
                  <DetailRow label="Linked PR" value={finding.prNumber ? `#${finding.prNumber}` : undefined} mono />
                  <DetailRow label="Linked rotation" value={finding.rotationId} mono />
                  <DetailRow label="Occurrences" value={String(finding.occurrenceCount)} />
                  <DetailRow label="First seen" value={<Ago iso={finding.firstSeenAt} />} />
                  <DetailRow label="Last seen" value={<Ago iso={finding.lastSeenAt} />} />
                  {finding.resolvedAt && <DetailRow label="Resolved" value={<Ago iso={finding.resolvedAt} />} />}
                </dl>

                {hasDetail && (
                  <div className="mt-4">
                    <h3 className="m-0 mb-1.5 text-xs font-semibold text-muted uppercase">Redacted scanner detail</h3>
                    <pre
                      tabIndex={0}
                      className="m-0 overflow-x-auto rounded-lg border border-line bg-inset p-3 font-mono text-xs text-fg"
                    >
                      {JSON.stringify(finding.detail, null, 2)}
                    </pre>
                  </div>
                )}
              </>
            ) : null}
          </div>
        </Dialog.Content>
      </Dialog.Portal>
    </Dialog.Root>
  );
}

export function Security({ hubRepoId }: { hubRepoId: string }) {
  const { securityVersion, reconnectVersion } = useHub();

  const [summary, setSummary] = useState<SecuritySummaryResponse | null>(null);
  const [findings, setFindings] = useState<SecurityFinding[] | null>(null);
  const [rotations, setRotations] = useState<SecurityRotation[] | null>(null);
  const [unsupported, setUnsupported] = useState(false);

  // Findings filters.
  const [kindFilter, setKindFilter] = useState("");
  const [severityFilter, setSeverityFilter] = useState("");
  const [statusFilter, setStatusFilter] = useState("");
  const [sourceFilter, setSourceFilter] = useState("");

  // Read-only detail drawer selection.
  const [selectedFindingId, setSelectedFindingId] = useState<string | null>(null);
  const [selectedFallback, setSelectedFallback] = useState<SecurityFinding | null>(null);
  const drawerTriggerRef = useRef<HTMLElement | null>(null);

  const summaryLoad = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          const data = await api.securitySummary(hubRepoId, signal);
          setUnsupported(false);
          setSummary(data);
        } catch (err) {
          if (isAbortError(err)) throw err;
          if (err instanceof ApiError && err.status === 501) {
            setUnsupported(true);
            setSummary(null);
            return;
          }
          setUnsupported(false);
          throw err;
        }
      },
      [hubRepoId],
    ),
  );

  const trimmedSource = sourceFilter.trim();
  const findingsLoad = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          const data = await api.securityFindings(
            hubRepoId,
            {
              kind: kindFilter,
              severity: severityFilter,
              status: statusFilter,
              source: trimmedSource,
            },
            signal,
          );
          setFindings(data.findings ?? []);
        } catch (err) {
          if (isAbortError(err)) throw err;
          if (err instanceof ApiError && err.status === 501) {
            setUnsupported(true);
            return;
          }
          throw err;
        }
      },
      [hubRepoId, kindFilter, severityFilter, statusFilter, trimmedSource],
    ),
  );

  const rotationsLoad = useLoad(
    useCallback(
      async (signal: AbortSignal) => {
        if (!hubRepoId) return;
        try {
          const data = await api.securityRotations(hubRepoId, {}, signal);
          setRotations(data.rotations ?? []);
        } catch (err) {
          if (isAbortError(err)) throw err;
          if (err instanceof ApiError && err.status === 501) {
            setUnsupported(true);
            return;
          }
          throw err;
        }
      },
      [hubRepoId],
    ),
  );

  // Reset state when switching hub repositories.
  useEffect(() => {
    setSummary(null);
    setFindings(null);
    setRotations(null);
    setUnsupported(false);
    setSelectedFindingId(null);
    setSelectedFallback(null);
  }, [hubRepoId]);

  useEffect(() => {
    if (hubRepoId) void summaryLoad.reload();
  }, [hubRepoId, summaryLoad.reload, securityVersion, reconnectVersion]);

  useEffect(() => {
    if (hubRepoId) void findingsLoad.reload();
  }, [hubRepoId, findingsLoad.reload, securityVersion, reconnectVersion]);

  useEffect(() => {
    if (hubRepoId) void rotationsLoad.reload();
  }, [hubRepoId, rotationsLoad.reload, securityVersion, reconnectVersion]);

  const activeLeaks = useMemo(
    () =>
      (findings ?? []).filter(
        (f) => f.kind === "secret_leak" && (f.status === "open" || f.status === "triaged" || f.status === "pr_linked"),
      ),
    [findings],
  );

  const ruleSchedules = useMemo(() => summarizeRuleSchedules(rotations ?? []), [rotations]);

  const hasActiveFilter = Boolean(kindFilter || severityFilter || statusFilter || trimmedSource);
  const clearFilters = () => {
    setKindFilter("");
    setSeverityFilter("");
    setStatusFilter("");
    setSourceFilter("");
  };

  // Standalone loop: no hub repository id.
  if (!hubRepoId) {
    return (
      <Panel title="Security" icon={Shield}>
        <p className="m-0 px-4 py-4 text-sm text-muted">
          Security findings, credential rotations, and AppSec audits are tracked for hub-managed repositories. This loop
          is standalone, so the hub does not store security records for it.
        </p>
      </Panel>
    );
  }

  // Older hub or hub without security endpoints enabled (HTTP 501).
  if (unsupported) {
    return (
      <Panel title="Security" icon={ShieldOff}>
        <div role="status" className="px-4 py-4 text-sm text-muted">
          <p className="m-0 font-medium text-fg">Security API is not supported by this hub (HTTP 501).</p>
          <p className="m-0 mt-1">
            Upgrade or enable security storage on <code className="font-mono text-xs">lotan-server</code> to view
            redacted findings, credential rotations, and periodic AppSec audits.
          </p>
        </div>
      </Panel>
    );
  }

  const audits: SecurityAudit[] = summary?.audits ?? [];
  const openFindingDrawer = (f: SecurityFinding, trigger: HTMLElement | null) => {
    drawerTriggerRef.current = trigger;
    setSelectedFallback(f);
    setSelectedFindingId(f.findingId);
  };

  return (
    <div>
      <div className="mb-3 flex flex-wrap items-center justify-between gap-2">
        <p className="m-0 text-xs text-muted">
          Read-only security telemetry for <span className="font-mono text-fg">{hubRepoId}</span>. Rotations and
          approvals run via <code className="font-mono">lotan security</code> or Supervisors.
        </p>
        <Pill tone="neutral" icon={Eye}>
          Read-only
        </Pill>
      </div>

      {/* Urgent P0 secret-leak containment banner (zero raw secrets). */}
      {summary && <SecretLeakBanner openSecretLeaks={summary.openSecretLeaks} leaks={activeLeaks} />}

      {/* KPI summary strip */}
      {summary ? (
        <KpiStrip summary={summary} />
      ) : summaryLoad.error ? (
        <section aria-label="Security summary" className="mb-4 rounded-xl border border-line bg-panel px-4 py-3">
          <LoadError
            error={`Security summary: ${summaryLoad.error}`}
            what="security summary"
            onRetry={() => void summaryLoad.reload()}
            busy={summaryLoad.loading}
          />
        </section>
      ) : (
        <div
          role="status"
          aria-label="Loading security summary…"
          className="mb-4 [display:grid] grid-cols-2 gap-3 sm:grid-cols-3 xl:grid-cols-5"
        >
          <Skeleton className="h-24" />
          <Skeleton className="h-24" />
          <Skeleton className="h-24" />
          <Skeleton className="h-24" />
          <Skeleton className="h-24" />
        </div>
      )}

      {/* Filterable redacted findings table */}
      <Panel
        title="Security findings"
        icon={ShieldAlert}
        count={findings?.length}
        badge={
          hasActiveFilter ? (
            <Button size="sm" variant="ghost" onClick={clearFilters}>
              Clear filters
            </Button>
          ) : undefined
        }
      >
        <div className="flex flex-wrap items-center gap-2 border-b border-line px-4 py-3">
          <select
            aria-label="Filter by kind"
            value={kindFilter}
            onChange={(e) => setKindFilter(e.target.value)}
            className={FIELD}
          >
            <option value="">All kinds</option>
            {FINDING_KINDS.map(([val, label]) => (
              <option key={val} value={val}>
                {label}
              </option>
            ))}
          </select>
          <select
            aria-label="Filter by severity"
            value={severityFilter}
            onChange={(e) => setSeverityFilter(e.target.value)}
            className={FIELD}
          >
            <option value="">All severities</option>
            {FINDING_SEVERITIES.map(([val, label]) => (
              <option key={val} value={val}>
                {label}
              </option>
            ))}
          </select>
          <select
            aria-label="Filter by status"
            value={statusFilter}
            onChange={(e) => setStatusFilter(e.target.value)}
            className={FIELD}
          >
            <option value="">All statuses</option>
            {FINDING_STATUSES.map(([val, label]) => (
              <option key={val} value={val}>
                {label}
              </option>
            ))}
          </select>
          <input
            type="search"
            aria-label="Filter by source"
            placeholder="source (e.g. dependabot, gitleaks)"
            value={sourceFilter}
            onChange={(e) => setSourceFilter(e.target.value)}
            className={cx(FIELD, "min-w-[min(14rem,100%)] flex-1")}
          />
        </div>

        <LoadError
          error={findingsLoad.error ? `Security findings: ${findingsLoad.error}` : ""}
          what="security findings"
          onRetry={() => void findingsLoad.reload()}
          busy={findingsLoad.loading}
          className="px-4 py-3"
        />

        {findings === null ? (
          !findingsLoad.error && (
            <div role="status" aria-label="Loading security findings…" className="flex flex-col gap-2 px-4 py-4">
              <Skeleton className="h-9" />
              <Skeleton className="h-9" />
            </div>
          )
        ) : findings.length === 0 ? (
          <p className="m-0 px-4 py-4 text-sm text-muted">
            {hasActiveFilter
              ? "No security findings match the current filters."
              : "No security findings recorded for this repository."}
          </p>
        ) : (
          <div className="px-4 py-1 md:px-2">
            <table className="w-full text-sm max-md:block">
              <thead className="max-md:sr-only">
                <tr>
                  <th scope="col">Severity</th>
                  <th scope="col">Finding</th>
                  <th scope="col">Kind</th>
                  <th scope="col">Source</th>
                  <th scope="col">Status</th>
                  <th scope="col">Links</th>
                  <th scope="col">Seen</th>
                  <th scope="col">
                    <span className="sr-only">Inspect</span>
                  </th>
                </tr>
              </thead>
              <tbody className="max-md:block">
                {findings.map((f) => {
                  const sev = severityMeta(f.severity);
                  const kind = kindMeta(f.kind);
                  const status = findingStatusMeta(f.status);
                  const loc = findingLocation(f);
                  const idMeta = f.advisoryId || f.secretType || f.ruleId;
                  return (
                    <tr
                      key={f.findingId}
                      className="max-md:block max-md:border-b max-md:border-line max-md:py-3 max-md:last:border-b-0"
                    >
                      <td className={cx(TD, LABELLED)} data-label="Severity">
                        <Pill tone={sev.tone} icon={sev.icon}>
                          {sev.label}
                        </Pill>
                      </td>
                      <th
                        scope="row"
                        className={cx(
                          TH_ROW,
                          "text-left text-sm font-semibold normal-case tracking-normal text-fg max-md:mb-1",
                        )}
                      >
                        <div className="min-w-0 break-words">{f.title}</div>
                        {(idMeta || loc) && (
                          <div className="mt-0.5 flex flex-wrap items-center gap-x-2 gap-y-0.5 font-mono text-xs font-normal text-muted">
                            {idMeta && <span className="break-all">{idMeta}</span>}
                            {loc && <span className="break-all">{loc}</span>}
                          </div>
                        )}
                      </th>
                      <td className={cx(TD, LABELLED)} data-label="Kind">
                        <Pill tone={kind.tone} icon={kind.icon}>
                          {kind.label}
                        </Pill>
                      </td>
                      <td
                        className={cx(TD, LABELLED, "font-mono text-xs text-muted md:whitespace-nowrap")}
                        data-label="Source"
                      >
                        <span className="break-words">{f.source}</span>
                      </td>
                      <td className={cx(TD, LABELLED)} data-label="Status">
                        <Pill tone={status.tone} icon={status.icon}>
                          {status.label}
                        </Pill>
                      </td>
                      <td className={cx(TD, LABELLED, "font-mono text-xs text-muted")} data-label="Links">
                        {f.beadId || f.prNumber || f.rotationId ? (
                          <span className="flex flex-wrap gap-1.5 max-md:justify-end">
                            {f.beadId && (
                              <span className="rounded border border-line bg-elevated px-1.5 leading-5">{f.beadId}</span>
                            )}
                            {f.prNumber ? (
                              <span className="rounded border border-line bg-elevated px-1.5 leading-5">
                                PR #{f.prNumber}
                              </span>
                            ) : null}
                            {f.rotationId && (
                              <span className="rounded border border-line bg-elevated px-1.5 leading-5">
                                {f.rotationId}
                              </span>
                            )}
                          </span>
                        ) : (
                          <span>—</span>
                        )}
                      </td>
                      <td className={cx(TD, LABELLED, "text-xs whitespace-nowrap text-muted")} data-label="Seen">
                        <span>
                          <Ago iso={f.lastSeenAt} />
                          {f.occurrenceCount > 1 && (
                            <span className="ml-1 tabular-nums">(×{f.occurrenceCount})</span>
                          )}
                        </span>
                      </td>
                      <td className={cx(TD, "md:text-right max-md:mt-2 max-md:justify-end")}>
                        <Button
                          size="sm"
                          variant="ghost"
                          aria-label={`Details for ${f.title}`}
                          onClick={(e) => openFindingDrawer(f, e.currentTarget)}
                        >
                          <Eye aria-hidden="true" className="size-3.5" />
                          Details
                        </Button>
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </Panel>

      {/* Credential rotations & rule schedule table */}
      <Panel title="Credential rotations & rule schedule" icon={KeyRound} count={rotations?.length}>
        <LoadError
          error={rotationsLoad.error ? `Credential rotations: ${rotationsLoad.error}` : ""}
          what="credential rotations"
          onRetry={() => void rotationsLoad.reload()}
          busy={rotationsLoad.loading}
          className="px-4 py-3"
        />

        {rotations === null ? (
          !rotationsLoad.error && (
            <div role="status" aria-label="Loading credential rotations…" className="flex flex-col gap-2 px-4 py-4">
              <Skeleton className="h-9" />
            </div>
          )
        ) : rotations.length === 0 ? (
          <p className="m-0 px-4 py-4 text-sm text-muted">No credential rotations recorded for this repository.</p>
        ) : (
          <>
            {ruleSchedules.length > 0 && (
              <div className="border-b border-line px-4 py-3">
                <h3 className="m-0 mb-2 text-xs font-semibold text-muted uppercase">Rule schedule status</h3>
                <ul className="m-0 [display:grid] list-none grid-cols-1 gap-2 p-0 sm:grid-cols-2 lg:grid-cols-3">
                  {ruleSchedules.map((rs) => {
                    const st = rotationStatusMeta(rs.latest.status);
                    return (
                      <li
                        key={rs.ruleName}
                        className="rounded-lg border border-line bg-inset px-3 py-2 text-xs"
                      >
                        <div className="flex flex-wrap items-center justify-between gap-1.5">
                          <span className="font-mono font-semibold text-fg">{rs.ruleName}</span>
                          <Pill tone={st.tone} icon={st.icon}>
                            {st.label}
                          </Pill>
                        </div>
                        <p className="m-0 mt-1 text-muted">
                          {backendLabel(rs.backend)}
                          {rs.targetRef && (
                            <>
                              {" · "}
                              <span className="font-mono text-fg">{rs.targetRef}</span>
                            </>
                          )}
                        </p>
                        <p className="m-0 mt-0.5 text-muted">
                          {rs.lastSucceededAt ? (
                            <>
                              Last rotated <Ago iso={rs.lastSucceededAt} />
                            </>
                          ) : (
                            "No completed rotation yet"
                          )}
                          {" · "}
                          {rs.runs} {rs.runs === 1 ? "run" : "runs"}
                        </p>
                      </li>
                    );
                  })}
                </ul>
              </div>
            )}

            <div className="px-4 py-1 md:px-2">
              <table className="w-full text-sm max-md:block">
                <thead className="max-md:sr-only">
                  <tr>
                    <th scope="col">Rule</th>
                    <th scope="col">Trigger</th>
                    <th scope="col">Backend</th>
                    <th scope="col">Status</th>
                    <th scope="col">Verify</th>
                    <th scope="col">References</th>
                    <th scope="col">Started</th>
                  </tr>
                </thead>
                <tbody className="max-md:block">
                  {rotations.map((r) => {
                    const st = rotationStatusMeta(r.status);
                    return (
                      <tr
                        key={r.rotationId}
                        className="max-md:block max-md:border-b max-md:border-line max-md:py-3 max-md:last:border-b-0"
                      >
                        <th
                          scope="row"
                          className={cx(
                            TH_ROW,
                            "text-left text-sm font-semibold normal-case tracking-normal text-fg max-md:mb-1",
                          )}
                        >
                          <div className="font-mono break-all">{r.ruleName}</div>
                          {r.targetRef && (
                            <div className="mt-0.5 font-mono text-xs font-normal break-all text-muted">
                              {r.targetRef}
                            </div>
                          )}
                          {r.errorMessage && (
                            <p className="m-0 mt-1 text-xs font-normal break-words text-danger">{r.errorMessage}</p>
                          )}
                        </th>
                        <td className={cx(TD, LABELLED, "text-xs text-muted")} data-label="Trigger">
                          {triggerLabel(r.triggerKind)}
                        </td>
                        <td className={cx(TD, LABELLED, "text-xs text-muted")} data-label="Backend">
                          {backendLabel(r.backend)}
                        </td>
                        <td className={cx(TD, LABELLED)} data-label="Status">
                          <Pill tone={st.tone} icon={st.icon}>
                            {st.label}
                          </Pill>
                        </td>
                        <td className={cx(TD, LABELLED)} data-label="Verify">
                          {r.verifyPassed === true ? (
                            <Pill tone="ok" icon={CheckCircle2}>
                              Passed
                            </Pill>
                          ) : r.verifyPassed === false ? (
                            <Pill tone="danger" icon={AlertOctagon}>
                              Failed
                            </Pill>
                          ) : (
                            <span className="text-xs text-muted">—</span>
                          )}
                        </td>
                        <td className={cx(TD, LABELLED, "font-mono text-xs text-muted")} data-label="References">
                          {r.findingId || r.approvalId || r.actor ? (
                            <span className="flex flex-wrap gap-1.5 max-md:justify-end">
                              {r.findingId && (
                                <span className="rounded border border-line bg-elevated px-1.5 leading-5">
                                  {r.findingId}
                                </span>
                              )}
                              {r.approvalId && (
                                <span className="rounded border border-line bg-elevated px-1.5 leading-5">
                                  approval {r.approvalId}
                                </span>
                              )}
                              {r.actor && <span className="font-sans text-muted">by {r.actor}</span>}
                            </span>
                          ) : (
                            <span>—</span>
                          )}
                        </td>
                        <td className={cx(TD, LABELLED, "text-xs whitespace-nowrap text-muted")} data-label="Started">
                          <span className="max-md:text-right">
                            <Ago iso={r.startedAt} />
                            {r.completedAt && (
                              <span className="block text-[0.6875rem] text-subtle">
                                done <Ago iso={r.completedAt} />
                              </span>
                            )}
                          </span>
                        </td>
                      </tr>
                    );
                  })}
                </tbody>
              </table>
            </div>
          </>
        )}
      </Panel>

      {/* Periodic AppSec audits table */}
      <Panel title="Periodic AppSec audits" icon={FileSearch} count={summary ? audits.length : undefined}>
        {summary === null ? (
          summaryLoad.error ? (
            <p className="m-0 px-4 py-4 text-sm text-muted">
              AppSec audits will appear once the security summary loads.
            </p>
          ) : (
            <div role="status" aria-label="Loading AppSec audits…" className="flex flex-col gap-2 px-4 py-4">
              <Skeleton className="h-9" />
            </div>
          )
        ) : audits.length === 0 ? (
          <p className="m-0 px-4 py-4 text-sm text-muted">No periodic AppSec audits recorded for this repository.</p>
        ) : (
          <div className="px-4 py-1 md:px-2">
            <table className="w-full text-sm max-md:block">
              <thead className="max-md:sr-only">
                <tr>
                  <th scope="col">Started</th>
                  <th scope="col">Trigger</th>
                  <th scope="col">Status</th>
                  <th scope="col">Head</th>
                  <th scope="col">Scope</th>
                  <th scope="col">Bead</th>
                  <th scope="col">Summary</th>
                </tr>
              </thead>
              <tbody className="max-md:block">
                {audits.map((a) => {
                  const st = auditStatusMeta(a.status);
                  return (
                    <tr
                      key={a.auditId}
                      className="max-md:block max-md:border-b max-md:border-line max-md:py-3 max-md:last:border-b-0"
                    >
                      <th
                        scope="row"
                        className={cx(
                          TD,
                          "text-left text-xs font-medium normal-case tracking-normal whitespace-nowrap text-fg max-md:mb-1",
                        )}
                      >
                        <Ago iso={a.startedAt} />
                        {a.completedAt && (
                          <span className="block text-[0.6875rem] font-normal text-muted">
                            done <Ago iso={a.completedAt} />
                          </span>
                        )}
                      </th>
                      <td className={cx(TD, LABELLED, "text-xs text-muted")} data-label="Trigger">
                        {triggerLabel(a.triggerKind)}
                      </td>
                      <td className={cx(TD, LABELLED)} data-label="Status">
                        <Pill tone={st.tone} icon={st.icon}>
                          {st.label}
                        </Pill>
                      </td>
                      <td className={cx(TD, LABELLED, "font-mono text-xs text-muted")} data-label="Head">
                        {shortSha(a.headSha) || "—"}
                      </td>
                      <td className={cx(TD, LABELLED, "text-xs whitespace-nowrap text-muted tabular-nums")} data-label="Scope">
                        {a.matchedPathsCount} {a.matchedPathsCount === 1 ? "path" : "paths"} · {a.findingsCount}{" "}
                        {a.findingsCount === 1 ? "finding" : "findings"}
                      </td>
                      <td className={cx(TD, LABELLED, "font-mono text-xs text-muted")} data-label="Bead">
                        {a.beadId || "—"}
                      </td>
                      <td className={cx(TD, LABELLED, "text-xs break-words text-fg")} data-label="Summary">
                        {a.summary || "—"}
                      </td>
                    </tr>
                  );
                })}
              </tbody>
            </table>
          </div>
        )}
      </Panel>

      <FindingDetailDrawer
        hubRepoId={hubRepoId}
        findingId={selectedFindingId}
        fallback={selectedFallback}
        onClose={() => setSelectedFindingId(null)}
        returnFocusTo={drawerTriggerRef}
      />
    </div>
  );
}
