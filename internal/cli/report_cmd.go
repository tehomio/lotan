package cli

import (
	"fmt"
	"io"
	"strings"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/worker"
)

// reportStore is the command's intentionally small dependency on Store.  It
// keeps command tests from having to manufacture a journal merely to observe
// which path a valid run would use.
type reportStore interface {
	JournalPath(string) string
}

// reportBlockers is the narrow Beads surface the reporting subcommands need.
type reportBlockers interface {
	Blockers(string) ([]string, error)
	Show(string) (beads.Record, error)
}

// These constructors are narrow command seams, rather than alternate event
// writers: worker.Report* remains the sole writer of reporting events.
var (
	// reportRunFor is a read-only fold seam, not an alternate writer: it folds a
	// run's journal so the own-run guard can see whether the run was spawned with a
	// per-spawn token. A missing journal folds to an empty RunState (SpawnEnv=false),
	// which means the legacy env-only rule.
	reportRunFor = func(journalPath, runID string) (model.RunState, error) {
		records, err := journal.Read(journalPath)
		if err != nil {
			return model.RunState{}, err
		}
		return model.Replay(runID, records), nil
	}
	reportStoreFor = func(cfg config.Config) reportStore { return store.New(cfg, nil) }
	reportBeadsFor = func(cfg config.Config) reportBlockers { return beads.NewCLI(nil, cfg.RepoRoot) }
	reportClock    = events.Utcnow
)

func runReportSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var runID, phase, detail string
	fs := newSubcommandFlags(reportSubcommand)
	fs.StringVar(&runID, "run", "", "")
	fs.StringVar(&phase, "phase", "", "")
	fs.StringVar(&detail, "detail", "", "")
	if code, ok := parseSubcommand(fs, argv, reportUsage, stdout, stderr); !ok {
		return code
	}
	// The required check is on presence, so `--phase ""` is accepted.
	if !fs.Changed("phase") {
		if _, err := fmt.Fprintf(stderr, "%s: --phase is required\n", config.Program); err != nil {
			return exitUsage
		}
		reportUsage(stderr)
		return exitUsage
	}
	if code, ok := refuseExtras(fs, 0, reportUsage, stderr); !ok {
		return code
	}
	cfg, resolved, path, code := reportJournal(cfgAndRun(opts, runID, stderr))
	_ = cfg
	if code >= 0 {
		return code
	}
	if err := worker.ReportPhase(path, resolved, phase, detail, reportClock); err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	return exitOK
}

func runPRSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var runID, url string
	var number int64
	fs := newSubcommandFlags(prSubcommand)
	fs.StringVar(&runID, "run", "", "")
	fs.Int64Var(&number, "number", 0, "")
	fs.StringVar(&url, "url", "", "")
	if code, ok := parseSubcommand(fs, argv, prUsage, stdout, stderr); !ok {
		return code
	}
	if !fs.Changed("number") {
		if _, err := fmt.Fprintf(stderr, "%s: --number is required\n", config.Program); err != nil {
			return exitUsage
		}
		prUsage(stderr)
		return exitUsage
	}
	if code, ok := refuseExtras(fs, 0, prUsage, stderr); !ok {
		return code
	}
	_, resolved, path, code := reportJournal(cfgAndRun(opts, runID, stderr))
	if code >= 0 {
		return code
	}
	if err := worker.ReportPullRequest(path, resolved, number, url, reportClock); err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	return exitOK
}

func runDoneSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var runID, status string
	var number int64
	var human bool
	fs := newSubcommandFlags(doneSubcommand)
	fs.StringVar(&runID, "run", "", "")
	fs.StringVar(&status, "bead-status", "closed", "")
	fs.Int64Var(&number, "number", 0, "")
	fs.BoolVar(&human, "human", false, "")
	// No required flag stands between the parse and the refusal here.
	if code, ok := parseNoPositional(fs, argv, doneUsage, stdout, stderr); !ok {
		return code
	}
	cfg, resolved, path, code := reportJournal(cfgAndRun(opts, runID, stderr))
	if code >= 0 {
		return code
	}
	actor, code := humanActor(human, stderr)
	if code >= 0 {
		return code
	}
	if status == "closed" {
		// --human has no effect here: the closed path is unguarded and worker.completed carries no actor.
		if err := worker.ReportCompleted(path, resolved, status, number, reportClock); err != nil {
			if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
				return exitUsage
			}
			return exitError
		}
		if _, err := fmt.Fprintf(stdout, "%s: reported %s; the scheduler will cull this pane\n", resolved, status); err != nil {
			return exitUsage
		}
		return exitOK
	}
	if err := refuseForeignRun(path, resolved, human); err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	if status == "blocked" {
		return reportDoneBlocked(cfg, path, resolved, actor, stdout, stderr)
	}
	reason := fmt.Sprintf("reported via `done --bead-status %s` — the bead was never closed", status)
	if err := worker.ReportExhausted(path, resolved, reason, "", actor, reportClock); err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	if _, err := fmt.Fprintf(stdout, "%s: recorded as exhausted, not done — the bead is %s\n", resolved, status); err != nil {
		return exitUsage
	}
	return exitOK
}

