package hubsupervisor_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/forge"
	"github.com/tehomio/lotan/internal/github"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubforge"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubsupervisor"
	"github.com/tehomio/lotan/internal/releasesoak"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// fakeRCPR is one pull request of the fake release control forge.
type fakeRCPR struct {
	pr       supervisorforge.PRSummary
	files    []string
	merged   bool
	closed   bool
	mergeSHA string
	// filesErr, when set, is what PRFiles answers for the pull request.
	filesErr error
}

// fakeRCForge is an in-memory GitHub for the release controller: pull
// requests per repository, files per ref, workflow runs and releases. Its
// MergePR applies the real release-train gate (hubcloseout.CheckMerge).
type fakeRCForge struct {
	mu        sync.Mutex
	prs       map[string]map[int]*fakeRCPR
	files     map[string]*hubforge.RepoFile // "<repo>@<ref>:<path>"
	shaRuns   map[string][]github.WorkflowRun
	wfRuns    map[string][]github.WorkflowRun // "<repo>/<workflow>"
	runJobs   map[int64]forge.RunJobsResult
	artifacts map[string][]byte // "<repo>/<runID>/<artifact>/<entry>"
	heads     map[string]string // "<repo>/<branch>"
	releases  map[string]*supervisorforge.ReleaseView
	calls     []string
	inputs    []map[string]string
	nextPR    int
	commits   int
	// onMerge runs after a merge, outside the lock.
	onMerge func(repo string, n int)
	// onListRuns runs before ListWorkflowFileRuns answers, outside the lock.
	onListRuns func()
	// onRevert runs after a revert pull request is opened, outside the lock.
	onRevert func(repo string, n int)
	// onEmptyCommit runs after CreateEmptyCommit succeeds, outside the lock.
	onEmptyCommit func()
	// revertChecks, when set, is the checks state of every revert PR.
	revertChecks string
	// mergeErrs fails the next mergeErrs merges with a passing GitHub error.
	mergeErrs int
	// rerunFailedErr, when set, is returned by RerunFailedJobs.
	rerunFailedErr error
	// optional injected errors for qualification/base-commit/flux tests.
	listRunsErr    error
	listJobsErr    error
	artifactErr    error
	readFileErr    error
	emptyCommitErr error
	branchHeadErr  error
	// emptyCommitChecks, when non-empty, sets the PR's ChecksState after CreateEmptyCommit.
	emptyCommitChecks string
}

func newFakeRCForge() *fakeRCForge {
	return &fakeRCForge{
		prs: map[string]map[int]*fakeRCPR{}, files: map[string]*hubforge.RepoFile{}, shaRuns: map[string][]github.WorkflowRun{},
		wfRuns: map[string][]github.WorkflowRun{}, runJobs: map[int64]forge.RunJobsResult{},
		artifacts: map[string][]byte{}, heads: map[string]string{}, releases: map[string]*supervisorforge.ReleaseView{},
		nextPR: 4000,
	}
}

func (f *fakeRCForge) addPR(repo string, pr supervisorforge.PRSummary, files ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prs[repo] == nil {
		f.prs[repo] = map[int]*fakeRCPR{}
	}
	if pr.BaseRepo == "" {
		pr.BaseRepo = repo
	}
	if pr.HeadRepo == "" {
		pr.HeadRepo = repo
	}
	f.prs[repo][pr.Number] = &fakeRCPR{pr: pr, files: files}
}

func (f *fakeRCForge) setPR(repo string, n int, fn func(p *fakeRCPR)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f.prs[repo][n])
}

func (f *fakeRCForge) putFile(repo, ref, path, content string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[repo+"@"+ref+":"+path] = &hubforge.RepoFile{Path: path, Content: []byte(content), BlobSHA: fmt.Sprintf("%040x", len(f.files)+1)}
}

func (f *fakeRCForge) file(repo, ref, path string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	if rf := f.files[repo+"@"+ref+":"+path]; rf != nil {
		return string(rf.Content)
	}
	return ""
}

func (f *fakeRCForge) setRuns(sha string, runs ...github.WorkflowRun) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shaRuns[sha] = runs
}

func (f *fakeRCForge) setWorkflowRuns(repo, workflow string, runs ...github.WorkflowRun) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.wfRuns[repo+"/"+workflow] = runs
}

