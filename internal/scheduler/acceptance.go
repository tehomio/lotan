// Epic acceptance workflow: isolated read-only acceptance pane helpers,
// detached worktree setup, bounded report capture, and standalone scheduler
// closeout gating, dispatch, evaluation, remediation bead creation, and
// escalation.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/worktrees"
)

const (
	// AcceptanceReportFileName is the filename inside <runDir> where an
	// acceptance worker writes its lotan.epic.acceptance.report/v1 JSON.
	AcceptanceReportFileName = "acceptance-report.json"

	// AcceptanceTitlePrefix leads the title of a standalone acceptance run.
	AcceptanceTitlePrefix = "acceptance: "

	// AcceptanceEndedReason is the run.bead_closed reason recorded when an
	// acceptance worker exits.
	AcceptanceEndedReason = "acceptance ended — worker exited"

	// AcceptanceReapedReason is the run.reaped reason recorded when an
	// acceptance run is reaped after capturing its report.
	AcceptanceReapedReason = "acceptance ended; report captured"

	// AcceptanceDispatchedKind is the tick action kind when a standalone
	// acceptance run is spawned.
	AcceptanceDispatchedKind = "acceptance-dispatched"

	// acceptanceHeadSHAKey is journalled on run.claimed / run.worktree_ready
	// for acceptance runs so revive and standalone completion can read it back.
	acceptanceHeadSHAKey = "acceptance_head_sha"
)

// acceptanceRequest is one finished openspec_change epic queued by
// holdForCloseout for dispatchAcceptance in the same tick.
type acceptanceRequest struct {
	rec          beads.Record
	headSHA      string
	baseRef      string
	targetBranch string
	maxRounds    int
	// closeout is the acceptance-queued closeout just journalled for the
	// epic; a successful dispatch journals it again as acceptance-running.
	closeout model.EpicCloseout
}

// isAcceptanceRun reports whether run executes the epic acceptance workflow.
// Kept unexported outside model.RunState so corpus_golden_test.go's reflective
// method census is unaffected.
func isAcceptanceRun(run model.RunState) bool {
	return run.Workflow == events.WorkflowAcceptance
}

// acceptanceReportPath is <runDir>/acceptance-report.json.
func acceptanceReportPath(cfg config.Config, runID string) string {
	return filepath.Join(cfg.RunDir(runID), AcceptanceReportFileName)
}

// readAcceptanceReport reads path as a regular file capped at
// acceptance.MaxReportBytes (64 KiB), refusing symlinks and FIFOs.
func readAcceptanceReport(path string) (_ []byte, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("acceptance report is not a regular file")
	}
	body, err := io.ReadAll(io.LimitReader(f, acceptance.MaxReportBytes+1))
	if err != nil {
		return nil, err
	}
	if len(body) > acceptance.MaxReportBytes {
		return nil, fmt.Errorf("acceptance report exceeds %d bytes", acceptance.MaxReportBytes)
	}
	return body, nil
}

// markAcceptanceEnded records completion of a finished acceptance run without
// checking bead close status or tallying dead-worker attempts.
func (s *Scheduler) markAcceptanceEnded(run model.RunState, board model.Board, report *TickReport) error {
	return s.recordBeadClosed(run, board, map[string]any{
		"reported_by_pane":         run.Completed,
		events.BeadClosedReasonKey: AcceptanceEndedReason,
	}, AcceptanceEndedReason, report)
}

// acceptanceFinished reports whether an acceptance run is over: its worker
// exited, or its agent reported `lotan done`. An interactive agent stays open
// in its pane after that report and never closes the epic bead, so its own
// word is the only signal the run gives.
func acceptanceFinished(run model.RunState) bool {
	return isAcceptanceRun(run) && (run.WorkerExited() || run.Completed)
}

// acceptanceEnded reports whether revive must skip a lost acceptance run that
// already finished (refreshCompletion and reap will finish it in the same
// tick).
func acceptanceEnded(run model.RunState, report *TickReport) bool {
	if !acceptanceFinished(run) {
		return false
	}
	report.Add("revive-skipped", run.RunID, AcceptanceEndedReason)
	return true
}

