// The configuration TYPES and their defaults.
//
// Layering, in this file's terms: three layers, lowest precedence first —
// the built-in defaults declared here, the committed harness-neutral policy
// at NeutralConfigRelPath, and the home-local override at
// Layout.LocalConfigPath (layout.go). ConfigPathEnv adds a file layer;
// WorkerCmdEnv overrides the local Pi Build command. See load.go.
//
// Every field carries a comment. They are not
// decoration: they are the FOOTGUN notes and the "why this defaults off"
// notes, and until the docs are rewritten they ARE the reference
// documentation for the config surface. Where a comment is long it is long
// on purpose — it is explaining a failure somebody already had.
//
// The `toml:"…"` tag on every field is handed to toml.Decode: each layer is
// decoded straight into these structs (see decode.go). The decoder matches a
// key to a tag case-insensitively and ignores keys no tag names, so unknown
// keys and case variants are refused by decode.go's exact-tag walk instead.
//
// The blank line below keeps this header out of package-doc position:
// validate.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package config

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/usage"
)

// Relative locations of the two config files that are always layered.
const (
	// NeutralConfigRelPath is the committed, harness-neutral policy layer:
	// pane caps, label selection, worktree conventions — the settings every
	// agent working this repository shares.
	NeutralConfigRelPath = ".agents/lotan.toml"
	// LocalConfigRelDir is the LEGACY per-checkout state directory. The
	// default state directory and the local override now live under the
	// home layout (Layout.DefaultStateDir, Layout.LocalConfigPath); this
	// constant survives only so migration and the legacy guard can name what
	// they are looking for.
	LocalConfigRelDir = ".scheduler"
	// LocalConfigRelPath is the LEGACY local override inside the checkout. It
	// is never read by Load; the layer that replaces it — the only sane home
	// for [worker] command, since which agent binary occupies a pane is a
	// property of the harness that is driving, not of the repository — is
	// Layout.LocalConfigPath.
	LocalConfigRelPath = LocalConfigRelDir + "/config.toml"
	// LocalLayerName is how an error message names the home-local layer.
	LocalLayerName = "~/.lotan/repos/<repo key>/config.toml, the local_config path `lotan config --paths` prints"
)

// Program is THIS binary's own name. It exists as a constant, in a leaf
// file, because several callers need to
// tell an operator what to type, and none of them should hardcode it.
const Program = "lotan"

// FleetRegistryName is the name the repository's one fleet is registered
// under when the configuration names none. It is deliberately NOT Program:
// the registration is persistent state that a loop of an earlier binary wrote
// under "shachar", and renaming it would orphan that registration across the
// upgrade. It flips with the rest of the Contract phase.
const FleetRegistryName = "shachar"

// Environment variables that participate in config resolution.
const (
	// ConfigPathEnv names a fourth config file, layered above the two
	// standard ones and below an explicit --config.
	ConfigPathEnv = "LOTAN_CONFIG"
	// WorkerCmdEnv overrides [worker] command outright, so a harness can
	// bind the worker without writing a file at all. Split shell-like — see
	// shlexSplit in load.go.
	WorkerCmdEnv = "LOTAN_WORKER_CMD"
	// StateDirEnv overrides the state directory (below --state-dir, above the
	// layers' state_dir).
	StateDirEnv = "LOTAN_STATE_DIR"
)

// SchedulerRunID is the run id reserved for questions the scheduler itself
// raises, so a scheduler-level question survives a restart exactly like a
// worker's does.
const SchedulerRunID = "_scheduler"

// GrantsSentence is what a worker pane is authorised to do, as one line for
// the {grants} placeholder in a worker command.
//
// This is a constant rather than configuration, and deliberately so. There
// is no launch-approval gate — LABELLING A BEAD `auto` IS THE PERMISSION, a
// human deciding it may be worked unattended, made once with the bead in
// front of them — and there are no per-run grants either, because the
// `build` workflow a pane runs is autonomous by construction: it merges its
// own pull request, closes its own bead, cleans up its worktree, and
// performs the deploy its change requires. A knob the workflow no longer
// reads would be a lie in a config file, so the sentence states the
// contract instead of configuring it.
//
// The last clause authorises the persona dispatches the workflow is made of. A
// harness that gates subagent use on authorisation in the request or instructions
// otherwise leaves a cautious model with no permitted way to run a step's Persona:
// line, and AGENTS.md rule 5 forbids the background or read-only delegate it might
// fall back to. It names no harness and no tool, so it reads the same under any.
//
// The placeholder itself is kept because worker commands in the wild use
// it; dropping the substitution key would break them at spawn.
const GrantsSentence = "this run is autonomous: merge your own PR once CI is green, close your own " +
	"bead, clean up your worktree, run any deploy the change requires, send every human " +
	"question or deploy approval through `lotan ask` (never plain text), and spawn as a " +
	"direct subagent the persona each workflow step's Persona: line names (never as a " +
	"background or read-only delegate)"

// The gate-aware {grants} sentences. GrantsSentence is the merged-pr contract;
// a repository whose lifecycle terminal_gate stops short of a merge hands its
// workers one of these instead, each forbidding the step it does not
// authorise. They are constants for the same reason GrantsSentence is, and
// each is part of InjectedPrompts.
//
// GrantsGateTail is shared by all three: the housekeeping, question routing
// and persona dispatch every autonomous run keeps, minus the deploy a merge
// would enable.
const (
	GrantsReadyPR = "this run is autonomous: push your branch, open a pull request, drive its " +
		"required CI checks green, apply the reviewers, teams and labels the lifecycle declares " +
		"for ready-for-review, and mark the pull request ready for review, but NEVER merge it " +
		"(a person merges)"
	GrantsDraftPR = "this run is autonomous: push your branch and open a DRAFT pull request only; " +
		"NEVER mark it ready for review and NEVER merge it"
	GrantsCommit = "this run is autonomous: push your commits to your branch only; NEVER open a " +
		"pull request and NEVER merge anything"
	GrantsGateTail = ", close your own bead, clean up your worktree, send every human question " +
		"through `lotan ask` (never plain text), and spawn as a direct subagent the persona " +
		"each workflow step's Persona: line names (never as a background or read-only delegate)"
	// GrantsReadyForReviewLead introduces the lifecycle's ready_for_review
	// conditions on a ready-pr sentence; GrantsMergeMethodLead and
	// GrantsMergeMethodTail wrap a non-squash [git] merge_strategy on merged-pr.
	GrantsReadyForReviewLead = "; ready-for-review conditions: "
	GrantsMergeMethodLead    = "; merge your pull request with the "
	GrantsMergeMethodTail    = " merge strategy"
)

// ResearchGrantsSentence is GrantsSentence's counterpart for a run the
// scheduler dispatched from a research request: the {grants} a Research pane
// is given. A constant for the same reason GrantsSentence is — it states the
// contract of the workflow the pane runs rather than configuring it — and,
// being injected at spawn, it is part of InjectedPrompts.
const ResearchGrantsSentence = "this run is a scheduler-dispatched Research run: the primary checkout is " +
	"$LOTAN_REPO, every requester question goes through `lotan ask`, publish " +
	"through the ordinary Research path, and hand the goal bead back when you end"

// AcceptanceGrantsSentence is GrantsSentence's counterpart for a run the
// scheduler dispatched for an isolated read-only epic acceptance audit: the
// {grants} an Acceptance pane is given. Like ResearchGrantsSentence it is a
// constant injected at spawn and included in InjectedPrompts.
const AcceptanceGrantsSentence = "this run is a scheduler-dispatched read-only epic acceptance audit: " +
	"follow the lotan-epic-acceptance workflow skill (NOT lotan-build) against exact commit " +
	"$LOTAN_ACCEPTANCE_HEAD_SHA, do not modify code, commit, push, open PRs, or close the epic bead, " +
	"write the validated lotan.epic.acceptance.report/v1 JSON to $LOTAN_ACCEPTANCE_OUTPUT, " +
	"and spawn as a direct subagent the persona each workflow step's Persona: line names"

// ReloadNotice is what a live pane is told when the scheduler reloads into
// new code underneath it. A pane is an agent that read its instructions
// once, at spawn, and then worked for hours; a scheduler that restarts into
// a new version leaves every one of them acting on the old contract.
//
// A constant, and pointedly GENERIC, for the same reason as GrantsSentence.
// The scheduler knows only that its source fingerprint changed — never what
// changed semantically — so any specific wording here would be a guess that
// goes stale the moment somebody adds a command and forgets this string.
// Pointing at the reference instead is self-maintaining: the agent re-reads
// the canonical page and learns whatever is actually there.
const ReloadNotice = "[scheduler] The supervisor you report to was updated mid-run. Before your " +
	"next `" + Program + "` call, re-read .agents/docs/reference/scheduler-cli.md " +
	"— commands may have been added since this pane started. Carry on with your " +
	"current work; nothing about it has changed."

// InjectedPrompts returns every piece of prompt text the SCHEDULER ITSELF
// puts into a pane's first instruction, as opposed to text the operator
// wrote in [worker] command.
//
// It exists because a pane's prompt has two authors and only one of them is
// in a config file. {grants} is expanded from this package's own source, so
// editing GrantsSentence changes what every pane spawned afterwards is told
// while every already-running pane keeps the old wording — the same
// staleness [prompts] exists to notice, arriving through a channel no path
// glob can see. Fingerprinting these alongside the command template is what
// makes "the prompt changed" mean the whole prompt.
//
// ADD TO THIS WHEN YOU ADD A SUBSTITUTION THAT CARRIES INSTRUCTIONS. A new
// sentence injected at spawn and left out here is invisible to the
// staleness check, which is the one failure mode it cannot detect on its
// own.
//
// Deliberately NOT here: ReloadNotice, and the scheduler's own prompt
// notice. Those are what the scheduler says ABOUT a change; rewording a
// notice is not a change to anybody's instructions, and including them
// would make every edit to the notices re-notify the fleet about the
// notices.
//
// A function returning a fresh slice rather than a package-level var,
// because Go has no immutable slice and a caller must not be able to edit
// the fingerprint's own inputs. The order is GrantsSentence, then
// ResearchGrantsSentence, then the gate-aware fragments; it feeds a hash, so the
// order is the value.
func InjectedPrompts() []string {
	return []string{
		GrantsSentence, ResearchGrantsSentence, AcceptanceGrantsSentence,
		GrantsReadyPR, GrantsDraftPR, GrantsCommit, GrantsGateTail,
		GrantsReadyForReviewLead, GrantsMergeMethodLead, GrantsMergeMethodTail,
	}
}

