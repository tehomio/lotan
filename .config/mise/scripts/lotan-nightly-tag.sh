#!/usr/bin/env bash
# The step of the `shachar_nightly_tag` job of `.github/workflows/nightly_publish.yml` that cuts the shachar nightly tag.
# Run it from the repository root as `bash .config/mise/scripts/lotan-nightly-tag.sh`. The
# workflow step supplies the env it reads (see the workflow header); the logic lives here, not
# inline, so the workflow stays small and shellcheck lints it.
set -euo pipefail
fail() { echo "shachar_nightly: $1" >&2; exit 1; }

# push_tag NAME: creates refs/tags/NAME at $sha. The job token reaches git only through
# this one command's environment (never argv, never a file), the way actions/checkout
# authenticates.
push_tag() {
  local auth
  auth=$(printf 'x-access-token:%s' "$GH_TOKEN" | base64 | tr -d '\n')
  GIT_TERMINAL_PROMPT=0 GIT_CONFIG_COUNT=1 \
    GIT_CONFIG_KEY_0="http.https://github.com/.extraheader" \
    GIT_CONFIG_VALUE_0="AUTHORIZATION: basic $auth" \
    git push --quiet "https://github.com/$CI_REPO.git" "$sha:refs/tags/$1"
}

case "$CI_PIPELINE_EVENT" in
  cron|deployment) ;;
  *) fail "refusing to tag on a '$CI_PIPELINE_EVENT' event; only cron and deployment cut nightlies" ;;
esac
[ "$CI_COMMIT_BRANCH" = "main" ] || fail "refusing to tag branch '$CI_COMMIT_BRANCH'; nightlies are cut from main only"
printf '%s' "$CI_REPO" | grep -Ezq '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$' || fail "CI_REPO '$CI_REPO' is not owner/name shaped"

sha=$CI_COMMIT_SHA
printf '%s' "$sha" | grep -Ezq '^[0-9a-f]{40}$' || fail "CI_COMMIT_SHA '$sha' is not a 40-hex sha"
head=$(git rev-parse HEAD)
[ "$head" = "$sha" ] || fail "checkout HEAD $head is not CI_COMMIT_SHA $sha"
sha7=$(printf '%.7s' "$sha")

stamp=$(TZ=UTC0 git show -s --format=%cd --date=format-local:%Y%m%d%H%M%S "$sha")
printf '%s' "$stamp" | grep -Ezq '^[0-9]{14}$' || fail "commit timestamp '$stamp' is not 14 digits"

tip=$(gh api "repos/$CI_REPO/commits/main" --jq .sha)
printf '%s' "$tip" | grep -Ezq '^[0-9a-f]{40}$' || fail "main tip '$tip' is not a 40-hex sha"
if [ "$tip" != "$sha" ]; then
  echo "shachar_nightly: $sha is not main's current head ($tip); skipping"
  exit 0
fi

# Release hold: read from the commit being tagged, not the working tree.
# ls-tree prints the path when the commit holds it and nothing when it
# does not; any other outcome fails rather than guessing "no hold".
held=$(git ls-tree --name-only "$sha" -- RELEASE_HOLD) || fail "git ls-tree $sha failed; cannot tell whether a release hold is in effect"
case "$held" in
  "") ;;
  RELEASE_HOLD)
    echo "shachar_nightly: release hold in effect at $sha; not tagging. RELEASE_HOLD names the reason and the change that lifts it"
    exit 0
    ;;
  *) fail "git ls-tree $sha printed an unexpected answer for RELEASE_HOLD" ;;
esac

# Every tag: the stable line is v<X.Y.Z> (v0.8.0+) and the bridge line shachar/<X.Y.Z>, and the
# next nightly builds on the highest of both. The nightly is cut on the line of the newest stable
# (a v tag wins a tie): v<X.Y.Z>-nightly... once that is v, shachar/<X.Y.Z>-nightly... while it is
# shachar (the bridge). With no stable tag at all the stable line is v.
refs=$(gh api --paginate "repos/$CI_REPO/git/matching-refs/tags/" --jq '.[] | .ref + " " + .object.sha')

