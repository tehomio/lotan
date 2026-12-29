package supervisorflows

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/config"
)

type dpHarness struct {
	flow     *DeployFlow
	src      *FakeDeploySource
	cards    *FakeDeployApprovals
	relay    *FakeRelay
	counters *FakeCounters
	cfg      config.Supervisor
	guard    config.Guardrails
	now      time.Time
	reg      *Registry
}

func newDpHarness(t *testing.T, d DeployBead) *dpHarness {
	t.Helper()
	cfg := config.Supervisor{Deploy: config.DefaultSupervisorDeploy()}
	cfg.Deploy.Enabled = true
	d.ClientID, d.Repo, d.Bead = "host1", "/repo", "lotan-dep1"
	h := &dpHarness{
		src: &FakeDeploySource{List: []DeployBead{d}}, cards: &FakeDeployApprovals{}, relay: &FakeRelay{},
		counters: &FakeCounters{}, cfg: cfg, guard: config.Guardrails{NeverUnattended: []string{"destructive", "secrets"}},
		now: testNow,
	}
	h.flow = &DeployFlow{Source: h.src, Approvals: h.cards}
	var err error
	if h.reg, err = NewRegistry(h.flow); err != nil {
		t.Fatal(err)
	}
	return h
}

func (h *dpHarness) tick(t *testing.T) []WakeException {
	t.Helper()
	w, err := h.reg.Run(context.Background(), DeployFlowName, Env{
		Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, Relay: h.relay, Counters: h.counters, Guardrails: h.guard,
	})
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	return w
}

func (h *dpHarness) only(t *testing.T) (string, DeployCard, DeployDecision) {
	t.Helper()
	if len(h.cards.Cards) != 1 {
		t.Fatalf("cards = %+v; want exactly one", h.cards.Cards)
	}
	for id, c := range h.cards.Cards {
		return id, c, h.cards.Decisions[id]
	}
	return "", DeployCard{}, ""
}

func TestDeployPublishesCardWithBlastRadiusAndWaitsForApproval(t *testing.T) {
	h := newDpHarness(t, DeployBead{Title: "roll out v1", Unblocked: true, Files: []string{"cmd/x.go"}})
	h.src.Blast = &DeployBlastRadius{Dangerous: true, Matches: []string{"live rollout"}, Callout: "⚠️ live rollout"}
	h.cfg.Deploy.RequireApproval = true
	h.cfg.Deploy.Persona = "deployer"

	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("publishing woke the LLM: %+v", ws)
	}
	_, card, dec := h.only(t)
	if dec != DeployPending || card.Kind != "deploy" || card.Repo != "/repo" {
		t.Fatalf("card = %+v decision %q; want a pending deploy card", card, dec)
	}
	if !strings.Contains(card.Details, `"live rollout"`) || !strings.Contains(card.Summary, "lotan-dep1") {
		t.Fatalf("card lacks the blast-radius summary: %+v", card)
	}

	// Still pending: nothing more happens, and the script is not re-run.
	if ws := h.tick(t); len(ws) != 0 || h.src.BlastRuns != 1 {
		t.Fatalf("second tick woke %+v or re-ran the script (%d)", ws, h.src.BlastRuns)
	}

	// The operator approves: one deploy-exec wake carrying card, persona and summary.
	id, _, _ := h.only(t)
	h.cards.Decisions[id] = DeployApproved
	ws := h.tick(t)
	if len(ws) != 1 || ws[0].Kind != WakeDeployExec || ws[0].Target != "lotan-dep1" {
		t.Fatalf("wakes = %+v; want one deploy-exec", ws)
	}
	if ws[0].Facts["card_id"] != id || ws[0].Facts["persona"] != h.cfg.Deploy.Persona ||
		!strings.Contains(ws[0].Facts["blast_radius"].(string), "live rollout") {
		t.Fatalf("exec facts = %+v", ws[0].Facts)
	}
	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("deploy-exec repeated: %+v", ws)
	}
}

func TestDeployRejectedCardIsNeverDispatched(t *testing.T) {
	h := newDpHarness(t, DeployBead{Unblocked: true})
	h.tick(t)
	id, _, _ := h.only(t)
	h.cards.Decisions[id] = DeployRejected
	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("rejected deploy woke the LLM: %+v", ws)
	}
	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("rejected deploy woke on a later tick: %+v", ws)
	}
	if _, _, dec := h.only(t); dec != DeployRejected {
		t.Fatalf("decision = %q; want it to stay rejected", dec)
	}
}

func TestDeployHonoursAskApprovalOnAlreadyPendingCard(t *testing.T) {
	h := newDpHarness(t, DeployBead{Unblocked: true})
	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("publishing woke the LLM: %+v", ws)
	}
	if _, _, dec := h.only(t); dec != DeployPending {
		t.Fatalf("decision = %q; want pending", dec)
	}

	h.src.List[0].AskApproved = true
	ws := h.tick(t)
	id, _, dec := h.only(t)
	if dec != DeployApproved || !strings.Contains(h.cards.Notes[id], "lotan ask") {
		t.Fatalf("decision %q note %q; want the ask approval recorded", dec, h.cards.Notes[id])
	}
	if len(ws) != 1 || ws[0].Kind != WakeDeployExec {
		t.Fatalf("wakes = %+v; want one deploy-exec", ws)
	}
	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("deploy-exec repeated: %+v", ws)
	}
}