// Zellij is how the scheduler lays out and labels its panes.
type Zellij struct {
	// How many worker panes may exist at once.
	MaxPanes int `toml:"max_panes"`
	// Appended to the home tab's name to get the workers' tab.
	SlavesTabSuffix string `toml:"slaves_tab_suffix"`
	// Stamped on a pane, and on both tab names, whenever anything wants a
	// human.
	NeedsInputMarker string `toml:"needs_input_marker"`
	// Stamped on a pane whose run cannot proceed — its bead has an open
	// blocking dependency — and on both tab names while any run is in that
	// state. Separate from NeedsInputMarker because they are separate
	// facts: an answer does not unblock a bead, and a run can carry both.
	BlockedMarker string `toml:"blocked_marker"`
	// Stamped on a pane whose run gave up short of its goal — a bounded
	// loop ran out of rounds — and on both tab names while any run is in
	// that state. Separate from BlockedMarker because a block names a bead
	// that will eventually land and clear itself, and this names nothing
	// that will.
	ExhaustedMarker string `toml:"exhausted_marker"`
	// Stamped on a pane the scheduler believes has stopped, and on both tab
	// names while any run is in that state. Separate from the three above
	// because it is the only one NOBODY reported: the scheduler worked it
	// out from the outside.
	StalledMarker string `toml:"stalled_marker"`
	// The cap on a rendered pane/tab title. fleets.MaxTabBaseLength
	// duplicates this default; see the drift test in types_test.go.
	TitleMaxLength int `toml:"title_max_length"`
	// The zellij SESSION a headless conductor targets, as opposed to
	// whatever session the process happens to find itself attached to.
	// Empty is "from the environment as today" — a scheduler still anchored
	// to a pane rather than a session it can run against detached. Bind
	// this once a conductor is meant to run headless while tabs attach to
	// and detach from the domains it serves.
	Session string `toml:"session"`
}

// DefaultZellij returns the built-in [zellij] defaults.
func DefaultZellij() Zellij {
	return Zellij{
		MaxPanes:         4,
		SlavesTabSuffix:  "-slaves",
		NeedsInputMarker: "[NEEDS INPUT]",
		BlockedMarker:    "[BLOCKED]",
		ExhaustedMarker:  "[EXHAUSTED]",
		StalledMarker:    "[STALLED]",
		TitleMaxLength:   72,
		Session:          "",
	}
}

// Multiplexer is which terminal multiplexer drives the scheduler's panes,
// and how herdr and herdr-core lay out worker panes.
type Multiplexer struct {
	// "auto" (detect from HC_TERMINAL_ID, then HERDR_ENV, then ZELLIJ),
	// "zellij", "herdr", or "herdr-core".
	// Load stores multiplexer.Parse's canonical form: lowercased and
	// trimmed, with "" read as "auto".
	Backend string `toml:"backend"`
	// Worker panes per worker tab on herdr and herdr-core; ignored on zellij.
	PanesPerTab int `toml:"panes_per_tab"`
	// Space is the herdr.space workspace id attached to spawned worker and
	// supervisor terminals on herdr-core; ignored on other backends. Empty
	// defers to the live home terminal's herdr.space label and then
	// LOTAN_HERDR_SPACE. Local-only.
	Space string `toml:"space"`
}

// MaxPanesPerTab is the largest [multiplexer] panes_per_tab the loader
// accepts. The herdr worker-tab placer packs up to this many split panes into
// one worker tab, so a typo must not reach it unbounded; 16 is well past any
// split count a terminal can usefully show.
const MaxPanesPerTab = 16

// DefaultMultiplexer returns the built-in [multiplexer] defaults.
func DefaultMultiplexer() Multiplexer {
	return Multiplexer{Backend: "auto", PanesPerTab: 2}
}

// Selection is which beads this scheduler is allowed to scoop up on its own.
//
// A bead must carry one of IncludeLabels AND the domain label of the
// scheduler that is looking at it, and must not be excluded — by status, by
// label, or by a dimension:value state label whose value is excluded
// (`bd set-state` writes those). The exclusions win over the include label,
// always: a labelled bead that is also parked is still parked.
type Selection struct {
	// Mode is the admission regime: "legacy" or "drains". Load resolves an
	// unset mode and "legacy" (a warning, retired) to drains; DefaultSelection
	// leaves it empty, so only a Config that never passed through Load reports
	// legacy. Read it through Config.SelectionMode and Config.DrainsMode.
	Mode          SelectionMode `toml:"mode"`
	IncludeLabels StringList    `toml:"include_labels"`
	// The dimension of the domain label (`bd set-state <id> domain=rust`
	// writes `domain:rust`). A scheduler only picks up beads whose domain
	// matches the tab it lives in, so several schedulers can share a
	// session without ever reaching for each other's work. A bare `rust`
	// label counts as that domain too.
	DomainDimension string `toml:"domain_dimension"`
	// Empty means "derive it from the home tab name", which is the point:
	// the tab you start the scheduler in IS the domain it serves.
	//
	// FOOTGUN: this also names the domain a run is ATTRIBUTED to, not just
	// which beads get selected. Every scheduler in the session derives its
	// value the same way, so any non-empty setting here is a value they ALL
	// share — collapsing them into one ownership domain and reinstating the
	// ping-pong bug run ownership exists to prevent (two fleets each
	// reviving the other's healthy panes into the wrong tab, forever).
	// Leaving it empty, so each fleet derives its own distinct tab name, is
	// what keeps that safe. Set it only when a single-ownership-domain
	// session is what you actually want — the same caveat as
	// RequireDomain = false below. Retired: Load warns, ignores and clears it
	// (selection_mode.go).
	Domain string `toml:"domain"`
	// With this off, a scheduler picks up any labelled bead regardless of
	// domain — only sane when exactly one scheduler is running.
	RequireDomain bool       `toml:"require_domain"`
	ExcludeLabels StringList `toml:"exclude_labels"`
	// `bd` statuses a candidate may be in. Everything else — in_progress,
	// blocked, deferred, pinned, hooked, closed — is somebody else's
	// business.
	AllowedStatuses StringList `toml:"allowed_statuses"`
	// Lowest (numerically highest) priority worth auto-scooping. `bd` spans
	// p0-p4, so the default admits the whole range: priority STACK-RANKS
	// the queue rather than gating it — candidates are ordered p0 first,
	// and a p4 is worked once nothing above it is left, instead of never.
	// Lower it only to keep a whole band out of the fleet's reach.
	MaxPriority int `toml:"max_priority"`
	// Shape of a bead id, used to recognise one inside a pane title on
	// adopt.
	BeadIDPattern string `toml:"bead_id_pattern"`
}

// DefaultSelection returns the built-in [selection] defaults.
func DefaultSelection() Selection {
	return Selection{
		IncludeLabels:   []string{"auto"},
		DomainDimension: "domain",
		Domain:          "",
		RequireDomain:   true,
		ExcludeLabels: []string{
			"blocked",
			"waiting",
			"scheduled",
			"deferred",
			"on-hold",
			"paused",
			"needs-human",
			"needs-input",
			"no-auto",
			"needs-spec",
		},
		AllowedStatuses: []string{"open"},
		MaxPriority:     4,
		BeadIDPattern:   `[A-Za-z][A-Za-z0-9_]*-[A-Za-z0-9]+(?:\.[A-Za-z0-9]+)*`,
	}
}

// Limits is how hard a worker pane is capped, in two independent layers.
//
// Layer 1 (Cpu) is CPU affinity + nice — unprivileged, so it cannot
// silently fail, and ON by default for exactly that reason. Layer 2
// (Cgroup) is cgroup v2 memory via `systemd-run --user --scope` — OFF by
// default, deliberately, for the same reason [worker] command is not in the
// committed layer: whether a host has DELEGATED cgroup controllers to the
// user session is a property of that host, not of this repository. Bind
// cgroup = true in the local config once a host is checked.
type Limits struct {
	// Master switch for Layer 1. Unprivileged and cannot silently fail, so
	// it is on unless a host has a specific reason to turn it off.
	Cpu bool `toml:"cpu"`
	// How many of the machine's CPUs are held back for the desktop and the
	// supervisor pane. Every worker pane SHARES the remainder — a pool, not
	// disjoint per-pane slices — so an idle pane costs nothing.
	ReserveCores int `toml:"reserve_cores"`
	// Niceness INCREMENT handed to the wrapper, inherited by the agent and
	// its whole descendant tree. Not an absolute niceness: the primitive
	// ADDS to the current value rather than setting it, so the kernel's
	// -20..19 scale describes the RESULT, never this field. Constrained to
	// 0..19 — 0 means "do not renice", and a negative increment would RAISE
	// a worker pane's priority, inverting the one thing this layer exists
	// to do.
	Nice int `toml:"nice"`
	// Master switch for Layer 2. See the type's doc comment for why this
	// defaults off and where to flip it.
	Cgroup bool `toml:"cgroup"`
	// Systemd size string passed through to MemoryHigh=. The working knob:
	// `high` throttles via reclaim pressure, while `max` below SIGKILLs and
	// destroys a run mid-build. Empty means "not requested".
	MemoryHigh string `toml:"memory_high"`
	// Systemd size string passed through to MemoryMax= — a far backstop
	// only, since crossing it kills the pane outright. Empty means "not
	// requested".
	MemoryMax string `toml:"memory_max"`
	// Systemd size string passed through to MemorySwapMax=. "0" keeps a
	// pane out of the host's swap entirely, which is what turns memory
	// exhaustion into a kill rather than the whole host thrashing.
	MemorySwapMax string `toml:"memory_swap_max"`
}

