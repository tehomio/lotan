package hubserver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/oidcrp"
)

// OpenID Connect sign-in for people. With Options.OIDC set the hub serves
// GET oidcLoginPath, which starts the authorization code flow (PKCE, a
// single-use state and nonce bound to this browser by bindingCookie) on the
// public URL the request came to, and GET oidcCallbackPath, which finishes it
// and creates a hub_sessions row for a verified identity mapped to a role.
// The browser holds only the session's random secret; the store keeps its
// hash. Without Options.OIDC none of these routes is served.
const (
	oidcLoginPath    = "/api/v1/auth/oidc/login"
	oidcCallbackPath = "/api/v1/auth/oidc/callback"

	// bindingCookie carries a pending sign-in, sealed by oidcrp
	// (Start.Binding), from the login route to the callback: the hub itself
	// holds nothing for a sign-in that has not finished. secureBindingCookie
	// on HTTPS.
	bindingCookie       = "lotan_oidc"
	secureBindingCookie = "__Host-" + bindingCookie
	bindingCookieMaxAge = 10 * 60
)

// Audit actions of sign-in and session administration.
const (
	actionSignIn        = "auth.sign_in"
	actionReauth        = "auth.reauthenticate"
	actionSessionRevoke = "session.revoke"
	actionTokenMint     = "token.mint"
	actionTokenRevoke   = "token.revoke"
	actionTermStart     = "terminal.start"
	actionTermAttach    = "terminal.attach"
)

// operatorApprovableKinds are the approval card kinds an operator may
// approve. It is an allowlist: every other kind, including one the hub does
// not know, needs the admin role and, for an OIDC admin, a recent sign-in.
// Every kind the hub and its supervisors create today deploys, merges
// (including security-cve-merge), rotates a credential (security-rotate),
// promotes, releases (self_release) or opens the capability window, so the
// list is empty; add a kind only when approving it changes nothing that
// rejecting it would not.
var operatorApprovableKinds = map[string]bool{}

// publicURL returns the configured public URL whose host is r's Host.
func (s *Server) publicURL(r *http.Request) (*url.URL, bool) {
	if s.opts.OIDC == nil {
		return nil, false
	}
	return s.opts.OIDC.Config().PublicURLForHost(r.Host)
}

// secureCookies reports whether cookies set on r must be Secure: the request
// came over TLS, or its host's configured public URL is HTTPS (a
// TLS-terminating proxy hides the scheme from the hub).
func (s *Server) secureCookies(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	pub, ok := s.publicURL(r)
	return ok && pub.Scheme == "https"
}

// oidcPrincipal resolves an OIDC session cookie: the session must be live
// (not revoked, idle or past its absolute deadline) and belong to r's host.
// Each use slides the idle deadline. It returns ErrUnauthenticated when no
// cookie names such a session and an errStore error when the store failed.
func (a *authenticator) oidcPrincipal(r *http.Request) (Principal, error) {
	if a.oidc == nil || a.store == nil {
		return Principal{}, ErrUnauthenticated
	}
	values := sessionCookieValues(r)
	if len(values) == 0 {
		return Principal{}, ErrUnauthenticated
	}
	ctx, cancel := context.WithTimeout(r.Context(), signInStoreTimeout)
	defer cancel()
	for _, value := range values {
		sess, err := a.store.LookupSessionByHash(ctx, hubstore.HashToken(value), a.now())
		switch {
		case errors.Is(err, hubstore.ErrSessionNotFound):
			continue
		case err != nil:
			return Principal{}, fmt.Errorf("%w: %w", errStore, err)
		case !strings.EqualFold(sess.Host, r.Host):
			continue
		}
		return sessionPrincipal(sess), nil
	}
	return Principal{}, ErrUnauthenticated
}

// sessionCookieValues returns the non-empty values of r's OIDC session
// cookies, the first cookie of each name only (__Host- first): a request
// holding thousands of forged cookies still costs at most two lookups.
func sessionCookieValues(r *http.Request) []string {
	var out []string
	for _, name := range []string{SecureSessionCookie, SessionCookie} {
		if c, err := r.Cookie(name); err == nil && c.Value != "" {
			out = append(out, c.Value)
		}
	}
	return out
}

// sessionPrincipal is the Principal of a live OIDC session.
func sessionPrincipal(sess hubstore.Session) Principal {
	return Principal{
		Role: sess.Role, Repos: []string{repoAny}, Name: ActorOIDCPrefix + sess.Username, Subject: sess.Subject,
		viaCookie: true, viaOIDC: true, authTime: sess.AuthTime,
		sessionID: sess.SessionID, sessionEnd: sess.AbsoluteExpiresAt,
	}
}

