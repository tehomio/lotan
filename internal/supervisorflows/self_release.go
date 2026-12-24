package supervisorflows

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/update"
)

// SelfReleaseFlowName is the registry name of the self-release flow.
const SelfReleaseFlowName = "self_release"

// Wake kinds the self-release flow emits; WakeReleaseFailed is shared with
// closeout.
const (
	// WakeReexecTimeout: a local conductor did not re-exec onto the new
	// binary in time; its waiting runs were left alone.
	WakeReexecTimeout = "reexec-timeout"
)

// Errors the self-release flow reports.
var (
	// ErrReleaseHold: RELEASE_HOLD exists at the target commit. The flow fails
	// closed: no tag, no install.
	ErrReleaseHold = errors.New("release-hold-active")
	// ErrNotExplicit: self-release ran on a periodic trigger.
	ErrNotExplicit = errors.New("supervisorflows: self_release runs only on an explicit trigger")
)

// Outcomes recorded in SelfReleaseResult.
const (
	SelfReleaseReleased         = "released"
	SelfReleaseAwaitingApproval = "awaiting-approval"
	SelfReleaseRejected         = "rejected"
	SelfReleaseFailed           = "release-failed"
	SelfReleaseReexecTimeout    = "reexec-timeout"
)

const (
	selfReleaseApprovalKind = "self_release"
	// selfReleasePollInterval and selfReleaseTimeout bound the release.yml
	// wait (the workflow's own limit is 30 minutes plus publish).
	selfReleasePollInterval = 30 * time.Second
	selfReleaseTimeout      = 45 * time.Minute
	// selfReleaseReexecInterval and selfReleaseReexecTimeout bound the wait
	// for each conductor to re-exec at its next service boundary.
	selfReleaseReexecInterval = 10 * time.Second
	selfReleaseReexecTimeout  = 10 * time.Minute
	selfReleaseClearReason    = "self-release installed a new lotan"
)

// SelfReleaseGit is the git side of a release in the lotan source checkout.
type SelfReleaseGit interface {
	// HasCmdLotan reports whether repo contains cmd/lotan.
	HasCmdLotan(ctx context.Context, repo string) (bool, error)
	// FetchMain fetches origin main and the tags, and returns the SHA of
	// origin/main.
	FetchMain(ctx context.Context, repo string) (sha string, err error)
	// HoldAt reports whether RELEASE_HOLD exists at the root of sha.
	HoldAt(ctx context.Context, repo, sha string) (bool, error)
	// Tags lists the repository's tags with the commit each names.
	Tags(ctx context.Context, repo string) ([]SelfReleaseTag, error)
	// TagAndPush creates the annotated, unsigned tag at sha and pushes it,
	// never forcing over an existing tag.
	TagAndPush(ctx context.Context, repo, tag, sha string) error
}

// SelfReleaseTag is one tag and the commit it names.
type SelfReleaseTag struct{ Name, SHA string }

// ReleaseRunState is the state of a release.yml run.
type ReleaseRunState string

// The states.
const (
	// ReleaseRunNone: the workflow has not started for the tag yet.
	ReleaseRunNone ReleaseRunState = "none"
	// ReleaseRunPending: queued or running.
	ReleaseRunPending ReleaseRunState = "pending"
	// ReleaseRunSuccess: finished and the release is published.
	ReleaseRunSuccess ReleaseRunState = "success"
	// ReleaseRunFailure: failed, cancelled or timed out.
	ReleaseRunFailure ReleaseRunState = "failure"
)

// ReleaseRunStatus is the release.yml run for a tag.
type ReleaseRunStatus struct {
	State ReleaseRunState
	URL   string
}

// SelfReleaseCI reads the release.yml workflow run.
type SelfReleaseCI interface {
	// ReleaseRun is the release.yml run for tag at sha.
	ReleaseRun(ctx context.Context, repo, tag, sha string) (ReleaseRunStatus, error)
}

// ApprovalStatus is a pending_approvals card's state.
type ApprovalStatus string

// The statuses.
const (
	ApprovalNone     ApprovalStatus = ""
	ApprovalPending  ApprovalStatus = "pending"
	ApprovalApproved ApprovalStatus = "approved"
	ApprovalRejected ApprovalStatus = "rejected"
)

// ApprovalRequest is a pending_approvals card.
type ApprovalRequest struct {
	ID      string
	Kind    string
	Repo    string
	Summary string
	Details string
}

// SelfReleaseApprovals is the supervisor's pending_approvals surface.
type SelfReleaseApprovals interface {
	// Status is the state of the card with id; ApprovalNone when it was never
	// requested.
	Status(ctx context.Context, id string) (ApprovalStatus, error)
	// Request publishes a card; it is idempotent per ID.
	Request(ctx context.Context, req ApprovalRequest) error
}

