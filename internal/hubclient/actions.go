package hubclient

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/webview"
	"github.com/tehomio/lotan/internal/worker"
)

// maxAnswerBytes bounds an answer's text, as the hub does.
const maxAnswerBytes = 16 * 1024

// requestedByHub is the research.requested requested_by value. It stays
// "web": it names the dashboard surface, which the hub took over.
const requestedByHub = "web"

var beadIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Actions are the hub's journal writes and tracker reads for one repository.
type Actions struct {
	Store  *store.Store
	Beads  beads.Client
	Config config.Config
	Clock  func() time.Time

	mu sync.Mutex // serialises check-then-write within this process
}

// replyError is a refusal carrying its hub error code.
type replyError struct {
	code hubpb.ErrorCode
	msg  string
}

func (e *replyError) Error() string { return e.msg }

func refuse(code hubpb.ErrorCode, format string, args ...any) error {
	return &replyError{code: code, msg: fmt.Sprintf(format, args...)}
}

// errorReply maps err to a ReplyError: a *replyError keeps its code, anything
// else is INTERNAL.
func errorReply(err error) *hubpb.Reply {
	code := hubpb.ErrorCode_ERROR_CODE_INTERNAL
	var re *replyError
	if errors.As(err, &re) {
		code = re.code
	}
	return &hubpb.Reply{Result: &hubpb.Reply_Error{Error: &hubpb.ReplyError{Code: code, Message: err.Error()}}}
}

// registeredFleet resolves the same one fleet as status. The registry is
// still keyed by the domains older binaries wrote; Scan returns domain order.
func registeredFleet(cfg config.Config) *fleets.Registration {
	if _, ok := cfg.SingleFleet(); !ok {
		return nil
	}
	regs, _ := fleets.Scan(cfg.StateDir)
	if len(regs) == 0 {
		return nil
	}
	return &regs[0]
}

// Answer records a human answer to a pending question, exactly as
// `shachar answer` does. Refusals write nothing.
func (a *Actions) Answer(run, questionID, text string) error {
	if !config.ValidRunID(run) {
		return refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "invalid run id")
	}
	if text == "" || len(text) > maxAnswerBytes {
		return refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "answer text must be 1 byte to 16 KiB")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	board, err := a.Store.LoadBoard()
	if err != nil {
		return err
	}
	if _, known := board.Runs[run]; run != config.SchedulerRunID && !known {
		return refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "unknown run")
	}
	pending := slices.ContainsFunc(board.PendingQuestions(), func(pq model.PendingQuestion) bool {
		return pq.RunID == run && pq.Question.ID == questionID
	})
	if !pending {
		return refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "question is not pending")
	}
	return worker.Answer(a.Store.JournalPath(run), run, questionID, text, events.ActorHuman, a.Clock)
}

// RequestResearch records a research request for bead after re-checking its
// eligibility (selection.ResearchVeto through webview.ResearchEligibility)
// against a fresh tracker read.
func (a *Actions) RequestResearch(bead string) error {
	if !config.ValidRunID(bead) || !beadIDPattern.MatchString(bead) {
		return refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "invalid bead id")
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	record, err := a.Beads.Show(bead)
	if err != nil {
		return refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "tracker unavailable: %v", err)
	}
	if record.ID == "" {
		return refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "tracker unavailable: bd show returned no id")
	}
	goals, err := a.Beads.ResearchGoals()
	if err != nil {
		return refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "tracker unavailable: %v", err)
	}
	board, err := a.Store.LoadBoard()
	if err != nil {
		return err
	}
	reg := registeredFleet(a.Config)
	eligibility := webview.NewResearchEligibility(board, goals, a.Config.Selection, reg)
	c := selection.ParseBead(record)
	if reason := eligibility.Refusal(c); reason != "" {
		return refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "research refused: %s", reason)
	}
	owner := selection.ResearchOwner(c, a.Config.Selection, []string{reg.Domain})
	// Legacy ownership may still expect a domain label. Record the actual
	// enrolled fleet when that lookup cannot assign an otherwise eligible bead.
	if owner == "" {
		owner = reg.Domain
	}
	_, err = a.Store.Record(config.SchedulerRunID, events.ResearchRequested, map[string]any{
		events.ResearchBeadKey:        c.BeadID,
		events.ResearchTitleKey:       c.Title,
		events.ResearchDomainKey:      owner,
		events.ResearchRequestedByKey: requestedByHub,
	}, events.ActorHuman)
	return err
}

// BacklogSearch matches query (case-insensitive, every word) against the
// unfinished beads' id, title and labels, in tracker order, up to limit. With
// epicsOnly set only top-level non-molecule epics are considered.
func (a *Actions) BacklogSearch(query string, limit int, epicsOnly bool) (*hubpb.BacklogSearchResult, error) {
	records, err := a.Beads.Unfinished()
	if err != nil {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "tracker unavailable: %v", err)
	}
	if limit <= 0 {
		limit = 50
	}
	words := strings.Fields(strings.ToLower(query))
	out := &hubpb.BacklogSearchResult{Beads: []*hubpb.BacklogBead{}}
	for _, r := range records {
		if epicsOnly && !topLevelEpic(r) {
			continue
		}
		hay := strings.ToLower(r.ID + " " + r.Title + " " + strings.Join(r.Labels, " "))
		if !allWords(hay, words) {
			continue
		}
		if len(out.Beads) == limit {
			out.Truncated = true
			break
		}
		b := &hubpb.BacklogBead{
			Id: r.ID, Title: r.Title, Status: r.Status, Type: r.IssueType,
			Labels: append([]string{}, r.Labels...), ClosedAt: r.ClosedAt,
		}
		if r.Priority != nil {
			b.Priority = int32(*r.Priority) //nolint:gosec // bd priorities are 0-4
		}
		out.Beads = append(out.Beads, b)
	}
	return out, nil
}

// topLevelEpic reports whether r is an epic with no parent (neither the
// parent field nor a parent-child dependency) that is not part of a molecule.
func topLevelEpic(r beads.Record) bool {
	if r.IssueType != "epic" || r.Parent != "" || selection.IsMolecule(selection.ParseBead(r)) {
		return false
	}
	for _, d := range r.Dependencies {
		if d.Type == "parent-child" || d.DependencyType == "parent-child" {
			return false
		}
	}
	return true
}

func allWords(hay string, words []string) bool {
	for _, w := range words {
		if !strings.Contains(hay, w) {
			return false
		}
	}
	return true
}
