package update

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/process"
)

func TestCaptureSnapshotRetentionAndPermissions(t *testing.T) {
	stateHome := t.TempDir()
	t.Setenv("XDG_STATE_HOME", stateHome)

	binDir := t.TempDir()
	exe := filepath.Join(binDir, Binary)
	srv := filepath.Join(binDir, ServerBinary)
	if err := os.WriteFile(exe, []byte(oldExe), 0o751); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srv, []byte("#!/bin/sh\necho 1.2.0\n# srv\n"), 0o750); err != nil {
		t.Fatal(err)
	}

	recDir, err := RecordDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(recDir, 0o700); err != nil {
		t.Fatal(err)
	}
	recFile := filepath.Join(recDir, "user-abcdef.json")
	recBody := `{"scope":"user","root":"/home/test","version":"1.2.0"}` + "\n"
	if err := os.WriteFile(recFile, []byte(recBody), 0o600); err != nil {
		t.Fatal(err)
	}

	baseTime := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	var ids []string
	for i := 0; i < 4; i++ {
		ts := baseTime.Add(time.Duration(i) * time.Minute)
		m, err := CaptureSnapshot(SnapshotOptions{
			Version:       "1.2.0",
			ExePath:       exe,
			KeepSnapshots: 2,
			Now:           func() time.Time { return ts },
		})
		if err != nil {
			t.Fatalf("CaptureSnapshot %d: %v", i, err)
		}
		if m.Schema != SnapshotSchema || m.ExeSHA256 != sha(oldExe) || m.ServerSHA256 == "" {
			t.Fatalf("unexpected manifest %d: %+v", i, m)
		}
		if len(m.ReconcileRecords) != 1 || m.ReconcileRecords[0].Name != "user-abcdef.json" || m.ReconcileRecords[0].SHA256 != sha(recBody) {
			t.Fatalf("reconcile records = %+v", m.ReconcileRecords)
		}
		ids = append(ids, m.SnapshotID)
	}

	snaps, err := ListSnapshots()
	if err != nil {
		t.Fatal(err)
	}
	if len(snaps) != 2 || snaps[0].SnapshotID != ids[3] || snaps[1].SnapshotID != ids[2] {
		t.Fatalf("retained snapshots = %+v, want [%s, %s]", snaps, ids[3], ids[2])
	}

	rbDir, err := RollbackDir()
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(rbDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("rollback dir mode = %v, err = %v; want 0700", fi, err)
	}
	_, snapDir, err := LoadSnapshot(ids[3])
	if err != nil {
		t.Fatal(err)
	}
	if fi, err := os.Stat(snapDir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("snapshot dir mode = %v, err = %v; want 0700", fi, err)
	}
	if fi, err := os.Stat(filepath.Join(snapDir, manifestFileName)); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("manifest mode = %v, err = %v; want 0600", fi, err)
	}
}

func TestProbeHealthSoakAndFailure(t *testing.T) {
	exe := newExe(t)
	var serverChecks atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if serverChecks.Add(1) >= 2 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	runner := &process.RecordingRunner{
		Responses: []process.Response{
			{Prefix: []string{exe, "--version"}, Result: process.CommandResult{Stdout: "1.3.0\n"}},
		},
	}
	now := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	res, err := ProbeHealth(context.Background(), HealthProbeOptions{
		Exe:              exe,
		ExpectedVersion:  "1.3.0",
		Runner:           runner,
		VerifyUser:       true,
		ServerHealthURL:  srv.URL,
		HTTPClient:       srv.Client(),
		SoakDuration:     10 * time.Second,
		SoakPollInterval: 5 * time.Second,
		Now:              func() time.Time { return now },
		Sleep: func(_ context.Context, d time.Duration) error {
			now = now.Add(d)
			return nil
		},
	})
	if err == nil || res.Healthy || !res.VersionOK || !res.VerifyUserOK || res.Checks != 1 {
		t.Fatalf("expected failure on second soak check: res=%+v err=%v", res, err)
	}
	if !strings.Contains(err.Error(), "HTTP 503") {
		t.Fatalf("err = %v, want HTTP 503", err)
	}
}

