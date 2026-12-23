package events

import (
	"sort"
	"testing"
)

func TestKnownEvents_SortedCopy(t *testing.T) {
	got := KnownEvents()
	if len(got) != len(knownEvents) {
		t.Fatalf("KnownEvents() returned %d names, want %d", len(got), len(knownEvents))
	}
	if !sort.StringsAreSorted(got) {
		t.Errorf("KnownEvents() is not sorted: %v", got)
	}

	// Mutate the returned slice and confirm a fresh call is unaffected —
	// this is the test that catches KnownEvents() ever leaking a live
	// reference into the internal map.
	if len(got) > 0 {
		original := got[0]
		got[0] = "mutated.by.test"
		again := KnownEvents()
		if again[0] != original {
			t.Errorf("mutating KnownEvents()'s result corrupted a later call: got %q, want %q", again[0], original)
		}
	}
}

// TestRunRecordVocabulary pins the wire names of the run-record journal
// surface: the two new events, every data key a sibling emitter or a reader
// spells, and that both events are members of the vocabulary.
func TestRunRecordVocabulary(t *testing.T) {
	names := map[string]string{
		RunRecord:              "run.record",
		RunReviewFindings:      "run.review_findings",
		RunRefreshHeld:         "run.refresh_held",
		RunRefreshHoldReleased: "run.refresh_hold_released",
	}
	for got, want := range names {
		if got != want {
			t.Errorf("event constant = %q, want %q", got, want)
		}
		if !IsKnownEvent(want) {
			t.Errorf("IsKnownEvent(%q) = false, want true", want)
		}
	}

	keys := map[string]string{
		RunRecordSchemaVersionKey:            "schema_version",
		RunRecordWorkflowKey:                 "workflow",
		RunRecordLaneKey:                     "lane",
		RunRecordOutcomeKey:                  "outcome",
		RunRecordWallSecondsKey:              "wall_seconds",
		RunRecordHumanWaitSecondsKey:         "human_wait_seconds",
		RunRecordCIMergeWaitSecondsKey:       "ci_merge_wait_seconds",
		RunRecordSchedulerOverheadSecondsKey: "scheduler_overhead_seconds",
		RunRecordAgentActiveSecondsKey:       "agent_active_seconds",
		RunRecordUnattributedSecondsKey:      "unattributed_seconds",
		RunRecordFingerprintKey:              "fingerprint",
		RunRecordFileKey:                     "file",
		RunRecordFileName:                    "record.json",
		RunReviewFindingsCountsKey:           "counts",
		RunReviewFindingsRoundsKey:           "rounds",
		RunReviewFindingsBuildMustFix:        "build:must-fix",
		RunReviewFindingsBuildShouldFix:      "build:should-fix",
		RunReviewFindingsBuildNit:            "build:nit",
		RunSpawnedShacharVersionKey:          "shachar_version",
		RunSpawnedAssetHashesKey:             "asset_hashes",
		RunPRStateFirstHeadSHAKey:            "first_head_sha",
		RunPRStateFirstPushCIKey:             "first_push_ci",
		RunPRStateForeignCommitsKey:          "foreign_commits",
		RunPRStateChangesRequestedKey:        "changes_requested",
		RunPRStateMergeSHAKey:                "merge_sha",
	}
	for got, want := range keys {
		if got != want {
			t.Errorf("key constant = %q, want %q", got, want)
		}
	}
}

func TestRetirementVocabulary(t *testing.T) {
	for _, name := range []string{RunRetired, MoleculeRetired} {
		if !IsKnownEvent(name) || IsWorkerEvent(name) {
			t.Fatalf("invalid event %s", name)
		}
	}
	got := []string{RunRetired, MoleculeRetired, GenerationKey, NextGenerationKey, RetiredRootKey, RetiredBeadKey, RetiredReasonKey, RetiredPolicyBaseKey, RetiredPinKey, RetiredWorktreeKey, RetiredBranchKey, RetiredArchivedToKey}
	want := []string{"run.retired", "molecule.retired", "generation", "next_generation", "root", "bead", "reason", "policy_base", "pin", "worktree", "branch", "archived_to"}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("wire key %d = %s, want %s", i, got[i], want[i])
		}
	}
}

func TestDeployAuthVocabulary(t *testing.T) {
	for _, name := range []string{DeployAuthGranted, DeployAuthRevoked} {
		if !IsKnownEvent(name) || IsWorkerEvent(name) {
			t.Fatalf("invalid event %s", name)
		}
	}
	got := []string{
		DeployAuthGranted,
		DeployAuthRevoked,
		DeployAuthGrantIDKey,
		DeployAuthGrantedByKey,
		DeployAuthExpiresAtKey,
		DeployAuthNoExpiryKey,
		DeployAuthNoteKey,
		DeployAuthRevokedByKey,
		DeployAuthReasonKey,
	}
	want := []string{
		"deploy_auth.granted",
		"deploy_auth.revoked",
		"grant_id",
		"granted_by",
		"expires_at",
		"no_expiry",
		"note",
		"revoked_by",
		"reason",
	}
	for i := range got {
		if got[i] != want[i] {
			t.Errorf("wire key %d = %s, want %s", i, got[i], want[i])
		}
	}
}