// revokeCookieSessions revokes the OIDC sessions r's cookies name (sign out,
// or the session a fresh sign-in replaces) and returns the subject of the
// first live one. Failures are logged: the cookie is cleared either way.
// Without OIDC there are no such sessions and the store is not asked.
func (s *Server) revokeCookieSessions(r *http.Request) (subject string) {
	if s.opts.OIDC == nil || s.opts.Store == nil {
		return ""
	}
	values := sessionCookieValues(r)
	if len(values) == 0 {
		return ""
	}
	ctx, cancel := context.WithTimeout(r.Context(), signInStoreTimeout)
	defer cancel()
	for _, value := range values {
		hash := hubstore.HashToken(value)
		if subject == "" {
			if sess, err := s.opts.Store.LookupSessionByHash(ctx, hash, s.auth.now()); err == nil {
				subject = sess.Subject
			}
		}
		err := s.opts.Store.RevokeSessionByHash(ctx, hash, s.auth.now())
		if err != nil && !errors.Is(err, hubstore.ErrSessionNotFound) {
			s.log.Warn("revoking a signed-out session failed", "err", err)
		}
	}
	s.sessionsChanged.notify()
	return subject
}

// handleAuthMethods serves the unauthenticated GET /api/v1/auth/methods:
// the server version, the sign-in methods and the capabilities, and nothing
// else.
func (s *Server) handleAuthMethods(w http.ResponseWriter, _ *http.Request) {
	out := &hubpb.AuthMethods{ServerVersion: s.opts.ServerVersion, Capabilities: []string{"origin-check"}}
	switch {
	case s.auth.disabled:
		out.Methods = []string{"none"}
	case s.opts.OIDC != nil:
		out.Methods = []string{"token", "oidc"}
		out.Capabilities = append(out.Capabilities, "roles", "step-up", "session-revocation")
	default:
		out.Methods = []string{"token"}
	}
	w.Header().Set("Cache-Control", "no-store")
	writeProto(w, http.StatusOK, out)
}

// handleOIDCLogin serves GET /api/v1/auth/oidc/login?return=<url>[&reauth=1]:
// it starts a sign-in on the public URL r came to and redirects the browser
// to the provider. reauth asks the provider to authenticate the person again
// (step-up). The return address is bounded (oidcrp.MaxReturnLen) and
// validated (safeReturn) here, before it is sealed into the binding cookie:
// a missing, over-long or unsafe address becomes the hub's root. It is
// checked again when the sign-in finishes.
func (s *Server) handleOIDCLogin(w http.ResponseWriter, r *http.Request) {
	pub, ok := s.publicURL(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown-host", "sign in on one of the hub's configured public URLs")
		return
	}
	q := r.URL.Query()
	reauth := q.Get("reauth") == "1" || q.Get("reauth") == "true"
	start, err := s.opts.OIDC.Begin(r.Context(), oidcrp.BeginRequest{
		RedirectURL: pub.String() + oidcCallbackPath, ReturnTo: s.boundedReturn(q.Get("return"), pub), ForceLogin: reauth,
	})
	switch {
	case errors.Is(err, oidcrp.ErrUnavailable):
		s.log.Warn("OIDC sign-in unavailable", "err", err)
		writeError(w, http.StatusServiceUnavailable, "idp-unavailable", "the identity provider is unavailable; try again, or sign in with the admin token")
		return
	case err != nil:
		writeError(w, http.StatusBadRequest, "sign-in-failed", err.Error())
		return
	}
	name, secure := bindingCookie, s.secureCookies(r)
	if secure {
		name = secureBindingCookie
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: start.Binding, Path: "/", MaxAge: bindingCookieMaxAge,
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: secure,
	})
	w.Header().Set("Cache-Control", "no-store")
	http.Redirect(w, r, start.AuthURL, http.StatusFound)
}

