package usage

import (
	"path/filepath"
	"reflect"
	"testing"
)

func TestDiscoverProvider(t *testing.T) {
	cases := []struct {
		name, store, key string
		accounts         []string
		present          bool
	}{
		{"anthropic both", `{"anthropic":{},"anthropic-account-2":{},"openai-codex":{}}`, "anthropic", []string{"anthropic", "anthropic-account-2"}, true},
		{"codex both", `{"anthropic":{},"anthropic-account-2":{},"openai-codex":{}}`, "openai-codex", []string{"openai-codex"}, true},
		{"codex absent", `{"anthropic":{}}`, "openai-codex", []string{"openai-codex"}, false},
		{"codex slot only", `{"openai-codex-account-1":{}}`, "openai-codex", []string{"openai-codex", "openai-codex-account-1"}, true},
		{"leading zero", `{"anthropic-account-02":{}}`, "anthropic", []string{"anthropic"}, false},
		{"base not special", `{"openai-codex":{}}`, "anthropic", []string{"anthropic"}, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := writeStore(t, "auth.json", c.store, 0o600)
			acc, present, ok := DiscoverProvider(p, c.key)
			if !ok || present != c.present || !reflect.DeepEqual(acc, c.accounts) {
				t.Fatalf("got %v %v %v", acc, present, ok)
			}
		})
	}
}

func TestDiscoverProviderNotOK(t *testing.T) {
	for name, p := range map[string]string{
		"unreadable":    filepath.Join(t.TempDir(), "missing.json"),
		"not an object": writeStore(t, "auth.json", `[1]`, 0o600),
	} {
		acc, present, ok := DiscoverProvider(p, "anthropic")
		if ok || present || acc != nil {
			t.Fatalf("%s: got %v %v %v", name, acc, present, ok)
		}
	}
}
