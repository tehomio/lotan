package releasecontrol_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/releasecontrol"
	"github.com/tehomio/lotan/internal/releaseplan"
)

var lotanOpts = releasecontrol.Options{
	Archetype:       releasecontrol.ArchetypeVersionedArtifact,
	OperatorTargets: []string{"tevel/tf/vault-prod"},
}

const designExample = `{"items":[{"pr":510,"epic":"lotan-lgw5","coupling":"companion"}],
 "companions":[{"repo":"tehomio/tevel","pr":3598,"kind":"rollout"}],
 "operatorSteps":[{"target":"tevel/tf/vault-prod","after":"rollout"}],
 "hostSettings":[{"repo":"tehomio/zaphon","key":"acceptance.mode","value":"off","minVersion":"0.16.0"}],
 "soakMinutes":120,"databaseRollback":"proven"}`

func mustParse(t *testing.T, raw string) releasecontrol.Control {
	t.Helper()
	c, err := releasecontrol.Parse([]byte(raw))
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	return c
}

func code(err error) string {
	var e *releasecontrol.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}

func TestPlanApprovalRefusesUndeclaredOrUntrustedContents(t *testing.T) {
	if err := releasecontrol.CheckApprovable(mustParse(t, designExample), lotanOpts); err != nil {
		t.Fatalf("design example refused: %v", err)
	}
	tests := []struct {
		name, raw, code, item string
	}{
		{"undeclared coupling names the item",
			`{"items":[{"pr":510,"coupling":"none"},{"pr":511}]}`, releasecontrol.CodeUndeclaredCoupling, "#511"},
		{"operator target missing from the trusted config",
			`{"items":[{"pr":1,"coupling":"none"}],"operatorSteps":[{"target":"tevel/tf/dns","after":"rollout"}]}`,
			releasecontrol.CodeUnknownTarget, "tevel/tf/dns"},
		{"operator step after a step the repository type lacks",
			`{"items":[{"pr":1,"coupling":"none"}],"operatorSteps":[{"target":"tevel/tf/vault-prod","after":"deploy"}]}`,
			releasecontrol.CodeInvalidControl, ""},
		{"operator step after a fleet update the repository does not have",
			`{"items":[{"pr":1,"coupling":"none"}],"operatorSteps":[{"target":"tevel/tf/vault-prod","after":"fleet"}]}`,
			releasecontrol.CodeInvalidControl, ""},
		{"host setting not on the client's list",
			`{"items":[{"pr":1,"coupling":"none"}],"hostSettings":[{"repo":"a/b","key":"budget.max","value":"1","minVersion":"0.16.0"}]}`,
			releasecontrol.CodeUnknownHostSetting, "budget.max"},
		{"soak shorter than allowed",
			`{"items":[{"pr":1,"coupling":"none"}],"soakMinutes":5}`, releasecontrol.CodeInvalidControl, ""},
		{"unknown coupling value",
			`{"items":[{"pr":1,"coupling":"maybe"}]}`, releasecontrol.CodeInvalidControl, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := releasecontrol.CheckApprovable(mustParse(t, tt.raw), lotanOpts)
			var e *releasecontrol.Error
			if !errors.As(err, &e) || e.Code != tt.code || e.Item != tt.item {
				t.Fatalf("CheckApprovable = %v, want code %q item %q", err, tt.code, tt.item)
			}
		})
	}
	// A draft with an undeclared item can still be stored and shown.
	if err := releasecontrol.Validate(mustParse(t, `{"items":[{"pr":511}]}`), lotanOpts); err != nil {
		t.Fatalf("Validate draft: %v", err)
	}
	// A minClientVersion above the plan's own version is refused; equal or
	// lower is accepted.
	optsWithVer := lotanOpts
	optsWithVer.PlanVersion = "0.16.0"
	if err := releasecontrol.Validate(mustParse(t, `{"items":[{"pr":510,"coupling":"none","minClientVersion":"0.17.0"}]}`), optsWithVer); code(err) != releasecontrol.CodeInvalidControl {
		t.Fatalf("Validate(minClientVersion > planVersion) = %v, want %s", err, releasecontrol.CodeInvalidControl)
	}
	for _, v := range []string{"0.16.0", "0.15.0"} {
		if err := releasecontrol.Validate(mustParse(t, `{"items":[{"pr":510,"coupling":"none","minClientVersion":"`+v+`"}]}`), optsWithVer); err != nil {
			t.Fatalf("Validate(minClientVersion=%s <= 0.16.0) = %v, want nil", v, err)
		}
	}
	for _, raw := range []string{`{"items":[],"extra":1}`, `{"items":[{"pr":1}]} {}`, `{"schema":"lotan.release.control/v2","items":[]}`} {
		if _, err := releasecontrol.Parse([]byte(raw)); code(err) != releasecontrol.CodeInvalidControl {
			t.Errorf("Parse(%s) = %v, want %s", raw, err, releasecontrol.CodeInvalidControl)
		}
	}
}

