package supervisorflows

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

// DeployFlowName is the registry name of the deploy plumbing flow.
const DeployFlowName = "deploy"

// The wake kinds the deploy flow emits; everything else it decides itself.
const (
	// WakeDeployExec: a deploy card is approved; the LLM dispatches the
	// deploy subagent.
	WakeDeployExec = "deploy-exec"
	// WakeDeployBeadUnclosed: the deploy subagent finished but the deploy
	// bead is still open.
	WakeDeployBeadUnclosed = "deploy-bead-unclosed"
	// WakeDeployRelayUnsupported: a target loop predates ClearExhausted.
	WakeDeployRelayUnsupported = "deploy-relay-unsupported"
)

// DeployCardKind is the kind of the pending_approvals card the flow
// publishes.
const DeployCardKind = "deploy"

const (
	// deployInterval is the periodic cadence; [supervisor.deploy] has no
	// interval of its own.
	deployInterval = time.Minute
	// deployBlastTimeout bounds one blast_radius.py run.
	deployBlastTimeout = 30 * time.Second
	// Bounds on the card's blast-radius summary.
	deployMaxMatches      = 20
	deployMatchBytes      = 256
	deployCalloutBytes    = 1024
	deploySummaryBytes    = 192
	deployClearReasonText = "supervisor clears runs blocked on deploy "
)

// DeployDecision is where a deploy card stands.
type DeployDecision string

// The decisions. DeployNone means no card exists yet.
const (
	DeployNone     DeployDecision = ""
	DeployPending  DeployDecision = "pending"
	DeployApproved DeployDecision = "approved"
	DeployRejected DeployDecision = "rejected"
)

// DeployBlastRadius is the blast_radius.py summary a card carries.
type DeployBlastRadius struct {
	Dangerous bool     `json:"dangerous"`
	Matches   []string `json:"matches"`
	Callout   string   `json:"callout"`
}

// DeployDependent is a run held back by a deploy bead.
type DeployDependent struct {
	ClientID string
	RunID    string
}

// DeployBead is one deploy bead the supervisor tracks.
type DeployBead struct {
	// ClientID names the loop for the relay (a local relay ignores it).
	ClientID string
	Repo     string
	Bead     string
	// Title is untrusted text.
	Title  string
	Labels []string
	// Files are the paths the deploy touches; they feed the never_unattended
	// check and blast_radius.py.
	Files []string
	// Unblocked reports that the bead has no open blocker.
	Unblocked bool
	// AskApproved reports that a human already approved this deploy through
	// lotan ask.
	AskApproved bool
	// Finished reports that the dispatched deploy subagent has finished; it
	// is false while the subagent is starting or running.
	Finished bool
	// Closed reports that the deploy bead is closed.
	Closed bool
	// Dependents are the exhausted or blocked runs to clear once the deploy
	// bead is closed.
	Dependents []DeployDependent
}

// DeployListError is returned by DeploySource.Deploys, alongside the beads
// it did list, when some repositories could not be read. The flow still
// advances the listed beads but keeps every pending card of an unread
// repository: an unread repository is not evidence that its deploys left
// scope.
type DeployListError struct {
	// Repos are the unread repositories, as DeployBead.Repo names them.
	Repos []string
	Err   error
}

func (e *DeployListError) Error() string { return "listing deploy beads: " + e.Err.Error() }

func (e *DeployListError) Unwrap() error { return e.Err }

// DeploySource lists the deploy beads and runs blast_radius.py.
type DeploySource interface {
	// Deploys lists the deploy beads in the supervisor's scope: beads in an
	// active drain or blocking one or a live run, beads with a lotan ask
	// deploy approval, and beads whose deploy was dispatched and is not yet
	// verified closed. Historical backlog deploy beads are never listed. A
	// *DeployListError reports repositories that could not be read while the
	// returned beads are still valid.
	Deploys(ctx context.Context) ([]DeployBead, error)
	// BlastRadius runs blast_radius.py in the bead's repo and returns its
	// summary; it returns nil, nil when the repo has no such script. The
	// caller bounds ctx.
	BlastRadius(ctx context.Context, d DeployBead) (*DeployBlastRadius, error)
}

