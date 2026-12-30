package hubsupervisor

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/watcher"
)

// The hub's side of beadless watch jobs: the WatchDispatcher routes WatchJobs
// to the watcher runners (and watch-capable workers) attached over
// HubService.Connect, matching each job's repository, plugin and runner tags,
// bounds it by a deadline, aborts it when that passes and reports every
// outcome to one handler (the WatcherCoordinator). It is never a bead
// dispatcher: a watcher runner is never leased a bead.

// ErrNoWatchRunner is returned by Dispatch when no attached runner matches a
// job's repository, plugin and tags with a free slot.
var ErrNoWatchRunner = errors.New("hubsupervisor: no connected watcher runner matches the job")

// Watch job outcome statuses the dispatcher synthesizes when a runner never
// reports one.
const (
	WatchStatusTimeout = string(watcher.StatusTimeout)
	WatchStatusRefused = string(watcher.StatusRefused)
	WatchStatusError   = string(watcher.StatusError)
)

// DefaultWatchJobTimeout bounds a job whose request names no timeout.
const DefaultWatchJobTimeout = 45 * time.Second

// Purposes a WatchRequest carries back on its outcome.
const (
	WatchPurposeProbe     = "probe"
	WatchPurposeDiagnose  = "diagnose"
	WatchPurposeChange    = "change"
	WatchPurposeRemediate = "remediate"
)

// WatchRequest is one job to dispatch.
type WatchRequest struct {
	HubRepoID string
	// RepoName is the owner/repo a runner must be registered for.
	RepoName   string
	IncidentID string
	// Kind is the WatchJob kind (watcher.JobKind*).
	Kind   string
	Plugin string
	Target string
	// Tags are the runner tags the job needs; a runner must carry all.
	Tags       []string
	Spec       watcher.JobSpec
	Timeout    time.Duration
	ApprovalID string
	// Purpose and Ref are the caller's own correlation, returned on the
	// outcome (e.g. "probe" and the check name, "remediate" and the action
	// id).
	Purpose string
	Ref     string
}

// WatchJobRef identifies a dispatched job.
type WatchJobRef struct {
	JobID      string
	Attempt    uint32
	ClientID   string
	IssuedAt   time.Time
	DeadlineAt time.Time
}

// WatchOutcome is a job's final outcome: the runner's result, or one the
// dispatcher synthesized (timeout, refused, runner gone).
type WatchOutcome struct {
	Request WatchRequest
	Job     WatchJobRef
	Result  *hubpb.WatchJobResult
}

// WatchRunnerStatus describes one attached runner for the runners API.
type WatchRunnerStatus struct {
	ClientID      string
	Mode          string
	RepoName      string
	Host          string
	Plugins       []string
	Tags          []string
	MaxConcurrent int32
	ActiveJobs    int
	HoldReason    string
	ConnectedAt   time.Time
}

// WatchDispatcherOptions configures a WatchDispatcher.
type WatchDispatcherOptions struct {
	// OnOutcome receives every job outcome, outside the dispatcher's lock;
	// SetOutcomeHandler sets it later.
	OnOutcome func(ctx context.Context, o WatchOutcome)
	Metrics   *telemetry.IncidentRecorder
	Now       func() time.Time
	Log       *slog.Logger
}

// WatchDispatcher routes WatchJobs to attached runners; it implements
// hubserver.WatchRouter.
type WatchDispatcher struct {
	o WatchDispatcherOptions

	mu      sync.Mutex
	runners map[string]*watchRunner
	jobs    map[string]*watchJob
	handler func(ctx context.Context, o WatchOutcome)
}

type watchRunner struct {
	r           hubserver.WatchRunner
	caps        *hubpb.WatchRunnerCapabilities
	holdReason  string
	inflight    int
	connectedAt time.Time
}

type watchJob struct {
	req      WatchRequest
	ref      WatchJobRef
	clientID string
	session  string
}

var _ hubserver.WatchRouter = (*WatchDispatcher)(nil)

// NewWatchDispatcher builds a WatchDispatcher.
func NewWatchDispatcher(o WatchDispatcherOptions) *WatchDispatcher {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	return &WatchDispatcher{o: o, runners: map[string]*watchRunner{}, jobs: map[string]*watchJob{}, handler: o.OnOutcome}
}

// SetOutcomeHandler sets the func every outcome is reported to.
func (d *WatchDispatcher) SetOutcomeHandler(fn func(ctx context.Context, o WatchOutcome)) {
	d.mu.Lock()
	d.handler = fn
	d.mu.Unlock()
}

func (d *WatchDispatcher) report(ctx context.Context, outs []WatchOutcome) {
	d.mu.Lock()
	fn := d.handler
	d.mu.Unlock()
	if fn == nil {
		return
	}
	for _, o := range outs {
		fn(ctx, o)
	}
}

