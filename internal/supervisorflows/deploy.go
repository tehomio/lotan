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
	"github.com/tehomio/lotan/internal/redact"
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
	// bead, still in an active drain and worked by no live run, is open.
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
	// Bounds on the card's human-readable deploy context.
	deployTitleBytes       = 512
	deployDescriptionBytes = 1800
	deployMaxFiles         = 20
	deployFileBytes        = 256
	deployMaxLabels        = 20
	deployLabelBytes       = 64
	deployRefBytes         = 128
	deployNoteBytes        = 512
)

// DeployDecidedByOperator is the DeployCard.DecidedBy of a decision a person
// made on the card itself (Hub UI, attach or prompt pane).
const DeployDecidedByOperator = "operator"

// DeployDecidedByAsk is the DeployAttestation.DecidedBy of a deploy a person
// approved through lotan ask.
const DeployDecidedByAsk = "ask"

// DeployDecidedByBlanket is the DeployAttestation.DecidedBy of a deploy
// approved under an active repo-level blanket deploy authorization grant.
const DeployDecidedByBlanket = "blanket"

// DeployAttestationSchema names the shape of a DeployAttestation.
const DeployAttestationSchema = "lotan.supervisor.deploy-approval/v1"

// DeployAttestationMetadataKey is the deploy bead metadata key the approval
// attestation is recorded under.
const DeployAttestationMetadataKey = "supervisor_deploy_approval"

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

// BlanketDeployAuth describes a repo-level blanket deploy authorization grant
// evaluated live at deploy-gate time.
type BlanketDeployAuth struct {
	GrantID   string
	GrantedBy string
	GrantedAt time.Time
	ExpiresAt time.Time
	NoExpiry  bool
	Note      string
	RevokedAt time.Time
}

// ActiveAt reports whether the blanket deploy authorization is active at now.
// It fails closed on a nil receiver, empty GrantID, non-zero RevokedAt,
// zero now, or missing/elapsed ExpiresAt when NoExpiry is false.
func (b *BlanketDeployAuth) ActiveAt(now time.Time) bool {
	if b == nil || b.GrantID == "" || !b.RevokedAt.IsZero() {
		return false
	}
	if b.NoExpiry {
		return true
	}
	if b.ExpiresAt.IsZero() || now.IsZero() {
		return false
	}
	return now.Before(b.ExpiresAt)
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
	// Description is the bead's untrusted free-text body.
	Description string
	// Parent and ParentTitle name the bead's parent epic, when it has one;
	// ParentTitle may be empty when the parent could not be read.
	Parent      string
	ParentTitle string
	// ExternalRef is the bead's external reference (e.g. a PR), if any.
	ExternalRef string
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
	// Running reports that a conductor run is working the deploy bead (a live
	// run on the board): a deploy the subagent handed off is still under way.
	Running bool
	// InDrain reports that the bead is in the supervisor's active-drain scope:
	// an active drain, a live run, or an open blocker of either. A dispatched
	// bead outside it is historical and never reported unclosed. Sources must
	// populate it: the zero value suppresses the deploy-bead-unclosed wake.
	InDrain bool
	// Closed reports that the deploy bead is closed.
	Closed bool
	// RequireApproval, when non-nil, overrides env.Config.Deploy.RequireApproval
	// for this bead's repository.
	RequireApproval *bool
	// NeverUnattended holds per-repository never_unattended guardrail tokens,
	// unioned with env.Guardrails.NeverUnattended.
	NeverUnattended []string
	// DeployHold reports that deploy_hold is set for the bead's repository.
	// When true, DeployFlow suppresses blanket settlement and exec dispatch
	// without spending DeployExecKey.
	DeployHold bool
	// BlanketAuth carries the repository's live blanket deploy authorization
	// grant, if any. Ignored when DeployHold is true.
	BlanketAuth *BlanketDeployAuth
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
	// Details is the JSON of the DeployCardDetails: the blast-radius summary
	// plus the deploy's human-readable context.
	Details string
	// Note, DecidedBy and ResolvedAt describe a decided card; DecidedBy is
	// DeployDecidedByOperator for a person's decision on the card.
	Note       string
	DecidedBy  string
	ResolvedAt time.Time
}

// DeployEpic names a deploy bead's parent epic on its card.
type DeployEpic struct {
	ID    string `json:"id"`
	Title string `json:"title,omitempty"`
}

