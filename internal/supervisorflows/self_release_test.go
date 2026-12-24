package supervisorflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorforge"
	"github.com/tehomio/lotan/internal/update"
)

const (
	srSHA   = "cccccccccccccccccccccccccccccccccccccccc"
	srTag   = "v1.2.4"
	srVer   = "1.2.4"
	srBytes = "lotan binary bytes"
)

type srHarness struct {
	flow  *SelfReleaseFlow
	fake  *FakeSelfRelease
	forge *releaseForge
	relay *recordingRelay
	cfg   config.Supervisor
}

// recordingRelay records every run cleared.
type recordingRelay struct{ cleared []string }

func (r *recordingRelay) ClearExhausted(_ context.Context, client, run, _ string) error {
	r.cleared = append(r.cleared, client+"/"+run)
	return nil
}
func (r *recordingRelay) DrainAdd(context.Context, string, string, string) error { return nil }
func (r *recordingRelay) KillPane(context.Context, string, string, string, string) error {
	return nil
}

func newSRHarness() *srHarness {
	asset := update.AssetName(srVer)
	sum := sha256.Sum256([]byte(srBytes))
	sidecar := hex.EncodeToString(sum[:]) + "  " + asset + "\n"
	fc := supervisorforge.NewFakeClient()
	fc.Releases[srTag] = &supervisorforge.ReleaseView{TagName: srTag}
	fc.Downloads[srTag] = []string{asset, asset + ".sha256"}
	h := &srHarness{
		fake: &FakeSelfRelease{
			SHA:      srSHA,
			TagList:  []SelfReleaseTag{{Name: "v1.2.3", SHA: "old"}, {Name: "v1.2.10-rc1", SHA: "x"}, {Name: "v1.2.2", SHA: "older"}},
			Runs:     []ReleaseRunStatus{{State: ReleaseRunNone}, {State: ReleaseRunPending}, {State: ReleaseRunSuccess}},
			Versions: map[int]string{},
		},
		forge: &releaseForge{FakeClient: fc, Files: map[string][]byte{
			srTag + "/" + asset:             []byte(srBytes),
			srTag + "/" + asset + ".sha256": []byte(sidecar),
		}},
		relay: &recordingRelay{},
	}
	h.cfg = config.Supervisor{SelfRelease: config.DefaultSupervisorSelfRelease()}
	h.cfg.SelfRelease.Enabled = true
	h.flow = &SelfReleaseFlow{
		Git: h.fake, CI: h.fake, Approvals: h.fake, Host: h.fake,
		Sleep: func(context.Context, time.Duration) error { return nil },
	}
	return h
}

func (h *srHarness) tick(trigger string) ([]WakeException, error) {
	return h.flow.Tick(context.Background(), Env{
		Config: h.cfg, Now: testNow, Trigger: trigger, Forge: h.forge, RepoRoot: "/src", Relay: h.relay,
	})
}

func TestSelfReleaseRunsOnlyOnExplicitTrigger(t *testing.T) {
	h := newSRHarness()
	if d := h.flow.Interval(h.cfg); d != 0 {
		t.Fatalf("Interval = %v, want 0", d)
	}
	if _, err := h.tick(TriggerPeriodic); !errors.Is(err, ErrNotExplicit) || len(h.fake.Calls) != 0 {
		t.Fatalf("periodic tick: err=%v calls=%v, want refusal", err, h.fake.Calls)
	}
}

func TestSelfReleaseFailsClosedOnReleaseHold(t *testing.T) {
	h := newSRHarness()
	h.fake.Hold = true
	_, err := h.tick(TriggerExplicit)
	if !errors.Is(err, ErrReleaseHold) || !strings.Contains(err.Error(), "release-hold-active") {
		t.Fatalf("err = %v, want release-hold-active", err)
	}
	if len(h.fake.Calls) != 0 || len(h.fake.Installed) != 0 {
		t.Fatalf("held release acted: %v", h.fake.Calls)
	}
}

