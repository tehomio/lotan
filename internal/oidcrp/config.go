package oidcrp

import (
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/tehomio/lotan/internal/fspath"
)

// Role is a human role a verified identity maps to.
type Role string

// The human roles, lowest to highest.
const (
	RoleViewer   Role = "viewer"
	RoleOperator Role = "operator"
	RoleAdmin    Role = "admin"
)

// roleOrder lists the roles from lowest to highest; the highest mapped role
// wins.
var roleOrder = []Role{RoleViewer, RoleOperator, RoleAdmin}

// Session defaults applied when the configuration leaves them unset.
const (
	DefaultIdleTimeout     = 8 * time.Hour
	DefaultAbsoluteTimeout = 24 * time.Hour
	DefaultReauthWindow    = 15 * time.Minute
	DefaultGroupsClaim     = "groups"
	DefaultUsernameClaim   = "preferred_username"
)

// DefaultScopes are requested when the configuration names none.
var DefaultScopes = []string{"openid", "profile", "email"}

// maxConfigBytes bounds an --oidc-config file.
const maxConfigBytes = 64 << 10

// Config is the validated OIDC relying-party configuration. It never holds
// the client secret itself, only the path of the file that does, so logging
// or printing a Config cannot reveal it.
type Config struct {
	// Issuer is the provider's issuer URL; discovery reads
	// <Issuer>/.well-known/openid-configuration.
	Issuer string
	// ClientID is the hub's client id at the provider; ID tokens must name
	// it as their audience.
	ClientID string
	// ClientSecretFile is the absolute path of the file holding the client
	// secret, re-read on every code exchange; empty for a public client that
	// relies on PKCE alone.
	ClientSecretFile string
	// PublicURLs are the origins (scheme://host[:port]) the hub is served
	// under. A sign-in's callback must be on one of them.
	PublicURLs []*url.URL
	// Scopes are requested at the provider; they always include "openid".
	Scopes []string
	// GroupsClaim names the ID-token claim holding the user's groups.
	GroupsClaim string
	// UsernameClaim names the ID-token claim holding the username; the
	// subject is used when the claim is absent.
	UsernameClaim string
	// Roles maps each role to the provider groups that grant it.
	Roles map[Role][]string
	// AdminSubjects, when non-empty, restricts admin to these provider
	// subjects: membership of an admin group alone does not grant it.
	AdminSubjects []string
	// SecondFactor lists the rules for a required second factor.
	SecondFactor SecondFactor
	// IdleTimeout ends a session after this long without a request.
	IdleTimeout time.Duration
	// AbsoluteTimeout ends a session this long after sign-in.
	AbsoluteTimeout time.Duration
	// ReauthWindow is how recent a sign-in must be for a dangerous action.
	ReauthWindow time.Duration
}

// SecondFactor is the second-factor rule: a sign-in mapped to one of Roles
// must carry an "amr" value in AMR or an "acr" value in ACR.
type SecondFactor struct {
	Roles []Role
	AMR   []string
	ACR   []string
}

// configFile is the raw TOML shape of an --oidc-config document. Every key
// it does not declare is refused.
type configFile struct {
	Issuer           string   `toml:"issuer"`
	ClientID         string   `toml:"client_id"`
	ClientSecretFile string   `toml:"client_secret_file"`
	PublicURLs       []string `toml:"public_urls"`
	Scopes           []string `toml:"scopes"`
	GroupsClaim      string   `toml:"groups_claim"`
	UsernameClaim    string   `toml:"username_claim"`
	AdminSubjects    []string `toml:"admin_subjects"`
	Roles            struct {
		Viewer   []string `toml:"viewer"`
		Operator []string `toml:"operator"`
		Admin    []string `toml:"admin"`
	} `toml:"roles"`
	SecondFactor struct {
		Roles []string `toml:"roles"`
		AMR   []string `toml:"amr"`
		ACR   []string `toml:"acr"`
	} `toml:"second_factor"`
	Session struct {
		IdleTimeout     string `toml:"idle_timeout"`
		AbsoluteTimeout string `toml:"absolute_timeout"`
		ReauthWindow    string `toml:"reauth_window"`
	} `toml:"session"`
}

