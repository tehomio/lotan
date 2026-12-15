# shellcheck shell=bash
# Rehydrate logic for `.github/workflows/release_rehydrate.yml`: rebuilds an
# already-pruned shachar NIGHTLY release (v<X.Y.Z>-nightly... or shachar/<X.Y.Z>-nightly...)
# from its own ref and republishes it as a prerelease.
# Source this file; do not execute it. The caller runs `set -euo pipefail` first.
#
# ENTRY POINTS (one per workflow job):
#   rehydrate_resolve HELPERS_DIR   rehydrate_resolve (no secrets): validates the
#       variables, checks the ref out detached and verifies the ref's release script.
#   rehydrate_build HELPERS_DIR     rehydrate_build (read-only GitHub token): runs
#       the ref's shachar build recipe and records its commit and version in dist/.
#   rehydrate_publish WS            rehydrate_publish (github_release_token): runs
#       MAIN's publish logic against the workspace dist/.
# HELPERS_DIR holds main's copy of this file (the release-token-less steps read it
# with `git show "$CI_COMMIT_SHA:..."`). WS is the workspace.
#
# TRUST MODEL: the ref's build logic (its release script, go) runs only in the
# release-token-less build step. The token step never runs git, never sources a
# workspace file and never builds: main's publish logic (this file and
# lotan-release.sh, plus mise.toml and mise.lock) is fetched at CI_COMMIT_SHA
# (main's head for a manual run on main) through the GitHub contents API into a
# fresh mktemp dir, and it reads from the workspace only dist/rehydrate-commit,
# dist/rehydrate-version, and the asset files lotan-release.sh stages itself
# (regular files, no symlinks).
#
# DRIFT BYPASS: this is the ONLY caller that passes REHYDRATE_MODE=1
# (lotan-release.sh). A rebuilt nightly may differ byte-for-byte from the
# pruned one; the drifted file is replaced.
#
# IDEMPOTENCY: a rerun on a live release re-checks every published file and
# uploads nothing when the bytes are identical.
#
# REHYDRATE_LINE and REHYDRATE_REF are never brace-wrapped and never
# interpolated anywhere (not even in an error message) before rehydrate_validate,
# the sole sanitizer, has matched them with anchored `grep -Ezq` patterns; none
# is ever passed to eval or used as a sed/grep pattern.
#
# Failure discipline: every rehydrate_* function relies on errexit, so none is
# ever an if/||/&& condition, and rehydrate_fail is never run inside a subshell
# or $(...) (its exit would only leave the subshell). Values a function derives
# are returned in globals, never printed for capture.
#
# Globals set here and read by name: tag version ref_commit dist_value.
# ${...} is ordinary bash in this file; GitHub Actions evaluates only `${{ }}`
# expressions in a workflow, never this file.
# shellcheck disable=SC2154

rehydrate_fail() {
  echo "release_rehydrate: $*" >&2
  exit 1
}

rehydrate_note() {
  echo "release_rehydrate: $*"
}

# rehydrate_matches VALUE ERE: whole-value anchored match (-z: a multi-line
# value cannot pass a per-line anchor). Predicate; the ERE is always a literal.
rehydrate_matches() {
  printf '%s' "$1" | grep -Ezq -- "$2"
}

# ------------------------------- validation -------------------------------

_rehydrate_semver='(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)'
_rehydrate_nightly='-nightly[.][0-9]{14}[.][0-9a-f]{7}'

# The SOLE sanitizer: pure bash + grep, no git or network. Sets tag and version.
# Each part fails closed in turn.
rehydrate_validate() {
  rehydrate_validate_ci
  rehydrate_validate_line
  rehydrate_validate_ref
}

# The run must be a manual pipeline on main with a well-formed commit and repo.
rehydrate_validate_ci() {
  if [ "${CI_PIPELINE_EVENT:-}" != "manual" ]; then
    rehydrate_fail "refusing to rehydrate on a '${CI_PIPELINE_EVENT:-}' event;" \
      "release_rehydrate.yml is manual-only"
  fi
  if [ "${CI_COMMIT_BRANCH:-}" != "main" ]; then
    rehydrate_fail "refusing to rehydrate from branch '${CI_COMMIT_BRANCH:-}'; only main"
  fi
  if ! rehydrate_matches "${CI_COMMIT_SHA:-}" '^[0-9a-f]{40}$'; then
    rehydrate_fail "CI_COMMIT_SHA is not a 40-hex commit id"
  fi
  if ! rehydrate_matches "${CI_REPO:-}" '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$'; then
    rehydrate_fail "CI_REPO is not owner/name"
  fi
}