// reportDoneBlocked records a `done --bead-status blocked` run as blocked, naming the bead's blockers.
func reportDoneBlocked(cfg config.Config, path, resolved, actor string, stdout, stderr io.Writer) int {
	blockers, err := reportBeadsFor(cfg).Blockers(resolved)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: could not read blockers from bd: %v\n", resolved, err); err != nil {
			return exitUsage
		}
	}
	if err := worker.ReportBlocked(path, resolved, "reported via `done --bead-status blocked`", blockers, actor, reportClock); err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	tail := ""
	if len(blockers) == 0 {
		tail = " — a human must clear this"
	}
	if _, err := fmt.Fprintf(stdout, "%s: recorded as blocked, not done — %s%s\n", resolved, blockedByPhrase(blockers), tail); err != nil {
		return exitUsage
	}
	return exitOK
}

func runBlockedSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var runID, reason string
	var by stringSliceFlag
	var clear, human bool
	fs := newSubcommandFlags(blockedSubcommand)
	fs.StringVar(&runID, "run", "", "")
	fs.Var(&by, "by", "")
	fs.StringVar(&reason, "reason", "", "")
	fs.BoolVar(&clear, "clear", false, "")
	fs.BoolVar(&human, "human", false, "")
	// Residue is refused before the hand-written complaint below:
	// `blocked --` reports the marker.
	if code, ok := parseNoPositional(fs, argv, blockedUsage, stdout, stderr); !ok {
		return code
	}
	if !clear && len(by) == 0 && reason == "" {
		if _, err := fmt.Fprintln(stderr, "say what is blocking the run: pass --by <bead-id> and/or --reason"); err != nil {
			return exitUsage
		}
		return exitUsage
	}
	cfg, resolved, path, code := reportJournal(cfgAndRun(opts, runID, stderr))
	if code >= 0 {
		return code
	}
	actor, code := humanActor(human, stderr)
	if code >= 0 {
		return code
	}
	if clear {
		if err := worker.ReportUnblocked(path, resolved, reason, actor, reportClock); err != nil {
			if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
				return exitUsage
			}
			return exitError
		}
		if _, err := fmt.Fprintf(stdout, "%s: cleared the block; the scheduler will revive this run again\n", resolved); err != nil {
			return exitUsage
		}
		return exitOK
	}
	if err := refuseForeignRun(path, resolved, human); err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	if len(by) > 0 {
		if err := refuseSelfOrAncestorBlocker(cfg, path, resolved, by); err != nil {
			if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
				return exitUsage
			}
			return exitError
		}
	}
	if err := worker.ReportBlocked(path, resolved, reason, by, actor, reportClock); err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	if _, err := fmt.Fprintf(stdout, "%s: reported %s; the scheduler will flag it for investigation\n", resolved, blockedByPhrase(by)); err != nil {
		return exitUsage
	}
	return exitOK
}

func runExhaustedSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var runID, reason, at string
	var clear, human bool
	fs := newSubcommandFlags(exhaustedSubcommand)
	fs.StringVar(&runID, "run", "", "")
	fs.StringVar(&reason, "reason", "", "")
	fs.StringVar(&at, "at", "", "")
	fs.BoolVar(&clear, "clear", false, "")
	fs.BoolVar(&human, "human", false, "")
	// Residue is refused before the hand-written complaint below, for
	// blocked's reason.
	if code, ok := parseNoPositional(fs, argv, exhaustedUsage, stdout, stderr); !ok {
		return code
	}
	if !clear && reason == "" {
		if _, err := fmt.Fprintln(stderr, "say what ran out: pass --reason (and --at <node> if you know it)"); err != nil {
			return exitUsage
		}
		return exitUsage
	}
	_, resolved, path, code := reportJournal(cfgAndRun(opts, runID, stderr))
	if code >= 0 {
		return code
	}
	actor, code := humanActor(human, stderr)
	if code >= 0 {
		return code
	}
	if clear {
		if err := worker.ReportResumed(path, resolved, reason, actor, reportClock); err != nil {
			if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
				return exitUsage
			}
			return exitError
		}
		if _, err := fmt.Fprintf(stdout, "%s: cleared the exhaustion; the scheduler will revive this run again\n", resolved); err != nil {
			return exitUsage
		}
		return exitOK
	}
	if err := refuseForeignRun(path, resolved, human); err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	if err := worker.ReportExhausted(path, resolved, reason, at, actor, reportClock); err != nil {
		if _, err := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); err != nil {
			return exitUsage
		}
		return exitError
	}
	where := ""
	if at != "" {
		where = " at " + at
	}
	if _, err := fmt.Fprintf(stdout, "%s: reported exhausted%s; the scheduler will flag it for a human\n", resolved, where); err != nil {
		return exitUsage
	}
	return exitOK
}

