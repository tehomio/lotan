// The `worker` subcommand: run an agent inside a worker pane.
//
// The wrapper itself — worker.Run — lives in internal/worker; this file's
// entire job is to be the SEAM that makes it reachable from the binary, wired
// with the arguments that matter:
//
//   - Limits carries the LOADED config's [worker.limits], never a freshly
//     built default — see runWorkerSubcommand.
//   - ReserveExtra is passed unconditionally; the scheduler simply omits the
//     flag at 0, so a single fleet's pane argv never changes.
//   - SliceName is passed unconditionally too: limits.Apply only consults it
//     when [worker.limits] cgroup is on, so a second gate here would only
//     let the two drift.
//   - ExtraEnv is [worker] env's only production reader. Without this wire the
//     table is parsed, type-checked and reported by `config`, and then
//     discarded — the worst shape a setting can have.
//   - Linger is NOT decided here. It comes off the argv, from the scheduler's
//     own worker_argv, which emits --linger from the same local that asks
//     zellij for close_on_exit. This command only obeys it, defaulting to
//     false exactly as worker.Run does, so a hand-run `shachar worker`
//     returns when its child does.
//   - Sandbox carries the LOADED config's [worker.sandbox]; the wrapper
//     composes it with the limits prefix and fails closed when the backend
//     is unavailable. SandboxSpec supplies the home and Git common dir.
//   - Telemetry carries TRACEPARENT (only with a journal session) and
//     OTEL_RESOURCE_ATTRIBUTES (merged with the effective worker env) — derived here
//     because only this layer has the config's domain and the binary's version.
//
// It is also the first bind point in this binary for "--run", which makes it
// the first caller validateRunID (runid.go) has ever had. See the gate in
// runWorkerSubcommand for why that call is here.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/harness"
	"github.com/tehomio/lotan/internal/hubclient"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/sandbox"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/subagent"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/tiers"
	"github.com/tehomio/lotan/internal/worker"
)

// workerSubcommand is the second subcommand this binary grows. Named for the
// same reason configSubcommand is: the literal sits close to flag names that
// read as the same string and are not.
const workerSubcommand = "worker"

// runWorker is worker.Run behind a package-level seam, so a test can capture
// the Options a subcommand invocation builds without spawning a real process.
// Restored by every test that reassigns it.
var runWorker = worker.Run

