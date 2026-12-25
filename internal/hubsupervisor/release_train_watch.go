package hubsupervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/releasetrain"
	"github.com/tehomio/lotan/internal/supervisorflows"
)

// ReleaseTrainFlowName is the flow name of the release-train watcher's wakes.
const ReleaseTrainFlowName = "release-train"

// ReleaseTags reports a repository's newest published release.
type ReleaseTags interface {
	// LatestReleaseTag is the tag of repo's newest published release, ""
	// when it has none.
	LatestReleaseTag(ctx context.Context, repo hubstore.Repo) (string, error)
}

// ReleaseTrainStore is the part of the store the watcher uses.
type ReleaseTrainStore interface {
	ListRepos(ctx context.Context) ([]hubstore.Repo, error)
	ReleaseTrainReader
	UpsertReleaseTrain(ctx context.Context, rt hubstore.ReleaseTrain) error
	UpsertReleaseTrainIfUpdatedAt(ctx context.Context, rt hubstore.ReleaseTrain, expectedUpdatedAt time.Time) error
}

// ReleaseTrainWatcher returns a repository to patch-only when it publishes a
// new .0 release (vX.Y.0, X.Y.0 or <prefix>/vX.Y.0, internal/releasetrain).
// For a tag newer than hub_release_train.last_major_tag it silently records
// mode=patch-only and last_major_tag=<tag>, appends one release_train.auto_close
// audit row and calls OnChange; it opens no approval card and returns no wake.
// A repeat tick of the same tag changes nothing: the tag is then
// last_major_tag. Holds are left as they are, and while one is set so is
// updated_by: the hold keeps its author.
type ReleaseTrainWatcher struct {
	Store ReleaseTrainStore
	Tags  ReleaseTags
	// Audit, when set, receives the release_train.auto_close row of a change.
	Audit AuditAppender
	// OnChange, when set, is called after a repo's release train changed
	// (the Hub's SSE release-train update).
	OnChange func(hubRepoID string)
	// Actor is updated_by of the change; "" is DefaultActor.
	Actor string
	Now   func() time.Time
	// Lock takes the hub server's per-repository release-state lock, held
	// around the watcher's read and rewrite of a release train so a hold set
	// meanwhile is never erased; nil takes no lock.
	Lock func(hubRepoID string) func()
}

// AuditAppender appends hub_action_audit rows.
type AuditAppender interface {
	AppendAudit(ctx context.Context, e hubstore.AuditEntry) (hubstore.AuditEntry, error)
}

// AuditActionReleaseTrainAutoClose is the audit action of a silent return to
// patch-only.
const AuditActionReleaseTrainAutoClose = "release_train.auto_close"

func (w *ReleaseTrainWatcher) now() time.Time {
	if w.Now != nil {
		return w.Now()
	}
	return time.Now()
}

// Tick checks every repository once. A failing repository does not stop the
// others; the errors are joined.
func (w *ReleaseTrainWatcher) Tick(ctx context.Context) ([]supervisorflows.WakeException, error) {
	repos, err := w.Store.ListRepos(ctx)
	if err != nil {
		return nil, err
	}
	var wakes []supervisorflows.WakeException
	var errs []error
	for _, repo := range repos {
		wake, err := w.repo(ctx, repo)
		if err != nil {
			errs = append(errs, fmt.Errorf("release train %s: %w", repo.HubRepoID, err))
			continue
		}
		wakes = append(wakes, wake...)
	}
	return wakes, errors.Join(errs...)
}

