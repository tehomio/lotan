package hubcloseout

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/closeout"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// DefaultPRCloseoutTimeout bounds one PR closeout run.
const DefaultPRCloseoutTimeout = 5 * time.Minute

// prCloseoutAction is the hub_action_audit action of one closeout run.
const prCloseoutAction = "pr.closeout.run"

// auditWriteTimeout bounds the audit and wake writes of a finished run; they
// outlive the run's own (possibly expired or cancelled) context.
const auditWriteTimeout = 10 * time.Second

// The wake kinds a PR closeout run emits besides the closeout flow's own
// (supervisorflows.WakeDeltaSpecUnsynced and WakeMergeConflict).
const (
	wakeHeadMoved       = "head-moved"
	wakeArchiveAmbig    = "archive-ambiguous"
	wakeArchiveRefused  = "archive-refused"
	wakePushFailed      = "closeout-push-failed"
	wakeDefaultBranch   = "closeout-default-branch"
	wakeCloseoutFailed  = "closeout-failed"
	maxCloseoutErrBytes = 256
)

// PRCloseoutOptions configures a PRCloseoutWorker.
type PRCloseoutOptions struct {
	// BaseCtx is the server's loops context: every run derives from it (never
	// from the request that triggered it), and a cancelled BaseCtx rejects new
	// triggers. Nil is context.Background().
	BaseCtx context.Context
	Mirrors *Mirrors
	// Beads is the repo's tracker; optional. It names the OpenSpec change of
	// an epic/<id> head branch.
	Beads func(repo hubstore.Repo) (beads.Client, error)
	// Audit receives one pr.closeout.run row per run.
	Audit interface {
		AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
	}
	// EmitWake delivers a refusal or conflict to the supervisors.
	EmitWake func(ctx context.Context, e supervisorflows.WakeException)
	// Timeout bounds one run; zero is DefaultPRCloseoutTimeout.
	Timeout time.Duration
	Now     func() time.Time
	Log     *slog.Logger
}

// PRCloseoutWorker runs the server-side PR closeout asynchronously: for one
// pull request it archives the PR's active OpenSpec change, merges the default
// branch into the head branch (never a rebase) only when GitHub reports merge
// conflicts, and fast-forward pushes the result if HEAD moved, all in a
// detached, hookless worktree of the repo's mirror. It never merges the PR. It
// structurally satisfies hubserver.CloseoutTrigger.
type PRCloseoutWorker struct {
	o PRCloseoutOptions

	mu       sync.Mutex
	inflight map[prKey]struct{}
	idle     *sync.Cond // signalled when a run ends
}

type prKey struct {
	repo string
	num  int
}

