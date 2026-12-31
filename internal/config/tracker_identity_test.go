package config

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

const (
	serverShape = "[tracker]\nshape = \"server\"\nserver_host = \"localhost\"\nserver_port = 3306\n"
	localShape  = "[tracker]\nshape = \"local\"\n"
)

var wantServerShape = TrackerIdentity{Shape: TrackerShapeServer, ServerHost: "localhost", ServerPort: 3306}

// userTrackerLayer writes body into one of root's user layers: "user" is
// <UserLayerDir>/config.toml (every repository), "repo" is <RepoLayerDir>/config.toml.
func userTrackerLayer(t *testing.T, root, which, body string) string {
	t.Helper()
	layout := mustLayout(t, root)
	dir := layout.UserLayerDir
	if which == "repo" {
		dir = layout.RepoLayerDir
	}
	path := filepath.Join(dir, homeConfigName)
	writePrivateConfig(t, path, body)
	return path
}

// trackerMetadata writes bd's .beads/metadata.json into dir.
func trackerMetadata(t *testing.T, dir, body string) {
	t.Helper()
	write(t, dir, TrackerMetadataRelPath, body)
}

// A merged identity is judged by resolveTrackerIdentity alone: the local default, the server
// shape and every refusal.
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Tracker identity comes from user-level layers and bd metadata
func TestResolveTrackerIdentity(t *testing.T) {
	str := func(s string) *string { return &s }
	num := func(n int64) *int64 { return &n }
	cases := []struct {
		name    string
		keys    trackerIdentityKeys
		want    TrackerIdentity
		wantErr string
	}{
		{name: "nothing set is local", keys: trackerIdentityKeys{}, want: TrackerIdentity{Shape: "local"}},
		{name: "local", keys: trackerIdentityKeys{Shape: str("local")}, want: TrackerIdentity{Shape: "local"}},
		{name: "local ignores a server default", keys: trackerIdentityKeys{Shape: str("local"), ServerHost: str("h"), ServerPort: num(0)}, want: TrackerIdentity{Shape: "local"}},
		{name: "host without shape is local", keys: trackerIdentityKeys{ServerHost: str("h")}, want: TrackerIdentity{Shape: "local"}},
		{name: "server", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("localhost"), ServerPort: num(3306)}, want: wantServerShape},
		{name: "port bounds", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("h"), ServerPort: num(65535)}, want: TrackerIdentity{Shape: "server", ServerHost: "h", ServerPort: 65535}},
		{name: "server needs host", keys: trackerIdentityKeys{Shape: str("server"), ServerPort: num(1)}, wantErr: `tracker.shape "server" needs tracker.server_host`},
		{name: "server needs port", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("h")}, wantErr: `tracker.shape "server" needs tracker.server_port`},
		{name: "empty host", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str(""), ServerPort: num(1)}, wantErr: "tracker.server_host must be a non-empty string"},
		{name: "port zero", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("h"), ServerPort: num(0)}, wantErr: "tracker.server_port must be an integer from 1 to 65535, got 0"},
		{name: "port too large", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("h"), ServerPort: num(65536)}, wantErr: "tracker.server_port must be an integer from 1 to 65535, got 65536"},
		{name: "unknown shape", keys: trackerIdentityKeys{Shape: str("remote")}, wantErr: `tracker.shape must be "local" or "server", got "remote"`},
		{name: "shape is case sensitive", keys: trackerIdentityKeys{Shape: str("Local")}, wantErr: `tracker.shape must be "local" or "server", got "Local"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveTrackerIdentity(tc.keys)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr || !errors.Is(err, errs.ErrConfig) {
					t.Fatalf("error = %v, want the config error %q", err, tc.wantErr)
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("got (%+v, %v), want %+v", got, err, tc.want)
			}
		})
	}
}

// The identity matrix: a user-wide server default, a per-repository override either way, the
// metadata database, and the errors that name what is missing.
func TestReadTrackerIdentityMatrix(t *testing.T) {
	const meta = `{"backend":"dolt","dolt_database":"widget"}`
	wantWidget := TrackerIdentity{Shape: "server", ServerHost: "localhost", ServerPort: 3306, ServerDatabase: "widget"}
	cases := []struct {
		name       string
		user, repo string // user-layer bodies; "" writes nothing
		meta       string // .beads/metadata.json body; "" writes nothing
		want       TrackerIdentity
		wantErr    []string
	}{
		{name: "built-in default is local", want: TrackerIdentity{Shape: "local"}},
		{name: "user default server with per-repo local", user: serverShape, repo: localShape, want: TrackerIdentity{Shape: "local"}},
		{name: "per-repo server override", user: localShape, repo: serverShape, meta: meta, want: wantWidget},
		{name: "per-repo host over a user server default", user: strings.Replace(serverShape, "localhost", "db.example.test", 1), repo: "[tracker]\nserver_host = \"localhost\"\n", meta: meta, want: wantWidget},
		{name: "metadata database used", user: serverShape, meta: meta, want: wantWidget},
		{name: "missing metadata.json under server", user: serverShape, wantErr: []string{TrackerMetadataRelPath, "dolt_database"}},
		{name: "metadata without dolt_database", user: serverShape, meta: `{"backend":"dolt"}`, wantErr: []string{TrackerMetadataRelPath, "dolt_database"}},
		{name: "metadata that is not JSON", user: serverShape, meta: "{", wantErr: []string{TrackerMetadataRelPath}},
		{name: "local needs no metadata", user: localShape, want: TrackerIdentity{Shape: "local"}},
		{name: "server without a port", user: "[tracker]\nshape = \"server\"\nserver_host = \"h\"\n", meta: meta, wantErr: []string{"tracker.server_port", homeConfigName}},
		{name: "unknown tracker key", user: "[tracker]\nshape = \"local\"\nShape = \"server\"\n", wantErr: []string{"tracker.Shape"}},
		{name: "port is a string", user: strings.Replace(serverShape, "3306", `"3306"`, 1), meta: meta, wantErr: []string{"server_port"}},
		{name: "retired server_database is ignored", user: serverShape + "server_database = \"other\"\n", meta: meta, want: wantWidget},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t)
			if tc.user != "" {
				userTrackerLayer(t, repo, "user", tc.user)
			}
			if tc.repo != "" {
				userTrackerLayer(t, repo, "repo", tc.repo)
			}
			if tc.meta != "" {
				trackerMetadata(t, repo, tc.meta)
			}
			got, err := ReadTrackerIdentity(repo)
			if tc.wantErr != nil {
				if err == nil || !errors.Is(err, errs.ErrConfig) {
					t.Fatalf("ReadTrackerIdentity = (%+v, %v), want a config error", got, err)
				}
				for _, want := range tc.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error %q does not name %q", err, want)
					}
				}
				return
			}
			if err != nil || got != tc.want {
				t.Fatalf("ReadTrackerIdentity = (%+v, %v), want %+v", got, err, tc.want)
			}
		})
	}
}

// A user layer that is not TOML is refused by position alone: BurntSushi's message would
// quote a bare token of the value, and [worker.env] in a user layer may hold a secret.
func TestReadTrackerIdentityInvalidTOMLDoesNotLeakTheValue(t *testing.T) {
	repo := newRepo(t)
	path := userTrackerLayer(t, repo, "user", "[worker.env]\nGITHUB_TOKEN = ghp_S3cretValue123 trailing\n")
	_, err := ReadTrackerIdentity(repo)
	if err == nil || !errors.Is(err, errs.ErrConfig) {
		t.Fatalf("ReadTrackerIdentity = %v, want a config error", err)
	}
	for _, secret := range []string{"ghp", "S3cret"} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("the refusal leaks value content %q:\n%s", secret, err)
		}
	}
	for _, want := range []string{path, "line 2", "column 16"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("the refusal = %q, want it to contain %q", err, want)
		}
	}
}

// The user layers apply in precedence order, last setter per key: ~/.lotan/overlay/config.toml,
// ~/.lotan/config.toml, the per-repository overlay layer, then the machine-local layer.
func TestReadTrackerIdentityLayerPrecedence(t *testing.T) {
	repo := newRepo(t)
	layout := mustLayout(t, repo)
	trackerMetadata(t, repo, `{"dolt_database":"d"}`)
	check := func(step string, want TrackerIdentity) {
		t.Helper()
		got, err := ReadTrackerIdentity(repo)
		if err != nil || got != want {
			t.Fatalf("%s: ReadTrackerIdentity = (%+v, %v), want %+v", step, got, err, want)
		}
	}
	userTrackerLayer(t, repo, "user", serverShape)
	check("overlay", TrackerIdentity{Shape: "server", ServerHost: "localhost", ServerPort: 3306, ServerDatabase: "d"})
	writePrivateConfig(t, layout.UserConfigPath, "[tracker]\nserver_port = 3307\n")
	check("user config", TrackerIdentity{Shape: "server", ServerHost: "localhost", ServerPort: 3307, ServerDatabase: "d"})
	userTrackerLayer(t, repo, "repo", "[tracker]\nserver_host = \"db.example.test\"\n")
	check("per-repo overlay", TrackerIdentity{Shape: "server", ServerHost: "db.example.test", ServerPort: 3307, ServerDatabase: "d"})
	writePrivateConfig(t, layout.LocalConfigPath, localShape)
	check("machine-local", TrackerIdentity{Shape: "local"})
}

// A linked worktree without its own .beads/metadata.json reads the primary checkout's.
func TestReadTrackerIdentityFallsBackToThePrimaryCheckoutMetadata(t *testing.T) {
	isolateEnv(t)
	t.Setenv("HOME", privateTempHome(t))
	primary := newCommittedRepo(t)
	linked := filepath.Join(t.TempDir(), "linked")
	git(t, primary, "worktree", "add", "-q", linked, "-b", "side")
	userTrackerLayer(t, primary, "user", serverShape)
	trackerMetadata(t, primary, `{"dolt_database":"primary"}`)
	got, err := ReadTrackerIdentity(linked)
	if err != nil || got.ServerDatabase != "primary" {
		t.Fatalf("linked worktree: (%+v, %v), want the primary checkout's database", got, err)
	}
	trackerMetadata(t, linked, `{"dolt_database":"own"}`)
	if got, err = ReadTrackerIdentity(linked); err != nil || got.ServerDatabase != "own" {
		t.Fatalf("linked worktree with its own metadata: (%+v, %v), want its own database", got, err)
	}
}

// A tracker kept under ~/.lotan (the externalized tracker `lotan init` created for a checkout
// without .beads/) is always local, whatever the user layers say and with no metadata to read.
func TestReadTrackerIdentityExternalizedTrackerIsLocal(t *testing.T) {
	repo := newRepo(t)
	userTrackerLayer(t, repo, "user", serverShape)
	if err := os.MkdirAll(filepath.Join(mustLayout(t, repo).RepoDir, TrackerDirName, ".beads"), 0o700); err != nil {
		t.Fatal(err)
	}
	got, err := ReadTrackerIdentity(repo)
	if err != nil || got != (TrackerIdentity{Shape: "local"}) {
		t.Fatalf("ReadTrackerIdentity = (%+v, %v), want local", got, err)
	}
}

// The committed tracker shape, host and port, and server_database in any layer, load with one
// warning per layer naming the keys (never the values) and are ignored: the identity comes from
// the user layers and the metadata.
func TestCommittedTrackerIdentityKeysAreWarnedAndIgnored(t *testing.T) {
	warnings := captureRetiredWarnings(t)
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, "[tracker]\nshape = \"server\"\nserver_host = \"secret-host.example\"\nserver_port = \"not a port\"\nserver_database = \"secret-db\"\ncommit_interval_seconds = 9\n")
	userPath := userTrackerLayer(t, repo, "user", serverShape+"server_database = \"secret-db\"\n")
	trackerMetadata(t, repo, `{"dolt_database":"widget"}`)

	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, ok := cfg.Tracker.Identity(); !ok || got != wantServerShape || cfg.Tracker.CommitIntervalSeconds != 9 {
		t.Fatalf("Identity() = (%+v, %v), interval %v; want the user layer's server shape and the committed interval", got, ok, cfg.Tracker.CommitIntervalSeconds)
	}
	lines := strings.Split(strings.TrimSpace(warnings.String()), "\n")
	if len(lines) != 2 {
		t.Fatalf("warnings = %q, want one line per layer", warnings)
	}
	committed := filepath.Join(repo, NeutralConfigRelPath)
	for _, tc := range []struct {
		path string
		keys []string
	}{
		{userPath, []string{"tracker.server_database"}},
		{committed, []string{"tracker.shape", "tracker.server_host", "tracker.server_port", "tracker.server_database"}},
	} {
		var line string
		for _, l := range lines {
			if strings.Contains(l, tc.path+":") {
				line = l
			}
		}
		for _, key := range tc.keys {
			if !strings.Contains(line, key) {
				t.Errorf("warning for %s = %q, want it to name %s", tc.path, line, key)
			}
		}
	}
	if strings.Contains(warnings.String(), "secret") || strings.Contains(warnings.String(), "not a port") {
		t.Errorf("warnings %q leak a retired value", warnings)
	}
	for _, l := range lines {
		if strings.Contains(l, userPath+":") && strings.Contains(l, "tracker.shape") {
			t.Errorf("the user layer's shape was warned about: %q", l)
		}
	}

	got, err := ReadTrackerIdentity(repo)
	if want := (TrackerIdentity{Shape: "server", ServerHost: "localhost", ServerPort: 3306, ServerDatabase: "widget"}); err != nil || got != want {
		t.Fatalf("ReadTrackerIdentity = (%+v, %v), want %+v", got, err, want)
	}
}

// Without a user layer, a committed server identity no longer applies: the built-in local shape
// does.
func TestCommittedServerIdentityAloneLeavesTheDefaultLocalShape(t *testing.T) {
	captureRetiredWarnings(t)
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, serverShape)
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, ok := cfg.Tracker.Identity(); !ok || got.Shape != TrackerShapeLocal {
		t.Fatalf("Identity() = (%+v, %v), want local", got, ok)
	}
	if got, err := ReadTrackerIdentity(repo); err != nil || got.Shape != TrackerShapeLocal {
		t.Fatalf("ReadTrackerIdentity = (%+v, %v), want local", got, err)
	}
}

// $LOTAN_CONFIG and --config are not user layers: their identity keys are warned about and
// ignored, so Load's view matches ReadTrackerIdentity's.
func TestOperatorLayersCannotSetTheTrackerIdentity(t *testing.T) {
	for _, layer := range []string{"env", "explicit"} {
		t.Run(layer, func(t *testing.T) {
			warnings := captureRetiredWarnings(t)
			repo := newRepo(t)
			path := writeExplicit(t, serverShape+"commit_interval_seconds = 7\n")
			explicit := path
			if layer == "env" {
				t.Setenv(ConfigPathEnv, path)
				explicit = ""
			}
			cfg, err := Load(repo, explicit)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got, ok := cfg.Tracker.Identity(); !ok || got.Shape != TrackerShapeLocal || cfg.Tracker.CommitIntervalSeconds != 7 {
				t.Fatalf("Identity() = (%+v, %v), interval %v; want local and 7", got, ok, cfg.Tracker.CommitIntervalSeconds)
			}
			if !strings.Contains(warnings.String(), path) || !strings.Contains(warnings.String(), "tracker.shape") {
				t.Fatalf("warnings = %q, want one naming %s and tracker.shape", warnings, path)
			}
		})
	}
}

// The loaded-config view needs only the shape, host and port: a user-layer server shape without
// server_database is a valid identity (the loopback sandbox forward reads it).
func TestLoadedIdentityOfAUserLayerServerShapeNeedsNoDatabase(t *testing.T) {
	repo := newRepo(t)
	userTrackerLayer(t, repo, "user", serverShape)
	cfg, err := Load(repo, "")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got, ok := cfg.Tracker.Identity(); !ok || got != wantServerShape {
		t.Fatalf("Identity() = (%+v, %v), want %+v", got, ok, wantServerShape)
	}
	if got, ok := DefaultTracker().Identity(); !ok || got.Shape != TrackerShapeLocal {
		t.Fatalf("DefaultTracker().Identity() = (%+v, %v), want local", got, ok)
	}
}

// An invalid user-layer identity fails Load naming the key.
func TestLoadRefusesAnInvalidUserLayerIdentity(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"server without host", "[tracker]\nshape = \"server\"\nserver_port = 1\n", "tracker.server_host"},
		{"unknown shape", "[tracker]\nshape = \"remote\"\n", "tracker.shape"},
		{"port out of range", strings.Replace(serverShape, "3306", "0", 1), "tracker.server_port"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t)
			userTrackerLayer(t, repo, "repo", tc.body)
			_, err := Load(repo, "")
			if err == nil || !strings.Contains(err.Error(), tc.want) || !errors.Is(err, errs.ErrConfig) {
				t.Fatalf("Load error = %v, want a config error naming %s", err, tc.want)
			}
		})
	}
}

// LOTAN_TRACKER_IDENTITY replaces the user layers only in the launcher's own pane (LOTAN_RUN set
// and LOTAN_REPO the same repository); anywhere else the layers decide. A honoured value that is
// not exactly one valid identity is refused whole, never half-applied, and never echoed.
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Tracker identity comes from user-level layers and bd metadata
func TestLauncherTrackerIdentityIsHonouredOnlyInTheLaunchersPane(t *testing.T) {
	const launched = `{"shape":"server","server_host":"db.example.test","server_port":3307}`
	wantLaunched := TrackerIdentity{Shape: "server", ServerHost: "db.example.test", ServerPort: 3307, ServerDatabase: "d"}
	setup := func(t *testing.T, run, repoEnv, value string) string {
		t.Helper()
		repo := newRepo(t)
		userTrackerLayer(t, repo, "user", localShape)
		trackerMetadata(t, repo, `{"dolt_database":"d"}`)
		if repoEnv == "self" {
			repoEnv = repo
		}
		t.Setenv(envWorkerRun, run)
		t.Setenv(envWorkerRepo, repoEnv)
		t.Setenv(EnvTrackerIdentity, value)
		return repo
	}
	honoured := []struct {
		name, run, repo string
		want            TrackerIdentity
	}{
		{name: "launcher pane", run: "r1", repo: "self", want: wantLaunched},
		{name: "outside a pane", run: "", repo: "self", want: TrackerIdentity{Shape: "local"}},
		{name: "another repository's pane", run: "r1", repo: t.TempDir(), want: TrackerIdentity{Shape: "local"}},
	}
	for _, tc := range honoured {
		t.Run(tc.name, func(t *testing.T) {
			repo := setup(t, tc.run, tc.repo, launched)
			if got, err := ReadTrackerIdentity(repo); err != nil || got != tc.want {
				t.Fatalf("ReadTrackerIdentity = (%+v, %v), want %+v", got, err, tc.want)
			}
		})
	}
	if got := TrackerIdentityEnvValue(wantLaunched); got != launched {
		t.Fatalf("TrackerIdentityEnvValue = %s, want %s", got, launched)
	}
	if got := TrackerIdentityEnvValue(TrackerIdentity{Shape: "local"}); got != `{"shape":"local"}` {
		t.Fatalf("local TrackerIdentityEnvValue = %s", got)
	}
	for _, value := range []string{
		`server:db.example.test:3307`,
		`{"shape":"server","server_host":"zzleak"}`,
		`{"shape":"server","server_host":"zzleak","server_port":0}`,
		`{"shape":"server","server_host":"zzleak","server_port":"3307"}`,
		`{"shape":"local","server_port":3307}`,
		`{"server_host":"zzleak","server_port":3307}`,
		`{"shape":"local","token":"zzleak"}`,
		`{"shape":"local"} {"shape":"zzleak"}`,
		`{"shape":"zzleak"}`,
		`{"Shape":"server","Server_Host":"zzleak","SERVER_PORT":7}`,
		`{"shape":"local","server_host":null,"server_port":null}`,
		`{"shape":"local","shape":"server","server_host":"zzleak","server_port":9}`,
	} {
		t.Run("refuses "+value, func(t *testing.T) {
			repo := setup(t, "r1", "self", value)
			got, err := ReadTrackerIdentity(repo)
			if err == nil || !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), EnvTrackerIdentity) {
				t.Fatalf("ReadTrackerIdentity = (%+v, %v), want a config error naming %s", got, err, EnvTrackerIdentity)
			}
			if strings.Contains(err.Error(), "zzleak") {
				t.Fatalf("error %q quotes the value", err)
			}
		})
	}
}
