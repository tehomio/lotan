package disk

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestStatFSProbesExistingAndNonExistentAncestor(t *testing.T) {
	dir := t.TempDir()
	info, err := StatFS(dir)
	if err != nil {
		t.Fatalf("StatFS(%s): %v", dir, err)
	}
	if info.TotalBytes == 0 {
		t.Errorf("TotalBytes = 0, want > 0")
	}
	if info.Device == 0 {
		t.Errorf("Device = 0, want non-zero")
	}

	missing := filepath.Join(dir, "not-created-yet", "nested")
	ancestorInfo, err := StatFS(missing)
	if err != nil {
		t.Fatalf("StatFS(%s): %v", missing, err)
	}
	if ancestorInfo.Device != info.Device {
		t.Errorf("ancestor Device = %d, want %d", ancestorInfo.Device, info.Device)
	}
	if ancestorInfo.Path != dir {
		t.Errorf("ancestor Path = %q, want %q", ancestorInfo.Path, dir)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Two-tier disk space and inode guardrails with hysteresis
func TestProbePathsDeduplicatesByDeviceAndMergesRoles(t *testing.T) {
	fake := func(path string) (MountInfo, error) {
		switch path {
		case "/repo", "/state", "/cache":
			return MountInfo{Device: 100, TotalBytes: 100 * GiB, AvailBytes: 50 * GiB, FreeBytes: 50 * GiB}, nil
		case "/tmp":
			return MountInfo{Device: 200, TotalBytes: 10 * GiB, AvailBytes: 8 * GiB, FreeBytes: 8 * GiB, TotalInodes: 0, InodesMeasured: false}, nil
		default:
			return MountInfo{}, os.ErrNotExist
		}
	}

	mounts, err := ProbePaths([]ProbeTarget{
		{Role: MountRepo, Path: "/repo"},
		{Role: MountState, Path: "/state"},
		{Role: MountCache, Path: "/cache"},
		{Role: MountTmp, Path: "/tmp"},
		{Role: "empty", Path: ""},
	}, fake)
	if err != nil {
		t.Fatalf("ProbePaths: %v", err)
	}
	if len(mounts) != 2 {
		t.Fatalf("len(mounts) = %d, want 2: %+v", len(mounts), mounts)
	}
	if mounts[0].Role != MountRepo || !slices.Equal(mounts[0].Roles, []string{MountRepo, MountState, MountCache}) {
		t.Errorf("mounts[0] = role:%q roles:%v, want repo + [repo state cache]", mounts[0].Role, mounts[0].Roles)
	}
	if mounts[1].Role != MountTmp || !slices.Equal(mounts[1].Roles, []string{MountTmp}) {
		t.Errorf("mounts[1] = role:%q roles:%v, want tmp + [tmp]", mounts[1].Role, mounts[1].Roles)
	}
	if mounts[1].InodesMeasured {
		t.Errorf("mounts[1].InodesMeasured = true, want false for zero-inode mount")
	}
	if got := mounts[1].FreeInodePercent(); got != 100 {
		t.Errorf("zero-inode FreeInodePercent = %v, want 100", got)
	}
}