// makeAcceptanceWorktree creates a detached worktree off baseRef (typically
// origin/epic/<id>), resolving the exact 40-hex commit SHA from baseRef.
func (s *Scheduler) makeAcceptanceWorktree(runID, baseRef, targetBranch string) (cwd, headSHA string, err error) {
	ref := strings.TrimSpace(baseRef)
	if ref == "" {
		if targetBranch != "" {
			ref = worktrees.RemoteOf(s.Config.Worktree.BaseRef) + "/" + targetBranch
		} else {
			head, herr := worktrees.EpicBranchName(&s.Config, runID)
			if herr != nil {
				return "", "", herr
			}
			ref = worktrees.RemoteOf(s.Config.Worktree.BaseRef) + "/" + head
		}
	}
	remote := worktrees.RemoteOf(ref)
	if _, ferr := s.Runner.Run([]string{worktrees.GitBin, "-C", s.Config.RepoRoot, "fetch", "--quiet", remote}, process.Options{}); ferr != nil {
		return "", "", errs.Schedulerf("fetching %s for acceptance worktree: %v", remote, ferr)
	}
	revRes, rerr := s.Runner.Run([]string{worktrees.GitBin, "-C", s.Config.RepoRoot, "rev-parse", "--verify", ref + "^{commit}"}, process.Options{})
	if rerr != nil {
		return "", "", errs.Schedulerf("resolving %s for acceptance worktree: %v", ref, rerr)
	}
	headSHA = strings.ToLower(strings.TrimSpace(revRes.Stdout))
	if !acceptance.IsValidSHA(headSHA) {
		return "", "", errs.Schedulerf("resolved %s to invalid commit SHA %q", ref, headSHA)
	}
	if !s.Config.Worktree.Enabled {
		return s.Config.RepoRoot, headSHA, nil
	}
	wtPath, _, perr := worktrees.Paths(&s.Config, runID)
	if perr != nil {
		return "", "", perr
	}
	// Remove any leftover worktree at wtPath from an earlier acceptance round.
	if _, statErr := os.Lstat(wtPath); statErr == nil {
		_, _ = s.Runner.Run([]string{worktrees.GitBin, "-C", s.Config.RepoRoot, "worktree", "remove", "--force", wtPath}, process.Options{NoCheck: true})
		_ = os.RemoveAll(wtPath)
	}
	if err := os.MkdirAll(filepath.Dir(wtPath), 0o755); err != nil { //nolint:gosec // worktree parent dir
		return "", "", err
	}
	if _, aerr := s.Runner.Run([]string{worktrees.GitBin, "-C", s.Config.RepoRoot, "worktree", "add", "--detach", wtPath, headSHA}, process.Options{}); aerr != nil {
		return "", "", errs.Schedulerf("creating detached acceptance worktree at %s: %v", wtPath, aerr)
	}
	ready := map[string]any{
		"path":               wtPath,
		"branch":             "",
		acceptanceHeadSHAKey: headSHA,
	}
	if baseRef != "" {
		ready[events.RunWorktreeReadyBaseRefKey] = ref
	}
	if targetBranch != "" {
		ready[events.RunWorktreeReadyTargetBranchKey] = targetBranch
	}
	if _, err := s.Store.Record(runID, events.RunWorktreeReady, ready, events.ActorScheduler); err != nil {
		return "", "", err
	}
	return wtPath, headSHA, nil
}

// resolveAcceptanceHeadSHA resolves the exact 40-hex commit SHA for an
// acceptance pane from its worktree HEAD (or baseRef fallback).
func (s *Scheduler) resolveAcceptanceHeadSHA(worktree, baseRef string) string {
	dir := worktree
	ref := "HEAD"
	if dir == "" {
		dir = s.Config.RepoRoot
		if baseRef != "" {
			ref = baseRef
		}
	}
	res, err := s.Runner.Run([]string{worktrees.GitBin, "-C", dir, "rev-parse", "--verify", ref + "^{commit}"}, process.Options{NoCheck: true})
	if err != nil || res.ReturnCode != 0 {
		return ""
	}
	sha := strings.ToLower(strings.TrimSpace(res.Stdout))
	if !acceptance.IsValidSHA(sha) {
		return ""
	}
	return sha
}