// DefaultLimits returns the built-in [worker.limits] defaults.
func DefaultLimits() Limits {
	return Limits{
		Cpu:           true,
		ReserveCores:  2,
		Nice:          5,
		Cgroup:        false,
		MemoryHigh:    "",
		MemoryMax:     "",
		MemorySwapMax: "0",
	}
}

// Worker harness names.
const (
	WorkerHarnessPi      = "pi"
	WorkerHarnessClaude  = "claude"
	WorkerHarnessCodex   = "codex"
	WorkerHarnessGeneric = "generic"
	WorkerHarnessAgy     = "agy"
)

// Worker is the command a worker pane runs, and how it is wrapped.
type Worker struct {
	// Harness is the first listed harness: pi (the default), claude, codex,
	// agy or generic. After Load it always equals Harnesses[0]. The scalar
	// key is kept as a one-element alias of Harnesses. It picks the
	// executable RequireWorkerCommand and RequireResearchCommand accept and
	// the internal/harness adapter that launches the pane.
	Harness string `toml:"harness"`
	// Harnesses is the ordered, local-only list of harnesses this workstation
	// may launch (non-empty, unique, each of pi, claude, codex, agy or
	// generic); Harnesses[0] is the primary one. Every listed harness after
	// the first needs a [worker.profiles.<name>] command.
	Harnesses []string `toml:"harnesses"`
	// Profiles holds the per-harness agent argvs ([worker.profiles.<name>],
	// local-only); each key must be a listed harness.
	Profiles map[string]WorkerProfile `toml:"profiles"`
	// Build's agent argv (a Pi argv by default), empty by default. Only arguments are templated.
	// {model} and {effort} resolve the orchestrator's active Pi binding on
	// the chosen provider (anthropic for {effort} alone). A missing required
	// binding or failed orchestrator floor refuses the pane; without either
	// placeholder no persona is resolved. See docs/scheduler-configuration-zellij-1.md.
	Command StringList `toml:"command"`
	// Research's agent argv, empty by default. {model} and {effort} resolve
	// ResearchPersona's binding on the pane's chosen provider; {grants}
	// expands from ResearchGrantsSentence.
	ResearchCommand StringList `toml:"research_command"`
	// Acceptance's agent argv, empty by default (local-only). When unset,
	// acceptance panes fall back to [worker] command with {grants} expanded
	// from AcceptanceGrantsSentence.
	AcceptanceCommand StringList `toml:"acceptance_command"`
	// Persona whose bound model and effort every scheduler-dispatched Research
	// pane starts on: the {model} and {effort} placeholders of ResearchCommand
	// come from it. A persona name, never a model; same shape as
	// OrchestratorPersona (validateResearchPersona). Built-in default
	// "architect".
	ResearchPersona string `toml:"research_persona"`
	// Persona whose bound model and effort every Build pane starts on: the
	// {model} and {effort} placeholders of Command come from it. A persona
	// name, never a model; it must match ^[a-z0-9][a-z0-9-]*$
	// (validateOrchestratorPersona). Built-in default "build-orchestrator".
	// The committed layer documents it in a comment only, so a binary
	// predating it still loads that layer.
	OrchestratorPersona string `toml:"orchestrator_persona"`
	// Deprecated: read by nothing once the pane-orchestrator-resolution task
	// lands. [worker] fallback_persona is a retired key (RetiredWorkerKeys):
	// a layer that sets it is warned about and the value is dropped, so no
	// TOML reaches this field, which only ever holds its built-in default.
	// It stays until the package scheduler stops reading it, so that package
	// keeps compiling in between.
	FallbackPersona string `toml:"-"`
	// Extra environment for the pane. Values are stringified and layers
	// merge key by key (see EnvVars).
	Env EnvVars `toml:"env"`
	// Extra argv prefixed to the wrapper itself; empty means "same
	// interpreter as the scheduler", resolved at spawn time.
	Wrapper StringList `toml:"wrapper"`
	// Resource caps applied to the pane. See Limits.
	Limits Limits `toml:"limits"`
	// EnvPolicy is which ambient environment the pane inherits
	// ([worker.env_policy], local-only). See enterprise.go.
	EnvPolicy EnvPolicy `toml:"env_policy"`
	// Sandbox is the OS sandbox the agent runs under ([worker.sandbox],
	// local-only). See enterprise.go.
	Sandbox Sandbox `toml:"sandbox"`
}

// WorkerProfile is the agent argvs of one listed harness
// ([worker.profiles.<name>]). Empty fields are unset.
type WorkerProfile struct {
	Command           StringList `toml:"command"`
	ResearchCommand   StringList `toml:"research_command"`
	AcceptanceCommand StringList `toml:"acceptance_command"`
}

// HarnessList is the ordered harnesses the worker may launch: Harnesses, else
// the scalar Harness, else pi. Load keeps Harness equal to Harnesses[0]; a
// hand-built Worker whose scalar Harness was set on its own (it names another
// harness than Harnesses[0]) reads as that one harness, so such a Worker
// keeps working.
func (w Worker) HarnessList() []string {
	switch {
	case len(w.Harnesses) > 0 && (w.Harness == "" || w.Harness == w.Harnesses[0]):
		return w.Harnesses
	case w.Harness != "":
		return []string{w.Harness}
	}
	return []string{WorkerHarnessPi}
}

// HasHarness reports whether name is a listed harness.
func (w Worker) HasHarness(name string) bool {
	return slices.Contains(w.HarnessList(), name)
}

// CommandsFor returns the agent argvs for the listed harness name: its
// [worker.profiles.<name>] fields, and for the first harness any unset field
// falls back to the top-level [worker] command, research_command or
// acceptance_command. A later harness never inherits the top-level argvs,
// which belong to the first one.
func (w Worker) CommandsFor(name string) WorkerProfile {
	p := w.Profiles[name]
	if name != w.HarnessList()[0] {
		return p
	}
	if len(p.Command) == 0 {
		p.Command = w.Command
	}
	if len(p.ResearchCommand) == 0 {
		p.ResearchCommand = w.ResearchCommand
	}
	if len(p.AcceptanceCommand) == 0 {
		p.AcceptanceCommand = w.AcceptanceCommand
	}
	return p
}

// DefaultWorker returns the built-in [worker] defaults.
func DefaultWorker() Worker {
	return Worker{
		Harness:             WorkerHarnessPi,
		Harnesses:           []string{WorkerHarnessPi},
		Command:             []string{},
		ResearchCommand:     []string{},
		AcceptanceCommand:   []string{},
		ResearchPersona:     "architect",
		OrchestratorPersona: "build-orchestrator",
		FallbackPersona:     "mid-engineer",
		Env:                 map[string]string{},
		Wrapper:             []string{},
		Limits:              DefaultLimits(),
		EnvPolicy:           DefaultEnvPolicy(),
		Sandbox:             DefaultSandbox(),
	}
}

// Worktree is per-run git worktrees, so concurrent panes never share a
// checkout.
type Worktree struct {
	Enabled bool `toml:"enabled"`
	// Where worktrees are created, relative to the repo root.
	Root           string `toml:"root"`
	NameTemplate   string `toml:"name_template"`
	BranchTemplate string `toml:"branch_template"`
	BaseRef        string `toml:"base_ref"`
	// Repo-relative files copied into a fresh worktree — gitignored
	// credentials a worktree does not inherit but the work needs.
	CopyPaths StringList `toml:"copy_paths"`
	// Commands run in the fresh worktree before the agent starts. An array
	// of argv arrays, words stringified — see ArgvList.
	SetupCommands ArgvList `toml:"setup_commands"`
	// Drop the worktree when its run is reaped, unless a molecule the run
	// declared is still open (internal/scheduler dropWorktree). It does not
	// gate the sweep (sweep_enabled).
	RemoveOnArchive bool `toml:"remove_on_archive"`
	// Gates only the loop's automatic worktree sweep. `shachar worktrees`
	// runs with or without --apply regardless of this key.
	SweepEnabled bool `toml:"sweep_enabled"`
	// Whole days counted from the bead's close before unmerged or dirty work
	// is saved and its tree removed; also the mtime age after which non-goal
	// scratch is removed. 0 means no wait.
	SweepGraceDays int `toml:"sweep_grace_days"`
	// Age in whole days after which a hidden ref under refs/lotan/reaped/
	// is deleted.
	SweepRefRetentionDays int `toml:"sweep_ref_retention_days"`
	// Branch an epic's integration branch is named by; {id} and {slug}
	// expand. Default "epic/{id}".
	EpicBranchTemplate string `toml:"epic_branch_template"`
	// Strip gitignored build-artifact directories from idle/parked worktrees
	// during disk hygiene passes.
	StripArtifactsEnabled bool `toml:"strip_artifacts_enabled"`
	// Single-segment directory basenames eligible for gitignored artifact
	// stripping (never tracked files).
	ArtifactDirs StringList `toml:"artifact_dirs"`
}

// DefaultWorktree returns the built-in [worktree] defaults.
func DefaultWorktree() Worktree {
	return Worktree{
		Enabled:               true,
		Root:                  "..",
		NameTemplate:          "lotan-{slug}",
		BranchTemplate:        "sched/{slug}",
		BaseRef:               "origin/main",
		CopyPaths:             []string{},
		SetupCommands:         [][]string{},
		RemoveOnArchive:       true,
		SweepEnabled:          true,
		SweepGraceDays:        1,
		SweepRefRetentionDays: 30,
		EpicBranchTemplate:    "epic/{id}",
		StripArtifactsEnabled: true,
		ArtifactDirs: []string{
			"target",
			"node_modules",
			".venv",
			".gradle",
			"dist",
			"build",
			".next",
			".nuxt",
			"__pycache__",
			".pytest_cache",
			".mypy_cache",
			".ruff_cache",
		},
	}
}

