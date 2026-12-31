package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/term"
)

const (
	supervisorEscalationVerb = "escalation"

	// supervisorEscalationsSchema versions the `supervisor escalation list --json` document.
	supervisorEscalationsSchema = "lotan.supervisor.escalations/v1"
	// supervisorEscalationSchema versions the record, update, resolve, park and unpark documents.
	supervisorEscalationSchema = "lotan.supervisor.escalation/v1"
)

type supervisorEscalationsDocument struct {
	Schema      string                           `json:"schema"`
	Escalations []supervisorrun.EscalationRecord `json:"escalations"`
}

type supervisorEscalationDocument struct {
	Schema     string                         `json:"schema"`
	Verb       string                         `json:"verb"`
	Created    bool                           `json:"created"`
	Escalation supervisorrun.EscalationRecord `json:"escalation"`
}

// supervisorEscalationUsage prints the escalation verbs' synopsis.
func supervisorEscalationUsage(w io.Writer) {
	lines := []string{
		"usage: %[1]s supervisor escalation list [--disposition all|needs_decision|triaging|parked|answered] [--severity all|sev1|sev2|sev3] [--json]",
		"       %[1]s supervisor escalation record --kind KIND --summary TEXT [--flow FLOW] [--repo REPO] [--target TARGET] [--diagnosis TEXT] [--recommendation TEXT] [--action clear-exhausted|reply|close-bead] [--client CLIENT_ID] [--run RUN_ID] [--bead BEAD_ID] [CLASSIFICATION] [--json]",
		"       %[1]s supervisor escalation update [--summary TEXT] [--diagnosis TEXT] [--recommendation TEXT] [--action ACTION] [--client CLIENT_ID] [--run RUN_ID] [--bead BEAD_ID] [CLASSIFICATION] [--escalate] [--json] ESCALATION_ID",
		"         CLASSIFICATION: [--at-risk production|data|redundancy|security|release ...] [--impact TEXT] [--blocking] [--alert-severity WORD] [--alert-state WORD] [--condition-rank N] [--cause CAUSE]",
		"       %[1]s supervisor escalation answer --text TEXT [--chore-bead BEAD_ID] [--json] ESCALATION_ID",
		"       %[1]s supervisor escalation resolve [--reason TEXT] [--cause-gone] [--json] ESCALATION_ID",
		"       %[1]s supervisor escalation park [--reason TEXT] [--resume-condition TEXT] [--expires-at RFC3339] [--operator-ack TEXT] [--json] ESCALATION_ID",
		"       %[1]s supervisor escalation unpark [--json] ESCALATION_ID",
	}
	// One format with indexed verbs: a line without %[1]s adds no EXTRA noise.
	_, _ = fmt.Fprintf(w, strings.Join(lines, "\n")+"\n", config.Program)
}

