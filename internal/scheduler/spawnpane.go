// Turning a claimed bead into a live pane: the ONE decision that ties a
// pane's lifetime to its wrapper and puts the matching flag on the
// wrapper's own argv, and the full argv a worker pane runs.
//
// The blank line below keeps this header out of package-doc position:
// scheduler.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package scheduler

import (
	"fmt"
	"math"
	"os"
	"strconv"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/errs"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/harness"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/naming"
	"github.com/tehomio/lotan/internal/refresh"
	"github.com/tehomio/lotan/internal/worker"
)

const (
	// spawnBudgetSecondsKey / spawnBudgetPersonaKey: the run.spawned and
	// run.revived keys recording the budget the pane was handed and the
	// persona it was resolved for ("" when none). The spawn budget backstop
	// reads them back.
	spawnBudgetSecondsKey = "spawn_budget_seconds"
	spawnBudgetPersonaKey = "spawn_budget_persona"
	// maxSpawnBudgetSeconds caps the exported value.
	maxSpawnBudgetSeconds = math.MaxInt32
)

// paneBudget is the spawn budget one pane was handed: Seconds, in whole
// seconds, the Persona it was resolved for ("" when none — a Research pane,
// or a Build pane whose command resolves no persona) and the Tier that
// persona resolved to ("" when it has none).
type paneBudget struct {
	Persona string
	Seconds int64
	Tier    string
}

// journalTierInto records the tier on a run.spawned payload, only when the
// persona has one. run.revived does not carry it.
func (b paneBudget) journalTierInto(data map[string]any) {
	if b.Tier != "" {
		data[events.RunSpawnedTierKey] = b.Tier
	}
}

// journalInto records the budget on a run.spawned / run.revived payload.
func (b paneBudget) journalInto(data map[string]any) {
	data[spawnBudgetSecondsKey] = b.Seconds
	data[spawnBudgetPersonaKey] = b.Persona
}

// wholeBudgetSeconds is the whole-second form of a configured budget: the
// floor, at least 1 and at most maxSpawnBudgetSeconds; NaN becomes 1.
// Config already rejects values that are non-finite or not above 0
// (config/spawn.go), so the clamps are belt and braces.
func wholeBudgetSeconds(budget float64) int64 {
	if math.IsNaN(budget) || budget < 1 {
		return 1
	}
	if budget >= maxSpawnBudgetSeconds {
		return maxSpawnBudgetSeconds
	}
	return int64(math.Floor(budget))
}

// resolvePaneBudget resolves the spawn budget for the pane of run runID:
// FrontierSeconds for a Research run (persona ""), DefaultSeconds when the
// pane resolved no persona, else spawnBudgetFor(persona). When that cannot
// resolve the persona's tier (the tier ladder is unreadable, or does not carry
// the persona), the pane still gets the value spawnBudgetFor returns (the
// persona override, else default_seconds) and a note is journaled on the
// scheduler's own run; a failed note write becomes a report.Errors line. It
// never errors and never blocks the spawn.
func (s *Scheduler) resolvePaneBudget(runID, workflow, persona string, report *TickReport) paneBudget {
	if workflow == events.WorkflowResearch {
		return paneBudget{Persona: "", Seconds: wholeBudgetSeconds(s.Config.SpawnBudget.FrontierSeconds)}
	}
	if persona == "" {
		return paneBudget{Persona: "", Seconds: wholeBudgetSeconds(s.Config.SpawnBudget.DefaultSeconds)}
	}
	budget, tier, err := s.spawnBudgetFor(persona)
	pb := paneBudget{Persona: persona, Seconds: wholeBudgetSeconds(budget), Tier: tier}
	if err != nil {
		_, recErr := s.Store.Record(config.SchedulerRunID, events.Note, map[string]any{
			"message": fmt.Sprintf(
				"spawn budget for %s: could not resolve the tier or frontier status of persona %q (%v); using %ds",
				runID, persona, err, pb.Seconds),
			"run": runID,
		}, events.ActorScheduler)
		if recErr != nil {
			report.Errors = append(report.Errors,
				fmt.Sprintf("%s: could not journal the spawn budget note: %v", runID, recErr))
		}
	}
	return pb
}

// spawnExePath resolves the path of the running executable — the seam
// WorkerArgv's default wrapper goes through when [worker] wrapper is
// unset, so a test substitutes a scratch value instead of depending on the
// path of whatever binary happens to be running the suite. Mirrors
// internal/reload's own exePath seam (reload.go:101), which exists for the
// identical reason one package over.
var spawnExePath = os.Executable

