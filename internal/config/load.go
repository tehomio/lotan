// The layered load itself: which files are read in what order, the two
// environment overrides, and the per-section validators that run once every
// layer has been decoded.
//
// Load is decode-then-validate. Each layer is decoded straight into one
// Config, starting from DefaultConfig (decode.go), and validate then walks the
// result section by section in a fixed order, reporting unknown
// keys and refusing values that type-check but are nonsense at the decision
// site. Each validator below carries its reasoning,
// because the reasoning is the deliverable: a refusal without its "why" is a
// rule the next person deletes.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/process"
)

// tomlFailure renders a decode failure as POSITION ONLY, never as content.
//
// BurntSushi's ParseError stringifies to the offending key path AND the first
// bare token of its value:
//
//	toml: line 2 (last key "worker.env.GITHUB_TOKEN"): expected value but
//	found "ghp" instead
//
// [worker.env] is where an operator puts credentials, and an unquoted value
// is exactly the mistake that produces a parse error — so the previous
// `%v` put the first token of a secret into terminal scrollback, CI logs and
// anywhere else this message is captured, on the one code path guaranteed to
// run for a malformed config.
//
// The property kept is: NO FILE CONTENT, ONLY A POSITION. The reason phrase is
// a fixed "invalid TOML" rather than BurntSushi's own, because it is
// BurntSushi's phrase that carries the value token. What the operator gets is a
// file, a line and a column and no fragment of the file's contents.
//
// A non-ParseError cannot carry file content here — the decode target is a
// map[string]toml.Primitive, so there is no type or strictness failure to
// report at this stage (decode.go's decodeFailure handles those) — and
// it is passed through, because losing a structural error entirely would be
// worse than the exposure it cannot have.
func tomlFailure(err error) string {
	var parse toml.ParseError
	if errors.As(err, &parse) {
		return fmt.Sprintf("invalid TOML (at line %d, column %d)",
			parse.Position.Line, parse.Position.Col)
	}
	return err.Error()
}

// layerKind says where a config layer came from, which is what decides how far it is trusted.
// Layers are classified when they are listed, never by comparing path strings after opening.
type layerKind int

const (
	// layerPolicy is the selected root's committed policy (NeutralConfigRelPath): shared through git, so
	// the committed-only refusals apply.
	layerPolicy layerKind = iota
	// layerHome is the automatic home-local layer, trusted by ownership, type, path and mode
	// validation outside any repository tree.
	layerHome
	// layerEnv is the file $LOTAN_CONFIG names: operator-selected.
	layerEnv
	// layerExplicit is the --config file: operator-selected, and fatal when missing.
	layerExplicit
	// layerUserGlobal is ~/.lotan/config.toml: the user's defaults for every repository,
	// trusted by the same ownership, type, path and mode validation as layerHome, and read
	// first, so the committed policy and every local layer override it.
	layerUserGlobal
)

// configLayer is one entry of the layer list, lowest precedence first.
type configLayer struct {
	kind layerKind
	path string
}

// layers lists the config layers for this layout in precedence order: the
// shareable user-global layer (<UserLayerDir>/config.toml), the machine-local
// user-global layer (~/.lotan/config.toml), the committed policy, the
// shareable per-repo user layer (<RepoLayerDir>/config.toml), the machine-local
// per-repo layer (<RepoDir>/config.toml), then the environment-named and
// explicit files when given.
func (l Layout) layers(explicit string) ([]configLayer, error) {
	return l.layersFor(explicit, false)
}

// layersFor is layers; userOnly omits the committed-policy and per-repository layers, which a
// user layout has no path for (their joins would otherwise resolve against the working directory).
func (l Layout) layersFor(explicit string, userOnly bool) ([]configLayer, error) {
	if err := requireExpandableConfigEnv(); err != nil {
		return nil, err
	}
	layers := []configLayer{
		{layerUserGlobal, filepath.Join(l.UserLayerDir, homeConfigName)},
		{layerUserGlobal, l.UserConfigPath},
	}
	if !userOnly {
		layers = append(layers,
			configLayer{layerPolicy, filepath.Join(l.RepoRoot, NeutralConfigRelPath)},
			configLayer{layerHome, filepath.Join(l.RepoLayerDir, homeConfigName)},
			configLayer{layerHome, l.LocalConfigPath},
		)
	}
	if env := os.Getenv(ConfigPathEnv); env != "" {
		expanded, _ := fspath.ExpandUser(env)
		layers = append(layers, configLayer{layerEnv, filepath.Clean(expanded)})
	}
	if explicit != "" {
		layers = append(layers, configLayer{layerExplicit, explicit})
	}
	return layers, nil
}

// Load resolves the configuration for repoRoot, optionally layering an
// explicitly named file on top. An empty explicit means "none given".
//
// Layers, lowest precedence first: built-in defaults, the shareable
// user-global overlay ~/.lotan/overlay/config.toml, the machine-local
// user-global ~/.lotan/config.toml (Layout.UserConfigPath), the root's
// committed policy (.agents/lotan.toml), the shareable per-repository
// overlay ~/.lotan/overlay/repos/<key>/config.toml, the home-local layer
// (Layout.LocalConfigPath), $LOTAN_CONFIG, then explicit (see
// Layout.LayerPaths). The default state directory is
// Layout.DefaultStateDir. Before any layer is read, Load resolves the layout
// and refuses while legacy per-checkout state exists (CheckLegacy), so no
// path activates beside it and nothing falls back to the repository-local
// .scheduler directory.
//
// A layer that exists but is unreadable or invalid is an error, never a
// silent fall back to defaults: a typo'd config that degrades quietly is how
// a fleet ends up running policy nobody wrote.
func Load(repoRoot, explicit string) (Config, error) {
	return LoadWithOptions(repoRoot, explicit, LoadOptions{})
}

// LoadOptions tunes LoadWithOptions. The zero value is exactly Load.
type LoadOptions struct {
	// TolerateUnreadableHome treats a permission error (EPERM/EACCES) on the user-global
	// ~/.shachar/config.toml and the home-local ~/.shachar/repos/<key>/config.toml as an absent
	// layer, and skips the tier-binding validation that reads the rest of ~/.shachar. It is for
	// the worker-invoked CLI subcommands, which run inside an OS sandbox that hides ~/.shachar and
	// never consume tier bindings. Symlinks, foreign owners, bad modes, malformed TOML and
	// committed-layer violations stay fatal.
	TolerateUnreadableHome bool
}

// LoadWithOptions is Load with opts; see LoadOptions.
func LoadWithOptions(repoRoot, explicit string, opts LoadOptions) (Config, error) {
	layout, worktrees, err := resolveLayout(repoRoot)
	if err != nil {
		return Config{}, err
	}
	if err := checkLegacyWith(layout, worktrees); err != nil {
		return Config{}, err
	}
	layers, err := layout.layers(explicit)
	if err != nil {
		return Config{}, err
	}
	return loadLayers(layout, layers, repoRoot, opts, false)
}

// LoadUser resolves the configuration from the user-global layers only: the shareable and
// machine-local user config files under home's private root, then $LOTAN_CONFIG and explicit.
// It never discovers, resolves or reads a repository: no committed policy, no per-repository
// layer, no legacy-state guard and no tier-reference validation, which needs a repository's
// tier layers. Relative state_dir values resolve against home. It reads, never creates. It is
// what a command running in the user scope regardless of its working directory reads.
func LoadUser(home, explicit string, opts LoadOptions) (Config, error) {
	layout := UserLayout(home)
	layers, err := layout.layersFor(explicit, true)
	if err != nil {
		return Config{}, err
	}
	return loadLayers(layout, layers, home, opts, true)
}

