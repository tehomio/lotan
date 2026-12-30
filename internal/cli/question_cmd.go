// The ask and answer subcommands provide the journal-backed human question channel.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"math"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/notify"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worker"
)

const (
	askSubcommand    = "ask"
	answerSubcommand = "answer"
)

// These seams keep command tests deterministic without reimplementing any of
// worker's journal protocol. Production uses the same clock and waiting
// primitives as worker's other callers.
var (
	questionClock     = events.Utcnow
	questionSleep     = time.Sleep
	questionMonotonic func() time.Duration
)

type trackedString struct {
	value string
	set   bool
}

func (v *trackedString) String() string { return v.value }
func (v *trackedString) Type() string   { return "string" }
func (v *trackedString) Set(value string) error {
	v.value, v.set = value, true
	return nil
}

type trackedFloat struct {
	value float64
	set   bool
}

type multiString []string

func (v *multiString) String() string { return strings.Join(*v, ",") }
func (v *multiString) Type() string   { return "stringArray" }
func (v *multiString) Set(value string) error {
	*v = append(*v, value)
	return nil
}

func (v *trackedFloat) String() string { return strconv.FormatFloat(v.value, 'g', -1, 64) }
func (v *trackedFloat) Type() string   { return "float" }
func (v *trackedFloat) Set(value string) error {
	parsed, err := strconv.ParseFloat(value, 64)
	if err != nil {
		return err
	}
	v.value, v.set = parsed, true
	return nil
}

// shortFloat formats a float for the ask timeout diagnostic: integral finite
// floats retain their .0 ("0.0s"), unlike strconv's shortest representation.
func shortFloat(value float64) string {
	rendered := strconv.FormatFloat(value, 'g', -1, 64)
	if !strings.ContainsAny(rendered, ".eE") {
		return rendered + ".0"
	}
	return rendered
}

// askDeadline's own rule: NaN, positive
// infinity, and finite values beyond time.Duration's range all describe a
// deadline that cannot be reached by this process. A nil duration is worker's
// wait-forever representation, and avoids Go's overflowing float-to-duration
// conversion turning a far-future deadline into an already-expired one.
func askDeadline(timeout trackedFloat) *time.Duration {
	if !timeout.set || math.IsNaN(timeout.value) || math.IsInf(timeout.value, 1) ||
		timeout.value >= float64(time.Duration(1<<63-1))/float64(time.Second) {
		return nil
	}
	if timeout.value <= 0 {
		duration := time.Duration(0)
		return &duration
	}
	duration := time.Duration(timeout.value * float64(time.Second))
	return &duration
}

type askFlags struct {
	run       string
	scheduler bool
	question  trackedString
	options   multiString
	noWait    bool
	timeout   trackedFloat
	adminOnly bool
}

func runAskSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	flags, code, parsed := parseAskFlags(argv, stdout, stderr)
	if !parsed {
		return code
	}
	return executeAsk(flags, opts, stdout, stderr)
}

func parseAskFlags(argv []string, stdout, stderr io.Writer) (askFlags, int, bool) {
	var values askFlags
	fs := newSubcommandFlags(askSubcommand)
	fs.StringVar(&values.run, "run", "", "bead id this question belongs to")
	fs.BoolVar(&values.scheduler, "scheduler", false, "ask on the scheduler's behalf")
	fs.Var(&values.question, "question", "question to ask")
	fs.Var(&values.options, "option", "repeatable suggested answer")
	fs.BoolVar(&values.noWait, "no-wait", false, "record and return the question id")
	fs.Var(&values.timeout, "timeout", "seconds to wait for an answer")
	fs.BoolVar(&values.adminOnly, "admin-only", false, "only an admin may answer (deploy approval)")
	// `ask` declares no positional. pflag parses options wherever they sit, so
	// the required-flag check below sees them whatever order they were given.
	if code, ok := parseSubcommand(fs, argv, askUsage, stdout, stderr); !ok {
		return values, code, false
	}
	if !values.question.set {
		if _, err := fmt.Fprintf(stderr, "%s: the required flag --question was not provided\n", config.Program); err != nil {
			return values, exitUsage, false
		}
		askUsage(stderr)
		return values, exitUsage, false
	}
	if code, ok := refuseExtras(fs, 0, askUsage, stderr); !ok {
		return values, code, false
	}
	return values, exitOK, true
}

