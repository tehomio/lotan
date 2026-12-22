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

type stubGHRunner struct {
	fn func(argv []string, opts process.Options) (process.CommandResult, error)
}

func (s *stubGHRunner) Run(argv []string, opts process.Options) (process.CommandResult, error) {
	return s.fn(argv, opts)
}

func TestGHListDependabotAlerts(t *testing.T) {
	runner := &stubGHRunner{
		fn: func(_ []string, _ process.Options) (process.CommandResult, error) {
			return process.CommandResult{
				Stdout: `[[{"number":12,"state":"open","html_url":"https://github.com/o/r/security/dependabot/12","security_advisory":{"ghsa_id":"GHSA-xxxx","cve_id":"CVE-2025-1234","severity":"high","summary":"RCE in foo"},"security_vulnerability":{"package":{"ecosystem":"go","name":"example.com/foo"},"severity":"high","first_patched_version":{"identifier":"1.2.3"}},"dependency":{"manifest_path":"go.mod"}}]]`,
			}, nil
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

func TestGHListSecretScanningAlertsOmitsSecretAndMapsUnavailable(t *testing.T) {
	const rawSecret = "ghp_SUPERSECRETVALUE1234567890"
	runner := &stubGHRunner{
		fn: func(cmd []string, _ process.Options) (process.CommandResult, error) {
			joined := strings.Join(cmd, " ")
			if strings.Contains(joined, "/locations") {
				return process.CommandResult{
					Stdout: `[{"type":"commit","details":{"path":"config.go","start_line":10,"end_line":10,"commit_sha":"abc123"}}]`,
				}, nil
			}
			return process.CommandResult{
				Stdout: fmt.Sprintf(`[[{"number":7,"state":"open","secret_type":"github_personal_access_token","secret_type_display_name":"GitHub PAT","secret":%q,"html_url":"https://github.com/o/r/security/secret-scanning/7"}]]`, rawSecret),
			}, nil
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

	runner403 := &stubGHRunner{
		fn: func(_ []string, _ process.Options) (process.CommandResult, error) {
			return process.CommandResult{}, errors.New("gh: HTTP 403 Forbidden")
		},
	}
	g403 := NewGH(config.DefaultForge(), runner403)
	if _, err := g403.ListDependabotAlerts(context.Background(), "/repo"); !errors.Is(err, ErrSecurityAlertsUnavailable) {
		t.Fatalf("expected ErrSecurityAlertsUnavailable, got %v", err)
	}
	if _, err := g403.ListSecretScanningAlerts(context.Background(), "/repo"); !errors.Is(err, ErrSecurityAlertsUnavailable) {
		t.Fatalf("expected ErrSecurityAlertsUnavailable, got %v", err)
	}
}
