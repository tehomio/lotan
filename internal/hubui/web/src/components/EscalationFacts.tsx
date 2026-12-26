// What a person needs to act on a needs-you escalation (sev1 alert or owner
// decision), shared by the Overview's Needs you panel and the supervisor
// workstation: what happened, what is at risk (when stated or sev1), the one
// thing to do, and what changed since the operator answered.
import { Info, MessageCircleQuestion, Siren, TrendingUp } from "lucide-react";
import type { SupervisorEscalation } from "../types";
import { cx } from "../ui";

const PILL =
  "inline-flex shrink-0 items-center gap-1 rounded-full border px-2 text-[0.6875rem] leading-[1.125rem] font-semibold whitespace-nowrap";

/** The suggested actions the runtime names, as an instruction. */
export const SUGGESTED_ACTION: Record<string, string> = {
  "clear-exhausted": "Clear the exhausted run.",
  reply: "Reply with a decision.",
  "close-bead": "Close the bead.",
  "owner-decision": "Reply with an owner decision.",
};

/** Readable names of the at-risk classes; an unknown class shows as sent. */
const AT_RISK_LABEL: Record<string, string> = {
  production: "production",
  data: "data",
  redundancy: "redundancy",
  security: "security",
  release: "release",
};

/** Whether a needs-you escalation is a sev1 alert (including legacy records with empty severity). */
export const isEscalationSev1 = (e: Pick<SupervisorEscalation, "severity">) => !e.severity || e.severity === "sev1";

/**
 * The sev1 badge: solid semantic danger with on-accent text (>= 4.5:1 in both
 * themes) and an icon, so it reads without color too.
 */
export function Sev1Badge() {
  return (
    <span className={cx(PILL, "border-danger-solid bg-danger-solid tracking-wide text-on-accent uppercase")}>
      <Siren aria-hidden="true" className="size-3" />
      sev1
    </span>
  );
}

/**
 * Badge for a non-sev1 escalation that still needs the owner (worker question,
 * parked run needing human decision, held blocker, or owner-decision): warn
 * semantic surface (>= 4.5:1 in dark and light themes) with an icon, so it
 * reads without color and never mislabels owner decisions as sev1 alerts.
 */
export function DecisionNeededBadge() {
  return (
    <span className={cx(PILL, "border-warn/50 bg-warn-tint text-warn")}>
      <MessageCircleQuestion aria-hidden="true" className="size-3" />
      Decision needed
    </span>
  );
}

/** A quiet severity pill for digest items (sev2, sev3 shown as FYI); nothing when unknown. */
export function SeverityPill({ severity }: { severity?: string }) {
  if (severity === "sev1") return <Sev1Badge />;
  if (severity !== "sev2" && severity !== "sev3") return null;
  return (
    <span className={cx(PILL, "border-line bg-neutral-tint text-muted")}>{severity === "sev3" ? "FYI" : "sev2"}</span>
  );
}

/** The one thing to do: the recommendation, else the suggested action, else null. */
export function doThis(e: Pick<SupervisorEscalation, "recommendation" | "suggestedAction">): string | null {
  if (e.recommendation?.trim()) return e.recommendation;
  if (e.suggestedAction) return SUGGESTED_ACTION[e.suggestedAction] ?? e.suggestedAction;
  return null;
}

/**
 * Formats the lead-in for a recorded escalation answer. Preserves "You said:"
 * / "Earlier you said:" only for local or legacy answers (no actor and not
 * information-only); otherwise names the actual actor and role so the UI never
 * attributes someone else's answer to the viewer.
 */
export function escalationAnswerLead(
  e: Pick<SupervisorEscalation, "answeredBy" | "answerRole" | "answerInformationOnly">,
  earlier = false,
): string {
  const actor = e.answeredBy?.trim() ?? "";
  const role = e.answerRole?.trim() ?? "";
  if (!actor && !e.answerInformationOnly) {
    return earlier ? "Earlier you said:" : "You said:";
  }
  if (actor) {
    const who = role ? `${actor} (${role})` : actor;
    return earlier ? `Earlier ${who} said:` : `${who} said:`;
  }
  const who = role || "non-admin";
  return earlier ? `Earlier answer (${who}):` : `Answer (${who}):`;
}

