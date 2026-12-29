// The primary checkout's short-lived LLM `main-sync` pane: spawned when
// Phase 13 cannot merge the base ref into the primary checkout
// deterministically (refresh.NeedsMainSync), watched every tick, auto-closed
// once the merge is in, and kept open for a human when it fails or times out.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/harness"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/refresh"
	"github.com/tehomio/lotan/internal/worker"
)

const (
	// mainSyncMaxConsecutiveFailures is the number of consecutive failed or
	// timed-out main-sync attempts on the same HEAD before the circuit breaker
	// opens and stops spawning new panes even as BaseSHA advances.
	mainSyncMaxConsecutiveFailures = 3

	// mainSyncRateWindow and mainSyncMaxSpawnsPerWindow cap the total number of
	// main-sync panes spawned within a sliding time window, regardless of
	// whether HEAD or BaseSHA moved.
	mainSyncRateWindow         = time.Hour
	mainSyncMaxSpawnsPerWindow = 3
)

// startMainSync hands a primary checkout that could not be merged
// deterministically to a bounded `main-sync` agent pane.
//
// AT MOST ONE is ever active: the state is folded from the `_scheduler`
// journal (Board.MainSync), so a restarted scheduler sees the pane its
// predecessor spawned and does not start a second. A (HEAD, base) SHA pair
// whose last attempt failed or timed out is BACKED OFF silently until either
// SHA moves — the same pair would fail the same way. A circuit breaker also
// caps consecutive failures on the same HEAD (mainSyncMaxConsecutiveFailures)
// and total spawns per sliding window (mainSyncMaxSpawnsPerWindow per
// mainSyncRateWindow), so advancing BaseSHA on a stuck primary checkout cannot
// trigger unbounded LLM pane spawns. A non-positive
// [refresh] main_sync_timeout_seconds disables the pane; the need is then
// only reported.
//
// Spawned with closeOnExit false, so an agent that gives up leaves its
// explanation on screen; reconcileMainSync closes the pane only on success.
// Every failure to spawn is reported rather than returned: a main-sync pane
// is a helper, never the reason a tick stops.
func (s *Scheduler) startMainSync(outcome refresh.Outcome, board model.Board, p *placer, report *TickReport) error {
	label := outcome.Target.Label
	ms := board.MainSync
	if ms != nil && ms.Active {
		return nil
	}
	if ms != nil && ms.BackedOffHead == outcome.HeadSHA && ms.BackedOffBase == outcome.BaseSHA {
		return nil
	}
	if reason := mainSyncCircuitBreakerReason(ms, outcome.HeadSHA, s.Clock()); reason != "" {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: main-sync circuit breaker open (%s); resolve %s manually in %s",
			label, reason, s.Config.Worktree.BaseRef, s.Config.RepoRoot))
		return nil
	}
	if s.Config.Refresh.MainSyncTimeoutSeconds <= 0 {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: needs a manual merge of %s (%s); the main-sync pane is disabled "+
				"([refresh] main_sync_timeout_seconds <= 0)",
			label, s.Config.Worktree.BaseRef, outcome.Detail))
		return nil
	}
	fail := func(err error) error {
		report.Errors = append(report.Errors, fmt.Sprintf(
			"%s: needs a merge of %s (%s), but could not spawn the main-sync pane: %v",
			label, s.Config.Worktree.BaseRef, outcome.Detail, err))
		return nil
	}
	if p == nil {
		return fail(errors.New("no worker tab to place it in"))
	}
	argv, err := s.mainSyncArgv(outcome)
	if err != nil {
		return fail(err)
	}
	if s.Mux.Layout().TypesLaunchIntoShell {
		if err := multiplexer.LaunchSafe(argv, s.Config.RepoRoot); err != nil {
			return fail(err)
		}
	}
	tabID, err := p.place(report)
	if err != nil {
		return fail(err)
	}
	paneID, err := s.Mux.NewPane(tabID, MainSyncPaneName, argv, s.Config.RepoRoot, false)
	if err != nil {
		p.failed(tabID)
		return fail(err)
	}
	p.placed(tabID)
	if _, err := s.Store.Record(config.SchedulerRunID, events.MainSyncStarted, map[string]any{
		"pane_id":  paneID,
		"head_sha": outcome.HeadSHA,
		"base_sha": outcome.BaseSHA,
		"base_ref": s.Config.Worktree.BaseRef,
		"reason":   outcome.JournalReason(),
	}, events.ActorScheduler); err != nil {
		// Unjournalled, the pane would be invisible to the single-active
		// guard and a second one would follow next interval: close it.
		_ = s.Mux.ClosePane(paneID, "")
		return err
	}
	report.Add(MainSyncStartedKind, "", fmt.Sprintf(
		"%s: spawned main-sync pane %s (%s)", label, paneID, outcome.Detail))
	return nil
}

