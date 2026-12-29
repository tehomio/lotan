// Package worker is the wrapper that actually occupies a worker pane.
//
// The scheduler never launches the agent directly. It launches this, which:
//
//   - records "worker.started" / "worker.finished" so a run's lifetime is in
//     the journal even when the agent knows nothing about the scheduler;
//   - exports LOTAN_* into the agent's environment, so an agent that
//     does know about the scheduler can report progress, announce its PR, or
//     ask a question with no arguments beyond the message;
//   - forwards signals — ONE regime, live from the top of Run and never
//     swapped for a different one later — so closing a pane stops the agent
//     rather than orphaning it, and a signal that arrives while the child is
//     still alive is never lost on its way to also ending a later linger (see
//     installTerminating);
//   - bounds what the agent may consume — CPU by affinity and nice, memory by
//     a systemd scope on hosts that delegate the controllers — and then
//     reports what it could not impose, because a limit that silently did
//     nothing is exactly what max_panes would go on to be raised on.
//
// A scheduler-spawned wrapper deliberately does not exit-and-vanish the
// instant its child does. Its pane is created with close_on_exit, which ties
// the pane's lifetime to THIS process, so a wrapper that returned with its
// child would take the pane with it — and the dead-worker circuit breaker
// would go with it, because the pane vanishing IS what phase 1 uses to tell a
// crashed agent from a finished one. Options.Linger is what keeps such a pane
// exactly as present as it always was; culling it is then the scheduler's job,
// done by terminating this process rather than by asking zellij to close a
// pane it cannot close headless.
//
// Both halves of that pairing come off ONE decision, in the scheduler's spawn:
// it asks zellij for close_on_exit and the worker argv for the matching
// --linger from the same local, so a spawn that stops asking for one
// mechanically stops asking for the other. That is why Run defaults Linger to
// false: anything that is not a scheduler-spawned pane — a test, a future
// embedder, a hand-run worker — must return when its child does.
//
// The reporting half of this package lives beside this file in its own
// source file and deliberately declares no second package doc comment.
package worker

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"maps"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/fspath"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/limits"
	"github.com/tehomio/lotan/internal/sandbox"
	"github.com/tehomio/lotan/internal/telemetry"
)

// The environment an agent inside a worker pane can find the scheduler with.
// The string values are part of the wire contract with the agent panes.
const (
	EnvRun      = "LOTAN_RUN"
	EnvStateDir = "LOTAN_STATE_DIR"
	EnvJournal  = "LOTAN_JOURNAL"
	EnvRepo     = "LOTAN_REPO"
	// EnvSpawn carries the per-spawn token the scheduler minted for this
	// wrapper. It is an identifier, NOT a secret: any same-OS-user process can
	// read it from journal data["spawn"], the `ps` argv of `lotan worker
	// --spawn`, or /proc/<pid>/environ. The own-run guard it enables is a
	// guardrail that raises the bar, not authentication.
	EnvSpawn = "LOTAN_SPAWN"
	// EnvUsageFile names the file the agent may write its token usage to; the
	// wrapper folds it into one worker.usage journal event after the agent
	// exits.
	EnvUsageFile = "LOTAN_USAGE_FILE"
	// EnvSpawnBudget carries the spawn budget, in whole seconds, the scheduler resolved for this
	// pane's persona. The pane-side rule reads it to time its persona spawns; the scheduler's
	// backstop enforces the same value. Part of the wire contract with agent panes.
	EnvSpawnBudget = "LOTAN_SPAWN_BUDGET_SECONDS"
	// EnvPRBaseBranch carries the branch this pane's pull request targets:
	// epic/<id> for a child of an epic drain. Absent, agent panes default to
	// main (`${LOTAN_PR_BASE_BRANCH:-main}`). Part of the wire contract with
	// agent panes.
	EnvPRBaseBranch = "LOTAN_PR_BASE_BRANCH"

	// EnvExternalRef names the external tracker reference (e.g. "PROJ-123")
	// of the bead the worker is on. Exported only when non-empty.
	EnvExternalRef = "LOTAN_EXTERNAL_REF"

	// EnvWorkflow, EnvAcceptanceHeadSHA and EnvAcceptanceOutput carry the
	// workflow and epic acceptance audit parameters through scrubbed
	// [worker.env_policy] into the spawned agent pane.
	EnvWorkflow          = "LOTAN_WORKFLOW"
	EnvAcceptanceHeadSHA = "LOTAN_ACCEPTANCE_HEAD_SHA"
	EnvAcceptanceOutput  = "LOTAN_ACCEPTANCE_OUTPUT"

	// EnvGitMergeStrategy, EnvGitCommitSigning, EnvGitSignoff and
	// EnvGitCoAuthoredBy carry the [git] policy to the worker.
	EnvGitMergeStrategy = "LOTAN_GIT_MERGE_STRATEGY"
	EnvGitCommitSigning = "LOTAN_GIT_COMMIT_SIGNING"
	EnvGitSignoff       = "LOTAN_GIT_SIGNOFF"
	EnvGitCoAuthoredBy  = "LOTAN_GIT_CO_AUTHORED_BY"

	// envGitConfigParameters is git's own channel for per-process config. It
	// is set to disable commit signing for the policies that must never wait
	// on a hardware-key prompt.
	envGitConfigParameters = "GIT_CONFIG_PARAMETERS"
	gitNoSignParameter     = "'commit.gpgsign=false'"
)

// FlagSpawnBudget is the `worker` subcommand flag (without its leading "--") carrying
// the pane's spawn budget in whole seconds. The scheduler emits "--"+FlagSpawnBudget on
// the wrapper's argv and runWorkerSubcommand registers the flag under this same name,
// so the two sides of the argv contract cannot drift.
const FlagSpawnBudget = "spawn-budget"

// FlagTargetBranch is the `worker` subcommand flag (without its leading "--")
// carrying the branch the pane's pull request targets, exported to the agent as
// EnvPRBaseBranch. Shared by the scheduler's argv and the subcommand's flag set
// like FlagSpawnBudget.
const FlagTargetBranch = "target-branch"

// FlagHarness is the `worker` subcommand flag (without its leading "--")
// naming the listed [worker] harnesses entry the pane runs (Options.Harness).
// The scheduler emits it with the harness harness.Select chose for the pane's
// provider when [worker] harnesses lists more than one.
const FlagHarness = "harness"

// FlagOneshot is the `worker` subcommand flag (without its leading "--")
// asking for Options.Oneshot: one ACP session with no run journal, as the
// main-sync pane launches on agy.
const FlagOneshot = "oneshot"

// FlagExternalRef is the `worker` subcommand flag (without its leading "--")
// carrying the bead's external tracker reference, exported to the agent as
// EnvExternalRef. Shared by the scheduler's argv and the subcommand's flag set
// like FlagSpawnBudget; the scheduler omits it when the bead has none.
const FlagExternalRef = "external-ref"

// The `worker` subcommand flags (without their leading "--") carrying workflow
// and acceptance audit parameters through scrubbed [worker.env_policy].
const (
	FlagWorkflow          = "workflow"
	FlagAcceptanceHeadSHA = "acceptance-head-sha"
	FlagAcceptanceOutput  = "acceptance-output"
)

// The `worker` subcommand flags (without their leading "--") carrying a hub
// lease's Vault access to the wrapper, which exports it to the agent as
// EnvVaultAddr, EnvVaultNamespace and EnvVaultTokenFile. Only the PATH of the
// token file travels on argv, never the token itself. Shared by the
// scheduler's argv and the subcommand's flag set like FlagSpawnBudget; the
// scheduler omits all three for a run whose lease brokered no token.
const (
	FlagVaultTokenFile = "vault-token-file"
	FlagVaultAddr      = "vault-addr"
	FlagVaultNamespace = "vault-namespace"
)

// The environment a leased agent finds its Vault access in. EnvVaultToken is
// the variable a Vault client prefers over the token file, so a leased child
// never inherits one. EnvVaultConfigPath is injected by Run (after
// [worker.env_policy] deny, unless opts.ExtraEnv sets it) so `vault` CLI
// token operations stay inside the per-run guard directory instead of
// $HOME/.vault-token.
const (
	EnvVaultAddr       = "VAULT_ADDR"
	EnvVaultNamespace  = "VAULT_NAMESPACE"
	EnvVaultTokenFile  = "VAULT_TOKEN_FILE"
	EnvVaultToken      = "VAULT_TOKEN"
	EnvVaultConfigPath = "VAULT_CONFIG_PATH"
)