func TestApprovedPlanCoversOnlyItsContents(t *testing.T) {
	c := mustParse(t, designExample)
	if !c.CoversPR("", 510) || !c.CoversEpic("LOTAN-LGW5") || !c.CoversPR("TehomIO/tevel", 3598) || !c.CoversOperatorTarget("tevel/tf/vault-prod") {
		t.Fatal("plan does not cover its own contents")
	}
	if c.CoversPR("", 511) || c.CoversPR("tehomio/zaphon", 3598) || c.CoversOperatorTarget("tevel/tf/dns") {
		t.Fatal("plan covers contents it does not name")
	}
	if got := releasecontrol.EffectiveSoakMinutes(mustParse(t, `{"items":[{"pr":1}],"soakMinutes":30}`), 0, 0, true); got != 120 {
		t.Fatalf("high-risk soak = %d, want 120: a plan never shortens a soak", got)
	}
	if got := releasecontrol.EffectiveSoakMinutes(c, 60, 120, false); got != 120 {
		t.Fatalf("soak = %d, want the plan's longer 120", got)
	}
}

func TestDigestChangesWithWhatTheApprovalCovers(t *testing.T) {
	base := func() releasecontrol.DigestInput {
		return releasecontrol.DigestInput{
			Control:   releasecontrol.Control{Items: []releasecontrol.Item{{PR: 510, Coupling: "none"}, {PR: 512, Coupling: "none"}}},
			RiskClass: "batchable",
			Items:     []releasecontrol.ItemRisk{{PR: 510, RiskClass: "batchable"}, {PR: 512, RiskClass: "patch"}},
		}
	}
	approved := releasecontrol.Digest(base())
	tests := []struct {
		name    string
		edit    func(*releasecontrol.DigestInput)
		changed bool
		diff    string
	}{
		{"spelling and set order do not matter", func(in *releasecontrol.DigestInput) {
			in.RiskClass = " Batchable "
			in.Items[0], in.Items[1] = in.Items[1], in.Items[0]
		}, false, ""},
		{"a planned PR gains a migration", func(in *releasecontrol.DigestInput) {
			in.Items[0].MigrationVersions = []int{12}
			in.MigrationVersions = []int{12}
		}, true, "#510 gained migrations [12]"},
		{"a PR's risk class rises", func(in *releasecontrol.DigestInput) { in.Items[1].RiskClass = "solo" },
			true, "risk class of #512 changed from patch to solo"},
		{"an operator step is added", func(in *releasecontrol.DigestInput) {
			in.Control.OperatorSteps = []releasecontrol.OperatorStep{{Target: "tevel/tf/vault-prod", After: releasecontrol.StepRollout}}
		}, true, "added operator step tevel/tf/vault-prod after rollout"},
		{"a companion is added", func(in *releasecontrol.DigestInput) {
			in.Control.Companions = []releasecontrol.Companion{{Repo: "tehomio/tevel", PR: 3598, Kind: "rollout"}}
		}, true, "added companion tehomio/tevel#3598 (rollout)"},
		{"a planned PR's epic changes", func(in *releasecontrol.DigestInput) { in.Control.Items[0].Epic = "lotan-x" },
			true, "added item #510 (lotan-x)"},
		{"the merge order changes", func(in *releasecontrol.DigestInput) {
			in.Control.Items[0], in.Control.Items[1] = in.Control.Items[1], in.Control.Items[0]
		}, true, "order"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			in := base()
			tt.edit(&in)
			if got := !releasecontrol.Approved(approved, in); got != tt.changed {
				t.Fatalf("approval voided = %v, want %v", got, tt.changed)
			}
			diff := releasecontrol.Diff(base(), in)
			if !tt.changed && len(diff) != 0 {
				t.Fatalf("Diff = %v, want none", diff)
			}
			if tt.changed && !slices.ContainsFunc(diff, func(s string) bool { return strings.Contains(s, tt.diff) }) {
				t.Fatalf("Diff = %v, want an entry containing %q", diff, tt.diff)
			}
		})
	}
	if releasecontrol.Approved("", base()) {
		t.Fatal("an empty approved digest approves")
	}
}

func kinds(steps []releasecontrol.StepSpec) []string {
	var out []string
	for i, s := range steps {
		if s.Seq != i+1 {
			panic("steps out of sequence")
		}
		k := string(s.Kind)
		if s.Target != "" {
			k += ":" + s.Target
		}
		out = append(out, k)
	}
	return out
}

