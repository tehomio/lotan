#!/usr/bin/env bash
# The Ephemeral RC Sandbox: Layer 1 (deterministic) release-candidate qualification against the real
# stack. It is the body of the `rc_sandbox_layer1` job of `.github/workflows/rc_qualify.yml`, and
# runs locally the same way. Run it from the repository root of the commit being qualified:
#
#   LOTAN_RC_BIN=... LOTAN_RC_SERVER_BIN=... LOTAN_RC_VERSION=0.19.0-rc.1.ec9bf87 \
#     bash .config/mise/scripts/lotan-rc-sandbox.sh [--stage NAME]...
#
# Stages, in order (a full run is every stage and finishes inside the 20 minute budget):
#   tools          pinned Dolt (v2.8.6) and bd (v1.3.4), each downloaded and sha256-verified
#   pg_upgrade     v(N-1) lotan-server seeds a fresh Postgres, then the RC distroless lotan-server
#                  container (--read-only --cap-drop=ALL, tmpfs /tmp and workspaces) migrates it forward
#                  with every seeded row kept and readable through its API (hub_repos/drains/leases/
#                  tokens/approvals/release_train/release_prs)
#   pg_downgrade   the database rollback test: v(N-1), the RC, v(N-1) again and the RC again share one
#                  fresh Postgres database, each writing rows, and no row is lost on any start. Advisory:
#                  its result sets the report's database_rollback ("proven" only when it passes, else
#                  "unproven"), which a release control plan's databaseRollback rests on; a failure
#                  does not fail the RC
#   pg_concurrent  two RC servers start at the same moment on a fresh Postgres database (lotan-71za)
#   dolt_bd        real Dolt + the pinned bd under the RC server and an RC worker loop: an epic, a child
#                  and a caused-by edge, then a lease claimed, kept alive, aborted, re-leased and
#                  completed with no stale assignee left behind (lotan-wyzs)
#   cli_upgrade    the v(N-1) lotan installs the user assets, the RC lotan takes the install over;
#                  `lotan verify --user`, `lotan status --json` and `lotan config --json` all pass
#   live_ui        the unmocked live Playwright suite (`mise run hubui:verify:live`) against the RC
#                  distroless lotan-server container on Postgres, with the trusted [release_pipeline]
#                  enabled (a --supervisor-config, and the fake forge below as the server forge it needs)
#   fake_forge     a loopback fake GitHub that answers X-RateLimit-Remaining: 10 and 304 ETags: the RC
#                  server must back off instead of hammering it, then revalidate with If-None-Match
#   golden_tier_a  `lotan release golden run --tier deterministic` over the release-regression dataset
#
# `--stage NAME` (repeatable) runs only those stages. A subset run never reports a passing verdict
# ("partial" at best): only the complete default run can qualify an RC. The golden replays of lotan-71za
# and lotan-wyzs reuse the pg_concurrent and dolt_bd stages this way.
#
# Environment:
#   LOTAN_RC_BIN, LOTAN_RC_SERVER_BIN   the release candidate's lotan and lotan-server (required).
#   LOTAN_RC_VERSION, LOTAN_RC_SHA      the RC's version (X.Y.Z-rc.N.sha7) and commit (default: the
#                                       server's --version and `git rev-parse HEAD`).
#   CI_REPO                             owner/name the previous stable release is downloaded from.
#   LOTAN_RC_PREV_VERSION               the previous stable X.Y.Z (default: the newest stable release).
#   LOTAN_RC_PREV_BIN, LOTAN_RC_PREV_SERVER_BIN
#                                       v(N-1) binaries, skipping the (sha256-verified) download.
#   LOTAN_RC_TOOLS_CACHE                directory caching the Dolt and bd archives (still verified).
#   LOTAN_RC_SANDBOX_BUDGET_SECONDS     wall-clock budget (default and ceiling 1200).
#   LOTAN_RC_SANDBOX_REPORT             where the lotan.release.sandbox/v1 report is written (default:
#                                       ./lotan-rc-sandbox-report.json on a full run, none otherwise).
#   LOTAN_RC_SANDBOX_DIR, LOTAN_RC_SANDBOX_KEEP=1
#                                       work directory and keeping it after the run.
#   LOTAN_RC_SKIP_PLAYWRIGHT_SETUP=1    skip `mise run hubui:verify:setup` before the live stage.
#   LOTAN_RC_SERVER_IMAGE               a prebuilt distroless lotan-server image to run in the pg_upgrade and
#                                       live_ui stages. Unset: the image is built from
#                                       cmd/lotan-server/Dockerfile with LOTAN_RC_SERVER_BIN (a linux
#                                       static binary, as the release's lotan-server-<version>-linux-<arch>
#                                       asset) as the one file of the build context.
#
# Exit 0: every requested stage passed. Exit 1: a stage failed. Exit 2: usage or missing prerequisite.
# Exit 124: the budget ran out.
set -euo pipefail

readonly DOLT_VERSION=2.8.6
readonly BD_VERSION=1.3.4
readonly PG_IMAGE=postgres:19-alpine
readonly REPO_NAME=org/app
readonly REPO_PATH=/api/v1/repos/org%2Fapp
readonly ALL_STAGES=(tools pg_upgrade pg_downgrade pg_concurrent dolt_bd cli_upgrade live_ui fake_forge golden_tier_a)
# Advisory stages are reported but never fail the run or its verdict.
readonly ADVISORY_STAGES=(pg_downgrade)
readonly MAX_BUDGET=1200

die() { echo "rc_sandbox: $1" >&2; exit 2; }
log() { echo "rc_sandbox[$((SECONDS - started))s]: $*" >&2; }

# ---- arguments and environment ----------------------------------------------------------------
requested=()
while [ $# -gt 0 ]; do
  case "$1" in
    --stage)
      [ $# -ge 2 ] || die "--stage needs a stage name"
      known=0
      for s in "${ALL_STAGES[@]}"; do [ "$s" = "$2" ] && known=1; done
      [ "$known" = 1 ] || die "unknown stage '$2' (stages: ${ALL_STAGES[*]})"
      requested+=("$2")
      shift 2
      ;;
    -h | --help) sed -n '2,/^set -euo/p' "$0" | sed '$d'; exit 0 ;;
    *) die "unknown argument '$1'" ;;
  esac
done
full_run=0
if [ ${#requested[@]} -eq 0 ]; then
  requested=("${ALL_STAGES[@]}")
  full_run=1
fi

: "${LOTAN_RC_BIN:?LOTAN_RC_BIN is required}"
: "${LOTAN_RC_SERVER_BIN:?LOTAN_RC_SERVER_BIN is required}"
[ -x "$LOTAN_RC_BIN" ] || die "LOTAN_RC_BIN '$LOTAN_RC_BIN' is not an executable file"
[ -x "$LOTAN_RC_SERVER_BIN" ] || die "LOTAN_RC_SERVER_BIN '$LOTAN_RC_SERVER_BIN' is not an executable file"
LOTAN_RC_BIN=$(readlink -f "$LOTAN_RC_BIN")
LOTAN_RC_SERVER_BIN=$(readlink -f "$LOTAN_RC_SERVER_BIN")
repo_root=$(git rev-parse --show-toplevel 2>/dev/null) || die "run it from inside the repository checkout of the RC commit"
rc_sha=${LOTAN_RC_SHA:-$(git -C "$repo_root" rev-parse HEAD)}
rc_version=${LOTAN_RC_VERSION:-$("$LOTAN_RC_SERVER_BIN" --version)}
export LOTAN_RC_BIN LOTAN_RC_SERVER_BIN
export LOTAN_RC_VERSION="$rc_version" LOTAN_RC_SHA="$rc_sha"

budget=${LOTAN_RC_SANDBOX_BUDGET_SECONDS:-$MAX_BUDGET}
[[ $budget =~ ^[0-9]+$ ]] || die "LOTAN_RC_SANDBOX_BUDGET_SECONDS '$budget' is not a number"
if [ "$budget" -gt "$MAX_BUDGET" ] || [ "$budget" -lt 1 ]; then die "budget $budget is outside 1..$MAX_BUDGET seconds"; fi

orig_home=$HOME
orig_pwd=$PWD
prev_version=${LOTAN_RC_PREV_VERSION:-}
work=${LOTAN_RC_SANDBOX_DIR:-$(mktemp -d "${TMPDIR:-/tmp}/lotan-rc-sandbox-XXXXXX")}
mkdir -p "$work"
work=$(cd "$work" && pwd -P)
run_id=$(basename "$work")
started=$SECONDS
stages_tsv=$work/stages.tsv
: > "$stages_tsv"
mkdir -p "$work/home" "$work/bin"
export HOME="$work/home"
export DO_NOT_TRACK=1
# Hermetic: no ambient tracker, Dolt or lotan settings (a developer's BEADS_DOLT_SERVER_TLS or
# LOTAN_SERVER_* must not steer the sandbox's own servers). Only LOTAN_RC_* is the sandbox's input.
while IFS= read -r name; do
  case "$name" in LOTAN_RC_*) ;; BEADS_* | BD_* | DOLT_* | LOTAN_*) unset "$name" ;; *) ;; esac
