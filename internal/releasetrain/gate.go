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
// Release Please pull requests are classified by the version in their title:
// patch and minor releases are release-safe, while major, unparseable, and
// ambiguous versions fail closed to ClassReleaseMajor and need a human merge.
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
	// ClassReleasePatch marks a Release Please PR that publishes X.Y.Z with Z > 0.
	ClassReleasePatch
	// ClassReleaseMinor marks a Release Please PR that publishes X.Y.0 with Y > 0.
	ClassReleaseMinor
	// ClassReleaseMajor marks a Release Please PR that publishes a major, a
	// prerelease, or a version that cannot be determined unambiguously. It always
	// requires a human merge.
	ClassReleaseMajor
)

// String returns a stable name for the classification.
func (c Classification) String() string {
	switch c {
	case ClassPatchSafe:
		return "patch-safe"
	case ClassCapability:
		return "capability"
	case ClassReleasePatch:
		return "release-patch"
	case ClassReleaseMinor:
		return "release-minor"
	case ClassReleaseMajor:
		return "release-major"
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

// PRInput is the set of pull request and bead facts ClassifyPR classifies.
type PRInput struct {
	Title      string
	HeadRef    string
	Labels     []string
	BeadType   string
	BeadLabels []string
}

// Classify decides whether a change is patch-safe, a capability, or unknown.
// It is ClassifyPR without a head ref, so it never reports a Release Please
// classification unless prLabels carry an autorelease label.
func Classify(prTitle string, prLabels []string, beadType string, beadLabels []string) Classification {
	return ClassifyPR(PRInput{Title: prTitle, Labels: prLabels, BeadType: beadType, BeadLabels: beadLabels})
}

// ClassifyPR classifies a pull request.
//
// A Release Please pull request (IsReleasePleasePR) is classified by the single
// semver in its title: see classifyReleasePlease. Any other pull request must
// have a valid Conventional Commit header with a recognized type; otherwise the
// result is ClassUnknown, even if labels say patch-only or the bead type is
// bug. Given a valid title, any `feat` type, `!` breaking marker,
// capability/breaking/feature label on the PR or bead, or bead type `feature`
// yields ClassCapability. Otherwise a recognized patch type yields ClassPatchSafe.
func ClassifyPR(in PRInput) Classification {
	if IsReleasePleasePR(in.HeadRef, in.Labels) {
		return classifyReleasePlease(in.Title)
	}
	m := titlePattern.FindStringSubmatch(strings.TrimSpace(in.Title))
	if m == nil {
		return ClassUnknown
	}
	kind := strings.ToLower(m[1])
	breaking := m[3] == "!"
	if kind != "feat" && !patchTypes[kind] {
		return ClassUnknown
	}
	if kind == "feat" || breaking || hasCapabilityLabel(in.Labels) ||
		hasCapabilityLabel(in.BeadLabels) || strings.EqualFold(strings.TrimSpace(in.BeadType), "feature") {
		return ClassCapability
	}
	return ClassPatchSafe
}

// releasePleaseBranchPrefix is the head ref prefix Release Please gives its PRs.
const releasePleaseBranchPrefix = "release-please--"

// IsReleasePleasePR reports whether a pull request is a Release Please release
// PR: its head ref starts with "release-please--" or it carries the
// "autorelease: pending" or "autorelease: tagged" label (case-insensitive).
func IsReleasePleasePR(headRef string, labels []string) bool {
	if strings.HasPrefix(strings.TrimSpace(headRef), releasePleaseBranchPrefix) {
		return true
	}
	for _, l := range labels {
		switch strings.ToLower(strings.TrimSpace(l)) {
		case "autorelease: pending", "autorelease: tagged":
			return true
		}
	}
	return false
}

// releasePleaseComponentMarker separates the base branch from the component
// path in a component-scoped Release Please head ref.
const releasePleaseComponentMarker = "--components--"

// ReleasePleaseComponent returns the component path of a Release Please head
// ref of the form "release-please--branches--<base>--components--<component>",
// or "" when headRef is not a Release Please ref or names no component.
func ReleasePleaseComponent(headRef string) string {
	ref := strings.TrimSpace(headRef)
	if !strings.HasPrefix(ref, releasePleaseBranchPrefix) {
		return ""
	}
	_, component, ok := strings.Cut(ref, releasePleaseComponentMarker)
	if !ok {
		return ""
	}
	return strings.TrimSpace(component)
}

// titleSeparators split a Release Please title into candidate version tokens.
var titleSeparators = regexp.MustCompile(`[\s,;()\[\]/:]+`)

// releaseVersionPattern matches one exact semver token, with optional `v`.
var releaseVersionPattern = regexp.MustCompile(`^v?(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-[0-9A-Za-z.-]+)?$`)

// classifyReleasePlease classifies a Release Please PR from its title. It fails
// closed to ClassReleaseMajor when the title has no version, more than one
// distinct version, 0.0.0, a prerelease, or an X.0.0 (X >= 1) version.
func classifyReleasePlease(title string) Classification {
	var found [][]string
	seen := map[string]bool{}
	for _, tok := range titleSeparators.Split(title, -1) {
		m := releaseVersionPattern.FindStringSubmatch(tok)
		if m == nil {
			continue
		}
		key := strings.TrimPrefix(tok, "v")
		if !seen[key] {
			seen[key] = true
			found = append(found, m)
		}
	}
	if len(found) != 1 {
		return ClassReleaseMajor
	}
	m := found[0]
	major, minor, patch, prerelease := m[1], m[2], m[3], m[4] != ""
	switch {
	case prerelease:
		return ClassReleaseMajor
	case major == "0" && minor == "0" && patch == "0":
		return ClassReleaseMajor
	case patch != "0":
		return ClassReleasePatch
	case minor != "0":
		return ClassReleaseMinor
	default: // X.0.0 with X >= 1
		return ClassReleaseMajor
	}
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
// "unknown_classification", "capability_not_allowed", or
// "major_release_requires_human". Release Please patch and minor releases and
// patch-safe changes merge in both modes; a major release never merges
// automatically. A held change (unknown or capability during patch-only)
// becomes eligible once mode is accepting-capabilities. Every unrecognized
// input fails closed.
func AllowsMerge(mode Mode, releaseHold bool, c Classification) (bool, string) {
	if releaseHold {
		return false, "release_hold"
	}
	if mode != ModeAcceptingCapabilities && mode != ModePatchOnly {
		return false, "unknown_mode"
	}
	accepting := mode == ModeAcceptingCapabilities
	switch c {
	case ClassPatchSafe, ClassReleasePatch, ClassReleaseMinor:
		return true, ""
	case ClassReleaseMajor:
		return false, "major_release_requires_human"
	case ClassCapability:
		if accepting {
			return true, ""
		}
		return false, "capability_not_allowed"
	case ClassUnknown:
		if accepting {
			return true, ""
		}
		return false, "unknown_classification"
	default:
		return false, "unknown_classification"
	}
}

// Hold is the release train's release_hold as hub_release_train stores it,
// with the run-scoped exception of design §9: a hold the hub set for a
// failed soak names the release run (hold_run_id) whose own fix pull requests
// and release pull request may still pass it.
type Hold struct {
	// Active is release_hold.
	Active bool
	// RunID is hold_run_id: the release run whose failed soak set the hold;
	// "" when a person set or changed it (every holds route call clears it).
	RunID string
	// SetByHub reports that updated_by is the hub's own actor. An older
	// server does not know hold_run_id and leaves it in place when a person
	// changes the hold, so the exception also needs the hub as the last
	// writer.
	SetByHub bool
}

// NewHold builds the Hold of a hub_release_train row: releaseHold, its
// hold_run_id and updated_by, with hubActors the names the hub itself writes
// as updated_by. A blank updatedBy is never the hub.
func NewHold(releaseHold bool, holdRunID, updatedBy string, hubActors ...string) Hold {
	by := strings.TrimSpace(updatedBy)
	hub := false
	for _, a := range hubActors {
		if a = strings.TrimSpace(a); by != "" && a == by {
			hub = true
			break
		}
	}
	return Hold{Active: releaseHold, RunID: strings.TrimSpace(holdRunID), SetByHub: hub}
}

// CheckHold is the one decision of the run-scoped hold exception, shared by
// CheckMerge, the release PR manager, closeout and the release-pr-merge
// approval path. It reports ok when no hold is active. An active hold
// refuses everything ("release_hold") except a pull request of runID, the
// run whose failed soak set the hold, and only while the hub is the hold's
// last writer. runID is the release run that owns the pull request as one of
// its fix pull requests or its release pull request, else "". A hold set or
// changed by a person has no exception.
func CheckHold(h Hold, runID string) (bool, string) {
	if !h.Active {
		return true, ""
	}
	run := strings.TrimSpace(runID)
	if run != "" && h.SetByHub && h.RunID == run {
		return true, ""
	}
	return false, "release_hold"
}

// AllowsHumanOverride reports whether an admin may directly merge one held pull
// request regardless of mode and classification. Only a release hold blocks it;
// the caller enforces the admin role and CheckMergeReadiness.
func AllowsHumanOverride(releaseHold bool) (bool, string) {
	if releaseHold {
		return false, "release_hold"
	}
	return true, ""
}

// CheckMergeReadiness reports whether a pull request is mergeable right now:
// not a draft, CI "SUCCESS", "MERGEABLE", and not DIRTY or BLOCKED.
// When not ready, code is a stable refusal code ("pr-draft", "ci-failing",
// "ci-pending", "ci-unknown", "pr-conflicting",
// "pr-mergeability-unknown", "pr-blocked") and reason a short explanation.
// Inputs compare case-insensitively; anything unrecognized fails closed.
func CheckMergeReadiness(draft bool, checksState, mergeable, mergeStateStatus string) (ready bool, code, reason string) {
	return CheckMergeReadinessWithOptions(draft, checksState, mergeable, mergeStateStatus, false)
}

// CheckMergeReadinessWithOptions is CheckMergeReadiness with an allowNoChecks
// option for repositories whose Release Please PRs legitimately report no
// checks. When allowNoChecks is true, an empty or "UNKNOWN" checksState is
// acceptable; FAILURE, PENDING, drafts, conflicts, non-MERGEABLE and
// BLOCKED still fail closed, and any other unrecognized check state still
// reports "ci-unknown".
func CheckMergeReadinessWithOptions(draft bool, checksState, mergeable, mergeStateStatus string, allowNoChecks bool) (ready bool, code, reason string) {
	checks := strings.ToUpper(strings.TrimSpace(checksState))
	merge := strings.ToUpper(strings.TrimSpace(mergeable))
	status := strings.ToUpper(strings.TrimSpace(mergeStateStatus))
	switch {
	case draft:
		return false, "pr-draft", "pull request is a draft"
	case checks == "FAILURE":
		return false, "ci-failing", "required checks are failing"
	case checks == "PENDING":
		return false, "ci-pending", "required checks are still pending"
	case checks != "SUCCESS" && (!allowNoChecks || (checks != "" && checks != "UNKNOWN")):
		return false, "ci-unknown", "check state is unknown"
	case merge == "CONFLICTING" || status == "DIRTY":
		return false, "pr-conflicting", "pull request has merge conflicts"
	case merge != "MERGEABLE":
		return false, "pr-mergeability-unknown", "mergeability is unknown (GitHub mergeable=" + rawOr(merge) + ")"
	case status == "BLOCKED":
		return false, "pr-blocked", "merging is blocked by branch protection (GitHub mergeable_state=blocked)"
	}
	return true, "", ""
}

// rawOr names a forge value in a refusal: lower-case, "none" when empty.
func rawOr(v string) string {
	if v == "" {
		return "none"
	}
	return strings.ToLower(v)
}