newest_stamp=
newest_ref=
newest_sha=
while read -r ref objsha; do
  printf '%s' "$ref" | grep -Eq '^refs/tags/(shachar/|v)[0-9]+[.][0-9]+[.][0-9]+-nightly[.][0-9]{14}[.][0-9a-f]{7}$' || continue
  if [ "$objsha" = "$sha" ]; then
    echo "shachar_nightly: $sha is already tagged as $ref; nothing to do"
    exit 0
  fi
  printf '%s' "$objsha" | grep -Ezq '^[0-9a-f]{40}$' || continue
  nstamp=$(printf '%s' "$ref" | sed -E 's/^.*-nightly[.]([0-9]{14})[.][0-9a-f]{7}$/\1/')
  if [ -z "$newest_stamp" ] || [[ "$nstamp" > "$newest_stamp" ]]; then
    newest_stamp=$nstamp
    newest_ref=$ref
    newest_sha=$objsha
  fi
done <<<"$refs"

# Unchanged skip: no shachar-relevant path moved since the newest nightly.
if [ -n "$newest_sha" ]; then
  shallow=$(git rev-parse --is-shallow-repository)
  [ "$shallow" = "false" ] || fail "checkout is shallow (is-shallow-repository: '$shallow'); the checkout must deliver full history"
  if git merge-base --is-ancestor "$newest_sha" "$sha"; then
    rc=0
    git diff --quiet "$newest_sha" "$sha" -- \
      cmd internal proto go.mod go.sum buf.yaml .lotan .shachar .beads/formulas \
      .github/workflows/release.yml .config/mise/scripts/lotan-release.sh \
      .config/mise/scripts/lotan-server-image.sh || rc=$?
    case "$rc" in
      0)
        echo "shachar_nightly: nothing shachar-relevant changed since the newest nightly $newest_ref ($newest_sha); skipping"
        exit 0
        ;;
      1) ;;
      *) fail "git diff $newest_sha $sha exited $rc" ;;
    esac
  else
    echo "shachar_nightly: newest nightly $newest_ref ($newest_sha) is not an ancestor of $sha; cutting a nightly without the unchanged check" >&2
  fi
fi

# "<X.Y.Z> <line>" per stable tag; sorted by version then line, so the last line wins a tie for v.
best=$(printf '%s\n' "$refs" | awk 'NF == 2 && $1 ~ "^refs/tags/shachar/[0-9]+[.][0-9]+[.][0-9]+$" { sub("^refs/tags/shachar/", "", $1); print $1, "shachar" }
  NF == 2 && $1 ~ "^refs/tags/v[0-9]+[.][0-9]+[.][0-9]+$" { sub("^refs/tags/v", "", $1); print $1, "v" }' | sort -k1,1V -k2,2 | tail -n 1)
stable=${best%% *}
line=${best#* }
if [ -z "$stable" ]; then stable=0.0.0; line=v; fi
case "$line" in
  shachar) prefix="shachar/" ;;
  *) prefix="v" ;;
esac
IFS=. read -r major minor patch <<<"$stable"
next="$((10#$major)).$((10#$minor)).$((10#$patch + 1))"

version="$next-nightly.$stamp.$sha7"
printf '%s' "$version" | grep -Ezq '^[0-9]+[.][0-9]+[.][0-9]+(-[0-9A-Za-z.]+)?$' || fail "version '$version' fails the release pipeline's shape"
printf '%s' "$version" | grep -Ezq '^[0-9]+[.][0-9]+[.][0-9]+-nightly[.][0-9]{14}[.][0-9a-f]{7}$' || fail "version '$version' is not nightly-shaped"

push_tag "$prefix$version"
echo "tag=$prefix$version" >> "$GITHUB_OUTPUT"
echo "shachar_nightly: tagged $prefix$version at $sha; release.yml is called with it to publish it as a prerelease"
