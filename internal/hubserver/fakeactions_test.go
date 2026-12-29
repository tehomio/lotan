package hubserver

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/doltbeads"
	"github.com/tehomio/lotan/internal/hubcloseout"
	"github.com/tehomio/lotan/internal/hubdeploy"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubrotate"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/hubvault"
	"github.com/tehomio/lotan/internal/security"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// fakeBeadWriter is an in-memory tracker for the bead routes. Every method
// is guarded, and tracker() hands the dispatcher a snapshot, so the HTTP
// handlers and dispatch ticks never share unguarded state.
type fakeBeadWriter struct {
	mu      sync.Mutex
	next    int
	records map[string]beads.Record
	order   []string
	notes   map[string][]string
	// metadata, deps and created record what the bead routes wrote, for
	// assertions: the latest metadata per bead, each (issue, depends-on, type)
	// edge and each create request.
	deps    []string
	created []doltbeads.CreateBeadRequest
	// onShow, when set (setOnShow), runs at the start of every Show outside
	// the lock: a hook standing in for something that changes while a slow
	// tracker read is under way. shows counts Show calls.
	onShow func(id string)
	shows  int
}

func (f *fakeBeadWriter) setOnShow(fn func(id string)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.onShow = fn
}

func (f *fakeBeadWriter) showCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.shows
}

func newFakeBeadWriter(existing ...beads.Record) *fakeBeadWriter {
	f := &fakeBeadWriter{records: map[string]beads.Record{}, notes: map[string][]string{}}
	for _, r := range existing {
		f.records[r.ID] = r
		f.order = append(f.order, r.ID)
	}
	return f
}

func (f *fakeBeadWriter) get(id string) (beads.Record, error) {
	r, ok := f.records[id]
	if !ok {
		return beads.Record{}, fmt.Errorf("%w: %s", beads.ErrNotFound, id)
	}
	return r, nil
}

func (f *fakeBeadWriter) Show(id string) (beads.Record, error) {
	f.mu.Lock()
	hook := f.onShow
	f.shows++
	f.mu.Unlock()
	if hook != nil {
		hook(id)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.get(id)
}

func (f *fakeBeadWriter) Create(req doltbeads.CreateBeadRequest) (beads.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, id := range append(append(slices.Clone(req.Blockers), req.CausedBy...), req.Parent) {
		if id == "" {
			continue
		}
		if _, err := f.get(id); err != nil {
			return beads.Record{}, err
		}
	}
	f.created = append(f.created, req)
	f.next++
	rec := beads.Bead(fmt.Sprintf("rp-%d", f.next), req.Title)
	rec.Labels = slices.Clone(req.Labels)
	rec.Parent = req.Parent
	if req.IssueType != "" {
		rec.IssueType = req.IssueType
	}
	f.records[rec.ID] = rec
	f.order = append(f.order, rec.ID)
	return rec, nil
}

func (f *fakeBeadWriter) AddDep(issueID, dependsOnID, depType string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, err := f.get(dependsOnID); err != nil {
		return err
	}
	_, err := f.get(issueID)
	if err == nil {
		f.deps = append(f.deps, issueID+"->"+dependsOnID+":"+depType)
	}
	return err
}

func (f *fakeBeadWriter) edit(id string, fn func(*beads.Record)) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(id)
	if err != nil {
		return err
	}
	fn(&r)
	f.records[id] = r
	return nil
}

func (f *fakeBeadWriter) AddLabel(id, label string) error {
	return f.edit(id, func(r *beads.Record) { r.Labels = append(r.Labels, label) })
}

func (f *fakeBeadWriter) RemoveLabel(id, label string) error {
	return f.edit(id, func(r *beads.Record) {
		r.Labels = slices.DeleteFunc(r.Labels, func(l string) bool { return l == label })
	})
}

func (f *fakeBeadWriter) Note(id, text string) error {
	return f.edit(id, func(*beads.Record) { f.notes[id] = append(f.notes[id], text) })
}

func (f *fakeBeadWriter) Block(id, _ string) error {
	return f.edit(id, func(r *beads.Record) { r.Status = "blocked" })
}

func (f *fakeBeadWriter) Release(id, _ string) error {
	return f.edit(id, func(r *beads.Record) { r.Status = "open" })
}

func (f *fakeBeadWriter) Reopen(id, reason string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, err := f.get(id)
	if err != nil {
		return err
	}
	if r.Status == "closed" {
		return fmt.Errorf("%s: closed, not reopenable", id)
	}
	r.Status = "open"
	f.records[id] = r
	f.notes[id] = append(f.notes[id], reason)
	return nil
}

