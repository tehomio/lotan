// The epic closeout gate: before the scheduler closes a finished epic whose
// epic/<id> integration branch exists (or whose closeout is already in
// flight), the branch must have landed on the default branch through one
// integration pull request and the resolved lifecycle [release] mode must
// have confirmed the release. The scheduler never merges anything: it opens
// the integration pull request, watches it and the release workflows, and
// journals each stage change as epic.closeout_updated on its own run, so the
// supervisor (and the Hub) can see what the closeout is waiting for.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/journalotel"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/refresh"
	"github.com/tehomio/lotan/internal/selection"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/worker"
	"github.com/tehomio/lotan/internal/worktrees"
)

// EpicIntegrationKind is the action kind the close passes report while a
// finished epic is held open for its integration branch: subject = the epic
// id, detail = the pull request opened or still awaiting its merge.
const EpicIntegrationKind = "epic-integration"

// EpicCloseoutKind is the action kind the close passes report while a
// finished epic is held open in a release stage (or a failed closeout):
// subject = the epic id, detail = the stage and what it waits for.
const EpicCloseoutKind = "epic-closeout"

// The epic.closeout_cleared reasons the scheduler writes.
const (
	closeoutClearedClosed         = "closed"
	closeoutClearedOpenSpecActive = "openspec-active"
	closeoutClearedNothingAhead   = "nothing-to-integrate"
	closeoutClearedBranchGone     = "branch-deleted-unmerged"
	closeoutClearedNotFound       = "not-found"
)

// The release modes lifecycleconfig.ResolveRelease resolves.
const (
	releaseModeNone          = "none"
	releaseModeReleasePlease = "release-please"
	releaseModeWorkflow      = "workflow"
	releaseModeCommand       = "command"
)

// defaultReleasePleaseWorkflow is the release-please workflow name when the
// lifecycle names none.
const defaultReleasePleaseWorkflow = "release-please"

// defaultReleaseTimeout applies when the resolved timeout is not positive.
const defaultReleaseTimeout = 45 * time.Minute

// releaseProbeTimeout bounds one `command` release probe.
const releaseProbeTimeout = 60 * time.Second

// releaseProbePending is the probe exit status that means "not yet".
const releaseProbePending = 75

// releasePRListLimit is how many pull requests into the default branch one
// Release Please lookup reads.
const releasePRListLimit = 30

// closeFacts is what a passed closeout gate knows that epic.closed carries.
type closeFacts struct {
	prNumber   int
	mergeSHA   string
	releaseTag string
}

// closeoutRun is one holdForCloseout call's working state.
type closeoutRun struct {
	s      *Scheduler
	rec    beads.Record
	prev   model.EpicCloseout
	active bool
	out    *epicCloseOutcome
	report *TickReport

	base, remote, head, defaultBranch, repo string

	fetched bool
	err     error
}

// holdForCloseout is the closeout gate every epic close passes through, in
// the drain and backlog passes alike. hold is true while rec must stay open;
// engaged is true when the gate went past its fast path (an epic/<id> branch
// or an active closeout exists), so the caller re-checks the OpenSpec guard
// fresh before closing. Only a journal write failure is returned.
//
// Fast path: no closeout in flight and no epic/<id> on the remote holds
// nothing and asks GitHub nothing.
//
// With the branch on the remote: an open integration pull request holds
// (stage pr-open, with its CI). Otherwise the remote is fetched and the
// branch's commits ahead of base_ref counted. A merged pull request whose
// head is the branch tip (or unknown, or nothing is ahead) is the merge, and
// the release is confirmed next. Nothing ahead closes. A pull request closed
// unmerged with work still ahead holds as release-failed rather than
// opening a duplicate. Otherwise (no pull request, or the branch advanced
// past an older merged one) a pull request is opened with a derived
// Conventional Commit title and holds.
//
// With the branch gone but a closeout in flight: a recorded merge SHA, or a
// merged pull request for the branch, goes on to the release; a branch
// deleted unmerged clears the closeout and closes.
//
// Any step that cannot be answered is reported and holds: closing over
// unmerged or unreleased work is the one wrong answer.
func (s *Scheduler) holdForCloseout(
	rec beads.Record, full model.Board, out *epicCloseOutcome, report *TickReport,
) (hold, engaged bool, err error) {
	c, herr := s.newCloseoutRun(rec, full, out, report)
	if herr != nil {
		report.Errors = append(report.Errors, fmt.Sprintf("epic %s: %v — held open this tick", rec.ID, herr))
		return true, true, nil
	}
	tip, exists, terr := s.remoteBranchTip(c.remote, c.head)
	if terr != nil {
		return c.fail("cannot ask %s whether %s exists: %v", c.remote, c.head, terr), true, nil
	}
	if !exists && !c.active {
		return false, false, nil
	}
	if exists {
		hold = c.integrate(tip)
	} else {
		hold = c.afterBranchGone()
	}
	return hold, true, c.err
}