/**
 * Non-color cue marking an answer recorded by a non-admin role (authorizes no
 * privileged action). Uses the panel surface so contrast stays >= 4.5:1 inside
 * both warn-tinted callouts and inset digest cards across dark and light themes.
 */
export function InformationOnlyPill() {
  return (
    <span
      title="Recorded by a non-admin role; does not authorize privileged actions."
      className={cx(PILL, "border-warn/50 bg-panel text-warn")}
    >
      <Info aria-hidden="true" className="size-3 shrink-0" />
      information only
    </span>
  );
}

/**
 * The facts of a needs-you escalation. summaryId names the summary so the
 * enclosing card can take its accessible name from it.
 */
export function NeedsYouFacts({ escalation: e, summaryId }: { escalation: SupervisorEscalation; summaryId: string }) {
  const atRisk = (e.atRisk ?? []).filter(Boolean);
  const impact = e.impact?.trim() ?? "";
  const showAtRisk = isEscalationSev1(e) || Boolean(impact) || atRisk.length > 0;
  const action = doThis(e);
  return (
    <>
      {e.whatChanged && (
        <div className="mt-2 flex items-start gap-2 rounded-md border border-warn/45 bg-warn-tint px-2.5 py-1.5 text-[0.8125rem] text-fg">
          <TrendingUp aria-hidden="true" className="mt-0.5 size-3.5 shrink-0 text-warn" />
          <p className="m-0 min-w-0 break-words">
            <span className="font-semibold">What changed: </span>
            {e.whatChanged}
            {e.answer && (
              <span className="mt-0.5 flex flex-wrap items-center gap-x-1.5 gap-y-1 text-muted">
                <span className="min-w-0 break-words">
                  {escalationAnswerLead(e, true)} <q>{e.answer}</q>
                </span>
                {e.answerInformationOnly && <InformationOnlyPill />}
              </span>
            )}
          </p>
        </div>
      )}
      <dl className="m-0 mt-2 [display:grid] grid-cols-1 gap-y-1.5 text-[0.8125rem] sm:grid-cols-[7rem_minmax(0,1fr)] sm:gap-x-3">
        <dt className="text-xs font-semibold text-muted">What happened</dt>
        <dd className="m-0 min-w-0">
          <p id={summaryId} className="m-0 text-sm font-medium whitespace-pre-wrap text-fg">
            {e.summary}
          </p>
          {e.diagnosis && <p className="m-0 mt-0.5 whitespace-pre-wrap text-fg">{e.diagnosis}</p>}
        </dd>
        {showAtRisk && (
          <>
            <dt className="text-xs font-semibold text-muted">At risk</dt>
            <dd className="m-0 min-w-0">
              {impact ? (
                <p className="m-0 whitespace-pre-wrap text-fg">{e.impact}</p>
              ) : (
                atRisk.length === 0 && <p className="m-0 text-muted">Not stated yet.</p>
              )}
              {atRisk.length > 0 && (
                <ul aria-label="Classes at risk" className="m-0 mt-1 flex list-none flex-wrap gap-1 p-0">
                  {atRisk.map((r) => (
                    <li key={r} className={cx(PILL, "border-danger/40 bg-danger-tint text-danger")}>
                      {AT_RISK_LABEL[r] ?? r}
                    </li>
                  ))}
                </ul>
              )}
            </dd>
          </>
        )}
        <dt className="text-xs font-semibold text-muted">Do this</dt>
        <dd className="m-0 min-w-0 font-medium whitespace-pre-wrap text-fg">
          {action ?? <span className="font-normal text-muted">The supervisor has not named an action yet.</span>}
        </dd>
      </dl>
    </>
  );
}
