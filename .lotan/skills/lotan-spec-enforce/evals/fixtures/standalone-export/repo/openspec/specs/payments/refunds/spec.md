# Payments Refunds Specification

## Purpose

Define refund API contracts.

## Requirements

### Requirement: Refund request accepted

When a caller submits a refund for a settled charge, the service SHALL return HTTP 202.

#### Scenario: Settled charge refunded

- **WHEN** a refund is submitted for a settled charge
- **THEN** the service returns HTTP 202 with a refund ID
