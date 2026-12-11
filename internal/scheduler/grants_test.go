package scheduler

import (
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/events"
	"github.com/tehomio/lotan/internal/lifecycleconfig"
)

func effectiveGate(gate string, ready map[string]any) lifecycleconfig.Effective {
	var eff lifecycleconfig.Effective
	eff.TerminalGate.Value = gate
	eff.TerminalGate.ReadyForReview = ready
	return eff
}

func TestGrantsMergedPRSquashIsByteIdentical(t *testing.T) {
	for _, gitCfg := range []config.GitPolicy{config.DefaultGitPolicy(), {}} {
		if got := GrantsSentenceFor(effectiveGate("merged-pr", nil), gitCfg); got != config.GrantsSentence {
			t.Errorf("GrantsSentenceFor(merged-pr, %+v) = %q, want config.GrantsSentence", gitCfg, got)
		}
	}
	if got := GrantsSentenceFor(lifecycleconfig.Effective{}, config.DefaultGitPolicy()); got != config.GrantsSentence {
		t.Errorf("an Effective naming no gate = %q, want config.GrantsSentence", got)
	}
}

func TestGrantsMergedPRNamesANonSquashStrategy(t *testing.T) {
	gitCfg := config.DefaultGitPolicy()
	gitCfg.MergeStrategy = "rebase"
	got := GrantsSentenceFor(effectiveGate("merged-pr", nil), gitCfg)
	if !strings.HasPrefix(got, config.GrantsSentence) || !strings.Contains(got, "rebase") {
		t.Errorf("sentence = %q, want GrantsSentence plus the rebase strategy", got)
	}
}

func TestGrantsGatesShortOfAMergeForbidIt(t *testing.T) {
	forbidsMerge := regexp.MustCompile(`NEVER [^;,]*\bmerge`)
	for _, gate := range []string{"ready-pr", "draft-pr", "commit"} {
		t.Run(gate, func(t *testing.T) {
			got := GrantsSentenceFor(effectiveGate(gate, nil), config.DefaultGitPolicy())
			if strings.Contains(got, "merge your own PR") || !forbidsMerge.MatchString(got) {
				t.Errorf("sentence = %q, want a merge prohibition and no merge grant", got)
			}
			if !strings.Contains(got, "shachar ask") {
				t.Errorf("sentence = %q lost the shachar ask clause", got)
			}
		})
	}
	draft := GrantsSentenceFor(effectiveGate("draft-pr", nil), config.DefaultGitPolicy())
	ready := GrantsSentenceFor(effectiveGate("ready-pr", nil), config.DefaultGitPolicy())
	if draft == ready || !strings.Contains(draft, "DRAFT") || !strings.Contains(draft, "NEVER mark it ready") {
		t.Errorf("draft-pr sentence %q must differ from ready-pr and forbid marking ready", draft)
	}
}

func TestGrantsReadyPRCarriesTheDeclaredReadyForReviewConditions(t *testing.T) {
	got := GrantsSentenceFor(effectiveGate("ready-pr", map[string]any{
		"required_checks": []string{"unit-tests"},
		"reviewers":       []string{"alice"},
		"teams":           []string{"platform"},
		"labels":          []string{},
	}), config.DefaultGitPolicy())
	for _, want := range []string{"required checks: unit-tests", "reviewers: alice", "teams: platform"} {
		if !strings.Contains(got, want) {
			t.Errorf("sentence = %q, want it to contain %q", got, want)
		}
	}
	if strings.Contains(got, "labels:") {
		t.Errorf("sentence = %q names an empty labels condition", got)
	}
}

// lifecycleStub resolves to a fixed gate unless a gate:<token> label names one.
func lifecycleStub(def string, err error) LifecycleResolver {
	return func(labels []string) (lifecycleconfig.Effective, error) {
		if err != nil {
			return lifecycleconfig.Effective{}, err
		}
		gate := def
		for _, label := range labels {
			if token, ok := strings.CutPrefix(label, "gate:"); ok {
				gate = token
			}
		}
		return effectiveGate(gate, map[string]any{"reviewers": []string{"alice"}}), nil
	}
}

