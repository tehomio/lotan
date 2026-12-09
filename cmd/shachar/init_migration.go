package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/statemigration"
	"github.com/tehomio/lotan/internal/term"
)

const (
	initMigrateUsage  = "preview, then (after a typed confirmation) move this worktree's legacy .scheduler state into the home layout; interactive only"
	initRollbackUsage = "preview, then (after a typed confirmation) roll back this repository's state migration; interactive only"
	initSeedUsage     = "add the [telemetry] source table read from stdin (at most 8 KiB of TOML) to the home-local config; non-interactive"
)

// initSubmodes are init's exclusive workflows. Each returns before any payload, record, Vault or
// telemetry step of a normal init.
type initSubmodes struct {
	migrate, rollback, seed bool
}

func (s initSubmodes) count() int {
	n := 0
	for _, on := range []bool{s.migrate, s.rollback, s.seed} {
		if on {
			n++
		}
	}
	return n
}

func (s initSubmodes) flag() string {
	switch {
	case s.migrate:
		return "--migrate-state"
	case s.rollback:
		return "--rollback-state"
	}
	return "--seed-local-telemetry"
}

// runInitSubmode runs the selected submode; handled is false when none was selected.
func runInitSubmode(modes initSubmodes, user, yes bool, opts options, stdout, stderr io.Writer) (code int, handled bool) {
	if modes.count() == 0 {
		return 0, false
	}
	usage := func(format string, a ...any) (int, bool) {
		// Diagnostics are best-effort; the operation outcome is reported separately.
		_, _ = fmt.Fprintf(stderr, "%s: %s: %s; nothing changed\n", config.Program, initSubcommand, fmt.Sprintf(format, a...))
		return exitUsage, true
	}
	if modes.count() > 1 {
		return usage("--migrate-state, --rollback-state and --seed-local-telemetry are mutually exclusive")
	}
	flag := modes.flag()
	for _, refused := range []struct {
		set  bool
		name string
	}{
		{yes, "--yes"}, {user, "--user"}, {opts.json, "--json"}, {opts.config != "", "--config"}, {opts.stateDir != "", "--state-dir"},
	} {
		if refused.set {
			return usage("%s does not accept %s", flag, refused.name)
		}
	}
	fail := func(err error) (int, bool) {
		// Diagnostics are best-effort; the operation outcome is reported separately.
		_, _ = fmt.Fprintf(stderr, "%s: %s: %s\n", config.Program, initSubcommand, term.ScrubTerminalText(err.Error()))
		return exitError, true
	}
	root, err := discoverRepo(opts.repo)
	if err != nil {
		return fail(err)
	}
	layout, err := config.ResolveLayout(root)
	if err != nil {
		return fail(err)
	}
	if modes.seed {
		return runInitSeed(layout, stdout, stderr, usage, fail)
	}
	mode := statemigration.Migrate
	if modes.rollback {
		mode = statemigration.Rollback
	}
	if !initStdinIsTerminal() {
		return usage("%s needs an attended terminal on stdin (it shows a plan and asks for a typed confirmation)", flag)
	}
	plan, err := statemigration.Plan(layout, mode)
	if err != nil {
		return fail(err)
	}
	confirmed, done, err := confirmMigration(plan, mode, stdout, stderr)
	if err != nil {
		return fail(err)
	}
	if done {
		return exitOK, true
	}
	if !confirmed {
		return usage("not confirmed")
	}
	res, err := statemigration.Apply(plan)
	if err != nil {
		return fail(err)
	}
	_, _ = io.WriteString(stdout, term.ScrubTerminalText(strings.Join(resultLines(layout, res), "\n")+"\n"))
	return exitOK, true
}

func confirmMigration(plan *statemigration.Preview, mode statemigration.Mode, stdout, stderr io.Writer) (confirmed, done bool, err error) {
	if _, err := io.WriteString(stdout, term.ScrubTerminalText(strings.Join(previewLines(plan), "\n")+"\n")); err != nil {
		return false, false, errors.New("cannot write the migration preview; nothing changed")
	}
	if plan.Done {
		return false, true, nil
	}
	word := mode.String()
	if _, err := fmt.Fprintf(stderr, "Type %q to proceed (anything else cancels): ", word); err != nil {
		return false, false, errors.New("cannot write the confirmation prompt; nothing changed")
	}
	line, err := bufio.NewReader(initStdin).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, false, errors.New("cannot read the confirmation; nothing changed")
	}
	return strings.TrimSpace(line) == word, false, nil
}

