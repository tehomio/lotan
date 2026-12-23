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
bash .config/mise/scripts/lotan-rc-sandbox.sh --stage pg_concurrent
echo "replay ok: lotan-71za"
