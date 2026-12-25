package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/beads"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/process"
	"github.com/tehomio/lotan/internal/supervisorflows"
	"github.com/tehomio/lotan/internal/supervisorrun"
)

// adapterHome is a private $HOME for a supervisorrun.Store.
func adapterHome(t *testing.T) string {
	t.Helper()
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(home, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	return home
}

// deployFixture is one local repository with a tracker and a board:
//
//	lotan-d1  open deploy bead, approved through lotan ask, its subagent still running
//	lotan-d2  open deploy bead in drained epic lotan-e1, blocked by lotan-b1
//	lotan-d4  blocked deploy bead (a failed dispatch released it), no subagent running
//	lotan-d3  closed deploy bead that exhausted run-1 (on lotan-w1) was waiting on
//	lotan-d6  open deploy bead outside the drain that blocks lotan-x1 inside it
//	lotan-d5  open deploy bead in no drain: historical backlog
type deployFixture struct {
	src  *prodDeploySource
	repo string
}

func newDeployFixture(t *testing.T) deployFixture {
	t.Helper()
	repo := t.TempDir()
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = t.TempDir()
	cfg.Supervisor.Deploy.Enabled = true

	tracker := beads.NewFake()
	deploy := beads.WithLabels([]string{"deploy"})
	tracker.ChildrenByParent["root"] = []beads.Record{
		beads.Bead("lotan-d1", "ship the API", deploy, beads.WithField("metadata", `{"files":["deploy/api.yaml"]}`)),
		beads.Bead("lotan-d4", "ship the worker", deploy, beads.WithStatus(beads.StatusBlocked)),
		beads.Bead("lotan-b1", "prerequisite"),
		beads.Bead("lotan-w1", "waits on the closed deploy"),
		beads.Bead("lotan-e1", "drained epic"),
		beads.Bead("lotan-d5", "old backlog deploy", deploy),
		beads.Bead("lotan-d6", "ship the migration", deploy),
	}
	tracker.ChildrenByParent["lotan-e1"] = []beads.Record{
		beads.Bead("lotan-d2", "ship the UI", deploy, beads.WithBlockedBy("lotan-b1")),
		beads.Bead("lotan-x1", "needs the migration", beads.WithBlockedBy("lotan-d6")),
	}
	tracker.Records["lotan-d3"] = beads.Bead("lotan-d3", "old deploy", deploy)
	tracker.Statuses["lotan-d3"] = beads.StatusClosed
	tracker.Records["lotan-w1"] = beads.Bead("lotan-w1", "waits on the closed deploy", beads.WithField("dependencies",
		[]beads.Dependency{{ID: "lotan-d3", DependencyType: beads.BlockingDependency, Status: beads.StatusClosed}}))

	yes := "yes"
	board := model.Board{Focuses: []model.Focus{{Epic: "lotan-e1"}}, Runs: map[string]model.RunState{
		"run-d1": {RunID: "run-d1", BeadID: "lotan-d1", Lifecycle: model.LifecycleRunning, Questions: []model.Question{
			{ID: "q1", Text: "Approve this deploy?", Options: []string{"yes", "no"}, Answer: &yes},
		}},
		"run-1": {RunID: "run-1", BeadID: "lotan-w1", Lifecycle: model.LifecycleRunning, Exhausted: true},
	}}

	state := supervisorrun.NewStore(adapterHome(t))
	if _, err := state.Update(func(s *supervisorrun.RuntimeState) {
		s.InFlightSubagents = []supervisorrun.SubagentRecord{{ID: "sub-1", Kind: "deploy", Target: "lotan-d1", Status: "running"}}
		// lotan-d4's deploy was dispatched and is not yet verified closed.
		s.ResetCounters = map[string]int{supervisorflows.DeployExecKey(supervisorflows.DeployBead{ClientID: "key1", Repo: repo, Bead: "lotan-d4"}): 1}
	}); err != nil {
		t.Fatal(err)
	}
	return deployFixture{
		repo: repo,
		src: &prodDeploySource{
			targets:  staticTargets{{RepoRoot: repo, RepoKey: "key1", Local: true, Config: cfg}},
			state:    state,
			beadsFor: func(config.Config) beads.Client { return tracker },
			board:    func(config.Config) (model.Board, error) { return board, nil },
		},
	}
}

func TestDeployAdapterListsDeployBeadsWithBlockersApprovalsAndDependents(t *testing.T) {
	f := newDeployFixture(t)

	got, err := f.src.Deploys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	byBead := map[string]supervisorflows.DeployBead{}
	for _, d := range got {
		byBead[d.Bead] = d
	}
	if len(got) != 5 || len(byBead) != 5 {
		t.Fatalf("deploys = %+v, want exactly lotan-d1, lotan-d2, lotan-d3, lotan-d4 and lotan-d6", got)
	}
	if _, ok := byBead["lotan-d5"]; ok {
		t.Error("lotan-d5 listed: an undrained backlog deploy must never get a card")
	}
	if d6 := byBead["lotan-d6"]; !d6.Unblocked {
		t.Errorf("lotan-d6 = %+v, want listed as the unblocked blocker of the drain", d6)
	}

	d1 := byBead["lotan-d1"]
	if !d1.Unblocked || !d1.AskApproved || d1.Finished || d1.Closed || d1.Repo != f.repo || d1.ClientID != "key1" ||
		!slices.Equal(d1.Files, []string{"deploy/api.yaml"}) || d1.Title != "ship the API" {
		t.Errorf("lotan-d1 = %+v, want unblocked, ask-approved, subagent still running", d1)
	}
	if !d1.Running || !d1.InDrain {
		t.Errorf("lotan-d1 = %+v, want Running and InDrain: live run run-d1 works it", d1)
	}
	if d2 := byBead["lotan-d2"]; d2.Unblocked || d2.AskApproved || !d2.Finished || d2.Running || !d2.InDrain {
		t.Errorf("lotan-d2 = %+v, want blocked by lotan-b1, unapproved, in the drain and worked by no run", d2)
	}
	if d4 := byBead["lotan-d4"]; d4.Unblocked || d4.AskApproved || d4.Closed || !d4.Finished || d4.InDrain || d4.Running {
		t.Errorf("lotan-d4 = %+v, want listed as a blocked, unapproved dispatch outside every drain", d4)
	}
	if d6 := byBead["lotan-d6"]; !d6.InDrain {
		t.Errorf("lotan-d6 = %+v, want InDrain as a blocker of the drain", d6)
	}
	d3 := byBead["lotan-d3"]
	if !d3.Closed || !slices.Equal(d3.Dependents, []supervisorflows.DeployDependent{{ClientID: "key1", RunID: "run-1"}}) {
		t.Errorf("lotan-d3 = %+v, want closed with run-1 as its dependent", d3)
	}

	// Second tick: the subagent is gone, so lotan-d1 is still listed and now Finished.
	if _, err := f.src.state.Update(func(s *supervisorrun.RuntimeState) { s.InFlightSubagents = nil }); err != nil {
		t.Fatal(err)
	}
	got, err = f.src.Deploys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(got, func(d supervisorflows.DeployBead) bool { return d.Bead == "lotan-d1" })
	if i < 0 || !got[i].Finished {
		t.Errorf("second tick deploys = %+v, want lotan-d1 present and Finished", got)
	}
}

func TestDeployAdapterIgnoresRepositoriesWithDeployDisabled(t *testing.T) {
	f := newDeployFixture(t)
	t0 := f.src.targets.(staticTargets)[0]
	t0.Config.Supervisor.Deploy.Enabled = false
	f.src.targets = staticTargets{t0}
	if got, err := f.src.Deploys(context.Background()); err != nil || len(got) != 0 {
		t.Fatalf("deploys = %+v, %v; want none", got, err)
	}
}

// blastRepo is a consumer checkout without .lotan/ under a private HOME
// whose user core (~/.lotan/user-assets) carries blast_radius.py when
// withScript is set.
func blastRepo(t *testing.T, withScript bool) string {
	t.Helper()
	home := adapterHome(t)
	repo := t.TempDir()
	if withScript {
		writeExecutable(t, filepath.Join(home, ".lotan", "user-assets", ".lotan", "scripts", "blast_radius.py"))
	}
	return repo
}

func writeExecutable(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/usr/bin/env python3\n"), 0o755); err != nil { //nolint:gosec // a stand-in script
		t.Fatal(err)
	}
}