func (s *Scheduler) newCloseoutRun(rec beads.Record, full model.Board, out *epicCloseOutcome, report *TickReport) (*closeoutRun, error) {
	prev, active := full.EpicCloseouts[rec.ID]
	base := s.Config.Worktree.BaseRef
	head, err := worktrees.EpicBranchName(&s.Config, rec.ID)
	if err != nil {
		return nil, err
	}
	return &closeoutRun{
		s: s, rec: rec, prev: prev, active: active, out: out, report: report,
		base: base, remote: worktrees.RemoteOf(base), head: head,
		defaultBranch: refresh.BranchOf(base), repo: s.Config.RepoRoot,
	}, nil
}

// integrate is the gate with epic/<id> on the remote at tip.
func (c *closeoutRun) integrate(tip string) bool {
	s := c.s
	if s.Forge == nil {
		return c.fail("%s exists but no forge can tell whether it merged", c.head)
	}
	pr := s.Forge.PullRequestForBranch(c.head)
	if pr != nil && pr.State == model.PrOpen {
		ci := s.Forge.CIState(pr.HeadSHA, c.head)
		c.upsert(model.EpicCloseout{
			Stage: model.CloseoutPROpen, PRNumber: int(pr.Number), PRURL: pr.URL, PRCI: string(ci),
		})
		return c.hold(EpicIntegrationKind, integrationPRDetail(pr.Number, c.head, c.defaultBranch)+" is not yet merged")
	}
	if !c.fetch() {
		return true
	}
	ahead, ok := c.ahead()
	if !ok {
		return true
	}
	if pr != nil && pr.Merged() && (ahead == 0 || pr.HeadSHA == "" || tip == pr.HeadSHA) {
		return c.release(int(pr.Number), pr.URL, pr.MergeSHA)
	}
	if ahead == 0 {
		if c.active && c.prev.MergeSHA != "" {
			return c.release(c.prev.PRNumber, c.prev.PRURL, c.prev.MergeSHA)
		}
		c.clear(closeoutClearedNothingAhead)
		return false
	}
	if pr != nil && pr.State == model.PrClosed {
		detail := fmt.Sprintf("epic integration PR #%d was closed without merging", pr.Number)
		return c.stage(model.EpicCloseout{
			Stage: model.CloseoutReleaseFailed, PRNumber: int(pr.Number), PRURL: pr.URL, Detail: detail,
		})
	}
	return c.openPR(ahead)
}

// afterBranchGone is the gate with a closeout in flight and no epic/<id> on
// the remote (GitHub deletes a merged head branch, or a person deleted it).
func (c *closeoutRun) afterBranchGone() bool {
	if c.prev.MergeSHA != "" {
		return c.release(c.prev.PRNumber, c.prev.PRURL, c.prev.MergeSHA)
	}
	if c.s.Forge == nil {
		return c.fail("closeout of %s is in flight but no forge can tell whether it merged", c.head)
	}
	if pr := c.s.Forge.PullRequestForBranch(c.head); pr != nil && pr.Merged() {
		return c.release(int(pr.Number), pr.URL, pr.MergeSHA)
	}
	c.clear(closeoutClearedBranchGone)
	return false
}

// openPR opens the integration pull request for a branch ahead commits
// ahead of base_ref, carrying the lifecycle's ready_for_review reviewers, teams
// and labels (a refused assignment is reported; the pull request stands), and
// holds.
func (c *closeoutRun) openPR(ahead int) bool {
	title := c.rec.Title
	if title == "" {
		title = c.rec.ID
	}
	prTitle := c.s.deriveEpicPRTitle(c.rec.ID, title, c.base, c.remote+"/"+c.head)
	body := fmt.Sprintf("Integration pull request for epic %s: lands %s (%d commit(s) ahead) on %s.\n\n"+
		"The scheduler holds %s open until this pull request is merged and its release is confirmed.",
		c.rec.ID, c.head, ahead, c.defaultBranch, c.rec.ID)
	ready := c.s.readyForReview(c.report)
	pr, err := c.s.Forge.CreatePullRequest(forge.CreatePROptions{
		Head: c.head, Base: c.defaultBranch, Title: prTitle, Body: body,
		Reviewers: readyStrings(ready, "reviewers"), Teams: readyStrings(ready, "teams"), Labels: readyStrings(ready, "labels"),
	})
	var metadataErr *forge.MetadataError
	if errors.As(err, &metadataErr) && pr != nil {
		c.report.Errors = append(c.report.Errors, fmt.Sprintf("epic %s: %v", c.rec.ID, err))
	} else if err != nil {
		return c.fail("cannot open the integration pull request %s -> %s: %v", c.head, c.defaultBranch, err)
	}
	c.upsert(model.EpicCloseout{
		Stage: model.CloseoutPROpen, PRNumber: int(pr.Number), PRURL: pr.URL, PRCI: string(pr.CI),
	})
	return c.hold(EpicIntegrationKind,
		"opened "+integrationPRDetail(pr.Number, c.head, c.defaultBranch)+"; held open until it is merged")
}

