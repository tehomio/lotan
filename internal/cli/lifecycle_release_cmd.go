// Run teardown: `release` hands a run's bead back and tears its pane down,
// and `archive` files the journal. They are split from lifecycle_cmd.go, which
// keeps the pane-facing half (`adopt`, `brief`) together with the flag-set,
// parse and error seams both halves share; nothing moved between the two.
//
// The blank line below keeps this header out of package-doc position:
// main.go owns this package's doc comment. See "Package doc comments"
// in docs/scheduler-go-internals.md.

package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"strings"
	"syscall"
	"time"

	"github.com/tehomio/lotan/internal/archive"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/multiplexer"
	"github.com/tehomio/lotan/internal/scheduler"
	"github.com/tehomio/lotan/internal/sessiontrace"
	"github.com/tehomio/lotan/internal/store"
	"github.com/tehomio/lotan/internal/telemetry"
	"github.com/tehomio/lotan/internal/term"
	"github.com/tehomio/lotan/internal/terminate"
	"github.com/tehomio/lotan/internal/worker"
)

const (
	releaseSubcommand = "release"
	archiveSubcommand = "archive"
)

// releaseEndParking is scheduler.EndParking behind a seam, so a test can fail its
// journal write after bd release has succeeded.
var releaseEndParking = scheduler.EndParking

type releaseFlags struct {
	run, reason      string
	keepBead, remove bool
}

func runReleaseSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	if len(argv) > 0 {
		switch argv[0] {
		case releaseOwnerSubcommand:
			return runReleaseOwner(argv[1:], opts, stdout, stderr)
		case releaseRunVerb:
			return runReleaseRun(argv[1:], opts, stdout, stderr)
		case releasePlanVerb:
			return runReleasePlan(argv[1:], opts, stdout, stderr)
		case releaseQualifyVerb:
			return runReleaseQualify(argv[1:], opts, stdout, stderr)
		case releaseStatusVerb:
			return runReleaseStatus(argv[1:], opts, stdout, stderr)
		case releasePromoteVerb:
			return runReleasePromote(argv[1:], opts, stdout, stderr)
		case releaseWaiveVerb:
			return runReleaseWaive(argv[1:], opts, stdout, stderr)
		case releaseGoldenVerb:
			return runReleaseGolden(argv[1:], opts, stdout, stderr)
		}
	}
	values, code, ok := parseReleaseFlags(argv, stdout, stderr)
	if !ok {
		return code
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return lifecycleError(stderr, err.Error())
	}
	return executeRelease(values, opts, cfg, stdout, stderr)
}

func parseReleaseFlags(argv []string, stdout, stderr io.Writer) (releaseFlags, int, bool) {
	var values releaseFlags
	fs := newSubcommandFlags(releaseSubcommand)
	fs.StringVar(&values.run, "run", "", "bead id")
	fs.StringVar(&values.reason, "reason", "", "why the run is released")
	fs.BoolVar(&values.keepBead, "keep-bead", false, "leave the bead claimed")
	fs.BoolVar(&values.remove, "remove-worktree", false, "remove the worktree")
	// No positional; pflag parses interspersed, so options after a non-option
	// token still parse and the token lands in the residue.
	if code, ok := parseSubcommand(fs, argv, releaseUsage, stdout, stderr); !ok {
		return values, code, false
	}
	if code, ok := lifecycleRefuseResidue(fs, releaseSubcommand, stderr); !ok {
		return values, code, false
	}
	return values, exitOK, true
}