const (
	reportSubcommand    = "report"
	prSubcommand        = "pr"
	doneSubcommand      = "done"
	blockedSubcommand   = "blocked"
	exhaustedSubcommand = "exhausted"
)

type stringSliceFlag []string

func (s *stringSliceFlag) String() string         { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(value string) error { *s = append(*s, value); return nil }
func (s *stringSliceFlag) Type() string           { return "stringArray" }

func cfgAndRun(opts options, raw string, stderr io.Writer) (config.Config, string, int) {
	cfg, err := buildWorkerClientConfig(opts)
	if err != nil {
		if _, writeErr := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); writeErr != nil {
			return config.Config{}, "", exitError
		}
		return config.Config{}, "", exitError
	}
	runID, err := resolveExternalRun(raw)
	if err != nil {
		if _, writeErr := fmt.Fprintf(stderr, "%s: %v\n", config.Program, err); writeErr != nil {
			return config.Config{}, "", exitError
		}
		return config.Config{}, "", exitError
	}
	return cfg, runID, -1
}
func reportJournal(cfg config.Config, runID string, code int) (config.Config, string, string, int) {
	if code >= 0 {
		return cfg, runID, "", code
	}
	return cfg, runID, reportStoreFor(cfg).JournalPath(runID), -1
}

// humanActor validates --human and returns the actor to journal: events.ActorHuman
// when human, "" (each Report* default) otherwise. --human is for a person at their
// own terminal, so it is refused on every path inside a worker pane.
func humanActor(human bool, stderr io.Writer) (string, int) {
	if !human {
		return "", -1
	}
	if own := worker.DefaultRunID(); own != "" {
		if _, err := fmt.Fprintf(stderr, "%s: --human is for a person at their own terminal, not a worker pane ($%s is %q)\n",
			config.Program, worker.EnvRun, own); err != nil {
			return "", exitError
		}
		return "", exitError
	}
	return events.ActorHuman, -1
}

// refuseForeignRun is the own-run rule for the reports that park a run (park phase 3.5
// culls the pane, comments on the bead and labels it needs-human). Inside a worker pane
// ($TEVEL_SCHEDULER_RUN set) the resolved --run must be that pane's own run. For a run
// spawned with a per-spawn token (RunState.SpawnEnv) the caller must also present that
// token in $TEVEL_SCHEDULER_SPAWN, or claim to be a person with --human outside a pane;
// a run without one keeps the legacy env-only rule. A missing journal is not an error: it
// folds to SpawnEnv=false and takes that legacy rule; only a journal read error fails
// closed.
//
// This is a guardrail against an agent naming the wrong run, NOT authentication. The
// token raises the bar from unsetting $TEVEL_SCHEDULER_RUN to deliberately stealing
// another run's token, which same-user code can read from the journal, from the `ps`
// argv of `shachar worker --spawn`, or from /proc/<pid>/environ. The other bypass is
// deliberately claiming to be a human with --human. Every agent is the same OS user.
func refuseForeignRun(path, resolved string, human bool) error {
	own := worker.DefaultRunID()
	if own != "" && own != resolved {
		return fmt.Errorf("--run %q is not this pane's run ($%s is %q): a pane may report only its own run blocked or exhausted",
			resolved, worker.EnvRun, own)
	}
	run, err := reportRunFor(path, resolved)
	if err != nil {
		return fmt.Errorf("--run %q: cannot read its journal to check the own-run rule: %w", resolved, err)
	}
	if !run.SpawnEnv {
		return nil
	}
	if tok := worker.DefaultSpawnToken(); tok != "" && tok == run.SpawnToken {
		return nil
	}
	if human && own == "" {
		return nil
	}
	return fmt.Errorf("--run %q was spawned with a per-spawn token and $%s does not match it: a pane may report only its own run blocked or exhausted; a person at their own terminal passes --human",
		resolved, worker.EnvSpawn)
}

func blockedByPhrase(blockers []string) string {
	if len(blockers) == 0 {
		return "no named blocker"
	}
	return "blocked by " + strings.Join(blockers, ", ")
}

const maxBlockerAncestorLevels = 16

