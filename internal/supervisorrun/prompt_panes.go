package supervisorrun

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

const (
	// PromptReconcileInterval is the cadence of the prompt-pane reconciler.
	PromptReconcileInterval = 15 * time.Second
	// MaxPromptSpawns caps the launches of one item's prompt pane, failed
	// launches included; after that the item is given up until it resolves.
	MaxPromptSpawns = 3
	// MaxAutoAnswersPerRunRule caps deterministic auto-answers per
	// (repo, run, rule) per supervisor process so a worker re-asking under new
	// QuestionIDs is escalated to an operator instead of looping. The counter is
	// held in memory and resets on supervisor process restart.
	MaxAutoAnswersPerRunRule = 2

	promptKindQuestion = "question"
	promptKindApproval = "approval"
)

// ErrPromptListUnsupported is returned by a PromptLauncher whose multiplexer
// cannot list prompt panes by key; the reconciler then relies on its state
// file alone.
var ErrPromptListUnsupported = errors.New("supervisor prompt panes cannot be listed on this multiplexer")

// PartialPendingQuestionsError is returned alongside the readable questions
// when some repositories or Hub clients could not be read. UnreadableRepoIDs
// names the RepoID prefixes whose tracked prompt records and escalations must
// not be dropped or closed on this pass.
type PartialPendingQuestionsError struct {
	UnreadableRepoIDs []string
	Err               error
}

