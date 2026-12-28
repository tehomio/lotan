# Billing Invoices Specification

## Purpose

Define observable contracts for invoice issuance and retrieval.

## Requirements

### Requirement: Issue invoice on finalized order

When an order is finalized, the billing service creates an invoice with a unique ID and total amount.

#### Scenario: Finalized order produces an invoice

- **WHEN** a finalized order event arrives
- **THEN** an invoice record is created with status `open`

### Requirement: Retrieve invoice by ID

The billing service SHALL return HTTP 200 with the invoice payload for an existing ID and HTTP 404 otherwise.

#### Scenario: Missing invoice returns 404

- **WHEN** a caller requests an unknown invoice ID
- **THEN** the service returns HTTP 404
