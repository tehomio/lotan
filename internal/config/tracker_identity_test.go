package config

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

const serverIdentity = "[tracker]\nshape = \"server\"\nserver_host = \"localhost\"\nserver_port = 3306\nserver_database = \"t\"\n"

var wantServerIdentity = TrackerIdentity{Shape: TrackerShapeServer, ServerHost: "localhost", ServerPort: 3306, ServerDatabase: "t"}

// A tracker identity is judged by resolveTrackerIdentity alone: ABSENT, local, server and every
// refusal, in the order the grammar checks them.
// @spec-ref: openspec/specs/lotan/configuration/spec.md#Tracker identity keys
func TestResolveTrackerIdentity(t *testing.T) {
	str := func(s string) *string { return &s }
	num := func(n int64) *int64 { return &n }
	cases := []struct {
		name    string
		keys    trackerIdentityKeys
		want    TrackerIdentity
		wantOK  bool
		wantErr string
	}{
		{name: "absent", keys: trackerIdentityKeys{}},
		{name: "local", keys: trackerIdentityKeys{Shape: str("local")}, want: TrackerIdentity{Shape: "local"}, wantOK: true},
		{name: "server", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("localhost"), ServerPort: num(3306), ServerDatabase: str("t")}, want: wantServerIdentity, wantOK: true},
		{name: "port lower bound", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("h"), ServerPort: num(1), ServerDatabase: str("d")}, want: TrackerIdentity{Shape: "server", ServerHost: "h", ServerPort: 1, ServerDatabase: "d"}, wantOK: true},
		{name: "port upper bound", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("h"), ServerPort: num(65535), ServerDatabase: str("d")}, want: TrackerIdentity{Shape: "server", ServerHost: "h", ServerPort: 65535, ServerDatabase: "d"}, wantOK: true},
		{name: "host without shape", keys: trackerIdentityKeys{ServerHost: str("h")}, wantErr: "tracker.server_host is set but tracker.shape is not"},
		{name: "port without shape", keys: trackerIdentityKeys{ServerPort: num(3306)}, wantErr: "tracker.server_port is set but tracker.shape is not"},
		{name: "database without shape", keys: trackerIdentityKeys{ServerDatabase: str("d")}, wantErr: "tracker.server_database is set but tracker.shape is not"},
		{name: "first key without shape wins", keys: trackerIdentityKeys{ServerPort: num(0), ServerDatabase: str("d")}, wantErr: "tracker.server_port is set but tracker.shape is not"},
		{name: "local with host", keys: trackerIdentityKeys{Shape: str("local"), ServerHost: str("h")}, wantErr: `tracker.server_host may not be set when tracker.shape is "local"`},
		{name: "local with port zero", keys: trackerIdentityKeys{Shape: str("local"), ServerPort: num(0)}, wantErr: `tracker.server_port may not be set when tracker.shape is "local"`},
		{name: "local with database", keys: trackerIdentityKeys{Shape: str("local"), ServerDatabase: str("d")}, wantErr: `tracker.server_database may not be set when tracker.shape is "local"`},
		{name: "server needs host", keys: trackerIdentityKeys{Shape: str("server"), ServerPort: num(1), ServerDatabase: str("d")}, wantErr: `tracker.shape "server" needs tracker.server_host`},
		{name: "server needs port", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("h"), ServerDatabase: str("d")}, wantErr: `tracker.shape "server" needs tracker.server_port`},
		{name: "server needs database", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("h"), ServerPort: num(1)}, wantErr: `tracker.shape "server" needs tracker.server_database`},
		{name: "empty host", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str(""), ServerPort: num(1), ServerDatabase: str("d")}, wantErr: "tracker.server_host must be a non-empty string"},
		{name: "whitespace host is not empty", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str(" "), ServerPort: num(1), ServerDatabase: str("d")}, want: TrackerIdentity{Shape: "server", ServerHost: " ", ServerPort: 1, ServerDatabase: "d"}, wantOK: true},
		{name: "empty database", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("h"), ServerPort: num(1), ServerDatabase: str("")}, wantErr: "tracker.server_database must be a non-empty string"},
		{name: "port zero", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("h"), ServerPort: num(0), ServerDatabase: str("d")}, wantErr: "tracker.server_port must be an integer from 1 to 65535, got 0"},
		{name: "port negative", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("h"), ServerPort: num(-1), ServerDatabase: str("d")}, wantErr: "tracker.server_port must be an integer from 1 to 65535, got -1"},
		{name: "port too large", keys: trackerIdentityKeys{Shape: str("server"), ServerHost: str("h"), ServerPort: num(65536), ServerDatabase: str("d")}, wantErr: "tracker.server_port must be an integer from 1 to 65535, got 65536"},
		{name: "unknown shape", keys: trackerIdentityKeys{Shape: str("remote")}, wantErr: `tracker.shape must be "local" or "server", got "remote"`},
		{name: "empty shape", keys: trackerIdentityKeys{Shape: str("")}, wantErr: `tracker.shape must be "local" or "server", got ""`},
		{name: "shape is case sensitive", keys: trackerIdentityKeys{Shape: str("Local")}, wantErr: `tracker.shape must be "local" or "server", got "Local"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok, err := resolveTrackerIdentity(tc.keys)
			if tc.wantErr != "" {
				if err == nil || err.Error() != tc.wantErr {
					t.Fatalf("error = %v, want %q", err, tc.wantErr)
				}
				if !errors.Is(err, errs.ErrConfig) {
					t.Fatalf("error is not a config error: %v", err)
				}
				if ok || got != (TrackerIdentity{}) {
					t.Fatalf("got (%+v, %v) beside an error", got, ok)
				}
				return
			}
			if err != nil || ok != tc.wantOK || got != tc.want {
				t.Fatalf("got (%+v, %v, %v), want (%+v, %v, nil)", got, ok, err, tc.want, tc.wantOK)
			}
		})
	}
}

// The identity Load resolves from the committed layer, in every TOML spelling.
// @spec-ref: openspec/specs/lotan/configuration/spec.md#Tracker identity keys
func TestLoadTrackerIdentityCommittedLayer(t *testing.T) {
	cases := []struct {
		name   string
		body   string
		want   TrackerIdentity
		wantOK bool
	}{
		{name: "no tracker table", body: "poll_interval_seconds = 30\n"},
		{name: "interval only", body: "[tracker]\ncommit_interval_seconds = 60\n"},
		{name: "local", body: "[tracker]\nshape = \"local\"\n", want: TrackerIdentity{Shape: "local"}, wantOK: true},
		{name: "server table", body: serverIdentity, want: wantServerIdentity, wantOK: true},
		{name: "server dotted", body: "tracker.shape = \"server\"\ntracker.server_host = \"localhost\"\ntracker.server_port = 3306\ntracker.server_database = \"t\"\n", want: wantServerIdentity, wantOK: true},
		{name: "server inline", body: "tracker = {shape = \"server\", server_host = \"localhost\", server_port = 3306, server_database = \"t\"}\n", want: wantServerIdentity, wantOK: true},
		{name: "server with interval", body: serverIdentity + "commit_interval_seconds = 5\n", want: wantServerIdentity, wantOK: true},
		{name: "port 1", body: strings.Replace(serverIdentity, "3306", "1", 1), want: TrackerIdentity{Shape: "server", ServerHost: "localhost", ServerPort: 1, ServerDatabase: "t"}, wantOK: true},
		{name: "port 65535", body: strings.Replace(serverIdentity, "3306", "65535", 1), want: TrackerIdentity{Shape: "server", ServerHost: "localhost", ServerPort: 65535, ServerDatabase: "t"}, wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, ok := mustLoad(t, tc.body).Tracker.Identity()
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("Identity() = (%+v, %v), want (%+v, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
	if _, ok := DefaultTracker().Identity(); ok {
		t.Fatal("DefaultTracker() has an identity, want none by default")
	}
}

// An invalid committed identity fails Load naming the key.
// @spec-ref: openspec/specs/lotan/configuration/spec.md#Tracker identity keys
func TestLoadTrackerIdentityRefusals(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{"host without shape", "[tracker]\nserver_host = \"h\"\n", "tracker.server_host"},
		{"shape remote", "[tracker]\nshape = \"remote\"\n", "tracker.shape"},
		{"shape empty", "[tracker]\nshape = \"\"\n", "tracker.shape"},
		{"server missing host", "[tracker]\nshape = \"server\"\nserver_port = 1\nserver_database = \"d\"\n", "tracker.server_host"},
		{"server missing port", "[tracker]\nshape = \"server\"\nserver_host = \"h\"\nserver_database = \"d\"\n", "tracker.server_port"},
		{"server missing database", "[tracker]\nshape = \"server\"\nserver_host = \"h\"\nserver_port = 1\n", "tracker.server_database"},
		{"empty host", strings.Replace(serverIdentity, `"localhost"`, `""`, 1), "tracker.server_host"},
		{"empty database", strings.Replace(serverIdentity, `"t"`, `""`, 1), "tracker.server_database"},
		{"port 0", strings.Replace(serverIdentity, "3306", "0", 1), "tracker.server_port"},
		{"port -1", strings.Replace(serverIdentity, "3306", "-1", 1), "tracker.server_port"},
		{"port 65536", strings.Replace(serverIdentity, "3306", "65536", 1), "tracker.server_port"},
		{"local beside host", "[tracker]\nshape = \"local\"\nserver_host = \"h\"\n", "tracker.server_host"},
		{"local beside port", "[tracker]\nshape = \"local\"\nserver_port = 3306\n", "tracker.server_port"},
		{"local beside port zero", "[tracker]\nshape = \"local\"\nserver_port = 0\n", "tracker.server_port"},
		{"local beside database", "[tracker]\nshape = \"local\"\nserver_database = \"d\"\n", "tracker.server_database"},
		{"port is a string", strings.Replace(serverIdentity, "3306", `"3306"`, 1), "server_port"},
		{"shape is an integer", "[tracker]\nshape = 1\n", "shape"},
		{"case variant of shape", "[tracker]\nShape = \"local\"\n", "tracker.Shape"},
		{"case variant of host", strings.Replace(serverIdentity, "server_host", "Server_Host", 1), "tracker.Server_Host"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { mustRefuse(t, tc.body, tc.want) })
	}
}

// Beside a committed identity, an identity key in the environment-named or explicit layer is
// refused naming the key, while every non-committed layer's other [tracker] keys keep loading.
func TestLoadTrackerIdentityRefusedOutsideCommittedLayer(t *testing.T) {
	bodies := map[string]string{
		"shape":           "[tracker]\nshape = \"local\"\n",
		"server_host":     "[tracker]\nserver_host = \"h\"\n",
		"server_port":     "tracker.server_port = 3306\n",
		"server_database": "tracker = {server_database = \"d\"}\n",
	}
	layers := map[string]func(t *testing.T, repo, body string) string{
		"home": func(t *testing.T, repo, body string) string {
			write(t, repo, LocalConfigRelPath, body)
			return ""
		},
		"env": func(t *testing.T, _, body string) string {
			path := filepath.Join(t.TempDir(), "env.toml")
			write(t, filepath.Dir(path), filepath.Base(path), body)
			t.Setenv(ConfigPathEnv, path)
			return ""
		},
		"explicit": func(t *testing.T, _, body string) string { return writeExplicit(t, body) },
	}
	for layerName, place := range layers {
		for key, body := range bodies {
			if layerName == "home" {
				// Judged as one identity against the committed one instead; see
				// TestTrackerIdentityCommittedWinsOverHomeLocal.
				continue
			}
			t.Run(layerName+"/"+key, func(t *testing.T) {
				repo := newRepo(t)
				write(t, repo, NeutralConfigRelPath, serverIdentity)
				explicit := place(t, repo, body)
				_, err := Load(repo, explicit)
				want := "tracker." + key + " may only be set in the committed " + NeutralConfigRelPath
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Fatalf("Load error = %v, want it to contain %q", err, want)
				}
				if !errors.Is(err, errs.ErrConfig) {
					t.Fatalf("refusal is not a config error: %v", err)
				}
			})
		}
		t.Run(layerName+"/interval still loads", func(t *testing.T) {
			repo := newRepo(t)
			write(t, repo, NeutralConfigRelPath, serverIdentity)
			explicit := place(t, repo, "[tracker]\ncommit_interval_seconds = 7\n")
			cfg, err := Load(repo, explicit)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.Tracker.CommitIntervalSeconds != 7 {
				t.Fatalf("CommitIntervalSeconds = %v, want 7", cfg.Tracker.CommitIntervalSeconds)
			}
			if got, ok := cfg.Tracker.Identity(); !ok || got != wantServerIdentity {
				t.Fatalf("Identity() = (%+v, %v), want the committed one", got, ok)
			}
		})
	}
}

// A layer is the committed policy only when it is the very file the loader opened: an alias of
// the policy may carry the identity, an unrelated multiply linked file may not.
func TestLoadTrackerIdentityPositiveIdentification(t *testing.T) {
	const local = "[tracker]\nshape = \"local\"\n"
	setup := func(t *testing.T) (repo, policy string) {
		repo = newRepo(t)
		write(t, repo, NeutralConfigRelPath, local)
		return repo, filepath.Join(repo, NeutralConfigRelPath)
	}
	for _, kind := range []string{"symlink", "hardlink"} {
		t.Run(kind+" to the policy as --config", func(t *testing.T) {
			repo, policy := setup(t)
			alias := filepath.Join(t.TempDir(), "alias.toml")
			var err error
			if kind == "symlink" {
				err = os.Symlink(policy, alias)
			} else {
				err = os.Link(policy, alias)
			}
			if err != nil {
				t.Fatalf("%s: %v", kind, err)
			}
			cfg, err := Load(repo, alias)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if got, ok := cfg.Tracker.Identity(); !ok || got.Shape != TrackerShapeLocal {
				t.Fatalf("Identity() = (%+v, %v), want local", got, ok)
			}
		})
	}
	for _, layer := range []string{"env", "explicit"} {
		t.Run("unrelated multiply linked file as "+layer, func(t *testing.T) {
			repo, _ := setup(t)
			dir := t.TempDir()
			unrelated := filepath.Join(dir, "unrelated.toml")
			write(t, dir, "unrelated.toml", "[tracker]\nshape = \"server\"\n")
			if err := os.Link(unrelated, filepath.Join(dir, "other-name.toml")); err != nil {
				t.Fatalf("link: %v", err)
			}
			explicit := ""
			if layer == "env" {
				t.Setenv(ConfigPathEnv, unrelated)
			} else {
				explicit = unrelated
			}
			_, err := Load(repo, explicit)
			if err == nil || !strings.Contains(err.Error(), "tracker.shape may only be set in the committed") {
				t.Fatalf("Load error = %v, want a refusal naming tracker.shape", err)
			}
			// Its other keys keep their existing classification: committed-class, so a
			// local-only key is still refused as one.
			write(t, dir, "unrelated.toml", "[usage]\nauth_key = \"k\"\n")
			_, err = Load(repo, explicit)
			if err == nil || !strings.Contains(err.Error(), "usage.auth_key may only be set in the local layer") {
				t.Fatalf("Load error = %v, want the existing usage.auth_key refusal", err)
			}
		})
	}
}

// ReadCommittedTracker reads the committed file alone and judges only [tracker].
// @spec-ref: openspec/specs/lotan/configuration/spec.md#The tracker identity is read from the committed file and the home-local layer alone
func TestReadCommittedTracker(t *testing.T) {
	cases := []struct {
		name    string
		body    string // "" with absent = no file
		absent  bool
		want    TrackerIdentity
		wantOK  bool
		wantErr []string
	}{
		{name: "missing file", absent: true},
		{name: "no identity", body: "[tracker]\ncommit_interval_seconds = 5\n"},
		{name: "server", body: serverIdentity, want: wantServerIdentity, wantOK: true},
		{name: "local", body: "[tracker]\nshape = \"local\"\n", want: TrackerIdentity{Shape: "local"}, wantOK: true},
		{name: "dotted", body: "tracker.shape = \"local\"\n", want: TrackerIdentity{Shape: "local"}, wantOK: true},
		{name: "inline", body: "tracker = {shape = \"local\"}\n", want: TrackerIdentity{Shape: "local"}, wantOK: true},
		{name: "invalid identity", body: "[tracker]\nshape = \"remote\"\n", wantErr: []string{"tracker.shape", NeutralConfigRelPath}},
		{name: "host without shape", body: "[tracker]\nserver_host = \"h\"\n", wantErr: []string{"tracker.server_host", NeutralConfigRelPath}},
		{name: "malformed toml", body: "[tracker\nshape = \"local\"\n", wantErr: []string{NeutralConfigRelPath}},
		{name: "port is a string", body: strings.Replace(serverIdentity, "3306", `"3306"`, 1), wantErr: []string{"server_port", NeutralConfigRelPath}},
		{name: "case variant of shape", body: "[tracker]\nShape = \"local\"\n", wantErr: []string{"tracker.Shape", NeutralConfigRelPath}},
		{name: "case variant of the section is not tracker", body: "[Tracker]\nshape = \"local\"\n"},
		{name: "invalid value in another table", body: serverIdentity + "\n[zellij]\nmax_panes = \"many\"\n", want: wantServerIdentity, wantOK: true},
		{name: "invalid top-level value", body: "poll_interval_seconds = -1\n[tracker]\nshape = \"local\"\n", want: TrackerIdentity{Shape: "local"}, wantOK: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t)
			if !tc.absent {
				write(t, repo, NeutralConfigRelPath, tc.body)
			}
			got, ok, err := ReadCommittedTracker(repo)
			if tc.wantErr != nil {
				if err == nil {
					t.Fatalf("ReadCommittedTracker succeeded with (%+v, %v), want an error", got, ok)
				}
				for _, want := range tc.wantErr {
					if !strings.Contains(err.Error(), want) {
						t.Fatalf("error = %q, want it to contain %q", err, want)
					}
				}
				if !errors.Is(err, errs.ErrConfig) {
					t.Fatalf("error is not a config error: %v", err)
				}
				if ok || got != (TrackerIdentity{}) {
					t.Fatalf("got (%+v, %v) beside an error", got, ok)
				}
				return
			}
			if err != nil || ok != tc.wantOK || got != tc.want {
				t.Fatalf("got (%+v, %v, %v), want (%+v, %v, nil)", got, ok, err, tc.want, tc.wantOK)
			}
		})
	}
}

// ReadCommittedTracker never reads the home-local layer, the environment-named file or any
// other layer, even when they carry a different (or invalid) identity.
// @spec-ref: openspec/specs/lotan/configuration/spec.md#The tracker identity is read from the committed file and the home-local layer alone
func TestReadCommittedTrackerIgnoresOtherLayers(t *testing.T) {
	repo := newRepo(t)
	write(t, repo, NeutralConfigRelPath, serverIdentity)
	write(t, repo, LocalConfigRelPath, "[tracker]\nshape = \"local\"\n")
	envPath := filepath.Join(t.TempDir(), "env.toml")
	write(t, filepath.Dir(envPath), filepath.Base(envPath), "[tracker]\nshape = \"remote\"\n")
	t.Setenv(ConfigPathEnv, envPath)
	got, ok, err := ReadCommittedTracker(repo)
	if err != nil || !ok || got != wantServerIdentity {
		t.Fatalf("got (%+v, %v, %v), want the committed server identity", got, ok, err)
	}

	// With no committed file the identity is ABSENT whatever the other layers say.
	bare := newRepo(t)
	write(t, bare, LocalConfigRelPath, "[tracker]\nshape = \"local\"\n")
	t.Setenv(ConfigPathEnv, envPath)
	got, ok, err = ReadCommittedTracker(bare)
	if err != nil || ok || !reflect.DeepEqual(got, TrackerIdentity{}) {
		t.Fatalf("got (%+v, %v, %v), want ABSENT", got, ok, err)
	}
}

// With no committed identity the home-local layer supplies it, for every worktree of the
// repository; Load and ReadTrackerIdentity agree. The environment-named and explicit layers still
// may not.
// @spec-ref: openspec/specs/lotan/configuration/spec.md#The tracker identity is read from the committed file and the home-local layer alone
func TestTrackerIdentityFromHomeLocalWhenNoneCommitted(t *testing.T) {
	for name, committed := range map[string]string{
		"no policy file":       "",
		"policy without shape": "[tracker]\ncommit_interval_seconds = 9\n",
	} {
		t.Run(name, func(t *testing.T) {
			isolateEnv(t)
			t.Setenv("HOME", privateTempHome(t))
			primary := newCommittedRepo(t)
			linked := filepath.Join(t.TempDir(), "linked")
			git(t, primary, "worktree", "add", "-q", linked, "-b", "side")
			writeHomeLayer(t, primary, serverIdentity)
			for _, root := range []string{primary, linked} {
				if committed != "" {
					write(t, root, NeutralConfigRelPath, committed)
				}
				cfg, err := Load(root, "")
				if err != nil {
					t.Fatalf("Load(%s): %v", root, err)
				}
				if got, ok := cfg.Tracker.Identity(); !ok || got != wantServerIdentity {
					t.Fatalf("Load(%s) Identity() = (%+v, %v), want the home-local one", root, got, ok)
				}
				got, ok, err := ReadTrackerIdentity(root)
				if err != nil || !ok || got != wantServerIdentity {
					t.Fatalf("ReadTrackerIdentity(%s) = (%+v, %v, %v), want the home-local one", root, got, ok, err)
				}
				if _, ok, _ := ReadCommittedTracker(root); ok {
					t.Fatalf("ReadCommittedTracker(%s) found a committed identity", root)
				}
			}
			_, err := Load(primary, writeExplicit(t, "[tracker]\nshape = \"local\"\n"))
			if err == nil || !strings.Contains(err.Error(), "tracker.shape may only be set in the committed") {
				t.Fatalf("explicit layer error = %v, want the refusal naming tracker.shape", err)
			}
		})
	}
}

// A committed identity wins: a home-local identity naming the same one loads, a contradicting,
// incomplete or invalid one is refused by Load and ReadTrackerIdentity alike, and a home-local
// identity never completes or replaces an invalid committed one.
// @spec-ref: openspec/specs/lotan/configuration/spec.md#The tracker identity is read from the committed file and the home-local layer alone
func TestTrackerIdentityCommittedWinsOverHomeLocal(t *testing.T) {
	const local = "[tracker]\nshape = \"local\"\n"
	cases := []struct {
		name, committed, home, want string
	}{
		{name: "same identity", committed: serverIdentity, home: serverIdentity},
		{name: "other shape", committed: serverIdentity, home: local, want: "contradicts"},
		{name: "other host", committed: serverIdentity, home: strings.Replace(serverIdentity, "localhost", "db.example.test", 1), want: "contradicts"},
		{name: "other database", committed: serverIdentity, home: strings.Replace(serverIdentity, `"t"`, `"u"`, 1), want: "contradicts"},
		{name: "partial home identity", committed: serverIdentity, home: "[tracker]\nserver_port = 3306\n", want: "tracker.server_port is set but tracker.shape is not"},
		{name: "partial home identity with nothing committed", home: "[tracker]\nshape = \"server\"\nserver_host = \"h\"\n", want: "tracker.server_port"},
		{name: "invalid committed identity", committed: "[tracker]\nshape = \"server\"\n", home: serverIdentity, want: "tracker.server_host"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repo := newRepo(t)
			if tc.committed != "" {
				write(t, repo, NeutralConfigRelPath, tc.committed)
			}
			write(t, repo, LocalConfigRelPath, tc.home)
			cfg, loadErr := Load(repo, "")
			got, ok, readErr := ReadTrackerIdentity(repo)
			if tc.want == "" {
				if loadErr != nil || readErr != nil {
					t.Fatalf("Load error %v, ReadTrackerIdentity error %v, want both to succeed", loadErr, readErr)
				}
				if id, idOK := cfg.Tracker.Identity(); !idOK || id != wantServerIdentity || !ok || got != wantServerIdentity {
					t.Fatalf("identity = (%+v, %v) / (%+v, %v), want the committed one", id, idOK, got, ok)
				}
				return
			}
			for which, err := range map[string]error{"Load": loadErr, "ReadTrackerIdentity": readErr} {
				if err == nil || !strings.Contains(err.Error(), tc.want) || !errors.Is(err, errs.ErrConfig) {
					t.Fatalf("%s error = %v, want a config error containing %q", which, err, tc.want)
				}
			}
		})
	}
}
