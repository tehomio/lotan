#!/usr/bin/env bash
# Rebuild-and-compare reproducibility check for the shachar release build: the
# script behind `mise run go:repro`. Run it from the repository root with no
# arguments; it is executed, never sourced.
#
# WHAT IT PROVES: the Lotan harness bundle
# (.shachar/harness/pi/extensions/lotan/index.js), the payload archive
# (internal/payload/payload.tar.gz) and every release binary
# (shachar and shachar-server, linux/amd64 and darwin/arm64, built with the
# release generation, asset names and flags of
# `.config/mise/scripts/shachar-release.sh`) are byte-identical across two
# clean builds of the committed HEAD, each in its own checkout path. The
# version stamp is held fixed (the push stamp 0.0.0-push.<sha7>) for both
# builds, derived through the release helper exactly as a main-push release
# does. The generated hub proto code (internal/hubpb) is covered through the
# shachar-server binary that compiles it in.
#
# WHAT IT DOES NOT PROVE: reproducibility across runners. That is the existing
# release publish digest comparison (a re-run of a tag's release refuses on
# drift); rehydrate mode may replace drifted assets and is not a proof.
#
# TOOLCHAINS: the pinned Go and Node toolchains come from mise.lock and esbuild
# from the adapter package-lock.json (`npm ci`), exactly as in the release.
#
# SLOW BY DESIGN: two clean builds with a fresh Go build cache each.
#
# ISOLATION: nothing is built in the caller's checkout and the caller's local
# edits are never used. Each pass builds in its own disposable detached
# worktree of HEAD under one mktemp work dir; an EXIT trap removes both
# worktrees (only those the script created) and the work dir. It never runs the
# linux self-check, sealing or any publish function, and uses no token.
# shellcheck disable=SC2034,SC2154 # CI_* are read, and $version is set, by the sourced release helper
set -euo pipefail

usage() {
  echo "usage: shachar-repro-check.sh   (no arguments; run from the repository root)" >&2
}

if [ "$#" -ne 0 ]; then
  echo "shachar-repro-check: unexpected argument '$1'" >&2
  usage
  exit 2
fi

release_lib=.config/mise/scripts/shachar-release.sh
if [ ! -f "$release_lib" ]; then
  echo "shachar-repro-check: $release_lib not found in $PWD; not the repository root" >&2
  usage
  exit 1
fi
# shellcheck source=/dev/null
. "$release_lib"

bundle_rel=.shachar/harness/pi/extensions/lotan/index.js
archive_rel=internal/payload/payload.tar.gz

# The caller's repository; every git call below targets it explicitly.
repo=$PWD
if ! head_sha=$(git -C "$repo" rev-parse HEAD); then
  echo "shachar-repro-check: $repo is not a git checkout with a commit" >&2
  exit 1
fi

# Version exactly as a main-push release derives it (fails, via the helper's
# own message, if it is not semver-shaped). Sets $version.
CI_PIPELINE_EVENT=push
CI_COMMIT_SHA=$head_sha
shachar_release_derive_version

linux_name="shachar-$version-linux-amd64"
darwin_name="shachar-$version-darwin-arm64"
server_linux_name="shachar-server-$version-linux-amd64"
server_darwin_name="shachar-server-$version-darwin-arm64"

work=$(mktemp -d)

cleanup() {
  # Only this script's own temporary checkouts; never the caller's worktree.
  for p in 1 2; do
    if [ -e "$work/tree$p" ]; then
      git -C "$repo" worktree remove --force "$work/tree$p" >/dev/null 2>&1 || true
    fi
  done
  rm -rf "$work"
  git -C "$repo" worktree prune >/dev/null 2>&1 || true
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# keep_artifact SRC DEST WHAT: move one build output out of the checkout, with
# a clear message when the build step left it missing.
keep_artifact() {
  if [ ! -f "$1" ]; then
    echo "shachar-repro-check: $3 was not produced by the build ($1 is missing)" >&2
    exit 1
  fi
  mv "$1" "$2"
}

# build_pass P: one clean build of HEAD in <work>/tree<P>; the six artifacts
# end up in <work>/pass<P>/ as B (bundle), A (archive), L and D (shachar
# linux and darwin), SL and SD (shachar-server linux and darwin).
build_pass() {
  pass=$1
  tree="$work/tree$pass"
  out="$work/pass$pass"
  mkdir -p "$out" "$work/gocache$pass"
  git -C "$repo" worktree add --quiet --detach "$tree" HEAD
  (
    cd "$tree"
    # B may still be tracked at HEAD; delete both so the build must make them.
    rm -f "$bundle_rel" "$archive_rel"
    mkdir -p dist
    export GOCACHE="$work/gocache$pass"
    shachar_release_generate
    shachar_release_go_build linux amd64 "$linux_name" ./cmd/shachar
    shachar_release_go_build darwin arm64 "$darwin_name" ./cmd/shachar
    shachar_release_go_build linux amd64 "$server_linux_name" ./cmd/shachar-server
    shachar_release_go_build darwin arm64 "$server_darwin_name" ./cmd/shachar-server
    keep_artifact "$bundle_rel" "$out/B" "the harness bundle"
    keep_artifact "$archive_rel" "$out/A" "the payload archive"
    keep_artifact "dist/$linux_name" "$out/L" "the linux/amd64 binary"
    keep_artifact "dist/$darwin_name" "$out/D" "the darwin/arm64 binary"
    keep_artifact "dist/$server_linux_name" "$out/SL" "the shachar-server linux/amd64 binary"
    keep_artifact "dist/$server_darwin_name" "$out/SD" "the shachar-server darwin/arm64 binary"
  )
}

build_pass 1
build_pass 2

status=0
for entry in "B:$bundle_rel" "A:$archive_rel" "L:dist/$linux_name" "D:dist/$darwin_name" \
  "SL:dist/$server_linux_name" "SD:dist/$server_darwin_name"; do
  key=${entry%%:*}
  path=${entry#*:}
  digest=$(sha256sum "$work/pass1/$key" | cut -d' ' -f1)
  printf '%s  %s\n' "$digest" "$path"
  if ! cmp -s "$work/pass1/$key" "$work/pass2/$key"; then
    echo "shachar-repro-check: $path differs between two builds" >&2
    status=1
  fi
done

if [ "$status" -ne 0 ]; then
  exit 1
fi
echo "shachar-repro-check: ok, bundle, archive and all four binaries are byte-identical across two builds of ${head_sha:0:7}"
