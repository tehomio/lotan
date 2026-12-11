package lifecycleconfig

import (
	"fmt"
	"slices"
)

var (
	releaseModeTokens    = []string{"none", "release-please", "workflow", "command"}
	releasePRMergeTokens = []string{"auto", "human"}
)

// resolveRelease layers the built-in defaults, the optional core and
// repository [release] tables, and the release:<token> labels. Either table
// may be nil. A mode label narrows the mode within the effective allowed set;
// a merge-policy label only overrides release_pr_merge.
func resolveRelease(core, repo table, labels map[string]string) (Release, error) {
	base, override := core.child("release"), repo.child("release")

	mode := Point[string]{"none", Core}
	allowed := slices.Clone(releaseModeTokens)
	merge := Point[string]{"auto", Core}
	timeout := Point[int]{defaultReleaseTimeout, Core}
	name := Point[string]{"", Core}
	workflows := Point[[]string]{nil, Core}
	command := Point[*string]{nil, Core}

	for _, layer := range []struct {
		t      table
		source Source
		file   string
	}{{base, Core, coreFile}, {override, Repo, repoFile}} {
		if v, ok := layer.t["mode"]; ok {
			mode = Point[string]{text(v), layer.source}
		}
		if v, ok := layer.t["allowed"]; ok {
			allowed = texts(v)
		}
		if !slices.Contains(allowed, mode.Value) {
			return Release{}, fmt.Errorf("%s: release.allowed must contain the effective mode", layer.file)
		}
		if v, ok := layer.t["release_pr_merge"]; ok {
			merge = Point[string]{text(v), layer.source}
		}
		if v, ok := layer.t["timeout_minutes"]; ok {
			timeout = Point[int]{integer(v), layer.source}
		}
		if v, ok := layer.t["workflow_name"]; ok {
			name = Point[string]{text(v), layer.source}
		}
		if v, ok := layer.t["workflows"]; ok {
			workflows = Point[[]string]{texts(v), layer.source}
		}
		if v, ok := layer.t["command"]; ok {
			c := text(v)
			command = Point[*string]{&c, layer.source}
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
	}
	return Release{
		Choice:         Choice{mode, allowed},
		ReleasePRMerge: merge,
		WorkflowName:   name,
		Workflows:      workflows,
		Command:        command,
		TimeoutMinutes: timeout,
	}, nil
}