// SelfReleaseConductor is one local conductor and the runs waiting on it.
type SelfReleaseConductor struct {
	// Repo is the repository root it conducts; ClientID names the loop for
	// the relay (a local relay ignores it).
	Repo, ClientID string
	// PID is the conductor process, read from its loop.lock.
	PID int
	// WaitingRuns are the exhausted runs to clear once it runs the new
	// version.
	WaitingRuns []string
}

// SelfReleaseHost is the install side: everything that changes this host.
type SelfReleaseHost interface {
	// CaptureSnapshot captures the pre-install lotan binary, lotan-server (if
	// present), and reconcile records under $XDG_STATE_HOME/lotan/rollback/,
	// returning the snapshot ID.
	CaptureSnapshot(ctx context.Context, currentVersion string) (string, error)
	// Install atomically swaps the checksum-verified candidate over the
	// installed lotan, after probing that it reports version.
	Install(ctx context.Context, candidate, version string) error
	// Rollback restores snapshotID after a failed post-install InitUser or
	// Verify, re-reconciles user assets, and pins blockedVersion in hold.json.
	Rollback(ctx context.Context, snapshotID, blockedVersion, reason string) error
	// InitUser runs `lotan init --yes` outside any repository (user scope)
	// with the new binary.
	InitUser(ctx context.Context) error
	// Verify runs `lotan verify` for the repo, or outside any repository (user
	// scope) when user is true.
	Verify(ctx context.Context, repo string, user bool) error
	// Conductors lists the local conductors and their waiting runs.
	Conductors(ctx context.Context) ([]SelfReleaseConductor, error)
	// ConductorVersion is the version the running conductor reports; see
	// RunningVersion.
	ConductorVersion(ctx context.Context, pid int) (string, error)
}

// SelfReleaseResult is what the last Tick did, for `lotan supervisor
// self-release run --json`.
type SelfReleaseResult struct {
	Outcome string   `json:"outcome"`
	Tag     string   `json:"tag,omitempty"`
	SHA     string   `json:"sha,omitempty"`
	Cleared []string `json:"cleared_runs,omitempty"`
	// Lagging are the conductors that never re-exec'd, by repo.
	Lagging []string `json:"lagging_conductors,omitempty"`
}

// SelfReleaseFlow is Flow #4: cut, publish, install and roll out a lotan
// patch release. It runs only on an explicit trigger and fails closed.
type SelfReleaseFlow struct {
	Git       SelfReleaseGit
	CI        SelfReleaseCI
	Approvals SelfReleaseApprovals
	Host      SelfReleaseHost

	// Sleep waits between polls; nil sleeps for real. Tests replace it.
	Sleep func(ctx context.Context, d time.Duration) error
	// PollInterval and Timeout bound the release.yml wait; ReexecInterval
	// and ReexecTimeout the conductor re-exec wait. Zero means the default.
	PollInterval, Timeout         time.Duration
	ReexecInterval, ReexecTimeout time.Duration

	mu   sync.Mutex
	last SelfReleaseResult
}

var _ Flow = (*SelfReleaseFlow)(nil)

// Name implements Flow.
func (*SelfReleaseFlow) Name() string { return SelfReleaseFlowName }

// Enabled implements Flow.
func (*SelfReleaseFlow) Enabled(cfg config.Supervisor) bool { return cfg.SelfRelease.Enabled }

// Interval implements Flow: self-release never runs on a cadence.
func (*SelfReleaseFlow) Interval(config.Supervisor) time.Duration { return 0 }

// RunTimeout implements TimeoutFlow: one run may wait out the release workflow
// and then the conductors' re-exec, so it outlasts the runner's default bound.
func (f *SelfReleaseFlow) RunTimeout() time.Duration {
	return orDefault(f.Timeout, selfReleaseTimeout) + orDefault(f.ReexecTimeout, selfReleaseReexecTimeout) + 15*time.Minute
}

// Last is the result of the most recent Tick.
func (f *SelfReleaseFlow) Last() SelfReleaseResult {
	f.mu.Lock()
	defer f.mu.Unlock()
	r := f.last
	r.Cleared = append([]string(nil), r.Cleared...)
	r.Lagging = append([]string(nil), r.Lagging...)
	return r
}

func (f *SelfReleaseFlow) record(r SelfReleaseResult) {
	f.mu.Lock()
	f.last = r
	f.mu.Unlock()
}

func orDefault(d, def time.Duration) time.Duration {
	if d > 0 {
		return d
	}
	return def
}

