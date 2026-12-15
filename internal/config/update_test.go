package config

import (
	"path/filepath"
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
	t.Setenv(LegacyConfigPathEnv, "")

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
