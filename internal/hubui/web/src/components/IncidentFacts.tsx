// Shared pieces of the incident surfaces: the severity pill, a runbook
// reference (a safe http(s) link, else plain text), a link to a hub
// repository's Incidents tab, and the facts of a pending incident-remediate
// approval card (hubsupervisor requestApproval's details: the incident,
// service, severity, Tier 1 playbook, attempt, allowlisted parameters,
// runbook and correlated change count), shown on the Supervisors page
// alongside the pending PR and deploy cards.
import { BookOpen, ExternalLink } from "lucide-react";
import type { ReactNode } from "react";
import { isBuildClient, isLive, useHub } from "../hub";
import { Link, pathOf } from "../router";
import { Pill, safePRUrl, type Tone } from "../screens/Dependencies";
import { cx } from "../ui";

/** The hub_approvals kind of a Tier 1 incident remediation card. */
export const INCIDENT_REMEDIATE_KIND = "incident-remediate";

const SEVERITIES: Record<string, { tone: Tone; label: string }> = {
  sev1: { tone: "danger", label: "SEV1" },
  sev2: { tone: "warn", label: "SEV2" },
  sev3: { tone: "accent", label: "SEV3" },
  info: { tone: "neutral", label: "Info" },
};

export function incidentSeverityMeta(severity: string): { tone: Tone; label: string } {
  return SEVERITIES[severity] ?? { tone: "neutral", label: severity || "Unknown" };
}

/** An incident or check severity (sev1..sev3, info) as a toned pill. */
export function IncidentSeverityPill({ severity }: { severity: string }) {
  const m = incidentSeverityMeta(severity);
  return (
    <Pill tone={m.tone}>
      <span className="sr-only">Severity: </span>
      {m.label}
    </Pill>
  );
}

/** A runbook reference: a link opening a safe http(s) URL in a new tab, else the reference as text. */
export function RunbookRef({ value, className }: { value: string; className?: string }) {
  const href = safePRUrl(value);
  if (!href) return <span className={cx("font-mono break-all text-fg", className)}>{value}</span>;
  return (
    <a href={href} target="_blank" rel="noopener noreferrer" className={cx("break-all", className)}>
      <BookOpen aria-hidden="true" className="mr-1 inline size-3 align-baseline" />
      {value}
      <ExternalLink aria-hidden="true" className="ml-1 inline size-3 align-baseline" />
      <span className="sr-only"> (opens in a new tab)</span>
    </a>
  );
}

/** A link to the Incidents tab of a registered client on hubRepoId (a live one first), when there is one. */
export function IncidentsLink({ hubRepoId, children }: { hubRepoId: string; children?: ReactNode }) {
  const { clients } = useHub();
  const c =
    clients.find((x) => isBuildClient(x) && x.hubRepoId === hubRepoId && isLive(x)) ??
    clients.find((x) => isBuildClient(x) && x.hubRepoId === hubRepoId);
  if (!c) return null;
  return (
    <Link to={pathOf("repos", c.clientId, "incidents")} className="text-xs underline">
      {children ?? "Open in Incidents"} <span className="sr-only">for {hubRepoId}</span>
    </Link>
  );
}

/** The pinned payload of an incident-remediate card (hubsupervisor WatcherCoordinator.requestApproval). */
export interface IncidentRemediateDetails {
  incidentId: string;
  playbook: string;
  attempt: number;
  action: string;
  plugin: string;
  /** The playbook's allowlisted parameters, as the runner will receive them. */
  params: [string, string][];
  runbookRef: string;
  severity: string;
  service: string;
  /** How many recent changes were correlated with the incident. */
  recentChanges: number;
}

const str = (d: Record<string, unknown>, k: string) => (typeof d[k] === "string" ? (d[k] as string) : "");

const num = (d: Record<string, unknown>, k: string) =>
  typeof d[k] === "number" && Number.isFinite(d[k]) ? (d[k] as number) : 0;

/** A parameter value as one line of text: strings as they are, anything else as JSON. */
function paramText(v: unknown): string {
  if (typeof v === "string") return v;
  try {
    return JSON.stringify(v) ?? String(v);
  } catch {
    return String(v);
  }
}

