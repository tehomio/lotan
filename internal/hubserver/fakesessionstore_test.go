package hubserver

import (
	"context"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

// stalledSessionStore stalls selected session-store methods until ctx ends.
type stalledSessionStore struct {
	hubstore.Store
	stallCreate     bool
	stallLookup     bool
	stallRevokeHash bool
	stallGet        bool
	// getTimedOut, when non-nil, gets a value each time a stalled GetSession
	// returns on its ctx ending. Give it a buffer, the send never blocks.
	getTimedOut chan struct{}
}

func (s *stalledSessionStore) CreateSession(ctx context.Context, in hubstore.NewSession) (hubstore.Session, error) {
	if s.stallCreate {
		<-ctx.Done()
		return hubstore.Session{}, ctx.Err()
	}
	return s.Store.CreateSession(ctx, in)
}

func (s *stalledSessionStore) LookupSessionByHash(ctx context.Context, hash string, now time.Time) (hubstore.Session, error) {
	if s.stallLookup {
		<-ctx.Done()
		return hubstore.Session{}, ctx.Err()
	}
	return s.Store.LookupSessionByHash(ctx, hash, now)
}

func (s *stalledSessionStore) RevokeSessionByHash(ctx context.Context, hash string, now time.Time) error {
	if s.stallRevokeHash {
		<-ctx.Done()
		return ctx.Err()
	}
	return s.Store.RevokeSessionByHash(ctx, hash, now)
}

func (s *stalledSessionStore) GetSession(ctx context.Context, sessionID string) (hubstore.Session, error) {
	if s.stallGet {
		<-ctx.Done()
		select {
		case s.getTimedOut <- struct{}{}:
		default:
		}
		return hubstore.Session{}, ctx.Err()
	}
	return s.Store.GetSession(ctx, sessionID)
}
