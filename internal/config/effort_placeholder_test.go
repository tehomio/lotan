package config

import (
	"slices"
	"testing"
)

// TestEffortPlaceholderCommandLoadsVerbatim pins that a [worker] command
// naming {effort} loads without any placeholder refusal and keeps every
// element exactly as written, with and without {model} beside it. Config
// performs no placeholder validation: {effort} is resolved at spawn time.
//
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Research command key
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Worker command model placeholder
// @spec-ref: openspec/specs/lotan/configuration/tiers-and-usage/spec.md#Worker command effort placeholder
func TestEffortPlaceholderCommandLoadsVerbatim(t *testing.T) {
	for _, tc := range []struct {
		name string
		argv []string
	}{
		{"effort only", []string{"agent", "--thinking", "{effort}"}},
		{"model and effort", []string{"agent", "--model", "{model}", "--thinking", "{effort}"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateEnv(t)
			body := "[worker]\ncommand = [" + quoteArgv(tc.argv) + "]\nresearch_command = [" + quoteArgv(tc.argv) + "]\n"
			root, _ := writeLayers(t, "", body, "")
			cfg, err := Load(root, "")
			if err != nil {
				t.Fatalf("Load(%q): %v", body, err)
			}
			if !slices.Equal(cfg.Worker.Command, tc.argv) {
				t.Fatalf("Worker.Command = %q, want %q verbatim", cfg.Worker.Command, tc.argv)
			}
			if !slices.Equal(cfg.Worker.ResearchCommand, tc.argv) {
				t.Fatalf("Worker.ResearchCommand = %q, want %q verbatim", cfg.Worker.ResearchCommand, tc.argv)
			}
		})
	}
}

// quoteArgv renders argv as a TOML array body with double-quoted strings.
func quoteArgv(argv []string) string {
	out := ""
	for i, a := range argv {
		if i > 0 {
			out += ", "
		}
		out += "\"" + a + "\""
	}
	return out
}
