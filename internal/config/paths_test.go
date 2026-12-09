package config

import (
	"errors"
	"strings"
	"testing"

	"github.com/tehomio/lotan/internal/errs"
)

// TestResolvePathRefusesAnUnknownAccount is the _path half of what used to be
// one test spanning two packages. fspath pins the expansion branch; this pins that config's _path turns that
// refusal into a ConfigError NAMING state_dir, which is the part callers see.
func TestResolvePathRefusesAnUnknownAccount(t *testing.T) {
	_, err := resolvePath("~nosuchuser_zz/x", "/repo", "/repo/.scheduler")
	if err == nil {
		t.Fatal("resolvePath accepted a state_dir naming an unknown account")
	}
	if !errors.Is(err, errs.ErrConfig) || !strings.Contains(err.Error(), "state_dir") {
		t.Fatalf("resolvePath error = %v", err)
	}
	if !strings.Contains(err.Error(), `only "~" and "~/..." are expanded`) {
		t.Fatalf("resolvePath error = %v, want the expansion-scope message", err)
	}
	// "~name" is refused even for an account that exists.
	if _, err := resolvePath("~root/x", "/repo", "/repo/.scheduler"); err == nil {
		t.Fatal("resolvePath expanded ~root")
	}
}
