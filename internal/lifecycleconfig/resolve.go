// Package lifecycleconfig resolves the materialized lifecycle declaration and
// its repository overrides. It never executes configured commands.
package lifecycleconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/fspath"
)

const (
	coreFile = ".lotan/adapters/lifecycle.toml"
	repoFile = ".agents/lifecycle.toml"
	// The global and home-local layers share this name under their own directories.
	globalFile      = "lifecycle.toml"
	homeLocalFile   = "lifecycle.toml"
	overlayFile     = "overlay.toml"
	deployDir       = "deploy"
	legacyDeployDir = ".agents/overlay/deploy"

	// releaseMergeLabel keys a release:auto / release:human label apart from
	// the release mode label.
	releaseMergeLabel = "release-merge"

	defaultReleaseTimeout  = 45
	defaultReleaseWorkflow = "release-please"
)

// lifecycleWarnings receives deprecation and ignored-key warnings; tests
// replace it.
var lifecycleWarnings io.Writer = os.Stderr

// Source identifies the layer supplying an effective point or owner.
type Source string

const (
	Core      Source = "core"
	Global    Source = "global"
	Repo      Source = "repo"
	HomeLocal Source = "home-local"
	Label     Source = "label"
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
	Pipeline       ReleasePipeline `json:"pipeline"`
}

// Effective is the resolved lifecycle, with the same JSON shape as the
// lifecycle resolver CLI plus the review policy, declared hooks, release
// confirmation policy and architecture documentation and UX policy.
type Effective struct {
	QualityGates    Point[map[string]string]   `json:"quality_gates"`
	Prepare         Point[*string]             `json:"prepare"`
	TerminalGate    TerminalGate               `json:"terminal_gate"`
	Handoff         Choice                     `json:"handoff"`
	DeployAdapter   Point[*string]             `json:"deploy_adapter"`
	SecurityTrigger Point[map[string][]string] `json:"security_trigger"`
	PackageOwners   []Owner                    `json:"package_owners"`
	Review          Review                     `json:"review"`
	Hooks           Hooks                      `json:"hooks"`
	Release         Release                    `json:"release"`
	Acceptance      Acceptance                 `json:"acceptance"`
	SpecTests       SpecTests                  `json:"spec_tests"`
	Architecture    Architecture               `json:"architecture"`
	UX              UX                         `json:"ux"`
	DevOps          DevOps                     `json:"devops"`
	QA              QA                         `json:"qa"`
}

// ResolveOptions names every layer's location. A blank directory skips its
// layer; the package imports no config, so callers pass resolved paths.
type ResolveOptions struct {
	// CoreRoot holds the materialized core declaration (.lotan/adapters/lifecycle.toml).
	CoreRoot string
	// GlobalDir is the user-global overlay directory (~/.lotan/overlay), holding
	// lifecycle.toml and the global overlay.toml.
	GlobalDir string
	// RepoRoot holds the committed .agents/lifecycle.toml.
	RepoRoot string
	// RepoHomeDir is the per-repository user overlay directory
	// (~/.lotan/overlay/repos/<key>), holding lifecycle.toml, overlay.toml and
	// the optional deploy/ directory.
	RepoHomeDir string
	// Labels may select allowed gate, handoff and release tokens for this result only.
	Labels []string
}

// Resolve reads the core declaration under repoRoot, the optional repository
// declaration, and owner registrations. Labels may select allowed gate and
// handoff tokens for this result only. It never reads a home directory; use
// ResolveLayered for the global and home-local layers.
func Resolve(repoRoot string, labels []string) (Effective, error) {
	return ResolveLayered(ResolveOptions{CoreRoot: repoRoot, RepoRoot: repoRoot, Labels: labels})
}

// layer is one declaration table. Absent files leave table nil and are not kept.
type layer struct {
	source Source
	file   string // display name for refusals
	table  table
}