// FleetDecl is one domain a single conductor process serves.
//
// A conductor anchored to a zellij session rather than a home pane can
// serve several domains, round-robining between them; each [[fleets]] entry
// names one domain it works and the tab its panes report progress in — the
// role a single-fleet scheduler's home tab plays today, made explicit
// because there is no longer exactly one home tab to derive it from.
//
// NOTE the key/field mismatch: the TOML key is `tab`, the field is TabBase.
// The row is decoded directly by that tag; [[fleets]] is retired, so Load
// warns, ignores and clears it (selection_mode.go).
type FleetDecl struct {
	// The domain this fleet works and the value its runs are attributed to
	// (see Selection.Domain's FOOTGUN note — ownership and selection are
	// the same field here on purpose, one entry per fleet, unlike the
	// shared Selection.Domain a single-fleet scheduler derives from its tab
	// name).
	Domain string `toml:"domain"`
	// The tab base name this fleet's panes report progress in, combined
	// with Zellij.SlavesTabSuffix the way a single-fleet scheduler's home
	// tab name is today. Empty resolves to the domain, capitalized, at load
	// time. Load returns no FleetDecl at all: [[fleets]] is retired.
	TabBase string `toml:"tab"`
}

// DefaultFleetDecl returns a zero FleetDecl. There is no meaningful default
// domain: a [[fleets]] row is ignored, which
// is why this exists only for symmetry with the other sections.
func DefaultFleetDecl() FleetDecl {
	return FleetDecl{Domain: "", TabBase: ""}
}

// FleetSlice is the cgroup slice the whole fleet is bound under.
//
// Mirrors Limits' cgroup layer one level up: inert on its own, exactly like
// that layer, until worker.limits.cgroup = true scopes each pane's own
// systemd scope beneath this slice. Meaningful only when a single conductor
// is round-robining several [[fleets]] — a lone fleet has nothing to share
// the ceiling with.
type FleetSlice struct {
	// The systemd slice name every pane is nested under WHENEVER
	// worker.limits.cgroup is on: it is rendered as `--slice=<name>.slice`
	// on the pane's own `systemd-run` scope. With that layer off no scope is
	// created and this names nothing. Not gated on MemoryHigh below: the
	// slice is where the panes live, and `systemd-run --slice=` creates it
	// implicitly, so nesting does not wait for a ceiling to be configured —
	// which is also what keeps the admission gate's slice-scoped
	// memory.pressure probe reading a cgroup that contains the fleet rather
	// than an empty one.
	//
	// Bare here — no `.slice` suffix — so a value already carrying it would
	// not double up wherever it is rendered. Restricted to the character
	// set a systemd unit name component accepts; see RequireSliceName.
	Slice string `toml:"slice"`
	// Systemd size string for the fleet-wide MemoryHigh= on that slice —
	// the ceiling every pane's own worker.limits.memory_high divides:
	// floor(fleet.memory_high / worker.limits.memory_high) panes can run at
	// their own per-pane ceiling before the slice's reclaim pressure kicks
	// in first. Empty means "not requested", matching Limits.MemoryHigh;
	// zero is refused for the same reason it is there — a zero slice
	// ceiling reclaims the whole fleet to a standstill, not just one pane.
	MemoryHigh string `toml:"memory_high"`
	// Systemd size string for the fleet-wide MemorySwapMax=. "0", the
	// default, keeps the whole fleet's slice out of swap, mirroring
	// Limits.MemorySwapMax — and like that field, "0" is the one value this
	// key accepts as zero.
	MemorySwapMax string `toml:"memory_swap_max"`
}

// DefaultFleetSlice returns the built-in [fleet] defaults.
func DefaultFleetSlice() FleetSlice {
	return FleetSlice{
		Slice:         "lotan-fleet",
		MemoryHigh:    "",
		MemorySwapMax: "0",
	}
}

// Guardrails is what the scheduler refuses to launch, however well-labelled.
//
// These are not selection policy — they are the limits on handing a bead to
// an agent whose permission prompts are switched off.
type Guardrails struct {
	// Never launch a bypass-permission agent in the primary checkout. If
	// worktrees are disabled, the scheduler refuses to spawn at all.
	RequireWorktree bool `toml:"require_worktree"`
	// Beads carrying any of these need a person at the keyboard, no matter
	// what else they are labelled. Matched like exclusions: bare label or
	// the value of a dimension:value state label.
	//
	// deploy/production/prod are deliberately absent. A bead accepted into
	// this pool is already scoped and accepted, and that acceptance covers
	// the rollout the bead implies; refusing every deploy would only mean
	// shipping code that never takes effect. Work needing a maintenance
	// window is kept out of the pool instead (unlabelled, or parked with
	// needs-human/scheduled), and an unattended deploy still halts at any
	// destructive or irreversible checklist item.
	//
	// That rationale concerns a bead whose CHANGE implies a rollout. A deploy
	// bead (labelled `deploy`) is admitted by selection under the ordinary
	// gates and skipped while the active run that filed it owns it. The
	// default list does not name `deploy`, but adding it here refuses every
	// deploy bead unattended (the guardrail matches label tokens).
	NeverUnattended StringList `toml:"never_unattended"`
	// Cap on panes started in a single tick, so a mistaken config ramps up
	// rather than launching a full fleet at once.
	MaxSpawnsPerTick int `toml:"max_spawns_per_tick"`
	// How long a freshly spawned pane may stay silent before the tick calls
	// it out. zellij keeps a pane open after its command exits, so a
	// wrapper that died on its first instruction — a bad worker command, an
	// argv the CLI rejects — looks exactly like one quietly working. The
	// wrapper journals worker.started immediately, so silence past this is
	// a real fault. 0 disables the check.
	SilentPaneSeconds float64 `toml:"silent_pane_seconds"`
	// How many runs of one bead may die with the bead still open before the
	// scheduler stops handing it back and marks it blocked instead. The
	// circuit breaker on the release loop: without it a bead that fails the
	// same way every time is re-claimed and re-killed forever, burning a
	// slot each round. Counted per BEAD in the shared scheduler journal, not
	// per run, and cleared by a normal completion — so an intermittent
	// failure never accumulates across unrelated successes. Must be at
	// least 1; the loader refuses anything lower rather than reinterpreting
	// it at the decision site, so the threshold is what the config says.
	DeadWorkerAttempts int `toml:"dead_worker_attempts"`
	// How long after its worker exits a run may sit before the scheduler
	// calls it dead. The bias is deliberately toward the FALSE NEGATIVE:
	// missing a dead worker for one more tick costs a slot for thirty
	// seconds, while releasing a live one takes a bead away from a working
	// agent. It is a duration and not an ordering test because a normal
	// completion can journal worker.finished before or after
	// worker.completed, so no order is safe to read — but in both orders
	// `bd` has the bead closed long before this elapses. 0 disables the
	// check, exactly as SilentPaneSeconds does.
	DeadWorkerGraceSeconds float64 `toml:"dead_worker_grace_seconds"`
	// Hold a spawn when MemAvailable from /proc/meminfo is below this many
	// MiB. 0 disables the check, matching SilentPaneSeconds above.
	//
	// Defaults to 0 here on purpose, and NOT to the fleet's real number:
	// tests build their Config straight from these defaults
	// and never reads the committed layer, so a non-zero default here would
	// make every scheduler test read the real /proc/meminfo of whatever
	// machine happens to run them. Committed policy is where the fleet's
	// actual number lives; the code default stays off.
	MinMemoryAvailableMB float64 `toml:"min_memory_available_mb"`
	// Hold a spawn when the `some avg10` figure from /proc/pressure/memory
	// is above this percentage. 0 disables the check, same convention as
	// above. Same reason for defaulting to 0 rather than a real threshold —
	// see MinMemoryAvailableMB just above.
	MaxMemoryPressure float64 `toml:"max_memory_pressure"`
}

// DefaultGuardrails returns the built-in [guardrails] defaults.
func DefaultGuardrails() Guardrails {
	return Guardrails{
		RequireWorktree:        true,
		NeverUnattended:        []string{"destructive", "secrets"},
		MaxSpawnsPerTick:       1,
		SilentPaneSeconds:      120.0,
		DeadWorkerAttempts:     3,
		DeadWorkerGraceSeconds: 120.0,
		MinMemoryAvailableMB:   0.0,
		MaxMemoryPressure:      0.0,
	}
}

// Reap is when a finished run's pane is culled.
//
// The scheduler does NOT merge and does NOT close beads. The pane's own
// agent owns its work to the end: it lands the pull request once CI is
// green, closes its bead, and reports that it is done. The scheduler
// watches for the bead to go closed and only then culls the pane and frees
// the slot.
//
// Keeping the merge inside the pane matters — the agent that wrote the
// change is the one holding the context to fix a red check or a review
// comment, whereas a supervisor merging on its behalf would be acting on a
// summary.
type Reap struct {
	// Also require the run's pull request to be merged before culling. A
	// guard against a pane that closes its bead without landing the work;
	// off by default because a closed bead is the agreed completion signal.
	RequirePRMerged bool `toml:"require_pr_merged"`
}

// DefaultReap returns the built-in [reap] defaults.
func DefaultReap() Reap {
	return Reap{RequirePRMerged: false}
}

// Reload is whether a long-running loop restarts into its own edited source.
//
// On by default: a fleet is normally fixed while it runs, so a scheduler
// silently executing the code it started with hours ago is the surprise,
// not the restart. Turn it off to pin a loop to the code it launched with.
type Reload struct {
	Enabled bool `toml:"enabled"`
}

