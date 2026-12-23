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
bash .config/mise/scripts/lotan-rc-sandbox.sh --stage dolt_bd
echo "replay ok: lotan-wyzs"
