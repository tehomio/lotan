// Fail-closed guard for QA probes: when $LOTAN_QA_PROBE is set (exported by
// .lotan/scripts/qa_probe.py), mutating lotan subcommands refuse before
// installing telemetry, reading config, or opening any state directory.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import "os"

// envQAProbe is exported by .lotan/scripts/qa_probe.py to mark a process tree
// as an adversarial QA probe.
const envQAProbe = "LOTAN_QA_PROBE"

// probeRefusedCommands lists the mutating subcommands that refuse fail-closed
// whenever $LOTAN_QA_PROBE is set. Read-only inspection and offline commands
// (status, config, verify, questions, skill, etc.) stay available against the
// probe's scratch state directory.
var probeRefusedCommands = map[string]bool{
	releaseSubcommand:     true,
	blockedSubcommand:     true,
	askSubcommand:         true,
	drainSubcommand:       true,
	updateSubcommand:      true,
	doneSubcommand:        true,
	exhaustedSubcommand:   true,
	archiveSubcommand:     true,
	briefSubcommand:       true,
	adoptSubcommand:       true,
	answerSubcommand:      true,
	focusSubcommand:       true,
	pauseSubcommand:       true,
	refreshHoldSubcommand: true,
	reportSubcommand:      true,
	prSubcommand:          true,
	moleculeSubcommand:    true,
	rollbackSubcommand:    true,
	upSubcommand:          true,
	downSubcommand:        true,
	serviceSubcommand:     true,
	tickSubcommand:        true,
	loopSubcommand:        true,
	serveSubcommand:       true,
	attachSubcommand:      true,
	compactSubcommand:     true,
	workerSubcommand:      true,
	worktreesSubcommand:   true,
	diskSubcommand:        true,
	fallbackSubcommand:    true,
	baselineSubcommand:    true,
	initSubcommand:        true,
	activateSubcommand:    true,
	importSubcommand:      true,
	repoSubcommand:        true,
	supervisorSubcommand:  true,
	trackerSubcommand:     true,
	defectSubcommand:      true,
	devopsSubcommand:      true,
}

func probeGuardRefuses(command string) bool {
	if _, ok := os.LookupEnv(envQAProbe); !ok {
		return false
	}
	return probeRefusedCommands[command]
}