func (f *fakeBeadWriter) Close(id, _ string) error {
	return f.edit(id, func(r *beads.Record) { r.Status = "closed" })
}

func (f *fakeBeadWriter) SetMetadata(id string, metadata json.RawMessage) error {
	return f.edit(id, func(r *beads.Record) { r.Metadata = slices.Clone(metadata) })
}

// tracker is a TrackerFunc over a snapshot: the open beads are ready.
func (f *fakeBeadWriter) tracker(hubstore.Repo) (beads.Client, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	tr := beads.NewFake()
	for _, id := range f.order {
		r := f.records[id]
		tr.Records[id] = r
		if r.Status == "" || r.Status == "open" {
			tr.ReadyBeads = append(tr.ReadyBeads, r)
		}
	}
	return tr, nil
}

// fakeUpdateBranchCall records one UpdateBranch invocation.
type fakeUpdateBranchCall struct {
	Number          int
	ExpectedHeadSHA string
}

// fakeMarkPRReadyCall records one MarkPRReady invocation.
type fakeMarkPRReadyCall struct {
	Number          int
	ExpectedHeadSHA string
}

// fakePullRequests is a forge with fixed open pull requests that records
// every merge, branch update and mark-ready it is asked to make.
type fakePullRequests struct {
	mu     sync.Mutex
	open   []supervisorforge.PRSummary
	merged []hubcloseout.MergeRequest
	// mergeCalls counts every MergePR call, refused or not: a gate the
	// handler applies itself must leave it zero.
	mergeCalls int
	mergeErr   error
	updated    []fakeUpdateBranchCall
	updateErr  error
	readyCalls []fakeMarkPRReadyCall
	readyErr   error
	// blockers is what MergeBlockers reports GitHub requires and is unmet.
	blockers []string

	// ReleasePRContentForge fields for base-commit qualification verification.
	branchHeads  map[string]string
	branchErr    error
	prFiles      map[int][]string
	prFilesErr   error
	repoFiles    map[string][]byte // keyed by "<lowercase-ref>:<path>"
	repoFileErr  error
	readFileRefs []string
}

var _ ReleasePRContentForge = (*fakePullRequests)(nil)

func (f *fakePullRequests) BranchHeadSHA(_ context.Context, _ hubstore.Repo, branch string) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.branchErr != nil {
		return "", f.branchErr
	}
	return f.branchHeads[branch], nil
}

func (f *fakePullRequests) PRFiles(_ context.Context, _ hubstore.Repo, number int) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.prFilesErr != nil {
		return nil, f.prFilesErr
	}
	return slices.Clone(f.prFiles[number]), nil
}

func (f *fakePullRequests) ReadRepoFile(_ context.Context, _ hubstore.Repo, ref, path string) ([]byte, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readFileRefs = append(f.readFileRefs, ref)
	if f.repoFileErr != nil {
		return nil, false, f.repoFileErr
	}
	data, ok := f.repoFiles[strings.ToLower(strings.TrimSpace(ref))+":"+path]
	if !ok {
		return nil, false, nil
	}
	return slices.Clone(data), true, nil
}

// MergeBlockers answers the configured blockers (MergeBlockerExplainer).
func (f *fakePullRequests) MergeBlockers(context.Context, hubstore.Repo, supervisorforge.PRSummary) ([]string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.blockers), nil
}

func (f *fakePullRequests) ListOpenPRs(context.Context, hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.open), nil
}

// ListOpenPRSummaries returns open PRs without per-PR detail (Mergeable,
// MergeStateStatus and ChecksState cleared), matching *hubforge.PullRequestsAdapter.
func (f *fakePullRequests) ListOpenPRSummaries(context.Context, hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := slices.Clone(f.open)
	for i := range out {
		out[i].Mergeable = ""
		out[i].MergeStateStatus = ""
		out[i].ChecksState = ""
	}
	return out, nil
}

// hangingPullRequests is a forge whose lookups block until their context ends.
type hangingPullRequests struct{ fakePullRequests }

func (*hangingPullRequests) ListOpenPRs(ctx context.Context, _ hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (*hangingPullRequests) ListOpenPRSummaries(ctx context.Context, _ hubstore.Repo) ([]supervisorforge.PRSummary, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

// MergePR applies the release-train gate as the real mirror merge does.
func (f *fakePullRequests) MergePR(_ context.Context, _ hubstore.Repo, req hubcloseout.MergeRequest) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mergeCalls++
	if err := hubcloseout.CheckMerge(req); err != nil {
		return err
	}
	if f.mergeErr != nil {
		return f.mergeErr
	}
	f.merged = append(f.merged, req)
	return nil
}

func (f *fakePullRequests) mergeAttempts() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.mergeCalls
}

