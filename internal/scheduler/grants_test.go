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

// @spec-ref: openspec/specs/lotan/worker/isolation/spec.md#Dynamic gate-aware `{grants}` and gate-aware reaping
func TestGrantsGatesShortOfAMergeForbidIt(t *testing.T) {
	forbidsMerge := regexp.MustCompile(`NEVER [^;,]*\bmerge`)
	for _, gate := range []string{"ready-pr", "draft-pr", "commit"} {
		t.Run(gate, func(t *testing.T) {
			got := GrantsSentenceFor(effectiveGate(gate, nil), config.DefaultGitPolicy())
			if strings.Contains(got, "merge your own PR") || !forbidsMerge.MatchString(got) {
				t.Errorf("sentence = %q, want a merge prohibition and no merge grant", got)
			}
			if !strings.Contains(got, "lotan ask") {
				t.Errorf("sentence = %q lost the lotan ask clause", got)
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

func TestGrantsRenovateFixBeadIsNeverClaimedUnderAMerge(t *testing.T) {
	t.Run("no gate label claims ready-pr", func(t *testing.T) {
		s, _, p, report := claimRetryDrainsRig(t)
		s.Config.Worker.Command = []string{"pi", "--grants={grants}"}
		s.Lifecycle = lifecycleStub("merged-pr", nil)
		candidate := candidateFor("tevel-a1")
		candidate.Labels = []string{"no-spec", "renovate-fix"}

		if ok, err := s.start(candidate, p, "rust", report); err != nil || !ok {
			t.Fatalf("start = %v, %v (errors %v), want true, nil", ok, err, report.Errors)
		}
		claimed := findEvent(readJournal(t, s, "tevel-a1"), events.RunClaimed)
		if claimed == nil || claimed.Data[events.RunClaimedTerminalGateKey] != "ready-pr" {
			t.Fatalf("run.claimed = %+v, want terminal_gate ready-pr for a renovate-fix bead", claimed)
		}
		if argv := fakeOf(t, s).Spawns[0].Argv; slices.Contains(argv, "--grants="+config.GrantsSentence) {
			t.Errorf("worker argv %q grants a merge to a renovate-fix bead", argv)
		}
	})
	t.Run("gate:merged-pr is refused", func(t *testing.T) {
		s, fb, p, report := claimRetryDrainsRig(t)
		s.Lifecycle = lifecycleStub("merged-pr", nil)
		candidate := candidateFor("tevel-a1")
		candidate.Labels = []string{"renovate-fix", "gate:merged-pr"}

		if ok, err := s.start(candidate, p, "rust", report); err != nil || ok {
			t.Fatalf("start = %v, %v, want false, nil", ok, err)
		}
		if len(fb.ClaimCalls) != 0 || len(report.Errors) != 1 || !strings.Contains(report.Errors[0], "never merges") {
			t.Errorf("ClaimCalls = %v, Errors = %q, want an untouched bead and one never-merges refusal", fb.ClaimCalls, report.Errors)
		}
	})
	t.Run("case and whitespace variants are normalised", func(t *testing.T) {
		s, _, p, report := claimRetryDrainsRig(t)
		s.Lifecycle = lifecycleStub("merged-pr", nil)
		candidate := candidateFor("tevel-a2")
		candidate.Labels = []string{"no-spec", " Renovate-Fix "}

		if ok, err := s.start(candidate, p, "rust", report); err != nil || !ok {
			t.Fatalf("start = %v, %v (errors %v), want true, nil", ok, err, report.Errors)
		}
		claimed := findEvent(readJournal(t, s, "tevel-a2"), events.RunClaimed)
		if claimed == nil || claimed.Data[events.RunClaimedTerminalGateKey] != "ready-pr" {
			t.Fatalf("run.claimed = %+v, want terminal_gate ready-pr for mixed-case renovate-fix bead", claimed)
		}

		s2, fb2, p2, report2 := claimRetryDrainsRig(t)
		s2.Lifecycle = lifecycleStub("merged-pr", nil)
		bad := candidateFor("tevel-a3")
		bad.Labels = []string{"Renovate-Fix", " GATE:MERGED-PR "}
		if ok, err := s2.start(bad, p2, "rust", report2); err != nil || ok {
			t.Fatalf("start = %v, %v, want false, nil", ok, err)
		}
		if len(fb2.ClaimCalls) != 0 || len(report2.Errors) != 1 || !strings.Contains(report2.Errors[0], "never merges") {
			t.Errorf("ClaimCalls = %v, Errors = %q, want never-merges refusal", fb2.ClaimCalls, report2.Errors)
		}
	})
	t.Run("non-canonical gate variants never fall back to merged-pr", func(t *testing.T) {
		for i, badGate := range []string{"Gate:ready-pr", " gate:ready-pr", "GATE:READY-PR"} {
			s, _, p, report := claimRetryDrainsRig(t)
			s.Config.Worker.Command = []string{"pi", "--grants={grants}"}
			s.Lifecycle = lifecycleStub("merged-pr", nil)
			id := "tevel-g" + string(rune('1'+i))
			candidate := candidateFor(id)
			candidate.Labels = []string{"no-spec", "renovate-fix", badGate}

			if ok, err := s.start(candidate, p, "rust", report); err != nil || !ok {
				t.Fatalf("gate=%q: start = %v, %v (errors %v), want true, nil", badGate, ok, err, report.Errors)
			}
			claimed := findEvent(readJournal(t, s, id), events.RunClaimed)
			if claimed == nil || claimed.Data[events.RunClaimedTerminalGateKey] != "ready-pr" {
				t.Fatalf("gate=%q: run.claimed = %+v, want terminal_gate ready-pr", badGate, claimed)
			}
			if argv := fakeOf(t, s).Spawns[0].Argv; slices.Contains(argv, "--grants="+config.GrantsSentence) {
				t.Errorf("gate=%q: worker argv %q grants a merge to a renovate-fix bead", badGate, argv)
			}
		}
	})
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
	ready := map[string]any{"reviewers": []string{"alice"}}
	for _, tc := range []struct {
		name string
		// claimed is the lifecycle wired when the run is claimed; nil is none,
		// so the claim records no gate.
		claimed LifecycleResolver
		// declared is the lifecycle wired at the revive.
		declared LifecycleResolver
		want     string
	}{
		{
			"recorded gate wins over the current declaration",
			lifecycleStub("draft-pr", nil), lifecycleStub("merged-pr", nil),
			GrantsSentenceFor(effectiveGate("draft-pr", ready), config.DefaultGitPolicy()),
		},
		{
			"a claim with no gate resolves from the declaration",
			nil, lifecycleStub("commit", nil),
			GrantsSentenceFor(effectiveGate("commit", ready), config.DefaultGitPolicy()),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := providerWorld(t, paneProviderSettings)
			w.S.Config.Worker.Command = append(slices.Clone(paneEffortCommand), "--grants={grants}")
			w.S.Lifecycle = tc.claimed
			seedWorktree(t, w, "tevel-c1")
			w.ready(seniorBead("tevel-c1"))
			orders := *paneProviderOrders(10, 70, false)
			if report := w.tickAs(throttleCtx(orders), nil); !hasAction(report, SpawnedKind) {
				t.Fatalf("no spawn: actions=%v errors=%v", report.Actions, report.Errors)
			}
			w.Beads.ReadyBeads = nil

			w.S.Lifecycle = tc.declared
			w.Zellij.RemovePane(paneOrEmpty(w.run("tevel-c1").PaneID))
			if report := w.tickAs(throttleCtx(orders), nil); !hasAction(report, "revived") {
				t.Fatalf("no revive: actions=%v errors=%v", report.Actions, report.Errors)
			}

			if len(w.Zellij.Spawns) != 2 {
				t.Fatalf("spawns = %d, want the spawn and the revive", len(w.Zellij.Spawns))
			}
			if got, want := w.lastSpawnArgv(), "--grants="+tc.want; !slices.Contains(got, want) {
				t.Errorf("revived argv %q lacks %q", got, want)
			}
		})
	}
}