// DeployCard is the pending_approvals card of one deploy.
type DeployCard struct {
	ID      string
	Kind    string
	Repo    string
	Summary string
	// Details is the JSON of the DeployBlastRadius summary.
	Details string
}

// DeployApprovals is the runtime-state.json pending_approvals side of the
// flow: the card store the Hub UI and lotan supervisor attach show.
type DeployApprovals interface {
	// Get returns the card and where it stands; DeployNone when no card
	// exists.
	Get(ctx context.Context, id string) (DeployCard, DeployDecision, error)
	// Publish adds a pending card; publishing an existing card changes
	// nothing.
	Publish(ctx context.Context, card DeployCard) error
	// Resolve records a decision on the card, with note as the audit trail.
	Resolve(ctx context.Context, id string, decision DeployDecision, note string) error
	// Pending lists the cards of kind DeployCardKind still awaiting a
	// decision.
	Pending(ctx context.Context) ([]DeployCard, error)
	// Withdraw removes a pending card without recording a decision, so the
	// card can be published afresh if its bead returns to scope. A card that
	// is not pending is left unchanged.
	Withdraw(ctx context.Context, id string) error
}

// DeployFlow is Flow #6: deploy approval plumbing. Its Source and Approvals,
// Env.Counters and Env.Guardrails must be set; Env.Relay clears dependents
// and, when nil, post-deploy clearing is skipped.
type DeployFlow struct {
	Source    DeploySource
	Approvals DeployApprovals
}

var _ Flow = (*DeployFlow)(nil)

// Name implements Flow.
func (*DeployFlow) Name() string { return DeployFlowName }

// Enabled implements Flow.
func (*DeployFlow) Enabled(cfg config.Supervisor) bool { return cfg.Deploy.Enabled }

// Interval implements Flow.
func (*DeployFlow) Interval(config.Supervisor) time.Duration { return deployInterval }

// Tick implements Flow. A failing bead does not stop the others; its error is
// logged and returned only when the tick produced no exception.
func (f *DeployFlow) Tick(ctx context.Context, env Env) ([]WakeException, error) {
	if f.Source == nil || f.Approvals == nil || env.Counters == nil {
		return nil, errors.New("deploy: source, approvals and counters are required")
	}
	beads, err := f.Source.Deploys(ctx)
	var partial *DeployListError
	if err != nil && !errors.As(err, &partial) {
		return nil, fmt.Errorf("deploy: listing deploy beads: %w", err)
	}
	var excs []WakeException
	var errs []error
	if partial != nil && env.Logf != nil {
		env.Logf("deploy: %v", partial)
	}
	if err := f.prune(ctx, env, beads, partial); err != nil {
		errs = append(errs, err)
		if env.Logf != nil {
			env.Logf("%v", err)
		}
	}
	for _, d := range beads {
		w, err := f.one(ctx, env, d)
		if err != nil {
			err = fmt.Errorf("deploy %s: %w", d.Bead, err)
			errs = append(errs, err)
			if env.Logf != nil {
				env.Logf("%v", err)
			}
		}
		excs = append(excs, w...)
	}
	if len(excs) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return excs, nil
}

// prune withdraws the pending deploy cards whose bead is closed or no longer
// listed, so no prompt pane asks a person to approve a deploy that is done or
// out of scope. Cards of a repository the listing could not read are kept.
func (f *DeployFlow) prune(ctx context.Context, env Env, beads []DeployBead, partial *DeployListError) error {
	pending, err := f.Approvals.Pending(ctx)
	if err != nil {
		return fmt.Errorf("deploy: listing pending cards: %w", err)
	}
	live := map[string]bool{}
	for _, d := range beads {
		if !d.Closed {
			live[DeployCardID(d)] = true
		}
	}
	var errs []error
	for _, c := range pending {
		if live[c.ID] || (partial != nil && slices.Contains(partial.Repos, c.Repo)) {
			continue
		}
		if err := f.Approvals.Withdraw(ctx, c.ID); err != nil {
			errs = append(errs, fmt.Errorf("deploy: withdrawing card %s: %w", c.ID, err))
			continue
		}
		if env.Logf != nil {
			env.Logf("deploy: withdrew card %s: its bead is closed or out of scope", c.ID)
		}
	}
	return errors.Join(errs...)
}

