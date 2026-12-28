package hubclient

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/hcrpc"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/webview"
	"github.com/tehomio/lotan/internal/worker"
)

// maxAnswerBytes bounds an answer's text, as the hub does.
const maxAnswerBytes = 16 * 1024

// requestedByHub is the research.requested requested_by value. It stays
// "web": it names the dashboard surface, which the hub took over.
const requestedByHub = "web"

// maxActionReasonBytes bounds the reason of ClearExhausted, DrainAdd and
// KillPane, as the hub does.
const maxActionReasonBytes = 256

// actorSupervisor is the journal actor and drain set_by of a deterministic
// supervisor action relayed through the hub.
const actorSupervisor = "supervisor"

// drainRefusalLabels are the labels (matched as selection.LabelTokens, like
// the scheduler's guardrail) that keep a bead out of a relayed DrainAdd.
var drainRefusalLabels = []string{selection.NeedsSpecLabel, "needs-human"}

var beadIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// Actions are the hub's journal writes and tracker reads for one repository.
type Actions struct {
	Store  *store.Store
	Beads  beads.Client
	Config config.Config
	Clock  func() time.Time
	// ScreenReader returns a pane's screen text; nil (or an empty or failed
	// read) leaves that pane's digest empty. PaneDigest hashes the text and
	// drops it at once: raw screen text never leaves this process.
	ScreenReader func(ctx context.Context, paneID string) (string, error)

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

// ErrorCodeOf returns the hub error code an Actions refusal carries; ok is
// false for an error that is not a coded refusal (a plain failure is INTERNAL
// on the wire).
func ErrorCodeOf(err error) (code hubpb.ErrorCode, ok bool) {
	var re *replyError
	if errors.As(err, &re) {
		return re.code, true
	}
	return hubpb.ErrorCode_ERROR_CODE_INTERNAL, false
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
// `shachar answer` does, naming who answered (actor and role, set by the hub).
// Roles are enforced in three tiers:
//   - admin or empty (events.AdminAnswerRole): allowed on any question without
//     a tracker read;
//   - supervisor (events.SupervisorAnswerRole): refused on admin-only questions,
//     allowed on routine questions without a tracker read (never approves a
//     deploy);
//   - any other role (operator, viewer, unknown): refused on admin-only
//     questions and on any question from a run working a deploy bead, with the
//     tracker lookup failing closed.
//
// Refusals write nothing.
func (a *Actions) Answer(run, questionID, text, actor, role string) error {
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
	pending := board.PendingQuestions()
	i := slices.IndexFunc(pending, func(pq model.PendingQuestion) bool {
		return pq.RunID == run && pq.Question.ID == questionID
	})
	if i < 0 {
		return refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "question is not pending")
	}
	admin := events.AdminAnswerRole(role)
	supervisor := events.SupervisorAnswerRole(role)
	if !admin && pending[i].Question.AdminOnly {
		return refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "answering an admin-only question needs an admin")
	}
	if !admin && !supervisor && run != config.SchedulerRunID {
		if err := a.refuseDeployAnswer(board.Runs[run].BeadID); err != nil {
			return err
		}
	}
	return worker.AnswerBy(a.Store.JournalPath(run), run, questionID, text, events.ActorHuman, actor, role, a.Clock)
}

// refuseDeployAnswer refuses a non-admin answer when bead is a deploy bead,
// and UNAVAILABLE when the tracker cannot say. The caller holds a.mu.
func (a *Actions) refuseDeployAnswer(bead string) error {
	if a.Beads == nil {
		return refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "tracker unavailable")
	}
	record, err := a.Beads.Show(bead)
	if err != nil {
		return refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "tracker unavailable: %v", err)
	}
	if record.ID == "" {
		return refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "tracker unavailable: bd show returned no id")
	}
	if selection.IsDeployBead(selection.ParseBead(record)) {
		return refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "answering a deploy run's question needs an admin")
	}
	return nil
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

// checkReason bounds an action's audit reason.
func checkReason(reason string) error {
	if len(reason) > maxActionReasonBytes {
		return refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "reason over %d bytes", maxActionReasonBytes)
	}
	return nil
}

