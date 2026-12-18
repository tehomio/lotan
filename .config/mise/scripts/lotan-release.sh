# shellcheck shell=bash
# Build, self-check and publish logic for `.github/workflows/release.yml`.
# Source this file; do not execute it directly. Needs bash with errexit and
# pipefail set by the caller (the workflow steps run `set -euo pipefail`
# first); `go` for the build functions, `gh` for the publish functions.
#
# TRUST: the token-holding publish step does not source the workspace copy
# of this file. It fetches THIS file, mise.toml and mise.lock at CI_COMMIT_SHA
# through the GitHub contents API into a fresh mktemp dir and sources it
# there. So a tag run executes the tag commit's own version of this script
# (the same trust as inline code), whatever else is in the workspace. Publish
# runs no git and reads no workspace file except the named dist/ assets, which
# shachar_release_stage copies into a fresh dist/ first. Tag pushers remain
# trusted (tevel-g0xvi.10, see the workflow header). The build step sources the
# workspace copy: it runs tag code anyway.
#
# Why this is a sourced .sh and not inline YAML: see the "sourced `.sh`"
# entry in .agents/docs/decisions/ci.md. In here `${var}` is ordinary bash;
# this file stays brace-free on the ref variable anyway, for the reason in the
# SECURITY-CRITICAL note below.
#
# Functions that rely on errexit (every shachar_release_* function except
# the single-grep predicate shachar_release_has_name) are never if/||/&&
# conditions, and shachar_release_fail is never run inside
# $(...): errexit and the fail's exit both hold. shachar_release_fail joins
# its arguments with single spaces, so a long message is split across words
# without changing its text. Globals set by the callers
# (platforms, tag, binaries, asset_names, notes_file, work, pending) are read by name.
# shellcheck disable=SC2154

shachar_release_fail() {
  echo "shachar_release: $*" >&2
  exit 1
}

# Sets $tag (v<version>) and $product (the release title prefix). Runs after
# shachar_release_derive_version, which vetted $version.
shachar_release_set_tag() {
  tag="v$version"; product=lotan
}

# Sets $version. SECURITY-CRITICAL: derive the version at RUNTIME with case +
# sed, never by brace-wrapping the ref variable (or a local copy of it).
# A workflow expression that interpolates the ref is expanded into the script
# text before any shell runs, and tag refs may hold quotes and command
# substitution: that would splice attacker text upstream of the guards. The
# push arm gets a semver-shaped placeholder so the SAME guard runs on both arms.
shachar_release_derive_version() {
  if [ "$CI_PIPELINE_EVENT" = "push" ]; then
    short_sha=$(printf '%.7s' "$CI_COMMIT_SHA")
    version="0.0.0-push.$short_sha"
  else
    case "$CI_COMMIT_REF" in
      refs/tags/v*) version=$(printf '%s' "$CI_COMMIT_REF" | sed 's|^refs/tags/v||') ;;
      *) shachar_release_fail "ref $CI_COMMIT_REF is not refs/tags/vX.Y.Z" ;;
    esac
  fi

  # ANCHORED: the SOLE sanitizer for ref-derived text (unanchored would let
  # "1.0.0 --repo other/repo" word-split). -z: grep -E anchors per LINE, so a
  # multi-line value could otherwise pass.
  if [ -z "$version" ] ||
    ! printf '%s' "$version" | grep -Ezq '^[0-9]+[.][0-9]+[.][0-9]+(-[0-9A-Za-z.]+)?$'; then
    shachar_release_fail "derived version '$version' is empty or not semver-shaped"
  fi
}

# --------------------------------- build ---------------------------------

shachar_release_digest() { (cd dist && sha256sum "$1" | cut -d' ' -f1); }