// loadLayers decodes layers over the defaults and validates the result. userOnly skips the
// tier-reference validation, which reads layers of a repository.
func loadLayers(layout Layout, layers []configLayer, repoRoot string, opts LoadOptions, userOnly bool) (Config, error) {
	var err error
	cfg := DefaultConfig(repoRoot)
	cfg.StateDir = layout.DefaultStateDir
	var unknown []unknownKey
	orchestratorPersonaLayer, researchPersonaLayer := "", ""
	selectionModeLayer := ""
	var usageLayers usageKeyLayers
	workerHarnessLayer, workerHarnessesLayer := "", ""
	var supervisorSeen supervisorDefinedKeys
	// policyInfo identifies the committed policy file by the descriptor its bytes were read from,
	// so an environment or explicit layer that is an alias of it (a symlink or hardlink) is still
	// held to the committed-only refusals, and so the identity cannot drift from the bytes. The
	// policy descriptor stays open for the whole load: while it is, its device and inode cannot be
	// recycled for another file, so an identity comparison cannot be fooled by a replace-and-reuse.
	var policyInfo os.FileInfo
	policyPath := policyLayerPath(layers)
	var telemetry telemetryEnabledGuard
	for _, layer := range layers {
		path := layer.path
		// The path-level samples bracket the read: they are only ever additional ways to be found
		// an alias of the policy (the classification is the descriptor's identity first).
		before := samplePolicyPath(layer, policyPath)
		read, ok, err := readLayerWith(layout, layer, layer.kind == layerPolicy, opts.TolerateUnreadableHome)
		if err != nil {
			return Config{}, err
		}
		after := samplePolicyPath(layer, policyPath)
		if layer.kind == layerPolicy {
			if ok {
				policyInfo = read.info
				defer func() { _ = read.file.Close() }()
			} else {
				policyInfo = nil
			}
		}
		if !ok {
			continue
		}
		if before.layerCanon != after.layerCanon {
			return Config{}, errs.Configf("%s: the layer's path changed while the configuration was loading; try again", path)
		}
		telemetryBefore := cfg.Telemetry.Enabled
		md, layerUnknown, committed, err := processConfigLayer(&cfg, layer, read, policyInfo, before, after, repoRoot)
		if err != nil {
			return Config{}, err
		}
		if md.IsDefined("telemetry", "enabled") {
			cfg.Telemetry.Enabled = telemetry.resolve(layer.kind, committed, telemetryBefore, cfg.Telemetry.Enabled)
		}
		unknown = append(unknown, layerUnknown...)
		// A committed layer never defines [supervisor]: it is refused before decode.
		supervisorSeen.observe(md, path)
		if md.IsDefined("prompts", "supervisor") {
			cfg.Prompts.supervisorDefault = false
		}
		if md.IsDefined("prompts", "worker") {
			cfg.Prompts.workerDefault = false
		}
		// The last layer that sets it is the one a refusal names.
		if md.IsDefined("selection", "mode") {
			selectionModeLayer = path
		}
		if md.IsDefined("worker", "orchestrator_persona") {
			orchestratorPersonaLayer = path
		}
		if md.IsDefined("worker", "research_persona") {
			researchPersonaLayer = path
		}
		if md.IsDefined("top_tier", "tier") {
			cfg.TopTier.TierSet = true
		}
		if md.IsDefined("worker", "harness") {
			workerHarnessLayer = path
		}
		if md.IsDefined("worker", "harnesses") {
			workerHarnessesLayer = path
		}
		if md.IsDefined("usage", "mode") {
			usageLayers.mode = path
		}
		if md.IsDefined("usage", "agy_fallback") {
			usageLayers.agyFallback = path
		}
		if md.IsDefined("usage", "auth_key") {
			usageLayers.authKey = path
		}
		if md.IsDefined("usage", "auth_keys") {
			usageLayers.authKeys = path
		}
	}

	// The policy must still be the file whose identity the classification above used. A policy
	// replaced while loading could have let an alias load the new bytes as operator input.
	if policyPath != "" {
		if err := requirePolicyUnchanged(policyPath, policyInfo); err != nil {
			return Config{}, err
		}
	}

	if err = reconcileWorkerHarnesses(&cfg.Worker, workerHarnessLayer, workerHarnessesLayer); err != nil {
		return Config{}, err
	}

	if raw := os.Getenv(WorkerCmdEnv); raw != "" {
		words, err := shlexSplit(raw)
		if err != nil {
			return Config{}, errs.Configf("%s could not be split into an argv: %v", WorkerCmdEnv, err)
		}
		cfg.Worker.Command = StringList(words)
	}

	// Legacy admission is unreachable: an unset mode and an explicit "legacy"
	// both resolve to drains, and the retired keys are warned and cleared in
	// every configuration. The last layer that set the mode is the one the
	// legacy warning names.
	if cfg.Selection.Mode == SelectionModeLegacy {
		// Diagnostics are best-effort; the operation outcome is reported separately.
		_, _ = fmt.Fprintf(retiredKeyWarnings, "%s: warning: [selection] mode = \"legacy\" is retired and ignored; drains mode applies\n", selectionModeLayer)
	}
	cfg.Selection.Mode = SelectionModeDrains
	normalizeDrains(&cfg)
	reconcileSupervisorPlugins(&cfg.Supervisor, supervisorSeen)
	reconcileSupervisorRuntime(&cfg.Supervisor.Runtime, supervisorSeen)

	cfg, err = validate(cfg, unknown, repoRoot, orchestratorPersonaLayer, researchPersonaLayer, usageLayers)
	if err != nil {
		return Config{}, err
	}
	if opts.TolerateUnreadableHome || userOnly {
		return cfg, nil
	}
	if err = validateTierRefs(cfg, tierLoadOptions(layout, repoRoot), usageLayers.authKeys); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// processConfigLayer decodes one layer into cfg and reports its metadata, its unknown keys and
// whether it was held to the committed-only refusals.
func processConfigLayer(cfg *Config, layer configLayer, read layerRead, policyInfo os.FileInfo, before, after pathSample, repoRoot string) (toml.MetaData, []unknownKey, bool, error) {
	path := layer.path
	source := read.data
	committed := isCommittedLayer(layer, read.info, policyInfo, before, after)
	if err := refuseByteOrderMark(source, path); err != nil {
		return toml.MetaData{}, nil, false, err
	}
	var top map[string]toml.Primitive
	// DECODER LIMITS, recorded here because this is where they happen:
	// they are the places BurntSushi/toml refuses well-formed-looking
	// input, not this package's logic. Closing them would mean a second
	// TOML decoder for edge-case inputs, which is not worth its
	// dependency (see
	// .agents/docs/decisions/shachar-go-dependencies.md):
	//
	//   - AN INTEGER TOO LARGE FOR int64 (max_panes =
	//     99999999999999999999999) is refused: BurntSushi reports a
	//     decode error, and because it happens at DECODE time the
	//     message names this FILE rather than the key — the one refusal
	//     in this package that cannot point at the setting. It is a
	//     refusal of a value no real config carries, in the safe
	//     direction, so it is documented rather than worked around.
	//   - A FLOAT TOO LARGE FOR float64 (1e400) is refused too, and TOML
	//     DATES inside array fields are stringified with the HOST's
	//     timezone, so a test over them would pass or fail depending on
	//     the machine. Do not write one.
	//   - AN INTEGER WITH |n| >= 2^53 FOR A FLOAT KEY
	//     (min_memory_available_mb = 9007199254740993) is refused
	//     (decode.go's D6). BurntSushi caps exact
	//     integer-to-float conversion at 2^53-1; the refusal names the
	//     key. Safe direction again, on a value no real config carries.
	md, err := toml.Decode(string(source), &top)
	if err != nil {
		return toml.MetaData{}, nil, false, errs.Configf("%s: %s", path, tomlFailure(err))
	}
	if md.IsDefined("worker", "harness") && committed {
		return toml.MetaData{}, nil, false, errs.Configf("%s: [worker] harness is local-only; set it in the local layer (see shachar config --paths)", path)
	}
	// Retired keys are collected first, so a committed one keeps its warning
	// and is ignored rather than refused as local-only.
	retired := warnRetiredUsageKeys(md, path)
	maps.Copy(retired, warnRetiredUsageEnabled(md, path))
	maps.Copy(retired, warnRetiredWorkerKeys(md, path))
	maps.Copy(retired, warnRetiredTopTier(md, path))
	// The tracker shape, host and port are read only from the user layers (as
	// ReadTrackerIdentity reads them); anywhere else, and server_database anywhere, they are
	// retired: warned about, skipped by the refusals below and kept out of cfg.
	identityLayer := isTrackerIdentityLayer(layer.kind, committed)
	maps.Copy(retired, warnRetiredTrackerKeys(md, path, identityLayer))
	maps.Copy(retired, warnRetiredRepoTable(md, path))
	warnMisplacedLifecycleTables(md, path, committed)
	// [[fleets]] and [fleet] are retired tables: nothing under them is an
	// unknown key. Their own warning is normalizeDrains's, below.
	retired["fleets"] = true
	retired["fleet"] = true
	if committed {
		if err := refuseCommittedUsageCredentials(md, path); err != nil {
			return toml.MetaData{}, nil, false, err
		}
		if err := refuseCommittedTelemetry(md, path); err != nil {
			return toml.MetaData{}, nil, false, err
		}
		if err := refuseCommittedNonAllowlisted(md, path, retired); err != nil {
			return toml.MetaData{}, nil, false, err
		}
	}
	unknown := unknownKeys(md, path, retired)
	if err := decodeLayer(cfg, md, top, path, repoRoot, committed, identityLayer); err != nil {
		return toml.MetaData{}, nil, false, err
	}
	if committed {
		if err := refuseCommittedPromptPaths(cfg.Prompts, md, path); err != nil {
			return toml.MetaData{}, nil, false, err
		}
	}
	if md.IsDefined("worker", "harness") {
		if !slices.Contains(workerHarnessNames, cfg.Worker.Harness) {
			return toml.MetaData{}, nil, false, errs.Configf("%s: [worker] harness must be %s, not %q", path, quotedList(workerHarnessNames), cfg.Worker.Harness)
		}
	}
	if md.IsDefined("worker", "harnesses") {
		if err := validateHarnessList(cfg.Worker.Harnesses, path); err != nil {
			return toml.MetaData{}, nil, false, err
		}
	}
	if md.IsDefined("antigravity", "claude_review_order") {
		if err := validateClaudeReviewOrder(cfg.Antigravity.ClaudeReviewOrder, path); err != nil {
			return toml.MetaData{}, nil, false, err
		}
	}
	if family := cfg.Antigravity.DefaultFamily; md.IsDefined("antigravity", "default_family") && family != "gemini" && family != "claude" {
		return toml.MetaData{}, nil, false, errs.Configf("%s: [antigravity] default_family must be gemini or claude", path)
	}
	return md, unknown, committed, nil
}

// hasOtherNames reports whether the file info comes from a descriptor whose link count is above
// one. Anything that cannot say (no system-level stat) is treated as having other names.
func hasOtherNames(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return !ok || st.Nlink > 1
}

// layerOpenedHook, when non-nil, runs right after a layer's descriptor is opened and before it is
// examined, and may return a function that runs once the read is done. A test seam: it lets a
// test change the files around an open deterministically.
var layerOpenedHook func(path string) (done func())

// pathSample is one look at where a layer and the policy sit by path: the policy's stat and the
// two canonical paths (empty when they cannot be resolved).
type pathSample struct {
	policy                  os.FileInfo
	layerCanon, policyCanon string
}

// samplePolicyPath takes a pathSample for a layer. Only environment and explicit layers are ever
// compared with the policy, so the others sample nothing.
func samplePolicyPath(layer configLayer, policyPath string) pathSample {
	if layer.kind != layerEnv && layer.kind != layerExplicit {
		return pathSample{}
	}
	var sample pathSample
	if info, err := os.Stat(policyPath); err == nil {
		sample.policy = info
	}
	sample.layerCanon, _ = filepath.EvalSymlinks(layer.path)
	sample.policyCanon, _ = filepath.EvalSymlinks(policyPath)
	return sample
}

// isCommittedLayer reports whether layer is held to the committed-only refusals: the policy
// itself, or an environment/explicit layer that is the same file as the policy. The decision is
// made on the identity (device and inode) of the very descriptor the layer's bytes came from,
// compared with the identity of the descriptor the policy was read from; the path-level samples
// taken before and after the read add further ways to be found an alias (the policy replaced
// meanwhile, or the same canonical path) and never a way to be exonerated. The home layer never is
// committed: it lives outside the repository and is trusted by validation. layerInfo is the
// layer's opened descriptor's stat; policyInfo is the policy's, nil when it was absent.
func isCommittedLayer(layer configLayer, layerInfo, policyInfo os.FileInfo, samples ...pathSample) bool {
	switch layer.kind {
	case layerPolicy:
		return true
	case layerHome, layerUserGlobal:
		return false
	}
	if layerInfo != nil && policyInfo != nil && os.SameFile(layerInfo, policyInfo) {
		return true
	}
	// A file with more than one name may be a hardlink to the tracked policy, under a name that
	// path sampling cannot be relied on to see (the policy path can point at the inode only while
	// the layer is being read). The descriptor itself says it has another name: hold it to the
	// committed-only refusals rather than trust a link count of one it does not have.
	if layerInfo != nil && hasOtherNames(layerInfo) {
		return true
	}
	for _, sample := range samples {
		if layerInfo != nil && sample.policy != nil && os.SameFile(layerInfo, sample.policy) {
			return true
		}
		if sample.layerCanon != "" && sample.layerCanon == sample.policyCanon {
			return true
		}
	}
	return false
}

// requirePolicyUnchanged refuses when the policy path no longer names the file the load read it
// from (or exists now though it was absent): the layer classification was made against another
// file than the one on disk.
func requirePolicyUnchanged(path string, loaded os.FileInfo) error {
	now, err := os.Stat(path)
	switch {
	case loaded == nil && (err != nil || !now.Mode().IsRegular()):
		return nil
	case loaded == nil:
		return errs.Configf("%s: the committed policy appeared while the configuration was loading; try again", path)
	case err != nil || !os.SameFile(now, loaded):
		return errs.Configf("%s: the committed policy changed while the configuration was loading; try again", path)
	}
	return nil
}

// readLayer returns a layer's bytes; ok=false means the layer is absent and contributes nothing.
//
// The home layer is opened through the private-path validator (an absent one is normal only on
// ENOENT; anything unsafe is an error). For the others a missing or non-regular file is the normal
// case for the committed policy and the environment-named layer — most repositories have no local
// override — but FATAL for an explicit one: it was named on purpose, and silently ignoring it
// would run the wrong configuration under the operator's nose.
//
// A layer inside a directory the process may not READ (an unprivileged run with
// LOTAN_CONFIG=~root/c.toml) lands in the skipped case too: os.Stat returns an error
// and this skips the layer rather than taking the process down.
func readLayer(layout Layout, layer configLayer, keepOpen bool) (read layerRead, ok bool, err error) {
	return readLayerWith(layout, layer, keepOpen, false)
}

// readLayerWith is readLayer; tolerateUnreadableHome additionally treats a permission error
// opening a home layer as absent (see LoadOptions.TolerateUnreadableHome).
func readLayerWith(layout Layout, layer configLayer, keepOpen, tolerateUnreadableHome bool) (read layerRead, ok bool, err error) {
	if layer.kind == layerHome || layer.kind == layerUserGlobal {
		open := openHomePath
		if layer.kind == layerUserGlobal {
			open = openUserGlobalPath
		}
		f, err := open(layer.path, tolerateUnreadableHome)
		if err != nil || f == nil {
			return layerRead{}, false, err
		}
		defer func() { _ = f.Close() }()
		info, err := f.Stat()
		if err != nil {
			return layerRead{}, false, errs.Configf("%s: %v", layer.path, err)
		}
		data, err := io.ReadAll(f)
		if err != nil {
			return layerRead{}, false, errs.Configf("%s: %v", layer.path, err)
		}
		return layerRead{data: data, info: info}, true, nil
	}
	absent := func() (layerRead, bool, error) {
		if layer.kind == layerExplicit {
			return layerRead{}, false, errs.Configf("config file not found: %s", layer.path)
		}
		return layerRead{}, false, nil
	}
	// One descriptor serves identification, type check and read, so the identity the committed-only
	// classification compares is the identity of the bytes that get decoded. O_NONBLOCK keeps a
	// FIFO at the path from hanging the open; it does nothing to a regular file.
	f, err := os.OpenFile(layer.path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		if _, serr := os.Stat(layer.path); serr != nil {
			return absent()
		}
		return layerRead{}, false, errs.Configf("%s: %v", layer.path, err)
	}
	closeIt := true
	defer func() {
		if closeIt {
			_ = f.Close()
		}
	}()
	if layerOpenedHook != nil {
		if done := layerOpenedHook(layer.path); done != nil {
			defer done()
		}
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return absent()
	}
	// Read the bytes and decode the string, rather than DecodeFile, so
	// the bytes can be inspected before they are parsed. See refuseByteOrderMark.
	data, err := io.ReadAll(f)
	if err != nil {
		return layerRead{}, false, errs.Configf("%s: %v", layer.path, err)
	}
	if keepOpen {
		closeIt = false
		return layerRead{data: data, info: info, file: f}, true, nil
	}
	return layerRead{data: data, info: info}, true, nil
}

// layerRead is a layer's bytes with the identity of the descriptor they were read from. file is
// that descriptor, still open, only when the caller asked to keep it.
type layerRead struct {
	data []byte
	info os.FileInfo
	file *os.File
}

// openHomePath opens a per-repository home-side config layer (<RepoLayerDir>/config.toml or
// <RepoDir>/config.toml) through the private-path validator: a regular, single-link,
// owner-owned 0600 file reached without a symlink.
func openHomePath(path string, tolerateUnreadable bool) (*os.File, error) {
	f, err := fspath.OpenPrivateRegular(path)
	if err == nil {
		return f, nil
	}
	if errors.Is(err, fs.ErrNotExist) || (tolerateUnreadable && errors.Is(err, fs.ErrPermission)) {
		return nil, nil
	}
	return nil, errs.Configf("%s: refusing the home-local config layer: %v", path, err)
}

// LifecycleOwnedTables are the top-level tables owned by lifecycle.toml rather than a config
// layer. When any appears in a config layer, loading warns once per layer and still loads.
var LifecycleOwnedTables = []string{
	"quality_gates",
	"prepare",
	"terminal_gate",
	"handoff",
	"deploy_adapter",
	"security_trigger",
	"package_owners",
	"review",
	"hooks",
	"release",
	"acceptance",
	"spec_tests",
	"architecture",
	"ux",
}

// MisplacedLifecycleTables returns the lifecycle-owned top-level table names defined in md, in
// canonical order.
func MisplacedLifecycleTables(md toml.MetaData) []string {
	var found []string
	for _, name := range LifecycleOwnedTables {
		if md.IsDefined(name) {
			found = append(found, name)
		}
	}
	return found
}

// warnMisplacedLifecycleTables writes one warning line per layer to retiredKeyWarnings when
// the config layer defines any lifecycle-owned top-level table, naming the table(s) and
// lifecycle.toml. Never a load error.
func warnMisplacedLifecycleTables(md toml.MetaData, path string, committed bool) {
	found := MisplacedLifecycleTables(md)
	if len(found) == 0 {
		return
	}
	target := "lifecycle.toml"
	if committed {
		target = ".agents/lifecycle.toml"
	}
	if len(found) == 1 {
		_, _ = fmt.Fprintf(retiredKeyWarnings,
			"%s: warning: %s: [%s] belongs in %s, not a config layer; move it there (ignored here)\n",
			Program, path, found[0], target)
		return
	}
	_, _ = fmt.Fprintf(retiredKeyWarnings,
		"%s: warning: %s: lifecycle tables %s belong in %s, not a config layer; move them there (ignored here)\n",
		Program, path, strings.Join(found, ", "), target)
}

// warnRetiredRepoTable writes one warning line per layer to retiredKeyWarnings
// when the config layer defines the retired [repo] table, and returns "repo" as
// consumed so unknownKeys and refuseCommittedNonAllowlisted skip [repo] and any
// key below it. Never a load error.
func warnRetiredRepoTable(md toml.MetaData, path string) map[string]bool {
	if !md.IsDefined("repo") {
		return map[string]bool{}
	}
	// Diagnostics are best-effort; the load outcome is reported separately.
	_, _ = fmt.Fprintf(retiredKeyWarnings,
		"%s: warning: %s: [repo] is retired and ignored (install scope is detected automatically); remove it\n",
		Program, path)
	return map[string]bool{"repo": true}
}

// localOnlyUsageKeys are the [usage] keys that decide WHERE the subscription
// credential store is read from and which entry of it is read. They may only be set in a
// layer that is not shared through git (the local override, the env-named
// layer, an explicit file): a one-line change to the committed policy, once
// merged and fast-forwarded into a running conductor, must not be able to
// redirect a credential every fleet on the repository holds. auth_keys,
// provider_weights, discover_accounts and mode are deliberately absent (they
// choose among entries of the store the local layer names, weigh them, narrow
// which are polled, or pick the billing mode; none can redirect a
// credential). The local
// override is itself only trusted while git does not track it (see
// refuseTrackedLocalLayer).
var localOnlyUsageKeys = []string{"auth_file", "auth_key"}

// refuseCommittedUsageCredentials refuses a committed layer (path, with its
// metadata md) whose [usage] table sets any of localOnlyUsageKeys, in any
// spelling TOML allows: a [usage] table, a dotted usage.auth_file key or an
// inline table, whatever the value's type. It runs before anything in the
// layer is decoded. A [usage] that is not a table is left for the decoder to
// report as a type error; a case variant (AUTH_FILE) is not a credential key
// here, and is refused as an unknown key before Load returns.
func refuseCommittedUsageCredentials(md toml.MetaData, path string) error {
	for _, key := range localOnlyUsageKeys {
		if md.IsDefined("usage", key) {
			return errs.Configf(
				"%s: usage.%s may only be set in the local layer (%s), not in the committed %s",
				path, key, LocalLayerName, NeutralConfigRelPath)
		}
	}
	return nil
}

// localLayerWarnings receives refuseTrackedLocalLayer's fail-open warning. Replaceable only for tests; it is
// process stderr because internal/config cannot journal (internal/store imports it), the same sink
// internal/health uses for a journal it cannot write.
var localLayerWarnings io.Writer = os.Stderr

// warnLocalLayerUnchecked writes the one-line fail-open warning. The write
// error is deliberately ignored, as in internal/health record(): a failing
// stderr must not become a reason Load fails.
func warnLocalLayerUnchecked(path, reason string) {
	_, _ = fmt.Fprintf(localLayerWarnings,
		"%s: warning: %s: loading the local layer without confirming git does not track %s/ (%s)\n",
		Program, path, LocalConfigRelDir, reason)
}

// refuseTrackedLocalLayer refuses the local layer (path) while git tracks an
// entry that a filesystem resolves to <repoRoot>/LocalConfigRelDir.
// It reports confirmed = true only when git ran, the root is a work tree and
// the listing came back with no folding entry; every fail-open branch below
// returns (false, nil), which ValidateLegacyConfigSource and
// ValidateLegacyStateSource refuse.
//
// Invariant: the local layer must not be git-controlled. .gitignore only keeps
// it out of the repository until someone force-adds it, and a fast-forward
// (refresh's or anyone's pull) silently replaces the operator's file with the
// committed one.
//
// The query is over ENTRIES at repoRoot's depth (a directory, or a symlink or
// file named like it), not `ls-files --error-unmatch` on the file: a tracked `.scheduler`
// symlink to a tracked directory makes the file-level query exit 1 while
// os.Stat follows the link.
//
// It lists the whole index from the work-tree top, not from repoRoot: when
// repoRoot is a subdirectory, every parent component between the top and
// repoRoot is folded too, because on a case-insensitive filesystem a tracked
// SUB/.scheduler/ is the sub/.scheduler/ Load reads (tevel-m9zu6.149). One
// rev-parse (LocalConfigProbeArgv) answers both "is this a work tree" and
// "where below the top", and a work tree whose position it cannot state is
// refused like a failed listing. It applies FoldsOntoLocalConfigDir, the predicate
// shared with the merge-time CI guard
// TestTheRepositoryTracksNothingUnderTheLocalLayerDir, because git's `:(icase)`
// pathspec folds ASCII only (tevel-m9zu6.138 N1) while filesystems also fold
// Unicode, ignore invisible characters, trailing dots/spaces, and 8.3 names.
//
// Fail-open covers "git cannot answer", and warns once on stderr
// (localLayerWarnings) before returning nil. That is git not on PATH
// (the probe failed to start AND exec.LookPath finds no git: process.Run
// reports a start failure, a timeout and a capture overflow alike as rc 127,
// so the lookup is what tells "never started" apart), repoRoot not inside a
// git work tree (neither has a committed copy git could
// have planted), and git refusing the repository under safe.directory (dubious
// ownership). The last CAN be a real repository with a planted tracked
// .scheduler; it still fails open because refusing would reject every
// repository git will not open for this uid, and the stderr warning makes the
// unchecked load visible (tevel-m9zu6.145 L2). A probe that reports rc 127
// while git IS on PATH -- a rev-parse that could not start, timed out,
// overflowed the capture cap or exited 127 -- is refused like a failed listing (tevel-m9zu6.150): git was there and
// did not answer, which is not evidence of an absent repository. Once git has confirmed a work tree, the listing must
// succeed and come back with no folding entry; any other result — a non-zero
// exit, or output too large to capture (process.Run kills it and reports a
// failure) — is refused, because an unconfirmed answer is not evidence the
// layer is untracked; a repository whose listing overflows process.Run's
// capture cap is therefore refused (fail-closed). The merge-time CI guard is
// the second line.
//
// KNOWN RESIDUAL (tevel-m9zu6.145 L1): there is a window between the listing
// and Load's os.ReadFile; a concurrent fast-forward by ANOTHER process can
// replace the file inside it. A post-read re-check would not close it, because
// git writes worktree files before it rewrites the index; closing it needs
// index.lock awareness, which would add a transient refusal whenever any git
// command holds the lock. The conductor's own refresh→reload is sequential, so
// it never Loads mid-merge. Left documented, not fixed.
//
// The message names only the first offending entry (from the work-tree top), %+q-escaped
// (ASCII only, so no control or format character reaches a terminal); it never
// carries git's output, file contents, or paths below that entry.
func refuseTrackedLocalLayer(repoRoot, path string) (bool, error) {
	probeArgv := LocalConfigProbeArgv(repoRoot)
	probe, err := process.Default.Run(probeArgv, process.Options{NoCheck: true, Env: GitEnv()})
	switch {
	case err != nil || probe.ReturnCode == runFailureReturnCode:
		return false, refuseUnansweredProbe(path, probeArgv[0])
	case !probe.OK():
		warnLocalLayerUnchecked(path, "git does not treat the repository root as a work tree: "+
			"not a git repository, or refused by safe.directory")
		return false, nil
	}
	where, ok := ParseLocalConfigProbe(probe.Stdout)
	if ok && !where.InsideWorkTree {
		warnLocalLayerUnchecked(path, "the repository root is inside a git directory, not a work tree")
		return false, nil
	}
	entries, listed := listTrackedLocalConfigDirEntries(repoRoot, where, ok)
	if !listed {
		return false, errs.Configf(
			"%s: refusing the local layer — could not confirm git does not track %s/ in this repository "+
				"(`git ls-files -z` failed, or `git rev-parse` did not state where the repository root sits in the work tree). The local layer is the only home for [worker] command, "+
				"usage.auth_file/auth_key and [telemetry], so it is loaded only once git confirms nothing tracked "+
				"resolves to %s/", path, LocalConfigRelDir, LocalConfigRelDir)
	}
	if len(entries) == 0 {
		return true, nil
	}
	others := ""
	if len(entries) > 1 {
		plural := "ies"
		if len(entries) == 2 {
			plural = "y"
		}
		others = fmt.Sprintf(" (and %d other such entr%s)", len(entries)-1, plural)
	}
	return false, errs.Configf(
		"%s: refusing the local layer — git tracks %+q%s, an entry that this or another filesystem "+
			"resolves to %s/ under the repository root (letter case, Unicode case folding, invisible characters, trailing dots or spaces, or "+
			"an 8.3 short name). The local layer is the only home for [worker] command, "+
			"usage.auth_file/auth_key and [telemetry], so a tracked one would let a merged commit set them for every "+
			"fleet that pulls it. Check this file before trusting it — a fast-forward replaces an ignored local "+
			"file without asking — and remove that entry from the repository (`git rm -r --cached` on it, "+
			"committed)", path, entries[0], others, LocalConfigRelDir)
}

// runFailureReturnCode is the ReturnCode process.Run reports for a command
// that failed to start, timed out, or overflowed its capture cap.
const runFailureReturnCode = 127

// refuseUnansweredProbe handles a work-tree probe that process.Run reported
// as a failure (rc 127, or an error). That one code covers a start failure, a
// timeout and a capture overflow alike, so exec.LookPath on git (gitName)
// separates them: not on PATH is the fail-open "git could not be run" (it
// warns and returns nil); on PATH, git was there and did not answer, which is
// refused like a failed listing (tevel-m9zu6.150).
func refuseUnansweredProbe(path, gitName string) error {
	if _, err := exec.LookPath(gitName); err != nil {
		warnLocalLayerUnchecked(path, "git could not be run")
		return nil
	}
	return errs.Configf(
		"%s: refusing the local layer — could not confirm git does not track %s/ in this repository "+
			"(git is on PATH but `git rev-parse` did not answer: it could not start, timed out, overflowed the capture cap, or exited 127). "+
			"The local layer is the only home for [worker] command, usage.auth_file/auth_key and [telemetry], "+
			"so it is loaded only once git confirms nothing tracked resolves to %s/", path, LocalConfigRelDir, LocalConfigRelDir)
}

// listTrackedLocalConfigDirEntries runs the shared listing from the work-tree
// top and returns the entries folding onto repoRoot's local layer dir. listed
// is false -- an unconfirmed answer the caller refuses -- when the probe's
// position was not stated (probed is false) or the listing did not succeed.
func listTrackedLocalConfigDirEntries(repoRoot string, where LocalConfigProbe, probed bool) (entries []string, listed bool) {
	if !probed {
		return nil, false
	}
	result, err := process.Default.Run(LocalConfigListingArgv(repoRoot, where.CDUp), process.Options{NoCheck: true, Env: GitEnv()})
	if err != nil || !result.OK() {
		return nil, false
	}
	return TrackedLocalConfigDirEntries(result.Stdout, where.Prefix), true
}

// requireExpandableConfigEnv refuses a $LOTAN_CONFIG whose leading
// "~name" cannot be expanded. Only "~" and "~/..." expand
// (fspath.ExpandUser); every other leading "~name" is refused, even one that
// names a real account.
//
// It duplicates LayerPaths' read of the variable on purpose. LayerPaths
// returns []string — a signature later packages are built against — so it
// has nowhere to put this failure, and silently leaving the path unexpanded
// would turn an unusable value into a layer that is quietly skipped: no
// error, and configuration that never loaded.
func requireExpandableConfigEnv() error {
	env := os.Getenv(ConfigPathEnv)
	if env == "" {
		return nil
	}
	if _, ok := fspath.ExpandUser(env); !ok {
		return errs.Configf(
			"%s names a home directory that cannot be resolved: %q — only "+
				"\"~\" and \"~/...\" are expanded", ConfigPathEnv, env)
	}
	return nil
}

// refuseByteOrderMark rejects a config file beginning with a UTF-8 BOM.
//
// BurntSushi silently eats a leading BOM and parses the file, whereas a TOML
// reader should refuse it as an invalid statement at line 1. A Windows editor
// produces a BOM by default, so it is refused HERE — in this package's own
// code, before the decoder ever sees the bytes.
//
// The message has the shape "<path>: <complaint>"; the tail says what the decoder cannot, because a
// reader who has just been told their file has an invalid statement at
// column 1 will not otherwise guess that the offending character is
// invisible.
func refuseByteOrderMark(source []byte, path string) error {
	if !bytes.HasPrefix(source, []byte{0xEF, 0xBB, 0xBF}) {
		return nil
	}
	return errs.Configf(
		"%s: Invalid statement (at line 1, column 1) — the file begins with a "+
			"UTF-8 byte-order mark, which is not a TOML statement; save it as "+
			"UTF-8 without a BOM", path)
}

// validate checks a Config every layer has been decoded into, reporting the
// first of unknown (each layer's unknownKeys, in layer order) that belongs to
// a section as that section's first step.
//
// THE ORDER OF THE STEPS BELOW IS NOT ARBITRARY: it decides which refusal an operator with two mistakes in
// one file sees first. Keep it. (state_dir, the first step, has no step
// here: it is resolved per layer, in decodeLayer, and so is refused before
// any of these. So is every decode-phase type error — see decode.go's D4.)
//
// orchestratorPersonaLayer is the path of the last layer that set [worker]
// orchestrator_persona, "" when none did; its refusal names it.
// researchPersonaLayer is the same for [worker] research_persona.
func validate(cfg Config, unknown []unknownKey, repoRoot, orchestratorPersonaLayer, researchPersonaLayer string, usageLayers usageKeyLayers) (Config, error) {
	refuseUnknown := func(section string) error {
		for _, u := range unknown {
			if u.section == section {
				return errs.Configf("%s: unknown key %q", u.path, u.key)
			}
		}
		return nil
	}
	var err error

	if err = refuseUnknown("selection"); err != nil {
		return Config{}, err
	}
	if cfg.PollIntervalSeconds, err = RequireSleepSeconds(cfg.PollIntervalSeconds, "poll_interval_seconds"); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("zellij"); err != nil {
		return Config{}, err
	}
	if _, err = RequireSessionName(cfg.Zellij.Session, "[zellij] session"); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("multiplexer"); err != nil {
		return Config{}, err
	}
	if cfg.Multiplexer, err = validateMultiplexer(cfg.Multiplexer); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("antigravity"); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("worker"); err != nil {
		return Config{}, err
	}
	if err = validateWorkerHarnesses(cfg.Worker); err != nil {
		return Config{}, err
	}
	if err = validateLimits(cfg.Worker.Limits); err != nil {
		return Config{}, err
	}
	if err = validateOrchestratorPersona(cfg.Worker.OrchestratorPersona, orchestratorPersonaLayer); err != nil {
		return Config{}, err
	}
	if err = validateResearchPersona(cfg.Worker.ResearchPersona, researchPersonaLayer); err != nil {
		return Config{}, err
	}
	if err = validateEnvPolicy(cfg.Worker.EnvPolicy); err != nil {
		return Config{}, err
	}
	if err = validateWorkerEnvDeny(cfg.Worker); err != nil {
		return Config{}, err
	}
	if err = validateSandbox(cfg.Worker.Sandbox); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("worktree"); err != nil {
		return Config{}, err
	}
	if err = validateWorktree(cfg.Worktree); err != nil {
		return Config{}, err
	}
	if err = validateEpicBranchTemplate(cfg.Worktree.EpicBranchTemplate); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("guardrails"); err != nil {
		return Config{}, err
	}
	if cfg.Guardrails, err = validateGuardrails(cfg.Guardrails); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("reap"); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("reload"); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("refresh"); err != nil {
		return Config{}, err
	}
	if cfg.Refresh, err = validateRefresh(cfg.Refresh); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("tracker"); err != nil {
		return Config{}, err
	}
	if cfg.Tracker, err = validateTracker(cfg.Tracker); err != nil {
		return Config{}, err
	}
	if err = validateTrackerExternal(cfg.Tracker.External); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("stall"); err != nil {
		return Config{}, err
	}
	if cfg.Stall, err = validateStall(cfg.Stall); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("compact"); err != nil {
		return Config{}, err
	}
	if cfg.Compact, err = validateCompact(cfg.Compact); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("prompts"); err != nil {
		return Config{}, err
	}
	if err = validatePrompts(cfg.Prompts, repoRoot); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("usage"); err != nil {
		return Config{}, err
	}
	if cfg.Usage, err = validateUsage(cfg.Usage, cfg.Worker.HarnessList(), repoRoot, usageLayers); err != nil {
		return Config{}, err
	}
	if err = validateAPIBudget(cfg.Usage.APIBudget); err != nil {
		return Config{}, err
	}
	if cfg.Worker.HasHarness(WorkerHarnessAgy) && cfg.Usage.APIBudget.HasCaps() {
		return Config{}, errs.Configf("usage.api_budget sets a spend cap, but worker.harnesses lists %q: agy is billed through the Antigravity subscription and cannot be metered, so a hard budget cannot be enforced; "+
			"remove the usage.api_budget caps or remove %q from worker.harnesses", WorkerHarnessAgy, WorkerHarnessAgy)
	}
	if err = refuseUnknown("update"); err != nil {
		return Config{}, err
	}
	if cfg.Update, err = validateUpdate(cfg.Update); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("telemetry"); err != nil {
		return Config{}, err
	}
	if cfg.Telemetry, err = validateTelemetry(cfg.Telemetry); err != nil {
		return Config{}, err
	}
	if cfg.Telemetry, err = validateTelemetryAttributes(cfg.Telemetry); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("spawn_budget"); err != nil {
		return Config{}, err
	}
	if cfg.SpawnBudget, err = validateSpawnBudget(cfg.SpawnBudget); err != nil {
		return Config{}, err
	}
	if err = refuseUnknown("top_tier"); err != nil {
		return Config{}, err
	}
	if cfg.TopTier, err = validateTopTier(cfg.TopTier); err != nil {
		return Config{}, err
	}
	return validateEnterprise(cfg, refuseUnknown)
}

// validateEnterprise validates the workstation and enterprise tables that have
// no older neighbour to sit beside, in a fixed order after every other step.
func validateEnterprise(cfg Config, refuseUnknown func(string) error) (Config, error) {
	var err error
	if err = refuseUnknown("server"); err != nil {
		return Config{}, err
	}
	if cfg.Server, err = validateServer(cfg.Server); err != nil {
		return Config{}, errs.Configf("%v", err)
	}
	for _, step := range []struct {
		section string
		check   func() error
	}{
		{"git", func() error { return validateGitPolicy(cfg.Git) }},
		{"forge", func() error { return validateForge(cfg.Forge) }},
		{"notifications", func() error { return validateNotifications(cfg.Notifications) }},
		{"supervisor", func() error { return validateSupervisor(cfg.Supervisor) }},
		{"disk", func() error { return validateDisk(cfg.Disk) }},
		{"release_pipeline", func() error { return validateReleasePipeline(cfg.ReleasePipeline) }},
	} {
		if err = refuseUnknown(step.section); err != nil {
			return Config{}, err
		}
		if err = step.check(); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}

// LoadMultiplexer resolves the [multiplexer] table from the user-global config
// file under home, for callers without a repository root (such as supervisor
// lifecycle commands invoked outside a repository). A missing file, or one
// without [multiplexer], yields DefaultMultiplexer.
func LoadMultiplexer(home string) (Multiplexer, error) {
	path := ServerConfigPath(home)
	data, ok, err := readUserGlobalLayer(path)
	if err != nil || !ok {
		return DefaultMultiplexer(), err
	}
	var top map[string]toml.Primitive
	md, err := toml.Decode(string(data), &top)
	if err != nil {
		return DefaultMultiplexer(), errs.Configf("%s: %s", path, tomlFailure(err))
	}
	mux := DefaultMultiplexer()
	if p, ok := top["multiplexer"]; ok {
		if err := md.PrimitiveDecode(p, &mux); err != nil {
			return DefaultMultiplexer(), decodeFailure(path, err)
		}
	}
	for _, u := range unknownKeys(md, path, nil) {
		if u.section == "multiplexer" {
			return DefaultMultiplexer(), errs.Configf("%s: unknown key %q", path, u.key)
		}
	}
	if mux, err = validateMultiplexer(mux); err != nil {
		return DefaultMultiplexer(), errs.Configf("%s: %v", path, err)
	}
	return mux, nil
}

func validateMultiplexer(section Multiplexer) (Multiplexer, error) {
	// Store the canonical name Parse returns ("HERDR" -> "herdr", "" ->
	// "auto"), so a consumer reading the field sees what Detect would.
	backend, err := multiplexer.Parse(section.Backend)
	if err != nil {
		return Multiplexer{}, errs.Configf("[multiplexer] backend must be one of %s, not %q", multiplexer.BackendNames(), section.Backend)
	}
	section.Backend = string(backend)
	if section.PanesPerTab < 1 {
		return Multiplexer{}, errs.Configf("[multiplexer] panes_per_tab must be at least 1, not %d", section.PanesPerTab)
	}
	if section.PanesPerTab > MaxPanesPerTab {
		return Multiplexer{}, errs.Configf("[multiplexer] panes_per_tab must be at most %d, not %d", MaxPanesPerTab, section.PanesPerTab)
	}
	if hasControl(section.Space) {
		return Multiplexer{}, errs.Configf("[multiplexer] space must not contain newlines or control characters")
	}
	section.Space = strings.TrimSpace(section.Space)
	return section, nil
}

// orchestratorPersonaPattern is the persona-name shape [worker]
// orchestrator_persona must have. It refuses empty strings, uppercase letters,
// '/', '_', whitespace and every control byte: Go's $ anchors at the end of
// the text.
var orchestratorPersonaPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// validateOrchestratorPersona refuses a [worker] orchestrator_persona that is
// not a persona name. layer is the path of the layer that set it; "" means
// the built-in default, which is always valid. A model ID (vendor/model) is
// refused precisely because the key names a persona whose bound model is
// looked up, never the model itself.
func validateOrchestratorPersona(value, layer string) error {
	if orchestratorPersonaPattern.MatchString(value) {
		return nil
	}
	if layer == "" {
		layer = "built-in default"
	}
	return errs.Configf(
		"%s: [worker] orchestrator_persona must match %q, not %q — it names a persona "+
			"(whose bound model and effort every Build pane starts on), never a model",
		layer, orchestratorPersonaPattern.String(), value)
}

// validateResearchPersona refuses a [worker] research_persona that is not a
// persona name, by the same rule as validateOrchestratorPersona. layer is the
// path of the layer that set it; "" means the built-in default.
func validateResearchPersona(value, layer string) error {
	if orchestratorPersonaPattern.MatchString(value) {
		return nil
	}
	if layer == "" {
		layer = "built-in default"
	}
	return errs.Configf(
		"%s: worker.research_persona must match %q, not %q — it names a persona "+
			"(whose bound model and effort every Research pane starts on), never a model",
		layer, orchestratorPersonaPattern.String(), value)
}

// validateLimits refuses what the decoder's type discipline cannot catch on
// its own.
//
// The decoder already rejects a wrong TYPE (a string where a bool or int
// belongs) and validate an unknown key; what is left is values that
// type-check but are nonsense at the decision site, and those are refused
// HERE rather than reinterpreted there, matching every other refusal in this
// package.
func validateLimits(section Limits) error {
	if section.ReserveCores < 0 {
		return errs.Configf(
			"worker.limits.reserve_cores must not be negative, not %d — it is a count "+
				"of cores held back from the shared pool; 0 means reserve nothing",
			section.ReserveCores,
		)
	}
	if section.Nice < 0 || section.Nice > 19 {
		return errs.Configf(
			"worker.limits.nice must be between 0 and 19, not %d — it is an INCREMENT "+
				"handed to os.nice(), which ADDS to the current niceness rather than "+
				"setting it, so the kernel's -20..19 scale describes the result and not "+
				"this field. A negative increment RAISES a worker pane's priority, "+
				"inverting the one thing this layer exists to do (keep panes out of the "+
				"desktop's way); unprivileged it merely fails, but run as root it would "+
				"quietly prioritise the fleet over everything else, so it is refused here "+
				"rather than left to depend on who the scheduler runs as. 0 means 'do not "+
				"renice'; 19 is the largest increment that can still change anything, "+
				"since niceness saturates there",
			section.Nice,
		)
	}
	const consequence = "this is handed straight to systemd-run, which accepts the spawn " +
		"and rejects the property, so a typo here would otherwise present as a silently " +
		"unlimited pane"
	for _, key := range []struct {
		name  string
		value string
	}{
		{"memory_high", section.MemoryHigh},
		{"memory_max", section.MemoryMax},
		{"memory_swap_max", section.MemorySwapMax},
	} {
		if err := RequireMemorySize(key.value, "worker.limits."+key.name, consequence); err != nil {
			return err
		}
		// Zero is the shared pattern's one value that means something
		// DIFFERENT PER KEY. On memory_swap_max it is the documented default
		// and keeps a pane out of swap; on the other two it is a fleet-wide
		// kill switch — MemoryMax=0 OOM-kills every pane the instant it
		// starts, MemoryHigh=0 reclaims one to a standstill. Neither is ever
		// what someone typing a memory cap meant, so the per-key check
		// refuses it while the shared pattern cannot tell the keys apart.
		if key.name != "memory_swap_max" && IsZeroSize(key.value) {
			return errs.Configf(
				"worker.limits.%s must not be zero, not %q — systemd reads it literally: "+
					"MemoryMax=0 OOM-kills a pane at start and MemoryHigh=0 reclaims it to "+
					"a standstill, so this disables the whole fleet rather than uncapping "+
					"it. Use 'max' to request no limit, or leave it empty for 'not "+
					"requested'. Only worker.limits.memory_swap_max may be 0 (no swap)",
				key.name, key.value,
			)
		}
	}
	return nil
}

// validateGuardrails refuses the four keys whose bad values type-check.
//
// dead_worker_grace_seconds is a grace, refused exactly as stall's is: the
// two answer the same question — how long may a run be quiet before the
// scheduler decides something about it — so they are refused by the same
// rule at the same layer. Leaving one to a runtime off-switch and validating
// the other would put two contradictory answers in one loader.
//
// dead_worker_attempts is here for the same reason and NOT the same rule. An
// allowance below 1 is not an off switch — it is a number the decision site
// would have to reinterpret, in a different module from the one the operator
// edited, and the reinterpretation ("as aggressive as possible") is the
// OPPOSITE of what 0 means for its sibling three lines above in the same
// [guardrails] table. One table may not answer 0 two ways.
//
// min_memory_available_mb and max_memory_pressure are refused for the same
// underlying reason — the spawn gate reads both as a plain comparison — but
// are deliberately STRICTER ON SIGN than their neighbours, and it is worth
// saying why rather than leaving the difference to look like an oversight.
// RequireComparableSeconds accepts a negative because a grace of 0 and a
// grace of -1 both read as "never hold anything back" and neither is a lie.
// These two are quantities of a RESOURCE, not durations: there is no such
// thing as -512 MiB available or -3 percent of a PSI window, so a negative
// here is a typo every time, and the one reading it could plausibly be given
// ("disabled") is already spelled 0.
func validateGuardrails(section Guardrails) (Guardrails, error) {
	if section.DeadWorkerAttempts < 1 {
		return Guardrails{}, errs.Configf(
			"guardrails.dead_worker_attempts must be at least 1, not %d — it is how many "+
				"runs of a bead may die before it is blocked, and there is no 'off' "+
				"reading of a value below 1",
			section.DeadWorkerAttempts,
		)
	}
	for _, key := range []struct {
		name  string
		value float64
	}{
		{"min_memory_available_mb", section.MinMemoryAvailableMB},
		{"max_memory_pressure", section.MaxMemoryPressure},
	} {
		if !isFinite(key.value) || key.value < 0 {
			return Guardrails{}, errs.Configf(
				"guardrails.%s must be a finite, non-negative number, not %v — 0 is the "+
					"only way to disable the check",
				key.name, key.value,
			)
		}
	}
	if section.MaxMemoryPressure > 100 {
		return Guardrails{}, errs.Configf(
			"guardrails.max_memory_pressure must be at most 100, not %v — it is a "+
				"percentage of the PSI `some avg10` window, so a threshold above 100 can "+
				"never be crossed and is a silently-disabled check",
			section.MaxMemoryPressure,
		)
	}
	grace, err := RequireComparableSeconds(
		section.DeadWorkerGraceSeconds, "guardrails.dead_worker_grace_seconds")
	if err != nil {
		return Guardrails{}, err
	}
	section.DeadWorkerGraceSeconds = grace
	return section, nil
}

// validateRefresh refuses a path set that would rebase every run on every
// commit.
//
// An empty paths is NOT the off switch it looks like: with no pathspec the
// staleness query matches every commit on the base ref, so the setting that
// reads as "watch nothing" is in fact the widest one there is. Saying so at
// load is cheaper than discovering it as a fleet rebasing every worktree it
// owns onto every merge.
//
// Both real off switches are honoured before refusing, rather than only the
// obvious one: a fleet that turned the phase off with interval_seconds = 0
// and then emptied paths has configured nothing dangerous, and being refused
// at load with a message naming the OTHER switch is the kind of
// contradiction that teaches people the checks are noise.
func validateRefresh(section Refresh) (Refresh, error) {
	trimmed := make([]string, 0, len(section.Paths))
	for _, path := range section.Paths {
		if text := strings.TrimSpace(path); text != "" {
			trimmed = append(trimmed, text)
		}
	}
	running := section.Enabled && section.IntervalSeconds > 0
	if running && len(trimmed) == 0 {
		return Refresh{}, errs.Configf(
			"refresh.paths is empty, which would move every branch for every commit — " +
				"list the agent-facing paths, or turn the phase off with " +
				"refresh.enabled = false or refresh.interval_seconds = 0",
		)
	}
	section.Paths = trimmed
	interval, err := RequireComparableSeconds(section.IntervalSeconds, "refresh.interval_seconds")
	if err != nil {
		return Refresh{}, err
	}
	section.IntervalSeconds = interval
	mainSync, err := RequireComparableSeconds(section.MainSyncTimeoutSeconds, "refresh.main_sync_timeout_seconds")
	if err != nil {
		return Refresh{}, err
	}
	section.MainSyncTimeoutSeconds = mainSync
	return section, nil
}

// validateTracker holds commit_interval_seconds to the comparable-seconds
// rule: it is only compared against an elapsed duration, 0 is the off switch
// and a negative reads as the same thing.
func validateTracker(section Tracker) (Tracker, error) {
	interval, err := RequireComparableSeconds(section.CommitIntervalSeconds, "tracker.commit_interval_seconds")
	if err != nil {
		return Tracker{}, err
	}
	section.CommitIntervalSeconds = interval
	if _, err := resolveTrackerIdentity(section.identityKeys()); err != nil {
		return Tracker{}, err
	}
	return section, nil
}

// validateStall refuses the three durations by the rules their USE demands.
//
// settle_seconds is slept on directly, so a negative is not a policy — it
// goes through RequireSleepSeconds. grace_seconds is only ever compared
// against an elapsed duration, so it takes the weaker
// RequireComparableSeconds, where 0 and a negative both read as the
// documented off switch. first_report_grace_seconds is the same kind of
// value — only compared, never slept on — so it takes the same check, and 0
// or a negative turns the shorter grace off.
func validateStall(section Stall) (Stall, error) {
	settle, err := RequireSleepSeconds(section.SettleSeconds, "stall.settle_seconds")
	if err != nil {
		return Stall{}, err
	}
	grace, err := RequireComparableSeconds(section.GraceSeconds, "stall.grace_seconds")
	if err != nil {
		return Stall{}, err
	}
	first, err := RequireComparableSeconds(section.FirstReportGraceSeconds, "stall.first_report_grace_seconds")
	if err != nil {
		return Stall{}, err
	}
	section.SettleSeconds = settle
	section.GraceSeconds = grace
	section.FirstReportGraceSeconds = first
	return section, nil
}

// validateWorktree refuses a negative day count on the sweep keys. 0 is
// legal on both: it means no wait (grace) or no retention window.
func validateWorktree(section Worktree) error {
	if section.SweepGraceDays < 0 {
		return errs.Configf(
			"worktree.sweep_grace_days must not be negative, not %d — it is a count of "+
				"whole days; 0 means no wait",
			section.SweepGraceDays,
		)
	}
	if section.SweepRefRetentionDays < 0 {
		return errs.Configf(
			"worktree.sweep_ref_retention_days must not be negative, not %d — it is a count "+
				"of whole days; 0 means no retention window",
			section.SweepRefRetentionDays,
		)
	}
	if err := validateWorktreeBaseRef(section.BaseRef); err != nil {
		return err
	}
	if err := validateWorktreeBranchTemplate(section.BranchTemplate); err != nil {
		return err
	}
	for _, dir := range section.ArtifactDirs {
		if strings.TrimSpace(dir) == "" || dir == "." || dir == ".." || dir == ".git" ||
			strings.ContainsAny(dir, `/\*?[]`) || hasControl(dir) {
			return errs.Configf(
				"worktree.artifact_dirs entries must be single-segment directory basenames " +
					"(non-empty, not '.', '..' or '.git', and without path separators, glob metacharacters or control characters)",
			)
		}
	}
	return nil
}

// validateCompact refuses three durations by the same rules stall's two take.
//
// settle_poll_seconds and settle_timeout_seconds are both slept on (the
// timeout as the sum of the polls it allows), so both go through
// RequireSleepSeconds. cooldown_seconds is only ever compared against an
// elapsed duration, so it takes the weaker RequireComparableSeconds — a
// negative reads as "no cooldown", which is a coherent, if unwise, policy,
// while a NaN would silently become one for every value anyone writes.
//
// token_threshold is refused below zero rather than reinterpreted: a ceiling
// of 0 means "reset on every tick the probe answers", which is a thing
// somebody might genuinely want for a smoke test, but a negative is not a
// policy any decision site can read.
func validateCompact(section Compact) (Compact, error) {
	if section.TokenThreshold < 0 {
		return Compact{}, errs.Configf(
			"compact.token_threshold must not be negative, not %d — it is a context size "+
				"in tokens; leave `tokens_command` unset to disable the check",
			section.TokenThreshold,
		)
	}
	poll, err := RequireSleepSeconds(section.SettlePollSeconds, "compact.settle_poll_seconds")
	if err != nil {
		return Compact{}, err
	}
	timeout, err := RequireSleepSeconds(section.SettleTimeoutSeconds, "compact.settle_timeout_seconds")
	if err != nil {
		return Compact{}, err
	}
	cooldown, err := RequireComparableSeconds(section.CooldownSeconds, "compact.cooldown_seconds")
	if err != nil {
		return Compact{}, err
	}
	section.SettlePollSeconds = poll
	section.SettleTimeoutSeconds = timeout
	section.CooldownSeconds = cooldown
	return section, nil
}

// validatePrompts refuses a pattern the tick could not use, at load rather than
// at runtime.
//
// These patterns are expanded inside EVERY tick, so a typo that got this far
// would raise in the middle of a reconcile — and keep doing it, once per
// interval, with the fleet reconciling nothing in between. The reload
// preflight calls this loader precisely so a broken config cannot be
// re-exec'd into, so refusing here is what turns a fat-fingered glob into a
// message somebody reads instead of a fleet that quietly stops.
func validatePrompts(section Prompts, repoRoot string) error {
	if err := RequireUsablePatterns(section.Supervisor, repoRoot, "prompts.supervisor"); err != nil {
		return err
	}
	if err := RequireUsablePatterns(section.Worker, repoRoot, "prompts.worker"); err != nil {
		return err
	}
	return nil
}

// shlexSplitWhitespace is exactly the four characters treated as word
// separators (" \t\r\n"). It is ASCII-only ON PURPOSE: widening it to
// unicode.IsSpace would split a worker command on a non-break space that
// belongs inside a word.
const shlexSplitWhitespace = " \t\r\n"

// shlexSplit splits a string the way POSIX-mode shlex does: whitespace separates words, single quotes are literal, double quotes
// group with backslash escapes for `"` and `\` only, and a backslash outside
// quotes escapes the next character.
//
// The available packages split backslash escapes inside double quotes
// differently, which would change how existing `[worker] command` strings
// split (see the hand-roll audit in
// .agents/docs/decisions/shachar-go-dependencies.md). So this is a
// hand-rolled implementation of exactly that subset. A FULLER SHELL GRAMMAR
// IS DELIBERATELY NOT ATTEMPTED: shlex itself does no variable expansion, no
// command substitution, no globbing and no operator splitting, and a worker
// command that relied on any of them would not get them. TestShlexSplitTokenisesAsRecorded in load_test.go pins its
// output on recorded cases rather than on a reading of shlex's documentation.
//
// Note what is NOT special inside double quotes: `$` and a backtick. Real
// shells treat both as metacharacters; shlex does not, and neither does
// this.
//
// STRUCTURE: the three quoting states each get their own scanner below —
// scanSingleQuoted, scanDoubleQuoted, scanEscape — each taking the position
// of its opening character and returning the position just past its closing
// one. That keeps the loop here a flat dispatch on the current character,
// and it gets the double-quote rule (the `"`-and-`\`-only escape set) out of
// the fifth level of nesting it used to sit at, where it read as an
// afterthought rather than as the one substantive difference between the two
// quoting modes.
func shlexSplit(s string) ([]string, error) {
	var (
		out      []string
		current  strings.Builder
		inToken  bool
		runes    = []rune(s)
		position = 0
	)
	flush := func() {
		if inToken {
			out = append(out, current.String())
			current.Reset()
			inToken = false
		}
	}
	for position < len(runes) {
		c := runes[position]
		var (
			next int
			err  error
		)
		switch {
		case strings.ContainsRune(shlexSplitWhitespace, c):
			flush()
			position++
			continue

		case c == '\\':
			next, err = scanEscape(runes, position, &current)

		case c == '\'':
			next, err = scanSingleQuoted(runes, position, &current)

		case c == '"':
			next, err = scanDoubleQuoted(runes, position, &current)

		default:
			current.WriteRune(c)
			next = position + 1
		}
		if err != nil {
			return nil, err
		}
		inToken = true
		position = next
	}
	flush()
	return out, nil
}

// scanEscape consumes a backslash OUTSIDE any quotes at runes[position] and
// the character behind it, which is taken literally whatever it is. Returns
// the position just past the escaped character.
func scanEscape(runes []rune, position int, out *strings.Builder) (int, error) {
	if position+1 >= len(runes) {
		return 0, errs.Configf("no escaped character")
	}
	out.WriteRune(runes[position+1])
	return position + 2, nil
}

// scanSingleQuoted consumes a single-quoted run starting at runes[position]
// (the opening quote) and returns the position just past the closing one.
//
// Single quotes are WHOLLY literal: not even a backslash escapes inside them,
// which is the entire difference from scanDoubleQuoted.
func scanSingleQuoted(runes []rune, position int, out *strings.Builder) (int, error) {
	position++
	for position < len(runes) && runes[position] != '\'' {
		out.WriteRune(runes[position])
		position++
	}
	if position >= len(runes) {
		return 0, errs.Configf("no closing quotation")
	}
	return position + 1, nil
}

// scanDoubleQuoted consumes a double-quoted run starting at runes[position]
// (the opening quote) and returns the position just past the closing one.
//
// THE ESCAPE SET IS THE POINT, and it is narrower than a shell's: only `"`
// and `\` are escapable here. Anything else keeps the backslash AND the
// character, which is what makes `"a\nb"` two characters plus a literal
// backslash rather than a newline. `$` and a backtick are NOT special —
// shlex does no expansion, so neither does this.
func scanDoubleQuoted(runes []rune, position int, out *strings.Builder) (int, error) {
	position++
	for position < len(runes) && runes[position] != '"' {
		if runes[position] != '\\' {
			out.WriteRune(runes[position])
			position++
			continue
		}
		if position+1 >= len(runes) {
			return 0, errs.Configf("no escaped character")
		}
		next := runes[position+1]
		if next != '"' && next != '\\' {
			out.WriteRune('\\')
		}
		out.WriteRune(next)
		position += 2
	}
	if position >= len(runes) {
		return 0, errs.Configf("no closing quotation")
	}
	return position + 1, nil
}

// usageKeyLayers records the path of the LAST layer that set each [usage] key
// whose combination or value validateUsage judges and names a layer for.
type usageKeyLayers struct{ mode, authKey, authKeys, agyFallback string }

// policyLayerPath is the committed policy's path among layers.
func policyLayerPath(layers []configLayer) string {
	for _, layer := range layers {
		if layer.kind == layerPolicy {
			return layer.path
		}
	}
	return ""
}

// telemetryEnabledGuard makes [telemetry] enabled monotonic across the committed boundary: a
// user-global false is the operator's opt-out for every repository, and a committed true may not
// lift it. Only a later local layer (the per-repository home layer, the environment-named layer or
// --config) may turn telemetry back on for one repository. A committed false still turns it off.
type telemetryEnabledGuard struct{ userGlobalOff bool }

// resolve returns the enabled value after a layer of kind (committed or not) set it to value,
// current being the value before that layer.
func (g *telemetryEnabledGuard) resolve(kind layerKind, committed, current, value bool) bool {
	switch {
	case kind == layerUserGlobal:
		g.userGlobalOff = !value
	case committed && value && g.userGlobalOff:
		return current
	}
	return value
}
