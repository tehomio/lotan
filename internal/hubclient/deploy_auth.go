package hubclient

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/tehomio/lotan/internal/hubpb"
)

const (
	// DeployAuthMirrorSchema is the schema identifier written to
	// <stateDir>/hub-state/deploy-auth.json.
	DeployAuthMirrorSchema = "lotan.hub.deploy-auth-mirror/v1"

	hubStateDirName      = "hub-state"
	deployAuthMirrorFile = "deploy-auth.json"
)

// DeployAuthMirror is the host-written, sandbox-read-only mirror of a
// repository's hub deploy authorization state at
// <stateDir>/hub-state/deploy-auth.json.
type DeployAuthMirror struct {
	Schema      string `json:"schema"`
	Connected   bool   `json:"connected"`
	ObservedAt  string `json:"observed_at"`
	StaleAfter  string `json:"stale_after,omitempty"`
	HubRepoID   string `json:"hub_repo_id,omitempty"`
	GrantID     string `json:"grant_id,omitempty"`
	GrantedBy   string `json:"granted_by,omitempty"`
	GrantedAt   string `json:"granted_at,omitempty"`
	ExpiresAt   string `json:"expires_at,omitempty"`
	NoExpiry    bool   `json:"no_expiry,omitempty"`
	Note        string `json:"note,omitempty"`
	RevokedBy   string `json:"revoked_by,omitempty"`
	RevokedAt   string `json:"revoked_at,omitempty"`
	RevokeNote  string `json:"revoke_note,omitempty"`
	DeployHold  bool   `json:"deploy_hold"`
	HoldReason  string `json:"hold_reason,omitempty"`
	Active      bool   `json:"active"`
	Effective   bool   `json:"effective"`
	Status      string `json:"status,omitempty"`
	EvaluatedAt string `json:"evaluated_at,omitempty"`
}

// HubStateDir is the host-written hub state directory under stateDir
// (<stateDir>/hub-state), mounted read-only into sandboxed worker panes.
func HubStateDir(stateDir string) string {
	if stateDir == "" {
		return ""
	}
	return filepath.Join(stateDir, hubStateDirName)
}

// DeployAuthMirrorPath is the deploy-auth mirror file path under stateDir
// (<stateDir>/hub-state/deploy-auth.json).
func DeployAuthMirrorPath(stateDir string) string {
	dir := HubStateDir(stateDir)
	if dir == "" {
		return ""
	}
	return filepath.Join(dir, deployAuthMirrorFile)
}

// SaveDeployAuthMirror atomically writes state to
// <stateDir>/hub-state/deploy-auth.json using a temp file and rename inside
// HubStateDir(stateDir). staleAfter is RegisterResponse.StaleAfter.
func SaveDeployAuthMirror(stateDir string, state *hubpb.DeployAuthState, staleAfter string, observedAt time.Time) error {
	if stateDir == "" || state == nil {
		return nil
	}
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	m := DeployAuthMirror{
		Schema:      DeployAuthMirrorSchema,
		Connected:   true,
		ObservedAt:  observedAt.UTC().Format(time.RFC3339),
		StaleAfter:  strings.TrimSpace(staleAfter),
		HubRepoID:   state.GetHubRepoId(),
		GrantID:     state.GetGrantId(),
		GrantedBy:   state.GetGrantedBy(),
		GrantedAt:   state.GetGrantedAt(),
		ExpiresAt:   state.GetExpiresAt(),
		NoExpiry:    state.GetNoExpiry(),
		Note:        state.GetNote(),
		RevokedBy:   state.GetRevokedBy(),
		RevokedAt:   state.GetRevokedAt(),
		RevokeNote:  state.GetRevokeNote(),
		DeployHold:  state.GetDeployHold(),
		HoldReason:  state.GetHoldReason(),
		Active:      state.GetActive(),
		Effective:   state.GetEffective(),
		Status:      state.GetStatus(),
		EvaluatedAt: state.GetEvaluatedAt(),
	}
	return writeDeployAuthMirror(stateDir, m)
}

// MarkDeployAuthDisconnected atomically rewrites the deploy-auth mirror with
// connected=false and effective=false so sandboxed workers fail closed on
// startup, failed Register, or Connect stream disconnect.
func MarkDeployAuthDisconnected(stateDir string, observedAt time.Time) error {
	if stateDir == "" {
		return nil
	}
	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}
	m, err := LoadDeployAuthMirror(stateDir)
	if err != nil {
		m = DeployAuthMirror{}
	}
	m.Schema = DeployAuthMirrorSchema
	m.Connected = false
	m.Effective = false
	m.ObservedAt = observedAt.UTC().Format(time.RFC3339)
	return writeDeployAuthMirror(stateDir, m)
}

// LoadDeployAuthMirror reads and validates <stateDir>/hub-state/deploy-auth.json.
func LoadDeployAuthMirror(stateDir string) (DeployAuthMirror, error) {
	path := DeployAuthMirrorPath(stateDir)
	if path == "" {
		return DeployAuthMirror{}, fmt.Errorf("state directory is empty")
	}
	data, err := os.ReadFile(path) //nolint:gosec // state-dir mirror file
	if err != nil {
		return DeployAuthMirror{}, err
	}
	var m DeployAuthMirror
	if err := json.Unmarshal(data, &m); err != nil {
		return DeployAuthMirror{}, fmt.Errorf("parse deploy-auth mirror: %w", err)
	}
	if m.Schema != DeployAuthMirrorSchema {
		return DeployAuthMirror{}, fmt.Errorf("unexpected deploy-auth mirror schema %q", m.Schema)
	}
	return m, nil
}

func writeDeployAuthMirror(stateDir string, m DeployAuthMirror) error {
	dir := HubStateDir(stateDir)
	if dir == "" {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp, err := os.CreateTemp(dir, ".deploy-auth-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, DeployAuthMirrorPath(stateDir)); err != nil {
		return err
	}
	cleanup = false
	return nil
}