# The generated, never-committed inputs the compile needs, built in order from
# this commit's tree before the first compile, exactly what `mise run
# go:generate` runs: the Lotan harness bundle
# (.lotan/harness/pi/extensions/lotan/index.js), then every //go:generate
# directive of the Go module (go generate ./...): the payload archive
# (internal/payload/payload.tar.gz, //go:embed at compile time; it embeds the
# bundle, hence the order) and the hub proto Go code (internal/hubpb, buf). The
# steps run as direct commands, never through `mise run`: a direct run never
# skips on mise's sources/outputs freshness, and release_rehydrate sources this
# helper at an older ref. A missing bundle is never stubbed or replaced by a
# placeholder: any failed step builds nothing.
shachar_release_generate() {
  (cd .lotan/harness/lotan && npm ci --ignore-scripts --no-audit --no-fund) ||
    shachar_release_fail "harness bundle build failed; nothing was built"
  (cd .lotan/harness/lotan && node build.mjs) ||
    shachar_release_fail "harness bundle build failed; nothing was built"
  (go generate ./...) ||
    shachar_release_fail "go generate (payload archive, hub proto code) failed; nothing was built"
}

# The release binaries, each built from cmd/<binary> and published
# as <binary>-<version>-<platform>.
shachar_release_binaries="lotan lotan-server"

# shachar_release_go_build GOOS GOARCH ASSET PKG: the one place holding the
# exact -ldflags string, shared by every binary and platform.
shachar_release_go_build() {
  CGO_ENABLED=0 GOOS="$1" GOARCH="$2" go build -trimpath \
    -ldflags "-X main.version=$version" \
    -o "dist/$3" "$4"
}

# shachar_release_seal ASSET DIGEST WHAT: sidecar written LAST, then compared
# with the digest taken before the checks, so it attests to the checked bytes.
shachar_release_seal() {
  ( cd dist && sha256sum "$1" > "$1.sha256" )
  sidecar_digest=$(cut -d' ' -f1 < "dist/$1.sha256")
  if [ "$sidecar_digest" != "$2" ]; then
    rm -f "dist/$1.sha256"
    shachar_release_fail "sidecar digest $sidecar_digest does not match the $3 bytes $2"
  fi
}

# linux/amd64: built, EXECUTED self-check, digest bound around the run.
# The self-check still RUNS tag-supplied code, so HOME is overridden ONLY on
# that one invocation, NEVER exported and NEVER in `environment:` (mise shims
# live under the original home) - kept as defence-in-depth against any
# credential file a runner could place in the step's home. Reduces
# exposure only: the runner and the no-scope GITHUB_TOKEN stay reachable.
# Digest taken BEFORE the run, re-checked after, sidecar last: it attests to
# the executed bytes (tevel-g0xvi.10 hazard 2).
# shachar_release_build_linux BINARY
shachar_release_build_linux() {
  asset_name="$1-$version-linux-amd64"
  shachar_release_go_build linux amd64 "$asset_name" "./cmd/$1"

  pre_digest=$(shachar_release_digest "$asset_name")
  mkdir -p dist/selfcheck-home
  got=$(HOME="$PWD/dist/selfcheck-home" "dist/$asset_name" --version)
  if [ "$got" != "$version" ]; then
    shachar_release_fail "self-check mismatch: binary reports '$got', expected '$version'"
  fi

  post_digest=$(shachar_release_digest "$asset_name")
  if [ "$post_digest" != "$pre_digest" ]; then
    shachar_release_fail "dist/$asset_name changed while the self-check ran" \
      "(before $pre_digest, after $post_digest)"
  fi

  shachar_release_seal "$asset_name" "$pre_digest" self-checked
}