// TestDeployAdapterBlastRadiusParsesScriptJSON: the deploy adapter runs the
// user core's blast_radius.py (assetroots.Roots.CoreRoot) for a consumer
// checkout without .lotan/, and parses the JSON it prints.
func TestDeployAdapterBlastRadiusParsesScriptJSON(t *testing.T) {
	run := &process.RecordingRunner{}
	run.Register([]string{"python3"}, `{"dangerous": true, "matches": ["deploy/prod.yaml"], "callout": "live rollout"}`+"\n", 0)
	src := &prodDeploySource{run: run}
	repo := blastRepo(t, true)

	got, err := src.BlastRadius(context.Background(), supervisorflows.DeployBead{Repo: repo, Files: []string{"deploy/prod.yaml"}})
	if err != nil {
		t.Fatal(err)
	}
	want := &supervisorflows.DeployBlastRadius{Dangerous: true, Matches: []string{"deploy/prod.yaml"}, Callout: "live rollout"}
	if got == nil || got.Dangerous != want.Dangerous || got.Callout != want.Callout || !slices.Equal(got.Matches, want.Matches) {
		t.Fatalf("blast radius = %+v, want %+v", got, want)
	}
	argv := run.Calls[0]
	layout, err := config.ResolveLayout(repo)
	if err != nil {
		t.Fatal(err)
	}
	if script := filepath.Join(layout.UserCoreRoot, ".lotan", "scripts", "blast_radius.py"); len(argv) < 2 || argv[1] != script {
		t.Errorf("blast_radius.py argv = %v, want the user core's %s", argv, script)
	}
	if i := slices.Index(argv, "--files"); i < 0 || argv[i+1] != "deploy/prod.yaml" || !slices.Contains(argv, repo) {
		t.Errorf("blast_radius.py argv = %v, want --repo <repo> --files deploy/prod.yaml", argv)
	}
}

