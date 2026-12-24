package cli

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorrun"
	"github.com/tehomio/lotan/internal/term"
)

const (
	supervisorApproveVerb = "approve"
	supervisorRejectVerb  = "reject"
	supervisorAnswerVerb  = "answer"

	// supervisorDecideSchema versions the `supervisor approve|reject --json` document.
	supervisorDecideSchema = "lotan.supervisor.decide/v1"
	// supervisorDecideTimeout bounds one whole decision exchange on the attach socket.
	supervisorDecideTimeout = 10 * time.Second
	// supervisorAnswerMaxBytes mirrors the Hub's answer cap, so an oversized
	// answer is refused before any request is made.
	supervisorAnswerMaxBytes = 16 * 1024
)

type supervisorDecideDocument struct {
	Schema     string `json:"schema"`
	Verb       string `json:"verb"`
	ApprovalID string `json:"approval_id"`
	Decision   string `json:"decision"`
}

// runSupervisorDecide implements `supervisor approve|reject [--id ID]
// [--note TEXT] [--json] APPROVAL_ID`: it sends one approval frame to the
// running supervisor's attach socket and waits for its ack.
func runSupervisorDecide(verb string, argv []string, opts options, stdout, stderr io.Writer) int {
	var id, note string
	asJSON := opts.json
	fset := newSubcommandFlags(supervisorSubcommand + " " + verb)
	fset.StringVar(&id, "id", "", "supervisor id (default: the host name)")
	fset.StringVar(&note, "note", "", "note recorded with the decision")
	fset.BoolVar(&asJSON, "json", opts.json, "print the versioned JSON document")
	if code, ok := parseSubcommand(fset, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	if fset.NArg() != 1 {
		return refuseUsage(stderr, fmt.Sprintf("supervisor %s takes exactly one APPROVAL_ID", verb), supervisorUsage)
	}
	approvalID := fset.Arg(0)
	decision := verb // "approve" and "reject" are the wire decisions
	fail := func(format string, args ...any) int {
		scrubbedPrintf(stderr, "%s: supervisor %s: %s\n", config.Program, verb, fmt.Sprintf(format, args...))
		return exitError
	}

	home, err := os.UserHomeDir()
	if err != nil {
		return fail("%v", err)
	}
	if id == "" {
		id = defaultSupervisorID()
	}
	if err := sendSupervisorDecision(home, id, approvalID, decision, note); err != nil {
		if errors.Is(err, fs.ErrNotExist) || isRefused(err) {
			return fail("no running supervisor %q (start it with `%s supervisor run --id %s`): %v", id, config.Program, id, err)
		}
		return fail("%v", err)
	}
	past := map[string]string{supervisorApproveVerb: "approved", supervisorRejectVerb: "rejected"}[verb]
	doc := supervisorDecideDocument{Schema: supervisorDecideSchema, Verb: verb, ApprovalID: approvalID, Decision: decision}
	emitTo(stdout, stderr, doc, term.ScrubTerminalText(past+" "+approvalID), asJSON)
	return exitOK
}

// sendSupervisorDecision dials supervisor id's attach socket, skips the
// snapshot, sends one approval frame and returns once the matching ack (nil)
// or error frame (its message) arrives. The whole exchange is bounded.
func sendSupervisorDecision(home, id, approvalID, decision, note string) error {
	conn, err := dialSupervisor(config.SupervisorAttachSocketPath(home, id), home)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	if err := conn.SetDeadline(time.Now().Add(supervisorDecideTimeout)); err != nil {
		return err
	}
	dec := json.NewDecoder(conn)
	for {
		var f supervisorrun.ServerFrame
		if err := dec.Decode(&f); err != nil {
			return decideReadError(err)
		}
		if f.Type == "snapshot" {
			break
		}
	}
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return err
	}
	reqID := hex.EncodeToString(raw[:])
	if err := json.NewEncoder(conn).Encode(supervisorrun.ClientFrame{
		Type: "approval", RequestID: reqID, ID: approvalID, Decision: decision, Note: note,
	}); err != nil {
		return err
	}
	for {
		var f supervisorrun.ServerFrame
		if err := dec.Decode(&f); err != nil {
			return decideReadError(err)
		}
		if f.RequestID != reqID {
			continue // events and replies to other requests
		}
		switch f.Type {
		case "ack":
			return nil
		case "error":
			return errors.New(strings.TrimSpace(f.Error))
		}
	}
}

func decideReadError(err error) error {
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return fmt.Errorf("timed out after %s waiting for the supervisor", supervisorDecideTimeout)
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return errors.New("the supervisor closed the connection before replying")
	}
	return err
}

// runSupervisorAnswer implements `supervisor answer --client CLIENT_ID
// [--run RUN] --question-id QID --answer TEXT`: it relays a human answer to a
// remote client's pending question through the Hub.
func runSupervisorAnswer(argv []string, opts options, stdout, stderr io.Writer) int {
	var clientID, run, qid, text string
	fset := newSubcommandFlags(supervisorSubcommand + " " + supervisorAnswerVerb)
	fset.StringVar(&clientID, "client", "", "Hub client id that asked the question")
	fset.StringVar(&run, "run", "", "run id that asked (default: the scheduler)")
	fset.StringVar(&qid, "question-id", "", "question to answer")
	fset.StringVar(&text, "answer", "", "answer text")
	if code, ok := parseNoPositional(fset, argv, supervisorUsage, stdout, stderr); !ok {
		return code
	}
	switch {
	case clientID == "":
		return refuseUsage(stderr, "supervisor answer needs --client", supervisorUsage)
	case qid == "":
		return refuseUsage(stderr, "supervisor answer needs --question-id", supervisorUsage)
	case text == "":
		return refuseUsage(stderr, "supervisor answer needs --answer", supervisorUsage)
	case len(text) > supervisorAnswerMaxBytes:
		return refuseUsage(stderr, fmt.Sprintf("supervisor answer: --answer is over %d bytes", supervisorAnswerMaxBytes), supervisorUsage)
	}
	runID, err := resolveAnswerRun(run)
	if err != nil {
		return refuseUsage(stderr, fmt.Sprintf("supervisor answer: %v", err), supervisorUsage)
	}
	fail := func(format string, args ...any) int {
		scrubbedPrintf(stderr, "%s: supervisor answer: %s\n", config.Program, fmt.Sprintf(format, args...))
		return exitError
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fail("%v", err)
	}
	server, err := config.LoadServer(home)
	if err != nil {
		return fail("%v", err)
	}
	hub, err := newHubAPIClientFor(server, isSupervisorRuntime(), "", nil, stderr)
	if err != nil {
		return fail("%v", err)
	}
	if hub == nil {
		return fail("[server] is not enabled; a remote answer needs the Hub")
	}
	ctx, cancel := context.WithTimeout(context.Background(), supervisorDecideTimeout)
	defer cancel()
	if err := hub.AnswerQuestion(ctx, clientID, runID, qid, text); err != nil {
		return fail("%v", err)
	}
	scrubbedPrintf(stdout, "answered %s/%s\n", runID, qid)
	return exitOK
}