// ResolveLayered resolves Core -> Global -> Repo -> HomeLocal -> Label. No
// declared hook is executed.
func ResolveLayered(opts ResolveOptions) (Effective, error) {
	if opts.CoreRoot == "" {
		opts.CoreRoot = opts.RepoRoot
	}
	layers, err := readLayers(opts)
	if err != nil {
		return Effective{}, err
	}
	chosen, err := labelChoices(opts.Labels)
	if err != nil {
		return Effective{}, err
	}
	gate, err := resolveChoice("terminal_gate", gateTokens, layers, chosen, "gate")
	if err != nil {
		return Effective{}, err
	}
	handoff, err := resolveChoice("handoff", handoffTokens, layers, chosen, "handoff")
	if err != nil {
		return Effective{}, err
	}
	deploy, err := resolveDeployAdapter(opts, layers)
	if err != nil {
		return Effective{}, err
	}
	release, err := resolveRelease(layers, chosen)
	if err != nil {
		return Effective{}, err
	}
	specTests, err := resolveSpecTests(layers)
	if err != nil {
		return Effective{}, err
	}
	architecture, err := resolveArchitecture(layers)
	if err != nil {
		return Effective{}, err
	}
	ux, err := resolveUX(layers)
	if err != nil {
		return Effective{}, err
	}
	devops, err := resolveDevOps(layers)
	if err != nil {
		return Effective{}, err
	}
	qa, err := resolveQA(layers)
	if err != nil {
		return Effective{}, err
	}
	owners, err := resolveOwners(opts.GlobalDir, opts.RepoHomeDir, array(layers[0].table["package_owners"]), ux)
	if err != nil {
		return Effective{}, err
	}

	return Effective{
		QualityGates:    mergeQualityGates(layers),
		Prepare:         optionalString("prepare", layers),
		TerminalGate:    TerminalGate{gate, mergeReadyForReview(layers)},
		Handoff:         handoff,
		DeployAdapter:   deploy,
		SecurityTrigger: mergeSecurityTrigger(layers),
		PackageOwners:   owners,
		Review:          mergeReview(layers),
		Hooks:           mergeHooks(layers),
		Release:         release,
		Acceptance:      resolveAcceptance(layers),
		SpecTests:       specTests,
		Architecture:    architecture,
		UX:              ux,
		DevOps:          devops,
		QA:              qa,
	}, nil
}

// ResolveRelease resolves only the release policy. It behaves like Resolve
// when the materialized core declaration exists. A checkout without the core
// declaration falls back to the built-in defaults, still honoring a valid
// repository layer and the labels; an unreadable or invalid repository layer
// fails closed.
func ResolveRelease(repoRoot string, labels []string) (Release, error) {
	return ResolveReleaseLayered(ResolveOptions{CoreRoot: repoRoot, RepoRoot: repoRoot, Labels: labels})
}

// ResolveReleaseLayered resolves only the release policy across
// Core -> Global -> Repo -> HomeLocal -> Label. When CoreRoot holds the
// materialized core declaration it delegates to ResolveLayered; otherwise it
// falls back to built-in defaults while still honoring the remaining present
// layers and labels (failing closed on any unreadable or invalid layer).
func ResolveReleaseLayered(opts ResolveOptions) (Release, error) {
	if opts.CoreRoot == "" {
		opts.CoreRoot = opts.RepoRoot
	}
	core, _, err := readTable(opts.CoreRoot, coreFile)
	if err != nil {
		return Release{}, err
	}
	if core != nil {
		effective, err := ResolveLayered(opts)
		return effective.Release, err
	}
	layers, err := readOptionalLayers(opts)
	if err != nil {
		return Release{}, err
	}
	chosen, err := labelChoices(opts.Labels)
	if err != nil {
		return Release{}, err
	}
	return resolveRelease(layers, chosen)
}

// ResolveArchitectureLayered resolves only the architecture policy across
// Core -> Global -> Repo -> HomeLocal. Unlike ResolveLayered, a missing core
// declaration falls back to built-in defaults and unrelated sections (such as
// package owners or deploy adapters) are not checked; any unreadable or invalid
// declaration layer still fails closed.
func ResolveArchitectureLayered(opts ResolveOptions) (Architecture, error) {
	if opts.CoreRoot == "" {
		opts.CoreRoot = opts.RepoRoot
	}
	var layers []layer
	core, _, err := readTable(opts.CoreRoot, coreFile)
	if err != nil {
		return Architecture{}, err
	}
	if core != nil {
		if err := validateCore(core); err != nil {
			return Architecture{}, err
		}
		if coreFromRepo(opts) {
			if err := refuseRepoRelease(core, coreFile, false); err != nil {
				return Architecture{}, err
			}
		}
		layers = append(layers, layer{Core, coreFile, core})
	}
	extra, err := readOptionalLayers(opts)
	if err != nil {
		return Architecture{}, err
	}
	layers = append(layers, extra...)
	return resolveArchitecture(layers)
}

