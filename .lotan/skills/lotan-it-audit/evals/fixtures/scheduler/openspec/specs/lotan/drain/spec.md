# Drain

### Requirement: Resume picks the highest-priority parked bead

When a drain resumes, the scheduler SHALL pick the parked bead with the
highest priority, breaking ties by the oldest park time.

#### Scenario: Resume after a pause

- **WHEN** two beads are parked and the drain resumes
- **THEN** the higher-priority bead runs first
