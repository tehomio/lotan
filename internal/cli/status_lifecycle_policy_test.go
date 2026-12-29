package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#status surfaces resolved lifecycle architecture policy
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#status surfaces active epic closeouts and lifecycle release policy
func TestStatusSurfacesTheResolvedArchitectureAndReleasePolicy(t *testing.T) {
	root, _ := statusTiersRepo(t, true)
	writeStatusTiersFile(t, config.UserLayout(os.Getenv("HOME")).UserCoreRoot, ".lotan/adapters/lifecycle.toml", testLifecycleCore)
	writeStatusTiersFile(t, root, ".agents/lifecycle.toml", `[architecture]
path = "docs/ARCHITECTURE.md"
guidance = "Redraw the diagram when a seam changes."
[release]
release_pr_merge = "human"
`)

	code, out, errs := statusTiersRun(t, root, true)
	var doc statusPayload
	if err := json.Unmarshal([]byte(out), &doc); code != exitOK || errs != "" || err != nil || doc.Lifecycle == nil {
		t.Fatalf("status --json = %d (%s), %v: %s", code, errs, err, out)
	}
	arch := doc.Lifecycle.Architecture
	if arch.Path.Value != "docs/ARCHITECTURE.md" || arch.Path.Source != "repo" ||
		arch.Guidance.Value == nil || *arch.Guidance.Value != "Redraw the diagram when a seam changes." || arch.Guidance.Source != "repo" ||
		arch.Miro.Enabled.Value || arch.Miro.Enabled.Source != "core" {
		t.Errorf("lifecycle.architecture = %+v", arch)
	}
	if rel := doc.Lifecycle.Release; rel.ReleasePRMerge.Value != "human" || rel.ReleasePRMerge.Source != "repo" {
		t.Errorf("lifecycle.release = %+v", rel)
	}

	code, text, errs := statusTiersRun(t, root, false)
	if code != exitOK || errs != "" {
		t.Fatalf("status = %d (%s): %s", code, errs, text)
	}
	for _, want := range []string{`architecture [repo]: {"path":{"value":"docs/ARCHITECTURE.md","source":"repo"}`, `"release_pr_merge":{"value":"human","source":"repo"}`} {
		if !strings.Contains(text, want) {
			t.Errorf("status text lacks %q:\n%s", want, text)
		}
	}
}

// @spec-ref: openspec/specs/lotan/cli/core/spec.md#status surfaces resolved lifecycle architecture policy
// @spec-ref: openspec/specs/lotan/cli/core/spec.md#status surfaces resolved lifecycle UX policy and `ux-designer` ownership
func TestVerifyReportsAnInvalidArchitectureOrUXDeclarationAsALifecycleFinding(t *testing.T) {
	for _, tc := range []struct{ name, repo, want string }{
		{"architecture.miro enabled without a mode", "[architecture.miro]\nenabled = true\n", "architecture.miro.mode is required"},
		{"ux paths without a surface", "[ux]\npaths = ['internal/hubui/']\n", "ux.surface is required when ux.paths is non-empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo, _ := verifyEnv(t)
			makeSourceRepo(t, repo)
			// Keep the installed asset set clean so the lifecycle finding is the only drift.
			if code, _, errs := runCapture(t, "--repo", repo, "init", "--yes"); code != exitOK {
				t.Fatalf("init %d: %s", code, errs)
			}
			writeStatusTiersFile(t, repo, lifecycleRepoPath, tc.repo)
			assertVerifyFindings(t, repo, verifyFinding{Check: "lifecycle", Detail: tc.want})
		})
	}
}