// release is the release confirmation for an integration pull request
// (number, url) merged at mergeSHA ("" when GitHub did not say). It answers
// false once the resolved [release] mode confirms the release.
func (c *closeoutRun) release(number int, url, mergeSHA string) bool {
	if !c.fetch() {
		return true
	}
	next := model.EpicCloseout{PRNumber: number, PRURL: url, MergeSHA: mergeSHA}
	rel, err := c.resolveRelease()
	if err != nil {
		next.Stage = model.CloseoutReleaseFailed
		next.Detail = "cannot resolve the lifecycle [release] mode: " + err.Error()
		return c.stage(next)
	}
	next.ReleaseMode = rel.Value
	if rel.Value == releaseModeNone {
		c.passed(next)
		return false
	}
	if next.MergeSHA == "" {
		sha, ok := c.revParse(c.base)
		if !ok {
			return true
		}
		next.MergeSHA = sha
	}
	switch rel.Value {
	case releaseModeReleasePlease:
		return c.releasePlease(next, rel)
	case releaseModeWorkflow:
		return c.releaseWorkflows(next, rel)
	case releaseModeCommand:
		return c.releaseCommand(next, rel)
	default:
		next.Stage = model.CloseoutReleaseFailed
		next.Detail = fmt.Sprintf("unknown release mode %q", rel.Value)
		return c.stage(next)
	}
}

// resolveRelease is the [release] policy for the epic's labels. In stealth the
// checkout is untrusted and never read: the repository layer and its overlay
// are skipped whether or not the scheduler carries resolved roots.
func (c *closeoutRun) resolveRelease() (lifecycleconfig.Release, error) {
	stealth := c.s.Config.Repo.Mode == config.RepoModeStealth
	switch {
	case c.s.Roots != nil:
		repoRoot := c.repo
		if stealth {
			repoRoot = ""
		}
		return lifecycleconfig.ResolveReleaseLayered(lifecycleconfig.ResolveOptions{
			CoreRoot:    c.s.Roots.CoreRoot,
			GlobalDir:   c.s.Roots.GlobalDir,
			RepoRoot:    repoRoot,
			RepoHomeDir: c.s.Roots.RepoHomeDir,
			Labels:      c.rec.Labels,
		})
	case stealth:
		layout, err := config.ResolveLayout(c.repo)
		if err != nil {
			return lifecycleconfig.Release{}, err
		}
		return lifecycleconfig.ResolveReleaseLayered(lifecycleconfig.ResolveOptions{
			CoreRoot:    config.UserAssetsDir(layout.HomeDir),
			GlobalDir:   filepath.Join(layout.HomeDir, fspath.AppDirName),
			RepoHomeDir: layout.RepoDir,
			Labels:      c.rec.Labels,
		})
	}
	return lifecycleconfig.ResolveRelease(c.repo, c.rec.Labels)
}

// releasePlease confirms a release-please release: the release-please run
// on the merge commit, then the Release Please pull request covering it,
// then the release-please run on that pull request's merge commit.
func (c *closeoutRun) releasePlease(next model.EpicCloseout, rel lifecycleconfig.Release) bool {
	wf := rel.WorkflowName.Value
	if wf == "" {
		wf = defaultReleasePleaseWorkflow
	}
	next.ReleasePRMerge = rel.ReleasePRMerge.Value
	if c.active && c.prev.MergeSHA == next.MergeSHA && c.prev.ReleasePRMergeSHA != "" {
		next.ReleasePRNumber, next.ReleasePRURL = c.prev.ReleasePRNumber, c.prev.ReleasePRURL
		next.ReleasePRMergeSHA = c.prev.ReleasePRMergeSHA
		return c.releaseRun(next, rel, wf)
	}
	if c.s.Forge == nil {
		return c.fail("no forge can check the %s workflow on %s", wf, next.MergeSHA)
	}
	runs, ok := c.s.Forge.WorkflowRunsForSHA(next.MergeSHA)
	if !ok {
		return c.fail("cannot list the workflow runs on %s", next.MergeSHA)
	}
	run := newestRun(runs, wf)
	if run == nil {
		return c.wait(next, rel, model.CloseoutAwaitingReleasePR, "the "+wf+" workflow on the integration merge")
	}
	next.ReleaseRunID, next.ReleaseRunURL = strconv.FormatInt(run.DatabaseID, 10), run.URL
	if run.Status != "completed" {
		next.Stage = model.CloseoutAwaitingReleasePR
		return c.stage(next)
	}
	if !slices.Contains([]string{"success", "skipped", "neutral"}, run.Conclusion) {
		next.Stage = model.CloseoutReleaseFailed
		next.Detail = fmt.Sprintf("the %s workflow run %d on the integration merge concluded %s", wf, run.DatabaseID, run.Conclusion)
		return c.stage(next)
	}
	prs, ok := c.s.Forge.PullRequestsForBase(c.defaultBranch, "all", releasePRListLimit)
	if !ok {
		return c.fail("cannot list the pull requests into %s", c.defaultBranch)
	}
	covering, open, ok := c.releasePleasePRs(prs, next.MergeSHA)
	if !ok {
		return true
	}
	if covering != nil {
		next.ReleasePRNumber, next.ReleasePRURL = int(covering.Number), covering.URL
		next.ReleasePRMergeSHA = covering.MergeSHA
		next.ReleaseRunID, next.ReleaseRunURL = "", ""
		return c.releaseRun(next, rel, wf)
	}
	if open != nil {
		next.ReleasePRNumber, next.ReleasePRURL = int(open.Number), open.URL
		next.PRCI = string(c.s.Forge.CIState(open.HeadSHA, open.HeadRefName))
		next.Stage = model.CloseoutAwaitingReleasePR
		return c.stage(next)
	}
	// release-please succeeded on the merge and no Release Please pull
	// request covers it: the epic's commits released nothing.
	c.passed(next)
	return false
}