// AttachRunner implements hubserver.WatchRouter. A runner that reconnects
// replaces its previous stream; the jobs it held there end as errors (never
// re-dispatched: a remediation must not run twice blind).
func (d *WatchDispatcher) AttachRunner(r hubserver.WatchRunner) func() {
	d.mu.Lock()
	var outs []WatchOutcome
	if old := d.runners[r.ClientID]; old != nil {
		outs = d.dropRunnerJobsLocked(r.ClientID, old.r.SessionID, "runner reconnected before the job finished")
	}
	d.runners[r.ClientID] = &watchRunner{r: r, caps: r.Capabilities, connectedAt: d.o.Now()}
	n := len(d.runners)
	d.mu.Unlock()
	d.o.Metrics.SetRunnersConnected(context.Background(), int64(n))
	d.report(context.Background(), outs)
	return func() {
		d.mu.Lock()
		cur := d.runners[r.ClientID]
		var outs []WatchOutcome
		if cur != nil && cur.r.SessionID == r.SessionID {
			delete(d.runners, r.ClientID)
			outs = d.dropRunnerJobsLocked(r.ClientID, r.SessionID, "runner disconnected before the job finished")
		}
		n := len(d.runners)
		d.mu.Unlock()
		d.o.Metrics.SetRunnersConnected(context.Background(), int64(n))
		d.report(context.Background(), outs)
	}
}

// dropRunnerJobsLocked ends the jobs one runner session held as errors.
func (d *WatchDispatcher) dropRunnerJobsLocked(clientID, sessionID, reason string) []WatchOutcome {
	var outs []WatchOutcome
	for id, j := range d.jobs {
		if j.clientID != clientID || j.session != sessionID {
			continue
		}
		delete(d.jobs, id)
		outs = append(outs, d.synth(j, WatchStatusError, reason))
	}
	sortOutcomes(outs)
	return outs
}

func sortOutcomes(outs []WatchOutcome) {
	slices.SortFunc(outs, func(a, b WatchOutcome) int { return cmp.Compare(a.Job.JobID, b.Job.JobID) })
}

func (d *WatchDispatcher) synth(j *watchJob, status, reason string) WatchOutcome {
	return WatchOutcome{Request: j.req, Job: j.ref, Result: &hubpb.WatchJobResult{
		JobId: j.ref.JobID, Attempt: j.ref.Attempt, Status: status, Summary: watcher.ScrubSummary(reason),
		Error: watcher.ScrubSummary(reason), CompletedAt: d.o.Now().UTC().Format(time.RFC3339),
	}}
}

// RunnerCapacity implements hubserver.WatchRouter. A job the runner holds
// that the hub does not know (one issued before a hub restart) is aborted:
// its outcome could not be applied, and it is never re-run blind.
func (d *WatchDispatcher) RunnerCapacity(_ context.Context, clientID, sessionID string, c *hubpb.WatchRunnerCapacity) {
	d.mu.Lock()
	r := d.runners[clientID]
	if r == nil || r.r.SessionID != sessionID {
		d.mu.Unlock()
		return
	}
	if caps := c.GetCapabilities(); caps != nil {
		r.caps = caps
	}
	r.holdReason = c.GetHoldReason()
	var unknown []string
	for _, id := range c.GetActiveJobIds() {
		if j := d.jobs[id]; j == nil || j.clientID != clientID {
			unknown = append(unknown, id)
		}
	}
	send := r.r.Send
	d.mu.Unlock()
	for _, id := range unknown {
		if err := send(&hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_AbortWatchJob{AbortWatchJob: &hubpb.AbortWatchJob{
			JobId: id, Reason: "the hub does not know this job (it restarted); not retried",
		}}}); err != nil {
			d.o.Log.Debug("watch job abort not sent", "client", clientID, "job", id, "err", err)
		}
	}
}

// takeJob removes and returns the job a runner session reports on; nil for
// an unknown job, a stale attempt, or another runner's job.
func (d *WatchDispatcher) takeJob(clientID, sessionID, jobID string, attempt uint32) *watchJob {
	d.mu.Lock()
	defer d.mu.Unlock()
	j := d.jobs[jobID]
	if j == nil || j.clientID != clientID || j.session != sessionID || j.ref.Attempt != attempt {
		return nil
	}
	delete(d.jobs, jobID)
	if r := d.runners[clientID]; r != nil && r.inflight > 0 {
		r.inflight--
	}
	return j
}

