package hubserver

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

// ReasonSessionEnded closes an attached terminal whose OIDC session was
// revoked or expired.
const ReasonSessionEnded = "session ended"

// changeSignal is a broadcast: wait returns a channel that the next notify
// closes.
type changeSignal struct {
	mu sync.Mutex
	ch chan struct{}
}

func (c *changeSignal) wait() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ch == nil {
		c.ch = make(chan struct{})
	}
	return c.ch
}

func (c *changeSignal) notify() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.ch != nil {
		close(c.ch)
		c.ch = nil
	}
}

// sessionBound returns a context derived from ctx that ends once the OIDC
// session p was authenticated by is no longer live: revoked, past its idle
// deadline or past its absolute deadline. A long-lived stream (the event
// stream, a supervisor's event stream, an attached terminal) authenticates once when it opens; it runs
// under this context so a revocation or expiry ends it rather than only
// refusing the person's next request. Any other credential (a bearer token,
// the admin token's cookie, --insecure-no-auth) gets a plain child of ctx.
//
// The session is re-read every KeepAlive, at once when this hub revokes a
// session, and at its absolute deadline. The re-read does not slide the idle
// deadline: an open stream is not a use, so a dashboard left open still ends
// after the idle time unless the person makes requests. A store error keeps
// the stream (the absolute deadline is still enforced locally); new requests
// meanwhile get 503.
func (s *Server) sessionBound(ctx context.Context, p Principal) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	if !p.viaOIDC || p.sessionID == "" || s.opts.Store == nil {
		return ctx, cancel
	}
	go s.watchSession(ctx, cancel, p)
	return ctx, cancel
}

func (s *Server) watchSession(ctx context.Context, cancel context.CancelFunc, p Principal) {
	defer cancel()
	ticker := time.NewTicker(s.opts.KeepAlive)
	defer ticker.Stop()
	end := time.NewTimer(max(p.sessionEnd.Sub(s.auth.now()), 0))
	defer end.Stop()
	for {
		// Wait on the signal before the check, so a revocation that lands
		// during the check still wakes the next pass. The first pass covers
		// a revocation between authentication and the watcher's start.
		changed := s.sessionsChanged.wait()
		if !s.sessionLive(ctx, p) {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-changed:
		case <-end.C:
		}
	}
}

// sessionLive reports whether p's OIDC session is still live now.
func (s *Server) sessionLive(ctx context.Context, p Principal) bool {
	now := s.auth.now()
	if !now.Before(p.sessionEnd) {
		return false
	}
	sctx, cancel := context.WithTimeout(ctx, signInStoreTimeout)
	sess, err := s.opts.Store.GetSession(sctx, p.sessionID)
	cancel()
	switch {
	case errors.Is(err, hubstore.ErrSessionNotFound):
		return false
	case err != nil:
		if ctx.Err() == nil {
			s.log.Warn("re-checking the session of an open stream failed", "session", p.sessionID, "err", err)
		}
		return true
	}
	return sess.ActiveAt(now)
}
