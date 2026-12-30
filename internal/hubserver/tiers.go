package hubserver

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// Role tiers for people signed in through OIDC. The table is keyed by the
// ServeMux pattern a request matches, and it is default deny: a route that is
// not listed is admin-only until it is classified here. The admin token and
// an OIDC admin reach every route; a viewer reaches only viewerRoutes; an
// operator reaches viewerRoutes and operatorRoutes.
//
// POST /api/v1/security/ingest/{source} is deliberately unlisted: it is an
// admin-only machine route for CI and scanner webhooks, never a person's.
//
// The release control actions stay admin-only by being unlisted: attaching
// release contents, reviews, soak extend and fail, cancel, lifting a finished
// run's freeze (unfreeze), a plan's unfreeze, and taking or returning release
// ownership (which also needs a recent sign-in). The release step claim and
// result routes never reach this table: they accept only a GitHub Actions OIDC
// token, checked before any session (requireAuth, releaseStepRoute).

// viewerRoutes are the reads of hub state and its streams. Token and session
// administration and terminal attach are not reads a viewer may make.
var viewerRoutes = map[string]bool{
	"GET /api/v1/hub":                                          true,
	"GET /api/v1/clients":                                      true,
	"GET /api/v1/clients/{clientId}/state":                     true,
	"GET /api/v1/supervisors":                                  true,
	"GET /api/v1/supervisors/{supervisorId}/runtime":           true,
	"GET /api/v1/supervisors/{supervisorId}/events":            true,
	"GET /api/v1/repos":                                        true,
	"GET /api/v1/repos/{repoId}/drains":                        true,
	"GET /api/v1/leases":                                       true,
	"GET /api/v1/repos/{repoId}/beads":                         true,
	"GET /api/v1/repos/{repoId}/beads/{beadId}":                true,
	"GET /api/v1/repos/{repoId}/prs":                           true,
	"GET /api/v1/repos/{repoId}/release-train":                 true,
	"GET /api/v1/repos/{repoId}/release-plans":                 true,
	"GET /api/v1/repos/{repoId}/release-plans/{planId}":        true,
	"GET /api/v1/repos/{repoId}/release-qualifications":        true,
	"GET /api/v1/repos/{repoId}/release-promotions":            true,
	"GET /api/v1/repos/{repoId}/release-owner":                 true,
	"GET /api/v1/repos/{repoId}/release-runs":                  true,
	"GET /api/v1/repos/{repoId}/release-runs/{runId}":          true,
	"GET /api/v1/repos/{repoId}/deploy-auth":                   true,
	"GET /api/v1/repos/{repoId}/devops/summary":                true,
	"GET /api/v1/repos/{repoId}/devops/series":                 true,
	"GET /api/v1/repos/{repoId}/devops/regressions":            true,
	"GET /api/v1/repos/{repoId}/security/summary":              true,
	"GET /api/v1/repos/{repoId}/security/findings":             true,
	"GET /api/v1/repos/{repoId}/security/findings/{findingId}": true,
	"GET /api/v1/repos/{repoId}/security/rotations":            true,
	"GET /api/v1/approvals":                                    true,
	"GET /api/v1/release-prs":                                  true,
	"GET /api/v1/audit":                                        true,
	"GET /api/v1/repos/{repoId}/defects":                       true,
	"GET /api/v1/repos/{repoId}/defects/{defectId}":            true,
	"GET /api/v1/repos/{repoId}/soaks":                         true,
	"GET /api/v1/repos/{repoId}/incidents":                     true,
	"GET /api/v1/repos/{repoId}/incidents/{incidentId}":        true,
	"GET /api/v1/repos/{repoId}/watcher/checks":                true,
	"GET /api/v1/watcher/runners":                              true,
	"GET /api/v1/events":                                       true,
	"GET /api/v1/clients/{clientId}/backlog":                   true,
	"GET /api/v1/clients/{clientId}/benchmarks":                true,
	"GET /api/v1/clients/{clientId}/benchmarks/runs/{runId}":   true,
	"GET /api/v1/clients/{clientId}/benchmarks/compare":        true,
	"GET /api/v1/clients/{clientId}/pane-digests":              true,
	"GET /api/v1/clients/{clientId}/runs/{runId}/pane-tail":    true,
	"GET /api/v1/clients/{clientId}/runs/{runId}/events":       true,
	"GET /api/v1/clients/{clientId}/terminals":                 true,
}

