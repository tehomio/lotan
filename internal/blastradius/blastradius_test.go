package blastradius

import (
	"fmt"
	"strings"
	"testing"
)

func TestEvaluateFlagsDangerousPaths(t *testing.T) {
	cases := []struct {
		name      string
		files     []string
		extra     []string
		dangerous bool
	}{
		{"terraform file", []string{"modules/vpc/main.tf"}, nil, true},
		{"dockerfile with ./ and backslash", []string{".\\services\\api\\Dockerfile"}, nil, true},
		{"workflow", []string{".github/workflows/ci.yml"}, nil, true},
		{"migration", []string{"db/migrations/0001.sql"}, nil, true},
		{"compose file", []string{"docker-compose.prod.yaml"}, nil, true},
		{"extra dir pattern", []string{"ops/runbooks/x.md"}, []string{"ops/"}, true},
		{"extra glob", []string{"config/prod/app.yaml"}, []string{"config/prod/*.yaml"}, true},
		{"extra double-star", []string{"a/b/c/rules.json"}, []string{"a/**/rules.json"}, true},
		{"extra double-star dir", []string{"services/prod/app.yaml"}, []string{"**/prod/"}, true},
		{"safe source", []string{"internal/foo/foo.go"}, nil, false},
		{"safe doc", []string{"docs/readme.md"}, []string{"config/prod/*.yaml"}, false},
		{"empty", []string{"", "  "}, nil, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := Evaluate(tc.files, tc.extra)
			if got.Dangerous != tc.dangerous {
				t.Fatalf("Dangerous = %v, want %v (matches %v)", got.Dangerous, tc.dangerous, got.Matches)
			}
			if !tc.dangerous && (len(got.Matches) != 0 || got.Callout != "") {
				t.Fatalf("safe input produced matches %v callout %q", got.Matches, got.Callout)
			}
		})
	}
}

func TestEvaluateCalloutTruncates(t *testing.T) {
	var files []string
	for i := 7; i >= 1; i-- {
		files = append(files, fmt.Sprintf("infra/%c.tf", 'a'+rune(i-1)))
	}
	files = append(files, "infra/a.tf", "src/safe.go")
	got := Evaluate(files, nil)
	want := "High-blast-radius paths modified (7): infra/a.tf, infra/b.tf, infra/c.tf, infra/d.tf, infra/e.tf (+2 more)"
	if got.Callout != want {
		t.Fatalf("Callout = %q, want %q", got.Callout, want)
	}
	if len(got.Matches) != 7 || !strings.HasPrefix(got.Matches[0], "infra/a.tf") {
		t.Fatalf("Matches = %v, want 7 sorted deduped entries", got.Matches)
	}
}