// readLayers returns the validated core layer first, then each present file
// layer in precedence order. Layers other than core may not register owners.
func readLayers(opts ResolveOptions) ([]layer, error) {
	core, _, err := readTable(opts.CoreRoot, coreFile)
	if err != nil {
		return nil, err
	}
	if core == nil {
		return nil, fmt.Errorf("missing %s", coreFile)
	}
	if err := validateCore(core); err != nil {
		return nil, err
	}
	if coreFromRepo(opts) {
		if err := refuseRepoRelease(core, coreFile, false); err != nil {
			return nil, err
		}
	}
	extra, err := readOptionalLayers(opts)
	if err != nil {
		return nil, err
	}
	return append([]layer{{Core, coreFile, core}}, extra...), nil
}

// coreFromRepo reports whether the core declaration is the checkout's own
// materialized file, which a repository controls and so cannot be trusted with
// local-only keys.
func coreFromRepo(opts ResolveOptions) bool {
	return opts.RepoRoot != "" && filepath.Clean(opts.CoreRoot) == filepath.Clean(opts.RepoRoot)
}

// refuseRepoRelease refuses the release keys that make the host run a command.
// They are local-only: a repository can name them but never be trusted to,
// because the closeout would execute them on the operator's machine. allowedToo
// additionally refuses re-admitting "command" through release.allowed.
func refuseRepoRelease(t table, display string, allowedToo bool) error {
	const where = "set it in ~/.lotan/overlay/lifecycle.toml or ~/.lotan/overlay/repos/<key>/lifecycle.toml"
	release := t.child("release")
	switch {
	case release == nil:
		return nil
	case release["command"] != nil:
		return fmt.Errorf("%s: release.command is local-only; %s", display, where)
	case text(release["mode"]) == "command":
		return fmt.Errorf("%s: release.mode = \"command\" is local-only; %s", display, where)
	case allowedToo && slices.Contains(texts(release["allowed"]), "command"):
		return fmt.Errorf("%s: release.allowed may not admit \"command\"; it is local-only, %s", display, where)
	}
	return nil
}

// privateDisplay is how a refusal names the private root: "~/.lotan/".
func privateDisplay() string {
	return "~/" + fspath.AppDirName + "/"
}

// overlayDisplay is how a refusal names the user overlay root: "~/.lotan/overlay/".
func overlayDisplay() string {
	return privateDisplay() + "overlay/"
}

// readOptionalLayers reads and validates the optional Global, Repo and
// HomeLocal declaration layers in precedence order.
func readOptionalLayers(opts ResolveOptions) ([]layer, error) {
	var layers []layer
	for _, spec := range []struct {
		source     Source
		root, path string
		display    string
		private    bool
	}{
		{Global, opts.GlobalDir, globalFile, overlayDisplay() + globalFile, true},
		{Repo, opts.RepoRoot, repoFile, repoFile, false},
		{HomeLocal, opts.RepoHomeDir, homeLocalFile, overlayDisplay() + "repos/<key>/" + homeLocalFile, true},
	} {
		// A blank root skips its layer: stealth passes no repository root.
		if spec.root == "" {
			continue
		}
		t, _, err := readFile(filepath.Join(spec.root, filepath.FromSlash(spec.path)), spec.display, spec.private)
		if err != nil {
			return nil, err
		}
		if t == nil {
			continue
		}
		if err := declaration(t, spec.display); err != nil {
			return nil, err
		}
		if spec.source == Repo {
			if err := refuseRepoRelease(t, spec.display, true); err != nil {
				return nil, err
			}
		}
		if t["package_owners"] != nil {
			return nil, fmt.Errorf("%s: package owners must register in %s", spec.display, overlayFile)
		}
		layers = append(layers, layer{spec.source, spec.display, t})
	}
	return layers, nil
}