# darwin/arm64: cross-built, never executed. The binary cannot run on this
# linux agent. Prove the target, cgo-free and trimpath via build info, and the
# main.version stamp from the Mach-O symbol table (build info omits -ldflags
# under -trimpath; the ldflags string is the one shachar_release_go_build
# shares with the executed linux build). Digest before the checks, sidecar
# last.
# shachar_release_check_darwin_stamp ASSET VERSION: read the Go string header
# for main.version from the Mach-O symbol table and verify its bytes match
# VERSION. Reading main.version directly avoids false failures when adjacent
# rodata constants (e.g. $f32.5f000000 ending in '_') precede main.version.str,
# while still failing on unstamped ("dev") or wrong-version binaries.
shachar_release_check_darwin_stamp() {
  stamp_probe=$(mktemp -d)
  cat <<'EOF' >"$stamp_probe/main.go"
package main

import (
	"debug/macho"
	"fmt"
	"os"
)

func readAtAddr(f *macho.File, addr, size uint64) ([]byte, error) {
	for _, s := range f.Sections {
		if size <= s.Size && addr >= s.Addr && addr-s.Addr <= s.Size-size {
			buf := make([]byte, size)
			if _, err := s.ReadAt(buf, int64(addr-s.Addr)); err != nil {
				return nil, err
			}
			return buf, nil
		}
	}
	return nil, fmt.Errorf("address %#x (size %d) not in any section", addr, size)
}

func verify(path, want string) error {
	f, err := macho.Open(path)
	if err != nil {
		return fmt.Errorf("open Mach-O: %w", err)
	}
	defer f.Close()
	if f.Magic != macho.Magic64 || f.Symtab == nil {
		return fmt.Errorf("not a 64-bit Mach-O with a symbol table")
	}
	var symAddr uint64
	var found bool
	for _, sym := range f.Symtab.Syms {
		if sym.Name == "main.version" {
			symAddr = sym.Value
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("symbol main.version not found")
	}
	hdr, err := readAtAddr(f, symAddr, 16)
	if err != nil {
		return fmt.Errorf("read main.version header: %w", err)
	}
	strPtr := f.ByteOrder.Uint64(hdr[0:8])
	strLen := f.ByteOrder.Uint64(hdr[8:16])
	if strLen > 4096 {
		return fmt.Errorf("main.version length %d exceeds bound", strLen)
	}
	got, err := readAtAddr(f, strPtr, strLen)
	if err != nil {
		return fmt.Errorf("read main.version string: %w", err)
	}
	if string(got) != want {
		return fmt.Errorf("main.version is %q, want %q", string(got), want)
	}
	return nil
}

func main() {
	if err := verify(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintf(os.Stderr, "%s: %v\n", os.Args[1], err)
		os.Exit(1)
	}
}
EOF
  stamp_ok=0
  env -u GOOS -u GOARCH CGO_ENABLED=0 GO111MODULE=off \
    go run "$stamp_probe/main.go" "$1" "$2" || stamp_ok=$?
  rm -rf "$stamp_probe"
  if [ "$stamp_ok" -ne 0 ]; then
    shachar_release_fail "$1 lacks the version stamp '$2' in main.version"
  fi
}

# shachar_release_build_darwin BINARY
shachar_release_build_darwin() {
  darwin_asset="$1-$version-darwin-arm64"
  shachar_release_go_build darwin arm64 "$darwin_asset" "./cmd/$1"

  darwin_pre=$(shachar_release_digest "$darwin_asset")
  darwin_settings=$(go version -m "dist/$darwin_asset" | awk '$1 == "build" { print $2 }')
  for want in GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 -trimpath=true; do
    if ! grep -Fxq -- "$want" <<<"$darwin_settings"; then
      shachar_release_fail "dist/$darwin_asset build info lacks '$want'"
    fi
  done
  shachar_release_check_darwin_stamp "dist/$darwin_asset" "$version"

  darwin_post=$(shachar_release_digest "$darwin_asset")
  if [ "$darwin_post" != "$darwin_pre" ]; then
    shachar_release_fail "dist/$darwin_asset digest $darwin_post does not match" \
      "the checked bytes $darwin_pre"
  fi

  shachar_release_seal "$darwin_asset" "$darwin_pre" checked
}

# Whole build step. dist/ also holds selfcheck-home/: publish uploads only
# the named asset files, never dist/*.
shachar_release_build() {
  shachar_release_derive_version
  shachar_release_generate
  mkdir -p dist
  for b in $shachar_release_binaries; do
    shachar_release_build_linux "$b"
    shachar_release_build_darwin "$b"
  done
  ls -l dist
}

# -------------------------------- publish --------------------------------

# Rehydrate mode (release_rehydrate.yml, the sole second publisher): a MANUAL
# pipeline republishes an already-validated NIGHTLY tag. Requires
# CI_PIPELINE_EVENT=manual and REHYDRATE_MODE=1; tag, push, cron and every
# other event are refused, and so is a stable tag. Sets $tag, $version,
# $product, $rehydrate (consulted ONLY by shachar_release_drift and
# shachar_release_complete_partial) and $built_commit (the commit being
# republished: REHYDRATE_COMMIT, else CI_COMMIT_SHA). REHYDRATE_REF is
# v<X.Y.Z-nightly.<14 digits>.<sha7>>, checked as a WHOLE with
# the same anchored grep -Ez sanitizer, and the version is derived with case +
# parameter expansion - never by brace-wrapping the ref variable (see the
# SECURITY-CRITICAL note on shachar_release_derive_version).
shachar_release_rehydrate_guard() {
  if [ "$CI_PIPELINE_EVENT" != "manual" ] || [ "${REHYDRATE_MODE:-}" != "1" ]; then
    shachar_release_fail "refusing to rehydrate on a '$CI_PIPELINE_EVENT' event;" \
      "rehydrate needs a manual event with REHYDRATE_MODE=1"
  fi
  if [ -z "${REHYDRATE_REF:-}" ] ||
    ! printf '%s' "$REHYDRATE_REF" |
      grep -Ezq '^v[0-9]+[.][0-9]+[.][0-9]+-nightly[.][0-9]{14}[.][0-9a-f]{7}$'; then
    shachar_release_fail "REHYDRATE_REF is not a nightly tag" \
      "(v<X.Y.Z-nightly.<14 digits>.<sha7>>; stable tags are refused)"
  fi
  version=${REHYDRATE_REF#v}; tag="v$version"; product=lotan
  if [ -z "$version" ] ||
    ! printf '%s' "$version" | grep -Ezq '^[0-9]+[.][0-9]+[.][0-9]+(-[0-9A-Za-z.]+)?$'; then
    shachar_release_fail "derived version '$version' is empty or not semver-shaped"
  fi
  built_commit=${REHYDRATE_COMMIT:-$CI_COMMIT_SHA}
  if ! printf '%s' "$built_commit" | grep -Ezq '^[0-9a-f]{40}$'; then
    shachar_release_fail "commit to republish '$built_commit' is not a 40-hex commit id"
  fi
  rehydrate=1
}

shachar_release_guard_event() {
  if [ "${REHYDRATE_MODE:-}" = "1" ]; then
    shachar_release_rehydrate_guard
    return 0
  fi
  if [ "$CI_PIPELINE_EVENT" != "tag" ]; then
    shachar_release_fail "refusing to publish on a '$CI_PIPELINE_EVENT' event;" \
      "only the tag arm publishes"
  fi
}

# shachar_release_stage SRC: copies exactly the named asset pairs from SRC
# (absolute path of the workspace dist/) into a FRESH ./dist of the current
# directory, refusing a symlinked or non-directory SRC and any asset that is
# missing, a symlink or not a regular file. cp -P never follows a link, so a
# file swapped for a link after the check is copied as a link and
# shachar_release_verify_artifacts refuses it.
shachar_release_stage() {
  if [ -L "$1" ] || [ ! -d "$1" ]; then
    shachar_release_fail "$1 is a symlink or not a directory; refusing to publish"
  fi
  # Resolve once: later reads go through $stage_src, never a re-walk of $1.
  if ! stage_src=$(cd -P -- "$1" && pwd); then
    shachar_release_fail "could not resolve $1; refusing to publish"
  fi
  if ! mkdir dist; then
    shachar_release_fail "could not create a fresh dist/ in $PWD; refusing to publish"
  fi
  for n in $asset_names; do
    for f in "$n" "$n.sha256"; do
      if [ ! -f "$stage_src/$f" ] || [ -L "$stage_src/$f" ]; then
        shachar_release_fail "$1/$f is missing or not a regular file;" \
          "refusing to publish"
      fi
      cp -P -- "$stage_src/$f" "dist/$f"
    done
  done
}

# shachar_release_tag_object API_PATH WHAT: one API read setting $obj to
# "<type> <sha>" of the object the ref or annotated tag at API_PATH points
# at. A failed read is a refusal naming WHAT.
shachar_release_tag_object() {
  if ! obj=$(gh api "repos/$CI_REPO/$1" --jq '.object.type + " " + .object.sha'); then
    shachar_release_fail "could not resolve $2 through the API ($1); refusing to publish"
  fi
}

# The release is bound to the BUILT COMMIT, not just the tag name: the tag as
# the forge holds it now must peel to CI_COMMIT_SHA, or a tag moved after
# this pipeline started would get a release whose notes and assets name
# bytes built from a different commit. Annotated tags are peeled (bounded:
# a tag of a tag of ... is followed at most 5 levels). Runs before any
# release is viewed, created or edited.
shachar_release_check_tag_commit() {
  shachar_release_tag_object "git/ref/tags/$tag" "refs/tags/$tag"
  depth=0
  while [ "${obj%% *}" = "tag" ]; do
    depth=$((depth + 1))
    if [ "$depth" -gt 5 ]; then
      shachar_release_fail "refs/tags/$tag nests more than 5 annotated tags; refusing to publish"
    fi
    shachar_release_tag_object "git/tags/${obj#* }" "annotated tag ${obj#* }"
  done
  tag_type=${obj%% *}
  tag_sha=${obj#* }
  if [ "$tag_type" != "commit" ]; then
    shachar_release_fail "refs/tags/$tag peels to a '$tag_type', not a commit; refusing to publish"
  fi
  if ! printf '%s' "$tag_sha" | grep -Ezq '^[0-9a-f]{40}$'; then
    shachar_release_fail "refs/tags/$tag resolved to '$tag_sha', not a commit id;" \
      "refusing to publish"
  fi
  if [ "$tag_sha" != "$built_commit" ]; then
    shachar_release_fail "refs/tags/$tag now points at $tag_sha," \
      "but this pipeline built $built_commit; refusing to publish"
  fi
}

shachar_release_verify_artifacts() {
  for n in $asset_names; do
    for f in "dist/$n" "dist/$n.sha256"; do
      if [ ! -f "$f" ] || [ -L "$f" ]; then
        shachar_release_fail "$f is missing or not a regular file"
      fi
    done
    expected=$(cd dist && sha256sum "$n")
    actual=$(cat "dist/$n.sha256")
    if [ "$expected" != "$actual" ]; then
      shachar_release_fail "dist/$n.sha256 does not match dist/$n" \
        "(sidecar '$actual', recomputed '$expected')"
    fi
  done
}

# 100-column exemption: the long double-quoted literals in this function are
# release-notes text, printed one argument per line; they stay unwrapped so
# the published notes are byte-identical (tests/python/infra/
# test_shachar_release_pipeline.py exempts only this function's literals).
shachar_release_write_notes() {
  tag_escaped=$(printf '%s' "$tag" | sed 's|/|%2F|')
  download_base="https://github.com/$CI_REPO/releases/download/$tag_escaped"
  pretty=""
  for p in $platforms; do
    o=$(printf '%s' "$p" | tr - /)
    if [ -z "$pretty" ]; then pretty="$o"; else pretty="$pretty, $o"; fi
  done
  what=""
  count=0
  for b in $binaries; do count=$((count + 1)); done
  i=0
  for b in $binaries; do
    i=$((i + 1))
    item="\`$b\` (\`cmd/$b\`)"
    if [ "$i" -eq 1 ]; then what="$item"
    elif [ "$i" -eq "$count" ]; then what="$what and $item"
    else what="$what, $item"
    fi
  done
  if [ "$count" -eq 1 ]; then what="$what binary"; else what="$what binaries"; fi
  {
    printf '%s\n' \
      "Automated release of the $what for $pretty, built by \`.github/workflows/release.yml\` from tag \`$tag\`." \
      "" \
      "- Version: \`$version\`" \
      "- Commit: \`$built_commit\`"
    for p in $platforms; do
      o=$(printf '%s' "$p" | tr - /)
      for b in $binaries; do
        printf '%s\n' \
          "- Asset $b ($o): $download_base/$b-$version-$p" \
          "- Checksum $b ($o): $download_base/$b-$version-$p.sha256"
      done
    done
    case " $platforms " in
      *" linux-amd64 "*)
        printf '%s\n' \
          "" \
          "Verify on Linux with both files of an asset in one directory. The \`awk\` check requires exactly one well-formed \`<64-hex-hash>  <asset>\` line naming the asset, and \`--strict\` rejects any improperly formatted line:" \
          ""
        for b in $binaries; do
          linux_file="$b-$version-linux-amd64"
          linux_cmd="awk -v f=$linux_file 'NF == 2 && \$2 == f && length(\$1) == 64 && \$1 ~ /^[0-9a-f]+\$/ { n++ } END { exit (n == 1 ? 0 : 1) }' $linux_file.sha256"
          linux_cmd="$linux_cmd && sha256sum --strict -c $linux_file.sha256"
          printf '%s\n' "    $linux_cmd"
        done
        ;;
    esac
    case " $platforms " in
      *" darwin-arm64 "*)
        printf '%s\n' \
          "" \
          "### macOS (Apple silicon)" \
          "" \
          "The macOS binaries are neither signed nor notarized by Apple. With both files of an asset in one directory (macOS ships \`shasum\`, not \`sha256sum\`):" \
          ""
        for b in $binaries; do
          darwin_file="$b-$version-darwin-arm64"
          mac_cmd="awk -v f=$darwin_file 'NF == 2 && \$2 == f && length(\$1) == 64 && \$1 ~ /^[0-9a-f]+\$/ { n++ } END { exit (n == 1 ? 0 : 1) }' $darwin_file.sha256"
          mac_cmd="$mac_cmd && shasum -a 256 -c $darwin_file.sha256"
          mac_cmd="$mac_cmd && chmod +x $darwin_file"
          mac_cmd="$mac_cmd && xattr -d com.apple.quarantine $darwin_file"
          printf '%s\n' "    $mac_cmd"
        done
        printf '%s\n' \
          "" \
          "If the file was downloaded through a web browser, Gatekeeper quarantines it and refuses to open it with an unverified-developer warning: that is the missing signature, not a broken build, and the \`xattr\` line clears it. Files fetched with \`gh release download\` or \`curl\` are normally not quarantined; there \`xattr\` reports \"No such xattr\" and the line can be skipped."
        ;;
    esac
    printf '%s\n' \
      "" \
      "Integrity boundary: the .sha256 sidecar proves transport integrity only - that the bytes you downloaded are the bytes that were uploaded. It is not provenance: this release, its assets and its tag stay mutable by anyone holding the repository's release credential."
  } > "$notes_file"
}

# Exactly the named files are uploaded, never dist/*.
shachar_release_upload_all() {
  set --
  for n in $asset_names; do
    set -- "$@" "dist/$n" "dist/$n.sha256"
  done
  gh release upload "$tag" --repo "$CI_REPO" --clobber "$@"
}

shachar_release_create() {
  case "$version" in
    *-*)
      gh release create "$tag" --repo "$CI_REPO" --verify-tag --prerelease \
        --latest=false --title "$product $version" --notes-file "$notes_file"
      ;;
    *)
      gh release create "$tag" --repo "$CI_REPO" --verify-tag \
        --latest=false --title "$product $version" --notes-file "$notes_file"
      ;;
  esac
  shachar_release_upload_all
  echo "shachar_release: published $tag"
}