// ClearExhausted clears an exhausted run's marker, as `lotan exhausted
// --clear` does, with actor supervisor. A run that is unknown, no longer live
// or not exhausted is refused and nothing is written.
func (a *Actions) ClearExhausted(run, reason string) error {
	if !config.ValidRunID(run) {
		return refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "invalid run id")
	}
	if err := checkReason(reason); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	board, err := a.Store.LoadBoard()
	if err != nil {
		return err
	}
	state, known := board.Runs[run]
	if !known {
		return refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "unknown run")
	}
	if !state.Active() || !state.Exhausted {
		return refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "run is not exhausted")
	}
	return worker.ReportResumed(a.Store.JournalPath(run), run, reason, actorSupervisor, a.Clock)
}

// DrainAdd admits bead to the drain list, as `lotan drain add` does, after
// re-reading it fresh from the tracker: a bead labelled needs-spec or
// needs-human, or carrying a [guardrails] never_unattended label, is refused
// and nothing is written.
func (a *Actions) DrainAdd(bead, reason string) error {
	if !config.ValidRunID(bead) || !beadIDPattern.MatchString(bead) {
		return refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "invalid bead id")
	}
	if err := checkReason(reason); err != nil {
		return err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	record, err := a.Beads.Show(bead)
	if err != nil {
		return refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "tracker unavailable: %v", err)
	}
	if record.ID == "" {
		return refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "unknown bead")
	}
	if why := a.drainRefusal(record); why != "" {
		return refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "drain refused: %s", why)
	}
	_, err = drains.Add(a.Store, a.Beads, a.Config, drains.AddRequest{ID: record.ID, Note: reason, SetBy: actorSupervisor})
	switch {
	case err == nil:
		return nil
	case errors.Is(err, drains.ErrAlreadyDrained), errors.Is(err, drains.ErrUnderActiveDrain),
		errors.Is(err, drains.ErrClosed), errors.Is(err, drains.ErrBeadNeedsDrainsMode):
		return refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "drain refused: %v", err)
	}
	return err
}

// drainRefusal is why record may not be drained unattended, or "".
func (a *Actions) drainRefusal(record beads.Record) string {
	if bad := selection.ControlBearingLabels(record.Labels); len(bad) > 0 {
		return "a label carries a control character"
	}
	forbidden := append([]string(nil), drainRefusalLabels...)
	for _, item := range a.Config.Guardrails.NeverUnattended {
		forbidden = append(forbidden, strings.ToLower(item))
	}
	for _, label := range record.Labels {
		for token := range selection.LabelTokens(label) {
			if slices.Contains(forbidden, token) {
				return fmt.Sprintf("bead carries %q", token)
			}
		}
	}
	return ""
}

// KillPane kills the worker pane an active run owns through hc. It never
// kills any other terminal: the run must be live and hold a pane, paneID (when
// set) must be that pane, and the terminal must still be a fleet worker.
func (a *Actions) KillPane(ctx context.Context, hc *hcrpc.Client, run, paneID, reason string) error {
	if !config.ValidRunID(run) {
		return refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "invalid run id")
	}
	if err := checkReason(reason); err != nil {
		return err
	}
	if hc == nil {
		return errNoHC
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	board, err := a.Store.LoadBoard()
	if err != nil {
		return err
	}
	state, known := board.Runs[run]
	if !known {
		return refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "unknown run")
	}
	if !state.Active() || state.PaneID == nil || *state.PaneID == "" {
		return refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "run holds no pane")
	}
	owned := *state.PaneID
	if paneID != "" && paneID != owned {
		return refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "pane is not owned by run %s", run)
	}
	list, err := hc.List(ctx)
	if err != nil {
		return hcErr(err)
	}
	i := slices.IndexFunc(list.Terminals, func(t hcrpc.Terminal) bool { return t.Address == owned })
	if i < 0 {
		return refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "pane %s is gone", owned)
	}
	if t := list.Terminals[i]; t.Fleet() == "" || t.Bead() == "" {
		return refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "pane %s is not a fleet worker", owned)
	}
	return hcErr(hc.Kill(ctx, owned))
}

// paneReadTimeout bounds one pane's screen read in PaneDigest.
const paneReadTimeout = 2 * time.Second