func executeRelease(values releaseFlags, opts options, cfg config.Config, stdout, stderr io.Writer) int {
	runID, err := resolveExternalRun(values.run)
	if err != nil {
		return lifecycleError(stderr, err.Error())
	}
	st := store.New(cfg, lifecycleClock)
	run, err := st.LoadRun(runID)
	if err != nil {
		return lifecycleError(stderr, err.Error())
	}
	if values.run == "" && workerProcessAlive(run) && !isOwnTerminalStep(run) {
		who := "worker"
		if run.WorkerPID != nil {
			who = fmt.Sprintf("worker pid %d", *run.WorkerPID)
		}
		return lifecycleError(stderr, fmt.Sprintf(
			"refusing to release live run %s without --run: %s is still alive and the run is not at its terminal step (pass --run %s to force)",
			runID, who, runID,
		))
	}
	reason := values.reason
	if reason == "" {
		reason = "released by hand"
	}
	if run.PaneID != nil && *run.PaneID != "" {
		releasePane(cfg, opts.session, opts.multiplexer, run, stderr)
	}
	if _, err := st.Record(runID, events.RunReleased, map[string]any{"reason": reason}, events.ActorScheduler); err != nil {
		return lifecycleError(stderr, err.Error())
	}
	if !run.Finished() {
		emitReleasedSession(telemetry.Current(), st.JournalPath(runID), runID, lifecycleClock())
	}
	if err := releaseSideEffects(values, cfg, st, run, runID, reason, stdout, stderr); err != nil {
		return lifecycleError(stderr, err.Error())
	}
	if _, err := archiveLifecycleRun(cfg, st, runID, false /* summarizeBuild */, stderr); err != nil {
		return lifecycleError(stderr, err.Error())
	}
	if _, err := fmt.Fprintf(stdout, "released %s: %s\n", runID, reason); err != nil {
		return exitUsage
	}
	return exitOK
}

// emitReleasedSession exports the final fold of the session the release just ended:
// its stage, wait, worker, step and workflow spans, the `run` span (outcome released,
// no release reason — a manual release is none of the scheduler's release kinds) and
// the aggregate metric points, through p. A journal that cannot be read, an untraced
// session, or a session that parked (the conductor already gave it its run span) emits
// nothing. Telemetry is never fatal: there is no error return.
//
// ReleaseKind and AfterSeq stay zero on purpose: a zero ReleaseKind omits
// lotan.session.release_reason, and this process has no watermark, so duplicate
// stage/wait spans with identical ids are the accepted restart-class risk.
func emitReleasedSession(p *telemetry.Providers, journalFile, runID string, now time.Time) {
	records, err := journal.Read(journalFile)
	if err != nil || sessiontrace.Parked(records) {
		return
	}
	em := sessiontrace.Fold(runID, records, sessiontrace.Options{
		Now: now, Final: true, Outcome: sessiontrace.OutcomeReleased,
	})
	sessiontrace.Emit(context.Background(), p, em)
}

// releaseSideEffects hands the bead back (unless --keep-bead) and removes the worktree when
// asked. Handing a parked run's bead back ends its parking episode, so the label parking added
// is removed too (scheduler.EndParking) — before the archive moves the journal that names it. A
// refused removal is a warning on stderr, never a failed release. A failure to journal run.unparked
// after the bead was handed back is a warning too: the run is archived anyway, because nothing
// reads parking state from an archived journal, and a failed release would leave a released run
// unarchived for a person to clean up. --keep-bead keeps the label: the bead stays in_progress and
// claimed with nobody working it, which a person must still see.
//
// A run whose claim is a lotan-server lease (hub-worker mode) is not handed back through bd, which
// refuses to reassign a bead the hub holds: its lease is handed back to the hub instead
// (scheduler.HandBackHubLease, a failed LeaseReport), and the hub reopens the bead.
func releaseSideEffects(
	values releaseFlags, cfg config.Config, st *store.Store, run model.RunState, runID, reason string,
	stdout, stderr io.Writer,
) error {
	if !values.keepBead {
		client := newLifecycleBeads(cfg.RepoRoot)
		leaseID, err := scheduler.HandBackHubLease(st, runID, "released by hand: "+reason)
		if err != nil {
			return err
		}
		if leaseID != "" {
			if _, err := fmt.Fprintf(stdout, "returned hub lease %s of %s to lotan-server, which reopens the bead\n",
				term.ScrubName(leaseID), term.ScrubName(runID)); err != nil {
				log.Print("shachar release: could not write diagnostic")
			}
		} else if err := client.Release(runID, "scheduler: "+reason); err != nil {
			return err
		}
		_, labelErr, err := releaseEndParking(st, client, run)
		if labelErr != nil {
			if _, err := fmt.Fprintf(stderr, "could not remove the %s label from %s: %v; remove it by hand so the fleet can select it again\n",
				scheduler.ParkLabel, term.ScrubName(run.BeadID), labelErr); err != nil {
				log.Print("shachar release: could not write diagnostic")
			}
		}
		if err != nil {
			if _, err := fmt.Fprintf(stderr, "could not journal %s for %s: %v; the bead was released, archiving it anyway\n",
				events.RunUnparked, term.ScrubName(run.BeadID), err); err != nil {
				log.Print("shachar release: could not write diagnostic")
			}
		}
	}
	if values.remove && run.Worktree != "" {
		removeWorktree(&cfg, run.Worktree)
	}
	return nil
}