func (f *SelfReleaseFlow) sleep(ctx context.Context, d time.Duration) error {
	if f.Sleep != nil {
		return f.Sleep(ctx, d)
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// Tick implements Flow. Every fork it cannot decide becomes a wake; a RELEASE_HOLD,
// a missing capability or a broken precondition fails the tick instead.
func (f *SelfReleaseFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	f.record(SelfReleaseResult{})
	if env.Trigger != TriggerExplicit {
		return nil, ErrNotExplicit
	}
	if f.Git == nil || f.CI == nil || f.Host == nil || env.Forge == nil || env.Relay == nil {
		return nil, errors.New("self_release: git, ci, host, forge and relay are required")
	}
	cfg := env.Config.SelfRelease
	if cfg.RequireApproval && f.Approvals == nil {
		return nil, errors.New("self_release: require_approval needs an approvals surface")
	}
	src := cfg.SourceRepo
	if src == "" {
		src = env.RepoRoot
	}
	if src == "" {
		return nil, errors.New("self_release: no source repo")
	}
	if ok, err := f.Git.HasCmdLotan(ctx, src); err != nil {
		return nil, fmt.Errorf("self_release: checking source repo: %w", err)
	} else if !ok {
		return nil, fmt.Errorf("self_release: %s does not contain cmd/lotan", src)
	}

	sha, err := f.Git.FetchMain(ctx, src)
	if err != nil {
		return nil, fmt.Errorf("self_release: fetching origin/main: %w", err)
	}
	if held, err := f.Git.HoldAt(ctx, src, sha); err != nil {
		return nil, fmt.Errorf("self_release: checking RELEASE_HOLD: %w", err)
	} else if held {
		return nil, fmt.Errorf("self_release: %w at %s", ErrReleaseHold, sha)
	}

	tag, tagged, err := f.nextTag(ctx, src, cfg.TagPrefix, sha)
	if err != nil {
		return nil, err
	}
	res := SelfReleaseResult{Tag: tag, SHA: sha}

	if cfg.RequireApproval {
		status, err := f.approval(ctx, src, tag, sha)
		if err != nil {
			return nil, err
		}
		switch status {
		case ApprovalApproved:
		case ApprovalRejected:
			res.Outcome = SelfReleaseRejected
			f.record(res)
			return nil, nil
		default:
			res.Outcome = SelfReleaseAwaitingApproval
			f.record(res)
			return nil, nil
		}
	}

	if !tagged {
		if err := f.Git.TagAndPush(ctx, src, tag, sha); err != nil {
			return nil, fmt.Errorf("self_release: tagging %s: %w", tag, err)
		}
	}

	wake := func(detail, runURL string) []WakeException {
		res.Outcome = SelfReleaseFailed
		f.record(res)
		detail = Scrub(detail, 256)
		return []WakeException{{
			Kind: WakeReleaseFailed, Severity: WakeEscalate, Repo: src, Target: tag,
			Summary:  "self-release " + tag + " failed: " + detail,
			Facts:    map[string]any{"tag": tag, "sha": sha, "detail": detail, "run_url": runURL},
			DedupKey: strings.Join([]string{SelfReleaseFlowName, WakeReleaseFailed, tag, runURL, detail}, "|"),
		}}
	}

	status, err := f.waitRelease(ctx, src, tag, sha)
	if err != nil {
		return nil, err
	}
	if status.State != ReleaseRunSuccess {
		detail := "release.yml " + string(status.State)
		if status.State != ReleaseRunFailure {
			detail = "release.yml did not finish before the timeout"
		}
		return wake(detail, status.URL), nil
	}

	version := strings.TrimPrefix(tag, cfg.TagPrefix)
	if err := f.install(ctx, env, src, tag, version); err != nil {
		return wake(err.Error(), status.URL), nil
	}

	return f.rollout(ctx, env, src, tag, version, res)
}

var tagVersionRE = regexp.MustCompile(`^(\d+)\.(\d+)\.(\d+)$`)

// parseTagVersion parses a stable X.Y.Z.
func parseTagVersion(s string) (v [3]int, ok bool) {
	m := tagVersionRE.FindStringSubmatch(s)
	if m == nil {
		return v, false
	}
	for i := range v {
		n, err := strconv.Atoi(m[i+1])
		if err != nil {
			return v, false
		}
		v[i] = n
	}
	return v, true
}

// nextTag picks the tag to release at sha: the highest <prefix>X.Y.Z when it
// already names sha (a resumed release), else its next patch.
func (f *SelfReleaseFlow) nextTag(ctx context.Context, src, prefix, sha string) (tag string, tagged bool, err error) {
	tags, err := f.Git.Tags(ctx, src)
	if err != nil {
		return "", false, fmt.Errorf("self_release: listing tags: %w", err)
	}
	var best [3]int
	var bestTag SelfReleaseTag
	for _, t := range tags {
		rest, ok := strings.CutPrefix(t.Name, prefix)
		if !ok {
			continue
		}
		v, ok := parseTagVersion(rest)
		if !ok {
			continue
		}
		if bestTag.Name == "" || v[0] > best[0] || (v[0] == best[0] && (v[1] > best[1] || (v[1] == best[1] && v[2] > best[2]))) {
			best, bestTag = v, t
		}
	}
	if bestTag.Name == "" {
		return "", false, fmt.Errorf("self_release: no %sX.Y.Z tag to bump", prefix)
	}
	if bestTag.SHA == sha {
		return bestTag.Name, true, nil
	}
	return fmt.Sprintf("%s%d.%d.%d", prefix, best[0], best[1], best[2]+1), false, nil
}

// approval returns the card's status, publishing the card when it is new.
func (f *SelfReleaseFlow) approval(ctx context.Context, src, tag, sha string) (ApprovalStatus, error) {
	id := strings.Join([]string{selfReleaseApprovalKind, tag, sha}, ":")
	status, err := f.Approvals.Status(ctx, id)
	if err != nil {
		return "", fmt.Errorf("self_release: reading approval: %w", err)
	}
	if status != ApprovalNone {
		return status, nil
	}
	err = f.Approvals.Request(ctx, ApprovalRequest{
		ID: id, Kind: selfReleaseApprovalKind, Repo: src,
		Summary: "Cut " + tag + " from " + sha,
		Details: "Tag and push " + tag + ", wait for release.yml, then install it and re-exec the local conductors.",
	})
	if err != nil {
		return "", fmt.Errorf("self_release: requesting approval: %w", err)
	}
	return ApprovalPending, nil
}

// waitRelease polls release.yml until it succeeds or fails, or the timeout's
// worth of polls ran out (then the last, unfinished status is returned).
func (f *SelfReleaseFlow) waitRelease(ctx context.Context, src, tag, sha string) (ReleaseRunStatus, error) {
	interval := orDefault(f.PollInterval, selfReleasePollInterval)
	polls := int(orDefault(f.Timeout, selfReleaseTimeout)/interval) + 1
	var status ReleaseRunStatus
	for i := 0; i < polls; i++ {
		var err error
		if status, err = f.CI.ReleaseRun(ctx, src, tag, sha); err != nil {
			return status, fmt.Errorf("self_release: reading release.yml run: %w", err)
		}
		if status.State == ReleaseRunSuccess || status.State == ReleaseRunFailure {
			return status, nil
		}
		if i < polls-1 {
			if err := f.sleep(ctx, interval); err != nil {
				return status, err
			}
		}
	}
	return status, nil
}

// install downloads the release asset and its sidecar, verifies the SHA-256
// before anything runs, installs it, and re-initializes and verifies the
// installed assets. Any error here is a failed release, not a failed tick.
func (f *SelfReleaseFlow) install(ctx context.Context, env Env, src, tag, version string) error {
	view, err := env.Forge.ViewRelease(ctx, src, tag)
	if err != nil {
		return fmt.Errorf("viewing release: %w", err)
	}
	if view.Draft {
		return errors.New("release is still a draft")
	}
	asset := update.AssetName(version)
	dir, err := os.MkdirTemp("", "lotan-self-release-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	for _, name := range []string{asset, asset + ".sha256"} {
		if err := env.Forge.DownloadReleaseAsset(ctx, src, tag, name, dir); err != nil {
			return fmt.Errorf("downloading %s: %w", name, err)
		}
	}
	candidate := filepath.Join(dir, asset)
	if err := update.VerifyChecksum(candidate, candidate+".sha256", asset); err != nil {
		return fmt.Errorf("checksum: %w", err)
	}
	snapID, err := f.Host.CaptureSnapshot(ctx, "")
	if err != nil {
		return fmt.Errorf("capturing pre-install snapshot: %w", err)
	}
	if err := f.Host.Install(ctx, candidate, version); err != nil {
		return fmt.Errorf("installing: %w", err)
	}
	rollbackOnErr := func(step string, stepErr error) error {
		reason := fmt.Sprintf("%s: %v", step, stepErr)
		if rbErr := f.Host.Rollback(ctx, snapID, version, reason); rbErr != nil {
			return fmt.Errorf("%s: %w (rollback of snapshot %s also failed: %v)", step, stepErr, snapID, rbErr)
		}
		return fmt.Errorf("%s: %w (rolled back using snapshot %s)", step, stepErr, snapID)
	}
	if err := f.Host.InitUser(ctx); err != nil {
		return rollbackOnErr("lotan init --yes (user scope)", err)
	}
	if err := f.Host.Verify(ctx, src, false); err != nil {
		return rollbackOnErr("lotan verify", err)
	}
	if err := f.Host.Verify(ctx, src, true); err != nil {
		return rollbackOnErr("lotan verify (user scope)", err)
	}
	return nil
}

// rollout waits for each local conductor to re-exec onto version, then
// clears the runs waiting on the ones that did. A conductor that did not
// keeps its runs and is reported once.
func (f *SelfReleaseFlow) rollout(ctx context.Context, env Env, src, tag, version string, res SelfReleaseResult) ([]WakeException, error) {
	conductors, err := f.Host.Conductors(ctx)
	if err != nil {
		return nil, fmt.Errorf("self_release: listing conductors: %w", err)
	}
	interval := orDefault(f.ReexecInterval, selfReleaseReexecInterval)
	polls := int(orDefault(f.ReexecTimeout, selfReleaseReexecTimeout)/interval) + 1

	pending := conductors
	for i := 0; i < polls && len(pending) > 0; i++ {
		var still []SelfReleaseConductor
		for _, c := range pending {
			got, err := f.Host.ConductorVersion(ctx, c.PID)
			if err != nil || strings.TrimSpace(got) != version {
				still = append(still, c)
				continue
			}
			for _, run := range c.WaitingRuns {
				err := env.Relay.ClearExhausted(ctx, c.ClientID, run, selfReleaseClearReason)
				switch {
				case err == nil:
					res.Cleared = append(res.Cleared, run)
				case errors.Is(err, ErrRelayRefused), errors.Is(err, ErrRelayNotFound), errors.Is(err, ErrRelayUnsupported):
					// Not exhausted any more, or a loop too old to ask; the
					// release itself is done.
					if env.Logf != nil {
						env.Logf("self_release: clearing run %s: %v", run, err)
					}
				default:
					return nil, fmt.Errorf("self_release: clearing run %s: %w", run, err)
				}
			}
		}
		pending = still
		if len(pending) > 0 && i < polls-1 {
			if err := f.sleep(ctx, interval); err != nil {
				return nil, err
			}
		}
	}

	res.Outcome = SelfReleaseReleased
	if len(pending) == 0 {
		f.record(res)
		return nil, nil
	}
	repos := make([]string, 0, len(pending))
	for _, c := range pending {
		repos = append(repos, c.Repo)
	}
	res.Outcome, res.Lagging = SelfReleaseReexecTimeout, repos
	f.record(res)
	return []WakeException{{
		Kind: WakeReexecTimeout, Severity: WakeEscalate, Repo: src, Target: tag,
		Summary:  fmt.Sprintf("%d conductor(s) did not re-exec onto %s; their waiting runs were not cleared", len(pending), version),
		Facts:    map[string]any{"tag": tag, "version": version, "conductors": repos},
		DedupKey: strings.Join(append([]string{SelfReleaseFlowName, WakeReexecTimeout, tag}, repos...), "|"),
	}}, nil
}

// CommandFunc runs argv and returns its trimmed standard output.
type CommandFunc func(ctx context.Context, argv []string) (string, error)

// RunningVersion is the version the process pid is running, for
// SelfReleaseHost.ConductorVersion. On Linux it runs /proc/<pid>/exe
// --version, which executes the process's own image, so it names the version
// that is running whatever is on disk. Elsewhere (Darwin has no /proc) it
// falls back to asking ps for the process's executable path and running that
// path's --version: weaker, since it reads the installed binary, but it also
// proves the process is still alive.
func RunningVersion(ctx context.Context, pid int, run CommandFunc) (string, error) {
	return runningVersion(ctx, runtime.GOOS, pid, run)
}

func runningVersion(ctx context.Context, goos string, pid int, run CommandFunc) (string, error) {
	if pid <= 0 {
		return "", fmt.Errorf("invalid pid %d", pid)
	}
	exe := "/proc/" + strconv.Itoa(pid) + "/exe"
	if goos != "linux" {
		path, err := run(ctx, []string{"ps", "-o", "comm=", "-p", strconv.Itoa(pid)})
		if err != nil {
			return "", err
		}
		if exe = strings.TrimSpace(path); exe == "" {
			return "", fmt.Errorf("process %d is not running", pid)
		}
	}
	out, err := run(ctx, []string{exe, "--version"})
	return strings.TrimSpace(out), err
}
