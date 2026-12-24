package cli

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/conductor"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/fleets"
	"github.com/tehomio/lotan/internal/install"
	"github.com/tehomio/lotan/internal/reload"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/update"
)

// conductReleaseWatchServe runs `serve` with the given build version and
// watch source and returns what seamsFor received. It never polls it.
func conductReleaseWatchServe(t *testing.T, ver string, source *reload.SourceWatch, extra ...string) (reload.Poller, string, string) {
	t.Helper()
	return conductReleaseWatchServeAt(t, ver, source, t.TempDir(), t.TempDir(), extra...)
}

// userTargetOf is the user Target install.Resolve gives for home: the user
// core root, formulas and user layer under it, and its harness directories.
func userTargetOf(home string) install.Target {
	return install.Target{
		Scope: install.ScopeUser, Root: filepath.Join(home, ".lotan", "user-assets"),
		Harness:      install.HarnessDirs{Pi: filepath.Join(home, ".pi", "agent"), Gemini: filepath.Join(home, ".gemini", "config"), Home: home},
		FormulasDir:  filepath.Join(home, ".beads", "formulas"),
		UserLayerDir: filepath.Join(home, ".lotan", "overlay"),
	}
}

// autoUpdateOn is the user-global layer that opts the loop into the release
// watch.
const autoUpdateOn = "[update]\nauto_update = true\n"

func conductReleaseWatchServeAt(t *testing.T, ver string, source *reload.SourceWatch, home, repo string, extra ...string) (reload.Poller, string, string) {
	t.Helper()
	return conductReleaseWatchServeWith(t, ver, source, home, repo, autoUpdateOn, extra...)
}