// operatorRoutes are the routine actions an operator adds to a viewer's
// reads: answer (questions, approval cards and escalations), drain, unblock,
// abort, clear, an on-demand security audit, and resolving or suppressing an
// incident or running a watcher check now. Approving a card (any kind,
// including security-cve-merge and security-rotate) is further held to the
// admin role in the handler (dangerousApprovalAdmitted) unless its kind is in
// operatorApprovableKinds, which is empty today; an operator may reject any
// card.
var operatorRoutes = map[string]bool{
	"POST /api/v1/clients/{clientId}/answers":                                    true,
	"POST /api/v1/approvals/{approvalId}/decide":                                 true,
	"POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/resolve": true,
	"POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/answer":  true,
	"POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/park":    true,
	"POST /api/v1/supervisors/{supervisorId}/escalations/{escalationId}/unpark":  true,
	"POST /api/v1/repos/{repoId}/drains":                                         true,
	"DELETE /api/v1/repos/{repoId}/drains/{beadId}":                              true,
	"POST /api/v1/clients/{clientId}/drain-add":                                  true,
	"POST /api/v1/repos/{repoId}/beads/{beadId}/unblock":                         true,
	"POST /api/v1/leases/{leaseId}/abort":                                        true,
	"POST /api/v1/clients/{clientId}/clear-exhausted":                            true,
	"POST /api/v1/repos/{repoId}/security/audit":                                 true,
	"POST /api/v1/repos/{repoId}/incidents/{incidentId}/resolve":                 true,
	"POST /api/v1/repos/{repoId}/incidents/{incidentId}/suppress":                true,
	"POST /api/v1/repos/{repoId}/watcher/run-check":                              true,
}

// stepUpRoutes need, from an OIDC session, a sign-in within the configured
// re-authentication window: token administration, terminal start and attach,
// deploy (and the blanket authorization to deploy), rollback, merge,
// promotion, opening the release train's capability window (it approves the
// pending release-train card), waivers, supervisor-held approvals and the
// routes that steer the supervisor: messages, control (including
// self_release), release ownership, bead edits (create, labels, close),
// credential rotation and Vault mechanical seeding (admin-only: neither is in
// viewerRoutes or operatorRoutes), and resuming a release run, rerunning its
// failed CI jobs, confirming its operator step or unfreezing a release plan
// (each lets the run merge, release or roll out).
// Dangerous approval cards, including security-cve-merge and security-rotate,
// are checked in handleApprovalDecide and an admin's escalation answer, which
// steers like a message, in handleSupervisorEscalationAnswer. The admin token
// is never asked.
var stepUpRoutes = map[string]bool{
	"POST /api/v1/tokens":                                                     true,
	"DELETE /api/v1/tokens/{tokenId}":                                         true,
	"POST /api/v1/clients/{clientId}/terminals":                               true,
	"GET /api/v1/clients/{clientId}/terminals/attach":                         true,
	"POST /api/v1/repos/{repoId}/deploy":                                      true,
	"PUT /api/v1/repos/{repoId}/deploy-auth":                                  true,
	"POST /api/v1/repos/{repoId}/rollback":                                    true,
	"POST /api/v1/repos/{repoId}/prs/{number}/merge":                          true,
	"POST /api/v1/repos/{repoId}/release-plans/{planId}/promote":              true,
	"POST /api/v1/repos/{repoId}/release-train/open":                          true,
	"POST /api/v1/repos/{repoId}/epics/{epicId}/acceptance/waive":             true,
	"POST /api/v1/repos/{repoId}/release-qualifications/{qualId}/waive":       true,
	"POST /api/v1/supervisors/{supervisorId}/approvals/{approvalId}":          true,
	"POST /api/v1/supervisors/{supervisorId}/messages":                        true,
	"POST /api/v1/supervisors/{supervisorId}/control":                         true,
	"PUT /api/v1/repos/{repoId}/release-owner":                                true,
	"DELETE /api/v1/repos/{repoId}/release-owner":                             true,
	"POST /api/v1/repos/{repoId}/beads":                                       true,
	"PATCH /api/v1/repos/{repoId}/beads/{beadId}":                             true,
	"POST /api/v1/repos/{repoId}/beads/{beadId}/close":                        true,
	"POST /api/v1/repos/{repoId}/security/rotate":                             true,
	"POST /api/v1/repos/{repoId}/vault/seed":                                  true,
	"POST /api/v1/repos/{repoId}/release-runs/{runId}/resume":                 true,
	"POST /api/v1/repos/{repoId}/release-runs/{runId}/rerun-failed-jobs":      true,
	"POST /api/v1/repos/{repoId}/release-runs/{runId}/steps/{stepId}/confirm": true,
	"POST /api/v1/repos/{repoId}/release-plans/{planId}/unfreeze":             true,
	"POST /api/v1/repos/{repoId}/incidents/{incidentId}/remediate":            true,
}

// Error codes of the role and re-authentication refusals.
const (
	codeForbiddenRole  = "forbidden-role"
	codeStepUpRequired = "step-up-required"
)

// publicAPIRoute reports whether r is an /api/ route that answers without
// credentials: the admin-token session endpoint, the sign-in methods and,
// when OIDC is configured, its sign-in and callback.
func (s *Server) publicAPIRoute(r *http.Request) bool {
	switch r.URL.Path {
	case "/api/v1/auth/session", "/api/v1/auth/methods":
		return true
	case oidcLoginPath, oidcCallbackPath:
		return s.opts.OIDC != nil && !s.auth.disabled
	}
	return false
}