// TestDeployAdapterNeverRunsAConsumerCheckoutScript: a consumer checkout's
// own .lotan/scripts/blast_radius.py is never run.
func TestDeployAdapterNeverRunsAConsumerCheckoutScript(t *testing.T) {
	run := &process.RecordingRunner{}
	src := &prodDeploySource{run: run}
	repo := blastRepo(t, false)
	writeExecutable(t, filepath.Join(repo, ".lotan", "scripts", "blast_radius.py"))
	if got, err := src.BlastRadius(context.Background(), supervisorflows.DeployBead{Repo: repo}); got != nil || err != nil || len(run.Calls) != 0 {
		t.Fatalf("BlastRadius = %+v, %v, calls %v; want the checkout's script never run", got, err, run.Calls)
	}
}

func TestDeployAdapterBlastRadiusRejectsFlagLikeFiles(t *testing.T) {
	for _, file := range []string{"--repo", "-x", "", "a\x00b", "a\nb"} {
		run := &process.RecordingRunner{}
		src := &prodDeploySource{run: run}
		got, err := src.BlastRadius(context.Background(), supervisorflows.DeployBead{Repo: blastRepo(t, true), Files: []string{"ok.yaml", file}})
		if err == nil || got != nil {
			t.Errorf("file %q: BlastRadius = %+v, %v; want an error so the deploy fails closed", file, got, err)
		}
		if len(run.Calls) != 0 {
			t.Errorf("file %q reached blast_radius.py: %v", file, run.Calls)
		}
	}
}

