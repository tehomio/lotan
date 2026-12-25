package lifecycleconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

// hostSettings is the list, compiled into the client, of the lifecycle keys a
// hub fleet target may set on a host, each with the rule its value must
// pass. A key not on it is refused: the hub can never write arbitrary
// configuration onto a host.
var hostSettings = map[string]rule{
	"acceptance.mode": oneOf(acceptanceModeTokens...),
}

// Host-config tuning bounds of disk.gocache_max_gib in GiB; they match the
// range the host's configuration accepts for a cache cap a hub may set.
const (
	hostGoCacheMinGiB = 0.5
	hostGoCacheMaxGiB = 500.0
)

// hostConfigSettings is the list, compiled into the client, of the
// non-secret operational tuning keys of the host's own ~/.lotan/config.toml
// (scope "host-config") a hub fleet target may set, each with the rule its
// value must pass. They apply to the whole host, not to one repository.
var hostConfigSettings = map[string]func(value string) (float64, error){
	"disk.gocache_max_gib": floatInRange(hostGoCacheMinGiB, hostGoCacheMaxGiB),
}

// neverHostSettingSections are the configuration tables no hub fleet target
// may ever write: credentials, endpoints, commands, environment and sandbox
// policy. They are refused by name, ahead of the allowlist lookup, so adding
// a key to either allowlist can never reach them.
var neverHostSettingSections = []string{
	"server", "vault", "forge", "worker.env", "worker.command", "supervisor.alerts", "sandbox", "worker.sandbox",
}

// floatInRange accepts a finite decimal number in [lo, hi].
func floatInRange(lo, hi float64) func(string) (float64, error) {
	return func(value string) (float64, error) {
		f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, fmt.Errorf("%q is not a finite number", value)
		}
		if f < lo || f > hi {
			return 0, fmt.Errorf("%s is outside the allowed range %v..%v", value, lo, hi)
		}
		return f, nil
	}
}

// IsHostConfigSetting reports whether key is one of the host-config keys of
// the compiled allowlist (it says nothing about a value).
func IsHostConfigSetting(key string) bool {
	if _, never := neverHostSettingSection(key); never {
		return false
	}
	_, ok := hostConfigSettings[key]
	return ok
}

