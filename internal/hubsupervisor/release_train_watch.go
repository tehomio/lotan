package hubsupervisor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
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

// WakeCapabilityWindowPrompt asks a person whether to open the next
// capability window after a .0 release.
const WakeCapabilityWindowPrompt = "capability-window-prompt"

// ApprovalKindReleaseTrain is the hub_approvals kind of the prompt card.
const ApprovalKindReleaseTrain = "release-train"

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
	PutApproval(ctx context.Context, a hubstore.Approval) (hubstore.Approval, error)
	GetApproval(ctx context.Context, approvalID string) (hubstore.Approval, error)
}

// ReleaseTrainWatcher moves a repository to patch-only when it publishes a
// new .0 release (vX.Y.0, X.Y.0 or <prefix>/vX.Y.0, internal/releasetrain).
// For a tag newer than hub_release_train.last_major_tag it records
// mode=patch-only and last_major_tag=<tag>, opens one pending release-train
// approval card ("Release <tag> cut — open next capability window?") and
// returns one capability-window-prompt wake. A repeat tick of the same tag
// changes nothing: the tag is then last_major_tag. The card's id is derived
// from the repo and tag, so a tick interrupted between the card and the mode
// change completes on the next tick without a second card.
type ReleaseTrainWatcher struct {
	Store ReleaseTrainStore
	Tags  ReleaseTags
	// OnChange, when set, is called after a repo's release train changed
	// (the Hub's SSE release-train update).
	OnChange func(hubRepoID string)
	// Actor is updated_by of the change; "" is DefaultActor.
	Actor string
	Now   func() time.Time
}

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
	rt, err := releaseTrain(ctx, w.Store, repo.HubRepoID)
	if err != nil {
		return nil, err
	}
	if tag == rt.LastMajorTag || !newerRelease(tag, rt.LastMajorTag) {
		return nil, nil
	}
	now := w.now().UTC()
	summary := fmt.Sprintf("Release %s cut — open next capability window?", tag)
	details, _ := json.Marshal(map[string]string{"tag": tag, "previousMode": rt.Mode, "previousLastMajorTag": rt.LastMajorTag})
	card, err := w.Store.PutApproval(ctx, hubstore.Approval{
		ApprovalID: promptApprovalID(repo.HubRepoID, tag), HubRepoID: repo.HubRepoID, Kind: ApprovalKindReleaseTrain,
		TargetRef: tag, Summary: summary, DetailsJSON: string(details), CreatedAt: now,
	})
	if errors.Is(err, hubstore.ErrApprovalExists) {
		card, err = w.Store.GetApproval(ctx, promptApprovalID(repo.HubRepoID, tag))
	}
	if err != nil {
		return nil, fmt.Errorf("opening the release-train card: %w", err)
	}
	rt.HubRepoID, rt.LastMajorTag, rt.PromptApprovalID = repo.HubRepoID, tag, card.ApprovalID
	rt.UpdatedBy, rt.UpdatedAt = w.Actor, now
	if rt.UpdatedBy == "" {
		rt.UpdatedBy = DefaultActor
	}
	// A card a person already approved (an interrupted earlier tick) has
	// opened the window; any other card leaves the repo in patch-only.
	rt.Mode = hubstore.ModePatchOnly
	if card.Status == hubstore.ApprovalApproved {
		rt.Mode = hubstore.ModeAcceptingCapabilities
	}
	if err := w.Store.UpsertReleaseTrain(ctx, rt); err != nil {
		return nil, fmt.Errorf("entering patch-only: %w", err)
	}
	if w.OnChange != nil {
		w.OnChange(repo.HubRepoID)
	}
	if card.Status != hubstore.ApprovalPending {
		return nil, nil
	}
	return []supervisorflows.WakeException{{
		Kind: WakeCapabilityWindowPrompt, Severity: supervisorflows.WakeApproval, Repo: repo.HubRepoID, Target: tag,
		Summary:  summary,
		Facts:    map[string]any{"approval_id": card.ApprovalID, "tag": tag, "mode": rt.Mode},
		DedupKey: strings.Join([]string{ReleaseTrainFlowName, WakeCapabilityWindowPrompt, repo.HubRepoID, tag}, "|"),
	}}, nil
}

// promptApprovalID is the deterministic id of the release-train card of one
// repo's tag.
func promptApprovalID(hubRepoID, tag string) string {
	sum := sha256.Sum256([]byte(hubRepoID + "\x00" + tag))
	return "release-train-" + hex.EncodeToString(sum[:8])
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
