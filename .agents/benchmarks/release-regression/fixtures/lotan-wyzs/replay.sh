#!/usr/bin/env bash
# Tier A replay of lotan-wyzs (escaped in v0.14.7): releasing a hub lease left assignee=lotan-hub on the
# bead, so the worker's claim on the re-dispatch was refused.
#
# Runs the dolt_bd stage of the RC sandbox: the release-candidate lotan-server and a worker loop over a
# real Dolt SQL server and the pinned bd lease a bead, the hub releases the lease, and the bead must be
# leased again and finish with no stale assignee. Uses the checksum-verified Dolt and bd the sandbox put
# on PATH, or installs them the same way.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd -P)
cd "$repo"
# The sandbox is chatty; its output is kept in a temp log and shown (tail only) when the stage fails, so the
# sentinel below stays inside the 8 KiB of output Tier A captures.
log=$(mktemp "${TMPDIR:-/tmp}/lotan-wyzs-replay-XXXXXX")
trap 'rm -f "$log"' EXIT
if ! bash .config/mise/scripts/lotan-rc-sandbox.sh --stage dolt_bd >"$log" 2>&1; then
  tail -n 60 "$log" >&2
  echo "replay FAILED: lotan-wyzs (dolt_bd stage)" >&2
  exit 1
fi
echo "replay ok: lotan-wyzs"