# Validates REHYDRATE_LINE (shachar only), matched before any use.
rehydrate_validate_line() {
  if ! rehydrate_matches "${REHYDRATE_LINE:-}" '^shachar$'; then
    rehydrate_fail "REHYDRATE_LINE must be shachar"
  fi
}

# Sets tag and version from REHYDRATE_REF: a stable tag is refused, and anything
# else must be a nightly tag of either line (v<X.Y.Z>-nightly... or shachar/<X.Y.Z>-nightly...).
rehydrate_validate_ref() {
  ref="${REHYDRATE_REF:-}"
  tag=""
  version=""
  if rehydrate_matches "$ref" '^(shachar/|v)[0-9]+[.][0-9]+[.][0-9]+$'; then
    rehydrate_fail "stable tags are never rehydrated; REHYDRATE_REF must be a nightly tag"
  fi
  nightly_ere="^(shachar/|v)[0-9]+[.][0-9]+[.][0-9]+$_rehydrate_nightly\$"
  if ! rehydrate_matches "$ref" "$nightly_ere"; then
    rehydrate_fail "REHYDRATE_REF is not a nightly tag" \
      "(v<X.Y.Z>-nightly.<14 digits>.<sha7> or shachar/<X.Y.Z>-nightly.<14 digits>.<sha7>)"
  fi
  tag=$ref
  case "$ref" in
    shachar/*) version=${ref#shachar/} ;;
    *) version=${ref#v} ;;
  esac
}

# ------------------------ release-token-less steps ------------------------

# Resolve only commits in the dispatch SHA's main history, before checkout.
rehydrate_local_commit() {
  ref_commit=$(git rev-parse --verify --quiet "refs/tags/$tag^{commit}") || ref_commit=""
  if [ -z "$ref_commit" ]; then
    rehydrate_fail "tag $tag not found (is the clone missing tags?)"
  fi
  if ! rehydrate_matches "$ref_commit" '^[0-9a-f]{40}$'; then
    rehydrate_fail "$REHYDRATE_REF resolved to something other than one commit id"
  fi
  if ! git merge-base --is-ancestor "$ref_commit" "$CI_COMMIT_SHA"; then
    rehydrate_fail "commit $ref_commit is not an ancestor of main (CI_COMMIT_SHA);" \
      "refusing before checkout"
  fi
}

# The checked-out ref must carry lotan-release.sh and its build entry function.
rehydrate_check_ref_tree() {
  script=lotan-release.sh
  entry='shachar_release_build() {'
  if [ ! -f ".config/mise/scripts/$script" ] || [ -L ".config/mise/scripts/$script" ] ||
    ! grep -Fq -- "$entry" ".config/mise/scripts/$script"; then
    rehydrate_fail "the ref predates $script; it cannot be rehydrated by this pipeline"
  fi
}

rehydrate_resolve() {
  if [ "$#" -ne 1 ]; then
    rehydrate_fail "usage: rehydrate_resolve HELPERS_DIR"
  fi
  rehydrate_validate
  rehydrate_local_commit
  git checkout --quiet --detach "$ref_commit"
  rehydrate_check_ref_tree
  rehydrate_note "resolved $REHYDRATE_LINE $REHYDRATE_REF -> version $version at $ref_commit"
}

rehydrate_build() {
  if [ "$#" -ne 1 ]; then
    rehydrate_fail "usage: rehydrate_build HELPERS_DIR"
  fi
  unset BUILDKIT_CA_CERT BUILDKIT_CLIENT_CERT BUILDKIT_CLIENT_KEY REGISTRY_PUSH_USER REGISTRY_PUSH_PASSWORD
  ws=$PWD
  rehydrate_validate
  rehydrate_local_commit
  head=$(git rev-parse HEAD)
  if [ "$head" != "$ref_commit" ]; then
    rehydrate_fail "the workspace is not at the resolved ref; rehydrate_resolve must run first"
  fi
  rehydrate_check_ref_tree
  mise install go node buf
  # shellcheck source=/dev/null
  . .config/mise/scripts/lotan-release.sh
  CI_COMMIT_REF="refs/tags/$tag" shachar_release_build
  mkdir -p "$ws/dist"
  printf '%s\n' "$ref_commit" >"$ws/dist/rehydrate-commit"
  printf '%s\n' "$version" >"$ws/dist/rehydrate-version"
  rehydrate_note "built $REHYDRATE_LINE $version at $ref_commit"
}

# ------------------------------- token step -------------------------------

# rehydrate_api_tag_object API_PATH: sets $obj to "<type> <sha>".
rehydrate_api_tag_object() {
  if ! obj=$(gh api "repos/$CI_REPO/$1" --jq '.object.type + " " + .object.sha'); then
    rehydrate_fail "could not resolve $1 through the API; refusing to publish"
  fi
}

# rehydrate_api_status BASE HEAD: sets $status to the compare status.
rehydrate_api_status() {
  if ! status=$(gh api "repos/$CI_REPO/compare/$1...$2" --jq .status); then
    rehydrate_fail "could not compare $1...$2 through the API; refusing to publish"
  fi
}

# Sets ref_commit through the API (the token step runs no git).
rehydrate_api_commit() {
  rehydrate_api_commit_nightly
  rehydrate_api_status "$CI_COMMIT_SHA" main
  case "$status" in
    ahead | identical) ;;
    *) rehydrate_fail "CI_COMMIT_SHA $CI_COMMIT_SHA is not on main (compare status '$status');" \
      "refusing to publish" ;;
  esac
}

# Sets ref_commit by peeling refs/tags/$tag (at most 5 annotated tags deep).
rehydrate_api_commit_nightly() {
  rehydrate_api_tag_object "git/ref/tags/$tag"
  depth=0
  while [ "${obj%% *}" = "tag" ]; do
    depth=$((depth + 1))
    if [ "$depth" -gt 5 ]; then
      rehydrate_fail "refs/tags/$tag nests more than 5 annotated tags; refusing to publish"
    fi
    rehydrate_api_tag_object "git/tags/${obj#* }"
  done
  if [ "${obj%% *}" != "commit" ] || ! rehydrate_matches "${obj#* }" '^[0-9a-f]{40}$'; then
    rehydrate_fail "refs/tags/$tag does not peel to a commit; refusing to publish"
  fi
  ref_commit=${obj#* }
}

# rehydrate_read_dist_value WS NAME ERE: sets $dist_value to the single line of
# the regular, non-symlink file WS/dist/NAME, which must match ERE exactly.
rehydrate_read_dist_value() {
  f="$1/dist/$2"
  if [ ! -f "$f" ] || [ -L "$f" ]; then
    rehydrate_fail "dist/$2 is missing or not a regular file; refusing to publish"
  fi
  dist_value=$(cat -- "$f")
  if ! rehydrate_matches "$dist_value" "$3" ||
    ! printf '%s\n' "$dist_value" | cmp -s - "$f"; then
    rehydrate_fail "dist/$2 does not hold one well-formed value; refusing to publish"
  fi
}

rehydrate_publish() {
  if [ "$#" -ne 1 ]; then
    rehydrate_fail "usage: rehydrate_publish WS"
  fi
  rehydrate_validate
  rehydrate_api_commit
  rehydrate_check_dist "$1"
  rehydrate_publish_shachar "$1"
}

# rehydrate_check_dist WS: the build step's handoff must name ref_commit and the
# expected version.
rehydrate_check_dist() {
  rehydrate_read_dist_value "$1" rehydrate-commit '^[0-9a-f]{40}$'
  if [ "$dist_value" != "$ref_commit" ]; then
    rehydrate_fail "the build step built $dist_value but $REHYDRATE_REF names $ref_commit;" \
      "refusing to publish"
  fi
  rehydrate_read_dist_value "$1" rehydrate-version \
    "^$_rehydrate_semver(-[0-9A-Za-z.]+)?\$"
  if [ "$dist_value" != "$version" ]; then
    rehydrate_fail "the build step built version $dist_value, not $version; refusing to publish"
  fi
}

# rehydrate_publish_shachar WS
rehydrate_publish_shachar() {
  # shellcheck source=/dev/null
  . ./lotan-release.sh
  # shellcheck disable=SC2034  # read by shachar_release_publish
  platforms="linux-amd64 darwin-arm64"
  REHYDRATE_MODE=1 REHYDRATE_COMMIT="$ref_commit" shachar_release_publish "$1/dist"
}
