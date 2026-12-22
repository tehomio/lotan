package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/term"
)

const (
	supervisorTriageVerb = "triage"

	// supervisorTriageSchema versions the `supervisor triage extend --json` document.
	supervisorTriageSchema = "lotan.supervisor.triage/v1"
)

type supervisorTriageDocument struct {
	Schema string `json:"schema"`
	Verb   string `json:"verb"`
	ID     string `json:"id"`
	// Target is "escalation" or "question".
	Target     string    `json:"target"`
	DeadlineAt time.Time `json:"deadline_at"`
	Extended   bool      `json:"triage_extended"`
}

// supervisorTriageUsage prints the triage verbs' synopsis.
func supervisorTriageUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "usage: %s supervisor triage extend [--json] ID\n", config.Program)
}

// runSupervisorTriage implements `supervisor triage extend ID`: the supervisor
// LLM asks for one more triage_extend_seconds on a triaging escalation or a
// question in triage. It extends once; a second call exits 1 and changes
// nothing. It writes the runtime-state store directly under the flock, so no
// running supervisor is needed. Exit 0 extended, 1 refused (already extended,
// no longer in triage, unknown id), 2 usage or a store or config failure.
func runSupervisorTriage(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 && (argv[0] == "-h" || argv[0] == "--help") {
		out := newCommandWriter(stdout)
		supervisorTriageUsage(out)
		if out.failed() {
			return exitUsage
		}
		return exitOK
	}
	if len(argv) == 0 {
		return refuseUsage(stderr, "supervisor triage needs a verb (extend)", supervisorTriageUsage)
	}
	verb, rest := argv[0], argv[1:]
	if verb != "extend" {
		return refuseUsage(stderr, fmt.Sprintf("unknown supervisor triage verb %q (want extend)", verb), supervisorTriageUsage)
	}
	asJSON := opts.json
	fset := newSubcommandFlags(supervisorSubcommand + " " + supervisorTriageVerb + " " + verb)
	fset.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseSubcommand(fset, rest, supervisorTriageUsage, stdout, stderr); !ok {
		return code
	}
	if fset.NArg() != 1 || strings.TrimSpace(fset.Arg(0)) == "" {
		return refuseUsage(stderr, "supervisor triage extend takes exactly one ID (an escalation or question id)", supervisorTriageUsage)
	}
	id := strings.TrimSpace(fset.Arg(0))
	fail := func(code int, format string, args ...any) int {
		scrubbedPrintf(stderr, "%s: supervisor triage %s: %s\n", config.Program, verb, fmt.Sprintf(format, args...))
		return code
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fail(exitError, "%v", err)
	}
	// The extension length is the supervisor's own triage_extend_seconds.
	sc, err := resolveSupervisorScope(opts)
	if err != nil {
		return fail(exitError, "%v", err)
	}
	by := time.Duration(sc.Config.Runtime.TriageExtendSeconds) * time.Second
	store := supervisorrun.NewEscalationStore(supervisorrun.NewStore(home), nil)
	ext, err := store.ExtendTriage(context.Background(), id, by)
	switch {
	case errors.Is(err, supervisorrun.ErrTriageAlreadyExtended):
		return fail(exitTickFailed, "%s was already extended once; decide it, park it, or escalate it", id)
	case errors.Is(err, supervisorrun.ErrNotTriaging):
		return fail(exitTickFailed, "%s is no longer in triage", id)
	case errors.Is(err, supervisorrun.ErrUnknownEscalation):
		return fail(exitTickFailed, "%s is not a triaging escalation or a question in triage on this supervisor", id)
	case err != nil:
		return fail(exitError, "%v", err)
	}
	doc := supervisorTriageDocument{Schema: supervisorTriageSchema, Verb: verb, ID: ext.ID, Target: ext.Target, DeadlineAt: ext.DeadlineAt, Extended: ext.Extended}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(fmt.Sprintf("extended %s %s until %s", ext.Target, ext.ID, ext.DeadlineAt.Format(time.RFC3339))), asJSON)
	return exitOK
}
