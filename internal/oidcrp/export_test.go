package oidcrp

import "time"

// WithClock makes the Client read the time from now.
func WithClock(now func() time.Time) Option {
	return func(c *Client) { c.now = now }
}

// MaxExchanges is how many code exchanges a Client runs at once.
const MaxExchanges = maxExchanges

// DiscoveryRetryAfter is how long a failed discovery is remembered.
const DiscoveryRetryAfter = discoveryRetryAfter