// DefaultReload returns the built-in [reload] defaults.
func DefaultReload() Reload {
	return Reload{Enabled: true}
}

// Refresh is keeping live checkouts on the instructions that are current.
//
// [reload] restarts the LOOP into edited code and [prompts] TELLS the agents
// their instructions moved. Neither changes a single file on disk — and a
// worker pane reads its skills and workflows out of a worktree cut from
// origin/main hours ago, where nothing has moved since. This is the third
// leg: fetch, and rebase the branches that fell behind, so that the notice
// and the files agree.
type Refresh struct {
	Enabled bool `toml:"enabled"`
	// Seconds between fetches — NOT per tick. A tick is 30 seconds by
	// default and a fetch is a network round trip; the work this does is
	// worth doing hourly and is only this frequent so a skill fixed mid-run
	// reaches the panes still working. 0 turns the phase off while keeping
	// the settings.
	IntervalSeconds float64 `toml:"interval_seconds"`
	// The paths a commit must touch to be worth moving a branch for, as git
	// pathspecs. Only agent-facing files: the neutral agent assets, the
	// formulas its workflows pour, and the root entrypoint.
	//
	// This decides WHETHER a branch is moved, not how far: the rebase that
	// follows replays it onto the whole base ref, because git has no way to
	// rebase onto a subset of one. So widening this does not widen what a
	// run can conflict with — it widens how OFTEN a run is disturbed, and
	// every rebase is a chance to collide with the work the pane is doing.
	// Empty is refused at load — turn the phase off instead.
	Paths StringList `toml:"paths"`
	// Also fast-forward the checkout the SCHEDULER ITSELF runs from. That
	// repo is where [reload] and [prompts] read their files, so a fleet
	// that never pulls it is one whose own instructions can never change.
	// Held to a stricter rule than a worktree — fast-forward only, and only
	// while it is on the base ref's branch — because a local commit there
	// is a human's.
	IncludeRepoRoot bool `toml:"include_repo_root"`
	// Seconds the short-lived LLM `main-sync` pane gets to merge the base ref
	// into the primary checkout before the scheduler gives up on it (leaving
	// the pane open and backing off that head/base SHA pair). 0 or negative
	// disables spawning that pane; the deterministic fast-forward and clean
	// merge of the primary checkout stay active.
	MainSyncTimeoutSeconds float64 `toml:"main_sync_timeout_seconds"`
}

// DefaultRefresh returns the built-in [refresh] defaults.
func DefaultRefresh() Refresh {
	return Refresh{
		Enabled:         true,
		IntervalSeconds: 300.0,
		Paths: []string{
			".lotan",
			".beads/formulas",
			"AGENTS.md",
		},
		IncludeRepoRoot:        true,
		MainSyncTimeoutSeconds: 600.0,
	}
}

// Tracker is when the scheduler commits tracker state on its own.
//
// Claim and hand-off commits are made by the workflows at their own points;
// this is the third point, a bounded window between them so a long run's
// tracker writes are not left uncommitted indefinitely.
type Tracker struct {
	// Seconds between interval commits, on the conductor's in-memory clock.
	// The first interval starts when the conductor starts. 0 (or negative)
	// turns the phase off.
	CommitIntervalSeconds float64 `toml:"commit_interval_seconds"`

	// Shape, ServerHost and ServerPort are the tracker identity keys as the user layers set
	// them (nil = not set; an unset shape is local). Anywhere else they are retired, warned
	// about and never decoded, as server_database is in every layer: the database comes from
	// .beads/metadata.json. Read the loaded-config view with Identity, and the full identity
	// (with the database) with ReadTrackerIdentity.
	Shape      *string `toml:"shape"`
	ServerHost *string `toml:"server_host"`
	ServerPort *int64  `toml:"server_port"`

	// External is the external issue tracker tickets are imported from
	// ([tracker.external], local-only). See enterprise.go.
	External TrackerExternal `toml:"external"`
}

// DefaultTracker returns the built-in [tracker] defaults.
func DefaultTracker() Tracker {
	return Tracker{CommitIntervalSeconds: 300, External: DefaultTrackerExternal()}
}

// Stall is when the scheduler decides the agent in a pane has stopped.
//
// Detection is non-cooperative: it reads a pane's viewport and asks the
// agent nothing, because the agent that most needs to report — one frozen
// at a prompt — is not running and cannot. Two independent signals must
// agree: nothing written by the pane for GraceSeconds, AND a viewport that
// is byte-identical across SettleSeconds. Either alone is an ordinary
// state; a long shell command is silent, and any screen is still between
// repaints.
type Stall struct {
	// Off means the scheduler never reads a pane's content at all.
	Enabled bool `toml:"enabled"`
	// How long a pane may go without its agent journalling anything before
	// the scheduler bothers to look at its screen. Deliberately generous: a
	// late marker is a nuisance, while a false one on a working pane
	// teaches whoever reads the tab bar to ignore the marker — and then the
	// signal is worth nothing. 0 disables the check, exactly as
	// guardrails.silent_pane_seconds does.
	GraceSeconds float64 `toml:"grace_seconds"`
	// How long a pane whose agent has not reported ANYTHING since its spawn or
	// revive may go quiet before the scheduler looks at its screen — the
	// wrapper's own events (worker.started, worker.limits, worker.usage,
	// worker.finished, worker.failed) do not count. Catches
	// an agent stuck before its first report, such as a harness waiting at a
	// project-trust prompt, in minutes rather than after GraceSeconds; the same
	// byte-identical-screen confirmation still applies, which is what keeps a
	// busy agent that simply has not reported yet unflagged. Only ever SHORTENS
	// the check: 0 (or any value >= GraceSeconds) leaves GraceSeconds alone, and
	// with the check off (Enabled false, or GraceSeconds 0) it does nothing.
	FirstReportGraceSeconds float64 `toml:"first_report_grace_seconds"`
	// The gap between the two viewport samples that decide whether the
	// screen is moving. It only has to outlast the slowest repaint of a
	// busy agent — which is why it is a number here rather than an
	// assumption baked into the code about what a pane looks like. Unlike
	// GraceSeconds, 0 is NOT an off switch here: it samples twice back to
	// back, which almost always matches, and makes the check as
	// trigger-happy as it can be. Negative or non-finite is refused at load
	// — it is slept on directly.
	SettleSeconds float64 `toml:"settle_seconds"`
}

// DefaultStall returns the built-in [stall] defaults.
func DefaultStall() Stall {
	return Stall{
		Enabled:                 true,
		GraceSeconds:            900.0,
		FirstReportGraceSeconds: 180.0,
		SettleSeconds:           3.0,
	}
}

// Compact is when the loop resets the pane it is itself supervised from, and
// what it says next.
//
// Every other mechanism in this package reaches DOWN into a worker pane.
// This one reaches UP, into the home pane the loop was started from — the
// supervising agent's own terminal — because that agent is the one part of
// the fleet that cannot recycle its own context. A worker pane is reaped and
// respawned every bead; the supervisor is never reaped, so it accumulates
// every tick report it has ever read, and the only thing it needed from any
// of them was the last one. A reset plus a one-line brief hands it back the
// two facts it cannot re-derive — what closed since it last looked, and that
// the loop typing at it is still running — and everything else it re-derives
// from `status`, which is the design the runbook already rests on.
//
// OFF by default, and deliberately: this types into a pane on the strength
// of an assumption about what is reading it. ResetLine and SkillCommand are
// harness bindings exactly like [worker] command — a reset verb one agent
// CLI understands is a line of prose to the next, and a plain shell would
// run it — so they, and switching this on, belong in the local config rather
// than the committed policy.
type Compact struct {
	// Nothing here happens unless this is on. Off means the loop never
	// reads and never writes the home pane, the same way stall.enabled =
	// false means no worker pane is ever read.
	Enabled bool `toml:"enabled"`
	// Reset when a bead closes. The natural checkpoint: a closed bead is
	// the moment a measurable slice of the supervisor's context — a whole
	// run's history, its pull request, its journal — stops being worth
	// anything.
	OnBeadClosed bool `toml:"on_bead_closed"`
	// Reset when the supervisor's context passes this many tokens, whether
	// or not anything closed. A long stretch of ticks with no completion
	// still accumulates; this is the ceiling that catches it.
	TokenThreshold int `toml:"token_threshold"`
	// Argv of a command printing the supervisor's current context size, in
	// tokens, on stdout. How to measure that is a property of whichever
	// agent occupies the pane, not of this repository, so there is no
	// default and no fallback: empty means the token ceiling above is
	// simply not enforced, and the bead-close trigger still works. It is
	// run with LOTAN_COMPACT_NONCE set to the marker the last
	// brief typed into the pane (empty before the first reset), which is
	// what lets a probe tell the session it is measuring apart from any
	// other the same agent has open on the same repository.
	TokensCommand StringList `toml:"tokens_command"`
	// The line typed to reset the pane's agent. A harness binding.
	ResetLine string `toml:"reset_line"`
	// How the pane's agent is told to load the scheduler runbook again,
	// typed at the head of the brief. A harness binding; empty sends the
	// brief without it, which is honest but leaves a reset agent to find
	// the runbook on its own.
	SkillCommand string `toml:"skill_command"`
	// The gap between the two viewport samples that decide whether the pane
	// is moving — the same two-identical-reads test the stall check uses,
	// and it is made twice: before the reset ("is this agent mid-turn, so
	// leave it alone?") and after it ("has it finished coming back?"). 0
	// skips both looks.
	SettlePollSeconds float64 `toml:"settle_poll_seconds"`
	// How long to keep sampling. Before the reset, a pane still moving at
	// the timeout defers the whole thing to a later tick — a reset typed at
	// a busy agent queues and arrives as a prompt, which drops nothing and
	// leaves the brief explaining a reset that never happened. After it,
	// the brief goes in regardless: one that arrives early may be swallowed
	// by a resetting terminal, but one that never arrives leaves an agent
	// with no idea why its context went blank, which is worse. 0 skips both
	// looks.
	SettleTimeoutSeconds float64 `toml:"settle_timeout_seconds"`
	// How long after a reset the next one is refused. Two jobs, and the
	// second is what sets the floor: an agent needs long enough between
	// resets to actually act on a brief, and a token probe needs long
	// enough to notice the session it was measuring has been replaced —
	// without this, a probe still reading the pre-reset session reports the
	// same over-threshold number every tick and the pane is cleared on
	// every one of them. Beads that close inside the window are not lost:
	// they accumulate and are named by the next brief.
	CooldownSeconds float64 `toml:"cooldown_seconds"`
}