// resolveAcceptance resolves the layered lifecycle [acceptance] policy for
// labels, mirroring resolveRelease.
func (s *Scheduler) resolveAcceptance(labels []string) (lifecycleconfig.Acceptance, error) {
	repo := s.Config.RepoRoot
	stealth := s.Config.Repo.Mode == config.RepoModeStealth
	switch {
	case s.Roots != nil:
		repoRoot := repo
		if stealth {
			repoRoot = ""
		}
		return lifecycleconfig.ResolveAcceptanceLayered(lifecycleconfig.ResolveOptions{
			CoreRoot:    s.Roots.CoreRoot,
			GlobalDir:   s.Roots.GlobalDir,
			RepoRoot:    repoRoot,
			RepoHomeDir: s.Roots.RepoHomeDir,
			Labels:      labels,
		})
	case stealth:
		layout, err := config.ResolveLayout(repo)
		if err != nil {
			return lifecycleconfig.Acceptance{}, err
		}
		return lifecycleconfig.ResolveAcceptanceLayered(lifecycleconfig.ResolveOptions{
			CoreRoot:    config.UserAssetsDir(layout.HomeDir),
			GlobalDir:   filepath.Join(layout.HomeDir, fspath.AppDirName),
			RepoHomeDir: layout.RepoDir,
			Labels:      labels,
		})
	}
	return lifecycleconfig.ResolveAcceptanceLayered(lifecycleconfig.ResolveOptions{
		RepoRoot: repo,
		Labels:   labels,
	})
}