// DeployCardDetails is the details JSON of a deploy card. Its first three
// fields are the DeployBlastRadius shape older readers parse; the rest is the
// context a person needs to decide without opening the bead.
type DeployCardDetails struct {
	Dangerous   bool        `json:"dangerous"`
	Matches     []string    `json:"matches"`
	Callout     string      `json:"callout"`
	Bead        string      `json:"bead,omitempty"`
	Title       string      `json:"title,omitempty"`
	Epic        *DeployEpic `json:"epic,omitempty"`
	Labels      []string    `json:"labels,omitempty"`
	Description string      `json:"description,omitempty"`
	Files       []string    `json:"files,omitempty"`
	ExternalRef string      `json:"external_ref,omitempty"`
	// Commit is the repository HEAD when the card was published: the commit
	// a person approves. Empty when it could not be read; such a card's
	// approval is never attested.
	Commit string `json:"commit,omitempty"`
}

// ParseDeployCardDetails reads a deploy card's details JSON; ok is false for
// anything that is not a JSON object.
func ParseDeployCardDetails(details string) (DeployCardDetails, bool) {
	var out DeployCardDetails
	if strings.TrimSpace(details) == "" || !strings.HasPrefix(strings.TrimSpace(details), "{") {
		return out, false
	}
	if json.Unmarshal([]byte(details), &out) != nil {
		return DeployCardDetails{}, false
	}
	return out, true
}

// DeployApprovalScope is what a person approved: the bead, its files, the
// blast radius and the repository commit shown on the card.
type DeployApprovalScope struct {
	Repo  string   `json:"repo"`
	Bead  string   `json:"bead"`
	Files []string `json:"files,omitempty"`
	// Commit is the repository HEAD the card was published at.
	Commit       string   `json:"commit,omitempty"`
	Dangerous    bool     `json:"dangerous"`
	BlastMatches []string `json:"blast_matches"`
}

// DeployAttestation is the structured record of a person's approval of a
// deploy, kept on the deploy bead so the deploy worker does not ask again
// for the same scope.
type DeployAttestation struct {
	Schema     string              `json:"schema"`
	ApprovalID string              `json:"approval_id"`
	Verdict    string              `json:"verdict"`
	DecidedBy  string              `json:"decided_by"`
	ApprovedAt time.Time           `json:"approved_at"`
	Note       string              `json:"note,omitempty"`
	GrantID    string              `json:"grant_id,omitempty"`
	GrantedBy  string              `json:"granted_by,omitempty"`
	GrantedAt  time.Time           `json:"granted_at,omitzero"`
	ExpiresAt  time.Time           `json:"expires_at,omitzero"`
	Scope      DeployApprovalScope `json:"scope"`
}

