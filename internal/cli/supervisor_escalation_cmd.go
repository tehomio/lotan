package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/tehomio/lotan/internal/config"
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
		"usage: %[1]s supervisor escalation list [--disposition all|needs_decision|triaging|parked] [--json]",
		"       %[1]s supervisor escalation record --kind KIND --summary TEXT [--flow FLOW] [--repo REPO] [--target TARGET] [--diagnosis TEXT] [--recommendation TEXT] [--action clear-exhausted|reply|close-bead] [--client CLIENT_ID] [--run RUN_ID] [--bead BEAD_ID] [--json]",
		"       %[1]s supervisor escalation update [--summary TEXT] [--diagnosis TEXT] [--recommendation TEXT] [--action ACTION] [--client CLIENT_ID] [--run RUN_ID] [--bead BEAD_ID] [--escalate] [--json] ESCALATION_ID",
		"       %[1]s supervisor escalation resolve [--json] ESCALATION_ID",
		"       %[1]s supervisor escalation park [--reason TEXT] [--resume-condition TEXT] [--json] ESCALATION_ID",
		"       %[1]s supervisor escalation unpark [--json] ESCALATION_ID",
	}
	for _, l := range lines {
		if _, err := fmt.Fprintf(w, l+"\n", config.Program); err != nil {
			return
		}
	}
}

// runSupervisorEscalation implements `supervisor escalation list|record|update|resolve|park|unpark`.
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
		return refuseUsage(stderr, "supervisor escalation needs a verb (list, record, update, resolve, park, unpark)", supervisorEscalationUsage)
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
	case "list", "record", "update", "resolve", "park", "unpark":
	default:
		return refuseUsage(stderr, fmt.Sprintf("unknown supervisor escalation verb %q (want list, record, update, resolve, park, unpark)", verb), supervisorEscalationUsage)
	}

	asJSON := opts.json
	fset := newSubcommandFlags(supervisorSubcommand + " " + supervisorEscalationVerb + " " + verb)
	fset.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	var f supervisorrun.EscalationFields
	var disposition, parkReason, resumeCondition string
	var escalate bool
	switch verb {
	case "list":
		fset.StringVar(&disposition, "disposition", "all", "filter by disposition: all, needs_decision, triaging, or parked")
	case "park":
		fset.StringVar(&parkReason, "reason", "", "reason for parking")
		fset.StringVar(&resumeCondition, "resume-condition", "", "condition to resume")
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
		fset.StringVar(&f.SuggestedAction, "action", "", "clear-exhausted, reply or close-bead")
		fset.StringVar(&f.ClientID, "client", "", "Hub client id it concerns")
		fset.StringVar(&f.RunID, "run", "", "run id it concerns")
		fset.StringVar(&f.BeadID, "bead", "", "bead id it concerns")
		if verb == "update" {
			fset.BoolVar(&escalate, "escalate", false, "promote a triaging escalation to needs_decision (a verified operator-only gate)")
		}
	}

	if code, ok := parseSubcommand(fset, rest, supervisorEscalationUsage, stdout, stderr); !ok {
		return code
	}
	var id string
	switch verb {
	case "list":
		if fset.NArg() != 0 {
			return refuseUsage(stderr, "supervisor escalation list takes no arguments", supervisorEscalationUsage)
		}
		switch disposition {
		case "all", supervisorrun.EscalationDispositionNeedsDecision, supervisorrun.EscalationDispositionTriaging, supervisorrun.EscalationDispositionParked:
		default:
			return refuseUsage(stderr, fmt.Sprintf("unknown disposition %q (want all, needs_decision, triaging, parked)", disposition), supervisorEscalationUsage)
		}
	case "record":
		if fset.NArg() != 0 {
			return refuseUsage(stderr, "supervisor escalation record takes no positional arguments", supervisorEscalationUsage)
		}
		if f.Kind == "" || f.Summary == "" {
			return refuseUsage(stderr, "supervisor escalation record needs --kind and --summary", supervisorEscalationUsage)
		}
	case "update", "resolve", "park", "unpark":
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
		if disposition != "all" {
			filtered := make([]supervisorrun.EscalationRecord, 0, len(recs))
			for _, r := range recs {
				if r.EffectiveDisposition() == disposition {
					filtered = append(filtered, r)
				}
			}
			recs = filtered
		}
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
	case "resolve":
		rec, err = store.Resolve(ctx, id)
	case "park":
		rec, err = store.Park(ctx, id, parkReason, resumeCondition)
	case "unpark":
		rec, err = store.Unpark(ctx, id)
	}
	if err != nil {
		return failErr(err, id)
	}
	doc := supervisorEscalationDocument{Schema: supervisorEscalationSchema, Verb: verb, Created: created, Escalation: rec}
	word := map[string]string{"record": "recorded", "update": "updated", "resolve": "resolved", "park": "parked", "unpark": "unparked"}[verb]
	if verb == "record" && !created {
		word = "updated"
	}
	text := fmt.Sprintf("%s %s", word, rec.ID)
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(text), asJSON)
	return exitOK
}

// escalationListText renders one line per escalation: id, flow/kind (kind
// alone when the supervisor raised it), target and summary.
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
		switch {
		case r.IsParked():
			line += "  [parked]"
		case r.IsTriaging():
			line += "  [triaging]"
		}
		b.WriteString(line + "\n")
	}
	return term.ScrubTerminalText(strings.TrimRight(b.String(), "\n"))
}
