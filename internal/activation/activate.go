// Reading a checkout and writing the activated settings. The package doc
// lives in doc.go.

package activation

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/tehomio/lotan/internal/assetroots"
	"github.com/tehomio/lotan/internal/tiers"
)

// Paths relative to the checkout root.
const (
	// ProfileDir holds the persona profiles, one <profile>.json each.
	ProfileDir = ".pi/persona-profiles"
	// SettingsPath is the activated Pi settings file.
	SettingsPath = ".pi/settings.json"
)

// Result names the file Activate wrote, joined onto the checkout root.
type Result struct {
	Settings string
	// Replaced reports the model bindings Activate or ActivateRendered
	// overwrote (a hand edit differing from the tier ladder) and their
	// backup; zero when none.
	Replaced Replacement
}

// Activate activates profile in the checkout at root: it loads the tier
// ladder (tiers.Load; its error is returned unchanged), reads the adapter
// manifest, the profile ProfileDir/<profile>.json and the existing
// SettingsPath when present, renders the document (Render) and writes
// SettingsPath. Every input is validated and the document rendered and
// floor-checked before anything is written, so a refusal leaves the file
// untouched. A model binding the rewrite changes or drops is reported in
// Result.Replaced, with the previous file kept as settings.json.bak-<UTC stamp>.
func Activate(root, profile string) (Result, error) {
	if err := checkProfileName(profile); err != nil {
		return Result{}, err
	}
	ladder, adapterTOML, err := loadRepoBase(root)
	if err != nil {
		return Result{}, err
	}
	profileData, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(ProfileDir), profile+".json"))
	if err != nil {
		return Result{}, fmt.Errorf("activation: unknown profile %q: %w", profile, err)
	}
	settingsFile, settingsData, err := readRepoSettings(root)
	if err != nil {
		return Result{}, err
	}
	settings, err := Render(Inputs{
		Ladder:      ladder,
		AdapterTOML: adapterTOML,
		Profile:     profileData,
		Settings:    settingsData,
	})
	if err != nil {
		return Result{}, err
	}
	res := Result{Settings: settingsFile}
	if res.Replaced, err = backupChanged(settingsFile, settingsData, settings); err != nil {
		return Result{}, err
	}
	if err := writeAtomic(res.Settings, settings); err != nil {
		return Result{}, err
	}
	return res, nil
}

// loadRepoBase loads the checkout's tier ladder (tiers.Load; its error is
// returned unchanged) and reads its adapter manifest.
func loadRepoBase(root string) (*tiers.Ladder, []byte, error) {
	ladder, err := tiers.Load(root)
	if err != nil {
		return nil, nil, err
	}
	adapterTOML, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(tiers.AdapterPath)))
	if err != nil {
		return nil, nil, fmt.Errorf("activation: read %s: %w", tiers.AdapterPath, err)
	}
	return ladder, adapterTOML, nil
}

// readRepoSettings returns the checkout's SettingsPath joined onto root and
// its content, nil when the file does not exist.
func readRepoSettings(root string) (path string, data []byte, err error) {
	path = filepath.Join(root, filepath.FromSlash(SettingsPath))
	data, err = os.ReadFile(path)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return "", nil, fmt.Errorf("activation: read %s: %w", SettingsPath, err)
	}
	return path, data, nil
}

// SyncResult reports what Sync did.
type SyncResult struct {
	// Profile is the resolved profile name; empty when Skipped.
	Profile string
	// Skipped is true when the checkout has no persona profile, so nothing
	// was read for activation or written.
	Skipped bool
	// Changed is true when Sync wrote Settings.
	Changed bool
	// Settings is SettingsPath joined onto the root; empty when Skipped.
	Settings string
	// Replaced reports the model bindings Sync overwrote and their backup, as
	// Result.Replaced does; zero when none.
	Replaced Replacement
}

// Sync re-activates the checkout at root when SettingsPath is stale: it
// resolves the profile (ResolveProfile), renders the document as Activate
// would and writes SettingsPath atomically only when the rendered bytes differ
// from the file on disk. A checkout with no persona profile is left untouched
// (Skipped); an ambiguous profile choice is an error and writes nothing.
func Sync(root string) (SyncResult, error) {
	name, profileData, ok, err := ResolveProfile(root)
	if err != nil {
		return SyncResult{}, err
	}
	if !ok {
		return SyncResult{Skipped: true}, nil
	}
	ladder, adapterTOML, err := loadRepoBase(root)
	if err != nil {
		return SyncResult{}, err
	}
	settingsFile, settingsData, err := readRepoSettings(root)
	if err != nil {
		return SyncResult{}, err
	}
	settings, err := Render(Inputs{
		Ladder:      ladder,
		AdapterTOML: adapterTOML,
		Profile:     profileData,
		Settings:    settingsData,
	})
	if err != nil {
		return SyncResult{}, err
	}
	res := SyncResult{Profile: name, Settings: settingsFile}
	if settingsData != nil && bytes.Equal(settings, settingsData) {
		return res, nil
	}
	if res.Replaced, err = backupChanged(settingsFile, settingsData, settings); err != nil {
		return SyncResult{}, err
	}
	if err := writeAtomic(settingsFile, settings); err != nil {
		return SyncResult{}, err
	}
	res.Changed = true
	return res, nil
}