// DefaultCompact returns the built-in [compact] defaults.
func DefaultCompact() Compact {
	return Compact{
		Enabled:              false,
		OnBeadClosed:         true,
		TokenThreshold:       100_000,
		TokensCommand:        []string{},
		ResetLine:            "/clear",
		SkillCommand:         "",
		SettlePollSeconds:    1.0,
		SettleTimeoutSeconds: 60.0,
		CooldownSeconds:      300.0,
	}
}

// Prompts is which files are INSTRUCTIONS, so a change to them can be
// noticed.
//
// Distinct from [reload], which watches the files that decide how the loop
// itself behaves and restarts into them. These are the files that decide how
// the AGENTS behave, and neither audience can be restarted into them: the
// supervisor is a session with a context, and a worker pane holds a live
// agent that must not be killed mid-run. So a change here is TOLD, not
// applied — the supervisor is reset and re-briefed, and every tracked pane
// is sent one notice.
//
// Two lists because there are two audiences and the wrong action for each is
// expensive. A worker workflow document changing is not the supervisor's
// business; resetting its context for one would throw away everything it
// holds over a document it does not act on.
//
// Entries are repo-relative and may be globs. An empty list disables its
// half: there is no separate switch, because a list of prompt files that
// names nothing IS the off position. Harness-specific instruction files
// belong in the local config beside [worker] command, for the same reason it
// lives there.
type Prompts struct {
	// Selecting the canonical Scheduler or Research core body also watches its
	// immediate regular Markdown reference leaves for that audience only.
	// Default-list provenance is tracked independently for each audience.
	supervisorDefault bool
	workerDefault     bool
	// What the agent in the HOME pane reads: its runbook. A change resets
	// that pane (subject to [compact], which owns whether typing into it is
	// allowed at all) so the new session reads the new text.
	Supervisor StringList `toml:"supervisor"`
	// What the agent in a WORKER pane is told to do. A change briefs every
	// tracked pane once.
	//
	// [worker] command and InjectedPrompts are always part of this,
	// whatever is listed here: the command template IS the prompt, and the
	// scheduler injects sentences of its own into it. Listing files adds
	// the documents that prompt names — the workflow it invokes, the
	// formula that workflow pours — which are where the instructions
	// actually live.
	Worker StringList `toml:"worker"`
}

// SupervisorDefault reports whether the supervisor list came from built-in defaults.
func (p Prompts) SupervisorDefault() bool { return p.supervisorDefault }

// WorkerDefault reports whether the worker list came from built-in defaults.
func (p Prompts) WorkerDefault() bool { return p.workerDefault }

// DefaultPrompts returns the built-in [prompts] defaults.
func DefaultPrompts() Prompts {
	return Prompts{
		supervisorDefault: true,
		workerDefault:     true,
		Supervisor: []string{
			".lotan/skills/lotan-scheduler.md",
			".lotan/skills/lotan-drain.md",
		},
		Worker: []string{
			".lotan/workflows/lotan-build.md",
			".lotan/skills/lotan-research.md",
			".beads/formulas/lotan-build.formula.toml",
			".beads/formulas/lotan-build-direct.formula.toml",
			".beads/formulas/lotan-research.formula.toml",
		},
	}
}

// Config is the fully-resolved scheduler configuration.
type Config struct {
	// RepoRoot is not a config key — it is resolved by the caller and
	// carried here so every derived path has one origin.
	RepoRoot string `toml:"repo_root"`
	// StateDir is the one top-level path key: where run journals and the
	// archive live. Defaults beside the repo, at LocalConfigRelDir.
	StateDir            string      `toml:"state_dir"`
	PollIntervalSeconds float64     `toml:"poll_interval_seconds"`
	Zellij              Zellij      `toml:"zellij"`
	Multiplexer         Multiplexer `toml:"multiplexer"`
	Selection           Selection   `toml:"selection"`
	Worker              Worker      `toml:"worker"`
	Antigravity         Antigravity `toml:"antigravity"`
	Worktree            Worktree    `toml:"worktree"`
	// Fleets are the domains a single conductor round-robins between. Empty
	// (the default) means "one fleet, derived from the home tab", exactly
	// today's shape — see FleetDecl.
	Fleets []FleetDecl `toml:"fleets"`
	// Fleet is the fleet-wide cgroup slice Fleets share. Meaningless with a
	// single fleet, so its defaults are inert regardless — see FleetSlice.
	Fleet      FleetSlice `toml:"fleet"`
	Guardrails Guardrails `toml:"guardrails"`
	Reap       Reap       `toml:"reap"`
	Reload     Reload     `toml:"reload"`
	Refresh    Refresh    `toml:"refresh"`
	Tracker    Tracker    `toml:"tracker"`
	Stall      Stall      `toml:"stall"`
	Compact    Compact    `toml:"compact"`
	Prompts    Prompts    `toml:"prompts"`
	// Usage is the subscription-usage throttle's configuration.
	Usage Usage `toml:"usage"`
	// Update is which release channel this fleet follows; see update.go.
	Update Update `toml:"update"`
	// Telemetry is the [telemetry] table `shachar init` renders the user
	// telemetry file from: the kill switch, endpoints, protocol, signals,
	// credential source, headers and local-log cap. Go-only. enabled and
	// [telemetry.attributes] are committable; every other key is local-only
	// and refused in a committed layer. See telemetry.go.
	Telemetry Telemetry `toml:"telemetry"`
	// SpawnBudget is the per-persona spawn time budget; see spawn.go.
	SpawnBudget SpawnBudget `toml:"spawn_budget"`
	// TopTier names the top tier (and, deprecated, the persona whose model defined
	// frontier); see spawn.go.
	TopTier TopTier `toml:"top_tier"`
	// Server is the shachar-server hub this user's loops report to
	// (local-only, off by default); see server.go.
	Server Server `toml:"server"`
	// Git is the corporate git hygiene workers follow; see enterprise.go.
	Git GitPolicy `toml:"git"`
	// Forge is the code forge and its PR review loop; see enterprise.go.
	Forge ForgeConfig `toml:"forge"`
	// Notifications is where the operator is told a run needs them
	// (local-only); see enterprise.go.
	Notifications Notifications `toml:"notifications"`
	// Supervisor is the supervisor pane's local-only configuration
	// ([supervisor.alerts] and [supervisor.renovate]); see supervisor.go.
	Supervisor Supervisor `toml:"supervisor"`
	// Disk is the local-only workstation disk hygiene and pressure hold
	// configuration ([disk]); see disk.go.
	Disk Disk `toml:"disk"`
	// ReleasePipeline holds local-only CLI defaults for the agentic release
	// pipeline ([release_pipeline]); see release_pipeline.go.
	ReleasePipeline ReleasePipeline `toml:"release_pipeline"`

	// retired and retiredWarned are load bookkeeping for the drains mode's
	// retired-key warnings (see selection_mode.go); they are never decoded or
	// printed. Both stay nil until a layer sets a retired key.
	retired       []retiredKey
	retiredWarned map[string]bool
}

// Antigravity configures native Antigravity quota polling (never worker routing).
type Antigravity struct {
	// DefaultFamily is accepted for existing configs but no longer routes panes.
	DefaultFamily string `toml:"default_family" json:"default_family"`
	// PublishMixedCache controls native Antigravity polling and mixed cache
	// publication. Default true; explicit local false opts out.
	PublishMixedCache bool `toml:"publish_mixed_cache" json:"publish_mixed_cache"`
	// ClaudeReviewOrder is the ordered backends a cross-family Claude review
	// tries (local-only): a non-empty, unique subset of "agy" and "pi".
	// Default ["agy", "pi"].
	ClaudeReviewOrder []string `toml:"claude_review_order" json:"claude_review_order"`
}

// The [antigravity] claude_review_order backends.
const (
	ClaudeReviewAgy = "agy"
	ClaudeReviewPi  = "pi"
)

func DefaultAntigravity() Antigravity {
	return Antigravity{PublishMixedCache: true, ClaudeReviewOrder: []string{ClaudeReviewAgy, ClaudeReviewPi}}
}

// Equal reports whether a and b configure the same thing.
func (a Antigravity) Equal(b Antigravity) bool {
	return a.DefaultFamily == b.DefaultFamily && a.PublishMixedCache == b.PublishMixedCache &&
		slices.Equal(a.ClaudeReviewOrder, b.ClaudeReviewOrder)
}

// AllowsPiReviewFailover reports whether a Claude review may fall back to Pi
// (ClaudeReviewOrder lists "pi"; an unset order is the default, which does).
func (a Antigravity) AllowsPiReviewFailover() bool {
	return len(a.ClaudeReviewOrder) == 0 || slices.Contains(a.ClaudeReviewOrder, ClaudeReviewPi)
}

// validateClaudeReviewOrder refuses an empty, unknown or duplicate order.
func validateClaudeReviewOrder(order []string, path string) error {
	if len(order) == 0 {
		return errs.Configf("%s: antigravity.claude_review_order must not be empty: list %q and/or %q", path, ClaudeReviewAgy, ClaudeReviewPi)
	}
	seen := map[string]bool{}
	for _, b := range order {
		if b != ClaudeReviewAgy && b != ClaudeReviewPi {
			return errs.Configf("%s: antigravity.claude_review_order entry %q must be %q or %q", path, b, ClaudeReviewAgy, ClaudeReviewPi)
		}
		if seen[b] {
			return errs.Configf("%s: antigravity.claude_review_order lists %q twice", path, b)
		}
		seen[b] = true
	}
	return nil
}