// The environment exported to a hub-leased worker pane so `bd` and
// `.lotan/scripts/bead_tracker.py` act under the hub's claim identity rather
// than the host user's actor. EnvHubLease carries the lease id and is cleared
// for standalone runs so a non-leased pane can never inherit it.
const (
	EnvHubLease   = "LOTAN_HUB_LEASE"
	EnvBeadsActor = "BEADS_ACTOR"
	HubLeaseActor = "lotan-hub"
)

const (
	envTraceparent     = "TRACEPARENT"
	envOtelSDKDisabled = "OTEL_SDK_DISABLED"
	envCargoTargetDir  = "CARGO_TARGET_DIR"
	usageFileName      = "worker-usage.json"
	// usageClaimedFileName is where ClaimUsageFile moves the usage file
	// before reading it; the move is the once-only claim.
	usageClaimedFileName = "worker-usage.folded.json"
	// usageFileMaxSize is the largest usage file that is folded; a file of
	// exactly this many bytes is accepted.
	usageFileMaxSize = 64 * 1024
)

// UsageFilePath is the run directory's worker-usage.json, i.e. the file beside
// the journal.
func UsageFilePath(journalFile string) string {
	return filepath.Join(filepath.Dir(filepath.Clean(journalFile)), usageFileName)
}

// ClaimUsageFile claims the run directory's usage file (the one beside
// journalFile) and returns its object. The claim is an atomic rename of
// worker-usage.json to worker-usage.folded.json: of the wrapper and the
// scheduler (which folds a usage file a reaped run left behind), exactly
// one rename succeeds, so one usage file becomes at most one
// worker.usage event. A missing file — never written, or already claimed
// — is an error satisfying errors.Is(err, fs.ErrNotExist). Once claimed,
// the file is read with readUsageFile's rules; an unusable file is
// still claimed, so it is reported once rather than on every attempt.
// The rename replaces a worker-usage.folded.json left by an earlier spawn;
// that loses nothing, because nothing reads worker-usage.folded.json — it
// only marks the claim.
func ClaimUsageFile(journalFile string) (map[string]any, error) {
	src := UsageFilePath(journalFile)
	dst := filepath.Join(filepath.Dir(src), usageClaimedFileName)
	if err := os.Rename(src, dst); err != nil {
		return nil, err
	}
	return readUsageFile(dst)
}

// Env is the environment a worker's child is spawned with, layered with later
// layers winning on overlap: ambient (this process's environment AFTER
// ScrubEnv applied [worker.env_policy]; never os.Environ() directly), then the
// base LOTAN_* keys (run, state dir, journal file, repo), then extra,
// and finally LOTAN_SPAWN and LOTAN_USAGE_FILE.
//
// SPAWN AND USAGE FILE ARE SET AFTER extra, so extra can never override them:
// a config entry cannot make the exported spawn token differ from the one
// journalled, nor point the child at a different usage file than the one Run
// reads back. An empty
// spawnToken deletes EnvSpawn even if extra supplied it.
//
// EXTRA OVERRIDES THE BASE KEYS, which is not Go's exec.Cmd rule that a later
// duplicate entry wins. The map is therefore built and resolved FIRST and rendered once,
// so the result carries no duplicate keys at all and does not depend on which
// end of the slice a reader believes.
//
// Rendered sorted by key so the slice is deterministic and a test can assert
// on it. Order is not otherwise observable: a child reads its environment as a
// mapping.
//
// THE THREE PATHS ARE CLEANED: the parameters are plain strings, so assigning
// them verbatim would export an un-normalised value for any path a caller had
// not cleaned itself. Each is therefore passed through filepath.Clean, which
// turns "/state//dir/" into "/state/dir", "rel/./dir" into "rel/dir" and ""
// into ".". It is a no-op on an already-normalised path. Note that
// filepath.Clean collapses ".." lexically ("/a/b/../c" becomes "/a/c").
//
// spawnToken, when non-empty, is exported as EnvSpawn; when empty the key is
// deleted so a pane never forwards a parent's inherited token. The token is a
// guardrail identifier, not a credential (see EnvSpawn).
func Env(ambient map[string]string, runID, stateDir, journalFile, repo, spawnToken string, extra map[string]string) []string {
	env := make(map[string]string, len(ambient))
	maps.Copy(env, ambient)
	base := map[string]string{
		EnvRun:      runID,
		EnvStateDir: filepath.Clean(stateDir),
		EnvJournal:  filepath.Clean(journalFile),
		EnvRepo:     filepath.Clean(repo),
	}
	maps.Copy(env, base)
	maps.Copy(env, extra)
	if spawnToken != "" {
		env[EnvSpawn] = spawnToken
	} else {
		delete(env, EnvSpawn)
	}
	env[EnvUsageFile] = UsageFilePath(journalFile)

	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	rendered := make([]string, 0, len(keys))
	for _, key := range keys {
		rendered = append(rendered, key+"="+env[key])
	}
	return rendered
}

