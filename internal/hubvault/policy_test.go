package hubvault

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestVaultPolicyConfigValidation(t *testing.T) {
	validBase := func() VaultPolicyConfig {
		return VaultPolicyConfig{
			ProbePolicy:      "lotan-vault-probe",
			SeedPolicy:       "lotan-vault-seed",
			ProbeTTL:         60 * time.Second,
			SeedTTL:          60 * time.Second,
			DefaultMount:     "kv",
			DefaultAuthMount: "kubernetes",
			Secrets: map[string]SecretSpec{
				"ssh": {
					Repos:        []string{"tehomio/tevel"},
					Source:       SourceMechanical,
					Path:         "jellyfin/rffmpeg-ssh",
					ReaderPolicy: "vso-jellyfin",
					RequiredKeys: []string{"private_key", "public_key"},
					Generator:    SecretGeneratorSpec{Generator: GeneratorSSHEd25519},
				},
				"cf": {
					Repos:        []string{"tehomio/tevel"},
					Source:       SourceHuman,
					Path:         "dns/cloudflare",
					RequiredKeys: []string{"api_token"},
				},
			},
			Repos: map[string]RepoVaultPolicy{
				"tehomio/tevel": {
					ProbePrefixes: []string{"kv/jellyfin/", "kv/dns/"},
					SeedPrefixes:  []string{"kv/jellyfin/"},
				},
			},
		}
	}

	if err := validBase().Validate(); err != nil {
		t.Fatalf("valid config rejected: %v", err)
	}

	badCases := map[string]func(*VaultPolicyConfig){
		"duplicate (mount, path)": func(c *VaultPolicyConfig) {
			c.Secrets["dup"] = SecretSpec{
				Repos:     []string{"*"},
				Source:    SourceHuman,
				Mount:     "kv", // collides with "ssh" which defaults to "kv"
				Path:      "jellyfin/rffmpeg-ssh",
				Generator: SecretGeneratorSpec{},
			}
		},
		"human with generator": func(c *VaultPolicyConfig) {
			s := c.Secrets["cf"]
			s.Generator = SecretGeneratorSpec{Generator: GeneratorRandom}
			c.Secrets["cf"] = s
		},
		"human with keys": func(c *VaultPolicyConfig) {
			s := c.Secrets["cf"]
			s.Generator = SecretGeneratorSpec{Keys: map[string]KeyGeneratorSpec{"a": {Generator: GeneratorUUID}}}
			c.Secrets["cf"] = s
		},
		"mechanical without generator": func(c *VaultPolicyConfig) {
			s := c.Secrets["ssh"]
			s.Generator = SecretGeneratorSpec{}
			c.Secrets["ssh"] = s
		},
		"prefix without trailing slash": func(c *VaultPolicyConfig) {
			rp := c.Repos["tehomio/tevel"]
			rp.ProbePrefixes = []string{"kv/jellyfin"}
			c.Repos["tehomio/tevel"] = rp
		},
		"prefix without subpath": func(c *VaultPolicyConfig) {
			rp := c.Repos["tehomio/tevel"]
			rp.SeedPrefixes = []string{"kv/"}
			c.Repos["tehomio/tevel"] = rp
		},
		"prefix with wildcard": func(c *VaultPolicyConfig) {
			rp := c.Repos["tehomio/tevel"]
			rp.ProbePrefixes = []string{"kv/app/*/"}
			c.Repos["tehomio/tevel"] = rp
		},
		"probe_ttl too short": func(c *VaultPolicyConfig) {
			c.ProbeTTL = 2 * time.Second
		},
		"seed_ttl too long": func(c *VaultPolicyConfig) {
			c.SeedTTL = 11 * time.Minute
		},
		"invalid mount": func(c *VaultPolicyConfig) {
			c.DefaultMount = "/kv"
		},
	}

	for name, mutate := range badCases {
		cfg := validBase()
		mutate(&cfg)
		if err := cfg.Validate(); err == nil {
			t.Errorf("%s: Validate succeeded, want error", name)
		}
	}
}