// runWorkerSubcommand parses what follows `worker` and runs it.
//
// Shaped like every other pflag subcommand: newSubcommandFlags' FlagSet
// (ContinueOnError, discarded output, no-op Usage), parsed through
// parseSubcommand, which prints ErrHelp to STDOUT with exit 0 and any other
// parse error to STDERR with exit 2. The one difference is
// SetInterspersed(false): the agent argv is the remainder, so the
// first positional and EVERYTHING after it, options included, belongs to
// the agent. This is also the argv shape internal/scheduler/spawnpane.go
// builds (`--run B --spawn T [--linger] [--reserve-extra N] [--spawn-budget N]
// [--target-branch B] -- agent...`).
func runWorkerSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var (
		runFlag               string
		spawnFlag             string
		lingerFlag            bool
		reserveExtraFlag      int
		spawnBudgetFlag       int64
		targetBranchFlag      string
		externalRefFlag       string
		workflowFlag          string
		acceptanceHeadSHAFlag string
		acceptanceOutputFlag  string
		vaultTokenFile        string
		vaultAddr             string
		vaultNamespace        string
		harnessFlag           string
		oneshotFlag           bool
	)
	fs := newSubcommandFlags(workerSubcommand)
	fs.SetInterspersed(false)
	fs.StringVar(&runFlag, "run", "", "bead id this pane is working")
	fs.StringVar(&spawnFlag, "spawn", "",
		"internal: the scheduler's identity for this wrapper process, stamped on the "+
			"worker events it writes so an exit is never attributed to a later pane's agent")
	fs.BoolVar(&lingerFlag, "linger", false,
		"internal: stay alive after the agent exits, until this process is terminated "+
			"— the argv half of the pane's --close-on-exit. Off by default so a hand-run "+
			"worker returns when its child does")
	fs.IntVar(&reserveExtraFlag, "reserve-extra", 0,
		"internal: extra cores to hold back on top of [worker.limits] reserve_cores, "+
			"asked for by a fleet sharing the machine with other attached supervisors")
	fs.Int64Var(&spawnBudgetFlag, worker.FlagSpawnBudget, 0,
		"internal: the spawn budget in whole seconds the scheduler resolved for this pane's persona, "+
			"exported to the agent as "+worker.EnvSpawnBudget)
	fs.StringVar(&targetBranchFlag, worker.FlagTargetBranch, "",
		"internal: the branch this pane's pull request targets (epic/<id> for an epic drain's child), "+
			"exported to the agent as "+worker.EnvPRBaseBranch)
	fs.StringVar(&externalRefFlag, worker.FlagExternalRef, "",
		"internal: the bead's external tracker reference (e.g. PROJ-123), "+
			"exported to the agent as "+worker.EnvExternalRef)
	fs.StringVar(&workflowFlag, worker.FlagWorkflow, "",
		"internal: the workflow this pane executes (e.g. acceptance), "+
			"exported to the agent as "+worker.EnvWorkflow)
	fs.StringVar(&acceptanceHeadSHAFlag, worker.FlagAcceptanceHeadSHA, "",
		"internal: the exact 40-hex commit SHA an acceptance pane audits, "+
			"exported to the agent as "+worker.EnvAcceptanceHeadSHA)
	fs.StringVar(&acceptanceOutputFlag, worker.FlagAcceptanceOutput, "",
		"internal: the path where an acceptance pane writes its report JSON, "+
			"exported to the agent as "+worker.EnvAcceptanceOutput)
	fs.StringVar(&vaultTokenFile, worker.FlagVaultTokenFile, "",
		"internal: a hub lease's ephemeral Vault token file (the path only, never the token), "+
			"exported to the agent as "+worker.EnvVaultTokenFile+" and removed once the agent exits")
	fs.StringVar(&vaultAddr, worker.FlagVaultAddr, "",
		"internal: the Vault address of a hub lease's token, exported to the agent as "+worker.EnvVaultAddr)
	fs.StringVar(&vaultNamespace, worker.FlagVaultNamespace, "",
		"internal: the Vault namespace of a hub lease's token, exported to the agent as "+worker.EnvVaultNamespace)
	fs.StringVar(&harnessFlag, worker.FlagHarness, "",
		"internal: the listed [worker] harnesses entry this pane runs (default: [worker] harness); "+
			"agy drives the agent over ACP")
	fs.BoolVar(&oneshotFlag, worker.FlagOneshot, false,
		"internal: run one agy ACP session with no --run journal or run directory, "+
			"exiting when its turn completes (the main-sync pane)")
	if code, ok := parseSubcommand(fs, argv, workerUsage, stdout, stderr); !ok {
		return code
	}

	// Every "--" token is stripped before checking for emptiness. pflag, like
	// flag, consumes the FIRST "--" as the terminator and never returns it in
	// fs.Args(), but a SECOND "--" further along survives into fs.Args()
	// literally — so an all-occurrences filter is applied here to reach the
	// final argv that runs.
	agentArgv := stripDashDash(fs.Args())
	if len(agentArgv) == 0 {
		if _, err := fmt.Fprintf(stderr, "%s: worker needs an agent command after --\n", config.Program); err != nil {
			return exitUsage
		}
		workerUsage(stderr)
		return exitUsage
	}

	cfg, err := buildConductConfig(opts)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	harnessName, err := workerHarness(cfg.Worker, harnessFlag, oneshotFlag)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	if oneshotFlag {
		return workerExitStatus(runWorker(worker.Options{
			Argv:          agentArgv,
			Oneshot:       true,
			Harness:       harnessName,
			NewACPSession: newWorkerACPSession,
			EnvPolicy:     cfg.Worker.EnvPolicy,
			Git:           &cfg.Git,
			StateDir:      cfg.StateDir,
			Repo:          cfg.RepoRoot,
			ExtraEnv:      workerExtraEnv(cfg, harnessName, nil),
		}))
	}

	// THE GATE THAT MAKES runid.go's DECISION REACHABLE. `worker` is the
	// first subcommand this binary has ever grown that binds "--run", so it
	// is the first call site validateRunID's CALL-SITE CONTRACT
	// (runid.go's "THE CALL-SITE CONTRACT") has ever had, and that contract
	// is followed here to the letter — BY CALLING resolveExternalRun, which
	// IS that contract's first shape with the gate on the end, rather than by
	// open-coding the pair here as this call site used to:
	//
	//   - Resolve FIRST, validate the RESOLVED id second. `worker` resolves
	//     flag, else $TEVEL_SCHEDULER_RUN, else a refusal, which is the first
	//     of the five shapes that contract enumerates. Validating the RAW flag
	//     instead would refuse a `--run ""` that resolves from the pane's own
	//     environment.
	//   - The refusal happens BEFORE the value reaches store.JournalPath
	//     below — the sink the contract names.
	//   - A refused value exits exitError, not exitUsage: it parsed fine and
	//     was then refused, which is homeDirError's situation, not
	//     a usage mistake's. Both are 2 today; the names are what carry the intent.
	//
	// externalRun, not schedulerRun: runid.go reserves schedulerRun for
	// `answer --run` and `ask --run` alone, and nothing about a worker pane
	// is the scheduler. The scheduler's worker_argv builds this argv from a bead
	// id, so no fleet-spawned pane can reach the
	// reservation in the first place; only a hand-run `worker` can, and that
	// is exactly the caller this refuses.
	//
	// DO NOT delete this call. Without it, `worker` hands whatever the
	// resolver returns straight to store.JournalPath, and every id below is
	// accepted. Measured against a binary without the gate, with $R a fresh
	// repo and $S an explicit state directory outside it ($R/.scheduler is the legacy
	// per-checkout location, which the legacy guard refuses once it holds anything):
	//
	//	--run ../../victim/pwned  exit 0, wrote $R/victim/pwned/journal.jsonl
	//	                          — OUTSIDE the state directory entirely
	//	--run ..                  exit 0, wrote $S/journal.jsonl
	//	                          — inside the state dir but outside runs/
	//	--run _scheduler          exit 0, wrote the RESERVED scheduler journal
	//
	// runid.go argues the refusal itself at length — why refuse rather than
	// sanitize, why the gate belongs at the CLI layer instead of in
	// store, and why ".." is refused (it escapes the runs dir) and
	// "" / "." too (they escape nothing but collapse onto it). This comment records only why the gate sits at THIS bind
	// point.
	runID, err := resolveExternalRun(runFlag)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}

	st := store.New(cfg, events.Utcnow)
	journalFile := st.JournalPath(runID)
	// A read failure is not fatal: telemetry never is, and the wrapper's own
	// worker.started append reports a broken journal. It simply yields no
	// session and no epics.
	records, _ := journal.Read(journalFile)
	session, ok := telemetry.SessionFromRecords(records)
	epic, epicRoot := workerEpics(records, session, ok)
	// Match the worker environment's precedence, including an explicit empty value.
	resourceAttrs, configured := cfg.Worker.Env["OTEL_RESOURCE_ATTRIBUTES"]
	if !configured {
		resourceAttrs = os.Getenv("OTEL_RESOURCE_ATTRIBUTES")
	}
	// Only the journal session supplies trace context: inheriting another
	// TRACEPARENT would attach this worker to an unrelated trace.
	// A run id IS its bead id, so it is passed as both.
	tel := telemetry.WorkerEnv(session, ok, spawnFlag, runID, runID, fleetDomain(cfg),
		epic, epicRoot, version, resourceAttrs)
	stampWorkerDrainEpic(tel, records, session, ok)
	// The repository's effective [telemetry] policy decides what a worker may
	// export. A policy that cannot be determined fails closed to disabled, as
	// telemetryOptions does, so an opt-out is never lost to an error.
	policy, polErr := resolveTelemetryPolicy(opts)
	if polErr != nil {
		policy = config.TelemetryPolicy{}
	}
	telEnabled, repoOTLP := policy.Enabled, policy.RepoOTLPPath
	tel = telemetry.WorkerPolicyEnv(telEnabled, repoOTLP, tel)
	git := cfg.Git
	sandboxCfg := cfg.Worker.Sandbox
	exitCode := runWorker(worker.Options{
		RunID:        runID,
		JournalFile:  journalFile,
		Telemetry:    tel,
		TelemetryOff: !telEnabled,
		EnvPolicy:    cfg.Worker.EnvPolicy,
		Git:          &git,
		Argv:         agentArgv,
		StateDir:     cfg.StateDir,
		Repo:         cfg.RepoRoot,
		SpawnToken:   spawnFlag,
		// THE ONE WIRE THAT MAKES THE CAPS REAL IN THE FLEET: the LOADED
		// config's limits, never a freshly-built config.DefaultLimits().
		Limits:             &cfg.Worker.Limits,
		ReserveExtra:       reserveExtraFlag,
		SpawnBudgetSeconds: spawnBudgetFlag,
		TargetBranch:       targetBranchFlag,
		ExternalRef:        externalRefFlag,
		Workflow:           workflowFlag,
		AcceptanceHeadSHA:  acceptanceHeadSHAFlag,
		AcceptanceOutput:   acceptanceOutputFlag,
		VaultTokenFile:     vaultTokenFile,
		VaultAddr:          vaultAddr,
		VaultNamespace:     vaultNamespace,
		HubLeaseID:         workerHubLeaseID(records),
		SliceName:          cfg.Fleet.Slice,
		ExtraEnv:           workerExtraEnv(cfg, harnessName, records),
		Linger:             lingerFlag,
		Sandbox:            &sandboxCfg,
		SandboxSpec:        workerSandboxSpec(cfg, harnessName, sandboxCfg),
		Harness:            harnessName,
		NewACPSession:      newWorkerACPSession,
	})
	return workerExitStatus(exitCode)
}

