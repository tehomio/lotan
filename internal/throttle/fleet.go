package throttle

import (
	"context"
	"time"

	"github.com/tehomio/lotan/internal/audit"
	"github.com/tehomio/lotan/internal/telemetry"
)

// FleetProvider is one provider's wiring into the FleetController.
type FleetProvider struct {
	// Key is the provider's auth key.
	Key string
	// Weight is the provider's claim on the width (Shares reads < 1 as 1).
	Weight int
	// Observe reads the provider's pooled usage.
	Observe func() PooledObservation
	// Discovered reports whether the provider has a login on this machine. It
	// is never called for the first (base) provider, which is always
	// discovered, and may be nil there.
	Discovered func() bool
}

type lastScaleAudit struct {
	recorded bool
	cap      int
	level    Level
	halted   bool
}

// FleetController advances one pooled level per provider and splits the width
// into per-provider caps.
type FleetController struct {
	ledger    *Ledger
	providers []FleetProvider
	clock     func() time.Time
	notify    func(string)
	lastAudit lastScaleAudit
}

// NewFleetController wires a fleet controller; providers are in auth_keys
// order and providers[0] is the primary. nil clock/notify are tolerated.
func NewFleetController(ledger *Ledger, providers []FleetProvider, clock func() time.Time, notify func(string)) *FleetController {
	if clock == nil {
		clock = ledger.clock
	}
	if notify == nil {
		notify = func(string) {}
	}
	return &FleetController{ledger: ledger, providers: providers, clock: clock, notify: notify}
}

// Advance advances every discovered provider's level, splits the width over
// discovered, non-halted providers, and redistributes withheld slots among
// full-speed providers. The decision keeps each provider's baseline share.
func (c *FleetController) Advance(width int) (Decision, error) {
	now := c.clock()
	primary := ""
	if len(c.providers) > 0 {
		primary = c.providers[0].Key
	}
	type step struct {
		discovered bool
		scoped     *Ledger
		st         State
		obs        PooledObservation
		dec        Decision
	}
	steps := make([]step, len(c.providers))
	for i, p := range c.providers {
		if i > 0 && (p.Discovered == nil || !p.Discovered()) {
			continue
		}
		scoped := c.ledger.For(p.Key, primary)
		st, err := scoped.Load()
		if err != nil {
			return Decision{}, err
		}
		obs := p.Observe()
		_, dec, _ := AdvancePooled(st, obs, width, now)
		steps[i] = step{discovered: true, scoped: scoped, st: st, obs: obs, dec: dec}
	}

	weights := make([]ProviderWeight, len(c.providers))
	for i, p := range c.providers {
		weights[i] = ProviderWeight{Key: p.Key, Weight: p.Weight,
			Eligible: steps[i].discovered && !steps[i].dec.Halted}
	}
	shares := Shares(width, weights)

	var lines []string
	for i, p := range c.providers {
		s := &steps[i]
		if !s.discovered {
			continue
		}
		next, dec, recs := AdvancePooled(s.st, s.obs, shares[i], now)
		if err := s.scoped.Append(recs...); err != nil {
			return Decision{}, err
		}
		for _, line := range dec.Transitions {
			l := p.Key + ": " + line
			lines = append(lines, l)
			c.notify(l)
		}
		s.st, s.dec = next, dec
	}

	fleet := Decision{Transitions: lines, Halted: true}
	best := -1
	for i, p := range c.providers {
		s := steps[i]
		if !s.discovered {
			fleet.Providers = append(fleet.Providers, ProviderDecision{Provider: p.Key, Level: LevelFull})
			continue
		}
		pd := ProviderDecision{Provider: p.Key, Discovered: true, Level: s.dec.Level, Pct: s.dec.Pct,
			Halted: s.dec.Halted, Detected: s.dec.Detected, ResetAt: s.dec.ResetAt, Share: shares[i],
			ForceCap: forceCapOf(s.st, shares[i]), Hardening: s.st.Hardening}
		if !pd.Halted {
			pd.Cap = Cap(pd.Level, pd.Share)
		}
		fleet.Providers = append(fleet.Providers, pd)
		fleet.Cap += pd.Cap
		fleet.Halted = fleet.Halted && pd.Halted
		fleet.Hardening = fleet.Hardening || pd.Hardening
		if best < 0 || pd.Level > fleet.Providers[best].Level {
			best = i
		}
	}
	redistributeWithheldSlots(&fleet, width, weights)
	if best >= 0 {
		b := fleet.Providers[best]
		fleet.Level, fleet.Pct, fleet.ResetAt, fleet.Detected = b.Level, b.Pct, b.ResetAt, b.Detected
	} else {
		fleet.Halted = false
	}
	all, err := c.ledger.Load()
	if err != nil {
		return Decision{}, err
	}
	fleet.Pending = append([]PendingHandoff(nil), all.Pending...)
	fleet.ResumeFirst = append([]string(nil), all.ResumeFirst...)
	c.emitFleetAdvanceTelemetry(width, fleet)
	return fleet, nil
}