// checkStandaloneAcceptance enforces the epic acceptance gate in standalone
// holdForCloseout for openspec_change epics when [acceptance] mode=="required".
// Returns (handled, hold, err): when handled is true, the caller returns
// (hold, true, err) without running closeout.Gate; when handled is false, the
// caller proceeds to closeout.Gate.
func (s *Scheduler) checkStandaloneAcceptance(
	rec beads.Record, full model.Board, out *epicCloseOutcome, report *TickReport,
) (handled, hold bool, err error) {
	if _, hasChange := closeout.OpenSpecChangeOf(rec); !hasChange {
		return false, false, nil
	}
	if prev, active := full.EpicCloseouts[rec.ID]; active && prev.Stage == model.CloseoutPostMerge {
		return false, false, nil
	}
	policy, perr := s.resolveAcceptance(rec.Labels)
	if perr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: cannot resolve [acceptance] policy: %v — held open", rec.ID, perr))
		return true, true, nil
	}
	if policy.Mode.Value != lifecycleconfig.AcceptanceModeRequired {
		return false, false, nil
	}

	base := s.Config.Worktree.BaseRef
	remote := worktrees.RemoteOf(base)
	head, herr := worktrees.EpicBranchName(&s.Config, rec.ID)
	if herr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: %v — held open", rec.ID, herr))
		return true, true, nil
	}

	tip, exists, terr := closeout.RemoteBranchTip(s.Runner, s.Config.RepoRoot, remote, head)
	if terr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: cannot ask %s whether %s exists: %v — held open", rec.ID, remote, head, terr))
		return true, true, nil
	}
	if !exists {
		return false, false, nil
	}
	tip = strings.ToLower(strings.TrimSpace(tip))

	// Re-read the epic bead fresh from bd so acceptance_json written earlier in
	// this tick (or by a concurrent waiver) is always visible.
	if fresh, ferr := s.Beads.Show(rec.ID); ferr == nil && fresh.ID != "" {
		rec = fresh
	}

	st, serr := acceptance.ReadState(rec)
	if serr == nil && st != nil && st.SatisfiedFor(tip) {
		return false, false, nil
	}

	// If the integration PR already merged at tip, let closeout.Gate proceed to
	// release confirmation without re-running acceptance.
	var prNumber int
	var prURL, prCI string
	if s.Forge != nil {
		if pr := s.Forge.PullRequestForBranch(head); pr != nil {
			if pr.Merged() && (pr.HeadSHA == "" || strings.EqualFold(tip, pr.HeadSHA)) {
				return false, false, nil
			}
			if pr.State == model.PrOpen {
				prNumber, prURL, prCI = int(pr.Number), pr.URL, string(pr.CI)
			}
		}
	}

	// Check whether epic/<id> actually has commits ahead of base_ref.
	if _, ferr := s.Runner.Run([]string{worktrees.GitBin, "-C", s.Config.RepoRoot, "fetch", "--quiet", remote}, process.Options{}); ferr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: cannot fetch %s for acceptance check: %v — held open", rec.ID, remote, ferr))
		return true, true, nil
	}
	countRes, cerr := s.Runner.Run([]string{worktrees.GitBin, "-C", s.Config.RepoRoot, "rev-list", "--count", base + ".." + remote + "/" + head}, process.Options{})
	if cerr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: cannot count %s commits ahead of %s: %v — held open", rec.ID, head, base, cerr))
		return true, true, nil
	}
	ahead, aerr := strconv.Atoi(strings.TrimSpace(countRes.Stdout))
	if aerr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: unreadable rev-list count %q — held open", rec.ID, countRes.Stdout))
		return true, true, nil
	}
	if ahead == 0 {
		return false, false, nil
	}

	prev, active := full.EpicCloseouts[rec.ID]
	if prNumber == 0 && active {
		prNumber, prURL, prCI = prev.PRNumber, prev.PRURL, prev.PRCI
	}

	sink := &schedulerSink{s: s, epic: rec.ID, out: out, report: report}
	next := model.EpicCloseout{
		Epic:              rec.ID,
		Head:              head,
		PRNumber:          prNumber,
		PRURL:             prURL,
		PRCI:              prCI,
		AcceptanceHeadSHA: tip,
	}

	if serr != nil {
		next.Stage = model.CloseoutAcceptanceEscalated
		next.AcceptanceStatus = string(acceptance.StatusEscalated)
		next.Detail = serr.Error()
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: %v", rec.ID, serr))
		if err := s.upsertCloseoutIfChanged(prev, active, next, sink); err != nil {
			return true, true, err
		}
		sink.Hold(EpicCloseoutKind, string(next.Stage)+": "+next.Detail)
		return true, true, nil
	}

	switch {
	case st != nil && strings.EqualFold(st.HeadSHA, tip) && st.Status == acceptance.StatusEscalated:
		next.Stage = model.CloseoutAcceptanceEscalated
		next.AcceptanceStatus = string(acceptance.StatusEscalated)
		next.AcceptanceRound = st.RoundsUsed
		next.Detail = st.EscalationReason
		if next.Detail == "" {
			next.Detail = "acceptance escalated for human review"
		}
	case st != nil && strings.EqualFold(st.HeadSHA, tip) && st.Status == acceptance.StatusRemediating:
		next.Stage = model.CloseoutAcceptanceRemediating
		next.AcceptanceStatus = string(acceptance.StatusRemediating)
		next.AcceptanceRound = st.RoundsUsed
		next.Detail = st.LastReportSummary
		if next.Detail == "" {
			next.Detail = "remediation beads in progress"
		}
	default:
		if st != nil {
			next.AcceptanceRound = st.RoundsUsed
		}
		run, hasRun := full.Runs[rec.ID]
		live := hasRun && run.Active()
		// acceptance-running only when a live acceptance run is pinned to this
		// tip; anything else (paused, no free slot, held, no
		// acceptance_command, a run still on an older head) is queued.
		if live && run.Workflow == events.WorkflowAcceptance &&
			st != nil && st.Status == acceptance.StatusRunning && strings.EqualFold(st.HeadSHA, tip) {
			setAcceptanceRunning(&next, tip)
		} else {
			next.Stage = model.CloseoutAcceptanceQueued
			next.AcceptanceStatus = string(acceptance.StatusPending)
			next.Detail = fmt.Sprintf("acceptance audit queued for %s", tip[:min(12, len(tip))])
		}
		// Queue standalone acceptance dispatch if not already running on board.
		if st.NeedsRun(tip) && !live {
			s.enqueueAcceptance(acceptanceRequest{
				rec:          rec,
				headSHA:      tip,
				baseRef:      remote + "/" + head,
				targetBranch: head,
				maxRounds:    policy.MaxRemediationRounds.Value,
				closeout:     next,
			})
		}
	}

	if err := s.upsertCloseoutIfChanged(prev, active, next, sink); err != nil {
		return true, true, err
	}
	sink.Hold(EpicCloseoutKind, string(next.Stage)+": "+next.Detail)
	return true, true, nil
}

// setAcceptanceRunning marks c as having a live acceptance run at tip.
func setAcceptanceRunning(c *model.EpicCloseout, tip string) {
	c.Stage = model.CloseoutAcceptanceRunning
	c.AcceptanceStatus = string(acceptance.StatusRunning)
	c.AcceptanceHeadSHA = tip
	c.Detail = fmt.Sprintf("awaiting acceptance audit for %s", tip[:min(12, len(tip))])
}

func (s *Scheduler) enqueueAcceptance(req acceptanceRequest) {
	for _, existing := range s.pendingAcceptance {
		if existing.rec.ID == req.rec.ID {
			return
		}
	}
	s.pendingAcceptance = append(s.pendingAcceptance, req)
}

