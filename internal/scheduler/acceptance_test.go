package scheduler

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/journal"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/worker"
)

const testAcceptanceSHA = "abcdef0123456789abcdef0123456789abcdef01"

func makeAcceptanceReportJSON(t *testing.T, rep acceptance.Report) []byte {
	t.Helper()
	b, err := json.Marshal(rep)
	if err != nil {
		t.Fatalf("marshal report: %v", err)
	}
	return b
}

// TestHubWorkerAcceptanceLeaseAndReportTransport: the report reaches the hub
// whether the worker exits or its agent reports done and stays open in its
// pane, as an interactive one does.
func TestHubWorkerAcceptanceLeaseAndReportTransport(t *testing.T) {
	t.Run("worker exits", func(t *testing.T) {
		testAcceptanceReportTransport(t, func(spawn string) (string, map[string]any) {
			return events.WorkerFinished, map[string]any{"exit_code": 0, "spawn": spawn}
		})
	})
	t.Run("agent reports done and stays open", func(t *testing.T) {
		testAcceptanceReportTransport(t, func(string) (string, map[string]any) {
			return events.WorkerCompleted, map[string]any{"bead_status": "closed", "number": 0}
		})
	})
}

func testAcceptanceReportTransport(t *testing.T, end func(spawn string) (string, map[string]any)) {
	t.Helper()
	w := newWorld(t, worldConfig(func(c *config.Config) {
		c.Worktree.Enabled = true
		c.Reap.RequirePRMerged = true
		c.Worker.Command = []string{"pi", "{bead}", "{grants}"}
	}))
	hw := NewHubWorker()
	w.S.UseHubWorker(hw)

	repo := w.S.Config.RepoRoot
	const epicID = "tevel-e1"
	w.Runner.Register([]string{"git", "-C", repo, "fetch"}, "", 0)
	w.Runner.Register([]string{"git", "-C", repo, "rev-parse", "--verify", "origin/epic/" + epicID + "^{commit}"}, testAcceptanceSHA+"\n", 0)
	w.Runner.Register([]string{"git", "-C", repo, "worktree", "add", "--detach"}, "", 0)
	w.Runner.Register([]string{"git", "-C", repo, "worktree", "remove"}, "", 0)
	w.Runner.Register([]string{"git", "-C", repo, "worktree", "prune"}, "", 0)

	w.Beads.Records[epicID] = beads.Record{
		ID:        epicID,
		Title:     "Epic One",
		IssueType: "epic",
		Status:    beads.StatusInProgress,
		Metadata:  json.RawMessage(`{"openspec_change":"feat-one"}`),
	}

	// Queue acceptance lease.
	hw.Lease(&hubpb.DispatchLease{
		LeaseId:      "lease-acc-1",
		FencingToken: 7,
		BeadId:       epicID,
		BeadTitle:    "Epic One",
		Workflow:     events.WorkflowAcceptance,
		TargetBranch: "epic/" + epicID,
		DrainEpic:    epicID,
	})

	// Tick 1: worker accepts lease and spawns isolated acceptance pane.
	if _, err := w.S.Tick(nil, nil); err != nil {
		t.Fatalf("tick 1: %v", err)
	}
	if len(w.Zellij.Spawns) != 1 {
		t.Fatalf("spawns = %d, want 1", len(w.Zellij.Spawns))
	}
	argv := w.Zellij.Spawns[0].Argv
	wantOut := acceptanceReportPath(w.S.Config, epicID)
	for _, want := range []string{
		"--" + worker.FlagWorkflow, events.WorkflowAcceptance,
		"--" + worker.FlagAcceptanceHeadSHA, testAcceptanceSHA,
		"--" + worker.FlagAcceptanceOutput, wantOut,
		config.AcceptanceGrantsSentence,
	} {
		if !slices.Contains(argv, want) {
			t.Errorf("spawn argv missing %q: %v", want, argv)
		}
	}

	// Drain initial LeaseAck.
	outbox := hw.TakeOutbox()
	if len(outbox) != 1 || outbox[0].GetLeaseAck() == nil || !outbox[0].GetLeaseAck().GetAccepted() {
		t.Fatalf("outbox after tick 1 = %v, want accepted LeaseAck", outbox)
	}

	// Trust boundary: while holding acceptance lease, direct SetMetadata touching
	// acceptance_json must be refused.
	if err := w.S.Beads.SetMetadata(epicID, json.RawMessage(`{"acceptance_json":{"status":"passed"}}`)); err == nil {
		t.Fatal("expected SetMetadata with acceptance_json to be refused while holding acceptance lease")
	}
	if err := w.S.Beads.SetMetadata(epicID, json.RawMessage(`{"other_key":"ok"}`)); err != nil {
		t.Fatalf("SetMetadata without acceptance_json failed unexpectedly: %v", err)
	}

	// Worker writes valid report to <runDir>/acceptance-report.json and ends.
	repBytes := makeAcceptanceReportJSON(t, acceptance.Report{
		Schema:  acceptance.ReportSchemaV1,
		EpicID:  epicID,
		HeadSHA: testAcceptanceSHA,
		Verdict: acceptance.VerdictPass,
		Summary: "all specs and checks pass",
		Checks:  []acceptance.CheckResult{{Name: "go:test", Status: acceptance.CheckPass}},
	})
	if err := os.WriteFile(wantOut, repBytes, 0o600); err != nil {
		t.Fatalf("write acceptance report: %v", err)
	}
	run := w.run(epicID)
	w.record(epicID, events.WorkerStarted, map[string]any{"pid": 9001, "spawn": run.SpawnToken}, events.ActorWorker)
	event, data := end(run.SpawnToken)
	w.record(epicID, event, data, events.ActorWorker)

	// Tick 2: completion marks acceptance ended (without bead-close check),
	// reap captures report before archiveRun (exempt from require_pr_merged),
	// and HubWorker.reconcile queues LeaseReport with acceptance-report-v1:<json>.
	if _, err := w.S.Tick(nil, nil); err != nil {
		t.Fatalf("tick 2: %v", err)
	}
	outbox = hw.TakeOutbox()
	var leaseRep *hubpb.LeaseReport
	for _, msg := range outbox {
		if r := msg.GetLeaseReport(); r != nil {
			leaseRep = r
		}
	}
	if leaseRep == nil {
		t.Fatalf("expected LeaseReport in outbox, got %v", outbox)
	}
	if leaseRep.GetOutcome() != LeaseOutcomeCompleted {
		t.Errorf("LeaseReport.Outcome = %q, want %q", leaseRep.GetOutcome(), LeaseOutcomeCompleted)
	}
	raw, ok := acceptance.ParseLeaseReason(leaseRep.GetReason())
	if !ok {
		t.Fatalf("LeaseReport.Reason = %q, want %s prefix", leaseRep.GetReason(), acceptance.LeaseReportPrefix)
	}
	parsed, err := acceptance.ParseReport(raw, epicID, testAcceptanceSHA)
	if err != nil {
		t.Fatalf("ParseReport from LeaseReport.Reason: %v", err)
	}
	if parsed.Verdict != acceptance.VerdictPass {
		t.Errorf("parsed verdict = %q, want pass", parsed.Verdict)
	}
}