func executeAsk(values askFlags, opts options, stdout, stderr io.Writer) int {
	runID, actor, err := askIdentity(values)
	if err != nil {
		return questionError(stderr, err)
	}
	cfg, err := buildWorkerClientConfig(opts)
	if err != nil {
		return questionError(stderr, err)
	}
	st := store.New(cfg, questionClock)
	ask := worker.Ask
	if values.adminOnly {
		ask = worker.AskAdminOnly
	}
	questionID, err := ask(st.JournalPath(runID), runID, values.question.value, actor, []string(values.options), questionClock)
	if err != nil {
		return questionError(stderr, err)
	}
	// The notification runs beside the wait and is bounded by notify.Timeout;
	// it can neither fail nor delay the question beyond that bound.
	defer notifyAsk(cfg, runID, questionID, values.question.value, stderr)()
	if values.noWait {
		emitTo(stdout, stderr, map[string]any{"question_id": questionID, "run": runID}, questionID, opts.json)
		return exitOK
	}
	answer, found, err := worker.WaitForAnswer(st.JournalPath(runID), questionID, askDeadline(values.timeout), 0, questionSleep, questionMonotonic)
	if err != nil {
		return questionError(stderr, err)
	}
	if !found {
		if _, err := fmt.Fprintf(stderr, "no answer for %s within %ss\n", questionID, shortFloat(values.timeout.value)); err != nil {
			return exitUsage
		}
		return exitError
	}
	emitTo(stdout, stderr, map[string]any{"question_id": questionID, "answer": answer}, answer, opts.json)
	return exitOK
}

// notifyAsk dispatches the "ask" notification in the background and returns a
// function that waits (at most notify.Timeout) for it to finish, so a --no-wait
// ask does not exit before its notification is sent. Never fatal.
func notifyAsk(cfg config.Config, runID, questionID, question string, stderr io.Writer) func() {
	done := make(chan struct{})
	// The diagnostic is buffered and written by the waiter, so the goroutine
	// never writes stderr concurrently with the command's own output.
	var diagnostic bytes.Buffer
	go func() {
		defer close(done)
		notify.New(cfg.Notifications, &diagnostic).Send(context.Background(), notify.Event{
			Kind:      notify.KindAsk,
			Repo:      filepath.Base(cfg.RepoRoot),
			RunID:     runID,
			BeadID:    runID,
			Title:     "Question from " + runID,
			Summary:   question + " (answer with: shachar answer --run " + runID + " --question-id " + questionID + ")",
			Timestamp: questionClock(),
		})
	}()
	return func() {
		<-done
		_, _ = stderr.Write(diagnostic.Bytes())
	}
}

func askIdentity(values askFlags) (string, string, error) {
	if values.scheduler {
		return config.SchedulerRunID, events.ActorScheduler, nil
	}
	runID, err := resolveSchedulerCapableRun(values.run)
	return runID, events.ActorWorker, err
}

func questionError(stderr io.Writer, err error) int {
	if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
		return exitUsage
	}
	return exitError
}

type answerFlags struct {
	run        string
	questionID string
	answer     trackedString
}

func runAnswerSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	values, code, parsed := parseAnswerFlags(argv, stdout, stderr)
	if !parsed {
		return code
	}
	runID, err := resolveAnswerRun(values.run)
	if err != nil {
		return questionError(stderr, err)
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return questionError(stderr, err)
	}
	st := store.New(cfg, questionClock)
	questionID, err := submitQuestionAnswer(st, runID, values.questionID, values.answer.value, stderr)
	if err != nil {
		return questionError(stderr, err)
	}
	if _, err := fmt.Fprintf(stdout, "answered %s/%s\n", runID, questionID); err != nil {
		return exitUsage
	}
	return exitOK
}