// PaneDigest returns, ordered by run id, one entry per active run (only the
// runs in runIDs when it is non-empty): the pane it owns, a lowercase hex
// SHA-256 progress digest and whether the run has a pending question.
//
// A lost run, or one without a pane, has an empty digest; its entry still
// reports a pending question. Otherwise a run whose
// <RunDir>/worker-heartbeat.json is an ACP worker's heartbeat for the run's
// spawn token, with a state digest, digests that state digest and its screen
// is not read (a headless pane has no screen). Otherwise the digest hashes
// the pane's screen; a screen that is empty or unreadable gives an empty
// digest. Panes are read concurrently, each bounded by paneReadTimeout.
func (a *Actions) PaneDigest(ctx context.Context, runIDs []string) (*hubpb.PaneDigestResponse, error) {
	board, err := a.Store.LoadBoard()
	if err != nil {
		return nil, err
	}
	asking := map[string]bool{}
	for _, pq := range board.PendingQuestions() {
		asking[pq.RunID] = true
	}
	runs := board.Active()
	slices.SortFunc(runs, func(x, y model.RunState) int { return strings.Compare(x.RunID, y.RunID) })
	out := &hubpb.PaneDigestResponse{}
	var wg sync.WaitGroup
	for _, run := range runs {
		if len(runIDs) > 0 && !slices.Contains(runIDs, run.RunID) {
			continue
		}
		d := &hubpb.PaneScreenDigest{RunId: run.RunID, PendingQuestion: asking[run.RunID]}
		out.Panes = append(out.Panes, d)
		if run.PaneID != nil {
			d.PaneId = *run.PaneID
		}
		if run.Lost || d.PaneId == "" {
			continue
		}
		if digest, ok := a.heartbeatDigest(run); ok {
			d.Sha256 = digest
			continue
		}
		if a.ScreenReader == nil {
			continue
		}
		wg.Go(func() { d.Sha256 = a.screenDigest(ctx, d.PaneId) })
	}
	wg.Wait()
	return out, nil
}

// heartbeatDigest returns the lowercase hex SHA-256 of the state digest in
// run's ACP worker heartbeat; ok is false when there is no heartbeat, it
// does not parse, it names another spawn or its state digest is empty.
func (a *Actions) heartbeatDigest(run model.RunState) (string, bool) {
	if !config.ValidRunID(run.RunID) {
		return "", false
	}
	hb, err := worker.ReadACPHeartbeat(a.Config.RunDir(run.RunID))
	if err != nil || hb.Spawn != run.SpawnToken || hb.StateDigest == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(hb.StateDigest))
	return hex.EncodeToString(sum[:]), true
}

// screenDigest reads paneID's screen and returns its lowercase hex SHA-256,
// or "" when the screen is empty or unreadable. The text is not kept.
func (a *Actions) screenDigest(ctx context.Context, paneID string) string {
	ctx, cancel := context.WithTimeout(ctx, paneReadTimeout)
	defer cancel()
	screen, err := a.ScreenReader(ctx, paneID)
	if err != nil || screen == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(screen))
	return hex.EncodeToString(sum[:])
}

// gitTimeoutReset bounds one git call made by ResetBranch.
const gitTimeoutReset = 5 * time.Second

// ResetBranch hard-resets the local branch to baseRef and returns the commit
// it then points at. It refuses, changing nothing, the default branch (main,
// master, [worktree] base_ref's branch and the branch the remote's HEAD names)
// and a branch whose checked-out worktree has uncommitted changes. A branch
// no worktree has checked out is moved with update-ref, so nothing in a
// working tree is touched.
func (a *Actions) ResetBranch(ctx context.Context, branch, baseRef, reason string) (*hubpb.ResetBranchResult, error) {
	if err := checkReason(reason); err != nil {
		return nil, err
	}
	repo := a.Config.RepoRoot
	if branch == "" || strings.HasPrefix(branch, "-") || branch == "HEAD" ||
		baseRef == "" || strings.HasPrefix(baseRef, "-") {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "a branch and a base ref are required")
	}
	// Not --branch: that form expands "@{-N}" to a branch name.
	ref := "refs/heads/" + branch
	if _, err := gitRun(ctx, repo, "check-ref-format", ref); err != nil {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_INVALID, "invalid branch name")
	}
	if slices.ContainsFunc(a.defaultBranches(ctx, repo), func(d string) bool { return strings.EqualFold(d, branch) }) {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "branch %s is the default branch and is never reset", branch)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	// On a case-insensitive filesystem a lookup of "Main" can resolve the ref
	// "main"; only the exact ref name is this branch.
	listed, err := gitRun(ctx, repo, "for-each-ref", "--format=%(refname) %(objectname)", ref)
	old := ""
	for line := range strings.SplitSeq(listed, "\n") {
		if name, sha, ok := strings.Cut(line, " "); ok && name == ref {
			old = sha
		}
	}
	if err != nil || old == "" {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "branch %s does not exist", branch)
	}
	sha, err := gitRun(ctx, repo, "rev-parse", "--verify", "--quiet", baseRef+"^{commit}")
	if err != nil {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "base ref %s does not resolve to a commit", baseRef)
	}
	wt, err := a.checkedOutAt(ctx, repo, ref)
	if err != nil {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "could not list the worktrees of %s", branch)
	}
	if wt != "" {
		if dirty, err := gitRun(ctx, wt, "status", "--porcelain"); err != nil {
			return nil, refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "could not inspect the worktree of %s", branch)
		} else if dirty != "" {
			return nil, refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "the worktree of %s has uncommitted changes", branch)
		}
		if _, err := gitRun(ctx, wt, "reset", "--hard", "--quiet", sha); err != nil {
			return nil, refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "could not reset %s: %v", branch, err)
		}
	} else if _, err := gitRun(ctx, repo, "update-ref", "-m", "lotan: reset branch", ref, sha, old); err != nil {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "could not reset %s: %v", branch, err)
	}
	return &hubpb.ResetBranchResult{Reset_: true, HeadSha: sha}, nil
}