// JobAck implements hubserver.WatchRouter: a refusal ends the job as
// "refused".
func (d *WatchDispatcher) JobAck(ctx context.Context, clientID, sessionID string, a *hubpb.WatchJobAck) {
	if a.GetAccepted() {
		return
	}
	j := d.takeJob(clientID, sessionID, a.GetJobId(), a.GetAttempt())
	if j == nil {
		return
	}
	d.report(ctx, []WatchOutcome{d.synth(j, WatchStatusRefused, "runner refused the job: "+a.GetReason())})
}

// JobResult implements hubserver.WatchRouter. A result for an unknown job
// (one aborted at its deadline, or issued before a hub restart) is dropped.
func (d *WatchDispatcher) JobResult(ctx context.Context, clientID, sessionID string, r *hubpb.WatchJobResult) {
	j := d.takeJob(clientID, sessionID, r.GetJobId(), r.GetAttempt())
	if j == nil {
		d.o.Log.Debug("watch job result for an unknown job dropped", "client", clientID, "job", r.GetJobId())
		return
	}
	res := scrubResult(r)
	d.report(ctx, []WatchOutcome{{Request: j.req, Job: j.ref, Result: res}})
}

// scrubResult bounds a runner's result to the wire limits again: the runner
// is trusted to run the job, not to size what the hub stores.
func scrubResult(r *hubpb.WatchJobResult) *hubpb.WatchJobResult {
	out := &hubpb.WatchJobResult{
		JobId: r.GetJobId(), Attempt: r.GetAttempt(), Status: knownStatus(r.GetStatus()), Severity: r.GetSeverity(),
		Summary: watcher.ScrubSummary(r.GetSummary()), FingerprintHint: watcher.TruncateUTF8(r.GetFingerprintHint(), 128),
		DurationMs: r.GetDurationMs(), CompletedAt: r.GetCompletedAt(), Error: watcher.ScrubSummary(r.GetError()),
		Truncated: r.GetTruncated(), PreCheckPassed: r.GetPreCheckPassed(), PostVerifyPassed: r.GetPostVerifyPassed(),
		Silenced: r.GetSilenced(), SilenceReason: watcher.ScrubSummary(r.GetSilenceReason()),
	}
	if ev := r.GetEvidenceJson(); ev != "" {
		var trunc bool
		out.EvidenceJson, trunc = watcher.ScrubEvidence(ev)
		out.Truncated = out.Truncated || trunc
	}
	return out
}

// knownStatus keeps a runner's status to the watcher.Status values; anything
// else is an error.
func knownStatus(s string) string {
	switch watcher.Status(s) {
	case watcher.StatusOK, watcher.StatusDegraded, watcher.StatusFailing, watcher.StatusSuppressed,
		watcher.StatusError, watcher.StatusTimeout, watcher.StatusRefused:
		return s
	}
	return WatchStatusError
}

// matches reports whether runner r can run a job of repoName needing plugin
// (any when empty) and every tag.
func (r *watchRunner) matches(repoName, plugin string, tags []string) bool {
	if !strings.EqualFold(strings.TrimSpace(r.r.RepoName), strings.TrimSpace(repoName)) || r.caps == nil {
		return false
	}
	if plugin != "" && !slices.Contains(r.caps.GetPlugins(), plugin) {
		return false
	}
	for _, t := range tags {
		if !slices.Contains(r.caps.GetTags(), t) {
			return false
		}
	}
	return true
}

// available is matches plus a free slot on a runner not held: the one
// eligibility predicate Dispatch and AvailableRunners share.
func (r *watchRunner) available(repoName, plugin string, tags []string) bool {
	return r.matches(repoName, plugin, tags) && r.free() > 0
}

func (r *watchRunner) free() int {
	if r.holdReason != "" {
		return 0
	}
	maxC := int(r.caps.GetMaxConcurrent())
	if maxC <= 0 {
		maxC = 1
	}
	return maxC - r.inflight
}

// MatchingRunners counts the attached runners of repoName carrying every tag
// and, when plugin is set, that plugin; free slots are not required.
func (d *WatchDispatcher) MatchingRunners(repoName, plugin string, tags []string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, r := range d.runners {
		if r.matches(repoName, plugin, tags) {
			n++
		}
	}
	return n
}

// AvailableRunners counts the attached runners Dispatch could send a job
// matching repoName, plugin and tags to now: matching, not held and with a
// free slot.
func (d *WatchDispatcher) AvailableRunners(repoName, plugin string, tags []string) int {
	d.mu.Lock()
	defer d.mu.Unlock()
	n := 0
	for _, r := range d.runners {
		if r.available(repoName, plugin, tags) {
			n++
		}
	}
	return n
}