func TestDeployIgnoresBlockedBeadsUntilUnblockedOrAskApproved(t *testing.T) {
	h := newDpHarness(t, DeployBead{})
	h.tick(t)
	if len(h.cards.Cards) != 0 {
		t.Fatalf("a blocked deploy got a card: %+v", h.cards.Cards)
	}

	h = newDpHarness(t, DeployBead{AskApproved: true})
	ws := h.tick(t)
	id, _, dec := h.only(t)
	if dec != DeployApproved || !strings.Contains(h.cards.Notes[id], "lotan ask") {
		t.Fatalf("decision %q note %q; want the ask approval recorded", dec, h.cards.Notes[id])
	}
	if len(ws) != 1 || ws[0].Kind != WakeDeployExec {
		t.Fatalf("wakes = %+v; want deploy-exec for the asked deploy", ws)
	}
}

func TestDeployRequireApprovalFalseAutoApprovesOnlyWhenSafe(t *testing.T) {
	cases := []struct {
		name  string
		bead  DeployBead
		mod   func(*dpHarness)
		auto  bool
		guard bool
	}{
		{"clear", DeployBead{Unblocked: true, Files: []string{"cmd/x.go"}}, nil, true, false},
		{"never_unattended label", DeployBead{Unblocked: true, Labels: []string{"destructive"}}, nil, false, true},
		{"never_unattended path", DeployBead{Unblocked: true, Files: []string{"deploy/secrets/app.yaml"}}, nil, false, true},
		{"blast radius script failed", DeployBead{Unblocked: true},
			func(h *dpHarness) { h.src.BlastErr = errors.New("boom") }, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newDpHarness(t, c.bead)
			h.cfg.Deploy.RequireApproval = false
			if c.mod != nil {
				c.mod(h)
			}
			ws := h.tick(t)
			id, card, dec := h.only(t)
			if c.auto {
				if dec != DeployApproved || h.cards.Notes[id] == "" || len(ws) != 1 || ws[0].Kind != WakeDeployExec {
					t.Fatalf("decision %q wakes %+v note %q; want auto-approved with audit note and exec", dec, ws, h.cards.Notes[id])
				}
				return
			}
			if dec != DeployPending || len(ws) != 0 {
				t.Fatalf("decision %q wakes %+v; want a human to decide", dec, ws)
			}
			if c.guard && !strings.Contains(card.Summary, "never_unattended") {
				t.Fatalf("summary %q does not name the guardrail", card.Summary)
			}
		})
	}
}

func TestDeployPostDeployClearsDependentsOnceClosed(t *testing.T) {
	h := newDpHarness(t, DeployBead{Unblocked: true, InDrain: true, Dependents: []DeployDependent{{"host2", "r1"}, {"host1", "r2"}}})
	h.cfg.Deploy.RequireApproval = false
	if ws := h.tick(t); len(ws) != 1 || ws[0].Kind != WakeDeployExec {
		t.Fatalf("wakes = %+v; want deploy-exec", ws)
	}

	// Subagent not finished: nothing yet.
	if ws := h.tick(t); len(ws) != 0 || len(h.relay.Calls()) != 0 {
		t.Fatalf("acted while the deploy ran: %+v %v", ws, h.relay.Calls())
	}

	// Finished but the bead is open: flagged, not cleared.
	h.src.List[0].Finished = true
	ws := h.tick(t)
	if len(ws) != 1 || ws[0].Kind != WakeDeployBeadUnclosed || len(h.relay.Calls()) != 0 {
		t.Fatalf("wakes = %+v calls %v; want deploy-bead-unclosed only", ws, h.relay.Calls())
	}

	// Closed: dependents cleared exactly once.
	h.src.List[0].Closed = true
	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("closure woke the LLM: %+v", ws)
	}
	if want := []string{"clear host2 r1", "clear host1 r2"}; !slices.Equal(h.relay.Calls(), want) {
		t.Fatalf("calls = %v; want %v", h.relay.Calls(), want)
	}
	h.tick(t)
	if n := len(h.relay.Calls()); n != 2 {
		t.Fatalf("cleared again after completion: %v", h.relay.Calls())
	}
}

// emitted runs one deploy tick and returns the wakes and every dedup key it
// emitted, which is what closes a tracked escalation once a key is gone.
func (h *dpHarness) emitted(t *testing.T) ([]WakeException, map[string]bool) {
	t.Helper()
	rep, err := h.reg.RunReport(context.Background(), DeployFlowName, Env{
		Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, Relay: h.relay, Counters: h.counters, Guardrails: h.guard,
	})
	if err != nil {
		t.Fatalf("tick: %v", err)
	}
	return rep.Wakes, rep.Emitted
}

func TestDeployBeadUnclosedWakesOnceAndStopsWhenTheConditionClears(t *testing.T) {
	for _, tc := range []struct {
		name  string
		clear func(*DeployBead)
	}{
		{"bead closed", func(d *DeployBead) { d.Closed = true }},
		{"a conductor run picked it up", func(d *DeployBead) { d.Running = true }},
		{"its drain ended", func(d *DeployBead) { d.InDrain = false }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDpHarness(t, DeployBead{Unblocked: true, InDrain: true})
			h.cfg.Deploy.RequireApproval = false
			h.tick(t)
			h.src.List[0].Finished = true

			ws, keys := h.emitted(t)
			if len(ws) != 1 || ws[0].Kind != WakeDeployBeadUnclosed || !keys[ws[0].DedupKey] {
				t.Fatalf("wakes = %+v keys %v; want one deploy-bead-unclosed", ws, keys)
			}
			key := ws[0].DedupKey
			// Still unclosed: the key stays emitted (its escalation stays open)
			// but the wake is not repeated.
			if ws, keys := h.emitted(t); len(ws) != 0 || !keys[key] {
				t.Fatalf("repeat tick wakes %+v keys %v; want the key kept and no wake", ws, keys)
			}

			tc.clear(&h.src.List[0])
			if ws, keys := h.emitted(t); keys[key] || slices.ContainsFunc(ws, func(w WakeException) bool { return w.Kind == WakeDeployBeadUnclosed }) {
				t.Fatalf("wakes %+v keys %v after %s; want deploy-bead-unclosed gone", ws, keys, tc.name)
			}
		})
	}
}

