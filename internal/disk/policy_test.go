package disk

import (
	"testing"

	"github.com/tehomio/lotan/internal/config"
)

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Two-tier disk space and inode guardrails with hysteresis
func TestEvaluateSoftHardAndHysteresis(t *testing.T) {
	cfg := config.DefaultDisk()
	// 500 GiB disk: soft = min(30 GiB, 75 GiB) = 30 GiB; hard = min(15 GiB, 25 GiB) = 15 GiB; hyst = 2 GiB (clear >= 17 GiB).
	mkMount := func(availGiB float64) []MountInfo {
		return []MountInfo{{
			Role:           MountRepo,
			Path:           "/repo",
			Device:         1,
			TotalBytes:     500 * GiB,
			AvailBytes:     uint64(availGiB * float64(GiB)),
			FreeBytes:      uint64(availGiB * float64(GiB)),
			TotalInodes:    1_000_000,
			FreeInodes:     500_000,
			InodesMeasured: true,
		}}
	}

	// Healthy
	dec := Evaluate(mkMount(100), cfg, false)
	if dec.Tier != TierOK || dec.HoldActive || dec.SoftPressure || dec.HardPressure {
		t.Fatalf("healthy eval = %+v, want TierOK", dec)
	}

	// Soft pressure (20 GiB < 30 GiB, > 15 GiB) -> soft reclaim without hold
	dec = Evaluate(mkMount(20), cfg, false)
	if dec.Tier != TierSoft || dec.HoldActive || !dec.SoftPressure || dec.HardPressure {
		t.Fatalf("soft eval = %+v, want TierSoft without hold", dec)
	}

	// Hard pressure (14 GiB < 15 GiB) -> hold active
	dec = Evaluate(mkMount(14), cfg, false)
	if dec.Tier != TierHard || !dec.HoldActive || !dec.HardPressure {
		t.Fatalf("hard eval = %+v, want TierHard with hold", dec)
	}

	// Recovery at 16 GiB (< 15 + 2 GiB hysteresis) -> hold remains active
	dec = Evaluate(mkMount(16), cfg, true)
	if !dec.HoldActive || dec.Tier != TierHard {
		t.Fatalf("hysteresis hold eval at 16 GiB = %+v, want HoldActive=true", dec)
	}

	// Recovery at 17.5 GiB (>= 17 GiB) -> hold clears (still soft because < 30 GiB)
	dec = Evaluate(mkMount(17.5), cfg, true)
	if dec.HoldActive {
		t.Fatalf("recovery eval at 17.5 GiB = %+v, want HoldActive=false", dec)
	}
	if dec.Tier != TierSoft {
		t.Fatalf("recovery eval at 17.5 GiB tier = %q, want soft", dec.Tier)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Two-tier disk space and inode guardrails with hysteresis
func TestEvaluateZeroInodeMountSkipsInodeFloors(t *testing.T) {
	cfg := config.DefaultDisk()
	mounts := []MountInfo{{
		Role:           MountTmp,
		Path:           "/tmp",
		Device:         2,
		TotalBytes:     500 * GiB,
		AvailBytes:     400 * GiB,
		FreeBytes:      400 * GiB,
		TotalInodes:    0,
		FreeInodes:     0,
		InodesMeasured: false,
	}}
	dec := Evaluate(mounts, cfg, false)
	if dec.Tier != TierOK || dec.HoldActive || dec.SoftPressure || dec.HardPressure {
		t.Fatalf("zero-inode eval = %+v, want TierOK", dec)
	}
}

// @spec-ref: openspec/specs/lotan/throttling/disk-and-hygiene/spec.md#Two-tier disk space and inode guardrails with hysteresis
func TestEvaluateInodeHardFloorAndHysteresis(t *testing.T) {
	cfg := config.DefaultDisk()
	mkInode := func(freeInodes uint64) []MountInfo {
		return []MountInfo{{
			Role:           MountState,
			Path:           "/state",
			Device:         3,
			TotalBytes:     500 * GiB,
			AvailBytes:     400 * GiB,
			FreeBytes:      400 * GiB,
			TotalInodes:    1000,
			FreeInodes:     freeInodes,
			InodesMeasured: true,
		}}
	}

	// 4% free inodes < 5% hard floor -> hold
	dec := Evaluate(mkInode(40), cfg, false)
	if !dec.HoldActive || !dec.HardPressure {
		t.Fatalf("4%% inodes = %+v, want HardPressure + HoldActive", dec)
	}
	// 5.5% free inodes < 5% + 1% hysteresis -> stays held
	dec = Evaluate(mkInode(55), cfg, true)
	if !dec.HoldActive {
		t.Fatalf("5.5%% inodes with prevHold = %+v, want HoldActive=true", dec)
	}
	// 6.5% free inodes >= 6% -> clears hold (still soft because < 10%)
	dec = Evaluate(mkInode(65), cfg, true)
	if dec.HoldActive || dec.Tier != TierSoft {
		t.Fatalf("6.5%% inodes with prevHold = %+v, want HoldActive=false, TierSoft", dec)
	}
}

func TestEvaluateSmallVolumeClampsHysteresisToPreventDeadlock(t *testing.T) {
	t.Run("with soft floor enabled", func(t *testing.T) {
		cfg := config.DefaultDisk()
		// 10 GiB volume: soft = 15% = 1.5 GiB, hard = 5% = 0.5 GiB.
		// Default RecoveryHysteresisGiB = 2.0 GiB would exceed softFloor (1.5 GiB),
		// so effective hysteresis must clamp to soft - hard = 1.0 GiB (clear at 1.5 GiB).
		mounts := []MountInfo{{
			Role:           MountTmp,
			Path:           "/tmp",
			Device:         10,
			TotalBytes:     10 * GiB,
			AvailBytes:     gibToUint64(1.6),
			FreeBytes:      gibToUint64(1.6),
			InodesMeasured: false,
		}}
		dec := Evaluate(mounts, cfg, true)
		if dec.HoldActive {
			t.Fatalf("10 GiB volume at 1.6 GiB free = %+v, want hold cleared via clamped hysteresis", dec)
		}
		wantClamp := uint64(1 * GiB)
		if got := dec.Mounts[0].EffHysteresisBytes; got != wantClamp {
			t.Errorf("EffHysteresisBytes = %d, want %d", got, wantClamp)
		}
	})

	t.Run("with soft floor disabled", func(t *testing.T) {
		cfg := config.DefaultDisk()
		cfg.SoftMinFreeGiB = 0
		cfg.SoftMinFreePercent = 0
		cfg.HardMinFreeGiB = 1.0
		cfg.HardMinFreePercent = 0
		cfg.RecoveryHysteresisGiB = 5.0
		// 2 GiB volume, hard = 1 GiB -> clamped hysteresis = (2 - 1)/2 = 0.5 GiB -> clears at 1.6 GiB.
		mounts := []MountInfo{{
			Role:           MountTmp,
			Path:           "/tmp",
			Device:         11,
			TotalBytes:     2 * GiB,
			AvailBytes:     gibToUint64(1.6),
			FreeBytes:      gibToUint64(1.6),
			InodesMeasured: false,
		}}
		dec := Evaluate(mounts, cfg, true)
		if dec.HoldActive {
			t.Fatalf("2 GiB volume at 1.6 GiB free = %+v, want hold cleared via clamped hysteresis", dec)
		}
		wantClamp := GiB / 2
		if got := dec.Mounts[0].EffHysteresisBytes; got != wantClamp {
			t.Errorf("EffHysteresisBytes = %d, want %d", got, wantClamp)
		}
	})
}