func runArchiveSubcommand(argv []string, opts options, stdout, stderr io.Writer) int {
	var runFlag string
	fs := newSubcommandFlags(archiveSubcommand)
	fs.StringVar(&runFlag, "run", "", "bead id")
	// No positional; pflag parses interspersed.
	if code, ok := parseSubcommand(fs, argv, archiveUsage, stdout, stderr); !ok {
		return code
	}
	if code, ok := lifecycleRefuseResidue(fs, archiveSubcommand, stderr); !ok {
		return code
	}
	cfg, err := buildConfig(opts)
	if err != nil {
		return lifecycleError(stderr, err.Error())
	}
	runID, err := resolveExternalRun(runFlag)
	if err != nil {
		return lifecycleError(stderr, err.Error())
	}
	path, err := archiveLifecycleRun(cfg, store.New(cfg, lifecycleClock), runID, true /* summarizeBuild */, stderr)
	if err != nil {
		return lifecycleError(stderr, err.Error())
	}
	if _, err := fmt.Fprintf(stdout, "archived %s -> %s\n", runID, path); err != nil {
		return exitUsage
	}
	return exitOK
}

func releasePane(cfg config.Config, rawSession, muxFlag string, run model.RunState, stderr io.Writer) {
	const checkFailed = "could not check pane %s: %v\n"
	shown := term.ScrubName(*run.PaneID)
	session, err := sessionName(rawSession, cfg)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, checkFailed, shown, err); err != nil {
			return
		}
		return
	}
	client, err := newLifecycleMux(cfg, muxFlag, session)
	if err != nil {
		if _, err := fmt.Fprintf(stderr, checkFailed, shown, err); err != nil {
			return
		}
		return
	}
	snapshot, err := client.Snapshot()
	if err != nil {
		if _, err := fmt.Fprintf(stderr, checkFailed, shown, err); err != nil {
			return
		}
		return
	}
	found, worker := workerPaneIn(cfg, snapshot, *run.PaneID)
	if found && !worker {
		if _, err := fmt.Fprintf(stderr, "pane %s is not a worker pane in the bound session; leaving it open\n", shown); err != nil {
			return
		}
		return
	}
	outcome, err := terminate.ReleasePane(client, snapshot, *run.PaneID, run.WorkerPID, terminate.ReleaseOptions{
		HomePaneID:  func() string { return releaseRefocusPane(client, snapshot) },
		OpenProcess: lifecycleOpenProcess,
		Tied:        terminate.TiedVia(lifecyclePIDEnviron, client.PaneIDFromEnv),
	})
	if err != nil {
		if _, err := fmt.Fprintf(stderr, "could not close pane %s: %v\n", shown, err); err != nil {
			return
		}
	} else if outcome != nil && !outcome.OK {
		if _, err := fmt.Fprintf(stderr, "closed pane %s directly (%s)\n", shown, term.ScrubName(outcome.Reason)); err != nil {
			return
		}
	}
}