func TestSelfReleaseTagsInstallsAndClearsRuns(t *testing.T) {
	h := newSRHarness()
	h.fake.CondList = []SelfReleaseConductor{
		{Repo: "/a", ClientID: "ca", PID: 11, WaitingRuns: []string{"r1", "r2"}},
		{Repo: "/b", ClientID: "cb", PID: 12, WaitingRuns: []string{"r3"}},
	}
	h.fake.Versions = map[int]string{11: srVer, 12: srVer}

	wakes, err := h.tick(TriggerExplicit)
	if err != nil || len(wakes) != 0 {
		t.Fatalf("tick: wakes=%+v err=%v, want a quiet release", wakes, err)
	}
	want := []string{"tag " + srTag + "@" + srSHA, "snapshot snap-1", "install " + srVer, "init", "verify /src", "verify --user"}
	if !slices.Equal(h.fake.Calls, want) {
		t.Fatalf("calls = %v, want %v (next patch tagged, checksum-verified install, init, verify)", h.fake.Calls, want)
	}
	if string(h.fake.Installed[0]) != srBytes {
		t.Fatalf("installed %q", h.fake.Installed[0])
	}
	if !slices.Equal(h.relay.cleared, []string{"ca/r1", "ca/r2", "cb/r3"}) {
		t.Fatalf("cleared = %v", h.relay.cleared)
	}
	if got := h.flow.Last(); got.Outcome != SelfReleaseReleased || got.Tag != srTag || got.SHA != srSHA {
		t.Fatalf("Last = %+v", got)
	}
}

func TestSelfReleaseRequireApprovalPausesUntilApproved(t *testing.T) {
	h := newSRHarness()
	h.cfg.SelfRelease.RequireApproval = true
	id := "self_release:" + srTag + ":" + srSHA

	if wakes, err := h.tick(TriggerExplicit); err != nil || len(wakes) != 0 {
		t.Fatalf("first tick: wakes=%+v err=%v", wakes, err)
	}
	if !slices.Equal(h.fake.Calls, []string{"request " + id}) || h.flow.Last().Outcome != SelfReleaseAwaitingApproval {
		t.Fatalf("calls = %v last=%+v, want only the approval card", h.fake.Calls, h.flow.Last())
	}

	if _, err := h.tick(TriggerExplicit); err != nil || len(h.fake.Calls) != 1 {
		t.Fatalf("pending tick: err=%v calls=%v, want no second card and no tag", err, h.fake.Calls)
	}

	h.fake.Approval = ApprovalApproved
	if _, err := h.tick(TriggerExplicit); err != nil || !slices.Contains(h.fake.Calls, "tag "+srTag+"@"+srSHA) {
		t.Fatalf("approved tick: err=%v calls=%v, want the tag pushed", err, h.fake.Calls)
	}
}

func TestSelfReleaseRefusesToInstallOnChecksumMismatch(t *testing.T) {
	h := newSRHarness()
	h.forge.Files[srTag+"/"+update.AssetName(srVer)] = []byte("tampered")

	wakes, err := h.tick(TriggerExplicit)
	if err != nil {
		t.Fatal(err)
	}
	if len(wakes) != 1 || wakes[0].Kind != WakeReleaseFailed || !strings.Contains(wakes[0].Summary, "checksum") {
		t.Fatalf("wakes = %+v, want release-failed naming the checksum", wakes)
	}
	if len(h.fake.Installed) != 0 || slices.Contains(h.fake.Calls, "init") {
		t.Fatalf("installed after a bad checksum: %v", h.fake.Calls)
	}
}

func TestSelfReleaseWakesWhenReleaseWorkflowFails(t *testing.T) {
	h := newSRHarness()
	h.fake.Runs = []ReleaseRunStatus{{State: ReleaseRunPending}, {State: ReleaseRunFailure, URL: "https://ci.example/run/9"}}

	wakes, err := h.tick(TriggerExplicit)
	if err != nil || len(wakes) != 1 || wakes[0].Kind != WakeReleaseFailed {
		t.Fatalf("wakes=%+v err=%v, want release-failed", wakes, err)
	}
	if wakes[0].Facts["run_url"] != "https://ci.example/run/9" || len(h.fake.Installed) != 0 {
		t.Fatalf("wake facts %v installed %d", wakes[0].Facts, len(h.fake.Installed))
	}
}

func TestSelfReleaseKeepsRunsOfConductorThatDidNotReexec(t *testing.T) {
	h := newSRHarness()
	h.fake.CondList = []SelfReleaseConductor{
		{Repo: "/a", ClientID: "ca", PID: 11, WaitingRuns: []string{"r1"}},
		{Repo: "/b", ClientID: "cb", PID: 12, WaitingRuns: []string{"r2"}},
	}
	h.fake.Versions = map[int]string{11: srVer} // 12 still runs the old binary

	wakes, err := h.tick(TriggerExplicit)
	if err != nil || len(wakes) != 1 || wakes[0].Kind != WakeReexecTimeout {
		t.Fatalf("wakes=%+v err=%v, want reexec-timeout", wakes, err)
	}
	if !slices.Equal(h.relay.cleared, []string{"ca/r1"}) {
		t.Fatalf("cleared = %v, want only the re-exec'd conductor's run", h.relay.cleared)
	}
	if got := h.flow.Last(); got.Outcome != SelfReleaseReexecTimeout || !slices.Equal(got.Lagging, []string{"/b"}) {
		t.Fatalf("Last = %+v", got)
	}
}

