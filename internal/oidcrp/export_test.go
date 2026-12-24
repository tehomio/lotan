package oidcrp

import "time"

// WithClock makes the Client read the time from now.
func WithClock(now func() time.Time) Option {
	return func(c *Client) { c.now = now }
}

// UsedStateLockHeld reports whether the used-state lock is held right now.
func UsedStateLockHeld(c *Client) bool {
	if c.usedMu.TryLock() {
		c.usedMu.Unlock()
		return false
	}
	return true
}
