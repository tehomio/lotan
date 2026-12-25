package lifecycleconfig

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A hub host setting lands in the home-local layer, wins resolution, keeps the
// file's other keys and its 0600 mode, and is removed again without touching
// them.
func TestHostSettingWriteAndRemoveKeepOtherKeys(t *testing.T) {
	opts := layeredFixture(t, "", "", "[review]\nrounds = 4\n")
	file := filepath.Join(opts.RepoHomeDir, "lifecycle.toml")

	if err := WriteHostSetting(opts.RepoHomeDir, "acceptance.mode", AcceptanceModeOff); err != nil {
		t.Fatalf("write: %v", err)
	}
	info, err := os.Stat(file)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, err = %v", info.Mode().Perm(), err)
	}
	eff, err := ResolveLayered(opts)
	if err != nil {
		t.Fatalf("resolve: %v", err)
	}
	if eff.Acceptance.Mode.Value != AcceptanceModeOff || eff.Acceptance.Mode.Source != HomeLocal {
		t.Errorf("acceptance.mode = %+v, want off from the home-local layer", eff.Acceptance.Mode)
	}
	if eff.Review.Rounds.Value != 4 {
		t.Errorf("review.rounds = %+v, want the kept 4", eff.Review.Rounds)
	}

	if err := RemoveHostSetting(opts.RepoHomeDir, "acceptance.mode"); err != nil {
		t.Fatalf("remove: %v", err)
	}
	data, _ := os.ReadFile(file)
	if strings.Contains(string(data), "acceptance") || !strings.Contains(string(data), "rounds = 4") {
		t.Errorf("after remove:\n%s", data)
	}
	if err := RemoveHostSetting(opts.RepoHomeDir, "acceptance.mode"); err != nil {
		t.Errorf("removing an absent setting: %v", err)
	}
}

// A key off the compiled list, or a value its rule refuses, changes nothing.
func TestHostSettingRefusesUnlistedKeyAndBadValue(t *testing.T) {
	_, repoHomeDir := privateHome(t)
	for _, tc := range []struct{ key, value, want string }{
		{"release.command", "rm -rf /", "not on the list"},
		{"acceptance.mode", "sometimes", "not an allowed value"},
	} {
		err := WriteHostSetting(repoHomeDir, tc.key, tc.value)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("WriteHostSetting(%q, %q) = %v, want %q", tc.key, tc.value, err, tc.want)
		}
	}
	if _, err := os.Stat(filepath.Join(repoHomeDir, "lifecycle.toml")); !os.IsNotExist(err) {
		t.Errorf("a refused setting wrote the file: %v", err)
	}
}

// fakeHostConfigValidator stands in for config.ValidateUserGlobalConfig, which this package
// cannot import; it records what it was asked to check and returns err.
type fakeHostConfigValidator struct {
	err   error
	seen  []string
	paths []string
}

func (v *fakeHostConfigValidator) validate(path string) error {
	data, _ := os.ReadFile(path)
	v.seen = append(v.seen, string(data))
	v.paths = append(v.paths, path)
	return v.err
}

// A host-config tuning key lands in ~/.lotan/config.toml with mode 0600, keeps the file's other
// tables and comments, is validated before it replaces the file, and is removed again cleanly.
func TestHostConfigSettingWritesAtomicallyKeepingTheRest(t *testing.T) {
	root, _ := privateHome(t)
	file := filepath.Join(root, "config.toml")
	original := "# my tuning\n[disk]\n# cap in GiB\ngocache_max_gib = 10.0 # default\nnpm_cache_max_gib = 3\n\n[update]\nchannel = \"stable\"\n"
	if err := os.WriteFile(file, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	v := &fakeHostConfigValidator{}

	if err := WriteHostConfigSetting(root, "disk.gocache_max_gib", "20", v.validate); err != nil {
		t.Fatalf("write: %v", err)
	}
	got, _ := os.ReadFile(file)
	for _, want := range []string{"# my tuning", "# cap in GiB", "gocache_max_gib = 20 # default", "npm_cache_max_gib = 3", `channel = "stable"`} {
		if !strings.Contains(string(got), want) {
			t.Errorf("config.toml lacks %q:\n%s", want, got)
		}
	}
	if info, err := os.Stat(file); err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("mode = %v, %v, want 0600", info.Mode().Perm(), err)
	}
	if len(v.seen) != 1 || !strings.Contains(v.seen[0], "gocache_max_gib = 20") || v.paths[0] == file {
		t.Errorf("the candidate was not validated before it replaced the file: %v %v", v.seen, v.paths)
	}
	if left, _ := filepath.Glob(filepath.Join(root, ".config.toml.*")); len(left) != 0 {
		t.Errorf("staging files left behind: %v", left)
	}
	if err := WriteHostConfigSetting(root, "disk.gocache_max_gib", "20", v.validate); err != nil || len(v.seen) != 1 {
		t.Errorf("rewriting the same value = %v with %d validations, want a no-op", err, len(v.seen))
	}

	if err := RemoveHostConfigSetting(root, "disk.gocache_max_gib", v.validate); err != nil {
		t.Fatalf("remove: %v", err)
	}
	got, _ = os.ReadFile(file)
	if strings.Contains(string(got), "gocache_max_gib") || !strings.Contains(string(got), "npm_cache_max_gib = 3") {
		t.Errorf("after remove:\n%s", got)
	}
}

