package supervisorforge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

const maxSecretLocationsPerAlert = 10

// ErrSecurityAlertsUnavailable is returned when Dependabot or Secret Scanning
// alerts cannot be read because the repository returns HTTP 403 or 404 (for
// example, GitHub Advanced Security is not enabled on a private repository).
var ErrSecurityAlertsUnavailable = errors.New("supervisorforge: security alerts unavailable")

// DependabotAlert is one open Dependabot alert.
type DependabotAlert struct {
	Number       int
	State        string
	AdvisoryID   string
	Severity     string
	PackageName  string
	Ecosystem    string
	ManifestPath string
	FixedVersion string
	Title        string
	HTMLURL      string
	CreatedAt    string
	UpdatedAt    string
}

// SecretLocation is one occurrence of a Secret Scanning alert.
type SecretLocation struct {
	Type      string
	Path      string
	StartLine int
	EndLine   int
	CommitSHA string
}

// SecretScanningAlert is one open Secret Scanning alert.
// By design it never carries the raw secret value.
type SecretScanningAlert struct {
	Number                int
	State                 string
	SecretType            string
	SecretTypeDisplayName string
	Resolution            string
	HTMLURL               string
	CreatedAt             string
	UpdatedAt             string
	Locations             []SecretLocation
}

// SecurityAlertClient is an optional interface implemented by forge clients
// that can list GitHub Dependabot and Secret Scanning alerts. Callers
// type-assert Client to SecurityAlertClient.
type SecurityAlertClient interface {
	ListDependabotAlerts(ctx context.Context, repoRoot string) ([]DependabotAlert, error)
	ListSecretScanningAlerts(ctx context.Context, repoRoot string) ([]SecretScanningAlert, error)
}

var _ SecurityAlertClient = (*GH)(nil)

type ghDependabotAlert struct {
	Number           int    `json:"number"`
	State            string `json:"state"`
	HTMLURL          string `json:"html_url"`
	CreatedAt        string `json:"created_at"`
	UpdatedAt        string `json:"updated_at"`
	SecurityAdvisory *struct {
		GHSAID   string `json:"ghsa_id"`
		CVEID    string `json:"cve_id"`
		Severity string `json:"severity"`
		Summary  string `json:"summary"`
	} `json:"security_advisory"`
	SecurityVulnerability *struct {
		Package *struct {
			Ecosystem string `json:"ecosystem"`
			Name      string `json:"name"`
		} `json:"package"`
		Severity            string `json:"severity"`
		FirstPatchedVersion *struct {
			Identifier string `json:"identifier"`
		} `json:"first_patched_version"`
	} `json:"security_vulnerability"`
	Dependency *struct {
		ManifestPath string `json:"manifest_path"`
		Package      *struct {
			Ecosystem string `json:"ecosystem"`
			Name      string `json:"name"`
		} `json:"package"`
	} `json:"dependency"`
}

// ghSecretScanningAlert intentionally omits the JSON "secret" field so raw
// secret values are never decoded into memory.
type ghSecretScanningAlert struct {
	Number                int    `json:"number"`
	State                 string `json:"state"`
	SecretType            string `json:"secret_type"`
	SecretTypeDisplayName string `json:"secret_type_display_name"`
	Resolution            string `json:"resolution"`
	HTMLURL               string `json:"html_url"`
	CreatedAt             string `json:"created_at"`
	UpdatedAt             string `json:"updated_at"`
}

type ghSecretLocation struct {
	Type    string `json:"type"`
	Details *struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
		CommitSHA string `json:"commit_sha"`
	} `json:"details"`
}

func isUnavailableErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "HTTP 403") ||
		strings.Contains(msg, "HTTP 404") ||
		strings.Contains(msg, "403 Forbidden") ||
		strings.Contains(msg, "404 Not Found")
}