done < <(compgen -e)
# The sandbox only ever talks to loopback servers it started itself.
export NO_PROXY=127.0.0.1,localhost no_proxy=127.0.0.1,localhost

# ---- cleanup, budget -------------------------------------------------------------------------
# Stages run in subshells, so what must outlive one lives in files: the process groups and containers
# to clean up, the Postgres endpoint, the downloaded v(N-1) binaries.
pids_file=$work/pids
containers_file=$work/containers
images_file=$work/images
: > "$pids_file"
: > "$containers_file"
: > "$images_file"
cleanup_done=0
cleanup() {
  [ "$cleanup_done" = 0 ] || return 0
  cleanup_done=1
  local pid c
  while read -r pid; do
    [ -z "$pid" ] || kill -TERM -- "-$pid" 2>/dev/null || kill -TERM "$pid" 2>/dev/null || true
  done < "$pids_file"
  while read -r c; do
    [ -z "$c" ] || docker rm -f "$c" >/dev/null 2>&1 || true
  done < "$containers_file"
  while read -r c; do
    [ -z "$c" ] || docker rmi -f "$c" >/dev/null 2>&1 || true
  done < "$images_file"
  sleep 0.3
  while read -r pid; do
    [ -z "$pid" ] || kill -KILL -- "-$pid" 2>/dev/null || kill -KILL "$pid" 2>/dev/null || true
  done < "$pids_file"
  if [ "${LOTAN_RC_SANDBOX_KEEP:-0}" != 1 ]; then rm -rf "$work"; else log "kept $work"; fi
}
stage_pid=
current_stage=
on_budget() {
  budget_hit=1
  log "budget of ${budget}s exhausted"
  trap - TERM
  if [ -n "$stage_pid" ]; then kill -TERM -- "-$stage_pid" 2>/dev/null || kill -TERM "$stage_pid" 2>/dev/null || true; fi
  if [ -n "$current_stage" ]; then printf '%s\tfailed\t%d\tbudget exhausted mid-stage\n' "$current_stage" $(((SECONDS - started) * 1000)) >> "$stages_tsv"; fi
  write_report
  cleanup
  exit 124
}
budget_hit=0
trap cleanup EXIT
trap on_budget TERM

remaining() { echo $((budget - (SECONDS - started))); }

# ---- report ----------------------------------------------------------------------------------
write_report() {
  if [ -f "$work/prev.env" ]; then read -r prev_version _ < "$work/prev.env"; fi
  local out=${LOTAN_RC_SANDBOX_REPORT:-}
  if [ -z "$out" ] && [ "$full_run" = 1 ]; then out=$orig_pwd/lotan-rc-sandbox-report.json; fi
  [ -n "$out" ] || return 0
  python3 - "$stages_tsv" "$out" "$rc_version" "$rc_sha" "$prev_version" "$full_run" "$budget_hit" "$((SECONDS - started))" "$budget" \
    "${#ALL_STAGES[@]}" "${ADVISORY_STAGES[*]}" <<'PY' || true
import json, sys
tsv, out, rc_version, rc_sha, prev, full, budget_hit, elapsed, budget, total, advisory = sys.argv[1:12]
advisory = set(advisory.split())
stages = []
for line in open(tsv, encoding="utf-8"):
    name, status, ms, detail = (line.rstrip("\n").split("\t", 3) + ["", "", "", ""])[:4]
    stages.append({"name": name, "status": status, "duration_ms": int(ms or 0), "detail": detail})
failed = [s for s in stages if s["status"] != "passed" and s["name"] not in advisory]
complete = full == "1" and budget_hit == "0" and len(stages) == int(total)
verdict = "failed" if failed or budget_hit == "1" else ("passed" if complete else "partial")
# The database rollback is proven only by a passing pg_downgrade stage in this run.
proven = any(s["name"] == "pg_downgrade" and s["status"] == "passed" for s in stages)
doc = {
    "schema": "lotan.release.sandbox/v1",
    "rc_version": rc_version,
    "head_sha": rc_sha,
    "prev_version": prev,
    "complete": complete,
    "verdict": verdict,
    "database_rollback": "proven" if proven else "unproven",
    "elapsed_s": int(elapsed),
    "budget_s": int(budget),
    "stages": stages,
}
with open(out, "w", encoding="utf-8") as f:
    json.dump(doc, f, indent=2)
    f.write("\n")
print(f"rc_sandbox: report {out}: verdict {verdict}", file=sys.stderr)
PY
}

# ---- generic helpers -------------------------------------------------------------------------
need() { command -v "$1" >/dev/null 2>&1 || die "$1 is required but not on PATH"; }

# json PATH: reads JSON from stdin, prints the value at a dotted path (lists indexed by number).
json() {
  python3 -c '
import json, sys
v = json.load(sys.stdin)
for part in sys.argv[1].split("."):
    if part == "":
        continue
    v = v[int(part)] if isinstance(v, list) else v.get(part)
    if v is None:
        break
print("" if v is None else (v if isinstance(v, str) else json.dumps(v)))
' "$1"
}

# wait_for SECONDS DESCRIPTION COMMAND...: polls COMMAND until it succeeds.
wait_for() {
  local secs=$1 what=$2
  shift 2
  local deadline=$((SECONDS + secs))
  while ! "$@" >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$deadline" ] || { echo "timed out after ${secs}s waiting for $what" >&2; return 1; }
    [ "$(remaining)" -gt 0 ] || { echo "budget exhausted waiting for $what" >&2; return 1; }
    sleep 0.5
  done
}

# spawn LOGFILE COMMAND...: runs COMMAND in the background in its own session and process group,
# recorded for cleanup, and sets SPAWNED.
spawn() {
  local logfile=$1
  shift
  setsid "$@" >"$logfile" 2>&1 &
  SPAWNED=$!
  echo "$SPAWNED" >> "$pids_file"
}

# stop_pid PID: stops a spawned process group, escalating from TERM to KILL.
stop_pid() {
  kill -TERM -- "-$1" 2>/dev/null || kill -TERM "$1" 2>/dev/null || true
  local i
  for i in 1 2 3 4 5 6 7 8 9 10; do
    kill -0 "$1" 2>/dev/null || return 0
    sleep 0.3
  done
  kill -KILL -- "-$1" 2>/dev/null || kill -KILL "$1" 2>/dev/null || true
}

free_port() {
  python3 -c 'import socket; s = socket.socket(); s.bind(("127.0.0.1", 0)); print(s.getsockname()[1])'
}

# ---- lotan-server helpers --------------------------------------------------------------------
# launch_server NAME BIN DSN [extra flags...]: starts BIN serve in $work/NAME and sets SRV_* ; call
# server_ready afterwards (separately, so several servers can start at the same moment).
launch_server() {
  local name=$1 bin=$2 dsn=$3
  shift 3
  local dir=$work/$name
  mkdir -p "$dir"
  chmod 700 "$dir"
  SRV_NAME=$name SRV_LOG=$dir/server.log SRV_TOKEN_FILE=$dir/token
  spawn "$SRV_LOG" "$bin" serve --listen 127.0.0.1:0 --token-file "$SRV_TOKEN_FILE" \
    --db-dsn "$dsn" --workspace-dir "$dir/workspaces" "$@"
  SRV_PID=$SPAWNED
}

# server_ready: waits for the server launched last (SRV_*) to listen and answer /healthz 200.
server_ready() {
  local addr=
  local i
  for i in $(seq 1 120); do
    addr=$(sed -n 's/.*listening on \([^ ]*\).*/\1/p' "$SRV_LOG" 2>/dev/null | head -n 1)
    [ -z "$addr" ] || break
    kill -0 "$SRV_PID" 2>/dev/null || { echo "$SRV_NAME exited before listening:" >&2; tail -n 30 "$SRV_LOG" >&2; return 1; }
    sleep 0.25
  done
  [ -n "$addr" ] || { echo "$SRV_NAME never listened:" >&2; tail -n 30 "$SRV_LOG" >&2; return 1; }
  SRV_ADDR=$addr SRV_URL=http://$addr
  local code=
  for i in $(seq 1 120); do
    code=$(curl -s -o /dev/null -m 5 -w '%{http_code}' "$SRV_URL/healthz" || true)
    [ "$code" != 200 ] || break
    kill -0 "$SRV_PID" 2>/dev/null || { echo "$SRV_NAME exited before /healthz:" >&2; tail -n 30 "$SRV_LOG" >&2; return 1; }
    sleep 0.25
  done
  [ "$code" = 200 ] || { echo "$SRV_NAME /healthz answered '$code'" >&2; return 1; }
  SRV_TOKEN=$(tr -d '\n' < "$SRV_TOKEN_FILE")
}

# api METHOD PATH [JSON]: an admin request to the current server; prints the body, fails on non-2xx.
api() {
  local method=$1 path=$2 body=${3:-}
  if [ -n "$body" ]; then
    curl -fsS -m 20 -X "$method" -H "Authorization: Bearer $SRV_TOKEN" -H 'Content-Type: application/json' \
      --data "$body" "$SRV_URL$path"
  else
    curl -fsS -m 20 -X "$method" -H "Authorization: Bearer $SRV_TOKEN" "$SRV_URL$path"
  fi
}