// Options is everything Run can be asked for. The zero value is a wrapper that
// imposes nothing, lingers not at all, and inherits this process's stdio —
// which is what every in-process caller wants.
type Options struct {
	// RunID and JournalFile name the run and the journal every event below
	// lands in.
	RunID       string
	JournalFile string
	// Argv is the agent's own command, before any limits prefix.
	Argv []string
	// StateDir and Repo are exported to the agent so it can find scheduler
	// state. Repo does NOT become the child's working directory — see Run.
	// These, and JournalFile, reach the child's environment normalised — see Env.
	StateDir string
	Repo     string
	// EnvPolicy is [worker.env_policy]: which ambient environment the child
	// inherits. The zero value scrubs (the safe default); see ScrubEnv.
	EnvPolicy config.EnvPolicy
	// Git, when non-nil, exports the [git] policy as LOTAN_GIT_* and, for
	// commit_signing "off" or "human-handoff", disables commit signing via
	// GIT_CONFIG_PARAMETERS. nil exports nothing.
	Git *config.GitPolicy
	// ExternalRef, when non-empty, is exported as EnvExternalRef.
	ExternalRef string
	// TelemetryOff is the repository's [telemetry] enabled = false: the child
	// gets OTEL_SDK_DISABLED=true and no TRACEPARENT, LOTAN_OTLP_CONFIG_FILE,
	// LOTAN_OTLP_CONFIG_FILE or OTEL_EXPORTER_OTLP_* from ANY source (ambient, ExtraEnv or Telemetry).
	TelemetryOff bool
	// ExtraEnv is applied on top of the four base LOTAN_* keys, the git
	// policy and the external ref.
	ExtraEnv map[string]string
	// Telemetry is applied on top of ExtraEnv (telemetry keys win). nil leaves
	// the child's environment exactly as before. A non-nil map WITHOUT a
	// TRACEPARENT key also removes any TRACEPARENT the child would otherwise
	// inherit, so a run with no session never parents its agent to an
	// unrelated trace.
	Telemetry map[string]string
	// Clock is the journal's clock; nil means events.Utcnow.
	Clock func() time.Time
	// SpawnToken is minted by the scheduler for THIS wrapper process and
	// handed to it on its own argv. Stamping it on every event below is what
	// lets the fold tell this wrapper's exit from the exit of one that
	// outlived the pane it was dragged out of. Empty when the wrapper was
	// started by hand or by a scheduler that predates the stamp.
	SpawnToken string
	// Limits of nil means "impose nothing", and it means it LITERALLY: no
	// syscall, no probe, no extra journal event. That is not politeness. The
	// limits in Layer 1 are applied to THIS VERY PROCESS with
	// sched_setaffinity and nice, so a wrapper called in-process by anything
	// other than a real pane — a test, a future embedder — would otherwise
	// repin its caller. Opting in is the only safe default.
	Limits *config.Limits
	// Sandbox is [worker.sandbox]. nil, or backend "none", runs the agent
	// unwrapped with no extra journal event. Any other backend wraps the agent
	// argv INSIDE the limits prefix, journals worker.sandbox, and fails closed
	// — worker.failed, agent never started — when the backend cannot be
	// provided; it never falls back to running unsandboxed.
	Sandbox *config.Sandbox
	// SandboxSpec names the directories the sandbox is built around. Run fills
	// WorktreeDir (the working directory), StateRunDir (the journal's
	// directory), SchedulerRunDir (<StateDir>/runs/_scheduler), HubStateDir
	// (<StateDir>/hub-state), Proxy and AllowCredentialPaths when empty, and
	// Network and the extra paths from Sandbox. It creates SchedulerRunDir,
	// HubStateDir, and OpenSpecRoot 0700 before Wrap, and applies the
	// WrapResult's environment delta to the agent.
	SandboxSpec sandbox.Spec
	// SandboxHost is the sandbox package's injectable host; the zero value is
	// the real machine.
	SandboxHost sandbox.Host
	// Platform is the limits package's injectable seam set; nil means
	// limits.DefaultPlatform().
	Platform *limits.Platform
	// ReserveExtra is added to Limits.ReserveCores before it reaches
	// limits.Apply (clamped so the sum is never negative) — extra headroom a
	// caller wants held back for this one wrapper on top of whatever the
	// config already reserves. Silently ignored when Limits is nil, same as
	// every other limit.
	ReserveExtra int
	// SpawnBudgetSeconds, when > 0, is exported to the child as EnvSpawnBudget, after ExtraEnv
	// and Telemetry so neither can override it. 0 or negative exports nothing and leaves any
	// inherited value alone (a hand-run wrapper).
	SpawnBudgetSeconds int64
	// TargetBranch, when non-empty, is exported to the child as
	// EnvPRBaseBranch, after ExtraEnv and Telemetry so neither can override
	// it. Empty exports nothing and leaves any inherited value alone (a
	// hand-run wrapper).
	TargetBranch string
	// Workflow, AcceptanceHeadSHA and AcceptanceOutput, when non-empty, are
	// exported to the child as EnvWorkflow, EnvAcceptanceHeadSHA and
	// EnvAcceptanceOutput after ExtraEnv and Telemetry so neither can override
	// them.
	Workflow          string
	AcceptanceHeadSHA string
	AcceptanceOutput  string
	// VaultTokenFile, when non-empty, is a leased run's ephemeral Vault token
	// file: the child gets it as EnvVaultTokenFile with VaultAddr and
	// VaultNamespace (each only when non-empty), and any inherited
	// EnvVaultToken is dropped (and EnvVaultAddr and EnvVaultNamespace when
	// the lease supplies none) so the leased token is the one used. Run removes
	// the file as soon as the child is gone (or never started). Empty exports
	// and removes nothing.
	VaultTokenFile string
	VaultAddr      string
	VaultNamespace string
	// HubLeaseID, when non-empty, marks a hub-dispatched run: the child gets
	// EnvHubLease set to HubLeaseID and EnvBeadsActor set to HubLeaseActor,
	// after ExtraEnv and Telemetry so neither can override it, allowing `bd`
	// and `.lotan/scripts/bead_tracker.py` to claim, close and release the
	// hub-claimed bead. When empty, EnvHubLease is stripped from the child
	// environment so a standalone run never inherits a stray marker.
	HubLeaseID string
	// SliceName is the fleet-wide cgroup slice this pane's own systemd scope
	// is created UNDER. It is what makes the fleet slice real: without it
	// every scope lands in the default per-user slice, the slice the
	// conductor sized stays empty, and both the derived pane ceiling and the
	// slice-scoped memory-pressure brake are computed against a cgroup
	// containing nothing. Empty means "the default per-user slice", which is
	// what every in-process caller wants; only the process that IS a pane
	// passes the configured [fleet] slice. Consulted only when Limits.Cgroup
	// is on, since that is the only case in which a scope is created at all.
	SliceName string
	// Linger, when true, means Run does not return the instant its child
	// does: after the terminal journal event it blocks — on a channel, never
	// a busy loop — until a terminating signal has been delivered, then
	// returns the child's exit code. Only the worker subcommand passes it,
	// and it is the one that has to: every worker pane is created with
	// --close-on-exit, so a wrapper that returned early would take the pane
	// with it.
	Linger bool
	// Harness is the listed harness this pane runs (the worker subcommand's
	// --harness, else [worker] harness). config.WorkerHarnessAgy drives the
	// agent over ACP (see runACPPane) instead of exec'ing it on the pane's
	// terminal; any other value, "" included, execs Argv as before.
	Harness string
	// Oneshot runs one ACP session (Harness must be agy) with no journal, no
	// run directory, no sandbox and no limits — the main-sync pane, which
	// has no bead run and used to run its agent bare. See runOneshot.
	Oneshot bool
	// NewACPSession builds a fresh ACPSession for each attempt of an ACP
	// pane. nil fails the pane closed (exit 127).
	NewACPSession ACPSessionFactory
	// acpRetry overrides the ACP retry policy; nil is DefaultRetryPolicy.
	// Unexported: a seam for this package's own tests.
	acpRetry *RetryPolicy
	// sandboxWrapper, when non-nil, overrides sandbox.Select in wrapSandbox.
	// Unexported: a seam for this package's own tests.
	sandboxWrapper sandbox.Wrapper

	// stdin, stdout and stderr are the child's streams. UNEXPORTED, for the
	// same reason afterStart below is: they are a seam for this package's
	// own tests, not part of the API.
	//
	// THE PUBLIC CONTRACT OF Options IS THAT THE CHILD INHERITS THIS
	// PROCESS'S STDIO, and that is the whole of it — Every production caller wants exactly that, so
	// nothing outside this package ever needs to name these. Exported, they
	// would additionally hand an outside caller the hazard childStdio below
	// exists to contain: a writer that is not an *os.File makes os/exec
	// spawn a copier goroutine that runs concurrently with Run's own
	// diagnostic writes.
	//
	// nil means this process's own; see wireStdio for why leaving them nil
	// in exec.Cmd itself would be a silent output loss.
	stdin  io.Reader
	stdout io.Writer
	stderr io.Writer

	// afterStart, when set, runs immediately after a successful Start and
	// BEFORE the child is published to the signal machinery. It exists
	// chiefly so a test can provoke the catch-up window Run's step 6 closes, which is
	// otherwise a race no test could hit deterministically. It is handed the
	// live regime so a test can wait for its OWN signal to have been
	// processed with no child to forward to — which is the window, and
	// without that wait the test merely races the goroutine and passes just
	// as happily against a wrapper with no catch-up at all. Its other use is
	// the converse: a test that wants a signal FORWARDED rather than caught up
	// takes the regime from here and waits for publication before signalling,
	// so it cannot land in that same window by accident. Unexported: it is a
	// seam for this package's own tests, not part of the API.
	afterStart func(*terminating)
}

