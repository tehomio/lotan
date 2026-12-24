package hubcmd

import (
	"errors"
	"fmt"

	"github.com/tehomio/lotan/internal/oidcrp"
)

// errOIDCWithoutAuth refuses --oidc-config on a hub that runs without
// authentication: a sign-in would grant nothing the open hub does not.
var errOIDCWithoutAuth = errors.New("--oidc-config cannot be combined with --insecure-no-auth")

// loadOIDCConfig loads and validates the --oidc-config file at path; empty
// path means OIDC sign-in is off and returns nil. It refuses the file
// together with --insecure-no-auth, and an unknown key or invalid value,
// naming the key. It does not contact the provider.
func loadOIDCConfig(path string, insecureNoAuth bool) (*oidcrp.Config, error) {
	if path == "" {
		return nil, nil
	}
	if insecureNoAuth {
		return nil, errOIDCWithoutAuth
	}
	p, err := expandHome(path)
	if err != nil {
		return nil, fmt.Errorf("--oidc-config: %w", err)
	}
	cfg, err := oidcrp.LoadConfig(p)
	if err != nil {
		return nil, fmt.Errorf("--oidc-config %s: %w", path, err)
	}
	return cfg, nil
}