func TestDeployClearFailureRetriesAndUnsupportedLoopWakes(t *testing.T) {
	h := newDpHarness(t, DeployBead{Unblocked: true, Dependents: []DeployDependent{{"host2", "r1"}}})
	h.cfg.Deploy.RequireApproval = false
	h.tick(t)
	h.src.List[0].Closed = true

	h.relay.Err = map[string]error{"clear": errors.New("hub down")}
	if _, err := h.reg.Run(context.Background(), DeployFlowName, Env{
		Config: h.cfg, Now: h.now, Relay: h.relay, Counters: h.counters, Guardrails: h.guard,
	}); err == nil {
		t.Fatal("a failed clear was swallowed")
	}

	h.relay.Err = map[string]error{"clear": ErrRelayUnsupported}
	ws := h.tick(t)
	if len(ws) != 1 || ws[0].Kind != WakeDeployRelayUnsupported || len(h.relay.Calls()) != 2 {
		t.Fatalf("wakes = %+v calls %v; want a retry that wakes for the old loop", ws, h.relay.Calls())
	}
	h.tick(t)
	if len(h.relay.Calls()) != 2 {
		t.Fatalf("kept retrying after completion: %v", h.relay.Calls())
	}
}

func TestDeployWithdrawsPendingCardsOfClosedOrOutOfScopeBeads(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(h *dpHarness)
	}{
		{"closed", func(h *dpHarness) { h.src.List[0].Closed = true }},
		{"out of scope", func(h *dpHarness) { h.src.List = nil }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newDpHarness(t, DeployBead{Unblocked: true})
			h.cfg.Deploy.RequireApproval = true
			h.tick(t)
			if _, _, dec := h.only(t); dec != DeployPending {
				t.Fatalf("decision = %q; want a pending card", dec)
			}
			tc.change(h)
			if ws := h.tick(t); len(ws) != 0 {
				t.Fatalf("withdrawing woke the LLM: %+v", ws)
			}
			if len(h.cards.Cards) != 0 {
				t.Fatalf("cards = %+v; want the stale card withdrawn", h.cards.Cards)
			}
		})
	}
}

func TestDeployKeepsCardsOfInScopeAndUnreadRepositories(t *testing.T) {
	h := newDpHarness(t, DeployBead{Unblocked: true})
	h.cfg.Deploy.RequireApproval = true
	h.tick(t)

	// Blocked again but still listed: the card stays for the operator.
	h.src.List[0].Unblocked = false
	h.tick(t)
	if _, _, dec := h.only(t); dec != DeployPending {
		t.Fatalf("decision = %q; want the listed bead's card kept pending", dec)
	}

	// The repository could not be read: its card is not evidence of anything.
	h.src.List, h.src.ListErr = nil, &DeployListError{Repos: []string{"/repo"}, Err: errors.New("bd down")}
	h.tick(t)
	if _, _, dec := h.only(t); dec != DeployPending {
		t.Fatalf("decision = %q; want the unread repository's card kept", dec)
	}
}

func TestDeployCardCarriesBoundedBeadContextBesideTheBlastRadius(t *testing.T) {
	h := newDpHarness(t, DeployBead{
		Title: "Roll out ingress", Unblocked: true, Labels: []string{"deploy", "infra"}, Files: []string{"infra/prod"},
		Parent: "lotan-e1", ParentTitle: "Ingress rework", ExternalRef: "gh-42",
		Description: "Apply the root\n- run the probe\n" + strings.Repeat("x", 5000),
	})
	h.src.Blast = &DeployBlastRadius{Dangerous: true, Matches: []string{"infra/prod/main.tf"}, Callout: "touches prod"}
	h.cfg.Deploy.RequireApproval = true
	h.tick(t)
	_, card, _ := h.only(t)

	// Older readers parse the {dangerous, matches, callout} shape unchanged.
	var blast DeployBlastRadius
	if err := json.Unmarshal([]byte(card.Details), &blast); err != nil || !blast.Dangerous ||
		!slices.Equal(blast.Matches, []string{"infra/prod/main.tf"}) || blast.Callout != "touches prod" {
		t.Fatalf("blast radius = %+v (%v); want it preserved in %s", blast, err, card.Details)
	}
	d, ok := ParseDeployCardDetails(card.Details)
	if !ok || d.Bead != "lotan-dep1" || d.Title != "Roll out ingress" || d.Epic == nil ||
		*d.Epic != (DeployEpic{ID: "lotan-e1", Title: "Ingress rework"}) || !slices.Equal(d.Labels, []string{"deploy", "infra"}) ||
		!slices.Equal(d.Files, []string{"infra/prod"}) || d.ExternalRef != "gh-42" {
		t.Fatalf("details = %+v; want the bead context", d)
	}
	if !strings.HasPrefix(d.Description, "Apply the root\n- run the probe\n") || len(d.Description) > 2000 ||
		!strings.HasSuffix(d.Description, "…") {
		t.Fatalf("description = %d bytes %q...; want it bounded and marked as cut", len(d.Description), d.Description[:40])
	}
}