// defaultBranches is every branch name ResetBranch treats as the protected
// default: main and master, the [worktree] base_ref's branch and the branch
// the remote's HEAD names (when git knows it).
func (a *Actions) defaultBranches(ctx context.Context, repo string) []string {
	names := []string{"main", "master"}
	base := a.Config.Worktree.BaseRef
	if remote, rest, ok := strings.Cut(base, "/"); ok && rest != "" {
		names = append(names, rest)
		if head, err := gitRun(ctx, repo, "symbolic-ref", "--quiet", "--short", "refs/remotes/"+remote+"/HEAD"); err == nil {
			names = append(names, strings.TrimPrefix(head, remote+"/"))
		}
	} else if base != "" {
		names = append(names, base)
	}
	if head, err := gitRun(ctx, repo, "symbolic-ref", "--quiet", "--short", "refs/remotes/origin/HEAD"); err == nil {
		names = append(names, strings.TrimPrefix(head, "origin/"))
	}
	return names
}

// checkedOutAt is the worktree that has ref checked out, or "". A failed
// listing is an error: the caller must not assume no worktree holds ref.
func (a *Actions) checkedOutAt(ctx context.Context, repo, ref string) (string, error) {
	out, err := gitRun(ctx, repo, "worktree", "list", "--porcelain")
	if err != nil {
		return "", err
	}
	path := ""
	for line := range strings.SplitSeq(out, "\n") {
		switch {
		case strings.HasPrefix(line, "worktree "):
			path = filepath.Clean(strings.TrimPrefix(line, "worktree "))
		case line == "branch "+ref:
			return path, nil
		}
	}
	return "", nil
}

// gitRun runs one git subcommand in dir and returns its trimmed stdout.
func gitRun(ctx context.Context, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeoutReset)
	defer cancel()
	out, err := exec.CommandContext(ctx, "git", append([]string{"-C", dir}, args...)...).Output() //nolint:gosec // fixed git subcommands; refs are validated above
	return strings.TrimSpace(string(out)), err
}

const (
	// paneTailDefaultLines, paneTailMaxLines and maxPaneTailBytes bound a
	// PaneTail: its default and largest line counts and its text size.
	paneTailDefaultLines = 120
	paneTailMaxLines     = 500
	maxPaneTailBytes     = 32 * 1024

	// runEventsDefaultLimit, runEventsMaxLimit and maxRunEventsBytes bound a
	// RunEvents: its default and largest event counts and its serialized size.
	runEventsDefaultLimit = 50
	runEventsMaxLimit     = 200
	maxRunEventsBytes     = 64 * 1024
)

// clampDefault is n, or def when n is not positive, held to 1..hi.
func clampDefault(n, def, hi int) int {
	if n <= 0 {
		n = def
	}
	return min(n, hi)
}

