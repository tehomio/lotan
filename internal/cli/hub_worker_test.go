package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/scheduler"
	"google.golang.org/protobuf/proto"
)

func TestLoopHubWorkerModeRefusesToStartWithoutAHubOrSharedTracker(t *testing.T) {
	const localConfig = "<local config>" // replaced by the repository's <RepoDir>/config.toml
	cases := []struct {
		name, server, flag string
		migrated           bool
		want, notWant      []string
	}{
		{name: "server disabled", server: "enabled = false\n", flag: "worker", want: []string{"enabled = true"}},
		{name: "local tracker", server: "enabled = true\naddress = \"127.0.0.1:1\"\n", flag: "worker", want: []string{localConfig, "update --assets-only"}},
		{name: "config mode, local tracker", server: "enabled = true\naddress = \"127.0.0.1:1\"\nmode = \"worker\"\n", want: []string{localConfig, "update --assets-only"}},
		{
			name: "local tracker after the migration ran", server: "enabled = true\naddress = \"127.0.0.1:1\"\n", flag: "worker", migrated: true,
			want: []string{localConfig, `shape = "server"`, "server_host", "server_port"}, notWant: []string{"update --assets-only"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := hubTestConfigWith(t, tc.server)
			layout, err := config.ResolveLayout(cfg.RepoRoot)
			if err != nil {
				t.Fatal(err)
			}
			if tc.migrated {
				if _, err := install.MigrateUserLayout(layout); err != nil {
					t.Fatal(err)
				}
			}
			conducted := false
			stubConductorRun(t, func(conductor.Seams) { conducted = true })
			argv := []string{"--repo", cfg.RepoRoot, "loop", "--max-ticks", "1", "--no-reload"}
			if tc.flag != "" {
				argv = append(argv, "--hub-mode", tc.flag)
			}
			var stdout, stderr bytes.Buffer
			code := run(argv, &stdout, &stderr)
			if code == exitOK || conducted {
				t.Fatalf("exit %d, conducted %v; want a refusal before any tick (stderr=%s)", code, conducted, stderr.String())
			}
			for _, want := range tc.want {
				if want == localConfig {
					want = layout.LocalConfigPath
				}
				if !strings.Contains(stderr.String(), want) {
					t.Errorf("stderr = %q, want it to name %q", stderr.String(), want)
				}
			}
			for _, notWant := range tc.notWant {
				if strings.Contains(stderr.String(), notWant) {
					t.Errorf("stderr = %q, want it not to name %q (that command seeds nothing once the migration ran)", stderr.String(), notWant)
				}
			}
		})
	}
}

// A conductor command's early migration takes the overlay.orig rollback
// snapshot before it seeds a consumer's committed overlay below
// ~/.lotan/overlay/repos/, so the snapshot a later full migration leaves is
// the pre-migration overlay an older binary accepts.
func TestConductorMigrationSnapshotsTheOverlayBeforeSeedingTheRepositoryLayer(t *testing.T) {
	cfg := workerIdentityRepo(t, "", "", "enabled = false\n", "https://github.com/acme/widget.git", "", "")
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		t.Fatal(err)
	}
	for p, content := range map[string]string{
		filepath.Join(layout.UserLayerDir, "user.md"):                     "# user\n",
		filepath.Join(cfg.RepoRoot, ".agents", "overlay", "overlay.toml"): "[personas.committed]\nrole = \"author\"\n",
	} {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stubConductorRun(t, func(conductor.Seams) {})
	var stdout, stderr bytes.Buffer
	_ = run([]string{"--repo", cfg.RepoRoot, "loop", "--hub-mode", "worker", "--max-ticks", "1", "--no-reload"}, &stdout, &stderr)
	if _, err := os.Stat(filepath.Join(layout.RepoLayerDir, "overlay.toml")); err != nil {
		t.Fatalf("loop did not seed the committed overlay into the repository layer: %v (stderr=%s)", err, stderr.String())
	}
	if _, err := install.MigrateUserLayout(layout); err != nil {
		t.Fatal(err)
	}
	snapshot := filepath.Join(layout.PrivateRoot, "migrations", "user-scope-default-install", "overlay.orig")
	entries, err := os.ReadDir(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		names = append(names, e.Name())
	}
	if !slices.Equal(names, []string{"user.md"}) {
		t.Fatalf("overlay.orig = %v, want the pre-migration overlay [user.md] (no repos/)", names)
	}
}

func TestTickRefusesInAHubWorkerRepository(t *testing.T) {
	cfg := hubTestConfigWith(t, "enabled = true\naddress = \"127.0.0.1:1\"\nmode = \"worker\"\n")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"--repo", cfg.RepoRoot, "tick"}, &stdout, &stderr); code == exitOK || !strings.Contains(stderr.String(), "hub worker") {
		t.Fatalf("exit %d stderr=%q; want a hub-worker refusal", code, stderr.String())
	}
}

