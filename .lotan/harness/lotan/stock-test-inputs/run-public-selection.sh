#!/usr/bin/env bash
# Isolated, integrity-locked public stock selection proof. Scratch is run-owned and removed on exit.
# The stock run always loads loopback-guard.mjs, which refuses and fails the run on any
# non-loopback socket, DNS, UDP, child-process or worker attempt. Where unprivileged user
# namespaces are permitted it also runs in a fresh network namespace; hosts that restrict
# them (e.g. AppArmor on hosted ubuntu-24.04) keep the in-process loopback-only guard.
set -euo pipefail
umask 077
here=$(CDPATH='' cd -- "$(dirname -- "$0")" && pwd)
repo=$(git -C "$here" rev-parse --show-toplevel)
scratch=$(mktemp -d "${TMPDIR:-/tmp}/lotan-stock-selection.XXXXXXXX")
cleanup() { rm -rf -- "$scratch"; }
trap cleanup EXIT
mkdir "$scratch/install-home" "$scratch/cache" "$scratch/home" "$scratch/home/agent"
cp "$here/package.json" "$here/package-lock.json" "$scratch/"
cp "$here/public-selection.mjs" "$here/loopback-guard.mjs" "$scratch/"
# The bundle is generated, not committed: `mise run harness-telemetry:bundle` writes it before this script runs.
cp "$repo/.lotan/harness/pi/extensions/lotan/index.js" "$scratch/lotan.js"
cp "$repo/internal/usage/testdata/snapshot-v1.json" "$scratch/snapshot.json"
: > "$scratch/userconfig"
: > "$scratch/globalconfig"
# npm must use only lockfile integrity and the public registry, never host config or cache.
if ! env -i PATH="$PATH" HOME="$scratch/install-home" \
  npm_config_userconfig="$scratch/userconfig" npm_config_globalconfig="$scratch/globalconfig" \
  npm_config_cache="$scratch/cache" npm_config_registry=https://registry.npmjs.org \
  npm ci --prefix "$scratch" --ignore-scripts --no-audit --no-fund; then
  echo 'stock-public-selection prerequisite: isolated locked npm install failed' >&2
  exit 1
fi
isolate=()
parent_netns=''
if unshare_error=$(unshare -Urn true 2>&1); then
  isolate=(unshare -Urn)
  parent_netns=$(readlink /proc/self/ns/net)
  echo 'stock-public-selection isolation: network namespace plus loopback-only guard'
else
  echo "stock-public-selection isolation: loopback-only guard (network namespace unavailable: ${unshare_error:-unshare failed})"
fi
node_bin=$(command -v node)
if ! "${isolate[@]}" env -i HOME="$scratch/home" \
  PI_CODING_AGENT_DIR="$scratch/home/agent" LOTAN_STOCK_ROOT="$scratch" \
  ${parent_netns:+LOTAN_PARENT_NETNS="$parent_netns"} LOTAN_BUNDLE="$scratch/lotan.js" \
  LOTAN_VECTOR="$scratch/snapshot.json" "$node_bin" --import "$scratch/loopback-guard.mjs" "$scratch/public-selection.mjs"; then
  echo 'stock-public-selection prerequisite or assertion failed (loopback-only isolation required)' >&2
  exit 1
fi