# Here-string: `printf | grep -q` can SIGPIPE under pipefail.
shachar_release_has_name() {
  grep -Fxq -- "$1" <<<"$names"
}

# shachar_release_drift DETAIL FILE: fail without touching the published
# release. Rehydrate mode (the only consumer of $rehydrate) instead queues
# FILE for a --clobber replacement, since a rebuilt rehydrate may differ.
shachar_release_drift() {
  if [ "${rehydrate:-}" = "1" ]; then
    echo "shachar_release: rehydrate: replacing $2 on $tag ($1)"
    pending="$pending dist/$2"
    return 0
  fi
  shachar_release_fail "digest drift on $tag: $1; leaving the published release untouched" \
    "(see the re-run escape hatch in .github/workflows/release.yml's header)"
}

# shachar_release_check_sidecar ASSET: the published sidecar must equal the rebuilt one.
shachar_release_check_sidecar() {
  gh release download "$tag" --repo "$CI_REPO" --pattern "$1.sha256" --dir "$work/remote"
  remote=$(cat "$work/remote/$1.sha256")
  local_digest=$(cat "dist/$1.sha256")
  if [ "$remote" != "$local_digest" ]; then
    shachar_release_drift "$1 published '$remote', rebuilt '$local_digest'" "$1.sha256"
  fi
}