# repo_listed: the current server lists $REPO_NAME among its hub repositories.
repo_listed() {
  api GET /api/v1/repos | python3 -c '
import json, sys
repos = json.load(sys.stdin).get("repos") or []
sys.exit(0 if any(r.get("hubRepoId") == sys.argv[1] for r in repos) else 1)
' "$REPO_NAME"
}

# wait_repo_ready: /healthz answers before the dispatcher has synced the --repos-config entries (it does
# that asynchronously, after the listener is up), so a repo-scoped call right after server_ready races
# it: SQL seeded against hub_repos hits its foreign key, an API call 404s. Poll until the repo is listed.
wait_repo_ready() {
  wait_for 60 "$SRV_NAME to list $REPO_NAME (the async repo sync)" repo_listed \
    || { echo "$SRV_NAME never listed $REPO_NAME" >&2; tail -n 30 "$SRV_LOG" >&2; return 1; }
}

# The distroless lotan-server container the RC runs in (design 7.1/7.2). The image is built once per run
# from cmd/lotan-server/Dockerfile with the RC server binary as the build context's only file (the same
# shape .config/mise/scripts/lotan-server-image.sh and ci.yml's server-image job use), unless
# LOTAN_RC_SERVER_IMAGE names one. Stages run in subshells, so the tag lives in a file.
rc_image=
ensure_rc_image() {
  need docker
  if [ -n "${LOTAN_RC_SERVER_IMAGE:-}" ]; then rc_image=$LOTAN_RC_SERVER_IMAGE; return 0; fi
  if [ -s "$work/image.env" ]; then read -r rc_image < "$work/image.env"; return 0; fi
  [ "$(uname -s)" = Linux ] || { echo "the RC server image needs a linux lotan-server binary (host is $(uname -s))" >&2; return 1; }
  local ctx=$work/image-ctx tag=lotan-rc-server:$run_id
  mkdir -p "$ctx"
  install -m 0755 "$LOTAN_RC_SERVER_BIN" "$ctx/lotan-server"
  docker build -q --file "$repo_root/cmd/lotan-server/Dockerfile" -t "$tag" "$ctx" >/dev/null \
    || { echo "building the RC lotan-server image from cmd/lotan-server/Dockerfile failed" >&2; return 1; }
  echo "$tag" >> "$images_file"
  echo "$tag" > "$work/image.env"
  rc_image=$tag
}

# launch_rc_container NAME DSN REPOS_FILE [extra flags...]: starts the RC lotan-server container the way
# ci.yml's server-image job does (--read-only --cap-drop=ALL, tmpfs /tmp and workspaces, HOME unset), on
# the host network so it reaches the Postgres container's published port and the host reaches it. Sets
# SRV_* like launch_server (SRV_PID is the foreground `docker run` client, which forwards signals); call
# server_ready afterwards. The container runs as the invoking user (the image's 65532 cannot own the
# 0600 token file the host must read back), with no-new-privileges added to the contract; the bind mount
# is relabelled (:z) so an SELinux host lets the container user write the token file.
launch_rc_container() {
  local name=$1 dsn=$2 repos=$3
  shift 3
  ensure_rc_image
  local dir=$work/$name cname=lotan-rc-$run_id-$name
  mkdir -p "$dir"
  chmod 700 "$dir"
  cp "$repos" "$dir/repos.toml"
  chmod 600 "$dir/repos.toml"
  echo "$cname" >> "$containers_file"
  SRV_NAME=$name SRV_LOG=$dir/server.log SRV_TOKEN_FILE=$dir/token
  spawn "$SRV_LOG" docker run --rm --name "$cname" --network host --user "$(id -u):$(id -g)" \
    --read-only --cap-drop=ALL --security-opt no-new-privileges \
    --tmpfs /tmp:rw,noexec,nosuid,mode=1777 --tmpfs /var/lib/lotan/workspaces:rw,noexec,nosuid,mode=1777 \
    -e HOME= -v "$dir:/rc:rw,z" "$rc_image" serve --listen 127.0.0.1:0 --token-file /rc/token \
    --db-dsn "$dsn" --workspace-dir /var/lib/lotan/workspaces --repos-config /rc/repos.toml "$@"
  SRV_PID=$SPAWNED
}

# json_has JSON_ARRAY_KEY FIELD VALUE: stdin holds a JSON object; succeeds when its array KEY has an
# element whose FIELD equals VALUE.
json_has() {
  python3 -c '
import json, sys
rows = json.load(sys.stdin).get(sys.argv[1]) or []
sys.exit(0 if any(str(r.get(sys.argv[2])) == sys.argv[3] for r in rows) else 1)
' "$1" "$2" "$3"
}

# assert_seeded_via_api WHO: every row pg_upgrade seeded with SQL reads back through WHO's API (the store
# parses each row's timestamps on read, so a row written in a layout it cannot parse fails here).
assert_seeded_via_api() {
  local who=$1
  seeded_reads "$REPO_PATH/drains" drains beadId app-seed-1 || { echo "$who: the seeded drain app-seed-1 is not readable through the API: $SEEDED_OUT" >&2; return 1; }
  seeded_reads '/api/v1/leases?state=all' leases leaseId lease-seed-1 || { echo "$who: the seeded lease lease-seed-1 is not readable through the API: $SEEDED_OUT" >&2; return 1; }
  seeded_reads '/api/v1/approvals?hub_repo_id=org%2Fapp' approvals approvalId appr-seed-1 || { echo "$who: the seeded approval appr-seed-1 is not readable through the API: $SEEDED_OUT" >&2; return 1; }
  seeded_reads '/api/v1/release-prs?repo=org%2Fapp' releasePrs prNumber 7 || { echo "$who: the seeded release PR #7 is not readable through the API: $SEEDED_OUT" >&2; return 1; }
  seeded_reads "$REPO_PATH/release-train" "" "" "" 'rc sandbox seed' || { echo "$who: the seeded release hold is not readable through the API: $SEEDED_OUT" >&2; return 1; }
}

# seed_rows DB: through the current server (SRV_*) and SQL, seeds one row of each table the upgrade and
# downgrade stages check: two worker tokens, a release hold, a drain, a lease, an approval and a release PR.
seed_rows() {
  local db=$1
  api POST /api/v1/tokens "{\"name\":\"w-seed-1\",\"repos\":[\"$REPO_NAME\"]}" >/dev/null
  api POST /api/v1/tokens "{\"name\":\"w-seed-2\",\"repos\":[\"$REPO_NAME\"]}" >/dev/null
  api POST "$REPO_PATH/release-train/holds" '{"releaseHold":true,"reason":"rc sandbox seed"}' >/dev/null
  pg_sql "$db" "
    INSERT INTO hub_drains (hub_repo_id, bead_id, kind, rank, set_by, set_at)
      VALUES ('$REPO_NAME', 'app-seed-1', 'bead', 1, 'rc-sandbox', '2026-01-01T00:00:00.000000000Z');
    INSERT INTO hub_leases (lease_id, hub_repo_id, bead_id, worker_client_id, worker_session_id, fencing_token, state, claimed_at, expires_at, updated_at)
      VALUES ('lease-seed-1', '$REPO_NAME', 'app-seed-0', 'w-seed', 's-seed', 1, 'released', '2026-01-01T00:00:00.000000000Z', '2026-01-01T00:05:00.000000000Z', '2026-01-01T00:05:00.000000000Z');
    INSERT INTO hub_approvals (approval_id, hub_repo_id, kind, target_ref, summary, status, created_at)
      VALUES ('appr-seed-1', '$REPO_NAME', 'deploy', 'app-seed-1', 'rc sandbox seed', 'pending', '2026-01-01T00:00:00.000000000Z');
    INSERT INTO hub_release_prs (hub_repo_id, pr_number, head_ref, state, first_seen_at, updated_at)
      VALUES ('$REPO_NAME', 7, 'release-please--branches--main', 'awaiting_ci', '2026-01-01T00:00:00.000000000Z', '2026-01-01T00:00:00.000000000Z');" >/dev/null
}

# seeded_reads PATH KEY FIELD VALUE [SUBSTRING]: GETs PATH (sets SEEDED_OUT to the body) and succeeds when
# the body's array KEY has an element whose FIELD equals VALUE, or, with an empty KEY, holds SUBSTRING.
seeded_reads() {
  SEEDED_OUT=$(api GET "$1") || return 1
  if [ -z "$2" ]; then
    [[ $SEEDED_OUT == *"$5"* ]]
  else
    json_has "$2" "$3" "$4" <<< "$SEEDED_OUT"
  fi
}

write_repos_config() { # FILE DOLT_PORT
  cat > "$1" <<EOF
[[repos]]
repo_name = "$REPO_NAME"
dolt_host = "127.0.0.1"
dolt_port = $2
dolt_database = "app"
EOF
  chmod 600 "$1"
}