// LoadConfig reads, parses and validates the --oidc-config file at path. It
// does not contact the provider.
func LoadConfig(path string) (*Config, error) {
	f, err := os.Open(path) //nolint:gosec // operator-chosen --oidc-config
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	b, err := io.ReadAll(io.LimitReader(f, maxConfigBytes+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxConfigBytes {
		return nil, fmt.Errorf("larger than %d bytes", maxConfigBytes)
	}
	return ParseConfig(string(b))
}

// ParseConfig parses and validates an --oidc-config TOML document. An
// unknown key or an invalid value is refused with an error naming the key.
// The client secret file must exist and be non-empty; its content never
// appears in an error.
func ParseConfig(doc string) (*Config, error) {
	var raw configFile
	md, err := toml.Decode(doc, &raw)
	if err != nil {
		return nil, err
	}
	if un := md.Undecoded(); len(un) > 0 {
		return nil, fmt.Errorf("unknown key %s", un[0])
	}
	c := &Config{
		ClientID:      strings.TrimSpace(raw.ClientID),
		GroupsClaim:   orDefault(raw.GroupsClaim, DefaultGroupsClaim),
		UsernameClaim: orDefault(raw.UsernameClaim, DefaultUsernameClaim),
		Roles:         map[Role][]string{},
	}
	if c.Issuer, err = parseIssuer(raw.Issuer); err != nil {
		return nil, fmt.Errorf("issuer: %w", err)
	}
	if c.ClientID == "" {
		return nil, errors.New("client_id: required")
	}
	if raw.ClientSecretFile != "" {
		if c.ClientSecretFile, err = checkSecretFile(raw.ClientSecretFile); err != nil {
			return nil, fmt.Errorf("client_secret_file: %w", err)
		}
	}
	if c.PublicURLs, err = parsePublicURLs(raw.PublicURLs); err != nil {
		return nil, fmt.Errorf("public_urls: %w", err)
	}
	if c.Scopes, err = parseScopes(raw.Scopes); err != nil {
		return nil, fmt.Errorf("scopes: %w", err)
	}
	for role, groups := range map[Role][]string{RoleViewer: raw.Roles.Viewer, RoleOperator: raw.Roles.Operator, RoleAdmin: raw.Roles.Admin} {
		if c.Roles[role], err = nonEmptyEntries(groups); err != nil {
			return nil, fmt.Errorf("roles.%s: %w", role, err)
		}
	}
	if len(c.Roles[RoleViewer])+len(c.Roles[RoleOperator])+len(c.Roles[RoleAdmin]) == 0 {
		return nil, errors.New("roles: map at least one group to viewer, operator or admin")
	}
	if c.AdminSubjects, err = nonEmptyEntries(raw.AdminSubjects); err != nil {
		return nil, fmt.Errorf("admin_subjects: %w", err)
	}
	if c.SecondFactor, err = parseSecondFactor(raw.SecondFactor.Roles, raw.SecondFactor.AMR, raw.SecondFactor.ACR); err != nil {
		return nil, err
	}
	if err := c.parseSession(raw.Session.IdleTimeout, raw.Session.AbsoluteTimeout, raw.Session.ReauthWindow); err != nil {
		return nil, err
	}
	return c, nil
}

// RoleFor returns the highest role subject's groups map to, honouring
// AdminSubjects. ok is false when no role applies.
func (c *Config) RoleFor(subject string, groups []string) (role Role, ok bool) {
	for _, r := range slices.Backward(roleOrder) {
		if r == RoleAdmin && len(c.AdminSubjects) > 0 && !slices.Contains(c.AdminSubjects, subject) {
			continue
		}
		for _, g := range c.Roles[r] {
			if slices.Contains(groups, g) {
				return r, true
			}
		}
	}
	return "", false
}

// RequiresSecondFactor reports whether a sign-in mapped to role must carry a
// second factor.
func (c *Config) RequiresSecondFactor(role Role) bool {
	return slices.Contains(c.SecondFactor.Roles, role)
}

// PublicURLForHost returns the configured public URL whose host (with port)
// equals host, compared case-insensitively.
func (c *Config) PublicURLForHost(host string) (*url.URL, bool) {
	for _, u := range c.PublicURLs {
		if strings.EqualFold(u.Host, host) {
			return u, true
		}
	}
	return nil, false
}

func (c *Config) parseSession(idle, absolute, reauth string) error {
	var err error
	if c.IdleTimeout, err = parseDuration(idle, DefaultIdleTimeout); err != nil {
		return fmt.Errorf("session.idle_timeout: %w", err)
	}
	if c.AbsoluteTimeout, err = parseDuration(absolute, DefaultAbsoluteTimeout); err != nil {
		return fmt.Errorf("session.absolute_timeout: %w", err)
	}
	if c.ReauthWindow, err = parseDuration(reauth, DefaultReauthWindow); err != nil {
		return fmt.Errorf("session.reauth_window: %w", err)
	}
	if c.IdleTimeout > c.AbsoluteTimeout {
		return errors.New("session.idle_timeout: longer than session.absolute_timeout")
	}
	if c.ReauthWindow > c.AbsoluteTimeout {
		return errors.New("session.reauth_window: longer than session.absolute_timeout")
	}
	return nil
}

func parseSecondFactor(roles, amr, acr []string) (SecondFactor, error) {
	var sf SecondFactor
	for _, r := range roles {
		if !slices.Contains(roleOrder, Role(r)) {
			return SecondFactor{}, fmt.Errorf("second_factor.roles: unknown role %q (want viewer, operator or admin)", r)
		}
		sf.Roles = append(sf.Roles, Role(r))
	}
	var err error
	if sf.AMR, err = nonEmptyEntries(amr); err != nil {
		return SecondFactor{}, fmt.Errorf("second_factor.amr: %w", err)
	}
	if sf.ACR, err = nonEmptyEntries(acr); err != nil {
		return SecondFactor{}, fmt.Errorf("second_factor.acr: %w", err)
	}
	if len(sf.Roles) > 0 && len(sf.AMR) == 0 && len(sf.ACR) == 0 {
		return SecondFactor{}, errors.New("second_factor.roles: set second_factor.amr or second_factor.acr to say what counts as a second factor")
	}
	return sf, nil
}

func parseIssuer(s string) (string, error) {
	if s == "" {
		return "", errors.New("required")
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", errors.New("not a URL")
	}
	if u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("must be an absolute URL without credentials, query or fragment")
	}
	if u.Scheme != "https" && (u.Scheme != "http" || !isLoopback(u.Hostname())) {
		return "", errors.New("must use https (http only for a loopback host)")
	}
	return s, nil
}

func parsePublicURLs(in []string) ([]*url.URL, error) {
	if len(in) == 0 {
		return nil, errors.New("required")
	}
	var out []*url.URL
	for _, s := range in {
		u, err := url.Parse(s)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return nil, fmt.Errorf("%q is not an http or https URL", s)
		}
		if u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
			return nil, fmt.Errorf("%q must be an origin (scheme://host[:port]) without path, query or credentials", s)
		}
		o := &url.URL{Scheme: u.Scheme, Host: strings.ToLower(u.Host)}
		if slices.ContainsFunc(out, func(x *url.URL) bool { return x.Host == o.Host }) {
			return nil, fmt.Errorf("host %s is listed twice", o.Host)
		}
		out = append(out, o)
	}
	return out, nil
}