/** An incident-remediate card's details, or null unless they name an incident and a playbook. */
export function incidentRemediateDetails(details: unknown): IncidentRemediateDetails | null {
  if (typeof details !== "object" || details === null || Array.isArray(details)) return null;
  const d = details as Record<string, unknown>;
  if (!str(d, "incident_id") || !str(d, "playbook")) return null;
  const raw = d.params;
  const params =
    typeof raw === "object" && raw !== null && !Array.isArray(raw)
      ? Object.entries(raw as Record<string, unknown>)
          .sort(([a], [b]) => a.localeCompare(b))
          .map(([k, v]): [string, string] => [k, paramText(v)])
      : [];
  return {
    incidentId: str(d, "incident_id"),
    playbook: str(d, "playbook"),
    attempt: num(d, "attempt"),
    action: str(d, "action"),
    plugin: str(d, "plugin"),
    params,
    runbookRef: str(d, "runbook_ref"),
    severity: str(d, "severity"),
    service: str(d, "service"),
    recentChanges: num(d, "recent_changes"),
  };
}

const FACTS = "m-0 mb-2 flex flex-wrap items-center gap-x-4 gap-y-1 text-xs text-muted";
const FACT_ROW = "flex min-w-0 gap-1.5";

/**
 * What approving an incident-remediate card runs: the Tier 1 playbook (its
 * action and plugin) against the service of one incident, with exactly these
 * allowlisted parameters, named before Approve together with who may decide.
 */
export function IncidentRemediateFacts({ d, hubRepoId }: { d: IncidentRemediateDetails; hubRepoId: string }) {
  return (
    <>
      <dl className={FACTS}>
        {d.service && (
          <div className={FACT_ROW}>
            <dt>Service</dt>
            <dd className="m-0 min-w-0 font-mono break-all text-fg">{d.service}</dd>
          </div>
        )}
        {d.severity && (
          <div className={cx(FACT_ROW, "items-center")}>
            <dt>Severity</dt>
            <dd className="m-0">
              <IncidentSeverityPill severity={d.severity} />
            </dd>
          </div>
        )}
        <div className={FACT_ROW}>
          <dt>Playbook</dt>
          <dd className="m-0 min-w-0 font-mono break-all text-fg">{d.playbook}</dd>
        </div>
        {d.action && (
          <div className={FACT_ROW}>
            <dt>Action</dt>
            <dd className="m-0 min-w-0 font-mono break-all text-fg">
              {d.action}
              {d.plugin && <span className="text-muted"> via {d.plugin}</span>}
            </dd>
          </div>
        )}
        {d.attempt > 0 && (
          <div className={FACT_ROW}>
            <dt>Attempt</dt>
            <dd className="m-0 text-fg tabular-nums">{d.attempt}</dd>
          </div>
        )}
        <div className={FACT_ROW}>
          <dt>Incident</dt>
          <dd className="m-0 min-w-0 font-mono break-all text-fg">{d.incidentId}</dd>
        </div>
        {d.recentChanges > 0 && (
          <div className={FACT_ROW}>
            <dt>Recent changes</dt>
            <dd className="m-0 text-fg tabular-nums">{d.recentChanges}</dd>
          </div>
        )}
        {d.runbookRef && (
          <div className={FACT_ROW}>
            <dt>Runbook</dt>
            <dd className="m-0 min-w-0">
              <RunbookRef value={d.runbookRef} />
            </dd>
          </div>
        )}
      </dl>
      {d.params.length > 0 ? (
        <div className="mb-2 rounded-md border border-line bg-inset px-2.5 py-1.5 text-xs">
          <p className="m-0 mb-1 font-medium text-fg">Allowlisted parameters</p>
          <dl className="m-0 flex flex-col gap-0.5">
            {d.params.map(([k, v]) => (
              <div key={k} className="flex min-w-0 flex-wrap gap-x-2">
                <dt className="font-mono text-muted">{k}</dt>
                <dd className="m-0 min-w-0 font-mono break-all text-fg">{v}</dd>
              </div>
            ))}
          </dl>
        </div>
      ) : (
        <p className="m-0 mb-2 text-xs text-muted">The playbook runs without parameters.</p>
      )}
      <p className="m-0 mb-2 flex flex-wrap items-center gap-x-3 gap-y-1 text-xs text-muted">
        <span>
          Approving dispatches the playbook to a watcher runner (pre-check, execute, post-verify); it needs the admin role and a
          recent sign-in. Rejecting escalates the incident to Tier 2.
        </span>
        <IncidentsLink hubRepoId={hubRepoId} />
      </p>
    </>
  );
}
