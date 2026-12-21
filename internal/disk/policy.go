// Two-tier free-space and inode pressure policy with recovery hysteresis.

package disk

import (
	"fmt"
	"math"
	"strings"

	"github.com/tehomio/lotan/internal/config"
)

// GiB is one gibibyte in bytes.
const GiB uint64 = 1024 * 1024 * 1024

// PressureTier classifies overall disk pressure across monitored mounts.
type PressureTier string

const (
	// TierOK indicates all monitored mounts are above soft and hard floors.
	TierOK PressureTier = "ok"
	// TierSoft indicates at least one mount breached the soft floor.
	TierSoft PressureTier = "soft"
	// TierHard indicates at least one mount breached the hard floor or a
	// previous hard hold has not yet cleared hysteresis.
	TierHard PressureTier = "hard"
)

// MountEval is the policy evaluation for a single monitored mount.
type MountEval struct {
	Mount              MountInfo `json:"mount"`
	SoftByteFloor      uint64    `json:"soft_byte_floor"`
	HardByteFloor      uint64    `json:"hard_byte_floor"`
	EffHysteresisBytes uint64    `json:"eff_hysteresis_bytes"`
	SoftTriggered      bool      `json:"soft_triggered"`
	HardTriggered      bool      `json:"hard_triggered"`
	ClearEligible      bool      `json:"clear_eligible"`
	Reason             string    `json:"reason,omitempty"`
}

// PolicyDecision summarizes the two-tier hysteresis evaluation across all
// monitored mounts.
type PolicyDecision struct {
	Tier         PressureTier `json:"tier"`
	HoldActive   bool         `json:"hold_active"`
	SoftPressure bool         `json:"soft_pressure"`
	HardPressure bool         `json:"hard_pressure"`
	Reason       string       `json:"reason,omitempty"`
	Mounts       []MountEval  `json:"mounts"`
}

// Evaluate evaluates every monitored mount against cfg's soft/hard byte and
// inode floors and applies recovery hysteresis when prevHold is true.
func Evaluate(mounts []MountInfo, cfg config.Disk, prevHold bool) PolicyDecision {
	dec := PolicyDecision{
		Tier:   TierOK,
		Mounts: make([]MountEval, 0, len(mounts)),
	}

	allClear := true
	var hardReasons, hystReasons, softReasons []string

	for _, m := range mounts {
		ev := evaluateMount(m, cfg)
		dec.Mounts = append(dec.Mounts, ev)
		if ev.HardTriggered {
			dec.HardPressure = true
			hardReasons = append(hardReasons, ev.Reason)
		}
		if ev.SoftTriggered {
			dec.SoftPressure = true
			if !ev.HardTriggered {
				softReasons = append(softReasons, ev.Reason)
			}
		}
		if !ev.ClearEligible {
			allClear = false
			if !ev.HardTriggered && prevHold {
				hystReasons = append(hystReasons, formatHysteresisReason(m, ev, cfg))
			}
		}
	}

	switch {
	case dec.HardPressure:
		dec.HoldActive = true
		dec.Tier = TierHard
		dec.Reason = strings.Join(hardReasons, "; ")
	case prevHold && !allClear:
		dec.HoldActive = true
		dec.Tier = TierHard
		if len(hystReasons) > 0 {
			dec.Reason = strings.Join(hystReasons, "; ")
		} else {
			dec.Reason = "disk hold awaiting recovery hysteresis"
		}
	case dec.SoftPressure:
		dec.HoldActive = false
		dec.Tier = TierSoft
		dec.Reason = strings.Join(softReasons, "; ")
	default:
		dec.HoldActive = false
		dec.Tier = TierOK
	}

	return dec
}

func evaluateMount(m MountInfo, cfg config.Disk) MountEval {
	softFloor := effectiveByteFloor(m.TotalBytes, cfg.SoftMinFreeGiB, cfg.SoftMinFreePercent)
	hardFloor := effectiveByteFloor(m.TotalBytes, cfg.HardMinFreeGiB, cfg.HardMinFreePercent)
	effHyst := effectiveHysteresisBytes(m.TotalBytes, softFloor, hardFloor, cfg.RecoveryHysteresisGiB)
	effInodeHyst := effectiveHysteresisInode(cfg.SoftMinFreeInodePercent, cfg.HardMinFreeInodePercent, cfg.RecoveryHysteresisInodePercent)

	ev := MountEval{
		Mount:              m,
		SoftByteFloor:      softFloor,
		HardByteFloor:      hardFloor,
		EffHysteresisBytes: effHyst,
	}

	freeInodePct := m.FreeInodePercent()
	hardByte := hardFloor > 0 && m.AvailBytes < hardFloor
	hardInode := cfg.HardMinFreeInodePercent > 0 && m.InodesMeasured && freeInodePct < cfg.HardMinFreeInodePercent
	ev.HardTriggered = hardByte || hardInode

	softByte := softFloor > 0 && m.AvailBytes < softFloor
	softInode := cfg.SoftMinFreeInodePercent > 0 && m.InodesMeasured && freeInodePct < cfg.SoftMinFreeInodePercent
	ev.SoftTriggered = softByte || softInode

	clearByte := hardFloor == 0 || m.AvailBytes >= addUint64Sat(hardFloor, effHyst)
	clearInode := cfg.HardMinFreeInodePercent == 0 || !m.InodesMeasured || freeInodePct >= cfg.HardMinFreeInodePercent+effInodeHyst
	ev.ClearEligible = clearByte && clearInode

	label := mountLabel(m)
	switch {
	case hardByte && hardInode:
		ev.Reason = fmt.Sprintf("disk hard floor on %s: %.2f GiB free (< %.2f GiB) and %.1f%% free inodes (< %.1f%%)",
			label, bytesToGiB(m.AvailBytes), bytesToGiB(hardFloor), freeInodePct, cfg.HardMinFreeInodePercent)
	case hardByte:
		ev.Reason = fmt.Sprintf("disk hard floor on %s: %.2f GiB free (< %.2f GiB)",
			label, bytesToGiB(m.AvailBytes), bytesToGiB(hardFloor))
	case hardInode:
		ev.Reason = fmt.Sprintf("disk hard inode floor on %s: %.1f%% free inodes (< %.1f%%)",
			label, freeInodePct, cfg.HardMinFreeInodePercent)
	case softByte && softInode:
		ev.Reason = fmt.Sprintf("disk soft floor on %s: %.2f GiB free (< %.2f GiB) and %.1f%% free inodes (< %.1f%%)",
			label, bytesToGiB(m.AvailBytes), bytesToGiB(softFloor), freeInodePct, cfg.SoftMinFreeInodePercent)
	case softByte:
		ev.Reason = fmt.Sprintf("disk soft floor on %s: %.2f GiB free (< %.2f GiB)",
			label, bytesToGiB(m.AvailBytes), bytesToGiB(softFloor))
	case softInode:
		ev.Reason = fmt.Sprintf("disk soft inode floor on %s: %.1f%% free inodes (< %.1f%%)",
			label, freeInodePct, cfg.SoftMinFreeInodePercent)
	}
	return ev
}

