// Package lifecycleconfig resolves the materialized lifecycle declaration and
// its repository overrides. It never executes configured commands.
package lifecycleconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"
)

const (
	coreFile    = ".shachar/adapters/lifecycle.toml"
	repoFile    = ".agents/lifecycle.toml"
	overlayFile = ".agents/overlay/overlay.toml"
	deployDir   = ".agents/overlay/deploy"

	// releaseMergeLabel keys a release:auto / release:human label apart from
	// the release mode label.
	releaseMergeLabel = "release-merge"

	defaultReleaseTimeout  = 45
	defaultReleaseWorkflow = "release-please"
)

// Source identifies the layer supplying an effective point or owner.
type Source string

const (
	Core  Source = "core"
	Repo  Source = "repo"
	Label Source = "label"
)

// Point pairs a resolved value with its source. Optional strings are nil when unset.
type Point[T any] struct {
	Value  T      `json:"value"`
	Source Source `json:"source"`
}

// Choice is a selected token and the effective set of allowed tokens.
type Choice struct {
	Point[string]
	Allowed []string `json:"allowed"`
}

// TerminalGate adds the merged ready-for-review conditions to a choice.
type TerminalGate struct {
	Choice
	// The optional required_checks condition is either "all" or []string.
	ReadyForReview map[string]any `json:"ready_for_review"`
}

// Owner is a core or repository package owner and its owned path prefixes.
type Owner struct {
	Persona      string   `json:"persona"`
	EngineerTier string   `json:"engineer_tier"`
	Paths        []string `json:"paths"`
	Source       Source   `json:"source"`
}

// Release is the resolved release-confirmation policy. The embedded choice is
// the release mode and the modes it may take. Command is data only: Resolve
// never executes it.
type Release struct {
	Choice
	ReleasePRMerge Point[string]   `json:"release_pr_merge"`
	WorkflowName   Point[string]   `json:"workflow_name,omitempty"`
	Workflows      Point[[]string] `json:"workflows,omitempty"`
	Command        Point[*string]  `json:"command,omitempty"`
	TimeoutMinutes Point[int]      `json:"timeout_minutes"`
}

// Effective is the resolved lifecycle points, with the same JSON shape as the
// lifecycle resolver CLI.
type Effective struct {
	QualityGates    Point[map[string]string]   `json:"quality_gates"`
	Prepare         Point[*string]             `json:"prepare"`
	TerminalGate    TerminalGate               `json:"terminal_gate"`
	Handoff         Choice                     `json:"handoff"`
	DeployAdapter   Point[*string]             `json:"deploy_adapter"`
	SecurityTrigger Point[map[string][]string] `json:"security_trigger"`
	PackageOwners   []Owner                    `json:"package_owners"`
	Release         Release                    `json:"release"`
}

// Resolve reads the core declaration under repoRoot, the optional repository
// declaration, and owner registrations. Labels may select allowed gate and
// handoff tokens for this result only.
func Resolve(repoRoot string, labels []string) (Effective, error) {
	core, repo, err := readDeclarations(repoRoot)
	if err != nil {
		return Effective{}, err
	}

	chosen, err := labelChoices(labels)
	if err != nil {
		return Effective{}, err
	}
	gate, err := resolveChoice("terminal_gate", gateTokens, core, repo, chosen, "gate")
	if err != nil {
		return Effective{}, err
	}
	handoff, err := resolveChoice("handoff", handoffTokens, core, repo, chosen, "handoff")
	if err != nil {
		return Effective{}, err
	}
	deploy := optionalString("deploy_adapter", core, repo)
	if deploy.Value != nil {
		if info, err := os.Stat(filepath.Join(repoRoot, *deploy.Value)); err != nil || !info.IsDir() {
			return Effective{}, fmt.Errorf("deploy_adapter: %s is not a directory", *deploy.Value)
		}
	}
	release, err := resolveRelease(core, repo, chosen)
	if err != nil {
		return Effective{}, err
	}
	owners, err := resolveOwners(repoRoot, array(core["package_owners"]))
	if err != nil {
		return Effective{}, err
	}

	return Effective{
		QualityGates:    mergeQualityGates(core, repo),
		Prepare:         optionalString("prepare", core, repo),
		TerminalGate:    TerminalGate{gate, mergeReadyForReview(core, repo)},
		Handoff:         handoff,
		DeployAdapter:   deploy,
		SecurityTrigger: mergeSecurityTrigger(core, repo),
		PackageOwners:   owners,
		Release:         release,
	}, nil
}

// ResolveRelease resolves only the release policy. It behaves like Resolve
// when the materialized core declaration exists. A checkout without the core
// declaration falls back to the built-in defaults, still honoring a valid
// repository layer and the labels; an unreadable or invalid repository layer
// fails closed.
func ResolveRelease(repoRoot string, labels []string) (Release, error) {
	core, _, err := readTable(repoRoot, coreFile)
	if err != nil {
		return Release{}, err
	}
	if core != nil {
		effective, err := Resolve(repoRoot, labels)
		return effective.Release, err
	}
	repo, _, err := readTable(repoRoot, repoFile)
	if err != nil {
		return Release{}, err
	}
	if err := declaration(repo, repoFile); err != nil {
		return Release{}, err
	}
	chosen, err := labelChoices(labels)
	if err != nil {
		return Release{}, err
	}
	return resolveRelease(nil, repo, chosen)
}