// DeployCardID is the id of the deploy card of d: stable per (client, repo,
// bead) and showing the bead.
func DeployCardID(d DeployBead) string {
	sum := sha256.Sum256([]byte(d.ClientID + "\x00" + d.Repo + "\x00" + d.Bead))
	return "deploy-" + Scrub(d.Bead, 64) + "-" + hex.EncodeToString(sum[:4])
}

// DeployExecKey is the Counters key the flow spends when it dispatches d's
// deploy; DeployDoneKey is the one it sets once that deploy is verified
// closed. Between the two the deploy awaits closure verification.
func DeployExecKey(d DeployBead) string { return "deploy:exec:" + DeployCardID(d) }

// DeployDoneKey: see DeployExecKey.
func DeployDoneKey(d DeployBead) string { return "deploy:done:" + DeployCardID(d) }

func deployWake(d DeployBead, kind string, sev WakeSeverity, id, summary string, facts map[string]any) WakeException {
	if facts == nil {
		facts = map[string]any{}
	}
	facts["client"] = d.ClientID
	facts["card_id"] = id
	return WakeException{
		Kind: kind, Severity: sev, Repo: d.Repo, Target: d.Bead, Summary: summary, Facts: facts,
		DedupKey: strings.Join([]string{DeployFlowName, kind, id}, "|"),
	}
}

// one advances one deploy bead by at most one stage.
func (f *DeployFlow) one(ctx context.Context, env Env, d DeployBead) ([]WakeException, error) {
	id := DeployCardID(d)
	execKey, doneKey := DeployExecKey(d), DeployDoneKey(d)
	switch {
	case env.Counters.Get(doneKey) > 0:
		return nil, nil
	case env.Counters.Get(execKey) > 0:
		return f.postDeploy(ctx, env, d, id, doneKey)
	case d.Closed || (!d.Unblocked && !d.AskApproved):
		return nil, nil
	}

	card, decision, err := f.Approvals.Get(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("reading card: %w", err)
	}
	blastOK := func() bool { return f.blastOK(ctx, d) }
	if decision == DeployNone {
		var ok bool
		if card, ok, err = f.publish(ctx, env, d, id); err != nil {
			return nil, err
		}
		decision, blastOK = DeployPending, func() bool { return ok }
	}
	if decision == DeployPending {
		// Runs for a fresh card and for one still pending, so a later lotan
		// ask approval, or a retry after a failed Resolve, is honoured.
		if decision, err = f.settle(ctx, env, d, id, blastOK); err != nil {
			return nil, err
		}
	}
	if decision != DeployApproved {
		return nil, nil // pending, or rejected by the operator
	}
	// Spend the one-shot before the wake so a dispatch cannot repeat.
	if _, err := env.Counters.Add(execKey, 1); err != nil {
		return nil, fmt.Errorf("counting dispatch: %w", err)
	}
	facts := map[string]any{
		"persona": env.Config.Deploy.Persona, "title": Scrub(d.Title, 256),
		"blast_radius": Scrub(card.Details, deployCalloutBytes+deployMaxMatches*deployMatchBytes),
	}
	return []WakeException{deployWake(d, WakeDeployExec, WakeActionable, id,
		fmt.Sprintf("deploy %s is approved: dispatch the %s deploy subagent", d.Bead, env.Config.Deploy.Persona), facts)}, nil
}

// blastOK runs blast_radius.py and reports whether it ran without error.
func (f *DeployFlow) blastOK(ctx context.Context, d DeployBead) bool {
	_, err := f.runBlast(ctx, d)
	return err == nil
}

func (f *DeployFlow) runBlast(ctx context.Context, d DeployBead) (*DeployBlastRadius, error) {
	bctx, cancel := context.WithTimeout(ctx, deployBlastTimeout)
	defer cancel()
	return f.Source.BlastRadius(bctx, d)
}