func TestDeployOperatorApprovalIsAttestedOnTheBeadAndHandedToTheWorker(t *testing.T) {
	h := newDpHarness(t, DeployBead{Unblocked: true, Files: []string{"infra/prod"}})
	h.src.Blast = &DeployBlastRadius{Dangerous: true, Matches: []string{"infra/prod/main.tf"}, Callout: "touches prod"}
	h.src.Commit = "abc123"
	h.cfg.Deploy.RequireApproval = true
	h.tick(t)
	id, _, _ := h.only(t)

	h.cards.Decisions[id], h.cards.Notes[id] = DeployApproved, "go ahead"
	h.cards.DecidedBy = map[string]string{id: DeployDecidedByOperator}
	ws := h.tick(t)
	if len(ws) != 1 || ws[0].Kind != WakeDeployExec {
		t.Fatalf("wakes = %+v; want one deploy-exec", ws)
	}
	if len(h.src.Attested) != 1 {
		t.Fatalf("attestations = %+v; want one", h.src.Attested)
	}
	a := h.src.Attested[0]
	if a.Schema != DeployAttestationSchema || a.ApprovalID != id || a.Verdict != "approved" || a.DecidedBy != "operator" ||
		a.Note != "go ahead" || a.ApprovedAt.IsZero() || a.Scope.Bead != "lotan-dep1" || !a.Scope.Dangerous ||
		!slices.Equal(a.Scope.BlastMatches, []string{"infra/prod/main.tf"}) || !slices.Equal(a.Scope.Files, []string{"infra/prod"}) {
		t.Fatalf("attestation = %+v", a)
	}
	got, _ := ws[0].Facts["approval_attestation"].(map[string]any)
	scope, _ := got["scope"].(map[string]any)
	if got["approval_id"] != id || got["verdict"] != "approved" || scope["commit"] != "abc123" ||
		got["note"] != nil || scope["files"] != nil {
		t.Fatalf("facts = %+v; want the compact recorded attestation handed to the worker", ws[0].Facts)
	}
	var blast map[string]any
	if err := json.Unmarshal([]byte(ws[0].Facts["blast_radius"].(string)), &blast); err != nil ||
		blast["dangerous"] != true || blast["callout"] != "touches prod" || len(blast) != 3 {
		t.Fatalf("blast_radius fact = %v (%v); want the blast radius only", ws[0].Facts["blast_radius"], err)
	}
}

func TestDeployPublishesNoCommitlessCardWhileTheHeadIsNotReadyYet(t *testing.T) {
	h := newDpHarness(t, DeployBead{Unblocked: true, Files: []string{"infra/prod"}})
	h.cfg.Deploy.RequireApproval = false
	h.src.Commit = "abc123"
	notReady := errors.New("mirror is still being cloned")
	h.src.HeadErr = &NotReadyError{Err: notReady}
	var logged []string
	ws, err := h.reg.Run(context.Background(), DeployFlowName, Env{
		Config: h.cfg, Now: h.now, Trigger: TriggerPeriodic, Relay: h.relay, Counters: h.counters, Guardrails: h.guard,
		Logf: func(f string, a ...any) { logged = append(logged, f) },
	})
	if !errors.Is(err, notReady) || len(ws) != 0 || len(h.cards.Cards) != 0 || len(logged) != 0 {
		t.Fatalf("not-ready tick: wakes %+v, err %v, cards %+v, logs %q; want a quiet skip with no card", ws, err, h.cards.Cards, logged)
	}

	// Once the HEAD is readable the card carries it and the deploy goes ahead.
	h.src.HeadErr = nil
	ws = h.tick(t)
	if _, card, _ := h.only(t); !strings.Contains(card.Details, "abc123") || len(ws) != 1 || ws[0].Kind != WakeDeployExec {
		t.Fatalf("card %+v, wakes %+v; want a card at the HEAD and one deploy-exec", card, ws)
	}
}

func TestDeployAutoApprovalIsNotAttestedAndAttestFailureStillDispatches(t *testing.T) {
	h := newDpHarness(t, DeployBead{Unblocked: true})
	h.cfg.Deploy.RequireApproval = false
	if ws := h.tick(t); len(ws) != 1 || ws[0].Facts["approval_attestation"] != nil || len(h.src.Attested) != 0 {
		t.Fatalf("wakes %+v attested %+v; want an unattested auto-approved dispatch", ws, h.src.Attested)
	}

	h = newDpHarness(t, DeployBead{Unblocked: true})
	h.cfg.Deploy.RequireApproval = true
	h.src.AttestErr = errors.New("bd down")
	h.tick(t)
	id, _, _ := h.only(t)
	h.cards.Decisions[id] = DeployApproved
	h.cards.DecidedBy = map[string]string{id: DeployDecidedByOperator}
	if ws := h.tick(t); len(ws) != 1 || ws[0].Kind != WakeDeployExec || ws[0].Facts["approval_attestation"] != nil {
		t.Fatalf("wakes = %+v; want a dispatch without an attestation, so the worker asks", ws)
	}
}