func TestPolicyResolverAuthorizeProbeAndSeed(t *testing.T) {
	cfg := VaultPolicyConfig{
		ProbePolicy:      "lotan-probe",
		SeedPolicy:       "lotan-seed",
		ProbeTTL:         45 * time.Second,
		SeedTTL:          30 * time.Second,
		DefaultMount:     "kv",
		DefaultAuthMount: "kubernetes",
		Secrets: map[string]SecretSpec{
			"rffmpeg": {
				Repos:          []string{"tehomio/tevel"},
				Source:         SourceMechanical,
				Path:           "jellyfin/rffmpeg-ssh",
				ReaderPolicy:   "vso-jellyfin",
				ReaderAuthRole: "jellyfin",
				RequiredKeys:   []string{"private_key", "public_key"},
				Generator:      SecretGeneratorSpec{Generator: GeneratorSSHEd25519, Comment: "configured"},
			},
			"ext-api": {
				Repos:        []string{"tehomio/tevel"},
				Source:       SourceHuman,
				Path:         "app/external-api",
				RequiredKeys: []string{"api_token"},
			},
			"other-repo-secret": {
				Repos:     []string{"org/other"},
				Source:    SourceMechanical,
				Path:      "app/other-only",
				Generator: SecretGeneratorSpec{Generator: GeneratorUUID},
			},
		},
		Repos: map[string]RepoVaultPolicy{
			"tehomio/tevel": {
				ProbePrefixes: []string{"kv/probe-only/"},
				SeedPrefixes:  []string{"kv/app/"},
			},
		},
	}

	r, err := NewPolicyResolver(cfg)
	if err != nil {
		t.Fatalf("NewPolicyResolver: %v", err)
	}

	// 1. Registered secret fills omitted probe fields.
	rp, err := r.AuthorizeProbe("tehomio/tevel", "tevel", ProbeRequest{SecretID: "rffmpeg"})
	if err != nil {
		t.Fatalf("AuthorizeProbe(rffmpeg): %v", err)
	}
	if rp.Request.Mount != "kv" || rp.Request.Path != "jellyfin/rffmpeg-ssh" ||
		rp.Request.ReaderPolicy != "vso-jellyfin" || rp.Request.ReaderAuthRole != "jellyfin" ||
		rp.Request.ReaderAuthMount != "kubernetes" || !slices.Equal(rp.Request.RequiredKeys, []string{"private_key", "public_key"}) ||
		rp.Request.OpPolicy != "lotan-probe" || rp.Request.OpTTL != 45*time.Second {
		t.Fatalf("resolved probe = %+v", rp)
	}

	// 2. Prefix boundary: kv/app/ does NOT match kv/app-prod/x.
	if _, err := r.AuthorizeProbe("tehomio/tevel", "tevel", ProbeRequest{Mount: "kv", Path: "app-prod/x"}); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("prefix boundary bypass: err = %v, want ErrPathNotAllowed", err)
	}
	if _, err := r.AuthorizeProbe("tehomio/tevel", "tevel", ProbeRequest{Mount: "kv", Path: "probe-only/x"}); err != nil {
		t.Fatalf("probe_prefixes match failed: %v", err)
	}

	// 3. Cross-repo registered secret is denied even under caller's seed_prefixes.
	if _, err := r.AuthorizeProbe("tehomio/tevel", "tevel", ProbeRequest{Mount: "kv", Path: "app/other-only"}); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("cross-repo probe = %v, want ErrPathNotAllowed", err)
	}
	if _, err := r.AuthorizeSeed("tehomio/tevel", "tevel", SeedRequest{
		Mount: "kv", Path: "app/other-only", Spec: SecretGeneratorSpec{Generator: GeneratorUUID},
	}); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("cross-repo seed = %v, want ErrPathNotAllowed", err)
	}

	// 4. Explicit source="human" ALWAYS wins over seed_prefixes (both by path and by secret_id).
	if _, err := r.AuthorizeSeed("tehomio/tevel", "tevel", SeedRequest{
		Mount: "kv", Path: "app/external-api", Spec: SecretGeneratorSpec{Generator: GeneratorRandom},
	}); !errors.Is(err, ErrHumanSecretDenied) {
		t.Fatalf("human secret under seed_prefixes (by path) = %v, want ErrHumanSecretDenied", err)
	}
	if _, err := r.AuthorizeSeed("tehomio/tevel", "tevel", SeedRequest{SecretID: "ext-api"}); !errors.Is(err, ErrHumanSecretDenied) {
		t.Fatalf("human secret (by id) = %v, want ErrHumanSecretDenied", err)
	}

	// 5. Registered mechanical secret enforces its configured generator spec (caller cannot downgrade).
	rs, err := r.AuthorizeSeed("tehomio/tevel", "tevel", SeedRequest{
		SecretID: "rffmpeg",
		Spec:     SecretGeneratorSpec{Generator: GeneratorRandom, Length: 16},
	})
	if err != nil {
		t.Fatalf("AuthorizeSeed(rffmpeg): %v", err)
	}
	if rs.Request.Spec.Generator != GeneratorSSHEd25519 || rs.Request.Spec.Comment != "configured" ||
		rs.Request.OpPolicy != "lotan-seed" || rs.Request.OpTTL != 30*time.Second {
		t.Fatalf("resolved seed did not enforce configured spec: %+v", rs)
	}

	// 6. Ad-hoc seed under seed_prefixes uses caller's validated generator spec.
	rsAdHoc, err := r.AuthorizeSeed("tehomio/tevel", "tevel", SeedRequest{
		Mount: "kv", Path: "app/new-token", Spec: SecretGeneratorSpec{Generator: GeneratorRandom, Length: 32},
	})
	if err != nil {
		t.Fatalf("AuthorizeSeed(ad-hoc): %v", err)
	}
	if rsAdHoc.Request.Spec.Generator != GeneratorRandom || rsAdHoc.Request.Mode != SeedModeCreateOnly {
		t.Fatalf("ad-hoc resolved seed = %+v", rsAdHoc)
	}

	// 7. Unknown path under probe-only prefix cannot be seeded.
	if _, err := r.AuthorizeSeed("tehomio/tevel", "tevel", SeedRequest{
		Mount: "kv", Path: "probe-only/x", Spec: SecretGeneratorSpec{Generator: GeneratorUUID},
	}); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("seed under probe-only prefix = %v, want ErrPathNotAllowed", err)
	}

	// 8. P2-2: add-missing-keys is refused for unregistered seed_prefixes paths,
	// while allowed for registered source="mechanical" secrets (by id or by path).
	if _, err := r.AuthorizeSeed("tehomio/tevel", "tevel", SeedRequest{
		Mount: "kv",
		Path:  "app/unregistered-human",
		Mode:  SeedModeAddMissingKeys,
		Spec:  SecretGeneratorSpec{Generator: GeneratorRandom, Length: 32},
	}); !errors.Is(err, ErrAddMissingKeysUnregistered) {
		t.Fatalf("add-missing-keys under seed_prefixes = %v, want ErrAddMissingKeysUnregistered", err)
	}
	if rsByID, err := r.AuthorizeSeed("tehomio/tevel", "tevel", SeedRequest{
		SecretID: "rffmpeg",
		Mode:     SeedModeAddMissingKeys,
	}); err != nil || rsByID.Request.Mode != SeedModeAddMissingKeys {
		t.Fatalf("add-missing-keys on registered mechanical by id = (%+v, %v), want allowed", rsByID, err)
	}
	if rsByPath, err := r.AuthorizeSeed("tehomio/tevel", "tevel", SeedRequest{
		Mount: "kv",
		Path:  "jellyfin/rffmpeg-ssh",
		Mode:  SeedModeAddMissingKeys,
	}); err != nil || rsByPath.Request.Mode != SeedModeAddMissingKeys {
		t.Fatalf("add-missing-keys on registered mechanical by path = (%+v, %v), want allowed", rsByPath, err)
	}
}