// Run runs the agent to completion inside this pane and returns its exit code.
//
// The ORDER of the steps below is the design, not an accident of writing:
//
//  1. worker.started is journalled FIRST, before the environment is even
//     built, so silence past guardrails.silent_pane_seconds is a real fault
//     rather than a process that was never started.
//  2. the terminating-signal regime is installed before limits are so much as
//     probed and long before the spawn, so there is no window anywhere below
//     in which a terminating signal could arrive and be lost.
//  3. limits are imposed BETWEEN worker.started and the spawn — see
//     imposeLimits for why that placement is load-bearing.
//  4. the child is published to the signal machinery immediately after Start,
//     with a synchronous catch-up for a signal that landed in between.
//
// Step 2 also clears a stale worker-usage.json (see clearUsageFile); after
// the child is reaped and before worker.finished, foldUsage claims (see
// ClaimUsageFile) a usage file the agent wrote and turns it into one
// worker.usage event.
//
// A journal append that FAILS is reported on the diagnostic writer and does
// not stop the wrapper. Run has no error to return and the wrapper is the thing
// that must survive: a full disk costs the journal line, never the pane (an
// escaping error would kill the wrapper and, with close_on_exit, the pane and
// the agent still running inside it).
func Run(opts Options) int {
	if opts.Oneshot {
		return runOneshot(opts)
	}
	clock := opts.Clock
	errw, childOut, childErr := childStdio(opts)

	// STEP 1. FIRST, before the environment, before limits, before the spawn.
	//
	// "argv" is copied into a non-nil slice even when empty: a nil Go slice
	// marshals to JSON null, while the fold
	// on the other side reads a list.
	argv := make([]string, len(opts.Argv))
	copy(argv, opts.Argv)
	appendEvent(errw, opts.RunID, opts.JournalFile, events.WorkerStarted, map[string]any{
		"pid":   os.Getpid(),
		"argv":  argv,
		"spawn": opts.SpawnToken,
	}, clock)

	// STEP 2.
	env := childEnv(opts)
	clearUsageFile(errw, opts.RunID, UsageFilePath(opts.JournalFile))

	// STEP 2b. Per-run Vault token-helper guard: isolates `vault` CLI token
	// storage from $HOME/.vault-token unless the caller opted out via ExtraEnv.
	// Injected after ScrubEnv / [worker.env_policy] deny so a broad deny rule
	// (such as VAULT_*) cannot disable the guard. Fail-open with one diagnostic
	// line on setup errors so the worker pane is never lost to a temp-dir fault.
	var guard *vaultGuard
	if _, optedOut := opts.ExtraEnv[EnvVaultConfigPath]; !optedOut {
		var err error
		guard, err = setupVaultGuard(opts.JournalFile)
		if err != nil {
			if _, werr := fmt.Fprintf(errw, "[%s] worker: could not set up vault guard: %v\n", opts.RunID, err); werr != nil {
				log.Print("lotan: could not write diagnostic")
			}
		} else {
			env = applyEnvDelta(env, map[string]string{EnvVaultConfigPath: guard.configPath}, nil)
		}
	}

	// STEP 3. ONE regime, live from here through the eventual linger.
	term := installTerminating()
	defer term.release()

	// STEP 4.
	plan := imposeLimits(opts)

	// STEP 5. The sandbox wraps the agent; the limits prefix wraps the sandbox.
	// cleanup is idempotent: it runs as soon as the agent is gone (so a
	// lingering wrapper holds no temp profile) and again on the way out.
	// An ACP pane wraps only the real `agy acp` subprocess argv: its model and
	// prompt travel over ACP, not argv.
	childArgv, acpSpec, acpErr := acpChildArgv(opts, argv)
	if acpErr != nil {
		appendEvent(errw, opts.RunID, opts.JournalFile, events.WorkerFailed, map[string]any{
			"error": fmt.Sprintf("could not start %s acp: %v", opts.Harness, acpErr),
			"spawn": opts.SpawnToken,
		}, clock)
		guard.Cleanup()
		if opts.VaultTokenFile != "" {
			_ = os.Remove(opts.VaultTokenFile)
		}
		if opts.Linger {
			term.wait()
		}
		return exitCouldNotStart
	}
	wrapped, sbx, sbErr := wrapSandbox(opts, childArgv, env)
	cleanup := func() {
		wrapped.Cleanup()
		guard.Cleanup()
		if opts.VaultTokenFile != "" {
			_ = os.Remove(opts.VaultTokenFile)
		}
	}
	defer cleanup()
	if sbErr != nil {
		// FAIL CLOSED: a sandbox that was asked for and could not be built
		// never degrades into running the agent bare.
		appendEvent(errw, opts.RunID, opts.JournalFile, events.WorkerFailed, map[string]any{
			"error": fmt.Sprintf("could not start sandbox: %v", sbErr),
			"spawn": opts.SpawnToken,
		}, clock)
		cleanup()
		if opts.Linger {
			term.wait()
		}
		return exitCouldNotStart
	}
	if sbx != nil {
		appendEvent(errw, opts.RunID, opts.JournalFile, events.WorkerSandbox, map[string]any{
			"backend": sbx.Name(),
			"network": sandboxNetwork(opts),
			"active":  true,
			"spawn":   opts.SpawnToken,
		}, clock)
	}
	launch := launchArgv(wrapped.Argv, plan)
	if opts.acp() {
		launch = appendAgySandboxDirFlags(launch, wrapped.EnvOverrides)
		// An ACP pane: RunACPWithRetry drives the session (worker-acp.json,
		// worker-heartbeat.json, worker-stream.jsonl, steer-*.json) and
		// stops it on a terminating signal. There is no child pid here to
		// read limits back for, so worker.limits is not journalled.
		exitCode, acpErr := runACPPane(opts, acpSpec, launch, applyEnvDelta(env, wrapped.EnvOverrides, wrapped.EnvUnset),
			childOut, errw, term.notify)
		cleanup()
		if exitCode == exitCouldNotStart && acpErr != nil {
			// The agent never started: worker.failed carries why, as the
			// exec branch's start failure does.
			appendEvent(errw, opts.RunID, opts.JournalFile, events.WorkerFailed, map[string]any{
				"error": fmt.Sprintf("could not start %s acp: %v", opts.Harness, acpErr),
				"spawn": opts.SpawnToken,
			}, clock)
			if opts.Linger {
				term.wait()
			}
			return exitCouldNotStart
		}
		foldUsage(errw, opts, clock)
		appendLateEvent(errw, opts.RunID, opts.JournalFile, events.WorkerFinished, map[string]any{
			"exit_code": exitCode,
			"spawn":     opts.SpawnToken,
		}, clock)
		if opts.Linger {
			term.wait()
		}
		return exitCode
	}
	cmd := exec.Command(launch[0], launch[1:]...) //nolint:gosec // the argv is the operator's own [worker] command
	cmd.Env = applyEnvDelta(env, wrapped.EnvOverrides, wrapped.EnvUnset)
	if wrapped.ProcessGroup {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	}
	// NO Dir: the pane was created inside the run's worktree, and that is
	// exactly where the agent must run. Repo only locates scheduler state.
	wireStdio(cmd, opts.stdin, childOut, childErr)

	if err := cmd.Start(); err != nil {
		appendEvent(errw, opts.RunID, opts.JournalFile, events.WorkerFailed, map[string]any{
			// launch[0], not Argv[0]: when a scope prefix is in play the
			// thing that could not be exec'd is systemd-run, and naming the
			// agent instead would send whoever reads this on a long detour.
			//
			// The error TEXT after the colon is Go's *exec.Error, and that
			// text IS read back, not merely printed: foldWorkerFailed
			// (internal/model) folds this field into RunState.Failure, and the
			// scheduler — which reads the journals this wrapper writes —
			// renders it into the tick report and into the bd note left on the
			// bead via releaseDeadWorker (internal/scheduler/deadworkers.go).
			// The quoting of the program name is NOT free-form, though:
			// quoted with %q.
			"error": fmt.Sprintf("could not start %q: %v", launch[0], err),
			"spawn": opts.SpawnToken,
		}, clock)
		cleanup()
		if opts.Linger {
			term.wait()
		}
		return exitCouldNotStart
	}

	if opts.afterStart != nil {
		opts.afterStart(term)
	}

	// STEP 6. The regime installed above now has a child to forward to —
	// including for the read-back poll below, where a wrapper with default
	// signal handling would die on a Ctrl-C in the pane and orphan the agent
	// it just started.
	if fired, sig := term.publish(cmd.Process, wrapped.ProcessGroup); fired {
		// Closes the one window this design still has: a terminating signal
		// that landed between Start returning and this publication set the
		// stop flag (there was no child yet to forward to) and is now gone.
		// Left unguarded, the wait below would block for the child's ENTIRE
		// NATURAL LIFETIME (hours, for a real agent), with the pane and the
		// agent both still alive and the scheduler's terminate having already
		// reported ok=true. Catching up here, synchronously, before the wait
		// even starts, means that window is closed rather than merely narrow.
		if sig == 0 {
			sig = syscall.SIGTERM
		}
		signalChild(cmd.Process, wrapped.ProcessGroup, sig)
	}

	// STEP 7. The read-back.
	if opts.Limits != nil {
		appendEvent(errw, opts.RunID, opts.JournalFile, events.WorkerLimits,
			limitsFields(plan, cmd.Process.Pid, opts.Platform, opts.SpawnToken), clock)
	}

	// STEP 8. DECISION: systemd-run failing AFTER the preflight probe passed —
	// a bus hiccup, a unit-name collision, a race with daemon-reexec — is NOT
	// retried bare, and the wrapper does not try to detect it. It cannot:
	// systemd-run writes its complaint to stderr, which by design goes to the
	// pane rather than into a pipe we read, so its exit status is
	// indistinguishable from the agent's own. The losing case is a pane that
	// dies immediately with worker.finished carrying a non-zero code and
	// nothing to show for it — one wasted attempt, which the scheduler already
	// handles: the run finishes, the bead is released, the attempt is tallied,
	// and it comes round again. The alternative loses worse. A retry could
	// only fire on "the child exited non-zero", which is also what a /build
	// agent does after it has branched, pushed, opened a PR and then failed a
	// gate — and running THAT twice means two claims and two pull requests for
	// one bead, silently, with no signal that it happened. A recoverable
	// wasted attempt beats an unrecoverable double start.
	_ = cmd.Wait()
	termSig := term.signal()
	if wrapped.ProcessGroup && termSig != 0 && cmd.Process != nil && cmd.Process.Pid > 0 {
		// Pasta traps SIGTERM/SIGINT/SIGHUP and exits 0, while its child
		// (outer bwrap) is PID 1 of pasta's new PID namespace with no signal
		// handlers and ignores non-SIGKILL signals sent from outside the
		// namespace. SIGKILL reaches a pidns init from outside, and bwrap's
		// --die-with-parent then tears down the inner namespace. Ignore ESRCH
		// when the process group has already exited.
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cleanup()
	exitCode := waitStatusCode(cmd, wrapped.ProcessGroup, termSig)

	// STEP 8b. Fold the usage file the agent may have written, after it has
	// exited and before worker.finished.
	foldUsage(errw, opts, clock)

	// STEP 9. A late event: see appendLateEvent.
	appendLateEvent(errw, opts.RunID, opts.JournalFile, events.WorkerFinished, map[string]any{
		"exit_code": exitCode,
		"spawn":     opts.SpawnToken,
	}, clock)

	// STEP 10.
	if opts.Linger {
		term.wait()
	}
	return exitCode
}

// wrapSandbox applies [worker.sandbox] to argv. The returned Cleanup is never
// nil. A nil Wrapper with a nil error means no sandbox was asked for.
func wrapSandbox(opts Options, argv, env []string) (sandbox.WrapResult, sandbox.Wrapper, error) {
	bare := sandbox.WrapResult{Argv: argv, Cleanup: func() {}}
	var (
		w   sandbox.Wrapper
		err error
	)
	if opts.sandboxWrapper != nil {
		w = opts.sandboxWrapper
	} else {
		if opts.Sandbox == nil {
			return bare, nil, nil
		}
		w, err = sandbox.Select(*opts.Sandbox, opts.SandboxHost)
		if err != nil || w == nil {
			return bare, nil, err
		}
	}
	spec := opts.SandboxSpec
	if spec.Harness == "" {
		spec.Harness = opts.Harness
	}
	if spec.WorktreeDir == "" {
		if wd, err := os.Getwd(); err == nil {
			spec.WorktreeDir = wd
		}
	}
	if spec.StateRunDir == "" && opts.JournalFile != "" {
		spec.StateRunDir = filepath.Dir(filepath.Clean(opts.JournalFile))
	}
	if spec.Harness == config.WorkerHarnessAgy && spec.AgyAppDataDir == "" && spec.StateRunDir != "" && filepath.IsAbs(spec.StateRunDir) {
		spec.AgyAppDataDir = filepath.Join(spec.StateRunDir, "agy-data")
	}
	if spec.SchedulerRunDir == "" && opts.StateDir != "" {
		spec.SchedulerRunDir = filepath.Join(opts.StateDir, "runs", config.SchedulerRunID)
	}
	if spec.HubStateDir == "" && opts.StateDir != "" {
		spec.HubStateDir = filepath.Join(opts.StateDir, "hub-state")
	}
	if spec.RepoDir == "" {
		spec.RepoDir = opts.Repo
	}
	if opts.Sandbox != nil {
		if spec.Proxy == "" {
			spec.Proxy = opts.Sandbox.Proxy
		}
		if len(spec.AllowCredentialPaths) == 0 {
			spec.AllowCredentialPaths = opts.Sandbox.AllowCredentialPaths
		}
		if len(spec.AllowHostPorts) == 0 && len(opts.Sandbox.AllowHostPorts) > 0 {
			spec.AllowHostPorts = append([]int(nil), opts.Sandbox.AllowHostPorts...)
		}
		spec.ExtraRO = append(append([]string{}, spec.ExtraRO...), opts.Sandbox.ExtraROPaths...)
		spec.ExtraRW = append(append([]string{}, spec.ExtraRW...), opts.Sandbox.ExtraRWPaths...)
	}
	spec.Network = sandboxNetwork(opts)
	if raw, ok := lookupRenderedEnv(env, envCargoTargetDir); ok {
		if dir, safe := sandbox.ResolveSafeCargoTargetDir(raw, spec); safe {
			if err := os.MkdirAll(dir, 0o755); err == nil { //nolint:gosec // shared Cargo build cache dir
				spec.ExtraRW = append(spec.ExtraRW, dir)
			}
		}
	}
	// The sandbox binds these (SchedulerRunDir and OpenSpecRoot read-write,
	// HubStateDir read-only), and a bind needs an existing source:
	// create them private (0700) on the host now, before the sandbox hides the
	// rest of the private root from the agent. An OpenSpec root inside the repo
	// is not bound (the sandbox drops it), so it is not created either.
	dirs := []string{spec.SchedulerRunDir, spec.HubStateDir}
	if !withinDir(spec.OpenSpecRoot, spec.RepoDir) {
		dirs = append(dirs, spec.OpenSpecRoot)
	}
	for _, dir := range dirs {
		if err := ensurePrivateHostDir(dir, dir == spec.HubStateDir); err != nil {
			return bare, nil, err
		}
	}
	res, err := w.Wrap(argv, spec)
	if err != nil {
		return bare, nil, err
	}
	if res.Cleanup == nil {
		res.Cleanup = func() {}
	}
	return res, w, nil
}

// withinDir reports whether p is root or below it; false when either is empty.
func withinDir(p, root string) bool {
	if p == "" || root == "" {
		return false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(p))
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// ensurePrivateHostDir creates dir 0700: through fspath's verified walk under
// ~/.shachar, plainly anywhere else (a custom --state-dir, ~/.lotan). When
// tightenMode is true, an existing directory outside private roots is also
// chmodded to 0700.
func ensurePrivateHostDir(dir string, tightenMode bool) error {
	if dir == "" {
		return nil
	}
	err := fspath.EnsurePrivateDir(dir)
	if errors.Is(err, fspath.ErrOutsidePrivateRoot) {
		err = os.MkdirAll(dir, 0o700)
		if err == nil && tightenMode {
			err = os.Chmod(dir, 0o700)
		}
	}
	if err != nil {
		return fmt.Errorf("preparing sandbox directory %s: %w", dir, err)
	}
	return nil
}

// applyEnvDelta removes unset and every overridden name from env, then
// appends the overrides in name order.
func applyEnvDelta(env []string, overrides map[string]string, unset []string) []string {
	if len(overrides) == 0 && len(unset) == 0 {
		return env
	}
	out := withoutKeys(env, func(name string) bool {
		_, overridden := overrides[name]
		return overridden || slices.Contains(unset, name)
	})
	for _, name := range slices.Sorted(maps.Keys(overrides)) {
		out = append(out, name+"="+overrides[name])
	}
	return out
}

// sandboxNetwork is the configured network posture, "full" when unset.
func sandboxNetwork(opts Options) string {
	if opts.Sandbox == nil || opts.Sandbox.Network == "" {
		return sandbox.NetworkFull
	}
	return opts.Sandbox.Network
}

// waitStatusCode is the exit code for this child: the exit status, or -signum
// when it was killed by a signal.
//
// THIS IS NOT ProcessState.ExitCode(). Go's ExitCode() returns -1 for ANY
// signalled child: a SIGTERM'd pane is -15 here and -1 under ExitCode(). Every reaped pane in the fleet
// exits by signal, so using ExitCode() would change worker.finished's
// exit_code for all of them — the exact value internal/model's fold reads —
// while leaving every other test in this package green. The waitpid status is
// the only place the signal number survives, so it is read directly.
func waitStatusCode(cmd *exec.Cmd, pgid bool, termSig syscall.Signal) int {
	ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus)
	if !ok {
		// Unreachable on any platform this module builds for — Sys() is a
		// syscall.WaitStatus on every Unix, and journal's use of
		// syscall.Flock already pins the module to Unix. Falling back to
		// ExitCode() rather than panicking stays honest
		// about ordinary exits and only imprecise about signalled ones.
		return cmd.ProcessState.ExitCode()
	}
	if ws.Signaled() {
		return -int(ws.Signal())
	}
	status := ws.ExitStatus()
	// A process-group wrapper such as pasta catches SIGTERM and exits 0 (or
	// 128+sig) after tearing down its namespace. Record -int(termSig) so
	// worker.finished still distinguishes a reaped pane from a clean exit.
	if pgid && termSig != 0 && (status == 0 || status == 128+int(termSig)) {
		return -int(termSig)
	}
	return status
}

// imposeLimits builds and imposes the plan, returning it for the spawn and the
// read-back. nil means nothing was asked for.
//
// Called HERE, between worker.started and the spawn, rather than as a prefix
// baked into [worker] command. The journal event has already landed, so a
// limit that fails is reportable through the journal a moment later. As an
// argv prefix the same failure would present as a pane whose command exited
// instantly and nothing else — a dead run that only
// guardrails.silent_pane_seconds notices, two minutes late.
//
// THERE IS DELIBERATELY NO CATCH-ALL ERROR BRANCH. limits.Apply cannot return
// an error — its own doc comment settles that for the whole module, every seam
// failure becoming a Dropped entry instead — so a failure payload for the
// worker.limits event is UNREACHABLE BY CONSTRUCTION here. The only thing a recover() could catch is a panic out of
// an injected seam, which is a crashed program rather than a reportable failure,
// and hiding it is strictly worse than crashing on it.
func imposeLimits(opts Options) *limits.Plan {
	if opts.Limits == nil {
		return nil
	}
	l := opts.Limits
	token := opts.SpawnToken
	if token == "" {
		token = NewSpawnToken()
	}
	plan := limits.Apply(limits.ApplyOptions{
		RunID: opts.RunID,
		Token: token,
		CPU:   l.Cpu,
		// Clamped: extra headroom a caller asks for is added to the config's
		// reserve, and the sum is never negative.
		ReserveCores:  max(0, l.ReserveCores+opts.ReserveExtra),
		Nice:          l.Nice,
		Cgroup:        l.Cgroup,
		MemoryHigh:    l.MemoryHigh,
		MemoryMax:     l.MemoryMax,
		MemorySwapMax: l.MemorySwapMax,
		SliceName:     opts.SliceName,
	}, opts.Platform)
	return &plan
}

// limitsFields is the worker.limits payload for a child that is already
// running.
//
// The read-back is the whole point of the event and the one thing the
// preflight probe cannot answer: systemd-run --user --scope exits 0 and
// creates a scope with NO memory.max file in it at all when the controllers
// were never delegated, so "applied" has to mean "we looked in the kernel's
// own cgroup afterwards", not "the command returned 0".
//
// The map limits.Confirm's plan hands back is COPIED before "spawn" is added,
// so nothing here mutates a map a caller can also see.
func limitsFields(plan *limits.Plan, pid int, platform *limits.Platform, spawnToken string) map[string]any {
	fields := map[string]any{}
	if plan != nil {
		maps.Copy(fields, limits.Confirm(*plan, pid, platform).JournalFields())
	}
	fields["spawn"] = spawnToken
	return fields
}

// exitCouldNotStart is what Run returns when the agent could not be exec'd at
// all: POSIX's "command not found", and the code a wrapper that could not
// start its child returns. It is NOT the code a
// child that ran and failed produces — that one is the child's own.
const exitCouldNotStart = 127

// launchArgv is the argv Run actually execs: the agent's own, behind whatever
// prefix the limits plan wants in front of it.
//
// The empty result is spelled as a one-element argv rather than left empty
// because exec.Command("") produces a cmd whose Start fails with the same
// shape as any other unspawnable argv. It is not a real call — the scheduler always has a
// command — so this falls through to Run's failure path rather than being
// given a branch of its own there.
func launchArgv(argv []string, plan *limits.Plan) []string {
	launch := argv
	if plan != nil {
		launch = append(append([]string{}, plan.ArgvPrefix...), argv...)
	}
	if len(launch) == 0 {
		return []string{""}
	}
	return launch
}

// wireStdio points the child's three streams at the caller's, or at this
// process's own where the caller named none.
//
// STDIO IS WIRED EXPLICITLY, and it must stay that way. The child must
// INHERIT the parent's stdin/stdout/stderr, but Go's exec.Cmd defaults every
// stream to /dev/null. Leaving these nil discards the agent's
// entire output silently — with the wrapper's whole reason for lingering
// being that its last output stays on screen.
//
// stdout and stderr are passed in rather than read off opts because Run
// shares its own diagnostic writer with them; see childStdio.
func wireStdio(cmd *exec.Cmd, stdin io.Reader, stdout, stderr io.Writer) {
	cmd.Stdin = stdin
	if cmd.Stdin == nil {
		cmd.Stdin = os.Stdin
	}
	cmd.Stdout = stdout
	if cmd.Stdout == nil {
		cmd.Stdout = os.Stdout
	}
	cmd.Stderr = stderr
	if cmd.Stderr == nil {
		cmd.Stderr = os.Stderr
	}
}

// childStdio resolves the two writers Run hands the child alongside the one
// it reports a failed journal append on.
//
// THE SEAM IT GUARDS IS THIS PACKAGE'S OWN. Options.stdout/stderr are
// unexported, so the only writer that ever reaches here from outside a
// *os.File is one this package's tests supply — but "only a test does it" is
// not "it cannot happen", and the tests below do it on every run. The
// serialisation is therefore live code with live callers, not defensive
// scaffolding for a caller that does not exist.
//
// THE DIAGNOSTIC WRITER AND THE CHILD'S STDERR ARE ONE WRITER WHENEVER THE
// CALLER SUPPLIED ONE, AND THEY ARE WRITTEN CONCURRENTLY. os/exec spawns a
// copier goroutine for any Stderr that is not an *os.File, and that goroutine
// is live from Start until Wait returns — which is exactly the window Run's
// step-7 worker.limits append sits in. Two goroutines calling Write on one
// caller-supplied io.Writer is a data race, and -race calls it one: see
// TestRunDoesNotRaceTheChildsStderrCopier.
//
// A MUTEX HELD ONLY BY RUN WOULD NOT FIX IT, because os/exec's copier does
// not take Run's lock. Both writers have to go through the SAME lock, which
// is why the child gets the guarded wrapper too rather than the bare writer.
//
// THE *os.File CASES ARE LEFT ENTIRELY ALONE, and that is load-bearing: exec
// hands an *os.File to the child as a raw fd with NO copier goroutine at all,
// so there is nothing there to race with — and wrapping one would CREATE the
// copier this defends against, adding a goroutine and a pipe to the path
// every real pane takes (opts.stderr nil, so os.Stderr).
//
// ONE WRITER PASSED AS BOTH stdout AND stderr GETS THE WRAPPER FOR BOTH. os/exec dedups an interface-equal Stdout and Stderr onto one pipe
// and one copier goroutine; wrapping only stderr would split them into two
// goroutines over one caller buffer — introducing, in a place that did not
// have it, the exact race this is removing — and would also lose the
// child's own interleaving of the two streams. Handing both the SAME wrapper
// keeps exec's dedup firing.
//
// Serialising was chosen over the cheaper fix of deferring the step-7 append
// until after Wait. worker.limits is a READ-BACK of what the kernel accepted
// for a child that is starting right now, and an operator watching a pane
// about to be strangled by its own memory cap needs that line then — not
// hours later when the agent finally exits.
func childStdio(opts Options) (diagnostics, childOut, childErr io.Writer) {
	if opts.stderr == nil {
		return os.Stderr, opts.stdout, os.Stderr
	}
	if file, ok := opts.stderr.(*os.File); ok {
		return file, opts.stdout, file
	}
	shared := &lockedWriter{w: opts.stderr}
	out := opts.stdout
	if interfaceEqual(out, opts.stderr) {
		out = shared
	}
	return shared, out, shared
}

// interfaceEqual reports whether a and b are the same value, recovering from
// the panic == raises for an uncomparable dynamic type. Lifted from
// os/exec's own helper of the same name, because this has to answer the
// question the way the dedup it is predicting answers it.
func interfaceEqual(a, b any) (equal bool) {
	defer func() {
		if recover() != nil {
			equal = false
		}
	}()
	return a == b
}

// lockedWriter serialises writes to one io.Writer. See childStdio.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *lockedWriter) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.w.Write(p)
}