func TestDeployAdapterBlastRadiusIsNilWhenTheScriptIsAbsent(t *testing.T) {
	run := &process.RecordingRunner{}
	src := &prodDeploySource{run: run}

	got, err := src.BlastRadius(context.Background(), supervisorflows.DeployBead{Repo: blastRepo(t, false)})
	if got != nil || err != nil {
		t.Fatalf("BlastRadius = %+v, %v; want nil, nil for a repository without the script", got, err)
	}
	if len(run.Calls) != 0 {
		t.Errorf("ran %v without a script", run.Calls)
	}
}

func TestDeployAdapterBlastRadiusReportsUnreadableOutput(t *testing.T) {
	run := &process.RecordingRunner{}
	run.Register([]string{"python3"}, "not json", 0)
	src := &prodDeploySource{run: run}
	if got, err := src.BlastRadius(context.Background(), supervisorflows.DeployBead{Repo: blastRepo(t, true)}); err == nil || got != nil {
		t.Fatalf("BlastRadius = %+v, %v; want an error so the flow treats the radius as unknown", got, err)
	}
}

func TestDeployAdapterNamesUnreadRepositoriesWithTheBeadsItListed(t *testing.T) {
	f := newDeployFixture(t)
	good := f.src.targets.(staticTargets)[0]
	bad := good
	bad.RepoRoot, bad.RepoKey = t.TempDir(), "key2"
	bad.Config.StateDir = t.TempDir()
	f.src.targets = staticTargets{good, bad}
	tracker := f.src.beadsFor(good.Config)
	broken := beads.NewFake()
	broken.UnfinishedErr = errors.New("bd is down")
	f.src.beadsFor = func(cfg config.Config) beads.Client {
		if cfg.StateDir == bad.Config.StateDir {
			return broken
		}
		return tracker
	}

	got, err := f.src.Deploys(context.Background())
	var partial *supervisorflows.DeployListError
	if !errors.As(err, &partial) || !slices.Equal(partial.Repos, []string{bad.RepoRoot}) {
		t.Fatalf("err = %v, want a DeployListError naming only %s", err, bad.RepoRoot)
	}
	if len(got) == 0 {
		t.Fatal("the readable repository's deploys were dropped")
	}
}

