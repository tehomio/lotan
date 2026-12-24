package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/drains"
	"github.com/tehomio/lotan/internal/drainstatus"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/worktrees"
)

const (
	// closeoutGitTimeout bounds one git or gh call a closeout makes.
	closeoutGitTimeout = 2 * time.Minute
	// closeoutScriptTimeout bounds one openspec_archive.py run.
	closeoutScriptTimeout = 3 * time.Minute
	// closeoutResearchSetBy is the focus.set set_by of an auto-enrolled
	// research drain (scheduler.researchDrainSetBy).
	closeoutResearchSetBy = "research"
	// closeoutArchiveScript is the archive helper below the repository's core
	// root (assetroots.Roots.CoreRoot).
	closeoutArchiveScript = ".lotan/scripts/openspec_archive.py"
	// closeoutErrBytes caps the tool output an error message carries.
	closeoutErrBytes = 256
)

// prodCloseoutSource is the supervisorflows.CloseoutSource over the local
// repositories the supervisor spans: the epics whose closeout the scheduler
// has in flight (read off each repository's board) and the finished research
// drains that have no integration branch to land.
type prodCloseoutSource struct {
	targets targetResolver
	logf    func(string, ...any)

	// Seams for tests; nil uses the production implementation.
	beadsFor  func(cfg config.Config) beads.Client
	lifecycle func(root string, labels []string) (lifecycleconfig.Effective, error)
}

var _ supervisorflows.CloseoutSource = (*prodCloseoutSource)(nil)

func (s *prodCloseoutSource) warn(format string, args ...any) {
	if s.logf != nil {
		s.logf(format, args...)
	}
}

func (s *prodCloseoutSource) client(cfg config.Config) beads.Client {
	if s.beadsFor != nil {
		return s.beadsFor(cfg)
	}
	return beads.NewCLIWithDir(nil, trackerDirFor(cfg))
}

func (s *prodCloseoutSource) resolveLifecycle(root string, labels []string) (lifecycleconfig.Effective, error) {
	if s.lifecycle != nil {
		return s.lifecycle(root, labels)
	}
	opts, err := config.LifecycleOptions(root)
	if err != nil {
		return lifecycleconfig.Effective{}, err
	}
	opts.Labels = labels
	return lifecycleconfig.ResolveLayered(opts)
}

// Epics implements supervisorflows.CloseoutSource. A repository whose board or
// tracker cannot be read is skipped with a warning; only a failure to resolve
// the repositories at all, or every repository failing, is an error.
func (s *prodCloseoutSource) Epics(ctx context.Context) ([]supervisorflows.CloseoutEpic, error) {
	targets, err := s.targets.Resolve(ctx)
	if err != nil {
		return nil, err
	}
	var (
		out      []supervisorflows.CloseoutEpic
		failures []error
		tried    int
	)
	for _, t := range targets {
		if !t.Local || !t.Config.Supervisor.Closeout.Enabled {
			continue
		}
		tried++
		epics, err := s.repoEpics(t)
		if err != nil {
			s.warn("closeout: %s: %v", t.RepoRoot, err)
			failures = append(failures, fmt.Errorf("%s: %w", t.RepoRoot, err))
			continue
		}
		out = append(out, epics...)
	}
	if len(out) == 0 && tried > 0 && len(failures) == tried {
		return nil, errors.Join(failures...)
	}
	return out, nil
}

func (s *prodCloseoutSource) repoEpics(t supervisorTarget) ([]supervisorflows.CloseoutEpic, error) {
	cfg := t.Config
	board, err := store.New(cfg, nil).LoadBoard()
	if err != nil {
		return nil, fmt.Errorf("reading the board: %w", err)
	}
	client := s.client(cfg)
	var out []supervisorflows.CloseoutEpic

	ids := make([]string, 0, len(board.EpicCloseouts))
	for id := range board.EpicCloseouts {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		c := board.EpicCloseouts[id]
		if c.Stage == "" {
			continue
		}
		epic, err := s.inFlight(t, client, c)
		if err != nil {
			s.warn("closeout: epic %s in %s skipped: %v", id, t.RepoRoot, err)
			continue
		}
		out = append(out, epic)
	}

	research, err := s.finishedResearch(t, board, client)
	if err != nil {
		s.warn("closeout: research epics in %s skipped: %v", t.RepoRoot, err)
	}
	return append(out, research...), nil
}