// releasePleasePRs picks, from prs, the earliest-merged Release Please pull
// request whose merge commit descends from mergeSHA (covering) and the
// first open one. ok is false when an ancestry check could not be answered.
func (c *closeoutRun) releasePleasePRs(
	prs []github.PullRequestRef, mergeSHA string,
) (covering, open *github.PullRequestRef, ok bool) {
	for i := range prs {
		pr := prs[i]
		if !isReleasePleasePR(pr, c.defaultBranch) {
			continue
		}
		switch {
		case pr.State == model.PrMerged && pr.MergeSHA != "":
			descends, answered := c.isAncestor(mergeSHA, pr.MergeSHA)
			if !answered {
				return nil, nil, false
			}
			if descends && (covering == nil || pr.MergedAt.Before(covering.MergedAt)) {
				covering = &pr
			}
		case pr.State == model.PrOpen && open == nil:
			open = &pr
		}
	}
	return covering, open, true
}

// isReleasePleasePR reports whether pr is a Release Please pull request into
// defaultBranch: its head is release-please's branch, or it carries an
// autorelease label.
func isReleasePleasePR(pr github.PullRequestRef, defaultBranch string) bool {
	if strings.HasPrefix(pr.HeadRefName, "release-please--branches--"+defaultBranch) {
		return true
	}
	return slices.ContainsFunc(pr.Labels, func(l string) bool {
		return l == "autorelease: pending" || l == "autorelease: tagged"
	})
}

// releaseRun confirms the release workflow wf on the Release Please merge
// commit next.ReleasePRMergeSHA. The newest run decides, so a successful
// re-run recovers a failed one.
func (c *closeoutRun) releaseRun(next model.EpicCloseout, rel lifecycleconfig.Release, wf string) bool {
	sha := next.ReleasePRMergeSHA
	if c.s.Forge == nil {
		return c.fail("no forge can check the %s workflow on %s", wf, sha)
	}
	runs, ok := c.s.Forge.WorkflowRunsForSHA(sha)
	if !ok {
		return c.fail("cannot list the workflow runs on %s", sha)
	}
	run := newestRun(runs, wf)
	if run == nil {
		return c.wait(next, rel, model.CloseoutAwaitingRelease, "the "+wf+" workflow on the release merge")
	}
	next.ReleaseRunID, next.ReleaseRunURL = strconv.FormatInt(run.DatabaseID, 10), run.URL
	if run.Status != "completed" {
		next.Stage = model.CloseoutAwaitingRelease
		return c.stage(next)
	}
	if run.Conclusion != "success" {
		next.Stage = model.CloseoutReleaseFailed
		next.Detail = fmt.Sprintf("the %s workflow run %d on the release merge concluded %s", wf, run.DatabaseID, run.Conclusion)
		return c.stage(next)
	}
	next.ReleaseTag = c.releaseTag(sha)
	c.passed(next)
	return false
}

// releaseWorkflows confirms a workflow-mode release: the newest run of every
// named workflow on the merge commit must conclude success.
func (c *closeoutRun) releaseWorkflows(next model.EpicCloseout, rel lifecycleconfig.Release) bool {
	if c.s.Forge == nil {
		return c.fail("no forge can list the workflow runs on %s", next.MergeSHA)
	}
	runs, ok := c.s.Forge.WorkflowRunsForSHA(next.MergeSHA)
	if !ok {
		return c.fail("cannot list the workflow runs on %s", next.MergeSHA)
	}
	var pending []string
	for _, name := range rel.Workflows.Value {
		run := newestRun(runs, name)
		switch {
		case run == nil || run.Status != "completed":
			pending = append(pending, name)
		case run.Conclusion != "success":
			next.ReleaseRunID, next.ReleaseRunURL = strconv.FormatInt(run.DatabaseID, 10), run.URL
			next.Stage = model.CloseoutReleaseFailed
			next.Detail = fmt.Sprintf("the %s workflow run %d on the integration merge concluded %s", name, run.DatabaseID, run.Conclusion)
			return c.stage(next)
		}
	}
	if len(pending) > 0 {
		return c.wait(next, rel, model.CloseoutAwaitingRelease, "workflow(s) "+strings.Join(pending, ", "))
	}
	c.passed(next)
	return false
}