// submitQuestionAnswer records an answer to a pending question, enforcing the
// supervisor admin-only gate and role attribution whenever LOTAN_SUPERVISOR_RUNTIME=1.
func submitQuestionAnswer(st *store.Store, runID, explicitQID, answer string, stderr io.Writer) (string, error) {
	if isSupervisorRuntime() {
		q, err := resolveSupervisorAnswerQuestion(st, runID, explicitQID)
		if err != nil {
			return "", err
		}
		if q.AdminOnly {
			return "", fmt.Errorf("%s/%s: answering an admin-only question needs an admin", runID, q.ID)
		}
		actor := cmp.Or(supervisorDeclaredActor(stderr, true, ""), events.RoleSupervisor)
		if err := worker.AnswerBy(st.JournalPath(runID), runID, q.ID, answer, events.ActorHuman, actor, events.RoleSupervisor, questionClock); err != nil {
			return "", err
		}
		return q.ID, nil
	}
	questionID, err := answerQuestionID(st, runID, explicitQID)
	if err != nil {
		return "", err
	}
	if err := worker.Answer(st.JournalPath(runID), runID, questionID, answer, events.ActorHuman, questionClock); err != nil {
		return "", err
	}
	return questionID, nil
}

func parseAnswerFlags(argv []string, stdout, stderr io.Writer) (answerFlags, int, bool) {
	var values answerFlags
	fs := newSubcommandFlags(answerSubcommand)
	fs.StringVar(&values.run, "run", "", "bead id this answer belongs to")
	fs.StringVar(&values.questionID, "question-id", "", "question to answer")
	fs.Var(&values.answer, "answer", "answer text")
	// No positional; see parseAskFlags for the same call.
	if code, ok := parseSubcommand(fs, argv, answerUsage, stdout, stderr); !ok {
		return values, code, false
	}
	if !values.answer.set {
		if _, err := fmt.Fprintf(stderr, "%s: the required flag --answer was not provided\n", config.Program); err != nil {
			return values, exitUsage, false
		}
		answerUsage(stderr)
		return values, exitUsage, false
	}
	if code, ok := refuseExtras(fs, 0, answerUsage, stderr); !ok {
		return values, code, false
	}
	return values, exitOK, true
}

func answerQuestionID(st *store.Store, runID, explicit string) (string, error) {
	if explicit != "" {
		return explicit, nil
	}
	run, err := st.LoadRun(runID)
	if err != nil {
		return "", err
	}
	for i := len(run.Questions) - 1; i >= 0; i-- {
		if run.Questions[i].Pending() {
			return run.Questions[i].ID, nil
		}
	}
	return "", fmt.Errorf("%s: no unanswered question", runID)
}

func resolveSupervisorAnswerQuestion(st *store.Store, runID, explicit string) (model.Question, error) {
	run, err := st.LoadRun(runID)
	if err != nil {
		return model.Question{}, err
	}
	if explicit != "" {
		for i := len(run.Questions) - 1; i >= 0; i-- {
			if run.Questions[i].ID == explicit {
				return run.Questions[i], nil
			}
		}
		return model.Question{}, fmt.Errorf("%s: unknown question %s", runID, explicit)
	}
	for i := len(run.Questions) - 1; i >= 0; i-- {
		if run.Questions[i].Pending() {
			return run.Questions[i], nil
		}
	}
	return model.Question{}, fmt.Errorf("%s: no unanswered question", runID)
}

func askUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] ask [--run RUN] [--scheduler] --question QUESTION [--option OPTION] [--no-wait] [--timeout SECONDS] [--admin-only]\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "Request human input; waits for an answer unless --no-wait is set."); err != nil {
		return
	}
}

func answerUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] answer [--run RUN] [--question-id QUESTION_ID] --answer ANSWER\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintln(w, "Answer a pending question."); err != nil {
		return
	}
}