// handleOIDCCallback serves GET /api/v1/auth/oidc/callback: it finishes the
// sign-in this browser started on this host, creates a session for the
// verified identity's role, sets its cookie and returns the browser to a
// safe address (safeReturn). A refused sign-in creates no session: an
// identity with no mapped role or without a required second factor is 403
// (and audited), a forged or stale response 401, an unreachable provider 503.
func (s *Server) handleOIDCCallback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	pub, ok := s.publicURL(r)
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown-host", "sign in on one of the hub's configured public URLs")
		return
	}
	if s.opts.Store == nil {
		writeError(w, http.StatusServiceUnavailable, "unavailable", "no hub store is configured for sessions")
		return
	}
	var binding string
	var presented []string
	for _, name := range []string{secureBindingCookie, bindingCookie} {
		if c, err := r.Cookie(name); err == nil {
			if binding == "" {
				binding = c.Value
			}
			presented = append(presented, name)
		}
	}
	q := r.URL.Query()
	id, err := s.opts.OIDC.Finish(r.Context(), oidcrp.FinishRequest{
		State: q.Get("state"), Code: q.Get("code"), Error: q.Get("error"), Binding: binding,
	})
	// An unavailable provider or a saturated exchange cap does not spend the
	// sign-in, so its binding is kept for the browser to retry the callback.
	// Every other outcome ends the sign-in.
	if !errors.Is(err, oidcrp.ErrUnavailable) {
		for _, name := range presented {
			http.SetCookie(w, &http.Cookie{
				Name: name, Value: "", Path: "/", MaxAge: -1,
				HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: name == secureBindingCookie || s.secureCookies(r),
			})
		}
	}
	cfg := s.opts.OIDC.Config()
	switch {
	case errors.Is(err, oidcrp.ErrNoAccess):
		s.refuseIdentity(w, r, id, "no-access", "this account has no access to the hub")
		return
	case errors.Is(err, oidcrp.ErrSecondFactorRequired):
		s.refuseIdentity(w, r, id, "second-factor-required", "this account's role needs a second factor; sign in with one")
		return
	case errors.Is(err, oidcrp.ErrUnavailable):
		s.log.Warn("OIDC sign-in unavailable", "err", err)
		writeError(w, http.StatusServiceUnavailable, "idp-unavailable", "the identity provider is unavailable; try again, or sign in with the admin token")
		return
	case err != nil:
		s.log.Info("OIDC sign-in refused", "err", err)
		writeError(w, http.StatusUnauthorized, "sign-in-failed", "the sign-in could not be verified; start it again")
		return
	case id.PublicURL != pub.String():
		writeError(w, http.StatusUnauthorized, "sign-in-failed", "the sign-in was started on another host; start it again here")
		return
	case strings.TrimSpace(id.Username) == "" || hasInvisibleRunes(id.Username):
		s.refuseIdentity(w, r, id, "invalid-username", "the provider username is empty or contains control or invisible characters")
		return
	}
	now := s.auth.now()
	authTime := id.AuthTime
	switch {
	case authTime.IsZero():
		// The provider did not say when the person authenticated: the
		// sign-in may have been a silent single sign-on, so it is not a
		// recent one (recentSignIn) and a dangerous action needs a
		// re-authentication. The store needs a non-zero time.
		authTime = notAuthenticatedAt
	case authTime.After(now):
		authTime = now
	}
	secret, hash, err := hubstore.NewSessionSecret()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	prior := s.revokeCookieSessions(r)
	cctx, ccancel := context.WithTimeout(r.Context(), signInStoreTimeout)
	sess, err := s.opts.Store.CreateSession(cctx, hubstore.NewSession{
		IDHash: hash, Subject: id.Subject, Username: id.Username, Role: string(id.Role), Host: pub.Host,
		AuthTime: authTime, IdleTimeout: cfg.IdleTimeout, AbsoluteExpiresAt: now.Add(cfg.AbsoluteTimeout), Now: now,
	})
	ccancel()
	if err != nil {
		s.log.Error("OIDC session could not be stored", "err", err)
		writeError(w, http.StatusServiceUnavailable, "unavailable", "the session could not be stored; try again")
		return
	}
	action := actionSignIn
	if prior == id.Subject {
		action = actionReauth
	}
	// The audit write is bounded (signInAuditTimeout) so a store that
	// drops packets cannot hang the sign-in, and it does not end with the
	// request so a closed tab cannot leave a session unaudited.
	actx, cancel := context.WithTimeout(
		context.WithoutCancel(withRequestActor(r, sessionPrincipal(sess)).Context()), signInAuditTimeout)
	err = s.audit(actx, AuditEvent{
		Action: action, Target: sess.SessionID, Outcome: AuditOK,
		Detail: map[string]any{"method": "oidc", "role": sess.Role, "host": sess.Host},
	})
	cancel()
	if err != nil {
		// Every sign-in is recorded: an unaudited one is undone.
		rctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), signInAuditTimeout)
		if rerr := s.opts.Store.RevokeSession(rctx, sess.SessionID, now); rerr != nil {
			s.log.Error("unaudited OIDC session could not be revoked", "session", sess.SessionID, "err", rerr)
		}
		cancel()
		s.log.Error("OIDC sign-in refused: its audit row was not written", "err", err)
		writeError(w, http.StatusServiceUnavailable, "audit-failed", "the sign-in could not be audited; try again")
		return
	}
	name, secure := SessionCookie, s.secureCookies(r)
	if secure {
		name = SecureSessionCookie
		// A leftover admin-token cookie would win over this session
		// (httpPrincipal checks it first). It is SameSite=Strict, so it may
		// not have come with this cross-site redirect: expire it regardless.
		http.SetCookie(w, &http.Cookie{
			Name: SessionCookie, Value: "", Path: "/", MaxAge: -1,
			HttpOnly: true, SameSite: http.SameSiteStrictMode, Secure: true,
		})
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: secret, Path: "/", Expires: sess.AbsoluteExpiresAt,
		MaxAge:   int(sess.AbsoluteExpiresAt.Sub(now) / time.Second),
		HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: secure,
	})
	http.Redirect(w, r, s.safeReturn(id.ReturnTo, pub), http.StatusFound)
}

