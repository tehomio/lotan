// The contents of a release plan under release control (the
// lotan.release.control/v1 document one approval covers): the planned items
// and their coupling, companion pull requests in other repositories, operator
// steps and host settings, the soak length and the database rollback proof.
// Every operator step comes first, each named with the warning that any
// planned change will be applied, including deletions, so the text always
// precedes the approve button of the card that shows it. Shown on the
// release-control-approve and release-plan-approve cards and in the Releases
// tab's run view.
import { TriangleAlert } from "lucide-react";
import { useId, type ReactNode } from "react";
import { cx } from "../ui";
import type {
  ReleaseControl,
  ReleaseControlCompanion,
  ReleaseControlHostSetting,
  ReleaseControlItem,
  ReleaseControlOperatorStep,
} from "../types";

/** The warning every operator target carries on an approval (design §10). */
export const APPLY_WARNING = "Any planned change will be applied, including deletions.";

const obj = (v: unknown): Record<string, unknown> | null =>
  typeof v === "object" && v !== null && !Array.isArray(v) ? (v as Record<string, unknown>) : null;

const str = (v: unknown) => (typeof v === "string" ? v : "");

const int = (v: unknown) => (typeof v === "number" && Number.isFinite(v) ? v : 0);

const rows = <T,>(v: unknown, pick: (o: Record<string, unknown>) => T | null): T[] =>
  Array.isArray(v) ? v.flatMap((x) => {
    const o = obj(x);
    const out = o ? pick(o) : null;
    return out ? [out] : [];
  }) : [];

/**
 * v as plan contents, or null when it is not a document with any of the
 * contents' lists (an absent or empty {} control). Malformed entries are
 * dropped field by field, never thrown on: the hub validated the document.
 */
export function releaseControl(v: unknown): ReleaseControl | null {
  const d = obj(v);
  if (!d || !["items", "companions", "operatorSteps", "hostSettings"].some((k) => Array.isArray(d[k]))) return null;
  return {
    schema: str(d.schema),
    items: rows<ReleaseControlItem>(d.items, (o) => ({
      pr: int(o.pr) || undefined,
      epic: str(o.epic) || undefined,
      coupling: str(o.coupling),
      minClientVersion: str(o.minClientVersion) || undefined,
    })),
    companions: rows<ReleaseControlCompanion>(d.companions, (o) => (str(o.repo) ? { repo: str(o.repo), pr: int(o.pr), kind: str(o.kind) } : null)),
    operatorSteps: rows<ReleaseControlOperatorStep>(d.operatorSteps, (o) => (str(o.target) ? { target: str(o.target), after: str(o.after) } : null)),
    hostSettings: rows<ReleaseControlHostSetting>(d.hostSettings, (o) =>
      str(o.key) ? { repo: str(o.repo), key: str(o.key), value: str(o.value), minVersion: str(o.minVersion) } : null,
    ),
    soakMinutes: int(d.soakMinutes),
    databaseRollback: str(d.databaseRollback),
    earlyHostGroup: str(d.earlyHostGroup),
  };
}

/**
 * Whether an operator target names a Terraform root: a "tf" or "terraform"
 * path segment (tevel/tf/vault-prod, tf/dns). The hub sends no target kind,
 * so every operator target still carries the apply warning; this only names
 * what it is.
 */
export function isTerraformRoot(target: string): boolean {
  return /(^|[/:])(tf|terraform)([/:._-]|$)/i.test(target.trim());
}

const STEP_AFTER: Record<string, string> = {
  prepare: "preparing pull requests",
  merge: "the merge",
  main_ci: "main CI",
  qualification: "qualification",
  promote: "promotion approval",
  release: "the release",
  rollout: "the rollout",
  soak: "the soak",
  fleet: "the fleet update",
};

const itemName = (i: ReleaseControlItem) => (i.pr ? `#${i.pr}` : i.epic || "(unnamed item)");

const MONO_CHIP = "rounded-md border border-line bg-inset px-1.5 font-mono break-all";

function Group({ title, empty, count, children }: { title: string; empty: string; count: number; children: ReactNode }) {
  const id = useId();
  return (
    <div className="min-w-0">
      <p id={id} className="m-0 font-semibold text-fg">
        {title}
      </p>
      {count === 0 ? (
        <p className="m-0 text-muted">{empty}</p>
      ) : (
        <ul aria-labelledby={id} className="m-0 mt-0.5 flex list-none flex-col gap-1 p-0">
          {children}
        </ul>
      )}
    </div>
  );
}