// releaseRefocusPane is the refocus target for a fallback close: the ambient home
// pane, but only when the bound session's snapshot holds it. The ambient id
// (HERDR_PANE_ID / ZELLIJ_PANE_ID) belongs to the session this process was
// launched in, --session may name another, and pane ids are not unique across
// sessions, so an unconfirmed id could move focus in a session we were not
// asked to touch. Anything unconfirmed collapses to no refocus, as does a
// HomePaneID error: on zellij a foreign $ZELLIJ_SESSION_NAME (set and different
// from the bound session) makes HomePaneID refuse. The release itself proceeds.
func releaseRefocusPane(client lifecycleMux, snapshot multiplexer.Snapshot) string {
	home, err := client.HomePaneID()
	if err != nil || home == "" {
		return ""
	}
	if _, ok := snapshot.Pane(home); !ok {
		return ""
	}
	return home
}

// Go-only summary.json keys naming the session's root span, read back by the next session's
// previous-session link (archive.LatestSummary).
const (
	summaryTraceIDKey    = "otel_trace_id"
	summaryRootSpanIDKey = "otel_root_span_id"
)

// summaryTelemetryExtras returns the summary extras for the run journal at journalFile: the
// latest session's trace id and run (root) span id as lowercase hex, or nil when the journal
// cannot be read or holds no session (WriteSummaryWith(nil) writes WriteSummary's exact bytes).
func summaryTelemetryExtras(journalFile string) map[string]any {
	records, err := journal.Read(journalFile)
	if err != nil {
		return nil
	}
	s, ok := telemetry.SessionFromRecords(records)
	if !ok {
		return nil
	}
	return map[string]any{summaryTraceIDKey: s.TraceID.String(), summaryRootSpanIDKey: s.RunSpanID.String()}
}

// archiveLifecycleRun finalizes the run record, writes summary.json and moves
// the directory. The archive command also ensures the Build journal summary
// exists before moving it; release does not treat a handback as a Build end.
// A run record failure is only a warning, unlike a journal summary failure.
func archiveLifecycleRun(cfg config.Config, st *store.Store, runID string, summarizeBuild bool, stderr io.Writer) (string, error) {
	runDir := cfg.RunDir(runID)
	run, err := st.LoadRun(runID)
	if err != nil {
		return "", err
	}
	if summarizeBuild {
		if err := scheduler.JournalArchiveRunSummary(st, run, lifecycleClock); err != nil {
			return "", fmt.Errorf("journal run summary: %w", err)
		}
	}
	for _, recErr := range scheduler.FinalizeRun(scheduler.FinalizeDeps{
		Store: st, RunDir: runDir, Meter: telemetry.Current().Meter(), Now: lifecycleClock,
	}, runID) {
		if _, err := fmt.Fprintf(stderr, "shachar: run record: %v\n", term.ScrubName(recErr.Error())); err != nil {
			log.Print("shachar archive: could not write diagnostic")
		}
	}
	if _, err := archive.WriteSummaryWith(runDir, run, summaryTelemetryExtras(st.JournalPath(runID))); err != nil {
		return "", err
	}
	when := lifecycleClock()
	path, err := archive.Plan(cfg.ArchiveDir(), runID, when)
	if err != nil {
		return "", err
	}
	if _, err := st.Record(runID, events.RunArchived, map[string]any{"path": path}, events.ActorScheduler); err != nil {
		return "", err
	}
	scheduler.RemoveRunVaultFiles(runDir)
	result, err := archive.Move(runDir, cfg.ArchiveDir(), runID, when)
	if err != nil {
		return "", err
	}
	return result.Path, nil
}