// routePattern is the ServeMux pattern r matches; "" for none.
func (s *Server) routePattern(r *http.Request) string {
	_, pattern := s.mux.Handler(r)
	return pattern
}

// forbiddenRoleMessage is the 403 reason for a human role (viewer or
// operator) the route does not admit.
func forbiddenRoleMessage(role string) string {
	return fmt.Sprintf("the %s role cannot use this route", role)
}

// humanRouteAdmitted applies the role table and the re-authentication rule
// to an OIDC session. It writes the 403 (audited) and returns false when the
// request must not proceed.
func (s *Server) humanRouteAdmitted(w http.ResponseWriter, r *http.Request, p Principal) bool {
	pattern := s.routePattern(r)
	allowed := p.Role == RoleAdmin
	switch p.Role {
	case RoleViewer:
		allowed = viewerRoutes[pattern]
	case RoleOperator:
		allowed = viewerRoutes[pattern] || operatorRoutes[pattern]
	}
	if !allowed {
		msg := forbiddenRoleMessage(p.Role)
		s.auditDenied(r, "", msg)
		writeError(w, http.StatusForbidden, codeForbiddenRole, msg)
		return false
	}
	if stepUpRoutes[pattern] && !s.recentSignIn(p) {
		s.refuseStepUp(w, r)
		return false
	}
	return true
}

// reauthWindow is how recent an OIDC sign-in must be for a dangerous action.
func (s *Server) reauthWindow() time.Duration {
	if s.opts.OIDC == nil {
		return 0
	}
	return s.opts.OIDC.Config().ReauthWindow
}

// recentSignIn reports whether p may take a dangerous action without signing
// in again: always for a credential other than an OIDC session (the admin
// token fallback has full rights without re-authentication), otherwise when
// the person authenticated within the re-authentication window.
func (s *Server) recentSignIn(p Principal) bool {
	if !p.viaOIDC {
		return true
	}
	return s.auth.now().Sub(p.authTime) < s.reauthWindow()
}

// refuseStepUp writes and audits the 403 step-up-required answer.
func (s *Server) refuseStepUp(w http.ResponseWriter, r *http.Request) {
	msg := fmt.Sprintf("this action needs a sign-in within the last %s; sign in again (%s?reauth=1)", s.reauthWindow(), oidcLoginPath)
	s.auditDenied(r, "", msg)
	writeError(w, http.StatusForbidden, codeStepUpRequired, msg)
}

// auditMarkKey carries the flag recording whether a request's handler wrote
// an audit row (an *atomic.Bool).
type auditMarkKey struct{}

// markAudited flags the request ctx carries as audited (s.audit calls it).
func markAudited(ctx context.Context) {
	if m, ok := ctx.Value(auditMarkKey{}).(*atomic.Bool); ok {
		m.Store(true)
	}
}

// auditHumanChange serves r and, for a state-changing request of an OIDC
// session whose handler wrote no audit row of its own, records one
// api.request row naming the person, the route and the outcome, so every
// change a person makes is attributed. Reads are served unwrapped.
func (s *Server) auditHumanChange(next http.Handler, w http.ResponseWriter, r *http.Request) {
	if !stateChanging(r.Method) || s.opts.Store == nil {
		next.ServeHTTP(w, r)
		return
	}
	mark := new(atomic.Bool)
	r = r.WithContext(context.WithValue(r.Context(), auditMarkKey{}, mark))
	sw := &statusWriter{ResponseWriter: w}
	next.ServeHTTP(sw, r)
	if mark.Load() {
		return
	}
	status := sw.status
	if status == 0 {
		status = http.StatusOK
	}
	outcome := AuditOK
	switch {
	case status >= 500:
		outcome = AuditFailed
	case status >= 400:
		outcome = AuditDenied
	}
	seg, _ := apiSegments(r)
	repo := ""
	if len(seg) >= 4 && seg[2] == "repos" {
		repo = seg[3]
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), signInAuditTimeout)
	defer cancel()
	if err := s.audit(actx, AuditEvent{
		Repo: s.auditRequestRepo(r, repo), Action: "api.request", Target: s.auditRequestTarget(r), Outcome: outcome,
		Reason: http.StatusText(status), Detail: map[string]any{"status": status},
	}); err != nil {
		s.log.Warn("action audit failed", "action", "api.request", "outcome", outcome, "err", err)
	}
}

// statusWriter remembers the status a handler wrote.
type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(b)
}

// Flush passes a streaming flush through.
func (w *statusWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// Hijack passes a connection takeover through.
func (w *statusWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	if h, ok := w.ResponseWriter.(http.Hijacker); ok {
		return h.Hijack()
	}
	return nil, nil, errors.New("hijack not supported")
}

// Unwrap exposes the underlying writer to http.ResponseController.
func (w *statusWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