func TestDeployApprovalIsNotAttestedWhenTheScopeDriftedFromTheCard(t *testing.T) {
	// asked is how many times the attester may be asked: the flow itself
	// refuses a card whose scope it can check, and only the attester knows
	// whether HEAD moved.
	for name, tc := range map[string]struct {
		drift func(h *dpHarness)
		asked int
	}{
		"files changed": {func(h *dpHarness) { h.src.List[0].Files = []string{"infra/prod", "infra/dns"} }, 0},
		"HEAD moved":    {func(h *dpHarness) { h.src.Commit = "def456" }, 1},
		// The card is published while HEAD is unreadable; HEAD then becomes
		// readable, but the card still never named the approved commit.
		"no commit":   {func(h *dpHarness) { h.src.Commit = "abc123" }, 0},
		"bad details": {func(h *dpHarness) {}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			h := newDpHarness(t, DeployBead{Unblocked: true, Files: []string{"infra/prod"}})
			h.cfg.Deploy.RequireApproval = true
			if name != "no commit" {
				h.src.Commit = "abc123"
			}
			h.tick(t)
			id, card, _ := h.only(t)
			if name == "bad details" {
				card.Details = "not json"
				h.cards.Cards[id] = card
			}
			tc.drift(h)
			h.cards.Decisions[id] = DeployApproved
			h.cards.DecidedBy = map[string]string{id: DeployDecidedByOperator}
			ws := h.tick(t)
			if len(ws) != 1 || ws[0].Kind != WakeDeployExec || ws[0].Facts["approval_attestation"] != nil || len(h.src.Attested) != 0 {
				t.Fatalf("wakes %+v attested %+v; want a dispatch without an attestation, so the worker asks", ws, h.src.Attested)
			}
			if h.src.AttestCalls != tc.asked {
				t.Fatalf("attester asked %d times; want %d", h.src.AttestCalls, tc.asked)
			}
		})
	}
}

func TestDeployCardRedactsSecretsFromTheBeadText(t *testing.T) {
	secrets := []string{
		"https://deploy:hunter2pass@registry.example.com", "Bearer eyJhbGciOiJIUzI1NiJ9.payload",
		"password=s3cr3tvalue", "ghp_abcdefghijklmnopqrstuvwxyz0123456789", "AKIAABCDEFGHIJKLMNOP",
		"-----BEGIN RSA PRIVATE KEY-----\nMIIEowIBAAKCAQEA\n-----END RSA PRIVATE KEY-----",
	}
	h := newDpHarness(t, DeployBead{
		Title: "Rotate with token=tok3nvalue", Unblocked: true,
		Description: "Steps:\n" + strings.Join(secrets, "\n"),
		Labels:      []string{"deploy", "password=l4belsecret"}, Files: []string{"infra/prod?token=f1lesecret"},
	})
	h.src.Blast = &DeployBlastRadius{Callout: "uses hvs.CAESIabcdefghijklmnop"}
	h.cfg.Deploy.RequireApproval = true
	h.tick(t)
	_, card, _ := h.only(t)
	for _, leak := range []string{"hunter2pass", "eyJhbGciOiJIUzI1NiJ9", "s3cr3tvalue", "ghp_abcdef", "AKIAABCDEF", "MIIEowIBAAKCAQEA", "tok3nvalue", "hvs.CAES", "l4belsecret", "f1lesecret"} {
		if strings.Contains(card.Details, leak) || strings.Contains(card.Summary, leak) {
			t.Fatalf("card leaks %q:\nsummary %s\ndetails %s", leak, card.Summary, card.Details)
		}
	}
	if d, _ := ParseDeployCardDetails(card.Details); !strings.HasPrefix(d.Description, "Steps:") || !strings.Contains(d.Description, "[REDACTED]") {
		t.Fatalf("description = %q; want the text kept with secrets redacted", d.Description)
	}
}

func TestDeployPerRepoRequireApprovalAndNeverUnattendedFailClosed(t *testing.T) {
	boolPtr := func(v bool) *bool { return &v }
	cases := []struct {
		name           string
		globalRequire  bool
		bead           DeployBead
		wantAuto       bool
		wantGuardLabel bool
	}{
		{
			name:          "per-repo require_approval=true overrides global false",
			globalRequire: false,
			bead:          DeployBead{Unblocked: true, Files: []string{"cmd/app.go"}, RequireApproval: boolPtr(true)},
			wantAuto:      false,
		},
		{
			name:          "per-repo require_approval=false overrides global true when safe",
			globalRequire: true,
			bead:          DeployBead{Unblocked: true, Files: []string{"cmd/app.go"}, RequireApproval: boolPtr(false)},
			wantAuto:      true,
		},
		{
			name:           "per-repo never_unattended blocks auto-approval even when require_approval=false",
			globalRequire:  true,
			bead:           DeployBead{Unblocked: true, Files: []string{"services/payments/main.go"}, RequireApproval: boolPtr(false), NeverUnattended: []string{"payments"}},
			wantAuto:       false,
			wantGuardLabel: true,
		},
		{
			name:           "global never_unattended still applies alongside per-repo tokens",
			globalRequire:  false,
			bead:           DeployBead{Unblocked: true, Labels: []string{"destructive"}, NeverUnattended: []string{"payments"}},
			wantAuto:       false,
			wantGuardLabel: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newDpHarness(t, tc.bead)
			h.cfg.Deploy.RequireApproval = tc.globalRequire
			ws := h.tick(t)
			_, card, dec := h.only(t)
			if tc.wantAuto {
				if dec != DeployApproved || len(ws) != 1 || ws[0].Kind != WakeDeployExec {
					t.Fatalf("decision=%q wakes=%+v; want auto-approved deploy-exec", dec, ws)
				}
				return
			}
			if dec != DeployPending || len(ws) != 0 {
				t.Fatalf("decision=%q wakes=%+v; want pending with no wake", dec, ws)
			}
			if tc.wantGuardLabel && !strings.Contains(card.Summary, "never_unattended") {
				t.Fatalf("summary %q does not name never_unattended", card.Summary)
			}
		})
	}
}

