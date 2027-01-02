// Package closeout is the epic closeout gate shared by the standalone
// Scheduler (internal/scheduler) and the Hub's server-side closeout
// (internal/hubcloseout), so both apply identical integration-PR,
// release-confirmation and OpenSpec-guard semantics.
//
// Before a finished epic whose epic/<id> integration branch exists (or whose
// closeout is already in flight) is closed, the branch must have landed on
// the default branch through one integration pull request and the resolved
// lifecycle [release] mode must have confirmed the release. The gate never
// merges anything: it opens the integration pull request through a
// forge.Forge, watches it and the release workflows, and reports each stage
// change to a Sink, which is where a caller records it (the Scheduler's
// journal, the Hub's hub_drains row).
//
// The gate is pure policy over injected ports: a git checkout or mirror
// (Repo), a forge, a clock, a [release] resolver and a Sink. It owns no
// persistence.
package closeout

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/journalotel"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/worktrees"
)

// IntegrationKind is the action kind reported while a finished epic is held
// open for its integration branch: subject = the epic id, detail = the pull
// request opened or still awaiting its merge.
const IntegrationKind = "epic-integration"

// CloseoutKind is the action kind reported while a finished epic is held open
// in a release stage (or a failed closeout): subject = the epic id, detail =
// the stage and what it waits for.
const CloseoutKind = "epic-closeout"