// spawnPane launches one worker pane for bead beadID and returns its id and
// the tab the placer put it in.
//
// When the layout types its launch line into a shell
// (Layout().TypesLaunchIntoShell), the launch line is vetted BEFORE placement
// (multiplexer.LaunchSafe: no control character, and an absolute cwd): a
// refused launch creates no workspace, tab or pane. A backend that execs argv
// directly gets no check. The gate is that capability, not Grouped: the two
// coincide on herdr today, but nothing ties them together.
//
// closeOnExit is fixed true here rather than threaded in from a caller: it
// ties this pane's life to its wrapper's, so a later phase can reap it by
// signalling that wrapper — which works with zero clients attached, where
// `close-pane` exits 0 and does nothing. That is only safe once the
// wrapper is told to LINGER past its own agent, so the pane stays on
// screen for the dead-worker machinery to see. Asking for one without the
// other breaks the fleet in one direction or the other, so the flag is not
// spelled twice: this local decides both what WorkerArgv puts on argv
// (--linger) and what the pane itself is spawned with.
//
// workflow is the workflow the pane runs — the candidate's on a fresh spawn,
// the run's recorded one on a revive — and picks the agent argv (see
// WorkerArgv).
//
// pm carries the resolved Pi model and effort. The harness's {provider} is
// the route's launch provider: anthropic for an agy fallback pane, whose
// journaled provider stays google-ai-ultra.
//
// budgetSeconds is the pane's resolved spawn budget (resolvePaneBudget), in
// whole seconds; it goes on the wrapper's argv as worker.FlagSpawnBudget, and 0 means
// no flag.
//
// run is the RunState a revive already has; nil (the fresh-spawn path,
// where no RunState exists until after the claim) synthesizes a minimal
// one.
//
// The returned error is EITHER a "scheduler error" (errs-family, see
// errs.ErrScheduler) from the spawn path — the [worker] command check, the
// pre-placement LaunchSafe refusal, the placer, or the multiplexer — OR a
// plain error from WorkerArgv's own argv substitution — see WorkerArgv's
// doc comment for why that one is deliberately NOT errs-wrapped, and why
// callers must not treat the two the same way.
func (s *Scheduler) spawnPane(
	beadID, title, worktree string, p *placer, run *model.RunState, spawnToken, workflow string, pm paneModel,
	budgetSeconds int64, report *TickReport,
) (string, multiplexer.TabID, error) {
	return s.spawnPaneWith(beadID, title, worktree, p, run, spawnToken, workflow, pm, budgetSeconds, nil, report)
}

// spawnPaneWith is spawnPane for a pane that also carries a hub lease's Vault
// access (vault; nil for none): the wrapper's argv names the token file and
// the wrapper exports it to its agent only.
func (s *Scheduler) spawnPaneWith(
	beadID, title, worktree string, p *placer, run *model.RunState, spawnToken, workflow string, pm paneModel,
	budgetSeconds int64, vault *paneVault, report *TickReport,
) (string, multiplexer.TabID, error) {
	return s.spawnPaneWithAcceptance(beadID, title, worktree, p, run, spawnToken, workflow, pm, budgetSeconds, vault, "", report)
}

func (s *Scheduler) spawnPaneWithAcceptance(
	beadID, title, worktree string, p *placer, run *model.RunState, spawnToken, workflow string, pm paneModel,
	budgetSeconds int64, vault *paneVault, acceptanceHeadSHA string, report *TickReport,
) (string, multiplexer.TabID, error) {
	const closeOnExit = true
	// A run's recorded target branch (an epic drain child's epic/<id>) goes on
	// the wrapper's argv at spawn and on every revive.
	targetBranch, gate, externalRef := "", "", ""
	var baseRef string
	if run != nil {
		targetBranch, gate, externalRef, baseRef = run.TargetBranch, run.TerminalGate, run.ExternalRef, run.BaseRef
	}
	route := launchRoute{
		provider: pm.launchProvider(), persona: pm.Persona, externalRef: externalRef, vault: vault, harness: pm.Harness,
	}
	if workflow == events.WorkflowAcceptance {
		route.workflow = events.WorkflowAcceptance
		route.acceptanceOutput = acceptanceReportPath(s.Config, beadID)
		if acceptanceHeadSHA != "" {
			route.acceptanceHeadSHA = acceptanceHeadSHA
		} else {
			route.acceptanceHeadSHA = s.resolveAcceptanceHeadSHA(worktree, baseRef)
		}
	}
	argv, err := s.workerArgvWith(
		beadID, title, worktree, spawnToken, closeOnExit, workflow, pm.Model, pm.Effort, budgetSeconds, targetBranch, gate,
		route)
	if err != nil {
		return "", "", err
	}
	subject := run
	if subject == nil {
		subject = &model.RunState{RunID: beadID, BeadID: beadID, Title: title}
	}
	paneName := naming.RenderPaneTitle(*subject, s.markers(), s.Config.Zellij.TitleMaxLength)
	cwd := worktree
	if cwd == "" {
		cwd = s.Config.RepoRoot
	}
	if s.Mux.Layout().TypesLaunchIntoShell {
		if err := multiplexer.LaunchSafe(argv, cwd); err != nil {
			return "", "", err
		}
	}
	tabID, err := p.place(report)
	if err != nil {
		return "", "", err
	}
	paneID, err := s.Mux.NewPane(tabID, paneName, argv, cwd, closeOnExit)
	if err != nil {
		p.failed(tabID)
		return "", "", err
	}
	p.placed(tabID)
	return paneID, tabID, nil
}