// inFlight builds the CloseoutEpic of an epic whose closeout the scheduler has
// in flight.
func (s *prodCloseoutSource) inFlight(t supervisorTarget, client beads.Client, c model.EpicCloseout) (supervisorflows.CloseoutEpic, error) {
	cfg := t.Config
	branch, err := worktrees.EpicBranchName(&cfg, c.Epic)
	if err != nil {
		return supervisorflows.CloseoutEpic{}, err
	}
	rec, err := client.Show(c.Epic)
	if err != nil {
		return supervisorflows.CloseoutEpic{}, fmt.Errorf("reading the epic bead: %w", err)
	}
	eff, err := s.resolveLifecycle(t.RepoRoot, rec.Labels)
	if err != nil {
		return supervisorflows.CloseoutEpic{}, fmt.Errorf("lifecycle: %w", err)
	}
	change, _ := closeout.OpenSpecChangeOf(rec)
	acceptanceRequired := change != "" && eff.Acceptance.Mode.Value == lifecycleconfig.AcceptanceModeRequired
	var acceptanceStatus acceptance.Status
	var acceptanceHeadSHA, acceptanceWaivedSHA, acceptanceDetail string
	if st, rerr := acceptance.ReadState(rec); rerr != nil {
		acceptanceStatus = acceptance.StatusEscalated
		acceptanceDetail = rerr.Error()
	} else if st != nil {
		acceptanceStatus = st.Status
		acceptanceHeadSHA = st.HeadSHA
		if st.Waiver != nil && strings.EqualFold(st.Waiver.ActorRole, acceptance.RoleAdmin) && strings.TrimSpace(st.Waiver.Reason) != "" {
			acceptanceWaivedSHA = st.Waiver.HeadSHA
		}
		acceptanceDetail = st.EscalationReason
	}
	return supervisorflows.CloseoutEpic{
		Repo: t.RepoRoot, Epic: c.Epic, Stage: c.Stage, Change: change,
		Branch: branch, BaseRef: cfg.Worktree.BaseRef, PRNumber: c.PRNumber,
		TerminalGate: eff.TerminalGate.Value, ReleaseMode: c.ReleaseMode, ReleasePRMerge: c.ReleasePRMerge,
		ReleasePRNumber: c.ReleasePRNumber, Detail: c.Detail, ReleaseRunURL: c.ReleaseRunURL,
		AcceptanceRequired: acceptanceRequired, AcceptanceStatus: acceptanceStatus,
		AcceptanceHeadSHA: acceptanceHeadSHA, AcceptanceWaivedSHA: acceptanceWaivedSHA,
		AcceptanceDetail: acceptanceDetail,
	}, nil
}

// finishedResearch lists the research drains whose beads are all closed and
// that have no closeout in flight: nothing lands them through an epic branch,
// so the flow archives their OpenSpec change and closes the epic.
func (s *prodCloseoutSource) finishedResearch(t supervisorTarget, board model.Board, client beads.Client) ([]supervisorflows.CloseoutEpic, error) {
	var entries []drains.Entry
	for _, e := range drains.Entries(board) {
		if e.Kind == drains.KindEpic && e.SetBy == closeoutResearchSetBy && e.Closeout == nil {
			entries = append(entries, e)
		}
	}
	if len(entries) == 0 {
		return nil, nil
	}
	report, err := drainstatus.Measure(entries, "supervisor", client)
	if err != nil {
		return nil, err
	}
	byID := map[string]drains.Entry{}
	for _, e := range entries {
		byID[e.ID] = e
	}
	var out []supervisorflows.CloseoutEpic
	for _, m := range report.Entries {
		if !m.Done {
			continue
		}
		e := byID[m.ID]
		rec, err := client.Show(e.ID)
		if err != nil {
			return out, fmt.Errorf("reading the epic bead %s: %w", e.ID, err)
		}
		change, ok := closeout.OpenSpecChangeOf(rec)
		if !ok {
			if name, found := strings.CutPrefix(e.Note, "research:"); found && closeout.SafeOpenSpecChange.MatchString(name) {
				change = name
			}
		}
		out = append(out, supervisorflows.CloseoutEpic{
			Repo: t.RepoRoot, Epic: e.ID, Research: true, Change: change, BaseRef: t.Config.Worktree.BaseRef,
		})
	}
	return out, nil
}

