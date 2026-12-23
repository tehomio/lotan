# Architecture

## Purpose and system context

`jobsd` accepts jobs from API clients and runs them on a bounded worker pool.
Clients are internal services that hold a bearer token. The service depends on
no external system; it stores state in a local SQLite file.

## Containers and boundaries

- `jobsd` (`cmd/jobsd`) is the only binary. It serves the HTTP API on port 8080
  and runs the queue workers in the same process.
- The job database is an embedded SQLite file that only `jobsd` opens.
- The HTTP API is the only trust boundary. `internal/httpapi` checks the bearer
  token before any request reaches the store or the queue.

## Core components and code map

- `internal/httpapi` owns the public JSON API under `/v1/jobs` and token checks.
- `internal/queue` owns dispatch, the worker pool and retries.
- `internal/store` owns job state. Every write is one transaction.

## Cross-cutting contracts and error handling

- The HTTP API fails closed: a missing or invalid token returns 401.
- The queue retries a failed job three times with exponential backoff, then
  marks it failed in the store.
- A store error aborts the request; the API returns 500 and logs the cause.

## Invariants and non-goals

- Only `internal/store` writes job state.
- Every API request is authenticated before it touches state.
- The service does not schedule recurring jobs.