// runSupervisorEscalation implements `supervisor escalation list|record|update|answer|resolve|park|unpark`.
// It writes the runtime-state store directly under the flock, so no running
// supervisor is needed.
func runSupervisorEscalation(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 && (argv[0] == "-h" || argv[0] == "--help") {
		out := newCommandWriter(stdout)
		supervisorEscalationUsage(out)
		if out.failed() {
			return exitUsage
		}
		return exitOK
	}
	if len(argv) == 0 {
		return refuseUsage(stderr, "supervisor escalation needs a verb (list, record, update, answer, resolve, park, unpark)", supervisorEscalationUsage)
	}
	verb, rest := argv[0], argv[1:]
	fail := func(format string, args ...any) int {
		scrubbedPrintf(stderr, "%s: supervisor escalation %s: %s\n", config.Program, verb, fmt.Sprintf(format, args...))
		return exitError
	}
	// failErr maps a store error: a malformed request is a usage refusal,
	// an id that is not open is named as such, anything else is a failure.
	failErr := func(err error, id string) int {
		switch {
		case errors.Is(err, supervisorrun.ErrInvalidEscalation):
			return refuseUsage(stderr, err.Error(), supervisorEscalationUsage)
		case errors.Is(err, supervisorrun.ErrUnknownEscalation):
			return fail("escalation %s is not open (already resolved or never recorded)", id)
		}
		return fail("%v", err)
	}
	switch verb {
	case "list", "record", "update", "answer", "resolve", "park", "unpark":
	default:
		return refuseUsage(stderr, fmt.Sprintf("unknown supervisor escalation verb %q (want list, record, update, answer, resolve, park, unpark)", verb), supervisorEscalationUsage)
	}

	asJSON := opts.json
	fset := newSubcommandFlags(supervisorSubcommand + " " + supervisorEscalationVerb + " " + verb)
	fset.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	var f supervisorrun.EscalationFields
	var disposition, severity, parkReason, resumeCondition, parkExpiresAt, parkOperatorAck, reason, answerText, choreBead string
	var escalate, causeGone bool
	var conditionRank int
	switch verb {
	case "list":
		fset.StringVar(&disposition, "disposition", "all", "filter by disposition: all, needs_decision, triaging, parked, or answered")
		fset.StringVar(&severity, "severity", "all", "filter by severity: all, sev1, sev2, or sev3")
	case "answer":
		fset.StringVar(&answerText, "text", "", "the operator's answer (required)")
		fset.StringVar(&choreBead, "chore-bead", "", "chore bead the answer turned into (kept as metadata)")
	case "resolve":
		fset.StringVar(&reason, "reason", "", "why it is closed (kept in recently closed)")
		fset.BoolVar(&causeGone, "cause-gone", false, "its cause is gone; also forget the remembered answer for its subject")
	case "park":
		fset.StringVar(&parkReason, "reason", "", "reason for parking")
		fset.StringVar(&resumeCondition, "resume-condition", "", "condition to resume")
		fset.StringVar(&parkExpiresAt, "expires-at", "", "explicit RFC3339 expiry timestamp (required, or --operator-ack, to park a sev1; capped at 72h without --operator-ack)")
		fset.StringVar(&parkOperatorAck, "operator-ack", "", "operator acknowledgement authorizing parking a sev1 escalation")
	case "record":
		fset.StringVar(&f.Kind, "kind", "", "kind of exception (required)")
		fset.StringVar(&f.Flow, "flow", "", "flow that raised it (optional)")
		fset.StringVar(&f.Repo, "repo", "", "repository it concerns")
		fset.StringVar(&f.Target, "target", "", "run, bead, branch, pull request or tag it concerns")
		fallthrough
	case "update":
		fset.StringVar(&f.Summary, "summary", "", "one-line summary")
		fset.StringVar(&f.Diagnosis, "diagnosis", "", "root-cause diagnosis")
		fset.StringVar(&f.Recommendation, "recommendation", "", "recommended next step")
		fset.StringVar(&f.SuggestedAction, "action", "", "clear-exhausted, reply, close-bead or owner-decision")
		fset.StringVar(&f.ClientID, "client", "", "Hub client id it concerns")
		fset.StringVar(&f.RunID, "run", "", "run id it concerns")
		fset.StringVar(&f.BeadID, "bead", "", "bead id it concerns")
		fset.StringArrayVar(&f.AtRisk, "at-risk", nil, "what is at risk: production, data, redundancy, security or release (repeatable)")
		fset.StringVar(&f.Impact, "impact", "", "one sentence: what is at risk")
		fset.BoolVar(&f.Blocking, "blocking", false, "the condition blocks everything else (with --at-risk release: sev1)")
		fset.StringVar(&f.AlertSeverity, "alert-severity", "", "the alert provider's severity word (critical, warning, ...)")
		fset.StringVar(&f.AlertState, "alert-state", "", "the alert's state (firing, resolved, ...)")
		fset.IntVar(&conditionRank, "condition-rank", 0, "how bad the condition is; higher is worse (e.g. failing disks)")
		fset.StringVar(&f.Cause, "cause", "", "condition whose end closes it: alert:SOURCE|KEY, pr:#N, bead:ID, workflow:NAME, approval:ID")
		if verb == "update" {
			fset.BoolVar(&escalate, "escalate", false, "promote a triaging escalation to needs_decision (a verified operator-only gate)")
		}
	}

	if code, ok := parseSubcommand(fset, rest, supervisorEscalationUsage, stdout, stderr); !ok {
		return code
	}
	if fset.Lookup("condition-rank") != nil && fset.Changed("condition-rank") {
		if conditionRank < 0 {
			return refuseUsage(stderr, "--condition-rank must not be negative", supervisorEscalationUsage)
		}
		f.ConditionRank = &conditionRank
	}
	for _, c := range f.AtRisk {
		switch c {
		case supervisorflows.AtRiskProduction, supervisorflows.AtRiskData, supervisorflows.AtRiskRedundancy,
			supervisorflows.AtRiskSecurity, supervisorflows.AtRiskRelease:
		default:
			return refuseUsage(stderr, fmt.Sprintf("unknown --at-risk %q (want production, data, redundancy, security, release)", c), supervisorEscalationUsage)
		}
	}
	var id string
	switch verb {
	case "list":
		if fset.NArg() != 0 {
			return refuseUsage(stderr, "supervisor escalation list takes no arguments", supervisorEscalationUsage)
		}
		switch disposition {
		case "all", supervisorrun.EscalationDispositionNeedsDecision, supervisorrun.EscalationDispositionTriaging,
			supervisorrun.EscalationDispositionParked, supervisorrun.EscalationDispositionAnswered:
		default:
			return refuseUsage(stderr, fmt.Sprintf("unknown disposition %q (want all, needs_decision, triaging, parked, answered)", disposition), supervisorEscalationUsage)
		}
		switch supervisorflows.Severity(severity) {
		case "all", supervisorflows.Sev1, supervisorflows.Sev2, supervisorflows.Sev3:
		default:
			return refuseUsage(stderr, fmt.Sprintf("unknown severity %q (want all, sev1, sev2, sev3)", severity), supervisorEscalationUsage)
		}
	case "record":
		if fset.NArg() != 0 {
			return refuseUsage(stderr, "supervisor escalation record takes no positional arguments", supervisorEscalationUsage)
		}
		if f.Kind == "" || f.Summary == "" {
			return refuseUsage(stderr, "supervisor escalation record needs --kind and --summary", supervisorEscalationUsage)
		}
		blindAlertsAtRisk(&f)
	case "update", "answer", "resolve", "park", "unpark":
		if verb == "answer" && strings.TrimSpace(answerText) == "" {
			return refuseUsage(stderr, "supervisor escalation answer needs --text", supervisorEscalationUsage)
		}
		if fset.NArg() != 1 || strings.TrimSpace(fset.Arg(0)) == "" {
			return refuseUsage(stderr, fmt.Sprintf("supervisor escalation %s takes exactly one ESCALATION_ID", verb), supervisorEscalationUsage)
		}
		id = strings.TrimSpace(fset.Arg(0))
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return fail("%v", err)
	}
	store := supervisorrun.NewEscalationStore(supervisorrun.NewStore(home), nil)
	ctx := context.Background()

	var rec supervisorrun.EscalationRecord
	created := false
	switch verb {
	case "list":
		recs, err := store.List(ctx)
		if err != nil {
			return failErr(err, "")
		}
		filtered := make([]supervisorrun.EscalationRecord, 0, len(recs))
		for _, r := range recs {
			if (disposition == "all" || r.EffectiveDisposition() == disposition) &&
				(severity == "all" || string(r.Severity) == severity) {
				filtered = append(filtered, r)
			}
		}
		recs = filtered
		if recs == nil {
			recs = []supervisorrun.EscalationRecord{}
		}
		doc := supervisorEscalationsDocument{Schema: supervisorEscalationsSchema, Escalations: recs}
		emitTo(stdout, stderr, doc, escalationListText(recs), asJSON)
		return exitOK
	case "record":
		rec, created, err = store.Record(ctx, f)
	case "update":
		f.Escalate = escalate
		rec, err = store.Update(ctx, id, f)
	case "answer":
		// A local answer is trusted: no actor, no role (reads as admin).
		rec, err = store.Answer(ctx, id, answerText, choreBead, "", "")
	case "resolve":
		rec, err = store.Resolve(ctx, id, reason, causeGone)
	case "park":
		var parkOpts supervisorrun.ParkOptions
		parkOpts.OperatorAck = parkOperatorAck
		if strings.TrimSpace(parkExpiresAt) != "" {
			ts, parseErr := time.Parse(time.RFC3339, strings.TrimSpace(parkExpiresAt))
			if parseErr != nil {
				return refuseUsage(stderr, fmt.Sprintf("invalid --expires-at %q (want RFC3339 timestamp)", parkExpiresAt), supervisorEscalationUsage)
			}
			parkOpts.ExpiresAt = ts
		}
		rec, err = store.ParkWithOptions(ctx, id, parkReason, resumeCondition, parkOpts)
	case "unpark":
		rec, err = store.Unpark(ctx, id)
	}
	if err != nil {
		return failErr(err, id)
	}
	doc := supervisorEscalationDocument{Schema: supervisorEscalationSchema, Verb: verb, Created: created, Escalation: rec}
	word := map[string]string{"record": "recorded", "update": "updated", "answer": "answered", "resolve": "resolved", "park": "parked", "unpark": "unparked"}[verb]
	if verb == "record" && !created {
		word = "updated"
	}
	text := fmt.Sprintf("%s %s", word, rec.ID)
	if (verb == "record" || verb == "update") && rec.IsAnswered() {
		text += " (answered subject; kept quiet)"
	} else if rec.WhatChanged != "" && verb != "resolve" {
		text += " (worsened: " + rec.WhatChanged + ")"
	}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(text), asJSON)
	return exitOK
}