// appendEvent writes one worker event, reporting rather than propagating a
// journal failure. See Run's doc comment for why it cannot propagate.
func appendEvent(errw io.Writer, runID, journalFile, event string, data map[string]any, clock func() time.Time) {
	if _, err := journal.Append(journalFile, journal.Entry{
		Run:   runID,
		Actor: events.ActorWorker,
		Event: event,
		Data:  data,
	}, clock); err != nil {
		if _, err := fmt.Fprintf(errw, "[%s] journal: could not append %s: %v\n", runID, event, err); err != nil {
			log.Print("lotan: could not write diagnostic")
		}
	}
}

// appendLateEvent writes one of the events journalled AFTER the agent has
// exited (worker.usage, worker.finished) and never recreates the run
// directory. Reap signals the wrapper, folds and archives the run (moving
// runs/<id> away) while the wrapper is still winding down, so by the time
// these land the directory may already be gone; appendEvent's MkdirAll would
// then resurrect a ghost runs/<id>/journal.jsonl the board reads back as a
// phantom run. A missing directory means the run is archived, so the event is
// dropped with a diagnostic line; any other failure is reported as usual.
func appendLateEvent(errw io.Writer, runID, journalFile, event string, data map[string]any, clock func() time.Time) {
	_, err := journal.AppendExisting(journalFile, journal.Entry{
		Run:   runID,
		Actor: events.ActorWorker,
		Event: event,
		Data:  data,
	}, clock)
	switch {
	case err == nil:
	case errors.Is(err, fs.ErrNotExist):
		if _, err := fmt.Fprintf(errw, "[%s] journal: run directory is gone (archived); dropped %s\n", runID, event); err != nil {
			log.Print("lotan: could not write diagnostic")
		}
	default:
		if _, err := fmt.Fprintf(errw, "[%s] journal: could not append %s: %v\n", runID, event, err); err != nil {
			log.Print("lotan: could not write diagnostic")
		}
	}
}

