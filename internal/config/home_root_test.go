package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The private home root is ~/.lotan only: a symlink there is refused rather than
// followed, and the pre-Lotan ~/.shachar tree is never read as a fallback.
//
// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Private home root is `~/.lotan/`
func TestPrivateHomeRootIsNeverASymlinkAndNeverFallsBackToShachar(t *testing.T) {
	t.Run("a symlinked ~/.lotan is refused and never followed", func(t *testing.T) {
		repo := newCommittedRepo(t)
		home := os.Getenv("HOME")
		real := filepath.Join(t.TempDir(), "real-lotan")
		if err := os.Mkdir(real, 0o700); err != nil {
			t.Fatal(err)
		}
		writeFileMode(t, filepath.Join(real, "config.toml"), "poll_interval_seconds = 41\n", 0o600)
		if err := os.Symlink(real, filepath.Join(home, ".lotan")); err != nil {
			t.Fatal(err)
		}
		_, err := Load(repo, "")
		requireConfigError(t, err)
		if !strings.Contains(err.Error(), filepath.Join(home, ".lotan")) {
			t.Errorf("the refusal does not name the unsafe private path: %v", err)
		}
	})

	t.Run("~/.shachar is never consulted when ~/.lotan is absent", func(t *testing.T) {
		repo := newCommittedRepo(t)
		home := os.Getenv("HOME")
		legacy := filepath.Join(home, ".shachar")
		if err := os.MkdirAll(legacy, 0o700); err != nil {
			t.Fatal(err)
		}
		writeFileMode(t, filepath.Join(legacy, "config.toml"), "poll_interval_seconds = 41\n", 0o600)
		cfg, err := Load(repo, "")
		if err != nil {
			t.Fatalf("Load: %v", err)
		}
		if cfg.PollIntervalSeconds == 41 {
			t.Errorf("poll_interval_seconds = 41: ~/.shachar/config.toml was read")
		}
		if _, err := os.Lstat(filepath.Join(home, ".lotan")); !os.IsNotExist(err) {
			t.Errorf("Load created or migrated ~/.lotan (err = %v)", err)
		}
	})
}
