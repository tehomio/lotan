package hubforge

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/tehomio/lotan/internal/hubstore"
	"github.com/tehomio/lotan/internal/supervisorforge"
)

const (
	maxSecurityAlertPages      = 10
	maxSecretLocationsPerAlert = 10
)

var _ supervisorforge.SecurityAlertClient = (*supervisorAdapter)(nil)

func (s *supervisorAdapter) ListDependabotAlerts(ctx context.Context, _ string) ([]supervisorforge.DependabotAlert, error) {
	return s.c.listDependabotAlerts(ctx, s.ref)
}

func (s *supervisorAdapter) ListSecretScanningAlerts(ctx context.Context, _ string) ([]supervisorforge.SecretScanningAlert, error) {
	return s.c.listSecretScanningAlerts(ctx, s.ref)
}

// ListDependabotAlerts lists open Dependabot alerts for repo.
// HTTP 403 and 404 are mapped to supervisorforge.ErrSecurityAlertsUnavailable.
func (c *Client) ListDependabotAlerts(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.DependabotAlert, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	return c.listDependabotAlerts(ctx, ref)
}

// ListSecretScanningAlerts lists open Secret Scanning alerts for repo,
// omitting the raw secret field and fetching bounded locations per alert.
// HTTP 403 and 404 are mapped to supervisorforge.ErrSecurityAlertsUnavailable.
func (c *Client) ListSecretScanningAlerts(ctx context.Context, repo hubstore.Repo) ([]supervisorforge.SecretScanningAlert, error) {
	ref, err := c.resolve(repo)
	if err != nil {
		return nil, err
	}
	return c.listSecretScanningAlerts(ctx, ref)
}

type restDependabotAlert struct {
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

// restSecretScanningAlert intentionally omits the JSON "secret" field so raw
// secret values are never decoded into memory.
type restSecretScanningAlert struct {
	Number                int    `json:"number"`
	State                 string `json:"state"`
	SecretType            string `json:"secret_type"`
	SecretTypeDisplayName string `json:"secret_type_display_name"`
	Resolution            string `json:"resolution"`
	HTMLURL               string `json:"html_url"`
	CreatedAt             string `json:"created_at"`
	UpdatedAt             string `json:"updated_at"`
}

type restSecretLocation struct {
	Type    string `json:"type"`
	Details *struct {
		Path      string `json:"path"`
		StartLine int    `json:"start_line"`
		EndLine   int    `json:"end_line"`
		CommitSHA string `json:"commit_sha"`
	} `json:"details"`
}

func isSecurityAlertsUnavailable(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "answered 403") || strings.Contains(msg, "answered 404")
}

func (c *Client) listDependabotAlerts(ctx context.Context, ref repoRef) ([]supervisorforge.DependabotAlert, error) {
	startURL := fmt.Sprintf("%s/repos/%s/%s/dependabot/alerts?state=open&per_page=100", c.apiURL, ref.owner, ref.name)
	var alerts []supervisorforge.DependabotAlert
	err := c.pages(ctx, startURL, maxSecurityAlertPages, func(body []byte) error {
		var page []restDependabotAlert
		if err := json.Unmarshal(body, &page); err != nil {
			return fmt.Errorf("hubforge: decode dependabot alerts: %w", err)
		}
		for _, raw := range page {
			a := supervisorforge.DependabotAlert{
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
		return nil
	})
	if err != nil {
		if isSecurityAlertsUnavailable(err) {
			return nil, fmt.Errorf("%w: %v", supervisorforge.ErrSecurityAlertsUnavailable, err)
		}
		return nil, err
	}
	return alerts, nil
}

func (c *Client) listSecretScanningAlerts(ctx context.Context, ref repoRef) ([]supervisorforge.SecretScanningAlert, error) {
	startURL := fmt.Sprintf("%s/repos/%s/%s/secret-scanning/alerts?state=open&per_page=100", c.apiURL, ref.owner, ref.name)
	var alerts []supervisorforge.SecretScanningAlert
	err := c.pages(ctx, startURL, maxSecurityAlertPages, func(body []byte) error {
		var page []restSecretScanningAlert
		if err := json.Unmarshal(body, &page); err != nil {
			return fmt.Errorf("hubforge: decode secret scanning alerts: %w", err)
		}
		for _, raw := range page {
			a := supervisorforge.SecretScanningAlert{
				Number:                raw.Number,
				State:                 raw.State,
				SecretType:            raw.SecretType,
				SecretTypeDisplayName: raw.SecretTypeDisplayName,
				Resolution:            raw.Resolution,
				HTMLURL:               raw.HTMLURL,
				CreatedAt:             raw.CreatedAt,
				UpdatedAt:             raw.UpdatedAt,
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			locURL := fmt.Sprintf("%s/repos/%s/%s/secret-scanning/alerts/%d/locations?per_page=%d",
				c.apiURL, ref.owner, ref.name, raw.Number, maxSecretLocationsPerAlert)
			res, locErr := c.send(ctx, http.MethodGet, locURL, nil)
			if locErr != nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				alerts = append(alerts, a)
				continue
			}
			var rawLocs []restSecretLocation
			if json.Unmarshal(res.body, &rawLocs) == nil {
				for i, l := range rawLocs {
					if i >= maxSecretLocationsPerAlert {
						break
					}
					loc := supervisorforge.SecretLocation{Type: l.Type}
					if l.Details != nil {
						loc.Path = l.Details.Path
						loc.StartLine = l.Details.StartLine
						loc.EndLine = l.Details.EndLine
						loc.CommitSHA = l.Details.CommitSHA
					}
					a.Locations = append(a.Locations, loc)
				}
			}
			alerts = append(alerts, a)
		}
		return nil
	})
	if err != nil {
		if isSecurityAlertsUnavailable(err) {
			return nil, fmt.Errorf("%w: %v", supervisorforge.ErrSecurityAlertsUnavailable, err)
		}
		return nil, err
	}
	return alerts, nil
}