func TestStepTablePerRepositoryType(t *testing.T) {
	vault := []releasecontrol.OperatorStep{{Target: "tevel/tf/vault-prod", After: releasecontrol.StepRollout}}
	tests := []struct {
		name string
		a    releasecontrol.Archetype
		o    releasecontrol.StepOptions
		want string
	}{
		{"lotan solo release with an operator step and the fleet", releasecontrol.ArchetypeVersionedArtifact,
			releasecontrol.StepOptions{PromoteRequired: true, Fleet: true, OperatorSteps: vault},
			"prepare merge main_ci qualification promote release rollout operator:tevel/tf/vault-prod soak fleet"},
		{"zaphon component without promote approval", releasecontrol.ArchetypeStagedMonorepo,
			releasecontrol.StepOptions{OperatorSteps: []releasecontrol.OperatorStep{{Target: "prod/moloch", After: releasecontrol.StepRollout}}},
			"prepare merge main_ci qualification release rollout operator:prod/moloch soak"},
		{"tevel qualifies and promotes on the PR before merging and has no release", releasecontrol.ArchetypeContinuousGitOps,
			releasecontrol.StepOptions{PromoteRequired: true},
			"prepare qualification promote merge main_ci rollout soak"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			steps, err := releasecontrol.Steps(tt.a, tt.o)
			if err != nil {
				t.Fatal(err)
			}
			if got := strings.Join(kinds(steps), " "); got != tt.want {
				t.Fatalf("steps = %s\nwant    %s", got, tt.want)
			}
		})
	}
	for name, a := range map[string]releasecontrol.Archetype{"fleet outside lotan": releasecontrol.ArchetypeStagedMonorepo, "unknown type": "monolith"} {
		if _, err := releasecontrol.Steps(a, releasecontrol.StepOptions{Fleet: true}); err == nil {
			t.Errorf("%s: Steps accepted it", name)
		}
	}
	if _, err := releasecontrol.Steps(releasecontrol.ArchetypeContinuousGitOps,
		releasecontrol.StepOptions{OperatorSteps: []releasecontrol.OperatorStep{{Target: "x", After: releasecontrol.StepRelease}}}); err == nil {
		t.Error("tevel operator step after a release it does not have was accepted")
	}
	if _, err := releasecontrol.Steps(releasecontrol.ArchetypeVersionedArtifact,
		releasecontrol.StepOptions{OperatorSteps: []releasecontrol.OperatorStep{{Target: "x", After: releasecontrol.StepFleet}}}); err == nil {
		t.Error("operator step after a fleet update the run does not have was dropped instead of refused")
	}
}

func lotanRun(t *testing.T, statuses ...releasecontrol.StepStatus) []releasecontrol.Step {
	t.Helper()
	specs, err := releasecontrol.Steps(releasecontrol.ArchetypeVersionedArtifact, releasecontrol.StepOptions{Fleet: true})
	if err != nil {
		t.Fatal(err)
	}
	steps := make([]releasecontrol.Step, len(specs))
	for i, s := range specs {
		steps[i] = releasecontrol.Step{Spec: s, Status: releasecontrol.StepPending}
		if i < len(statuses) {
			steps[i].Status = statuses[i]
		}
	}
	return steps
}