func (s *Scheduler) upsertCloseoutIfChanged(prev model.EpicCloseout, active bool, next model.EpicCloseout, sink *schedulerSink) error {
	if active &&
		prev.Stage == next.Stage &&
		prev.Head == next.Head &&
		prev.PRNumber == next.PRNumber &&
		prev.PRURL == next.PRURL &&
		prev.PRCI == next.PRCI &&
		prev.AcceptanceStatus == next.AcceptanceStatus &&
		prev.AcceptanceHeadSHA == next.AcceptanceHeadSHA &&
		prev.AcceptanceRound == next.AcceptanceRound &&
		prev.Detail == next.Detail {
		return nil
	}
	return sink.Upsert(next)
}

// dispatchAcceptance spawns isolated standalone acceptance runs queued by
// holdForCloseout, sharing this tick's free slots and max_spawns_per_tick with
// research and ordinary selection.
func (s *Scheduler) dispatchAcceptance(
	full model.Board, p *placer, free, started int, fleet Fleet, gate *memoryGate, report *TickReport,
) (int, int, error) {
	if len(s.pendingAcceptance) == 0 {
		return started, free, nil
	}
	if _, err := s.Config.RequireAcceptanceCommand(); err != nil {
		report.Errors = append(report.Errors, err.Error())
		return started, free, nil
	}
	taken := activeRunBeads(full)
	for _, req := range s.pendingAcceptance {
		if s.claimsHalted {
			break
		}
		if free <= 0 || started >= s.Config.Guardrails.MaxSpawnsPerTick {
			break
		}
		if _, active := taken[req.rec.ID]; active {
			continue
		}
		candidate := selection.Candidate{
			BeadID:    req.rec.ID,
			Title:     AcceptanceTitlePrefix + req.rec.Title,
			Labels:    slices.Clone(req.rec.Labels),
			Status:    req.rec.Status,
			FocusEpic: req.rec.ID,
			Workflow:  events.WorkflowAcceptance,
		}
		if reason := gate.reason([]selection.Candidate{candidate}); reason != "" {
			report.Rejections = append(report.Rejections, map[string]string{"bead": req.rec.ID, "reason": reason})
			continue
		}
		// Stamp status="running" pinned to req.headSHA before claiming/spawning.
		prev, _ := acceptance.ReadState(req.rec)
		runningState := acceptance.State{
			SchemaVersion: acceptance.StateSchemaV1,
			Status:        acceptance.StatusRunning,
			HeadSHA:       req.headSHA,
			MaxRounds:     req.maxRounds,
			UpdatedAt:     s.Clock().UTC().Format("2006-01-02T15:04:05Z"),
		}
		if prev != nil {
			runningState.RoundsUsed = prev.RoundsUsed
			runningState.RemediationBeads = slices.Clone(prev.RemediationBeads)
			runningState.LastReportSummary = prev.LastReportSummary
		}
		merged, merr := acceptance.MergeMetadata(req.rec.Metadata, runningState)
		if merr != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot encode running acceptance state: %v", req.rec.ID, merr))
			continue
		}
		if serr := s.Beads.SetMetadata(req.rec.ID, merged); serr != nil {
			s.noteTracker(req.rec.ID, serr, report)
			report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot persist running acceptance state: %v", req.rec.ID, serr))
			continue
		}
		if cerr := s.Beads.Claim(req.rec.ID); cerr != nil && !s.settleClaim(candidate, cerr, report) {
			s.resetAcceptanceRunning(req.rec.ID, req.headSHA, report)
			continue
		}
		extra := map[string]any{
			acceptanceHeadSHAKey: req.headSHA,
		}
		ok, err := s.launchClaimed(candidate, "", extra, func() (string, string, error) {
			return req.baseRef, req.targetBranch, nil
		}, p, fleet.Owns, nil, report)
		if err != nil || !ok {
			s.resetAcceptanceRunning(req.rec.ID, req.headSHA, report)
		}
		if err != nil {
			return started, free, err
		}
		if ok {
			free--
			started++
			taken[req.rec.ID] = struct{}{}
			report.Add(AcceptanceDispatchedKind, req.rec.ID, fmt.Sprintf("acceptance audit at %s", req.headSHA[:min(12, len(req.headSHA))]))
			// The run is live at req.headSHA now: journal acceptance-running
			// in place of the acceptance-queued closeout this tick wrote.
			if req.closeout.Epic != "" {
				running := req.closeout
				setAcceptanceRunning(&running, req.headSHA)
				if _, jerr := s.Store.Record(config.SchedulerRunID, events.EpicCloseoutUpdated, closeout.Data(running), events.ActorScheduler); jerr != nil {
					report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot journal acceptance-running closeout: %v", req.rec.ID, jerr))
				}
			}
		}
	}
	return started, free, nil
}