// CloseEpic implements supervisorflows.CloseoutSource.
func (s *prodCloseoutSource) CloseEpic(ctx context.Context, repo, epic, reason string) error {
	targets, err := s.targets.Resolve(ctx)
	if err != nil {
		return err
	}
	for _, t := range targets {
		if t.Local && t.RepoRoot == repo {
			return s.client(t.Config).Close(epic, reason)
		}
	}
	return fmt.Errorf("closeout: %q is not a repository this supervisor manages", repo)
}

// gitCloseout is supervisorflows.CloseoutGit over the git CLI and the repo's
// openspec_archive.py. Every ref, branch and change it is handed is validated
// before it reaches an argv, so none can be read as a flag.
type gitCloseout struct {
	run process.Runner
	// gh runs gh (pr create) with the [forge] routing of the supervisor.
	gh process.Runner
}

var _ supervisorflows.CloseoutGit = gitCloseout{}

var (
	closeoutRefRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/-]*$`)
	closeoutPRLinkRE = regexp.MustCompile(`/pull/(\d+)\s*$`)
)

func validCloseoutRef(ref string) error {
	if !closeoutRefRE.MatchString(ref) || strings.Contains(ref, "..") {
		return fmt.Errorf("refusing unsafe git ref %q", term.ScrubTerminalText(ref))
	}
	return nil
}

// runner is the configured runner, or process.Default when none is set.
func (g gitCloseout) runner() process.Runner {
	if g.run != nil {
		return g.run
	}
	return process.Default
}

func (g gitCloseout) git(dir string, args ...string) (process.CommandResult, error) {
	return g.runner().Run(append([]string{"git", "-C", dir}, args...), process.Options{Timeout: closeoutGitTimeout, NoCheck: true})
}

// gitOK runs git and turns a failing exit into an error carrying its output.
func (g gitCloseout) gitOK(dir string, args ...string) (string, error) {
	res, err := g.git(dir, args...)
	if err != nil {
		return "", err
	}
	if res.ReturnCode != 0 {
		return "", fmt.Errorf("git %s: exit %d: %s", args[0], res.ReturnCode, closeoutOutput(res))
	}
	return strings.TrimSpace(res.Stdout), nil
}

func closeoutOutput(res process.CommandResult) string {
	out := strings.TrimSpace(res.Stderr)
	if out == "" {
		out = strings.TrimSpace(res.Stdout)
	}
	return supervisorflows.Scrub(out, closeoutErrBytes)
}

// fetch fetches the remote a ref names.
func (g gitCloseout) fetch(repo, ref string) error {
	_, err := g.gitOK(repo, "fetch", "--quiet", worktrees.RemoteOf(ref))
	return err
}

// ChangeActive implements supervisorflows.CloseoutGit.
func (g gitCloseout) ChangeActive(_ context.Context, repo, ref, change string) (bool, error) {
	if err := validCloseoutRef(ref); err != nil {
		return false, err
	}
	if !closeout.SafeOpenSpecChange.MatchString(change) {
		return false, fmt.Errorf("refusing unsafe OpenSpec change name %q", term.ScrubTerminalText(change))
	}
	if err := g.fetch(repo, ref); err != nil {
		return false, err
	}
	out, err := g.gitOK(repo, "ls-tree", "--name-only", ref, "--", "openspec/changes/"+change)
	if err != nil {
		return false, err
	}
	return out != "", nil
}

// OpenTree implements supervisorflows.CloseoutGit.
func (g gitCloseout) OpenTree(_ context.Context, repo, ref string) (supervisorflows.CloseoutTree, error) {
	if err := validCloseoutRef(ref); err != nil {
		return nil, err
	}
	if err := g.fetch(repo, ref); err != nil {
		return nil, err
	}
	tip, err := g.gitOK(repo, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", "lotan-closeout-")
	if err != nil {
		return nil, err
	}
	if _, err := g.gitOK(repo, "worktree", "add", "--detach", dir, tip); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	return &gitCloseoutTree{g: g, repo: repo, dir: dir, remote: worktrees.RemoteOf(ref)}, nil
}

// gitCloseoutTree is one detached worktree of a repository.
type gitCloseoutTree struct {
	g      gitCloseout
	repo   string
	dir    string
	remote string
}

var _ supervisorflows.CloseoutTree = (*gitCloseoutTree)(nil)

// archiveScript finds openspec_archive.py below the repository's core root
// (assetroots.Roots.CoreRoot): the user core of a consumer repository, whose
// checkout and worktree are never trusted for it, or the source checkout's,
// else that checkout's worktree's.
func (t *gitCloseoutTree) archiveScript() (string, error) {
	roots, err := assetroots.Load(config.Config{RepoRoot: t.repo})
	if err != nil {
		return "", err
	}
	candidates := []string{roots.CoreRoot}
	if roots.Scope == assetroots.ScopeSource {
		candidates = append(candidates, t.dir)
	}
	for _, root := range candidates {
		p := filepath.Join(root, closeoutArchiveScript)
		if info, err := os.Stat(p); err == nil && info.Mode().IsRegular() {
			return p, nil
		}
	}
	return "", fmt.Errorf("%s not found under %s", closeoutArchiveScript, roots.CoreRoot)
}

// Archive implements supervisorflows.CloseoutTree. openspec_archive.py reports
// a refusal as a JSON document on stdout and exit 1; that becomes an
// *ArchiveRefusal, any other failure a plain error.
func (t *gitCloseoutTree) Archive(_ context.Context, change, epic string) error {
	if !closeout.SafeOpenSpecChange.MatchString(change) {
		return fmt.Errorf("refusing unsafe OpenSpec change name %q", term.ScrubTerminalText(change))
	}
	if !beads.ValidID(epic) {
		return fmt.Errorf("refusing unsafe epic id %q", term.ScrubTerminalText(epic))
	}
	script, err := t.archiveScript()
	if err != nil {
		return err
	}
	res, err := t.g.runner().Run([]string{"python3", script, "archive", "--repo", t.dir, "--change", change, "--epic", epic},
		process.Options{Cwd: t.dir, Timeout: closeoutScriptTimeout, NoCheck: true})
	if err != nil {
		return err
	}
	var doc struct {
		Status, Reason, Detail string
	}
	jsonErr := json.Unmarshal([]byte(strings.TrimSpace(res.Stdout)), &doc)
	switch {
	case res.ReturnCode == 0:
		return nil
	case jsonErr == nil && doc.Status == "refused" && doc.Reason != "":
		return &supervisorflows.ArchiveRefusal{Reason: doc.Reason, Detail: doc.Detail}
	}
	return fmt.Errorf("openspec_archive.py: exit %d: %s", res.ReturnCode, closeoutOutput(res))
}

// Merge implements supervisorflows.CloseoutTree: git merge --no-edit onto. A
// merge that stops on conflicts is aborted before it is reported, so the
// worktree is clean either way; any other failure is aborted and returned as
// an error. The merge commit takes the committer identity from the
// environment or git config, as Archive's commit does.
func (t *gitCloseoutTree) Merge(_ context.Context, onto string) (supervisorflows.MergeResult, error) {
	if err := validCloseoutRef(onto); err != nil {
		return supervisorflows.MergeResult{}, err
	}
	res, err := t.g.git(t.dir, "merge", "--no-edit", onto)
	if err != nil {
		return supervisorflows.MergeResult{}, err
	}
	if res.ReturnCode == 0 {
		return supervisorflows.MergeResult{}, nil
	}
	conflicted, _ := t.g.git(t.dir, "diff", "--name-only", "--diff-filter=U")
	var files []string
	for _, f := range strings.Split(conflicted.Stdout, "\n") {
		if f = strings.TrimSpace(f); f != "" {
			files = append(files, f)
		}
	}
	// Abort whatever the cause, so the worktree never keeps a half-applied merge.
	abort, abortErr := t.g.git(t.dir, "merge", "--abort")
	if abortErr != nil {
		return supervisorflows.MergeResult{}, abortErr
	}
	// A failed abort on a conflicted merge leaves the worktree mid-merge;
	// without conflicts the abort may fail only because no merge started.
	if len(files) > 0 && abort.ReturnCode != 0 {
		return supervisorflows.MergeResult{}, fmt.Errorf("git merge --abort: exit %d: %s", abort.ReturnCode, closeoutOutput(abort))
	}
	if len(files) == 0 {
		return supervisorflows.MergeResult{}, fmt.Errorf("git merge %s: exit %d: %s", onto, res.ReturnCode, closeoutOutput(res))
	}
	return supervisorflows.MergeResult{Conflict: true, Files: files}, nil
}

// Push implements supervisorflows.CloseoutTree: HEAD fast-forwards branch on
// the remote; a branch that moved elsewhere is rejected, never overwritten.
func (t *gitCloseoutTree) Push(_ context.Context, branch string) error {
	if err := validCloseoutRef(branch); err != nil {
		return err
	}
	_, err := t.g.gitOK(t.dir, "push", t.remote, "HEAD:refs/heads/"+branch)
	return err
}

// PublishArchive implements supervisorflows.CloseoutTree.
func (t *gitCloseoutTree) PublishArchive(_ context.Context, branch, base, title string) (int, error) {
	if err := validCloseoutRef(branch); err != nil {
		return 0, err
	}
	if err := validCloseoutRef(base); err != nil {
		return 0, err
	}
	if _, err := t.g.gitOK(t.dir, "push", t.remote, "HEAD:refs/heads/"+branch); err != nil {
		return 0, err
	}
	gh := t.g.gh
	if gh == nil {
		gh = t.g.runner()
	}
	res, err := gh.Run([]string{"gh", "pr", "create", "--head", branch, "--base", base, "--title", title,
		"--body", "Archives the completed OpenSpec change."}, process.Options{Cwd: t.dir, Timeout: closeoutGitTimeout})
	if err != nil {
		return 0, err
	}
	m := closeoutPRLinkRE.FindStringSubmatch(strings.TrimSpace(res.Stdout))
	if m == nil {
		return 0, fmt.Errorf("gh pr create printed no pull request link: %s", supervisorflows.Scrub(res.Stdout, closeoutErrBytes))
	}
	return strconv.Atoi(m[1])
}

// Close implements supervisorflows.CloseoutTree: it removes the worktree.
func (t *gitCloseoutTree) Close() error {
	_, err := t.g.git(t.repo, "worktree", "remove", "--force", t.dir)
	if rmErr := os.RemoveAll(t.dir); err == nil {
		err = rmErr
	}
	if err == nil {
		return nil
	}
	if _, statErr := os.Stat(t.dir); errors.Is(statErr, fs.ErrNotExist) {
		return nil
	}
	return err
}

// ghCloseout is supervisorflows.CloseoutGH over the GitHub forge adapter.
type ghCloseout struct {
	cfg config.ForgeConfig
}

var _ supervisorflows.CloseoutGH = ghCloseout{}

func (g ghCloseout) forge(repo string) forge.Forge {
	return forge.NewGitHub(g.cfg, nil, repo)
}

// CIState implements supervisorflows.CloseoutGH.
func (g ghCloseout) CIState(_ context.Context, repo, headSHA string) (model.CiState, error) {
	return g.forge(repo).CIState(headSHA, ""), nil
}

// ReadyPR implements supervisorflows.CloseoutGH.
func (g ghCloseout) ReadyPR(_ context.Context, repo string, number int) error {
	return g.forge(repo).MarkReady(int64(number))
}