func TestNextNeverRepeatsAStepWithoutALookup(t *testing.T) {
	ok := releasecontrol.StepSucceeded
	throughRelease := []releasecontrol.StepStatus{ok, ok, ok, ok, ok}
	rolloutStarted := lotanRun(t, append(throughRelease, releasecontrol.StepStarted)...)
	rolloutPending := lotanRun(t, throughRelease...)
	tests := []struct {
		name    string
		v       releasecontrol.View
		want    releasecontrol.ActionKind
		lookups []releasecontrol.Lookup
	}{
		{"the server replaced by its own rollout finds the merged PR",
			releasecontrol.View{Steps: rolloutStarted, Relookup: true}, releasecontrol.ActionLookup,
			[]releasecontrol.Lookup{releasecontrol.LookupPRByBranch, releasecontrol.LookupMergeByHead}},
		{"an in-flight step is awaited", releasecontrol.View{Steps: rolloutStarted}, releasecontrol.ActionAwait, nil},
		{"a takeover lets the in-flight step finish", releasecontrol.View{Steps: rolloutStarted, OwnedByOther: true},
			releasecontrol.ActionAwait, nil},
		{"a takeover starts no new step", releasecontrol.View{Steps: rolloutPending, OwnedByOther: true},
			releasecontrol.ActionHold, nil},
		{"a returned release rereads the outside state", releasecontrol.View{Steps: rolloutPending, Relookup: true},
			releasecontrol.ActionLookup, []releasecontrol.Lookup{releasecontrol.LookupPRByBranch, releasecontrol.LookupMergeByHead}},
		{"a pending step starts", releasecontrol.View{Steps: rolloutPending}, releasecontrol.ActionStart, nil},
		{"an unknown status counts as in flight",
			releasecontrol.View{Steps: lotanRun(t, append(throughRelease, "adopting")...), Relookup: true},
			releasecontrol.ActionLookup, []releasecontrol.Lookup{releasecontrol.LookupPRByBranch, releasecontrol.LookupMergeByHead}},
		{"a failed step goes to the failure rules",
			releasecontrol.View{Steps: lotanRun(t, append(throughRelease, releasecontrol.StepFailed)...)},
			releasecontrol.ActionHandleFailure, nil},
		{"a run with every step done completes",
			releasecontrol.View{Steps: lotanRun(t, ok, ok, ok, ok, ok, ok, releasecontrol.StepSkipped, ok)},
			releasecontrol.ActionComplete, nil},
		{"a run another admin owns does not complete",
			releasecontrol.View{Steps: lotanRun(t, ok, ok, ok, ok, ok, ok, ok, ok, ok), OwnedByOther: true},
			releasecontrol.ActionHold, nil},
		{"a run with no steps never completes", releasecontrol.View{}, releasecontrol.ActionHold, nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := releasecontrol.Next(tt.v)
			if got.Kind != tt.want || !slices.Equal(got.Lookups, tt.lookups) {
				t.Fatalf("Next = %s %v, want %s %v", got.Kind, got.Lookups, tt.want, tt.lookups)
			}
			if tt.want != releasecontrol.ActionComplete && len(tt.v.Steps) > 0 && !tt.v.OwnedByOther && got.Step.Kind == "" {
				t.Fatal("action names no step")
			}
		})
	}
}