// terminating is the ONE signal regime a Run lives under, from before the
// spawn through the eventual linger.
//
// INVARIANTS, which are the contract and not the implementation:
//
//   - SIGINT, SIGTERM and SIGHUP are all covered.
//   - A signal arriving at ANY point after installTerminating returns both
//     unconditionally marks that a lingering wrapper should stop, and forwards
//     itself to the child if there currently is one.
//   - There is exactly ONE regime for the whole of Run's life.
//
// WHY ONE REGIME. This replaces a two-handler design — a forwarding handler
// installed after the spawn, swapped for a "just stop" handler only after
// worker.finished was journalled — that had a LOST-WAKEUP window: a SIGTERM
// landing on the forwarding handler while the child was still alive did its
// half of the job (forwarded; the child died) but touched nothing that would
// later tell a lingering wrapper to stop, because at the moment it fired the
// "should I stop lingering" flag did not exist yet. That is not a rare
// interleaving — it is the ORDINARY reap path, where the scheduler signals a
// worker whose agent is BY DEFINITION still alive. One regime and one flag,
// live from before the spawn even starts, closes it: wherever in this
// process's life the signal lands, it both forwards (if there is currently a
// child) and closes stop, so a linger's wait always sees it — including a wait
// that has not been reached yet.
//
// WHY A GOROUTINE RATHER THAN A HANDLER. Go has no user-installable signal
// handler; signal.Notify delivers onto a channel and one goroutine drains it.
// That changes the DELIVERY MECHANICS but not the argument above: the channel
// is registered before the spawn, so a signal arriving at any point from there
// on is buffered and processed rather than dropped, and the goroutine performs
// the same two acts in this order (mark stop first,
// unconditionally; forward second, conditionally). The one interleaving the
// channel adds — a signal delivered while the goroutine is still between those
// two acts for a previous one — is harmless: stop is already closed and a
// duplicate forward of a terminating signal to a child is a no-op.
//
// THERE IS NO "could not install a handler" BRANCH, because signal.Notify
// cannot fail and has no restriction on which goroutine calls it.
//
// THE DISPOSITION IS RESTORED when Run is done. Leaving the handler installed
// on the process forever would be invisible in a pane that is about to exit
// anyway and wrong for in-process callers. release calls signal.Stop, so a test or a future embedder that calls Run twice, or that
// takes a Ctrl-C after Run returns, gets the disposition it started with.
type terminating struct {
	ch   chan os.Signal
	stop chan struct{}
	once sync.Once
	// notify receives a copy of every terminating signal (dropped when its
	// buffer is full): the ACP runner's stop channel, since an ACP pane has
	// no published child to forward to.
	notify chan os.Signal

	mu       sync.Mutex
	child    *os.Process
	pgid     bool
	fired    bool
	firstSig syscall.Signal

	done chan struct{}
}