func TestCheckDeadWorkersAcceptanceExemption(t *testing.T) {
	w := newWorld(t, worldConfig(func(c *config.Config) {
		c.Worktree.Enabled = false
		c.Guardrails.RequireWorktree = false
		c.Worker.Command = []string{"pi", "{bead}", "{grants}"}
	}))
	hw := NewHubWorker()
	w.S.UseHubWorker(hw)

	repo := w.S.Config.RepoRoot
	const epicID = "tevel-e-dw"
	w.Runner.Register([]string{"git", "-C", repo, "fetch"}, "", 0)
	w.Runner.Register([]string{"git", "-C", repo, "rev-parse", "--verify", "origin/epic/" + epicID + "^{commit}"}, testAcceptanceSHA+"\n", 0)
	w.Beads.Records[epicID] = beads.Record{
		ID:        epicID,
		Title:     "Epic DeadWorker",
		IssueType: "epic",
		Status:    beads.StatusInProgress,
		Metadata:  json.RawMessage(`{"openspec_change":"feat-dw"}`),
	}
	hw.Lease(&hubpb.DispatchLease{
		LeaseId:      "lease-acc-dw",
		FencingToken: 1,
		BeadId:       epicID,
		BeadTitle:    "Epic DeadWorker",
		Workflow:     events.WorkflowAcceptance,
		TargetBranch: "epic/" + epicID,
		DrainEpic:    epicID,
	})
	if _, err := w.S.Tick(nil, nil); err != nil {
		t.Fatalf("tick 1: %v", err)
	}

	run := w.run(epicID)
	w.record(epicID, events.WorkerStarted, map[string]any{"pid": 9099, "spawn": run.SpawnToken}, events.ActorWorker)
	w.record(epicID, events.WorkerFinished, map[string]any{"exit_code": 1, "spawn": run.SpawnToken}, events.ActorWorker)
	w.advance(time.Duration(w.S.Config.Guardrails.DeadWorkerGraceSeconds+10) * time.Second)

	board, err := w.S.Store.LoadBoard()
	if err != nil {
		t.Fatalf("LoadBoard: %v", err)
	}
	snap, err := w.S.Mux.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}
	var report TickReport
	if err := w.S.checkDeadWorkers(board, snap, snap.Tabs, nil, &report); err != nil {
		t.Fatalf("checkDeadWorkers: %v", err)
	}
	if !w.run(epicID).BeadClosed {
		t.Errorf("expected checkDeadWorkers to mark exited acceptance run BeadClosed")
	}
	if len(w.Beads.Released) != 0 || len(w.Beads.Blocked) != 0 {
		t.Errorf("acceptance run must not trigger dead-worker release/block: released=%v blocked=%v", w.Beads.Released, w.Beads.Blocked)
	}
	schedRecords, err := journal.Read(w.S.Store.JournalPath(config.SchedulerRunID))
	if err != nil {
		t.Fatalf("read scheduler journal: %v", err)
	}
	for _, ev := range schedRecords {
		if ev.Event == events.BeadAttemptFailed {
			t.Errorf("unexpected BeadAttemptFailed event for acceptance run: %+v", ev)
		}
	}
}

