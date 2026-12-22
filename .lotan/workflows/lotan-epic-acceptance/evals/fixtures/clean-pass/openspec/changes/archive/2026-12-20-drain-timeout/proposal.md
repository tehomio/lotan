# Proposal: Drain Status Timeout Flag

## In scope
- Add `--timeout <duration>` to `lotan drain status`.
- Reject non-positive `--timeout` values with exit code 2.