func TestWorkerConductorWakesForALease(t *testing.T) {
	hw := scheduler.NewHubWorker()
	seams := conductor.Seams{}
	applyHubWorker(&seams, hw)
	go func() {
		time.Sleep(50 * time.Millisecond)
		hw.Lease(&hubpb.DispatchLease{LeaseId: "lease-1", BeadId: "app-1"})
	}()
	began := time.Now()
	seams.Sleep(30)
	if d := time.Since(began); d > 5*time.Second {
		t.Fatalf("the cadence slept %s through an arriving lease", d)
	}
}

// workerIdentityRepo is a git repository with committed config committed,
// home-local config local, user-wide [server] table server, origin set to
// remote (when non-empty), a .beads/config.yaml carrying prefix (when
// non-empty) and a .beads/metadata.json naming database (when non-empty).
func workerIdentityRepo(t *testing.T, committed, local, server, remote, prefix, database string) config.Config {
	t.Helper()
	isolateEnvironment(t)
	home := fitHome(t)
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(config.ServerConfigPath(home), []byte("[server]\n"+server), 0o600); err != nil {
		t.Fatal(err)
	}
	root := writeTempRepo(t, committed)
	gitRun := func(args ...string) {
		t.Helper()
		if out, err := exec.Command("git", append([]string{"-C", root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	gitRun("init", "-q")
	layout, err := config.ResolveLayout(root)
	if err != nil {
		t.Fatal(err)
	}
	writeHomeLocal(t, layout, local)
	if remote != "" {
		gitRun("remote", "add", "origin", remote)
	}
	if prefix != "" {
		if err := os.MkdirAll(filepath.Join(root, ".beads"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, ".beads", "config.yaml"), []byte("issue-prefix: \""+prefix+"\"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if database != "" {
		if err := os.MkdirAll(filepath.Join(root, ".beads"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, config.TrackerMetadataRelPath), []byte(`{"dolt_database":"`+database+`"}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := config.Load(root, "")
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestWorkerIdentityDescribesTheRepositoryToTheHub(t *testing.T) {
	cases := []struct {
		name, committed, local, server, remote, prefix, database string
		want                                                     *hubpb.RepoTrackerInfo
		wantSlots                                                int32
		wantTags                                                 []string
	}{
		{
			name:      "shared tracker",
			committed: "[worktree]\nbase_ref = \"origin/main\"\n",
			local:     "[zellij]\nmax_panes = 6\n[tracker]\nshape = \"server\"\nserver_host = \"dolt.internal\"\nserver_port = 3307\n",
			server:    "enabled = true\nmode = \"worker\"\nworker_tags = [\"gpu\", \"big\"]\n",
			remote:    "git@example.com:org/app.git", prefix: "app", database: "app",
			want: &hubpb.RepoTrackerInfo{
				DoltHost: "dolt.internal", DoltPort: 3307, DoltDatabase: "app", DoltPrefix: "app",
				GitRemoteUrl: "git@example.com:org/app.git", DefaultBranch: "main",
			},
			wantSlots: 6, wantTags: []string{"gpu", "big"},
		},
		{
			name:      "local tracker, no remote, no prefix",
			committed: "[worktree]\nbase_ref = \"upstream/trunk\"\n",
			local:     "[zellij]\nmax_panes = 2\n",
			want:      &hubpb.RepoTrackerInfo{DefaultBranch: "trunk"},
			wantSlots: 2,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := workerIdentityRepo(t, tc.committed, tc.local, tc.server, tc.remote, tc.prefix, tc.database)
			req := &hubpb.RegisterRequest{}
			workerIdentity(req, cfg, serverFor(cfg))
			if req.GetMode() != hubclient.ModeWorker {
				t.Errorf("mode = %q, want %q", req.GetMode(), hubclient.ModeWorker)
			}
			if !proto.Equal(req.GetTracker(), tc.want) {
				t.Errorf("tracker = %v, want %v", req.GetTracker(), tc.want)
			}
			caps := req.GetCapabilities()
			if caps.GetMaxSlots() != tc.wantSlots {
				t.Errorf("max slots = %d, want max_panes %d", caps.GetMaxSlots(), tc.wantSlots)
			}
			if !slices.Equal(caps.GetTags(), tc.wantTags) {
				t.Errorf("tags = %v, want %v", caps.GetTags(), tc.wantTags)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Multi-harness [worker] harnesses list, first-class agy, and fail-closed API budget guard
func TestWorkerIdentityAdvertisesEveryConfiguredHarness(t *testing.T) {
	local := "[worker]\nharnesses = [\"agy\", \"pi\"]\n" +
		"[worker.profiles.agy]\ncommand = [\"agy\", \"acp\"]\n[worker.profiles.pi]\ncommand = [\"pi\"]\n"
	cfg := workerIdentityRepo(t, "", local, "", "", "", "")
	req := &hubpb.RegisterRequest{}
	workerIdentity(req, cfg, serverFor(cfg))
	if got := req.GetCapabilities().GetHarnesses(); !slices.Equal(got, []string{"agy", "pi"}) {
		t.Errorf("harnesses = %v, want [agy pi]", got)
	}
}
