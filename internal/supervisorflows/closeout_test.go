package supervisorflows

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/acceptance"
	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/model"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

const (
	coRepo = "/repo"
	coHead = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type coHarness struct {
	flow     *CloseoutFlow
	src      *FakeCloseoutSource
	git      *FakeCloseoutGit
	gh       *FakeCloseoutGH
	forge    *supervisorforge.FakeClient
	counters *FakeCounters
	cfg      config.Supervisor
	now      time.Time
	reg      *Registry
}

func newCoHarness(epic CloseoutEpic) *coHarness {
	cfg := config.Supervisor{Closeout: config.DefaultSupervisorCloseout()}
	cfg.Closeout.Enabled = true
	if epic.Repo == "" {
		epic.Repo = coRepo
	}
	h := &coHarness{
		src: &FakeCloseoutSource{List: []CloseoutEpic{epic}}, git: &FakeCloseoutGit{Active: map[string]bool{}},
		gh: &FakeCloseoutGH{CI: map[string]model.CiState{}}, forge: supervisorforge.NewFakeClient(),
		counters: &FakeCounters{}, cfg: cfg, now: testNow,
	}
	h.flow = &CloseoutFlow{Source: h.src, Git: h.git, GH: h.gh}
	return h
}

// rawTick runs one raw flow tick and returns its error.
func (h *coHarness) rawTick() ([]WakeException, error) {
	return h.flow.Tick(context.Background(), Env{
		Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, Forge: h.forge, Counters: h.counters,
	})
}

// tick runs the flow through a Registry, as the runner does.
func (h *coHarness) tick(t *testing.T) []WakeException {
	t.Helper()
	if h.reg == nil {
		var err error
		if h.reg, err = NewRegistry(h.flow); err != nil {
			t.Fatal(err)
		}
	}
	w, err := h.reg.Run(context.Background(), CloseoutFlowName, Env{
		Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, Forge: h.forge, Counters: h.counters,
	})
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	return w
}

func epicPR(gate string) CloseoutEpic {
	return CloseoutEpic{Epic: "e1", Stage: model.CloseoutPROpen, Branch: "epic/e1", TerminalGate: gate, Change: "chg"}
}

func openPR(h *coHarness, mod func(*supervisorforge.PRSummary)) {
	pr := supervisorforge.PRSummary{
		Number: 7, HeadRef: "epic/e1", BaseRef: "main", HeadSHA: coHead, Title: "Add thing",
		Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
	}
	if mod != nil {
		mod(&pr)
	}
	h.forge.PRs = append(h.forge.PRs, pr)
	h.forge.Files[pr.Number] = []string{"internal/x.go"}
	h.gh.CI[coHead] = model.CiSuccess
}

// factInt reads a numeric fact, which the registry may have round-tripped
// through JSON.
func factInt(w WakeException, key string) int {
	switch v := w.Facts[key].(type) {
	case int:
		return v
	case float64:
		return int(v)
	}
	return -1
}

func wantKinds(t *testing.T, got []WakeException, kinds ...string) {
	t.Helper()
	var have []string
	for _, w := range got {
		have = append(have, w.Kind)
	}
	if !slices.Equal(have, kinds) {
		t.Fatalf("wake kinds = %v, want %v", have, kinds)
	}
}

func TestGreenCleanEpicPRIsMergedMatchingHead(t *testing.T) {
	h := newCoHarness(epicPR(gateMergedPR))
	openPR(h, nil)
	wantKinds(t, h.tick(t))
	if len(h.forge.Merges) != 1 || h.forge.Merges[0].HeadSHA != coHead || h.forge.Merges[0].Method != supervisorforge.MergeSquash {
		t.Fatalf("merges = %+v, want one squash at %s", h.forge.Merges, coHead)
	}
	if slices.ContainsFunc(h.git.Calls, func(c string) bool { return strings.HasPrefix(c, "merge ") || strings.HasPrefix(c, "push ") }) {
		t.Fatalf("a CLEAN PR was synced before its squash-merge: %v", h.git.Calls)
	}
}

func TestNormalizePRTitleNeverClaimsFeatForDocsOrChoreOnlyWork(t *testing.T) {
	for _, tc := range []struct {
		title string
		files []string
		want  string
	}{
		{"feat(x): add docs", []string{"docs/a.md"}, "docs(x): add docs"},
		{"fix!: pin", []string{".github/ci.yml", "go.sum"}, "chore!: pin"},
		{"fix(x): real", []string{"internal/a.go", "docs/a.md"}, "fix(x): real"},
		{"Update docs", []string{"openspec/changes/x/design.md"}, "docs: Update docs"},
		{"feat: ok", nil, "feat: ok"},
	} {
		if got := NormalizePRTitle(tc.title, tc.files); got != tc.want {
			t.Errorf("NormalizePRTitle(%q, %v) = %q, want %q", tc.title, tc.files, got, tc.want)
		}
	}
}

func TestTerminalGateAndMergeStateBoundHowFarCloseoutGoes(t *testing.T) {
	h := newCoHarness(epicPR(gateDraftPR))
	openPR(h, nil)
	wantKinds(t, h.tick(t))
	if len(h.forge.Merges) != 0 || h.forge.PRs[0].Title != "feat: Add thing" {
		t.Fatalf("draft-pr gate: merges %+v title %q, want no merge and a Conventional Commit title", h.forge.Merges, h.forge.PRs[0].Title)
	}

	h = newCoHarness(epicPR(gateReadyPR))
	openPR(h, func(p *supervisorforge.PRSummary) { p.Draft = true })
	wantKinds(t, h.tick(t))
	if !slices.Equal(h.gh.Ready, []int{7}) || len(h.forge.Merges) != 0 {
		t.Fatalf("ready-pr gate: ready=%v merges=%+v", h.gh.Ready, h.forge.Merges)
	}

	h = newCoHarness(epicPR(gateMergedPR))
	openPR(h, func(p *supervisorforge.PRSummary) { p.MergeStateStatus = "BLOCKED" })
	wantKinds(t, h.tick(t))
	if len(h.forge.Merges) != 0 {
		t.Fatalf("BLOCKED PR merged: %+v", h.forge.Merges)
	}
}

func TestUnknownTerminalGateNeverMerges(t *testing.T) {
	for _, gate := range []string{"", "merge"} {
		h := newCoHarness(epicPR(gate))
		openPR(h, nil)
		if _, err := h.rawTick(); err == nil {
			t.Fatalf("gate %q: want an error, got none", gate)
		}
		if len(h.forge.Merges) != 0 || len(h.git.Calls) != 0 {
			t.Fatalf("gate %q merged or pushed: %+v %v", gate, h.forge.Merges, h.git.Calls)
		}
	}
}

func TestActiveChangeIsArchivedAndPushedThenUnsyncedDeltasWake(t *testing.T) {
	h := newCoHarness(epicPR(gateMergedPR))
	openPR(h, nil)
	h.git.Active["origin/epic/e1|chg"] = true
	wantKinds(t, h.tick(t))
	if !slices.Equal(h.git.Calls, []string{"archive chg", "push epic/e1"}) || len(h.forge.Merges) != 0 {
		t.Fatalf("calls = %v merges = %+v, want archive+push and no merge this tick", h.git.Calls, h.forge.Merges)
	}
	if h.git.Opened != h.git.Closed {
		t.Fatalf("worktrees leaked: opened %d closed %d", h.git.Opened, h.git.Closed)
	}

	h = newCoHarness(epicPR(gateMergedPR))
	openPR(h, nil)
	h.git.Active["origin/epic/e1|chg"] = true
	h.git.ArchiveErr = &ArchiveRefusal{Reason: "delta-spec-unsynced", Detail: "forge/spec.md"}
	w := h.tick(t)
	wantKinds(t, w, WakeDeltaSpecUnsynced)
	if len(h.git.Calls) != 0 || len(h.forge.Merges) != 0 {
		t.Fatalf("unsynced deltas pushed or merged: %v %+v", h.git.Calls, h.forge.Merges)
	}
}

func TestArchiveOnlyPROnNonEpicHeadChecksPRHeadAndMerges(t *testing.T) {
	// When epic/<id> was already merged and deleted and the open PR is an
	// archive-only PR on another head, ChangeActive queries origin/<pr.HeadRef>
	// so the CLEAN archive PR reaches squash-merge.
	epic := CloseoutEpic{
		Epic: "e1", Stage: model.CloseoutPROpen, PRNumber: 7, TerminalGate: gateMergedPR, Change: "chg",
	}
	h := newCoHarness(epic)
	openPR(h, func(p *supervisorforge.PRSummary) { p.HeadRef = "openspec-archive/e1" })
	h.git.ActiveErr = map[string]error{"origin/epic/e1": errors.New("exit status 128: Not a valid object name origin/epic/e1")}
	wantKinds(t, h.tick(t))
	if !slices.Equal(h.git.ActiveChecks, []string{"origin/openspec-archive/e1"}) {
		t.Fatalf("ChangeActive refs = %v, want [origin/openspec-archive/e1]", h.git.ActiveChecks)
	}
	if len(h.forge.Merges) != 1 || h.forge.Merges[0].Number != 7 || h.forge.Merges[0].HeadSHA != coHead {
		t.Fatalf("merges = %+v, want #7 squash-merged at %s", h.forge.Merges, coHead)
	}

	// If the change is still active on that non-epic PR head, archiving opens
	// and pushes the PR's head ref rather than epic/<id>.
	h = newCoHarness(epic)
	openPR(h, func(p *supervisorforge.PRSummary) { p.HeadRef = "openspec-archive/e1" })
	h.git.Active["origin/openspec-archive/e1|chg"] = true
	wantKinds(t, h.tick(t))
	if !slices.Equal(h.git.OpenedRefs, []string{"origin/openspec-archive/e1"}) ||
		!slices.Equal(h.git.Calls, []string{"archive chg", "push openspec-archive/e1"}) {
		t.Fatalf("opened=%v calls=%v, want origin/openspec-archive/e1 archive+push", h.git.OpenedRefs, h.git.Calls)
	}
}

// @spec-ref: openspec/specs/lotan/worker/execution/spec.md#Build `merged-pr` and epic closeout squash-merge directly when mergeable and use merge-only sync when required
// @spec-drift-reviewed: lotan-x98c4
func TestBranchSyncMergesIsCappedAndConflictAbortsIntoAWake(t *testing.T) {
	status := func(mergeable, state string) func(*supervisorforge.PRSummary) {
		return func(p *supervisorforge.PRSummary) { p.Mergeable, p.MergeStateStatus = mergeable, state }
	}
	// Only a dirty or conflicting PR is synced, by a merge and a plain push;
	// a CLEAN or BEHIND one squash-merges directly.
	for name, mut := range map[string]func(*supervisorforge.PRSummary){
		"dirty":            status("MERGEABLE", "DIRTY"),
		"conflicting":      status("CONFLICTING", "DIRTY"),
		"conflicting only": status("conflicting", "BLOCKED"),
	} {
		h := newCoHarness(epicPR(gateMergedPR))
		openPR(h, mut)
		wantKinds(t, h.tick(t))
		if !slices.Equal(h.git.Calls, []string{"merge origin/main", "push epic/e1"}) {
			t.Fatalf("%s: calls = %v", name, h.git.Calls)
		}
		if len(h.forge.Merges) != 0 {
			t.Fatalf("%s: squash-merged before the sync reached CI: %+v", name, h.forge.Merges)
		}
	}

	// A BEHIND (but MERGEABLE) PR is never synced; it squash-merges directly.
	for _, state := range []string{"BEHIND", "behind"} {
		h := newCoHarness(epicPR(gateMergedPR))
		openPR(h, status("MERGEABLE", state))
		wantKinds(t, h.tick(t))
		if len(h.git.Calls) != 0 || len(h.forge.Merges) != 1 {
			t.Fatalf("%s: calls = %v merges = %+v, want direct squash-merge and no sync", state, h.git.Calls, h.forge.Merges)
		}
	}

	// A conflict wakes without pushing.
	h := newCoHarness(epicPR(gateMergedPR))
	openPR(h, status("MERGEABLE", "DIRTY"))
	h.git.Merge = MergeResult{Conflict: true, Files: []string{"a.go"}}
	wantKinds(t, h.tick(t), WakeMergeConflict)
	if slices.Contains(h.git.Calls, "push epic/e1") {
		t.Fatalf("conflicting merge was pushed: %v", h.git.Calls)
	}

	// After max_rebase_rounds merges no worktree is opened and the wake
	// escalates.
	h = newCoHarness(epicPR(gateMergedPR))
	openPR(h, status("MERGEABLE", "DIRTY"))
	maxRounds := h.cfg.Closeout.MaxRebaseRounds
	for range maxRounds {
		wantKinds(t, h.tick(t))
	}
	if h.git.Opened != maxRounds {
		t.Fatalf("opened %d worktrees for %d rounds", h.git.Opened, maxRounds)
	}
	w := h.tick(t)
	wantKinds(t, w, WakeMergeConflict)
	if w[0].Severity != WakeEscalate || h.git.Opened != maxRounds {
		t.Fatalf("capped merge sync: severity %s, opened %d, want escalate and %d", w[0].Severity, h.git.Opened, maxRounds)
	}
}

// TestTrainHeldEpicPRIsLeftAloneWithoutEscalating pins that a PR the release
// train intentionally holds (any PR under a release hold, a capability PR in
// patch-only) raises no closeout wake: the Release Train view shows it held.
func TestTrainHeldEpicPRIsLeftAloneWithoutEscalating(t *testing.T) {
	conflicting := func(title string) func(*supervisorforge.PRSummary) {
		return func(p *supervisorforge.PRSummary) {
			p.Title, p.Mergeable, p.MergeStateStatus = title, "CONFLICTING", "DIRTY"
		}
	}
	for name, tc := range map[string]struct {
		mode     string
		hold     bool
		title    string
		files    []string
		unsynced bool
		want     []string
	}{
		"release hold":                   {mode: "accepting-capabilities", hold: true, title: "fix: x"},
		"patch-only capability":          {mode: "patch-only", title: "feat: x"},
		"patch-only capability unsynced": {mode: "patch-only", title: "feat: x", unsynced: true},
		"patch-only patch-safe":          {mode: "patch-only", title: "fix: x", want: []string{WakeMergeConflict}},
		"patch-only feat over docs only": {mode: "patch-only", title: "feat: x", files: []string{"docs/x.md"}, want: []string{WakeMergeConflict}},
		"accepting capability":           {mode: "accepting-capabilities", title: "feat: x", want: []string{WakeMergeConflict}},
		"no train known (local source)":  {title: "feat: x", want: []string{WakeMergeConflict}},
	} {
		t.Run(name, func(t *testing.T) {
			epic := epicPR(gateMergedPR)
			epic.TrainMode, epic.ReleaseHold = tc.mode, tc.hold
			h := newCoHarness(epic)
			openPR(h, conflicting(tc.title))
			if tc.files != nil {
				h.forge.Files[7] = tc.files
			}
			h.git.Merge = MergeResult{Conflict: true, Files: []string{"a.go"}}
			if tc.unsynced {
				h.git.Active["origin/epic/e1|chg"] = true
				h.git.ArchiveErr = &ArchiveRefusal{Reason: "delta-spec-unsynced", Detail: "spec.md"}
			}
			wantKinds(t, h.tick(t), tc.want...)
			if len(h.forge.Merges) != 0 {
				t.Fatalf("merged a conflicting PR: %+v", h.forge.Merges)
			}
		})
	}
}

func TestRedCIWakesOncePerHeadAndEscalatesPastFixRounds(t *testing.T) {
	h := newCoHarness(epicPR(gateMergedPR))
	openPR(h, nil)
	h.gh.CI[coHead] = model.CiFailure
	w := h.tick(t)
	wantKinds(t, w, WakeCIRed)
	if w[0].Severity != WakeActionable || factInt(w[0], "fix_round") != 1 || len(h.forge.Merges) != 0 {
		t.Fatalf("first red: %+v", w)
	}
	// Repeat ticks on the same head neither re-wake nor count another round.
	wantKinds(t, h.tick(t))

	// Each distinct red head is a new fix round; the one past max_fix_rounds
	// escalates.
	maxRounds := h.cfg.Closeout.MaxFixRounds
	for round := 2; round <= maxRounds+1; round++ {
		sha := fmt.Sprintf("%040d", round)
		h.forge.PRs[0].HeadSHA = sha
		h.gh.CI[sha] = model.CiFailure
		w = h.tick(t)
		wantKinds(t, w, WakeCIRed)
		wantSev := WakeActionable
		if round > maxRounds {
			wantSev = WakeEscalate
		}
		if factInt(w[0], "fix_round") != round || w[0].Severity != wantSev {
			t.Fatalf("round %d: fix_round %v severity %s, want severity %s", round, w[0].Facts["fix_round"], w[0].Severity, wantSev)
		}
	}
	if len(h.forge.Merges) != 0 {
		t.Fatalf("red PR merged: %+v", h.forge.Merges)
	}

	for _, ci := range []model.CiState{model.CiPending, model.CiUnknown} {
		h = newCoHarness(epicPR(gateMergedPR))
		openPR(h, nil)
		h.gh.CI[coHead] = ci
		wantKinds(t, h.tick(t))
		if len(h.forge.Merges) != 0 {
			t.Fatalf("CI %s: merged %+v", ci, h.forge.Merges)
		}
	}
}

func releaseEpic(merge string) CloseoutEpic {
	return CloseoutEpic{
		Epic: "e1", Stage: model.CloseoutAwaitingReleasePR, ReleaseMode: "release-please", ReleasePRMerge: merge, ReleasePRNumber: 9,
	}
}

func openReleasePR(h *coHarness) {
	h.forge.PRs = append(h.forge.PRs, supervisorforge.PRSummary{
		Number: 9, HeadRef: "release-please--branches--main", BaseRef: "main", HeadSHA: coHead,
		Title: "chore(main): release 0.14.1", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
	})
}

func TestMajorReleasePleasePRIsNeverAutoMerged(t *testing.T) {
	h := newCoHarness(releaseEpic("auto"))
	openReleasePR(h)
	h.forge.PRs[len(h.forge.PRs)-1].Title = "chore(main): release 1.0.0"
	h.gh.CI[coHead] = model.CiSuccess
	w := h.tick(t)
	wantKinds(t, w, WakeReleasePRApproval)
	if len(h.forge.Merges) != 0 {
		t.Fatalf("major release merged automatically: %+v", h.forge.Merges)
	}
}

func TestReleasePleasePRIsNudgedOnceThenMergedWhenGreen(t *testing.T) {
	h := newCoHarness(releaseEpic("auto"))
	openReleasePR(h)
	wantKinds(t, h.tick(t)) // first sight: CI not started, under 60s
	if len(h.forge.Closed) != 0 {
		t.Fatalf("nudged before 60s: %v", h.forge.Closed)
	}
	h.now = h.now.Add(61 * time.Second)
	wantKinds(t, h.tick(t))
	if !slices.Equal(h.forge.Closed, []int{9}) || !slices.Equal(h.forge.Reopened, []int{9}) {
		t.Fatalf("closed %v reopened %v, want one nudge of #9", h.forge.Closed, h.forge.Reopened)
	}
	// The fake removes a closed PR; put it back as GitHub would reopen it,
	// CI still not started. It must not be nudged a second time.
	openReleasePR(h)
	h.now = h.now.Add(61 * time.Second)
	wantKinds(t, h.tick(t))
	h.now = h.now.Add(61 * time.Second)
	wantKinds(t, h.tick(t))
	if !slices.Equal(h.forge.Closed, []int{9}) || !slices.Equal(h.forge.Reopened, []int{9}) {
		t.Fatalf("closed %v reopened %v, want still exactly one nudge of #9", h.forge.Closed, h.forge.Reopened)
	}
	h.gh.CI[coHead] = model.CiSuccess
	wantKinds(t, h.tick(t))
	if len(h.forge.Merges) != 1 || h.forge.Merges[0].Number != 9 || h.forge.Merges[0].HeadSHA != coHead {
		t.Fatalf("merges = %+v, want #9 at head", h.forge.Merges)
	}
}

func TestReleasePleasePRMergeGateAcceptsCleanAndBehindOnly(t *testing.T) {
	for state, wantMerge := range map[string]bool{
		"CLEAN": true, "BEHIND": true, "behind": true,
		"BLOCKED": false, "UNSTABLE": false, "UNKNOWN": false, "DIRTY": false, "": false,
	} {
		h := newCoHarness(releaseEpic("auto"))
		openReleasePR(h)
		h.forge.PRs[len(h.forge.PRs)-1].MergeStateStatus = state
		h.gh.CI[coHead] = model.CiSuccess
		wantKinds(t, h.tick(t))
		if got := len(h.forge.Merges) == 1; got != wantMerge {
			t.Fatalf("state %q: merges = %+v, want merged=%v", state, h.forge.Merges, wantMerge)
		}
	}
}

func TestReleasePRWaitsForAHumanWhenNotAutoAndWakesOnFailure(t *testing.T) {
	h := newCoHarness(releaseEpic("human"))
	openReleasePR(h)
	h.gh.CI[coHead] = model.CiSuccess
	w := h.tick(t)
	wantKinds(t, w, WakeReleasePRApproval)
	if w[0].Severity != WakeApproval || len(h.forge.Merges) != 0 {
		t.Fatalf("human release merge: %+v merges %+v", w, h.forge.Merges)
	}

	h = newCoHarness(releaseEpic("auto"))
	openReleasePR(h)
	h.gh.CI[coHead] = model.CiFailure
	wantKinds(t, h.tick(t), WakeReleaseFailed)

	// An unrelated green Release Please PR is not the scheduler's: untouched.
	h = newCoHarness(releaseEpic("auto"))
	openReleasePR(h)
	h.forge.PRs[0].Number = 11
	h.gh.CI[coHead] = model.CiSuccess
	wantKinds(t, h.tick(t))
	if len(h.forge.Merges) != 0 {
		t.Fatalf("unrelated release PR merged: %+v", h.forge.Merges)
	}

	// Stages that name no release PR, and a release hold, act on nothing.
	for _, mod := range []func(*CloseoutEpic){
		func(e *CloseoutEpic) { e.Stage = model.CloseoutAwaitingRelease },
		func(e *CloseoutEpic) { e.ReleasePRNumber = 0 },
		func(e *CloseoutEpic) { e.ReleaseHold = true },
	} {
		e := releaseEpic("auto")
		mod(&e)
		h = newCoHarness(e)
		openReleasePR(h)
		h.gh.CI[coHead] = model.CiSuccess
		wantKinds(t, h.tick(t))
		if len(h.forge.Merges) != 0 {
			t.Fatalf("%+v merged %+v", e, h.forge.Merges)
		}
	}

	// No Release Please PR is a non-releasing change: quiet.
	h = newCoHarness(releaseEpic("auto"))
	wantKinds(t, h.tick(t))

	h = newCoHarness(CloseoutEpic{Epic: "e1", Stage: model.CloseoutReleaseFailed, Detail: "publish failed", ReleaseRunURL: "https://x/run/1"})
	wantKinds(t, h.tick(t), WakeReleaseFailed)
}

func TestResearchEpicClosesDirectlyOrThroughAnArchivePR(t *testing.T) {
	research := CloseoutEpic{Epic: "r1", Research: true, Change: "chg", TerminalGate: gateMergedPR}

	h := newCoHarness(research)
	wantKinds(t, h.tick(t))
	if !slices.Equal(h.src.Closed, []string{"r1"}) {
		t.Fatalf("closed = %v, want r1", h.src.Closed)
	}

	// Change still active on origin/main: archive on a PR, do not close yet.
	h = newCoHarness(research)
	h.git.Active["origin/main|chg"] = true
	wantKinds(t, h.tick(t))
	if !slices.Equal(h.git.Calls, []string{"archive chg", "publish openspec-archive/chg"}) || len(h.src.Closed) != 0 {
		t.Fatalf("calls %v closed %v", h.git.Calls, h.src.Closed)
	}

	// Its archive PR is then driven to a --match-head-commit merge.
	h = newCoHarness(research)
	h.git.Active["origin/main|chg"] = true
	openPR(h, func(p *supervisorforge.PRSummary) { p.HeadRef = "openspec-archive/chg" })
	wantKinds(t, h.tick(t))
	if len(h.forge.Merges) != 1 || len(h.git.Calls) != 0 {
		t.Fatalf("archive PR: merges %+v calls %v", h.forge.Merges, h.git.Calls)
	}

	// auto_close_research_epics = false surfaces it once and acts on nothing.
	h = newCoHarness(research)
	h.cfg.Closeout.AutoCloseResearchEpics = false
	wantKinds(t, h.tick(t), WakeResearchEpicOpen)
	if len(h.src.Closed) != 0 {
		t.Fatalf("closed with auto-close off: %v", h.src.Closed)
	}
}

func TestAcceptanceGateHoldsTheEpicMergeAfterArchiveAndSync(t *testing.T) {
	const other = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	accEpic := func(stage model.CloseoutStage, status acceptance.Status, headSHA, waived string) CloseoutEpic {
		e := epicPR(gateMergedPR)
		e.Stage, e.AcceptanceRequired, e.AcceptanceStatus, e.AcceptanceHeadSHA, e.AcceptanceWaivedSHA = stage, true, status, headSHA, waived
		return e
	}

	// While acceptance runs the change is still archived onto the branch
	// first, and the merge waits.
	h := newCoHarness(accEpic(model.CloseoutAcceptanceRunning, acceptance.StatusRunning, coHead, ""))
	openPR(h, nil)
	h.git.Active["origin/epic/e1|chg"] = true
	wantKinds(t, h.tick(t))
	if !slices.Equal(h.git.Calls, []string{"archive chg", "push epic/e1"}) || len(h.forge.Merges) != 0 {
		t.Fatalf("calls = %v merges = %+v, want archive+push and no merge", h.git.Calls, h.forge.Merges)
	}

	// A dirty branch is synced with origin/main before acceptance is judged.
	h = newCoHarness(accEpic(model.CloseoutAcceptanceRemediating, acceptance.StatusRemediating, coHead, ""))
	openPR(h, func(p *supervisorforge.PRSummary) { p.MergeStateStatus = "DIRTY" })
	wantKinds(t, h.tick(t))
	if !slices.Equal(h.git.Calls, []string{"merge origin/main", "push epic/e1"}) || len(h.forge.Merges) != 0 {
		t.Fatalf("calls = %v merges = %+v, want merge-sync and no merge", h.git.Calls, h.forge.Merges)
	}

	// A behind (but mergeable) branch is not synced: it just waits for
	// acceptance, and merges once acceptance passed at the head.
	h = newCoHarness(accEpic(model.CloseoutAcceptanceRemediating, acceptance.StatusRemediating, coHead, ""))
	openPR(h, func(p *supervisorforge.PRSummary) { p.MergeStateStatus = "BEHIND" })
	wantKinds(t, h.tick(t))
	if len(h.git.Calls) != 0 || len(h.forge.Merges) != 0 {
		t.Fatalf("calls = %v merges = %+v, want no sync and no merge while remediating", h.git.Calls, h.forge.Merges)
	}
	h = newCoHarness(accEpic(model.CloseoutPROpen, acceptance.StatusPassed, coHead, ""))
	openPR(h, func(p *supervisorforge.PRSummary) { p.MergeStateStatus = "BEHIND" })
	wantKinds(t, h.tick(t))
	if len(h.git.Calls) != 0 || len(h.forge.Merges) != 1 {
		t.Fatalf("calls = %v merges = %+v, want direct merge without sync", h.git.Calls, h.forge.Merges)
	}

	// Green and clean never merges unless acceptance passed or was waived at
	// exactly the PR head.
	for name, tc := range map[string]struct {
		e     CloseoutEpic
		merge bool
	}{
		"pending":          {accEpic(model.CloseoutPROpen, acceptance.StatusPending, coHead, ""), false},
		"passed elsewhere": {accEpic(model.CloseoutPROpen, acceptance.StatusPassed, other, ""), false},
		"waived elsewhere": {accEpic(model.CloseoutPROpen, acceptance.StatusWaived, other, other), false},
		"passed at head":   {accEpic(model.CloseoutPROpen, acceptance.StatusPassed, coHead, ""), true},
		"waived at head":   {accEpic(model.CloseoutPROpen, acceptance.StatusWaived, coHead, coHead), true},
	} {
		h := newCoHarness(tc.e)
		openPR(h, nil)
		wantKinds(t, h.tick(t))
		if got := len(h.forge.Merges) == 1; got != tc.merge {
			t.Fatalf("%s: merges = %+v, want merged=%v", name, h.forge.Merges, tc.merge)
		}
	}

	// Escalated acceptance wakes even before the PR is open, and never merges.
	h = newCoHarness(accEpic(model.CloseoutAcceptanceEscalated, acceptance.StatusEscalated, coHead, ""))
	w := h.tick(t)
	wantKinds(t, w, WakeAcceptanceEscalated)
	if w[0].Severity != WakeEscalate {
		t.Fatalf("escalated wake severity = %s, want escalate", w[0].Severity)
	}
	openPR(h, nil)
	if w, err := h.rawTick(); err != nil {
		t.Fatal(err)
	} else {
		wantKinds(t, w, WakeAcceptanceEscalated)
	}
	if len(h.forge.Merges) != 0 {
		t.Fatalf("escalated acceptance merged: %+v", h.forge.Merges)
	}
}

type countingCloseoutForge struct {
	*supervisorforge.FakeClient
	listCalls map[string]int
	listErr   error
}

func (f *countingCloseoutForge) ListOpenPRs(ctx context.Context, repo string, authors, labels []string) ([]supervisorforge.PRSummary, error) {
	if f.listCalls == nil {
		f.listCalls = map[string]int{}
	}
	f.listCalls[repo]++
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.FakeClient.ListOpenPRs(ctx, repo, authors, labels)
}

func TestCloseoutFlowDeduplicatesListOpenPRsPerRepo(t *testing.T) {
	e1 := CloseoutEpic{Repo: "/repoA", Epic: "e1", Stage: model.CloseoutPROpen, Branch: "epic/e1", PRNumber: 1, TerminalGate: gateMergedPR}
	e2 := CloseoutEpic{Repo: "/repoA", Epic: "e2", Stage: model.CloseoutPROpen, Branch: "epic/e2", PRNumber: 2, TerminalGate: gateMergedPR}
	e3 := CloseoutEpic{Repo: "/repoB", Epic: "e3", Stage: model.CloseoutPROpen, Branch: "epic/e3", PRNumber: 3, TerminalGate: gateMergedPR}
	h := newCoHarness(e1)
	h.src.List = []CloseoutEpic{e1, e2, e3}
	cf := &countingCloseoutForge{FakeClient: h.forge}
	cf.PRs = []supervisorforge.PRSummary{
		{Number: 1, HeadRef: "epic/e1", BaseRef: "main", HeadSHA: coHead, Title: "feat: one", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 2, HeadRef: "epic/e2", BaseRef: "main", HeadSHA: coHead, Title: "feat: two", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		{Number: 3, HeadRef: "epic/e3", BaseRef: "main", HeadSHA: coHead, Title: "feat: three", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
	}
	cf.Files[1] = []string{"a.go"}
	cf.Files[2] = []string{"b.go"}
	cf.Files[3] = []string{"c.go"}
	h.gh.CI[coHead] = model.CiSuccess

	w, err := h.flow.Tick(context.Background(), Env{
		Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, Forge: cf, Counters: h.counters,
	})
	if err != nil || len(w) != 0 {
		t.Fatalf("tick = %+v err=%v", w, err)
	}
	if cf.listCalls["/repoA"] != 1 || cf.listCalls["/repoB"] != 1 {
		t.Fatalf("ListOpenPRs calls = %v, want 1 per repo", cf.listCalls)
	}
	if len(cf.Merges) != 3 {
		t.Fatalf("merges = %+v, want all 3 epics driven", cf.Merges)
	}
}

func TestCloseoutFlowStopsCleanlyAndBacksOffOnRateLimit(t *testing.T) {
	e1 := CloseoutEpic{Repo: "/repoA", Epic: "e1", Stage: model.CloseoutPROpen, Branch: "epic/e1", PRNumber: 1, TerminalGate: gateMergedPR}
	e2 := CloseoutEpic{Repo: "/repoB", Epic: "e2", Stage: model.CloseoutPROpen, Branch: "epic/e2", PRNumber: 2, TerminalGate: gateMergedPR}
	h := newCoHarness(e1)
	h.src.List = []CloseoutEpic{e1, e2}
	cf := &countingCloseoutForge{
		FakeClient: h.forge,
		listErr:    &supervisorforge.RateLimitError{RetryAfter: 5 * time.Minute, Err: errors.New("quota")},
	}

	// unobserved collects what each tick reports it could not observe, so
	// level pruning leaves escalations alone while the flow backs off.
	var unobserved []string
	env := func() Env {
		unobserved = nil
		return Env{
			Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, Forge: cf, Counters: h.counters,
			Unobserved: func(repo string) { unobserved = append(unobserved, repo) },
		}
	}

	// Tick 1: rate limit on repoA stops the tick cleanly without touching repoB.
	w, err := h.flow.Tick(context.Background(), env())
	if err != nil || len(w) != 0 {
		t.Fatalf("rate-limited tick = %+v err=%v, want nil, nil", w, err)
	}
	if !slices.Contains(unobserved, "") {
		t.Fatalf("rate-limited tick reported unobserved %q, want the whole flow", unobserved)
	}
	if cf.listCalls["/repoA"] != 1 || cf.listCalls["/repoB"] != 0 {
		t.Fatalf("calls after rate limit = %v, want repoA=1 repoB=0", cf.listCalls)
	}

	// Tick 2 (within backoff window): skipped entirely.
	h.now = h.now.Add(2 * time.Minute)
	if _, err := h.flow.Tick(context.Background(), env()); err != nil {
		t.Fatalf("backed-off tick err = %v", err)
	}
	if cf.listCalls["/repoA"] != 1 || !slices.Contains(unobserved, "") {
		t.Fatalf("calls during backoff = %v (unobserved %q), want unchanged and the whole flow unobserved", cf.listCalls, unobserved)
	}

	// Tick 3 (past backoff window): resumes normally.
	h.now = h.now.Add(4 * time.Minute)
	cf.listErr = nil
	if _, err := h.flow.Tick(context.Background(), env()); err != nil {
		t.Fatalf("resumed tick err = %v", err)
	}
	if cf.listCalls["/repoA"] != 2 || cf.listCalls["/repoB"] != 1 || len(unobserved) != 0 {
		t.Fatalf("calls after resume = %v (unobserved %q), want repoA=2 repoB=1, all observed", cf.listCalls, unobserved)
	}
}

func TestCloseoutSkipsOwnedPRMergeAndContinuesSyncAndTracking(t *testing.T) {
	t.Run("listed integration PR syncs but skips merge while unlisted PR merges", func(t *testing.T) {
		eOwned := epicPR(gateMergedPR)
		eOwned.PRNumber = 7
		eOwned.Change = ""
		eOwned.ReleaseOwnerHeld = true
		eOwned.ReleaseOwnerPRs = []int{7}

		eOther := CloseoutEpic{
			Epic: "e2", Stage: model.CloseoutPROpen, Branch: "epic/e2", PRNumber: 8,
			TerminalGate: gateMergedPR, ReleaseOwnerHeld: true, ReleaseOwnerPRs: []int{7},
		}
		h := newCoHarness(eOwned)
		h.src.List = []CloseoutEpic{eOwned, eOther}
		h.forge.PRs = []supervisorforge.PRSummary{
			{Number: 7, HeadRef: "epic/e1", BaseRef: "main", HeadSHA: coHead, Title: "feat: owned", Mergeable: "CONFLICTING", MergeStateStatus: "DIRTY"},
			{Number: 8, HeadRef: "epic/e2", BaseRef: "main", HeadSHA: coHead, Title: "feat: other", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN"},
		}
		h.forge.Files[7] = []string{"internal/x.go"}
		h.forge.Files[8] = []string{"internal/y.go"}
		h.gh.CI[coHead] = model.CiSuccess

		// Tick 1: owned PR conflicts -> branch sync still runs; unlisted PR #8 merges.
		wantKinds(t, h.tick(t))
		if !slices.Contains(h.git.Calls, "push epic/e1") {
			t.Fatalf("git calls = %v, want branch sync push for owned PR #7", h.git.Calls)
		}
		if len(h.forge.Merges) != 1 || h.forge.Merges[0].Number != 8 {
			t.Fatalf("merges = %+v, want only unlisted PR #8 merged", h.forge.Merges)
		}

		// Tick 2: owned PR is now CLEAN and green -> merge is skipped.
		h.forge.PRs[0].Mergeable, h.forge.PRs[0].MergeStateStatus = "MERGEABLE", "CLEAN"
		h.forge.Merges = nil
		wantKinds(t, h.tick(t))
		if len(h.forge.Merges) != 0 {
			t.Fatalf("merges = %+v, want owned PR #7 not merged while admin owns release", h.forge.Merges)
		}
	})

	t.Run("release-please PR nudges and raises approval wake but skips auto merge", func(t *testing.T) {
		e := CloseoutEpic{
			Epic: "e1", Stage: model.CloseoutAwaitingReleasePR, ReleaseMode: "release-please",
			ReleasePRMerge: "auto", ReleasePRNumber: 20, ReleaseOwnerHeld: true,
		}
		rp := supervisorforge.PRSummary{
			Number: 20, HeadRef: "release-please--branches--main", BaseRef: "main", HeadSHA: coHead,
			Title: "chore(main): release 1.2.3", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN",
			URL: "https://example.test/pull/20",
		}
		h := newCoHarness(e)
		h.forge.PRs = []supervisorforge.PRSummary{rp}
		h.gh.CI[coHead] = model.CiUnknown

		// First seen, then after nudge threshold: CI nudge still fires.
		wantKinds(t, h.tick(t))
		h.now = h.now.Add(2 * time.Minute)
		wantKinds(t, h.tick(t))
		if len(h.forge.Closed) != 1 || len(h.forge.Reopened) != 1 {
			t.Fatalf("closed=%v reopened=%v, want one CI nudge while admin owns release", h.forge.Closed, h.forge.Reopened)
		}

		// The fake removes a closed PR; put it back as GitHub would reopen it.
		h.forge.PRs = []supervisorforge.PRSummary{rp}
		// CI turns green: auto merge is skipped while admin owns the release.
		h.gh.CI[coHead] = model.CiSuccess
		wantKinds(t, h.tick(t))
		if len(h.forge.Merges) != 0 {
			t.Fatalf("merges = %+v, want Release Please PR #20 not merged while admin owns release", h.forge.Merges)
		}

		// Human merge policy still raises its approval wake.
		h.src.List[0].ReleasePRMerge = "human"
		wantKinds(t, h.tick(t), WakeReleasePRApproval)
	})
}

// TestReleasePRWaitCountsFromTheFirstSightOfItsHead pins that a Release Please
// PR waiting for a person whose head moves (a merge to the base) restarts the
// CI wait: the new head's pending CI is no stuck release until it has waited
// the full release_please_wait_minutes itself.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestReleasePRWaitCountsFromTheFirstSightOfItsHead(t *testing.T) {
	h := newCoHarness(releaseEpic("human"))
	openReleasePR(h)
	h.gh.CI[coHead] = model.CiSuccess
	wantKinds(t, h.tick(t), WakeReleasePRApproval)
	// An hour later a merge to main moves the head; its CI is pending.
	h.now = h.now.Add(time.Hour)
	const next = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	h.forge.PRs[len(h.forge.PRs)-1].HeadSHA = next
	h.gh.CI[next] = model.CiPending
	wantKinds(t, h.tick(t))
	h.now = h.now.Add(time.Duration(h.cfg.Closeout.ReleasePleaseWaitMins)*time.Minute + time.Second)
	wantKinds(t, h.tick(t), WakeReleaseFailed)
}

// TestStuckReleaseWakesAreSev1 pins that a closeout release-failed wake, for a
// failed release run or a Release Please PR whose CI failed, blocks
// everything behind it and so classifies sev1 with an impact.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestStuckReleaseWakesAreSev1(t *testing.T) {
	pr := newCoHarness(releaseEpic("auto"))
	openReleasePR(pr)
	pr.gh.CI[coHead] = model.CiFailure
	run := newCoHarness(CloseoutEpic{Epic: "e1", Stage: model.CloseoutReleaseFailed, Detail: "publish failed", ReleaseRunURL: "https://x/run/1"})
	for name, h := range map[string]*coHarness{"release PR": pr, "release run": run} {
		w := h.tick(t)
		wantKinds(t, w, WakeReleaseFailed)
		if sev, atRisk, impact := Classify(CloseoutFlowName, w[0].Kind, w[0].Severity, w[0].Facts); sev != Sev1 || !slices.Equal(atRisk, []string{AtRiskRelease}) || impact == "" {
			t.Errorf("%s: Classify = %s %v %q, want sev1 with the release at risk and an impact", name, sev, atRisk, impact)
		}
	}
}

// TestReleasePRInProgressWaitIsSev2UntilHangCeilingOrFailure pins that a
// Release Please PR whose CI is merely still running past
// release_please_wait_minutes classifies sev2 (non-blocking), while actual CI
// failure or a hang past the 30-minute ceiling escalates to sev1 (blocking)
// with a distinct dedup key on the same PR subject, and green CI clears it.
//
// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Severity-tiered supervisor escalations with self-closing causes and answer memory
func TestReleasePRInProgressWaitIsSev2UntilHangCeilingOrFailure(t *testing.T) {
	t.Run("pending past wait is sev2 then escalates to sev1 past hang ceiling", func(t *testing.T) {
		h := newCoHarness(releaseEpic("auto"))
		openReleasePR(h)
		h.gh.CI[coHead] = model.CiPending
		wantKinds(t, h.tick(t))

		// Past the 5-minute wait window but under the 30-minute ceiling: sev2.
		h.now = h.now.Add(time.Duration(h.cfg.Closeout.ReleasePleaseWaitMins)*time.Minute + time.Second)
		pending := h.tick(t)
		wantKinds(t, pending, WakeReleaseFailed)
		sev, atRisk, impact := Classify(CloseoutFlowName, pending[0].Kind, pending[0].Severity, pending[0].Facts)
		if sev != Sev2 || !slices.Equal(atRisk, []string{AtRiskRelease}) || impact == "" {
			t.Fatalf("pending past wait: Classify = %s %v %q, want sev2 with release at risk and impact", sev, atRisk, impact)
		}
		if blocking, _ := pending[0].Facts[FactBlocking].(bool); blocking {
			t.Fatalf("pending past wait: FactBlocking = true, want false")
		}

		// Still under the 30-minute ceiling at 28m: remains deduplicated on the
		// pending key (no sev1 escalation yet).
		h.now = h.now.Add(23 * time.Minute)
		wantKinds(t, h.tick(t))

		// Past the 30-minute hang ceiling: escalates to sev1 with a distinct dedup key on the same subject.
		h.now = h.now.Add(2 * time.Minute)
		hung := h.tick(t)
		wantKinds(t, hung, WakeReleaseFailed)
		hSev, hRisk, hImpact := Classify(CloseoutFlowName, hung[0].Kind, hung[0].Severity, hung[0].Facts)
		if hSev != Sev1 || !slices.Equal(hRisk, []string{AtRiskRelease}) || hImpact == "" {
			t.Fatalf("past hang ceiling: Classify = %s %v %q, want sev1 with release at risk and impact", hSev, hRisk, hImpact)
		}
		if hung[0].DedupKey == pending[0].DedupKey {
			t.Fatalf("hang ceiling reused pending dedup key %q", hung[0].DedupKey)
		}
		pendingSubj := Subject(CloseoutFlowName, pending[0].Kind, pending[0].Repo, pending[0].Target, pending[0].Facts)
		hungSubj := Subject(CloseoutFlowName, hung[0].Kind, hung[0].Repo, hung[0].Target, hung[0].Facts)
		if pendingSubj != hungSubj {
			t.Fatalf("subjects differ: pending=%q hung=%q", pendingSubj, hungSubj)
		}
		if worse, _ := Worse(NewSnapshot(sev, atRisk, pending[0].Facts), NewSnapshot(hSev, hRisk, hung[0].Facts)); !worse {
			t.Fatalf("Worse(sev2 pending, sev1 hung) = false, want true")
		}
	})

	t.Run("unknown CI past wait is sev2 and failed CI upgrades immediately to sev1", func(t *testing.T) {
		h := newCoHarness(releaseEpic("auto"))
		openReleasePR(h)
		h.gh.CI[coHead] = model.CiUnknown
		wantKinds(t, h.tick(t))

		// Advance past 60s nudge, put PR back as GitHub reopens it, then past 5m wait.
		h.now = h.now.Add(2 * time.Minute)
		wantKinds(t, h.tick(t))
		openReleasePR(h)
		h.now = h.now.Add(time.Duration(h.cfg.Closeout.ReleasePleaseWaitMins) * time.Minute)
		pending := h.tick(t)
		wantKinds(t, pending, WakeReleaseFailed)
		if sev, _, _ := Classify(CloseoutFlowName, pending[0].Kind, pending[0].Severity, pending[0].Facts); sev != Sev2 {
			t.Fatalf("unknown past wait: Classify = %s, want sev2", sev)
		}

		// Actual CI failure immediately escalates to sev1.
		h.gh.CI[coHead] = model.CiFailure
		failed := h.tick(t)
		wantKinds(t, failed, WakeReleaseFailed)
		if sev, _, _ := Classify(CloseoutFlowName, failed[0].Kind, failed[0].Severity, failed[0].Facts); sev != Sev1 {
			t.Fatalf("failed CI: Classify = %s, want sev1", sev)
		}
		if failed[0].DedupKey == pending[0].DedupKey {
			t.Fatalf("failed CI reused pending dedup key %q", failed[0].DedupKey)
		}
	})

	t.Run("green CI during sev2 wait merges with no release-failed wake", func(t *testing.T) {
		h := newCoHarness(releaseEpic("auto"))
		openReleasePR(h)
		h.gh.CI[coHead] = model.CiPending
		wantKinds(t, h.tick(t))

		h.now = h.now.Add(time.Duration(h.cfg.Closeout.ReleasePleaseWaitMins)*time.Minute + time.Second)
		pending := h.tick(t)
		wantKinds(t, pending, WakeReleaseFailed)
		if sev, _, _ := Classify(CloseoutFlowName, pending[0].Kind, pending[0].Severity, pending[0].Facts); sev != Sev2 {
			t.Fatalf("pending past wait: Classify = %s, want sev2", sev)
		}

		h.gh.CI[coHead] = model.CiSuccess
		wantKinds(t, h.tick(t))
		if len(h.forge.Merges) != 1 {
			t.Fatalf("merges = %+v, want Release Please PR merged once CI turned green", h.forge.Merges)
		}
	})
}

func TestCloseoutNeverMergesRenovateBranch(t *testing.T) {
	h := newCoHarness(CloseoutEpic{
		Repo: coRepo, Epic: "fix-1", Stage: model.CloseoutPROpen,
		Branch: "renovate/postgres-19.x", PRNumber: 42, TerminalGate: gateMergedPR,
	})
	h.forge.PRs = []supervisorforge.PRSummary{{
		Number: 42, HeadRef: "renovate/postgres-19.x", BaseRef: "main", HeadSHA: coHead,
		Title: "chore(deps): update postgres to 19", Mergeable: "MERGEABLE", MergeStateStatus: "CLEAN", ChecksState: "SUCCESS",
	}}
	h.gh.CI[coHead] = model.CiSuccess

	wantKinds(t, h.tick(t))
	if len(h.forge.Merges) != 0 {
		t.Fatalf("closeout merged renovate PR: %+v, want no merge", h.forge.Merges)
	}
}