func (c *FleetController) emitFleetAdvanceTelemetry(width int, fleet Decision) {
	ctx := context.Background()
	meter := telemetry.Current().Meter()
	for _, pd := range fleet.Providers {
		if !pd.Discovered {
			continue
		}
		telemetry.RecordFleetScale(ctx, meter, telemetry.FleetScaleEvent{
			Provider:    pd.Provider,
			Level:       pd.Level.String(),
			TargetSlots: pd.Cap,
			Halted:      pd.Halted,
		})
	}
	outcome := audit.OutcomeOK
	reason := "provider_headroom"
	if fleet.Halted {
		outcome = audit.OutcomeDenied
		reason = "quota_halted"
	} else if fleet.Level > LevelFull {
		reason = "quota_throttled"
	}
	changed := len(fleet.Transitions) > 0 ||
		!c.lastAudit.recorded ||
		c.lastAudit.cap != fleet.Cap ||
		c.lastAudit.level != fleet.Level ||
		c.lastAudit.halted != fleet.Halted
	if changed {
		c.lastAudit = lastScaleAudit{
			recorded: true,
			cap:      fleet.Cap,
			level:    fleet.Level,
			halted:   fleet.Halted,
		}
		audit.Record(ctx, audit.Event{
			Category: audit.CategoryThrottle,
			Action:   "scale.advance",
			Outcome:  outcome,
			Reason:   reason,
			Fields: map[string]any{
				"width":       width,
				"fleet_cap":   fleet.Cap,
				"level":       fleet.Level.String(),
				"halted":      fleet.Halted,
				"hardening":   fleet.Hardening,
				"transitions": len(fleet.Transitions),
			},
		})
	}
	for _, line := range fleet.Transitions {
		audit.Record(ctx, audit.Event{
			Category: audit.CategoryThrottle,
			Action:   "throttle.transition",
			Outcome:  outcome,
			Reason:   reason,
			Detail:   line,
		})
	}
}

// redistributeWithheldSlots reuses the baseline weights and auth_keys
// remainder rule, narrowing eligibility to full-speed providers. Throttled
// providers keep their baseline soft and force caps.
func redistributeWithheldSlots(fleet *Decision, width int, weights []ProviderWeight) {
	withheld := width - fleet.Cap
	if withheld <= 0 {
		return
	}
	for i, p := range fleet.Providers {
		weights[i].Eligible = weights[i].Eligible && p.Level == LevelFull
	}
	for i, extra := range Shares(withheld, weights) {
		fleet.Providers[i].Cap += extra
		fleet.Cap += extra
	}
}

// Ledger returns the unscoped ledger.
func (c *FleetController) Ledger() *Ledger { return c.ledger }

// State returns the primary provider's scoped state.
func (c *FleetController) State() (State, error) {
	if len(c.providers) == 0 {
		return c.ledger.Load()
	}
	return c.ledger.For(c.providers[0].Key, c.providers[0].Key).Load()
}
