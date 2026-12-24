package oidcrp

import "time"

// WithClock makes the Client read the time from now.
func WithClock(now func() time.Time) Option {
	return func(c *Client) { c.now = now }
}