// conductReleaseWatchServeWith runs `serve` with userGlobal as the user-global
// config.toml under home's private root ("" writes none).
func conductReleaseWatchServeWith(t *testing.T, ver string, source *reload.SourceWatch, home, repo, userGlobal string, extra ...string) (reload.Poller, string, string) {
	t.Helper()
	state := t.TempDir()
	if err := os.Chmod(home, 0o755); err != nil { // a home others can write is refused
		t.Fatal(err)
	}
	if userGlobal != "" {
		userConfig := config.ServerConfigPath(home)
		if err := os.MkdirAll(filepath.Dir(userConfig), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(userConfig, []byte(userGlobal), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("PI_CODING_AGENT_DIR", "")
	oldVer, oldRun, oldSeams, oldWatch := version, conductorRun, seamsFor, watchFor
	t.Cleanup(func() { version, conductorRun, seamsFor, watchFor = oldVer, oldRun, oldSeams, oldWatch })
	version = ver
	watchFor = func(config.Config, bool, string) (*reload.SourceWatch, error) { return source, nil }
	var got reload.Poller
	seamsFor = func(_ config.Config, _ *store.Store, _ options, _ string, _ bool, watch reload.Poller) conductor.Seams {
		got = watch
		return conductor.Seams{}
	}
	conductorRun = func(config.Config, *store.Store, conductor.Seams, float64, int, bool, bool, *fleets.Registration) (int, error) {
		return 0, nil
	}
	var stdout, stderr bytes.Buffer
	args := append([]string{"--max-ticks", "1"}, extra...)
	if code := runServeSubcommand(args, options{repo: repo, stateDir: state}, "sess", &stdout, &stderr); code != 0 {
		t.Fatalf("exit=%d stderr=%q", code, stderr.String())
	}
	return got, home, repo
}

func TestConductReleaseWatchDevBuildKeepsSource(t *testing.T) {
	source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
	if err != nil || source == nil {
		t.Fatalf("reload.New = %v, %v", source, err)
	}
	got, _, _ := conductReleaseWatchServe(t, "dev", source)
	if got != reload.Poller(source) {
		t.Fatalf("seamsFor got %#v, want the unwrapped source", got)
	}
}

func TestConductReleaseWatchReleaseBuildWraps(t *testing.T) {
	source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
	if err != nil || source == nil {
		t.Fatalf("reload.New = %v, %v", source, err)
	}
	got, home, _ := conductReleaseWatchServe(t, "1.2.0", source)
	rw, ok := got.(*update.ReleaseWatch)
	if !ok {
		t.Fatalf("seamsFor got %T, want *update.ReleaseWatch", got)
	}
	req := rw.Request()
	want := []install.Target{userTargetOf(home)}
	if req.Current != "1.2.0" || !reflect.DeepEqual(req.Targets, want) {
		t.Fatalf("request = %+v, want targets %+v", req, want)
	}
	if req.Channel != update.ChannelStable {
		t.Fatalf("channel = %q, want stable with no config", req.Channel)
	}
}

// Reloading stays on while the release watch stays off: [reload] enabled
// never implies fetching releases without [update] auto_update.
func TestConductReleaseWatchOffWithoutAutoUpdate(t *testing.T) {
	source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
	if err != nil || source == nil {
		t.Fatalf("reload.New = %v, %v", source, err)
	}
	got, _, _ := conductReleaseWatchServeWith(t, "1.2.0", source, t.TempDir(), t.TempDir(), "")
	if got != reload.Poller(source) {
		t.Fatalf("seamsFor got %#v, want the unwrapped reload source", got)
	}
}

func TestConductReleaseWatchFollowsConfiguredChannel(t *testing.T) {
	source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
	if err != nil || source == nil {
		t.Fatalf("reload.New = %v, %v", source, err)
	}
	repo, home := t.TempDir(), fitHome(t)
	// The layer is the real resolved home-local config under a private HOME, not an
	// explicit override: the serve path must find it itself.
	t.Setenv("HOME", home)
	updateLocalLayer(t, repo, "[update]\nchannel = \"nightly\"\n")
	got, _, _ := conductReleaseWatchServeAt(t, "1.2.0", source, home, repo)
	rw, ok := got.(*update.ReleaseWatch)
	if !ok {
		t.Fatalf("seamsFor got %T, want *update.ReleaseWatch", got)
	}
	if ch := rw.Request().Channel; ch != update.ChannelNightly {
		t.Fatalf("channel = %q, want nightly", ch)
	}
}

func TestConductReleaseWatchNoReloadKeepsTypedNil(t *testing.T) {
	got, _, _ := conductReleaseWatchServe(t, "1.2.0", nil, "--no-reload")
	if reflect.TypeOf(got) != reflect.TypeOf((*reload.SourceWatch)(nil)) || !reflect.ValueOf(got).IsNil() {
		t.Fatalf("seamsFor got %#v, want typed *reload.SourceWatch nil", got)
	}
}

func TestConductReleaseWatchSourceRepoSkipsRepoScope(t *testing.T) {
	source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
	if err != nil || source == nil {
		t.Fatalf("reload.New = %v, %v", source, err)
	}
	repo := t.TempDir()
	for _, args := range [][]string{{"init", "-q"}, {"remote", "add", "origin", "https://github.com/tehomio/lotan.git"}} {
		cmd := exec.Command("git", args...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	marker := filepath.Join(repo, filepath.FromSlash("internal/payload/gen/main.go"))
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	formula := filepath.Join(repo, ".beads", "formulas", "lotan-build.formula.toml")
	if err := os.MkdirAll(filepath.Dir(formula), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(formula, []byte("formula = \"lotan-build\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, _ = emitCapture(t)
	got, home, _ := conductReleaseWatchServeAt(t, "1.2.0", source, t.TempDir(), repo)
	rw, ok := got.(*update.ReleaseWatch)
	if !ok {
		t.Fatalf("seamsFor got %T, want *update.ReleaseWatch", got)
	}
	req := rw.Request()
	want := []install.Target{userTargetOf(home)}
	if req.RepoRoot != repo || !reflect.DeepEqual(req.Targets, want) {
		t.Fatalf("request = %+v, want repo %q and only the user target %+v", req, repo, want)
	}
	if err := req.AfterReconcile(); err != nil {
		t.Fatalf("AfterReconcile: %v", err)
	}
	if _, err := os.Stat(formula); err != nil {
		t.Fatalf("source repo checkout formula removed by AfterReconcile: %v", err)
	}
}

func TestConductReleaseWatchAfterReconcileRefreshesRenderAndRetiresCheckout(t *testing.T) {
	source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
	if err != nil || source == nil {
		t.Fatalf("reload.New = %v, %v", source, err)
	}
	repo, home := verifyEnv(t)
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	updateGit(t, repo, "init", "--quiet", "-b", "main")
	oldRunner := initRunner
	initRunner = &install.FakeBDInit{}
	t.Cleanup(func() { initRunner = oldRunner })
	if code, out, errs := runCapture(t, "--repo", repo, "init", "--yes"); code != exitOK {
		t.Fatalf("init: code=%d out=%q stderr=%q", code, out, errs)
	}
	if code, out, errs := runCapture(t, "repo", "register", repo); code != exitOK {
		t.Fatalf("repo register: code=%d out=%q stderr=%q", code, out, errs)
	}
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	renderedAdapter := filepath.Join(layout.RepoDir, config.RenderedDirName, ".agents", "agents", "architect.md")
	wantAdapter, err := os.ReadFile(renderedAdapter)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(renderedAdapter, []byte(adapters.GeneratedMarker+"\nstale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	formula := filepath.Join(repo, ".beads", "formulas", "lotan-build.formula.toml")
	if err := os.MkdirAll(filepath.Dir(formula), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(formula, []byte("formula = \"lotan-build\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	got, _, _ := conductReleaseWatchServeAt(t, "1.2.0", source, home, repo)
	rw, ok := got.(*update.ReleaseWatch)
	if !ok {
		t.Fatalf("seamsFor got %T, want *update.ReleaseWatch", got)
	}
	if err := rw.Request().AfterReconcile(); err != nil {
		t.Fatalf("AfterReconcile: %v", err)
	}
	gotAdapter, err := os.ReadFile(renderedAdapter)
	if err != nil {
		t.Fatal(err)
	}
	if string(gotAdapter) != string(wantAdapter) {
		t.Errorf("rendered adapter not refreshed by AfterReconcile")
	}
	if _, err := os.Stat(formula); !os.IsNotExist(err) {
		t.Errorf("untracked checkout formula still exists after AfterReconcile (stat err %v)", err)
	}
}

func TestConductReleaseWatchResolveErrorKeepsSource(t *testing.T) {
	source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
	if err != nil || source == nil {
		t.Fatalf("reload.New = %v, %v", source, err)
	}
	updateSetVersion(t, "1.2.0")
	_, diagnostics := emitCapture(t)
	got := buildReleaseWatch(source, options{repo: "~no-such-user-releasewatch/x"}, config.Config{Update: config.Update{AutoUpdate: true}}, nil)
	if got != reload.Poller(source) {
		t.Fatalf("got %#v, want the unwrapped source", got)
	}
	if !strings.Contains(diagnostics.String(), "release watch off:") {
		t.Fatalf("stderr = %q, want release watch off diagnostic", diagnostics.String())
	}
}

const nightlyVer = "0.4.1-nightly.20261010031500.def5678"

func TestConductReleaseWatchNightlyNotice(t *testing.T) {
	for _, tc := range []struct {
		name, ver, cfg string
		want           int
	}{
		{"stable-channel-nightly-binary", nightlyVer, "", 1},
		{"stable-channel-stable-binary", "1.2.0", "", 0},
		{"nightly-channel-nightly-binary", nightlyVer, "[update]\nchannel = \"nightly\"\n", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
			if err != nil || source == nil {
				t.Fatalf("reload.New = %v, %v", source, err)
			}
			repo, home := t.TempDir(), fitHome(t)
			t.Setenv("HOME", home)
			if tc.cfg != "" {
				updateLocalLayer(t, repo, tc.cfg)
			}
			_, diag := emitCapture(t)
			conductReleaseWatchServeAt(t, tc.ver, source, home, repo)
			if n := strings.Count(diag.String(), "release watch: running nightly "+tc.ver+" on the stable channel"); n != tc.want {
				t.Fatalf("notice count = %d, want %d; stderr %q", n, tc.want, diag.String())
			}
		})
	}
}

func TestChannelFromConfig(t *testing.T) {
	for _, tc := range []struct {
		in      string
		want    update.Channel
		wantErr bool
	}{
		{"", update.ChannelStable, false},
		{"stable", update.ChannelStable, false},
		{"nightly", update.ChannelNightly, false},
		{"bogus", "", true},
	} {
		got, err := channelFromConfig(config.Config{Update: config.Update{Channel: tc.in}})
		if (err != nil) != tc.wantErr || got != tc.want {
			t.Fatalf("channelFromConfig(%q) = %q, %v", tc.in, got, err)
		}
	}
}

func TestBuildReleaseWatchBadChannelOffNoNotice(t *testing.T) {
	source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
	if err != nil || source == nil {
		t.Fatalf("reload.New = %v, %v", source, err)
	}
	updateSetVersion(t, nightlyVer)
	_, diag := emitCapture(t)
	got := buildReleaseWatch(source, options{repo: t.TempDir()}, config.Config{Update: config.Update{Channel: "bogus", AutoUpdate: true}}, nil)
	if got != reload.Poller(source) {
		t.Fatalf("got %#v, want the unwrapped source", got)
	}
	out := diag.String()
	if !strings.Contains(out, `release watch off: unknown release channel "bogus"`) || strings.Contains(out, "running nightly") {
		t.Fatalf("stderr = %q", out)
	}
}
