package hubserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
)

// Audit outcomes, re-exported so action handlers need no hubstore import.
const (
	AuditOK     = hubstore.AuditOK
	AuditDenied = hubstore.AuditDenied
	AuditFailed = hubstore.AuditFailed
)

// AuditEvent is one server-side action to record in hub_action_audit. The
// actor (role, name, token id) is taken from the request's Principal.
type AuditEvent struct {
	// Repo is the hub repo id the action targeted; empty for a hub-wide action.
	Repo string
	// Action names the action, e.g. "pr.merge", "deploy.exec",
	// "release_train.open".
	Action string
	// Target is the object acted on (PR number, bead id, client id, ...).
	Target string
	// Outcome is AuditOK, AuditDenied or AuditFailed.
	Outcome string
	// Reason explains a denial or failure.
	Reason string
	// Detail is any JSON-encodable context; nil records "{}".
	Detail any
}

// errNoAuditStore reports that no store is configured to hold the audit trail.
var errNoAuditStore = errors.New("no hub store is configured for the action audit")

// audit appends ev to hub_action_audit, attributed to the Principal on ctx
// (an absent principal is recorded with an empty role). Denied and failed
// attempts are recorded like successes. Reason and detail are secret-scrubbed
// (redact.Secrets) before they are written. A returned error means the row is NOT
// durable; mutating handlers must treat that as a failure rather than act
// unaudited.
func (s *Server) audit(ctx context.Context, ev AuditEvent) error {
	if s.opts.Store == nil {
		return errNoAuditStore
	}
	detail := ""
	if ev.Detail != nil {
		b, err := json.Marshal(ev.Detail)
		if err != nil {
			return fmt.Errorf("audit %s: encode detail: %w", ev.Action, err)
		}
		detail = redact.Secrets(string(b))
		if !json.Valid([]byte(detail)) {
			// A redaction that broke the JSON keeps the row's detail an object.
			b, _ = json.Marshal(map[string]string{"redacted": detail})
			detail = string(b)
		}
	}
	p, _ := PrincipalFrom(ctx)
	_, err := s.opts.Store.AppendAudit(ctx, hubstore.AuditEntry{
		At: s.auth.now(), ActorRole: p.Role, ActorName: p.Name, ActorTokenID: p.TokenID,
		HubRepoID: ev.Repo, Action: ev.Action, Target: ev.Target,
		Outcome: ev.Outcome, Reason: redact.Secrets(ev.Reason), DetailJSON: detail,
	})
	if err != nil {
		return fmt.Errorf("audit %s: %w", ev.Action, err)
	}
	return nil
}