// HostSettingKeys is the sorted list of keys a fleet target may set: the
// per-repository lifecycle keys and the host-config tuning keys.
func HostSettingKeys() []string {
	keys := make([]string, 0, len(hostSettings)+len(hostConfigSettings))
	for k := range hostSettings {
		keys = append(keys, k)
	}
	for k := range hostConfigSettings {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// CheckHostSetting refuses a key that is not on the host settings list, a key
// under a credential, command, environment, server or sandbox table, and a
// value that key's rule refuses.
func CheckHostSetting(key, value string) error {
	if section, never := neverHostSettingSection(key); never {
		return fmt.Errorf("host setting %q is under [%s], which a hub may never set", key, section)
	}
	if IsHostConfigSetting(key) {
		_, err := hostConfigSettings[key](value)
		if err != nil {
			return fmt.Errorf("host setting %q: %w", key, err)
		}
		return nil
	}
	if _, ok := hostSettings[key]; !ok {
		return refuseHostSetting(key, "the list a hub may set", HostSettingKeys())
	}
	return checkLifecycleHostSetting(key, value)
}

// refuseHostSetting is the error for a key outside the list it names: a key under a
// credential, command, environment, server or sandbox table is refused by name first.
func refuseHostSetting(key, list string, keys []string) error {
	if section, never := neverHostSettingSection(key); never {
		return fmt.Errorf("host setting %q is under [%s], which a hub may never set", key, section)
	}
	return fmt.Errorf("host setting %q is not on %s (%s)", key, list, strings.Join(keys, ", "))
}

// lifecycleHostSettingKeys is the sorted list of per-repository lifecycle keys alone.
func lifecycleHostSettingKeys() []string {
	return slices.Sorted(maps.Keys(hostSettings))
}

// hostConfigSettingKeys is the sorted host-config allowlist.
func hostConfigSettingKeys() []string {
	return slices.Sorted(maps.Keys(hostConfigSettings))
}

// checkLifecycleHostSetting is CheckHostSetting for the per-repository
// lifecycle keys alone.
func checkLifecycleHostSetting(key, value string) error {
	if section, never := neverHostSettingSection(key); never {
		return fmt.Errorf("host setting %q is under [%s], which a hub may never set", key, section)
	}
	check, ok := hostSettings[key]
	if !ok {
		return refuseHostSetting(key, "the list a hub may set in lifecycle.toml (per-repository lifecycle keys only; host-config keys go to config.toml)", lifecycleHostSettingKeys())
	}
	if err := check(value, key); err != nil {
		return fmt.Errorf("host setting %w", err)
	}
	return nil
}

// neverHostSettingSection names the forbidden table key sits in or under.
func neverHostSettingSection(key string) (string, bool) {
	lower := strings.ToLower(strings.TrimSpace(key))
	for _, section := range neverHostSettingSections {
		if lower == section || strings.HasPrefix(lower, section+".") {
			return section, true
		}
	}
	return "", false
}

// WriteHostSetting sets key to value in the home-local lifecycle.toml under
// repoHomeDir (<private root>/repos/<key>), keeping every other key. The
// file is replaced atomically with mode 0600; an existing file that is not a
// private regular file is refused and left alone. Comments in it are not
// kept.
func WriteHostSetting(repoHomeDir, key, value string) error {
	if err := checkLifecycleHostSetting(key, value); err != nil {
		return err
	}
	return editHomeLocal(repoHomeDir, func(t map[string]any) bool {
		parent, leaf := hostSettingPath(t, key, true)
		if cur, ok := parent[leaf]; ok && cur == value {
			return false
		}
		parent[leaf] = value
		return true
	})
}

// RemoveHostSetting deletes key from the home-local lifecycle.toml under
// repoHomeDir, keeping every other key and dropping a table it leaves empty.
// A missing file or key is not an error.
func RemoveHostSetting(repoHomeDir, key string) error {
	if _, never := neverHostSettingSection(key); never {
		return checkLifecycleHostSetting(key, "")
	}
	if _, ok := hostSettings[key]; !ok {
		return checkLifecycleHostSetting(key, "")
	}
	return editHomeLocal(repoHomeDir, func(t map[string]any) bool {
		parent, leaf := hostSettingPath(t, key, false)
		if parent == nil {
			return false
		}
		if _, ok := parent[leaf]; !ok {
			return false
		}
		delete(parent, leaf)
		if len(parent) == 0 {
			if section, _, found := strings.Cut(key, "."); found {
				delete(t, section)
			}
		}
		return true
	})
}

// hostSettingPath returns the table holding key's leaf. Host settings are
// <section>.<leaf>; create makes a missing section table.
func hostSettingPath(t map[string]any, key string, create bool) (map[string]any, string) {
	section, leaf, found := strings.Cut(key, ".")
	if !found {
		return t, key
	}
	parent, ok := t[section].(map[string]any)
	if !ok {
		if !create {
			return nil, leaf
		}
		parent = map[string]any{}
		t[section] = parent
	}
	return parent, leaf
}

// editHomeLocal reads repoHomeDir/lifecycle.toml (a missing file is empty),
// lets edit change it and, when edit reports a change, writes it back
// atomically with mode 0600.
func editHomeLocal(repoHomeDir string, edit func(map[string]any) bool) error {
	if repoHomeDir == "" {
		return errors.New("host setting: no repository home directory")
	}
	path := filepath.Join(repoHomeDir, homeLocalFile)
	t := map[string]any{}
	data, err := readPrivate(path)
	switch {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return fmt.Errorf("host setting: refusing %s: %w", path, err)
	default:
		if _, err := toml.Decode(string(data), &t); err != nil {
			return fmt.Errorf("host setting: %s: invalid TOML: %w", path, err)
		}
	}
	if !edit(t) {
		return nil
	}
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(t); err != nil {
		return fmt.Errorf("host setting: encode %s: %w", path, err)
	}
	if err := os.MkdirAll(repoHomeDir, 0o700); err != nil {
		return fmt.Errorf("host setting: %w", err)
	}
	return writePrivateAtomic(path, buf.Bytes())
}

// writePrivateAtomic replaces path with data, mode 0600, through a synced
// temporary file renamed over it.
func writePrivateAtomic(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".lifecycle-*.tmp")
	if err != nil {
		return fmt.Errorf("host setting: %w", err)
	}
	name := tmp.Name()
	done := false
	defer func() {
		if !done {
			_ = tmp.Close()
			_ = os.Remove(name)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("host setting: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("host setting: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("host setting: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("host setting: %w", err)
	}
	if err := os.Rename(name, path); err != nil {
		return fmt.Errorf("host setting: %w", err)
	}
	done = true
	return nil
}
