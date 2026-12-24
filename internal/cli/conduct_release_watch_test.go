package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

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
	got, home, repo := conductReleaseWatchServe(t, "1.2.0", source)
	rw, ok := got.(*update.ReleaseWatch)
	if !ok {
		t.Fatalf("seamsFor got %T, want *update.ReleaseWatch", got)
	}
	req := rw.Request()
	harness := install.HarnessDirs{Pi: filepath.Join(home, ".pi", "agent"), Gemini: filepath.Join(home, ".gemini", "config"), Home: home}
	want := []install.Target{{Scope: install.ScopeRepo, Root: repo}, {Scope: install.ScopeUser, Root: home, Harness: harness}}
	if req.Current != "1.2.0" || req.RepoRoot != repo || !reflect.DeepEqual(req.Targets, want) {
		t.Fatalf("request = %+v, want repo %q targets %+v", req, repo, want)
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

func TestConductReleaseWatchUserRootEqualsRepoRootDedupes(t *testing.T) {
	source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
	if err != nil || source == nil {
		t.Fatalf("reload.New = %v, %v", source, err)
	}
	dir := t.TempDir()
	got, _, _ := conductReleaseWatchServeAt(t, "1.2.0", source, dir, dir)
	rw, ok := got.(*update.ReleaseWatch)
	if !ok {
		t.Fatalf("seamsFor got %T, want *update.ReleaseWatch", got)
	}
	targets := rw.Request().Targets
	if len(targets) != 1 || targets[0].Scope != install.ScopeRepo {
		t.Fatalf("targets = %+v, want exactly the repo scope", targets)
	}
}

func TestConductReleaseWatchSourceRepoSkipsRepoScope(t *testing.T) {
	source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
	if err != nil || source == nil {
		t.Fatalf("reload.New = %v, %v", source, err)
	}
	repo := t.TempDir()
	marker := filepath.Join(repo, filepath.FromSlash(install.PayloadSourceMarker))
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("package main\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	_, diag := emitCapture(t)
	got, home, _ := conductReleaseWatchServeAt(t, "1.2.0", source, t.TempDir(), repo)
	rw, ok := got.(*update.ReleaseWatch)
	if !ok {
		t.Fatalf("seamsFor got %T, want *update.ReleaseWatch", got)
	}
	req := rw.Request()
	want := []install.Target{{Scope: install.ScopeUser, Root: home, Harness: install.HarnessDirs{Pi: filepath.Join(home, ".pi", "agent"), Gemini: filepath.Join(home, ".gemini", "config"), Home: home}}}
	if req.RepoRoot != repo || !reflect.DeepEqual(req.Targets, want) {
		t.Fatalf("request = %+v, want repo %q and only the user target %+v", req, repo, want)
	}
	if !strings.Contains(diag.String(), "release watch: repo-local scope skipped: "+repo+" is the shachar source repository") {
		t.Fatalf("stderr = %q, want the repo-scope skip notice", diag.String())
	}
}

func TestConductReleaseWatchConsumerRepoHasNoSkipNotice(t *testing.T) {
	source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
	if err != nil || source == nil {
		t.Fatalf("reload.New = %v, %v", source, err)
	}
	_, diag := emitCapture(t)
	conductReleaseWatchServe(t, "1.2.0", source)
	if strings.Contains(diag.String(), "repo-local scope skipped") {
		t.Fatalf("stderr = %q, want no skip notice for a consumer repository", diag.String())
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
		{"stable channel, nightly binary", nightlyVer, "", 1},
		{"stable channel, stable binary", "1.2.0", "", 0},
		{"nightly channel, nightly binary", nightlyVer, "[update]\nchannel = \"nightly\"\n", 0},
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

// A hub-following loop steps its follower every update.FollowInterval; only
// MainWith's WithFollowInterval, which a test build of the CLI passes,
// changes that.
func TestConductHubFollowInterval(t *testing.T) {
	const follow = "[update]\nfollow = \"hub\"\n"
	for _, tc := range []struct {
		name string
		opts []Option
		want time.Duration
	}{
		{"default", nil, update.FollowInterval},
		{"test build", []Option{WithFollowInterval(40 * time.Millisecond)}, 40 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := followInterval
			t.Cleanup(func() { followInterval = old })
			for _, o := range tc.opts {
				o()
			}
			source, err := reload.New(config.DefaultConfig(t.TempDir()), "")
			if err != nil || source == nil {
				t.Fatalf("reload.New = %v, %v", source, err)
			}
			got, _, _ := conductReleaseWatchServeWith(t, "1.2.0", source, t.TempDir(), t.TempDir(), follow)
			fw, ok := got.(*update.FollowWatch)
			if !ok {
				t.Fatalf("seamsFor got %T, want *update.FollowWatch", got)
			}
			if fw.Interval() != tc.want {
				t.Fatalf("follow watch interval = %s, want %s", fw.Interval(), tc.want)
			}
		})
	}
}