// Error implements error.
func (e *PartialPendingQuestionsError) Error() string {
	if e == nil {
		return ""
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return "pending questions partially unavailable"
}

// Unwrap returns the underlying read error.
func (e *PartialPendingQuestionsError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// PendingQuestion is one unanswered `lotan ask` question in the supervisor's
// scope. RepoRoot set means a local repo; otherwise ClientID names the Hub
// client the question is answered through. BeadID is the asking run's bead,
// "" when unknown.
type PendingQuestion struct {
	RepoID, RepoName, RepoRoot, ClientID, RunID, BeadID, QuestionID, Question, AskedBy string
	Options                                                                            []string
	// AdminOnly marks a question that only an admin may answer; the supervisor
	// cannot answer or relay it.
	AdminOnly bool
	// EscalationReason is the supervisor LLM's brief reason for handing the
	// question to the operator, when set by `supervisor question escalate --reason`.
	EscalationReason string
}

// PendingQuestionSource lists the pending questions. An error means the set
// is unknown, and the reconciler keeps the question panes it has.
type PendingQuestionSource interface {
	PendingQuestions(ctx context.Context) ([]PendingQuestion, error)
}

// QuestionAnswerer submits a deterministic supervisor answer to a pending
// worker question before LLM triage or operator escalation.
type QuestionAnswerer interface {
	AnswerQuestion(ctx context.Context, q PendingQuestion, answer string) error
}

// PromptLaunch is one prompt pane to open. Argv is a short single line that
// names PromptFile, the private file holding the full prompt.
type PromptLaunch struct {
	Key, Name  string
	Argv       []string
	Cwd        string
	PromptFile string
}

// PromptLauncher opens and closes prompt panes on a multiplexer.
type PromptLauncher interface {
	Launch(ctx context.Context, p PromptLaunch) (paneID string, err error)
	// Live reports whether the pane still runs; a gone or finished pane is
	// (false, nil).
	Live(ctx context.Context, paneID string) (bool, error)
	// Close removes the pane, live or finished; a gone pane is success.
	Close(ctx context.Context, paneID string) error
	// List maps each prompt pane's key to its pane id, finished panes
	// included, or returns ErrPromptListUnsupported.
	List(ctx context.Context) (map[string]string, error)
}

// PromptConfig wires the interactive prompt panes into the Runner.
type PromptConfig struct {
	// Launcher opens the panes. Nil (a headless host) opens none: approvals
	// get no prompt, and a question the triage hands to the operator becomes
	// a needs_decision escalation instead of a pane.
	Launcher PromptLauncher
	// Questions lists the pending questions; nil means approvals only.
	Questions PendingQuestionSource
	// Answerer, when set, answers safe repeating mechanical worker questions
	// deterministically (via supervisorflows.MatchMechanicalQuestion) before
	// waking the supervisor LLM or opening an operator prompt pane.
	Answerer QuestionAnswerer
	// Harness names the supervisor harness ("agy" or "pi") used to pick the
	// interactive question tool when Command[0] does not name pi or agy
	// explicitly; NewRunner defaults it from Runtime.Harness.
	Harness string
	// Command is the agent argv before the instruction; default
	// config.DefaultSupervisorRuntime().PromptCommand().
	Command []string
	// Program is the CLI name used in the instructions; default
	// config.Program.
	Program string
	// Cwd is the working directory of the panes.
	Cwd string
	// TriageTimeout bounds the supervisor LLM's first-line triage of a new
	// question, from the delivery of its triage wake, before its pane opens
	// (question_triage.go); 0 takes [supervisor.runtime]
	// question_triage_timeout_seconds (DefaultQuestionTriageTimeout when that
	// is 0), and a negative value turns triage off so every question opens
	// its pane at once.
	TriageTimeout time.Duration
}

// PromptPaneRecord tracks the prompt pane of one pending item in the state
// file, so a restart neither loses nor duplicates it.
type PromptPaneRecord struct {
	Key string `json:"key"`
	// PaneID is "" after a failed launch or once given up.
	PaneID string `json:"pane_id"`
	// Kind is "question" or "approval".
	Kind       string    `json:"kind"`
	LaunchedAt time.Time `json:"launched_at"`
	// Spawns counts launches, failed ones included.
	Spawns int  `json:"spawns"`
	GaveUp bool `json:"gave_up,omitempty"`
	// QuestionID is the question's id (questions only), so
	// `supervisor question escalate` can find the record.
	QuestionID string `json:"question_id,omitempty"`
	// TriageStartedAt is when the supervisor LLM was first asked to triage
	// the question; zero when the pane opened without triage. A question
	// record with no launch yet (Spawns == 0) is in triage.
	TriageStartedAt time.Time `json:"triage_started_at,omitempty"`
	// Escalated is set by `supervisor question escalate`: the supervisor
	// hands the question to the operator, so its pane opens now.
	Escalated bool `json:"escalated,omitempty"`
	// EscalationReason is the optional reason passed to
	// `supervisor question escalate --reason`, shown in the operator prompt pane.
	EscalationReason string `json:"escalation_reason,omitempty"`
	// TriageDeliveredAt is when the triage wake reached the LLM; zero while
	// queued. TriageDeadlineAt is when the triage fails open: the queue
	// backstop until delivery, then the delivery-anchored SLA; zero on a
	// record written before it existed. TriageExtended records the one
	// ExtendTriage.
	TriageDeliveredAt time.Time `json:"triage_delivered_at,omitempty"`
	TriageDeadlineAt  time.Time `json:"triage_deadline_at,omitempty"`
	TriageExtended    bool      `json:"triage_extended,omitempty"`
	// EscalationID is the needs_decision escalation a headless runner (no
	// launcher) opened for the question in place of a pane; it is resolved
	// with the question.
	EscalationID string `json:"escalation_id,omitempty"`
	// AdminOnly records that the tracked question may only be answered by an
	// admin, not relayed through the supervisor or its escalation card.
	AdminOnly bool `json:"admin_only,omitempty"`
}

// QuestionPromptKey is the prompt key of a question.
func QuestionPromptKey(repoID, runID, questionID string) string {
	return "question:" + repoID + ":" + runID + ":" + questionID
}

// ApprovalPromptKey is the prompt key of an approval card.
func ApprovalPromptKey(id string) string {
	return "approval:" + id
}

// promptItem is one pending item that should have a prompt pane.
type promptItem struct {
	kind string
	name string
	q    *PendingQuestion
	a    *ApprovalRecord
}

// promptsActive reports whether the prompt reconciler has work: it has a
// launcher, or it triages or auto-answers questions headless.
func (r *Runner) promptsActive() bool {
	pc := r.cfg.Prompts
	return pc.Launcher != nil || (pc.Questions != nil && (pc.triageTimeout() > 0 || pc.Answerer != nil))
}

// reconcilePrompts runs one bounded prompt-pane pass; it is a no-op while
// promptsActive is false.
func (r *Runner) reconcilePrompts(ctx context.Context) {
	if !r.promptsActive() {
		return
	}
	r.pass(ctx, r.promptPass)
}

// promptPass converges the prompt panes on the pending items: it adopts
// listed panes, closes the panes of resolved items, launches or relaunches
// panes for pending ones (at most MaxPromptSpawns times each) and sweeps stray
// prompt files. Every record change is persisted right after its pane call.
func (r *Runner) promptPass(ctx context.Context) {
	pc := r.cfg.Prompts
	st, err := r.cfg.Store.Load()
	if err != nil {
		r.cfg.Logf("prompt panes: runtime state load failed: %v", err)
		return
	}
	headless := pc.Launcher == nil
	desired := map[string]promptItem{}
	for i := range st.PendingApprovals {
		if headless {
			break // an approval is the Hub card's; there is no pane to open
		}
		a := st.PendingApprovals[i]
		desired[ApprovalPromptKey(a.ID)] = promptItem{kind: promptKindApproval, name: "lotan approval " + a.ID, a: &a}
	}
	questionsKnown := true
	var (
		qs              []PendingQuestion
		unreadableRepos map[string]bool
	)
	if pc.Questions != nil {
		qs, err = pc.Questions.PendingQuestions(ctx)
		if err != nil {
			var partial *PartialPendingQuestionsError
			if errors.As(err, &partial) && len(partial.UnreadableRepoIDs) > 0 {
				unreadableRepos = make(map[string]bool, len(partial.UnreadableRepoIDs))
				for _, repoID := range partial.UnreadableRepoIDs {
					if repoID != "" {
						unreadableRepos[repoID] = true
					}
				}
			} else {
				questionsKnown = false
			}
			if !r.promptQuestionsErrLogged {
				r.promptQuestionsErrLogged = true
				r.cfg.Logf("prompt panes: pending questions unavailable, keeping question panes: %s", scrubbedHarnessError(err.Error()))
			}
		} else {
			r.promptQuestionsErrLogged = false
		}
		for i := range qs {
			q := qs[i]
			desired[QuestionPromptKey(q.RepoID, q.RunID, q.QuestionID)] = promptItem{kind: promptKindQuestion, name: "lotan ask " + q.RunID, q: &q}
		}
	}
	resolvable := func(key string) bool {
		if strings.HasPrefix(key, promptKindApproval+":") {
			return !headless
		}
		if !questionsKnown {
			return false
		}
		for repoID := range unreadableRepos {
			if strings.HasPrefix(key, promptKindQuestion+":"+repoID+":") {
				return false
			}
		}
		return true
	}
	// Merge Hub-pushed worker-question fallbacks when PendingQuestions missed
	// or failed for that client.
	for key, pq := range r.pushedQuestions {
		if slices.ContainsFunc(qs, func(x PendingQuestion) bool {
			return x.QuestionID == pq.q.QuestionID && (pq.q.RunID == "" || x.RunID == pq.q.RunID)
		}) {
			delete(r.pushedQuestions, key)
			continue
		}
		if pq.fresh || !resolvable(key) || (pq.q.ClientID != "" && unreadableRepos[pq.q.ClientID]) {
			q := pq.q
			if _, exists := desired[key]; !exists {
				desired[key] = promptItem{kind: promptKindQuestion, name: "lotan ask " + q.RunID, q: &q}
			}
			pq.fresh = false
			r.pushedQuestions[key] = pq
			continue
		}
		delete(r.pushedQuestions, key)
	}
	tracked := map[string]PromptPaneRecord{}
	for k, rec := range st.PromptPanes {
		if inTriage(rec) && rec.TriageDeliveredAt.IsZero() && !rec.TriageExtended {
			capAt := rec.TriageStartedAt.Add(r.questionTriageQueueWait())
			if rec.TriageDeadlineAt.IsZero() || rec.TriageDeadlineAt.After(capAt) {
				rec.TriageDeadlineAt = capAt
			}
		}
		tracked[k] = rec
	}

	var listed map[string]string
	if !headless {
		listed, err = pc.Launcher.List(ctx)
		switch {
		case errors.Is(err, ErrPromptListUnsupported):
			listed = nil
		case err != nil:
			r.cfg.Logf("prompt panes: list failed: %s", scrubbedHarnessError(err.Error()))
			listed = nil
		}
	}
	for _, key := range sortedKeys(listed) {
		pane := listed[key]
		item, pending := desired[key]
		rec, isTracked := tracked[key]
		switch {
		case pending && !isTracked:
			// A pane from an earlier run (or a crash before its record was
			// saved): adopt it instead of launching another.
			if _, err := writePromptFile(r.cfg.Store.home, key, r.promptText(item, rec)); err != nil {
				r.cfg.Logf("prompt panes: %s: write prompt file: %s", key, scrubbedHarnessError(err.Error()))
			}
			adopted := PromptPaneRecord{Key: key, PaneID: pane, Kind: item.kind, LaunchedAt: r.clock.Now().UTC(), Spawns: 1}
			if item.q != nil {
				adopted.QuestionID = item.q.QuestionID
				adopted.AdminOnly = item.q.AdminOnly
			}
			_ = r.savePromptRecord(tracked, adopted)
		case pending && rec.PaneID == "" && !rec.GaveUp:
			rec.PaneID = pane
			if inTriage(tracked[key]) {
				rec.Spawns = 1 // the operator already has this question's pane
				r.endTriage(key)
			}
			_ = r.savePromptRecord(tracked, rec)
		case !pending && !isTracked && resolvable(key):
			if err := pc.Launcher.Close(ctx, pane); err != nil {
				r.cfg.Logf("prompt panes: %s: close: %s", key, scrubbedHarnessError(err.Error()))
			}
		}
	}

	for _, key := range sortedKeys(tracked) {
		rec := tracked[key]
		if _, pending := desired[key]; pending || !resolvable(key) {
			continue
		}
		if rec.PaneID != "" && !headless {
			if err := pc.Launcher.Close(ctx, rec.PaneID); err != nil {
				r.cfg.Logf("prompt panes: %s: close: %s", key, scrubbedHarnessError(err.Error()))
				continue
			}
		}
		r.dropPromptRecord(tracked, key)
	}

	for key := range r.autoAnswerAttempted {
		if _, pending := desired[key]; !pending && resolvable(key) {
			delete(r.autoAnswerAttempted, key)
		}
	}

	for _, key := range sortedKeys(desired) {
		item := desired[key]
		rec, isTracked := tracked[key]
		if !isTracked {
			rec = PromptPaneRecord{Key: key, Kind: item.kind}
			if item.q != nil {
				rec.QuestionID = item.q.QuestionID
				rec.AdminOnly = item.q.AdminOnly
				if item.q.AdminOnly {
					r.handToOperator(ctx, tracked, key, item, rec, "admin-only question requires an admin")
					continue
				}
				if r.tryAutoAnswer(ctx, key, *item.q) {
					continue
				}
				if r.triageAvailable() {
					r.startTriage(ctx, tracked, key, item, rec)
					continue
				}
			}
			r.handToOperator(ctx, tracked, key, item, rec, "question triage unavailable")
			continue
		}
		if inTriage(rec) {
			reason := r.triageOver(key, rec)
			if reason == "" {
				r.queueTriageWake(key, item)
				continue
			}
			r.endTriage(key)
			r.handToOperator(ctx, tracked, key, item, rec, reason)
			continue
		}
		if item.q != nil {
			if rec.EscalationID == "" {
				rec = r.ensureQuestionEscalation(tracked, key, item, rec, "question awaits the operator")
			} else if item.q.AdminOnly {
				r.reopenAnsweredAdminOnlyEscalation(tracked, key, rec, st)
			}
		}
		if headless {
			continue
		}
		if rec.GaveUp {
			continue
		}
		if rec.PaneID != "" {
			live, err := pc.Launcher.Live(ctx, rec.PaneID)
			if err != nil || live {
				continue // live, or not provably dead
			}
			if err := pc.Launcher.Close(ctx, rec.PaneID); err != nil {
				r.cfg.Logf("prompt panes: %s: close dead pane: %s", key, scrubbedHarnessError(err.Error()))
			}
			rec.PaneID = ""
		}
		if rec.Spawns >= MaxPromptSpawns {
			rec.GaveUp = true
			r.cfg.Logf("prompt panes: %s: giving up after %d launches; answer it with the lotan CLI", key, rec.Spawns)
			_ = r.savePromptRecord(tracked, rec)
			continue
		}
		r.launchPrompt(ctx, tracked, key, item, rec)
	}

	r.armQuestionDeadlineTimer(tracked)
	if headless {
		return // no pane ever wrote a prompt file
	}
	keep := make(map[string]bool, len(tracked))
	for key := range tracked {
		keep[promptFileName(key)] = true
	}
	if err := sweepPromptFiles(r.cfg.Store.home, keep); err != nil {
		r.cfg.Logf("prompt panes: sweep: %s", scrubbedHarnessError(err.Error()))
	}
}

// armQuestionDeadlineTimer arms a one-shot timer for the earliest upcoming
// undelivered question triage deadline so hand-off fires at TriageDeadlineAt
// without waiting for the next PromptReconcileInterval tick.
func (r *Runner) armQuestionDeadlineTimer(tracked map[string]PromptPaneRecord) {
	now := r.clock.Now()
	var earliest time.Time
	for _, rec := range tracked {
		if !inTriage(rec) || !rec.TriageDeliveredAt.IsZero() || !rec.TriageDeadlineAt.After(now) {
			continue
		}
		if earliest.IsZero() || rec.TriageDeadlineAt.Before(earliest) {
			earliest = rec.TriageDeadlineAt
		}
	}
	if earliest.IsZero() {
		r.stopQuestionDeadlineTimer()
		return
	}
	if r.questionDeadlineTimer != nil && earliest.Equal(r.questionDeadlineAt) {
		return
	}
	r.stopQuestionDeadlineTimer()
	r.questionDeadlineTimer = r.clock.NewTimer(earliest.Sub(now))
	r.questionDeadlineAt = earliest
}

func (r *Runner) stopQuestionDeadlineTimer() {
	if r.questionDeadlineTimer != nil {
		r.questionDeadlineTimer.Stop()
		r.questionDeadlineTimer = nil
		r.questionDeadlineAt = time.Time{}
	}
}

// tryAutoAnswer answers a safe, repeating mechanical worker question
// deterministically before waking the supervisor LLM or opening an operator
// prompt pane. It returns true only when an answer was accepted; any non-match,
// admin-only flag, repeat attempt, per-process per-run rule cap, or delivery
// error falls through to normal triage/operator escalation.
func (r *Runner) tryAutoAnswer(ctx context.Context, key string, q PendingQuestion) bool {
	if r.cfg.Prompts.Answerer == nil || q.AdminOnly || r.autoAnswerAttempted[key] {
		return false
	}
	ans, ok := supervisorflows.MatchMechanicalQuestion(q.Question, q.Options, q.AdminOnly)
	if !ok {
		return false
	}
	runRuleKey := q.RepoID + ":" + q.RunID + ":" + ans.Rule
	if r.autoAnswerRunRuleCount[runRuleKey] >= MaxAutoAnswersPerRunRule {
		r.cfg.Logf("prompt panes: %s: deterministic auto-answer budget reached (%d/%d for %s); escalating",
			key, r.autoAnswerRunRuleCount[runRuleKey], MaxAutoAnswersPerRunRule, ans.Rule)
		return false
	}
	r.autoAnswerAttempted[key] = true
	if err := r.cfg.Prompts.Answerer.AnswerQuestion(ctx, q, ans.Answer); err != nil {
		r.cfg.Logf("prompt panes: %s: deterministic auto-answer (%s) failed: %s", key, ans.Rule, scrubbedHarnessError(err.Error()))
		return false
	}
	r.autoAnswerRunRuleCount[runRuleKey]++
	r.cfg.Logf("prompt panes: %s: answered deterministically (%s, %d/%d)",
		key, ans.Rule, r.autoAnswerRunRuleCount[runRuleKey], MaxAutoAnswersPerRunRule)
	return true
}

// handToOperator gives item to the operator for reason: for a question, it
// always opens and persists a needs_decision escalation (carrying the
// question's own text) so Hub "Needs you" surfaces it even on desktop hosts,
// and when a prompt Launcher is configured it also opens the interactive
// prompt pane.
func (r *Runner) handToOperator(ctx context.Context, tracked map[string]PromptPaneRecord, key string, item promptItem, rec PromptPaneRecord, reason string) {
	if item.q != nil {
		rec.AdminOnly = item.q.AdminOnly
		rec = r.ensureQuestionEscalation(tracked, key, item, rec, reason)
	}
	if r.cfg.Prompts.Launcher != nil {
		if item.q != nil {
			r.cfg.Logf("prompt panes: %s: %s; opening the operator prompt pane", key, reason)
		}
		r.launchPrompt(ctx, tracked, key, item, rec)
	}
}

// ensureQuestionEscalation opens (or updates) the Hub needs_decision
// escalation for item.q and persists rec.EscalationID into RuntimeState.
func (r *Runner) ensureQuestionEscalation(tracked map[string]PromptPaneRecord, key string, item promptItem, rec PromptPaneRecord, reason string) PromptPaneRecord {
	if item.q == nil {
		return rec
	}
	if rec.Escalated && rec.EscalationReason != "" {
		reason = "escalated by the supervisor: " + rec.EscalationReason
	}
	now := r.clock.Now().UTC()
	var id string
	_, err := r.cfg.Store.Update(func(s *RuntimeState) {
		id = upsertQuestionEscalation(s, *item.q, reason, now)
		rec.EscalationID = id
		rec = mergePromptRecord(s, rec)
	})
	if err != nil {
		r.cfg.Logf("prompt panes: %s: record operator escalation: %v", key, err)
		return rec
	}
	tracked[key] = rec
	r.cfg.Logf("prompt panes: %s: %s; escalation %s opened for the operator", key, reason, id)
	return rec
}

// reopenAnsweredAdminOnlyEscalation reopens a headless escalation tied to a
// still-pending admin-only question if it was marked answered (for example by
// an older path), preserving its answer history.
func (r *Runner) reopenAnsweredAdminOnlyEscalation(tracked map[string]PromptPaneRecord, key string, rec PromptPaneRecord, st RuntimeState) {
	idx := slices.IndexFunc(st.Escalations, func(x EscalationRecord) bool { return x.ID == rec.EscalationID })
	needsReopen := idx >= 0 && st.Escalations[idx].IsAnswered()
	if !needsReopen && rec.AdminOnly {
		return
	}
	now := r.clock.Now().UTC()
	reopened := false
	_, err := r.cfg.Store.Update(func(s *RuntimeState) {
		if !rec.AdminOnly {
			rec.AdminOnly = true
			rec = mergePromptRecord(s, rec)
		}
		if i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == rec.EscalationID }); i >= 0 && s.Escalations[i].IsAnswered() {
			e := &s.Escalations[i]
			e.Disposition = EscalationDispositionNeedsDecision
			e.WhatChanged = scrubEscalationText("admin-only question is still pending; answer it directly", maxEscalationFieldBytes)
			e.Recommendation = adminOnlyQuestionRecommendation
			e.UpdatedAt = now
			reopened = true
		}
	})
	if err != nil {
		r.cfg.Logf("prompt panes: %s: reopen admin-only escalation %s: %v", key, rec.EscalationID, err)
		return
	}
	tracked[key] = rec
	if reopened {
		r.cfg.Logf("prompt panes: %s: reopened answered admin-only escalation %s", key, rec.EscalationID)
	}
}