// resetAcceptanceRunning turns the running state dispatchAcceptance stamped at
// headSHA back to pending when the run never launched, so the epic is not left
// looking busy (mirrors hubdispatch's resetAcceptanceLocked). Failures are
// reported: NeedsRun re-dispatches a running state with no live run anyway.
func (s *Scheduler) resetAcceptanceRunning(epicID, headSHA string, report *TickReport) {
	rec, err := s.Beads.Show(epicID)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot read epic to reset acceptance state: %v", epicID, err))
		return
	}
	st, err := acceptance.ReadState(rec)
	if err != nil || st == nil || st.Status != acceptance.StatusRunning || !strings.EqualFold(st.HeadSHA, headSHA) {
		return
	}
	st.Status = acceptance.StatusPending
	st.UpdatedAt = s.Clock().UTC().Format("2006-01-02T15:04:05Z")
	merged, err := acceptance.MergeMetadata(rec.Metadata, *st)
	if err == nil {
		err = s.Beads.SetMetadata(epicID, merged)
	}
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot reset acceptance state to pending: %v", epicID, err))
	}
}

// completeAcceptance evaluates the captured acceptance report for a standalone
// acceptance run (called in reap BEFORE archiveRun moves <runDir>), persists
// acceptance_json, files deduplicated remediation children when needed, updates
// closeout stage/alerts on escalation, and releases the epic bead back to open.
func (s *Scheduler) completeAcceptance(run model.RunState, rawReport []byte, readErr error, report *TickReport) {
	rec, err := s.Beads.Show(run.BeadID)
	if err != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot read epic bead after acceptance run: %v", run.RunID, err))
		_ = s.Beads.Release(run.BeadID, "acceptance run finished; epic unreadable")
		return
	}
	prev, readStateErr := acceptance.ReadState(rec)
	if readStateErr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: corrupt acceptance_json: %v", run.RunID, readStateErr))
	}

	expectedSHA := ""
	if prev != nil && acceptance.IsValidSHA(prev.HeadSHA) {
		expectedSHA = prev.HeadSHA
	}
	if expectedSHA == "" {
		expectedSHA = s.resolveAcceptanceHeadSHA(run.Worktree, run.BaseRef)
	}

	maxRounds := lifecycleconfig.DefaultAcceptanceMaxRemediationRounds
	if policy, perr := s.resolveAcceptance(rec.Labels); perr == nil {
		maxRounds = policy.MaxRemediationRounds.Value
	} else {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: could not resolve [acceptance] policy (%v); using default max_remediation_rounds=%d", run.RunID, perr, maxRounds))
	}

	if readErr != nil {
		rawReport = nil
	}
	dec := acceptance.Evaluate(prev, expectedSHA, maxRounds, s.Config.Guardrails.NeverUnattended, rawReport, s.Clock())
	if readErr != nil && dec.Action == acceptance.ActionEscalate {
		dec.NextState.EscalationReason = "invalid acceptance report: " + readErr.Error()
		dec.Reason = dec.NextState.EscalationReason
	}

	if dec.Action == acceptance.ActionRemediate {
		s.fileAcceptanceRemediations(rec, &dec, report)
	}

	merged, merr := acceptance.MergeMetadata(rec.Metadata, dec.NextState)
	if merr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot encode acceptance state: %v", run.RunID, merr))
	} else if serr := s.Beads.SetMetadata(run.BeadID, merged); serr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot persist acceptance_json: %v", run.RunID, serr))
	}

	s.journalAcceptanceOutcome(run.BeadID, dec, report)

	if rerr := s.Beads.Release(run.BeadID, "acceptance run finished: "+string(dec.NextState.Status)); rerr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot release epic bead after acceptance: %v", run.RunID, rerr))
	}
}

