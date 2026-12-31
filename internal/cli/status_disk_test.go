package cli

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/tehomio/lotan/internal/disk"
)

func statusDiskSnapshot() statusDisk {
	return statusDisk{
		Enabled: true,
		Tier:    string(disk.TierOK),
		Mounts: []statusDiskMount{{
			Roles: []string{"repo", "state"}, Path: "/work", TotalBytes: 500 * gib, AvailBytes: 100 * gib,
			FreePercent: 20, InodesMeasured: true, FreeInodes: 900, TotalInodes: 1000,
		}},
	}
}

// statusDiskLineFor runs `status` with the probe pinned to snapshot and
// returns its disk: line.
func statusDiskLineFor(t *testing.T, snapshot statusDisk) string {
	t.Helper()
	swapStatusDiskProbe(t, snapshot)
	_, globals := worktreesRepoArgs(t, minimalSchedulerTOML)
	code, out, errs := runCapture(t, append(globals, "status")...)
	if code != exitOK || errs != "" {
		t.Fatalf("status code = %d, stderr %q", code, errs)
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "disk:") {
			return line
		}
	}
	t.Fatalf("status printed no disk: line:\n%s", out)
	return ""
}

// @spec-ref: openspec/specs/lotan/cli/release/spec.md#`status` surfaces disk pressure state and warnings
func TestStatusDiskLineHighlightsWarningsAndHold(t *testing.T) {
	healthy := statusDiskLineFor(t, statusDiskSnapshot())
	for _, want := range []string{"disk: ok", "repo+state 100.0 GiB free (20%)", "inodes 90% free"} {
		if !strings.Contains(healthy, want) {
			t.Errorf("healthy line %q lacks %q", healthy, want)
		}
	}

	soft := statusDiskSnapshot()
	soft.Tier, soft.SoftPressure = string(disk.TierSoft), true
	if line := statusDiskLineFor(t, soft); !strings.HasPrefix(line, "disk: SOFT WARNING") {
		t.Errorf("soft line = %q, want a soft warning", line)
	}

	held := statusDiskSnapshot()
	held.Tier, held.HoldActive, held.HoldReason = string(disk.TierHard), true, "repo: 9.0 GiB free < 15.0 GiB hard floor"
	if line := statusDiskLineFor(t, held); !strings.HasPrefix(line, "disk: HOLD") || !strings.Contains(line, "9.0 GiB free < 15.0 GiB hard floor") {
		t.Errorf("hold line = %q, want the hard-floor hold and its reason", line)
	}

	off := statusDiskSnapshot()
	off.Enabled = false
	if line := statusDiskLineFor(t, off); !strings.HasSuffix(line, "[hygiene disabled]") {
		t.Errorf("disabled line = %q, want it marked", line)
	}

	broken := statusDisk{Enabled: true, Error: "disk: probe repo: boom", Mounts: []statusDiskMount{}}
	if line := statusDiskLineFor(t, broken); !strings.Contains(line, "unavailable") || !strings.Contains(line, "boom") {
		t.Errorf("failed-probe line = %q, want it unavailable", line)
	}
}

// TestStatusReportsThePersistedDiskHold drives the production probe: a hold
// recorded in <stateDir>/disk-state.json shows in both renderings whatever
// the host's actual free space is.
// @spec-ref: openspec/specs/lotan/cli/release/spec.md#`status` surfaces disk pressure state and warnings
func TestStatusReportsThePersistedDiskHold(t *testing.T) {
	_, globals := worktreesRepoArgs(t, minimalSchedulerTOML)
	state := globals[3]

	// Before anything is persisted the live probe reports no hold.
	code, out, errs := runCapture(t, append(append([]string{}, globals...), "--json", "status")...)
	if code != exitOK || errs != "" {
		t.Fatalf("pre-hold status --json code = %d, stderr %q", code, errs)
	}
	var pre struct {
		Disk struct {
			HoldActive bool   `json:"hold_active"`
			Mounts     []any  `json:"mounts"`
			Error      string `json:"error"`
		} `json:"disk"`
	}
	if err := json.Unmarshal([]byte(out), &pre); err != nil {
		t.Fatalf("pre-hold stdout is not JSON: %v", err)
	}
	if pre.Disk.Error != "" || pre.Disk.HoldActive || len(pre.Disk.Mounts) == 0 {
		t.Fatalf("pre-hold disk = %+v, want no hold and live mounts", pre.Disk)
	}

	entered := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	if err := disk.SaveState(state, disk.State{HoldActive: true, HoldReason: "repo: below the hard floor", HoldEnteredAt: &entered, Tier: disk.TierHard}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(disk.StatePath(state))
	if err != nil {
		t.Fatal(err)
	}

	code, out, errs = runCapture(t, append(append([]string{}, globals...), "--json", "status")...)
	if code != exitOK || errs != "" {
		t.Fatalf("status --json code = %d, stderr %q", code, errs)
	}
	var doc struct {
		Disk struct {
			HoldActive bool   `json:"hold_active"`
			HoldReason string `json:"hold_reason"`
			Mounts     []struct {
				Roles []string `json:"roles"`
			} `json:"mounts"`
			Error string `json:"error"`
		} `json:"disk"`
	}
	if err := json.Unmarshal([]byte(out), &doc); err != nil {
		t.Fatalf("stdout is not JSON: %v", err)
	}
	if !doc.Disk.HoldActive || doc.Disk.HoldReason != "repo: below the hard floor" || doc.Disk.Error != "" || len(doc.Disk.Mounts) == 0 {
		t.Fatalf("disk = %+v, want the persisted hold with live mounts", doc.Disk)
	}

	_, text, _ := runCapture(t, append(append([]string{}, globals...), "status")...)
	if !strings.Contains(text, "disk: HOLD") {
		t.Errorf("text status lacks the hold on its disk: line:\n%s", text)
	}
	after, err := os.ReadFile(disk.StatePath(state))
	if err != nil || string(after) != string(before) {
		t.Errorf("status rewrote disk-state.json (err %v)", err)
	}
}