// notAuthenticatedAt is the authentication time stored for a session whose
// ID token carried no auth_time: long before any re-authentication window.
var notAuthenticatedAt = time.Unix(0, 0).UTC()

// refuseIdentity audits a verified identity's refused sign-in and answers
// 403 with code and msg; no session is created.
func (s *Server) refuseIdentity(w http.ResponseWriter, r *http.Request, id *oidcrp.Identity, code, msg string) {
	if id != nil {
		name := ActorOIDCPrefix + cmp.Or(strings.TrimSpace(id.Username), id.Subject)
		if hasInvisibleRunes(name) {
			name = ActorOIDCPrefix + id.Subject
		}
		p := Principal{Name: name, Subject: id.Subject, viaOIDC: true}
		actx, cancel := context.WithTimeout(context.WithoutCancel(withRequestActor(r, p).Context()), signInAuditTimeout)
		if err := s.audit(actx, AuditEvent{
			Action: actionSignIn, Target: id.Subject, Outcome: AuditDenied, Reason: msg,
			Detail: map[string]any{"method": "oidc", "groups": id.Groups},
		}); err != nil {
			s.log.Warn("action audit failed", "action", actionSignIn, "outcome", AuditDenied, "err", err)
		}
		cancel()
	}
	writeError(w, http.StatusForbidden, code, msg)
}

// boundedReturn is the return address a pending sign-in may carry: raw
// when it is within oidcrp.MaxReturnLen and safeReturn accepts it, otherwise
// the hub's root. The length is checked first so an oversized address is never
// parsed, and again on safeReturn's result because normalizing an absolute URL
// can re-encode it past the cap.
func (s *Server) boundedReturn(raw string, pub *url.URL) string {
	if len(raw) > oidcrp.MaxReturnLen {
		return "/"
	}
	if ret := s.safeReturn(raw, pub); len(ret) <= oidcrp.MaxReturnLen {
		return ret
	}
	return "/"
}

// safeReturn is where a finished sign-in sends the browser: raw when it is a
// path on the hub or a page on the hub's own public URL or on an exact
// --allowed-origins origin, otherwise the hub's root.
func (s *Server) safeReturn(raw string, pub *url.URL) string {
	if raw == "" || strings.ContainsAny(raw, "\\") || strings.ContainsFunc(raw, isInvisibleOrControlRune) {
		return "/"
	}
	u, err := url.Parse(raw)
	if err != nil || u.User != nil {
		return "/"
	}
	if u.Scheme == "" && u.Host == "" {
		if strings.HasPrefix(raw, "/") && !strings.HasPrefix(raw, "//") {
			return raw
		}
		return "/"
	}
	k, ok := originKey((&url.URL{Scheme: u.Scheme, Host: u.Host}).String())
	if !ok {
		return "/"
	}
	if own, _ := originKey(pub.String()); k == own {
		return u.String()
	}
	if _, listed := s.origins[k]; listed {
		return u.String()
	}
	return "/"
}