// releaseCommand confirms a command-mode release by running the read-only
// probe: exit 0 confirms, exit 75 is pending, anything else fails (and is
// retried every tick, so a later exit 0 recovers).
func (c *closeoutRun) releaseCommand(next model.EpicCloseout, rel lifecycleconfig.Release) bool {
	command := ""
	if rel.Command.Value != nil {
		command = *rel.Command.Value
	}
	// The command runs on the operator's host, so it must come from the
	// operator's own files; the resolver already refuses anything else.
	if rel.Command.Source != lifecycleconfig.Global && rel.Command.Source != lifecycleconfig.HomeLocal {
		next.Stage = model.CloseoutReleaseFailed
		next.Detail = "refusing to run the release probe: release.command does not come from ~/.shachar/lifecycle.toml or the home-local layer"
		return c.stage(next)
	}
	ambient := c.s.AmbientEnv
	if ambient == nil {
		ambient = os.Environ
	}
	env := worker.ScrubEnv(ambient(), c.s.Config.Worker.EnvPolicy)
	maps.Copy(env, map[string]string{
		"SHACHAR_EPIC_ID":        c.rec.ID,
		"SHACHAR_MERGE_SHA":      next.MergeSHA,
		"SHACHAR_DEFAULT_BRANCH": c.defaultBranch,
		"SHACHAR_PR_NUMBER":      strconv.Itoa(next.PRNumber),
		"SHACHAR_PR_URL":         next.PRURL,
	})
	result, err := c.s.runner().Run([]string{"sh", "-c", command},
		process.Options{Cwd: c.repo, Timeout: releaseProbeTimeout, NoCheck: true, Env: env})
	switch {
	case err == nil && result.ReturnCode == 0:
		c.passed(next)
		return false
	case err == nil && result.ReturnCode == releaseProbePending:
		return c.wait(next, rel, model.CloseoutAwaitingRelease, "the release probe")
	}
	tail := outputTail(result.Stderr + result.Stdout)
	if err != nil && tail == "" {
		tail = err.Error()
	}
	next.Stage = model.CloseoutReleaseFailed
	next.Detail = journalotel.ScrubText(fmt.Sprintf("the release probe exited %d: %s", result.ReturnCode, tail))
	return c.stage(next)
}

// outputTail is the last few hundred bytes of a probe's output, trimmed.
func outputTail(out string) string {
	const keep = 300
	out = strings.TrimSpace(out)
	if len(out) > keep {
		out = out[len(out)-keep:]
	}
	return out
}

// wait holds next in stage, waiting on what, until the release timeout has
// passed since the stage began; then it fails the closeout. A closeout that
// already timed out stays failed while what is still missing.
func (c *closeoutRun) wait(next model.EpicCloseout, rel lifecycleconfig.Release, stage model.CloseoutStage, what string) bool {
	timeout := time.Duration(rel.TimeoutMinutes.Value) * time.Minute
	if timeout <= 0 {
		timeout = defaultReleaseTimeout
	}
	timedOut := fmt.Sprintf("timed out after %s waiting for %s", timeout, what)
	now := c.s.Clock()
	since := now
	if c.active && c.prev.MergeSHA == next.MergeSHA {
		switch {
		case c.prev.Stage == stage:
			if t, ok := events.ParseTS(c.prev.StartedAt); ok {
				since = t
			}
		case c.prev.Stage == model.CloseoutReleaseFailed && c.prev.Detail == timedOut:
			since = now.Add(-timeout)
		}
	}
	next.Stage = stage
	next.Detail = "waiting for " + what
	if now.Sub(since) >= timeout {
		next.Stage = model.CloseoutReleaseFailed
		next.Detail = timedOut
	}
	return c.stage(next)
}

// newestRun is the run of workflow name with the highest database id, or nil.
func newestRun(runs []github.WorkflowRun, name string) *github.WorkflowRun {
	var newest *github.WorkflowRun
	for i := range runs {
		if runs[i].WorkflowName != name {
			continue
		}
		if newest == nil || runs[i].DatabaseID > newest.DatabaseID {
			newest = &runs[i]
		}
	}
	return newest
}

// passed records what epic.closed carries for a gate that confirmed.
func (c *closeoutRun) passed(next model.EpicCloseout) {
	c.out.facts[c.rec.ID] = closeFacts{prNumber: next.PRNumber, mergeSHA: next.MergeSHA, releaseTag: next.ReleaseTag}
}

// stage records next and reports it as an EpicCloseoutKind hold.
func (c *closeoutRun) stage(next model.EpicCloseout) bool {
	c.upsert(next)
	detail := string(next.Stage)
	if next.Detail != "" {
		detail += ": " + next.Detail
	}
	return c.hold(EpicCloseoutKind, detail)
}

// hold reports a held epic and holds.
func (c *closeoutRun) hold(kind, detail string) bool {
	c.report.Add(kind, c.rec.ID, detail)
	return true
}

// fail reports a question the gate could not answer and holds.
func (c *closeoutRun) fail(format string, args ...any) bool {
	c.report.Errors = append(c.report.Errors,
		fmt.Sprintf("epic %s: "+format+" — held open this tick", append([]any{c.rec.ID}, args...)...))
	return true
}

// upsert journals next as the epic's closeout unless it equals the one in
// flight (StartedAt, UpdatedAt and AlertedAt aside): a closeout is written
// only when it changes.
func (c *closeoutRun) upsert(next model.EpicCloseout) {
	next.Epic = c.rec.ID
	if c.active && sameCloseout(c.prev, next) {
		return
	}
	if _, err := c.s.Store.Record(config.SchedulerRunID, events.EpicCloseoutUpdated, closeoutData(next), events.ActorScheduler); err != nil {
		c.err = err
		return
	}
	c.out.touch(c.rec.ID)
}

// clear journals the end of the epic's closeout when one is in flight.
func (c *closeoutRun) clear(reason string) {
	if !c.active {
		return
	}
	if err := c.s.clearCloseout(c.rec.ID, reason, c.out); err != nil {
		c.err = err
	}
}