// Usage configures the throttle that lowers the fleet's pane ceiling as the
// provider subscription's usage rate climbs. The thresholds and the cap curve
// are deliberately NOT configurable (a knob would invite a config that
// contradicts the normative tables); only cadences, grace, staleness, the
// endpoint, the auth store, account discovery and the billing mode are.
//
// This is Go source, not a neutral doc, so product names are allowed here.
type Usage struct {
	// Mode is the fleet's billing mode: UsageModeSubscription (default) runs
	// the subscription usage machinery — polling, the throttle and the
	// handoff ledger; UsageModeAPI (pay-per-token API keys) runs none of it.
	// It may be set in any layer, including the committed one, and resolves
	// by ordinary layer order. In either mode the whole section is still
	// validated.
	Mode string `toml:"mode"`
	// AuthFile is the agent harness's OAuth store (default
	// ~/.pi/agent/auth.json). "~" expands; a relative path is joined to the
	// repo root. Shachar only ever reads it.
	AuthFile string `toml:"auth_file"`
	// AuthKey is the legacy single-key spelling, read as auth_keys =
	// [auth_key]; local-only; after Load it equals AuthKeys[0].
	AuthKey string `toml:"auth_key"`
	// AuthKeys lists the provider auth keys in priority order (the provider
	// name IS the auth key: anthropic, openai-codex). The first is the base
	// provider and is always discovered. May be set in any layer, including
	// the committed one (it names store entries, not where the store lives).
	AuthKeys []string `toml:"auth_keys"`
	// ProviderWeights weighs each listed key's share of the fleet width
	// (positive integers; a listed key without a weight weighs 1). May be
	// set in any layer.
	ProviderWeights map[string]int `toml:"provider_weights"`
	// DiscoverAccounts polls every <auth_key>-account-<N> entry of the
	// auth store too, alongside the base account (default true); false
	// polls the base account only. It may be set in any layer, including
	// the committed one, because it only narrows which accounts are
	// polled and cannot redirect a credential.
	DiscoverAccounts bool `toml:"discover_accounts"`
	// PollSeconds is the interval between reads of the agent harness's failover
	// state file and the auth store's keys (default 300). Must be > 0 and at
	// least MinUsagePollSeconds.
	PollSeconds float64 `toml:"poll_seconds"`
	// StaleAfterSeconds is how long the latest successful sample stays valid
	// after polls start failing (default 900). Negative reads as 0.
	StaleAfterSeconds float64 `toml:"stale_after_seconds"`
	// HandoffGraceSeconds is how long a pane gets, after being asked to hand
	// off, before it is closed (default 120). Negative reads as 0.
	HandoffGraceSeconds float64 `toml:"handoff_grace_seconds"`
	// AgyFallback is the google-ai-ultra → Claude + agy fallback policy:
	// UsageAgyFallbackAuto (default) lets a latch engage it, UsageAgyFallbackOff
	// never does, UsageAgyFallbackForce holds it on. It may be set in any
	// layer, including the committed one, and resolves by ordinary layer
	// order; any other value is refused naming the layer that set it.
	AgyFallback string `toml:"agy_fallback"`
	// APIBudget is the API-mode spend caps and rate-limit backoff
	// ([usage.api_budget], local-only); see usage.go.
	APIBudget APIBudget `toml:"api_budget"`
}

const (
	// UsageModeSubscription is the default billing mode: the fleet runs on
	// provider subscriptions, so the usage throttle polls and throttles.
	UsageModeSubscription = "subscription"
	// UsageModeAPI is the pay-per-token billing mode: no subscription usage
	// is polled, throttled or recorded.
	UsageModeAPI = "api"
)

// The [usage] agy_fallback spellings.
const (
	UsageAgyFallbackAuto  = "auto"
	UsageAgyFallbackOff   = "off"
	UsageAgyFallbackForce = "force"
)

// APIMode reports whether the section selects UsageModeAPI. Any other value,
// including the zero Usage's empty Mode, reads as subscription.
func (u Usage) APIMode() bool { return u.Mode == UsageModeAPI }

// DefaultUsage returns the built-in [usage] defaults.
func DefaultUsage() Usage {
	return Usage{
		Mode:                UsageModeSubscription,
		AuthFile:            usage.DefaultAuthFile,
		AuthKey:             "",
		DiscoverAccounts:    true,
		PollSeconds:         300,
		StaleAfterSeconds:   900,
		HandoffGraceSeconds: 120,
		AgyFallback:         UsageAgyFallbackAuto,
		APIBudget:           DefaultAPIBudget(),
	}
}

// UsageDirName is the state-dir entry the throttle's ledger lives in, a
// sibling of runs/ (run discovery scans runs/ only, so it is never mistaken
// for a run).
const UsageDirName = "usage"

// UsageDir is where the throttle's ledger lives: <state>/usage.
func (c Config) UsageDir() string {
	return filepath.Join(c.StateDir, UsageDirName)
}

// UsageJournalPath is the throttle ledger file, <state>/usage/journal.jsonl —
// the one source of that path for production and tests alike.
func (c Config) UsageJournalPath() string {
	return filepath.Join(c.UsageDir(), journal.JournalFilename)
}

// DefaultConfig returns the fully-defaulted configuration VALUES for repoRoot.
// It does no I/O — it never consults HOME or Git, creates a directory or
// reads a layer — so direct synthetic callers can hand it a root that does
// not exist. Its StateDir is the deterministic fixture path
// <repoRoot>/LocalConfigRelDir, NOT a production default: Load replaces it
// with Layout.DefaultStateDir, and no production caller may fall back to it.
func DefaultConfig(repoRoot string) Config {
	return Config{
		RepoRoot:            repoRoot,
		StateDir:            filepath.Join(repoRoot, LocalConfigRelDir),
		PollIntervalSeconds: 30.0,
		Zellij:              DefaultZellij(),
		Multiplexer:         DefaultMultiplexer(),
		Selection:           DefaultSelection(),
		Worker:              DefaultWorker(),
		Worktree:            DefaultWorktree(),
		Fleets:              []FleetDecl{},
		Fleet:               DefaultFleetSlice(),
		Guardrails:          DefaultGuardrails(),
		Reap:                DefaultReap(),
		Reload:              DefaultReload(),
		Refresh:             DefaultRefresh(),
		Tracker:             DefaultTracker(),
		Stall:               DefaultStall(),
		Compact:             DefaultCompact(),
		Prompts:             DefaultPrompts(),
		Usage:               DefaultUsage(),
		Antigravity:         DefaultAntigravity(),
		Update:              DefaultUpdate(),
		Telemetry:           DefaultTelemetry(),
		SpawnBudget:         DefaultSpawnBudget(),
		TopTier:             TopTier{Tier: "frontier"},
		Server:              DefaultServer(),
		Git:                 DefaultGitPolicy(),
		Forge:               DefaultForge(),
		Notifications:       DefaultNotifications(),
		Supervisor:          DefaultSupervisor(),
		Disk:                DefaultDisk(),
		ReleasePipeline:     DefaultReleasePipeline(),
	}
}

// RunsDir is where per-run directories live.
func (c Config) RunsDir() string {
	return filepath.Join(c.StateDir, "runs")
}

// ArchiveDir is where a reaped run's directory is moved to.
func (c Config) ArchiveDir() string {
	return filepath.Join(c.StateDir, "archive")
}

// ValidRunID reports whether runID is a single path component that names a
// run beneath RunsDir. RunDir is a bare filepath.Join, which cleans: ".."
// escapes the runs directory, "" and "." collapse onto it, and an id holding
// a "/" names a nested directory journal discovery never sees. ValidRunID
// refuses all four. It is the shared path-escape predicate: cmd/lotan's
// validateRunID applies it to operator-supplied "--run" values, and the
// scheduler applies it to bead ids read from bd before it opens a run for
// one. It does not reserve SchedulerRunID; that is an authorization rule the
// CLI owns.
func ValidRunID(runID string) bool {
	return runID != "" && runID != "." && runID != ".." && !strings.Contains(runID, "/")
}

// RunDir is the directory belonging to one run. It does not validate runID;
// callers gate an untrusted id with ValidRunID first.
func (c Config) RunDir(runID string) string {
	return filepath.Join(c.RunsDir(), runID)
}

// RequireWorkerCommand returns the Build agent argv (for [worker] harness) or
// names how to bind it.
func (c Config) RequireWorkerCommand() ([]string, error) {
	command := c.Worker.CommandsFor(c.Worker.HarnessList()[0]).Command
	if len(command) == 0 {
		return nil, errs.Configf(
			"[worker] command is unset — the scheduler has no agent to run in a pane. "+
				"Set it in %s or export %s.",
			LocalLayerName, WorkerCmdEnv,
		)
	}
	return requireHarnessCommand(c.Worker.HarnessList()[0], command, "command (or "+WorkerCmdEnv+")")
}

// RequireResearchCommand returns the Research agent argv (for [worker]
// harness) or names its file binding.
func (c Config) RequireResearchCommand() ([]string, error) {
	command := c.Worker.CommandsFor(c.Worker.HarnessList()[0]).ResearchCommand
	if len(command) == 0 {
		return nil, errs.Configf(
			"[worker] research_command is unset — the scheduler has no agent to run a Research pane. "+
				"Set it in %s.",
			LocalLayerName,
		)
	}
	return requireHarnessCommand(c.Worker.HarnessList()[0], command, "research_command")
}