// refuseSelfOrAncestorBlocker rejects `blocked --by <id>` when <id> names the
// run's own bead or any ancestor epic (from the run's journal epic/epic_root
// or from walking parent pointers in bd). Blocking a child on its own epic
// deadlocks epic closeout; callers should pass --reason without --by (or
// reparent the bead) instead.
func refuseSelfOrAncestorBlocker(cfg config.Config, path, resolved string, by []string) error {
	beadID, ancestors := journalRunIdentity(path, resolved)
	if err := checkSelfOrAncestor(resolved, beadID, ancestors, by); err != nil {
		return err
	}
	client := reportBeadsFor(cfg)
	seen := map[string]struct{}{beadID: {}}
	cur := beadID
	for range maxBlockerAncestorLevels {
		rec, err := client.Show(cur)
		if err != nil {
			break
		}
		parent := parentOfRecord(rec)
		if parent == "" {
			break
		}
		if _, dup := seen[parent]; dup {
			break
		}
		seen[parent] = struct{}{}
		ancestors[parent] = struct{}{}
		cur = parent
	}
	return checkSelfOrAncestor(resolved, beadID, ancestors, by)
}

func checkSelfOrAncestor(resolved, beadID string, ancestors map[string]struct{}, by []string) error {
	for _, raw := range by {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if id == resolved || id == beadID {
			return fmt.Errorf("cannot block %s on itself (--by %s): use --reason without --by instead", beadID, id)
		}
		if _, ok := ancestors[id]; ok {
			return fmt.Errorf("cannot block %s on its own ancestor epic %s (--by %s): blocking a child on its own epic deadlocks epic closeout; use --reason without --by (or reparent the bead) instead",
				beadID, id, id)
		}
	}
	return nil
}

// journalRunIdentity reads the run's bead ID and any epic/epic_root recorded on
// its journal opening events. A missing or unreadable journal falls back to
// resolved as the bead ID and an empty ancestor set.
func journalRunIdentity(path, resolved string) (beadID string, ancestors map[string]struct{}) {
	beadID = resolved
	ancestors = map[string]struct{}{}
	records, err := journal.Read(path)
	if err != nil || len(records) == 0 {
		return beadID, ancestors
	}
	run := model.Replay(resolved, records)
	if id := strings.TrimSpace(run.BeadID); id != "" {
		beadID = id
	}
	for _, rec := range records {
		if rec.Event != events.RunClaimed && rec.Event != events.RunRevived {
			continue
		}
		for _, key := range []string{"epic", "epic_root"} {
			if val, _ := rec.Data[key].(string); strings.TrimSpace(val) != "" {
				ancestors[strings.TrimSpace(val)] = struct{}{}
			}
		}
	}
	return beadID, ancestors
}

func parentOfRecord(rec beads.Record) string {
	if p := strings.TrimSpace(rec.Parent); p != "" {
		return p
	}
	for _, dep := range rec.Dependencies {
		if strings.EqualFold(dep.DependencyType, "parent-child") {
			if p := strings.TrimSpace(dep.ID); p != "" {
				return p
			}
		}
	}
	return ""
}

func reportUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s report [-h] [--run RUN] --phase PHASE [--detail DETAIL]\n\noptions:\n  -h, --help       show this help message and exit\n  --run RUN\n  --phase PHASE\n  --detail DETAIL\n", config.Program); err != nil {
		return
	}
}
func prUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s pr [-h] [--run RUN] --number NUMBER [--url URL]\n\noptions:\n  -h, --help       show this help message and exit\n  --run RUN\n  --number NUMBER\n  --url URL\n", config.Program); err != nil {
		return
	}
}
func doneUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s done [-h] [--run RUN] [--bead-status BEAD_STATUS]\n                 [--number NUMBER] [--human]\n\noptions:\n  -h, --help            show this help message and exit\n  --run RUN\n  --bead-status BEAD_STATUS\n  --number NUMBER       the merged pull request number\n  --human               a person at their own terminal, not a pane\n", config.Program); err != nil {
		return
	}
}
func blockedUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s blocked [-h] [--run RUN] [--by BY] [--reason REASON]\n                    [--clear] [--human]\n\noptions:\n  -h, --help       show this help message and exit\n  --run RUN\n  --by BY          repeatable: a bead id holding this run up\n  --reason REASON  one line on what the block is\n  --clear          the block is gone — drop the marker and revive again\n  --human          a person at their own terminal, not a pane\n", config.Program); err != nil {
		return
	}
}
func exhaustedUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s exhausted [-h] [--run RUN] [--reason REASON] [--at AT]\n                      [--clear] [--human]\n\noptions:\n  -h, --help       show this help message and exit\n  --run RUN\n  --reason REASON  one line on what ran out, and where\n  --at AT          the node, phase, or bound that ran out, if you know it\n  --clear          it was dealt with — drop the marker and let the run be\n                   revived again\n  --human          a person at their own terminal, not a pane\n", config.Program); err != nil {
		return
	}
}
