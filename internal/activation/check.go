// Profile resolution and the read-only drift check of the activated settings.
// The package doc lives in doc.go.

package activation

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/tehomio/lotan/internal/adapters"
	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/tiers"
)

// ErrAmbiguousProfile is wrapped by the error ResolveProfile returns when
// more than one persona profile could be the active one.
var ErrAmbiguousProfile = errors.New("activation: ambiguous persona profile")

// ResolveProfile picks the persona profile ProfileDir/<name>.json that
// activates the checkout at root, in this order:
//
//  1. the one profile whose defaultProvider equals the defaultProvider of the
//     existing SettingsPath (when that file parses and names one);
//  2. the sole profile;
//  3. the one profile whose defaultProvider equals the tier ladder's
//     default_provider.
//
// A checkout with no ProfileDir or no profile there returns ok == false and
// no error. Several profiles that match the same rule, or none of the rules
// choosing one, return an error wrapping ErrAmbiguousProfile that names the
// candidates and `lotan activate <profile>`. profile is the chosen file's
// content.
func ResolveProfile(root string) (name string, profile []byte, ok bool, err error) {
	entries, err := os.ReadDir(filepath.Join(root, filepath.FromSlash(ProfileDir)))
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", nil, false, nil
		}
		return "", nil, false, fmt.Errorf("activation: read %s: %w", ProfileDir, err)
	}
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".json") {
			names = append(names, strings.TrimSuffix(e.Name(), ".json"))
		}
	}
	if len(names) == 0 {
		return "", nil, false, nil
	}
	data := make(map[string][]byte, len(names))
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(ProfileDir), n+".json"))
		if err != nil {
			return "", nil, false, fmt.Errorf("activation: read profile %q: %w", n, err)
		}
		data[n] = b
	}
	pick := func(n string) (string, []byte, bool, error) { return n, data[n], true, nil }

	// matching reports the profiles whose defaultProvider is provider.
	matching := func(provider string) ([]string, error) {
		var out []string
		for _, n := range names {
			p, _, err := decodeProfile(data[n])
			if err != nil {
				return nil, fmt.Errorf("activation: profile %q: %w", n, err)
			}
			if p == provider {
				out = append(out, n)
			}
		}
		return out, nil
	}
	ambiguous := func(why string, candidates []string) error {
		return fmt.Errorf("%w: %s (%s); run `lotan activate <profile>` to choose one", ErrAmbiguousProfile, why, strings.Join(candidates, ", "))
	}

	if provider := settingsDefaultProvider(root); provider != "" {
		m, err := matching(provider)
		if err != nil {
			return "", nil, false, err
		}
		switch len(m) {
		case 1:
			return pick(m[0])
		case 0:
		default:
			return "", nil, false, ambiguous(fmt.Sprintf("%d profiles match %s defaultProvider %q", len(m), SettingsPath, provider), m)
		}
	}
	if len(names) == 1 {
		return pick(names[0])
	}
	ladder, err := tiers.Load(root)
	if err != nil {
		return "", nil, false, err
	}
	m, err := matching(ladder.DefaultProvider())
	if err != nil {
		return "", nil, false, err
	}
	if len(m) == 1 {
		return pick(m[0])
	}
	return "", nil, false, ambiguous(fmt.Sprintf("%d profiles match the ladder default_provider %q", len(m), ladder.DefaultProvider()), names)
}

// settingsDefaultProvider is the defaultProvider of the checkout's existing
// SettingsPath, empty when the file is absent, unparseable or names none.
func settingsDefaultProvider(root string) string {
	data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(SettingsPath)))
	if err != nil {
		return ""
	}
	var doc struct {
		DefaultProvider string `json:"defaultProvider"`
	}
	if json.Unmarshal(data, &doc) != nil {
		return ""
	}
	return doc.DefaultProvider
}

// DriftReport is the outcome of Check and CheckRendered.
type DriftReport struct {
	// Profile is the resolved persona profile; empty for a rendered root,
	// which synthesizes one, and when Skipped.
	Profile string
	// Skipped is true when the checkout has no persona profile, so there is
	// nothing to compare against.
	Skipped bool
	// Drifted is true when the settings file is absent or its bytes differ
	// from what Render produces.
	Drifted bool
	// MissingProviders lists, in authKeys order, the providers with no
	// provider-prefixed build-orchestrator route in the settings file.
	MissingProviders []string
	// MissingReviewerBindings is true when the ladder binds several providers
	// and the settings file holds no subagents.reviewerBindings object.
	MissingReviewerBindings bool
	// Remediation is the command that repairs the drift; empty when Clean.
	Remediation string
}