// RequireAcceptanceCommand returns the Acceptance agent argv (for [worker]
// harness), falling back to RequireWorkerCommand when [worker]
// acceptance_command is unset.
func (c Config) RequireAcceptanceCommand() ([]string, error) {
	command := c.Worker.CommandsFor(c.Worker.HarnessList()[0]).AcceptanceCommand
	if len(command) == 0 {
		return c.RequireWorkerCommand()
	}
	return requireHarnessCommand(c.Worker.HarnessList()[0], command, "acceptance_command")
}

// RequireWorkerCommandFor is RequireWorkerCommand for the listed harness
// name: the first harness is exactly RequireWorkerCommand, and a later one
// reads its own [worker.profiles.<name>] command (it never inherits the
// top-level argvs), refused when unset.
func (c Config) RequireWorkerCommandFor(name string) ([]string, error) {
	if name == "" || name == c.Worker.HarnessList()[0] {
		return c.RequireWorkerCommand()
	}
	return requireProfileCommand(name, c.Worker.CommandsFor(name).Command, "command")
}

// RequireResearchCommandFor is RequireResearchCommand for the listed
// harness name, as RequireWorkerCommandFor.
func (c Config) RequireResearchCommandFor(name string) ([]string, error) {
	if name == "" || name == c.Worker.HarnessList()[0] {
		return c.RequireResearchCommand()
	}
	return requireProfileCommand(name, c.Worker.CommandsFor(name).ResearchCommand, "research_command")
}

// RequireAcceptanceCommandFor is RequireAcceptanceCommand for the listed
// harness name, as RequireWorkerCommandFor; a later harness with no
// acceptance_command falls back to its own command.
func (c Config) RequireAcceptanceCommandFor(name string) ([]string, error) {
	if name == "" || name == c.Worker.HarnessList()[0] {
		return c.RequireAcceptanceCommand()
	}
	if command := c.Worker.CommandsFor(name).AcceptanceCommand; len(command) > 0 {
		return requireProfileCommand(name, command, "acceptance_command")
	}
	return c.RequireWorkerCommandFor(name)
}

// requireProfileCommand checks a later harness's [worker.profiles.<name>]
// key argv, refusing it when unset.
func requireProfileCommand(name string, command []string, key string) ([]string, error) {
	if len(command) == 0 {
		return nil, errs.Configf("[worker.profiles.%s] %s is unset — the scheduler has no %s agent to run in a pane. Set it in %s.",
			name, key, name, LocalLayerName)
	}
	return requireHarnessCommand(name, command, fmt.Sprintf("profiles.%s.%s", name, key))
}

// requireHarnessCommand is the cycle-free leaf check of an agent argv for
// harness (WorkerHarnessPi, Claude, Codex, Agy or Generic; "" reads as pi):
// pi, claude and codex require argv[0] to be that executable's
// bare name or a literal absolute path to it; agy additionally requires the
// "acp" subcommand and refuses --server; generic accepts any non-empty
// executable naming no "{"/"}" placeholder and no ".." path element. The
// executable is never templated for any harness. binding names the [worker]
// key for the refusal.
func requireHarnessCommand(harness string, argv []string, binding string) ([]string, error) {
	if len(argv) == 0 || argv[0] == "" {
		return nil, errs.Configf("[worker] %s must name an executable", binding)
	}
	switch harness {
	case WorkerHarnessGeneric:
		if strings.ContainsAny(argv[0], "{}") || slices.Contains(strings.Split(filepath.ToSlash(argv[0]), "/"), "..") {
			return nil, errs.Configf("[worker] %s executable %q must be literal: no {placeholder} and no \"..\" path element", binding, argv[0])
		}
		return argv, nil
	case WorkerHarnessAgy:
		if err := requireAgyACP(argv, binding); err != nil {
			return nil, err
		}
		return argv, nil
	case WorkerHarnessClaude, WorkerHarnessCodex:
	default:
		harness = WorkerHarnessPi
	}
	_, executable := filepath.Split(argv[0])
	if executable != harness || (argv[0] != harness && !filepath.IsAbs(argv[0])) || strings.ContainsAny(argv[0], "{}") {
		return nil, errs.Configf("[worker] %s must start with %s or a literal absolute path to %s, not %q", binding, harness, harness, argv[0])
	}
	return argv, nil
}

// IsAgyServerFlag reports whether arg is agy's --server flag, bare or as
// --server=<value>.
func IsAgyServerFlag(arg string) bool {
	return arg == "--server" || strings.HasPrefix(arg, "--server=")
}

// requireAgyACP checks an agy argv: argv[0] is agy or a literal absolute path
// to it, argv[1] is the acp subcommand, and --server is never passed.
func requireAgyACP(argv []string, binding string) error {
	_, executable := filepath.Split(argv[0])
	if executable != WorkerHarnessAgy || (argv[0] != WorkerHarnessAgy && !filepath.IsAbs(argv[0])) || strings.ContainsAny(argv[0], "{}") {
		return errs.Configf("[worker] %s must start with agy or a literal absolute path to agy, not %q", binding, argv[0])
	}
	if len(argv) < 2 || argv[1] != "acp" {
		return errs.Configf("[worker] %s for harness agy must run the acp subcommand (agy acp ...)", binding)
	}
	if slices.ContainsFunc(argv[2:], IsAgyServerFlag) {
		return errs.Configf("[worker] %s for harness agy must not pass --server: the worker runs agy acp per session", binding)
	}
	return nil
}

// ProviderHarnessCompatible reports whether a worker running harness can
// serve provider: agy-gemini and agy-claude only run on agy, and every other
// provider (a built-in or an enterprise-defined id) runs on any non-agy
// harness.
func ProviderHarnessCompatible(provider, harness string) bool {
	return isAgyProvider(provider) == (harness == WorkerHarnessAgy)
}

// isAgyProvider reports whether provider (or the base of an account slot) is an agy family provider.
func isAgyProvider(provider string) bool {
	for _, p := range []string{events.ProviderAgyGemini, events.ProviderAgyClaude} {
		if provider == p {
			return true
		}
		if rest, ok := strings.CutPrefix(provider, p); ok && accountSlotSuffix.MatchString(rest) {
			return true
		}
	}
	return false
}

// workerHarnessNames are the harnesses [worker] harness and harnesses accept.
var workerHarnessNames = []string{WorkerHarnessPi, WorkerHarnessClaude, WorkerHarnessCodex, WorkerHarnessAgy, WorkerHarnessGeneric}

// quotedList renders names as "a", "b" for a refusal.
func quotedList(names []string) string {
	quoted := make([]string, len(names))
	for i, n := range names {
		quoted[i] = fmt.Sprintf("%q", n)
	}
	return strings.Join(quoted, ", ")
}

// validateHarnessList refuses an empty, unknown or duplicate [worker]
// harnesses list set in the layer at path.
func validateHarnessList(list []string, path string) error {
	if len(list) == 0 {
		return errs.Configf("%s: [worker] harnesses must not be empty: list at least one of %s", path, quotedList(workerHarnessNames))
	}
	seen := map[string]bool{}
	for _, h := range list {
		if !slices.Contains(workerHarnessNames, h) {
			return errs.Configf("%s: [worker] harnesses entry must be one of %s, not %q", path, quotedList(workerHarnessNames), h)
		}
		if seen[h] {
			return errs.Configf("%s: [worker] harnesses lists %q twice", path, h)
		}
		seen[h] = true
	}
	return nil
}

// reconcileWorkerHarnesses makes Harness and Harnesses agree after every layer
// is decoded. Which keys were set (scalarLayer and listLayer name the last
// layer that set each, "" for none) decides, never a comparison with the
// default: only harness reads as a one-element harnesses, only harnesses sets
// harness to its first entry, and both set must agree.
func reconcileWorkerHarnesses(w *Worker, scalarLayer, listLayer string) error {
	switch {
	case scalarLayer != "" && listLayer != "":
		if w.Harness != w.Harnesses[0] {
			return errs.Configf("[worker] harness %q (set in %s) and harnesses %s (set in %s) disagree: harness is an alias of harnesses[0]; set only harnesses, or make them match",
				w.Harness, scalarLayer, quotedList(w.Harnesses), listLayer)
		}
	case listLayer != "":
		w.Harness = w.Harnesses[0]
	default:
		w.Harnesses = []string{w.Harness}
	}
	return nil
}

// validateWorkerHarnesses checks the loaded [worker] harness list: profile
// keys must be listed harnesses, every harness after the first needs a
// profile command, and every agent argv a listed harness runs on agy, and
// every profile argv, must pass requireHarnessCommand.
func validateWorkerHarnesses(w Worker) error {
	list := w.HarnessList()
	names := make([]string, 0, len(w.Profiles))
	for name := range w.Profiles {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if !slices.Contains(list, name) {
			return errs.Configf("[worker.profiles.%s] names a harness that [worker] harnesses (%s) does not list", name, quotedList(list))
		}
	}
	for _, h := range list[1:] {
		if len(w.Profiles[h].Command) == 0 {
			return errs.Configf("[worker] harnesses lists %q after %q, so [worker.profiles.%s] command must name its agent argv", h, list[0], h)
		}
	}
	check := func(harness, binding string, argv StringList) error {
		if len(argv) == 0 {
			return nil
		}
		_, err := requireHarnessCommand(harness, argv, binding)
		return err
	}
	for _, h := range list {
		p := w.Profiles[h]
		for _, f := range []struct {
			key  string
			argv StringList
		}{{"command", p.Command}, {"research_command", p.ResearchCommand}, {"acceptance_command", p.AcceptanceCommand}} {
			if err := check(h, "profiles."+h+"."+f.key, f.argv); err != nil {
				return err
			}
		}
	}
	if list[0] == WorkerHarnessAgy {
		for _, f := range []struct {
			key  string
			argv StringList
		}{{"command", w.Command}, {"research_command", w.ResearchCommand}, {"acceptance_command", w.AcceptanceCommand}} {
			if err := check(WorkerHarnessAgy, f.key, f.argv); err != nil {
				return err
			}
		}
	}
	return nil
}