func (w *ReleaseTrainWatcher) repo(ctx context.Context, repo hubstore.Repo) ([]supervisorflows.WakeException, error) {
	tag, err := w.Tags.LatestReleaseTag(ctx, repo)
	if err != nil {
		return nil, err
	}
	tag = strings.TrimSpace(tag)
	if !releasetrain.IsMajorMinorZeroTag(tag) {
		return nil, nil
	}
	now := w.now().UTC()
	actor := w.Actor
	if actor == "" {
		actor = DefaultActor
	}
	prev, changed, err := w.enterPatchOnly(ctx, repo.HubRepoID, tag, actor, now)
	if err != nil || !changed {
		return nil, err
	}
	var auditErr error
	if w.Audit != nil {
		detail, _ := json.Marshal(map[string]string{
			"tag": tag, "previousMode": prev.Mode, "previousLastMajorTag": prev.LastMajorTag, "mode": hubstore.ModePatchOnly,
		})
		if _, err := w.Audit.AppendAudit(ctx, hubstore.AuditEntry{
			At: now, ActorRole: "system", ActorName: actor, HubRepoID: repo.HubRepoID,
			Action: AuditActionReleaseTrainAutoClose, Target: tag, Outcome: hubstore.AuditOK,
			Reason: "returned to patch-only after " + tag, DetailJSON: string(detail),
		}); err != nil {
			auditErr = fmt.Errorf("auditing the return to patch-only: %w", err)
		}
	}
	if w.OnChange != nil {
		w.OnChange(repo.HubRepoID)
	}
	return nil, auditErr
}

// enterPatchOnly records tag as hubRepoID's last .0 release in patch-only
// under the release-state lock. It returns the train as it was before and
// whether it changed: a tag not newer than last_major_tag changes nothing.
// While a deploy_hold or release_hold is set, updated_by stays the hold's
// author, so a person's hold never reads as the hub's (and a run's hold
// never as a person's).
func (w *ReleaseTrainWatcher) enterPatchOnly(ctx context.Context, hubRepoID, tag, actor string, now time.Time) (hubstore.ReleaseTrain, bool, error) {
	if w.Lock != nil {
		defer w.Lock(hubRepoID)()
	}
	var lastRT hubstore.ReleaseTrain
	for attempt := 0; attempt < maxReleaseTrainCASAttempts; attempt++ {
		rt, err := releaseTrain(ctx, w.Store, hubRepoID)
		if err != nil {
			return rt, false, err
		}
		lastRT = rt
		if tag == rt.LastMajorTag || !newerRelease(tag, rt.LastMajorTag) {
			return rt, false, nil
		}
		expectedUpdatedAt := rt.UpdatedAt
		next := rt
		next.HubRepoID, next.LastMajorTag, next.PromptApprovalID = hubRepoID, tag, ""
		next.Mode, next.UpdatedAt = hubstore.ModePatchOnly, laterThan(now, expectedUpdatedAt)
		if !rt.DeployHold && !rt.ReleaseHold {
			next.UpdatedBy = actor
		}
		err = w.Store.UpsertReleaseTrainIfUpdatedAt(ctx, next, expectedUpdatedAt)
		if errors.Is(err, hubstore.ErrReleaseTrainConflict) {
			continue
		}
		if err != nil {
			return rt, false, fmt.Errorf("entering patch-only: %w", err)
		}
		return rt, true, nil
	}
	return lastRT, false, fmt.Errorf("entering patch-only: %w", hubstore.ErrReleaseTrainConflict)
}

// releaseVersion reads major and minor from a release tag.
var releaseVersion = regexp.MustCompile(`v?(\d+)\.(\d+)\.\d+$`)

// newerRelease reports whether tag's major.minor is above last's; a last that
// does not parse (none yet) is older than any tag. It keeps a re-published or
// back-ported older .0 tag from re-entering patch-only.
func newerRelease(tag, last string) bool {
	lm := releaseVersion.FindStringSubmatch(last)
	if lm == nil {
		return true
	}
	tm := releaseVersion.FindStringSubmatch(tag)
	if tm == nil {
		return false
	}
	num := func(s string) int { n, _ := strconv.Atoi(s); return n }
	if num(tm[1]) != num(lm[1]) {
		return num(tm[1]) > num(lm[1])
	}
	return num(tm[2]) > num(lm[2])
}
