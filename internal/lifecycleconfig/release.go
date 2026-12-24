package lifecycleconfig

import (
	"fmt"
	"slices"
)

var (
	releaseModeTokens    = []string{"none", "release-please", "workflow", "command"}
	releasePRMergeTokens = []string{"auto", "human"}
)

// resolveRelease layers the built-in defaults, the present declaration layers
// (Core -> Global -> Repo -> HomeLocal), and the release:<token> labels. A
// mode label narrows the mode within the effective allowed set; a merge-policy
// label only overrides release_pr_merge.
func resolveRelease(layers []layer, labels map[string]string) (Release, error) {
	mode := Point[string]{"none", Core}
	allowed := slices.Clone(releaseModeTokens)
	merge := Point[string]{"auto", Core}
	timeout := Point[int]{defaultReleaseTimeout, Core}
	name := Point[string]{"", Core}
	workflows := Point[[]string]{nil, Core}
	command := Point[*string]{nil, Core}

	for _, l := range layers {
		t := l.table.child("release")
		if v, ok := t["mode"]; ok {
			mode = Point[string]{text(v), l.source}
		}
		if v, ok := t["allowed"]; ok {
			allowed = texts(v)
		}
		if !slices.Contains(allowed, mode.Value) {
			return Release{}, fmt.Errorf("%s: release.allowed must contain the effective mode", l.file)
		}
		if v, ok := t["release_pr_merge"]; ok {
			merge = Point[string]{text(v), l.source}
		}
		if v, ok := t["timeout_minutes"]; ok {
			timeout = Point[int]{integer(v), l.source}
		}
		if v, ok := t["workflow_name"]; ok {
			name = Point[string]{text(v), l.source}
		}
		if v, ok := t["workflows"]; ok {
			workflows = Point[[]string]{texts(v), l.source}
		}
		if v, ok := t["command"]; ok {
			c := text(v)
			command = Point[*string]{&c, l.source}
		}
	}

	if token, ok := labels["release"]; ok {
		if !slices.Contains(allowed, token) {
			return Release{}, fmt.Errorf("release label %q is not allowed", token)
		}
		mode = Point[string]{token, Label}
	}
	if token, ok := labels[releaseMergeLabel]; ok {
		merge = Point[string]{token, Label}
	}

	if name.Value == "" && mode.Value == "release-please" {
		name.Value = defaultReleaseWorkflow
	}
	switch {
	case mode.Value == "workflow" && len(workflows.Value) == 0:
		return Release{}, fmt.Errorf("release.workflows is required when release mode is workflow")
	case mode.Value == "command" && (command.Value == nil || *command.Value == ""):
		return Release{}, fmt.Errorf("release.command is required when release mode is command")
	case mode.Value == "command" && command.Source != Global && command.Source != HomeLocal:
		// Defense in depth behind the layer refusals: only the user's own
		// files may name a command the host runs.
		return Release{}, fmt.Errorf("release.command must come from ~/.lotan/overlay/lifecycle.toml or ~/.lotan/overlay/repos/<key>/lifecycle.toml, not the %s layer", command.Source)
	}
	return Release{
		Choice:         Choice{mode, allowed},
		ReleasePRMerge: merge,
		WorkflowName:   name,
		Workflows:      workflows,
		Command:        command,
		TimeoutMinutes: timeout,
		Pipeline:       resolveReleasePipeline(layers),
	}, nil
}