func TestBlanketDeployAuthActiveAtBoundaries(t *testing.T) {
	now := testNow
	cases := []struct {
		name string
		auth *BlanketDeployAuth
		at   time.Time
		want bool
	}{
		{"nil receiver", nil, now, false},
		{"empty grant id", &BlanketDeployAuth{NoExpiry: true}, now, false},
		{"revoked timed grant", &BlanketDeployAuth{GrantID: "g1", ExpiresAt: now.Add(time.Hour), RevokedAt: now.Add(-time.Minute)}, now, false},
		{"revoked no-expiry grant", &BlanketDeployAuth{GrantID: "g1", NoExpiry: true, RevokedAt: now.Add(-time.Minute)}, now, false},
		{"missing expires_at without no_expiry", &BlanketDeployAuth{GrantID: "g1"}, now, false},
		{"zero now with timed grant", &BlanketDeployAuth{GrantID: "g1", ExpiresAt: now.Add(time.Hour)}, time.Time{}, false},
		{"active before expiry", &BlanketDeployAuth{GrantID: "g1", ExpiresAt: now.Add(time.Second)}, now, true},
		{"expired at exact boundary", &BlanketDeployAuth{GrantID: "g1", ExpiresAt: now}, now, false},
		{"active no-expiry grant", &BlanketDeployAuth{GrantID: "g1", NoExpiry: true}, now, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.auth.ActiveAt(tc.at); got != tc.want {
				t.Fatalf("ActiveAt = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDeployBlanketAuthWaivesGuardrailsAndAttestsGrantProvenance(t *testing.T) {
	grantedAt := testNow.Add(-15 * time.Minute)
	expiresAt := testNow.Add(2 * time.Hour)

	cases := []struct {
		name     string
		auth     *BlanketDeployAuth
		blastErr error
		wantExp  bool
	}{
		{
			name: "timed grant waives require_approval and dangerous blast radius",
			auth: &BlanketDeployAuth{
				GrantID: "grant-123", GrantedBy: "aaron", GrantedAt: grantedAt, ExpiresAt: expiresAt, Note: "release window",
			},
			wantExp: true,
		},
		{
			name: "no-expiry grant waives failed blast_radius and omits expires_at in JSON",
			auth: &BlanketDeployAuth{
				GrantID: "grant-456", GrantedBy: "aaron", GrantedAt: grantedAt, NoExpiry: true,
			},
			blastErr: errors.New("blast script failed"),
			wantExp:  false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newDpHarness(t, DeployBead{
				Unblocked:   true,
				Labels:      []string{"deploy"},
				Files:       []string{"deploy/secrets/prod.yaml"},
				BlanketAuth: tc.auth,
			})
			h.cfg.Deploy.RequireApproval = true
			h.src.Commit = "deadbeef"
			h.src.Blast = &DeployBlastRadius{Dangerous: true, Matches: []string{"deploy/secrets/prod.yaml"}, Callout: "touches prod secrets"}
			h.src.BlastErr = tc.blastErr

			ws := h.tick(t)
			id, _, dec := h.only(t)
			if dec != DeployApproved {
				t.Fatalf("decision = %q, want %q", dec, DeployApproved)
			}
			if !strings.Contains(h.cards.Notes[id], tc.auth.GrantID) {
				t.Fatalf("card resolve note = %q, want grant id %q", h.cards.Notes[id], tc.auth.GrantID)
			}
			if len(ws) != 1 || ws[0].Kind != WakeDeployExec {
				t.Fatalf("wakes = %+v, want one deploy-exec", ws)
			}
			if len(h.src.Attested) != 1 {
				t.Fatalf("attested = %+v, want 1", h.src.Attested)
			}
			a := h.src.Attested[0]
			if a.Schema != DeployAttestationSchema || a.DecidedBy != DeployDecidedByBlanket ||
				a.GrantID != tc.auth.GrantID || a.GrantedBy != tc.auth.GrantedBy ||
				!a.GrantedAt.Equal(grantedAt.UTC()) || !a.Scope.Dangerous {
				t.Fatalf("attestation = %+v, want blanket provenance on dangerous scope", a)
			}
			if tc.wantExp && !a.ExpiresAt.Equal(expiresAt.UTC()) {
				t.Fatalf("ExpiresAt = %v, want %v", a.ExpiresAt, expiresAt.UTC())
			}
			if !tc.wantExp && !a.ExpiresAt.IsZero() {
				t.Fatalf("ExpiresAt = %v, want zero for no-expiry grant", a.ExpiresAt)
			}
			raw, err := json.Marshal(a)
			if err != nil {
				t.Fatalf("marshal attestation: %v", err)
			}
			var decoded map[string]any
			if err := json.Unmarshal(raw, &decoded); err != nil {
				t.Fatalf("unmarshal attestation: %v", err)
			}
			if decoded["decided_by"] != DeployDecidedByBlanket || decoded["grant_id"] != tc.auth.GrantID || decoded["granted_by"] != tc.auth.GrantedBy {
				t.Fatalf("attestation JSON = %s", raw)
			}
			if _, hasExp := decoded["expires_at"]; hasExp != tc.wantExp {
				t.Fatalf("expires_at presence = %v, want %v in %s", hasExp, tc.wantExp, raw)
			}
			facts, _ := ws[0].Facts["approval_attestation"].(map[string]any)
			if facts["decided_by"] != DeployDecidedByBlanket || facts["grant_id"] != tc.auth.GrantID {
				t.Fatalf("wake attestation facts = %+v", facts)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
// @spec-drift-reviewed: lotan-r8fj3
func TestDeployBlanketAuthNeverWaivesANeverUnattendedLabel(t *testing.T) {
	auth := &BlanketDeployAuth{GrantID: "grant-nu", GrantedBy: "aaron", GrantedAt: testNow.Add(-time.Minute), NoExpiry: true}
	for name, d := range map[string]DeployBead{
		"server token":     {Unblocked: true, Labels: []string{"deploy", "destructive"}, BlanketAuth: auth},
		"repository token": {Unblocked: true, Labels: []string{"deploy", "area:prod"}, NeverUnattended: []string{"prod"}, BlanketAuth: auth},
		"dimension token":  {Unblocked: true, Labels: []string{"deploy", "destructive:yes"}, BlanketAuth: auth},
	} {
		t.Run(name, func(t *testing.T) {
			h := newDpHarness(t, d)
			h.cfg.Deploy.RequireApproval = false
			h.src.Commit = "deadbeef"
			ws := h.tick(t)
			if _, _, dec := h.only(t); dec != DeployPending {
				t.Fatalf("decision = %q, want %q: a blanket grant must not settle a never_unattended bead", dec, DeployPending)
			}
			if len(ws) != 0 || len(h.src.Attested) != 0 {
				t.Fatalf("wakes = %+v, attested = %+v; want no deploy-exec and no attestation", ws, h.src.Attested)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
func TestDeployBlanketAuthNeverSettlesANeedsHumanOrNeedsSpecBead(t *testing.T) {
	auth := &BlanketDeployAuth{GrantID: "grant-nh", GrantedBy: "aaron", GrantedAt: testNow.Add(-time.Minute), NoExpiry: true}
	for _, label := range []string{"needs-human", "Needs-Spec", "needs-human:yes"} {
		t.Run(label, func(t *testing.T) {
			h := newDpHarness(t, DeployBead{Unblocked: true, Labels: []string{"deploy", label}, BlanketAuth: auth})
			h.cfg.Deploy.RequireApproval = true
			h.src.Commit = "deadbeef"
			ws := h.tick(t)
			if _, _, dec := h.only(t); dec != DeployPending {
				t.Fatalf("decision = %q, want %q: a blanket grant must not settle a %s bead", dec, DeployPending, label)
			}
			if len(ws) != 0 || len(h.src.Attested) != 0 {
				t.Fatalf("wakes = %+v, attested = %+v; want no deploy-exec and no attestation", ws, h.src.Attested)
			}
		})
	}
}

// @spec-ref: openspec/specs/lotan/supervisor-server-actions/defects-and-ops/spec.md#Supervisor DeployFlow, DeployRunner, and hubdeploy.Executor honor live blanket deploy authorization under deploy_hold precedence
func TestDeployRechecksTheGrantBeforeDispatchingACardSettledUnderIt(t *testing.T) {
	auth := &BlanketDeployAuth{GrantID: "grant-re", GrantedBy: "aaron", GrantedAt: testNow.Add(-time.Minute), NoExpiry: true}
	revoked := *auth
	revoked.RevokedAt = testNow.Add(-time.Second)
	// seed leaves a card approved under auth on an earlier tick, its
	// deploy-exec not yet spent, marked blanket by its note or, when
	// byDecidedBy, by its decided_by alone.
	seedMarked := func(t *testing.T, d DeployBead, byDecidedBy bool) (*dpHarness, string) {
		t.Helper()
		h := newDpHarness(t, d)
		h.cfg.Deploy.RequireApproval = true
		h.src.Commit = "deadbeef"
		bead := h.src.List[0]
		id := DeployCardID(bead)
		details := `{"commit":"deadbeef","files":[]}`
		h.cards.Cards = map[string]DeployCard{id: {ID: id, Kind: DeployCardKind, Details: details}}
		h.cards.Decisions = map[string]DeployDecision{id: DeployApproved}
		if byDecidedBy {
			h.cards.DecidedBy = map[string]string{id: DeployDecidedByBlanket}
		} else {
			h.cards.Notes = map[string]string{id: blanketApprovalNote(auth)}
		}
		return h, DeployExecKey(bead)
	}
	seed := func(t *testing.T, d DeployBead) (*dpHarness, string) { return seedMarked(t, d, false) }
	held := map[string]DeployBead{
		"grant revoked":                   {Unblocked: true, Labels: []string{"deploy"}, BlanketAuth: &revoked},
		"bead labelled needs-human since": {Unblocked: true, Labels: []string{"deploy", "needs-human"}, BlanketAuth: auth},
	}
	for name, d := range held {
		for mark, byDecidedBy := range map[string]bool{"note": false, "decided_by": true} {
			t.Run(name+"/"+mark, func(t *testing.T) {
				h, execKey := seedMarked(t, d, byDecidedBy)
				if ws := h.tick(t); len(ws) != 0 {
					t.Fatalf("wakes = %+v, want no deploy-exec", ws)
				}
				if got := h.counters.Get(execKey); got != 0 {
					t.Fatalf("exec key = %d, want 0", got)
				}
			})
		}
	}
	for name, tc := range map[string]struct {
		d    DeployBead
		want string
	}{
		"grant live and labels clear":   {DeployBead{Unblocked: true, Labels: []string{"deploy"}, BlanketAuth: auth}, DeployDecidedByBlanket},
		"ask approved after revocation": {DeployBead{AskApproved: true, Labels: []string{"deploy"}, BlanketAuth: &revoked}, DeployDecidedByAsk},
	} {
		t.Run(name, func(t *testing.T) {
			h, execKey := seed(t, tc.d)
			ws := h.tick(t)
			if len(ws) != 1 || ws[0].Kind != WakeDeployExec {
				t.Fatalf("wakes = %+v, want one deploy-exec", ws)
			}
			if got := h.counters.Get(execKey); got != 1 {
				t.Fatalf("exec key = %d, want 1", got)
			}
			facts, _ := ws[0].Facts["approval_attestation"].(map[string]any)
			if facts["decided_by"] != tc.want {
				t.Fatalf("attestation facts = %+v, want decided_by %q", facts, tc.want)
			}
		})
	}
}

func TestDeployHoldOverridesBlanketAuthAndDoesNotSpendExecKey(t *testing.T) {
	auth := &BlanketDeployAuth{
		GrantID: "grant-hold", GrantedBy: "aaron", GrantedAt: testNow.Add(-time.Minute), ExpiresAt: testNow.Add(time.Hour),
	}
	h := newDpHarness(t, DeployBead{
		Unblocked:   true,
		DeployHold:  true,
		BlanketAuth: auth,
	})
	h.cfg.Deploy.RequireApproval = true
	h.src.Commit = "abc123"

	// Under deploy_hold, card stays pending, no exec wake, execKey not spent.
	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("wakes under deploy_hold = %+v, want none", ws)
	}
	id, _, dec := h.only(t)
	if dec != DeployPending {
		t.Fatalf("decision under deploy_hold = %q, want pending", dec)
	}
	execKey := DeployExecKey(h.src.List[0])
	if got := h.counters.Get(execKey); got != 0 {
		t.Fatalf("execKey count under deploy_hold = %d, want 0", got)
	}

	// Even if an operator approves the card while deploy_hold is active,
	// dispatch is still suppressed and execKey stays unspent.
	h.cards.Decisions[id] = DeployApproved
	h.cards.DecidedBy = map[string]string{id: DeployDecidedByOperator}
	if ws := h.tick(t); len(ws) != 0 {
		t.Fatalf("wakes for operator-approved card under deploy_hold = %+v, want none", ws)
	}
	if got := h.counters.Get(execKey); got != 0 {
		t.Fatalf("execKey count after operator approval under hold = %d, want 0", got)
	}

	// Lifting deploy_hold allows the pending/approved deploy to dispatch.
	h.cards.Decisions[id] = DeployPending
	h.cards.DecidedBy = nil
	h.src.List[0].DeployHold = false
	ws := h.tick(t)
	if len(ws) != 1 || ws[0].Kind != WakeDeployExec {
		t.Fatalf("wakes after lifting deploy_hold = %+v, want one deploy-exec", ws)
	}
	if got := h.counters.Get(execKey); got != 1 {
		t.Fatalf("execKey count after dispatch = %d, want 1", got)
	}
}

func TestDeployBlanketAuthPreservesOperatorRejectionAndFailsClosedWhenExpired(t *testing.T) {
	active := &BlanketDeployAuth{
		GrantID: "grant-active", GrantedBy: "aaron", GrantedAt: testNow.Add(-time.Minute), ExpiresAt: testNow.Add(time.Hour),
	}

	t.Run("operator rejection preserved despite active blanket grant", func(t *testing.T) {
		h := newDpHarness(t, DeployBead{Unblocked: true})
		h.cfg.Deploy.RequireApproval = true
		h.tick(t)
		id, _, _ := h.only(t)
		h.cards.Decisions[id] = DeployRejected
		h.cards.DecidedBy = map[string]string{id: DeployDecidedByOperator}

		h.src.List[0].BlanketAuth = active
		if ws := h.tick(t); len(ws) != 0 {
			t.Fatalf("rejected deploy dispatched under blanket auth: %+v", ws)
		}
		if _, _, dec := h.only(t); dec != DeployRejected {
			t.Fatalf("decision = %q, want %q", dec, DeployRejected)
		}
	})

	t.Run("expired blanket grant fails closed", func(t *testing.T) {
		expired := &BlanketDeployAuth{
			GrantID: "grant-expired", GrantedBy: "aaron", GrantedAt: testNow.Add(-2 * time.Hour), ExpiresAt: testNow,
		}
		h := newDpHarness(t, DeployBead{Unblocked: true, BlanketAuth: expired})
		h.cfg.Deploy.RequireApproval = true
		if ws := h.tick(t); len(ws) != 0 {
			t.Fatalf("expired blanket grant dispatched: %+v", ws)
		}
		if _, _, dec := h.only(t); dec != DeployPending {
			t.Fatalf("decision = %q, want pending", dec)
		}
		if len(h.src.Attested) != 0 {
			t.Fatalf("attested = %+v, want none", h.src.Attested)
		}
	})

	t.Run("operator attestation JSON omits blanket provenance fields", func(t *testing.T) {
		a := DeployAttestation{
			Schema: DeployAttestationSchema, ApprovalID: "dep-1", Verdict: string(DeployApproved),
			DecidedBy: DeployDecidedByOperator, ApprovedAt: testNow.UTC(),
			Scope: DeployApprovalScope{Repo: "/repo", Bead: "lotan-dep1", Commit: "abc123"},
		}
		raw, err := json.Marshal(a)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		var decoded map[string]any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatalf("unmarshal: %v", err)
		}
		for _, k := range []string{"grant_id", "granted_by", "granted_at", "expires_at"} {
			if _, ok := decoded[k]; ok {
				t.Fatalf("operator attestation unexpectedly serialized %q in %s", k, raw)
			}
		}
	})
}