func (f *fakePullRequests) setHead(number int, sha string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.open {
		if f.open[i].Number == number {
			f.open[i].HeadSHA = sha
		}
	}
}

func (f *fakePullRequests) setMergeErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mergeErr = err
}

func (f *fakePullRequests) updatePR(number int, fn func(*supervisorforge.PRSummary)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.open {
		if f.open[i].Number == number {
			fn(&f.open[i])
			return
		}
	}
}

func (f *fakePullRequests) merges() []hubcloseout.MergeRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.merged)
}

// UpdateBranch records the call and returns any configured error.
func (f *fakePullRequests) UpdateBranch(_ context.Context, _ hubstore.Repo, number int, expectedHeadSHA string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.updated = append(f.updated, fakeUpdateBranchCall{Number: number, ExpectedHeadSHA: expectedHeadSHA})
	return f.updateErr
}

func (f *fakePullRequests) updates() []fakeUpdateBranchCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.updated)
}

// MarkPRReady records the call and returns any configured error.
func (f *fakePullRequests) MarkPRReady(_ context.Context, _ hubstore.Repo, number int, expectedHeadSHA string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readyCalls = append(f.readyCalls, fakeMarkPRReadyCall{Number: number, ExpectedHeadSHA: expectedHeadSHA})
	if f.readyErr != nil {
		return f.readyErr
	}
	for i := range f.open {
		if f.open[i].Number == number {
			f.open[i].Draft = false
		}
	}
	return nil
}

func (f *fakePullRequests) setReadyErr(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.readyErr = err
}

func (f *fakePullRequests) readies() []fakeMarkPRReadyCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.readyCalls)
}

// fakeCloseoutTrigger records every PR closeout triggered.
type fakeCloseoutTrigger struct {
	mu        sync.Mutex
	triggered []supervisorforge.PRSummary
	err       error
}

func (f *fakeCloseoutTrigger) TriggerCloseout(_ context.Context, _ hubstore.Repo, pr supervisorforge.PRSummary) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.triggered = append(f.triggered, pr)
	return nil
}

func (f *fakeCloseoutTrigger) calls() []supervisorforge.PRSummary {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.triggered)
}

// bearerCreds attaches a bearer token to every gRPC call over plaintext.
type bearerCreds string

func (b bearerCreds) GetRequestMetadata(context.Context, ...string) (map[string]string, error) {
	return map[string]string{"authorization": "Bearer " + string(b)}, nil
}

func (bearerCreds) RequireTransportSecurity() bool { return false }

// dialAs opens a gRPC connection whose every call presents token.
func dialAs(baseURL, token string) (hubpb.HubServiceClient, func(), error) {
	cc, err := grpc.NewClient(baseURL[len("http://"):], grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithPerRPCCredentials(bearerCreds(token)))
	if err != nil {
		return nil, nil, err
	}
	return hubpb.NewHubServiceClient(cc), func() { _ = cc.Close() }, nil
}

// readingBeadWriter is a fakeBeadWriter that also implements BeadReader:
// List filters the unfinished records by label, and Comments returns the
// canned comments of a bead in the tracker's (created_at, id) order.
type readingBeadWriter struct {
	*fakeBeadWriter
	comments map[string][]doltbeads.Comment
}