func parseScopes(in []string) ([]string, error) {
	if len(in) == 0 {
		return slices.Clone(DefaultScopes), nil
	}
	out, err := nonEmptyEntries(in)
	if err != nil {
		return nil, err
	}
	if !slices.Contains(out, "openid") {
		return nil, errors.New(`must include "openid"`)
	}
	return out, nil
}

// checkSecretFile expands and checks the client secret path without ever
// returning the file's content.
func checkSecretFile(p string) (string, error) {
	path, ok := fspath.ExpandUser(p)
	if !ok {
		return "", fmt.Errorf("cannot expand %q", p)
	}
	if !filepath.IsAbs(path) {
		return "", fmt.Errorf("%q must be an absolute path", p)
	}
	if _, err := readSecret(path); err != nil {
		return "", err
	}
	return path, nil
}

// readSecret returns the trimmed client secret held in path. Its errors name
// the path, never the content.
func readSecret(path string) (string, error) {
	b, err := os.ReadFile(path) //nolint:gosec // operator-chosen client_secret_file
	if err != nil {
		return "", fmt.Errorf("cannot read %s", path)
	}
	s := strings.TrimSpace(string(b))
	if s == "" {
		return "", fmt.Errorf("%s is empty", path)
	}
	return s, nil
}

func parseDuration(s string, def time.Duration) (time.Duration, error) {
	if s == "" {
		return def, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	if d <= 0 {
		return 0, errors.New("must be positive")
	}
	return d, nil
}

func nonEmptyEntries(in []string) ([]string, error) {
	var out []string
	for _, s := range in {
		s = strings.TrimSpace(s)
		if s == "" {
			return nil, errors.New("empty entry")
		}
		out = append(out, s)
	}
	return out, nil
}

func orDefault(s, def string) string {
	if s = strings.TrimSpace(s); s != "" {
		return s
	}
	return def
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
