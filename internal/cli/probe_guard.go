// Fail-closed guard for QA probes: when $LOTAN_QA_PROBE is set (exported by
// .lotan/scripts/qa_probe.py), mutating lotan subcommands refuse before
// installing telemetry, reading config, or opening any state directory.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment.

package cli

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/pflag"
)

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
	subagentSubcommand:    true,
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
}

// probeGuardRefuses reports whether command, invoked with argv (the arguments
// after the command name), must refuse under $LOTAN_QA_PROBE. Most commands
// are refused whole; devops and a few supervisor verbs are refused only for
// the subcommands that mutate state, so the CLI seam stays probe-able.
func probeGuardRefuses(command string, argv []string) bool {
	if _, ok := os.LookupEnv(envQAProbe); !ok {
		return false
	}
	switch command {
	case devopsSubcommand:
		return probeDevOpsMutates(argv)
	case supervisorSubcommand:
		return !probeSupervisorReadOnly(argv)
	case securitySubcommand:
		return probeSecurityMutates(argv)
	case skillSubcommand:
		return probeSkillMutates(argv)
	}
	return probeRefusedCommands[command]
}

// probeDevOpsMutates reports whether `lotan devops <argv>` writes outside the
// process: `record` with --store (local devops.sqlite) or --push (hub ingest),
// and `status`/`report` with --refresh (polls gh into devops.sqlite). A bool
// flag counts in every spelling (-f, --f, --f=true) except an explicit false.
// check, --help, a malformed invocation and the other verbs read only, so they
// run under a probe. A mutating flag anywhere in argv refuses the command.
func probeDevOpsMutates(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	var flags []string
	switch argv[0] {
	case devopsRecordVerb:
		flags = []string{"store", "push"}
	case devopsStatusVerb, devopsReportVerb:
		flags = []string{"refresh"}
	default:
		return false
	}
	for _, a := range argv[1:] {
		// Every token is scanned, "--" included: it can be the value of a
		// string flag (`--workflow -- --store`), so a later mutating flag is
		// never treated as a positional. Fail closed.
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, value, hasValue := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !slices.Contains(flags, name) {
			continue
		}
		if on, err := strconv.ParseBool(value); !hasValue || err != nil || on {
			return true
		}
	}
	return false
}

// probeSecurityMutates reports whether `lotan security <argv>` may write
// outside the process, as an allowlist. The bare family, --help and the
// status/list/show verbs read only. audit and rotate parse with the verbs' own
// flag sets (pflag semantics: value flags consume their next token, "--" ends
// flags, --list goes through strconv.ParseBool) and run only as --list; a parse
// error refuses (fail closed). record and every other verb are refused.
func probeSecurityMutates(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	var f *securityFlags
	var list func() bool
	switch argv[0] {
	case "-h", "--help", "status", "list", "show":
		return false
	case "audit":
		var target *bool
		f, target = newSecurityAuditFlags(options{})
		list = func() bool { return *target }
	case "rotate":
		var args *securityRotateArgs
		f, args = newSecurityRotateFlags(options{})
		list = func() bool { return args.list }
	default:
		return true
	}
	if err := f.fs.Parse(argv[1:]); err != nil {
		return !errors.Is(err, pflag.ErrHelp)
	}
	return !list()
}

// probeSupervisorReadOnly reports whether `lotan supervisor <argv>` is one of
// the read-only inspection verbs a probe may run: plugins, the devops summary
// and the security settings view (a read-only builtin plugin). Every other
// supervisor verb stays refused.
func probeSupervisorReadOnly(argv []string) bool {
	if len(argv) == 0 {
		return false
	}
	switch argv[0] {
	case supervisorPluginsVerb, devopsSubcommand, securitySubcommand:
		return true
	}
	return false
}

// probeSkillMutates reports whether `lotan skill <argv>` writes tracker state:
// `skill eval budget` with `--set` mutates the epic's metadata and ledger, so
// it is refused under $LOTAN_QA_PROBE while read-only `skill eval budget` and
// the offline skill commands stay available.
func probeSkillMutates(argv []string) bool {
	if len(argv) < 2 || argv[0] != skillEvalAction || argv[1] != evalBudgetAction {
		return false
	}
	for _, a := range argv[2:] {
		if !strings.HasPrefix(a, "-") {
			continue
		}
		name, _, _ := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if name == "set" {
			return true
		}
	}
	return false
}