func TestGrantsClaimRecordsTheResolvedGateAndTheWorkerIsToldIt(t *testing.T) {
	s, _, p, report := claimRetryDrainsRig(t)
	s.Config.Worker.Command = []string{"pi", "--grants={grants}"}
	s.Lifecycle = lifecycleStub("merged-pr", nil)
	candidate := candidateFor("tevel-a1")
	candidate.Labels = []string{"gate:ready-pr"}

	ok, err := s.start(candidate, p, "rust", report)
	if err != nil || !ok {
		t.Fatalf("start = %v, %v (errors %v), want true, nil", ok, err, report.Errors)
	}

	claimed := findEvent(readJournal(t, s, "tevel-a1"), events.RunClaimed)
	if claimed == nil || claimed.Data[events.RunClaimedTerminalGateKey] != "ready-pr" {
		t.Fatalf("run.claimed = %+v, want terminal_gate ready-pr from the bead's gate label", claimed)
	}
	if state, err := s.Store.LoadRun("tevel-a1"); err != nil || state.TerminalGate != "ready-pr" {
		t.Errorf("folded TerminalGate = %q, %v, want ready-pr", state.TerminalGate, err)
	}
	spawns := fakeOf(t, s).Spawns
	if len(spawns) != 1 {
		t.Fatalf("spawns = %d, want 1", len(spawns))
	}
	want := "--grants=" + GrantsSentenceFor(effectiveGate("ready-pr", map[string]any{"reviewers": []string{"alice"}}), s.Config.Git)
	if !slices.Contains(spawns[0].Argv, want) {
		t.Errorf("worker argv %q lacks the ready-pr grants %q", spawns[0].Argv, want)
	}
}

func TestGrantsClaimRefusedWhenTheLifecycleDoesNotResolve(t *testing.T) {
	s, fb, p, report := claimRetryDrainsRig(t)
	s.Lifecycle = lifecycleStub("", errors.New("gate label \"commit\" is not allowed"))

	ok, err := s.start(candidateFor("tevel-a1"), p, "rust", report)

	if err != nil || ok {
		t.Fatalf("start = %v, %v, want false, nil", ok, err)
	}
	if len(fb.ClaimCalls) != 0 || len(fb.Released) != 0 {
		t.Errorf("ClaimCalls = %v, Released = %v; a refused claim must touch nothing", fb.ClaimCalls, fb.Released)
	}
	if len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "claim refused") ||
		!strings.Contains(report.Errors[0], "not allowed") {
		t.Errorf("Errors = %q, want one claim-refused line carrying the cause", report.Errors)
	}
}

func TestGrantsLegacyClaimWithoutLifecycleKeepsTheMergedPRSentence(t *testing.T) {
	s, _, p, report := claimRetryDrainsRig(t)
	s.Config.Worker.Command = []string{"pi", "--grants={grants}"}

	if ok, err := s.start(candidateFor("tevel-a1"), p, "rust", report); err != nil || !ok {
		t.Fatalf("start = %v, %v", ok, err)
	}

	claimed := findEvent(readJournal(t, s, "tevel-a1"), events.RunClaimed)
	if _, has := claimed.Data[events.RunClaimedTerminalGateKey]; has {
		t.Errorf("run.claimed carries %v without a lifecycle", claimed.Data)
	}
	if argv := fakeOf(t, s).Spawns[0].Argv; !slices.Contains(argv, "--grants="+config.GrantsSentence) {
		t.Errorf("worker argv %q lacks config.GrantsSentence", argv)
	}
}

func TestGrantsReviveUsesTheGateTheRunWasClaimedUnder(t *testing.T) {
	s, _, _ := newTestScheduler(t)
	s.Config.Worker.Command = []string{"pi", "--grants={grants}"}
	s.Lifecycle = lifecycleStub("merged-pr", nil)

	_, grants, err := s.agentCommand(events.WorkflowBuild, "draft-pr")
	if err != nil {
		t.Fatal(err)
	}
	if want := GrantsSentenceFor(effectiveGate("draft-pr", nil), s.Config.Git); grants != want {
		t.Errorf("grants = %q, want the draft-pr sentence %q", grants, want)
	}
	// A run whose claim recorded no gate resolves it from the declaration.
	if _, grants, err = s.agentCommand(events.WorkflowBuild, ""); err != nil || grants != config.GrantsSentence {
		t.Errorf("grants = %q, %v, want GrantsSentence for the merged-pr default", grants, err)
	}
}
