# Testing

## Integration testing policy

Tier-1 journeys live in `internal/itest/` and register with `itest.Register`
(ID, Boundary, SpecRefs or Invariant). Targets: 25-45 Tier-1 scenarios (warn
at 50, fail at 60), each under 10s (ceiling 15s), the whole tier under 60s.
No `time.Sleep` in scenarios. A flaky scenario may be quarantined with
`itest.Quarantine` behind a bug bead for at most 14 days.