// clearCloseout journals epic.closeout_cleared for epic.
func (s *Scheduler) clearCloseout(epic, reason string, out *epicCloseOutcome) error {
	data := map[string]any{"epic": epic, "reason": reason}
	if _, err := s.Store.Record(config.SchedulerRunID, events.EpicCloseoutCleared, data, events.ActorScheduler); err != nil {
		return err
	}
	out.touch(epic)
	return nil
}

// sameCloseout compares two closeouts, ignoring the fold's timestamps.
func sameCloseout(a, b model.EpicCloseout) bool {
	a.StartedAt, a.UpdatedAt, a.AlertedAt = "", "", ""
	b.StartedAt, b.UpdatedAt, b.AlertedAt = "", "", ""
	return a == b
}

// closeoutData is next's epic.closeout_updated data: every non-empty field.
func closeoutData(next model.EpicCloseout) map[string]any {
	data := map[string]any{"epic": next.Epic, "stage": string(next.Stage)}
	for key, value := range map[string]string{
		"pr_url": next.PRURL, "pr_ci": next.PRCI, "merge_sha": next.MergeSHA,
		"release_mode": next.ReleaseMode, "release_pr_merge": next.ReleasePRMerge,
		"release_pr_url": next.ReleasePRURL, "release_pr_merge_sha": next.ReleasePRMergeSHA,
		"release_run_id": next.ReleaseRunID, "release_run_url": next.ReleaseRunURL,
		"release_tag": next.ReleaseTag, "detail": next.Detail,
	} {
		if value != "" {
			data[key] = value
		}
	}
	if next.PRNumber > 0 {
		data["pr_number"] = next.PRNumber
	}
	if next.ReleasePRNumber > 0 {
		data["release_pr_number"] = next.ReleasePRNumber
	}
	return data
}

// fetch fetches the remote once per gate run, reporting a failure.
func (c *closeoutRun) fetch() bool {
	if c.fetched {
		return true
	}
	if _, err := c.s.runner().Run([]string{worktrees.GitBin, "-C", c.repo, "fetch", c.remote, "--quiet"}, process.Options{}); err != nil {
		return c.fail("cannot fetch %s to compare %s with %s: %v", c.remote, c.head, c.base, err)
	}
	c.fetched = true
	return true
}

// ahead counts the branch's commits ahead of base_ref.
func (c *closeoutRun) ahead() (int, bool) {
	result, err := c.s.runner().Run([]string{
		worktrees.GitBin, "-C", c.repo, "rev-list", "--count", c.base + ".." + c.remote + "/" + c.head,
	}, process.Options{})
	if err != nil {
		c.fail("cannot count %s's commits ahead of %s: %v", c.head, c.base, err)
		return 0, false
	}
	n, perr := strconv.Atoi(strings.TrimSpace(result.Stdout))
	if perr != nil {
		c.fail("cannot count %s's commits ahead of %s: unreadable count %q", c.head, c.base, result.Stdout)
		return 0, false
	}
	return n, true
}

// revParse is ref's commit, reporting a failure.
func (c *closeoutRun) revParse(ref string) (string, bool) {
	result, err := c.s.runner().Run([]string{worktrees.GitBin, "-C", c.repo, "rev-parse", "--verify", ref + "^{commit}"}, process.Options{})
	sha := strings.TrimSpace(result.Stdout)
	if err != nil || sha == "" {
		c.fail("cannot read the merge commit from %s: %v", ref, err)
		return "", false
	}
	return sha, true
}

// isAncestor asks git whether ancestor is an ancestor of descendant;
// answered is false (and reported) when git could not say.
func (c *closeoutRun) isAncestor(ancestor, descendant string) (yes, answered bool) {
	result, err := c.s.runner().Run([]string{
		worktrees.GitBin, "-C", c.repo, "merge-base", "--is-ancestor", ancestor, descendant,
	}, process.Options{NoCheck: true})
	switch {
	case err == nil && result.ReturnCode == 0:
		return true, true
	case err == nil && result.ReturnCode == 1:
		return false, true
	}
	c.fail("cannot tell whether %s contains %s (exit %d): %v", descendant, ancestor, result.ReturnCode, err)
	return false, false
}

// releaseTag is the tag pointing at sha after fetching tags, or "".
func (c *closeoutRun) releaseTag(sha string) string {
	runner := c.s.runner()
	_, _ = runner.Run([]string{worktrees.GitBin, "-C", c.repo, "fetch", c.remote, "--tags", "--quiet"}, process.Options{NoCheck: true})
	result, err := runner.Run([]string{worktrees.GitBin, "-C", c.repo, "tag", "--points-at", sha}, process.Options{NoCheck: true})
	if err != nil || result.ReturnCode != 0 {
		return ""
	}
	tag, _, _ := strings.Cut(strings.TrimSpace(result.Stdout), "\n")
	return strings.TrimSpace(tag)
}

// runner is s.Runner, or process.Default for a Scheduler built without one.
func (s *Scheduler) runner() process.Runner {
	if s.Runner == nil {
		return process.Default
	}
	return s.Runner
}

// integrationPRDetail names an epic integration pull request.
func integrationPRDetail(number int64, head, base string) string {
	return fmt.Sprintf("epic integration PR #%d (%s -> %s)", number, head, base)
}