func installTerminating() *terminating {
	t := &terminating{
		// Buffered: signal.Notify never blocks, so an unbuffered channel with
		// the goroutine mid-forward would drop the second of two signals.
		ch:     make(chan os.Signal, 4),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
		notify: make(chan os.Signal, 4),
	}
	signal.Notify(t.ch, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP)
	go func() {
		defer close(t.done)
		for sig := range t.ch {
			// Unconditional and first: whatever else this signal does, it
			// always means "a lingering wrapper should stop" — even before
			// there is a child, even after one has already exited.
			t.mu.Lock()
			t.fired = true
			if s, ok := sig.(syscall.Signal); ok && t.firstSig == 0 {
				t.firstSig = s
			}
			child := t.child
			pgid := t.pgid
			t.mu.Unlock()
			t.once.Do(func() { close(t.stop) })
			select {
			case t.notify <- sig:
			default:
			}
			if child != nil {
				signalChild(child, pgid, sig)
			}
		}
	}()
	return t
}

func signalChild(child *os.Process, pgid bool, sig os.Signal) {
	if pgid {
		if s, ok := sig.(syscall.Signal); ok && child.Pid > 0 {
			_ = syscall.Kill(-child.Pid, s)
			return
		}
	}
	_ = child.Signal(sig)
}

// signal returns the first terminating signal received, or 0 if none.
func (t *terminating) signal() syscall.Signal {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.firstSig
}

// hasFired reports whether a terminating signal has been PROCESSED — not
// merely delivered to the process. Only this package's tests read it: it is
// the one observation that makes the catch-up window a deterministic
// interleaving rather than a race.
func (t *terminating) hasFired() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.fired
}

// publish hands the goroutine a child to forward to, and reports whether a
// terminating signal has ALREADY fired (and which signal) — the catch-up
// window Run closes synchronously.
func (t *terminating) publish(child *os.Process, pgid bool) (bool, syscall.Signal) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.child = child
	t.pgid = pgid
	return t.fired, t.firstSig
}

// wait blocks until a terminating signal has been delivered, without a busy
// loop.
//
// The flag may ALREADY be set by the time this is reached — the ORDINARY reap
// path, where the scheduler signals a worker whose agent is still running — in
// which case it returns immediately. There is no handoff between a forwarding
// regime and a lingering regime for a signal to land in the gap of, because
// there was never more than the one regime.
func (t *terminating) wait() { <-t.stop }

// release restores this process's signal disposition and retires the
// goroutine. Safe to call once, from Run's defer, on every path.
func (t *terminating) release() {
	// signal.Stop guarantees no further sends on t.ch, which is what makes
	// closing it — and therefore ending the range loop — safe.
	signal.Stop(t.ch)
	close(t.ch)
	<-t.done
}

