#!/usr/bin/env bash
# The `rc_tag` job step of `.github/workflows/rc_qualify.yml`: cuts the release-candidate prerelease
# tag `v<next>-rc.<N>.<sha7>` at the current tip of main. Mirrors lotan-nightly-tag.sh.
# Run it from the repository root as `bash .config/mise/scripts/lotan-rc-tag.sh`. The workflow step
# supplies the env it reads; the logic lives here, not inline, so the workflow stays small and
# the linter can see it.
#
# Environment:
#   CI_REPO           owner/name of the repository (required).
#   GH_TOKEN          token for `gh api` and the tag push (required, never echoed or put on argv).
#   RC_HEAD_SHA       40-hex commit to tag (default: GITHUB_SHA). The checkout HEAD must equal it.
#   RC_REF            the ref the workflow runs on (default: GITHUB_REF); must be refs/heads/main.
#   RC_NEXT_VERSION   optional X.Y.Z the RC builds toward (a release plan's target_version). Default:
#                     the highest stable v tag with its patch bumped; with no stable tag, 0.0.1.
#                     Must be strictly newer than the highest stable tag.
#   RC_REMOTE_URL     optional push URL (default https://github.com/$CI_REPO.git); tests only.
#   GITHUB_OUTPUT     file receiving tag=, head_sha=, skipped= and reason= (default: stdout).
#
# Tag shape: v<X.Y.Z>-rc.<N>.<sha7>. N is monotonic per <X.Y.Z> (1 + the highest N already tagged
# for that version), so each RC of a version sorts after the last. Re-running on a commit that already
# has an RC tag for the same <X.Y.Z> reuses that tag and pushes nothing.
#
# Skips cleanly (exit 0, skipped=true, no tag) when the commit is not main's current tip (a later push
# supersedes it) or when RELEASE_HOLD is present in the commit. Everything else that is unexpected
# fails the step (exit 1): this script never guesses "no hold" or "still the tip".
set -euo pipefail
fail() { echo "rc_tag: $1" >&2; exit 1; }

out="${GITHUB_OUTPUT:-/dev/stdout}"

emit_skip() {
  echo "rc_tag: $1; not tagging"
  {
    echo "tag="
    echo "head_sha=$sha"
    echo "skipped=true"
    echo "reason=$2"
  } >> "$out"
  exit 0
}

# push_tag NAME: creates refs/tags/NAME at $sha. The job token reaches git only through this one
# command's environment (never argv, never a file), the way actions/checkout authenticates.
push_tag() {
  local auth
  auth=$(printf 'x-access-token:%s' "$GH_TOKEN" | base64 | tr -d '\n')
  GIT_TERMINAL_PROMPT=0 GIT_CONFIG_COUNT=1 \
    GIT_CONFIG_KEY_0="http.https://github.com/.extraheader" \
    GIT_CONFIG_VALUE_0="AUTHORIZATION: basic $auth" \
    git push --quiet "${RC_REMOTE_URL:-https://github.com/$CI_REPO.git}" "$sha:refs/tags/$1"
}

: "${CI_REPO:?CI_REPO is required}"
: "${GH_TOKEN:?GH_TOKEN is required}"
ref=${RC_REF:-${GITHUB_REF:-}}
[ "$ref" = "refs/heads/main" ] || fail "refusing to tag ref '$ref'; release candidates are cut from refs/heads/main only"
printf '%s' "$CI_REPO" | grep -Ezq '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$' || fail "CI_REPO '$CI_REPO' is not owner/name shaped"

sha=${RC_HEAD_SHA:-${GITHUB_SHA:-}}
printf '%s' "$sha" | grep -Ezq '^[0-9a-f]{40}$' || fail "head sha '$sha' is not a 40-hex sha"
head=$(git rev-parse HEAD)
[ "$head" = "$sha" ] || fail "checkout HEAD $head is not the requested head $sha"
sha7=$(printf '%.7s' "$sha")