// previewLines renders a plan as paths and counts only.
func previewLines(p *statemigration.Preview) []string {
	l := p.Layout
	if p.Done {
		return []string{fmt.Sprintf("%s: nothing to do: %s", p.Mode, p.DoneReason), "journal:      " + term.ScrubName(p.JournalPath)}
	}
	lines := []string{fmt.Sprintf("%s plan for %s (no change has been made):", p.Mode, term.ScrubName(l.RepoRoot))}
	switch {
	case p.Mode == statemigration.Rollback && p.Phase == "committed":
		lines = append(lines, "undo:         the completed migration recorded at phase committed")
	case p.Phase != "":
		lines = append(lines, "resume:       an unfinished transaction at phase "+p.Phase)
	}
	if p.Mode == statemigration.Migrate {
		configLine := "none (the legacy tree holds no config)"
		if p.HasConfig {
			configLine = "copy the legacy config to " + term.ScrubName(l.LocalConfigPath)
		}
		lines = append(lines,
			"source:       "+term.ScrubName(p.Source),
			"config:       "+configLine,
			fmt.Sprintf("state:        copy %d file(s) and %d director(ies), %d byte(s), to %s", p.Files, p.Dirs, p.Bytes, term.ScrubName(l.DefaultStateDir)),
		)
		for _, s := range p.Skipped {
			lines = append(lines, "skip:         "+term.ScrubName(s)+" (ephemeral conductor lock)")
		}
		if p.EmptyDestination {
			lines = append(lines, "replace:      the existing empty directory "+term.ScrubName(l.RepoDir))
		}
		lines = append(lines,
			"stage:        a private directory in "+term.ScrubName(p.StageParent),
			"keep:         the whole original, moved (not copied) into a private directory in "+term.ScrubName(p.RecoveryDir),
		)
	} else {
		lines = append(lines,
			"park:         the new tree, renamed (kept) under a private name in "+term.ScrubName(p.StageParent),
			"restore:      the original "+term.ScrubName(p.Source)+" from "+term.ScrubName(p.RecoveryPath()),
		)
	}
	for _, d := range p.ExplicitStateDirs {
		lines = append(lines, "leave:        "+term.ScrubName(d)+" (explicit state directory: checked stopped, not moved)")
	}
	lines = append(lines,
		"journal:      "+term.ScrubName(p.JournalPath),
		"Every loop and serve for this repository (old binaries included) must stay stopped, with respawn disabled, until this finishes.",
	)
	return lines
}

func resultLines(l config.Layout, res *statemigration.Result) []string {
	if res.Done {
		return []string{fmt.Sprintf("%s: nothing to do", res.Mode)}
	}
	if res.Mode == statemigration.Migrate {
		return []string{
			"migrated: the state now lives in " + term.ScrubName(l.RepoDir),
			"kept:     the original at " + term.ScrubName(res.Recovery),
			"journal:  " + term.ScrubName(res.Journal),
		}
	}
	return []string{
		"rolled back: the original is restored at " + term.ScrubName(l.RepoRoot) + "/" + config.LocalConfigRelDir,
		"kept:        the new tree at " + term.ScrubName(res.Parked),
		"journal:     " + term.ScrubName(res.Journal),
		"The legacy guard stays active for this binary; resume the previous binary only after verifying the restoration, and keep the new loop stopped.",
	}
}

// runInitSeed reads the telemetry table from stdin and seeds the home-local config.
func runInitSeed(layout config.Layout, stdout, stderr io.Writer, usage func(string, ...any) (int, bool), fail func(error) (int, bool)) (int, bool) {
	if initStdinIsTerminal() {
		return usage("--seed-local-telemetry reads the [telemetry] table from stdin; pipe it in")
	}
	data, err := io.ReadAll(io.LimitReader(initStdin, statemigration.MaxSeedInput+1))
	if err != nil {
		return fail(errors.New("cannot read the telemetry table from stdin; nothing changed"))
	}
	src, err := statemigration.ParseSeed(data)
	if err != nil {
		return usage("%v", err)
	}
	outcome, err := statemigration.Seed(layout, src)
	if err != nil {
		return fail(err)
	}
	path := term.ScrubName(layout.LocalConfigPath)
	switch outcome {
	case statemigration.SeedAlreadyConfigured:
		// Diagnostics are best-effort; the operation outcome is reported separately.
		_, _ = fmt.Fprintf(stdout, "telemetry source: %s already defines telemetry; left unchanged\n", path)
	case statemigration.SeedCreated:
		// Diagnostics are best-effort; the operation outcome is reported separately.
		_, _ = fmt.Fprintf(stdout, "telemetry source: created %s with the [telemetry] table\n", path)
	default:
		// Diagnostics are best-effort; the operation outcome is reported separately.
		_, _ = fmt.Fprintf(stdout, "telemetry source: added the [telemetry] table to %s\n", path)
	}
	return exitOK, true
}

// initRefusePendingMigration is a normal init's guard before its first write: while legacy state
// or an unfinished migration exists for the repository, or that cannot be determined, init writes
// no asset, record or telemetry file. It fails closed: any failure to resolve the home layout or
// inspect the legacy state of the discovered repository is a refusal.
func initRefusePendingMigration(opts options) error {
	root, err := discoverRepo(opts.repo)
	if err != nil {
		return err
	}
	layout, err := config.ResolveLayout(root)
	if err != nil {
		return fmt.Errorf("cannot check for a pending state migration (%w); nothing was written", err)
	}
	plan, err := config.InspectLegacy(layout)
	if err != nil {
		return fmt.Errorf("cannot check for a pending state migration (%w); nothing was written", err)
	}
	if !plan.Pending() {
		return nil
	}
	err = config.CheckLegacy(layout)
	if err == nil {
		// Pending a moment ago: refuse anyway rather than race it.
		err = errors.New("legacy shachar state is pending migration")
	}
	if layout.GitCommonDir == "" {
		return fmt.Errorf("%w; nothing was written", err)
	}
	return fmt.Errorf("%w; nothing was written. `%s --repo %s init --migrate-state` previews the migration and changes nothing until you confirm it",
		err, config.Program, root)
}