// WorkerArgv is the full argv of a worker pane: wrapper, then the
// harness's agent.
//
// spawnToken carries this wrapper's identity into the events it writes,
// which is the only channel there is: the scheduler launches the wrapper
// through zellij and never learns its pid — it learns it back, from the
// journal, once the wrapper reports it.
//
// linger is the argv half of spawnPane's close_on_exit: a pane whose life
// is tied to its wrapper needs that wrapper to outlive its own agent, or
// the pane vanishes the moment the agent exits and every crash reads as a
// clean completion. spawnPane decides both from one local and passes it
// here, which is what makes the pairing constructive rather than a comment
// in two files. Every caller outside spawnPane gets false, matching
// worker.Run's own default: a wrapper that is not a pane must return when
// its child does.
//
// workflow picks the agent: events.WorkflowResearch runs [worker]
// research_command with {grants} expanded from config.ResearchGrantsSentence;
// anything else ("" or events.WorkflowBuild) runs [worker] command with
// config.GrantsSentence, the argv a build pane always got, byte for byte.
//
// model is the resolved pane model, substituted for {model} in whichever
// command the workflow runs ([worker] command or research_command).
//
// effort is the resolved pane effort (buildPaneModel), substituted for
// {effort} the same way.
//
// The reserve-extra flag is appended only when this fleet actually asked
// for extra headroom (s.ReserveExtra). A fleet that did not gets the argv
// it got before this option existed, character for character.
//
// THE ONE ERROR THAT DOES NOT MATCH errs.ErrScheduler, DELIBERATELY: an
// unknown {name} in [worker] command is a template bug, not a scheduler
// refusal, and it propagates all the way out of the tick. argvTemplate's
// returned error is a plain error rather than an errs.Error: spawnPane,
// start and revive all gate their own catches on
// errors.Is(err, errs.ErrScheduler), so this one specific failure keeps
// propagating through them, while a zellij or [worker] command failure
// (both errs-family) is still caught and reported. Propagating is not leaving the claim behind:
// start releases the fresh run before it returns the error. [worker]
// command itself IS one of those —
// RequireWorkerCommand only ever returns a KindConfig error, which matches
// errs.ErrScheduler — so it is the substitution step alone, not the whole
// function, that is plain. The empty-model and empty-effort
// guards in workerSubstitutions ({model} used on the command but
// model == "", or {effort} used there but effort == "") are errs-family (KindConfig) ON
// PURPOSE — each is a missing configuration/binding, not an unknown
// placeholder, so start/revive catch and report it like any other config
// refusal; only the unknown/unbalanced-placeholder errors of argvTemplate
// stay plain.
//
// WorkerArgv never carries worker.FlagSpawnBudget: it is workerArgv with a
// zero budget. spawnPane passes the pane's resolved budget to workerArgv.
func (s *Scheduler) WorkerArgv(
	beadID, title, worktree, spawnToken string, linger bool, workflow, model, effort string,
) ([]string, error) {
	return s.workerArgv(beadID, title, worktree, spawnToken, linger, workflow, model, effort, 0)
}

// workerArgv is WorkerArgv's body. budgetSeconds, when > 0, adds
// "--"+worker.FlagSpawnBudget N after --reserve-extra; 0 adds nothing.
func (s *Scheduler) workerArgv(
	beadID, title, worktree, spawnToken string, linger bool, workflow, model, effort string, budgetSeconds int64,
) ([]string, error) {
	return s.workerArgvTo(beadID, title, worktree, spawnToken, linger, workflow, model, effort, budgetSeconds, "")
}