# ---- Postgres --------------------------------------------------------------------------------
PG_CID=
PG_PORT=
start_postgres() {
  if [ -f "$work/pg.env" ]; then
    read -r PG_CID PG_PORT < "$work/pg.env"
    return 0
  fi
  need docker
  PG_CID=$(docker run -d --rm --label "lotan-rc-sandbox=$run_id" -e POSTGRES_USER=lotan -e POSTGRES_PASSWORD=lotan-rc \
    -e POSTGRES_DB=postgres -p 127.0.0.1::5432 "$PG_IMAGE")
  echo "$PG_CID" >> "$containers_file"
  PG_PORT=$(docker port "$PG_CID" 5432/tcp | head -n 1 | sed 's/.*://')
  [ -n "$PG_PORT" ] || { echo "no published Postgres port" >&2; return 1; }
  # The image's entrypoint runs a throwaway server first and then restarts: ready is the second time.
  local deadline=$((SECONDS + 90))
  until [ "$(docker logs "$PG_CID" 2>&1 | grep -c 'ready to accept connections')" -ge 2 ] \
    && docker exec "$PG_CID" pg_isready -U lotan -d postgres >/dev/null 2>&1; do
    [ "$SECONDS" -lt "$deadline" ] || { echo "Postgres never became ready" >&2; return 1; }
    sleep 0.5
  done
  echo "$PG_CID $PG_PORT" > "$work/pg.env"
}
pg_sql() { # DB SQL
  docker exec -i "$PG_CID" psql -U lotan -d "$1" -v ON_ERROR_STOP=1 -tA -c "$2"
}
pg_createdb() {
  pg_sql postgres "CREATE DATABASE $1" >/dev/null
}
pg_dsn() { echo "postgres://lotan:lotan-rc@127.0.0.1:$PG_PORT/$1?sslmode=disable"; }

# ---- pinned tools ----------------------------------------------------------------------------
tools_bin=
# tools_marker_ok FILE: the marker exists and records exactly the pinned versions, so a marker left by
# a run with other pins is never trusted.
tools_marker_ok() {
  [ -f "$1" ] && [ "$(cat "$1")" = "dolt=$DOLT_VERSION bd=$BD_VERSION" ]
}
ensure_tools() {
  # Reuse tools an earlier stage (or the process that ran this stage) verified: the marker file is
  # written only after the checksums matched.
  if tools_marker_ok "$work/tools/bin/.lotan-rc-tools-verified"; then
    tools_bin=$work/tools/bin
    export PATH="$tools_bin:$PATH"
    return 0
  fi
  local bdpath dir
  bdpath=$(command -v bd 2>/dev/null || true)
  if [ -n "$bdpath" ]; then
    dir=$(dirname "$bdpath")
    if tools_marker_ok "$dir/.lotan-rc-tools-verified" && [ -x "$dir/dolt" ]; then tools_bin=$dir; return 0; fi
  fi
  need curl
  need tar
  need sha256sum
  local arch dolt_sha bd_sha
  case "$(uname -m)" in
    x86_64)
      arch=amd64
      dolt_sha=869924ec6a47681cef5d722015cb11e89582909fae6ea5b7403d445eadcd56d8
      bd_sha=175c26904bde3ff9168d2282ff6b56f17b17f60c22fa5acb3dacc9fb3465303a
      ;;
    aarch64 | arm64)
      arch=arm64
      dolt_sha=9e646f6c552ac5d9118d86bf758b6db3abd6279dcced5613ebf628cdfa3c1a6d
      bd_sha=f4ee6eb3ec79bb2d7eb9d717c73efbcb6fa763cc70f726b4d055b72afdd68ad5
      ;;
    *) echo "no pinned dolt/bd for $(uname -m)" >&2; return 1 ;;
  esac
  local cache=${LOTAN_RC_TOOLS_CACHE:-$work/tools-cache}
  mkdir -p "$cache" "$work/tools/bin"
  local dolt_tgz=$cache/dolt-$DOLT_VERSION-linux-$arch.tar.gz bd_tgz=$cache/beads-$BD_VERSION-linux-$arch.tar.gz
  fetch() { # URL FILE SHA
    if [ -f "$2" ] && printf '%s  %s\n' "$3" "$2" | sha256sum -c --status - 2>/dev/null; then return 0; fi
    curl -fsSL -m 300 -o "$2" "$1"
    printf '%s  %s\n' "$3" "$2" | sha256sum -c - >&2 || { rm -f "$2"; echo "checksum mismatch for $1" >&2; return 1; }
  }
  fetch "https://github.com/dolthub/dolt/releases/download/v$DOLT_VERSION/dolt-linux-$arch.tar.gz" "$dolt_tgz" "$dolt_sha"
  fetch "https://github.com/gastownhall/beads/releases/download/v$BD_VERSION/beads_${BD_VERSION}_linux_$arch.tar.gz" "$bd_tgz" "$bd_sha"
  tar -xzf "$dolt_tgz" -C "$work/tools"
  tar -xzf "$bd_tgz" -C "$work/tools/bin" bd
  install -m 0755 "$work/tools/dolt-linux-$arch/bin/dolt" "$work/tools/bin/dolt"
  local got
  # From $work: bd looks for a tracker upward from the current directory and may warn about it.
  got=$(cd "$work" && "$work/tools/bin/bd" version 2>&1 || true)
  [[ $got == *"bd version $BD_VERSION "* ]] || { echo "bd reports '$got', want $BD_VERSION" >&2; return 1; }
  got=$(cd "$work" && "$work/tools/bin/dolt" version 2>&1 || true)
  [[ $got == *"dolt version $DOLT_VERSION"* ]] || { echo "dolt reports '$got', want $DOLT_VERSION" >&2; return 1; }
  echo "dolt=$DOLT_VERSION bd=$BD_VERSION" > "$work/tools/bin/.lotan-rc-tools-verified"
  tools_bin=$work/tools/bin
  export PATH="$tools_bin:$PATH"
}

# ---- the previous stable release -------------------------------------------------------------
prev_bin=${LOTAN_RC_PREV_BIN:-}
prev_server_bin=${LOTAN_RC_PREV_SERVER_BIN:-}
ensure_prev() {
  if [ -f "$work/prev.env" ]; then
    read -r prev_version prev_bin prev_server_bin < "$work/prev.env"
    return 0
  fi
  if [ -n "$prev_bin" ] && [ -n "$prev_server_bin" ]; then
    [ -x "$prev_bin" ] && [ -x "$prev_server_bin" ] || { echo "LOTAN_RC_PREV_BIN / LOTAN_RC_PREV_SERVER_BIN are not executable" >&2; return 1; }
    prev_bin=$(readlink -f "$prev_bin")
    prev_server_bin=$(readlink -f "$prev_server_bin")
    [ -n "$prev_version" ] || prev_version=$("$prev_server_bin" --version)
    echo "$prev_version $prev_bin $prev_server_bin" > "$work/prev.env"
    return 0
  fi
  need gh
  : "${CI_REPO:?CI_REPO is required to download the previous stable release}"
  local arch
  case "$(uname -m)" in x86_64) arch=amd64 ;; aarch64 | arm64) arch=arm64 ;; *) echo "unsupported arch" >&2; return 1 ;; esac
  if [ -z "$prev_version" ]; then
    prev_version=$(gh api --paginate "repos/$CI_REPO/releases" --jq '.[] | select(.prerelease == false and .draft == false) | .tag_name' \
      | sed -n 's/^v\([0-9][0-9]*[.][0-9][0-9]*[.][0-9][0-9]*\)$/\1/p' | sort -V | tail -n 1)
  fi
  [[ $prev_version =~ ^[0-9]+[.][0-9]+[.][0-9]+$ ]] || { echo "previous stable version '$prev_version' is not X.Y.Z" >&2; return 1; }
  local dir=$work/prev bin
  mkdir -p "$dir"
  for bin in lotan lotan-server; do
    local asset=$bin-$prev_version-linux-$arch
    gh release download "v$prev_version" --repo "$CI_REPO" --pattern "$asset" --pattern "$asset.sha256" --dir "$dir" --clobber
    # The sidecar proves transport integrity: exactly one "<64-hex>  <asset>" line naming the asset.
    awk -v a="$asset" 'NF == 2 && $1 ~ /^[0-9a-f]{64}$/ && $2 == a { n++ } END { exit n == 1 ? 0 : 1 }' "$dir/$asset.sha256" \
      || { echo "$asset.sha256 is not a single well-formed checksum line" >&2; return 1; }
    (cd "$dir" && sha256sum -c --strict "$asset.sha256") >&2
    chmod 0755 "$dir/$asset"
  done
  prev_bin=$dir/lotan-$prev_version-linux-$arch
  prev_server_bin=$dir/lotan-server-$prev_version-linux-$arch
  echo "$prev_version $prev_bin $prev_server_bin" > "$work/prev.env"
}

# ---- stages ----------------------------------------------------------------------------------
stage_tools() {
  ensure_tools
  log "dolt $DOLT_VERSION and bd $BD_VERSION verified in $tools_bin"
}

