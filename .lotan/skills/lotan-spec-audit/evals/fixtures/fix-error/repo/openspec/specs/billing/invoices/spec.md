# Billing Invoices Specification

## Purpose

Define invoice contracts (migrated from /home/alice/repo/invoices.md).

## Requirements

### Requirement: Issue invoice on finalized order

When an order is finalized, the billing service SHALL create an invoice with a unique ID.

#### Scenario: Finalized order produces an invoice

- **WHEN** a finalized order event arrives
- **THEN** an invoice record is created with status `open`