// workerArgvTo is workerArgv for a pane whose pull request targets
// targetBranch: non-empty adds "--"+worker.FlagTargetBranch targetBranch and
// renders {base_branch} as it; "" adds nothing and renders {base_branch} as
// [worktree] base_ref's branch.
func (s *Scheduler) workerArgvTo(
	beadID, title, worktree, spawnToken string, linger bool, workflow, model, effort string, budgetSeconds int64,
	targetBranch string,
) ([]string, error) {
	return s.workerArgvFor(beadID, title, worktree, spawnToken, linger, workflow, model, effort, budgetSeconds, targetBranch, "")
}

// workerArgvFor is workerArgvTo for a run claimed under terminal gate gate
// ("" when its claim recorded none): {grants} is the gate's sentence.
func (s *Scheduler) workerArgvFor(
	beadID, title, worktree, spawnToken string, linger bool, workflow, model, effort string, budgetSeconds int64,
	targetBranch, gate string,
) ([]string, error) {
	return s.workerArgvWith(beadID, title, worktree, spawnToken, linger, workflow, model, effort, budgetSeconds, targetBranch, gate, launchRoute{})
}

// launchRoute is the route and persona a pane was resolved to, which a
// harness may template ({provider}, {persona}), and the run's external tracker
// reference ({external_ref}, --external-ref) and, for a hub lease, its Vault
// access; the zero value is none of them.
type launchRoute struct {
	// harness is the listed harness the pane launches on ("" for [worker]
	// harness): its profile command and adapter build the agent argv.
	harness                                       string
	provider, persona, externalRef                string
	workflow, acceptanceHeadSHA, acceptanceOutput string
	vault                                         *paneVault
}

// workerArgvWith is workerArgvFor for a pane resolved to route: the agent argv
// is the [worker] harness adapter's launch of the command template.
func (s *Scheduler) workerArgvWith(
	beadID, title, worktree, spawnToken string, linger bool, workflow, model, effort string, budgetSeconds int64,
	targetBranch, gate string, route launchRoute,
) ([]string, error) {
	harnessName := route.harness
	if harnessName == "" {
		harnessName = s.Config.Worker.Harness
	}
	command, grants, err := s.agentCommand(workflow, gate, harnessName)
	if err != nil {
		return nil, err
	}
	substitutions, err := s.workerSubstitutions(command[1:], beadID, title, worktree, grants, workflow, model, effort)
	if err != nil {
		return nil, err
	}
	substitutions["base_branch"] = targetBranch
	if targetBranch == "" {
		substitutions["base_branch"] = refresh.BranchOf(s.Config.Worktree.BaseRef)
	}
	substitutions["external_ref"] = route.externalRef
	adapter, err := harness.For(harnessName)
	if err != nil {
		return nil, errs.Configf("[worker] harness: %v", err)
	}
	lc := harness.LaunchContext{
		Fields: substitutions, Provider: route.provider, Persona: route.persona, ExternalRef: route.externalRef,
		Roots: s.assetRoots(),
	}
	lc.Model, lc.Effort = model, effort
	// The adapter's extra environment (the provider's enterprise variables)
	// is exported by `shachar worker` itself, not carried on this argv.
	agent, _, err := adapter.BuildLaunch(command, lc)
	if err != nil {
		return nil, err
	}
	return s.wrapAgentArgv(agent, beadID, spawnToken, linger, budgetSeconds, targetBranch, route)
}