// mainSyncCircuitBreakerReason returns a non-empty reason when the circuit
// breaker blocks a new main-sync spawn: either consecutive failures on the same
// HEAD have reached mainSyncMaxConsecutiveFailures, or spawns within the
// sliding mainSyncRateWindow have reached mainSyncMaxSpawnsPerWindow.
func mainSyncCircuitBreakerReason(ms *model.MainSyncState, headSHA string, now time.Time) string {
	if ms == nil {
		return ""
	}
	if ms.ConsecutiveFailures >= mainSyncMaxConsecutiveFailures &&
		(ms.BackedOffHead == "" || ms.BackedOffHead == headSHA) {
		return fmt.Sprintf("%d consecutive failures on %s", ms.ConsecutiveFailures, shortSHA(headSHA))
	}
	recent := 0
	for _, raw := range ms.RecentSpawns {
		ts, ok := events.ParseTS(raw)
		if !ok {
			continue
		}
		if elapsed := now.Sub(ts); elapsed >= 0 && elapsed < mainSyncRateWindow {
			recent++
		}
	}
	if recent >= mainSyncMaxSpawnsPerWindow {
		return fmt.Sprintf("%d spawns in the last %s", recent, mainSyncRateWindow)
	}
	return ""
}

// mainSyncArgv is the agent argv of a `main-sync` pane: the repo's [worker]
// command — its executable, flags and resolved {model}/{effort} — with its
// LAST argument, the workflow prompt by convention, replaced by the bounded
// merge-only prompt. A command with no prompt slot (one word, or agy flags
// only) gets the prompt appended (withMainSyncPrompt). It runs on
// the first listed harness ([worker] harnesses[0]) and its profile command.
// The argv is not wrapped (no bead or run belongs to the pane), except on
// agy, where `worker --oneshot` drives the ACP session (mainSyncOneshotArgv).
func (s *Scheduler) mainSyncArgv(outcome refresh.Outcome) ([]string, error) {
	command, err := s.Config.RequireWorkerCommand()
	if err != nil {
		return nil, err
	}
	prompt := templateLiteral(mainSyncPrompt(s.Config, outcome))
	first := s.Config.Worker.HarnessList()[0]
	tmpl, err := withMainSyncPrompt(first, command, prompt)
	if err != nil {
		return nil, err
	}
	pm, err := s.buildPaneModelOn(events.WorkflowBuild, "", first)
	if err != nil {
		return nil, err
	}
	fields, err := s.workerSubstitutions(tmpl[1:], MainSyncPaneName, MainSyncPaneName, s.Config.RepoRoot, "",
		events.WorkflowBuild, pm.Model, pm.Effort)
	if err != nil {
		return nil, err
	}
	fields["external_ref"] = ""
	fields["base_branch"] = refresh.BranchOf(s.Config.Worktree.BaseRef)
	adapter, err := harness.For(first)
	if err != nil {
		return nil, errs.Configf("[worker] harness: %v", err)
	}
	lc := harness.LaunchContext{
		Fields: fields, Provider: pm.launchProvider(), Persona: pm.Persona, Roots: s.assetRoots(),
	}
	lc.Model, lc.Effort = pm.Model, pm.Effort
	agent, _, err := adapter.BuildLaunch(tmpl, lc)
	if err != nil || adapter.Kind() != harness.KindAgy {
		return agent, err
	}
	// `agy acp` speaks ACP on stdio, so on agy the pane runs it through
	// `worker --oneshot`, which drives one ACP session and exits with it.
	return s.mainSyncOneshotArgv(first, agent)
}