// workerExitStatus is the process status for worker.Run's exit code.
// worker.Run journals a signal death as a negative status (-SIGINT,
// -SIGTERM, ...), but a Unix command-line process reports a signal-derived
// status as 128+signal rather than passing a negative value to os.Exit
// (which would truncate -2 to 254).
func workerExitStatus(exitCode int) int {
	if exitCode < 0 {
		return 128 - exitCode
	}
	return exitCode
}

// workerHarness is the harness this pane runs: --harness when given, which
// must be one of [worker] harnesses (the scheduler passes the one
// harness.Select chose for the pane's provider), else the first listed
// harness. --oneshot runs one ACP session, so it needs the agy harness.
func workerHarness(w config.Worker, flag string, oneshot bool) (string, error) {
	listed := w.HarnessList()
	name := listed[0]
	if flag != "" {
		if !slices.Contains(listed, flag) {
			return "", fmt.Errorf("worker --%s %q is not one of [worker] harnesses %q", worker.FlagHarness, flag, listed)
		}
		name = flag
	}
	if oneshot && name != config.WorkerHarnessAgy {
		return "", fmt.Errorf("worker --%s needs the %s harness (an ACP session), not %q",
			worker.FlagOneshot, config.WorkerHarnessAgy, name)
	}
	return name, nil
}