func (f readingBeadWriter) List(filter doltbeads.ListFilter) ([]beads.Record, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	limit := filter.Limit
	switch {
	case limit <= 0:
		limit = doltbeads.ListDefaultLimit
	case limit > doltbeads.ListMaxLimit:
		limit = doltbeads.ListMaxLimit
	}
	allStatuses := len(filter.Statuses) == 1 && strings.EqualFold(strings.TrimSpace(filter.Statuses[0]), "all")
	q := strings.ToLower(strings.TrimSpace(filter.Query))
	var out []beads.Record
	for _, id := range f.order {
		rec := f.records[id]
		if !allStatuses {
			if len(filter.Statuses) == 0 {
				if strings.EqualFold(rec.Status, "closed") {
					continue
				}
			} else if !slices.ContainsFunc(filter.Statuses, func(s string) bool { return strings.EqualFold(strings.TrimSpace(s), rec.Status) }) {
				continue
			}
		}
		if filter.Label != "" && !slices.Contains(rec.Labels, filter.Label) {
			continue
		}
		if filter.IssueType != "" && rec.IssueType != filter.IssueType {
			continue
		}
		if filter.Parent != "" && rec.Parent != filter.Parent {
			continue
		}
		if q != "" && !strings.Contains(strings.ToLower(rec.ID), q) &&
			!strings.Contains(strings.ToLower(rec.Title), q) &&
			!slices.ContainsFunc(rec.Labels, func(l string) bool { return strings.Contains(strings.ToLower(l), q) }) {
			continue
		}
		out = append(out, rec)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
}

func (f readingBeadWriter) Comments(id string) ([]doltbeads.Comment, error) {
	if _, err := f.Show(id); err != nil {
		return nil, err
	}
	return f.comments[id], nil
}

// fakeDeployer records every deploy execution without spawning a subprocess.
type fakeDeployer struct {
	mu    sync.Mutex
	calls []hubdeploy.Request
	fn    func(req hubdeploy.Request) (hubdeploy.Result, error)
}

func (f *fakeDeployer) Execute(_ context.Context, req hubdeploy.Request) (hubdeploy.Result, error) {
	f.mu.Lock()
	f.calls = append(f.calls, req)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return hubdeploy.Result{Adapter: req.Adapter, ExitCode: 0}, nil
}

func (f *fakeDeployer) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.calls)
}

// fakeSecurityRotator records rotation requests and returns configured results.
type fakeSecurityRotator struct {
	mu           sync.Mutex
	requests     []hubrotate.Request
	allowedRepos map[string][]string
	fn           func(req hubrotate.Request) (hubrotate.Result, error)
	fnCtx        func(ctx context.Context, req hubrotate.Request) (hubrotate.Result, error)
}

func (f *fakeSecurityRotator) AllowsRepo(rule string, repoRefs ...string) bool {
	f.mu.Lock()
	allowed := slices.Clone(f.allowedRepos[rule])
	f.mu.Unlock()
	if len(allowed) == 0 {
		return true
	}
	for _, a := range allowed {
		for _, ref := range repoRefs {
			if ref != "" && strings.EqualFold(a, ref) {
				return true
			}
		}
	}
	return false
}

func (f *fakeSecurityRotator) Execute(ctx context.Context, req hubrotate.Request) (hubrotate.Result, error) {
	f.mu.Lock()
	f.requests = append(f.requests, req)
	fn := f.fn
	fnCtx := f.fnCtx
	f.mu.Unlock()
	if fnCtx != nil {
		return fnCtx(ctx, req)
	}
	if fn != nil {
		return fn(req)
	}
	ok := true
	return hubrotate.Result{
		Rule:         req.Rule,
		Backend:      hubrotate.BackendAdapter,
		Status:       hubrotate.StatusSucceeded,
		Rotated:      true,
		VerifyPassed: &ok,
	}, nil
}

func (f *fakeSecurityRotator) calls() []hubrotate.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

// fakeSecurityAuditor records audit triggers and persists a manual audit row.
type fakeSecurityAuditor struct {
	mu    sync.Mutex
	repos []string
	store hubstore.Store
	fn    func(ctx context.Context, repo hubstore.Repo) (hubstore.SecurityAudit, error)
}

func (f *fakeSecurityAuditor) TriggerAudit(ctx context.Context, repo hubstore.Repo) (hubstore.SecurityAudit, error) {
	f.mu.Lock()
	f.repos = append(f.repos, repo.HubRepoID)
	fn := f.fn
	st := f.store
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, repo)
	}
	row := hubstore.SecurityAudit{
		AuditID:           "audit-manual-1",
		HubRepoID:         repo.HubRepoID,
		HeadSHA:           "abcdef123456",
		TriggerKind:       "manual",
		BeadID:            "lotan-sec-1",
		Status:            "scheduled",
		MatchedPathsCount: 3,
		Summary:           "manual review-appsec audit",
	}
	if st != nil {
		return st.UpsertSecurityAudit(ctx, row)
	}
	return row, nil
}

// fakeSecurityWebhook implements SecurityWebhookHandler for httptest suites.
type fakeSecurityWebhook struct {
	mu           sync.Mutex
	tokens       map[string]string
	allowedRepos map[string][]string
	formats      map[string]string
	store        hubstore.Store
	ingested     []security.Finding
}

func (f *fakeSecurityWebhook) Authenticate(_ context.Context, source, token string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	want, ok := f.tokens[source]
	return ok && want != "" && token == want, nil
}

func (f *fakeSecurityWebhook) AllowsSupervisor(_ context.Context, _ string, _ func(string) bool) (bool, error) {
	return true, nil
}

