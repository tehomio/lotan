package lifecycleconfig

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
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

// HostSettingKeys is the sorted list of keys a fleet target may set.
func HostSettingKeys() []string {
	keys := make([]string, 0, len(hostSettings))
	for k := range hostSettings {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// CheckHostSetting refuses a key that is not on the host settings list and a
// value that key's rule refuses.
func CheckHostSetting(key, value string) error {
	check, ok := hostSettings[key]
	if !ok {
		return fmt.Errorf("host setting %q is not on the list a hub may set (%s)", key, strings.Join(HostSettingKeys(), ", "))
	}
	if err := check(value, key); err != nil {
		return fmt.Errorf("host setting %w", err)
	}
	return nil
}

// WriteHostSetting sets key to value in the home-local lifecycle.toml under
// repoHomeDir (<private root>/repos/<key>), keeping every other key. The
// file is replaced atomically with mode 0600; an existing file that is not a
// private regular file is refused and left alone. Comments in it are not
// kept.
func WriteHostSetting(repoHomeDir, key, value string) error {
	if err := CheckHostSetting(key, value); err != nil {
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
	if _, ok := hostSettings[key]; !ok {
		return CheckHostSetting(key, "")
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