// withMainSyncPrompt is command with its prompt slot — the last argument —
// replaced by prompt, or prompt appended when command has no prompt slot: a
// one-word command, or an agy command (`agy acp [flags]`) whose arguments are
// all flags, as harness.ParseAgyACPWorkerArgv reads them.
func withMainSyncPrompt(harnessName string, command []string, prompt string) ([]string, error) {
	tmpl := slices.Clone(command)
	hasSlot := len(tmpl) > 1
	if a, err := harness.For(harnessName); err == nil && a.Kind() == harness.KindAgy {
		spec, err := harness.ParseAgyACPWorkerArgv(tmpl)
		if err != nil {
			return nil, errs.Configf("[worker] command: %v", err)
		}
		hasSlot = spec.InitialPrompt != ""
	}
	if hasSlot {
		tmpl[len(tmpl)-1] = prompt
		return tmpl, nil
	}
	return append(tmpl, prompt), nil
}

// mainSyncOneshotArgv wraps agent in `<wrapper> --repo R --state-dir S worker
// --oneshot --harness h -- agent...` (no --run: main-sync has no bead run).
func (s *Scheduler) mainSyncOneshotArgv(harnessName string, agent []string) ([]string, error) {
	wrapper := s.Config.Worker.Wrapper
	if len(wrapper) == 0 {
		exe, err := spawnExePath()
		if err != nil {
			return nil, err
		}
		wrapper = []string{exe}
	}
	argv := slices.Clone([]string(wrapper))
	argv = append(argv,
		"--repo", s.Config.RepoRoot,
		"--state-dir", s.Config.StateDir,
		"worker",
		"--"+worker.FlagOneshot,
		"--"+worker.FlagHarness, harnessName,
		"--",
	)
	return append(argv, agent...), nil
}

// templateLiteral escapes text for the [worker] command template grammar,
// where "{" and "}" are doubled to stay literal.
func templateLiteral(text string) string {
	return strings.NewReplacer("{", "{{", "}", "}}").Replace(text)
}

// mainSyncPrompt is the bounded, merge-only task a `main-sync` agent is
// given: merge the base ref into the primary checkout, keep a human's local
// edits, never rewrite or force anything, and exit non-zero when it cannot.
func mainSyncPrompt(cfg config.Config, outcome refresh.Outcome) string {
	base := cfg.Worktree.BaseRef
	return fmt.Sprintf(
		"You are the lotan main-sync agent. Your ONLY task: merge %[1]s into the primary checkout at %[2]s, "+
			"which is %[3]d commit(s) behind and could not be merged automatically (%[4]s). "+
			"Work only in %[2]s. First inspect `git status` and `git log --oneline HEAD..%[1]s`. "+
			"Preserve every local human edit (commit nothing of theirs; stash and re-apply if needed). "+
			"Never run git reset --hard, git rebase, git push, or git push --force, and never discard changes. "+
			"Run `git merge --no-edit %[1]s`, resolve conflicts keeping the intent of both sides, and commit the merge. "+
			"Then verify `git merge-base --is-ancestor %[5]s HEAD` succeeds and no MERGE_HEAD remains, and exit with status 0. "+
			"If you cannot resolve it safely, run `git merge --abort`, explain why in this pane, and exit non-zero.",
		base, cfg.RepoRoot, outcome.Commits, outcome.Detail, outcome.BaseSHA)
}

