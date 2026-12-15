package cli

// main.go owns this package's doc comment.

import (
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/homemigration"
)

// migrateHomeSubcommand moves the legacy ~/.shachar home and its XDG config
// and state trees to their lotan names (internal/homemigration). Expand-only:
// it goes away with the legacy ~/.shachar fallback.
const migrateHomeSubcommand = "migrate-home"

// exitMigrateRefused is migrate-home's status when --apply or --rollback
// refused or failed: a running loop or hub, an existing destination, an
// unsafe path, nothing to do, or an interrupted transaction.
const exitMigrateRefused = 1

func migrateHomeUsage(w io.Writer) {
	scrubbedPrintf(w, "usage: %s migrate-home [--apply | --rollback] [--json]\n\n", config.Program)
	scrubbedPrintf(w, "Move ~/.shachar to ~/.lotan and $XDG_CONFIG_HOME/shachar, $XDG_STATE_HOME/shachar to\n"+
		"their lotan names in one journaled transaction. Without a flag it only previews\n"+
		"(read-only). Stop every loop and hub server first: --apply refuses while one runs.\n"+
		"--json prints the %s document.\n", homemigration.Schema)
}

// runMigrateHomeSubcommand is `migrate-home [--apply|--rollback] [--json]`:
// a read-only preview by default, the transaction with --apply, its undo with
// --rollback. It installs no telemetry (offlineCommands): the trees it moves
// include the telemetry state directory.
func runMigrateHomeSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var apply, rollback, asJSON bool
	fs := newSubcommandFlags(migrateHomeSubcommand)
	fs.BoolVar(&apply, "apply", false, "run the migration")
	fs.BoolVar(&rollback, "rollback", false, "roll a completed or interrupted migration back")
	fs.BoolVar(&asJSON, "json", false, "print the "+homemigration.Schema+" JSON document")
	if code, ok := parseNoPositional(fs, argv, migrateHomeUsage, stdout, stderr); !ok {
		return code
	}
	if apply && rollback {
		scrubbedPrintf(stderr, "%s: migrate-home: --apply and --rollback are mutually exclusive\n", config.Program)
		migrateHomeUsage(stderr)
		return exitUsage
	}
	asJSON = asJSON || opts.json
	o, err := homemigration.DefaultOptions(os.Getenv)
	if err != nil {
		scrubbedPrintf(stderr, "%s: migrate-home: %v\n", config.Program, err)
		return exitError
	}
	switch {
	case apply:
		res, err := homemigration.Apply(o)
		return migrateHomeEmitResult(res, err, asJSON, stdout, stderr)
	case rollback:
		res, err := homemigration.Rollback(o)
		return migrateHomeEmitResult(res, err, asJSON, stdout, stderr)
	}
	plan, err := homemigration.Preview(o)
	if err != nil {
		scrubbedPrintf(stderr, "%s: migrate-home: %v\n", config.Program, err)
		return exitError
	}
	emitTo(stdout, stderr, plan, migrateHomePlanText(plan), asJSON)
	return exitOK
}

func migrateHomeEmitResult(res homemigration.Result, err error, asJSON bool, stdout, stderr io.Writer) int {
	if err != nil {
		scrubbedPrintf(stderr, "%s: migrate-home: %v\n", config.Program, err)
		return exitMigrateRefused
	}
	for _, w := range res.Warnings {
		scrubbedPrintf(stderr, "%s: migrate-home: warning: %s\n", config.Program, w)
	}
	var text strings.Builder
	fmt.Fprintf(&text, "migrate-home %s: transaction %s %s\n", res.Action, res.Transaction, res.Phase)
	for _, t := range res.Trees {
		fmt.Fprintf(&text, "  %s: %s -> %s", t.Name, t.Source, t.Destination)
		if t.Backup != "" {
			fmt.Fprintf(&text, " (original kept at %s)", t.Backup)
		}
		if t.Parked != "" {
			fmt.Fprintf(&text, " (new tree parked at %s)", t.Parked)
		}
		text.WriteString("\n")
	}
	emitTo(stdout, stderr, res, text.String(), asJSON)
	return exitOK
}

func migrateHomePlanText(plan homemigration.Plan) string {
	var b strings.Builder
	b.WriteString("migrate-home preview (nothing was changed)\n")
	for _, t := range plan.Trees {
		if !t.Present {
			fmt.Fprintf(&b, "  %s: %s absent, skipped\n", t.Name, t.Source)
			continue
		}
		fmt.Fprintf(&b, "  %s: %s -> %s (%d files, %d directories, %d bytes)\n", t.Name, t.Source, t.Destination, t.Files, t.Dirs, t.Bytes)
	}
	fmt.Fprintf(&b, "journal: %s\n", plan.Journal)
	if plan.Pending != "" {
		fmt.Fprintf(&b, "an unfinished migration is at phase %s: --apply resumes it, --rollback undoes it\n", plan.Pending)
	}
	for _, w := range plan.Warnings {
		fmt.Fprintf(&b, "warning: %s\n", w)
	}
	for _, x := range plan.Blockers {
		fmt.Fprintf(&b, "blocked: %s\n", x)
	}
	if len(plan.Blockers) == 0 {
		fmt.Fprintf(&b, "run `%s migrate-home --apply` to migrate\n", config.Program)
	}
	return b.String()
}