// fileAcceptanceRemediations atomically creates deduplicated child remediation
// beads under epic via beads.Creator, failing closed to StatusEscalated if the
// tracker does not support creation or creation fails.
func (s *Scheduler) fileAcceptanceRemediations(epic beads.Record, dec *acceptance.Decision, report *TickReport) {
	creator, ok := s.Beads.(beads.Creator)
	if !ok {
		dec.Action = acceptance.ActionEscalate
		dec.NextState.Status = acceptance.StatusEscalated
		dec.NextState.EscalationReason = "tracker client does not support creating remediation beads"
		dec.Reason = dec.NextState.EscalationReason
		return
	}
	existing, err := s.Beads.Children(epic.ID)
	if err != nil {
		dec.Action = acceptance.ActionEscalate
		dec.NextState.Status = acceptance.StatusEscalated
		dec.NextState.EscalationReason = fmt.Sprintf("cannot read existing epic children for remediation dedup: %v", err)
		dec.Reason = dec.NextState.EscalationReason
		return
	}
	for _, rem := range dec.Remediations {
		dupID := ""
		for _, child := range existing {
			if acceptance.HasDedupKey(child.Description, rem.DedupKey) {
				dupID = child.ID
				break
			}
		}
		if dupID != "" {
			if !slices.Contains(dec.NextState.RemediationBeads, dupID) {
				dec.NextState.RemediationBeads = append(dec.NextState.RemediationBeads, dupID)
			}
			continue
		}
		prio := rem.Priority
		created, cerr := creator.CreateChild(beads.CreateRequest{
			Title:       rem.Title,
			Description: rem.Description,
			IssueType:   "task",
			Priority:    &prio,
			Labels:      rem.Labels,
			Parent:      epic.ID,
		})
		if cerr != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot create remediation bead for %s: %v", epic.ID, rem.GapID, cerr))
			dec.Action = acceptance.ActionEscalate
			dec.NextState.Status = acceptance.StatusEscalated
			dec.NextState.EscalationReason = fmt.Sprintf("failed to create remediation bead for %s: %v", rem.GapID, cerr)
			dec.Reason = dec.NextState.EscalationReason
			return
		}
		existing = append(existing, created)
		if !slices.Contains(dec.NextState.RemediationBeads, created.ID) {
			dec.NextState.RemediationBeads = append(dec.NextState.RemediationBeads, created.ID)
		}
	}
}

func (s *Scheduler) journalAcceptanceOutcome(epicID string, dec acceptance.Decision, report *TickReport) {
	switch dec.Action {
	case acceptance.ActionPass:
		report.Add("acceptance-passed", epicID, fmt.Sprintf("passed at %s", dec.NextState.HeadSHA[:min(12, len(dec.NextState.HeadSHA))]))
	case acceptance.ActionRemediate:
		next := model.EpicCloseout{
			Epic:              epicID,
			Stage:             model.CloseoutAcceptanceRemediating,
			AcceptanceStatus:  string(acceptance.StatusRemediating),
			AcceptanceHeadSHA: dec.NextState.HeadSHA,
			AcceptanceRound:   dec.NextState.RoundsUsed,
			Detail:            dec.Reason,
		}
		if _, err := s.Store.Record(config.SchedulerRunID, events.EpicCloseoutUpdated, closeout.Data(next), events.ActorScheduler); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot journal acceptance remediating stage: %v", epicID, err))
		}
		report.Add("acceptance-remediating", epicID, fmt.Sprintf("round %d/%d; filed %d remediation bead(s)", dec.NextState.RoundsUsed, dec.NextState.MaxRounds, len(dec.Remediations)))
	case acceptance.ActionEscalate:
		next := model.EpicCloseout{
			Epic:              epicID,
			Stage:             model.CloseoutAcceptanceEscalated,
			AcceptanceStatus:  string(acceptance.StatusEscalated),
			AcceptanceHeadSHA: dec.NextState.HeadSHA,
			AcceptanceRound:   dec.NextState.RoundsUsed,
			Detail:            dec.NextState.EscalationReason,
		}
		if _, err := s.Store.Record(config.SchedulerRunID, events.EpicCloseoutUpdated, closeout.Data(next), events.ActorScheduler); err != nil {
			report.Errors = append(report.Errors, fmt.Sprintf("%s: cannot journal acceptance escalated stage: %v", epicID, err))
		}
		report.Add("acceptance-escalated", epicID, dec.NextState.EscalationReason)
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: acceptance escalated: %s", epicID, dec.NextState.EscalationReason))
	}
}