// Clean reports whether nothing drifted and nothing is missing.
func (r DriftReport) Clean() bool {
	return !r.Drifted && len(r.MissingProviders) == 0 && !r.MissingReviewerBindings
}

// Check compares the checkout's SettingsPath with what activating the
// resolved profile would write (Render) and verifies that every authKeys
// provider routes build-orchestrator through its own provider prefix and that
// reviewerBindings is present when the ladder binds several providers. It is
// read-only. A checkout with no persona profile is Skipped; an ambiguous
// profile (ErrAmbiguousProfile) and unreadable inputs are errors.
func Check(root string, authKeys []string) (DriftReport, error) {
	name, profileData, ok, err := ResolveProfile(root)
	if err != nil {
		return DriftReport{}, err
	}
	if !ok {
		return DriftReport{Skipped: true}, nil
	}
	ladder, adapterTOML, err := loadRepoBase(root)
	if err != nil {
		return DriftReport{}, err
	}
	_, settingsData, err := readRepoSettings(root)
	if err != nil {
		return DriftReport{}, err
	}
	report, err := compare(Inputs{Ladder: ladder, AdapterTOML: adapterTOML, Profile: profileData, Settings: settingsData}, authKeys)
	if err != nil {
		return DriftReport{}, err
	}
	report.Profile = name
	if !report.Clean() {
		report.Remediation = "lotan activate " + name
	}
	return report, nil
}

// CheckStealth is CheckRendered; retire-repo-mode deletes it.
func CheckStealth(roots assetroots.Roots, authKeys []string) (DriftReport, error) {
	return CheckRendered(roots, authKeys)
}

// CheckRendered is Check for a consumer repository: it compares
// roots.RenderedRoot/SettingsPath with the settings ActivateRendered would
// write (a rendered root carries no persona profile, so Render synthesizes
// one) and never reports Skipped. It is read-only.
func CheckRendered(roots assetroots.Roots, authKeys []string) (DriftReport, error) {
	if roots.RenderedRoot == "" || !filepath.IsAbs(roots.RenderedRoot) {
		return DriftReport{}, fmt.Errorf("activation: rendered check needs an absolute rendered root, got %q", roots.RenderedRoot)
	}
	ladder, err := tiers.LoadLayered(roots.TierLoadOptions())
	if err != nil {
		return DriftReport{}, err
	}
	adapterTOML, err := os.ReadFile(filepath.Join(roots.CoreRoot, filepath.FromSlash(tiers.AdapterPath)))
	if err != nil {
		return DriftReport{}, fmt.Errorf("activation: read %s: %w", tiers.AdapterPath, err)
	}
	settingsFile := filepath.Join(roots.RenderedRoot, filepath.FromSlash(SettingsPath))
	settingsData, err := os.ReadFile(settingsFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return DriftReport{}, fmt.Errorf("activation: read %s: %w", settingsFile, err)
	}
	report, err := compare(Inputs{Ladder: ladder, AdapterTOML: adapterTOML, Settings: settingsData}, authKeys)
	if err != nil {
		return DriftReport{}, err
	}
	if !report.Clean() {
		report.Remediation = "lotan init"
	}
	return report, nil
}

// compare renders in and measures the existing in.Settings (nil when the file
// is absent) against it and against the authKeys routing requirements.
func compare(in Inputs, authKeys []string) (DriftReport, error) {
	want, err := Render(in)
	if err != nil {
		return DriftReport{}, err
	}
	report := DriftReport{Drifted: in.Settings == nil || !bytes.Equal(want, in.Settings)}
	onDisk := in.Settings
	if onDisk == nil {
		onDisk = []byte("{}")
	}
	for _, p := range authKeys {
		model, ok, err := adapters.PersonaModelFor(onDisk, p, orchestrator)
		if err != nil {
			return DriftReport{}, fmt.Errorf("activation: %s: %w", SettingsPath, err)
		}
		if !ok || !strings.HasPrefix(model, p+"/") {
			if !slices.Contains(report.MissingProviders, p) {
				report.MissingProviders = append(report.MissingProviders, p)
			}
		}
	}
	if len(uniqueSorted(in.Ladder.Providers())) > 1 {
		report.MissingReviewerBindings = !hasReviewerBindings(onDisk)
	}
	return report, nil
}

// hasReviewerBindings reports whether settings holds a subagents.reviewerBindings
// JSON object.
func hasReviewerBindings(settings []byte) bool {
	var doc struct {
		Subagents struct {
			ReviewerBindings map[string]json.RawMessage `json:"reviewerBindings"`
		} `json:"subagents"`
	}
	return json.Unmarshal(settings, &doc) == nil && doc.Subagents.ReviewerBindings != nil
}