// sessionView is the API form of a stored session.
func sessionView(sess hubstore.Session, now time.Time) *hubpb.HubSessionInfo {
	v := &hubpb.HubSessionInfo{
		SessionId: sess.SessionID, Subject: sess.Subject, Username: sess.Username, Role: sess.Role, Host: sess.Host,
		AuthTime: formatTime(sess.AuthTime), CreatedAt: formatTime(sess.CreatedAt), LastSeenAt: formatTime(sess.LastSeenAt),
		IdleExpiresAt: formatTime(sess.IdleExpiresAt), AbsoluteExpiresAt: formatTime(sess.AbsoluteExpiresAt),
		Active: sess.ActiveAt(now),
	}
	if sess.RevokedAt != nil {
		v.RevokedAt = formatTime(*sess.RevokedAt)
	}
	return v
}

// handleSessionList serves GET /api/v1/sessions (admin, every repository):
// every stored OIDC session, revoked and expired ones included.
func (s *Server) handleSessionList(w http.ResponseWriter, r *http.Request) {
	if !s.requireTokenAdmin(w, r) {
		return
	}
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	sessions, err := st.ListSessions(r.Context())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out := &hubpb.HubSessionList{}
	now := s.auth.now()
	for _, sess := range sessions {
		out.Sessions = append(out.Sessions, sessionView(sess, now))
	}
	writeProto(w, http.StatusOK, out)
}

// handleSessionRevoke serves POST /api/v1/sessions/revoke {"sessionId"} or
// {"subject"} (admin, every repository): it revokes one session or every
// session of a person, whose next request is then 401.
func (s *Server) handleSessionRevoke(w http.ResponseWriter, r *http.Request) {
	if !s.requireTokenAdmin(w, r) {
		return
	}
	st := s.tokenStore(w)
	if st == nil {
		return
	}
	var body hubpb.RevokeSessionsRequest
	if !decodeBody(w, r, &body) {
		return
	}
	id, subject := strings.TrimSpace(body.GetSessionId()), strings.TrimSpace(body.GetSubject())
	if (id == "") == (subject == "") {
		writeError(w, http.StatusBadRequest, "bad-request", "set exactly one of sessionId and subject")
		return
	}
	ev := AuditEvent{Action: actionSessionRevoke, Target: cmp.Or(id, subject), Detail: map[string]any{"sessionId": id, "subject": subject}}
	n := 0
	var err error
	if id != "" {
		if err = st.RevokeSession(r.Context(), id, s.auth.now()); err == nil {
			n = 1
		}
	} else {
		n, err = st.RevokeSubjectSessions(r.Context(), subject, s.auth.now())
	}
	switch {
	case errors.Is(err, hubstore.ErrSessionNotFound):
		s.fail(w, r, ev, http.StatusNotFound, "session-not-found", "no such session")
		return
	case err != nil:
		s.failInternal(w, r, ev, err)
		return
	}
	s.sessionsChanged.notify() // end the revoked sessions' open streams now
	ev.Detail = map[string]any{"sessionId": id, "subject": subject, "revoked": n}
	ev.Outcome = AuditOK
	if err := s.audit(r.Context(), ev); err != nil {
		s.log.Error("sessions revoked but the audit row was not written", "err", err)
	}
	writeProto(w, http.StatusOK, &hubpb.RevokeSessionsResponse{Revoked: int32(n)}) //nolint:gosec // bounded by the stored sessions
}

// dangerousApprovalAdmitted checks whether deciding approval card kind with
// status is a dangerous approval (approving any kind not in
// operatorApprovableKinds), and refuses it, 403 and audited, to a person who
// may not make it now: an operator never, an OIDC admin only after a recent
// sign-in. It returns false when the request must not proceed.
func (s *Server) dangerousApprovalAdmitted(w http.ResponseWriter, r *http.Request, kind, status string, ev AuditEvent) bool {
	// An incident-remediate card runs a playbook on a runner: never
	// operator-approvable, whatever operatorApprovableKinds holds.
	if status != hubstore.ApprovalApproved || (operatorApprovableKinds[kind] && kind != approvalKindIncidentRemediate) {
		return true
	}
	p, _ := PrincipalFrom(r.Context())
	switch {
	case p.Role != RoleAdmin:
		s.deny(w, r, ev, http.StatusForbidden, codeForbiddenRole, "approving a "+kind+" card needs the admin role")
		return false
	case !s.recentSignIn(p):
		s.deny(w, r, ev, http.StatusForbidden, codeStepUpRequired, "approving a "+kind+" card needs a recent sign-in; sign in again ("+oidcLoginPath+"?reauth=1)")
		return false
	}
	return true
}