// remoteBranchTip reports branch's tip on remote, asking the remote itself:
// a local tracking ref can outlive a branch its merge deleted. `git
// ls-remote --exit-code` exits 2 when nothing matches; any other failure is
// an error, never "absent".
func (s *Scheduler) remoteBranchTip(remote, branch string) (tip string, exists bool, err error) {
	argv := []string{worktrees.GitBin, "-C", s.Config.RepoRoot, "ls-remote", "--exit-code", "--heads", remote, "refs/heads/" + branch}
	result, err := s.runner().Run(argv, process.Options{NoCheck: true})
	if err != nil {
		return "", false, err
	}
	if result.ReturnCode == lsRemoteNoMatch {
		return "", false, nil
	}
	if !result.OK() {
		return "", false, &process.CommandFailed{Result: result}
	}
	line, _, _ := strings.Cut(strings.TrimSpace(result.Stdout), "\n")
	tip, _, _ = strings.Cut(line, "\t")
	tip = strings.TrimSpace(tip)
	return tip, tip != "", nil
}

// lsRemoteNoMatch is `git ls-remote --exit-code`'s status for no matching ref.
const lsRemoteNoMatch = 2

// ccTypePrecedence is the Conventional Commit types an integration pull
// request title may take, highest precedence first.
var ccTypePrecedence = []string{"feat", "fix", "hotfix", "perf", "refactor", "build", "ci", "test", "docs", "chore"}

// ccSubject matches a Conventional Commit subject's type, scope and bang.
var ccSubject = regexp.MustCompile(`^(feat|fix|hotfix|perf|refactor|docs|ci|chore|test|build)(?:\([^)]*\))?(!)?:`)

// ccTitlePrefix is a leading Conventional Commit prefix on an epic title.
var ccTitlePrefix = regexp.MustCompile(`^(feat|fix|hotfix|perf|refactor|docs|ci|chore|test|build)(?:\([^)]*\))?!?:\s*`)

// deriveEpicPRTitle is the integration pull request title for epic id
// titled title: `<type>(<slug>)<bang>: <title>`, where type is the
// highest-precedence Conventional Commit type among the commits in
// base..ref (feat when none is recognized or the log cannot be read) and the
// bang is present when any commit is breaking.
func (s *Scheduler) deriveEpicPRTitle(id, title, base, ref string) string {
	best, breaking := len(ccTypePrecedence), false
	result, err := s.runner().Run([]string{
		worktrees.GitBin, "-C", s.Config.RepoRoot, "log", "--format=%s%x1f%b%x1e", base + ".." + ref,
	}, process.Options{NoCheck: true})
	if err == nil && result.ReturnCode == 0 {
		for entry := range strings.SplitSeq(result.Stdout, "\x1e") {
			subject, body, _ := strings.Cut(strings.TrimSpace(entry), "\x1f")
			if strings.Contains(body, "BREAKING CHANGE:") {
				breaking = true
			}
			m := ccSubject.FindStringSubmatch(strings.TrimSpace(subject))
			if m == nil {
				continue
			}
			if m[2] == "!" {
				breaking = true
			}
			best = min(best, slices.Index(ccTypePrecedence, m[1]))
		}
	}
	kind := "feat"
	if best < len(ccTypePrecedence) {
		kind = ccTypePrecedence[best]
	}
	bang := ""
	if breaking {
		bang = "!"
	}
	clean := strings.TrimSpace(ccTitlePrefix.ReplaceAllString(strings.TrimSpace(title), ""))
	if clean == "" {
		clean = id
	}
	return fmt.Sprintf("%s(%s)%s: %s", kind, worktrees.Slugify(id), bang, clean)
}

// closeoutAwareHold wraps the tick's OpenSpec guard for one close plan: an
// epic held only because its change is still active on base_ref is not held
// while its closeout is in flight (or, for root, while epic/<root> is ahead
// of base_ref), because the change is archived on the integration branch and
// lands with it. The gate holds such an epic behind its integration pull
// request instead, and re-checks the guard fresh after the merge.
func (s *Scheduler) closeoutAwareHold(full model.Board, root string, out *epicCloseOutcome, report *TickReport) selection.HoldFunc {
	pending := map[string]bool{}
	return func(rec beads.Record) (string, bool) {
		cause, verdict, held := out.guard(rec)
		if !held || verdict != verdictActive {
			return cause, held
		}
		if _, active := full.EpicCloseouts[rec.ID]; active {
			return "", false
		}
		if rec.ID != root {
			return cause, held
		}
		ahead, seen := pending[rec.ID]
		if !seen {
			ahead = s.integrationAhead(rec, full, out, report)
			pending[rec.ID] = ahead
		}
		if ahead {
			return "", false
		}
		return cause, held
	}
}

// integrationAhead reports whether epic/<rec.ID> is on the remote with
// commits ahead of base_ref. A question that cannot be answered answers
// false (the OpenSpec hold stands) and is reported.
func (s *Scheduler) integrationAhead(rec beads.Record, full model.Board, out *epicCloseOutcome, report *TickReport) bool {
	c, err := s.newCloseoutRun(rec, full, out, report)
	if err != nil {
		return false
	}
	_, exists, err := s.remoteBranchTip(c.remote, c.head)
	if err != nil || !exists {
		return false
	}
	if !c.fetch() {
		return false
	}
	n, ok := c.ahead()
	return ok && n > 0
}

