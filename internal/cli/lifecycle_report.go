package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
	"github.com/tehomio/lotan/internal/overlay"
)

const lifecycleRepoPath = ".agents/lifecycle.toml"

// verifyLifecycle classifies declaration and ownership refusals separately from
// filesystem errors, which Resolve preserves as wrapped PathErrors.
func verifyLifecycle(root string, overlayRefused bool) (*verifyFinding, error) {
	if overlayRefused {
		// Resolve reads owner registrations from the manifest. After a failed
		// overlay load, do not hand it a symlink or a non-regular manifest
		// (which could be a FIFO), or traverse linked overlay directories.
		for _, p := range []string{".agents", overlay.RootPath, overlay.RootPath + "/overlay.toml"} {
			info, err := os.Lstat(filepath.Join(root, p))
			if errors.Is(err, fs.ErrNotExist) {
				break
			}
			if err != nil {
				return nil, fmt.Errorf("lifecycle: %w", err)
			}
			if p == overlay.RootPath+"/overlay.toml" {
				if !info.Mode().IsRegular() {
					return nil, nil
				}
			} else if !info.IsDir() {
				return nil, nil
			}
		}
	}
	_, err := repoLifecycle(root)
	if err == nil {
		return nil, nil
	}
	var pathErr *fs.PathError
	if errors.As(err, &pathErr) {
		return nil, fmt.Errorf("lifecycle: %w", err)
	}
	return &verifyFinding{Check: "lifecycle", Detail: err.Error()}, nil
}

// repoLifecycle is optional for repositories that have declared no overlay and
// no lifecycle layer (repo, global or home-local). Their status output stays
// unchanged.
func repoLifecycle(root string) (*lifecycleconfig.Effective, error) {
	opts, layoutErr := config.LifecycleOptions(root)
	declared := false
	// Explicit stealth (a blank RepoRoot) never looks at the checkout's layers.
	var paths []string
	if layoutErr != nil || opts.RepoRoot != "" {
		paths = append(paths, filepath.Join(root, lifecycleRepoPath))
	}
	if layoutErr == nil {
		paths = append(paths,
			filepath.Join(opts.GlobalDir, "lifecycle.toml"), filepath.Join(opts.RepoHomeDir, "lifecycle.toml"),
			filepath.Join(opts.GlobalDir, "overlay.toml"), filepath.Join(opts.RepoHomeDir, "overlay.toml"))
	}
	for _, p := range paths {
		_, err := os.Lstat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		declared = true
		break
	}
	if !declared {
		return nil, nil
	}
	if layoutErr != nil {
		return nil, layoutErr
	}
	effective, err := lifecycleconfig.ResolveLayered(opts)
	return &effective, err
}

func renderLifecycle(e *lifecycleconfig.Effective) string {
	if e == nil {
		return ""
	}
	var out strings.Builder
	out.WriteString("\nlifecycle:")
	line := func(name string, source lifecycleconfig.Source, value any) {
		// All values from the resolver are JSON scalars or containers of scalars.
		data, _ := json.Marshal(value)
		fmt.Fprintf(&out, "\n  %s [%s]: %s", name, source, data)
	}
	line("quality_gates", e.QualityGates.Source, e.QualityGates.Value)
	line("prepare", e.Prepare.Source, e.Prepare.Value)
	line("terminal_gate", e.TerminalGate.Source, e.TerminalGate)
	line("handoff", e.Handoff.Source, e.Handoff)
	line("deploy_adapter", e.DeployAdapter.Source, e.DeployAdapter.Value)
	line("security_trigger", e.SecurityTrigger.Source, e.SecurityTrigger.Value)
	line("review", e.Review.Stance.Source, e.Review)
	line("hooks", hooksSource(e.Hooks), e.Hooks)
	line("release", releaseSource(e.Release), e.Release)
	line("acceptance", acceptanceSource(e.Acceptance), e.Acceptance)
	line("spec_tests", specTestsSource(e.SpecTests), e.SpecTests)
	line("architecture", architectureSource(e.Architecture), e.Architecture)
	line("ux", uxSource(e.UX), e.UX)
	line("devops", devopsSource(e.DevOps), e.DevOps)
	line("qa", qaSource(e.QA), e.QA)
	out.WriteString("\n  package_owners:")
	for _, owner := range e.PackageOwners {
		line("  "+owner.Persona, owner.Source, owner)
	}
	return out.String()
}

// layerRank orders the file layers from lowest to highest precedence.
var layerRank = map[lifecycleconfig.Source]int{
	lifecycleconfig.Core: 0, lifecycleconfig.Global: 1, lifecycleconfig.Repo: 2, lifecycleconfig.HomeLocal: 3,
}

// architectureSource is the highest layer contributing any architecture
// field, or core when none is declared.
func architectureSource(a lifecycleconfig.Architecture) lifecycleconfig.Source {
	top := lifecycleconfig.Core
	for _, source := range []lifecycleconfig.Source{
		a.Path.Source, a.Guidance.Source, a.Miro.Enabled.Source,
		a.Miro.Mode.Source, a.Miro.BoardURL.Source, a.Miro.Section.Source,
	} {
		if layerRank[source] > layerRank[top] {
			top = source
		}
	}
	return top
}