func TestRunStateMachine(t *testing.T) {
	hub, admin := releaseplan.ActorHub, releaseplan.ActorAdmin
	path := []releasecontrol.RunRequest{
		{From: "", Event: releasecontrol.EventStart, To: releasecontrol.StatePreparing},
		{From: releasecontrol.StatePreparing, Event: releasecontrol.EventAdvance, To: releasecontrol.StateMerging},
		{From: releasecontrol.StateMerging, Event: releasecontrol.EventAdvance, To: releasecontrol.StateRollingOut},
		{From: releasecontrol.StateRollingOut, Event: releasecontrol.EventAdvance, To: releasecontrol.StateSoaking},
		{From: releasecontrol.StateSoaking, Event: releasecontrol.EventFail, To: releasecontrol.StateRollingBack},
		{From: releasecontrol.StateRollingBack, Event: releasecontrol.EventRollbackVerified, To: releasecontrol.StateRetrying},
		{From: releasecontrol.StateRetrying, Event: releasecontrol.EventRetry, To: releasecontrol.StatePreparing},
		{From: releasecontrol.StateSoaking, Event: releasecontrol.EventComplete, To: releasecontrol.StateReleased},
	}
	for _, req := range path {
		req.Actor = hub
		if _, err := releasecontrol.CheckRun(req); err != nil {
			t.Fatalf("%s -> %s: %v", req.From, req.To, err)
		}
	}
	refused := []struct {
		name string
		req  releasecontrol.RunRequest
	}{
		{"released is final", releasecontrol.RunRequest{From: releasecontrol.StateReleased, Event: releasecontrol.EventCancel, To: releasecontrol.StateCancelled, Actor: admin}},
		{"a failure before the rollout does not roll back", releasecontrol.RunRequest{From: releasecontrol.StateMerging, Event: releasecontrol.EventFail, To: releasecontrol.StateRollingBack, Actor: hub}},
		{"only a person resumes", releasecontrol.RunRequest{From: releasecontrol.StateNeedsHuman, Event: releasecontrol.EventResume, To: releasecontrol.StateRetrying, Actor: hub}},
		{"only a person cancels", releasecontrol.RunRequest{From: releasecontrol.StateSoaking, Event: releasecontrol.EventCancel, To: releasecontrol.StateCancelled, Actor: releaseplan.ActorSupervisor}},
		{"an owned release starts no new step", releasecontrol.RunRequest{From: releasecontrol.StateMerging, Event: releasecontrol.EventAdvance, To: releasecontrol.StateQualifying, Actor: hub, Owned: true}},
		{"an owned release starts no new attempt", releasecontrol.RunRequest{From: releasecontrol.StateRetrying, Event: releasecontrol.EventRetry, To: releasecontrol.StatePreparing, Actor: hub, Owned: true}},
	}
	for _, tt := range refused {
		if _, err := releasecontrol.CheckRun(tt.req); err == nil {
			t.Errorf("%s: allowed", tt.name)
		}
	}
	// While owned, the hub still records an in-flight step's failure.
	if _, err := releasecontrol.CheckRun(releasecontrol.RunRequest{From: releasecontrol.StateSoaking, Event: releasecontrol.EventFail,
		To: releasecontrol.StateRollingBack, Actor: hub, Owned: true}); err != nil {
		t.Fatalf("recording a failure while owned: %v", err)
	}
	// Resume and cancel obey the release owner: another admin may act, with a warning.
	for _, tt := range []struct {
		name    string
		ev      releasecontrol.RunEvent
		to      releasecontrol.RunState
		isOwner bool
	}{
		{"another admin resumes", releasecontrol.EventResume, releasecontrol.StateSoaking, false},
		{"the owner resumes", releasecontrol.EventResume, releasecontrol.StateSoaking, true},
		{"another admin cancels", releasecontrol.EventCancel, releasecontrol.StateCancelled, false},
	} {
		d, err := releasecontrol.CheckRun(releasecontrol.RunRequest{From: releasecontrol.StateNeedsHuman, Event: tt.ev,
			To: tt.to, Actor: admin, Owned: true, IsOwner: tt.isOwner})
		if err != nil || d.WarnOwner == tt.isOwner {
			t.Errorf("%s: %+v, %v; want allowed with WarnOwner %v", tt.name, d, err, !tt.isOwner)
		}
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/release-control/spec.md#An admin can always leave a release run, plan or freeze
// A person always has a way out: every stored run state that is not final
// cancels, and a run whose rollback failed resumes into its rollback.
func TestRunStateMachineLetsAPersonLeaveEveryLiveState(t *testing.T) {
	hub, admin := releaseplan.ActorHub, releaseplan.ActorAdmin
	if _, err := releasecontrol.CheckRun(releasecontrol.RunRequest{From: releasecontrol.StateFixing, Event: releasecontrol.EventCancel,
		To: releasecontrol.StateCancelled, Actor: admin}); err != nil {
		t.Errorf("admin cancel from fixing: %v; want allowed", err)
	}
	for _, from := range releasecontrol.RunStates {
		_, err := releasecontrol.CheckRun(releasecontrol.RunRequest{From: from, Event: releasecontrol.EventCancel, To: releasecontrol.StateCancelled, Actor: admin})
		if from.Terminal() != (err != nil) {
			t.Errorf("admin cancel from %s: %v; want allowed exactly when the state is not final", from, err)
		}
	}
	for _, tt := range []struct {
		name  string
		actor releaseplan.Actor
		ok    bool
	}{
		{"a person resumes a failed rollback", admin, true},
		{"the hub does not", hub, false},
	} {
		_, err := releasecontrol.CheckRun(releasecontrol.RunRequest{From: releasecontrol.StateNeedsHuman, Event: releasecontrol.EventResume,
			To: releasecontrol.StateRollingBack, Actor: tt.actor})
		if (err == nil) != tt.ok {
			t.Errorf("%s: %v, want allowed %t", tt.name, err, tt.ok)
		}
	}
	d, err := releasecontrol.CheckRun(releasecontrol.RunRequest{From: releasecontrol.StateNeedsHuman, Event: releasecontrol.EventResume,
		To: releasecontrol.StateRollingBack, Actor: admin, Owned: true})
	if err != nil || !d.WarnOwner {
		t.Errorf("another admin resumes an owned rollback: %+v, %v; want allowed with a warning", d, err)
	}
}

func stopCodes(o releasecontrol.Outcome) []releasecontrol.StopCode {
	var out []releasecontrol.StopCode
	for _, s := range o.Stops {
		out = append(out, s.Code)
	}
	return out
}

func TestFailureRollsBackRetriesOrStops(t *testing.T) {
	proven := releasecontrol.RollbackInput{DatabaseRollback: releasecontrol.DatabaseRollbackProven}
	tests := []struct {
		name  string
		f     releasecontrol.Failure
		state releasecontrol.RunState
		stops []releasecontrol.StopCode
	}{
		{"a failed soak with a proven rollback rolls back",
			releasecontrol.Failure{Step: releasecontrol.StepSoak, Attempt: 1, MaxAttempts: 3, RolloutMerged: true, Rollback: proven},
			releasecontrol.StateRollingBack, nil},
		{"the last attempt still rolls back before asking",
			releasecontrol.Failure{Step: releasecontrol.StepSoak, Attempt: 3, MaxAttempts: 3, RolloutMerged: true, Rollback: proven},
			releasecontrol.StateRollingBack, nil},
		{"an unproven database rollback asks first",
			releasecontrol.Failure{Step: releasecontrol.StepSoak, Attempt: 1, MaxAttempts: 3, RolloutMerged: true},
			releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopRollbackImpossible}},
		{"an operator step that ran blocks the rollback",
			releasecontrol.Failure{Step: releasecontrol.StepSoak, Attempt: 1, MaxAttempts: 3, RolloutMerged: true,
				Rollback: releasecontrol.RollbackInput{DatabaseRollback: "proven", OperatorStepRan: true}},
			releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopRollbackImpossible}},
		{"a failed operator step is never retried",
			releasecontrol.Failure{Step: releasecontrol.StepOperator, Attempt: 1, MaxAttempts: 3, RolloutMerged: true, Rollback: proven},
			releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopOperatorStepFailed}},
		{"a qualification failure before the rollout retries",
			releasecontrol.Failure{Step: releasecontrol.StepQualification, Attempt: 2, MaxAttempts: 3},
			releasecontrol.StateRetrying, nil},
		{"the third failed attempt asks",
			releasecontrol.Failure{Step: releasecontrol.StepMainCI, Attempt: 3, MaxAttempts: 3},
			releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopAttemptsExhausted}},
		{"a hold set by a person asks",
			releasecontrol.Failure{Step: releasecontrol.StepMainCI, Attempt: 1, MaxAttempts: 3, HumanHold: true},
			releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopHumanHold}},
		{"a host that does not update escalates without a rollback",
			releasecontrol.Failure{Step: releasecontrol.StepFleet, Attempt: 1, MaxAttempts: 3, RolloutMerged: true, Rollback: proven},
			releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopFleetUpdate}},
		{"a failed rollback asks and is never rolled back again",
			releasecontrol.Failure{Step: releasecontrol.StepRollback, Attempt: 1, MaxAttempts: 3, RolloutMerged: true, Rollback: proven},
			releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopRollbackFailed}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := releasecontrol.OnFailure(tt.f)
			if got.State != tt.state || !slices.Equal(stopCodes(got), tt.stops) {
				t.Fatalf("OnFailure = %s %v, want %s %v", got.State, stopCodes(got), tt.state, tt.stops)
			}
		})
	}
	if got := releasecontrol.OnFailure(releasecontrol.Failure{Step: releasecontrol.StepRollback, Attempt: 1, MaxAttempts: 3}); got.CountsAttempt {
		t.Fatal("a failed rollback used an attempt")
	}
	if got := releasecontrol.AfterRollback(false); got.State != releasecontrol.StateNeedsHuman {
		t.Fatalf("failed rollback = %s, want needs_human", got.State)
	}
	if got := releasecontrol.AfterRollback(true); got.State != releasecontrol.StateRetrying {
		t.Fatalf("verified rollback = %s, want retrying", got.State)
	}
}

