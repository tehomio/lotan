package hubserver

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"golang.org/x/net/websocket"
)

// Origin policy. The one list of cross-origin callers is AllowedOrigins
// (--allowed-origins): it governs credentialed CORS, the Origin a
// cookie-authenticated change must carry, and terminal attach. An entry
// matches the request's Origin on exact scheme and host[:port] (default ports
// elided, host case-insensitive), so http://x never matches https://x. The
// hub's own host is always allowed: a page the hub itself served carries it,
// and the hub cannot see the scheme a TLS-terminating proxy spoke.

// originKey reduces an Origin header value or an --allowed-origins entry to
// its lowercase scheme://host[:port] form. It reports false for anything that
// is not a bare http(s) origin (no userinfo, path, query or fragment).
func originKey(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", false
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return "", false
	}
	host := strings.ToLower(u.Hostname())
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	port := u.Port()
	if port == "" || (scheme == "http" && port == "80") || (scheme == "https" && port == "443") {
		return scheme + "://" + host, true
	}
	return scheme + "://" + host + ":" + port, true
}

// ValidateAllowedOrigins reports the first --allowed-origins entry that is
// not a scheme://host[:port] origin; an entry without a scheme is refused
// because the scheme is part of the match.
func ValidateAllowedOrigins(entries []string) error {
	for _, e := range entries {
		if _, ok := originKey(e); !ok {
			return fmt.Errorf("invalid allowed origin %q: want http(s)://host[:port]", e)
		}
	}
	return nil
}

// parseAllowedOrigins builds the match set; an invalid entry matches nothing
// (ValidateAllowedOrigins is where it is reported).
func parseAllowedOrigins(in []string) map[string]struct{} {
	out := make(map[string]struct{}, len(in))
	for _, e := range in {
		if k, ok := originKey(e); ok {
			out[k] = struct{}{}
		}
	}
	return out
}

// listedOrigin returns r's Origin in canonical form when it is exactly one of
// AllowedOrigins.
func (s *Server) listedOrigin(r *http.Request) (string, bool) {
	k, ok := originKey(r.Header.Get("Origin"))
	if !ok {
		return "", false
	}
	_, listed := s.origins[k]
	return k, listed
}

// originAllowed reports whether r's Origin is an http(s) origin whose host is
// r.Host or which is one of AllowedOrigins. A missing Origin is refused, with
// or without authentication.
func (s *Server) originAllowed(r *http.Request) bool {
	k, ok := originKey(r.Header.Get("Origin"))
	if !ok {
		return false
	}
	if u, err := url.Parse(k); err == nil && strings.EqualFold(u.Host, r.Host) {
		return true
	}
	_, listed := s.origins[k]
	return listed
}

// checkWSOrigin is the WebSocket handshake check (the same rule again, in
// case the handler is ever reached another way).
func (s *Server) checkWSOrigin(_ *websocket.Config, r *http.Request) error {
	if !s.originAllowed(r) {
		return errors.New("websocket origin not allowed")
	}
	return nil
}

// stateChanging reports whether method can change hub state.
func stateChanging(method string) bool {
	switch method {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodTrace:
		return false
	}
	return true
}

// checkCookieOrigin refuses, 403, a state-changing request that the browser
// session cookie authenticated unless it carries an allowed Origin. Bearer
// requests and a hub without authentication never reach the refusal: only a
// cookie is attached by the browser on a page's behalf. It writes the refusal
// and returns false when the request must not proceed.
func (s *Server) checkCookieOrigin(w http.ResponseWriter, r *http.Request, p Principal) bool {
	if !p.viaCookie || !stateChanging(r.Method) || s.originAllowed(r) {
		return true
	}
	writeError(w, http.StatusForbidden, "forbidden-origin", "a cookie-authenticated change needs a same-origin Origin header (or one in --allowed-origins)")
	return false
}

// corsHandler adds credentialed CORS for the allowed origins on /api/
// responses (errors and the event stream included) and answers a preflight
// itself, before authentication: a browser sends none of its credentials on a
// preflight. A preflight from an origin that is not allowed is refused.
func (s *Server) corsHandler(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, "/api/") {
			next.ServeHTTP(w, r)
			return
		}
		origin, listed := s.listedOrigin(r)
		if listed {
			h := w.Header()
			h.Add("Vary", "Origin")
			h.Set("Access-Control-Allow-Origin", origin)
			h.Set("Access-Control-Allow-Credentials", "true")
		}
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			if !listed {
				writeError(w, http.StatusForbidden, "forbidden-origin", "origin is not in --allowed-origins")
				return
			}
			h := w.Header()
			h.Add("Vary", "Access-Control-Request-Method")
			h.Add("Vary", "Access-Control-Request-Headers")
			h.Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE")
			if reqH := r.Header.Get("Access-Control-Request-Headers"); reqH != "" {
				h.Set("Access-Control-Allow-Headers", reqH)
			}
			h.Set("Access-Control-Max-Age", "600")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}