stage_pg_upgrade() {
  ensure_prev
  start_postgres
  pg_createdb lotan_rc_upgrade
  local dsn
  dsn=$(pg_dsn lotan_rc_upgrade)
  local repos=$work/repos.toml
  write_repos_config "$repos" 1

  # v(N-1) initializes and seeds the database.
  launch_server hub-prev "$prev_server_bin" "$dsn" --repos-config "$repos"
  server_ready
  wait_repo_ready
  seed_rows lotan_rc_upgrade
  # The hubstore timestamp layout is fixed-width with nine fractional digits; the seeded rows above use
  # it, and must read back through the v(N-1) server's own API before the upgrade.
  assert_seeded_via_api "v$prev_version"
  local seeded="hub_repos hub_drains hub_leases hub_tokens hub_approvals hub_release_train hub_release_prs"
  local table
  declare -A before=()
  for table in $seeded; do
    before[$table]=$(pg_sql lotan_rc_upgrade "SELECT count(*) FROM $table")
    [ "${before[$table]}" -ge 1 ] || { echo "seeding left $table empty on v$prev_version" >&2; return 1; }
  done
  local prev_schema
  prev_schema=$(pg_sql lotan_rc_upgrade "SELECT max(version) FROM schema_migrations")
  local all_tables
  all_tables=$(pg_sql lotan_rc_upgrade "SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND tablename LIKE 'hub\_%' ORDER BY 1")
  declare -A all_before=()
  for table in $all_tables; do all_before[$table]=$(pg_sql lotan_rc_upgrade "SELECT count(*) FROM $table"); done
  stop_pid "$SRV_PID"

  # The RC server takes the same database over.
  launch_rc_container hub-rc "$dsn" "$repos"
  server_ready
  wait_repo_ready
  local rc_schema
  rc_schema=$(pg_sql lotan_rc_upgrade "SELECT max(version) FROM schema_migrations")
  [ "$rc_schema" -ge "$prev_schema" ] || { echo "schema version went backwards: $prev_schema -> $rc_schema" >&2; return 1; }
  if [ -n "${LOTAN_RC_EXPECT_SCHEMA_VERSION:-}" ] && [ "$rc_schema" != "$LOTAN_RC_EXPECT_SCHEMA_VERSION" ]; then
    echo "RC migrated to schema $rc_schema, want $LOTAN_RC_EXPECT_SCHEMA_VERSION" >&2
    return 1
  fi
  local dup
  dup=$(pg_sql lotan_rc_upgrade "SELECT count(*) - count(DISTINCT version) FROM schema_migrations")
  [ "$dup" = 0 ] || { echo "schema_migrations holds duplicate versions" >&2; return 1; }
  ! grep -Eiq 'panic|migrat[a-z]* (failed|error)' "$SRV_LOG" || { echo "the RC server logged a migration failure:" >&2; tail -n 30 "$SRV_LOG" >&2; return 1; }
  for table in "${!all_before[@]}"; do
    local after
    after=$(pg_sql lotan_rc_upgrade "SELECT count(*) FROM $table")
    [ "$after" -ge "${all_before[$table]}" ] || { echo "$table lost rows: ${all_before[$table]} -> $after" >&2; return 1; }
  done
  for table in $seeded; do
    local after
    after=$(pg_sql lotan_rc_upgrade "SELECT count(*) FROM $table")
    [ "$after" -ge "${before[$table]}" ] || { echo "seeded table $table lost rows: ${before[$table]} -> $after" >&2; return 1; }
  done
  # The tokens minted on v(N-1) answer through the RC server's API.
  local names
  names=$(api GET /api/v1/tokens | python3 -c 'import json,sys; print(" ".join(sorted(t["name"] for t in json.load(sys.stdin).get("tokens", []))))')
  [ "$names" = "w-seed-1 w-seed-2" ] || { echo "tokens after the upgrade: '$names', want 'w-seed-1 w-seed-2'" >&2; return 1; }
  assert_seeded_via_api "the RC server container"
  stop_pid "$SRV_PID"
  log "postgres v$prev_version (schema $prev_schema) -> RC container (schema $rc_schema): clean, all ${#all_before[@]} hub tables kept their rows, seeded rows readable through the API"
}

# hub_table_counts DB: prints "<table> <rows>" for every hub_* table of DB, sorted.
hub_table_counts() {
  local db=$1 table
  for table in $(pg_sql "$db" "SELECT tablename FROM pg_tables WHERE schemaname = 'public' AND tablename LIKE 'hub\_%' ORDER BY 1"); do
    echo "$table $(pg_sql "$db" "SELECT count(*) FROM $table")"
  done
}

# rows_kept WHO BEFORE AFTER: every table of the BEFORE counts still has at least as many rows in AFTER.
rows_kept() {
  local who=$1 old_counts=$2 new_counts=$3 table n now
  while read -r table n; do
    [ -n "$table" ] || continue
    now=$(awk -v t="$table" '$1 == t { print $2 }' <<< "$new_counts")
    [ -n "$now" ] || { echo "$who: table $table is gone" >&2; return 1; }
    [ "$now" -ge "$n" ] || { echo "$who: $table lost rows: $n -> $now" >&2; return 1; }
  done <<< "$old_counts"
}

# token_names: the sorted token names the current server lists.
token_names() {
  api GET /api/v1/tokens | python3 -c 'import json,sys; print(" ".join(sorted(t["name"] for t in json.load(sys.stdin).get("tokens", []))))'
}

# The database rollback test (supervisor-release-control design §4): a rollback of the server runs the
# previous version on the database the RC already migrated, and a retry runs the RC on it again. Old,
# new, old and new share one database; each start must keep every row and read the others' writes.
stage_pg_downgrade() {
  ensure_prev
  start_postgres
  pg_createdb lotan_rc_downgrade
  local db=lotan_rc_downgrade dsn
  dsn=$(pg_dsn "$db")
  local repos=$work/repos-down.toml
  write_repos_config "$repos" 1
  local counts next schema

  # 1. v(N-1) creates and seeds the database.
  launch_server down-prev-1 "$prev_server_bin" "$dsn" --repos-config "$repos"
  server_ready
  wait_repo_ready
  seed_rows "$db"
  assert_seeded_via_api "v$prev_version (first start)"
  counts=$(hub_table_counts "$db")
  stop_pid "$SRV_PID"

  # 2. The RC migrates it forward and writes a row of its own.
  launch_server down-rc-1 "$LOTAN_RC_SERVER_BIN" "$dsn" --repos-config "$repos"
  server_ready
  wait_repo_ready
  next=$(hub_table_counts "$db")
  rows_kept "the RC (first start)" "$counts" "$next"
  schema=$(pg_sql "$db" "SELECT max(version) FROM schema_migrations")
  api POST /api/v1/tokens "{\"name\":\"w-rc-1\",\"repos\":[\"$REPO_NAME\"]}" >/dev/null
  counts=$(hub_table_counts "$db")
  stop_pid "$SRV_PID"

  # 3. Rolled back: v(N-1) starts on the migrated database, reads every row and writes one.
  launch_server down-prev-2 "$prev_server_bin" "$dsn" --repos-config "$repos"
  server_ready
  wait_repo_ready
  next=$(hub_table_counts "$db")
  rows_kept "v$prev_version on the RC schema" "$counts" "$next"
  assert_seeded_via_api "v$prev_version on the RC schema"
  local names
  names=$(token_names)
  [ "$names" = "w-rc-1 w-seed-1 w-seed-2" ] || { echo "v$prev_version on the RC schema lists tokens '$names', want 'w-rc-1 w-seed-1 w-seed-2'" >&2; return 1; }
  api POST /api/v1/tokens "{\"name\":\"w-prev-2\",\"repos\":[\"$REPO_NAME\"]}" >/dev/null
  counts=$(hub_table_counts "$db")
  ! grep -Eiq 'panic|migrat[a-z]* (failed|error)' "$SRV_LOG" || { echo "v$prev_version logged a failure on the RC schema:" >&2; tail -n 30 "$SRV_LOG" >&2; return 1; }
  stop_pid "$SRV_PID"

  # 4. Retried: the RC starts again, with no migration to repeat and no row lost.
  launch_server down-rc-2 "$LOTAN_RC_SERVER_BIN" "$dsn" --repos-config "$repos"
  server_ready
  wait_repo_ready
  next=$(hub_table_counts "$db")
  rows_kept "the RC (second start)" "$counts" "$next"
  [ "$(pg_sql "$db" "SELECT max(version) FROM schema_migrations")" = "$schema" ] || { echo "the schema version moved on the RC's second start" >&2; return 1; }
  [ "$(pg_sql "$db" "SELECT count(*) - count(DISTINCT version) FROM schema_migrations")" = 0 ] || { echo "schema_migrations holds duplicate versions" >&2; return 1; }
  assert_seeded_via_api "the RC (second start)"
  names=$(token_names)
  [ "$names" = "w-prev-2 w-rc-1 w-seed-1 w-seed-2" ] || { echo "the RC's second start lists tokens '$names', want 'w-prev-2 w-rc-1 w-seed-1 w-seed-2'" >&2; return 1; }
  ! grep -Eiq 'panic|migrat[a-z]* (failed|error)' "$SRV_LOG" || { echo "the RC logged a failure on its second start:" >&2; tail -n 30 "$SRV_LOG" >&2; return 1; }
  stop_pid "$SRV_PID"
  log "database rollback proven: v$prev_version, RC (schema $schema), v$prev_version, RC on one Postgres database, no row lost"
}