// reconcileMainSync watches the active `main-sync` pane, every tick and
// before Phase 13, so its end is seen promptly rather than at the next fetch
// interval. Three ends, checked in this order:
//
//   - MERGED (the base SHA it was spawned for is an ancestor of HEAD and no
//     merge, rebase, cherry-pick or revert is in progress): the pane is
//     closed and main_sync.completed journalled.
//   - TIMED OUT ([refresh] main_sync_timeout_seconds since it started): the
//     pane is KEPT OPEN for a human, main_sync.failed (outcome "timeout")
//     journalled and the tick reports an error.
//   - GONE (closed or exited without the merge): main_sync.failed (outcome
//     "failed") journalled and the tick reports an error.
//
// A failed attempt backs the (HEAD, base) pair off (see startMainSync).
// Everything is read from the `_scheduler` journal's fold, so a restarted
// scheduler resumes watching the same pane.
//
// ended reports that the attempt was journalled as finished (and its pane
// possibly closed), so the caller's boards and snapshot are stale.
func (s *Scheduler) reconcileMainSync(
	full model.Board, snapshot multiplexer.Snapshot, homePaneID *string, report *TickReport,
) (ended bool, err error) {
	ms := full.MainSync
	if ms == nil || !ms.Active {
		return false, nil
	}
	span := fmt.Sprintf("%s..%s", shortSHA(ms.HeadSHA), shortSHA(ms.BaseSHA))
	if newHead, merged := s.primaryMerged(ms.BaseSHA); merged {
		if _, present := snapshot.Pane(ms.PaneID); present && (homePaneID == nil || *homePaneID != ms.PaneID) {
			home := ""
			if homePaneID != nil {
				home = *homePaneID
			}
			if err := s.Mux.ClosePane(ms.PaneID, home); err != nil && !errors.Is(err, errs.ErrScheduler) {
				return false, err
			}
		}
		if _, err := s.Store.Record(config.SchedulerRunID, events.MainSyncCompleted, map[string]any{
			"pane_id": ms.PaneID, "head_sha": ms.HeadSHA, "base_sha": ms.BaseSHA, "new_head_sha": newHead,
		}, events.ActorScheduler); err != nil {
			return false, err
		}
		report.Add(MainSyncCompletedKind, "", fmt.Sprintf(
			"%s: main-sync completed (%s -> %s)", refresh.RepoLabel, shortSHA(ms.HeadSHA), shortSHA(newHead)))
		return true, nil
	}
	timeout := s.Config.Refresh.MainSyncTimeoutSeconds
	if started, ok := events.ParseTS(ms.StartedAt); ok && timeout > 0 && totalSeconds(s.Clock(), started) >= timeout {
		return true, s.failMainSync(ms, "timed out", "timeout", fmt.Sprintf(
			"%s: main-sync pane %s timed out after %gs (%s); pane kept open for inspection",
			refresh.RepoLabel, ms.PaneID, timeout, span), report)
	}
	if _, present := snapshot.Pane(ms.PaneID); !present {
		return true, s.failMainSync(ms, "pane exited before merge completed", "failed", fmt.Sprintf(
			"%s: main-sync pane %s exited without completing merge (%s)",
			refresh.RepoLabel, ms.PaneID, span), report)
	}
	return false, nil
}

// failMainSync journals a failed attempt — which backs its SHA pair off —
// and reports it. The pane is never closed here.
func (s *Scheduler) failMainSync(ms *model.MainSyncState, reason, outcome, message string, report *TickReport) error {
	if _, err := s.Store.Record(config.SchedulerRunID, events.MainSyncFailed, map[string]any{
		"pane_id": ms.PaneID, "head_sha": ms.HeadSHA, "base_sha": ms.BaseSHA, "reason": reason, "outcome": outcome,
	}, events.ActorScheduler); err != nil {
		return err
	}
	report.Add(MainSyncFailedKind, "", message)
	report.Errors = append(report.Errors, message)
	return nil
}

// primaryMerged reports whether baseSHA is an ancestor of the primary
// checkout's HEAD with no git operation half-done, and what HEAD is. Any git
// call that cannot answer reads as not merged: the pane stays and is judged
// again next tick.
func (s *Scheduler) primaryMerged(baseSHA string) (string, bool) {
	if baseSHA == "" || strings.HasPrefix(baseSHA, "-") {
		return "", false
	}
	git := func(args ...string) (string, bool) {
		argv := append([]string{refresh.GitBin, "-C", s.Config.RepoRoot}, args...)
		result, err := s.Runner.Run(argv, process.Options{NoCheck: true})
		if err != nil || !result.OK() {
			return "", false
		}
		return strings.TrimSpace(result.Stdout), true
	}
	if _, ok := git("merge-base", "--is-ancestor", baseSHA, "HEAD"); !ok {
		return "", false
	}
	gitDir, ok := git("rev-parse", "--absolute-git-dir")
	if !ok {
		return "", false
	}
	for _, marker := range refresh.InProgressMarkers {
		if _, err := os.Stat(filepath.Join(gitDir, marker)); err == nil {
			return "", false
		}
	}
	head, ok := git("rev-parse", "HEAD")
	if !ok {
		return "", false
	}
	return head, true
}
