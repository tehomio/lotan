package hubserver

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/redact"
	"github.com/tehomio/lotan/internal/security"
)

// Audit outcomes, re-exported so action handlers need no hubstore import.
const (
	AuditOK     = hubstore.AuditOK
	AuditDenied = hubstore.AuditDenied
	AuditFailed = hubstore.AuditFailed
)

// AuditEvent is one server-side action to record in hub_action_audit. The
// actor (role, name, token id and, for a person signed in through OIDC, the
// provider subject) is taken from the request's Principal.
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

// WithHubActor attaches a hub-initiated system principal to ctx so server-side
// audit rows are attributed to a reserved hub actor name rather than
// ActorUnauthenticated. An empty name defaults to ActorHubServer. Any
// request-scoped declared actor hint is cleared so hub-initiated rows do not
// inherit a caller's X-Lotan-Actor header.
func WithHubActor(ctx context.Context, name string) context.Context {
	name = strings.TrimSpace(name)
	if name == "" {
		name = ActorHubServer
	}
	ctx = context.WithValue(ctx, principalKey{}, Principal{Role: "system", Name: name})
	return context.WithValue(ctx, declaredActorKey{}, "")
}

// audit appends ev to hub_action_audit, attributed to the Principal on ctx
// (an absent principal is recorded with an empty role and
// ActorUnauthenticated; a principal with an empty name falls back to its role
// or ActorHubServer so ActorName is never empty). Denied and failed attempts
// are recorded like successes. Reason and detail are secret-scrubbed
// (redact.Secrets) before they are written. A returned error means the row is
// NOT durable; mutating handlers must treat that as a failure rather than act
// unaudited.
func (s *Server) audit(ctx context.Context, ev AuditEvent) error {
	if s.opts.Store == nil {
		return errNoAuditStore
	}
	detail := ""
	declared := DeclaredActorFrom(ctx)
	if ev.Detail != nil || declared != "" {
		b, err := encodeAuditDetail(ev.Detail, declared)
		if err != nil {
			return fmt.Errorf("audit %s: encode detail: %w", ev.Action, err)
		}
		detail = redactAuditJSON(b)
	}
	p, ok := PrincipalFrom(ctx)
	actorName := strings.TrimSpace(p.Name)
	if !ok {
		actorName = ActorUnauthenticated
	} else if actorName == "" {
		actorName = cmp.Or(strings.TrimSpace(p.Role), ActorHubServer)
	}
	_, err := s.opts.Store.AppendAudit(ctx, hubstore.AuditEntry{
		At: s.auth.now(), ActorRole: p.Role, ActorName: actorName, ActorTokenID: p.TokenID, ActorSubject: p.Subject,
		HubRepoID: s.auditRepoRef(ctx, ev.Repo), Action: ev.Action, Target: security.ScrubLine(ev.Target, 0),
		Outcome: ev.Outcome, Reason: security.ScrubLine(ev.Reason, 0), DetailJSON: detail,
	})
	if err != nil {
		return fmt.Errorf("audit %s: %w", ev.Action, err)
	}
	markAudited(ctx)
	return nil
}

// auditRepoRef returns the repo value an audit row may carry for id. A repo id
// that is provably clean (security.SafeIdentifier leaves it unchanged, as for
// qa/alpha) is recorded verbatim, and so is a token-like id the store resolves
// to one of its own repos. Anything else is caller text the server never
// matched to a repo (an unknown path segment or query value), recorded as the
// redaction placeholder. A store error fails closed the same way.
func (s *Server) auditRepoRef(ctx context.Context, id string) string {
	if id == "" || security.SafeIdentifier(id, 128) == id {
		return id
	}
	if s.opts.Store != nil {
		if _, err := s.opts.Store.GetRepo(ctx, id); err == nil {
			return id
		}
	}
	return redact.Placeholder
}

// auditRoutePath returns the path of the mux pattern r matches, e.g.
// /api/v1/repos/{repoId}/security/rotate, or "" when r matches no registered
// route (the /api/ catch-all, a method the route does not serve, a path that
// is not canonical).
func (s *Server) auditRoutePath(r *http.Request) string {
	if _, ok := apiSegments(r); !ok {
		return ""
	}
	_, pat, _ := strings.Cut(s.routePattern(r), " ")
	if pat == "" || pat == "/api/" || strings.Contains(pat, "...}") {
		return ""
	}
	return pat
}