stage_pg_concurrent() {
  start_postgres
  local repos=$work/repos-conc.toml
  write_repos_config "$repos" 1
  # The race is timing-dependent, so three fresh databases each get two servers started at once.
  local round db dsn
  for round in 1 2 3; do
    db=lotan_rc_conc_$round
    pg_createdb "$db"
    dsn=$(pg_dsn "$db")
    local logs=() pids=() tokens=() i
    for i in a b; do
      launch_server "conc-$round-$i" "$LOTAN_RC_SERVER_BIN" "$dsn" --repos-config "$repos"
      pids+=("$SRV_PID")
      logs+=("$SRV_LOG")
      tokens+=("$SRV_TOKEN_FILE")
    done
    for i in 0 1; do
      SRV_NAME=conc-$round-$i SRV_PID=${pids[$i]} SRV_LOG=${logs[$i]} SRV_TOKEN_FILE=${tokens[$i]}
      server_ready
    done
    local versions distinct
    versions=$(pg_sql "$db" "SELECT count(*) FROM schema_migrations")
    distinct=$(pg_sql "$db" "SELECT count(DISTINCT version) FROM schema_migrations")
    [ "$versions" = "$distinct" ] && [ "$versions" -ge 1 ] || { echo "$db: schema_migrations has $versions rows, $distinct distinct versions" >&2; return 1; }
    for i in 0 1; do
      if grep -Eiq 'duplicate key|pg_type_typname_nsp_index|schema_migrations' "${logs[$i]}"; then
        echo "server $i hit the migration race in round $round:" >&2
        tail -n 20 "${logs[$i]}" >&2
        return 1
      fi
      stop_pid "${pids[$i]}"
    done
  done
  log "two RC servers started at once on a fresh Postgres schema, three times: all healthy, every migration recorded once"
}

# bd_json ARGS...: runs bd in the sandbox repo.
bd_in_repo() { (cd "$work/repo" && bd "$@"); }

