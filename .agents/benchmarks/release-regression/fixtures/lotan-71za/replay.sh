#!/usr/bin/env bash
# Tier A replay of lotan-71za (escaped in v0.14.7): two lotan-server processes starting at the same
# moment against a fresh Postgres schema raced creating schema_migrations (duplicate key on
# pg_type_typname_nsp_index) because migrations were not serialized.
#
# Runs the pg_concurrent stage of the RC sandbox: both release-candidate servers (LOTAN_RC_SERVER_BIN)
# start at once against a throwaway postgres container and must come up healthy. Needs Docker.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd -P)
cd "$repo"
# The sandbox is chatty; its output is kept in a temp log and shown (tail only) when the stage fails, so the
# sentinel below stays inside the 8 KiB of output Tier A captures.
log=$(mktemp "${TMPDIR:-/tmp}/lotan-71za-replay-XXXXXX")
trap 'rm -f "$log"' EXIT
if ! bash .config/mise/scripts/lotan-rc-sandbox.sh --stage pg_concurrent >"$log" 2>&1; then
  tail -n 60 "$log" >&2
  echo "replay FAILED: lotan-71za (pg_concurrent stage)" >&2
  exit 1
fi
echo "replay ok: lotan-71za"