func (f *fakeRCForge) setRunJobs(runID int64, res forge.RunJobsResult) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runJobs[runID] = res
}

func (f *fakeRCForge) setArtifact(repo string, runID int64, artifactName, entryName string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.artifacts[fmt.Sprintf("%s/%d/%s/%s", repo, runID, artifactName, entryName)] = append([]byte(nil), data...)
}

func (f *fakeRCForge) record(format string, args ...any) {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
}

func (f *fakeRCForge) count(prefix string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, c := range f.calls {
		if strings.HasPrefix(c, prefix) {
			n++
		}
	}
	return n
}

func (f *fakeRCForge) GetPR(_ context.Context, repo hubstore.Repo, number int) (supervisorforge.PRSummary, string, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := f.prs[repo.HubRepoID][number]
	if p == nil {
		return supervisorforge.PRSummary{}, "", false, fmt.Errorf("no pull request %s#%d", repo.HubRepoID, number)
	}
	return p.pr, p.mergeSHA, p.merged, nil
}

func (f *fakeRCForge) ListOpenPRs(_ context.Context, repo hubstore.Repo, _, labels []string) ([]supervisorforge.PRSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []supervisorforge.PRSummary
	for _, p := range f.prs[repo.HubRepoID] {
		if p.merged || p.closed {
			continue
		}
		if len(labels) > 0 && !slices.ContainsFunc(labels, func(l string) bool { return slices.Contains(p.pr.Labels, l) }) {
			continue
		}
		out = append(out, p.pr)
	}
	slices.SortFunc(out, func(a, b supervisorforge.PRSummary) int { return a.Number - b.Number })
	return out, nil
}

func (f *fakeRCForge) PRFiles(_ context.Context, repo hubstore.Repo, number int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.prs[repo.HubRepoID][number]; p != nil {
		return p.files, p.filesErr
	}
	return nil, errors.New("no such pull request")
}

func (f *fakeRCForge) MergePR(_ context.Context, repo hubstore.Repo, req hubcloseout.MergeRequest) error {
	if err := hubcloseout.CheckMerge(req); err != nil {
		return err
	}
	f.mu.Lock()
	if f.mergeErrs > 0 {
		f.mergeErrs--
		f.mu.Unlock()
		return errors.New("GitHub answered 502 Bad Gateway")
	}
	p := f.prs[repo.HubRepoID][req.Number]
	if p == nil || p.merged || p.closed || p.pr.HeadSHA != req.HeadSHA {
		f.mu.Unlock()
		return errors.New("GitHub did not merge the pull request")
	}
	p.merged, p.mergeSHA = true, fmt.Sprintf("%040x", 0xabc000+req.Number)
	f.record("merge %s#%d", repo.HubRepoID, req.Number)
	hook := f.onMerge
	f.mu.Unlock()
	if hook != nil {
		hook(repo.HubRepoID, req.Number)
	}
	return nil
}

func (f *fakeRCForge) ClosePR(_ context.Context, repo hubstore.Repo, number int, _ string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prs[repo.HubRepoID][number].closed = true
	f.record("close %s#%d", repo.HubRepoID, number)
	return nil
}

func (f *fakeRCForge) BranchHeadSHA(_ context.Context, repo hubstore.Repo, branch string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("branch %s/%s", repo.HubRepoID, branch)
	if f.branchHeadErr != nil {
		return "", f.branchHeadErr
	}
	if h, ok := f.heads[repo.HubRepoID+"/"+branch]; ok {
		return h, nil
	}
	return "", errors.New("no such branch")
}

func (f *fakeRCForge) ListOpenPRSummaries(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	return f.ListOpenPRs(ctx, repo, nil, nil)
}

func (f *fakeRCForge) HydratePRs(_ context.Context, _ hubstore.Repo, prs []supervisorforge.PRSummary) ([]supervisorforge.PRSummary, error) {
	return prs, nil
}

func (f *fakeRCForge) ReopenPR(_ context.Context, repo hubstore.Repo, number int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if p := f.prs[repo.HubRepoID][number]; p != nil {
		p.closed = false
	}
	return nil
}