/** The operator steps' warning: each target named, with the apply warning in text. */
function OperatorWarnings({ steps, subject }: { steps: ReleaseControlOperatorStep[]; subject: string }) {
  const id = useId();
  const roots = steps.filter((s) => isTerraformRoot(s.target)).length;
  const title =
    roots === steps.length
      ? `${roots === 1 ? "A Terraform root is" : `${roots} Terraform roots are`} applied without another approval`
      : `${steps.length === 1 ? "An operator step runs" : `${steps.length} operator steps run`} without another approval`;
  return (
    <div className="rounded-lg border border-danger/45 bg-danger-tint px-3 py-2">
      <p id={id} className="m-0 flex items-start gap-1.5 font-semibold text-danger">
        <TriangleAlert aria-hidden="true" className="mt-0.5 size-3.5 shrink-0" />
        <span>{title}</span>
      </p>
      <ul aria-labelledby={id} className="m-0 mt-1 flex list-none flex-col gap-1.5 p-0 text-fg">
        {steps.map((s, i) => (
          <li key={`${i}:${s.target}`} className="min-w-0 break-words">
            <span className="font-medium">{isTerraformRoot(s.target) ? "Terraform root" : "Operator target"}</span>{" "}
            <code className="font-mono font-semibold break-all">{s.target}</code>
            {s.after && <span className="text-muted"> (after {STEP_AFTER[s.after] ?? s.after.replaceAll("_", " ")})</span>}:{" "}
            <strong className="font-semibold text-danger">{APPLY_WARNING}</strong>
          </li>
        ))}
      </ul>
      <p className="m-0 mt-1 text-muted">
        {subject} lets the locked CI job for each target apply its plan as it stands when the step runs.
      </p>
    </div>
  );
}

/**
 * A release plan's contents. subject names what approves them in the
 * warning ("Approving", "The approval"); className sets the text size.
 */
export function ReleaseContents({ control, subject = "Approving", className }: { control: ReleaseControl; subject?: string; className?: string }) {
  const companions = control.companions ?? [];
  const operators = control.operatorSteps ?? [];
  const settings = control.hostSettings ?? [];
  const undeclared = control.items.filter((i) => !i.coupling).length;
  return (
    <div className={cx("flex min-w-0 flex-col gap-2", className)}>
      {operators.length > 0 && <OperatorWarnings steps={operators} subject={subject} />}
      {undeclared > 0 && (
        <p className="m-0 flex items-start gap-1.5 font-medium text-danger">
          <TriangleAlert aria-hidden="true" className="mt-0.5 size-3.5 shrink-0" />
          <span>
            {undeclared === 1 ? "One item has" : `${undeclared} items have`} no declared coupling: the hub refuses to approve
            the plan until every item says none or companion.
          </span>
        </p>
      )}
      <div className="[display:grid] grid-cols-1 gap-x-4 gap-y-2 sm:grid-cols-2">
        <Group title="Planned items" empty="No items." count={control.items.length}>
          {control.items.map((it, i) => (
            <li key={`${i}:${itemName(it)}`} className="flex min-w-0 flex-wrap items-center gap-x-1.5">
              <span className={MONO_CHIP}>{itemName(it)}</span>
              {it.pr && it.epic && <span className="font-mono break-all text-muted">{it.epic}</span>}
              <span className={it.coupling ? "text-muted" : "font-medium text-danger"}>
                {it.coupling ? `coupling ${it.coupling}` : "coupling undeclared"}
              </span>
              {it.minClientVersion && <span className="text-muted">clients from {it.minClientVersion}</span>}
            </li>
          ))}
        </Group>
        <Group title="Companion pull requests" empty="None." count={companions.length}>
          {companions.map((c, i) => (
            <li key={`${i}:${c.repo}#${c.pr}`} className="flex min-w-0 flex-wrap items-center gap-x-1.5">
              <span className={MONO_CHIP}>
                {c.repo}#{c.pr}
              </span>
              {c.kind && <span className="text-muted">{c.kind}</span>}
            </li>
          ))}
        </Group>
        <Group title="Operator steps" empty="None." count={operators.length}>
          {operators.map((s, i) => (
            <li key={`${i}:${s.target}`} className="flex min-w-0 flex-wrap items-center gap-x-1.5">
              <span className={MONO_CHIP}>{s.target}</span>
              {s.after && <span className="text-muted">after {STEP_AFTER[s.after] ?? s.after.replaceAll("_", " ")}</span>}
            </li>
          ))}
        </Group>
        <Group title="Host settings" empty="None." count={settings.length}>
          {settings.map((h, i) => (
            <li key={`${i}:${h.repo}:${h.key}`} className="flex min-w-0 flex-wrap items-center gap-x-1.5">
              <span className={MONO_CHIP}>
                {h.key} = {h.value}
              </span>
              <span className="text-muted">
                {h.repo && <span className="font-mono break-all">{h.repo}</span>}
                {h.minVersion && ` from ${h.minVersion}`}
              </span>
            </li>
          ))}
        </Group>
      </div>
      <dl className="m-0 flex flex-wrap gap-x-4 gap-y-1">
        <div className="flex min-w-0 gap-1.5">
          <dt className="text-muted">Soak</dt>
          <dd className="m-0 text-fg tabular-nums">{control.soakMinutes ? `${control.soakMinutes} min` : "configured default"}</dd>
        </div>
        <div className="flex min-w-0 gap-1.5">
          <dt className="text-muted">Database rollback</dt>
          <dd className={cx("m-0", control.databaseRollback === "proven" ? "text-fg" : "font-medium text-warn")}>
            {control.databaseRollback === "proven" ? "proven" : "unproven: no automatic rollback"}
          </dd>
        </div>
        {control.earlyHostGroup && (
          <div className="flex min-w-0 gap-1.5">
            <dt className="text-muted">Early host group</dt>
            <dd className="m-0 font-mono text-fg">{control.earlyHostGroup}</dd>
          </div>
        )}
      </dl>
    </div>
  );
}