// launchPrompt writes the prompt file and launches the pane for item, then
// persists rec with the attempt counted, whether it succeeded or not.
func (r *Runner) launchPrompt(ctx context.Context, tracked map[string]PromptPaneRecord, key string, item promptItem, rec PromptPaneRecord) {
	pc := r.cfg.Prompts
	rec.Spawns++
	rec.PaneID = ""
	rec.LaunchedAt = r.clock.Now().UTC()
	path, err := writePromptFile(r.cfg.Store.home, key, r.promptText(item, rec))
	if err == nil {
		launch := BuildPromptLaunch(r.cfg.SupervisorID, pc, r.promptEnviron(), key, item.name, path)
		rec.PaneID, err = pc.Launcher.Launch(ctx, launch)
	}
	if err != nil {
		rec.PaneID = ""
		if !r.promptLaunchErrLogged[key] {
			r.promptLaunchErrLogged[key] = true
			r.cfg.Logf("prompt panes: %s: launch failed: %s", key, scrubbedHarnessError(err.Error()))
		}
	} else {
		delete(r.promptLaunchErrLogged, key)
	}
	_ = r.savePromptRecord(tracked, rec)
}

func (r *Runner) promptText(item promptItem, rec PromptPaneRecord) string {
	q := item.q
	if q != nil && rec.EscalationReason != "" {
		qc := *q
		qc.EscalationReason = rec.EscalationReason
		q = &qc
	}
	return BuildPromptText(r.cfg.SupervisorID, r.cfg.Prompts, q, item.a)
}

