package supervisorrun

import (
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

func TestHarnessEnvKeepsSupervisorTokenFileAndDropsAdminSecrets(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		config.SupervisorTokenFileEnv + "=/home/u/.lotan/sup.token",
		"LOTAN_HUB_ADMIN_TOKEN_FILE=/home/u/.lotan/admin.token",
		"LOTAN_HUB_TOKEN=hub-secret-value-1234",
		"LOTAN_SERVER_TOKEN_FILE=/home/u/.lotan/server.token",
		"VAULT_TOKEN=vault-secret-value-1234",
		EnvSupervisorRuntime + "=0",
	}

	env, secrets := harnessEnv(base, "", 0, 0)

	if !slices.Contains(env, config.SupervisorTokenFileEnv+"=/home/u/.lotan/sup.token") {
		t.Fatalf("harnessEnv dropped %s; got env=%v", config.SupervisorTokenFileEnv, env)
	}
	if !slices.Contains(env, EnvSupervisorRuntime+"=1") {
		t.Fatalf("harnessEnv did not set %s=1; got env=%v", EnvSupervisorRuntime, env)
	}
	for _, kv := range env {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "LOTAN_HUB_ADMIN_TOKEN_FILE", "LOTAN_HUB_TOKEN", "LOTAN_SERVER_TOKEN_FILE", "VAULT_TOKEN":
			t.Fatalf("harnessEnv leaked credential env %q", name)
		}
	}
	if !slices.Contains(secrets, "hub-secret-value-1234") || !slices.Contains(secrets, "vault-secret-value-1234") {
		t.Fatalf("expected dropped secrets to be returned for stderr redaction; got %v", secrets)
	}
	if slices.Contains(secrets, "/home/u/.lotan/sup.token") {
		t.Fatalf("kept %s path must not be treated as a dropped secret", config.SupervisorTokenFileEnv)
	}
}