func TestApplyAutoRollbackAndHoldGuard(t *testing.T) {
	pinLinux(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())

	dir := t.TempDir()
	exe := filepath.Join(dir, Binary)
	srv := filepath.Join(dir, ServerBinary)
	oldSrv := "#!/bin/sh\necho 1.2.0\n# old-server\n"
	if err := os.WriteFile(exe, []byte(oldExe), 0o751); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(srv, []byte(oldSrv), 0o751); err != nil {
		t.Fatal(err)
	}

	// Candidate 1.3.0 passes --version and assets-only, but fails `verify --user`.
	badCand := "#!/bin/sh\n" +
		"[ \"$1\" = --version ] && { echo 1.3.0; exit 0; }\n" +
		"[ \"$1\" = verify ] && { echo 'user asset corrupt' >&2; exit 1; }\n" +
		"exit 0\n"
	newSrv := "#!/bin/sh\necho 1.3.0\n# new-server\n"
	s := &scriptRunner{
		releases: releasesJSON("1.2.0", "1.3.0"),
		asset:    badCand,
		server:   newSrv,
	}

	res, err := Apply(Request{
		Current:      "1.2.0",
		Exe:          exe,
		Runner:       s,
		VerifyHealth: true,
	})
	if err == nil || res.Swapped || !res.RolledBack || res.SnapshotID == "" {
		t.Fatalf("expected auto-rollback: res=%+v err=%v", res, err)
	}

	// Both lotan and lotan-server must be restored to their 1.2.0 bytes.
	if b, _ := os.ReadFile(exe); string(b) != oldExe {
		t.Fatalf("exe not restored: %q", b)
	}
	if b, _ := os.ReadFile(srv); string(b) != oldSrv {
		t.Fatalf("lotan-server not restored: %q", b)
	}
	// Restored exe must have been called with `update --assets-only`.
	if s.count("update --assets-only") == 0 {
		t.Fatalf("expected restored exe update --assets-only call, got %v", s.calls)
	}

	hold, ok, err := ReadHold()
	if err != nil || !ok {
		t.Fatalf("ReadHold = %+v, %v, %v", hold, ok, err)
	}
	if hold.Schema != HoldSchema || hold.BlockedVersion != "1.3.0" || hold.RestoredVersion != "1.2.0" || hold.FailedRollback || hold.SnapshotID != res.SnapshotID {
		t.Fatalf("unexpected hold: %+v", hold)
	}

	// Anti-oscillation guard: Apply refuses 1.3.0 without downloading again.
	dlBefore := s.count("release download")
	res2, err2 := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s, VerifyHealth: true})
	if !errors.Is(err2, ErrRollbackHold) || res2.Swapped {
		t.Fatalf("expected ErrRollbackHold, got res=%+v err=%v", res2, err2)
	}
	if s.count("release download") != dlBefore {
		t.Fatalf("Apply downloaded despite active hold")
	}

	// ReleaseWatch also stays on 1.2.0 and notifies the hold.
	var notes []string
	w := NewReleaseWatch(nil, Request{Current: "1.2.0", Exe: exe, Runner: s, VerifyHealth: true}, func(msg string) {
		notes = append(notes, msg)
	})
	w.Poll()
	if w.Request().Current != "1.2.0" || len(notes) != 1 || !strings.Contains(notes[0], "rollback hold") {
		t.Fatalf("ReleaseWatch did not enforce hold: current=%s notes=%v", w.Request().Current, notes)
	}

	// ClearHold removes hold.json cleanly.
	cleared, err := ClearHold()
	if err != nil || !cleared {
		t.Fatalf("ClearHold = %v, %v", cleared, err)
	}
	if _, ok, err := ReadHold(); err != nil || ok {
		t.Fatalf("hold still present after ClearHold: ok=%v err=%v", ok, err)
	}
}

func TestRollbackTamperedSnapshotRefused(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	exe := newExe(t)

	m, err := CaptureSnapshot(SnapshotOptions{Version: "1.2.0", ExePath: exe})
	if err != nil {
		t.Fatal(err)
	}
	_, snapDir, err := LoadSnapshot(m.SnapshotID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(snapDir, Binary), []byte("corrupted"), 0o600); err != nil {
		t.Fatal(err)
	}

	rbRes, err := Rollback(context.Background(), RollbackRequest{
		SnapshotID:     m.SnapshotID,
		BlockedVersion: "1.3.0",
		Exe:            exe,
	})
	if err == nil || !strings.Contains(err.Error(), "checksum mismatch") {
		t.Fatalf("expected checksum mismatch, got %v", err)
	}
	if !rbRes.FailedRollback || !rbRes.HoldWritten {
		t.Fatalf("expected failed_rollback hold on tampered snapshot: res=%+v", rbRes)
	}
	assertUnchanged(t, exe)

	hold, ok, err := ReadHold()
	if err != nil || !ok || !hold.FailedRollback || hold.BlockedVersion != "1.3.0" {
		t.Fatalf("hold = %+v, %v, %v; want FailedRollback=true blocking 1.3.0", hold, ok, err)
	}
	// A failed_rollback hold from a pre-restore rollback failure must refuse further Apply.
	pinLinux(t)
	s := &scriptRunner{releases: releasesJSON("1.4.0")}
	if _, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s}); !errors.Is(err, ErrRollbackHold) {
		t.Fatalf("Apply after tampered-snapshot rollback failure: err=%v, want ErrRollbackHold", err)
	}
}