# shachar_release_check_binary ASSET: the published bytes must hash to the
# rebuilt digest (verify_artifacts already tied it to dist's sidecar).
shachar_release_check_binary() {
  gh release download "$tag" --repo "$CI_REPO" --pattern "$1" --dir "$work/remote"
  remote_bytes=$(cd "$work/remote" && sha256sum "$1" | cut -d' ' -f1)
  rebuilt=$(shachar_release_digest "$1")
  if [ "$remote_bytes" != "$rebuilt" ]; then
    shachar_release_drift "published $1 bytes hash to $remote_bytes, rebuilt $rebuilt" "$1"
  fi
}

# Uploads only $pending (files not published). --clobber replaces a
# stalled asset of the same name; no published file is ever passed.
shachar_release_complete_partial() {
  if [ "${rehydrate:-}" = "1" ]; then
    gh release edit "$tag" --repo "$CI_REPO" --prerelease --latest=false \
      --notes-file "$notes_file"
  else
    gh release edit "$tag" --repo "$CI_REPO" --notes-file "$notes_file"
  fi
  set --
  for f in $pending; do set -- "$@" "$f"; done
  gh release upload "$tag" --repo "$CI_REPO" --clobber "$@"
  echo "shachar_release: completed partial release $tag (uploaded: ${pending# })"
}