// NewPRCloseoutWorker returns a PRCloseoutWorker.
func NewPRCloseoutWorker(o PRCloseoutOptions) *PRCloseoutWorker {
	if o.BaseCtx == nil {
		o.BaseCtx = context.Background()
	}
	if o.Timeout <= 0 {
		o.Timeout = DefaultPRCloseoutTimeout
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	w := &PRCloseoutWorker{o: o, inflight: map[prKey]struct{}{}}
	w.idle = sync.NewCond(&w.mu)
	return w
}

// TriggerCloseout starts the closeout of pr in the background and returns at
// once. A run already in flight for the same (repo, PR) makes it a no-op that
// returns nil; a cancelled BaseCtx (server shutting down) refuses it. The run
// is bound to BaseCtx and Timeout, not to ctx.
func (w *PRCloseoutWorker) TriggerCloseout(_ context.Context, repo hubstore.Repo, pr supervisorforge.PRSummary) error {
	if pr.HeadRef == "" || pr.HeadSHA == "" {
		return fmt.Errorf("hubcloseout: PR #%d has no head ref or sha to close out", pr.Number)
	}
	key := prKey{repo: repo.HubRepoID, num: pr.Number}
	w.mu.Lock()
	if err := w.o.BaseCtx.Err(); err != nil {
		w.mu.Unlock()
		return fmt.Errorf("hubcloseout: server is shutting down: %w", err)
	}
	if _, running := w.inflight[key]; running {
		w.mu.Unlock()
		w.o.Log.Debug("pr closeout already running", "repo", key.repo, "pr", key.num)
		return nil
	}
	w.inflight[key] = struct{}{}
	w.mu.Unlock()

	go func() {
		defer func() {
			w.mu.Lock()
			delete(w.inflight, key)
			w.mu.Unlock()
			w.idle.Broadcast()
		}()
		runCtx, cancel := context.WithTimeout(w.o.BaseCtx, w.o.Timeout)
		defer cancel()
		w.run(runCtx, repo, pr)
	}()
	return nil
}

// Wait blocks until every run in flight has finished. Call it after BaseCtx is
// cancelled, so no new run can start behind it.
func (w *PRCloseoutWorker) Wait() {
	w.mu.Lock()
	defer w.mu.Unlock()
	for len(w.inflight) > 0 {
		w.idle.Wait()
	}
}

// closeoutResult is a run's audit detail.
type closeoutResult struct {
	ArchivedChange string `json:"archivedChange"`
	MergedBase     bool   `json:"mergedBase"`
	Pushed         bool   `json:"pushed"`
	OldHead        string `json:"oldHead"`
	NewHead        string `json:"newHead"`
}

// closeoutFailure is a run that stopped without pushing for a reason the
// supervisor can act on: it becomes a failed audit row and a wake.
type closeoutFailure struct {
	kind     string
	severity supervisorflows.WakeSeverity
	summary  string
	facts    map[string]any
}

func (f *closeoutFailure) Error() string { return f.kind + ": " + f.summary }

func (w *PRCloseoutWorker) run(ctx context.Context, repo hubstore.Repo, pr supervisorforge.PRSummary) {
	res := closeoutResult{OldHead: pr.HeadSHA}
	var err error
	if pr.HeadRef == defaultBranch(repo) {
		err = &closeoutFailure{
			kind: wakeDefaultBranch, severity: supervisorflows.WakeEscalate,
			summary: fmt.Sprintf("PR #%d's head branch is the default branch %s; closeout never mutates it", pr.Number, pr.HeadRef),
		}
	} else {
		err = w.o.Mirrors.WithWorktree(ctx, repo, mirrorRemote+"/"+pr.HeadRef, func(wt *Worktree) error {
			return w.closeout(ctx, repo, pr, wt, &res)
		})
	}
	w.finish(repo, pr, res, err)
}

// closeout is one run inside the worktree of origin/<head ref>.
func (w *PRCloseoutWorker) closeout(ctx context.Context, repo hubstore.Repo, pr supervisorforge.PRSummary, wt *Worktree, res *closeoutResult) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	head, err := wt.Head()
	if err != nil {
		return err
	}
	res.OldHead, res.NewHead = head, head
	if head != pr.HeadSHA {
		return &closeoutFailure{
			kind: wakeHeadMoved, severity: supervisorflows.WakeActionable,
			summary: fmt.Sprintf("%s moved to %s since PR #%d was read at %s; re-run closeout", pr.HeadRef, short(head), pr.Number, short(pr.HeadSHA)),
			facts:   map[string]any{"expected": pr.HeadSHA, "actual": head},
		}
	}
	base := mirrorRemote + "/" + defaultBranch(repo)
	epicID := strings.TrimPrefix(pr.HeadRef, "epic/")
	if epicID == pr.HeadRef {
		epicID = ""
	}
	change, err := w.discoverChange(repo, wt, base, epicID)
	if err != nil {
		return err
	}
	if change != "" {
		if err := w.archive(ctx, wt, change, epicID); err != nil {
			return err
		}
		res.ArchivedChange = change
	}
	if isConflictingPR(pr) {
		if ancestor, err := isAncestor(wt, base); err != nil {
			return err
		} else if !ancestor {
			m, err := wt.Merge(ctx, base)
			if err != nil {
				return err
			}
			if m.Conflict {
				return &closeoutFailure{
					kind: supervisorflows.WakeMergeConflict, severity: supervisorflows.WakeActionable,
					summary: fmt.Sprintf("merging %s into PR #%d conflicts", base, pr.Number),
					facts:   map[string]any{"files": m.Files},
				}
			}
			res.MergedBase = true
		}
	}
	if res.NewHead, err = wt.Head(); err != nil {
		return err
	}
	if res.NewHead != res.OldHead {
		if err := wt.Push(ctx, pr.HeadRef); err != nil {
			return &closeoutFailure{
				kind: wakePushFailed, severity: supervisorflows.WakeActionable,
				summary: fmt.Sprintf("pushing %s for PR #%d failed: %s", pr.HeadRef, pr.Number, scrubErr(err)),
			}
		}
		res.Pushed = true
	}
	return nil
}

