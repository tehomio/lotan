package cli

import (
	"io"

	"github.com/tehomio/lotan/internal/config"
)

type commandHandler func([]string) int

// commandHandlers binds command names to their family handlers. Keeping the
// registry declarative makes adding a command independent of run's parse and
// error handling.
func commandHandlers(opts options, stdout, stderr io.Writer) map[string]commandHandler {
	standard := func(handler func([]string, options, io.Writer, io.Writer) int) commandHandler {
		return func(argv []string) int { return handler(argv, opts, stdout, stderr) }
	}
	conduct := func(handler func([]string, options, string, io.Writer, io.Writer) int) commandHandler {
		return func(argv []string) int { return handler(argv, opts, opts.session, stdout, stderr) }
	}
	return map[string]commandHandler{
		configSubcommand: standard(runConfigSubcommand), workerSubcommand: standard(runWorkerSubcommand),
		tickSubcommand: conduct(dispatchTickSubcommand), loopSubcommand: conduct(dispatchLoopSubcommand),
		serveSubcommand: conduct(dispatchServeSubcommand), attachSubcommand: conduct(dispatchAttachSubcommand),
		compactSubcommand: func(argv []string) int { return dispatchCompactSubcommand(argv, opts.session, opts, stdout, stderr) },
		reportSubcommand:  standard(runReportSubcommand), prSubcommand: standard(runPRSubcommand),
		doneSubcommand: standard(runDoneSubcommand), blockedSubcommand: standard(runBlockedSubcommand),
		refreshHoldSubcommand: standard(runRefreshHoldSubcommand),
		exhaustedSubcommand:   standard(runExhaustedSubcommand), statusSubcommand: standard(runStatusSubcommand),
		questionsSubcommand: standard(runQuestionsSubcommand), askSubcommand: standard(runAskSubcommand),
		answerSubcommand: standard(runAnswerSubcommand), adoptSubcommand: standard(runAdoptSubcommand),
		briefSubcommand: standard(runBriefSubcommand), releaseSubcommand: standard(runReleaseSubcommand),
		archiveSubcommand: standard(runArchiveSubcommand), moleculeSubcommand: standard(runMoleculeSubcommand),
		// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
		focusSubcommand: focusAlias(opts, stderr, standard(runFocusSubcommand)), drainSubcommand: standard(runDrainSubcommand),
		pauseSubcommand:      standard(runPauseSubcommand),
		verifySubcommand:     standard(runVerifySubcommand),
		doctorSubcommand:     standard(runDoctorSubcommand),
		updateSubcommand:     standard(runUpdateSubcommand),
		initSubcommand:       standard(runInitSubcommand),
		trackerSubcommand:    standard(runTrackerSubcommand),
		adherenceSubcommand:  standard(runAdherenceSubcommand),
		baselineSubcommand:   standard(runBaselineSubcommand),
		devopsSubcommand:     standard(runDevOpsSubcommand),
		worktreesSubcommand:  standard(runWorktreesSubcommand),
		diskSubcommand:       standard(runDiskSubcommand),
		activateSubcommand:   standard(runActivateSubcommand),
		skillSubcommand:      standard(runSkillSubcommand),
		personaSubcommand:    standard(runPersonaSubcommand),
		contextSubcommand:    standard(runContextSubcommand),
		standardsSubcommand:  standard(runStandardsSubcommand),
		supervisorSubcommand: standard(runSupervisorSubcommand),
		vaultSubcommand:      standard(runVaultSubcommand),
		securitySubcommand:   standard(runSecuritySubcommand),
		benchSubcommand:      standard(runBenchSubcommand),
		specSubcommand:       standard(runSpecSubcommand),
		importSubcommand:     standard(runImportSubcommand),
		fallbackSubcommand:   standard(runFallbackSubcommand),
		tiersSubcommand:      standard(runTiersSubcommand),
		subagentSubcommand:   standard(runSubagentSubcommand),
		repoSubcommand:       standard(runRepoSubcommand),
		serviceSubcommand:    standard(runServiceSubcommand),
		upSubcommand:         standard(runUpSubcommand),
		downSubcommand:       standard(runDownSubcommand),
		defectSubcommand:     standard(runDefectSubcommand),
		rollbackSubcommand:   standard(runRollbackSubcommand),
		watcherSubcommand:    standard(runWatcherSubcommand),
	}
}

// focusAlias runs the focus handler h and, in drains mode, follows it with the
// deprecation notice: focus is an alias of the drain family until contract. A
// usage error prints no notice (the operator never reached the command), and
// neither does a config that does not load.
//
// TRANSITIONAL — removed by follow-up to shachar-epic-only-drains
func focusAlias(opts options, stderr io.Writer, h commandHandler) commandHandler {
	return func(argv []string) int {
		code := h(argv)
		if code == exitUsage {
			return code
		}
		cfg, err := buildConfig(opts)
		if err != nil || !cfg.DrainsMode() {
			return code
		}
		scrubbedPrintf(stderr, "%s: focus is deprecated; use %s drain (add|remove|list|status|allow)\n", config.Program, config.Program)
		return code
	}
}

// offlineCommands are the command families that install no telemetry: the
// ones that read files only.
var offlineCommands = map[string]bool{
	skillSubcommand: true, personaSubcommand: true, contextSubcommand: true, standardsSubcommand: true,
	benchSubcommand: true, specSubcommand: true, tiersSubcommand: true, doctorSubcommand: true, subagentSubcommand: true,
}
