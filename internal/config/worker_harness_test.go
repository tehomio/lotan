package config

import (
	"strings"
	"testing"
)

func TestWorkerHarnessConfig(t *testing.T) {
	const agy = "[worker]\nharness = 'agy'\n"
	for _, tc := range []struct {
		name, policy, local, want, refusal string
	}{
		{name: "default", want: WorkerHarnessPi},
		{name: "agy local opt-in is first-class", local: agy, want: WorkerHarnessAgy},
		{name: "committed opt-in refused", policy: agy, refusal: "[worker] harness is local-only"},
		{name: "unknown harness refused", local: "[worker]\nharness = 'bogus'\n", refusal: "[worker] harness must be"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnv(t)
			root, explicit := writeLayers(t, tc.policy, tc.local, "")
			cfg, err := Load(root, explicit)
			if tc.refusal != "" {
				if err == nil || !strings.Contains(err.Error(), tc.refusal) {
					t.Errorf("Load: got %v, want refusal naming %q", err, tc.refusal)
				}
				return
			}
			if err != nil || cfg.Worker.Harness != tc.want {
				t.Errorf("Load: harness=%q err=%v; want %q", cfg.Worker.Harness, err, tc.want)
			}
		})
	}
}

func TestAntigravityFamilyOverrideRejectsNonNativeFamily(t *testing.T) {
	isolateEnv(t)
	root, explicit := writeLayers(t, "", "[worker]\nharness = 'agy'\n[antigravity]\ndefault_family = 'claude'\n", "")
	cfg, err := Load(root, explicit)
	if err != nil || cfg.Antigravity.DefaultFamily != "claude" {
		t.Fatalf("family = %q, %v", cfg.Antigravity.DefaultFamily, err)
	}
	root, explicit = writeLayers(t, "", "[antigravity]\ndefault_family = 'openai-codex'\n", "")
	if _, err := Load(root, explicit); err == nil || !strings.Contains(err.Error(), "default_family must be gemini or claude") {
		t.Fatalf("non-native family was not refused: %v", err)
	}
}

func TestAntigravityPublishMixedCacheLayering(t *testing.T) {
	isolateEnv(t)
	root, explicit := writeLayers(t, "", "", "")
	cfg, err := Load(root, explicit)
	if err != nil || !cfg.Antigravity.PublishMixedCache {
		t.Fatalf("default Load: publish_mixed_cache=%v err=%v, want true", cfg.Antigravity.PublishMixedCache, err)
	}

	root, explicit = writeLayers(t, "", "[antigravity]\npublish_mixed_cache = false\n", "")
	cfg, err = Load(root, explicit)
	if err != nil || cfg.Antigravity.PublishMixedCache {
		t.Fatalf("local opt-out Load: publish_mixed_cache=%v err=%v, want false", cfg.Antigravity.PublishMixedCache, err)
	}

	root, explicit = writeLayers(t, "[antigravity]\npublish_mixed_cache = false\n", "", "")
	if _, err := Load(root, explicit); err == nil || !strings.Contains(err.Error(), "antigravity.publish_mixed_cache may only be set in a local layer") {
		t.Fatalf("committed publish_mixed_cache was not refused: %v", err)
	}
}