func (f *fakeRCForge) WorkflowRunsForSHA(_ context.Context, _ hubstore.Repo, sha string) ([]github.WorkflowRun, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.shaRuns[sha]), nil
}

func (f *fakeRCForge) ListWorkflowFileRuns(_ context.Context, repo hubstore.Repo, workflow string, q hubforge.WorkflowRunQuery) ([]github.WorkflowRun, error) {
	f.mu.Lock()
	hook := f.onListRuns
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listRunsErr != nil {
		return nil, f.listRunsErr
	}
	var out []github.WorkflowRun
	for _, w := range f.wfRuns[repo.HubRepoID+"/"+workflow] {
		if q.HeadSHA != "" && !strings.EqualFold(w.HeadSHA, q.HeadSHA) {
			continue
		}
		if !q.Since.IsZero() && !w.CreatedAt.IsZero() && w.CreatedAt.Before(q.Since) {
			continue
		}
		out = append(out, w)
	}
	return out, nil
}

func (f *fakeRCForge) ListRunJobs(_ context.Context, repo hubstore.Repo, runID int64, attempt int) (forge.RunJobsResult, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("jobs %s %d/%d", repo.HubRepoID, runID, attempt)
	if f.listJobsErr != nil {
		return forge.RunJobsResult{}, f.listJobsErr
	}
	res := f.runJobs[runID]
	res.Jobs = slices.Clone(res.Jobs)
	return res, nil
}

func (f *fakeRCForge) ReadWorkflowArtifactFile(_ context.Context, repo hubstore.Repo, runID int64, artifactName, entryName string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("artifact %s %d %s/%s", repo.HubRepoID, runID, artifactName, entryName)
	if f.artifactErr != nil {
		return nil, f.artifactErr
	}
	key := fmt.Sprintf("%s/%d/%s/%s", repo.HubRepoID, runID, artifactName, entryName)
	data, ok := f.artifacts[key]
	if !ok {
		return nil, fmt.Errorf("%w: %s/%s", hubforge.ErrArtifactNotFound, artifactName, entryName)
	}
	return append([]byte(nil), data...), nil
}

func (f *fakeRCForge) DispatchWorkflow(_ context.Context, repo hubstore.Repo, workflow, ref string, inputs map[string]string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("dispatch %s/%s@%s", repo.HubRepoID, workflow, ref)
	f.inputs = append(f.inputs, inputs)
	return nil
}

func (f *fakeRCForge) RerunWorkflowRun(_ context.Context, repo hubstore.Repo, runID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("rerun %s %d", repo.HubRepoID, runID)
	return nil
}

func (f *fakeRCForge) RerunFailedJobs(_ context.Context, repo hubstore.Repo, runID int64) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.record("rerun-failed-jobs %s %d", repo.HubRepoID, runID)
	return f.rerunFailedErr
}

func (f *fakeRCForge) GetFile(_ context.Context, repo hubstore.Repo, ref, path string) (*hubforge.RepoFile, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if rf := f.files[repo.HubRepoID+"@"+ref+":"+path]; rf != nil {
		cp := *rf
		return &cp, nil
	}
	return nil, fmt.Errorf("no file %s at %s", path, ref)
}

func (f *fakeRCForge) ReadRepoFile(_ context.Context, repo hubstore.Repo, ref, path string) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.readFileErr != nil {
		return nil, false, f.readFileErr
	}
	if rf := f.files[repo.HubRepoID+"@"+ref+":"+path]; rf != nil {
		return append([]byte(nil), rf.Content...), true, nil
	}
	return nil, false, nil
}

