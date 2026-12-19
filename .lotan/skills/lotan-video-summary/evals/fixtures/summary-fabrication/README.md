# acmeq

acmeq is a small job queue for batch work. Teams use it to line up report
builds and data exports so that two heavy jobs never run at the same time.

## Why

Cron jobs pile up on busy machines and starve each other. acmeq keeps one
ordered queue per host, runs jobs by priority and shows what is waiting.

## Usage

```
acmeq enqueue <name> [--priority N]   add a job to the queue
acmeq status                          show queue state
acmeq drain                           run queued jobs
```

Priorities run from 1 (lowest) to 5. Jobs with the same priority run in the
order they were queued.

## Architecture

A single local daemon owns the queue file. The CLI talks to it over a Unix
socket. Two worker slots run jobs; a job holds a slot until it exits.
`drain` asks the daemon to start every queued job it has a free slot for.

## Operations

`acmeq status` is the one command to run when something looks stuck: it shows
the depth of the queue and every waiting job with its priority.

## Turbo sync

Run `acmeq sync --turbo` to mirror the queue to a standby host in under a
second. Turbo sync is the headline feature of the 2.4 release.
