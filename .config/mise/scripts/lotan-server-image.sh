#!/usr/bin/env bash
# Builds and pushes the hub container image from a PUBLISHED release. A `vX.Y.Z` release (the
# stable line, v0.8.0+) pushes registry.rinn.io/lotan-server:<version> from its
# `lotan-server-<version>-linux-amd64` asset; a `shachar/X.Y.Z` release (the bridge and nightly line)
# pushes registry.rinn.io/shachar-server:<version> from its `shachar-server-<version>-linux-amd64`
# asset. Both images hold the one binary, at /lotan-server (see cmd/lotan-server/Dockerfile).
# Invoked by `.github/workflows/release.yml` (publish job) and `.github/workflows/nightly_publish.yml`
# (`shachar_server_image` job).
# Run it from the repository root as `bash .config/mise/scripts/lotan-server-image.sh`, with the
# BuildKit client and the registry login already set up (docker buildx on the remote builder). The
# step supplies the env it reads, never as argv or `${{ }}` text in the script:
#   CI_REPO                          owner/name of the repository that holds the releases
#   GH_TOKEN                         job token; reads releases only
#   SHACHAR_IMAGE_TAG                vX.Y.Z or shachar/<version> to build (a nightly or any release), or empty
#   SHACHAR_IMAGE_WITH_NEWEST_STABLE 1 to also build the newest stable release when its image is missing
# The image holds only the linux-amd64 server asset of that release, re-verified here against its
# `.sha256` sidecar. Only the version tag is pushed: never latest, nightly or stable.
# An image that already exists is never rebuilt or moved. A missing asset fails the explicit tag
# and is a logged skip for the newest-stable catch-up (releases cut before the hub existed).
# When GITHUB_OUTPUT is set, `digest=<sha256:...>` is emitted for the explicit SHACHAR_IMAGE_TAG
# so the caller can attest the image digest with actions/attest-build-provenance.
set -euo pipefail
fail() { echo "lotan_server_image: $1" >&2; exit 1; }

dockerfile=cmd/lotan-server/Dockerfile

printf '%s' "${CI_REPO-}" | grep -Ezq '^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$' || fail "CI_REPO '${CI_REPO-}' is not owner/name shaped"

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT

emit_digest() {
  if [ -n "${GITHUB_OUTPUT-}" ]; then
    printf 'digest=%s\n' "$1" >> "$GITHUB_OUTPUT"
  fi
}

