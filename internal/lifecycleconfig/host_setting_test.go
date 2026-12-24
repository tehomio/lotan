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