func releaseUsage(w io.Writer) {
	text := fmt.Sprintf(`usage: %[1]s [options] release [--run RUN] [--reason REASON] [--keep-bead] [--remove-worktree]
       %[1]s release owner [--hub-repo R] [--json]
       %[1]s release owner take [--hub-repo R] [--pr N]... [--epic ID]... [--note T] [--expected-generation N] [--json]
       %[1]s release owner return [--hub-repo R] [--json]
       %[1]s release run status [--hub-repo R] [--run ID] [--json]
       %[1]s release run soak extend --minutes N --reason TEXT [--hub-repo R] [--run ID] [--json]
       %[1]s release run soak fail --reason TEXT [--hub-repo R] [--run ID] [--json]
       %[1]s release run review --pr N --head SHA --verdict pass|fail [--findings TEXT | --findings-file PATH] [--hub-repo R] [--run ID] [--json]
       %[1]s release run resume [--retry] [--note TEXT] [--hub-repo R] [--run ID] [--json]
       %[1]s release run cancel [--reason TEXT] [--hub-repo R] [--run ID] [--json]
       %[1]s release run confirm [--step ID] [--note TEXT] [--hub-repo R] [--run ID] [--json]
       %[1]s release plan [--hub-repo R] [--local] [--base REF] [--component C] [--propose] [--json]
       %[1]s release qualify [--hub-repo R] [--plan ID] [--layer 1|2|all] [--rc-bin P] [--rc-server-bin P]
                             [--base REF] [--rc-endpoint-url URL] [--rc-probe-token T | --rc-probe-token-file P]
                             [--readiness-out P] [--approve-model-run] [--max-cost-usd F] [--post] [--json]
       %[1]s release status [--hub-repo R] [--json]
       %[1]s release promote --hub-repo R --plan ID [--head-sha SHA] [--note TEXT] [--json]
       %[1]s release waive --hub-repo R --qual ID --head-sha SHA --reason TEXT [--json]
       %[1]s release golden validate|scaffold|run|graduate [...]
`, config.Program)
	_, _ = io.WriteString(w, text)
}

// workerProcessAlive reports whether run's wrapper is still alive: the worker
// has not yet reported an exit (WorkerExited), and either the caller presents
// the run's per-spawn token ($LOTAN_SPAWN) or the recorded wrapper pid exists
// in the caller's pid namespace. The spawn-token branch covers callers inside
// a pid-namespaced sandbox (--unshare-pid, --die-with-parent), where the host
// WorkerPID returns ESRCH but a matching spawn token proves the caller is a
// live descendant of the wrapper.
func workerProcessAlive(run model.RunState) bool {
	if run.WorkerExited() {
		return false
	}
	if run.SpawnEnv && run.SpawnToken != "" && worker.DefaultSpawnToken() == run.SpawnToken {
		return true
	}
	if run.WorkerPID == nil || *run.WorkerPID <= 1 || *run.WorkerPID > math.MaxInt32 {
		return false
	}
	proc, err := lifecycleOpenProcess(int(*run.WorkerPID))
	if err != nil {
		return !errors.Is(err, syscall.ESRCH)
	}
	defer func() { _ = proc.Close() }()
	err = proc.Signal(0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// isOwnTerminalStep reports whether the caller is executing inside run's own
// terminal step: the run has either reached a terminal lifecycle (e.g. after
// `lotan done`) or reported a `<workflow>.end` phase, and when the run carries
// a per-spawn token ($LOTAN_SPAWN), the caller's environment presents it.
func isOwnTerminalStep(run model.RunState) bool {
	if run.SpawnEnv && worker.DefaultSpawnToken() != run.SpawnToken {
		return false
	}
	return run.Finished() || run.Completed || strings.HasSuffix(run.Phase, ".end")
}
func archiveUsage(w io.Writer) {
	if _, err := fmt.Fprintf(w, "usage: %s [options] archive [--run RUN]\n", config.Program); err != nil {
		return
	}
}