// top is the highest-precedence layer whose table satisfies has, or Core.
func top(layers []layer, has func(table) bool) Source {
	for i := len(layers) - 1; i > 0; i-- {
		if has(layers[i].table) {
			return layers[i].source
		}
	}
	return Core
}

func nonEmpty(key string) func(table) bool {
	return func(t table) bool { return len(t.child(key)) != 0 }
}

func mergeQualityGates(layers []layer) Point[map[string]string] {
	quality := make(map[string]string)
	for _, l := range layers {
		for name, command := range l.table.child("quality_gates") {
			quality[name] = text(command)
		}
	}
	return Point[map[string]string]{quality, top(layers, nonEmpty("quality_gates"))}
}

func mergeReadyForReview(layers []layer) map[string]any {
	ready := make(map[string]any)
	for _, l := range layers {
		maps.Copy(ready, l.table.child("terminal_gate").child("ready_for_review"))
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

func mergeSecurityTrigger(layers []layer) Point[map[string][]string] {
	classes := make(map[string][]string)
	for key := range securityFields {
		var items []any
		for _, l := range layers {
			items = append(items, l.table.child("security_trigger")[key])
		}
		classes[key] = additive(items...)
	}
	return Point[map[string][]string]{classes, top(layers, func(t table) bool { return t["security_trigger"] != nil })}
}

// readTable reads a checkout-relative file. A blank root reads nothing, never
// the working directory.
func readTable(root, path string) (table, []toml.Key, error) {
	if root == "" {
		return nil, nil, nil
	}
	return readFile(filepath.Join(root, filepath.FromSlash(path)), path, false)
}

// readFile reads one TOML file; display names it in refusals. A missing file is
// nil. A private file (the user's home layers) is opened with fspath's
// private-regular rule, failing closed on a symlink, hardlink, foreign owner
// or any mode but 0600.
func readFile(file, display string, private bool) (table, []toml.Key, error) {
	var (
		data []byte
		err  error
	)
	if private {
		data, err = readPrivate(file)
	} else {
		data, err = os.ReadFile(file)
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil, nil
	}
	if err != nil {
		if private {
			return nil, nil, fmt.Errorf("refusing %s: %w", display, err)
		}
		return nil, nil, fmt.Errorf("read %s: %w", display, err)
	}
	if !utf8.Valid(data) || bytes.HasPrefix(data, []byte("\uFEFF")) {
		return nil, nil, fmt.Errorf("%s: invalid TOML encoding", display)
	}
	raw := make(map[string]any)
	md, err := toml.Decode(string(data), &raw)
	if err != nil {
		return nil, nil, fmt.Errorf("%s: invalid TOML: %w", display, err)
	}
	return raw, md.Keys(), nil
}

func readPrivate(file string) ([]byte, error) {
	f, err := fspath.OpenPrivateRegular(file)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}

// resolveDeployAdapter resolves deploy_adapter from the trusted user layers.
// A committed deploy_adapter is warned about and ignored. The legacy value
// ".agents/overlay/deploy" is accepted as an alias for "deploy" with a warning.
// When set, the effective value is the absolute <RepoHomeDir>/deploy directory.
func resolveDeployAdapter(opts ResolveOptions, layers []layer) (Point[*string], error) {
	var (
		set  bool
		from Source
	)
	for _, l := range layers {
		v, ok := l.table["deploy_adapter"]
		if !ok {
			continue
		}
		if l.source == Repo || (l.source == Core && coreFromRepo(opts)) {
			_, _ = fmt.Fprintf(lifecycleWarnings, "%s: warning: deploy_adapter is local-only and ignored in the committed layer; set deploy_adapter = %q in ~/.lotan/overlay/repos/<key>/lifecycle.toml\n", l.file, deployDir)
			continue
		}
		if text(v) == legacyDeployDir {
			_, _ = fmt.Fprintf(lifecycleWarnings, "%s: warning: deploy_adapter = %q is a legacy alias; use %q\n", l.file, legacyDeployDir, deployDir)
		}
		set = true
		from = l.source
	}
	if !set {
		return Point[*string]{Source: Core}, nil
	}
	if opts.RepoHomeDir == "" {
		return Point[*string]{}, fmt.Errorf("deploy_adapter: %s needs a per-repository user overlay directory", deployDir)
	}
	dir, err := filepath.Abs(filepath.Join(opts.RepoHomeDir, deployDir))
	if err != nil {
		return Point[*string]{}, fmt.Errorf("deploy_adapter: %w", err)
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return Point[*string]{}, fmt.Errorf("deploy_adapter: %s is not a directory", dir)
	}
	return Point[*string]{Value: &dir, Source: from}, nil
}

func optionalString(key string, layers []layer) Point[*string] {
	value, from := "", Core
	for _, l := range layers {
		if v, ok := l.table[key]; ok {
			value = text(v)
			from = l.source
		}
	}
	out := Point[*string]{Source: from}
	if value != "" {
		out.Value = &value
	}
	return out
}

// GateLabel returns the terminal-gate token if label is in the exact
// "gate:<token>" form that labelChoices and resolveChoice accept (exact
// lowercase "gate:" prefix, no surrounding whitespace, and a known
// terminal_gate token).
func GateLabel(label string) (string, bool) {
	token, ok := strings.CutPrefix(label, "gate:")
	if !ok {
		return "", false
	}
	if _, valid := gateRank[token]; !valid {
		return "", false
	}
	return token, true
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

func resolveChoice(key string, tokens []string, layers []layer, labels map[string]string, prefix string) (Choice, error) {
	base := layers[0].table.child(key)
	value, allowed := text(base["default"]), slices.Clone(tokens)
	if v, ok := base["allowed"]; ok {
		allowed = texts(v)
	}
	if !slices.Contains(allowed, value) {
		return Choice{}, fmt.Errorf("%s: %s.allowed must contain its default", coreFile, key)
	}
	from, where := Core, coreFile
	// Only terminal_gate has a strictness order, so only it is tightened.
	rank := gateRank
	if key != "terminal_gate" {
		rank = nil
	}
	var global table
	for _, l := range layers[1:] {
		override := l.table.child(key)
		if len(override) != 0 {
			where = l.file
		}
		if l.source == Global {
			global = override
		}
		ignored := false
		if v, ok := override["default"]; ok {
			// A repository may tighten the user's default, never loosen it.
			if l.source != Repo || rank == nil || global["default"] == nil || rank[text(v)] >= rank[text(global["default"])] {
				value, from = text(v), l.source
			} else {
				ignored = true
			}
		}
		if v, ok := override["allowed"]; ok {
			// A layer that only sets ready_for_review, or whose looser default
			// was ignored, leaves the choice attributed to the layer behind it;
			// so does a repository that only narrows the user's own policy.
			if !ignored && (l.source != Repo || rank == nil || len(global) == 0) {
				from = l.source
			}
			// A repository may narrow the user's allowed set, never re-admit a token it dropped.
			allowed = texts(v)
			if l.source == Repo && rank != nil && global["allowed"] != nil {
				allowed = intersection(allowed, texts(global["allowed"]))
			}
		}
	}
	if !slices.Contains(allowed, value) {
		return Choice{}, fmt.Errorf("%s: %s.allowed must contain the effective default", where, key)
	}
	if token, ok := labels[prefix]; ok {
		if !slices.Contains(allowed, token) {
			return Choice{}, fmt.Errorf("%s label %q is not allowed", key, token)
		}
		value, from = token, Label
	}
	return Choice{Point[string]{value, from}, allowed}, nil
}

// gateRank orders terminal_gate tokens from loosest (0) to strictest (3).
var gateRank = map[string]int{"merged-pr": 0, "ready-pr": 1, "draft-pr": 2, "commit": 3}

// intersection keeps the tokens of items that are also in limit, in items' order.
func intersection(items, limit []string) []string {
	out := []string{}
	for _, item := range items {
		if slices.Contains(limit, item) {
			out = append(out, item)
		}
	}
	return out
}

func additive(layers ...any) []string {
	out := []string{}
	seen := make(map[string]bool)
	for _, layer := range layers {
		for _, item := range texts(layer) {
			if !seen[item] {
				out = append(out, item)
				seen[item] = true
			}
		}
	}
	return out
}
