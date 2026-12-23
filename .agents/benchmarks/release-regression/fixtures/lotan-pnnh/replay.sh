#!/usr/bin/env bash
# Tier A replay of lotan-pnnh (escaped in v0.14.7): approving in the Hub spawned an escalation about
# the approval, stale escalations and pending approvals were never superseded, and CloseoutFlow paged
# the operator for PRs the release train intentionally holds.
#
# Runs the regression tests that pin the fix (#536) against the release candidate's source: the
# checkout this dataset lives in. Every named test must execute and pass; `go test -run` exits 0
# when a name matches nothing, so each one is checked in the verbose output instead.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd -P)
cd "$repo"

tests=(
  TestApprovalDecidedWakeClosesItsEscalationsAndOpensNone
  TestStaleReconcilerClearsWhatNoLongerNeedsAHuman
  TestLevelFlowRunClosesEscalationsItNoLongerReports
  TestTrainHeldEpicPRIsLeftAloneWithoutEscalating
)
pattern="^($(IFS='|'; echo "${tests[*]}"))\$"

log=$(mktemp "${TMPDIR:-/tmp}/lotan-pnnh-replay-XXXXXX")
trap 'rm -f "$log"' EXIT
if ! go test -count=1 -v -run "$pattern" ./internal/supervisorrun ./internal/hubsupervisor ./internal/supervisorflows >"$log" 2>&1; then
  tail -n 60 "$log" >&2
  echo "replay FAILED: lotan-pnnh regression tests failed" >&2
  exit 1
fi
for name in "${tests[@]}"; do
  grep -q -- "--- PASS: $name " "$log" || { echo "replay FAILED: lotan-pnnh regression test $name did not run and pass" >&2; exit 1; }
done
echo "replay ok: lotan-pnnh"