// Dispatch sends req to the matching runner with the most free slots (ties by
// client id) and returns the job's reference; ErrNoWatchRunner when none can
// take it. The outcome arrives later on the outcome handler.
func (d *WatchDispatcher) Dispatch(_ context.Context, req WatchRequest) (WatchJobRef, error) {
	if strings.TrimSpace(req.RepoName) == "" {
		return WatchJobRef{}, errors.New("hubsupervisor: a watch job needs a repository")
	}
	spec, err := req.Spec.Encode()
	if err != nil {
		return WatchJobRef{}, err
	}
	timeout := req.Timeout
	if timeout <= 0 {
		timeout = DefaultWatchJobTimeout
	}
	now := d.o.Now().UTC()
	d.mu.Lock()
	var best *watchRunner
	for _, r := range d.runners {
		if !r.available(req.RepoName, req.Plugin, req.Tags) {
			continue
		}
		if best == nil || r.free() > best.free() || (r.free() == best.free() && r.r.ClientID < best.r.ClientID) {
			best = r
		}
	}
	if best == nil {
		d.mu.Unlock()
		return WatchJobRef{}, ErrNoWatchRunner
	}
	ref := WatchJobRef{JobID: newWatchID(), Attempt: 1, ClientID: best.r.ClientID, IssuedAt: now, DeadlineAt: now.Add(timeout)}
	best.inflight++
	d.jobs[ref.JobID] = &watchJob{req: req, ref: ref, clientID: best.r.ClientID, session: best.r.SessionID}
	send, session := best.r.Send, best.r.SessionID
	d.mu.Unlock()
	err = send(&hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_DispatchWatchJob{DispatchWatchJob: &hubpb.WatchJob{
		JobId: ref.JobID, Attempt: ref.Attempt, HubRepoId: req.HubRepoID, IncidentId: req.IncidentID, Kind: req.Kind,
		Plugin: req.Plugin, TargetName: req.Target, SpecJson: spec, Timeout: timeout.String(),
		IssuedAt: now.Format(time.RFC3339), DeadlineAt: ref.DeadlineAt.Format(time.RFC3339), ApprovalId: req.ApprovalID,
	}}})
	if err != nil {
		d.takeJob(ref.ClientID, session, ref.JobID, ref.Attempt)
		return WatchJobRef{}, fmt.Errorf("hubsupervisor: sending watch job: %w", err)
	}
	return ref, nil
}

// Sweep aborts every job past its deadline (best-effort AbortWatchJob to its
// runner) and reports it as "timeout". Call it without holding a lock the
// outcome handler takes.
func (d *WatchDispatcher) Sweep(ctx context.Context) {
	now := d.o.Now()
	d.mu.Lock()
	type abort struct {
		send func(*hubpb.ConnectResponse) error
		job  *watchJob
	}
	var aborts []abort
	var outs []WatchOutcome
	for id, j := range d.jobs {
		if now.Before(j.ref.DeadlineAt) {
			continue
		}
		delete(d.jobs, id)
		var send func(*hubpb.ConnectResponse) error
		if r := d.runners[j.clientID]; r != nil {
			if r.inflight > 0 {
				r.inflight--
			}
			send = r.r.Send
		}
		aborts = append(aborts, abort{send: send, job: j})
		outs = append(outs, d.synth(j, WatchStatusTimeout, "watch job passed its deadline and was aborted"))
	}
	d.mu.Unlock()
	for _, a := range aborts {
		if a.send == nil {
			continue
		}
		if err := a.send(&hubpb.ConnectResponse{Body: &hubpb.ConnectResponse_AbortWatchJob{AbortWatchJob: &hubpb.AbortWatchJob{
			JobId: a.job.ref.JobID, Attempt: a.job.ref.Attempt, Reason: "deadline passed",
		}}}); err != nil {
			d.o.Log.Debug("watch job abort not sent", "client", a.job.clientID, "job", a.job.ref.JobID, "err", err)
		}
	}
	sortOutcomes(outs)
	d.report(ctx, outs)
}

// Runners lists the attached runners, by client id.
func (d *WatchDispatcher) Runners() []WatchRunnerStatus {
	d.mu.Lock()
	defer d.mu.Unlock()
	out := make([]WatchRunnerStatus, 0, len(d.runners))
	for _, r := range d.runners {
		out = append(out, WatchRunnerStatus{
			ClientID: r.r.ClientID, Mode: r.r.Mode, RepoName: r.r.RepoName, Host: r.r.Host,
			Plugins: slices.Clone(r.caps.GetPlugins()), Tags: slices.Clone(r.caps.GetTags()),
			MaxConcurrent: r.caps.GetMaxConcurrent(), ActiveJobs: r.inflight, HoldReason: r.holdReason, ConnectedAt: r.connectedAt,
		})
	}
	slices.SortFunc(out, func(a, b WatchRunnerStatus) int { return cmp.Compare(a.ClientID, b.ClientID) })
	return out
}

func newWatchID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "wj-" + hex.EncodeToString(b[:])
}