# build_one TAG REQUIRED EMIT_OUTPUT: REQUIRED=1 fails on a missing server asset, 0 skips the release.
# EMIT_OUTPUT=1 writes `digest=<sha256:...>` to GITHUB_OUTPUT for provenance attestation.
build_one() {
  local tag=$1 required=$2 emit_output=$3 version ref asset names dir sidecar ctx meta digest
  local registry product
  case "$tag" in
    v*) registry=registry.rinn.io/lotan-server; product=lotan ;;
    shachar/*) registry=registry.rinn.io/shachar-server; product=shachar ;;
    *) fail "tag '$tag' is neither vX.Y.Z nor shachar/X.Y.Z" ;;
  esac
  case "$tag" in
    v*) version=${tag#v} ;;
    *) version=${tag#shachar/} ;;
  esac
  # ANCHORED, like shachar_release_derive_version: the sole sanitizer for tag-derived text.
  # -z: grep -E anchors per LINE, so a multi-line value could otherwise pass.
  printf '%s' "$version" | grep -Ezq '^[0-9]+[.][0-9]+[.][0-9]+(-[0-9A-Za-z.]+)?$' ||
    fail "version '$version' is empty or not semver-shaped"
  ref="$registry:$version"

  if docker buildx imagetools inspect "$ref" > /dev/null 2>&1; then
    echo "lotan_server_image: $ref is already published; nothing to do"
    if [ "$emit_output" = 1 ]; then
      digest=$(docker buildx imagetools inspect "$ref" --format '{{.Manifest.Digest}}') ||
        fail "cannot read digest of existing $ref"
      printf '%s' "$digest" | grep -Ezq '^sha256:[0-9a-f]{64}$' ||
        fail "existing digest '$digest' of $ref is not sha256-shaped"
      emit_digest "$digest"
    fi
    return 0
  fi

  asset="$product-server-$version-linux-amd64"
  names=$(gh release view "$tag" --repo "$CI_REPO" --json assets --jq '.assets[].name') ||
    fail "cannot read release $tag"
  if ! printf '%s\n' "$names" | grep -Fxq -- "$asset"; then
    if [ "$required" = 1 ]; then fail "release $tag has no asset $asset"; fi
    echo "lotan_server_image: release $tag has no asset $asset; skipping"
    return 0
  fi
  printf '%s\n' "$names" | grep -Fxq -- "$asset.sha256" || fail "release $tag has no checksum sidecar $asset.sha256"

  dir=$(mktemp -d "$work/dl.XXXXXXXX")
  gh release download "$tag" --repo "$CI_REPO" --dir "$dir" --pattern "$asset" --pattern "$asset.sha256" ||
    fail "download of $tag failed; nothing was built"
  if [ ! -f "$dir/$asset" ] || [ ! -f "$dir/$asset.sha256" ]; then
    fail "download of $tag is missing the asset or its sidecar"
  fi
  # One well-formed sidecar line naming this asset, then the digest check itself.
  sidecar=$(cat "$dir/$asset.sha256")
  if ! printf '%s' "$sidecar" | grep -Ezq "^[0-9a-f]{64}  $(printf '%s' "$asset" | sed 's/[.]/[.]/g')\$"; then
    fail "sidecar of $asset is not a single '<sha256>  $asset' line"
  fi
  (cd "$dir" && sha256sum --strict -c "$asset.sha256" > /dev/null) || fail "checksum mismatch for $asset; nothing was built"

  # The build context holds the verified binary alone.
  ctx=$(mktemp -d "$work/ctx.XXXXXXXX")
  cp "$dir/$asset" "$ctx/lotan-server"
  chmod 0755 "$ctx/lotan-server"

  meta="$work/meta-$version.json"
  docker buildx build --push \
    --metadata-file "$meta" \
    --tag "$ref" \
    --label "org.opencontainers.image.version=$version" \
    --file "$dockerfile" \
    "$ctx"
  digest=$(jq -r '.["containerimage.digest"] // empty' "$meta")
  printf '%s' "$digest" | grep -Ezq '^sha256:[0-9a-f]{64}$' || fail "pushed digest '$digest' is not sha256-shaped"
  echo "lotan_server_image: pushed $ref@$digest"
  if [ "$emit_output" = 1 ]; then
    emit_digest "$digest"
  fi
  if [ -n "${GITHUB_STEP_SUMMARY-}" ]; then
    echo "- \`$ref@$digest\`" >> "$GITHUB_STEP_SUMMARY"
  fi
}

built=
if [ -n "${SHACHAR_IMAGE_TAG-}" ]; then
  build_one "$SHACHAR_IMAGE_TAG" 1 1
  built=$SHACHAR_IMAGE_TAG
fi

if [ "${SHACHAR_IMAGE_WITH_NEWEST_STABLE-}" = 1 ]; then
  tags=$(gh api --paginate "repos/$CI_REPO/releases" \
    --jq '.[] | select(.draft == false and .prerelease == false) | .tag_name') ||
    fail "cannot list releases of $CI_REPO"
  # Both stable lines compete: the highest X.Y.Z of vX.Y.Z and shachar/X.Y.Z wins.
  newest=$(printf '%s\n' "$tags" | sed -n -e 's|^v\([0-9][0-9]*[.][0-9][0-9]*[.][0-9][0-9]*\)$|\1 &|p' \
    -e 's|^shachar/\([0-9][0-9]*[.][0-9][0-9]*[.][0-9][0-9]*\)$|\1 &|p' |
    sort -t. -k1,1n -k2,2n -k3,3n | tail -n 1 | cut -d' ' -f2)
  if [ -z "$newest" ]; then
    echo "lotan_server_image: no stable release exists; no catch-up"
  elif [ "$newest" = "$built" ]; then
    echo "lotan_server_image: $newest was just handled; no catch-up"
  else
    build_one "$newest" 0 0
  fi
fi
