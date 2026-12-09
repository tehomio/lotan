#!/usr/bin/env bash
# Builds the dashboard bundle into ../dist (internal/hubui's //go:generate).
# npm ci runs only when node_modules is missing or older than the lockfile.
set -euo pipefail
cd "$(dirname "$0")"
if [ ! -f node_modules/.package-lock.json ] || [ package-lock.json -nt node_modules/.package-lock.json ]; then
  npm ci --ignore-scripts --no-audit --no-fund
fi
npm run --silent build