// recheckOpenSpec is the fresh, uncached OpenSpec guard read after a gate
// that engaged let rec through (the remote was fetched, so base_ref now
// holds the merge). When the change is still active the epic is held: its
// closeout is cleared (reason openspec-active) and it joins out.held and
// out.holds under key, never out.deferred, so it is not re-polled on GitHub.
func (s *Scheduler) recheckOpenSpec(rec beads.Record, key string, full model.Board, out *epicCloseOutcome, report *TickReport) (held bool, err error) {
	cause, held := s.openSpecHold(report)(rec)
	if !held {
		return false, nil
	}
	_, active := full.EpicCloseouts[rec.ID]
	if _, touched := out.touched[rec.ID]; active || touched {
		if err := s.clearCloseout(rec.ID, closeoutClearedOpenSpecActive, out); err != nil {
			return true, err
		}
	}
	out.heldOpen[rec.ID] = struct{}{}
	out.held[key] = append(out.held[key], rec.ID)
	out.holds[key] = append(out.holds[key], selection.Hold{Epic: rec.ID, Cause: cause})
	return true, nil
}

// sweepStaleCloseouts clears every closeout on full that this tick did not
// handle whose epic is no longer open: absent from the listing (unfinished)
// or in an unfocusable status. bd decides: a closeout is cleared only when
// `bd show` says the epic is closed or unfocusable, or that it does not
// exist; a transient read failure leaves it for the next tick.
func (s *Scheduler) sweepStaleCloseouts(full model.Board, unfinished []beads.Record, out *epicCloseOutcome, report *TickReport) error {
	listed := recordIndex(unfinished)
	for _, id := range slices.Sorted(maps.Keys(full.EpicCloseouts)) {
		if out.settled(id) || out.handled(id) {
			continue
		}
		if rec, ok := listed[id]; ok && !unfocusable(rec.Status) {
			continue
		}
		rec, err := s.Beads.Show(id)
		reason := ""
		switch {
		case errors.Is(err, beads.ErrNotFound):
			reason = closeoutClearedNotFound
		case err != nil:
			if !errors.Is(err, errs.ErrScheduler) {
				report.Errors = append(report.Errors, fmt.Sprintf("epic %s: cannot re-read it to end its closeout: %v", id, err))
			}
			continue
		case unfocusable(rec.Status):
			reason = strings.ToLower(strings.TrimSpace(rec.Status))
		default:
			continue
		}
		if err := s.clearCloseout(id, reason, out); err != nil {
			return err
		}
	}
	return nil
}

// unfocusable reports whether status is one of selection.UnfocusableStatuses.
func unfocusable(status string) bool {
	_, refused := selection.UnfocusableStatuses[strings.ToLower(strings.TrimSpace(status))]
	return refused
}

// EpicCloseoutAlert is one closeout waiting on a person whose current
// episode has not been alerted (model.EpicCloseout.CloseoutAlertPending).
type EpicCloseoutAlert struct {
	Epic      string
	Stage     model.CloseoutStage
	UpdatedAt string
	// Phrase is the fixed wording naming what the person is needed for.
	Phrase string
}

// The fixed phrases of a closeout alert. Never tracker or workflow text.
const (
	closeoutPhraseFailed   = "epic release failed"
	closeoutPhraseApproval = "epic release PR awaiting approval"
)

// CloseoutAlerts is every closeout on board waiting on a person and not yet
// alerted, ordered by epic id.
func CloseoutAlerts(board model.Board) []EpicCloseoutAlert {
	out := []EpicCloseoutAlert{}
	for _, id := range slices.Sorted(maps.Keys(board.EpicCloseouts)) {
		c := board.EpicCloseouts[id]
		if !c.CloseoutAlertPending() {
			continue
		}
		phrase := closeoutPhraseApproval
		if c.Stage == model.CloseoutReleaseFailed {
			phrase = closeoutPhraseFailed
		}
		out = append(out, EpicCloseoutAlert{Epic: id, Stage: c.Stage, UpdatedAt: c.UpdatedAt, Phrase: phrase})
	}
	return out
}

// closeoutNotice is ONE scrubbed line batching the alerts whose closeout
// this tick wrote (touched); "" when none.
func closeoutNotice(alerts []EpicCloseoutAlert, touched map[string]struct{}) string {
	var parts []string
	for _, a := range alerts {
		if _, ok := touched[a.Epic]; ok {
			parts = append(parts, a.Epic+": "+a.Phrase)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	sort.Strings(parts)
	line := fmt.Sprintf("%s: %d epic closeout(s) need a person: %s", config.Program, len(parts), strings.Join(parts, "; "))
	return strings.Join(strings.Fields(term.ScrubName(line)), " ")
}

// closeoutPayload is a tick report focus entry's "closeout": the drain
// epic's closeout in flight.
func closeoutPayload(c model.EpicCloseout) map[string]any {
	payload := closeoutData(c)
	delete(payload, "epic")
	for key, value := range map[string]string{
		"started_at": c.StartedAt, "updated_at": c.UpdatedAt, "alerted_at": c.AlertedAt,
	} {
		if value != "" {
			payload[key] = value
		}
	}
	return payload
}