func TestSelfReleaseAutoRollbacksOnFailedInitUserAndVerify(t *testing.T) {
	t.Run("failed init user rolls back snapshot", func(t *testing.T) {
		h := newSRHarness()
		h.fake.SnapshotID = "snap-pre-1.2.4"
		h.fake.InitUserErr = errors.New("init boom")

		wakes, err := h.tick(TriggerExplicit)
		if err != nil || len(wakes) != 1 || wakes[0].Kind != WakeReleaseFailed {
			t.Fatalf("wakes=%+v err=%v, want release-failed", wakes, err)
		}
		want := []string{"tag " + srTag + "@" + srSHA, "snapshot snap-pre-1.2.4", "install " + srVer, "init", "rollback snap-pre-1.2.4 " + srVer}
		if !slices.Equal(h.fake.Calls, want) {
			t.Fatalf("calls = %v, want %v", h.fake.Calls, want)
		}
		if !strings.Contains(wakes[0].Summary, "rolled back using snapshot snap-pre-1.2.4") {
			t.Fatalf("summary = %q", wakes[0].Summary)
		}
	})

	t.Run("failed verify user with failed rollback surfaces both errors", func(t *testing.T) {
		h := newSRHarness()
		h.fake.SnapshotID = "snap-pre-1.2.4"
		h.fake.VerifyUserErr = errors.New("verify boom")
		h.fake.RollbackErr = errors.New("rollback boom")

		wakes, err := h.tick(TriggerExplicit)
		if err != nil || len(wakes) != 1 || wakes[0].Kind != WakeReleaseFailed {
			t.Fatalf("wakes=%+v err=%v, want release-failed", wakes, err)
		}
		if !strings.Contains(wakes[0].Summary, "verify boom") || !strings.Contains(wakes[0].Summary, "rollback boom") {
			t.Fatalf("summary = %q, want both verify and rollback errors", wakes[0].Summary)
		}
	})

	t.Run("snapshot failure aborts before install", func(t *testing.T) {
		h := newSRHarness()
		h.fake.SnapshotErr = errors.New("disk full")

		wakes, err := h.tick(TriggerExplicit)
		if err != nil || len(wakes) != 1 || wakes[0].Kind != WakeReleaseFailed {
			t.Fatalf("wakes=%+v err=%v, want release-failed", wakes, err)
		}
		if len(h.fake.Installed) != 0 {
			t.Fatalf("installed despite snapshot failure: %v", h.fake.Calls)
		}
	})
}

func TestRunningVersionProbesTheProcessImage(t *testing.T) {
	var argvs [][]string
	run := func(_ context.Context, argv []string) (string, error) {
		argvs = append(argvs, argv)
		if argv[0] == "ps" {
			return "/opt/lotan\n", nil
		}
		return srVer + "\n", nil
	}
	v, err := runningVersion(context.Background(), "linux", 42, run)
	if err != nil || v != srVer || !slices.Equal(argvs[0], []string{"/proc/42/exe", "--version"}) || len(argvs) != 1 {
		t.Fatalf("linux: v=%q err=%v argvs=%v", v, err, argvs)
	}

	argvs = nil
	v, err = runningVersion(context.Background(), "darwin", 42, run)
	if err != nil || v != srVer || !slices.Equal(argvs[1], []string{"/opt/lotan", "--version"}) {
		t.Fatalf("darwin: v=%q err=%v argvs=%v", v, err, argvs)
	}
}

// releaseForge is a supervisorforge.FakeClient whose downloads write
// files: Files maps "tag/name" to the bytes DownloadReleaseAsset leaves in
// destDir.
type releaseForge struct {
	*supervisorforge.FakeClient
	Files map[string][]byte
}

// DownloadReleaseAsset implements supervisorforge.Client.
func (f *releaseForge) DownloadReleaseAsset(ctx context.Context, repo, tag, pattern, destDir string) error {
	if err := f.FakeClient.DownloadReleaseAsset(ctx, repo, tag, pattern, destDir); err != nil {
		return err
	}
	for key, data := range f.Files {
		name, ok := strings.CutPrefix(key, tag+"/")
		if !ok || name != pattern {
			continue
		}
		if err := os.WriteFile(filepath.Join(destDir, name), data, 0o600); err != nil {
			return err
		}
	}
	return nil
}

var _ supervisorforge.Client = (*releaseForge)(nil)