// workerHubLeaseID returns the hub lease id from the latest run.claimed event
// in records, or "" for a standalone run. Reading it from the journal covers
// both the initial spawn and any later revive without adding an argv flag.
func workerHubLeaseID(records []events.Event) string {
	var leaseID string
	for i := range records {
		if records[i].Event != events.RunClaimed {
			continue
		}
		id, _ := records[i].Data[events.RunClaimedLeaseIDKey].(string)
		leaseID = strings.TrimSpace(id)
	}
	return leaseID
}

// workerSandboxSpec is the host half of the worker's sandbox: everything only
// this layer can resolve — the home, the Git common dir, the scheduler run
// dir, the ambient XDG_CONFIG_HOME, the active harness, the [worker.sandbox]
// proxy and credential opt-ins, the [server] address and token file, the user
// layer dirs and, in a consumer repository, the asset, rendered, externalized
// tracker and OpenSpec roots.
// Run fills the worktree (its working directory), the run's state dir, the
// network and the extra paths.
//
// It is strictly side-effect-free: it never creates a directory. worker.Run
// creates the missing 0700 ones right before Wrap, where a failure refuses the
// run. Nothing is resolved when no sandbox is configured, so a default worker
// never shells out to git here. When the layout cannot be resolved the
// layout-derived fields stay empty and the sandbox backend refuses the run (it
// cannot hide credentials without a home), rather than the sandbox being
// skipped.
func workerSandboxSpec(cfg config.Config, harnessName string, sb config.Sandbox) sandbox.Spec {
	spec := sandbox.Spec{RepoDir: cfg.RepoRoot}
	if sb.Backend == "none" || sb.Backend == "" {
		return spec
	}
	spec.Harness = harnessName
	if harnessName == config.WorkerHarnessAgy {
		spec.AllowPiFailover = cfg.Antigravity.AllowsPiReviewFailover()
	}
	spec.XDGConfigHome = os.Getenv("XDG_CONFIG_HOME")
	spec.Proxy = sb.Proxy
	spec.AllowCredentialPaths = slices.Clone(sb.AllowCredentialPaths)
	spec.AllowHostPorts = slices.Clone(sb.AllowHostPorts)
	// A loopback tracker server (a local Dolt) is forwarded into an isolated
	// sandbox automatically; a remote or local-shape tracker needs nothing.
	if id, ok := cfg.Tracker.Identity(); ok && id.Shape == config.TrackerShapeServer && id.ServerPort > 0 && isLoopbackTrackerHost(id.ServerHost) {
		spec.TrackerHostPort = id.ServerPort
	}
	spec.ServerAddress = cfg.Server.Address
	spec.ServerTokenFile = cfg.Server.TokenFile
	spec.ServerAdminTokenFiles = hubAdminTokenFiles(cfg.Server)
	spec.ServerSupervisorTokenFiles = supervisorTokenFiles(cfg.Server)
	if cfg.StateDir != "" {
		spec.SchedulerRunDir = filepath.Join(cfg.StateDir, "runs", config.SchedulerRunID)
		spec.HubStateDir = hubclient.HubStateDir(cfg.StateDir)
	}
	layout, err := config.ResolveLayout(cfg.RepoRoot)
	if err != nil {
		return spec
	}
	spec.HomeDir = layout.HomeDir
	spec.GitCommonDir = layout.GitCommonDir
	roots := assetroots.Resolve(cfg, layout)
	// The user layers are read in every scope; the sandbox re-exposes the
	// repository's own and the user layer's asset directories read-only.
	spec.UserLayerDir = roots.UserLayerDir
	spec.RepoLayerDir = roots.RepoLayerDir
	if roots.Scope == assetroots.ScopeConsumer {
		spec.AssetsRoot = roots.CoreRoot
		spec.RenderedRoot = roots.RenderedRoot
		spec.OpenSpecRoot = roots.OpenSpecRoot
		// An in-repo tracker is the worktree itself, already writable.
		if roots.TrackerDir != roots.RepoRoot {
			spec.TrackerDir = roots.TrackerDir
		}
	}
	return spec
}