// escalationListText renders one line per escalation: id, flow/kind (kind
// alone when the supervisor raised it), target, summary, then its severity
// and disposition tags. An information-only answer (from a role but admin) is
// marked with its answerer and role whatever the disposition, so a parked or
// reopened record still shows it authorizes nothing privileged.
func escalationListText(recs []supervisorrun.EscalationRecord) string {
	if len(recs) == 0 {
		return "no open escalations"
	}
	var b strings.Builder
	for _, r := range recs {
		kind := r.Kind
		if r.Flow != "" {
			kind = r.Flow + "/" + r.Kind
		}
		line := r.ID + "  " + kind + "  " + r.Target + "  " + r.Summary
		if r.Severity != "" {
			line += "  [" + string(r.Severity) + "]"
		}
		switch {
		case r.IsParked():
			line += "  [parked]"
		case r.IsTriaging():
			line += "  [triaging]"
		case r.IsAnswered():
			line += "  [answered]"
		}
		if r.Answer != "" && r.AnswerInformationOnly {
			line += "  " + escalationAnswerAttribution(r.AnsweredBy, r.AnswerRole)
		}
		b.WriteString(line + "\n")
	}
	return term.ScrubTerminalText(strings.TrimRight(b.String(), "\n"))
}

// escalationAnswerAttribution names a non-admin answerer, e.g. answered by
// "oidc:ada" (operator role, information only); actor and role are escaped so
// a crafted name cannot break the line.
func escalationAnswerAttribution(actor, role string) string {
	if strings.TrimSpace(actor) == "" {
		actor = "unknown"
	}
	role = strings.Trim(strconv.Quote(strings.TrimSpace(role)), `"`)
	return fmt.Sprintf("answered by %q (%s role, information only)", actor, role)
}

// blindAlertsAtRisk makes an alert-source-unavailable record whose reason
// ("<source>|<reason>" target) says the alerts really cannot be read put
// production at risk when the caller named nothing at risk: with the alerts
// blind nothing else would report an incident, so it is sev1.
func blindAlertsAtRisk(f *supervisorrun.EscalationFields) {
	if f.Kind != supervisorflows.AlertsWakeSourceDown || len(f.AtRisk) > 0 {
		return
	}
	i := strings.LastIndex(f.Target, "|")
	if i < 0 || !supervisorflows.AlertsReasonBlind(f.Target[i+1:]) {
		return
	}
	f.AtRisk = []string{supervisorflows.AtRiskProduction}
	if f.Impact == "" {
		f.Impact = "Alerts from source " + f.Target[:i] + " cannot be read: a new incident would go unreported"
	}
}