// archive archives change in the worktree. A refusal is a closeoutFailure.
func (w *PRCloseoutWorker) archive(ctx context.Context, wt *Worktree, change, epicID string) error {
	err := wt.Archive(ctx, change, epicID)
	var refusal *supervisorflows.ArchiveRefusal
	if !errors.As(err, &refusal) {
		return err
	}
	f := &closeoutFailure{
		kind: wakeArchiveRefused, severity: supervisorflows.WakeActionable,
		facts: map[string]any{"change": change, "reason": refusal.Reason, "detail": supervisorflows.Scrub(refusal.Detail, maxCloseoutErrBytes)},
	}
	if refusal.Reason == "delta-spec-unsynced" {
		f.kind = supervisorflows.WakeDeltaSpecUnsynced
		f.summary = "delta specs of change " + change + " are not synced into openspec/specs/: " + supervisorflows.Scrub(refusal.Detail, maxCloseoutErrBytes)
	} else {
		f.summary = "archiving change " + change + " was refused (" + supervisorflows.Scrub(refusal.Reason, 64) + "): " + supervisorflows.Scrub(refusal.Detail, maxCloseoutErrBytes)
	}
	return f
}

// discoverChange names the one active OpenSpec change to archive, or "" for
// none. An epic's own tracker record wins; otherwise the active changes the PR
// touches decide, and more than one is a refusal: the worker never guesses.
func (w *PRCloseoutWorker) discoverChange(repo hubstore.Repo, wt *Worktree, base, epicID string) (string, error) {
	if epicID != "" && w.o.Beads != nil {
		if change, ok := w.epicChange(repo, epicID); ok {
			if isDir(filepath.Join(wt.Dir(), "openspec", "changes", change)) {
				return change, nil
			}
			return "", nil // already archived
		}
	}
	r, err := wt.runner.Run([]string{"git", "diff", "--name-only", "-z", base + "...HEAD", "--", "openspec/changes/"}, process.Options{Cwd: wt.Dir()})
	if err != nil {
		return "", err
	}
	seen := map[string]struct{}{}
	for _, p := range strings.Split(r.Stdout, "\x00") {
		parts := strings.Split(p, "/")
		if len(parts) < 4 || parts[0] != "openspec" || parts[1] != "changes" {
			continue // a file directly under openspec/changes/, not a change
		}
		if name := parts[2]; name != "archive" && !strings.HasPrefix(name, ".") &&
			isDir(filepath.Join(wt.Dir(), "openspec", "changes", name)) {
			seen[name] = struct{}{}
		}
	}
	names := make([]string, 0, len(seen))
	for name := range seen {
		names = append(names, name)
	}
	sort.Strings(names)
	switch len(names) {
	case 0:
		return "", nil
	case 1:
		return names[0], nil
	}
	return "", &closeoutFailure{
		kind: wakeArchiveAmbig, severity: supervisorflows.WakeActionable,
		summary: "the PR touches several active OpenSpec changes (" + strings.Join(names, ", ") + "); archive the right one by hand",
		facts:   map[string]any{"changes": names},
	}
}

// epicChange is the OpenSpec change epicID's tracker record names, if any. A
// tracker failure is not fatal: the diff decides instead.
func (w *PRCloseoutWorker) epicChange(repo hubstore.Repo, epicID string) (string, bool) {
	bc, err := w.o.Beads(repo)
	if err != nil {
		w.o.Log.Warn("pr closeout: tracker unavailable", "repo", repo.HubRepoID, "err", scrubErr(err))
		return "", false
	}
	rec, err := bc.Show(epicID)
	if err != nil {
		w.o.Log.Warn("pr closeout: cannot read the epic", "repo", repo.HubRepoID, "epic", epicID, "err", scrubErr(err))
		return "", false
	}
	return closeout.OpenSpecChangeOf(rec)
}