func (f *fakeRCForge) CreateEmptyCommit(_ context.Context, repo hubstore.Repo, branch, expectedHeadSHA, _ string) (string, error) {
	f.mu.Lock()
	f.record("empty-commit %s@%s", repo.HubRepoID, branch)
	if f.emptyCommitErr != nil {
		err := f.emptyCommitErr
		f.mu.Unlock()
		return "", err
	}
	var target *fakeRCPR
	for _, p := range f.prs[repo.HubRepoID] {
		if p.pr.HeadRef == branch && !p.merged && !p.closed {
			target = p
			break
		}
	}
	if target != nil && !strings.EqualFold(target.pr.HeadSHA, expectedHeadSHA) {
		f.mu.Unlock()
		return "", hubforge.ErrCommitConflict
	}
	f.commits++
	sha := fmt.Sprintf("%040x", 0xe0000000+f.commits)
	if target != nil {
		oldPrefix := repo.HubRepoID + "@" + target.pr.HeadSHA + ":"
		newPrefix := repo.HubRepoID + "@" + sha + ":"
		var copied []struct {
			key  string
			file *hubforge.RepoFile
		}
		for k, rf := range f.files {
			if path, ok := strings.CutPrefix(k, oldPrefix); ok && rf != nil {
				cp := *rf
				cp.Content = append([]byte(nil), rf.Content...)
				copied = append(copied, struct {
					key  string
					file *hubforge.RepoFile
				}{key: newPrefix + path, file: &cp})
			}
		}
		for _, c := range copied {
			f.files[c.key] = c.file
		}
		target.pr.HeadSHA = sha
		if f.emptyCommitChecks != "" {
			target.pr.ChecksState = f.emptyCommitChecks
		}
	}
	hook := f.onEmptyCommit
	f.mu.Unlock()
	if hook != nil {
		hook()
	}
	return sha, nil
}

// CommitFile replaces the file on branch and moves the head of the open
// pull request from that branch.
func (f *fakeRCForge) CommitFile(_ context.Context, repo hubstore.Repo, branch, path, _ string, content []byte, blobSHA string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	key := repo.HubRepoID + "@" + branch + ":" + path
	if rf := f.files[key]; rf != nil && rf.BlobSHA != blobSHA {
		return "", hubforge.ErrCommitConflict
	}
	f.commits++
	sha := fmt.Sprintf("%040x", 0xc0ffee00+f.commits)
	f.files[key] = &hubforge.RepoFile{Path: path, Content: content, BlobSHA: sha}
	for _, p := range f.prs[repo.HubRepoID] {
		if p.pr.HeadRef == branch && !p.merged && !p.closed {
			p.pr.HeadSHA = sha
		}
	}
	f.record("commit %s@%s:%s", repo.HubRepoID, branch, path)
	return sha, nil
}

func (f *fakeRCForge) OpenRevertPR(_ context.Context, repo hubstore.Repo, _ hubforge.CommitReverter, req hubforge.RevertPRRequest) (*hubforge.CreatedPR, error) {
	created := f.openRevertPR(repo, req)
	f.mu.Lock()
	hook := f.onRevert
	f.mu.Unlock()
	if hook != nil {
		hook(repo.HubRepoID, created.Number)
	}
	return created, nil
}

func (f *fakeRCForge) openRevertPR(repo hubstore.Repo, req hubforge.RevertPRRequest) *hubforge.CreatedPR {
	f.mu.Lock()
	defer f.mu.Unlock()
	for n, p := range f.prs[repo.HubRepoID] {
		if p.pr.HeadRef == req.Branch && !p.merged && !p.closed {
			return &hubforge.CreatedPR{Number: n}
		}
	}
	f.nextPR++
	n := f.nextPR
	if f.prs[repo.HubRepoID] == nil {
		f.prs[repo.HubRepoID] = map[int]*fakeRCPR{}
	}
	f.prs[repo.HubRepoID][n] = &fakeRCPR{pr: supervisorforge.PRSummary{
		Number: n, Title: req.Title, HeadRef: req.Branch, BaseRef: req.Base, HeadSHA: fmt.Sprintf("%040x", 0xdead00+n),
		Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: cmp.Or(f.revertChecks, "SUCCESS"),
	}}
	f.record("revert %s %s", repo.HubRepoID, req.Commit)
	return &hubforge.CreatedPR{Number: n}
}

func (f *fakeRCForge) ViewRelease(_ context.Context, _ hubstore.Repo, tag string) (*supervisorforge.ReleaseView, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r := f.releases[tag]; r != nil {
		return r, nil
	}
	return nil, errors.New("release not found")
}

// fakeRuntime is the hub's own process: its version, health and boot.
type fakeRuntime struct {
	mu      sync.Mutex
	reading hubsupervisor.ReleaseRuntimeReading
	err     error
}

func (r *fakeRuntime) set(version, boot string, started time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.reading = hubsupervisor.ReleaseRuntimeReading{Version: version, Healthy: true, BootID: boot, StartedAt: started}
}