func TestRetryProceedsOnlyForThisRunsFixes(t *testing.T) {
	gates := []string{".github/workflows/**", ".agents/spec-waivers.toml", ".config/mise/**"}
	fix := releasecontrol.Change{PR: 601, Kind: releasecontrol.ChangeFix, RunID: "run-1", ChangedFiles: []string{"internal/hubserver/soak.go"}}
	tests := []struct {
		name    string
		in      releasecontrol.RetryInput
		state   releasecontrol.RunState
		stops   []releasecontrol.StopCode
		mention string
	}{
		{"a fix-only retry starts without asking",
			releasecontrol.RetryInput{RunID: "run-1", Attempt: 1, MaxAttempts: 3, GatePaths: gates, Changes: []releasecontrol.Change{
				fix, {PR: 602, Kind: releasecontrol.ChangeArchive, ChangedFiles: []string{"openspec/specs/lotan/web/spec.md"}},
			}}, releasecontrol.StatePreparing, nil, ""},
		// Live evidence (0.16.0): main CI outgrew the 90s integration limit and
		// the fix raised it (#579), which needed Aaron.
		{"raising a CI test limit asks",
			releasecontrol.RetryInput{RunID: "run-1", Attempt: 1, MaxAttempts: 3, GatePaths: gates, Changes: []releasecontrol.Change{
				{PR: 579, Kind: releasecontrol.ChangeFix, RunID: "run-1", ChangedFiles: []string{"./.config/mise/tasks/go-test-it.toml"}},
			}}, releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopGateChange}, ".config/mise/tasks/go-test-it.toml"},
		{"a limit change found by the diagnosis asks",
			releasecontrol.RetryInput{RunID: "run-1", Attempt: 1, MaxAttempts: 3, GatePaths: gates, Changes: []releasecontrol.Change{
				{PR: 580, Kind: releasecontrol.ChangeFix, RunID: "run-1", ChangedFiles: []string{"internal/itest/budget.go"}, GateChange: true},
			}}, releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopGateChange}, "#580"},
		{"a fix that adds a migration asks",
			releasecontrol.RetryInput{RunID: "run-1", Attempt: 1, MaxAttempts: 3, Changes: []releasecontrol.Change{
				{PR: 603, Kind: releasecontrol.ChangeFix, RunID: "run-1", AddsMigration: true},
			}}, releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopUnplanned}, "migration"},
		{"another run's fix or an unplanned PR asks",
			releasecontrol.RetryInput{RunID: "run-1", Attempt: 1, MaxAttempts: 3, Changes: []releasecontrol.Change{
				{PR: 604, Kind: releasecontrol.ChangeFix, RunID: "run-2"}, {PR: 605, Kind: releasecontrol.ChangeOther},
			}}, releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopUnplanned, releasecontrol.StopUnplanned}, "#605"},
		{"a waiver asks",
			releasecontrol.RetryInput{RunID: "run-1", Attempt: 1, MaxAttempts: 3, Changes: []releasecontrol.Change{
				{PR: 606, Kind: releasecontrol.ChangeFix, RunID: "run-1", Waiver: true},
			}}, releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopWaiver}, ""},
		{"a hold set by a person has no exception",
			releasecontrol.RetryInput{RunID: "run-1", Attempt: 1, MaxAttempts: 3, HumanHold: true, Changes: []releasecontrol.Change{fix}},
			releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopHumanHold}, ""},
		{"no retry after the last attempt",
			releasecontrol.RetryInput{RunID: "run-1", Attempt: 3, MaxAttempts: 3, Changes: []releasecontrol.Change{fix}},
			releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopAttemptsExhausted}, ""},
		{"a lower configured limit is honoured",
			releasecontrol.RetryInput{RunID: "run-1", Attempt: 1, MaxAttempts: 1, Changes: []releasecontrol.Change{fix}},
			releasecontrol.StateNeedsHuman, []releasecontrol.StopCode{releasecontrol.StopAttemptsExhausted}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := releasecontrol.CheckRetry(tt.in)
			if got.State != tt.state || !slices.Equal(stopCodes(got), tt.stops) {
				t.Fatalf("CheckRetry = %s %v, want %s %v", got.State, stopCodes(got), tt.state, tt.stops)
			}
			if tt.mention != "" && !slices.ContainsFunc(got.Stops, func(s releasecontrol.Stop) bool { return strings.Contains(s.Detail, tt.mention) }) {
				t.Fatalf("stops %+v do not mention %q", got.Stops, tt.mention)
			}
		})
	}
	for _, bad := range []int{-1, 4} {
		if _, err := releasecontrol.MaxAttempts(bad); err == nil {
			t.Errorf("MaxAttempts(%d) accepted", bad)
		}
	}
	if n, err := releasecontrol.MaxAttempts(0); err != nil || n != 3 {
		t.Errorf("MaxAttempts(0) = %d, %v; want default 3", n, err)
	}
}