// publish creates the pending card. It reports whether blast_radius.py ran
// cleanly so the approval policy does not re-run it.
func (f *DeployFlow) publish(ctx context.Context, env Env, d DeployBead, id string) (DeployCard, bool, error) {
	guard, _ := guardrailHit(supervisorforge.PRSummary{Labels: d.Labels}, d.Files, env.Guardrails)
	blast, berr := f.runBlast(ctx, d)
	if berr != nil {
		// An unknown blast radius is not a safe one: a human decides.
		blast = &DeployBlastRadius{Dangerous: true, Callout: "blast_radius.py failed: " + berr.Error()}
	}

	summary := "Deploy " + d.Bead
	if d.Title != "" {
		summary += ": " + d.Title
	}
	if guard != "" {
		summary += " [never_unattended: " + guard + "]"
	}
	card := DeployCard{
		ID: id, Kind: DeployCardKind, Repo: d.Repo,
		Summary: Scrub(summary, deploySummaryBytes), Details: blast.details(),
	}
	if err := f.Approvals.Publish(ctx, card); err != nil {
		return card, false, fmt.Errorf("publishing card: %w", err)
	}
	return card, berr == nil, nil
}

// settle applies the approve-or-wait policy to a pending card and returns its
// decision. A lotan ask approval wins; otherwise the card is auto-approved
// only when require_approval is false, no never_unattended guardrail applies
// and blast_radius.py ran cleanly (blastOK is called lazily). The
// never_unattended check is never skipped, whatever require_approval says.
func (f *DeployFlow) settle(ctx context.Context, env Env, d DeployBead, id string, blastOK func() bool) (DeployDecision, error) {
	var note string
	switch {
	case d.AskApproved:
		note = "approved by the operator through lotan ask"
	case env.Config.Deploy.RequireApproval:
		return DeployPending, nil
	default:
		if guard, _ := guardrailHit(supervisorforge.PRSummary{Labels: d.Labels}, d.Files, env.Guardrails); guard != "" {
			return DeployPending, nil // never_unattended forces a human
		}
		if !blastOK() {
			return DeployPending, nil
		}
		note = "auto-approved: require_approval is false and no never_unattended guardrail applies"
	}
	if err := f.Approvals.Resolve(ctx, id, DeployApproved, note); err != nil {
		return DeployPending, fmt.Errorf("approving card: %w", err)
	}
	return DeployApproved, nil
}

// details is the card's bounded JSON; a nil summary (no script) is empty.
func (b *DeployBlastRadius) details() string {
	if b == nil {
		return ""
	}
	out := DeployBlastRadius{Dangerous: b.Dangerous, Callout: Scrub(b.Callout, deployCalloutBytes), Matches: []string{}}
	for _, m := range b.Matches {
		if len(out.Matches) == deployMaxMatches {
			break
		}
		out.Matches = append(out.Matches, Scrub(m, deployMatchBytes))
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	return string(raw)
}

// postDeploy verifies a dispatched deploy and, once its bead is closed,
// clears the runs it held back.
func (f *DeployFlow) postDeploy(ctx context.Context, env Env, d DeployBead, id, doneKey string) ([]WakeException, error) {
	if !d.Closed {
		if !d.Finished {
			return nil, nil
		}
		return []WakeException{deployWake(d, WakeDeployBeadUnclosed, WakeEscalate, id,
			"deploy "+d.Bead+" finished but its bead is still open", nil)}, nil
	}
	if env.Relay == nil && len(d.Dependents) > 0 {
		return nil, nil // cannot clear yet: retry once a relay is available
	}
	var excs []WakeException
	var errs []error
	for _, dep := range d.Dependents {
		err := env.Relay.ClearExhausted(ctx, dep.ClientID, dep.RunID, Scrub(deployClearReasonText+d.Bead, unblockReasonBytes))
		switch {
		case err == nil, errors.Is(err, ErrRelayNotFound), errors.Is(err, ErrRelayRefused):
		case errors.Is(err, ErrRelayUnsupported):
			excs = append(excs, deployWake(d, WakeDeployRelayUnsupported, WakeEscalate, id+":"+dep.RunID,
				"loop "+dep.ClientID+" does not support relay action clear-exhausted; update it",
				map[string]any{"run": dep.RunID, "dependent_client": dep.ClientID}))
		default:
			errs = append(errs, fmt.Errorf("clearing %s: %w", dep.RunID, err))
		}
	}
	if len(errs) > 0 {
		return excs, errors.Join(errs...) // not done: retry next tick
	}
	if _, err := env.Counters.Add(doneKey, 1); err != nil {
		return excs, fmt.Errorf("recording completion: %w", err)
	}
	return excs, nil
}