// isLoopbackTrackerHost reports whether a tracker server_host is localhost or
// a loopback IP (bracketed or not). It does no DNS lookup.
func isLoopbackTrackerHost(host string) bool {
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	return config.IsLoopbackAddress(net.JoinHostPort(host, "0"))
}

// workerExtraEnv is [worker] env, then the harness environment
// (workerHarnessEnv, so a provider binding is never clobbered by a local env
// key), then in a consumer repository where the agent finds its assets and
// tracker (assetroots.Roots.WorkerEnv: LOTAN_ASSETS_ROOT, LOTAN_RENDERED_ROOT,
// LOTAN_TRACKER_DIR, LOTAN_OPENSPEC_ROOT and an externalized BEADS_DIR), each
// layer winning over a key of the same name below it, and last, in every
// scope, config.EnvTrackerIdentity and subagent.EnvSubagentConfig: the tracker
// shape, host and port and the subagent broker's [antigravity]
// claude_review_order / [usage] stale_after_seconds this launcher resolved
// from the user layers, which a sandboxed pane cannot read. Both are always
// written (empty when invalid/unset) so neither [worker.env] nor an inherited
// ambient value can stand in for the launcher's.
func workerExtraEnv(cfg config.Config, harnessName string, records []events.Event) map[string]string {
	roots, err := assetroots.Load(cfg)
	stealth := roots.WorkerEnv()
	if err != nil {
		stealth = nil
	}
	harnessEnv := workerHarnessEnv(cfg, harnessName, roots, records)
	env := make(map[string]string, len(harnessEnv)+len(cfg.Worker.Env)+len(stealth)+2)
	maps.Copy(env, cfg.Worker.Env)
	maps.Copy(env, harnessEnv)
	maps.Copy(env, stealth)
	env[config.EnvTrackerIdentity] = ""
	if id, ok := cfg.Tracker.Identity(); ok {
		env[config.EnvTrackerIdentity] = config.TrackerIdentityEnvValue(id)
	}
	env[subagent.EnvSubagentConfig] = ""
	if len(cfg.Antigravity.ClaudeReviewOrder) > 0 {
		env[subagent.EnvSubagentConfig] = subagent.ConfigEnvValue(cfg.Antigravity.ClaudeReviewOrder, cfg.Usage.StaleAfterSeconds)
	}
	return env
}

