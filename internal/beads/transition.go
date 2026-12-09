package beads

import (
	"bytes"
	"encoding/json"
	"regexp"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/errs"
)

// Tracker metadata keys and schema values for retired builds.
const (
	BuildTransitionMetadataKey        = "build_transition"
	BuildTransitionRetiredMetadataKey = "build_transition_retired"
	BuildTransitionSchemaVersion      = 1
	BuildTransitionRetiredStatus      = "retired"
	BuildTransitionReasonPolicyDrift  = "policy-drift"
)

// RetiredRootMarker is the root-side retirement record.
type RetiredRootMarker struct {
	SchemaVersion         int    `json:"schema_version"`
	Status                string `json:"status"`
	GoalBead              string `json:"goal_bead"`
	Generation            int    `json:"generation"`
	Reason                string `json:"reason"`
	PolicyBase            string `json:"policy_base"`
	Pin                   string `json:"pin"`
	Worktree              string `json:"worktree"`
	Branch                string `json:"branch"`
	PackageWorktreePrefix string `json:"package_worktree_prefix"`
	RetiredAt             string `json:"retired_at"`
}

// RetiredRootEntry is one goal-side retirement record.
type RetiredRootEntry struct {
	Root                  string `json:"root"`
	Generation            int    `json:"generation"`
	RetiredAt             string `json:"retired_at"`
	Reason                string `json:"reason"`
	PolicyBase            string `json:"policy_base"`
	Pin                   string `json:"pin"`
	Worktree              string `json:"worktree"`
	Branch                string `json:"branch"`
	PackageWorktreePrefix string `json:"package_worktree_prefix"`
}

// BuildTransitionMetadata records retired roots and the next generation.
type BuildTransitionMetadata struct {
	SchemaVersion  int                `json:"schema_version"`
	NextGeneration int                `json:"next_generation"`
	RetiredRoots   []RetiredRootEntry `json:"retired_roots"`
}

var policyHash = regexp.MustCompile(`^[0-9a-f]{40}$`)

func validRetirement(generation int, reason, policyBase, retiredAt string) bool {
	_, err := time.Parse(time.RFC3339, retiredAt)
	return generation >= 1 && reason == BuildTransitionReasonPolicyDrift && policyHash.MatchString(policyBase) && err == nil
}

// Validate rejects incomplete or invalid retirement markers.
func (m RetiredRootMarker) Validate() error {
	if m.SchemaVersion != BuildTransitionSchemaVersion || m.Status != BuildTransitionRetiredStatus || !ValidID(m.GoalBead) || !validRetirement(m.Generation, m.Reason, m.PolicyBase, m.RetiredAt) {
		return errs.Beadsf("invalid retired root marker")
	}
	return nil
}

// Validate rejects incomplete or invalid retirement entries.
func (e RetiredRootEntry) Validate() error {
	if !ValidID(e.Root) || !validRetirement(e.Generation, e.Reason, e.PolicyBase, e.RetiredAt) {
		return errs.Beadsf("invalid retired root entry")
	}
	return nil
}

// Validate checks the complete retirement history and next generation.
func (m BuildTransitionMetadata) Validate() error {
	if m.SchemaVersion != BuildTransitionSchemaVersion || len(m.RetiredRoots) == 0 {
		return errs.Beadsf("invalid build transition")
	}
	seen := map[string]bool{}
	maxGen := 0
	for _, e := range m.RetiredRoots {
		if e.Validate() != nil || seen[e.Root] {
			return errs.Beadsf("invalid or duplicate retired root")
		}
		seen[e.Root] = true
		if e.Generation > maxGen {
			maxGen = e.Generation
		}
	}
	if m.NextGeneration != maxGen+1 || m.NextGeneration < 2 {
		return errs.Beadsf("invalid next generation")
	}
	return nil
}
func metadataValue(raw json.RawMessage, key string, out any) bool {
	var object map[string]json.RawMessage
	if firstByte(raw) != '{' || json.Unmarshal(raw, &object) != nil {
		return false
	}
	value, ok := object[key]
	return ok && firstByte(value) == '{' && json.Unmarshal(value, out) == nil
}

// RetiredRootMarker reads a valid marker, if present.
func (r Record) RetiredRootMarker() (RetiredRootMarker, bool) {
	var m RetiredRootMarker
	if !metadataValue(r.Metadata, BuildTransitionRetiredMetadataKey, &m) || m.Validate() != nil {
		return RetiredRootMarker{}, false
	}
	return m, true
}

