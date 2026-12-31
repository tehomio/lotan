package harness_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/harness"
)

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Multi-harness worker execution
// @spec-drift-reviewed: lotan-3ou1
func TestSelect(t *testing.T) {
	profiles := map[string]config.WorkerProfile{
		"agy": {Command: config.StringList{"agy", "acp"}},
		"pi":  {Command: config.StringList{"pi", "--print"}},
	}
	multi := config.Worker{Harness: "agy", Harnesses: []string{"agy", "pi"}, Profiles: profiles}
	for _, tc := range []struct {
		name     string
		w        config.Worker
		provider string
		required []string
		want     string
		wantCmd  config.StringList
	}{
		{"agy provider selects agy", multi, "agy-gemini", nil, "agy", profiles["agy"].Command},
		{"empty provider matches first harness", multi, "", nil, "agy", profiles["agy"].Command},
		{"anthropic selects pi", multi, "anthropic", nil, "pi", profiles["pi"].Command},
		{"required claude wins over earlier pi", config.Worker{Harnesses: []string{"pi", "claude"}}, "anthropic", []string{"Claude"}, "claude", nil},
		{"scalar harness uses top-level commands", config.Worker{Harness: "claude", Command: config.StringList{"claude", "-p"}}, "anthropic", nil, "claude", config.StringList{"claude", "-p"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := harness.Select(tc.w, tc.provider, tc.required)
			if err != nil {
				t.Fatal(err)
			}
			if got.Harness != tc.want || got.Adapter == nil || string(got.Adapter.Kind()) != tc.want {
				t.Errorf("selected %q (adapter %v), want %q", got.Harness, got.Adapter, tc.want)
			}
			if !slices.Equal(got.Commands.Command, tc.wantCmd) {
				t.Errorf("command = %v, want %v", got.Commands.Command, tc.wantCmd)
			}
		})
	}

	for _, tc := range []struct {
		name     string
		w        config.Worker
		provider string
		required []string
	}{
		{"agy provider without agy", config.Worker{Harnesses: []string{"pi"}}, "agy-gemini", nil},
		{"required harness not listed", multi, "anthropic", []string{"codex"}},
		{"provider and required harness conflict", multi, "agy-gemini", []string{"pi"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := harness.Select(tc.w, tc.provider, tc.required)
			if err == nil || !strings.Contains(err.Error(), tc.provider) || !strings.Contains(err.Error(), fmt.Sprint(tc.w.Harnesses)) {
				t.Errorf("err = %v, want one naming provider %q and configured harnesses %v", err, tc.provider, tc.w.Harnesses)
			}
		})
	}
}