// workerHarnessEnv is the environment [worker] harness gives the agent for
// the provider the pane runs on — the latest run.spawned or run.revived
// provider once journalled (a revive may re-decide it), else the ladder's
// default provider — mapping that provider's [providers.*]
// binding onto the harness's variables (harness.LaunchEnv). A ladder that
// cannot load or a provider the harness cannot reach adds nothing: the agent
// then fails on its own credentials rather than the wrapper refusing here.
func workerHarnessEnv(cfg config.Config, harnessName string, roots assetroots.Roots, records []events.Event) map[string]string {
	lc := harness.LaunchContext{Roots: roots, Getenv: os.Getenv}
	// run.revived journals the re-decided provider but not model or effort,
	// so those come from the latest run.spawned only while its provider is
	// still the one the pane runs on.
	providerSet := false
	for _, r := range slices.Backward(records) {
		if r.Event != events.RunSpawned && r.Event != events.RunRevived {
			continue
		}
		provider, _ := r.Data[events.RunSpawnedProviderKey].(string)
		if !providerSet {
			lc.Provider, providerSet = provider, true
		}
		if r.Event != events.RunSpawned {
			continue
		}
		if provider == lc.Provider {
			lc.Model, _ = r.Data["model"].(string)
			lc.Effort, _ = r.Data["effort"].(string)
		}
		break
	}
	if ladder, err := tiers.LoadLayered(roots.TierLoadOptions()); err == nil {
		if harnessName == config.WorkerHarnessAgy && harness.AgyFamily(lc.Provider) == "" {
			// No agy provider journalled: the agy pane runs on the
			// ladder's default family, so LOTAN_AGY_FAMILY is still set.
			if family := ladder.AgyDefaultFamily(); family != "" {
				lc.Provider = "agy-" + family
			}
		}
		if lc.Provider == "" {
			lc.Provider = ladder.DefaultProvider()
		}
		if pc, ok := ladder.ProviderConfig(lc.Provider); ok {
			lc.ProviderConfig = &pc
		}
	}
	env, err := harness.LaunchEnv(harnessName, lc)
	if err != nil {
		return nil
	}
	return env
}

// workerEpics returns the epic and epic_root of the record that opened the
// session telemetry.SessionFromRecords chose — the one at session.OpenedSeq —
// each SafeToken-valid, else "". This is the contract's "the session's opening
// event epic and epic_root", the same source the envelope fold stamps its spans
// from, so agent-side lotan.epic.* never disagrees with the trace TRACEPARENT
// names. A run.adopted never opens a session and so never contributes, and an
// earlier session's epics are not carried into a later one. With no session
// (ok false) the env carries no epics.
func workerEpics(records []events.Event, session telemetry.Session, ok bool) (epic, epicRoot string) {
	if !ok {
		return "", ""
	}
	for _, rec := range records {
		if rec.Seq != session.OpenedSeq || (rec.Event != events.RunClaimed && rec.Event != events.RunRevived) {
			continue
		}
		e, _ := rec.Data["epic"].(string)
		r, _ := rec.Data["epic_root"].(string)
		epic, _ = telemetry.SafeToken(e)
		epicRoot, _ = telemetry.SafeToken(r)
	}
	return epic, epicRoot
}

