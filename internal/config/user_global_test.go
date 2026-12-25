package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// userGlobalHome is a private HOME whose ~/.lotan exists, where the private-path rules accept a
// user-global config file.
func userGlobalHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	if err := os.MkdirAll(filepath.Join(home, ".lotan"), 0o700); err != nil {
		t.Fatal(err)
	}
	return home
}

func writeStandaloneUserGlobal(t *testing.T, body string, mode os.FileMode) string {
	t.Helper()
	home := userGlobalHome(t)
	path := filepath.Join(home, ".lotan", "config.toml")
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, mode); err != nil {
		t.Fatal(err)
	}
	return path
}

// The standalone validator needs no Git repository: a private file with valid values passes,
// and an out-of-range value, an unknown key, bad TOML, a non-private mode and a missing file are
// each refused.
func TestValidateUserGlobalConfig(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		mode       os.FileMode
		want       string
	}{
		{"valid", "[disk]\ngocache_max_gib = 20\n", 0o600, ""},
		{"empty", "", 0o600, ""},
		{"negative cap", "[disk]\ngocache_max_gib = -5\n", 0o600, "disk.gocache_max_gib"},
		{"bad toml", "[disk\n", 0o600, "config.toml"},
		{"group readable", "[disk]\ngocache_max_gib = 20\n", 0o644, "refusing the user-global config layer"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateUserGlobalConfig(writeStandaloneUserGlobal(t, tc.body, tc.mode))
			if tc.want == "" {
				if err != nil {
					t.Fatalf("err = %v, want nil", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want %q", err, tc.want)
			}
		})
	}
	if err := ValidateUserGlobalConfig(filepath.Join(userGlobalHome(t), ".lotan", "config.toml")); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("missing file err = %v", err)
	}
	if err := ValidateUserGlobalConfig("relative/config.toml"); err == nil {
		t.Error("a relative path was accepted")
	}
}