func TestDeployAdapterCarriesParentEpicAndRecordsTheApprovalAttestation(t *testing.T) {
	f := newDeployFixture(t)
	got, err := f.src.Deploys(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	i := slices.IndexFunc(got, func(d supervisorflows.DeployBead) bool { return d.Bead == "lotan-d2" })
	if i < 0 || got[i].Parent != "lotan-e1" || got[i].ParentTitle != "drained epic" {
		t.Fatalf("deploys = %+v; want lotan-d2 under epic lotan-e1 with its title", got)
	}

	tracker := f.src.beadsFor(config.Config{}).(*beads.Fake)
	tracker.Records["lotan-d2"] = beads.Bead("lotan-d2", "ship the UI", beads.WithField("metadata", `{"deploy_run":"run-9"}`))
	run := &process.RecordingRunner{}
	run.Register([]string{"git"}, "abc123\n", 0)
	f.src.run = run
	a := supervisorflows.DeployAttestation{
		Schema: supervisorflows.DeployAttestationSchema, ApprovalID: "deploy-lotan-d2-x", Verdict: "approved",
		DecidedBy: "operator", Note: "ship it", Scope: supervisorflows.DeployApprovalScope{Repo: f.repo, Bead: "lotan-d2"},
	}
	// Fail closed, recording nothing: no approved commit, HEAD moved, or
	// HEAD unreadable.
	for _, c := range []struct{ approved, head string }{{"", "abc123\n"}, {"old999", "abc123\n"}, {"abc123", ""}} {
		a.Scope.Commit = c.approved
		run.Register([]string{"git"}, c.head, 0)
		if c.head == "" {
			run.Register([]string{"git"}, "", 128)
		}
		if _, err := f.src.AttestDeploy(context.Background(), got[i], a); err == nil {
			t.Fatalf("approved %q at HEAD %q: attested; want an error", c.approved, c.head)
		}
	}
	if string(tracker.Records["lotan-d2"].Metadata) != `{"deploy_run":"run-9"}` || len(tracker.Comments["lotan-d2"]) != 0 {
		t.Fatalf("metadata %s comments %q; want nothing recorded on a failed attestation",
			tracker.Records["lotan-d2"].Metadata, tracker.Comments["lotan-d2"])
	}

	a.Scope.Commit = "abc123"
	run.Register([]string{"git"}, "abc123\n", 0)
	rec, err := f.src.AttestDeploy(context.Background(), got[i], a)
	if err != nil || rec.Scope.Commit != "abc123" {
		t.Fatalf("attest = %+v %v; want the approved commit recorded", rec, err)
	}
	var meta map[string]json.RawMessage
	if err := json.Unmarshal(tracker.Records["lotan-d2"].Metadata, &meta); err != nil || string(meta["deploy_run"]) != `"run-9"` {
		t.Fatalf("metadata = %s (%v); want other keys kept", tracker.Records["lotan-d2"].Metadata, err)
	}
	var stored supervisorflows.DeployAttestation
	if err := json.Unmarshal(meta[supervisorflows.DeployAttestationMetadataKey], &stored); err != nil ||
		stored.ApprovalID != "deploy-lotan-d2-x" || stored.Scope.Commit != "abc123" || stored.Note != "ship it" {
		t.Fatalf("stored attestation = %+v (%v)", stored, err)
	}
	if c := tracker.Comments["lotan-d2"]; len(c) != 1 || !strings.Contains(c[0], "approval_id=deploy-lotan-d2-x") {
		t.Fatalf("comments = %q; want one approval comment", c)
	}
}

// @spec-ref: openspec/specs/lotan/cli/spec.md#Local supervisor deploy source withholds `post-merge` deploy beads until integration lands
func TestDeployAdapterWithholdsPostMergeUntilCloseoutPostMerge(t *testing.T) {
	repo := t.TempDir()
	cfg := config.DefaultConfig(repo)
	cfg.StateDir = t.TempDir()
	cfg.Supervisor.Deploy.Enabled = true

	tracker := beads.NewFake()
	tracker.ChildrenByParent["root"] = []beads.Record{
		beads.Bead("lotan-ep", "epic with post-merge deploy", beads.WithField("issue_type", "epic")),
	}
	tracker.ChildrenByParent["lotan-ep"] = []beads.Record{
		beads.Bead("lotan-pm", "deploy after integration", beads.WithLabels([]string{"deploy", "post-merge"})),
		beads.Bead("lotan-pm-dep", "follow-up deploy", beads.WithLabels([]string{"deploy"}), beads.WithBlockedBy("lotan-pm")),
		beads.Bead("lotan-pre", "pre-merge deploy", beads.WithLabels([]string{"deploy"})),
	}

	yes := "yes"
	board := model.Board{
		Focuses: []model.Focus{{Epic: "lotan-ep"}},
		Runs: map[string]model.RunState{
			"run-pm": {RunID: "run-pm", BeadID: "lotan-pm", Lifecycle: model.LifecycleRunning, Questions: []model.Question{
				{ID: "q1", Text: "Approve this deploy?", Options: []string{"yes", "no"}, Answer: &yes},
			}},
		},
	}
	src := &prodDeploySource{
		targets:  staticTargets{{RepoRoot: repo, RepoKey: "key1", Local: true, Config: cfg}},
		beadsFor: func(config.Config) beads.Client { return tracker },
		board:    func(config.Config) (model.Board, error) { return board, nil },
	}

	byBead := func(t *testing.T) map[string]supervisorflows.DeployBead {
		t.Helper()
		got, err := src.Deploys(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		m := make(map[string]supervisorflows.DeployBead, len(got))
		for _, d := range got {
			m[d.Bead] = d
		}
		return m
	}

	// Before CloseoutPostMerge (nil closeout, and pr-open): post-merge deploy stays withheld.
	for _, closeouts := range []map[string]model.EpicCloseout{
		nil,
		{"lotan-ep": {Epic: "lotan-ep", Stage: model.CloseoutPROpen}},
	} {
		board.EpicCloseouts = closeouts
		m := byBead(t)
		if m["lotan-pm"].Unblocked || m["lotan-pm"].AskApproved {
			t.Errorf("closeouts=%v: lotan-pm = %+v, want Unblocked=false and AskApproved=false", closeouts, m["lotan-pm"])
		}
		if m["lotan-pm-dep"].Unblocked {
			t.Errorf("closeouts=%v: lotan-pm-dep = %+v, want Unblocked=false", closeouts, m["lotan-pm-dep"])
		}
		if !m["lotan-pre"].Unblocked {
			t.Errorf("closeouts=%v: lotan-pre = %+v, want pre-merge deploy Unblocked=true", closeouts, m["lotan-pre"])
		}
	}

	// Once CloseoutPostMerge is reached, lotan-pm becomes unblocked (and ask approval takes effect).
	board.EpicCloseouts = map[string]model.EpicCloseout{
		"lotan-ep": {Epic: "lotan-ep", Stage: model.CloseoutPostMerge},
	}
	m := byBead(t)
	if !m["lotan-pm"].Unblocked || !m["lotan-pm"].AskApproved {
		t.Errorf("CloseoutPostMerge: lotan-pm = %+v, want Unblocked=true and AskApproved=true", m["lotan-pm"])
	}
	if m["lotan-pm-dep"].Unblocked {
		t.Errorf("CloseoutPostMerge: lotan-pm-dep still blocked by lotan-pm, got Unblocked=true")
	}
}

func TestDeployAdapterPopulatesBlanketAuthLiveAndAttestsGrantComment(t *testing.T) {
	f := newDeployFixture(t)
	now := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	exp := now.Add(2 * time.Hour)
	grantedAt := now.Add(-10 * time.Minute)
	f.src.now = func() time.Time { return now }

	var board model.Board
	origBoard := f.src.board
	b, err := origBoard(config.Config{})
	if err != nil {
		t.Fatal(err)
	}
	board = b
	f.src.board = func(config.Config) (model.Board, error) { return board, nil }

	findD1 := func(t *testing.T) supervisorflows.DeployBead {
		t.Helper()
		got, err := f.src.Deploys(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(got, func(d supervisorflows.DeployBead) bool { return d.Bead == "lotan-d1" })
		if i < 0 {
			t.Fatalf("lotan-d1 missing from %+v", got)
		}
		return got[i]
	}

	// Nil DeployAuth -> nil BlanketAuth.
	if d := findD1(t); d.BlanketAuth != nil {
		t.Fatalf("BlanketAuth with nil board.DeployAuth = %+v, want nil", d.BlanketAuth)
	}

	// Active expiring grant -> populated BlanketAuth.
	board.DeployAuth = &model.DeployAuth{
		GrantID:   "grant-local-1",
		GrantedBy: "alice",
		GrantedAt: grantedAt.Format(time.RFC3339),
		ExpiresAt: exp.Format(time.RFC3339),
		Note:      "maintenance window",
	}
	d := findD1(t)
	if d.BlanketAuth == nil || d.BlanketAuth.GrantID != "grant-local-1" || d.BlanketAuth.GrantedBy != "alice" ||
		!d.BlanketAuth.GrantedAt.Equal(grantedAt) || !d.BlanketAuth.ExpiresAt.Equal(exp) ||
		d.BlanketAuth.NoExpiry || d.BlanketAuth.Note != "maintenance window" {
		t.Fatalf("BlanketAuth = %+v, want active grant-local-1", d.BlanketAuth)
	}

	// Expired at boundary -> nil BlanketAuth.
	now = exp
	if d := findD1(t); d.BlanketAuth != nil {
		t.Fatalf("BlanketAuth at expiry = %+v, want nil", d.BlanketAuth)
	}

	// No-expiry grant active until revoked.
	board.DeployAuth = &model.DeployAuth{
		GrantID:   "grant-local-2",
		GrantedBy: "bob",
		GrantedAt: now.Format(time.RFC3339),
		NoExpiry:  true,
	}
	if d := findD1(t); d.BlanketAuth == nil || d.BlanketAuth.GrantID != "grant-local-2" || !d.BlanketAuth.NoExpiry {
		t.Fatalf("BlanketAuth no-expiry = %+v, want grant-local-2", d.BlanketAuth)
	}
	board.DeployAuth.RevokedAt = now.Add(time.Minute).Format(time.RFC3339)
	if d := findD1(t); d.BlanketAuth != nil {
		t.Fatalf("BlanketAuth after revoke = %+v, want nil", d.BlanketAuth)
	}

	// AttestDeploy with DecidedBy=="blanket" includes grant_id and granted_by in comment.
	tracker := f.src.beadsFor(config.Config{}).(*beads.Fake)
	tracker.Records["lotan-d1"] = beads.Bead("lotan-d1", "ship the API")
	run := &process.RecordingRunner{}
	run.Register([]string{"git"}, "abc123\n", 0)
	f.src.run = run
	att := supervisorflows.DeployAttestation{
		Schema:     supervisorflows.DeployAttestationSchema,
		ApprovalID: "deploy-lotan-d1",
		Verdict:    string(supervisorflows.DeployApproved),
		DecidedBy:  supervisorflows.DeployDecidedByBlanket,
		ApprovedAt: now,
		GrantID:    "grant-local-1",
		GrantedBy:  "alice",
		Note:       "maintenance window",
		Scope:      supervisorflows.DeployApprovalScope{Repo: f.repo, Bead: "lotan-d1", Commit: "abc123"},
	}
	if _, err := f.src.AttestDeploy(context.Background(), d, att); err != nil {
		t.Fatalf("AttestDeploy = %v", err)
	}
	comments := tracker.Comments["lotan-d1"]
	if len(comments) != 1 {
		t.Fatalf("comments = %q, want 1", comments)
	}
	for _, want := range []string{"decided_by=blanket", "grant_id=grant-local-1", "granted_by=alice"} {
		if !strings.Contains(comments[0], want) {
			t.Errorf("attestation comment %q missing %q", comments[0], want)
		}
	}
}

// TestDeployAdapterCountsOnlyAnAdminYesAsAskApproval pins that a yes answered
// through the hub by an operator never approves a deploy, while an admin's yes
// and a yes with no role (a local answer or an older journal line) do.
func TestDeployAdapterCountsOnlyAnAdminYesAsAskApproval(t *testing.T) {
	for _, c := range []struct {
		role string
		want bool
	}{
		{"operator", false},
		{"supervisor", false},
		{" Supervisor ", false},
		{"viewer", false},
		{" Admin ", true},
		{"", true},
	} {
		f := newDeployFixture(t)
		board, err := f.src.board(config.Config{})
		if err != nil {
			t.Fatal(err)
		}
		run := board.Runs["run-d1"]
		run.Questions = slices.Clone(run.Questions)
		run.Questions[0].AnsweredBy, run.Questions[0].AnsweredRole = "oidc:ada", c.role
		board.Runs = map[string]model.RunState{"run-d1": run, "run-1": board.Runs["run-1"]}
		f.src.board = func(config.Config) (model.Board, error) { return board, nil }

		got, err := f.src.Deploys(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		i := slices.IndexFunc(got, func(d supervisorflows.DeployBead) bool { return d.Bead == "lotan-d1" })
		if i < 0 || got[i].AskApproved != c.want {
			t.Errorf("yes answered with role %q: deploys = %+v, want lotan-d1 AskApproved=%v", c.role, got, c.want)
		}
	}
}
