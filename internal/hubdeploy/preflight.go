package hubdeploy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
)

const (
	// PreflightVerdictPresent is the only Vault pre-flight verdict that permits
	// deploy execution to proceed.
	PreflightVerdictPresent = "present"
	// SeedModeCreateOnly writes only when no secret exists at the target path.
	SeedModeCreateOnly = "create-only"
	// SeedModeAddMissingKeys preserves existing non-empty keys and writes only
	// missing keys via check-and-set.
	SeedModeAddMissingKeys = "add-missing-keys"
)

// ErrVaultPreflightFailed means one or more Vault pre-flight checks failed or
// returned a non-"present" verdict; callers map it to HTTP 409 Conflict.
var ErrVaultPreflightFailed = errors.New("hubdeploy: vault pre-flight failed")

// VaultPreflightSpec declares one Vault secret pre-flight check to run before
// a deploy adapter executes.
type VaultPreflightSpec struct {
	SecretID           string   `json:"secretId,omitempty"`
	Mount              string   `json:"mount,omitempty"`
	Path               string   `json:"path,omitempty"`
	CheckKeys          bool     `json:"checkKeys,omitempty"`
	RequiredKeys       []string `json:"requiredKeys,omitempty"`
	ReaderPolicy       string   `json:"readerPolicy,omitempty"`
	ReaderAuthRole     string   `json:"readerAuthRole,omitempty"`
	ReaderAuthMount    string   `json:"readerAuthMount,omitempty"`
	AutoSeedMechanical bool     `json:"autoSeedMechanical,omitempty"`
	SeedMode           string   `json:"seedMode,omitempty"`
}

// Validate checks that the spec names a secret_id or path and uses a valid
// seed_mode (empty, "create-only", or "add-missing-keys").
func (s VaultPreflightSpec) Validate() error {
	if strings.TrimSpace(s.SecretID) == "" && strings.TrimSpace(s.Path) == "" {
		return errors.New("secret_id or path is required")
	}
	switch s.SeedMode {
	case "", SeedModeCreateOnly, SeedModeAddMissingKeys:
	default:
		return fmt.Errorf("seed_mode %q must be empty, %q, or %q", s.SeedMode, SeedModeCreateOnly, SeedModeAddMissingKeys)
	}
	return nil
}

// VaultPreflightResult is the non-secret summary of one Vault pre-flight check.
// It carries zero secret values, private keys, passwords, hashes, or tokens.
type VaultPreflightResult struct {
	SecretID          string   `json:"secretId,omitempty"`
	Verdict           string   `json:"verdict"`
	Mount             string   `json:"mount,omitempty"`
	Path              string   `json:"path,omitempty"`
	Source            string   `json:"source,omitempty"`
	SecretExists      bool     `json:"secretExists"`
	CurrentVersion    int      `json:"currentVersion,omitempty"`
	KeysChecked       bool     `json:"keysChecked,omitempty"`
	KeysOK            bool     `json:"keysOk,omitempty"`
	Keys              []string `json:"keys,omitempty"`
	MissingKeys       []string `json:"missingKeys,omitempty"`
	ReaderChecked     bool     `json:"readerChecked,omitempty"`
	ReaderExists      bool     `json:"readerExists,omitempty"`
	ReaderAllowed     bool     `json:"readerAllowed,omitempty"`
	EvaluatedPolicies []string `json:"evaluatedPolicies,omitempty"`
	MissingPolicies   []string `json:"missingPolicies,omitempty"`
	DeniedActor       string   `json:"deniedActor,omitempty"`
	EvalError         string   `json:"evalError,omitempty"`
	Detail            string   `json:"detail,omitempty"`
	Seeded            bool     `json:"seeded,omitempty"`
	SeedMode          string   `json:"seedMode,omitempty"`
	SeedVersion       int      `json:"seedVersion,omitempty"`
	PublicKey         string   `json:"publicKey,omitempty"`
	Fingerprint       string   `json:"fingerprint,omitempty"`
}

// VaultPreflightError is returned when one or more Vault pre-flight checks
// fail or return a non-"present" verdict. It wraps ErrVaultPreflightFailed and
// carries only non-secret diagnostic results.
type VaultPreflightError struct {
	Results []VaultPreflightResult
	Cause   error
}

// Error implements error without echoing any secret values.
func (e *VaultPreflightError) Error() string {
	if e == nil {
		return ErrVaultPreflightFailed.Error()
	}
	if e.Cause != nil {
		return fmt.Sprintf("%s: %v", ErrVaultPreflightFailed, e.Cause)
	}
	var failed []string
	for _, r := range e.Results {
		if r.Verdict == PreflightVerdictPresent {
			continue
		}
		target := r.SecretID
		if target == "" {
			if r.Mount != "" && r.Path != "" {
				target = r.Mount + "/" + r.Path
			} else {
				target = r.Path
			}
		}
		verdict := r.Verdict
		if verdict == "" {
			verdict = "unknown"
		}
		if target != "" {
			failed = append(failed, fmt.Sprintf("%s (%s)", target, verdict))
		} else {
			failed = append(failed, verdict)
		}
	}
	if len(failed) == 0 {
		return fmt.Sprintf("%s: incomplete pre-flight results", ErrVaultPreflightFailed)
	}
	return fmt.Sprintf("%s: %s", ErrVaultPreflightFailed, strings.Join(failed, ", "))
}

// Unwrap allows errors.Is(err, ErrVaultPreflightFailed) and unwraps Cause.
func (e *VaultPreflightError) Unwrap() []error {
	if e == nil {
		return nil
	}
	if e.Cause != nil {
		return []error{ErrVaultPreflightFailed, e.Cause}
	}
	return []error{ErrVaultPreflightFailed}
}

// VaultPreflighter runs Vault pre-flight checks (and opt-in mechanical seeding)
// for a deploy before the adapter's token is minted or its command runs.
type VaultPreflighter interface {
	Check(ctx context.Context, hubRepoID string, specs []VaultPreflightSpec) ([]VaultPreflightResult, error)
}

// MergePreflightSpecs combines declarative (adapter/repo) and per-request
// Vault pre-flight specs strictly additively: all declarative specs come first
// unchanged, followed by all request specs. Request entries can never drop or
// weaken declarative checks.
func MergePreflightSpecs(declarative, request []VaultPreflightSpec) []VaultPreflightSpec {
	n := len(declarative) + len(request)
	if n == 0 {
		return nil
	}
	out := make([]VaultPreflightSpec, 0, n)
	for _, s := range declarative {
		out = append(out, clonePreflightSpec(s))
	}
	for _, s := range request {
		out = append(out, clonePreflightSpec(s))
	}
	return out
}

func clonePreflightSpec(s VaultPreflightSpec) VaultPreflightSpec {
	s.RequiredKeys = slices.Clone(s.RequiredKeys)
	return s
}

func allPreflightPresent(results []VaultPreflightResult, want int) bool {
	if len(results) != want {
		return false
	}
	for _, r := range results {
		if r.Verdict != PreflightVerdictPresent {
			return false
		}
	}
	return true
}