func (r *fakeRuntime) setErr(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.err = err
}

func (r *fakeRuntime) ReadRuntime(context.Context) (hubsupervisor.ReleaseRuntimeReading, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return hubsupervisor.ReleaseRuntimeReading{}, r.err
	}
	return r.reading, nil
}

// ReadProcess makes the runtime the soak's restart reader too.
func (r *fakeRuntime) ReadProcess(context.Context) (releasesoak.ProcessReading, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return releasesoak.ProcessReading{BootID: r.reading.BootID, StartedAt: r.reading.StartedAt}, nil
}

func (r *fakeRuntime) CheckHealth(context.Context) (releasesoak.HealthReading, error) {
	return releasesoak.HealthReading{Healthy: true}, nil
}

// fakeControlHooks is a minimal ReleaseControlHooks for pipeline unit tests.
type fakeControlHooks struct {
	controlled map[string]bool
}

func (f *fakeControlHooks) Controls(repo hubstore.Repo) bool {
	return f.controlled[repo.HubRepoID]
}

func (f *fakeControlHooks) PromoteCarried(context.Context, hubstore.Repo, string, string) (hubsupervisor.PromoteAuthority, error) {
	return hubsupervisor.PromoteAuthority{}, nil
}

func (f *fakeControlHooks) PlanCardExtras(context.Context, hubstore.Repo, hubstore.ReleasePlan) (map[string]any, error) {
	return nil, nil
}

// fakeFleet stores fleet targets; every live host reaches a target at once.
// With a hub set it is that hub's real HubFleet instead (setHub swaps in a
// restarted hub), and progressErr makes every progress read fail.
type fakeFleet struct {
	mu          sync.Mutex
	published   []hubsupervisor.ReleaseFleetTarget
	hub         *hubserver.Server
	progressErr error
}

func (f *fakeFleet) setHub(hub *hubserver.Server) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.hub = hub
}

func (f *fakeFleet) CurrentFleetTarget(ctx context.Context, repo, group string) (hubsupervisor.ReleaseFleetTarget, uint32, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.hub != nil {
		return hubsupervisor.HubFleet{Server: f.hub}.CurrentFleetTarget(ctx, repo, group)
	}
	for i := len(f.published) - 1; i >= 0; i-- {
		if f.published[i].Group == group {
			return f.published[i], uint32(i + 1), true, nil
		}
	}
	return hubsupervisor.ReleaseFleetTarget{}, 0, false, nil
}

func (f *fakeFleet) PublishFleetTarget(ctx context.Context, repo string, t hubsupervisor.ReleaseFleetTarget) (uint32, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.published = append(f.published, t)
	if f.hub != nil {
		return hubsupervisor.HubFleet{Server: f.hub}.PublishFleetTarget(ctx, repo, t)
	}
	return uint32(len(f.published)), nil
}

func (f *fakeFleet) FleetProgress(ctx context.Context, repo string, gen uint32) (hubsupervisor.ReleaseFleetProgress, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case f.progressErr != nil:
		return hubsupervisor.ReleaseFleetProgress{}, f.progressErr
	case f.hub != nil:
		return hubsupervisor.HubFleet{Server: f.hub}.FleetProgress(ctx, repo, gen)
	}
	return hubsupervisor.ReleaseFleetProgress{Live: []string{"h1"}, OnTarget: []string{"h1"}, Offline: []string{"h2"}}, nil
}

func (f *fakeFleet) targets() []hubsupervisor.ReleaseFleetTarget {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.published)
}

// quietSignals are soak readers of a healthy hub with no work in flight.
type quietSignals struct{}

func (quietSignals) ReadLogRate(context.Context, time.Duration) (float64, error) { return 0, nil }
func (quietSignals) ReadClients(context.Context) (releasesoak.ClientsReading, error) {
	return releasesoak.ClientsReading{}, nil
}
func (quietSignals) ReadDrains(context.Context) ([]releasesoak.RepoDrainReading, error) {
	return nil, nil
}
func (quietSignals) ReadStuckWork(context.Context) (releasesoak.StuckWorkReading, error) {
	return releasesoak.StuckWorkReading{}, nil
}
func (quietSignals) ReadAlerts(context.Context) ([]releasesoak.AlertReading, error) { return nil, nil }
func (quietSignals) RunProbes(context.Context) ([]releasesoak.ProbeReading, error) {
	return []releasesoak.ProbeReading{{Name: "smoke", OK: true}}, nil
}

