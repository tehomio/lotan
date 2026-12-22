package lifecycleconfig

import (
	"bytes"
	"testing"
)

func TestParseSecurityTriggerFromTOML(t *testing.T) {
	raw := []byte(`
[security_trigger]
live_apply_roots = ["internal/hubauth"]
prefixes = ["internal/hubserver/"]
suffixes = [".pem"]
basenames = ["go.mod"]
tokens = ["secret"]
`)
	got, err := ParseSecurityTriggerFromTOML(raw)
	if err != nil {
		t.Fatalf("ParseSecurityTriggerFromTOML: %v", err)
	}
	if !MatchSecurityTrigger(got, "internal/hubauth/middleware.go") {
		t.Errorf("expected live_apply_roots match")
	}
	if !MatchSecurityTrigger(got, "internal/hubserver/routes.go") {
		t.Errorf("expected prefixes match")
	}
	if !MatchSecurityTrigger(got, "certs/dev.pem") {
		t.Errorf("expected suffixes match")
	}
	if !MatchSecurityTrigger(got, "sub/go.mod") {
		t.Errorf("expected basenames match")
	}
	if !MatchSecurityTrigger(got, "pkg/my_secret_store.go") {
		t.Errorf("expected tokens match")
	}
	if MatchSecurityTrigger(got, "docs/README.md") {
		t.Errorf("unexpected match for docs/README.md")
	}
}

func TestParseSecurityTriggerFromTOMLRejectsOversized(t *testing.T) {
	oversized := bytes.Repeat([]byte("a"), MaxSecurityTriggerTOMLBytes+1)
	if _, err := ParseSecurityTriggerFromTOML(oversized); err == nil {
		t.Fatalf("expected error for oversized TOML input")
	}
}
