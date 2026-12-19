// Package releasetrain holds the release-train capability gate: a pure,
// fail-closed classifier that decides whether a change is patch-safe or
// adds a capability, plus the merge policy that combines that classification
// with the release-train mode and a manual release hold.
//
// Classification is fail-closed. A pull request title that is missing, not a
// valid Conventional Commit header, or uses an unrecognized type is ClassUnknown
// regardless of any patch-only label or bug bead type; such a change is held
// during patch-only and merges only once a human opens accepting-capabilities.
// Capability signals (feat, any breaking "!" marker, capability/breaking/feature
// labels on the PR or bead, or a feature bead type) win over patch signals. The zero value of Classification is ClassUnknown.
//
// The package depends only on the standard library.
package releasetrain

import (
	"regexp"
	"strings"
)

// Mode is the release-train mode that decides which classifications may merge.
type Mode string

const (
	// ModeAcceptingCapabilities allows patch-safe, capability, and unknown changes to merge.
	ModeAcceptingCapabilities Mode = "accepting-capabilities"
	// ModePatchOnly allows only patch-safe changes to merge; capability and unknown
	// changes are held.
	ModePatchOnly Mode = "patch-only"
)

// Classification is the capability classification of a change.
type Classification int

const (
	// ClassUnknown is the zero value and the fail-closed classification.
	ClassUnknown Classification = iota
	// ClassPatchSafe marks a change that only fixes or maintains existing behavior.
	ClassPatchSafe
	// ClassCapability marks a change that adds a capability or breaks compatibility.
	ClassCapability
)

// String returns a stable name for the classification.
func (c Classification) String() string {
	switch c {
	case ClassPatchSafe:
		return "patch-safe"
	case ClassCapability:
		return "capability"
	default:
		return "unknown"
	}
}

// titlePattern matches `type(scope)?!?: description` with a non-blank description.
var titlePattern = regexp.MustCompile(`^([A-Za-z]+)(\([^()\s]+\))?(!)?:\s+(\S.*)$`)

// patchTypes are Conventional Commit types that are patch-safe when unmarked.
var patchTypes = map[string]bool{
	"fix": true, "hotfix": true, "chore": true, "docs": true, "ci": true,
	"refactor": true, "test": true, "build": true, "perf": true,
}

// capabilityLabels mark a PR or bead as capability-bearing, case-insensitively.
var capabilityLabels = map[string]bool{
	"capability": true, "feature": true, "breaking": true, "breaking-change": true,
}

// Classify decides whether a change is patch-safe, a capability, or unknown.
//
// The title must be a valid Conventional Commit header with a recognized type;
// otherwise the result is ClassUnknown, even if labels say patch-only or the bead
// type is bug. Given a valid title, any `feat` type, `!` breaking marker,
// capability/breaking/feature label on the PR or bead, or bead type `feature`
// yields ClassCapability. Otherwise a recognized patch type yields ClassPatchSafe.
func Classify(prTitle string, prLabels []string, beadType string, beadLabels []string) Classification {
	m := titlePattern.FindStringSubmatch(strings.TrimSpace(prTitle))
	if m == nil {
		return ClassUnknown
	}
	kind := strings.ToLower(m[1])
	breaking := m[3] == "!"
	if kind != "feat" && !patchTypes[kind] {
		return ClassUnknown
	}
	if kind == "feat" || breaking || hasCapabilityLabel(prLabels) ||
		hasCapabilityLabel(beadLabels) || strings.EqualFold(strings.TrimSpace(beadType), "feature") {
		return ClassCapability
	}
	return ClassPatchSafe
}

func hasCapabilityLabel(labels []string) bool {
	for _, l := range labels {
		if capabilityLabels[strings.ToLower(strings.TrimSpace(l))] {
			return true
		}
	}
	return false
}

// semverZeroPatch matches a release tag whose patch component is 0, with an
// optional `prefix/` path and optional leading `v`. Leading zeros in numeric
// components are rejected. Prereleases and build metadata do not match.
var semverZeroPatch = regexp.MustCompile(`^(?:[^/\s]+/)*v?(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.0$`)

// IsMajorMinorZeroTag reports whether tag is a published `.0` patch release such
// as vX.Y.0, X.Y.0, or shachar/vX.Y.0. Any `prefix/` path before the version is
// accepted. Tags with a non-zero patch (vX.Y.Z, Z != 0), prereleases (v1.2.0-rc.1),
// build metadata (v1.2.0+meta), malformed tags, and leading-zero components are
// all rejected, since only a plain released `.0` tag counts.
func IsMajorMinorZeroTag(tag string) bool {
	return semverZeroPatch.MatchString(tag)
}

// AllowsMerge reports whether a change with classification c may merge under mode,
// given a manual release hold. When allowed the reason is empty; when blocked the
// reason is a short stable code: "release_hold", "unknown_mode",
// "unknown_classification", or "capability_not_allowed". A held change
// (unknown or capability during patch-only) becomes eligible once mode is
// accepting-capabilities. Every unrecognized input fails closed.
func AllowsMerge(mode Mode, releaseHold bool, c Classification) (bool, string) {
	if releaseHold {
		return false, "release_hold"
	}
	switch mode {
	case ModeAcceptingCapabilities:
		switch c {
		case ClassPatchSafe, ClassCapability, ClassUnknown:
			return true, ""
		default:
			return false, "unknown_classification"
		}
	case ModePatchOnly:
		switch c {
		case ClassPatchSafe:
			return true, ""
		case ClassCapability:
			return false, "capability_not_allowed"
		default:
			return false, "unknown_classification"
		}
	default:
		return false, "unknown_mode"
	}
}