func TestRollbackFailedPostHealthSetsCircuitBreakerD(t *testing.T) {
	pinLinux(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	exe := newExe(t)

	m, err := CaptureSnapshot(SnapshotOptions{Version: "1.2.0", ExePath: exe})
	if err != nil {
		t.Fatal(err)
	}

	// Runner fails `verify --user` with a secret + email in stderr to verify both
	// Circuit Breaker D (failed_rollback=true) and redaction in hold.json.
	runner := &process.RecordingRunner{
		Responses: []process.Response{
			{Prefix: []string{exe, "--version"}, Result: process.CommandResult{Stdout: "1.2.0\n"}},
			{
				Prefix: []string{exe, "verify"},
				Result: process.CommandResult{
					ReturnCode: 1,
					Stderr:     "boom token=ghp_123456789012345678901234567890123456 owner=alice@example.com",
				},
			},
		},
	}
	rbRes, err := Rollback(context.Background(), RollbackRequest{
		SnapshotID:     m.SnapshotID,
		BlockedVersion: "1.3.0",
		Reason:         "post-update verify failed",
		Exe:            exe,
		Runner:         runner,
	})
	if err == nil || !rbRes.FailedRollback || !rbRes.HoldWritten {
		t.Fatalf("expected FailedRollback=true: res=%+v err=%v", rbRes, err)
	}

	hold, ok, err := ReadHold()
	if err != nil || !ok || !hold.FailedRollback {
		t.Fatalf("hold = %+v, %v, %v; want FailedRollback=true", hold, ok, err)
	}
	if !strings.Contains(hold.Reason, "verify (user scope) exited 1") {
		t.Fatalf("hold.Reason missing verify failure detail: %q", hold.Reason)
	}
	if strings.Contains(hold.Reason, "ghp_") || strings.Contains(hold.Reason, "alice@example.com") {
		t.Fatalf("hold.Reason leaked secret/PII: %q", hold.Reason)
	}

	// With failed_rollback=true, even a strictly newer 1.4.0 is refused by Apply
	// and ReleaseWatch short-circuits before invoking apply.
	s := &scriptRunner{releases: releasesJSON("1.4.0")}
	if _, err := Apply(Request{Current: "1.2.0", Exe: exe, Runner: s}); !errors.Is(err, ErrRollbackHold) {
		t.Fatalf("Apply with failed_rollback=true: err=%v, want ErrRollbackHold", err)
	}
	applyCalled := false
	var notes []string
	w := NewReleaseWatch(nil, Request{Current: "1.2.0", Exe: exe}, func(msg string) { notes = append(notes, msg) })
	w.apply = func(Request) (Result, error) { applyCalled = true; return Result{}, nil }
	w.Poll()
	if applyCalled || len(notes) != 1 || !strings.Contains(notes[0], "rollback hold") {
		t.Fatalf("ReleaseWatch did not short-circuit failed_rollback: applyCalled=%v notes=%v", applyCalled, notes)
	}
}

func TestApplyContextCancelDuringSoakRollsBackCleanly(t *testing.T) {
	pinLinux(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	exe := newExe(t)

	goodCand := "#!/bin/sh\n" +
		"[ \"$1\" = --version ] && { echo 1.3.0; exit 0; }\n" +
		"exit 0\n"
	s := &scriptRunner{
		releases: releasesJSON("1.2.0", "1.3.0"),
		asset:    goodCand,
	}

	ctx, cancel := context.WithCancel(context.Background())
	res, err := Apply(Request{
		Current:      "1.2.0",
		Exe:          exe,
		Runner:       s,
		Context:      ctx,
		VerifyHealth: true,
		SoakDuration: 10 * time.Second,
		Sleep: func(c context.Context, _ time.Duration) error {
			cancel()
			return c.Err()
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if res.Swapped || !res.RolledBack || res.RollbackError != "" {
		t.Fatalf("expected clean rollback on cancel: res=%+v err=%v", res, err)
	}
	assertUnchanged(t, exe)

	hold, ok, err := ReadHold()
	if err != nil || !ok {
		t.Fatalf("ReadHold = %+v, %v, %v", hold, ok, err)
	}
	if hold.FailedRollback {
		t.Fatalf("context cancellation must not trip failed_rollback hold: %+v", hold)
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Host pre-upgrade XDG rollback snapshot and autonomous self-rollback CLI
func TestProbeHealthScrubsRepoSelectingEnv(t *testing.T) {
	exe := newExe(t)
	home := t.TempDir()
	stateHome := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", stateHome)
	t.Setenv("LOTAN_REPO", "/tmp/consumer-repo")
	t.Setenv("LOTAN_CONFIG", "/tmp/consumer-repo/.agents/lotan.toml")
	t.Setenv("GIT_DIR", "/tmp/consumer-repo/.git")
	t.Setenv("GIT_WORK_TREE", "/tmp/consumer-repo")

	runner := &process.RecordingRunner{
		Responses: []process.Response{
			{Prefix: []string{exe, "--version"}, Result: process.CommandResult{Stdout: "1.3.0\n"}},
			{Prefix: []string{exe, "verify"}, Result: process.CommandResult{Stdout: "scope: user\n"}},
		},
	}
	res, err := ProbeHealth(context.Background(), HealthProbeOptions{
		Exe:             exe,
		ExpectedVersion: "1.3.0",
		Runner:          runner,
		VerifyUser:      true,
	})
	if err != nil || !res.Healthy || !res.VerifyUserOK {
		t.Fatalf("ProbeHealth = %+v, err=%v; want healthy", res, err)
	}

	verifyOpts := runner.OptionsMatching(exe, "verify")
	if len(verifyOpts) != 1 {
		t.Fatalf("verify calls = %d, want 1", len(verifyOpts))
	}
	if verifyOpts[0].Cwd == "" {
		t.Fatalf("verify Cwd is empty; want isolated non-repo temp dir")
	}
	env := verifyOpts[0].Env
	if env == nil {
		t.Fatalf("verify Env is nil; want scrubbed user-scope env")
	}
	for _, forbidden := range []string{"LOTAN_REPO", "LOTAN_CONFIG", "GIT_DIR", "GIT_WORK_TREE"} {
		if _, present := env[forbidden]; present {
			t.Errorf("verify child inherited repo-selecting env %s", forbidden)
		}
	}
	if env["HOME"] != home || env["XDG_STATE_HOME"] != stateHome {
		t.Errorf("verify child lost user env: HOME=%q XDG_STATE_HOME=%q", env["HOME"], env["XDG_STATE_HOME"])
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Host pre-upgrade XDG rollback snapshot and autonomous self-rollback CLI
func TestRollbackToLegacyBinaryUsesUserFlagAndIsolatedEnv(t *testing.T) {
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("LOTAN_REPO", "/tmp/consumer-repo")
	t.Setenv("LOTAN_CONFIG", "/tmp/consumer-repo/.agents/lotan.toml")
	t.Setenv("GIT_DIR", "/tmp/consumer-repo/.git")
	exe := newExe(t)

	m, err := CaptureSnapshot(SnapshotOptions{Version: "0.19.0", ExePath: exe})
	if err != nil {
		t.Fatal(err)
	}

	runner := &process.RecordingRunner{
		Responses: []process.Response{
			{
				Prefix: []string{exe, "update", "--help"},
				Result: process.CommandResult{
					Stdout: "usage: lotan [options] update [--user] [--assets-only]\n\noptions:\n  --user\n\tact on user install\n",
				},
			},
			// RecordingRunner scans Responses in reverse, so broad fallbacks go first
			// and the more specific legacy `--user` responses override them.
			{
				Prefix: []string{exe, "update", "--assets-only"},
				Result: process.CommandResult{ReturnCode: 1, Stderr: "unexpected repo-scope reconcile without --user"},
			},
			{
				Prefix: []string{exe, "update", "--assets-only", "--user"},
				Result: process.CommandResult{Stdout: "scope: user (/home/test/.lotan)\nupdated 1 file\n"},
			},
			{Prefix: []string{exe, "--version"}, Result: process.CommandResult{Stdout: "0.19.0\n"}},
			{
				Prefix: []string{exe, "verify"},
				Result: process.CommandResult{ReturnCode: 1, Stderr: "unexpected repo-scope verify without --user"},
			},
			{Prefix: []string{exe, "verify", "--user"}, Result: process.CommandResult{Stdout: "scope: user\n"}},
		},
	}

	rbRes, err := Rollback(context.Background(), RollbackRequest{
		SnapshotID:     m.SnapshotID,
		BlockedVersion: "0.20.0",
		Reason:         "post-update health check failed",
		Exe:            exe,
		RepoRoot:       "/tmp/consumer-repo",
		Runner:         runner,
	})
	if err != nil || !rbRes.RolledBack || !rbRes.AssetsReset || !rbRes.HealthOK || rbRes.FailedRollback {
		t.Fatalf("Rollback to legacy binary = %+v, err=%v; want healthy rollback", rbRes, err)
	}

	var sawReconcile, sawVerify bool
	for i, call := range runner.Calls {
		opts := runner.CallOptions[i]
		switch {
		case slices.Equal(call, []string{exe, "update", "--assets-only", "--user"}):
			sawReconcile = true
		case slices.Equal(call, []string{exe, "verify", "--user"}):
			sawVerify = true
		default:
			continue
		}
		if opts.Cwd == "" || opts.Cwd == "/tmp/consumer-repo" {
			t.Errorf("call %v Cwd = %q; want isolated non-repo temp dir", call, opts.Cwd)
		}
		if opts.Env == nil {
			t.Errorf("call %v Env is nil; want scrubbed user-scope env", call)
			continue
		}
		for _, forbidden := range []string{"LOTAN_REPO", "LOTAN_CONFIG", "GIT_DIR"} {
			if _, present := opts.Env[forbidden]; present {
				t.Errorf("call %v inherited repo-selecting env %s", call, forbidden)
			}
		}
	}
	if !sawReconcile || !sawVerify {
		t.Fatalf("expected legacy --user reconcile and verify calls, got %v", runner.Calls)
	}
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#Host pre-upgrade XDG rollback snapshot and autonomous self-rollback CLI
func TestRollbackAssetsResetFalseWhenNothingResetOrWrongScope(t *testing.T) {
	t.Run("not_installed_writes_nothing", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		exe := newExe(t)
		m, err := CaptureSnapshot(SnapshotOptions{Version: "1.2.0", ExePath: exe})
		if err != nil {
			t.Fatal(err)
		}
		runner := &process.RecordingRunner{
			Responses: []process.Response{
				{
					Prefix: []string{exe, "update", "--assets-only"},
					Result: process.CommandResult{
						Stdout: "scope: user (/home/test/.lotan)\nnote: nothing from this binary's payload is installed under /home/test/.lotan; update keeps an existing install current and wrote nothing (installing is `init`'s job)\n",
					},
				},
			},
		}
		rbRes, err := Rollback(context.Background(), RollbackRequest{
			SnapshotID: m.SnapshotID,
			Exe:        exe,
			Runner:     runner,
			SkipHealth: true,
		})
		if err != nil || !rbRes.RolledBack {
			t.Fatalf("Rollback = %+v, err=%v; want rolled back", rbRes, err)
		}
		if rbRes.AssetsReset {
			t.Fatalf("AssetsReset = true when reconcile wrote nothing; want false")
		}
	})

	t.Run("repo_scope_refused", func(t *testing.T) {
		t.Setenv("XDG_STATE_HOME", t.TempDir())
		exe := newExe(t)
		m, err := CaptureSnapshot(SnapshotOptions{Version: "0.19.0", ExePath: exe})
		if err != nil {
			t.Fatal(err)
		}
		runner := &process.RecordingRunner{
			Responses: []process.Response{
				{
					Prefix: []string{exe, "update", "--assets-only"},
					Result: process.CommandResult{
						Stdout: "scope: repo (/tmp/some-dir)\nnote: nothing from this binary's payload is installed under /tmp/some-dir; update keeps an existing install current and wrote nothing\n",
					},
				},
			},
		}
		rbRes, err := Rollback(context.Background(), RollbackRequest{
			SnapshotID:     m.SnapshotID,
			BlockedVersion: "0.20.0",
			Exe:            exe,
			Runner:         runner,
			SkipHealth:     true,
		})
		if err == nil || rbRes.AssetsReset || !rbRes.FailedRollback || !rbRes.HoldWritten {
			t.Fatalf("Rollback on repo-scope reconcile = %+v, err=%v; want failed_rollback with AssetsReset=false", rbRes, err)
		}
	})
}