// DeployAttester is the optional DeploySource side that records a person's
// approval on the deploy bead.
type DeployAttester interface {
	// HeadCommit is the current HEAD commit of d's repository. An error
	// that is (or wraps) a *NotReadyError means the HEAD cannot be read
	// yet (the repository's mirror is still being cloned): the flow then
	// publishes no card and retries on a later run.
	HeadCommit(ctx context.Context, d DeployBead) (string, error)
	// AttestDeploy records a on d's bead and returns what it recorded. It
	// fails closed, recording nothing, when a.Scope.Commit is empty or is
	// no longer the repository HEAD.
	AttestDeploy(ctx context.Context, d DeployBead, a DeployAttestation) (DeployAttestation, error)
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

// LevelKinds implements LevelFlow.
func (*DeployFlow) LevelKinds() []string {
	return []string{WakeDeployBeadUnclosed}
}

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
	if partial != nil {
		for _, repo := range partial.Repos {
			env.unobserved(repo)
		}
		if env.Logf != nil {
			env.Logf("deploy: %v", partial)
		}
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
			env.unobserved(d.Repo)
			err = fmt.Errorf("deploy %s: %w", d.Bead, err)
			errs = append(errs, err)
			if nr := (*NotReadyError)(nil); !errors.As(err, &nr) && env.Logf != nil {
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
	settledBy := ""
	if decision == DeployNone {
		var ok bool
		if card, ok, err = f.publish(ctx, env, d, id); err != nil {
			return nil, err
		}
		decision, blastOK = DeployPending, func() bool { return ok }
	}
	if decision == DeployPending {
		// Runs for a fresh card and for one still pending, so a later lotan
		// ask approval, blanket grant, or retry after a failed Resolve is
		// honoured.
		if decision, settledBy, err = f.settle(ctx, env, d, id, card, blastOK); err != nil {
			return nil, err
		}
	}
	if decision != DeployApproved || d.DeployHold {
		return nil, nil // pending, rejected by the operator, or held
	}
	if settledBy == "" && card.DecidedBy != DeployDecidedByOperator &&
		(card.DecidedBy == DeployDecidedByBlanket || IsBlanketApprovalNote(card.Note)) {
		// Settled under a grant on an earlier tick: that approval stands only
		// while the grant is live and the bead's labels clear the guardrail.
		why := blanketStillApplies(env, d)
		if why == "" && !d.AskApproved {
			var err error
			if why, err = f.blanketCardRefusal(ctx, d, card); err != nil {
				return nil, err
			}
		}
		switch {
		case d.AskApproved:
			settledBy = DeployDecidedByAsk
		case why != "":
			if env.Logf != nil {
				env.Logf("deploy %s: holding the card approved under blanket deploy authorization: %s; "+
					"it dispatches only once the grant is live and the bead's labels clear the guardrail, or a lotan ask approves it",
					d.Bead, why)
			}
			return nil, nil
		default:
			settledBy = DeployDecidedByBlanket
		}
	}
	// Spend the one-shot before the wake so a dispatch cannot repeat.
	if _, err := env.Counters.Add(execKey, 1); err != nil {
		return nil, fmt.Errorf("counting dispatch: %w", err)
	}
	facts := map[string]any{
		"persona": env.Config.Deploy.Persona, "title": Scrub(redact.Secrets(d.Title), 256),
		"blast_radius": blastOnly(card.Details),
	}
	if att, ok := f.attest(ctx, env, d, card, settledBy); ok {
		facts["approval_attestation"] = att.wakeFacts()
	}
	return []WakeException{deployWake(d, WakeDeployExec, WakeActionable, id,
		fmt.Sprintf("deploy %s is approved: dispatch the %s deploy subagent", d.Bead, env.Config.Deploy.Persona), facts)}, nil
}

// attest records a person's or blanket grant's approval of d on its bead
// through the source, when the source can, so the dispatched deploy worker
// does not ask again. An auto-approval is no person's approval and is never
// attested. The scope is the card's: a card whose details do not parse, that
// carries no commit, or whose files no longer match the bead's is not
// attested. A skip or failure is logged and the deploy goes ahead without an
// attestation: the worker then asks, as it always did.
func (f *DeployFlow) attest(ctx context.Context, env Env, d DeployBead, card DeployCard, settledBy string) (DeployAttestation, bool) {
	att, ok := f.Source.(DeployAttester)
	if !ok {
		return DeployAttestation{}, false
	}
	by := card.DecidedBy
	switch {
	case by == DeployDecidedByOperator:
	case settledBy == DeployDecidedByAsk:
		by = DeployDecidedByAsk
	case by == DeployDecidedByBlanket || settledBy == DeployDecidedByBlanket:
		if !d.BlanketAuth.ActiveAt(env.Now) {
			return DeployAttestation{}, false
		}
		by = DeployDecidedByBlanket
	default:
		return DeployAttestation{}, false
	}
	at := card.ResolvedAt
	if at.IsZero() {
		at = env.Now
	}
	details, ok := ParseDeployCardDetails(card.Details)
	var skip string
	switch {
	case !ok:
		skip = "the card details do not parse"
	case details.Commit == "":
		skip = "the card carries no commit"
	case !slices.Equal(boundedList(d.Files, deployMaxFiles, deployFileBytes), details.Files):
		skip = "the bead's files changed since the card was published"
	}
	if skip != "" {
		if env.Logf != nil {
			env.Logf("deploy %s: not attesting the approval: %s", d.Bead, skip)
		}
		return DeployAttestation{}, false
	}
	a := DeployAttestation{
		Schema: DeployAttestationSchema, ApprovalID: card.ID, Verdict: string(DeployApproved), DecidedBy: by,
		ApprovedAt: at.UTC(), Note: Scrub(redact.Secrets(card.Note), deployNoteBytes),
		Scope: DeployApprovalScope{
			Repo: d.Repo, Bead: d.Bead, Files: details.Files, Commit: details.Commit,
			Dangerous: details.Dangerous, BlastMatches: boundedList(details.Matches, deployMaxMatches, deployMatchBytes),
		},
	}
	if by == DeployDecidedByBlanket {
		a.GrantID = d.BlanketAuth.GrantID
		a.GrantedBy = d.BlanketAuth.GrantedBy
		if !d.BlanketAuth.GrantedAt.IsZero() {
			a.GrantedAt = d.BlanketAuth.GrantedAt.UTC()
		}
		if !d.BlanketAuth.NoExpiry && !d.BlanketAuth.ExpiresAt.IsZero() {
			a.ExpiresAt = d.BlanketAuth.ExpiresAt.UTC()
		}
		if d.BlanketAuth.Note != "" {
			a.Note = Scrub(redact.Secrets(d.BlanketAuth.Note), deployNoteBytes)
		}
	}
	recorded, err := att.AttestDeploy(ctx, d, a)
	if err != nil {
		if env.Logf != nil {
			env.Logf("deploy %s: recording the approval attestation: %v", d.Bead, err)
		}
		return DeployAttestation{}, false
	}
	return recorded, true
}

// wakeFacts is the compact part of a that fits a deploy-exec wake; the full
// record stays in the bead's supervisor_deploy_approval metadata.
func (a DeployAttestation) wakeFacts() map[string]any {
	out := map[string]any{
		"schema": a.Schema, "approval_id": a.ApprovalID, "verdict": a.Verdict, "decided_by": a.DecidedBy,
		"approved_at": a.ApprovedAt.UTC().Format(time.RFC3339),
		"scope":       map[string]any{"bead": a.Scope.Bead, "commit": a.Scope.Commit, "dangerous": a.Scope.Dangerous},
	}
	if a.GrantID != "" {
		out["grant_id"] = a.GrantID
	}
	if a.GrantedBy != "" {
		out["granted_by"] = a.GrantedBy
	}
	return out
}

// blastOnly is the blast-radius part of a card's details, in the
// DeployBlastRadius shape; details that are not a JSON object are scrubbed
// and bounded as they are.
func blastOnly(details string) string {
	d, ok := ParseDeployCardDetails(details)
	if !ok {
		return Scrub(details, deployCalloutBytes+deployMaxMatches*deployMatchBytes)
	}
	return (&DeployBlastRadius{Dangerous: d.Dangerous, Matches: d.Matches, Callout: d.Callout}).details()
}

// boundedText scrubs s and cuts it to max bytes, marking a cut with an
// ellipsis so the reader knows the bead holds more.
func boundedText(s string, maxBytes int) string {
	s = strings.TrimSpace(Scrub(s, len(s)))
	if len(s) <= maxBytes {
		return s
	}
	return strings.TrimSpace(Scrub(s, maxBytes-len("…"))) + "…"
}

// boundedList redacts secrets from each entry, scrubs it to max bytes and
// keeps at most n non-empty entries; it never returns nil.
func boundedList(in []string, n, maxBytes int) []string {
	out := []string{}
	for _, s := range in {
		if len(out) == n {
			break
		}
		if s = strings.TrimSpace(Scrub(redact.Secrets(s), maxBytes)); s != "" {
			out = append(out, s)
		}
	}
	return out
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

func effectiveDeployGuardrails(env Env, d DeployBead) config.Guardrails {
	if len(d.NeverUnattended) == 0 {
		return env.Guardrails
	}
	g := env.Guardrails
	g.NeverUnattended = unionTokens(env.Guardrails.NeverUnattended, d.NeverUnattended)
	return g
}

func effectiveRequireApproval(env Env, d DeployBead) bool {
	if d.RequireApproval != nil {
		return *d.RequireApproval
	}
	return env.Config.Deploy.RequireApproval
}

// publish creates the pending card. It reports whether blast_radius.py ran
// cleanly so the approval policy does not re-run it.
func (f *DeployFlow) publish(ctx context.Context, env Env, d DeployBead, id string) (DeployCard, bool, error) {
	guard, _ := guardrailHit(supervisorforge.PRSummary{Labels: d.Labels}, d.Files, effectiveDeployGuardrails(env, d))
	commit, err := f.headCommit(ctx, env, d)
	if err != nil {
		return DeployCard{}, false, err
	}
	blast, berr := f.runBlast(ctx, d)
	if berr != nil {
		// An unknown blast radius is not a safe one: a human decides.
		blast = &DeployBlastRadius{Dangerous: true, Callout: "blast_radius.py failed: " + berr.Error()}
	}

	summary := "Deploy " + d.Bead
	if d.Title != "" {
		summary += ": " + redact.Secrets(d.Title)
	}
	if guard != "" {
		summary += " [never_unattended: " + guard + "]"
	}
	card := DeployCard{
		ID: id, Kind: DeployCardKind, Repo: d.Repo,
		Summary: Scrub(summary, deploySummaryBytes), Details: cardDetails(d, blast, commit),
	}
	if err := f.Approvals.Publish(ctx, card); err != nil {
		return card, false, fmt.Errorf("publishing card: %w", err)
	}
	return card, berr == nil, nil
}

// headCommit is the repository HEAD a new card is published at, or "" when
// the source cannot read it; a card without a commit is never attested. A
// HEAD that is not readable yet (*NotReadyError) is returned as the error so
// no commitless card is published: a card, once published, keeps its commit,
// so it would never become attestable or approvable.
func (f *DeployFlow) headCommit(ctx context.Context, env Env, d DeployBead) (string, error) {
	att, ok := f.Source.(DeployAttester)
	if !ok {
		return "", nil
	}
	commit, err := att.HeadCommit(ctx, d)
	if err != nil {
		if nr := (*NotReadyError)(nil); errors.As(err, &nr) {
			return "", fmt.Errorf("reading the repository HEAD: %w", err)
		}
		if env.Logf != nil {
			env.Logf("deploy %s: reading the repository HEAD: %v", d.Bead, err)
		}
		return "", nil
	}
	return Scrub(strings.TrimSpace(commit), deployRefBytes), nil
}

// NotReadyError marks a source read that failed only because what it reads
// is not available yet, such as a Hub repository mirror whose first clone is
// still running. It is transient: a flow skips the work it gates and retries
// on a later run, without logging each attempt. Err is the cause; Unwrap
// exposes it alone so callers can still match it.
type NotReadyError struct{ Err error }

func (e *NotReadyError) Error() string {
	if e == nil || e.Err == nil {
		return "not ready"
	}
	return e.Err.Error()
}

// Unwrap returns the cause.
func (e *NotReadyError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// settle applies the approve-or-wait policy to a pending card and returns its
// decision and who settled it (DeployDecidedByAsk, DeployDecidedByBlanket, or
// "" for an auto-approval or pending card). DeployHold always leaves the card
// pending. Otherwise a lotan ask approval wins, then an active BlanketAuth
// (which waives require_approval and a dangerous or failed blast_radius.py,
// but never a bead labelled needs-spec or needs-human or carrying a
// never_unattended token, nor a deploy another bead's rejected or guarded
// card of the same commit holds back (DeployBlanketGuard): the grant then
// drops out and, under require_approval, the card stays pending for a
// person); otherwise the card is auto-approved only when require_approval is
// false, no never_unattended guardrail applies and blast_radius.py ran
// cleanly (blastOK is called lazily).
func (f *DeployFlow) settle(ctx context.Context, env Env, d DeployBead, id string, card DeployCard, blastOK func() bool) (DeployDecision, string, error) {
	if d.DeployHold {
		return DeployPending, "", nil
	}
	blanket := false
	if !d.AskApproved && blanketStillApplies(env, d) == "" {
		why, err := f.blanketCardRefusal(ctx, d, card)
		if err != nil {
			return DeployPending, "", err
		}
		blanket = why == ""
		if !blanket && env.Logf != nil {
			env.Logf("deploy %s: blanket deploy authorization does not apply: the bead %s", d.Bead, why)
		}
	}
	var note, settledBy string
	switch {
	case d.AskApproved:
		note = "approved by the operator through lotan ask"
		settledBy = DeployDecidedByAsk
	case blanket:
		note = blanketApprovalNote(d.BlanketAuth)
		settledBy = DeployDecidedByBlanket
	case effectiveRequireApproval(env, d):
		return DeployPending, "", nil
	default:
		if guard, _ := guardrailHit(supervisorforge.PRSummary{Labels: d.Labels}, d.Files, effectiveDeployGuardrails(env, d)); guard != "" {
			return DeployPending, "", nil // never_unattended forces a human
		}
		if !blastOK() {
			return DeployPending, "", nil
		}
		note = "auto-approved: require_approval is false and no never_unattended guardrail applies"
	}
	if err := f.Approvals.Resolve(ctx, id, DeployApproved, note); err != nil {
		return DeployPending, "", fmt.Errorf("approving card: %w", err)
	}
	return DeployApproved, settledBy, nil
}

// blanketStillApplies names why d's blanket grant cannot settle or dispatch
// its deploy now (no live grant, or a guarded label), or "" when it can.
// settle and the dispatch of a card settled on an earlier tick share it.
func blanketStillApplies(env Env, d DeployBead) string {
	if !d.BlanketAuth.ActiveAt(env.Now) {
		return "the blanket deploy grant is not active"
	}
	if why := UnattendedLabelGuardrail(d.Labels, effectiveDeployGuardrails(env, d).NeverUnattended); why != "" {
		return "the bead " + why
	}
	return ""
}

// DeployBlanketGuard is implemented by a DeployApprovals that can check a
// blanket grant against the deploy route's bead binding and cross-bead card
// rule (another bead's rejected or guarded card of the same commit, a closed,
// blocked or non-deploy bead). The flow consults it before it settles a card
// under a grant and before it dispatches one settled on an earlier tick.
type DeployBlanketGuard interface {
	// BlanketRefusal names why a blanket grant may not approve d's deploy
	// at commit, or "" when it may; err leaves the card as it is.
	BlanketRefusal(ctx context.Context, d DeployBead, commit string) (string, error)
}

// blanketCardRefusal asks f.Approvals' DeployBlanketGuard, when it has one,
// whether a blanket grant may approve d's deploy at card's commit.
func (f *DeployFlow) blanketCardRefusal(ctx context.Context, d DeployBead, card DeployCard) (string, error) {
	g, ok := f.Approvals.(DeployBlanketGuard)
	if !ok {
		return "", nil
	}
	details, _ := ParseDeployCardDetails(card.Details)
	why, err := g.BlanketRefusal(ctx, d, details.Commit)
	if err != nil {
		return "", fmt.Errorf("checking the blanket deploy guardrail: %w", err)
	}
	return why, nil
}

// blanketApprovalNotePrefix opens the decision note of every deploy card the
// flow settles under a blanket grant; IsBlanketApprovalNote recognises it.
const blanketApprovalNotePrefix = "approved under blanket deploy authorization"

// IsBlanketApprovalNote reports whether note is the decision note of a deploy
// card the flow settled under a blanket grant (the card's decided_by is the
// supervisor actor, so the note is the marker). Such an approval stands only
// while the grant is live and the bead clears UnattendedLabelGuardrail.
func IsBlanketApprovalNote(note string) bool {
	return strings.HasPrefix(note, blanketApprovalNotePrefix)
}

func blanketApprovalNote(b *BlanketDeployAuth) string {
	msg := blanketApprovalNotePrefix + " (grant " + b.GrantID
	if b.GrantedBy != "" {
		msg += " by " + b.GrantedBy
	}
	msg += ")"
	if b.Note != "" {
		msg += ": " + b.Note
	}
	return Scrub(redact.Secrets(msg), deployNoteBytes)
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

// cardDetails is the card's bounded details JSON: the blast-radius summary
// (no matches and not dangerous when the repo has no script) plus the deploy
// bead's context and the commit the card is published at. Free text is
// redacted of credentials before it is stored: the card reaches
// runtime-state.json, the Hub UI and the prompt pane.
func cardDetails(d DeployBead, blast *DeployBlastRadius, commit string) string {
	out := DeployCardDetails{
		Matches: []string{}, Bead: Scrub(d.Bead, deployRefBytes), Title: Scrub(redact.Secrets(d.Title), deployTitleBytes),
		Labels:      boundedList(d.Labels, deployMaxLabels, deployLabelBytes),
		Description: boundedText(redact.Secrets(d.Description), deployDescriptionBytes),
		Files:       boundedList(d.Files, deployMaxFiles, deployFileBytes),
		ExternalRef: Scrub(redact.Secrets(d.ExternalRef), deployRefBytes),
		Commit:      commit,
	}
	if blast != nil {
		out.Dangerous, out.Callout = blast.Dangerous, Scrub(redact.Secrets(blast.Callout), deployCalloutBytes)
		out.Matches = boundedList(blast.Matches, deployMaxMatches, deployMatchBytes)
	}
	if d.Parent != "" {
		out.Epic = &DeployEpic{ID: Scrub(d.Parent, deployRefBytes), Title: Scrub(redact.Secrets(d.ParentTitle), deployTitleBytes)}
	}
	raw, err := json.Marshal(out)
	if err != nil {
		return ""
	}
	return string(raw)
}

// postDeploy verifies a dispatched deploy and, once its bead is closed,
// clears the runs it held back. An open bead is reported unclosed only while
// its subagent has finished, no conductor run works it and it is in an active
// drain; the report is a level kind, so its escalation closes as soon as any
// of those stops holding.
func (f *DeployFlow) postDeploy(ctx context.Context, env Env, d DeployBead, id, doneKey string) ([]WakeException, error) {
	if !d.Closed {
		if !d.Finished || d.Running || !d.InDrain {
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