func (s *Scheduler) wrapAgentArgv(
	agent []string, beadID, spawnToken string, linger bool, budgetSeconds int64, targetBranch string,
	route launchRoute,
) ([]string, error) {
	wrapper := s.Config.Worker.Wrapper
	if len(wrapper) == 0 {
		exe, err := spawnExePath()
		if err != nil {
			return nil, err
		}
		wrapper = []string{exe}
	}

	// --repo and --state-dir are GLOBAL options: they belong before the
	// subcommand. Behind it, the CLI rejects the whole line and the pane
	// dies on its first instruction. --run/--spawn/[--linger]/
	// [--reserve-extra N]/[--spawn-budget N]/[--target-branch B]/[--external-ref R]/[--vault-token-file F [--vault-addr A] [--vault-namespace N]] belong to the `worker`
	// subcommand itself; -- then the agent's own line, which the subcommand
	// takes as a remainder.
	argv := make([]string, 0, len(wrapper)+12+len(agent))
	argv = append(argv, wrapper...)
	argv = append(argv,
		"--repo", s.Config.RepoRoot,
		"--state-dir", s.Config.StateDir,
		"worker",
		"--run", beadID,
		"--spawn", spawnToken,
	)
	if linger {
		argv = append(argv, "--linger")
	}
	// The selected harness rides on argv only when [worker] harnesses lists
	// more than one: a single-harness fleet's wrapper defaults to it, and its
	// argv stays byte-identical.
	if route.harness != "" && len(s.Config.Worker.HarnessList()) > 1 {
		argv = append(argv, "--"+worker.FlagHarness, route.harness)
	}
	if s.ReserveExtra > 0 {
		argv = append(argv, "--reserve-extra", strconv.Itoa(s.ReserveExtra))
	}
	if budgetSeconds > 0 {
		argv = append(argv, "--"+worker.FlagSpawnBudget, strconv.FormatInt(budgetSeconds, 10))
	}
	if targetBranch != "" {
		argv = append(argv, "--"+worker.FlagTargetBranch, targetBranch)
	}
	if route.externalRef != "" {
		argv = append(argv, "--"+worker.FlagExternalRef, route.externalRef)
	}
	if route.workflow != "" {
		argv = append(argv, "--"+worker.FlagWorkflow, route.workflow)
	}
	if route.acceptanceHeadSHA != "" {
		argv = append(argv, "--"+worker.FlagAcceptanceHeadSHA, route.acceptanceHeadSHA)
	}
	if route.acceptanceOutput != "" {
		argv = append(argv, "--"+worker.FlagAcceptanceOutput, route.acceptanceOutput)
	}
	if route.vault != nil {
		// The token file's path only: the token never rides on argv.
		argv = append(argv, "--"+worker.FlagVaultTokenFile, route.vault.tokenFile)
		if route.vault.addr != "" {
			argv = append(argv, "--"+worker.FlagVaultAddr, route.vault.addr)
		}
		if route.vault.namespace != "" {
			argv = append(argv, "--"+worker.FlagVaultNamespace, route.vault.namespace)
		}
	}
	argv = append(argv, "--")
	argv = append(argv, agent...)
	return argv, nil
}

// workerSubstitutions is the placeholder map WorkerArgv renders command
// with, {model} and {effort} included for Build and Research alike; either
// one used by command while its value is empty is the KindConfig refusal
// described on WorkerArgv, naming the command key.
func (s *Scheduler) workerSubstitutions(
	command []string, beadID, title, worktree, grants, workflow, model, effort string,
) (map[string]string, error) {
	substitutions := map[string]string{
		"bead":     beadID,
		"title":    title,
		"worktree": worktree,
		"run_dir":  s.Config.RunDir(beadID),
		"journal":  s.Store.JournalPath(beadID),
		"repo":     s.Config.RepoRoot,
		"grants":   grants,
	}
	commandKey := s.paneRoleFor(workflow).commandKey
	for _, p := range [...]struct{ name, value string }{
		{modelPlaceholder, model},
		{effortPlaceholder, effort},
	} {
		if p.value == "" && usesPlaceholder(command, p.name) {
			return nil, errs.Configf("%s uses {%s}, but no pane %s was resolved for %s", commandKey, p.name, p.name, beadID)
		}
		substitutions[p.name] = p.value
	}
	return substitutions, nil
}

// agentCommand is the agent argv template and the {grants} sentence for a
// pane running workflow. Both Require* errors are errs-family (KindConfig).
//
// gate is the run's recorded terminal gate, which picks the Build {grants}
// sentence (see grantsFor); a Research run has no gate.
//
// harnessName is the listed harness the pane launches on: its
// [worker.profiles.<name>] argv (the first harness's falls back to the
// top-level keys, see config.Config.RequireWorkerCommandFor).
func (s *Scheduler) agentCommand(workflow, gate, harnessName string) ([]string, string, error) {
	if workflow == events.WorkflowResearch {
		command, err := s.Config.RequireResearchCommandFor(harnessName)
		return command, config.ResearchGrantsSentence, err
	}
	if workflow == events.WorkflowAcceptance {
		command, err := s.Config.RequireAcceptanceCommandFor(harnessName)
		return command, config.AcceptanceGrantsSentence, err
	}
	command, err := s.Config.RequireWorkerCommandFor(harnessName)
	if err != nil {
		return command, "", err
	}
	grants, err := s.grantsFor(gate)
	return command, grants, err
}

// scanArgvTemplate walks tmpl with the [worker] command grammar: "{{" and
// "}}" are literal braces, "{name}" is a placeholder. It is harness.ScanTemplate,
// the single copy of the grammar, shared with usesPlaceholder.
func scanArgvTemplate(tmpl string, literal func(string) (int, error), placeholder func(name string) error) error {
	return harness.ScanTemplate(tmpl, literal, placeholder)
}
