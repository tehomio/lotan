package supervisorflows

import (
	"context"
	"fmt"
	"os"
	"slices"
	"sync"
)

// FakeSelfRelease is a scripted SelfReleaseGit, SelfReleaseCI,
// SelfReleaseApprovals and SelfReleaseHost in one, so Calls holds the order
// everything happened in: "tag <tag>@<sha>", "install <version>", "init",
// "verify <repo>", "verify --user", "request <id>".
type FakeSelfRelease struct {
	// NoCmdLotan makes HasCmdLotan report false.
	NoCmdLotan bool
	// SHA is origin/main; Hold is whether RELEASE_HOLD exists at it.
	SHA  string
	Hold bool
	// TagList is what Tags lists; TagAndPush adds to it.
	TagList []SelfReleaseTag
	// Runs scripts successive ReleaseRun answers; the last repeats.
	Runs []ReleaseRunStatus
	// Approval is the approval card's status; Request makes ApprovalNone
	// pending.
	Approval ApprovalStatus
	// CondList is what Conductors lists; Versions is the version each PID
	// reports (absent: it never re-execs and keeps "old").
	CondList []SelfReleaseConductor
	Versions map[int]string
	// InstallErr fails Install.
	InstallErr error
	// SnapshotID is returned by CaptureSnapshot ("snap-1" when empty).
	SnapshotID string
	// SnapshotErr fails CaptureSnapshot.
	SnapshotErr error
	// InitUserErr fails InitUser.
	InitUserErr error
	// VerifyRepoErr fails Verify when user is false.
	VerifyRepoErr error
	// VerifyUserErr fails Verify when user is true.
	VerifyUserErr error
	// RollbackErr fails Rollback.
	RollbackErr error

	mu    sync.Mutex
	polls int
	Calls []string
	// Installed is the bytes of every candidate Install was handed.
	Installed [][]byte
}

var (
	_ SelfReleaseGit       = (*FakeSelfRelease)(nil)
	_ SelfReleaseCI        = (*FakeSelfRelease)(nil)
	_ SelfReleaseApprovals = (*FakeSelfRelease)(nil)
	_ SelfReleaseHost      = (*FakeSelfRelease)(nil)
)

func (f *FakeSelfRelease) call(format string, args ...any) {
	f.mu.Lock()
	f.Calls = append(f.Calls, fmt.Sprintf(format, args...))
	f.mu.Unlock()
}

// HasCmdLotan implements SelfReleaseGit.
func (f *FakeSelfRelease) HasCmdLotan(context.Context, string) (bool, error) {
	return !f.NoCmdLotan, nil
}

// FetchMain implements SelfReleaseGit.
func (f *FakeSelfRelease) FetchMain(context.Context, string) (string, error) { return f.SHA, nil }

// HoldAt implements SelfReleaseGit.
func (f *FakeSelfRelease) HoldAt(context.Context, string, string) (bool, error) { return f.Hold, nil }

// Tags implements SelfReleaseGit.
func (f *FakeSelfRelease) Tags(context.Context, string) ([]SelfReleaseTag, error) {
	return slices.Clone(f.TagList), nil
}

// TagAndPush implements SelfReleaseGit.
func (f *FakeSelfRelease) TagAndPush(_ context.Context, _, tag, sha string) error {
	f.call("tag %s@%s", tag, sha)
	f.TagList = append(f.TagList, SelfReleaseTag{Name: tag, SHA: sha})
	return nil
}

// ReleaseRun implements SelfReleaseCI.
func (f *FakeSelfRelease) ReleaseRun(context.Context, string, string, string) (ReleaseRunStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.Runs) == 0 {
		return ReleaseRunStatus{State: ReleaseRunNone}, nil
	}
	i := min(f.polls, len(f.Runs)-1)
	f.polls++
	return f.Runs[i], nil
}

// Status implements SelfReleaseApprovals.
func (f *FakeSelfRelease) Status(context.Context, string) (ApprovalStatus, error) {
	return f.Approval, nil
}

// Request implements SelfReleaseApprovals.
func (f *FakeSelfRelease) Request(_ context.Context, req ApprovalRequest) error {
	f.call("request %s", req.ID)
	f.Approval = ApprovalPending
	return nil
}

// CaptureSnapshot implements SelfReleaseHost.
func (f *FakeSelfRelease) CaptureSnapshot(_ context.Context, _ string) (string, error) {
	if f.SnapshotErr != nil {
		return "", f.SnapshotErr
	}
	id := f.SnapshotID
	if id == "" {
		id = "snap-1"
	}
	f.call("snapshot %s", id)
	return id, nil
}

// Install implements SelfReleaseHost.
func (f *FakeSelfRelease) Install(_ context.Context, candidate, version string) error {
	if f.InstallErr != nil {
		return f.InstallErr
	}
	b, err := os.ReadFile(candidate)
	if err != nil {
		return err
	}
	f.call("install %s", version)
	f.Installed = append(f.Installed, b)
	return nil
}

// Rollback implements SelfReleaseHost.
func (f *FakeSelfRelease) Rollback(_ context.Context, snapshotID, blockedVersion, _ string) error {
	f.call("rollback %s %s", snapshotID, blockedVersion)
	return f.RollbackErr
}

// InitUser implements SelfReleaseHost.
func (f *FakeSelfRelease) InitUser(context.Context) error {
	f.call("init")
	return f.InitUserErr
}

// Verify implements SelfReleaseHost.
func (f *FakeSelfRelease) Verify(_ context.Context, repo string, user bool) error {
	if user {
		f.call("verify --user")
		return f.VerifyUserErr
	}
	f.call("verify %s", repo)
	return f.VerifyRepoErr
}

// Conductors implements SelfReleaseHost.
func (f *FakeSelfRelease) Conductors(context.Context) ([]SelfReleaseConductor, error) {
	return slices.Clone(f.CondList), nil
}

// ConductorVersion implements SelfReleaseHost.
func (f *FakeSelfRelease) ConductorVersion(_ context.Context, pid int) (string, error) {
	if v, ok := f.Versions[pid]; ok {
		return v, nil
	}
	return "old", nil
}