// devopsSource is the highest layer contributing any devops field, or core
// when none is declared.
func devopsSource(d lifecycleconfig.DevOps) lifecycleconfig.Source {
	top := lifecycleconfig.Core
	sources := []lifecycleconfig.Source{
		d.Enabled.Source, d.DefaultBranch.Source, d.CIWallP50Seconds.Source, d.CIWallP90Seconds.Source,
		d.CIQueueP90Seconds.Source, d.MinCacheHitRatio.Source, d.MaxFlakeRate.Source,
		d.MaxFlakeWasteMinutesPerWeek.Source, d.MaxCIMergeWaitP90Seconds.Source,
		d.MaxBuildWallP90Seconds.Source, d.MinSLOComplianceRatio.Source,
	}
	for _, w := range d.Workflows {
		sources = append(sources, w.Source)
	}
	for _, s := range d.Suites {
		sources = append(sources, s.Source)
	}
	for _, source := range sources {
		if layerRank[source] > layerRank[top] {
			top = source
		}
	}
	return top
}

// acceptanceSource is the highest layer contributing any acceptance field, or
// core when none is declared.
func acceptanceSource(a lifecycleconfig.Acceptance) lifecycleconfig.Source {
	return topSource(a.Mode.Source, a.MaxRemediationRounds.Source)
}

// specTestsSource is the highest layer contributing any spec_tests field, or
// core when none is declared.
func specTestsSource(s lifecycleconfig.SpecTests) lifecycleconfig.Source {
	return topSource(
		s.Enabled.Source, s.SpecGlob.Source, s.TestGlobs.Source, s.RunCommand.Source,
		s.CheckCommand.Source, s.CoverageMode.Source, s.RequireEverySpec.Source, s.WaiverFile.Source,
	)
}

func topSource(sources ...lifecycleconfig.Source) lifecycleconfig.Source {
	top := lifecycleconfig.Core
	for _, source := range sources {
		if layerRank[source] > layerRank[top] {
			top = source
		}
	}
	return top
}

// uxSource is the highest layer contributing any ux field, or core when none
// is declared.
func uxSource(u lifecycleconfig.UX) lifecycleconfig.Source {
	top := lifecycleconfig.Core
	for _, source := range []lifecycleconfig.Source{
		u.Surface.Source, u.Paths.Source, u.Guidance.Source, u.PreviewCommand.Source,
		u.PreviewURL.Source, u.VerifyCommand.Source, u.ScreenshotDir.Source,
	} {
		if layerRank[source] > layerRank[top] {
			top = source
		}
	}
	return top
}

// qaSource is the highest layer contributing any qa field, or core when none
// is declared.
func qaSource(q lifecycleconfig.QA) lifecycleconfig.Source {
	top := lifecycleconfig.Core
	for _, source := range []lifecycleconfig.Source{
		q.Enabled.Source, q.Paths.Source, q.SetupCommand.Source, q.ProbeCommand.Source,
		q.PreviewURL.Source, q.MaxProbes.Source, q.TimeoutSeconds.Source, q.Guidance.Source,
	} {
		if layerRank[source] > layerRank[top] {
			top = source
		}
	}
	return top
}

// hooksSource is the highest layer contributing a hook (each hook also carries
// its own source), or core when none is declared.
func hooksSource(h lifecycleconfig.Hooks) lifecycleconfig.Source {
	top := lifecycleconfig.Core
	for _, stage := range lifecycleconfig.HookStages {
		for _, hook := range h.Stage(stage) {
			if layerRank[hook.Source] > layerRank[top] {
				top = hook.Source
			}
		}
	}
	return top
}

// releaseSource is the highest layer contributing any release or
// release.pipeline field, or core when none is declared.
func releaseSource(r lifecycleconfig.Release) lifecycleconfig.Source {
	return topSource(
		r.Source,
		r.ReleasePRMerge.Source,
		r.WorkflowName.Source,
		r.Workflows.Source,
		r.Command.Source,
		r.TimeoutMinutes.Source,
		releasePipelineSource(r.Pipeline),
	)
}

func releasePipelineSource(p lifecycleconfig.ReleasePipeline) lifecycleconfig.Source {
	return topSource(
		p.Archetype.Source,
		p.DeterministicTimeoutMinutes.Source,
		p.AgenticTimeoutMinutes.Source,
		p.MaxRCCycles.Source,
		p.StagingRequiredFor.Source,
		p.GoldenDatasetDir.Source,
		p.TierATimeoutMinutes.Source,
		p.TierBMaxTasks.Source,
		p.TierBMaxCostUSD.Source,
		p.RiskPaths.SoloPrefixes.Source,
		p.RiskPaths.SoloTokens.Source,
		p.RiskPaths.MigrationFiles.Source,
		p.RiskPaths.ProtoFiles.Source,
	)
}