// stampWorkerDrainEpic stamps lotan.drain.epic into tel's
// OTEL_RESOURCE_ATTRIBUTES from the drain_epic of the record that opened the
// session — the same record workerEpics reads. WorkerEnv has already stripped
// any inherited lotan.drain.epic, so a missing or unsafe drain_epic leaves the
// attribute absent. With no session (ok false) nothing is stamped.
func stampWorkerDrainEpic(tel map[string]string, records []events.Event, session telemetry.Session, ok bool) {
	if !ok {
		return
	}
	drainEpic := ""
	for _, rec := range records {
		if rec.Seq != session.OpenedSeq || (rec.Event != events.RunClaimed && rec.Event != events.RunRevived) {
			continue
		}
		drainEpic = telemetry.DrainEpicFromData(rec.Data)
	}
	telemetry.StampWorkerDrainEpic(tel, drainEpic)
}

// stripDashDash drops every literal "--" from argv.
func stripDashDash(argv []string) []string {
	out := make([]string, 0, len(argv))
	for _, arg := range argv {
		if arg == "--" {
			continue
		}
		out = append(out, arg)
	}
	return out
}

// workerUsage writes the `worker` subcommand's own usage to w.
func workerUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] worker [--run RUN] [--spawn SPAWN] [--linger] "+
		"[--harness H] [--oneshot] [--reserve-extra N] [--spawn-budget N] [--target-branch B] "+
		"[--vault-token-file F [--vault-addr A] [--vault-namespace N]] -- agent-argv\n\n", config.Program); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "internal: run an agent inside a worker pane.\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "This is the wrapper a pane runs — not a command an operator invokes\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "directly, except by hand while debugging a pane's wrapper.\n\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "options:\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --run string          bead id this pane is working "+
		"(default: $%s)\n", worker.EnvRun); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --spawn string        internal: this wrapper process's identity, "+
		"stamped on\n"+
		"                        its worker events\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --linger              internal: stay alive after the agent exits, "+
		"until\n"+
		"                        this process is terminated (default: false)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --reserve-extra int   internal: extra cores to hold back on top of\n"+
		"                        [worker.limits] reserve_cores (default: 0)\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --spawn-budget int    internal: the spawn budget in whole seconds, exported\n"+
		"                        to the agent as $%s (default: 0)\n", worker.EnvSpawnBudget); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --target-branch string\n"+
		"                        internal: the branch this pane's pull request targets,\n"+
		"                        exported to the agent as $%s\n", worker.EnvPRBaseBranch); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --external-ref string\n"+
		"                        internal: the bead's external tracker reference,\n"+
		"                        exported to the agent as $%s\n", worker.EnvExternalRef); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --workflow string     internal: the workflow this pane executes, exported\n"+
		"                        to the agent as $%s\n", worker.EnvWorkflow); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --acceptance-head-sha string\n"+
		"                        internal: the exact commit SHA an acceptance pane audits,\n"+
		"                        exported to the agent as $%s\n", worker.EnvAcceptanceHeadSHA); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --acceptance-output string\n"+
		"                        internal: the output path for the acceptance report JSON,\n"+
		"                        exported to the agent as $%s\n", worker.EnvAcceptanceOutput); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --vault-token-file string\n"+
		"                        internal: a hub lease's ephemeral Vault token file (the\n"+
		"                        path only), exported to the agent as $%s and removed\n"+
		"                        once the agent exits\n", worker.EnvVaultTokenFile); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --vault-addr string   internal: the Vault address of that token, exported as $%s\n",
		worker.EnvVaultAddr); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --vault-namespace string\n"+
		"                        internal: the Vault namespace of that token, exported as $%s\n",
		worker.EnvVaultNamespace); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --harness string      internal: the [worker] harnesses entry this pane runs\n"+
		"                        (default: [worker] harness); agy drives the agent over ACP\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "  --oneshot             internal: run one agy ACP session with no --run journal\n"+
		"                        or run directory, exiting when its turn completes\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "\nThe global options ([--repo], [--config], [--state-dir], [--json]) go\n"); err != nil {
		return
	}
	if _, err := fmt.Fprintf(w, "BEFORE the subcommand, e.g. `%s --repo /path worker -- agent-argv`.\n",
		config.Program); err != nil {
		return
	}
}