// isConflictingPR reports whether GitHub says the PR cannot merge cleanly into
// its base. Base-branch merging runs only on conflicting PRs; clean behind PRs
// skip merging origin/<default>.
func isConflictingPR(pr supervisorforge.PRSummary) bool {
	return strings.EqualFold(strings.TrimSpace(pr.Mergeable), "CONFLICTING") ||
		strings.EqualFold(strings.TrimSpace(pr.MergeStateStatus), "DIRTY")
}

// isAncestor is whether base is already an ancestor of the worktree's HEAD.
func isAncestor(wt *Worktree, base string) (bool, error) {
	r, err := wt.runner.Run([]string{"git", "merge-base", "--is-ancestor", base, "HEAD"}, process.Options{Cwd: wt.Dir(), NoCheck: true})
	if err != nil {
		return false, err
	}
	switch r.ReturnCode {
	case 0:
		return true, nil
	case 1:
		return false, nil
	}
	return false, fmt.Errorf("git merge-base --is-ancestor %s HEAD exited %d: %s", base, r.ReturnCode, scrubText(r.Stderr))
}

// finish records the run: a durable audit row and, for a failure, a wake. Both
// use a context detached from the run's, so a timed-out or cancelled run still
// reports.
func (w *PRCloseoutWorker) finish(repo hubstore.Repo, pr supervisorforge.PRSummary, res closeoutResult, runErr error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(w.o.BaseCtx), auditWriteTimeout)
	defer cancel()
	target := "#" + strconv.Itoa(pr.Number)
	entry := hubstore.AuditEntry{
		At: w.o.Now(), ActorRole: "system", ActorName: "hubcloseout", HubRepoID: repo.HubRepoID,
		Action: prCloseoutAction, Target: target, Outcome: hubstore.AuditOK,
	}
	if runErr != nil {
		var f *closeoutFailure
		if !errors.As(runErr, &f) {
			f = &closeoutFailure{
				kind: wakeCloseoutFailed, severity: supervisorflows.WakeEscalate,
				summary: fmt.Sprintf("closing out PR #%d failed: %s", pr.Number, scrubErr(runErr)),
			}
		}
		entry.Outcome, entry.Reason = hubstore.AuditFailed, f.kind
		w.o.Log.Warn("pr closeout failed", "repo", repo.HubRepoID, "pr", pr.Number, "kind", f.kind, "detail", f.summary)
		if w.o.EmitWake != nil {
			facts := map[string]any{"pr": pr.Number, "head_ref": pr.HeadRef}
			for k, v := range f.facts {
				facts[k] = v
			}
			w.o.EmitWake(ctx, supervisorflows.WakeException{
				Flow: supervisorflows.CloseoutFlowName, Kind: f.kind, Severity: f.severity, Repo: repo.HubRepoID, Target: strconv.Itoa(pr.Number),
				Summary: supervisorflows.Scrub(f.summary, supervisorflows.MaxWakeSummaryBytes), Facts: facts,
				DedupKey: strings.Join([]string{supervisorflows.CloseoutFlowName, f.kind, repo.HubRepoID, strconv.Itoa(pr.Number), pr.HeadSHA}, "|"),
			})
		}
	}
	detail, err := json.Marshal(res)
	if err != nil {
		detail = []byte("{}")
	}
	entry.DetailJSON = string(detail)
	if w.o.Audit == nil {
		return
	}
	if _, err := w.o.Audit.AppendAudit(ctx, entry); err != nil {
		w.o.Log.Error("pr closeout: cannot append the audit row", "repo", repo.HubRepoID, "pr", pr.Number, "err", scrubErr(err))
	}
}

func isDir(p string) bool {
	fi, err := os.Lstat(p)
	return err == nil && fi.IsDir()
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

// scrubText bounds s and strips terminal controls and secrets, for a message
// that reaches a wake, the audit table or a log.
func scrubText(s string) string {
	return supervisorflows.Scrub(redact.Secrets(s), maxCloseoutErrBytes)
}

func scrubErr(err error) string { return scrubText(err.Error()) }
