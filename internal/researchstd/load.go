package researchstd

import (
	_ "embed"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

//go:embed sources.toml
var builtinTOML []byte

// ErrInvalid wraps every refusal of a catalog.
var ErrInvalid = errors.New("invalid research catalog")

// idRE matches the source ID grammar shared with the domain manifests.
var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9:._-]*$`)

func invalidf(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, args...))
}

// Load returns the embedded, validated catalog.
func Load() (*Catalog, error) {
	return Parse(builtinTOML, "built-in sources.toml")
}

// Parse decodes and validates a catalog; name labels errors. Unknown keys are
// refused.
func Parse(data []byte, name string) (*Catalog, error) {
	var c Catalog
	md, err := toml.Decode(string(data), &c)
	if err != nil {
		return nil, invalidf("%s: %v", name, err)
	}
	if u := md.Undecoded(); len(u) > 0 {
		keys := make([]string, len(u))
		for i, k := range u {
			keys[i] = k.String()
		}
		return nil, invalidf("%s: unknown keys %s", name, strings.Join(keys, ", "))
	}
	if err := c.Validate(); err != nil {
		return nil, invalidf("%s: %v", name, strings.TrimPrefix(err.Error(), ErrInvalid.Error()+": "))
	}
	return &c, nil
}

// Validate checks the catalog's own invariants: a supported schema_version, a
// catalog_version, and for every source a unique well-formed ID, provenance
// (org, title, year, ref, reviewed_at date), a known status, known domains,
// at least one key finding, and a superseded_by that names a different active
// source exactly when the status is superseded.
func (c *Catalog) Validate() error {
	if c.SchemaVersion != SchemaVersion {
		return invalidf("schema_version %d is not supported (want %d)", c.SchemaVersion, SchemaVersion)
	}
	if strings.TrimSpace(c.CatalogVersion) == "" {
		return invalidf("catalog_version is empty")
	}
	seen := map[string]bool{}
	for _, s := range c.Sources {
		if err := validateSource(s); err != nil {
			return err
		}
		if seen[s.ID] {
			return invalidf("source %q is listed twice", s.ID)
		}
		seen[s.ID] = true
	}
	for _, s := range c.Sources {
		if s.Status != StatusSuperseded {
			continue
		}
		next, ok := c.Source(s.SupersededBy)
		if !ok || next.ID == s.ID || next.Status != StatusActive {
			return invalidf("source %q: superseded_by %q must name another active source", s.ID, s.SupersededBy)
		}
	}
	return nil
}

func validateSource(s Source) error {
	if !idRE.MatchString(s.ID) {
		return invalidf("source id %q is not valid", s.ID)
	}
	if strings.TrimSpace(s.Org) == "" || strings.TrimSpace(s.Title) == "" || s.Year <= 0 || strings.TrimSpace(s.Ref) == "" {
		return invalidf("source %q needs an org, title, year and ref", s.ID)
	}
	if _, err := s.Reviewed(); err != nil {
		return invalidf("source %q: reviewed_at %q must be a YYYY-MM-DD date", s.ID, s.ReviewedAt)
	}
	switch s.Status {
	case StatusActive:
		if s.SupersededBy != "" {
			return invalidf("source %q: an active source has no superseded_by", s.ID)
		}
	case StatusSuperseded:
	default:
		return invalidf("source %q: status %q must be %s or %s", s.ID, s.Status, StatusActive, StatusSuperseded)
	}
	if len(s.Domains) == 0 {
		return invalidf("source %q: domains is empty", s.ID)
	}
	for i, d := range s.Domains {
		if !slices.Contains(Domains, d) {
			return invalidf("source %q: domain %q must be one of %s", s.ID, d, strings.Join(Domains, ", "))
		}
		if slices.Contains(s.Domains[:i], d) {
			return invalidf("source %q: domain %q is listed twice", s.ID, d)
		}
	}
	if !slices.ContainsFunc(s.KeyFindings, func(k string) bool { return strings.TrimSpace(k) != "" }) {
		return invalidf("source %q: key_findings is empty", s.ID)
	}
	return nil
}
