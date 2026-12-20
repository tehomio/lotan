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
	supervisorQuestionVerb = "question"

	// supervisorQuestionSchema versions the `supervisor question escalate --json` document.
	supervisorQuestionSchema = "lotan.supervisor.question-escalation/v1"
)

type supervisorQuestionDocument struct {
	Schema     string   `json:"schema"`
	Verb       string   `json:"verb"`
	QuestionID string   `json:"question_id"`
	Reason     string   `json:"reason,omitempty"`
	Keys       []string `json:"prompt_keys"`
}

// supervisorQuestionUsage prints the question verbs' synopsis.
func supervisorQuestionUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, "usage: %s supervisor question escalate [--reason TEXT] [--json] QUESTION_ID\n", config.Program)
}

// runSupervisorQuestion implements `supervisor question escalate`: the
// supervisor LLM hands a question it is triaging to the operator, so the
// running supervisor opens its prompt pane on the next prompt pass. It writes
// the runtime-state store directly under the flock.
func runSupervisorQuestion(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 && (argv[0] == "-h" || argv[0] == "--help") {
		out := newCommandWriter(stdout)
		supervisorQuestionUsage(out)
		if out.failed() {
			return exitUsage
		}
		return exitOK
	}
	if len(argv) == 0 {
		return refuseUsage(stderr, "supervisor question needs a verb (escalate)", supervisorQuestionUsage)
	}
	verb, rest := argv[0], argv[1:]
	if verb != "escalate" {
		return refuseUsage(stderr, fmt.Sprintf("unknown supervisor question verb %q (want escalate)", verb), supervisorQuestionUsage)
	}
	var (
		asJSON = opts.json
		reason string
	)
	fset := newSubcommandFlags(supervisorSubcommand + " " + supervisorQuestionVerb + " " + verb)
	fset.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	fset.StringVar(&reason, "reason", "", "brief reason the operator is needed (shown in the prompt pane)")
	if code, ok := parseSubcommand(fset, rest, supervisorQuestionUsage, stdout, stderr); !ok {
		return code
	}
	if fset.NArg() != 1 || strings.TrimSpace(fset.Arg(0)) == "" {
		return refuseUsage(stderr, "supervisor question escalate takes exactly one QUESTION_ID", supervisorQuestionUsage)
	}
	id := strings.TrimSpace(fset.Arg(0))
	fail := func(format string, args ...any) int {
		scrubbedPrintf(stderr, "%s: supervisor question %s: %s\n", config.Program, verb, fmt.Sprintf(format, args...))
		return exitError
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fail("%v", err)
	}
	recs, err := supervisorrun.EscalateQuestion(context.Background(), supervisorrun.NewStore(home), id, reason)
	switch {
	case errors.Is(err, supervisorrun.ErrUnknownQuestion):
		return fail("question %s is not pending on this supervisor (already answered, or not yet seen)", id)
	case err != nil:
		return fail("%v", err)
	}
	doc := supervisorQuestionDocument{Schema: supervisorQuestionSchema, Verb: verb, QuestionID: id, Reason: recs[0].EscalationReason, Keys: make([]string, len(recs))}
	for i, r := range recs {
		doc.Keys[i] = r.Key
	}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText("escalated "+id), asJSON)
	return exitOK
}