// ListDependabotAlerts lists open Dependabot alerts via `gh api`.
func (g *GH) ListDependabotAlerts(ctx context.Context, repoRoot string) ([]DependabotAlert, error) {
	out, err := g.run(ctx, repoRoot, "api", "--paginate", "--slurp",
		"repos/{owner}/{repo}/dependabot/alerts?state=open&per_page=100")
	if err != nil {
		if isUnavailableErr(err) {
			return nil, fmt.Errorf("%w: %v", ErrSecurityAlertsUnavailable, err)
		}
		return nil, err
	}
	var pages [][]ghDependabotAlert
	if err := json.Unmarshal([]byte(out), &pages); err != nil {
		return nil, fmt.Errorf("supervisorforge: decode dependabot alerts: %w", err)
	}
	var alerts []DependabotAlert
	for _, page := range pages {
		for _, raw := range page {
			a := DependabotAlert{
				Number:    raw.Number,
				State:     raw.State,
				HTMLURL:   raw.HTMLURL,
				CreatedAt: raw.CreatedAt,
				UpdatedAt: raw.UpdatedAt,
			}
			if raw.SecurityAdvisory != nil {
				a.AdvisoryID = raw.SecurityAdvisory.CVEID
				if a.AdvisoryID == "" {
					a.AdvisoryID = raw.SecurityAdvisory.GHSAID
				}
				a.Severity = raw.SecurityAdvisory.Severity
				a.Title = raw.SecurityAdvisory.Summary
			}
			if raw.SecurityVulnerability != nil {
				if a.Severity == "" {
					a.Severity = raw.SecurityVulnerability.Severity
				}
				if raw.SecurityVulnerability.Package != nil {
					a.PackageName = raw.SecurityVulnerability.Package.Name
					a.Ecosystem = raw.SecurityVulnerability.Package.Ecosystem
				}
				if raw.SecurityVulnerability.FirstPatchedVersion != nil {
					a.FixedVersion = raw.SecurityVulnerability.FirstPatchedVersion.Identifier
				}
			}
			if raw.Dependency != nil {
				a.ManifestPath = raw.Dependency.ManifestPath
				if a.PackageName == "" && raw.Dependency.Package != nil {
					a.PackageName = raw.Dependency.Package.Name
					a.Ecosystem = raw.Dependency.Package.Ecosystem
				}
			}
			alerts = append(alerts, a)
		}
	}
	return alerts, nil
}

// ListSecretScanningAlerts lists open Secret Scanning alerts via `gh api`,
// omitting the raw secret field and fetching locations per alert.
func (g *GH) ListSecretScanningAlerts(ctx context.Context, repoRoot string) ([]SecretScanningAlert, error) {
	out, err := g.run(ctx, repoRoot, "api", "--paginate", "--slurp",
		"repos/{owner}/{repo}/secret-scanning/alerts?state=open&per_page=100")
	if err != nil {
		if isUnavailableErr(err) {
			return nil, fmt.Errorf("%w: %v", ErrSecurityAlertsUnavailable, err)
		}
		return nil, err
	}
	var pages [][]ghSecretScanningAlert
	if err := json.Unmarshal([]byte(out), &pages); err != nil {
		return nil, fmt.Errorf("supervisorforge: decode secret scanning alerts: %w", err)
	}
	var alerts []SecretScanningAlert
	for _, page := range pages {
		for _, raw := range page {
			a := SecretScanningAlert{
				Number:                raw.Number,
				State:                 raw.State,
				SecretType:            raw.SecretType,
				SecretTypeDisplayName: raw.SecretTypeDisplayName,
				Resolution:            raw.Resolution,
				HTMLURL:               raw.HTMLURL,
				CreatedAt:             raw.CreatedAt,
				UpdatedAt:             raw.UpdatedAt,
			}
			locOut, locErr := g.run(ctx, repoRoot, "api",
				fmt.Sprintf("repos/{owner}/{repo}/secret-scanning/alerts/%d/locations?per_page=%d", raw.Number, maxSecretLocationsPerAlert))
			if locErr == nil {
				var rawLocs []ghSecretLocation
				if json.Unmarshal([]byte(locOut), &rawLocs) == nil {
					for i, l := range rawLocs {
						if i >= maxSecretLocationsPerAlert {
							break
						}
						loc := SecretLocation{Type: l.Type}
						if l.Details != nil {
							loc.Path = l.Details.Path
							loc.StartLine = l.Details.StartLine
							loc.EndLine = l.Details.EndLine
							loc.CommitSHA = l.Details.CommitSHA
						}
						a.Locations = append(a.Locations, loc)
					}
				}
			}
			alerts = append(alerts, a)
		}
	}
	return alerts, nil
}
