# Proposal: Drain Status Timeout & JSON Flags

## In scope
- Add `--json` output flag to `lotan drain status`.
- Add `--timeout <duration>` flag to `lotan drain status` and reject non-positive values with exit code 2.