// ActivateRendered writes the activated settings of a consumer repository to
// roots.RenderedRoot/SettingsPath, never touching the checkout: the ladder is
// the four-layer stack of roots (tiers.LoadLayered), the adapter manifest is
// read from roots.CoreRoot, and with no persona profile the default provider and
// model are synthesized (see Render). An existing rendered settings file is
// merged as Activate merges the checkout's; a model binding it changes or drops
// is reported, with the previous file kept as settings.json.bak-<UTC stamp>.
func ActivateRendered(roots assetroots.Roots) (Result, error) {
	if roots.RenderedRoot == "" || !filepath.IsAbs(roots.RenderedRoot) {
		return Result{}, fmt.Errorf("activation: rendered activation needs an absolute rendered root, got %q", roots.RenderedRoot)
	}
	ladder, err := tiers.LoadLayered(roots.TierLoadOptions())
	if err != nil {
		return Result{}, err
	}
	adapterTOML, err := os.ReadFile(filepath.Join(roots.CoreRoot, filepath.FromSlash(tiers.AdapterPath)))
	if err != nil {
		return Result{}, fmt.Errorf("activation: read %s: %w", tiers.AdapterPath, err)
	}
	settingsFile := filepath.Join(roots.RenderedRoot, filepath.FromSlash(SettingsPath))
	settingsData, err := os.ReadFile(settingsFile)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return Result{}, fmt.Errorf("activation: read %s: %w", settingsFile, err)
	}
	settings, err := Render(Inputs{Ladder: ladder, AdapterTOML: adapterTOML, Settings: settingsData})
	if err != nil {
		return Result{}, err
	}
	if err := os.MkdirAll(filepath.Dir(settingsFile), 0o700); err != nil {
		return Result{}, fmt.Errorf("activation: write %s: %w", settingsFile, err)
	}
	res := Result{Settings: settingsFile}
	if res.Replaced, err = backupChanged(settingsFile, settingsData, settings); err != nil {
		return Result{}, err
	}
	if err := writeAtomic(settingsFile, settings); err != nil {
		return Result{}, err
	}
	return res, nil
}

// backupChanged runs backupReplaced when an existing settings file (old, nil
// when absent) is about to be rewritten with different bytes.
func backupChanged(path string, old, rendered []byte) (Replacement, error) {
	if old == nil || bytes.Equal(old, rendered) {
		return Replacement{}, nil
	}
	return backupReplaced(path, old, rendered)
}

// checkProfileName refuses a profile name that does not name a file directly
// in ProfileDir: empty, holding a path separator, or holding "..".
func checkProfileName(profile string) error {
	if profile == "" || strings.ContainsAny(profile, `/\`) || strings.ContainsRune(profile, os.PathSeparator) || strings.Contains(profile, "..") {
		return fmt.Errorf("activation: profile name %q must name a file directly in %s", profile, ProfileDir)
	}
	return nil
}

// writeAtomic stages data to a temporary file beside path, then renames it
// into place. A failure before the rename leaves path untouched.
func writeAtomic(path string, data []byte) error {
	tmp, err := stage(path, data)
	if err != nil {
		return err
	}
	defer func() {
		_ = os.Remove(tmp) // already renamed away on success
	}()
	if err := os.Rename(tmp, path); err != nil {
		return fmt.Errorf("activation: write %s: %w", path, err)
	}
	return nil
}

// stage writes data to a new temporary file in path's directory with the
// target's current mode (0644 for a new file) and returns its path.
func stage(path string, data []byte) (string, error) {
	mode := fs.FileMode(0o644)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*.tmp")
	if err != nil {
		return "", fmt.Errorf("activation: write %s: %w", path, err)
	}
	_, werr := tmp.Write(data)
	if werr == nil {
		werr = tmp.Chmod(mode)
	}
	if cerr := tmp.Close(); werr == nil {
		werr = cerr
	}
	if werr != nil {
		_ = os.Remove(tmp.Name())
		return "", fmt.Errorf("activation: write %s: %w", path, werr)
	}
	return tmp.Name(), nil
}