type recordingProbeReader struct {
	mu      sync.Mutex
	ok      bool
	detail  string
	err     error
	minSeen []time.Time
}

func (f *recordingProbeReader) RunProbes(ctx context.Context) ([]releasesoak.ProbeReading, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if t, ok := releasesoak.ProbeMinCreatedAt(ctx); ok {
		f.minSeen = append(f.minSeen, t)
	}
	if f.err != nil {
		return nil, f.err
	}
	return []releasesoak.ProbeReading{{Name: "asherah", OK: f.ok, Detail: f.detail}}, nil
}

// fakeSides answers the combined-change review rule's "what did each side
// change": heads in shared changed the same Go package on both sides.
type fakeSides struct {
	mu     sync.Mutex
	shared map[string]bool
}

func (f *fakeSides) share(head string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.shared == nil {
		f.shared = map[string]bool{}
	}
	f.shared[head] = true
}

func (f *fakeSides) ChangedSides(_ context.Context, _ hubstore.Repo, _, headRef string) (hubcloseout.ChangedSides, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.shared[headRef] {
		return hubcloseout.ChangedSides{BranchFiles: []string{"internal/hubserver/widget.go"}, BaseFiles: []string{"internal/hubserver/routes.go"}}, nil
	}
	return hubcloseout.ChangedSides{BranchFiles: []string{"internal/hubserver/widget.go"}, BaseFiles: []string{"docs/readme.md"}}, nil
}

// noReverter stands in for the mirror: the fake forge opens reverts itself.
type noReverter struct{}

func (noReverter) RevertCommit(context.Context, hubstore.Repo, hubcloseout.RevertRequest) (hubcloseout.RevertResult, error) {
	return hubcloseout.RevertResult{}, errors.New("the fake forge opens reverts itself")
}

// fakeOIDC verifies every bearer token as the configured GitHub Actions
// claims (the hub's signature checks have their own tests).
type fakeOIDC struct {
	claims hubserver.OIDCClaims
}

func (f fakeOIDC) Verify(context.Context, string) (hubserver.OIDCClaims, error) { return f.claims, nil }

// minVersionTracker is a shared beads.Client (for hubdispatch) and
// hubsupervisor.DefectBeadTracker (for ReleaseFixBeads) backed by beads.Fake.
type minVersionTracker struct {
	*beads.Fake
	mu  sync.Mutex
	seq int
}

func newMinVersionTracker(ready ...beads.Record) *minVersionTracker {
	f := beads.NewFake()
	for _, r := range ready {
		if r.Status == "" {
			r.Status = beads.StatusOpen
		}
		f.ReadyBeads = append(f.ReadyBeads, r)
	}
	return &minVersionTracker{Fake: f}
}

func (m *minVersionTracker) Ready() ([]beads.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Fake.Ready()
}

func (m *minVersionTracker) Unfinished() ([]beads.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Fake.Unfinished()
}

func (m *minVersionTracker) Claim(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Fake.Claim(id)
}

func (m *minVersionTracker) Show(id string) (beads.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.Fake.Show(id)
}

func (m *minVersionTracker) addReady(rec beads.Record) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec.Status == "" {
		rec.Status = beads.StatusOpen
	}
	m.ReadyBeads = append(m.ReadyBeads, rec)
}

func (m *minVersionTracker) closeBead(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ReadyBeads = slices.DeleteFunc(m.ReadyBeads, func(r beads.Record) bool { return r.ID == id })
	m.Closed = append(m.Closed, id)
}

func (m *minVersionTracker) Create(req doltbeads.CreateBeadRequest) (beads.Record, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.seq++
	rec := beads.Record{
		ID:       fmt.Sprintf("fix-%d", m.seq),
		Title:    req.Title,
		Status:   beads.StatusOpen,
		Labels:   slices.Clone(req.Labels),
		Parent:   req.Parent,
		Metadata: req.Metadata,
	}
	m.ReadyBeads = append(m.ReadyBeads, rec)
	return rec, nil
}