// BuildTransition reads a valid transition, if present.
func (r Record) BuildTransition() (BuildTransitionMetadata, bool) {
	var m BuildTransitionMetadata
	if !metadataValue(r.Metadata, BuildTransitionMetadataKey, &m) || m.Validate() != nil {
		return BuildTransitionMetadata{}, false
	}
	return m, true
}

// NextBuildGeneration returns the next generation or the legacy default.
func (r Record) NextBuildGeneration() int {
	if m, ok := r.BuildTransition(); ok {
		return m.NextGeneration
	}
	return 1
}

// RetiredRoots returns a copy of the validated retirement history.
func (r Record) RetiredRoots() []RetiredRootEntry {
	if m, ok := r.BuildTransition(); ok {
		return append([]RetiredRootEntry(nil), m.RetiredRoots...)
	}
	return nil
}

// IsRetiredBuildRoot checks the closed root side of a retirement.
func (r Record) IsRetiredBuildRoot(goalBead string) bool {
	m, ok := r.RetiredRootMarker()
	return ValidID(goalBead) && r.Status == StatusClosed && ok && m.GoalBead == goalBead
}

// IsAuthoritativeRetiredRoot checks both sides of a retirement.
func IsAuthoritativeRetiredRoot(goal, root Record) bool {
	if !ValidID(goal.ID) || !ValidID(root.ID) || !root.IsRetiredBuildRoot(goal.ID) {
		return false
	}
	marker, _ := root.RetiredRootMarker()
	meta, ok := goal.BuildTransition()
	if !ok {
		return false
	}
	for _, e := range meta.RetiredRoots {
		if e.Root == root.ID && e.Generation == marker.Generation {
			return true
		}
	}
	return false
}

// MergeMetadataJSON preserves unrelated keys when setting one metadata value.
func MergeMetadataJSON(existing json.RawMessage, key string, value any) (json.RawMessage, error) {
	if key == "" {
		return nil, errs.Beadsf("empty metadata key")
	}
	obj := map[string]json.RawMessage{}
	raw := bytes.TrimSpace(existing)
	if len(raw) > 0 && !bytes.Equal(raw, []byte("null")) {
		if firstByte(raw) != '{' || json.Unmarshal(raw, &obj) != nil {
			return nil, errs.Beadsf("invalid metadata object")
		}
	}
	v, err := json.Marshal(value)
	if err != nil {
		return nil, errs.Beadsf("invalid metadata value: %v", err)
	}
	obj[key] = v
	result, err := json.Marshal(obj)
	if err != nil {
		return nil, errs.Beadsf("invalid metadata: %v", err)
	}
	return result, nil
}

// UpsertRetiredRoot appends an entry or accepts an identical retry.
func UpsertRetiredRoot(existing *BuildTransitionMetadata, entry RetiredRootEntry) (BuildTransitionMetadata, error) {
	if err := entry.Validate(); err != nil {
		return BuildTransitionMetadata{}, err
	}
	m := BuildTransitionMetadata{SchemaVersion: BuildTransitionSchemaVersion}
	if existing != nil {
		if err := existing.Validate(); err != nil {
			return BuildTransitionMetadata{}, err
		}
		m = *existing
		m.RetiredRoots = append([]RetiredRootEntry(nil), existing.RetiredRoots...)
	}
	for _, e := range m.RetiredRoots {
		if e.Root == entry.Root {
			a, b := e, entry
			a.RetiredAt = ""
			b.RetiredAt = ""
			if a != b {
				return BuildTransitionMetadata{}, errs.Beadsf("conflicting retired root")
			}
			return m, nil
		}
	}
	m.RetiredRoots = append(m.RetiredRoots, entry)
	maxGen := 0
	for _, e := range m.RetiredRoots {
		if e.Generation > maxGen {
			maxGen = e.Generation
		}
	}
	m.NextGeneration = maxGen + 1
	return m, nil
}
func compactMetadata(id string, metadata json.RawMessage) (json.RawMessage, error) {
	if strings.TrimSpace(id) == "" || firstByte(metadata) != '{' || !json.Valid(metadata) {
		return nil, errs.Beadsf("invalid bead id or metadata object")
	}
	var b bytes.Buffer
	if err := json.Compact(&b, metadata); err != nil {
		return nil, errs.Beadsf("invalid metadata: %v", err)
	}
	return b.Bytes(), nil
}