// The epic.closeout_cleared reasons the gate and its callers write.
const (
	ClearedClosed         = "closed"
	ClearedOpenSpecActive = "openspec-active"
	ClearedNothingAhead   = "nothing-to-integrate"
	ClearedBranchGone     = "branch-deleted-unmerged"
	ClearedNotFound       = "not-found"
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

// ReleaseProbePending is the probe exit status that means "not yet".
const ReleaseProbePending = 75

// releasePRListLimit is how many pull requests into the default branch one
// Release Please lookup reads.
const releasePRListLimit = 30

// releaseRunBranchLimit is how many recent workflow runs on the default branch
// one superseded integration-merge run lookup reads.
const releaseRunBranchLimit = 100

// Facts is what a passed closeout gate knows that epic.closed and
// CloseoutPostMerge carry.
type Facts struct {
	PRNumber    int
	PRURL       string
	MergeSHA    string
	ReleaseMode string
	ReleaseTag  string
}

// Sink is where a Gate reports. Every call concerns the gate's one epic.
type Sink interface {
	// Hold reports the epic held open, of the given action kind.
	Hold(kind, detail string)
	// Error reports a question the gate could not answer.
	Error(msg string)
	// Upsert records next as the epic's closeout. It is called only when next
	// differs from the closeout in flight (timestamps aside).
	Upsert(next model.EpicCloseout) error
	// Clear ends the epic's closeout; it is called only when one is in flight.
	Clear(reason string) error
	// Passed records what a confirmed gate hands epic.closed.
	Passed(f Facts)
}

// Gate is one epic's closeout gate run. Fill the exported fields and call Run.
type Gate struct {
	// Rec is the epic's record (ID, Title and Labels are read).
	Rec beads.Record
	// Prev is the closeout in flight when Active.
	Prev   model.EpicCloseout
	Active bool

	// Forge answers pull-request and workflow questions; nil holds anything
	// that needs it.
	Forge forge.Forge
	// Runner runs git (and the release probe); nil is process.Default.
	Runner process.Runner
	// Repo is the git directory (checkout or bare mirror) git -C is pointed at.
	Repo string
	// Base is the base ref (e.g. origin/main), Remote its remote, Head the
	// epic's integration branch (epic/<id>) and DefaultBranch the default
	// branch's short name.
	Base, Remote, Head, DefaultBranch string
	// Now is the clock; nil is time.Now.
	Now func() time.Time
	// ResolveRelease is the lifecycle [release] policy for the epic's labels.
	ResolveRelease func(labels []string) (lifecycleconfig.Release, error)
	// ProbeEnv is the scrubbed environment a command-mode release probe runs
	// under; nil is empty.
	ProbeEnv func() map[string]string
	// ReadyForReview is the reviewers, teams and labels an integration pull
	// request carries; nil carries none.
	ReadyForReview func() (reviewers, teams, labels []string)
	Sink           Sink

	fetched bool
	err     error
}

func (c *Gate) runner() process.Runner {
	if c.Runner == nil {
		return process.Default
	}
	return c.Runner
}

func (c *Gate) now() time.Time {
	if c.Now == nil {
		return time.Now()
	}
	return c.Now()
}

// Run is the closeout gate every epic close passes through. hold is true
// while the epic must stay open; engaged is true when the gate went past its
// fast path (an epic/<id> branch or an active closeout exists), so the caller
// re-checks the OpenSpec guard fresh before closing. Only a Sink write
// failure is returned.
//
// Fast path: no closeout in flight and no epic/<id> on the remote holds
// nothing and asks the forge nothing.
//
// With the branch on the remote: an open integration pull request holds
// (stage pr-open, with its CI). Otherwise the remote is fetched and the
// branch's commits ahead of Base counted. A merged pull request whose head
// is the branch tip (or unknown, or nothing is ahead) is the merge, and the
// release is confirmed next. Nothing ahead closes. A pull request closed
// unmerged with work still ahead holds as release-failed rather than opening
// a duplicate. Otherwise (no pull request, or the branch advanced past an
// older merged one) a pull request is opened with a derived Conventional
// Commit title and holds.
//
// With the branch gone but a closeout in flight: a recorded merge SHA, or a
// merged pull request for the branch, goes on to the release; a branch
// deleted unmerged clears the closeout and closes.
//
// Any step that cannot be answered is reported and holds: closing over
// unmerged or unreleased work is the one wrong answer.
func (c *Gate) Run() (hold, engaged bool, err error) {
	if c.Active && c.Prev.Stage == model.CloseoutPostMerge {
		c.passed(c.Prev)
		return false, false, nil
	}
	tip, exists, terr := RemoteBranchTip(c.runner(), c.Repo, c.Remote, c.Head)
	if terr != nil {
		return c.fail("cannot ask %s whether %s exists: %v", c.Remote, c.Head, terr), true, nil
	}
	if !exists && !c.Active {
		return false, false, nil
	}
	if exists {
		hold = c.integrate(tip)
	} else {
		hold = c.afterBranchGone()
	}
	return hold, true, c.err
}

// IntegrationAhead reports whether epic/<id> is on the remote with commits
// ahead of Base. A question that cannot be answered answers false and is
// reported.
func (c *Gate) IntegrationAhead() bool {
	_, exists, err := RemoteBranchTip(c.runner(), c.Repo, c.Remote, c.Head)
	if err != nil || !exists {
		return false
	}
	if !c.fetch() {
		return false
	}
	n, ok := c.ahead()
	return ok && n > 0
}

// integrate is the gate with epic/<id> on the remote at tip.
func (c *Gate) integrate(tip string) bool {
	if c.Forge == nil {
		return c.fail("%s exists but no forge can tell whether it merged", c.Head)
	}
	pr := c.Forge.PullRequestForBranch(c.Head)
	if pr != nil && pr.State == model.PrOpen {
		ci := c.Forge.CIState(pr.HeadSHA, c.Head)
		c.upsert(model.EpicCloseout{
			Stage: model.CloseoutPROpen, PRNumber: int(pr.Number), PRURL: pr.URL, PRCI: string(ci),
		})
		return c.hold(IntegrationKind, integrationPRDetail(pr.Number, c.Head, c.DefaultBranch)+" is not yet merged")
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
		if c.Active && c.Prev.MergeSHA != "" {
			return c.release(c.Prev.PRNumber, c.Prev.PRURL, c.Prev.MergeSHA)
		}
		c.clear(ClearedNothingAhead)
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
func (c *Gate) afterBranchGone() bool {
	if c.Prev.MergeSHA != "" {
		return c.release(c.Prev.PRNumber, c.Prev.PRURL, c.Prev.MergeSHA)
	}
	if c.Forge == nil {
		return c.fail("closeout of %s is in flight but no forge can tell whether it merged", c.Head)
	}
	if pr := c.Forge.PullRequestForBranch(c.Head); pr != nil && pr.Merged() {
		return c.release(int(pr.Number), pr.URL, pr.MergeSHA)
	}
	c.clear(ClearedBranchGone)
	return false
}

// openPR opens the integration pull request for a branch ahead commits
// ahead of base_ref, carrying the lifecycle's ready_for_review reviewers, teams
// and labels (a refused assignment is reported; the pull request stands), and
// holds.
func (c *Gate) openPR(ahead int) bool {
	title := c.Rec.Title
	if title == "" {
		title = c.Rec.ID
	}
	prTitle := DeriveEpicPRTitle(c.runner(), c.Repo, c.Rec.ID, title, c.Base, c.Remote+"/"+c.Head)
	body := fmt.Sprintf("Integration pull request for epic %s: lands %s (%d commit(s) ahead) on %s.\n\n"+
		"The scheduler holds %s open until this pull request is merged and its release is confirmed.",
		c.Rec.ID, c.Head, ahead, c.DefaultBranch, c.Rec.ID)
	var reviewers, teams, labels []string
	if c.ReadyForReview != nil {
		reviewers, teams, labels = c.ReadyForReview()
	}
	pr, err := c.Forge.CreatePullRequest(forge.CreatePROptions{
		Head: c.Head, Base: c.DefaultBranch, Title: prTitle, Body: body,
		Reviewers: reviewers, Teams: teams, Labels: labels,
	})
	var metadataErr *forge.MetadataError
	if errors.As(err, &metadataErr) && pr != nil {
		c.Sink.Error(fmt.Sprintf("epic %s: %v", c.Rec.ID, err))
	} else if err != nil {
		return c.fail("cannot open the integration pull request %s -> %s: %v", c.Head, c.DefaultBranch, err)
	}
	c.upsert(model.EpicCloseout{
		Stage: model.CloseoutPROpen, PRNumber: int(pr.Number), PRURL: pr.URL, PRCI: string(pr.CI),
	})
	return c.hold(IntegrationKind,
		"opened "+integrationPRDetail(pr.Number, c.Head, c.DefaultBranch)+"; held open until it is merged")
}

// release is the release confirmation for an integration pull request
// (number, url) merged at mergeSHA ("" when GitHub did not say). It answers
// false once the resolved [release] mode confirms the release.
func (c *Gate) release(number int, url, mergeSHA string) bool {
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
		sha, ok := c.revParse(c.Base)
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

// resolveRelease is the [release] policy for the epic's labels; with no
// resolver configured it fails closed.
func (c *Gate) resolveRelease() (lifecycleconfig.Release, error) {
	if c.ResolveRelease == nil {
		return lifecycleconfig.Release{}, errors.New("no release policy resolver is configured")
	}
	return c.ResolveRelease(c.Rec.Labels)
}

// releasePlease confirms a release-please release: the release-please run
// on the merge commit, then the Release Please pull request covering it,
// then the release-please run on that pull request's merge commit.
func (c *Gate) releasePlease(next model.EpicCloseout, rel lifecycleconfig.Release) bool {
	wf := rel.WorkflowName.Value
	if wf == "" {
		wf = defaultReleasePleaseWorkflow
	}
	next.ReleasePRMerge = rel.ReleasePRMerge.Value
	if c.Active && c.Prev.MergeSHA == next.MergeSHA && c.Prev.ReleasePRMergeSHA != "" {
		next.ReleasePRNumber, next.ReleasePRURL = c.Prev.ReleasePRNumber, c.Prev.ReleasePRURL
		next.ReleasePRMergeSHA = c.Prev.ReleasePRMergeSHA
		return c.releaseRun(next, rel, wf)
	}
	if c.Forge == nil {
		return c.fail("no forge can check the %s workflow on %s", wf, next.MergeSHA)
	}
	runs, ok := c.Forge.WorkflowRunsForSHA(next.MergeSHA)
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
		superseded, ok := c.supersededReleasePleaseRun(wf, next.MergeSHA, run.DatabaseID)
		if !ok {
			return c.fail("cannot list the workflow runs on %s", c.DefaultBranch)
		}
		if superseded == nil {
			next.Stage = model.CloseoutReleaseFailed
			next.Detail = fmt.Sprintf("the %s workflow run %d on the integration merge concluded %s", wf, run.DatabaseID, run.Conclusion)
			return c.stage(next)
		}
		next.ReleaseRunID, next.ReleaseRunURL = strconv.FormatInt(superseded.DatabaseID, 10), superseded.URL
	}
	prs, ok := c.Forge.PullRequestsForBase(c.DefaultBranch, "all", releasePRListLimit)
	if !ok {
		return c.fail("cannot list the pull requests into %s", c.DefaultBranch)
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
		next.PRCI = string(c.Forge.CIState(open.HeadSHA, open.HeadRefName))
		if releasetrain.ClassifyPR(releasetrain.PRInput{Title: open.Title, HeadRef: open.HeadRefName, Labels: open.Labels}) == releasetrain.ClassReleaseMajor {
			// A major Release Please PR always needs a human merge.
			next.ReleasePRMerge = "human"
		}
		next.Stage = model.CloseoutAwaitingReleasePR
		return c.stage(next)
	}
	// release-please succeeded on the merge and no Release Please pull
	// request covers it: the epic's commits released nothing.
	c.passed(next)
	return false
}

// releasePleasePRs picks, from prs, the Release Please pull request the epic
// merged at mergeSHA is waiting on: covering is the covering pull request whose
// release workflow completes the release, open the first open one. ok is false
// when an ancestry check could not be answered.
//
// In a monorepo each package has its own Release Please pull request (head
// ref suffix --components--<component>). A component pull request matches the
// epic only when one of the merge commit's changed paths lies under the
// component's package directory; a pull request without a component matches
// unconditionally. An epic touching several components is released once every
// touched component's pull request has merged: while any touched component
// has no covering merged pull request but an open one, that open pull request
// is returned (covering nil); covering is returned only when none remain
// open. When git cannot say which paths the epic changed, matching falls back
// to treating every pull request as one package.
func (c *Gate) releasePleasePRs(
	prs []github.PullRequestRef, mergeSHA string,
) (covering, open *github.PullRequestRef, ok bool) {
	paths := c.changedPathsForCommit(mergeSHA)
	var dirs map[string]string
	if len(paths) > 0 {
		dirs = c.releasePleaseComponentPaths(mergeSHA)
	}
	// coveredBy is each component's earliest-merged covering pull request.
	earlier := func(a, b *github.PullRequestRef) bool {
		if !a.MergedAt.Equal(b.MergedAt) {
			return a.MergedAt.Before(b.MergedAt)
		}
		return a.Number < b.Number
	}
	coveredBy := map[string]*github.PullRequestRef{}
	type openPR struct {
		component string
		pr        *github.PullRequestRef
	}
	var opens []openPR
	for i := range prs {
		pr := prs[i]
		if !isReleasePleasePR(pr, c.DefaultBranch) {
			continue
		}
		comp := ""
		if len(paths) > 0 {
			comp = releasePleaseComponent(pr.HeadRefName)
			if comp != "" && !componentTouched(paths, componentDir(dirs, comp)) {
				continue
			}
		}
		switch {
		case pr.State == model.PrMerged && pr.MergeSHA != "":
			descends, answered := c.isAncestor(mergeSHA, pr.MergeSHA)
			if !answered {
				return nil, nil, false
			}
			if prev := coveredBy[comp]; descends && (prev == nil || earlier(&pr, prev)) {
				coveredBy[comp] = &pr
			}
		case pr.State == model.PrOpen:
			opens = append(opens, openPR{component: comp, pr: &pr})
		}
	}
	for _, o := range opens {
		if coveredBy[o.component] == nil {
			open = o.pr
			break
		}
	}
	if open != nil {
		// A touched component is still unreleased: the epic is not covered yet.
		return nil, open, true
	}
	for _, pr := range coveredBy {
		if covering == nil || earlier(covering, pr) {
			covering = pr
		}
	}
	return covering, nil, true
}

// releasePleaseComponentMarker separates the base branch from the component
// in a monorepo Release Please head ref
// (release-please--branches--<base>--components--<component>).
const releasePleaseComponentMarker = "--components--"

// releasePleaseConfigFile is Release Please's manifest configuration.
const releasePleaseConfigFile = "release-please-config.json"

// releasePleaseComponent is the component a Release Please head ref names, or
// "" for a single-package pull request.
func releasePleaseComponent(headRef string) string {
	if !strings.HasPrefix(headRef, "release-please--") {
		return ""
	}
	_, comp, found := strings.Cut(headRef, releasePleaseComponentMarker)
	if !found {
		return ""
	}
	return comp
}

// componentDir is the repository directory of component: its package
// directory in dirs, else the component itself.
func componentDir(dirs map[string]string, comp string) string {
	if dir, ok := dirs[comp]; ok {
		return dir
	}
	return cleanRepoPath(comp)
}

// cleanRepoPath is p as a slash-separated repository-relative path with no
// leading "./" or trailing "/"; the repository root is ".".
func cleanRepoPath(p string) string {
	return path.Clean(strings.TrimPrefix(p, "/"))
}

// componentTouched reports whether any of paths is dir or lies under it; the
// repository root (".") holds every path.
func componentTouched(paths []string, dir string) bool {
	if dir == "." {
		return true
	}
	return slices.ContainsFunc(paths, func(p string) bool {
		return p == dir || strings.HasPrefix(p, dir+"/")
	})
}

// changedPathsForCommit is the paths the commit sha changed against its first
// parent, or nil when git cannot say.
func (c *Gate) changedPathsForCommit(sha string) []string {
	result, err := c.runner().Run([]string{
		worktrees.GitBin, "-C", c.Repo, "diff-tree", "--no-commit-id", "--name-only", "-r", "-m", "--first-parent", sha,
	}, process.Options{NoCheck: true})
	if err != nil || result.ReturnCode != 0 {
		return nil
	}
	var paths []string
	for line := range strings.SplitSeq(result.Stdout, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			paths = append(paths, cleanRepoPath(line))
		}
	}
	return paths
}

// releasePleaseComponentPaths maps each component name in the
// release-please-config.json at sha to its package directory (the "packages"
// key). A package's component is, in priority order over sorted package keys:
// its explicit "component"; else its "package-name" (and, for "@scope/name",
// the unscoped "name"), when unclaimed; else, for a non-root directory, its
// base name, when no other package shares it and it is unclaimed. It is nil
// when the file is absent or unreadable; only the repository's structural
// layout is read, never policy.
func (c *Gate) releasePleaseComponentPaths(sha string) map[string]string {
	result, err := c.runner().Run([]string{
		worktrees.GitBin, "-C", c.Repo, "show", sha + ":" + releasePleaseConfigFile,
	}, process.Options{NoCheck: true})
	if err != nil || result.ReturnCode != 0 {
		return nil
	}
	var cfg struct {
		Packages map[string]struct {
			Component   string `json:"component"`
			PackageName string `json:"package-name"`
		} `json:"packages"`
	}
	if json.Unmarshal([]byte(result.Stdout), &cfg) != nil {
		return nil
	}
	keys := slices.Sorted(maps.Keys(cfg.Packages))
	dirs := make(map[string]string, len(cfg.Packages))
	mapped := map[string]bool{} // package keys that already have a component
	claim := func(name, key string) {
		if _, taken := dirs[name]; name != "" && !taken {
			dirs[name] = cleanRepoPath(key)
			mapped[key] = true
		}
	}
	for _, key := range keys {
		claim(cfg.Packages[key].Component, key)
	}
	for _, key := range keys {
		if mapped[key] {
			continue
		}
		name := cfg.Packages[key].PackageName
		claim(name, key)
		if _, suffix, scoped := strings.Cut(name, "/"); scoped && strings.HasPrefix(name, "@") {
			claim(suffix, key)
		}
	}
	bases := map[string]int{}
	for _, key := range keys {
		bases[path.Base(cleanRepoPath(key))]++
	}
	for _, key := range keys {
		if dir := cleanRepoPath(key); !mapped[key] && dir != "." && bases[path.Base(dir)] == 1 {
			claim(path.Base(dir), key)
		}
	}
	return dirs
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
func (c *Gate) releaseRun(next model.EpicCloseout, rel lifecycleconfig.Release, wf string) bool {
	sha := next.ReleasePRMergeSHA
	if c.Forge == nil {
		return c.fail("no forge can check the %s workflow on %s", wf, sha)
	}
	runs, ok := c.Forge.WorkflowRunsForSHA(sha)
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
func (c *Gate) releaseWorkflows(next model.EpicCloseout, rel lifecycleconfig.Release) bool {
	if c.Forge == nil {
		return c.fail("no forge can list the workflow runs on %s", next.MergeSHA)
	}
	runs, ok := c.Forge.WorkflowRunsForSHA(next.MergeSHA)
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
func (c *Gate) releaseCommand(next model.EpicCloseout, rel lifecycleconfig.Release) bool {
	command := ""
	if rel.Command.Value != nil {
		command = *rel.Command.Value
	}
	// The command runs on the operator's host, so it must come from the
	// operator's own files; the resolver already refuses anything else.
	if rel.Command.Source != lifecycleconfig.Global && rel.Command.Source != lifecycleconfig.HomeLocal {
		next.Stage = model.CloseoutReleaseFailed
		next.Detail = "refusing to run the release probe: release.command does not come from ~/.lotan/overlay/lifecycle.toml or ~/.lotan/overlay/repos/<key>/lifecycle.toml"
		return c.stage(next)
	}
	var env map[string]string
	if c.ProbeEnv != nil {
		env = c.ProbeEnv()
	}
	if env == nil {
		env = map[string]string{}
	}
	maps.Copy(env, map[string]string{
		"LOTAN_EPIC_ID":        c.Rec.ID,
		"LOTAN_MERGE_SHA":      next.MergeSHA,
		"LOTAN_DEFAULT_BRANCH": c.DefaultBranch,
		"LOTAN_PR_NUMBER":      strconv.Itoa(next.PRNumber),
		"LOTAN_PR_URL":         next.PRURL,
	})
	result, err := c.runner().Run([]string{"sh", "-c", command},
		process.Options{Cwd: c.Repo, Timeout: releaseProbeTimeout, NoCheck: true, Env: env})
	switch {
	case err == nil && result.ReturnCode == 0:
		c.passed(next)
		return false
	case err == nil && result.ReturnCode == ReleaseProbePending:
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
func (c *Gate) wait(next model.EpicCloseout, rel lifecycleconfig.Release, stage model.CloseoutStage, what string) bool {
	timeout := time.Duration(rel.TimeoutMinutes.Value) * time.Minute
	if timeout <= 0 {
		timeout = defaultReleaseTimeout
	}
	timedOut := fmt.Sprintf("timed out after %s waiting for %s", timeout, what)
	now := c.now()
	since := now
	if c.Active && c.Prev.MergeSHA == next.MergeSHA {
		switch {
		case c.Prev.Stage == stage:
			if t, ok := events.ParseTS(c.Prev.StartedAt); ok {
				since = t
			}
		case c.Prev.Stage == model.CloseoutReleaseFailed && c.Prev.Detail == timedOut:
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

// supersededReleasePleaseRun checks whether a subsequent successful run of
// workflow wf on a descendant commit of mergeSHA on c.DefaultBranch has
// superseded a failed integration-merge run (for instance an un-rerunnable
// startup_failure). Release Please on the default branch is cumulative, so a
// later successful run on a descendant commit on c.Base covers mergeSHA.
// ok is false when the branch's workflow runs could not be read.
func (c *Gate) supersededReleasePleaseRun(wf, mergeSHA string, failedRunID int64) (*github.WorkflowRun, bool) {
	runs, ok := c.Forge.WorkflowRunsForBranch(c.DefaultBranch, releaseRunBranchLimit)
	if !ok {
		return nil, false
	}
	var candidates []github.WorkflowRun
	for _, r := range runs {
		if r.WorkflowName != wf || r.HeadBranch != c.DefaultBranch {
			continue
		}
		if r.Status != "completed" || r.Conclusion != "success" {
			continue
		}
		if r.DatabaseID <= failedRunID || r.HeadSHA == "" {
			continue
		}
		candidates = append(candidates, r)
	}
	slices.SortFunc(candidates, func(a, b github.WorkflowRun) int {
		return cmp.Compare(b.DatabaseID, a.DatabaseID)
	})
	for i := range candidates {
		sha := candidates[i].HeadSHA
		if c.isAncestorQuiet(mergeSHA, sha) && c.isAncestorQuiet(sha, c.Base) {
			return &candidates[i], true
		}
	}
	return nil, true
}

// passed records what epic.closed and CloseoutPostMerge carry for a gate that
// confirmed.
func (c *Gate) passed(next model.EpicCloseout) {
	c.Sink.Passed(Facts{
		PRNumber:    next.PRNumber,
		PRURL:       next.PRURL,
		MergeSHA:    next.MergeSHA,
		ReleaseMode: next.ReleaseMode,
		ReleaseTag:  next.ReleaseTag,
	})
}

// stage records next and reports it as an CloseoutKind hold.
func (c *Gate) stage(next model.EpicCloseout) bool {
	c.upsert(next)
	detail := string(next.Stage)
	if next.Detail != "" {
		detail += ": " + next.Detail
	}
	return c.hold(CloseoutKind, detail)
}

// hold reports a held epic and holds.
func (c *Gate) hold(kind, detail string) bool {
	c.Sink.Hold(kind, detail)
	return true
}

// fail reports a question the gate could not answer and holds.
func (c *Gate) fail(format string, args ...any) bool {
	c.Sink.Error(fmt.Sprintf("epic %s: "+format+" — held open this tick", append([]any{c.Rec.ID}, args...)...))
	return true
}

// upsert journals next as the epic's closeout unless it equals the one in
// flight (StartedAt, UpdatedAt and AlertedAt aside): a closeout is written
// only when it changes. The head branch of the closeout in flight
// (EpicCloseout.Head) carries over.
func (c *Gate) upsert(next model.EpicCloseout) {
	next.Epic = c.Rec.ID
	if c.Active && next.Head == "" {
		next.Head = c.Prev.Head
	}
	if c.Active && sameCloseout(c.Prev, next) {
		return
	}
	if err := c.Sink.Upsert(next); err != nil {
		c.err = err
	}
}

// clear journals the end of the epic's closeout when one is in flight.
func (c *Gate) clear(reason string) {
	if !c.Active {
		return
	}
	if err := c.Sink.Clear(reason); err != nil {
		c.err = err
	}
}

// sameCloseout compares two closeouts, ignoring the fold's timestamps.
func sameCloseout(a, b model.EpicCloseout) bool {
	a.StartedAt, a.UpdatedAt, a.AlertedAt = "", "", ""
	b.StartedAt, b.UpdatedAt, b.AlertedAt = "", "", ""
	return a == b
}

// Data is next's epic.closeout_updated data: every non-empty field.
func Data(next model.EpicCloseout) map[string]any {
	data := map[string]any{"epic": next.Epic, "stage": string(next.Stage)}
	for key, value := range map[string]string{
		"pr_url": next.PRURL, "pr_ci": next.PRCI, "merge_sha": next.MergeSHA,
		"release_mode": next.ReleaseMode, "release_pr_merge": next.ReleasePRMerge,
		"release_pr_url": next.ReleasePRURL, "release_pr_merge_sha": next.ReleasePRMergeSHA,
		"release_run_id": next.ReleaseRunID, "release_run_url": next.ReleaseRunURL,
		"release_tag": next.ReleaseTag, "detail": next.Detail,
		"acceptance_status": next.AcceptanceStatus, "acceptance_head_sha": next.AcceptanceHeadSHA,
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
	if next.AcceptanceRound > 0 {
		data["acceptance_round"] = next.AcceptanceRound
	}
	return data
}

// fetch fetches the remote once per gate run, reporting a failure.
func (c *Gate) fetch() bool {
	if c.fetched {
		return true
	}
	if _, err := c.runner().Run([]string{worktrees.GitBin, "-C", c.Repo, "fetch", c.Remote, "--quiet"}, process.Options{}); err != nil {
		return c.fail("cannot fetch %s to compare %s with %s: %v", c.Remote, c.Head, c.Base, err)
	}
	c.fetched = true
	return true
}

// ahead counts the branch's commits ahead of base_ref.
func (c *Gate) ahead() (int, bool) {
	result, err := c.runner().Run([]string{
		worktrees.GitBin, "-C", c.Repo, "rev-list", "--count", c.Base + ".." + c.Remote + "/" + c.Head,
	}, process.Options{})
	if err != nil {
		c.fail("cannot count %s's commits ahead of %s: %v", c.Head, c.Base, err)
		return 0, false
	}
	n, perr := strconv.Atoi(strings.TrimSpace(result.Stdout))
	if perr != nil {
		c.fail("cannot count %s's commits ahead of %s: unreadable count %q", c.Head, c.Base, result.Stdout)
		return 0, false
	}
	return n, true
}

// revParse is ref's commit, reporting a failure.
func (c *Gate) revParse(ref string) (string, bool) {
	result, err := c.runner().Run([]string{worktrees.GitBin, "-C", c.Repo, "rev-parse", "--verify", ref + "^{commit}"}, process.Options{})
	sha := strings.TrimSpace(result.Stdout)
	if err != nil || sha == "" {
		c.fail("cannot read the merge commit from %s: %v", ref, err)
		return "", false
	}
	return sha, true
}

// isAncestor asks git whether ancestor is an ancestor of descendant;
// answered is false (and reported) when git could not say.
func (c *Gate) isAncestor(ancestor, descendant string) (yes, answered bool) {
	result, err := c.runner().Run([]string{
		worktrees.GitBin, "-C", c.Repo, "merge-base", "--is-ancestor", ancestor, descendant,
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

// isAncestorQuiet reports whether ancestor is an ancestor of descendant,
// returning false without failing the gate when git cannot resolve either
// commit (for instance a run on a force-pushed or not-yet-fetched commit).
func (c *Gate) isAncestorQuiet(ancestor, descendant string) bool {
	result, err := c.runner().Run([]string{
		worktrees.GitBin, "-C", c.Repo, "merge-base", "--is-ancestor", ancestor, descendant,
	}, process.Options{NoCheck: true})
	return err == nil && result.ReturnCode == 0
}

// releaseTag is the tag pointing at sha after fetching tags, or "".
func (c *Gate) releaseTag(sha string) string {
	runner := c.runner()
	_, _ = runner.Run([]string{worktrees.GitBin, "-C", c.Repo, "fetch", c.Remote, "--tags", "--quiet"}, process.Options{NoCheck: true})
	result, err := runner.Run([]string{worktrees.GitBin, "-C", c.Repo, "tag", "--points-at", sha}, process.Options{NoCheck: true})
	if err != nil || result.ReturnCode != 0 {
		return ""
	}
	tag, _, _ := strings.Cut(strings.TrimSpace(result.Stdout), "\n")
	return strings.TrimSpace(tag)
}

// integrationPRDetail names an epic integration pull request.
func integrationPRDetail(number int64, head, base string) string {
	return fmt.Sprintf("epic integration PR #%d (%s -> %s)", number, head, base)
}

// RemoteBranchTip reports branch's tip on remote, asking the remote itself:
// a local tracking ref can outlive a branch its merge deleted. `git
// ls-remote --exit-code` exits 2 when nothing matches; any other failure is
// an error, never "absent".
func RemoteBranchTip(runner process.Runner, repo, remote, branch string) (tip string, exists bool, err error) {
	argv := []string{worktrees.GitBin, "-C", repo, "ls-remote", "--exit-code", "--heads", remote, "refs/heads/" + branch}
	result, err := runner.Run(argv, process.Options{NoCheck: true})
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

// DeriveEpicPRTitle is the integration pull request title for epic id
// titled title: `<type>(<slug>)<bang>: <title>`, where type is the
// highest-precedence Conventional Commit type among the commits in
// base..ref (feat when none is recognized or the log cannot be read) and the
// bang is present when any commit is breaking.
func DeriveEpicPRTitle(runner process.Runner, repo, id, title, base, ref string) string {
	best, breaking := len(ccTypePrecedence), false
	result, err := runner.Run([]string{
		worktrees.GitBin, "-C", repo, "log", "--format=%s%x1f%b%x1e", base + ".." + ref,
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