func TestPolicyResolverMalformedRequestsWrapErrInvalidRequest(t *testing.T) {
	r, err := NewPolicyResolver(VaultPolicyConfig{
		ProbePolicy:      "lotan-probe",
		SeedPolicy:       "lotan-seed",
		DefaultMount:     "kv",
		DefaultAuthMount: "kubernetes",
		Repos:            map[string]RepoVaultPolicy{"o/r": {SeedPrefixes: []string{"kv/app/"}}},
	})
	if err != nil {
		t.Fatalf("NewPolicyResolver: %v", err)
	}
	gen := func(s SecretGeneratorSpec) SeedRequest { return SeedRequest{Path: "app/x", Spec: s} }
	for _, tc := range []struct {
		name        string
		authorize   func() error
		wantInvalid bool
	}{
		{"probe-reader-policy", func() error {
			_, err := r.AuthorizeProbe("o/r", "r", ProbeRequest{Path: "app/x", ReaderPolicy: "../escape"})
			return err
		}, true},
		{"probe-reader-role", func() error {
			_, err := r.AuthorizeProbe("o/r", "r", ProbeRequest{Path: "app/x", ReaderAuthRole: "../escape"})
			return err
		}, true},
		{"probe-overlong-path", func() error {
			_, err := r.AuthorizeProbe("o/r", "r", ProbeRequest{Path: strings.Repeat("a", 513)})
			return err
		}, true},
		{"seed-length", func() error {
			_, err := r.AuthorizeSeed("o/r", "r", gen(SecretGeneratorSpec{Generator: GeneratorRandom, Length: 4}))
			return err
		}, true},
		{"policy-denial-is-not-invalid", func() error {
			_, err := r.AuthorizeProbe("o/r", "r", ProbeRequest{Path: "other/x"})
			return err
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.authorize()
			if err == nil {
				t.Fatal("authorize succeeded, want error")
			}
			if got := errors.Is(err, ErrInvalidRequest); got != tc.wantInvalid {
				t.Fatalf("errors.Is(%v, ErrInvalidRequest) = %v, want %v", err, got, tc.wantInvalid)
			}
		})
	}
}

