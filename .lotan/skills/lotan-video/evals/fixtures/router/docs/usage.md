# Using acmeq

1. Queue a job: `acmeq enqueue nightly-report --priority 2`.
2. Check the queue: `acmeq status` lists each waiting job.
3. Run the queue: `acmeq drain` starts every job that fits a free worker.

Typical failure: `acmeq enqueue` without a job name exits 2 with
`error: enqueue needs a job name`.
