#!/usr/bin/env bash
# Tier A replay of lotan-ymbx (escaped in v0.14.7): deployRegressionEvent derived the defect event id
# from the soak id alone, so one soak reported twice hit hub_defect_events.event_id UNIQUE
# ("defects flow was not told of the rollback"). Two reports of one soak must yield distinct ids.
#
# Writes a throwaway in-package probe into the checkout (the way the golden repo-01 grader does),
# runs it, and removes it again. If the fix changes deployRegressionEvent's signature, update the
# probe; if it dedupes the report on purpose instead, replace the probe with the test that pins that.
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/../../../../.." && pwd -P)
cd "$repo"

probe=internal/hubsupervisor/zz_replay_lotan_ymbx_test.go
trap 'rm -f "$probe"' EXIT
cat > "$probe" <<'GO'
package hubsupervisor

import (
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/hubstore"
)

func TestReplayLotanYmbxEverySoakReportGetsItsOwnEventID(t *testing.T) {
	soak := hubstore.DeploySoak{SoakID: "soak-ymbx", Adapter: "adapter-a", DeploySHA: "ec9bf876573ab5e42d7e563567efb42e712ab727"}
	first := time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)
	a, err := deployRegressionEvent(soak, "post-deploy verification failed", first)
	if err != nil {
		t.Fatal(err)
	}
	b, err := deployRegressionEvent(soak, "post-deploy verification failed", first.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	if a.EventID == "" || a.EventID == b.EventID {
		t.Fatalf("two reports of one soak share event id %q: the second ingest hits hub_defect_events.event_id UNIQUE", a.EventID)
	}
}
GO

log=$(mktemp "${TMPDIR:-/tmp}/lotan-ymbx-replay-XXXXXX")
trap 'rm -f "$probe" "$log"' EXIT
name=TestReplayLotanYmbxEverySoakReportGetsItsOwnEventID
if ! go test -count=1 -v -run "^$name\$" ./internal/hubsupervisor >"$log" 2>&1; then
  tail -n 40 "$log" >&2
  echo "replay FAILED: lotan-ymbx escape is back (or the probe no longer compiles)" >&2
  exit 1
fi
grep -q -- "--- PASS: $name " "$log" || { echo "replay FAILED: lotan-ymbx probe did not run and pass" >&2; exit 1; }
echo "replay ok: lotan-ymbx"