func TestCIRerunsOnceThenDiagnoses(t *testing.T) {
	tests := []struct {
		o      releasecontrol.CIOutcome
		reruns int
		want   releasecontrol.CIAction
	}{
		{releasecontrol.CIPending, 0, releasecontrol.CIActionWait},
		{releasecontrol.CISuccess, 1, releasecontrol.CIActionPass},
		{releasecontrol.CIActionRequired, 0, releasecontrol.CIActionRerun},
		{releasecontrol.CINoJobs, 0, releasecontrol.CIActionRerun},
		{releasecontrol.CINoJobs, 1, releasecontrol.CIActionDiagnose},
		{releasecontrol.CIFailure, 0, releasecontrol.CIActionDiagnose},
		{"cancelled", 0, releasecontrol.CIActionDiagnose},
	}
	for _, tt := range tests {
		if got := releasecontrol.DecideCI(tt.o, tt.reruns); got != tt.want {
			t.Errorf("DecideCI(%s, %d) = %s, want %s", tt.o, tt.reruns, got, tt.want)
		}
	}
}

func TestRunStateMachineRecoveryResumeTransitions(t *testing.T) {
	hub, sup, admin := releaseplan.ActorHub, releaseplan.ActorSupervisor, releaseplan.ActorAdmin
	allowed := []struct {
		name  string
		from  releasecontrol.RunState
		to    releasecontrol.RunState
		actor releaseplan.Actor
	}{
		{"supervisor resumes needs_human to merging", releasecontrol.StateNeedsHuman, releasecontrol.StateMerging, sup},
		{"supervisor resumes needs_human to qualifying", releasecontrol.StateNeedsHuman, releasecontrol.StateQualifying, sup},
		{"supervisor resumes needs_human to releasing", releasecontrol.StateNeedsHuman, releasecontrol.StateReleasing, sup},
		{"admin resumes needs_human to merging", releasecontrol.StateNeedsHuman, releasecontrol.StateMerging, admin},
		{"admin resumes needs_human to qualifying", releasecontrol.StateNeedsHuman, releasecontrol.StateQualifying, admin},
		{"admin resumes needs_human to releasing", releasecontrol.StateNeedsHuman, releasecontrol.StateReleasing, admin},
		{"hub resumes retrying to merging", releasecontrol.StateRetrying, releasecontrol.StateMerging, hub},
		{"supervisor resumes retrying to merging", releasecontrol.StateRetrying, releasecontrol.StateMerging, sup},
		{"admin resumes retrying to merging", releasecontrol.StateRetrying, releasecontrol.StateMerging, admin},
		{"supervisor resumes retrying to qualifying", releasecontrol.StateRetrying, releasecontrol.StateQualifying, sup},
		{"admin resumes retrying to qualifying", releasecontrol.StateRetrying, releasecontrol.StateQualifying, admin},
		{"hub resumes retrying to releasing", releasecontrol.StateRetrying, releasecontrol.StateReleasing, hub},
		{"supervisor resumes retrying to releasing", releasecontrol.StateRetrying, releasecontrol.StateReleasing, sup},
		{"admin resumes retrying to releasing", releasecontrol.StateRetrying, releasecontrol.StateReleasing, admin},
	}
	for _, tt := range allowed {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := releasecontrol.CheckRun(releasecontrol.RunRequest{
				From: tt.from, To: tt.to, Event: releasecontrol.EventResume, Actor: tt.actor,
			}); err != nil {
				t.Fatalf("CheckRun(%s -> %s by %s) = %v, want allowed", tt.from, tt.to, tt.actor, err)
			}
			// OwnerGated: non-admin actors are refused when an admin owns the release;
			// another admin is allowed with WarnOwner.
			od, oerr := releasecontrol.CheckRun(releasecontrol.RunRequest{
				From: tt.from, To: tt.to, Event: releasecontrol.EventResume, Actor: tt.actor, Owned: true, IsOwner: false,
			})
			if tt.actor == admin {
				if oerr != nil || !od.WarnOwner {
					t.Fatalf("owned by other admin: got (%+v, %v), want allowed with WarnOwner", od, oerr)
				}
			} else if oerr == nil {
				t.Fatalf("owned by admin: %s -> %s by %s allowed, want refused", tt.from, tt.to, tt.actor)
			}
		})
	}

	refused := []struct {
		name  string
		from  releasecontrol.RunState
		to    releasecontrol.RunState
		actor releaseplan.Actor
	}{
		{"hub cannot resume needs_human to merging", releasecontrol.StateNeedsHuman, releasecontrol.StateMerging, hub},
		{"hub cannot resume needs_human to qualifying", releasecontrol.StateNeedsHuman, releasecontrol.StateQualifying, hub},
		{"hub cannot resume needs_human to releasing", releasecontrol.StateNeedsHuman, releasecontrol.StateReleasing, hub},
		{"hub cannot resume retrying to qualifying", releasecontrol.StateRetrying, releasecontrol.StateQualifying, hub},
		{"supervisor cannot resume needs_human to soaking", releasecontrol.StateNeedsHuman, releasecontrol.StateSoaking, sup},
		{"supervisor cannot resume needs_human to rolling_back", releasecontrol.StateNeedsHuman, releasecontrol.StateRollingBack, sup},
		{"supervisor cannot resume needs_human to retrying", releasecontrol.StateNeedsHuman, releasecontrol.StateRetrying, sup},
		{"admin cannot resume retrying to soaking", releasecontrol.StateRetrying, releasecontrol.StateSoaking, admin},
		{"admin cannot resume retrying to retrying", releasecontrol.StateRetrying, releasecontrol.StateRetrying, admin},
		{"supervisor cannot resume retrying to soaking", releasecontrol.StateRetrying, releasecontrol.StateSoaking, sup},
	}
	for _, tt := range refused {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := releasecontrol.CheckRun(releasecontrol.RunRequest{
				From: tt.from, To: tt.to, Event: releasecontrol.EventResume, Actor: tt.actor,
			}); err == nil {
				t.Fatalf("CheckRun(%s -> %s by %s) allowed, want refused", tt.from, tt.to, tt.actor)
			}
		})
	}
}