func formatHysteresisReason(m MountInfo, ev MountEval, cfg config.Disk) string {
	label := mountLabel(m)
	clearTarget := addUint64Sat(ev.HardByteFloor, ev.EffHysteresisBytes)
	if ev.HardByteFloor > 0 && m.AvailBytes < clearTarget {
		return fmt.Sprintf("disk hold hysteresis on %s: %.2f GiB free (< %.2f GiB clear threshold)",
			label, bytesToGiB(m.AvailBytes), bytesToGiB(clearTarget))
	}
	effInodeHyst := effectiveHysteresisInode(cfg.SoftMinFreeInodePercent, cfg.HardMinFreeInodePercent, cfg.RecoveryHysteresisInodePercent)
	return fmt.Sprintf("disk hold inode hysteresis on %s: %.1f%% free inodes (< %.1f%% clear threshold)",
		label, m.FreeInodePercent(), cfg.HardMinFreeInodePercent+effInodeHyst)
}

func mountLabel(m MountInfo) string {
	if m.Role != "" {
		return m.Role
	}
	if m.Path != "" {
		return m.Path
	}
	return fmt.Sprintf("dev:%d", m.Device)
}

func effectiveByteFloor(totalBytes uint64, floorGiB, floorPercent float64) uint64 {
	var gibBytes, pctBytes uint64
	if floorGiB > 0 {
		gibBytes = gibToUint64(floorGiB)
	}
	if floorPercent > 0 && totalBytes > 0 {
		pctBytes = uint64(math.Round(float64(totalBytes) * floorPercent / 100.0))
	}
	return minPositiveUint64(gibBytes, pctBytes)
}

func effectiveHysteresisBytes(totalBytes, softFloor, hardFloor uint64, hysteresisGiB float64) uint64 {
	if hardFloor == 0 || hysteresisGiB <= 0 {
		return 0
	}
	eff := gibToUint64(hysteresisGiB)
	var room uint64
	switch {
	case softFloor > 0:
		if softFloor > hardFloor {
			room = softFloor - hardFloor
		}
	case totalBytes > hardFloor:
		room = (totalBytes - hardFloor) / 2
	}
	if eff > room {
		eff = room
	}
	if totalBytes > hardFloor {
		if maxRoom := totalBytes - hardFloor; eff > maxRoom {
			eff = maxRoom
		}
	} else {
		eff = 0
	}
	return eff
}

func effectiveHysteresisInode(softPct, hardPct, hystPct float64) float64 {
	if hardPct <= 0 || hystPct <= 0 {
		return 0
	}
	eff := hystPct
	if softPct > 0 {
		room := max(0.0, softPct-hardPct)
		if eff > room {
			eff = room
		}
	} else {
		room := max(0.0, (100.0-hardPct)/2.0)
		if eff > room {
			eff = room
		}
	}
	if hardPct+eff > 100.0 {
		eff = max(0.0, 100.0-hardPct)
	}
	return eff
}

func minPositiveUint64(a, b uint64) uint64 {
	switch {
	case a > 0 && b > 0:
		return min(a, b)
	case a > 0:
		return a
	default:
		return b
	}
}

func gibToUint64(gib float64) uint64 {
	if gib <= 0 || math.IsNaN(gib) || math.IsInf(gib, 0) {
		return 0
	}
	v := gib * float64(GiB)
	if v >= float64(math.MaxUint64) {
		return math.MaxUint64
	}
	return uint64(math.Round(v))
}

func gibToInt64(gib float64) int64 {
	if gib <= 0 || math.IsNaN(gib) || math.IsInf(gib, 0) {
		return 0
	}
	v := gib * float64(GiB)
	if v >= float64(math.MaxInt64) {
		return math.MaxInt64
	}
	return int64(math.Round(v))
}

func bytesToGiB(b uint64) float64 {
	return float64(b) / float64(GiB)
}

func addUint64Sat(a, b uint64) uint64 {
	if math.MaxUint64-a < b {
		return math.MaxUint64
	}
	return a + b
}