shachar_release_reconcile_existing() {
  # Only assets in state `uploaded` count as published: a stalled upload
  # is pending. Every published file is checked BEFORE any mutation.
  # Concurrency (informational, no lock by design): two runs of the same tag
  # at once can both list a file as unpublished here and both upload it
  # (--clobber). Both are trusted tag runs of one commit building
  # reproducible bytes, so the later upload replaces identical bytes; two
  # runs that both find the release absent race on create, and the loser
  # fails without mutating anything.
  names=$(gh release view "$tag" --repo "$CI_REPO" --json assets \
    --jq '.assets[] | select(.state == "uploaded") | .name')
  mkdir -p "$work/remote"
  pending=""
  for n in $asset_names; do
    if shachar_release_has_name "$n"; then
      shachar_release_check_binary "$n"
    else
      pending="$pending dist/$n"
    fi
    if shachar_release_has_name "$n.sha256"; then
      shachar_release_check_sidecar "$n"
    else
      pending="$pending dist/$n.sha256"
    fi
  done
  if [ -z "$pending" ]; then
    echo "shachar_release: $tag already published with identical digests and bytes; nothing to do"
  else
    shachar_release_complete_partial
  fi
}

# Whole publish step. The caller sets $platforms (in the pipeline file) before
# calling; publish reads it. The build side builds each platform explicitly, so
# adding a platform means extending `platforms` AND adding a
# shachar_release_build_<platform> call. A mismatch fails safe: stage and
# verify_artifacts refuse a missing build, and an extra build is simply not uploaded.
# The caller runs this from a fresh directory (the pipeline's mktemp dir) and
# passes the workspace dist/ as SRC_DIST; every later dist/ path is the staged copy.
shachar_release_publish() {
  if [ "$#" -ne 1 ]; then
    shachar_release_fail "usage: shachar_release_publish SRC_DIST; refusing to publish"
  fi
  built_commit=$CI_COMMIT_SHA
  rehydrate=""
  shachar_release_guard_event
  if [ "$rehydrate" != "1" ]; then
    shachar_release_derive_version
    shachar_release_set_tag
  fi
  # Which binaries to publish. A tag build always publishes every release
  # binary. Rehydrate runs MAIN's copy of this script against a dist/ that the
  # TAG's own script built. Every rehydratable ref builds lotan and
  # lotan-server, but a pre-Contract nightly's dist/ may lack some of the
  # binaries named here (it is republished without its shachar-* assets), so
  # every binary but lotan is published only when the build side produced it.
  binaries=$shachar_release_binaries
  if [ "$rehydrate" = "1" ]; then
    binaries=lotan
    for b in $shachar_release_binaries; do
      [ "$b" = lotan ] && continue
      for p in $platforms; do
        if [ -e "$1/$b-$version-$p" ]; then
          binaries="$binaries $b"
          break
        fi
      done
    done
  fi
  asset_names=""
  for p in $platforms; do
    for b in $binaries; do asset_names="$asset_names $b-$version-$p"; done
  done
  shachar_release_stage "$1"
  shachar_release_verify_artifacts
  shachar_release_check_tag_commit

  work=$(mktemp -d)
  trap 'rm -rf "$work"' EXIT
  notes_file="$work/notes.md"
  shachar_release_write_notes

  if gh release view "$tag" --repo "$CI_REPO" >/dev/null 2>&1; then
    shachar_release_reconcile_existing
  else
    shachar_release_create
  fi
}
