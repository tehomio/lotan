// Platform-neutral filesystem probing and device-deduplicated mount reporting.

package disk

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

// Bounded mount role labels matching the observability specification.
const (
	MountRepo  = "repo"
	MountState = "state"
	MountCache = "cache"
	MountTmp   = "tmp"
)

// ErrStatFSUnsupported is returned by StatFS on platforms without statfs support.
var ErrStatFSUnsupported = errors.New("disk: statfs unsupported on this platform")

// MountInfo describes free-space and inode capacity for one mounted filesystem.
type MountInfo struct {
	Role           string   `json:"role"`
	Roles          []string `json:"roles,omitempty"`
	Path           string   `json:"path"`
	Device         uint64   `json:"device"`
	TotalBytes     uint64   `json:"total_bytes"`
	AvailBytes     uint64   `json:"avail_bytes"`
	FreeBytes      uint64   `json:"free_bytes"`
	TotalInodes    uint64   `json:"total_inodes"`
	FreeInodes     uint64   `json:"free_inodes"`
	InodesMeasured bool     `json:"inodes_measured"`
}

// FreePercent returns unprivileged available bytes as a percentage of total
// bytes (0..100). Returns 100 when TotalBytes is zero.
func (m MountInfo) FreePercent() float64 {
	if m.TotalBytes == 0 {
		return 100
	}
	return float64(m.AvailBytes) / float64(m.TotalBytes) * 100
}

// UsedPercent returns df-style used percentage: used / (used + avail) * 100.
// Returns 0 when the denominator is zero.
func (m MountInfo) UsedPercent() float64 {
	var used float64
	if m.TotalBytes > m.FreeBytes {
		used = float64(m.TotalBytes - m.FreeBytes)
	}
	denom := used + float64(m.AvailBytes)
	if denom <= 0 {
		return 0
	}
	return used / denom * 100
}

// FreeInodePercent returns free inodes as a percentage of total inodes
// (0..100). Returns 100 when inodes are not measured.
func (m MountInfo) FreeInodePercent() float64 {
	if !m.InodesMeasured || m.TotalInodes == 0 {
		return 100
	}
	return float64(m.FreeInodes) / float64(m.TotalInodes) * 100
}

// ProbeTarget pairs a bounded mount role with a filesystem path to probe.
type ProbeTarget struct {
	Role string
	Path string
}

// StatFSFunc probes filesystem statistics for a single path.
type StatFSFunc func(path string) (MountInfo, error)

// StatFS probes the filesystem containing path. When path does not exist yet,
// StatFS walks up to the nearest existing ancestor directory.
func StatFS(path string) (MountInfo, error) {
	resolved, err := existingAncestor(path)
	if err != nil {
		return MountInfo{}, fmt.Errorf("disk: statfs %s: %w", path, err)
	}
	info, err := statfsPlatform(resolved)
	if err != nil {
		return MountInfo{}, fmt.Errorf("disk: statfs %s: %w", path, err)
	}
	info.Path = resolved
	return info, nil
}

// ProbePaths probes every target with a non-empty Path and deduplicates the
// resulting mounts by Device, preserving first-seen order and merging roles.
func ProbePaths(targets []ProbeTarget, statfs StatFSFunc) ([]MountInfo, error) {
	if statfs == nil {
		statfs = StatFS
	}
	var out []MountInfo
	byDev := make(map[uint64]int, len(targets))
	for _, t := range targets {
		if t.Path == "" {
			continue
		}
		info, err := statfs(t.Path)
		if err != nil {
			return nil, fmt.Errorf("disk: probe %s (%s): %w", t.Role, t.Path, err)
		}
		if info.Path == "" {
			info.Path = t.Path
		}
		if idx, exists := byDev[info.Device]; exists {
			if t.Role != "" && !slices.Contains(out[idx].Roles, t.Role) {
				out[idx].Roles = append(out[idx].Roles, t.Role)
			}
			continue
		}
		info.Role = t.Role
		if t.Role != "" {
			info.Roles = []string{t.Role}
		}
		byDev[info.Device] = len(out)
		out = append(out, info)
	}
	return out, nil
}

func existingAncestor(path string) (string, error) {
	if path == "" {
		return "", errors.New("empty path")
	}
	cur := filepath.Clean(path)
	for {
		if _, err := os.Stat(cur); err == nil {
			return cur, nil
		} else if !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", fmt.Errorf("%s: %w", path, os.ErrNotExist)
		}
		cur = parent
	}
}