// With no config.toml the setting creates it 0600 with just its table.
func TestHostConfigSettingCreatesAbsentFile(t *testing.T) {
	root, _ := privateHome(t)
	v := &fakeHostConfigValidator{}
	if err := WriteHostConfigSetting(root, "disk.gocache_max_gib", "0.5", v.validate); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(root, "config.toml")
	got, _ := os.ReadFile(file)
	info, err := os.Stat(file)
	if string(got) != "[disk]\ngocache_max_gib = 0.5\n" || err != nil || info.Mode().Perm() != 0o600 {
		t.Errorf("config.toml = %q, %v", got, err)
	}
}

// A candidate the validator refuses never replaces the file.
func TestHostConfigSettingLeavesFileUntouchedWhenValidationFails(t *testing.T) {
	root, _ := privateHome(t)
	file := filepath.Join(root, "config.toml")
	original := "[disk]\nnpm_cache_max_gib = 3\n"
	if err := os.WriteFile(file, []byte(original), 0o600); err != nil {
		t.Fatal(err)
	}
	v := &fakeHostConfigValidator{err: os.ErrInvalid}
	if err := WriteHostConfigSetting(root, "disk.gocache_max_gib", "20", v.validate); err == nil {
		t.Fatal("a refused candidate was written")
	}
	if got, _ := os.ReadFile(file); string(got) != original {
		t.Errorf("config.toml changed:\n%s", got)
	}
	if left, _ := filepath.Glob(filepath.Join(root, ".config.toml.*")); len(left) != 0 {
		t.Errorf("staging files left behind: %v", left)
	}
}

// Out-of-range values, unknown keys and keys under credential, command, environment or sandbox
// tables are refused, and nothing is written.
func TestHostConfigSettingRefusesBadValueUnknownAndSecretKeys(t *testing.T) {
	root, _ := privateHome(t)
	v := &fakeHostConfigValidator{}
	for _, tc := range []struct{ key, value, want string }{
		{"disk.gocache_max_gib", "-5", "outside the allowed range"},
		{"disk.gocache_max_gib", "0.1", "outside the allowed range"},
		{"disk.gocache_max_gib", "500.5", "outside the allowed range"},
		{"disk.gocache_max_gib", "NaN", "not a finite number"},
		{"disk.gocache_max_gib", "Inf", "not a finite number"},
		{"disk.gocache_max_gib", "lots", "not a finite number"},
		{"disk.uv_cache_max_gib", "5", "not on the list"},
		{"vault.token_file", "/tmp/x", "may never set"},
		{"server.token", "x", "may never set"},
		{"forge.token", "x", "may never set"},
		{"worker.command", "rm -rf /", "may never set"},
		{"worker.env.SECRET", "x", "may never set"},
		{"supervisor.alerts.webhook", "x", "may never set"},
		{"sandbox.mode", "off", "may never set"},
	} {
		for name, err := range map[string]error{
			"check": CheckHostSetting(tc.key, tc.value),
			"write": WriteHostConfigSetting(root, tc.key, tc.value, v.validate),
		} {
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s(%q, %q) = %v, want %q", name, tc.key, tc.value, err, tc.want)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(root, "config.toml")); !os.IsNotExist(err) || len(v.seen) != 0 {
		t.Errorf("a refused setting touched config.toml (%v) or reached validation (%v)", err, v.seen)
	}
	if err := WriteHostSetting(root, "disk.gocache_max_gib", "20"); err == nil {
		t.Error("a host-config key was accepted into lifecycle.toml")
	}
	if err := CheckHostSetting("disk.gocache_max_gib", "20"); err != nil {
		t.Errorf("CheckHostSetting rejects the allowlisted key: %v", err)
	}
}