tip=$(gh api "repos/$CI_REPO/commits/main" --jq .sha)
printf '%s' "$tip" | grep -Ezq '^[0-9a-f]{40}$' || fail "main tip '$tip' is not a 40-hex sha"
if [ "$tip" != "$sha" ]; then
  emit_skip "$sha is not main's current head ($tip)" "not-main-tip"
fi

# Release hold: read from the commit being tagged, not the working tree. ls-tree prints the path
# when the commit holds it and nothing when it does not; any other outcome fails rather than
# guessing "no hold".
held=$(git ls-tree --name-only "$sha" -- RELEASE_HOLD) || fail "git ls-tree $sha failed; cannot tell whether a release hold is in effect"
case "$held" in
  "") ;;
  RELEASE_HOLD) emit_skip "release hold in effect at $sha (RELEASE_HOLD names the reason and the change that lifts it)" "release-hold" ;;
  *) fail "git ls-tree $sha printed an unexpected answer for RELEASE_HOLD" ;;
esac

# Release tags are v<X.Y.Z> (stable), v<X.Y.Z>-nightly.<stamp>.<sha7> and v<X.Y.Z>-rc.<N>.<sha7>.
refs=$(gh api --paginate "repos/$CI_REPO/git/matching-refs/tags/" --jq '.[] | .ref + " " + .object.sha')

# The highest stable v<X.Y.Z> tag.
stable=$(printf '%s\n' "$refs" | awk 'NF == 2 && $1 ~ "^refs/tags/v[0-9]+[.][0-9]+[.][0-9]+$" { sub("^refs/tags/v", "", $1); print $1 }' | sort -V | tail -n 1)
if [ -z "$stable" ]; then stable=0.0.0; fi

if [ -n "${RC_NEXT_VERSION:-}" ]; then
  next=$RC_NEXT_VERSION
  printf '%s' "$next" | grep -Ezq '^(0|[1-9][0-9]*)[.](0|[1-9][0-9]*)[.](0|[1-9][0-9]*)$' || fail "RC_NEXT_VERSION '$next' is not X.Y.Z without leading zeros"
  newest=$(printf '%s\n%s\n' "$stable" "$next" | sort -V | tail -n 1)
  { [ "$next" != "$stable" ] && [ "$newest" = "$next" ]; } || fail "RC_NEXT_VERSION $next is not newer than the highest stable tag v$stable"
else
  IFS=. read -r major minor patch <<<"$stable"
  next="$((10#$major)).$((10#$minor)).$((10#$patch + 1))"
fi

# One scan over the existing RC tags of <next>: reuse this commit's tag, and find the highest N.
rc_re="^refs/tags/v${next//./[.]}-rc[.][0-9]+[.][0-9a-f]{7}$"
maxn=0
existing=
while read -r tagref objsha; do
  [ -n "$tagref" ] || continue
  grep -Eq "$rc_re" <<< "$tagref" || continue
  printf '%s' "$objsha" | grep -Ezq '^[0-9a-f]{40}$' || continue
  n=${tagref#refs/tags/v"$next"-rc.}
  n=${n%%.*}
  if [ "$objsha" = "$sha" ]; then existing=${tagref#refs/tags/}; fi
  if [ "$((10#$n))" -gt "$maxn" ]; then maxn=$((10#$n)); fi
done <<<"$refs"

if [ -n "$existing" ]; then
  echo "rc_tag: $sha is already tagged as $existing; reusing it"
  {
    echo "tag=$existing"
    echo "head_sha=$sha"
    echo "skipped=false"
    echo "reason=existing"
  } >> "$out"
  exit 0
fi

tag="v$next-rc.$((maxn + 1)).$sha7"
printf '%s' "$tag" | grep -Ezq '^v[0-9]+[.][0-9]+[.][0-9]+-rc[.][0-9]+[.][0-9a-f]{7}$' || fail "tag '$tag' is not RC-shaped"

push_tag "$tag"
{
  echo "tag=$tag"
  echo "head_sha=$sha"
  echo "skipped=false"
  echo "reason=tagged"
} >> "$out"
echo "rc_tag: tagged $tag at $sha; release.yml is called with it to publish it as a prerelease"
