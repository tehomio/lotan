package supervisorrun

import (
	"context"
	"fmt"
	"slices"
	"time"

	"github.com/tehomio/lotan/internal/supervisorflows"
)

// ApprovalStore is the durable approval surface of the deterministic flows,
// backed by RuntimeState: pending cards live in PendingApprovals and decided
// ones in ResolvedApprovals. Every write goes through Store.Update, so it is
// atomic and serialized by the runtime-state flock.
type ApprovalStore struct {
	Store *Store
	Clock Clock
}

var (
	_ supervisorflows.DeployApprovals      = (*ApprovalStore)(nil)
	_ supervisorflows.SelfReleaseApprovals = (*ApprovalStore)(nil)
)

// NewApprovalStore returns the approval store over store, stamping decisions
// with clock (SystemClock when nil).
func NewApprovalStore(store *Store, clock Clock) *ApprovalStore {
	if clock == nil {
		clock = SystemClock{}
	}
	return &ApprovalStore{Store: store, Clock: clock}
}

// now reads the clock, tolerating a zero-value ApprovalStore literal.
func (a *ApprovalStore) now() time.Time {
	if a.Clock == nil {
		return time.Now().UTC()
	}
	return a.Clock.Now().UTC()
}

// decidedByAuto marks decisions a flow recorded without an operator.
const decidedByAuto = "auto"

// Get implements supervisorflows.DeployApprovals.
func (a *ApprovalStore) Get(ctx context.Context, id string) (supervisorflows.DeployCard, supervisorflows.DeployDecision, error) {
	if err := ctx.Err(); err != nil {
		return supervisorflows.DeployCard{}, supervisorflows.DeployNone, err
	}
	s, err := a.Store.Load()
	if err != nil {
		return supervisorflows.DeployCard{}, supervisorflows.DeployNone, err
	}
	if d, ok := s.ResolvedApprovals[id]; ok {
		card := supervisorflows.DeployCard{
			ID: d.ID, Kind: d.Kind, Repo: d.Repo, Summary: d.Summary, Details: d.Details,
			Note: d.Note, DecidedBy: d.DecidedBy, ResolvedAt: d.ResolvedAt,
		}
		return card, supervisorflows.DeployDecision(d.Decision), nil
	}
	for _, p := range s.PendingApprovals {
		if p.ID == id {
			card := supervisorflows.DeployCard{ID: p.ID, Kind: p.Kind, Repo: p.Repo, Summary: p.Summary, Details: p.Details}
			return card, supervisorflows.DeployPending, nil
		}
	}
	return supervisorflows.DeployCard{}, supervisorflows.DeployNone, nil
}

// Status implements supervisorflows.SelfReleaseApprovals.
func (a *ApprovalStore) Status(ctx context.Context, id string) (supervisorflows.ApprovalStatus, error) {
	if err := ctx.Err(); err != nil {
		return supervisorflows.ApprovalNone, err
	}
	s, err := a.Store.Load()
	if err != nil {
		return supervisorflows.ApprovalNone, err
	}
	if d, ok := s.ResolvedApprovals[id]; ok {
		return supervisorflows.ApprovalStatus(d.Decision), nil
	}
	if hasPending(s, id) {
		return supervisorflows.ApprovalPending, nil
	}
	return supervisorflows.ApprovalNone, nil
}

// Publish implements supervisorflows.DeployApprovals. A card already pending
// or resolved is left unchanged.
func (a *ApprovalStore) Publish(ctx context.Context, card supervisorflows.DeployCard) error {
	return a.add(ctx, ApprovalRecord{ID: card.ID, Kind: card.Kind, Repo: card.Repo, Summary: card.Summary, Details: card.Details})
}

// Request implements supervisorflows.SelfReleaseApprovals. A card already
// pending or resolved is left unchanged.
func (a *ApprovalStore) Request(ctx context.Context, req supervisorflows.ApprovalRequest) error {
	return a.add(ctx, ApprovalRecord{ID: req.ID, Kind: req.Kind, Repo: req.Repo, Summary: req.Summary, Details: req.Details})
}

func (a *ApprovalStore) add(ctx context.Context, rec ApprovalRecord) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if rec.ID == "" {
		return fmt.Errorf("supervisorrun: approval card has no id")
	}
	_, err := a.Store.Update(func(s *RuntimeState) {
		if _, ok := s.ResolvedApprovals[rec.ID]; ok || hasPending(*s, rec.ID) {
			return
		}
		rec.CreatedAt = a.now()
		s.PendingApprovals = append(s.PendingApprovals, rec)
	})
	return err
}

// Resolve implements supervisorflows.DeployApprovals: it moves the pending
// card, if any, into ResolvedApprovals with the decision and note. A card that
// is already resolved keeps its first decision.
func (a *ApprovalStore) Resolve(ctx context.Context, id string, decision supervisorflows.DeployDecision, note string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if id == "" {
		return fmt.Errorf("supervisorrun: approval card has no id")
	}
	if decision != supervisorflows.DeployApproved && decision != supervisorflows.DeployRejected {
		return fmt.Errorf("supervisorrun: cannot resolve approval %q as %q", id, decision)
	}
	_, err := a.Store.Update(func(s *RuntimeState) {
		if _, ok := s.ResolvedApprovals[id]; ok {
			return
		}
		rec := ApprovalDecisionRecord{
			ID:         id,
			Decision:   string(decision),
			Note:       note,
			DecidedBy:  decidedByAuto,
			ResolvedAt: a.now(),
		}
		kept := s.PendingApprovals[:0]
		for _, p := range s.PendingApprovals {
			if p.ID != id {
				kept = append(kept, p)
				continue
			}
			rec.Kind, rec.Repo, rec.Summary, rec.Details, rec.CreatedAt = p.Kind, p.Repo, p.Summary, p.Details, p.CreatedAt
		}
		s.PendingApprovals = kept
		if s.ResolvedApprovals == nil {
			s.ResolvedApprovals = map[string]ApprovalDecisionRecord{}
		}
		s.ResolvedApprovals[id] = rec
		closeAnsweredForApproval(s, id, rec.Repo, "approval "+id+" "+string(decision), rec.ResolvedAt)
	})
	return err
}

// Pending implements supervisorflows.DeployApprovals: the pending cards of
// kind deploy.
func (a *ApprovalStore) Pending(ctx context.Context) ([]supervisorflows.DeployCard, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s, err := a.Store.Load()
	if err != nil {
		return nil, err
	}
	var out []supervisorflows.DeployCard
	for _, p := range s.PendingApprovals {
		if p.Kind == supervisorflows.DeployCardKind {
			out = append(out, supervisorflows.DeployCard{ID: p.ID, Kind: p.Kind, Repo: p.Repo, Summary: p.Summary, Details: p.Details})
		}
	}
	return out, nil
}

// Withdraw implements supervisorflows.DeployApprovals: it drops the pending
// card without recording a decision, so the prompt-pane reconciler closes its
// pane and the card can be published afresh later.
func (a *ApprovalStore) Withdraw(ctx context.Context, id string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := a.Store.Update(func(s *RuntimeState) {
		var repo string
		s.PendingApprovals = slices.DeleteFunc(s.PendingApprovals, func(p ApprovalRecord) bool {
			if p.ID != id {
				return false
			}
			repo = p.Repo
			return true
		})
		closeAnsweredForApproval(s, id, repo, "approval "+id+" withdrawn", a.now())
	})
	return err
}

func hasPending(s RuntimeState, id string) bool {
	for _, p := range s.PendingApprovals {
		if p.ID == id {
			return true
		}
	}
	return false
}