stage_dolt_bd() {
  ensure_tools
  need git
  mkdir -p "$work/dolt"
  (cd "$work/dolt" && dolt config --global --add user.name "Lotan RC Sandbox" >/dev/null && dolt config --global --add user.email "rc-sandbox@lotan.invalid" >/dev/null)
  local dolt_port
  dolt_port=$(free_port)
  spawn "$work/dolt.log" bash -c "cd '$work/dolt' && exec dolt sql-server --host 127.0.0.1 --port $dolt_port"
  local dolt_pid=$SPAWNED
  wait_for 60 "dolt sql-server" bash -c "exec 3<>/dev/tcp/127.0.0.1/$dolt_port" || { tail -n 20 "$work/dolt.log" >&2; return 1; }

  # The repository: a git checkout with a remote that names owner/repo, tracked in the shared Dolt.
  local repo=$work/repo
  mkdir -p "$repo" "$work/origin.git"
  git init -q --bare "$work/origin.git"
  git -C "$repo" init -q -b main
  git -C "$repo" config user.name "Lotan RC Sandbox"
  git -C "$repo" config user.email "rc-sandbox@lotan.invalid"
  git -C "$repo" remote add origin "$work/origin.git"
  git -C "$repo" remote add hub "git@example.com:$REPO_NAME.git"
  bd_in_repo metrics off >/dev/null 2>&1 || true
  bd_in_repo init --server --external --server-host 127.0.0.1 --server-port "$dolt_port" --prefix app \
    --non-interactive --skip-agents --skip-hooks --quiet
  mkdir -p "$HOME/.lotan/user-assets/.lotan/adapters"
  cat > "$HOME/.lotan/user-assets/.lotan/adapters/lifecycle.toml" <<'EOF'
[quality_gates]
test = "true"
lint = "true"
format = "true"

[terminal_gate]
default = "commit"
allowed = ["commit"]

[handoff]
default = "branch"
allowed = ["branch"]

[review]
stance = "pragmatic"
rounds = 1

[release]
mode = "none"
allowed = ["none"]

[security_trigger]
tokens = []
prefixes = []
suffixes = []
basenames = []
live_apply_roots = []

[[package_owners]]
persona = "senior-engineer"
engineer_tier = "senior"
paths = []
EOF
  # bd init (1.3.x) commits .beads/ and .gitignore itself; commit whatever it left staged, if anything.
  git -C "$repo" add -A
  git -C "$repo" diff --cached --quiet || git -C "$repo" commit -q -m "shared tracker"
  git -C "$repo" rev-parse -q --verify HEAD >/dev/null || { echo "bd init left no commit to push" >&2; return 1; }
  git -C "$repo" push -q origin main

  # An epic, a child and a caused-by edge, read back through the real bd.
  local epic child bug
  epic=$(bd_in_repo create "rc epic" -t epic -p 1 --json | json id)
  child=$(bd_in_repo create "rc child" -p 1 --parent "$epic" --json | json id)
  bug=$(bd_in_repo create "rc caused-by bug" -t bug -p 1 --json | json id)
  [ -n "$epic" ] && [ -n "$child" ] && [ -n "$bug" ] || { echo "bd create returned no ids" >&2; return 1; }
  bd_in_repo dep add "$bug" "$epic" --type caused-by >/dev/null
  local edges
  edges=$(bd_in_repo show "$bug" --json)
  [[ $edges == *"$epic"* && $edges == *caused-by* ]] || { echo "the caused-by edge $bug -> $epic is not readable through bd: $edges" >&2; return 1; }
  # The bead the hub will dispatch.
  local bead
  bead=$(bd_in_repo create "rc dispatch" -p 1 --json | json id)
  [ -n "$bead" ] || { echo "bd create returned no id" >&2; return 1; }

  # The RC server over that Dolt, strict worker auth, a short lease TTL so heartbeats show.
  local repos=$work/repos-dolt.toml
  write_repos_config "$repos" "$dolt_port"
  LOTAN_SERVER_DOLT_USER=root launch_server hub-dolt "$LOTAN_RC_SERVER_BIN" "$work/hub-dolt.sqlite" \
    --strict-worker-auth --repos-config "$repos" --dispatch-interval 200ms --lease-ttl 12s
  server_ready
  wait_repo_ready
  local worker_token
  worker_token=$(api POST /api/v1/tokens "{\"name\":\"w1\",\"repos\":[\"$REPO_NAME\"]}" | json token)
  [ -n "$worker_token" ] || { echo "no worker token minted" >&2; return 1; }
  printf '%s\n' "$worker_token" > "$work/worker.token"
  chmod 600 "$work/worker.token"

  # The agent (named pi: the [worker] command must name it) holds the pane until released, then closes
  # its bead with the real bd and exits.
  local agent_dir=$work/agent
  mkdir -p "$agent_dir"
  cat > "$agent_dir/pi" <<EOF
#!/bin/sh
echo start >> '$agent_dir/starts'
while [ ! -e '$agent_dir/finish' ]; do sleep 0.2; done
exec bd close '$bead'
EOF
  chmod 755 "$agent_dir/pi"
  mkdir -p "$HOME/.lotan"
  chmod 700 "$HOME/.lotan"
  cat > "$HOME/.lotan/config.toml" <<EOF
[tracker]
shape = "server"
server_host = "127.0.0.1"
server_port = $dolt_port

[multiplexer]
backend = "headless"

[zellij]
max_panes = 1

[server]
enabled = true
address = "$SRV_ADDR"
token_file = "$work/worker.token"
mode = "worker"

[worker]
command = ["$agent_dir/pi"]
EOF
  chmod 600 "$HOME/.lotan/config.toml"
  pushd "$repo" >/dev/null
  spawn "$work/loop.log" "$LOTAN_RC_BIN" loop --no-reload --interval 1
  popd >/dev/null
  local loop_pid=$SPAWNED
  # shellcheck disable=SC2329 # invoked through wait_for
  worker_registered() { local c; c=$(api GET /api/v1/clients) && [[ $c =~ \"mode\":\ *\"worker\" ]]; }
  wait_for 60 "the worker loop to register" worker_registered || { tail -n 30 "$work/loop.log" >&2; return 1; }

  # leases: prints "<fencing>|<state>|<reason>|<lease id>" for every lease of the bead, oldest first.
  leases() {
    api GET '/api/v1/leases?state=all' | python3 -c '
import json, sys
bead = sys.argv[1]
rows = [l for l in json.load(sys.stdin).get("leases", []) if l.get("beadId") == bead]
for l in sorted(rows, key=lambda l: int(l.get("fencingToken", 0))):
    print("%s|%s|%s|%s" % (l.get("fencingToken", 0), l.get("state", ""), l.get("releaseReason", ""), l.get("leaseId", "")))
' "$bead"
  }
  # active_lease: prints "<fencing>|<lease id>" of the bead's active lease, nothing when there is none.
  active_lease() {
    leases | awk -F'|' '$2 == "active" { f = $1; id = $4 } END { if (f != "") print f "|" id }'
  }
  # shellcheck disable=SC2329 # invoked through wait_for
  has_active_lease() { [ -n "$(active_lease)" ]; }

  # Phase 1: the hub dispatches the drained bead and the worker claims it.
  api POST "$REPO_PATH/drains" "{\"beadId\":\"$bead\"}" >/dev/null
  wait_for 60 "a lease of $bead to become active" has_active_lease \
    || { echo "the bead was never leased: $(leases | tr '\n' ' ')" >&2; tail -n 30 "$work/loop.log" "$SRV_LOG" >&2; return 1; }
  local status
  status=$(bd_in_repo show "$bead" --json | python3 -c 'import json,sys; d=json.load(sys.stdin); d=d[0] if isinstance(d,list) else d; print(d.get("status",""), d.get("assignee",""))')
  [ "$status" = "in_progress lotan-hub" ] || { echo "with a live lease bd shows '$status', want 'in_progress lotan-hub'" >&2; return 1; }

  # Phase 2, heartbeat: the 12s lease outlives its TTL only because the worker keeps renewing it.
  local before after lease_id
  before=$(active_lease)
  sleep 15
  after=$(active_lease)
  [ -n "$after" ] && [ "$after" = "$before" ] || { echo "the live lease did not survive its TTL: before '$before', after '$after'" >&2; return 1; }

  # Phase 3, a hub release of a live lease (lotan-wyzs): releasing it must hand the bead back so the
  # re-dispatch claim is not refused; a release that left assignee=lotan-hub behind refused every claim.
  lease_id=${after#*|}
  api POST "/api/v1/leases/$lease_id/abort" '{"reason":"rc sandbox release"}' >/dev/null
  # shellcheck disable=SC2329 # invoked through wait_for
  re_leased() { local now; now=$(active_lease); [ -n "$now" ] && [ "$now" != "$after" ]; }
  wait_for 60 "$bead to be leased again after the hub released it" re_leased \
    || { echo "the bead was not re-leased after the hub released it: $(leases | tr '\n' ' ')" >&2; tail -n 30 "$SRV_LOG" >&2; return 1; }

  # The agent closes it; the hub sees it done and nothing is left claimed.
  : > "$agent_dir/finish"
  # shellcheck disable=SC2329 # invoked through wait_for
  bead_closed() { local b; b=$(bd_in_repo show "$bead" --json) && [[ $b =~ \"status\":\ *\"closed\" ]]; }
  wait_for 60 "$bead to be closed" bead_closed || { echo "$bead was not closed by the agent" >&2; return 1; }
  # shellcheck disable=SC2329 # invoked through wait_for
  none_active() { [ -z "$(active_lease)" ]; }
  wait_for 60 "the lease of $bead to be released" none_active || { echo "a lease of $bead stayed active after it closed: $(leases | tr '\n' ' ')" >&2; return 1; }
  local stale
  stale=$(bd_in_repo list --status in_progress --json | python3 -c 'import json,sys; print(len(json.load(sys.stdin)))')
  [ "$stale" = 0 ] || { echo "$stale bead(s) still in_progress with a stale assignee after the lease cycle" >&2; return 1; }

  kill_headless_panes
  stop_pid "$loop_pid"
  stop_pid "$SRV_PID"
  stop_pid "$dolt_pid"
  log "dolt $DOLT_VERSION + bd $BD_VERSION: lease claimed, renewed past its TTL, released by the hub and re-leased, bead closed, no stale assignee"
}

# kill_headless_panes: a headless pane runs in its own session, out of the loop's process group.
kill_headless_panes() {
  local f pid
  for f in "$HOME"/.lotan/repos/*/state/headless/panes.json; do
    [ -f "$f" ] || continue
    for pid in $(python3 -c 'import json,sys; print(" ".join(str(p.get("pid","")) for p in json.load(open(sys.argv[1])).get("panes", [])))' "$f" 2>/dev/null); do
      [ "${pid:-0}" -gt 1 ] 2>/dev/null && kill -KILL "-$pid" 2>/dev/null || true
    done
  done
}

stage_cli_upgrade() {
  ensure_prev
  need git
  local cli_home=$work/cli-home cli_repo=$work/cli-repo
  mkdir -p "$cli_home" "$cli_repo"
  git -C "$cli_repo" init -q -b main
  git -C "$cli_repo" config user.name "Lotan RC Sandbox"
  git -C "$cli_repo" config user.email "rc-sandbox@lotan.invalid"
  git -C "$cli_repo" commit -q --allow-empty -m init
  local bin_dir=$cli_home/.local/bin
  mkdir -p "$bin_dir"
  local lotan_env=(env "HOME=$cli_home" "XDG_STATE_HOME=$cli_home/.local/state" "XDG_CONFIG_HOME=$cli_home/.config" DO_NOT_TRACK=1)

  # run_cli DESCRIPTION COMMAND...: runs a lotan command quietly; its output is shown only when it fails.
  run_cli() {
    local what=$1 out
    shift
    if ! out=$(cd "$cli_repo" && "${lotan_env[@]}" "$@" 2>&1); then
      printf '%s\n' "$out" | tail -n 40 >&2
      echo "$what failed" >&2
      return 1
    fi
    CLI_OUT=$out
  }

  # v(N-1) is the installed binary and installs the user assets.
  install -m 0755 "$prev_bin" "$bin_dir/lotan"
  run_cli "v$prev_version installing its user assets" "$bin_dir/lotan" init --user --yes
  run_cli "v$prev_version verifying its own assets" "$bin_dir/lotan" verify --user

  # The upgrade: the RC binary takes the install's place and reconciles the assets.
  install -m 0755 "$LOTAN_RC_BIN" "$bin_dir/lotan"
  run_cli "the RC lotan reconciling the v$prev_version asset install" "$bin_dir/lotan" update --assets-only --user
  run_cli "lotan verify --user after the upgrade" "$bin_dir/lotan" verify --user
  run_cli "lotan --json status after the upgrade" "$bin_dir/lotan" --json status
  printf '%s' "$CLI_OUT" | python3 -c 'import json,sys; json.load(sys.stdin)' || { echo "lotan --json status printed no JSON" >&2; return 1; }
  run_cli "lotan --json config after the upgrade" "$bin_dir/lotan" --json config
  printf '%s' "$CLI_OUT" | python3 -c 'import json,sys; json.load(sys.stdin)' || { echo "lotan --json config printed no JSON" >&2; return 1; }

  # Rollback drill: the pre-upgrade snapshot, when the upgrade took one, still matches its own digests.
  local snap=$cli_home/.local/state/lotan/rollback
  if [ -d "$snap" ] && [ -n "$(find "$snap" -type f -print -quit)" ]; then
    local sums
    sums=$(find "$snap" -type f -name '*.sha256' | wc -l)
    if [ "$sums" -gt 0 ]; then
      while IFS= read -r f; do (cd "$(dirname "$f")" && sha256sum -c --quiet "$(basename "$f")") || { echo "rollback snapshot digest mismatch: $f" >&2; return 1; }; done \
        < <(find "$snap" -type f -name '*.sha256')
    fi
  fi
  log "lotan v$prev_version -> $rc_version: assets reconciled, verify --user, status --json and config --json pass"
}

stage_live_ui() {
  need mise
  need python3
  start_postgres
  pg_createdb lotan_rc_ui
  local repos=$work/repos-ui.toml
  write_repos_config "$repos" 1
  # The suite's write journey creates a release plan, which the hub refuses (409
  # release-pipeline-disabled) unless the trusted --supervisor-config enables [release_pipeline]; that
  # in turn needs a server forge, here the loopback fake forge. Both files go in the container's /rc.
  write_fake_forge
  local forge_port_file=$work/forge-ui.port dir=$work/hub-ui
  spawn "$work/forge-ui.log" python3 "$work/fake_forge.py" "$work/forge-ui-requests.jsonl" "$forge_port_file"
  wait_for 20 "the fake forge to listen" test -s "$forge_port_file"
  mkdir -p "$dir"
  chmod 700 "$dir"
  printf 'fake-forge-token\n' > "$dir/forge.token"
  printf '[release_pipeline]\nenabled = true\n' > "$dir/supervisor.toml"
  chmod 600 "$dir/forge.token" "$dir/supervisor.toml"
  launch_rc_container hub-ui "$(pg_dsn lotan_rc_ui)" "$repos" --supervisor-config /rc/supervisor.toml \
    --forge-api-url "http://127.0.0.1:$(cat "$forge_port_file")" --forge-token-file /rc/forge.token --forge-host github.com
  server_ready
  wait_repo_ready
  # The suite needs a browser; mise and node live in the invoking user's home, not the sandbox's.
  if [ "${LOTAN_RC_SKIP_PLAYWRIGHT_SETUP:-0}" != 1 ]; then
    (cd "$repo_root" && HOME=$orig_home timeout "$(remaining)" mise run hubui:verify:setup) >&2
  fi
  (cd "$repo_root" && HOME=$orig_home HUBUI_LIVE_BASE_URL="$SRV_URL" HUBUI_LIVE_TOKEN="$SRV_TOKEN" \
    timeout "$(remaining)" mise run hubui:verify:live) >&2
  stop_pid "$SRV_PID"
  log "live Playwright suite passed against the RC distroless lotan-server container on Postgres"
}

write_fake_forge() {
  cat > "$work/fake_forge.py" <<'PY'
"""A loopback fake GitHub REST API for the RC sandbox: every answer carries X-RateLimit-Remaining: 10
(under the client's low-water mark) and a reset a few seconds out, and a conditional GET with a matching
ETag answers 304. Each request is appended to the log as one JSON line."""
import json
import sys
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

ETAG = 'W/"rc-sandbox-pulls-1"'
log_path, port_path = sys.argv[1], sys.argv[2]


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_):
        return

    def do_GET(self):
        conditional = self.headers.get("If-None-Match")
        status = 404
        if self.path.split("?")[0] == "/repos/org/app/pulls":
            status = 304 if conditional == ETAG else 200
        with open(log_path, "a", encoding="utf-8") as f:
            f.write(json.dumps({"method": "GET", "path": self.path, "if_none_match": conditional, "status": status}) + "\n")
        body = b"[]" if status == 200 else (b"" if status == 304 else b'{"message":"Not Found"}')
        self.send_response(status)
        self.send_header("X-RateLimit-Limit", "5000")
        self.send_header("X-RateLimit-Remaining", "10")
        self.send_header("X-RateLimit-Reset", str(int(time.time()) + 6))
        if status != 404:
            self.send_header("ETag", ETAG)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", "0" if status == 304 else str(len(body)))
        self.end_headers()
        if status != 304:
            self.wfile.write(body)


srv = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
with open(port_path, "w", encoding="utf-8") as f:
    f.write(str(srv.server_address[1]))
srv.serve_forever()
PY
}

stage_fake_forge() {
  need python3
  write_fake_forge
  local forge_log=$work/forge-requests.jsonl forge_port_file=$work/forge.port
  : > "$forge_log"
  spawn "$work/forge.log" python3 "$work/fake_forge.py" "$forge_log" "$forge_port_file"
  wait_for 20 "the fake forge to listen" test -s "$forge_port_file"
  local forge_port
  forge_port=$(cat "$forge_port_file")
  printf 'fake-forge-token\n' > "$work/forge.token"
  chmod 600 "$work/forge.token"
  local repos=$work/repos-forge.toml
  write_repos_config "$repos" 1
  launch_server hub-forge "$LOTAN_RC_SERVER_BIN" "$work/hub-forge.sqlite" --repos-config "$repos" \
    --forge-api-url "http://127.0.0.1:$forge_port" --forge-token-file "$work/forge.token" --forge-host github.com
  server_ready
  wait_repo_ready

  forge_requests() { wc -l < "$forge_log" | tr -d ' '; }
  prs_status() { curl -s -o /dev/null -m 20 -w '%{http_code}' -H "Authorization: Bearer $SRV_TOKEN" "$SRV_URL$REPO_PATH/prs"; }

  local code
  code=$(prs_status)
  [ "$code" = 200 ] || { echo "first PR list answered $code, want 200" >&2; tail -n 20 "$SRV_LOG" >&2; return 1; }
  local first
  first=$(forge_requests)
  [ "$first" -ge 1 ] || { echo "the RC server never reached the fake forge" >&2; return 1; }
  # Remaining: 10 is under the low-water mark, so the server must stop calling until the reset.
  local i
  for i in $(seq 1 25); do prs_status >/dev/null; done
  local burst
  burst=$(forge_requests)
  [ "$burst" = "$first" ] || { echo "the RC server sent $((burst - first)) more requests while the forge said Remaining: 10; it must back off" >&2; return 1; }
  curl -fsS -m 10 "$SRV_URL/healthz" >/dev/null || { echo "the RC server is unhealthy after the burst" >&2; return 1; }
  # After the reset it revalidates with its cached ETag instead of re-reading the list.
  sleep 8
  code=$(prs_status)
  [ "$code" = 200 ] || { echo "PR list after the backoff answered $code, want 200 (served from the ETag cache)" >&2; return 1; }
  grep -q '"status": 304' "$forge_log" || { echo "no 304 Not Modified revalidation reached the forge:" >&2; cat "$forge_log" >&2; return 1; }
  stop_pid "$SRV_PID"
  log "fake forge: backed off after Remaining: 10 ($first request, 25 hub calls held), revalidated with If-None-Match -> 304"
}

stage_golden_tier_a() {
  # The replays that drive Dolt and bd (lotan-wyzs) find the verified pinned tools on PATH.
  ensure_tools
  local warm=(./internal/scheduler ./internal/hubsupervisor ./internal/supervisorrun ./internal/supervisorflows)
  # A fresh checkout (CI) lacks the generated files these packages embed.
  if [ ! -f "$repo_root/internal/payload/payload.tar.gz" ]; then
    (cd "$repo_root" && HOME=$orig_home timeout "$(remaining)" mise run go:generate) >&2
  fi
  # Compile the replay's test packages once, so the five-minute replay cap is spent replaying.
  (cd "$repo_root" && HOME=$orig_home timeout "$(remaining)" go test -count=1 -run '^$' "${warm[@]}") >&2
  local cap=300
  if [ "$(remaining)" -lt "$cap" ]; then cap=$(remaining); fi
  [ "$cap" -gt 0 ] || { echo "no budget left for the Tier A replay" >&2; return 1; }
  # The golden runner gives each replay a scrubbed environment: a scratch HOME and no MISE_* variables,
  # only PATH and a few others pass through. A mise shim on that PATH (mise-action puts the shims first in
  # CI) then refuses the checkout's mise.toml as untrusted, and would not find the installs under the
  # scratch HOME either. Put the active tools' real install directories first on PATH instead, so go,
  # python3, node and docker resolve without mise, in the replay and in the sandbox stages it runs nested.
  local tool_path=
  if command -v mise >/dev/null 2>&1; then
    tool_path=$(cd "$repo_root" && HOME=$orig_home mise bin-paths | paste -sd: -) \
      || { echo "mise bin-paths failed: the replays cannot reach the pinned tools without mise" >&2; return 1; }
  fi
  local report=$work/golden-tier-a.json
  (cd "$repo_root" && PATH="${tool_path:+$tool_path:}$PATH" GOCACHE="${GOCACHE:-$(HOME=$orig_home go env GOCACHE)}" GOMODCACHE="${GOMODCACHE:-$(HOME=$orig_home go env GOMODCACHE)}" \
    timeout "$cap" "$LOTAN_RC_BIN" --json release golden run --tier deterministic \
    --rc-bin "$LOTAN_RC_BIN" --rc-server-bin "$LOTAN_RC_SERVER_BIN" --timeout 5m) > "$report" \
    || { cat "$report" >&2; echo "Tier A golden replay failed" >&2; return 1; }
  local verdict
  verdict=$(json status < "$report")
  [ "$verdict" = passed ] || { cat "$report" >&2; echo "Tier A golden replay status '$verdict'" >&2; return 1; }
  log "golden tier A: $(json passed < "$report")/$(json tasks_total < "$report") replays passed"
}

# ---- driver ----------------------------------------------------------------------------------
need curl
need python3
need git

# A watchdog ends the run when the budget is gone, whatever a stage is blocked on.
spawn /dev/null bash -c "sleep $budget; kill -TERM $$"
failed=0
for stage in "${requested[@]}"; do
  if [ "$(remaining)" -le 0 ]; then
    printf '%s\tfailed\t0\tbudget exhausted before the stage started\n' "$stage" >> "$stages_tsv"
    failed=1
    continue
  fi
  log "stage $stage"
  current_stage=$stage
  t0=$SECONDS
  # A background subshell, waited on, so the budget watchdog's TERM interrupts the wait at once.
  ( set -euo pipefail; "stage_$stage" ) &
  stage_pid=$!
  if wait "$stage_pid"; then
    printf '%s\tpassed\t%d\t\n' "$stage" $(((SECONDS - t0) * 1000)) >> "$stages_tsv"
  elif [[ " ${ADVISORY_STAGES[*]} " == *" $stage "* ]]; then
    printf '%s\tfailed\t%d\tadvisory: see the log above; the database rollback stays unproven\n' "$stage" $(((SECONDS - t0) * 1000)) >> "$stages_tsv"
    log "advisory stage $stage failed: the database rollback stays unproven"
  else
    printf '%s\tfailed\t%d\tsee the log above\n' "$stage" $(((SECONDS - t0) * 1000)) >> "$stages_tsv"
    log "stage $stage FAILED"
    failed=1
  fi
done

stage_pid=
current_stage=
write_report
if [ "$failed" = 1 ]; then exit 1; fi
if [ "$full_run" = 1 ]; then
  log "RC sandbox passed in $((SECONDS - started))s of ${budget}s"
else
  log "requested stages passed (a partial run does not qualify an RC)"
fi
