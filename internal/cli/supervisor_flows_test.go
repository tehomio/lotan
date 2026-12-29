package cli

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubserver"
	"github.com/tehomio/lotan/internal/hubstore"
)

func TestSupervisorSelfReleaseRunRefusals(t *testing.T) {
	t.Run("disabled by default", func(t *testing.T) {
		repo, _ := homeGitRepo(t)
		code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "self-release", "run", "--json")
		if code != exitError || out != "" || !strings.Contains(errOut, "disabled") {
			t.Fatalf("code %d stdout %q stderr %q", code, out, errOut)
		}
	})
}

// gitIn runs git in dir with a fixed identity.
func gitIn(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", dir, "-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false", "-c", "tag.gpgsign=false"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func TestSupervisorSelfReleaseRunFailsClosedOnReleaseHold(t *testing.T) {
	repo, home := homeGitRepo(t)
	origin := t.TempDir()
	gitIn(t, origin, "init", "-q", "--bare", "--initial-branch=main")

	src := filepath.Join(t.TempDir(), "lotan-src")
	gitIn(t, filepath.Dir(src), "clone", "-q", origin, src)
	gitIn(t, src, "checkout", "-q", "-b", "main")
	if err := os.MkdirAll(filepath.Join(src, "cmd", "lotan"), 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(src, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(filepath.Join("cmd", "lotan", "main.go"), "package main\n")
	gitIn(t, src, "add", "-A")
	gitIn(t, src, "commit", "-q", "-m", "init")
	gitIn(t, src, "tag", "-a", "-m", "v0.1.0", "v0.1.0")
	write("RELEASE_HOLD", "not now\n")
	gitIn(t, src, "add", "-A")
	gitIn(t, src, "commit", "-q", "-m", "hold the release")
	gitIn(t, src, "push", "-q", "origin", "main", "--tags")

	writeUserGlobalConfig(t, home, "[supervisor.self_release]\nenabled = true\nsource_repo = "+`"`+src+`"`+"\n")
	code, out, errOut := runCapture(t, "--repo", repo, "supervisor", "self-release", "run", "--json")
	if code != exitError || out != "" || !strings.Contains(errOut, "release-hold-active") {
		t.Fatalf("code %d stdout %q stderr %q, want exit %d reporting release-hold-active", code, out, errOut, exitError)
	}
	if tags := gitIn(t, origin, "tag", "--list"); tags != "v0.1.0" {
		t.Fatalf("origin tags = %q, want only v0.1.0: a held release cuts no tag", tags)
	}
}

func TestGitSecurityMirrorReadsTheHeadWithoutACheckout(t *testing.T) {
	repo := t.TempDir()
	gitIn(t, repo, "init", "-q", "--initial-branch=main")
	if err := os.MkdirAll(filepath.Join(repo, ".agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, ".agents", "lifecycle.toml"), []byte("[security_trigger]\nprefixes = [\"auth/\"]\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitIn(t, repo, "add", "-A")
	gitIn(t, repo, "commit", "-q", "-m", "init")
	head := gitIn(t, repo, "rev-parse", "HEAD")
	// An uncommitted edit is not what the audit reads.
	if err := os.WriteFile(filepath.Join(repo, ".agents", "lifecycle.toml"), []byte("dirty"), 0o644); err != nil {
		t.Fatal(err)
	}

	m := gitSecurityMirror{}
	data, sha, err := m.ReadHeadFile(context.Background(), repo, ".agents/lifecycle.toml")
	if err != nil || sha != head || !strings.Contains(string(data), "prefixes") {
		t.Fatalf("ReadHeadFile = %q, %q, %v; want the committed file at %s", data, sha, err, head)
	}
	if _, _, err := m.ReadHeadFile(context.Background(), repo, "missing.toml"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing file: err = %v, want os.ErrNotExist", err)
	}
	files, err := m.ListHeadFiles(context.Background(), repo, sha)
	if err != nil || !slices.Equal(files, []string{".agents/lifecycle.toml"}) {
		t.Fatalf("ListHeadFiles = %v, %v", files, err)
	}
}

type staticTargetResolver []supervisorTarget

func (s staticTargetResolver) Resolve(context.Context) ([]supervisorTarget, error) { return s, nil }

func TestRenovateTargetsRolloutHold(t *testing.T) {
	repo := t.TempDir()
	stateDir := filepath.Join(t.TempDir(), "state")
	if err := hubclient.SaveHubRepoID(stateDir, "org/app"); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{RepoRoot: repo, StateDir: stateDir}
	cfg.Supervisor.Renovate = config.DefaultSupervisorRenovate()
	cfg.Supervisor.Renovate.Enabled = true
	cfg.Supervisor.Deploy.Enabled = true

	resolver := staticTargetResolver{{
		RepoRoot: repo, ClientID: "hub-client-1", Local: true, Config: cfg,
	}}

	// 1. Deploy-on-merge repo with no hub configured fails closed (RolloutHold=true).
	got, err := renovateTargets(resolver, nil)(context.Background())
	if err != nil || len(got) != 1 || !got[0].DeploysOnMerge || !got[0].RolloutHold {
		t.Fatalf("no-hub deploy-on-merge target = %+v, err=%v; want DeploysOnMerge=true RolloutHold=true", got, err)
	}

	// 2. Connected to hub: consults release-train, soaks, and release-runs, failing closed on errors.
	var (
		deployHold  bool
		soakStatus  string
		runState    string
		failStation bool
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if failStation {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/release-train"):
			_ = json.NewEncoder(w).Encode(map[string]any{"deployHold": deployHold, "releaseHold": false})
		case strings.HasSuffix(r.URL.Path, "/soaks"):
			soaks := []map[string]any{}
			if soakStatus != "" {
				soaks = append(soaks, map[string]any{"soakId": "soak-1", "status": soakStatus})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"hubRepoId": "org/app", "soaks": soaks})
		case strings.HasSuffix(r.URL.Path, "/release-runs"):
			runs := []map[string]any{}
			if runState != "" {
				runs = append(runs, map[string]any{"runId": "run-1", "state": runState})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"hubRepoId": "org/app", "runs": runs})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	hub := &hubAPIClient{base: srv.URL, http: srv.Client()}

	cases := []struct {
		name     string
		setup    func()
		wantHold bool
	}{
		{name: "clear", setup: func() { deployHold, soakStatus, runState, failStation = false, "healthy", "released", false }, wantHold: false},
		{name: "deploy_hold", setup: func() { deployHold, soakStatus, runState, failStation = true, "", "", false }, wantHold: true},
		{name: "active soak", setup: func() { deployHold, soakStatus, runState, failStation = false, "soaking", "", false }, wantHold: true},
		{name: "post-merge release run", setup: func() { deployHold, soakStatus, runState, failStation = false, "", "updating_fleet", false }, wantHold: true},
		{name: "hub error fails closed", setup: func() { deployHold, soakStatus, runState, failStation = false, "", "", true }, wantHold: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.setup()
			targets, err := renovateTargets(resolver, hub)(context.Background())
			if err != nil || len(targets) != 1 {
				t.Fatalf("renovateTargets = %+v, err=%v", targets, err)
			}
			if targets[0].RolloutHold != tc.wantHold {
				t.Fatalf("RolloutHold = %v (reason=%q), want %v", targets[0].RolloutHold, targets[0].RolloutHoldReason, tc.wantHold)
			}
		})
	}
}

func TestRenovateTargetsLocalRolloutHoldMatchesHubUpstreamRuns(t *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()

	repo, _ := homeGitRepo(t)
	gitIn(t, repo, "remote", "add", "origin", "https://github.com/org/gitops.git")
	cfg := config.DefaultConfig(repo)
	cfg.Supervisor.Renovate.Enabled = true

	resolver := staticTargetResolver{{
		RepoRoot: repo, ClientID: "hub-client-1", Local: true, Config: cfg,
	}}

	st, err := hubstore.Open(ctx, hubstore.Config{
		Driver: hubstore.DriverSQLite,
		DSN:    filepath.Join(t.TempDir(), "hub.sqlite"),
	})
	if err != nil {
		t.Fatalf("hubstore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	for _, id := range []string{"org/gitops", "org/upstream-a", "org/upstream-b"} {
		if err := st.UpsertRepo(ctx, hubstore.Repo{
			HubRepoID: id, RepoName: id, DefaultBranch: "main",
		}); err != nil {
			t.Fatalf("UpsertRepo(%s): %v", id, err)
		}
	}

	srv := httptest.NewServer(hubserver.New(hubserver.Options{
		AllowUnauthenticated: true,
		Store:                st,
		RolloutRepoFor: func(id string) string {
			if id == "org/upstream-a" {
				return "org/gitops"
			}
			return ""
		},
	}).Handler())
	t.Cleanup(srv.Close)
	hub := &hubAPIClient{base: srv.URL, http: srv.Client()}

	checkHold := func(want bool) string {
		t.Helper()
		got, err := renovateTargets(resolver, hub)(ctx)
		if err != nil || len(got) != 1 {
			t.Fatalf("renovateTargets = %+v, err=%v", got, err)
		}
		if got[0].RolloutHold != want {
			t.Fatalf("RolloutHold = %v (reason=%q), want %v", got[0].RolloutHold, got[0].RolloutHoldReason, want)
		}
		return got[0].RolloutHoldReason
	}

	// Clear initially.
	checkHold(false)

	// 1. Upstream release run targeting org/gitops via RolloutRepoFor holds Renovate.
	runA, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		RunID: "run-up-a", PlanID: "plan-a", HubRepoID: "org/upstream-a",
		State: hubstore.ReleaseRunRollingOut, Attempt: 1, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateReleaseRun(run-up-a): %v", err)
	}
	if reason := checkHold(true); !strings.Contains(reason, "run-up-a") {
		t.Fatalf("hold reason = %q, want mention of run-up-a", reason)
	}
	runA.State, runA.UpdatedAt = hubstore.ReleaseRunReleased, now.Add(time.Minute)
	if err := st.UpdateReleaseRun(ctx, runA); err != nil {
		t.Fatalf("UpdateReleaseRun(run-up-a): %v", err)
	}
	checkHold(false)

	// 2. Upstream release run targeting org/gitops via step.TargetRepo holds Renovate,
	// and releases once terminal.
	runB, err := st.CreateReleaseRun(ctx, hubstore.ReleaseRun{
		RunID: "run-up-b", PlanID: "plan-b", HubRepoID: "org/upstream-b",
		State: hubstore.ReleaseRunUpdatingFleet, Attempt: 1, CreatedAt: now, UpdatedAt: now,
	})
	if err != nil {
		t.Fatalf("CreateReleaseRun(run-up-b): %v", err)
	}
	if _, err := st.CreateReleaseStep(ctx, hubstore.ReleaseStep{
		RunID: "run-up-b", Attempt: 1, StepID: "rollout-gitops", Seq: 1,
		Kind: "rollout", TargetRepo: "org/gitops",
		Status: hubstore.ReleaseStepRunning, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatalf("CreateReleaseStep: %v", err)
	}
	if reason := checkHold(true); !strings.Contains(reason, "run-up-b") {
		t.Fatalf("hold reason = %q, want mention of run-up-b", reason)
	}
	runB.State, runB.UpdatedAt = hubstore.ReleaseRunReleased, now.Add(2*time.Minute)
	if err := st.UpdateReleaseRun(ctx, runB); err != nil {
		t.Fatalf("UpdateReleaseRun(run-up-b): %v", err)
	}
	checkHold(false)

	// 3. Unreachable hub fails closed.
	srv.Close()
	checkHold(true)
}