// PaneTail returns the last lines lines (0 means 120, clamped to 1..500) of
// the screen of the pane an active run owns, secret-redacted and
// terminal-scrubbed, capped at 32 KiB (the newest bytes are kept) with
// Truncated set when anything was cut. An invalid or unknown run is NOT_FOUND,
// a run that is not live or holds no pane is REFUSED, and a missing screen
// reader or a failed or slow read is UNAVAILABLE.
func (a *Actions) PaneTail(ctx context.Context, runID string, lines int) (*hubpb.PaneTailResponse, error) {
	if !config.ValidRunID(runID) {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "invalid run id")
	}
	board, err := a.Store.LoadBoard()
	if err != nil {
		return nil, err
	}
	state, known := board.Runs[runID]
	if !known {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "unknown run")
	}
	if !state.Active() || state.PaneID == nil || *state.PaneID == "" {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_REFUSED, "run holds no pane")
	}
	paneID := *state.PaneID
	if a.ScreenReader == nil {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "no screen reader is configured")
	}
	readCtx, cancel := context.WithTimeout(ctx, paneReadTimeout)
	defer cancel()
	screen, err := a.ScreenReader(readCtx, paneID)
	if err != nil {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_UNAVAILABLE, "pane %s is unreadable: %v", paneID, err)
	}
	// Redact the whole screen before tailing it: a PEM block whose header
	// falls above the tail must not leak its body.
	// Raw multiplexer output may hold invalid UTF-8, which a proto3 string
	// field refuses to marshal; replace it before tailing.
	text := strings.ToValidUTF8(term.ScrubTerminalText(redact.Secrets(screen)), "\uFFFD")
	text, truncated := tailLines(text, clampDefault(lines, paneTailDefaultLines, paneTailMaxLines))
	if len(text) > maxPaneTailBytes {
		text, truncated = tailBytes(text, maxPaneTailBytes), true
	}
	return &hubpb.PaneTailResponse{RunId: runID, PaneId: paneID, Text: text, Truncated: truncated}, nil
}

// tailLines keeps the last n lines of text (trailing newlines are screen
// padding and dropped) and reports whether earlier lines were cut.
func tailLines(text string, n int) (string, bool) {
	text = strings.TrimRight(text, "\n")
	all := strings.Split(text, "\n")
	if len(all) <= n {
		return text, false
	}
	return strings.Join(all[len(all)-n:], "\n"), true
}

// tailBytes keeps the last at most max bytes of text, starting on a rune
// boundary.
func tailBytes(text string, max int) string {
	start := len(text) - max
	for start < len(text) && !utf8.RuneStart(text[start]) {
		start++
	}
	return text[start:]
}

// RunEvents returns the last limit journal events (0 means 50, clamped to
// 1..200) of a run, oldest first, with Actor, Event and Data secret-redacted.
// The oldest events past 64 KiB of serialized payload are dropped and
// Truncated is set. An invalid run or one with no journal is NOT_FOUND.
func (a *Actions) RunEvents(runID string, limit int) (*hubpb.RunEventsResponse, error) {
	if !config.ValidRunID(runID) {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "invalid run id")
	}
	path := a.Store.JournalPath(runID)
	// journal.Read answers (nil, nil) for a missing file, so look first.
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return nil, refuse(hubpb.ErrorCode_ERROR_CODE_NOT_FOUND, "unknown run")
	} else if err != nil {
		return nil, err
	}
	all, err := journal.Read(path)
	if err != nil {
		return nil, err
	}
	all = all[max(0, len(all)-clampDefault(limit, runEventsDefaultLimit, runEventsMaxLimit)):]
	views := make([]*hubpb.RunEventView, 0, len(all))
	for _, e := range all {
		data, err := json.Marshal(redact.Value(e.Data))
		if err != nil {
			return nil, err
		}
		views = append(views, &hubpb.RunEventView{
			Seq: int32(min(e.Seq, math.MaxInt32)), Ts: validUTF8(e.TS), Actor: validUTF8(redact.Secrets(e.Actor)),
			Event: validUTF8(redact.Secrets(e.Event)), DataJson: validUTF8(string(data)),
		})
	}
	// Newest events are kept: walk back until the payload is full.
	out := &hubpb.RunEventsResponse{RunId: runID, Events: views}
	size := proto.Size(&hubpb.RunEventsResponse{RunId: runID, Truncated: true})
	for i := len(views) - 1; i >= 0; i-- {
		size += proto.Size(views[i]) + runEventFraming
		if size > maxRunEventsBytes {
			out.Events, out.Truncated = views[i+1:], true
			break
		}
	}
	return out, nil
}

// validUTF8 replaces invalid UTF-8 in s, which a proto3 string field refuses.
func validUTF8(s string) string { return strings.ToValidUTF8(s, "\uFFFD") }

// runEventFraming is the most a repeated RunEventsResponse.events entry adds
// to its message's size: a one-byte tag and a length varint of up to 3 bytes.
const runEventFraming = 4