// auditRequestRepo is the repo an api.request row for r may name. A path that
// matches no route names no repo the server can vouch for, so only an id the
// store resolves survives; anything else is the redaction placeholder.
func (s *Server) auditRequestRepo(r *http.Request, id string) string {
	if id == "" || s.auditRoutePath(r) != "" || s.opts.Store == nil {
		return id
	}
	if _, err := s.opts.Store.GetRepo(r.Context(), id); err != nil {
		return redact.Placeholder
	}
	return id
}

// knownClient reports whether id is a client the hub registry holds.
func (s *Server) knownClient(id string) bool {
	_, err := s.reg.RepoName(id)
	return err == nil
}

// auditRequestTarget is the Target of an api.request row: the method and the
// request path. The path is shown against the route it matched: a literal
// route word (api, repos, security, rotate) stays readable, the {repoId}
// segment goes through auditRepoRef and every other wildcard segment (bead,
// finding, drain, lease ids) through security.SafeIdentifier, so no
// caller-supplied segment lands in the row unscrubbed. A path that matches no
// route has no caller segment the server can vouch for: only literal words of
// registered routes stay readable and every other segment is the redaction
// placeholder.
func (s *Server) auditRequestTarget(r *http.Request) string {
	pat := s.auditRoutePath(r)
	seg, _ := apiSegments(r)
	parts := strings.Split(strings.TrimPrefix(r.URL.EscapedPath(), "/"), "/")
	want := strings.Split(strings.TrimPrefix(pat, "/"), "/")
	if pat == "" || len(want) != len(parts) || len(seg) != len(parts) {
		for i, part := range parts {
			if _, ok := s.routeWords[part]; !ok && part != "" {
				parts[i] = redact.Placeholder
			}
		}
		return r.Method + " /" + strings.Join(parts, "/")
	}
	for i, w := range want {
		switch {
		case !strings.HasPrefix(w, "{"):
			parts[i] = w
		case w == "{repoId}":
			if ref := s.auditRepoRef(r.Context(), seg[i]); ref != seg[i] {
				parts[i] = ref
			}
		case w == "{clientId}" && s.knownClient(seg[i]):
		default:
			if security.SafeIdentifier(seg[i], 128) != seg[i] {
				parts[i] = redact.Placeholder
			}
		}
	}
	return r.Method + " /" + strings.Join(parts, "/")
}

// redactAuditJSON redacts each string (and key) inside the JSON document b and
// re-encodes it. Redacting the encoded text instead lets a pattern such as
// "Bearer <token>" run on past the closing quote and corrupt the document. A
// document that cannot be decoded is redacted whole and wrapped, so the row's
// detail stays valid JSON.
func redactAuditJSON(b []byte) string {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err == nil {
		if out, err := json.Marshal(redactJSONStrings(v)); err == nil {
			return string(out)
		}
	}
	out, _ := json.Marshal(map[string]string{"redacted": security.ScrubText(string(b), 0)})
	return string(out)
}

func redactJSONStrings(v any) any {
	switch t := v.(type) {
	case string:
		return security.ScrubText(t, 0)
	case []any:
		for i := range t {
			t[i] = redactJSONStrings(t[i])
		}
		return t
	case map[string]any:
		// Keys visit in order so a collision after scrubbing keeps the first
		// value and suffixes later ones instead of dropping a field.
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		out := make(map[string]any, len(t))
		for _, k := range keys {
			sk := security.ScrubLine(k, 0)
			for n := 2; ; n++ {
				if _, taken := out[sk]; !taken {
					break
				}
				sk = fmt.Sprintf("%s#%d", security.ScrubLine(k, 0), n)
			}
			// A credential-named key hides its string value whatever the
			// value looks like (as redact.Secrets did on the encoded text).
			if s, ok := t[k].(string); ok && s != "" && redact.Secrets(k+"=x") != redact.Secrets(k)+"=x" {
				out[sk] = redact.Placeholder
			} else {
				out[sk] = redactJSONStrings(t[k])
			}
		}
		return out
	}
	return v
}

func encodeAuditDetail(v any, declared string) ([]byte, error) {
	if declared == "" {
		return json.Marshal(v)
	}
	if v == nil {
		return json.Marshal(map[string]any{"declaredActor": declared})
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var obj map[string]any
	if err := json.Unmarshal(b, &obj); err == nil && obj != nil {
		obj["declaredActor"] = declared
		return json.Marshal(obj)
	}
	return json.Marshal(map[string]any{"value": v, "declaredActor": declared})
}
