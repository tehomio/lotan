package config

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestUpdateChannelSetByLocalEnvAndExplicitLayers(t *testing.T) {
	const body = "[update]\nchannel = \"nightly\"\n"
	isolateEnv(t)

	cfg, _, err := loadLayer(t, LocalConfigRelPath, body)
	if err != nil || cfg.Update.Channel != UpdateChannelNightly {
		t.Fatalf("local layer: channel %q, err %v", cfg.Update.Channel, err)
	}

	repo := newRepo(t)
	envPath := filepath.Join(t.TempDir(), "env.toml")
	write(t, filepath.Dir(envPath), filepath.Base(envPath), body)
	t.Setenv(ConfigPathEnv, envPath)
	cfg, err = Load(repo, "")
	if err != nil || cfg.Update.Channel != UpdateChannelNightly {
		t.Fatalf("env layer: channel %q, err %v", cfg.Update.Channel, err)
	}
	t.Setenv(ConfigPathEnv, "")

	explicit := filepath.Join(t.TempDir(), "explicit.toml")
	write(t, filepath.Dir(explicit), filepath.Base(explicit), body)
	cfg, err = Load(newRepo(t), explicit)
	if err != nil || cfg.Update.Channel != UpdateChannelNightly {
		t.Fatalf("explicit layer: channel %q, err %v", cfg.Update.Channel, err)
	}
}

func TestCommittedUpdateChannelRefusedInEveryForm(t *testing.T) {
	isolateEnv(t)
	for _, body := range []string{
		"[update]\nchannel=\"nightly\"\n",
		"update.channel = \"nightly\"\n",
		"update = {channel = \"nightly\"}\n",
		"[update]\nchannel = 1\n",
	} {
		_, path, err := loadLayer(t, NeutralConfigRelPath, body)
		requireRefusalNaming(t, body, err, path, "update.channel", LocalLayerName, NeutralConfigRelPath)
	}
}

func TestCommittedEmptyUpdateTableLoads(t *testing.T) {
	isolateEnv(t)
	cfg, _, err := loadLayer(t, NeutralConfigRelPath, "[update]\n")
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	if cfg.Update.Channel != UpdateChannelStable {
		t.Fatalf("channel = %q, want stable", cfg.Update.Channel)
	}
}

func TestUpdateChannelInvalidValuesRefused(t *testing.T) {
	isolateEnv(t)
	for _, v := range []string{"Nightly", "", "beta"} {
		body := "[update]\nchannel = \"" + v + "\"\n"
		_, _, err := loadLayer(t, LocalConfigRelPath, body)
		requireRefusalNaming(t, body, err, `update.channel must be "stable" or "nightly", got "`+v+`"`)
	}
	body := "[update]\nchannel = 1\n"
	_, path, err := loadLayer(t, LocalConfigRelPath, body)
	requireRefusalNaming(t, body, err, path, "update.channel")
}

func TestUpdateSoakAndRollbackRetentionDefaultsAndBounds(t *testing.T) {
	isolateEnv(t)
	cfg, _, err := loadLayer(t, LocalConfigRelPath, "[update]\nsoak_seconds = 600\nrollback_keep_snapshots = 5\n")
	if err != nil || cfg.Update.SoakSeconds != 600 || cfg.Update.RollbackKeepSnapshots != 5 {
		t.Fatalf("local layer: %+v, %v", cfg.Update, err)
	}
	if def := mustLoad(t, "").Update; def.SoakSeconds != 0 || def.RollbackKeepSnapshots != 3 {
		t.Fatalf("defaults = %+v", def)
	}
	for _, tc := range []struct{ body, key string }{
		{"soak_seconds = -1", "update.soak_seconds"},
		{"soak_seconds = 1801", "update.soak_seconds"},
		{"rollback_keep_snapshots = 0", "update.rollback_keep_snapshots"},
		{"rollback_keep_snapshots = 11", "update.rollback_keep_snapshots"},
	} {
		body := "[update]\n" + tc.body + "\n"
		_, _, err := loadLayer(t, LocalConfigRelPath, body)
		requireRefusalNaming(t, body, err, tc.key)
	}
}

func TestCommittedUpdateSoakAndRetentionAreRefused(t *testing.T) {
	isolateEnv(t)
	for key, body := range map[string]string{
		"update.soak_seconds":            "[update]\nsoak_seconds = 60\n",
		"update.rollback_keep_snapshots": "update.rollback_keep_snapshots = 2\n",
	} {
		_, path, err := loadLayer(t, NeutralConfigRelPath, body)
		requireRefusalNaming(t, body, err, path, key, LocalLayerName)
	}
}

func TestUpdateFollowDefaultsOffAndAcceptsOnlyHub(t *testing.T) {
	isolateEnv(t)
	if def := mustLoad(t, "").Update; def.Follow != "" {
		t.Fatalf("default follow = %q, want off", def.Follow)
	}
	cfg, _, err := loadLayer(t, LocalConfigRelPath, "[update]\nfollow = \"hub\"\n")
	if err != nil || cfg.Update.Follow != UpdateFollowHub {
		t.Fatalf("follow = hub: %+v, %v", cfg.Update, err)
	}
	if cfg, _, err = loadLayer(t, LocalConfigRelPath, "[update]\nfollow = \"\"\n"); err != nil || cfg.Update.Follow != "" {
		t.Fatalf("follow = \"\": %+v, %v", cfg.Update, err)
	}
	for _, v := range []string{"Hub", "github", "none"} {
		body := "[update]\nfollow = \"" + v + "\"\n"
		_, _, err := loadLayer(t, LocalConfigRelPath, body)
		requireRefusalNaming(t, body, err, `update.follow must be "hub" or empty, got "`+v+`"`)
	}
}

// @spec-ref: openspec/specs/lotan/configuration/core-and-layers/spec.md#Local-only choice to follow the hub's version
func TestUpdateFollowHubWithAutoUpdateRefusedNamingBothKeys(t *testing.T) {
	isolateEnv(t)
	body := "[update]\nfollow = \"hub\"\nauto_update = true\n"
	_, _, err := loadLayer(t, LocalConfigRelPath, body)
	requireRefusalNaming(t, body, err, "update.follow", "update.auto_update")
}

func TestCommittedUpdateFollowRefused(t *testing.T) {
	isolateEnv(t)
	body := "[update]\nfollow = \"hub\"\n"
	_, path, err := loadLayer(t, NeutralConfigRelPath, body)
	requireRefusalNaming(t, body, err, path, "update.follow", LocalLayerName)
}

// The supervisor reads [update] from the user-global file alone: follow is
// honoured, and both update sources together are refused.
func TestLoadUpdateFromUserGlobalFile(t *testing.T) {
	up, err := LoadUpdate(writeServerConfig(t, "[update]\nfollow = \"hub\"\n"))
	if err != nil || up.Follow != UpdateFollowHub {
		t.Fatalf("follow = %q, err = %v", up.Follow, err)
	}
	_, err = LoadUpdate(writeServerConfig(t, "[update]\nfollow = \"hub\"\nauto_update = true\n"))
	if err == nil || !strings.Contains(err.Error(), "auto_update") || !strings.Contains(err.Error(), "follow") {
		t.Fatalf("err = %v, want both keys named", err)
	}
}
