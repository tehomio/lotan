package throttle

import "time"

// Controller advances the throttle once per rotation.
type Controller struct {
	ledger  *Ledger
	observe func() Observation
	clock   func() time.Time
	notify  func(string)
}

// NewController wires a controller. nil clock/notify are tolerated.
func NewController(ledger *Ledger, observe func() Observation, clock func() time.Time, notify func(string)) *Controller {
	if clock == nil {
		clock = ledger.clock
	}
	if notify == nil {
		notify = func(string) {}
	}
	return &Controller{ledger: ledger, observe: observe, clock: clock, notify: notify}
}

// Advance folds the ledger (no cache), observes, runs the pure Advance and
// appends its records.
func (c *Controller) Advance(max int) (Decision, error) {
	st, err := c.ledger.Load()
	if err != nil {
		return Decision{}, err
	}
	_, dec, recs := Advance(st, c.observe(), max, c.clock())
	if err := c.ledger.Append(recs...); err != nil {
		return Decision{}, err
	}
	for _, line := range dec.Transitions {
		c.notify(line)
	}
	return dec, nil
}

// Ledger returns the controller's ledger.
func (c *Controller) Ledger() *Ledger { return c.ledger }

// State folds the ledger.
func (c *Controller) State() (State, error) { return c.ledger.Load() }