func TestStandaloneAcceptancePassRemediationAndEscalation(t *testing.T) {
	setup := func(t *testing.T, maxRounds int) (*world, string) {
		t.Helper()
		w := newWorld(t, worldDrains(), worldConfig(func(c *config.Config) {
			c.Worktree.Enabled = false
			c.Guardrails.RequireWorktree = false
			c.Worker.Command = []string{"pi", "{bead}", "{grants}"}
		}))
		const epicID = "tevel-e2"
		repo := w.S.Config.RepoRoot
		lcPath := filepath.Join(repo, ".agents", "lifecycle.toml")
		if err := os.MkdirAll(filepath.Dir(lcPath), 0o755); err != nil {
			t.Fatal(err)
		}
		lcBody := "[acceptance]\nmode = \"required\"\nmax_remediation_rounds = " + strconv.Itoa(maxRounds) + "\n"
		if err := os.WriteFile(lcPath, []byte(lcBody), 0o644); err != nil {
			t.Fatal(err)
		}
		epicRec := beads.Record{
			ID:        epicID,
			Title:     "Epic Two",
			IssueType: "epic",
			Status:    beads.StatusOpen,
			Metadata:  json.RawMessage(`{"openspec_change":"feat-two"}`),
		}
		ecTree(w, []beads.Record{epicRec}, nil)
		w.Beads.Records[epicID] = epicRec
		w.record(config.SchedulerRunID, events.FocusSet, map[string]any{"epic": epicID}, events.ActorHuman)

		w.Runner.Register([]string{"git", "-C", repo, "ls-remote"}, testAcceptanceSHA+"\trefs/heads/epic/"+epicID+"\n", 0)
		w.Runner.Register([]string{"git", "-C", repo, "fetch"}, "", 0)
		w.Runner.Register([]string{"git", "-C", repo, "rev-list", "--count"}, "2\n", 0)
		w.Runner.Register([]string{"git", "-C", repo, "rev-parse", "--verify"}, testAcceptanceSHA+"\n", 0)
		return w, epicID
	}

	t.Run("remediation files child with dedup marker within round cap", func(t *testing.T) {
		w, epicID := setup(t, 2)
		// Tick 1: holdForCloseout holds epic in acceptance-running and dispatchAcceptance spawns pane.
		if _, err := w.S.Tick(nil, nil); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		if len(w.Beads.Closed) != 0 {
			t.Fatalf("epic closed prematurely: %v", w.Beads.Closed)
		}
		if len(w.Zellij.Spawns) != 1 {
			t.Fatalf("spawns = %d, want 1 acceptance pane", len(w.Zellij.Spawns))
		}
		board, _ := w.S.Store.LoadBoard()
		if got := board.EpicCloseouts[epicID].Stage; got != model.CloseoutAcceptanceRunning {
			t.Fatalf("closeout stage = %q, want %q", got, model.CloseoutAcceptanceRunning)
		}

		// Worker emits a remediable failure report and exits.
		repBytes := makeAcceptanceReportJSON(t, acceptance.Report{
			Schema:  acceptance.ReportSchemaV1,
			EpicID:  epicID,
			HeadSHA: testAcceptanceSHA,
			Verdict: acceptance.VerdictFail,
			Summary: "missing test coverage",
			Gaps: []acceptance.Gap{{
				ID:       "gap-1",
				Title:    "Add missing unit test",
				Severity: acceptance.SeverityBlocking,
				Category: "missing-test",
				Owner:    "mid-engineer",
				Summary:  "Add unit test for foo.",
			}},
		})
		if err := os.WriteFile(acceptanceReportPath(w.S.Config, epicID), repBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		run := w.run(epicID)
		w.record(epicID, events.WorkerStarted, map[string]any{"pid": 9002, "spawn": run.SpawnToken}, events.ActorWorker)
		w.record(epicID, events.WorkerFinished, map[string]any{"exit_code": 0, "spawn": run.SpawnToken}, events.ActorWorker)

		// Tick 2: reap captures report, persists acceptance_json remediating, files 1 child bead.
		if _, err := w.S.Tick(nil, nil); err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		st, err := acceptance.ReadState(w.Beads.Records[epicID])
		if err != nil || st == nil {
			t.Fatalf("ReadState = %v, %v", st, err)
		}
		if st.Status != acceptance.StatusRemediating || st.RoundsUsed != 1 {
			t.Fatalf("state = %+v, want status=remediating rounds_used=1", st)
		}
		if len(st.RemediationBeads) != 1 {
			t.Fatalf("RemediationBeads = %v, want 1 child", st.RemediationBeads)
		}
		child := w.Beads.Records[st.RemediationBeads[0]]
		if child.Parent != epicID {
			t.Errorf("child.Parent = %q, want %q", child.Parent, epicID)
		}
		wantDedup := acceptance.DedupLine(acceptance.DedupKey(epicID, testAcceptanceSHA, "gap-1"))
		if !strings.Contains(child.Description, wantDedup) {
			t.Errorf("child.Description missing %q: %q", wantDedup, child.Description)
		}
		if w.Beads.Records[epicID].Status != beads.StatusOpen {
			t.Errorf("epic status = %q, want open after acceptance finishes", w.Beads.Records[epicID].Status)
		}
	})

	assertQueued := func(t *testing.T, w *world, epicID string) {
		t.Helper()
		board, err := w.S.Store.LoadBoard()
		if err != nil {
			t.Fatalf("LoadBoard: %v", err)
		}
		c := board.EpicCloseouts[epicID]
		if c.Stage != model.CloseoutAcceptanceQueued || c.AcceptanceStatus != string(acceptance.StatusPending) ||
			c.AcceptanceHeadSHA != testAcceptanceSHA {
			t.Errorf("closeout = %+v, want acceptance-queued/pending at %s", c, testAcceptanceSHA)
		}
		if st, _ := acceptance.ReadState(w.Beads.Records[epicID]); st != nil && st.Status == acceptance.StatusRunning {
			t.Errorf("acceptance state = %+v, want not running with no live run", st)
		}
	}

	t.Run("paused tick shows acceptance queued, not running", func(t *testing.T) {
		w, epicID := setup(t, 2)
		pauseSet(w, "", "")
		if _, err := w.S.Tick(nil, nil); err != nil {
			t.Fatalf("tick: %v", err)
		}
		if len(w.Zellij.Spawns) != 0 {
			t.Fatalf("spawns = %d, want 0 while paused", len(w.Zellij.Spawns))
		}
		assertQueued(t, w, epicID)
	})

	t.Run("refused claim resets running state and stays queued", func(t *testing.T) {
		w, epicID := setup(t, 2)
		w.Beads.ClaimError = errClaimRefused
		if _, err := w.S.Tick(nil, nil); err != nil {
			t.Fatalf("tick: %v", err)
		}
		if len(w.Zellij.Spawns) != 0 {
			t.Fatalf("spawns = %d, want 0 after a refused claim", len(w.Zellij.Spawns))
		}
		assertQueued(t, w, epicID)
	})

	t.Run("remediation deduplicates against existing child bead", func(t *testing.T) {
		w, epicID := setup(t, 2)
		if _, err := w.S.Tick(nil, nil); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		const existingChildID = "tevel-e2.existing-rem"
		existingChild := beads.Record{
			ID:          existingChildID,
			Title:       "Existing remediation",
			IssueType:   "task",
			Status:      beads.StatusOpen,
			Parent:      epicID,
			Description: "already filed\n" + acceptance.DedupLine(acceptance.DedupKey(epicID, testAcceptanceSHA, "gap-1")),
		}
		w.Beads.Records[existingChildID] = existingChild
		w.Beads.ChildrenByParent[epicID] = []beads.Record{existingChild}

		repBytes := makeAcceptanceReportJSON(t, acceptance.Report{
			Schema:  acceptance.ReportSchemaV1,
			EpicID:  epicID,
			HeadSHA: testAcceptanceSHA,
			Verdict: acceptance.VerdictFail,
			Summary: "missing test coverage",
			Gaps: []acceptance.Gap{{
				ID:       "gap-1",
				Title:    "Add missing unit test",
				Severity: acceptance.SeverityBlocking,
				Category: "missing-test",
				Owner:    "mid-engineer",
				Summary:  "Add unit test for foo.",
			}},
		})
		if err := os.WriteFile(acceptanceReportPath(w.S.Config, epicID), repBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		run := w.run(epicID)
		w.record(epicID, events.WorkerStarted, map[string]any{"pid": 9012, "spawn": run.SpawnToken}, events.ActorWorker)
		w.record(epicID, events.WorkerFinished, map[string]any{"exit_code": 0, "spawn": run.SpawnToken}, events.ActorWorker)

		if _, err := w.S.Tick(nil, nil); err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		if len(w.Beads.Created) != 0 {
			t.Fatalf("CreateChild called %d times, want 0 (dedup against existing child): %+v", len(w.Beads.Created), w.Beads.Created)
		}
		st, err := acceptance.ReadState(w.Beads.Records[epicID])
		if err != nil || st == nil {
			t.Fatalf("ReadState = %v, %v", st, err)
		}
		if st.Status != acceptance.StatusRemediating || st.RoundsUsed != 1 {
			t.Fatalf("state = %+v, want status=remediating rounds_used=1", st)
		}
		if !slices.Equal(st.RemediationBeads, []string{existingChildID}) {
			t.Fatalf("RemediationBeads = %v, want [%s]", st.RemediationBeads, existingChildID)
		}
	})

	t.Run("guardrail violation escalates without creating child beads and raises alert", func(t *testing.T) {
		w, epicID := setup(t, 2)
		if _, err := w.S.Tick(nil, nil); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		repBytes := makeAcceptanceReportJSON(t, acceptance.Report{
			Schema:  acceptance.ReportSchemaV1,
			EpicID:  epicID,
			HeadSHA: testAcceptanceSHA,
			Verdict: acceptance.VerdictFail,
			Summary: "contradictory spec",
			Gaps: []acceptance.Gap{{
				ID:       "gap-contra",
				Title:    "Resolve contradiction",
				Severity: acceptance.SeverityBlocking,
				Category: "spec-contradiction",
				Owner:    "senior-engineer",
				Summary:  "Two requirements conflict.",
			}},
		})
		if err := os.WriteFile(acceptanceReportPath(w.S.Config, epicID), repBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		run := w.run(epicID)
		w.record(epicID, events.WorkerStarted, map[string]any{"pid": 9003, "spawn": run.SpawnToken}, events.ActorWorker)
		w.record(epicID, events.WorkerFinished, map[string]any{"exit_code": 0, "spawn": run.SpawnToken}, events.ActorWorker)

		if _, err := w.S.Tick(nil, nil); err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		st, err := acceptance.ReadState(w.Beads.Records[epicID])
		if err != nil || st == nil {
			t.Fatalf("ReadState = %v, %v", st, err)
		}
		if st.Status != acceptance.StatusEscalated {
			t.Fatalf("status = %q, want escalated", st.Status)
		}
		if len(st.RemediationBeads) != 0 {
			t.Errorf("RemediationBeads = %v, want 0 on guardrail escalation", st.RemediationBeads)
		}
		board, _ := w.S.Store.LoadBoard()
		alerts := CloseoutAlerts(board)
		if len(alerts) != 1 || alerts[0].Stage != model.CloseoutAcceptanceEscalated {
			t.Errorf("CloseoutAlerts = %+v, want 1 acceptance-escalated alert", alerts)
		}
	})

	t.Run("missing report escalates fail-closed and raises alert", func(t *testing.T) {
		w, epicID := setup(t, 2)
		if _, err := w.S.Tick(nil, nil); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		run := w.run(epicID)
		w.record(epicID, events.WorkerStarted, map[string]any{"pid": 9013, "spawn": run.SpawnToken}, events.ActorWorker)
		w.record(epicID, events.WorkerFinished, map[string]any{"exit_code": 0, "spawn": run.SpawnToken}, events.ActorWorker)

		if _, err := w.S.Tick(nil, nil); err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		st, err := acceptance.ReadState(w.Beads.Records[epicID])
		if err != nil || st == nil {
			t.Fatalf("ReadState = %v, %v", st, err)
		}
		if st.Status != acceptance.StatusEscalated {
			t.Fatalf("status = %q, want escalated", st.Status)
		}
		if len(st.RemediationBeads) != 0 || len(w.Beads.Created) != 0 {
			t.Errorf("expected no remediation beads on missing report: state=%v created=%v", st.RemediationBeads, w.Beads.Created)
		}
		board, err := w.S.Store.LoadBoard()
		if err != nil {
			t.Fatalf("LoadBoard: %v", err)
		}
		alerts := CloseoutAlerts(board)
		if len(alerts) != 1 || alerts[0].Stage != model.CloseoutAcceptanceEscalated {
			t.Errorf("CloseoutAlerts = %+v, want 1 acceptance-escalated alert", alerts)
		}
	})

	assertAcceptanceReleased := func(t *testing.T, w *world, epicID string, rep TickReport, wantSpawns int) {
		t.Helper()
		if len(w.Zellij.Spawns) != wantSpawns {
			t.Errorf("Zellij spawns = %d, want %d (no acceptance re-dispatch)", len(w.Zellij.Spawns), wantSpawns)
		}
		for _, act := range rep.Actions {
			if act.Kind == AcceptanceDispatchedKind {
				t.Errorf("unexpected %s action after acceptance satisfied: %+v", AcceptanceDispatchedKind, act)
			}
		}
		board, err := w.S.Store.LoadBoard()
		if err != nil {
			t.Fatalf("LoadBoard: %v", err)
		}
		switch stage := board.EpicCloseouts[epicID].Stage; stage {
		case model.CloseoutAcceptanceRunning, model.CloseoutAcceptanceRemediating, model.CloseoutAcceptanceEscalated:
			t.Errorf("epic closeout stage = %q, want released past acceptance stages", stage)
		}
	}

	t.Run("passing report persists status=passed pinned to head_sha and releases closeout", func(t *testing.T) {
		w, epicID := setup(t, 2)
		if _, err := w.S.Tick(nil, nil); err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		repBytes := makeAcceptanceReportJSON(t, acceptance.Report{
			Schema:  acceptance.ReportSchemaV1,
			EpicID:  epicID,
			HeadSHA: testAcceptanceSHA,
			Verdict: acceptance.VerdictPass,
			Summary: "verified",
		})
		if err := os.WriteFile(acceptanceReportPath(w.S.Config, epicID), repBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		run := w.run(epicID)
		w.record(epicID, events.WorkerStarted, map[string]any{"pid": 9004, "spawn": run.SpawnToken}, events.ActorWorker)
		w.record(epicID, events.WorkerFinished, map[string]any{"exit_code": 0, "spawn": run.SpawnToken}, events.ActorWorker)

		if _, err := w.S.Tick(nil, nil); err != nil {
			t.Fatalf("tick 2: %v", err)
		}
		st, err := acceptance.ReadState(w.Beads.Records[epicID])
		if err != nil || st == nil {
			t.Fatalf("ReadState = %v, %v", st, err)
		}
		if !st.SatisfiedFor(testAcceptanceSHA) {
			t.Fatalf("state %+v does not satisfy %s", st, testAcceptanceSHA)
		}

		spawnsBefore := len(w.Zellij.Spawns)
		rep, err := w.S.Tick(nil, nil)
		if err != nil {
			t.Fatalf("tick 3: %v", err)
		}
		assertAcceptanceReleased(t, w, epicID, rep, spawnsBefore)
	})

	t.Run("waived acceptance releases closeout without dispatching acceptance pane", func(t *testing.T) {
		w, epicID := setup(t, 2)
		waived, err := acceptance.ApplyWaiver(nil, testAcceptanceSHA, "human", "admin", "emergency hotfix", w.S.Clock())
		if err != nil {
			t.Fatalf("ApplyWaiver: %v", err)
		}
		rec := w.Beads.Records[epicID]
		merged, err := acceptance.MergeMetadata(rec.Metadata, waived)
		if err != nil {
			t.Fatalf("MergeMetadata: %v", err)
		}
		rec.Metadata = merged
		w.Beads.Records[epicID] = rec
		w.Beads.ChildrenByParent[""] = []beads.Record{rec}

		rep, err := w.S.Tick(nil, nil)
		if err != nil {
			t.Fatalf("tick 1: %v", err)
		}
		assertAcceptanceReleased(t, w, epicID, rep, 0)
	})
}