// promptEnviron is the environment whose credential names a prompt pane
// unsets: the runner's base Env, else the process environment.
func (r *Runner) promptEnviron() []string {
	if r.cfg.Env != nil {
		return r.cfg.Env
	}
	return os.Environ()
}

// savePromptRecord persists rec and, only once it is stored, tracks it; a
// failed write is logged and returned.
func (r *Runner) savePromptRecord(tracked map[string]PromptPaneRecord, rec PromptPaneRecord) error {
	_, err := r.cfg.Store.Update(func(s *RuntimeState) { rec = mergePromptRecord(s, rec) })
	if err != nil {
		r.cfg.Logf("prompt panes: %s: save record: %v", rec.Key, err)
		return err
	}
	tracked[rec.Key] = rec
	return nil
}

// mergePromptRecord stores rec in s and returns what it stored. What the CLI
// or the delivery stamp wrote since the pass loaded the state (an escalation,
// a triage extension, the delivery anchor) survives the runner's write.
func mergePromptRecord(s *RuntimeState, rec PromptPaneRecord) PromptPaneRecord {
	if s.PromptPanes == nil {
		s.PromptPanes = map[string]PromptPaneRecord{}
	}
	if old, ok := s.PromptPanes[rec.Key]; ok {
		if old.Escalated {
			rec.Escalated = true
			if rec.EscalationReason == "" {
				rec.EscalationReason = old.EscalationReason
			}
		}
		if rec.TriageStartedAt.Equal(old.TriageStartedAt) {
			rec.TriageDeliveredAt, rec.TriageDeadlineAt = old.TriageDeliveredAt, old.TriageDeadlineAt
			rec.TriageExtended = old.TriageExtended
			if inTriage(rec) && rec.TriageDeliveredAt.IsZero() && !rec.TriageExtended {
				capAt := rec.TriageStartedAt.Add(DefaultQuestionTriageMaxQueueWait)
				if rec.TriageDeadlineAt.IsZero() || rec.TriageDeadlineAt.After(capAt) {
					rec.TriageDeadlineAt = capAt
				}
			}
		}
		if rec.EscalationID == "" {
			rec.EscalationID = old.EscalationID
		}
		if old.AdminOnly {
			rec.AdminOnly = true
		}
	}
	s.PromptPanes[rec.Key] = rec
	return rec
}

// dropPromptRecord forgets the resolved item's pane and removes its prompt
// file.
func (r *Runner) dropPromptRecord(tracked map[string]PromptPaneRecord, key string) {
	delete(tracked, key)
	delete(r.promptLaunchErrLogged, key)
	r.endTriage(key)
	var closed string
	now := r.clock.Now()
	r.update(func(s *RuntimeState) {
		if id := s.PromptPanes[key].EscalationID; id != "" {
			if i := slices.IndexFunc(s.Escalations, func(x EscalationRecord) bool { return x.ID == id }); i >= 0 {
				closed = closeEscalation(s, i, "question answered", true, now).ID
			}
		}
		delete(s.PromptPanes, key)
	})
	if closed != "" {
		r.cfg.Logf("prompt panes: %s: answered; escalation %s resolved", key, closed)
	}
	if r.cfg.Prompts.Launcher == nil {
		return // no prompt file was ever written
	}
	if err := removePromptFile(r.cfg.Store.home, key); err != nil {
		r.cfg.Logf("prompt panes: %s: remove prompt file: %s", key, scrubbedHarnessError(err.Error()))
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}