// NewSpawnToken mints a fresh identity for one wrapper process.
//
// Only ever compared for equality with itself, so it needs to be unique among
// the wrappers that can be alive at the same time and nothing more.
//
// It is four bytes of crypto/rand rendered as lower hex (eight characters). A
// uuid library would add
// nothing to four random bytes (see the hand-roll audit in
// .agents/docs/decisions/shachar-go-dependencies.md).
func NewSpawnToken() string {
	var b [4]byte
	// crypto/rand.Read never returns an error since Go 1.24 — it panics
	// rather than hand back short entropy — so there is nothing to branch on.
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// mergeEnv returns extra overlaid with telemetry (telemetry wins). When both
// are empty it returns extra unchanged, preserving nil. It never mutates
// either input.
func mergeEnv(extra, telemetry map[string]string) map[string]string {
	if len(extra) == 0 && len(telemetry) == 0 {
		return extra
	}
	out := make(map[string]string, len(extra)+len(telemetry))
	maps.Copy(out, extra)
	maps.Copy(out, telemetry)
	return out
}

// gitEnv is the [git] policy as worker environment: the four LOTAN_GIT_*
// keys (empty strings omitted) and, when commit signing is "off" or
// "human-handoff", GIT_CONFIG_PARAMETERS carrying commit.gpgsign=false
// appended to any value ambient already holds.
func gitEnv(g *config.GitPolicy, ambient map[string]string) map[string]string {
	if g == nil {
		return nil
	}
	out := map[string]string{EnvGitSignoff: strconv.FormatBool(g.Signoff)}
	for key, value := range map[string]string{
		EnvGitMergeStrategy: g.MergeStrategy,
		EnvGitCommitSigning: g.CommitSigning,
		EnvGitCoAuthoredBy:  g.CoAuthoredBy,
	} {
		if value != "" {
			out[key] = value
		}
	}
	if g.CommitSigning == "off" || g.CommitSigning == "human-handoff" {
		out[envGitConfigParameters] = strings.TrimSpace(ambient[envGitConfigParameters] + " " + gitNoSignParameter)
	}
	return out
}

// childEnv is the environment the agent child runs in, layered with later
// layers winning: the scrubbed ambient environment, Env's four
// LOTAN_* base keys, the git policy and external ref, ExtraEnv,
// Telemetry and (last, so nothing above can override them) the spawn budget,
// the PR target branch, EnvSpawn and the usage file. With TelemetryOff the
// repository's opt-out is applied after all of it. It never mutates
// opts.ExtraEnv or opts.Telemetry.
func childEnv(opts Options) []string {
	ambient := ScrubEnv(os.Environ(), opts.EnvPolicy)
	// The operator's own kill switch survives any scrub: an ambient
	// OTEL_SDK_DISABLED=true is the same opt-out as the repository's.
	if strings.EqualFold(strings.TrimSpace(os.Getenv(envOtelSDKDisabled)), "true") {
		opts.TelemetryOff = true
	}
	layered := gitEnv(opts.Git, ambient)
	if opts.ExternalRef != "" {
		layered = mergeEnv(layered, map[string]string{EnvExternalRef: opts.ExternalRef})
	}
	extra := mergeEnv(mergeEnv(layered, opts.ExtraEnv), opts.Telemetry)
	if opts.TelemetryOff {
		extra = mergeEnv(extra, map[string]string{envOtelSDKDisabled: "true"})
	}
	if opts.SpawnBudgetSeconds > 0 {
		extra = mergeEnv(extra, map[string]string{EnvSpawnBudget: strconv.FormatInt(opts.SpawnBudgetSeconds, 10)})
	}
	if opts.TargetBranch != "" {
		extra = mergeEnv(extra, map[string]string{EnvPRBaseBranch: opts.TargetBranch})
	}
	if opts.Workflow != "" {
		extra = mergeEnv(extra, map[string]string{EnvWorkflow: opts.Workflow})
	}
	if opts.AcceptanceHeadSHA != "" {
		extra = mergeEnv(extra, map[string]string{EnvAcceptanceHeadSHA: opts.AcceptanceHeadSHA})
	}
	if opts.AcceptanceOutput != "" {
		extra = mergeEnv(extra, map[string]string{EnvAcceptanceOutput: opts.AcceptanceOutput})
	}
	if opts.VaultTokenFile != "" {
		vault := map[string]string{EnvVaultTokenFile: opts.VaultTokenFile}
		if opts.VaultAddr != "" {
			vault[EnvVaultAddr] = opts.VaultAddr
		}
		if opts.VaultNamespace != "" {
			vault[EnvVaultNamespace] = opts.VaultNamespace
		}
		extra = mergeEnv(extra, vault)
	}
	if opts.HubLeaseID != "" {
		extra = mergeEnv(extra, map[string]string{
			EnvHubLease:   opts.HubLeaseID,
			EnvBeadsActor: HubLeaseActor,
		})
	}
	env := Env(ambient, opts.RunID, opts.StateDir, opts.JournalFile, opts.Repo, opts.SpawnToken, extra)
	if opts.HubLeaseID == "" {
		env = withoutKeys(env, func(name string) bool { return name == EnvHubLease })
	}
	if opts.VaultTokenFile != "" {
		// A leased agent never inherits another Vault's token, address or
		// namespace: only what the lease supplies stays.
		env = withoutKeys(env, func(name string) bool {
			return name == EnvVaultToken ||
				(name == EnvVaultAddr && opts.VaultAddr == "") ||
				(name == EnvVaultNamespace && opts.VaultNamespace == "")
		})
	}
	switch {
	case opts.TelemetryOff:
		env = withoutKeys(env, isTelemetryExportKey)
	case opts.Telemetry != nil:
		if _, has := opts.Telemetry[envTraceparent]; !has {
			env = withoutKeys(env, func(name string) bool { return name == envTraceparent })
		}
	}
	return env
}

// isTelemetryExportKey names what a telemetry-disabled worker must not carry:
// trace context, the per-repo OTLP file pointer and every OTLP exporter
// variable.
func isTelemetryExportKey(name string) bool {
	return name == envTraceparent ||
		name == telemetry.LotanOTLPConfigFileEnv || strings.HasPrefix(name, "OTEL_EXPORTER_OTLP_")
}

// withoutKeys returns a new slice of rendered KEY=VALUE entries omitting every
// entry whose name drop reports true, order preserved.
func withoutKeys(rendered []string, drop func(name string) bool) []string {
	out := make([]string, 0, len(rendered))
	for _, entry := range rendered {
		if name, _, _ := strings.Cut(entry, "="); drop(name) {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// lookupRenderedEnv returns the value of key in a rendered KEY=VALUE environment slice.
func lookupRenderedEnv(rendered []string, key string) (string, bool) {
	prefix := key + "="
	for _, entry := range rendered {
		if val, ok := strings.CutPrefix(entry, prefix); ok {
			return val, true
		}
	}
	return "", false
}

// clearUsageFile removes a usage file left at path. The run directory
// survives a revive, so a file written by an earlier spawn would otherwise be
// folded again under this spawn's token and double-count its tokens. A missing
// file is the normal case; any other failure is reported once, never fatal.
func clearUsageFile(errw io.Writer, runID, path string) {
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		if _, err := fmt.Fprintf(errw, "[%s] worker: could not clear usage file: %v\n", runID, err); err != nil {
			log.Print("lotan: could not write diagnostic")
		}
	}
}

// foldUsage turns the usage file the agent wrote (if any) into exactly one
// worker.usage event: the object's keys plus the wrapper's own spawn token,
// which overrides any "spawn" key in the file. An absent file is silent; an
// unusable one costs one stderr line and nothing else. Never fails the run.
// It claims the file via ClaimUsageFile, so a scheduler that already folded it
// (a reaped run) is not double-counted.
func foldUsage(errw io.Writer, opts Options, clock func() time.Time) {
	data, err := ClaimUsageFile(opts.JournalFile)
	if errors.Is(err, fs.ErrNotExist) {
		return
	}
	if err != nil {
		if _, err := fmt.Fprintf(errw, "[%s] worker: ignored usage file: %v\n", opts.RunID, err); err != nil {
			log.Print("lotan: could not write diagnostic")
		}
		return
	}
	data["spawn"] = opts.SpawnToken
	appendLateEvent(errw, opts.RunID, opts.JournalFile, telemetry.WorkerUsageEvent, data, clock)
}

// readUsageFile reads path as exactly one JSON object of at most
// usageFileMaxSize bytes. It opens once with O_NOFOLLOW|O_NONBLOCK and then
// requires the descriptor to be a regular file, so a symlink cannot redirect
// the read, a FIFO cannot hang the wrapper, and there is no Lstat/Open race.
// Numbers decode as json.Number so counts above 2^53 survive exactly.
func readUsageFile(path string) (_ map[string]any, err error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	body, err := io.ReadAll(io.LimitReader(f, usageFileMaxSize+1))
	if err != nil {
		return nil, err
	}
	if len(body) > usageFileMaxSize {
		return nil, fmt.Errorf("larger than %d bytes", usageFileMaxSize)
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var obj map[string]any
	if err := dec.Decode(&obj); err != nil {
		return nil, fmt.Errorf("not a JSON object: %w", err)
	}
	if obj == nil {
		return nil, errors.New("not a JSON object")
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after the JSON object")
	}
	return obj, nil
}