func (m *minVersionTracker) AddLabel(beadID, label string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for i := range m.ReadyBeads {
		if m.ReadyBeads[i].ID == beadID {
			if !slices.Contains(m.ReadyBeads[i].Labels, label) {
				m.ReadyBeads[i].Labels = append(m.ReadyBeads[i].Labels, label)
			}
			return nil
		}
	}
	return nil
}

func (m *minVersionTracker) StatusOf(beadID string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.ReadyBeads {
		if r.ID == beadID {
			return r.Status, nil
		}
	}
	if slices.Contains(m.Closed, beadID) {
		return beads.StatusClosed, nil
	}
	return "", nil
}

// drainStoreRelay turns ReleaseFixBeads.DrainAdd into a live hub store drain
// so the test's real hubdispatch.Dispatcher sees filed fix beads immediately.
type drainStoreRelay struct {
	supervisorflows.FakeRelay
	st  hubstore.Store
	now func() time.Time
}

func (r *drainStoreRelay) DrainAdd(ctx context.Context, _ string, beadID, _ string) error {
	return r.st.PutDrain(ctx, hubstore.Drain{HubRepoID: repoID, BeadID: beadID, Kind: "bead", SetAt: r.now()})
}

// toggleLogRate is a soak LogRateReader whose error can be toggled during a test
// to simulate a telemetry outage followed by recovery.
type toggleLogRate struct {
	mu  sync.Mutex
	err error
}

func (l *toggleLogRate) setErr(err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.err = err
}

func (l *toggleLogRate) ReadLogRate(context.Context, time.Duration) (float64, error) {
	l.mu.Lock()
	err := l.err
	l.mu.Unlock()
	return 0, err
}

// freezeStateErrStore wraps a hubstore.Store and fails GetReleasePlanFreezeState.
type freezeStateErrStore struct {
	hubstore.Store
	err error
}

func (s *freezeStateErrStore) GetReleasePlanFreezeState(context.Context, string) (string, error) {
	return "", s.err
}

// stepWriteErrStore wraps a hubstore.Store and fails TransitionReleaseStepStatus
// once an error is armed, modelling a crash that blocks any subsequent step save.
type stepWriteErrStore struct {
	hubstore.Store
	mu  sync.Mutex
	err error
}

func (s *stepWriteErrStore) setErr(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *stepWriteErrStore) TransitionReleaseStepStatus(ctx context.Context, stepID, expectedStatus, newStatus, externalRef, detailJSON string, now time.Time) error {
	s.mu.Lock()
	err := s.err
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.Store.TransitionReleaseStepStatus(ctx, stepID, expectedStatus, newStatus, externalRef, detailJSON, now)
}

// rcForgePullRequests adapts fakeRCForge to hubserver.PullRequests and
// hubserver.ReleasePRContentForge so tests can exercise the real hubserver
// approval-decide merge path against the same forge.
type rcForgePullRequests struct{ f *fakeRCForge }

var (
	_ hubserver.PullRequests          = rcForgePullRequests{}
	_ hubserver.ReleasePRContentForge = rcForgePullRequests{}
)

func (a rcForgePullRequests) ListOpenPRs(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	return a.f.ListOpenPRs(ctx, repo, nil, nil)
}

func (a rcForgePullRequests) MergePR(ctx context.Context, repo hubstore.Repo, req hubcloseout.MergeRequest) error {
	return a.f.MergePR(ctx, repo, req)
}

func (a rcForgePullRequests) PRFiles(ctx context.Context, repo hubstore.Repo, number int) ([]string, error) {
	return a.f.PRFiles(ctx, repo, number)
}

func (a rcForgePullRequests) BranchHeadSHA(ctx context.Context, repo hubstore.Repo, branch string) (string, error) {
	return a.f.BranchHeadSHA(ctx, repo, branch)
}

func (a rcForgePullRequests) ReadRepoFile(ctx context.Context, repo hubstore.Repo, ref, path string) ([]byte, bool, error) {
	return a.f.ReadRepoFile(ctx, repo, ref, path)
}

func (rcForgePullRequests) UpdateBranch(context.Context, hubstore.Repo, int, string) error {
	return nil
}

func (rcForgePullRequests) MarkPRReady(context.Context, hubstore.Repo, int, string) error {
	return nil
}