func TestPolicyResolverRepoMatchingIsCaseInsensitive(t *testing.T) {
	r, err := NewPolicyResolver(VaultPolicyConfig{
		ProbePolicy:      "lotan-probe",
		SeedPolicy:       "lotan-seed",
		DefaultMount:     "kv",
		DefaultAuthMount: "kubernetes",
		Secrets: map[string]SecretSpec{
			"app-key": {
				Repos:     []string{"ORG/repo"},
				Source:    SourceMechanical,
				Path:      "app/key",
				Generator: SecretGeneratorSpec{Generator: GeneratorUUID},
			},
		},
		Repos: map[string]RepoVaultPolicy{"Org/Repo": {ProbePrefixes: []string{"kv/app/"}}},
	})
	if err != nil {
		t.Fatalf("NewPolicyResolver: %v", err)
	}
	for _, name := range []string{"Org/Repo", "org/repo", "ORG/REPO"} {
		if got := r.RepoPolicy("", name).ProbePrefixes; !slices.Equal(got, []string{"kv/app/"}) {
			t.Fatalf("RepoPolicy(%q).ProbePrefixes = %v, want [kv/app/]", name, got)
		}
		if _, err := r.AuthorizeProbe("hub-id", name, ProbeRequest{Mount: "kv", Path: "app/x"}); err != nil {
			t.Fatalf("AuthorizeProbe(%q): %v", name, err)
		}
		if _, err := r.AuthorizeProbe("hub-id", name, ProbeRequest{SecretID: "app-key"}); err != nil {
			t.Fatalf("AuthorizeProbe(secret, %q): %v", name, err)
		}
	}
	if _, err := r.AuthorizeProbe("hub-id", "org/other", ProbeRequest{SecretID: "app-key"}); !errors.Is(err, ErrPathNotAllowed) {
		t.Fatalf("other repo err = %v, want ErrPathNotAllowed", err)
	}
}