func (f *fakeSecurityWebhook) AllowsRepo(_ context.Context, source string, repo hubstore.Repo) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	allowed := f.allowedRepos[source]
	if len(allowed) == 0 {
		return true
	}
	return slices.Contains(allowed, repo.HubRepoID) || slices.Contains(allowed, repo.RepoName)
}

func (f *fakeSecurityWebhook) ingestedCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.ingested)
}

func (f *fakeSecurityWebhook) Format(source string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.formats[source]
}

func (f *fakeSecurityWebhook) Ingest(ctx context.Context, hubRepoID, source string, findings []security.Finding) (SecurityIngestOutcome, error) {
	f.mu.Lock()
	f.ingested = append(f.ingested, findings...)
	st := f.store
	f.mu.Unlock()
	p, ok := PrincipalFrom(ctx)
	isAdmin := ok && p.Role == RoleAdmin
	now := time.Now().UTC()
	out := SecurityIngestOutcome{Received: len(findings), FindingIDs: make([]string, 0, len(findings))}
	for _, item := range findings {
		if (!isAdmin || item.Source == "") && source != "" {
			item.Source = source
		}
		saved, err := UpsertIngestedSecurityFinding(ctx, st, hubRepoID, item, now, isAdmin)
		if err != nil {
			return out, err
		}
		out.Stored++
		out.FindingIDs = append(out.FindingIDs, saved.FindingID)
	}
	return out, nil
}

// fakeVaultService is an in-memory VaultService for HTTP and Connect tests.
type fakeVaultService struct {
	mu        sync.Mutex
	statusFn  func(ctx context.Context, repo hubstore.Repo) (VaultStatus, error)
	probeFn   func(ctx context.Context, repo hubstore.Repo, req hubvault.ProbeRequest) (hubvault.ProbeResult, error)
	seedFn    func(ctx context.Context, repo hubstore.Repo, req hubvault.SeedRequest) (hubvault.SeedResult, error)
	probeReqs []hubvault.ProbeRequest
	seedReqs  []hubvault.SeedRequest
}

func (f *fakeVaultService) Status(ctx context.Context, repo hubstore.Repo) (VaultStatus, error) {
	f.mu.Lock()
	fn := f.statusFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, repo)
	}
	return VaultStatus{
		StatusResult: hubvault.StatusResult{
			Reachable:    true,
			Initialized:  true,
			Sealed:       false,
			TokenValid:   true,
			TokenTTLSecs: 3600,
		},
		DefaultMount:  "kv",
		ProbePrefixes: []string{"kv/app/"},
	}, nil
}

func (f *fakeVaultService) Probe(ctx context.Context, repo hubstore.Repo, req hubvault.ProbeRequest) (hubvault.ProbeResult, error) {
	f.mu.Lock()
	f.probeReqs = append(f.probeReqs, req)
	fn := f.probeFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, repo, req)
	}
	mount := req.Mount
	if mount == "" {
		mount = "kv"
	}
	return hubvault.ProbeResult{
		Verdict:        hubvault.VerdictPresent,
		Mount:          mount,
		Path:           req.Path,
		SecretExists:   true,
		CurrentVersion: 1,
		Source:         hubvault.SourceMechanical,
	}, nil
}

func (f *fakeVaultService) Seed(ctx context.Context, repo hubstore.Repo, req hubvault.SeedRequest) (hubvault.SeedResult, error) {
	f.mu.Lock()
	f.seedReqs = append(f.seedReqs, req)
	fn := f.seedFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, repo, req)
	}
	mount := req.Mount
	if mount == "" {
		mount = "kv"
	}
	mode := req.Mode
	if mode == "" {
		mode = hubvault.SeedModeCreateOnly
	}
	return hubvault.SeedResult{
		Mount:       mount,
		Path:        req.Path,
		Mode:        mode,
		Version:     1,
		Noop:        false,
		Fingerprint: "SHA256:testfingerprint",
	}, nil
}

// fakePostResolveCancelStore wraps a hubstore.Store and invokes onResolved
// immediately after ResolveApproval commits, letting disconnect tests cancel
// the caller context deterministically before post-commit bookkeeping runs.
type fakePostResolveCancelStore struct {
	hubstore.Store
	onResolved func()
}

func (s *fakePostResolveCancelStore) ResolveApproval(ctx context.Context, d hubstore.ApprovalDecision) error {
	err := s.Store.ResolveApproval(ctx, d)
	if err == nil && s.onResolved != nil {
		s.onResolved()
	}
	return err
}