func readDeclarations(root string) (table, table, error) {
	core, _, err := readTable(root, coreFile)
	if err != nil {
		return nil, nil, err
	}
	if core == nil {
		return nil, nil, fmt.Errorf("missing %s", coreFile)
	}
	if err := validateCore(core); err != nil {
		return nil, nil, err
	}
	repo, _, err := readTable(root, repoFile)
	if err != nil {
		return nil, nil, err
	}
	if err := declaration(repo, repoFile); err != nil {
		return nil, nil, err
	}
	if repo["package_owners"] != nil {
		return nil, nil, fmt.Errorf("%s: package owners must register in %s", repoFile, overlayFile)
	}
	return core, repo, nil
}

func mergeQualityGates(core, repo table) Point[map[string]string] {
	quality := make(map[string]string)
	override := repo.child("quality_gates")
	for _, layer := range []table{core.child("quality_gates"), override} {
		for name, command := range layer {
			quality[name] = text(command)
		}
	}
	return Point[map[string]string]{quality, source(len(override) != 0)}
}

func mergeReadyForReview(core, repo table) map[string]any {
	ready := make(map[string]any)
	for _, layer := range []table{core, repo} {
		maps.Copy(ready, layer.child("terminal_gate").child("ready_for_review"))
	}
	if _, ok := ready["required_checks"].([]any); ok {
		ready["required_checks"] = texts(ready["required_checks"])
	}
	for _, key := range []string{"reviewers", "teams", "labels"} {
		if value, ok := ready[key]; ok {
			ready[key] = texts(value)
		}
	}
	return ready
}

func mergeSecurityTrigger(core, repo table) Point[map[string][]string] {
	base, override := core.child("security_trigger"), repo.child("security_trigger")
	classes := make(map[string][]string)
	for key := range securityFields {
		classes[key] = additive(base[key], override[key])
	}
	return Point[map[string][]string]{classes, source(repo["security_trigger"] != nil)}
}

func readTable(root, path string) (table, []toml.Key, error) {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(path)))
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		return nil, nil, fmt.Errorf("read %s: %w", path, err)
	}
	if !utf8.Valid(data) || bytes.HasPrefix(data, []byte("\uFEFF")) {
		return nil, nil, fmt.Errorf("%s: invalid TOML encoding", path)
	}
	raw := make(map[string]any)
	md, err := toml.Decode(string(data), &raw)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: invalid TOML: %w", path, err)
	}
	return raw, md.Keys(), nil
}

func source(repo bool) Source {
	if repo {
		return Repo
	}
	return Core
}

func optionalString(key string, core, repo table) Point[*string] {
	value := text(core[key])
	if v, ok := repo[key]; ok {
		value = text(v)
	}
	out := Point[*string]{Source: source(repo[key] != nil)}
	if value != "" {
		out.Value = &value
	}
	return out
}

func labelChoices(labels []string) (map[string]string, error) {
	out := make(map[string]string)
	for _, label := range labels {
		prefix, token, ok := strings.Cut(label, ":")
		if !ok || (prefix != "gate" && prefix != "handoff" && prefix != "release") {
			continue
		}
		if prefix == "release" {
			// Merge-policy tokens override release_pr_merge; mode tokens narrow
			// the mode. The two never conflict with each other.
			switch {
			case slices.Contains(releasePRMergeTokens, token):
				prefix = releaseMergeLabel
			case !slices.Contains(releaseModeTokens, token):
				return nil, fmt.Errorf("release label %q is not a release mode or merge policy", token)
			}
		}
		if previous, exists := out[prefix]; exists && previous != token {
			name := prefix
			if name == releaseMergeLabel {
				name = "release"
			}
			return nil, fmt.Errorf("conflicting %s labels", name)
		}
		out[prefix] = token
	}
	return out, nil
}

func resolveChoice(key string, tokens []string, core, repo table, labels map[string]string, prefix string) (Choice, error) {
	base, override := core.child(key), repo.child(key)
	value, allowed := text(base["default"]), slices.Clone(tokens)
	if v, ok := base["allowed"]; ok {
		allowed = texts(v)
	}
	if !slices.Contains(allowed, value) {
		return Choice{}, fmt.Errorf("%s: %s.allowed must contain its default", coreFile, key)
	}
	if v, ok := override["default"]; ok {
		value = text(v)
	}
	if v, ok := override["allowed"]; ok {
		allowed = texts(v)
	}
	if !slices.Contains(allowed, value) {
		return Choice{}, fmt.Errorf("%s: %s.allowed must contain the effective default", repoFile, key)
	}
	layer := source(len(override) != 0)
	if token, ok := labels[prefix]; ok {
		if !slices.Contains(allowed, token) {
			return Choice{}, fmt.Errorf("%s label %q is not allowed", key, token)
		}
		value, layer = token, Label
	}
	return Choice{Point[string]{value, layer}, allowed}, nil
}

func additive(core, repo any) []string {
	out := []string{}
	seen := make(map[string]bool)
	for _, layer := range []any{core, repo} {
		for _, item := range texts(layer) {
			if !seen[item] {
				out = append(out, item)
				seen[item] = true
			}
		}
	}
	return out
}
