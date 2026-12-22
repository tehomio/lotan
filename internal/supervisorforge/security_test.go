package supervisorforge

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/config"
	"github.com/tehomio/lotan/internal/process"
)

func TestGHListDependabotAlerts(t *testing.T) {
	runner := &process.RecordingRunner{
		Responses: []process.Response{
			{
				Prefix: []string{"gh", "api"},
				Result: process.CommandResult{
					Stdout: `[[{"number":12,"state":"open","html_url":"https://github.com/o/r/security/dependabot/12","security_advisory":{"ghsa_id":"GHSA-xxxx","cve_id":"CVE-2025-1234","severity":"high","summary":"RCE in foo"},"security_vulnerability":{"package":{"ecosystem":"go","name":"example.com/foo"},"severity":"high","first_patched_version":{"identifier":"1.2.3"}},"dependency":{"manifest_path":"go.mod"}}]]`,
				},
			},
		},
	}
	g := NewGH(config.DefaultForge(), runner)
	alerts, err := g.ListDependabotAlerts(context.Background(), "/repo")
	if err != nil {
		t.Fatalf("ListDependabotAlerts: %v", err)
	}
	if len(alerts) != 1 {
		t.Fatalf("got %d alerts, want 1", len(alerts))
	}
	a := alerts[0]
	if a.Number != 12 || a.AdvisoryID != "CVE-2025-1234" || a.Severity != "high" || a.PackageName != "example.com/foo" || a.FixedVersion != "1.2.3" || a.ManifestPath != "go.mod" {
		t.Fatalf("unexpected alert: %+v", a)
	}
}

func TestGHListSecretScanningAlertsOmitsSecret(t *testing.T) {
	const rawSecret = "ghp_SUPERSECRETVALUE1234567890"
	runner := &process.RecordingRunner{
		Responses: []process.Response{
			{
				Prefix: []string{"gh", "api", "repos/{owner}/{repo}/secret-scanning/alerts/7/locations?per_page=10"},
				Result: process.CommandResult{
					Stdout: `[{"type":"commit","details":{"path":"config.go","start_line":10,"end_line":10,"commit_sha":"abc123"}}]`,
				},
			},
			{
				Prefix: []string{"gh", "api", "--paginate"},
				Result: process.CommandResult{
					Stdout: fmt.Sprintf(`[[{"number":7,"state":"open","secret_type":"github_personal_access_token","secret_type_display_name":"GitHub PAT","secret":%q,"html_url":"https://github.com/o/r/security/secret-scanning/7"}]]`, rawSecret),
				},
			},
		},
	}
	g := NewGH(config.DefaultForge(), runner)
	alerts, err := g.ListSecretScanningAlerts(context.Background(), "/repo")
	if err != nil {
		t.Fatalf("ListSecretScanningAlerts: %v", err)
	}
	if len(alerts) != 1 {
		t.Fatalf("got %d alerts, want 1", len(alerts))
	}
	if strings.Contains(fmt.Sprintf("%+v", alerts), rawSecret) {
		t.Fatalf("raw secret surfaced in alert struct: %+v", alerts)
	}
	if len(alerts[0].Locations) != 1 || alerts[0].Locations[0].Path != "config.go" {
		t.Fatalf("unexpected locations: %+v", alerts[0].Locations)
	}
}

func TestGHListSecurityAlertsMaps403ToUnavailable(t *testing.T) {
	runner403 := &process.RecordingRunner{
		Responses: []process.Response{
			{
				Prefix: []string{"gh"},
				Result: process.CommandResult{
					ReturnCode: 1,
					Stderr:     "gh: Resource not accessible by integration (HTTP 403)",
				},
			},
		},
	}
	g403 := NewGH(config.DefaultForge(), runner403)
	if _, err := g403.ListDependabotAlerts(context.Background(), "/repo"); !errors.Is(err, ErrSecurityAlertsUnavailable) {
		t.Fatalf("ListDependabotAlerts: expected ErrSecurityAlertsUnavailable, got %v", err)
	}
	if _, err := g403.ListSecretScanningAlerts(context.Background(), "/repo"); !errors.Is(err, ErrSecurityAlertsUnavailable) {
		t.Fatalf("ListSecretScanningAlerts: expected ErrSecurityAlertsUnavailable, got %v", err)
	}
}
